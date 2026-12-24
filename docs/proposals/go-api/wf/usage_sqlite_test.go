package wf

import (
	"database/sql"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func writeClaudeTranscriptFile(t *testing.T, path string, msgs ...struct {
	id              string
	model           string
	in, cw, cr, out int
}) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	for i, m := range msgs {
		id := m.id
		if id == "" {
			id = "msg-" + strconv.Itoa(i+1)
		}
		model := m.model
		if model == "" {
			model = "claude-opus-4-6"
		}
		line, err := json.Marshal(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"id":    id,
				"model": model,
				"usage": map[string]any{
					"input_tokens":                m.in,
					"cache_creation_input_tokens": m.cw,
					"cache_read_input_tokens":     m.cr,
					"output_tokens":               m.out,
				},
				"content": []map[string]any{{"type": "text", "text": "ok"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, line...)
		raw = append(raw, '\n')
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func claudeCoordTranscriptPath(root, session string) string {
	return filepath.Join(root, "projects", "-repo", session+".jsonl")
}

type usagePollExitTrigger struct {
	remaining int
	ch        chan struct{}
}

type usageTestHeadlessProc struct {
	mu            sync.Mutex
	nextPid       int
	starts        int
	stops         int
	polls         int
	pidPolls      map[int]int
	postStopPolls map[int]int
	states        map[int]HeadlessState
	outs          map[int]string
	triggers      map[int]*usagePollExitTrigger
	drainPollCh   map[int]chan struct{}
	asyncStop     bool
	stopCleanup   <-chan struct{}
	onStop        func(pid int, out string)
}

func newUsageTestHeadlessProc() *usageTestHeadlessProc {
	return &usageTestHeadlessProc{
		nextPid:       7000,
		pidPolls:      map[int]int{},
		postStopPolls: map[int]int{},
		states:        map[int]HeadlessState{},
		outs:          map[int]string{},
		triggers:      map[int]*usagePollExitTrigger{},
		drainPollCh:   make(map[int]chan struct{}),
	}
}

func (p *usageTestHeadlessProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	p.starts++
	pid := p.nextPid
	p.states[pid] = HeadlessRunning
	p.outs[pid] = outFile
	return pid, uint64(pid), nil
}

func (p *usageTestHeadlessProc) State(h HeadlessStartedData) HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.polls++
	p.pidPolls[h.Pid]++
	if tr := p.triggers[h.Pid]; tr != nil {
		tr.remaining--
		if tr.remaining <= 0 {
			delete(p.triggers, h.Pid)
			close(tr.ch)
		}
		return HeadlessRunning
	}
	st, ok := p.states[h.Pid]
	if !ok {
		return HeadlessExited
	}
	if ch := p.drainPollCh[h.Pid]; ch != nil {
		delete(p.drainPollCh, h.Pid)
		p.postStopPolls[h.Pid]++
		close(ch)
		return HeadlessDraining
	}
	if st == HeadlessDraining || (st == HeadlessExited && p.postStopPolls[h.Pid] > 0) {
		p.postStopPolls[h.Pid]++
	}
	return st
}

func (p *usageTestHeadlessProc) Stop(h HeadlessStartedData) error {
	p.mu.Lock()
	p.stops++
	delete(p.triggers, h.Pid)
	out := p.outs[h.Pid]
	cb := p.onStop
	if p.asyncStop {
		if p.states[h.Pid] == HeadlessExited || p.drainPollCh[h.Pid] != nil {
			p.mu.Unlock()
			return nil
		}
		ch := make(chan struct{})
		cleanup := p.stopCleanup
		p.states[h.Pid] = HeadlessDraining
		p.drainPollCh[h.Pid] = ch
		p.mu.Unlock()
		pid := h.Pid
		go func() {
			select {
			case <-ch:
			case <-cleanup:
				return
			}
			if cb != nil {
				cb(pid, out)
			}
			p.mu.Lock()
			p.states[pid] = HeadlessExited
			p.mu.Unlock()
		}()
		return nil
	}
	if cb != nil {
		p.states[h.Pid] = HeadlessExited
	} else if p.states[h.Pid] == HeadlessRunning {
		p.states[h.Pid] = HeadlessDraining
	}
	p.mu.Unlock()
	if cb != nil {
		cb(h.Pid, out)
	}
	return nil
}

func (p *usageTestHeadlessProc) Sandboxed() string { return "" }

func (p *usageTestHeadlessProc) setAsyncStop(t *testing.T, fn func(pid int, out string)) {
	t.Helper()
	cleanup := make(chan struct{})
	t.Cleanup(func() { close(cleanup) })
	p.mu.Lock()
	p.asyncStop = true
	p.stopCleanup = cleanup
	p.onStop = fn
	p.mu.Unlock()
}

func (p *usageTestHeadlessProc) finishAfterPolls(t *testing.T, pid, triggerPolls int, stream string) {
	t.Helper()
	ch := make(chan struct{})
	cleanup := make(chan struct{})
	t.Cleanup(func() { close(cleanup) })
	p.mu.Lock()
	out := p.outs[pid]
	p.triggers[pid] = &usagePollExitTrigger{remaining: triggerPolls, ch: ch}
	p.mu.Unlock()
	go func() {
		select {
		case <-ch:
		case <-cleanup:
			return
		}
		_ = os.WriteFile(out, []byte(stream), 0o600)
		p.mu.Lock()
		p.states[pid] = HeadlessExited
		p.mu.Unlock()
	}()
}

func (p *usageTestHeadlessProc) setExited(pid int) {
	p.mu.Lock()
	delete(p.triggers, pid)
	p.states[pid] = HeadlessExited
	p.mu.Unlock()
}

func (p *usageTestHeadlessProc) outPath(pid int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outs[pid]
}

func (p *usageTestHeadlessProc) statePolls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.polls
}

func (p *usageTestHeadlessProc) statePollsFor(pid int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pidPolls[pid]
}

func (p *usageTestHeadlessProc) counts() (starts, stops, postStopPolls int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range p.postStopPolls {
		postStopPolls += n
	}
	return p.starts, p.stops, postStopPolls
}

func findUnitRow(rep UsageReport, unitName string) (UnitUsageRow, bool) {
	for _, r := range rep.Units {
		if r.UnitName == unitName {
			return r, true
		}
	}
	return UnitUsageRow{}, false
}

func findLabelRow(rep UsageReport, label string) (LabelUsage, bool) {
	for _, r := range rep.ByLabel {
		if r.Label == label {
			return r, true
		}
	}
	return LabelUsage{}, false
}

func TestOfferRetainsSpawnModelAndUnitSpawnModelFallback(t *testing.T) {
	var st *runState
	if got := st.unitSpawnModel(nil, nil); got != "" {
		t.Fatalf("nil unitSpawnModel = %q, want empty", got)
	}

	st = &runState{}
	u := &unit{Name: "work#1"}
	u.offer("claim-empty", "s1", 1, 1, &HandOutSpawn{ErrLog: "/tmp/err.log"})
	if u.Origins["claim-empty"].Spawn != nil {
		t.Fatalf("empty model/effort/target/class retained Spawn = %+v, want nil", u.Origins["claim-empty"].Spawn)
	}
	if got := st.unitSpawnModel(&instance{}, u); got != "" {
		t.Fatalf("unitSpawnModel without spawn/issued = %q, want empty", got)
	}
	if got := st.unitSpawnEffort(&instance{}, u); got != "" {
		t.Fatalf("unitSpawnEffort without spawn/issued = %q, want empty", got)
	}

	u.offer("claim-effort-only", "s1", 1, 1, &HandOutSpawn{Effort: "high"})
	if u.Origins["claim-effort-only"].Spawn == nil || u.Origins["claim-effort-only"].Spawn.Effort != "high" {
		t.Fatalf("effort-only offer Spawn = %+v, want Effort=high", u.Origins["claim-effort-only"].Spawn)
	}
	if got := st.unitSpawnEffort(&instance{}, u); got != "high" {
		t.Fatalf("latest offered effort = %q, want high", got)
	}

	srcSpawn := &HandOutSpawn{Model: "gpt-5.4"}
	u.offer("claim-1", "s1", 2, 1, srcSpawn)
	srcSpawn.Model = "mutated-later"
	if u.Origins["claim-1"].Spawn == nil || u.Origins["claim-1"].Spawn.Model != "gpt-5.4" {
		t.Fatalf("retained Spawn = %+v, want independent copy with Model gpt-5.4", u.Origins["claim-1"].Spawn)
	}

	u.offer("claim-2", "s2", 3, 2, &HandOutSpawn{Model: "claude-sonnet-4-6"})
	in := &instance{Issued: &InstructionIssuedData{Dispatch: DispatchHints{Model: "issued-fallback"}}}

	if got := st.unitSpawnModel(in, u); got != "claude-sonnet-4-6" {
		t.Fatalf("latest offered model = %q, want claude-sonnet-4-6", got)
	}

	u.Bound = "claim-1"
	if got := st.unitSpawnModel(in, u); got != "gpt-5.4" {
		t.Fatalf("bound model = %q, want gpt-5.4", got)
	}

	u2 := &unit{Name: "work#2", Bound: "claim-empty"}
	u2.offer("claim-empty", "s1", 1, 1, &HandOutSpawn{})
	if got := st.unitSpawnModel(in, u2); got != "issued-fallback" {
		t.Fatalf("issued fallback model = %q, want issued-fallback", got)
	}
}

func TestPinnedUnitLabelsSurvivePostSettlementMetadataUpdates(t *testing.T) {
	type (
		subStep     struct{}
		publishStep struct{}
		rootDone    struct{}
		childIn     struct{}
		judgeStep   struct{}
		childDone   struct{}
		ans         struct{ OK bool }
	)

	child := New("child-def").Labels("child-def-lbl")
	judge := NewAgent[judgeStep, ans](child)
	judge.n.labels = []string{"judge"}
	cDone := NewTerminal[childDone](child, Success)
	Yield(cDone, func(Ctx) ans { return ans{OK: true} })
	judge.Spec(PromptText("judge step"), Retry[judgeStep](Const(1), judge.To(cDone, "exhausted")))
	toCDone := judge.To(cDone, "ok")
	judge.Route(func(ans, Ctx) Edge[judgeStep] { return toCDone }, toCDone)

	root := New("root-def").Labels("wf-root")
	sub := NewSub[subStep, childIn, ans](root, Typed[childIn, ans](child), func(Ctx) childIn { return childIn{} })
	sub.n.labels = []string{"roast", "roast-design"}
	publish := NewAgent[publishStep, ans](root)
	publish.n.labels = []string{"publish"}
	rDone := NewTerminal[rootDone](root, Success)
	rStopped := NewTerminal[childIn](root, Stopped)
	root.OnFailure(Blocked, rStopped)

	toPublish := sub.To(publish, "to-publish")
	sub.Exits(OnExit[childDone](toPublish))
	publish.Spec(PromptText("publish step"), Retry[publishStep](Const(1), publish.To(rStopped, "exhausted")))
	toRDone := publish.To(rDone, "ok")
	publish.Route(func(ans, Ctx) Edge[publishStep] { return toRDone }, toRDone)

	stateDir := t.TempDir()
	ws := t.TempDir()
	e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
		Defs:      []*Def{root},
		StateRoot: stateDir,
		Workspace: ws,
		Harness:   "claude",
		RunID:     "pinned-labels",
	}).(*Engine)

	run, err := e.Run(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: "coord-pin"}
	ins, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs judge = %v, %v", ins, err)
	}
	judgeUnit := ins[0].Name
	if _, err := e.PromptClaim(run, judgeUnit, ins[0].Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, judgeUnit, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs publish = %v, %v", ins2, err)
	}
	if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
		t.Fatal(err)
	}

	trPath := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "judge.jsonl"), struct {
		id              string
		model           string
		in, cw, cr, out int
	}{in: 120, cw: 30, cr: 400, out: 50})
	if _, err := e.StartedNote(run, judgeUnit, Claim{Harness: "claude", Session: "coord-pin", Agent: "ag-judge", Transcript: trPath}); err != nil {
		t.Fatal(err)
	}
	// AttachUsage after rich transcript usage updates budget RunStatus.Tokens without clobbering judgeUnit's harvested transcript usage!
	if err := e.AttachUsage(run, judgeUnit, 999); err != nil {
		t.Fatal(err)
	}
	st, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tokens != 1049 {
		t.Fatalf("RunStatus.Tokens = %d, want 1049 (50 + 999)", st.Tokens)
	}

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	jRow, ok := findUnitRow(rep, judgeUnit)
	if !ok {
		t.Fatalf("missing judge unit row %q in %+v", judgeUnit, rep.Units)
	}
	wantLabels := []string{"child-def-lbl", "judge", "roast", "roast-design", "wf-root"}
	if !slices.Equal(jRow.Labels, wantLabels) {
		t.Fatalf("judge labels = %v, want %v", jRow.Labels, wantLabels)
	}
	if jRow.TotalTokens != 200 {
		t.Fatalf("judge TotalTokens = %d, want 200 (transcript preserved, not clobbered by AttachUsage 999)", jRow.TotalTokens)
	}
	if jRow.State != "judgeStep" || jRow.InstanceID == "" {
		t.Fatalf("judge pinned location = (inst=%q, state=%q), want child instance & judgeStep", jRow.InstanceID, jRow.State)
	}
}

func TestUnitUsageHarvestingAcrossAllEightRetirementAndHoldPaths(t *testing.T) {
	type ans struct{ Mode string }

	t.Run("accepted_refused_routeoff_lost_backoff_hold_retried", func(t *testing.T) {
		type (
			compStep     struct{}
			workStep     struct{}
			routeBadStep struct{}
			doneStep     struct{}
			stoppedStep  struct{}
		)
		d := New("eight-paths").Labels("suite")
		comp := NewCompute[compStep, ans](d, func(Ctx) (ans, error) { return ans{Mode: "go"}, nil })
		work := NewAgent[workStep, ans](d)
		work.n.labels = []string{"worker"}
		routeBad := NewAgent[routeBadStep, ans](d)
		routeBad.n.labels = []string{"bad-route"}
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)

		toWork := comp.To(work, "computed")
		comp.Route(func(ans, Ctx) Edge[compStep] { return toWork }, toWork)

		toRouteBad := work.To(routeBad, "next")
		toStopped := work.To(stopped, "exhausted")
		toBlockedStop := work.To(stopped, "blocked-stop")
		work.Spec(
			PromptText("do work"),
			Retry[workStep](Const(3), toStopped).NoRecovery().OnClassBackoff(Blocked, toBlockedStop, time.Second),
		)
		work.Route(func(ans, Ctx) Edge[workStep] { return toRouteBad }, toRouteBad)

		declaredEdge := routeBad.To(done, "declared")
		undeclaredEdge := Edge[routeBadStep]{e: &edgeData{from: routeBad.n, to: stopped.n, label: "undeclared"}}
		routeBad.Spec(PromptText("bad route step"), Retry[routeBadStep](Const(1), routeBad.To(stopped, "exhausted")).NoRecovery())
		routeBad.Route(func(a ans, _ Ctx) Edge[routeBadStep] {
			if a.Mode == "off" {
				return undeclaredEdge
			}
			return declaredEdge
		}, declaredEdge)

		now := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
		stateDir := t.TempDir()
		ws := t.TempDir()
		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:          []*Def{d},
			StateRoot:     stateDir,
			Workspace:     ws,
			Harness:       "claude",
			RunID:         "paths-1",
			Clock:         func() time.Time { return now },
			HandOutWindow: 10 * time.Minute,
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co1 := Coordinator{Harness: "claude", Session: "c1"}

		mkTranscript := func(name string, inTok, outTok int) string {
			return writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), name+".jsonl"), struct {
				id              string
				model           string
				in, cw, cr, out int
			}{in: inTok, out: outTok})
		}

		// Path 4: Claimed AttemptLost via Heartbeat dead (15 tokens).
		ins, err := e.HandOutAs(run, 1, co1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs #1 = %v, %v", ins, err)
		}
		unit1 := ins[0].Name
		if _, err := e.PromptClaim(run, unit1, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := e.Started(run, unit1, Claim{Harness: "claude", Session: "c1", Agent: "a1", Transcript: mkTranscript("u1", 10, 5)}); err != nil {
			t.Fatal(err)
		}
		if err := e.Heartbeat(run, HeartbeatTarget{Name: unit1}, false); err != nil {
			t.Fatal(err)
		}

		// Path 8: Claimed UnitHeld (FailApproval) + Retried (ReleaseApproval).
		ins, err = e.HandOutAs(run, 1, co1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs #2 = %v, %v", ins, err)
		}
		unit2 := ins[0].Name
		tr2 := mkTranscript("u2", 20, 10) // 30 tokens at hold
		if _, err := e.PromptClaim(run, unit2, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := e.Started(run, unit2, Claim{Harness: "claude", Session: "c1", Agent: "a2", Transcript: tr2}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.FailedAs(run, unit2, "git push", FailApproval); err != nil {
			t.Fatal(err)
		}
		midRep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if r2, ok := findUnitRow(midRep, unit2); !ok || r2.TotalTokens != 30 {
			t.Fatalf("held unit2 mid-hold row = %+v (ok=%v), want 30 tokens", r2, ok)
		}
		writeClaudeTranscriptFile(t, tr2, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{in: 25, out: 15}) // 40 tokens at release
		stHold, err := e.Status(run)
		if err != nil || len(stHold.Held) != 1 {
			t.Fatalf("Status held = %+v, %v", stHold.Held, err)
		}
		if err := e.ReleaseApproval(run, "", stHold.Held[0].ApprovalHold); err != nil {
			t.Fatal(err)
		}

		// Path 6: BackoffScheduled on claimed unit3 (50 tokens).
		ins, err = e.HandOutAs(run, 1, co1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs #3 = %v, %v", ins, err)
		}
		unit3 := ins[0].Name
		if _, err := e.PromptClaim(run, unit3, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := e.Started(run, unit3, Claim{Harness: "claude", Session: "c1", Agent: "a3", Transcript: mkTranscript("u3", 35, 15)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.FailedAs(run, unit3, "temp block", FailBlocked); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Second)

		// Path 2a: RefusedData (malformed JSON submission on claimed unit4: 60 tokens).
		ins, err = e.HandOutAs(run, 1, co1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs #4 = %v, %v", ins, err)
		}
		unit4 := ins[0].Name
		if _, err := e.PromptClaim(run, unit4, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := e.Started(run, unit4, Claim{Harness: "claude", Session: "c1", Agent: "a4", Transcript: mkTranscript("u4", 40, 20)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, unit4, Submission{Output: json.RawMessage(`"not-an-object"`)}); err != nil {
			t.Fatal(err)
		}

		// Path 1: AcceptedData (!Computed) on claimed unit5 (70 tokens).
		ins, err = e.HandOutAs(run, 1, co1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs #5 = %v, %v", ins, err)
		}
		unit5 := ins[0].Name
		if _, err := e.PromptClaim(run, unit5, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := e.Started(run, unit5, Claim{Harness: "claude", Session: "c1", Agent: "a5", Transcript: mkTranscript("u5", 50, 20)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, unit5, Submission{Output: json.RawMessage(`{"Mode":"ok"}`)}); err != nil {
			t.Fatal(err)
		}

		// Path 2b: RouteOffCandidatesData on claimed routeBadStep#1 (80 tokens).
		ins, err = e.HandOutAs(run, 1, co1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs routeBad = %v, %v", ins, err)
		}
		unit6 := ins[0].Name
		if _, err := e.PromptClaim(run, unit6, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := e.Started(run, unit6, Claim{Harness: "claude", Session: "c1", Agent: "a6", Transcript: mkTranscript("u6", 55, 25)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, unit6, Submission{Output: json.RawMessage(`{"Mode":"off"}`)}); err != nil {
			t.Fatal(err)
		}

		finalSt, err := e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		if finalSt.Tokens != 0 {
			t.Fatalf("RunStatus.Tokens = %d, want 0", finalSt.Tokens)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Units) != 6 {
			t.Fatalf("len(rep.Units) = %d (%+v), want 6", len(rep.Units), rep.Units)
		}
		wantTotals := map[string]int64{
			unit1: 15,
			unit2: 40,
			unit3: 50,
			unit4: 60,
			unit5: 70,
			unit6: 80,
		}
		for name, want := range wantTotals {
			row, ok := findUnitRow(rep, name)
			if !ok || row.TotalTokens != want {
				t.Fatalf("unit %s row = %+v (ok=%v), want TotalTokens=%d", name, row, ok, want)
			}
		}
		if rep.Total.UnitCount != 6 || rep.Total.TotalTokens != 315 {
			t.Fatalf("Total = %+v, want UnitCount=6 TotalTokens=315", rep.Total)
		}
	})

	t.Run("map_late_vote_claimed_withdrawn_unclaimed_excluded_and_cancel_tree", func(t *testing.T) {
		type (
			item        struct{ Key string }
			seatStep    struct{}
			seatOK      struct{}
			seatStopped struct{}
			mapStep     struct{}
			rootOK      struct{}
			rootStopped struct{}
		)
		mkMapDef := func(name string, cancelOnFail bool) *Def {
			child := New("seat-def")
			a := NewAgent[seatStep, ans](child)
			a.n.labels = []string{"seat"}
			okTerm := NewTerminal[seatOK](child, Success)
			Yield(okTerm, func(Ctx) ans { return ans{Mode: "ok"} })
			failTerm := NewTerminal[seatStopped](child, Stopped)
			a.Spec(PromptText("seat work"), Retry[seatStep](Const(1), a.To(failTerm, "failed")).NoRecovery())
			toOK := a.To(okTerm, "ok")
			a.Route(func(ans, Ctx) Edge[seatStep] { return toOK }, toOK)

			root := New(name)
			items := []item{{Key: "k1"}, {Key: "k2"}, {Key: "k3"}, {Key: "k4"}}
			if cancelOnFail {
				items = []item{{Key: "k1"}, {Key: "k2"}}
			}
			m := NewMap[mapStep, item, string, ans](root, FromValues(items...), func(i item) string { return i.Key }, Typed[item, ans](child))
			m.n.labels = []string{"fan"}
			done := NewTerminal[rootOK](root, Success)
			stopped := NewTerminal[rootStopped](root, Stopped)
			root.OnFailure(Blocked, stopped)
			toDone := m.To(done, "done")
			toStop := m.To(stopped, "partial")
			if cancelOnFail {
				m.OnSiblingFailure(CancelSiblings)
				m.Join(AllOK(), toDone, toStop)
			} else {
				m.Join(Quorum(1), toDone, toStop)
			}
			return root
		}

		// Part A: Quorum(1) with 4 seats:
		// - k1: claimed & Done -> AcceptedData (100)
		// - k2: claimed & running at early join -> Done -> LateVoteData (200)
		// - k3: claimed & running at early join -> Failed -> claimed WithdrawnData (300)
		// - k4: handed out UNCLAIMED -> unclaimed WithdrawnData -> EXCLUDED!
		dQuorum := mkMapDef("quorum-map", false)
		stateDir := t.TempDir()
		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{dQuorum},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
			RunID:     "q-run",
		}).(*Engine)
		run, err := e.Run(dQuorum, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "cq"}
		ins, err := e.HandOutAs(run, 4, co)
		if err != nil || len(ins) != 4 {
			t.Fatalf("HandOutAs 4 = %v, %v", ins, err)
		}
		for idx, tok := range []int{100, 200, 300} {
			if _, err := e.PromptClaim(run, ins[idx].Name, ins[idx].Claim); err != nil {
				t.Fatal(err)
			}
			tr := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "q"+strconv.Itoa(idx)+".jsonl"), struct {
				id              string
				model           string
				in, cw, cr, out int
			}{in: tok})
			if err := e.Started(run, ins[idx].Name, Claim{Harness: "claude", Session: "cq", Agent: "aq" + strconv.Itoa(idx), Transcript: tr}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"Mode":"ok"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.HandOutAs(run, 0, co); err != nil {
			t.Fatal(err)
		}
		midRep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(midRep.Units) != 1 {
			t.Fatalf("midRep.Units = %+v, want only settled seat 0", midRep.Units)
		}

		if _, err := e.Done(run, ins[1].Name, Submission{Output: json.RawMessage(`{"Mode":"late"}`)}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Failed(run, ins[2].Name, "late fail"); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Units) != 3 || rep.Total.TotalTokens != 600 {
			t.Fatalf("quorum final usage = %+v, want 3 units totaling 600 tokens (unclaimed seat 3 excluded)", rep)
		}
		if _, hasUnclaimed := findUnitRow(rep, ins[3].Name); hasUnclaimed {
			t.Fatalf("unclaimed withdrawn unit %s unexpectedly present in usage_units", ins[3].Name)
		}

		// Part B: Path 7 — ChildSettledData (!Running) via CancelSiblings when sibling k1 fails while k2 is claimed & active (450 tokens).
		dCancel := mkMapDef("cancel-map", true)
		stateDir2 := t.TempDir()
		e2 := NewEngine(FileJournal(stateDir2), nil, EngineOptions{
			Defs:      []*Def{dCancel},
			StateRoot: stateDir2,
			Workspace: t.TempDir(),
			Harness:   "claude",
			RunID:     "c-run",
		}).(*Engine)
		run2, err := e2.Run(dCancel, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		insC, err := e2.HandOutAs(run2, 2, co)
		if err != nil || len(insC) != 2 {
			t.Fatalf("HandOutAs cancel = %v, %v", insC, err)
		}
		for idx, tok := range []int{150, 450} {
			if _, err := e2.PromptClaim(run2, insC[idx].Name, insC[idx].Claim); err != nil {
				t.Fatal(err)
			}
			tr := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "c"+strconv.Itoa(idx)+".jsonl"), struct {
				id              string
				model           string
				in, cw, cr, out int
			}{in: tok})
			if err := e2.Started(run2, insC[idx].Name, Claim{Harness: "claude", Session: "cq", Agent: "ac" + strconv.Itoa(idx), Transcript: tr}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e2.Failed(run2, insC[0].Name, "boom"); err != nil {
			t.Fatal(err)
		}
		if _, err := e2.HandOutAs(run2, 0, co); err != nil {
			t.Fatal(err)
		}
		rep2, err := e2.Usage(run2)
		if err != nil {
			t.Fatal(err)
		}
		rCancelled, ok := findUnitRow(rep2, insC[1].Name)
		if !ok || rCancelled.TotalTokens != 450 {
			t.Fatalf("cancelled sibling row = %+v (ok=%v), want 450 tokens", rCancelled, ok)
		}
		if rep2.Total.UnitCount != 2 || rep2.Total.TotalTokens != 600 {
			t.Fatalf("cancel-map Total = %+v, want 2 units totaling 600", rep2.Total)
		}
	})
}

func TestHeadlessLostHarvestAndDrainEndedHeadless(t *testing.T) {
	type (
		workStep    struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	d := New("headless-drain").Labels("hl")
	a := NewAgent[workStep, ans](d)
	a.n.labels = []string{"worker"}
	done := NewTerminal[doneStep](d, Success)
	stopped := NewTerminal[stoppedStep](d, Stopped)
	d.OnFailure(Blocked, stopped)
	d.OnFailure(Unavailable, stopped)
	a.Spec(PromptText("do headless work"), Retry[workStep](Const(2), a.To(stopped, "exhausted")))
	toDone := a.To(done, "ok")
	a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)
	a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

	stateDir := t.TempDir()
	p := newUsageTestHeadlessProc()
	e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "hl-drain",
		StateRoot:       stateDir,
		Workspace:       t.TempDir(),
		Harness:         "codex",
		HeadlessProcess: p,
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}).(*Engine)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "coord-hl"}

	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
	}
	sp1, err := e.Spawn(run, ins1[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
		t.Fatal(err)
	}
	if err := e.Heartbeat(run, HeartbeatTarget{Name: ins1[0].Name}, false); err != nil {
		t.Fatal(err)
	}
	stream1 := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","usage":{"input_tokens":80,"cache_creation_input_tokens":20,"output_tokens":30}}` + "\n"
	if err := os.WriteFile(p.outPath(sp1.Pid), []byte(stream1), 0o600); err != nil {
		t.Fatal(err)
	}
	p.setExited(sp1.Pid)

	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
	}
	sp2, err := e.Spawn(run, ins2[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	stream2 := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","usage":{"input_tokens":200,"cache_creation_input_tokens":40,"output_tokens":60}}` + "\n"
	sp2PollsBefore := p.statePollsFor(sp2.Pid)
	// Signal background stream flush + exit after DrainEndedHeadless observes
	// HeadlessRunning in withReadOnly (poll 1) and on the first tick of its
	// polling loop (poll 2), deterministically exercising the drain loop.
	p.finishAfterPolls(t, sp2.Pid, 2, stream2)

	e.DrainEndedHeadless(run, 2*time.Second)
	if got := p.statePollsFor(sp2.Pid) - sp2PollsBefore; got < 3 {
		t.Fatalf("DrainEndedHeadless polled sp2 State %d times, want >= 3 (withReadOnly + poll loop)", got)
	}

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	r1, ok1 := findUnitRow(rep, ins1[0].Name)
	r2, ok2 := findUnitRow(rep, ins2[0].Name)
	if !ok1 || r1.TotalTokens != 130 {
		t.Fatalf("lost headless unit row = %+v (ok=%v), want 130 tokens", r1, ok1)
	}
	if !ok2 || r2.TotalTokens != 300 {
		t.Fatalf("drained headless unit row = %+v (ok=%v), want 300 tokens", r2, ok2)
	}

	recsBefore, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	pollsBefore := p.statePolls()
	e.DrainEndedHeadless(run, 2*time.Second)
	if got := p.statePolls() - pollsBefore; got != 0 {
		t.Fatalf("idempotent DrainEndedHeadless polled State %d times, want 0", got)
	}
	recsAfter, err := ReadJournal(stateDir, run)
	if err != nil || len(recsAfter) != len(recsBefore) {
		t.Fatalf("records after second drain = %d (err=%v), want %d", len(recsAfter), err, len(recsBefore))
	}
}

type seedInstantProc struct {
	mu      sync.Mutex
	nextPid int
	stream  string
}

func (p *seedInstantProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	p.nextPid++
	pid := p.nextPid
	s := p.stream
	p.mu.Unlock()
	_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
	_ = os.WriteFile(outFile, []byte(s), 0o600)
	return pid, uint64(pid), nil
}

func (p *seedInstantProc) State(HeadlessStartedData) HeadlessState { return HeadlessExited }
func (p *seedInstantProc) Stop(HeadlessStartedData) error          { return nil }
func (p *seedInstantProc) Sandboxed() string                       { return "" }

type seedSplitProc struct {
	scout     HeadlessProcess
	rest      HeadlessProcess
	scoutDone *bool
}

func (p *seedSplitProc) pick() HeadlessProcess {
	if *p.scoutDone {
		return p.rest
	}
	return p.scout
}
func (p *seedSplitProc) Start(argv, env []string, dir, in, out, errLog, meta string) (int, uint64, error) {
	return p.pick().Start(argv, env, dir, in, out, errLog, meta)
}
func (p *seedSplitProc) State(h HeadlessStartedData) HeadlessState { return p.pick().State(h) }
func (p *seedSplitProc) Stop(h HeadlessStartedData) error          { return p.pick().Stop(h) }
func (p *seedSplitProc) Sandboxed() string                         { return p.pick().Sandboxed() }

func TestSeedSharedLabelIntersectionAndUsageFolding(t *testing.T) {
	type (
		item        struct{ Key string }
		childStep   struct{}
		childOK     struct{}
		childStop   struct{}
		mapStep     struct{}
		rootOK      struct{}
		rootStopped struct{}
		ans         struct{ OK bool }
	)

	if got := intersectSortedLabels([]string{"a", "roast", "shared"}, []string{"b", "roast", "shared"}); !slices.Equal(got, []string{"roast", "shared"}) {
		t.Fatalf("intersectSortedLabels common = %v, want [roast shared]", got)
	}
	if got := intersectSortedLabels([]string{"only-a"}, []string{"only-b"}); got != nil {
		t.Fatalf("intersectSortedLabels disjoint = %v, want nil", got)
	}

	type scoutStep struct{}
	const seedTmpl = "{{#if FORKED}}Your lane is {{lane}}.{{else}}Review lane {{lane}}.{{/if}}\n"
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "lane.tmpl.md"), []byte(seedTmpl), 0o600); err != nil {
		t.Fatal(err)
	}

	child := New("seed-child")
	ca := NewAgent[childStep, ans](child)
	ca.n.labels = []string{"shared-lbl"}
	okT := NewTerminal[childOK](child, Success)
	Yield(okT, func(Ctx) ans { return ans{OK: true} })
	stopT := NewTerminal[childStop](child, Stopped)
	ca.Spec(
		PromptTemplate("{assets}/lane.tmpl.md", Forked(), Label("lane", Bound("lane", "security"))),
		Retry[childStep](Const(1), ca.To(stopT, "exhausted")),
	)
	toOK := ca.To(okT, "ok")
	ca.Route(func(ans, Ctx) Edge[childStep] { return toOK }, toOK)
	ca.Dispatch(ModelTier(TierLight), OnFamily(FamilyNamed("claude")))
	child.Assets(assets)

	def := New("seed-usage").Labels("common-root")
	scout := NewAgent[scoutStep, ans](def)
	m := NewMap[mapStep, item, string, ans](def, FromValues(item{Key: "1"}, item{Key: "2"}), func(i item) string { return i.Key }, Typed[item, ans](child))
	m.n.labels = []string{"map-lbl"}
	done := NewTerminal[rootOK](def, Success)
	stopped := NewTerminal[rootStopped](def, Stopped)
	def.OnFailure(Blocked, stopped)
	def.OnFailure(Unavailable, stopped)
	scout.Spec(PromptText("Explore the repo."), Retry[scoutStep](Const(1), scout.To(stopped, "exhausted")))
	toMap := scout.To(m, "to-map")
	scout.Route(func(ans, Ctx) Edge[scoutStep] { return toMap }, toMap)
	scout.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
	m.Dispatch(ForkFrom(scout))
	m.Join(AllOK(), m.To(done, "done"), m.To(stopped, "partial"))
	def.Assets(assets)

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	ws := t.TempDir()

	seedStream := `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n" +
		`{"type":"system","subtype":"init","permissionMode":"dontAsk","session_id":"scout-s"}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"usage":{"input_tokens":50,"cache_creation_input_tokens":500,"output_tokens":10}}` + "\n"

	proc := &seedInstantProc{stream: seedStream}
	e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
		Defs:            []*Def{def},
		RunID:           "seed-r1",
		StateRoot:       stateDir,
		Workspace:       ws,
		Harness:         "codex",
		HandOutWindow:   10 * time.Second,
		RunDir:          func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}).(*Engine)
	e.skipForkSessionVerify = true

	run, err := e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s-seed", Program: true}
	scoutIns, err := e.HandOutAs(run, 1, co)
	if err != nil || len(scoutIns) != 1 {
		t.Fatalf("HandOutAs scout = %v, %v", scoutIns, err)
	}
	if _, err := e.SpawnWith(run, scoutIns[0].Claim, co, []string{"PATH=" + binDir}, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatalf("SpawnWith scout = %v", err)
	}
	if _, err := e.Done(run, scoutIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("Done scout = %v", err)
	}
	ins, err := e.HandOutAs(run, 2, co)
	if err != nil || len(ins) != 2 {
		t.Fatalf("HandOutAs 2 = %v, %v", ins, err)
	}
	ready, err := e.SeedShared(run, []string{ins[0].Claim, ins[1].Claim}, 2, co, []string{"PATH=" + binDir})
	if err != nil || len(ready) != 1 {
		t.Fatalf("SeedShared = %v, %v (want 1 ready seed)", ready, err)
	}

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	seedUnitName := "seed:" + ready[0]
	sRow, ok := findUnitRow(rep, seedUnitName)
	if !ok {
		t.Fatalf("missing seed row %q in %+v", seedUnitName, rep.Units)
	}
	if sRow.State != "seed" || sRow.InstanceID != "" || sRow.Harness != "claude" {
		t.Fatalf("seed row metadata = %+v", sRow)
	}
	wantSeedLabels := []string{"common-root", "map-lbl", "shared-lbl"}
	if !slices.Equal(sRow.Labels, wantSeedLabels) {
		t.Fatalf("seed row labels = %v, want %v", sRow.Labels, wantSeedLabels)
	}
	if sRow.TotalTokens <= 0 {
		t.Fatalf("seed row TotalTokens = %d, want > 0", sRow.TotalTokens)
	}
	if lbl, ok := findLabelRow(rep, "shared-lbl"); !ok || lbl.UnitCount != 1 || lbl.TotalTokens != sRow.TotalTokens {
		t.Fatalf("shared-lbl row = %+v (ok=%v), want seed counted", lbl, ok)
	}

	// Also verify timeout-stop seed harvesting: seed hangs until turnBy, Stop
	// transitions to HeadlessDraining and exits asynchronously after SeedShared's
	// first post-stop drain poll -> post-stop drain loop runs and Usage is harvested!
	stateDir2 := t.TempDir()
	scoutDone := false
	timeoutProc := newUsageTestHeadlessProc()
	e2 := NewEngine(FileJournal(stateDir2), NewAdapters(), EngineOptions{
		Defs:            []*Def{def},
		RunID:           "seed-timeout",
		StateRoot:       stateDir2,
		Workspace:       t.TempDir(),
		Harness:         "codex",
		HandOutWindow:   4 * time.Second,
		RunDir:          func(r RunID) string { return filepath.Join(stateDir2, "runs", string(r)) },
		HeadlessProcess: &seedSplitProc{scout: proc, rest: timeoutProc, scoutDone: &scoutDone},
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}).(*Engine)
	e2.skipForkSessionVerify = true
	timeoutProc.setAsyncStop(t, func(_ int, out string) {
		_ = os.MkdirAll(filepath.Dir(out), 0o755)
		_ = os.WriteFile(out, []byte(`{"type":"result","subtype":"error_during_execution","is_error":true,"usage":{"input_tokens":30,"cache_creation_input_tokens":70,"output_tokens":15}}`+"\n"), 0o600)
	})
	run2, err := e2.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	scoutIns2, err := e2.HandOutAs(run2, 1, co)
	if err != nil || len(scoutIns2) != 1 {
		t.Fatalf("HandOutAs scout2 = %v, %v", scoutIns2, err)
	}
	if _, err := e2.SpawnWith(run2, scoutIns2[0].Claim, co, []string{"PATH=" + binDir}, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatalf("SpawnWith scout2 = %v", err)
	}
	if _, err := e2.Done(run2, scoutIns2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("Done scout2 = %v", err)
	}
	scoutDone = true
	insT, err := e2.HandOutAs(run2, 2, co)
	if err != nil || len(insT) != 2 {
		t.Fatalf("HandOutAs timeout = %v, %v", insT, err)
	}
	readyT, err := e2.SeedShared(run2, []string{insT[0].Claim, insT[1].Claim}, 2, co, []string{"PATH=" + binDir})
	if err != nil || len(readyT) != 0 {
		t.Fatalf("timed-out SeedShared = %v, %v (want 0 ready seeds)", readyT, err)
	}
	if starts, stops, postStopPolls := timeoutProc.counts(); starts != 1 || stops != 1 || postStopPolls < 2 {
		t.Fatalf("timeoutProc counts = (starts=%d, stops=%d, postStopPolls=%d), want (1, 1, >=2)", starts, stops, postStopPolls)
	}
	repT, err := e2.Usage(run2)
	if err != nil {
		t.Fatal(err)
	}
	var foundSeed *UnitUsageRow
	for i := range repT.Units {
		if repT.Units[i].State == "seed" {
			foundSeed = &repT.Units[i]
			break
		}
	}
	if foundSeed == nil || foundSeed.TotalTokens != 115 {
		t.Fatalf("timed-out seed usage = %+v, want seed row with 115 tokens", repT.Units)
	}
}

func TestCoordinatorUsageDiffSupersessionRootChangeRewindProgramAndCompaction(t *testing.T) {
	type (
		step1       struct{}
		step2       struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	mkTwoStep := func(name string) *Def {
		d := New(name)
		a1 := NewAgent[step1, ans](d)
		a2 := NewAgent[step2, ans](d)
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		a1.Spec(PromptText("step 1"), Retry[step1](Const(1), a1.To(stopped, "exhausted")))
		to2 := a1.To(a2, "next")
		a1.Route(func(ans, Ctx) Edge[step1] { return to2 }, to2)
		a2.Spec(PromptText("step 2"), Retry[step2](Const(1), a2.To(stopped, "exhausted")))
		toDone := a2.To(done, "ok")
		a2.Route(func(ans, Ctx) Edge[step2] { return toDone }, toDone)
		return d
	}

	t.Run("supersession_and_degraded_root_changed", func(t *testing.T) {
		d := mkTwoStep("coord-supersede")
		stateDir := t.TempDir()
		ws := t.TempDir()
		root1 := t.TempDir()
		root2 := t.TempDir()

		s1Path := claudeCoordTranscriptPath(root1, "s1")
		writeClaudeTranscriptFile(t, s1Path, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "b1", in: 80, out: 20})

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     "coord-sup",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ins1, err := e.HandOutAs(run, 1, Coordinator{Harness: "claude", Session: "s1", Root: root1})
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs s1 = %v, %v", ins1, err)
		}
		writeClaudeTranscriptFile(t, s1Path,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "b1", in: 80, out: 20},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "r1", in: 35, out: 15},
		)
		if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		s2Root1 := claudeCoordTranscriptPath(root1, "s2")
		writeClaudeTranscriptFile(t, s2Root1, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "s2-b", in: 160, out: 40})
		ins2, err := e.HandOutAs(run, 1, Coordinator{Harness: "claude", Session: "s2", Root: root1})
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs s2 = %v, %v", ins2, err)
		}

		s2Root2 := claudeCoordTranscriptPath(root2, "s2")
		writeClaudeTranscriptFile(t, s2Root2,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "s2-b", in: 160, out: 40},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "s2-r", in: 60, out: 30},
		)
		if _, err := e.HandOutAs(run, 0, Coordinator{Harness: "claude", Session: "s2", Root: root2}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		cRow, ok := findUnitRow(rep, "coordinator")
		if !ok {
			t.Fatalf("missing coordinator row in %+v", rep.Units)
		}
		if cRow.TotalTokens != 140 || cRow.Partial || !slices.Equal(cRow.Labels, []string{"coordinator"}) {
			t.Fatalf("coordinator row = %+v, want TotalTokens=140 Partial=false Labels=[coordinator]", cRow)
		}
	})

	t.Run("program_driver_suppresses_outer_shell_transcript", func(t *testing.T) {
		d := mkTwoStep("coord-program")
		stateDir := t.TempDir()
		ws := t.TempDir()
		outerRoot := t.TempDir()
		writeClaudeTranscriptFile(t, claudeCoordTranscriptPath(outerRoot, "outer-sess"), struct {
			id              string
			model           string
			in, cw, cr, out int
		}{in: 5000, out: 1000})

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     "coord-prog",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "outer-sess", Root: outerRoot, Program: true}
		for range 2 {
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs = %v, %v", ins, err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 10}); err != nil {
				t.Fatal(err)
			}
		}

		e2 := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
		}).(*Engine)
		rep, err := e2.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, hasCoord := findUnitRow(rep, "coordinator"); hasCoord {
			t.Fatalf("Program:true unexpectedly produced a coordinator row: %+v", rep.Units)
		}
	})

	t.Run("rewind_clears_unfinalized_prerewind_coordinator_baseline_and_compaction_clamps", func(t *testing.T) {
		d := mkTwoStep("coord-rewind")
		st := &runState{def: d, insts: map[string]*instance{}}
		st.initIndex()
		t0 := time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC)

		mustApply := func(seq int64, kind JournalKind, data any) {
			t.Helper()
			raw, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.apply(JournalRecord{Seq: seq, Run: "rw-1", Kind: kind, DefHash: d.Hash(), At: t0.Add(time.Duration(seq) * time.Second), Data: raw}); err != nil {
				t.Fatal(err)
			}
		}

		mustApply(1, JournalRunStarted, RunStartedData{Def: d.name, Version: 1, Harness: "pi"})
		mustApply(2, JournalCoordinator, CoordinatorData{
			Harness:  "pi",
			Session:  "s-fin",
			Root:     "/r",
			Baseline: &CoordinatorUsageSnapshot{Harness: "pi", Session: "s-fin", Root: "/r", Known: true, Usage: harness.Usage{InputTokens: 10, TotalTokens: 10, CostUSD: 0.01, CostReported: true}},
		})
		mustApply(3, JournalCoordinator, CoordinatorData{
			Harness:   "pi",
			Session:   "s-stale",
			Root:      "/r",
			Baseline:  &CoordinatorUsageSnapshot{Harness: "pi", Session: "s-stale", Root: "/r", Known: true, Usage: harness.Usage{InputTokens: 9000, TotalTokens: 9000, CostUSD: 9.00, CostReported: true}},
			PrevFinal: &CoordinatorUsageSnapshot{Harness: "pi", Session: "s-fin", Root: "/r", Known: true, Usage: harness.Usage{InputTokens: 30, TotalTokens: 30, CostUSD: 0.05, CostReported: true}},
		})

		midRep := st.usageReport("rw-1", "", nil, nil)
		cMid, ok := findUnitRow(midRep, "coordinator")
		if !ok || cMid.TotalTokens != 20 || !cMid.CostReported || cMid.Partial {
			t.Fatalf("mid-run coordinator row = %+v (ok=%v), want finalized s-fin delta 20 only", cMid, ok)
		}

		mustApply(4, JournalRewound, RewoundData{Seq: 3, State: "step1"})
		if slices.ContainsFunc(st.coordSpans, func(sp coordUsageSpan) bool { return sp.Session == "s-stale" }) || st.activeCoordSpan != 0 {
			t.Fatalf("unfinalized pre-rewind session s-stale was not cleared on *RewoundData: spans=%+v active=%d", st.coordSpans, st.activeCoordSpan)
		}
		if !slices.ContainsFunc(st.coordSpans, func(sp coordUsageSpan) bool { return sp.Session == "s-fin" && sp.FinalKnown }) {
			t.Fatalf("finalized session s-fin should survive *RewoundData: spans=%+v", st.coordSpans)
		}

		mustApply(5, JournalCoordinator, CoordinatorData{
			Harness:  "pi",
			Session:  "s-compact",
			Root:     "/r",
			Baseline: &CoordinatorUsageSnapshot{Harness: "pi", Session: "s-compact", Root: "/r", Known: true, Usage: harness.Usage{InputTokens: 500, OutputTokens: 100, TotalTokens: 600, CostUSD: 0.50, CostReported: true}},
		})
		mustApply(6, JournalRunEnded, RunEndedData{
			Terminal: "doneStep",
			Outcome:  Success,
			CoordinatorFinal: &CoordinatorUsageSnapshot{
				Harness: "pi",
				Session: "s-compact",
				Root:    "/r",
				Known:   true,
				Usage:   harness.Usage{InputTokens: 200, OutputTokens: 150, TotalTokens: 350, CostUSD: 0.20, CostReported: true},
			},
		})
		endRep := st.usageReport("rw-1", "", nil, nil)
		cEnd, ok := findUnitRow(endRep, "coordinator")
		if !ok || !cEnd.Partial || !endRep.CoordinatorPartial || cEnd.CostReported || cEnd.CostUSD != 0 {
			t.Fatalf("compacted coordinator row = %+v (CoordinatorPartial=%v), want Partial=true CostReported=false CostUSD=0", cEnd, endRep.CoordinatorPartial)
		}
		if cEnd.InputTokens != 20 || cEnd.OutputTokens != 50 {
			t.Fatalf("compacted coordinator tokens = (in=%d, out=%d), want (20, 50)", cEnd.InputTokens, cEnd.OutputTokens)
		}
	})

	t.Run("missing_final_does_not_set_partial_and_fanout_dedups_coordinators", func(t *testing.T) {
		d := mkTwoStep("coord-missing-final")
		st := &runState{def: d, insts: map[string]*instance{}}
		st.initIndex()
		t0 := time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)

		raw1, _ := json.Marshal(RunStartedData{Def: d.name, Version: 1, Harness: "claude"})
		_ = st.apply(JournalRecord{Seq: 1, Run: "mf-1", Kind: JournalRunStarted, DefHash: d.Hash(), At: t0, Data: raw1})
		c1 := CoordinatorData{
			Harness:  "claude",
			Session:  "s-del",
			Root:     "/gone",
			Baseline: &CoordinatorUsageSnapshot{Harness: "claude", Session: "s-del", Root: "/gone", Known: true, Usage: harness.Usage{InputTokens: 100, TotalTokens: 100}},
		}
		raw2, _ := json.Marshal(c1)
		_ = st.apply(JournalRecord{Seq: 2, Run: "mf-1", Kind: JournalCoordinator, DefHash: d.Hash(), At: t0.Add(time.Second), Data: raw2})
		raw3, _ := json.Marshal(RunEndedData{Terminal: "doneStep", Outcome: Success})
		_ = st.apply(JournalRecord{Seq: 3, Run: "mf-1", Kind: JournalRunEnded, DefHash: d.Hash(), At: t0.Add(2 * time.Second), Data: raw3})

		rep := st.usageReport("mf-1", "", nil, nil)
		cRow, ok := findUnitRow(rep, "coordinator")
		if !ok || cRow.Partial || rep.CoordinatorPartial || cRow.CostReported || cRow.TotalTokens != 0 {
			t.Fatalf("missing-final coordinator row = %+v (CoordinatorPartial=%v), want TotalTokens=0 Partial=false CostReported=false", cRow, rep.CoordinatorPartial)
		}

		fRoot := t.TempDir()
		writeClaudeTranscriptFile(t, claudeCoordTranscriptPath(fRoot, "s-fan"), struct {
			id              string
			model           string
			in, cw, cr, out int
		}{in: 40, out: 10})
		recA, _ := json.Marshal(CoordinatorData{
			Harness:  "claude",
			Session:  "s-fan",
			Root:     fRoot,
			Baseline: &CoordinatorUsageSnapshot{Harness: "claude", Session: "s-fan", Root: fRoot, Known: true},
		})
		recB, _ := json.Marshal(CoordinatorData{
			Harness:      "claude",
			Session:      "s-fan",
			Root:         fRoot,
			SegmentStart: 5,
			Models:       &SegmentModels{From: ModelsFromCarried},
		})
		var fr fanoutResult
		collectFanoutEvidence(&fr, []JournalRecord{
			{Seq: 2, Kind: JournalCoordinator, Data: recA},
			{Seq: 6, Kind: JournalCoordinator, Data: recB},
		}, 1, "super")
		if fr.CoordinatorTokens == nil || *fr.CoordinatorTokens != 50 {
			t.Fatalf("collectFanoutEvidence CoordinatorTokens = %v, want 50 (deduplicated once, not 100)", fr.CoordinatorTokens)
		}
	})
}

func TestSQLiteUsageTablesSelfHealingSandboxedRunEndedLegacyFallbackAndImmutableFastPath(t *testing.T) {
	type (
		step1       struct{}
		step2       struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	d := New("sqlite-usage-e2e")
	a1 := NewAgent[step1, ans](d)
	a2 := NewAgent[step2, ans](d)
	a2.n.labels = []string{"verify", "worker"}
	done := NewTerminal[doneStep](d, Success)
	stopped := NewTerminal[stoppedStep](d, Stopped)
	d.OnFailure(Blocked, stopped)
	a1.Spec(PromptText("step 1"), Retry[step1](Const(1), a1.To(stopped, "exhausted")))
	to2 := a1.To(a2, "next")
	a1.Route(func(ans, Ctx) Edge[step1] { return to2 }, to2)
	a2.Spec(PromptText("step 2"), Retry[step2](Const(1), a2.To(stopped, "exhausted")))
	toDone := a2.To(done, "ok")
	a2.Route(func(ans, Ctx) Edge[step2] { return toDone }, toDone)

	stateDir := t.TempDir()
	ws := t.TempDir()
	coordRoot := t.TempDir()
	coordPath := claudeCoordTranscriptPath(coordRoot, "coord-sq")
	writeClaudeTranscriptFile(t, coordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "c0", in: 75, out: 25})

	e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
		Defs:      []*Def{d},
		StateRoot: stateDir,
		Workspace: ws,
		Harness:   "claude",
		RunID:     "sq-usage-1",
	}).(*Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: "coord-sq", Root: coordRoot}
	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
	}
	if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
		t.Fatal(err)
	}
	u1Tr := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "u1.jsonl"), struct {
		id              string
		model           string
		in, cw, cr, out int
	}{in: 30, out: 10})
	if err := e.Started(run, ins1[0].Name, Claim{Harness: "claude", Session: "coord-sq", Agent: "ag1", Transcript: u1Tr}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	writeClaudeTranscriptFile(t, coordPath,
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "c0", in: 75, out: 25},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "c1", in: 45, out: 15},
	)
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
	}

	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")

	checkMidDB := func() {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var countCoord int
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE unit_name = 'coordinator'`).Scan(&countCoord); err != nil {
			t.Fatal(err)
		}
		if countCoord != 0 {
			t.Fatalf("mid-run usage_units has %d coordinator rows, want 0", countCoord)
		}
		var labelsJSON string
		var tot int64
		if err := db.QueryRow(`SELECT labels_json, total_tokens FROM usage_units WHERE unit_name = ?`, ins1[0].Name).Scan(&labelsJSON, &tot); err != nil {
			t.Fatal(err)
		}
		if labelsJSON != "[]" || tot != 40 {
			t.Fatalf("unlabeled unit SQL row = (labels_json=%q, total_tokens=%d), want (\"[]\", 40)", labelsJSON, tot)
		}
	}
	checkMidDB()

	liveRep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if cLive, ok := findUnitRow(liveRep, "coordinator"); !ok || cLive.TotalTokens != 60 {
		t.Fatalf("live mid-run Engine.Usage coordinator = %+v (ok=%v), want 60", cLive, ok)
	}
	checkMidDB()

	if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
		t.Fatal(err)
	}
	u2Tr := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "u2.jsonl"), struct {
		id              string
		model           string
		in, cw, cr, out int
	}{in: 60, out: 20})
	if err := e.Started(run, ins2[0].Name, Claim{Harness: "claude", Session: "coord-sq", Agent: "ag2", Transcript: u2Tr}); err != nil {
		t.Fatal(err)
	}
	hiddenPath := coordPath + ".hidden"
	if err := os.Rename(coordPath, hiddenPath); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	// While the coordinator transcript remains unreadable after RunEnded,
	// Engine.Usage keeps usage_complete unsealed (0) so a later un-sandboxed
	// read still self-heals run.db.
	if _, err := e.Usage(run); err != nil {
		t.Fatal(err)
	}
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var unsealedComp int
		if err := db.QueryRow(`SELECT usage_complete FROM store_meta WHERE id = 1`).Scan(&unsealedComp); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
		if unsealedComp != 0 {
			t.Fatalf("usage_complete while ended coordinator transcript unreadable = %d, want 0", unsealedComp)
		}
	}
	if err := os.Rename(hiddenPath, coordPath); err != nil {
		t.Fatal(err)
	}
	writeClaudeTranscriptFile(t, coordPath,
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "c0", in: 75, out: 25},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "c1", in: 45, out: 15},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "c2", in: 35, out: 15},
	)

	eventsBefore, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}

	finalRep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	cFinal, ok := findUnitRow(finalRep, "coordinator")
	if !ok || cFinal.TotalTokens != 110 || cFinal.Partial {
		t.Fatalf("sandbox-healed coordinator row = %+v (ok=%v), want TotalTokens=110 Partial=false", cFinal, ok)
	}
	if finalRep.Total.UnitCount != 3 || finalRep.Total.TotalTokens != 230 {
		t.Fatalf("final Total = %+v, want 3 units totaling 230 (40 + 80 + 110)", finalRep.Total)
	}

	eventsAfter, err := ReadJournal(stateDir, run)
	if err != nil || len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("events count changed after Usage self-heal: got %d, want %d", len(eventsAfter), len(eventsBefore))
	}

	verifySQLTables := func(wantCacheVer int) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		var cacheVer int
		var cachedSeq int64
		var usageSeq int64
		var usageComplete int
		if err := db.QueryRow(`SELECT cache_schema_version, cached_seq, usage_seq, usage_complete FROM store_meta WHERE id = 1`).Scan(&cacheVer, &cachedSeq, &usageSeq, &usageComplete); err != nil {
			t.Fatal(err)
		}
		if cacheVer != wantCacheVer || usageSeq != cachedSeq || usageComplete != 1 {
			t.Fatalf("store_meta = (cacheVer=%d, cachedSeq=%d, usageSeq=%d, usageComplete=%d), want cacheVer=%d", cacheVer, cachedSeq, usageSeq, usageComplete, wantCacheVer)
		}

		var unitRows int
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE run_id = ?`, string(run)).Scan(&unitRows); err != nil {
			t.Fatal(err)
		}
		if unitRows != 3 {
			t.Fatalf("usage_units count = %d, want 3", unitRows)
		}

		rows, err := db.Query(`SELECT label, is_total, ord, unit_count, total_tokens, cost_reported FROM usage_by_label WHERE run_id = ? ORDER BY ord ASC`, string(run))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		type sqlLabelRow struct {
			label        string
			isTotal, ord int
			units        int
			tokens       int64
			costRep      int
		}
		var got []sqlLabelRow
		for rows.Next() {
			var r sqlLabelRow
			if err := rows.Scan(&r.label, &r.isTotal, &r.ord, &r.units, &r.tokens, &r.costRep); err != nil {
				t.Fatal(err)
			}
			got = append(got, r)
		}
		want := []sqlLabelRow{
			{label: "coordinator", isTotal: 0, ord: 0, units: 1, tokens: 110, costRep: 0},
			{label: "verify", isTotal: 0, ord: 1, units: 1, tokens: 80, costRep: 0},
			{label: "worker", isTotal: 0, ord: 2, units: 1, tokens: 80, costRep: 0},
			{label: "TOTAL", isTotal: 1, ord: 3, units: 3, tokens: 230, costRep: 0},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("usage_by_label rows =\n  %+v\nwant\n  %+v", got, want)
		}
	}
	verifySQLTables(sqliteCacheVersion)

	// Partial-schema self-healing: usage_units and usage_by_label exist (empty),
	// while store_meta lacks usage_seq / usage_complete entirely (exercising
	// usageMaterializedSeq's !hasCol branch and sqliteInitSchema's ALTER TABLE).
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`
			DELETE FROM usage_units;
			DELETE FROM usage_by_label;
			CREATE TABLE store_meta_v1 (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				format_version INTEGER NOT NULL,
				cache_schema_version INTEGER NOT NULL DEFAULT 0,
				def_hash TEXT NOT NULL DEFAULT '',
				roots_workspace TEXT NOT NULL DEFAULT '',
				roots_state TEXT NOT NULL DEFAULT '',
				cached_seq INTEGER NOT NULL DEFAULT 0,
				first_rec BLOB,
				run_meta BLOB
			);
			INSERT INTO store_meta_v1 (id, format_version, cache_schema_version, def_hash, roots_workspace, roots_state, cached_seq, first_rec, run_meta)
			SELECT id, format_version, cache_schema_version, def_hash, roots_workspace, roots_state, cached_seq, first_rec, run_meta FROM store_meta;
			DROP TABLE store_meta;
			ALTER TABLE store_meta_v1 RENAME TO store_meta;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
	}

	eFresh := NewEngine(FileJournal(stateDir), nil, EngineOptions{
		Defs:      []*Def{d},
		StateRoot: stateDir,
		Workspace: ws,
		Harness:   "claude",
	}).(*Engine)
	if _, err := eFresh.Usage(run); err != nil {
		t.Fatal(err)
	}
	verifySQLTables(sqliteCacheVersion)

	// True v1 pre-upgrade run.db self-healing: v1 store_meta schema (no usage_seq
	// column, cache_schema_version = 1 so sqliteLoadCache discards the v1 cache
	// and replays events), no usage_units or usage_by_label tables, and legacy
	// events stripped of all v2 UnitUsage / CoordinatorUsageSnapshot fields.
	{
		v1Run := RunID("sq-usage-v1")
		v1DBPath := filepath.Join(stateDir, "runs", string(v1Run), "run.db")
		if err := os.MkdirAll(filepath.Dir(v1DBPath), 0o755); err != nil {
			t.Fatal(err)
		}
		v1Events := make([]JournalRecord, 0, len(eventsBefore)+1)
		for _, rec := range eventsBefore {
			rec.Run = v1Run
			switch rec.Kind {
			case JournalCoordinator:
				var cd CoordinatorData
				if err := json.Unmarshal(rec.Data, &cd); err != nil {
					t.Fatal(err)
				}
				cd.Baseline = nil
				cd.PrevFinal = nil
				cd.Program = false
				raw, err := json.Marshal(cd)
				if err != nil {
					t.Fatal(err)
				}
				rec.Data = raw
			case JournalHandedOut:
				var hd HandedOutData
				if err := json.Unmarshal(rec.Data, &hd); err != nil {
					t.Fatal(err)
				}
				if hd.Name == ins2[0].Name {
					hd.Spawn = &HandOutSpawn{Model: "legacy-sonnet"}
				}
				raw, err := json.Marshal(hd)
				if err != nil {
					t.Fatal(err)
				}
				rec.Data = raw
			case JournalAttemptStarted:
				var asd AttemptStartedData
				if err := json.Unmarshal(rec.Data, &asd); err != nil {
					t.Fatal(err)
				}
				asd.Transcript = ""
				raw, err := json.Marshal(asd)
				if err != nil {
					t.Fatal(err)
				}
				rec.Data = raw
			case JournalSubmitted:
				var sd SubmittedData
				if err := json.Unmarshal(rec.Data, &sd); err != nil {
					t.Fatal(err)
				}
				if rec.State == "step1" {
					sd.Tokens = 40
				} else {
					sd.Tokens = 0
				}
				raw, err := json.Marshal(sd)
				if err != nil {
					t.Fatal(err)
				}
				rec.Data = raw
			case JournalAccepted:
				var ad AcceptedData
				if err := json.Unmarshal(rec.Data, &ad); err != nil {
					t.Fatal(err)
				}
				ad.UnitUsage = nil
				raw, err := json.Marshal(ad)
				if err != nil {
					t.Fatal(err)
				}
				rec.Data = raw
			case JournalRunEnded:
				var red RunEndedData
				if err := json.Unmarshal(rec.Data, &red); err != nil {
					t.Fatal(err)
				}
				red.CoordinatorFinal = nil
				raw, err := json.Marshal(red)
				if err != nil {
					t.Fatal(err)
				}
				rec.Data = raw
			}
			v1Events = append(v1Events, rec)
		}
		metaAttachRaw, err := json.Marshal(MetadataAttachedData{
			Name:   ins2[0].Name,
			State:  "done",
			Late:   true,
			Tokens: 123,
		})
		if err != nil {
			t.Fatal(err)
		}
		lastRec := v1Events[len(v1Events)-1]
		v1Events = append(v1Events, JournalRecord{
			Seq:     lastRec.Seq + 1,
			Kind:    JournalMetadataAttached,
			Run:     v1Run,
			State:   "step2",
			Attempt: 1,
			DefHash: d.Hash(),
			At:      lastRec.At.Add(time.Second),
			Data:    metaAttachRaw,
		})
		v1LastSeq := v1Events[len(v1Events)-1].Seq
		v1FirstRaw, err := json.Marshal(v1Events[0])
		if err != nil {
			t.Fatal(err)
		}

		v1DB, err := sql.Open("sqlite", v1DBPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v1DB.Exec(`
			CREATE TABLE store_meta (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				format_version INTEGER NOT NULL,
				cache_schema_version INTEGER NOT NULL DEFAULT 0,
				def_hash TEXT NOT NULL DEFAULT '',
				roots_workspace TEXT NOT NULL DEFAULT '',
				roots_state TEXT NOT NULL DEFAULT '',
				cached_seq INTEGER NOT NULL DEFAULT 0,
				first_rec BLOB,
				run_meta BLOB
			);
			CREATE TABLE events (
				seq INTEGER PRIMARY KEY,
				kind INTEGER NOT NULL,
				run_id TEXT NOT NULL,
				instance_id TEXT NOT NULL,
				state TEXT NOT NULL,
				attempt INTEGER NOT NULL,
				class INTEGER NOT NULL,
				def_hash TEXT NOT NULL,
				at TEXT NOT NULL,
				relative_paths INTEGER NOT NULL,
				roots_workspace TEXT NOT NULL DEFAULT '',
				roots_state TEXT NOT NULL DEFAULT '',
				data BLOB NOT NULL,
				effect_key TEXT NOT NULL DEFAULT '',
				effect_legacy_key TEXT NOT NULL DEFAULT '',
				effect_intent INTEGER NOT NULL DEFAULT 0
			);
			CREATE INDEX idx_events_kind_seq ON events(kind, seq);
			CREATE INDEX idx_events_instance_seq ON events(instance_id, seq);
			CREATE INDEX idx_events_effect_key ON events(effect_key, seq) WHERE effect_key != '';
			CREATE INDEX idx_events_effect_intent ON events(effect_intent, seq) WHERE effect_intent != 0;
			CREATE TABLE instances (
				id TEXT PRIMARY KEY,
				ord INTEGER NOT NULL,
				settled INTEGER NOT NULL,
				phase TEXT NOT NULL,
				blob BLOB NOT NULL
			);
		`); err != nil {
			v1DB.Close()
			t.Fatal(err)
		}
		for _, rec := range v1Events {
			if err := sqliteInsertEvent(v1DB, rec); err != nil {
				v1DB.Close()
				t.Fatal(err)
			}
		}
		if _, err := v1DB.Exec(`INSERT INTO store_meta (
			id, format_version, cache_schema_version, def_hash, roots_workspace, roots_state, cached_seq, first_rec, run_meta
		) VALUES (1, ?, 1, ?, '', '', ?, ?, ?)`,
			sqliteFormatVersion, d.Hash(), v1LastSeq, v1FirstRaw, []byte(`{"Ended":true}`),
		); err != nil {
			v1DB.Close()
			t.Fatal(err)
		}
		storeMetaHasColumn := func(db *sql.DB, want string) bool {
			t.Helper()
			rows, err := db.Query(`PRAGMA table_info(store_meta)`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var cid, notnull, pk int
				var name, ctype string
				var dflt sql.NullString
				if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
					t.Fatal(err)
				}
				if name == want {
					return true
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return false
		}
		if storeMetaHasColumn(v1DB, "usage_seq") {
			v1DB.Close()
			t.Fatalf("v1 fixture store_meta unexpectedly has usage_seq column before upgrade")
		}
		var v1UsageTablesBefore int
		if err := v1DB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('usage_units', 'usage_by_label')`).Scan(&v1UsageTablesBefore); err != nil || v1UsageTablesBefore != 0 {
			v1DB.Close()
			t.Fatalf("v1 fixture usage table count before upgrade = (%d, %v), want (0, nil)", v1UsageTablesBefore, err)
		}
		v1DB.Close()

		v1Rep, err := eFresh.Usage(v1Run)
		if err != nil {
			t.Fatal(err)
		}
		v1U1, okU1 := findUnitRow(v1Rep, ins1[0].Name)
		v1U2, okU2 := findUnitRow(v1Rep, ins2[0].Name)
		v1Coord, okCoord := findUnitRow(v1Rep, "coordinator")
		if !okU1 || v1U1.TotalTokens != 40 || len(v1U1.Labels) != 0 || v1U1.CostReported {
			t.Fatalf("v1 legacy unit 1 row = %+v (ok=%v), want 40 tokens unlabeled", v1U1, okU1)
		}
		if !okU2 || v1U2.TotalTokens != 123 || v1U2.Model != "legacy-sonnet" || !slices.Equal(v1U2.Labels, []string{"verify", "worker"}) || v1U2.CostReported {
			t.Fatalf("v1 legacy unit 2 row = %+v (ok=%v), want 123 tokens model legacy-sonnet labels [verify worker]", v1U2, okU2)
		}
		if okCoord {
			t.Fatalf("v1 legacy report with BaselineKnown=false unexpectedly attributed coordinator row: %+v", v1Coord)
		}
		if !v1Rep.CoordinatorPartial {
			t.Fatalf("v1 legacy report with BaselineKnown=false and non-zero final transcript should set CoordinatorPartial=true")
		}
		if v1Rep.Total.UnitCount != 2 || v1Rep.Total.TotalTokens != 163 {
			t.Fatalf("v1 legacy Total = %+v, want 2 units totaling 163 (excluding unattributable coordinator history)", v1Rep.Total)
		}

		v1EventsAfter, err := ReadJournal(stateDir, v1Run)
		if err != nil || len(v1EventsAfter) != len(v1Events) {
			t.Fatalf("v1 events after self-heal = %d (err=%v), want %d", len(v1EventsAfter), err, len(v1Events))
		}

		v1CheckDB, err := sql.Open("sqlite", v1DBPath)
		if err != nil {
			t.Fatal(err)
		}
		if !storeMetaHasColumn(v1CheckDB, "usage_seq") || !storeMetaHasColumn(v1CheckDB, "usage_complete") {
			v1CheckDB.Close()
			t.Fatalf("v1 store_meta missing usage_seq or usage_complete column after self-heal")
		}
		var v1CacheVer, v1UsageComplete int
		var v1UsageSeq int64
		if err := v1CheckDB.QueryRow(`SELECT cache_schema_version, usage_seq, usage_complete FROM store_meta WHERE id = 1`).Scan(&v1CacheVer, &v1UsageSeq, &v1UsageComplete); err != nil {
			v1CheckDB.Close()
			t.Fatal(err)
		}
		if v1CacheVer != 1 || v1UsageSeq != v1LastSeq || v1UsageComplete != 1 {
			v1CheckDB.Close()
			t.Fatalf("v1 store_meta after self-heal = (cacheVer=%d, usageSeq=%d, usageComplete=%d), want (1, %d, 1)", v1CacheVer, v1UsageSeq, v1UsageComplete, v1LastSeq)
		}
		var v1Model, v1LabelsJSON string
		var v1Tokens, v1TotalTokens int64
		if err := v1CheckDB.QueryRow(`SELECT model, labels_json, total_tokens FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(v1Run), ins2[0].Name).Scan(&v1Model, &v1LabelsJSON, &v1Tokens); err != nil {
			v1CheckDB.Close()
			t.Fatal(err)
		}
		if v1Model != "legacy-sonnet" || v1LabelsJSON != `["verify","worker"]` || v1Tokens != 123 {
			v1CheckDB.Close()
			t.Fatalf("v1 usage_units unit 2 = (model=%q, labels=%q, tokens=%d)", v1Model, v1LabelsJSON, v1Tokens)
		}
		if err := v1CheckDB.QueryRow(`SELECT total_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(v1Run)).Scan(&v1TotalTokens); err != nil || v1TotalTokens != 163 {
			v1CheckDB.Close()
			t.Fatalf("v1 usage_by_label TOTAL = (%d, %v), want (163, nil)", v1TotalTokens, err)
		}
		v1CheckDB.Close()
	}

	// Fast-path zero-lock / zero-write immutable=1 check while run lock is held concurrently.
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = db.Exec(`PRAGMA journal_mode = DELETE;`)
		db.Close()
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
	}
	fi1, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	hdr1, okHdr1 := sqliteFileHeader(dbPath)
	if !okHdr1 {
		t.Fatal("failed reading sqlite header before fast-path Usage")
	}

	unlock, err := eFresh.j.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	fastRep, err := eFresh.Usage(run)
	unlock()
	if err != nil || fastRep.Total.TotalTokens != 230 {
		t.Fatalf("fast-path Usage while locked = %+v, %v", fastRep.Total, err)
	}
	fi2, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	hdr2, okHdr2 := sqliteFileHeader(dbPath)
	if !okHdr2 || hdr1 != hdr2 || !fi1.ModTime().Equal(fi2.ModTime()) || fi1.Size() != fi2.Size() {
		t.Fatalf("fast-path Usage modified run.db (size %d->%d, mtime %v->%v, hdrEqual=%v)", fi1.Size(), fi2.Size(), fi1.ModTime(), fi2.ModTime(), hdr1 == hdr2)
	}
	if _, walErr := os.Stat(dbPath + "-wal"); !os.IsNotExist(walErr) {
		t.Fatalf("fast-path Usage created run.db-wal sidecar: %v", walErr)
	}

	// Legacy journal fold fallback (records without UnitUsage synthesize rows from st.names, labels, spawn model, and unitTokens).
	stLegacy := &runState{def: d, insts: map[string]*instance{}}
	stLegacy.initIndex()
	t0 := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)
	applyLegacy := func(seq int64, kind JournalKind, state string, data any) {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := stLegacy.apply(JournalRecord{Seq: seq, Run: "leg-1", Kind: kind, State: state, Attempt: 1, DefHash: d.Hash(), At: t0.Add(time.Duration(seq) * time.Second), Data: raw}); err != nil {
			t.Fatal(err)
		}
	}
	applyLegacy(1, JournalRunStarted, "", RunStartedData{Def: d.name, Version: 1, Harness: "claude"})
	applyLegacy(2, JournalTransition, "step1", TransitionData{To: "step2"})
	applyLegacy(3, JournalInstructionIssued, "step2", InstructionIssuedData{Token: "t1", Dispatch: DispatchHints{Model: "legacy-opus"}})
	applyLegacy(4, JournalHandedOut, "step2", HandedOutData{Name: "step2#1", Token: "t1", Harness: "claude", Claim: "cl1", Spawn: &HandOutSpawn{Model: "legacy-sonnet"}})
	applyLegacy(5, JournalAttemptStarted, "step2", AttemptStartedData{Name: "step2#1", Harness: "claude", Session: "s1", Agent: "a1"})
	applyLegacy(6, JournalSubmitted, "step2", SubmittedData{Token: "t1", Output: json.RawMessage(`{"OK":true}`)})
	applyLegacy(7, JournalAccepted, "step2", AcceptedData{Output: json.RawMessage(`{"OK":true}`), Plan: EdgePlan{}})
	applyLegacy(8, JournalMetadataAttached, "step2", MetadataAttachedData{Name: "step2#1", State: "done", Late: true, Tokens: 123})
	legRep := stLegacy.usageReport("leg-1", "", nil, nil)
	legRow, ok := findUnitRow(legRep, "step2#1")
	if !ok || legRow.TotalTokens != 123 || legRow.Model != "legacy-sonnet" || legRow.CostReported || !slices.Equal(legRow.Labels, []string{"verify", "worker"}) {
		t.Fatalf("legacy synthesized unit row = %+v (ok=%v)", legRow, ok)
	}
}

func TestUsageAndDrainPerCallLockDeadlinesNeverRaceOrPoisonEngine(t *testing.T) {
	type (
		workStep    struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	mkDef := func(name string, headless bool) *Def {
		d := New(name).Labels("dl")
		a := NewAgent[workStep, ans](d)
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("do work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)
		if headless {
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		}
		return d
	}

	t.Run("concurrent_usage_does_not_shrink_other_run_lock_deadline", func(t *testing.T) {
		d := mkDef("lock-dl-isolation", false)
		stateDir := t.TempDir()
		ws := t.TempDir()
		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
		}).(*Engine)

		run1, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "c-dl"}
		ins1, err := e.HandOutAs(run1, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs run1 = %v, %v", ins1, err)
		}
		if _, err := e.PromptClaim(run1, ins1[0].Name, ins1[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run1, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 25}); err != nil {
			t.Fatal(err)
		}
		// Force run1 to need SQLite usage table materialization so e.Usage(run1)
		// enters ensureSQLiteUsageMaterialized's 200ms per-call lockUntil path.
		db1Path := filepath.Join(stateDir, "runs", string(run1), "run.db")
		db1, err := sql.Open("sqlite", db1Path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db1.Exec(`UPDATE store_meta SET usage_seq = 0, usage_complete = 0 WHERE id = 1`); err != nil {
			db1.Close()
			t.Fatal(err)
		}
		db1.Close()

		run2, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		unlock1, err := FileJournal(stateDir).Lock(run1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if unlock1 != nil {
				unlock1()
			}
		}()
		unlock2, err := FileJournal(stateDir).Lock(run2)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if unlock2 != nil {
				unlock2()
			}
		}()

		var wg sync.WaitGroup
		var handOutIns []Instruction
		var handOutErr error
		usageStarted := make(chan struct{})

		wg.Add(1)
		go func() {
			defer wg.Done()
			close(usageStarted)
			for range 2 {
				if _, uerr := e.Usage(run1); uerr != nil {
					t.Errorf("concurrent Usage(run1) error = %v", uerr)
				}
			}
		}()

		<-usageStarted
		wg.Add(1)
		go func() {
			defer wg.Done()
			handOutIns, handOutErr = e.HandOutAs(run2, 1, co)
		}()

		time.Sleep(350 * time.Millisecond)
		u2 := unlock2
		unlock2 = nil
		u2()
		u1 := unlock1
		unlock1 = nil
		u1()
		wg.Wait()

		if handOutErr != nil || len(handOutIns) != 1 {
			t.Fatalf("HandOutAs(run2) under 350ms lock = (%v, %v), want 1 instruction without spurious 200ms ErrRunLocked", handOutIns, handOutErr)
		}
		if got := lockDeadline(e.j); !got.IsZero() {
			t.Fatalf("lockDeadline(e.j) = %v, want zero", got)
		}
	})

	t.Run("out_of_lifo_drain_and_usage_never_poison_engine_lock_deadline", func(t *testing.T) {
		d := mkDef("lock-dl-lifo", true)
		stateDir := t.TempDir()
		ws := t.TempDir()
		p := newUsageTestHeadlessProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run1, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c-lifo"}
		ins1, err := e.HandOutAs(run1, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs run1 = %v, %v", ins1, err)
		}
		sp, err := e.Spawn(run1, ins1[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run1, ins1[0].Name, ins1[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run1, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		stream := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","usage":{"input_tokens":50,"output_tokens":20}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(stream), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setExited(sp.Pid)

		db1Path := filepath.Join(stateDir, "runs", string(run1), "run.db")
		db1, err := sql.Open("sqlite", db1Path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db1.Exec(`UPDATE store_meta SET usage_seq = 0, usage_complete = 0 WHERE id = 1`); err != nil {
			db1.Close()
			t.Fatal(err)
		}
		db1.Close()

		// Hold run1's lock for 90ms so DrainEndedHeadless (until ~T+1s) and
		// Usage (until ~T+200ms) overlap on lockUntil; releasing at 90ms lets
		// whichever queued first finish before the other (out-of-LIFO unwind).
		unlockHold, err := FileJournal(stateDir).Lock(run1)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		drainEntered := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			close(drainEntered)
			e.DrainEndedHeadless(run1, 100*time.Millisecond)
		}()
		<-drainEntered
		time.Sleep(15 * time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, uerr := e.Usage(run1); uerr != nil {
				t.Errorf("overlapping Usage(run1) error = %v", uerr)
			}
		}()
		time.Sleep(75 * time.Millisecond)
		unlockHold()
		wg.Wait()

		if got := lockDeadline(e.j); !got.IsZero() {
			t.Fatalf("lockDeadline(e.j) after overlapping DrainEndedHeadless+Usage = %v, want zero", got)
		}

		// Wait past the 1s DrainEndedHeadless window so any leaked T+1s
		// deadline on e.j.until would have expired, then verify a fresh run
		// still waits normally on an 80ms contended lock.
		time.Sleep(950 * time.Millisecond)
		runFresh, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		unlockFresh, err := FileJournal(stateDir).Lock(runFresh)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(80 * time.Millisecond)
			unlockFresh()
		}()
		insFresh, err := e.HandOutAs(runFresh, 1, co)
		if err != nil || len(insFresh) != 1 {
			t.Fatalf("HandOutAs(runFresh) after overlap = (%v, %v), want 1 instruction", insFresh, err)
		}
	})
}

func TestSQLiteUsageTOCTOUNoDowngradeAndNoMidCycleGatePreemption(t *testing.T) {
	t.Run("concurrent_incomplete_reader_never_overwrites_finalized_tables", func(t *testing.T) {
		type (
			workStep    struct{}
			ans         struct{ OK bool }
			doneStep    struct{}
			stoppedStep struct{}
		)
		d := New("sqlite-toctou")
		a := NewAgent[workStep, ans](d)
		a.n.labels = []string{"worker"}
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		a.Spec(PromptText("work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)

		stateDir := t.TempDir()
		ws := t.TempDir()
		coordRoot := t.TempDir()
		coordPath := claudeCoordTranscriptPath(coordRoot, "coord-race")
		writeClaudeTranscriptFile(t, coordPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "b0", in: 80, out: 20}) // 100 baseline

		mkEngine := func() *Engine {
			return NewEngine(FileJournal(stateDir), nil, EngineOptions{
				Defs:      []*Def{d},
				StateRoot: stateDir,
				Workspace: ws,
				Harness:   "claude",
			}).(*Engine)
		}
		eA := mkEngine()
		eB := mkEngine()

		run, err := eA.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-race", Root: coordRoot}
		ins, err := eA.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := eA.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		uTr := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "child.jsonl"), struct {
			id              string
			model           string
			in, cw, cr, out int
		}{in: 60, out: 20}) // 80 child tokens
		if err := eA.Started(run, ins[0].Name, Claim{Harness: "claude", Session: "coord-race", Agent: "ag", Transcript: uTr}); err != nil {
			t.Fatal(err)
		}

		// Hide coordinator transcript during child Done (simulating sandboxed child).
		hiddenPath := coordPath + ".hidden"
		if err := os.Rename(coordPath, hiddenPath); err != nil {
			t.Fatal(err)
		}
		if _, err := eA.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Reset usage_seq = 0 so both outside-sandbox Caller A (300 coordinator
		// tokens, TOTAL=380, complete=true) and sandboxed Caller B (0 coordinator
		// tokens, TOTAL=80, complete=false) pass the pre-lock check and contend
		// on Lock(run), with Caller A holding the lock first and Caller B second.
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`UPDATE store_meta SET usage_seq = 0, usage_complete = 0 WHERE id = 1`); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
		}

		// Unhide coordinator transcript with +300 tokens (100 -> 400).
		writeClaudeTranscriptFile(t, hiddenPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "b0", in: 80, out: 20},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "r1", in: 220, out: 80},
		)
		if err := os.Rename(hiddenPath, coordPath); err != nil {
			t.Fatal(err)
		}

		rawFJ := FileJournal(stateDir).(*fileJournal)
		unlockHold, err := rawFJ.Lock(run)
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			repA, uerr := eA.Usage(run)
			if uerr != nil || repA.Total.TotalTokens != 380 {
				t.Errorf("Caller A Usage = (%+v, %v), want TotalTokens=380", repA.Total, uerr)
			}
		}()

		// Wait until Caller A has finished withReadOnly (300 coordinator tokens)
		// and queued on run's turnstile gate inside ensureSQLiteUsageMaterialized.
		for deadline := time.Now().Add(2 * time.Second); !rawFJ.othersWaiting(run); time.Sleep(2 * time.Millisecond) {
			if !time.Now().Before(deadline) {
				unlockHold()
				t.Fatal("Caller A did not reach lock wait in time")
			}
		}

		// Now hide coordinator transcript so Caller B reads complete=false (0
		// coordinator tokens, TOTAL=80) and queues behind Caller A on the lock!
		if err := os.Rename(coordPath, hiddenPath); err != nil {
			unlockHold()
			t.Fatal(err)
		}
		bReadDone := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			close(bReadDone)
			if _, uerr := eB.Usage(run); uerr != nil {
				t.Errorf("Caller B Usage error = %v", uerr)
			}
		}()
		<-bReadDone
		time.Sleep(25 * time.Millisecond)
		unlockHold()
		wg.Wait()

		// Also run another sandboxed Usage call after finalization and confirm
		// it takes zero locks and never downgrades store_meta or usage_units.
		lockCount := 0
		prevHook := lockAcquireHook
		lockAcquireHook = func(r RunID) {
			if r == run {
				lockCount++
			}
		}
		_, err = eB.Usage(run)
		lockAcquireHook = prevHook
		if err != nil {
			t.Fatal(err)
		}
		if lockCount != 0 {
			t.Fatalf("post-finalization sandboxed Usage acquired run lock %d times, want 0", lockCount)
		}

		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var cachedSeq, usageSeq int64
		var usageComplete int
		if err := db.QueryRow(`SELECT cached_seq, usage_seq, usage_complete FROM store_meta WHERE id = 1`).Scan(&cachedSeq, &usageSeq, &usageComplete); err != nil {
			t.Fatal(err)
		}
		if usageSeq != cachedSeq || usageComplete != 1 {
			t.Fatalf("store_meta after TOCTOU race = (cached_seq=%d, usage_seq=%d, usage_complete=%d), want complete=1 at %d", cachedSeq, usageSeq, usageComplete, cachedSeq)
		}
		var coordTok, totalTok int64
		if err := db.QueryRow(`SELECT total_tokens FROM usage_units WHERE run_id = ? AND unit_name = 'coordinator'`, string(run)).Scan(&coordTok); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT total_tokens FROM usage_by_label WHERE run_id = ? AND label = 'TOTAL'`, string(run)).Scan(&totalTok); err != nil {
			t.Fatal(err)
		}
		if coordTok != 300 || totalTok != 380 {
			t.Fatalf("SQLite usage totals after TOCTOU race = (coordinator=%d, TOTAL=%d), want (300, 380)", coordTok, totalTok)
		}
	})

	t.Run("active_multistep_writer_cycle_and_inprocess_usage_never_block_or_force_yield", func(t *testing.T) {
		type (
			agentStart struct{}
			comp1      struct{}
			comp2      struct{}
			doneStep   struct{}
			stopStep   struct{}
			ans        struct{ OK bool }
		)
		stateDir := t.TempDir()
		ws := t.TempDir()

		var (
			eInProc    *Engine
			eReader    *Engine
			activeRun  RunID
			usageLocks int
			gateHeld   bool
		)

		d := New("multistep-no-yield")
		ag := NewAgent[agentStart, ans](d)
		c1 := NewCompute[comp1, ans](d, func(Ctx) (ans, error) {
			return ans{OK: true}, nil
		})
		c2 := NewCompute[comp2, ans](d, func(Ctx) (ans, error) {
			// At this point in Done's drive() loop, agentStart's Accepted +
			// Transition and comp1's Accepted + Transition have already been
			// appended to events (MAX(seq) > store_meta.usage_seq), while
			// flushCache has not yet run and drive() will check c.yieldTurn()
			// right after comp2 settles.
			var lockMu sync.Mutex
			prevLockHook := lockAcquireHook
			lockAcquireHook = func(r RunID) {
				if r == activeRun {
					lockMu.Lock()
					usageLocks++
					lockMu.Unlock()
				}
			}
			defer func() { lockAcquireHook = prevLockHook }()

			if _, err := eInProc.Usage(activeRun); err != nil {
				return ans{}, err
			}

			doneCh := make(chan error, 1)
			go func() {
				_, uerr := eReader.Usage(activeRun)
				doneCh <- uerr
			}()
			if uerr := <-doneCh; uerr != nil {
				return ans{}, uerr
			}
			if y, ok := eInProc.j.(lockYielder); ok && y.othersWaiting(activeRun) {
				gateHeld = true
			}
			return ans{OK: true}, nil
		})
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stopStep](d, Stopped)
		d.OnFailure(Blocked, stopped)

		ag.Spec(PromptText("start"), Retry[agentStart](Const(1), ag.To(stopped, "exhausted")))
		toC1 := ag.To(c1, "to-c1")
		ag.Route(func(ans, Ctx) Edge[agentStart] { return toC1 }, toC1)
		toC2 := c1.To(c2, "to-c2")
		c1.Route(func(ans, Ctx) Edge[comp1] { return toC2 }, toC2)
		toDone := c2.To(done, "to-done")
		c2.Route(func(ans, Ctx) Edge[comp2] { return toDone }, toDone)

		eInProc = NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
		}).(*Engine)
		eReader = NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
		}).(*Engine)

		var err error
		activeRun, err = eInProc.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "c-multi"}
		ins, err := eInProc.HandOutAs(activeRun, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := eInProc.PromptClaim(activeRun, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}

		yields := 0
		prevYieldHook := yieldedHook
		yieldedHook = func(r RunID) {
			if r == activeRun {
				yields++
			}
		}
		_, err = eInProc.Done(activeRun, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 30})
		yieldedHook = prevYieldHook
		if err != nil {
			t.Fatal(err)
		}

		if usageLocks != 0 {
			t.Fatalf("read-only Usage during active writer cycle acquired run lock %d times, want 0", usageLocks)
		}
		if gateHeld || yields != 0 {
			t.Fatalf("read-only Usage during active writer cycle touched lock.gate (gateHeld=%v, yields=%d), want (false, 0)", gateHeld, yields)
		}
	})
}

type unknownHeadlessProc struct {
	mu      sync.Mutex
	nextPid int
	outs    map[int]string
	states  map[int]HeadlessState
}

func (p *unknownHeadlessProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	pid := p.nextPid
	p.outs[pid] = outFile
	p.states[pid] = HeadlessRunning
	return pid, uint64(pid), nil
}

func (p *unknownHeadlessProc) State(h HeadlessStartedData) HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.states[h.Pid]; ok {
		return s
	}
	return HeadlessExited
}

func (p *unknownHeadlessProc) Stop(HeadlessStartedData) error { return nil }
func (p *unknownHeadlessProc) Sandboxed() string              { return "" }

func TestSQLiteEndedIncompleteUsageConvergesWithZeroRewrites(t *testing.T) {
	queryDataVersion := func(t *testing.T, obs *sql.DB) int64 {
		t.Helper()
		var dummy int
		_ = obs.QueryRow(`SELECT format_version FROM store_meta WHERE id = 1`).Scan(&dummy)
		var dv int64
		if err := obs.QueryRow(`PRAGMA data_version`).Scan(&dv); err != nil {
			t.Fatal(err)
		}
		return dv
	}
	walSize := func(dbPath string) int64 {
		fi, err := os.Stat(dbPath + "-wal")
		if err != nil {
			return 0
		}
		return fi.Size()
	}

	t.Run("unresolvable_deleted_coordinator_transcript", func(t *testing.T) {
		type (
			workStep struct{}
			doneStep struct{}
			stopStep struct{}
			ans      struct{ OK bool }
		)
		d := New("unresolvable-coord")
		a := NewAgent[workStep, ans](d)
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stopStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		a.Spec(PromptText("work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)

		stateDir := t.TempDir()
		ws := t.TempDir()
		coordRoot := t.TempDir()
		coordPath := claudeCoordTranscriptPath(coordRoot, "coord-gone")
		writeClaudeTranscriptFile(t, coordPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "b0", in: 50, out: 10})

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-gone", Root: coordRoot}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		// Permanently delete coordinator transcript before RunEnded.
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 40}); err != nil {
			t.Fatal(err)
		}

		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		obs, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		obs.SetMaxOpenConns(1)
		defer obs.Close()

		var cachedSeq, usageSeq int64
		var usageComplete int
		if err := obs.QueryRow(`SELECT cached_seq, usage_seq, usage_complete FROM store_meta WHERE id = 1`).Scan(&cachedSeq, &usageSeq, &usageComplete); err != nil {
			t.Fatal(err)
		}
		if usageSeq != cachedSeq || usageComplete != 0 {
			t.Fatalf("initial store_meta = (cached=%d, usage_seq=%d, usage_complete=%d), want (%d, %d, 0)", cachedSeq, usageSeq, usageComplete, cachedSeq, cachedSeq)
		}

		dv0 := queryDataVersion(t, obs)
		wal0 := walSize(dbPath)
		locks := 0
		prevHook := lockAcquireHook
		lockAcquireHook = func(r RunID) {
			if r == run {
				locks++
			}
		}
		for i := range 3 {
			if _, err := e.Usage(run); err != nil {
				lockAcquireHook = prevHook
				t.Fatalf("Usage #%d error = %v", i+1, err)
			}
		}
		lockAcquireHook = prevHook

		if dv := queryDataVersion(t, obs); dv != dv0 {
			t.Fatalf("PRAGMA data_version incremented across 3 read-only Usage calls: %d -> %d", dv0, dv)
		}
		if w := walSize(dbPath); w != wal0 {
			t.Fatalf("run.db-wal grew across 3 read-only Usage calls: %d -> %d", wal0, w)
		}
		if locks != 0 {
			t.Fatalf("read-only Usage acquired run lock %d times, want 0", locks)
		}

		// Holding j.Lock(run) must not fail or rewrite during read-only Usage.
		unlock, err := e.j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		lockedUsageLocks := 0
		lockAcquireHook = func(r RunID) {
			if r == run {
				lockedUsageLocks++
			}
		}
		_, err = e.Usage(run)
		lockAcquireHook = prevHook
		unlock()
		if err != nil || lockedUsageLocks != 0 {
			t.Fatalf("Usage while locked = (err=%v, locks=%d), want (nil, 0)", err, lockedUsageLocks)
		}
	})

	t.Run("retired_headless_unknown_zero_and_partial_stream", func(t *testing.T) {
		type (
			workStep struct{}
			doneStep struct{}
			stopStep struct{}
			ans      struct{ OK bool }
		)
		d := New("unknown-headless")
		a := NewAgent[workStep, ans](d)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stopStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("headless work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)

		stateDir := t.TempDir()
		ws := t.TempDir()
		p := &unknownHeadlessProc{
			nextPid: 9000,
			outs:    map[int]string{},
			states:  map[int]HeadlessState{},
		}
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c-unk", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		sp, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		p.mu.Lock()
		p.states[sp.Pid] = HeadlessUnknown
		outPath := p.outs[sp.Pid]
		p.mu.Unlock()
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		obs, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		obs.SetMaxOpenConns(1)
		defer obs.Close()

		// Phase 1: empty stream + HeadlessUnknown -> 3 calls do 0 locks and 0 writes.
		dv0 := queryDataVersion(t, obs)
		wal0 := walSize(dbPath)
		locks := 0
		prevHook := lockAcquireHook
		lockAcquireHook = func(r RunID) {
			if r == run {
				locks++
			}
		}
		for range 3 {
			if _, err := e.Usage(run); err != nil {
				lockAcquireHook = prevHook
				t.Fatal(err)
			}
		}
		lockAcquireHook = prevHook
		if dv := queryDataVersion(t, obs); dv != dv0 || walSize(dbPath) != wal0 || locks != 0 {
			t.Fatalf("empty HeadlessUnknown rewrote DB: dv %d->%d, wal %d->%d, locks=%d", dv0, dv, wal0, walSize(dbPath), locks)
		}

		// Phase 2: partial stream tokens arrive while still HeadlessUnknown ->
		// first Usage materializes once, subsequent 3 calls do 0 locks & 0 writes.
		partialStream := `{"type":"assistant","message":{"id":"m1","model":"claude-opus-4-6","usage":{"input_tokens":90,"output_tokens":30}}}` + "\n"
		if err := os.WriteFile(outPath, []byte(partialStream), 0o600); err != nil {
			t.Fatal(err)
		}
		rep1, err := e.Usage(run)
		if err != nil || rep1.Total.TotalTokens != 120 {
			t.Fatalf("partial stream Usage #1 = (%+v, %v), want 120 tokens", rep1.Total, err)
		}
		dv1 := queryDataVersion(t, obs)
		wal1 := walSize(dbPath)
		locks = 0
		lockAcquireHook = func(r RunID) {
			if r == run {
				locks++
			}
		}
		for range 3 {
			if _, err := e.Usage(run); err != nil {
				lockAcquireHook = prevHook
				t.Fatal(err)
			}
		}
		lockAcquireHook = prevHook
		if dv := queryDataVersion(t, obs); dv != dv1 || walSize(dbPath) != wal1 || locks != 0 {
			t.Fatalf("partial HeadlessUnknown did not converge: dv %d->%d, wal %d->%d, locks=%d", dv1, dv, wal1, walSize(dbPath), locks)
		}

		unlock, err := e.j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		lockedUsageLocks := 0
		lockAcquireHook = func(r RunID) {
			if r == run {
				lockedUsageLocks++
			}
		}
		_, err = e.Usage(run)
		lockAcquireHook = prevHook
		unlock()
		if err != nil || lockedUsageLocks != 0 {
			t.Fatalf("HeadlessUnknown Usage while locked = (err=%v, locks=%d), want (nil, 0)", err, lockedUsageLocks)
		}
	})
}

func TestCoordinatorUsageHandoverSameSessionDriveAndReturningSpans(t *testing.T) {
	type (
		step1       struct{}
		step2       struct{}
		step3       struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	mkThreeStep := func(name string, headless bool) *Def {
		d := New(name)
		a1 := NewAgent[step1, ans](d)
		a2 := NewAgent[step2, ans](d)
		a3 := NewAgent[step3, ans](d)
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a1.Spec(PromptText("step 1"), Retry[step1](Const(1), a1.To(stopped, "exhausted")))
		to2 := a1.To(a2, "next-2")
		a1.Route(func(ans, Ctx) Edge[step1] { return to2 }, to2)
		a2.Spec(PromptText("step 2"), Retry[step2](Const(1), a2.To(stopped, "exhausted")))
		to3 := a2.To(a3, "next-3")
		a2.Route(func(ans, Ctx) Edge[step2] { return to3 }, to3)
		a3.Spec(PromptText("step 3"), Retry[step3](Const(1), a3.To(stopped, "exhausted")))
		toDone := a3.To(done, "ok")
		a3.Route(func(ans, Ctx) Edge[step3] { return toDone }, toDone)
		if headless {
			a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
			a2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
			a3.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
		}
		return d
	}

	t.Run("llm_session_handover_to_programmatic_rundriver_excludes_post_handover_tokens", func(t *testing.T) {
		for _, driverSession := range []string{"s2-driver", ""} {
			name := "named"
			if driverSession == "" {
				name = "sessionless"
			}
			t.Run(name, func(t *testing.T) {
				d := mkThreeStep("coord-s1-to-drive-"+name, true)
				stateDir := t.TempDir()
				ws := t.TempDir()
				root := t.TempDir()
				p := newUsageTestHeadlessProc()

				s1Path := claudeCoordTranscriptPath(root, "s1")
				writeClaudeTranscriptFile(t, s1Path, struct {
					id              string
					model           string
					in, cw, cr, out int
				}{id: "b0", in: 80, out: 20}) // 100 baseline

				e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
					Defs:            []*Def{d},
					StateRoot:       stateDir,
					Workspace:       ws,
					Harness:         "claude",
					HeadlessProcess: p,
					HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
						return HarnessCheckedData{Available: true}
					},
				}).(*Engine)
				run, err := e.Run(d, nil, nil)
				if err != nil {
					t.Fatal(err)
				}

				co1 := Coordinator{Harness: "claude", Session: "s1", Root: root}
				ins1, err := e.HandOutAs(run, 1, co1)
				if err != nil || len(ins1) != 1 {
					t.Fatalf("HandOutAs s1 = %v, %v", ins1, err)
				}
				// S1 spends 50 tokens driving step 1.
				writeClaudeTranscriptFile(t, s1Path,
					struct {
						id              string
						model           string
						in, cw, cr, out int
					}{id: "b0", in: 80, out: 20},
					struct {
						id              string
						model           string
						in, cw, cr, out int
					}{id: "r1", in: 35, out: 15},
				)
				if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
					t.Fatal(err)
				}

				// Programmatic RunDriver (from session S2 or sessionless) takes over steps 2 & 3.
				if driverSession != "" {
					writeClaudeTranscriptFile(t, claudeCoordTranscriptPath(root, driverSession), struct {
						id              string
						model           string
						in, cw, cr, out int
					}{id: "s2-shell", in: 4000, out: 1000})
				}
				drv := &RunDriver{
					Run:         run,
					Coordinator: Coordinator{Harness: "claude", Session: driverSession, Root: root},
					Out:         io.Discard,
				}
				if state, err := drv.Step(e); err != nil || state != DriveGoing {
					t.Fatalf("RunDriver step 2 = (%v, %v), want DriveGoing", state, err)
				}

				// After handover, S1 spends 9,000 unrelated tokens outside the run (total 9,150 in file, 9,050 above baseline).
				writeClaudeTranscriptFile(t, s1Path,
					struct {
						id              string
						model           string
						in, cw, cr, out int
					}{id: "b0", in: 80, out: 20},
					struct {
						id              string
						model           string
						in, cw, cr, out int
					}{id: "r1", in: 35, out: 15},
					struct {
						id              string
						model           string
						in, cw, cr, out int
					}{id: "post", in: 7000, out: 2000},
				)

				// Finish steps 2 & 3 under RunDriver.
				for range 2 {
					st, err := e.Status(run)
					if err != nil || len(st.Units) == 0 {
						t.Fatalf("Status = %+v, %v", st, err)
					}
					var active UnitStatus
					for _, u := range st.Units {
						if u.State == "handed" || u.State == "running" || u.State == "starting" {
							active = u
							break
						}
					}
					p.setExited(p.nextPid)
					insCur, err := e.HandOutAs(run, 1, Coordinator{Harness: "claude", Session: driverSession, Root: root, Program: true})
					_ = insCur
					if err != nil {
						t.Fatal(err)
					}
					recs, err := ReadJournal(stateDir, run)
					if err != nil {
						t.Fatal(err)
					}
					var claim string
					for _, rec := range recs {
						if rec.Kind == JournalHandedOut {
							var hd HandedOutData
							if json.Unmarshal(rec.Data, &hd) == nil && hd.Name == active.Name {
								claim = hd.Claim
							}
						}
					}
					if _, err := e.PromptClaim(run, active.Name, claim); err != nil {
						t.Fatal(err)
					}
					if _, err := e.Done(run, active.Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
						t.Fatal(err)
					}
					if _, err := drv.Step(e); err != nil {
						t.Fatal(err)
					}
				}

				rep, err := e.Usage(run)
				if err != nil {
					t.Fatal(err)
				}
				cRow, ok := findUnitRow(rep, "coordinator")
				if !ok || cRow.TotalTokens != 50 {
					t.Fatalf("coordinator row after S1->RunDriver handover = %+v (ok=%v), want 50 tokens (not 9050)", cRow, ok)
				}
			})
		}
	})

	t.Run("same_session_next_then_drive_across_stop_resume_preserves_llm_interval", func(t *testing.T) {
		d := mkThreeStep("coord-same-sess-drive", false)
		stateDir := t.TempDir()
		ws := t.TempDir()
		root := t.TempDir()

		sPath := claudeCoordTranscriptPath(root, "sess-same")
		writeClaudeTranscriptFile(t, sPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "b0", in: 70, out: 30}) // 100 baseline

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     "same-sess-1",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Session drives step 1 as an LLM coordinator (wf next): spends 60 tokens.
		coLLM := Coordinator{Harness: "claude", Session: "sess-same", Root: root}
		ins1, err := e.HandOutAs(run, 1, coLLM)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs step 1 = %v, %v", ins1, err)
		}
		writeClaudeTranscriptFile(t, sPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "b0", in: 70, out: 30},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "llm1", in: 40, out: 20},
		)
		if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Stop and Resume, then same session drives step 2 via wf drive (Program: true).
		if err := e.Stop(run, "stop for drive"); err != nil {
			t.Fatal(err)
		}
		if err := e.Resume(run); err != nil {
			t.Fatal(err)
		}
		coProg := Coordinator{Harness: "claude", Session: "sess-same", Root: root, Program: true}
		ins2, err := e.HandOutAs(run, 1, coProg)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs step 2 (Program:true) = %v, %v", ins2, err)
		}
		// Outer shell sess-same spends 3,000 tokens while wf drive runs step 2.
		writeClaudeTranscriptFile(t, sPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "b0", in: 70, out: 30},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "llm1", in: 40, out: 20},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "outer", in: 2000, out: 1000},
		)
		if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Finish step 3 under wf drive (Program: true): only the 60 LLM tokens from interval 1 must appear!
		ins3, err := e.HandOutAs(run, 1, coProg)
		if err != nil || len(ins3) != 1 {
			t.Fatalf("HandOutAs step 3 (Program:true) = %v, %v", ins3, err)
		}
		if _, err := e.PromptClaim(run, ins3[0].Name, ins3[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins3[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		cRow, ok := findUnitRow(rep, "coordinator")
		if !ok || cRow.TotalTokens != 60 {
			t.Fatalf("coordinator row after same-session next->drive = %+v (ok=%v), want 60 tokens", cRow, ok)
		}
	})

	t.Run("returning_coordinator_A_to_B_to_A_sums_both_intervals_of_A", func(t *testing.T) {
		d := mkThreeStep("coord-aba", false)
		stateDir := t.TempDir()
		ws := t.TempDir()
		root := t.TempDir()

		aPath := claudeCoordTranscriptPath(root, "sess-a")
		bPath := claudeCoordTranscriptPath(root, "sess-b")
		writeClaudeTranscriptFile(t, aPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "a0", in: 80, out: 20}) // 100 baseline
		writeClaudeTranscriptFile(t, bPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "b0", in: 150, out: 50}) // 200 baseline

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     "aba-1",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coA := Coordinator{Harness: "claude", Session: "sess-a", Root: root}
		coB := Coordinator{Harness: "claude", Session: "sess-b", Root: root}

		// Interval 1: A drives step 1 and spends 50 tokens (100 -> 150).
		ins1, err := e.HandOutAs(run, 1, coA)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs A#1 = %v, %v", ins1, err)
		}
		writeClaudeTranscriptFile(t, aPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a0", in: 80, out: 20},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a1", in: 35, out: 15},
		)
		if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Interval 2: B supersedes A, drives step 2, and spends 60 tokens (200 -> 260),
		// while A spends 300 unrelated tokens outside the run (150 -> 450).
		ins2, err := e.HandOutAs(run, 1, coB)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs B = %v, %v", ins2, err)
		}
		writeClaudeTranscriptFile(t, bPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "b0", in: 150, out: 50},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "b1", in: 40, out: 20},
		)
		writeClaudeTranscriptFile(t, aPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a0", in: 80, out: 20},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a1", in: 35, out: 15},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a-away", in: 200, out: 100},
		)
		if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Interval 3: A returns, drives step 3, and spends 80 tokens (450 -> 530).
		ins3, err := e.HandOutAs(run, 1, coA)
		if err != nil || len(ins3) != 1 {
			t.Fatalf("HandOutAs A#2 = %v, %v", ins3, err)
		}
		writeClaudeTranscriptFile(t, aPath,
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a0", in: 80, out: 20},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a1", in: 35, out: 15},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a-away", in: 200, out: 100},
			struct {
				id              string
				model           string
				in, cw, cr, out int
			}{id: "a2", in: 55, out: 25},
		)
		if _, err := e.PromptClaim(run, ins3[0].Name, ins3[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins3[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		cRow, ok := findUnitRow(rep, "coordinator")
		if !ok || cRow.TotalTokens != 190 {
			t.Fatalf("returning A->B->A coordinator row = %+v (ok=%v), want 190 tokens (50 + 60 + 80)", cRow, ok)
		}
	})
}

func TestEndedUsageCompletenessTurnOneSandboxedHeadlessCmdAndZeroTokenStreams(t *testing.T) {
	type (
		workStep    struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	mkOneStep := func(name string, headless bool) *Def {
		d := New(name).Labels("suite")
		a := NewAgent[workStep, ans](d)
		a.n.labels = []string{"worker"}
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("do work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)
		if headless {
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		}
		return d
	}

	assertZeroLockFastPath := func(t *testing.T, e *Engine, stateDir string, run RunID, wantTotal int64) {
		t.Helper()
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var cachedSeq, usageSeq, usageComplete int64
		if err := db.QueryRow(`SELECT cached_seq, CAST(usage_seq AS INTEGER), usage_complete FROM store_meta WHERE id = 1`).Scan(&cachedSeq, &usageSeq, &usageComplete); err != nil {
			db.Close()
			t.Fatal(err)
		}
		_, _ = db.Exec(`PRAGMA journal_mode = DELETE;`)
		db.Close()
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
		if usageSeq != cachedSeq || usageComplete != 1 {
			t.Fatalf("store_meta watermark = (cached_seq=%d, usage_seq=%d, usage_complete=%d), want (%d, %d, 1)", cachedSeq, usageSeq, usageComplete, cachedSeq, cachedSeq)
		}

		hdr1, ok1 := sqliteFileHeader(dbPath)
		if !ok1 {
			t.Fatal("failed reading sqlite header")
		}
		locks := 0
		prevHook := lockAcquireHook
		lockAcquireHook = func(r RunID) {
			if r == run {
				locks++
			}
		}
		rep, uerr := e.Usage(run)
		lockAcquireHook = prevHook
		if uerr != nil || rep.Total.TotalTokens != wantTotal {
			t.Fatalf("fast-path unlocked Usage = (%+v, %v), want TotalTokens=%d", rep.Total, uerr, wantTotal)
		}
		if locks != 0 {
			t.Fatalf("fast-path Usage acquired run lock %d times, want 0", locks)
		}
		unlock, err := e.j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		rep, uerr = e.Usage(run)
		unlock()
		if uerr != nil || rep.Total.TotalTokens != wantTotal {
			t.Fatalf("fast-path locked Usage = (%+v, %v), want TotalTokens=%d", rep.Total, uerr, wantTotal)
		}
		hdr2, ok2 := sqliteFileHeader(dbPath)
		if !ok2 || hdr1 != hdr2 {
			t.Fatalf("fast-path Usage mutated run.db header (ok=%v, equal=%v)", ok2, hdr1 == hdr2)
		}
		if _, walErr := os.Stat(dbPath + "-wal"); !os.IsNotExist(walErr) {
			t.Fatalf("fast-path Usage created -wal sidecar: %v", walErr)
		}
	}

	t.Run("turn1_unflushed_baseline_sandboxed_usage_does_not_seal_run_db", func(t *testing.T) {
		d := mkOneStep("turn1-sandbox", false)
		stateDir := t.TempDir()
		ws := t.TempDir()
		coordRoot := t.TempDir()
		// Coordinator binds on turn 1 with a confirmed fresh 0-byte transcript (BaselineKnown=true, zero).
		coordPath := claudeCoordTranscriptPath(coordRoot, "coord-turn1")
		if err := os.MkdirAll(filepath.Dir(coordPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(coordPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     "turn1-sb",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-turn1", Root: coordRoot}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		// Hide coordPath before Done to simulate sandboxed child where coordinator transcript is unreadable.
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		// Sandboxed child completes the run (50 tokens) and calls Usage while coordPath is unreadable/absent.
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
			t.Fatal(err)
		}
		sbRep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if sbRep.Total.TotalTokens != 50 {
			t.Fatalf("sandboxed Usage TotalTokens = %d, want 50", sbRep.Total.TotalTokens)
		}

		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			var usageComplete int64
			if err := db.QueryRow(`SELECT usage_complete FROM store_meta WHERE id = 1`).Scan(&usageComplete); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
			if usageComplete != 0 {
				t.Fatalf("sandboxed Usage sealed store_meta.usage_complete = %d, want 0", usageComplete)
			}
		}

		// Outside sandbox, coordinator transcript (1,200 tokens) is visible: Usage computes 1,250 and heals run.db.
		writeClaudeTranscriptFile(t, coordPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "t1", in: 900, out: 300})

		healedRep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if healedRep.Total.TotalTokens != 1250 {
			t.Fatalf("unsandboxed Usage TotalTokens = %d, want 1250", healedRep.Total.TotalTokens)
		}
		cRow, ok := findUnitRow(healedRep, "coordinator")
		if !ok || cRow.TotalTokens != 1200 {
			t.Fatalf("healed coordinator row = %+v (ok=%v), want 1200", cRow, ok)
		}

		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			var sqlTotal int64
			if err := db.QueryRow(`SELECT total_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&sqlTotal); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
			if sqlTotal != 1250 {
				t.Fatalf("run.db usage_by_label TOTAL = %d, want 1250", sqlTotal)
			}
		}

		// Subsequent sandboxed call (coordPath hidden again) must NOT downgrade sealed run.db.
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			var sqlTotal int64
			var usageComplete int64
			_, _ = e.Usage(run)
			if err := db.QueryRow(`SELECT total_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&sqlTotal); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT usage_complete FROM store_meta WHERE id = 1`).Scan(&usageComplete); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
			if sqlTotal != 1250 || usageComplete != 1 {
				t.Fatalf("post-seal sandboxed Usage downgraded run.db: total=%d complete=%d, want 1250 & 1", sqlTotal, usageComplete)
			}
		}
	})

	t.Run("headless_cmd_and_zero_token_headless_streams_seal_complete_fast_path", func(t *testing.T) {
		// Part A: --headless-cmd custom command run.
		dCmd := mkOneStep("hl-custom-cmd", true)
		stateDirCmd := t.TempDir()
		pCmd := newUsageTestHeadlessProc()
		eCmd := NewEngine(FileJournal(stateDirCmd), NewAdapters(), EngineOptions{
			Defs:            []*Def{dCmd},
			RunID:           "hl-cmd-1",
			StateRoot:       stateDirCmd,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			Headless:        &HeadlessConfig{Cmd: map[string][]string{"claude": {"/bin/echo", "{prompt}"}}},
			HeadlessProcess: pCmd,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		runCmd, err := eCmd.Run(dCmd, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c-hl", Program: true}
		insCmd, err := eCmd.HandOutAs(runCmd, 1, co)
		if err != nil || len(insCmd) != 1 {
			t.Fatalf("HandOutAs customCmd = %v, %v", insCmd, err)
		}
		if _, err := eCmd.Spawn(runCmd, insCmd[0].Claim, co, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := eCmd.PromptClaim(runCmd, insCmd[0].Name, insCmd[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := eCmd.Done(runCmd, insCmd[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 33}); err != nil {
			t.Fatal(err)
		}
		assertZeroLockFastPath(t, eCmd, stateDirCmd, runCmd, 33)

		// Part B: Exited headless stream with 0 usage events (live at Done, then drained via DrainEndedHeadless).
		dZero := mkOneStep("hl-zero-stream", true)
		stateDirZero := t.TempDir()
		pZero := newUsageTestHeadlessProc()
		eZero := NewEngine(FileJournal(stateDirZero), NewAdapters(), EngineOptions{
			Defs:            []*Def{dZero},
			RunID:           "hl-zero-1",
			StateRoot:       stateDirZero,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: pZero,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		runZero, err := eZero.Run(dZero, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		insZero, err := eZero.HandOutAs(runZero, 1, co)
		if err != nil || len(insZero) != 1 {
			t.Fatalf("HandOutAs zero-stream = %v, %v", insZero, err)
		}
		spZero, err := eZero.Spawn(runZero, insZero[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pZero.outPath(spZero.Pid), []byte(`{"type":"system","subtype":"init"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := eZero.PromptClaim(runZero, insZero[0].Name, insZero[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := eZero.Done(runZero, insZero[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		// Mid-drain (still running): Usage does NOT seal usage_complete.
		if _, err := eZero.Usage(runZero); err != nil {
			t.Fatal(err)
		}
		{
			db, err := sql.Open("sqlite", filepath.Join(stateDirZero, "runs", string(runZero), "run.db"))
			if err != nil {
				t.Fatal(err)
			}
			var comp int64
			if err := db.QueryRow(`SELECT usage_complete FROM store_meta WHERE id = 1`).Scan(&comp); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
			if comp != 0 {
				t.Fatalf("mid-drain Usage prematurely set usage_complete = %d, want 0", comp)
			}
		}
		// Process exits with 0 usage events; DrainEndedHeadless finalizes HeadlessFinal=true and seals store_meta.
		pZero.setExited(spZero.Pid)
		eZero.DrainEndedHeadless(runZero, time.Second)
		assertZeroLockFastPath(t, eZero, stateDirZero, runZero, 0)
	})
}

func TestUsageReportPhaseBlockedAcrossRootSubMapAndSpawnGraph(t *testing.T) {
	type (
		ans         struct{ OK bool }
		childIn     struct{ Key string }
		workStep    struct{}
		childOK     struct{}
		childStop   struct{}
		wrapStep    struct{}
		rootOK      struct{}
		rootStopped struct{}
	)
	mkChildDef := func(name string) *Def {
		child := New(name)
		a := NewAgent[workStep, ans](child)
		a.n.labels = []string{"worker"}
		okT := NewTerminal[childOK](child, Success)
		Yield(okT, func(Ctx) ans { return ans{OK: true} })
		stopT := NewTerminal[childStop](child, Stopped)
		a.Spec(PromptText("child step"), Retry[workStep](Const(2), a.To(stopT, "exhausted")))
		toOK := a.To(okT, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toOK }, toOK)
		return child
	}

	mkRoot := func(kind string) *Def {
		switch kind {
		case "root":
			return mkChildDef("hold-root")
		case "sub":
			child := mkChildDef("hold-sub-child")
			root := New("hold-sub-root")
			s := NewSub[wrapStep, childIn, ans](root, Typed[childIn, ans](child), func(Ctx) childIn { return childIn{Key: "s"} })
			done := NewTerminal[rootOK](root, Success)
			stopped := NewTerminal[rootStopped](root, Stopped)
			root.OnFailure(Blocked, stopped)
			s.Exits(OnExit[childOK](s.To(done, "ok")), OnExit[childStop](s.To(stopped, "stop")))
			return root
		case "map":
			child := mkChildDef("hold-map-child")
			root := New("hold-map-root")
			m := NewMap[wrapStep, childIn, string, ans](root, FromValues(childIn{Key: "k1"}), func(i childIn) string { return i.Key }, Typed[childIn, ans](child))
			done := NewTerminal[rootOK](root, Success)
			stopped := NewTerminal[rootStopped](root, Stopped)
			root.OnFailure(Blocked, stopped)
			m.Join(AllOK(), m.To(done, "ok"), m.To(stopped, "stop"))
			return root
		case "spawn_graph":
			child := mkChildDef("hold-sg-child")
			Typed[childIn, ans](child)
			root := New("hold-sg-root")
			g := NewSpawnGraph[wrapStep](root, func(Ctx) (GraphSpec, error) {
				return GraphSpec{
					Nodes: []NodeSpec{{ID: "n1", Template: "tmpl", Input: childIn{Key: "n1"}}},
				}, nil
			}).Template("tmpl", child).Bounds(GraphBounds{MaxNodes: 2, MaxDepth: 2})
			done := NewTerminal[rootOK](root, Success)
			stopped := NewTerminal[rootStopped](root, Stopped)
			root.OnFailure(Blocked, stopped)
			g.Join(AllOK(), g.To(done, "ok"), g.To(stopped, "stop"))
			return root
		default:
			t.Fatalf("unknown kind %q", kind)
			return nil
		}
	}

	for _, kind := range []string{"root", "sub", "map", "spawn_graph"} {
		t.Run(kind, func(t *testing.T) {
			d := mkRoot(kind)
			stateDir := t.TempDir()
			e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
				Defs:      []*Def{d},
				StateRoot: stateDir,
				Workspace: t.TempDir(),
				Harness:   "claude",
			}).(*Engine)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: "claude", Session: "coord-hold"}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs = %v, %v", ins, err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}
			if _, err := e.FailedAs(run, ins[0].Name, "need approval", FailApproval); err != nil {
				t.Fatal(err)
			}

			st, err := e.Status(run)
			if err != nil {
				t.Fatal(err)
			}
			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if st.Phase != RunBlocked || rep.Phase != RunBlocked {
				t.Fatalf("%s approval hold phases = (Status=%q, Usage=%q), want (%q, %q)", kind, st.Phase, rep.Phase, RunBlocked, RunBlocked)
			}
			if len(st.Held) != 1 {
				t.Fatalf("%s Status.Held = %+v, want 1 held unit", kind, st.Held)
			}

			if err := e.ReleaseApproval(run, st.Held[0].Child, st.Held[0].ApprovalHold); err != nil {
				t.Fatal(err)
			}
			stAfter, err := e.Status(run)
			if err != nil {
				t.Fatal(err)
			}
			repAfter, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if stAfter.Phase != RunRunning || repAfter.Phase != RunRunning {
				t.Fatalf("%s post-release phases = (Status=%q, Usage=%q), want (%q, %q)", kind, stAfter.Phase, repAfter.Phase, RunRunning, RunRunning)
			}
		})
	}
}

func TestNormalizeHeadlessUsageAndUnfinalizedHeadlessLiveOverlay(t *testing.T) {
	t.Run("normalize_headless_usage_rich_token_fallback_and_zero", func(t *testing.T) {
		if u, ok := normalizeHeadlessUsage(harness.HeadlessReading{}, "claude", "claude-opus-4-6"); ok || !u.IsZero() {
			t.Fatalf("zero reading = (%+v, %v), want (zero, false)", u, ok)
		}
		tokOnly, ok := normalizeHeadlessUsage(harness.HeadlessReading{Tokens: 321}, "codex", "gpt-5.4")
		if !ok || tokOnly.TotalTokens != 321 || tokOnly.UnpricedTurns != 1 || tokOnly.CostReported || tokOnly.Harness != "codex" || tokOnly.Model != "gpt-5.4" {
			t.Fatalf("token-only reading = (%+v, %v)", tokOnly, ok)
		}
		richIn := harness.HeadlessReading{
			Tokens: 999,
			Usage: harness.Usage{
				InputTokens:     200,
				OutputTokens:    50,
				CacheReadTokens: 1000,
				TotalTokens:     250,
				CostUSD:         0.14,
				CostReported:    true,
			},
		}
		rich, ok := normalizeHeadlessUsage(richIn, "claude", "claude-sonnet-4-6")
		if !ok || rich.InputTokens != 200 || rich.OutputTokens != 50 || rich.TotalTokens != 250 || rich.CostUSD != 0.14 || !rich.CostReported || rich.Harness != "claude" || rich.Model != "claude-sonnet-4-6" {
			t.Fatalf("rich reading with defaults = (%+v, %v)", rich, ok)
		}
		explicitModel := richIn
		explicitModel.Usage.Harness = "claude"
		explicitModel.Usage.Model = "claude-opus-4-6"
		kept, ok := normalizeHeadlessUsage(explicitModel, "codex", "fallback-model")
		if !ok || kept.Harness != "claude" || kept.Model != "claude-opus-4-6" {
			t.Fatalf("rich reading should keep explicit harness/model = (%+v, %v)", kept, ok)
		}
	})

	t.Run("unfinalized_live_headless_overlay_usage_seq_sealing_single_read_drain_and_pruning", func(t *testing.T) {
		type (
			workStep    struct{}
			ans         struct{ OK bool }
			doneStep    struct{}
			stoppedStep struct{}
		)
		d := New("hl-live-overlay").Labels("pipeline")
		a := NewAgent[workStep, ans](d)
		a.n.labels = []string{"worker"}
		done := NewTerminal[doneStep](d, Success)
		stopped := NewTerminal[stoppedStep](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("do headless work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		stateDir := t.TempDir()
		p := newUsageTestHeadlessProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "hl-overlay-1",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-overlay", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		sp, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		// Child calls Done mid-turn before closing stream events are flushed.
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		readStoreMeta := func() (cachedSeq int64, usageSeq int64, usageComplete int, runMetaRaw []byte) {
			t.Helper()
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.QueryRow(`SELECT cached_seq, CAST(usage_seq AS INTEGER), usage_complete, run_meta FROM store_meta WHERE id = 1`).Scan(&cachedSeq, &usageSeq, &usageComplete, &runMetaRaw); err != nil {
				t.Fatal(err)
			}
			return cachedSeq, usageSeq, usageComplete, runMetaRaw
		}

		_, _, usageCompAfterDone, metaAfterDone := readStoreMeta()
		if usageCompAfterDone != 0 {
			t.Fatalf("usage_complete right after mid-turn Done = %d, want 0", usageCompAfterDone)
		}
		var rawMetaMap map[string]json.RawMessage
		if err := json.Unmarshal(metaAfterDone, &rawMetaMap); err != nil {
			t.Fatal(err)
		}
		if _, hasRedundant := rawMetaMap["HeadlessUsageFinal"]; hasRedundant {
			t.Fatalf("store_meta.run_meta still persists redundant HeadlessUsageFinal: %s", string(metaAfterDone))
		}

		// 1. Child is STILL draining/running and flushes mid-turn assistant usage (no model in stream -> spawn model preserved).
		midStream := `{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":120,"cache_creation_input_tokens":30,"cache_read_input_tokens":900,"output_tokens":45},"content":[{"type":"text","text":"working"}]}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(midStream), 0o600); err != nil {
			t.Fatal(err)
		}
		eventsBefore, err := ReadJournal(stateDir, run)
		if err != nil {
			t.Fatal(err)
		}

		midRep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		midRow, ok := findUnitRow(midRep, ins[0].Name)
		if !ok || midRow.InputTokens != 120 || midRow.CacheWriteTokens != 30 || midRow.CacheReadTokens != 900 || midRow.OutputTokens != 45 || midRow.TotalTokens != 195 || midRow.Harness != "claude" || midRow.Model == "" {
			t.Fatalf("mid-turn liveHeadless overlay row = %+v (ok=%v)", midRow, ok)
		}
		_, _, usageCompMid, _ := readStoreMeta()
		if usageCompMid != 0 {
			t.Fatalf("usage_complete while retired headless child still running = %d, want 0", usageCompMid)
		}

		// 2. Child flushes priced closing result and reaches HeadlessExited, BEFORE DrainEndedHeadless or harvestHeadlessUsage runs.
		finalStream := `{"type":"system","subtype":"init","model":"claude-opus-4-6"}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":310,"cache_creation_input_tokens":50,"cache_read_input_tokens":2400,"output_tokens":90},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.22}}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(finalStream), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setExited(sp.Pid)

		preHarvestRep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		preRow, ok := findUnitRow(preHarvestRep, ins[0].Name)
		if !ok || preRow.TotalTokens != 450 || !preRow.CostReported || preRow.CostUSD != 0.22 || preRow.Model != "claude-opus-4-6" {
			t.Fatalf("exited pre-harvest liveHeadless row = %+v (ok=%v)", preRow, ok)
		}
		cachedSeq, usageSeqSealed, usageCompSealed, _ := readStoreMeta()
		if usageSeqSealed != cachedSeq || usageCompSealed != 1 {
			t.Fatalf("store_meta after exit in Engine.Usage = (usage_seq=%d, usage_complete=%d), want (%d, 1)", usageSeqSealed, usageCompSealed, cachedSeq)
		}
		eventsMid, err := ReadJournal(stateDir, run)
		if err != nil || len(eventsMid) != len(eventsBefore) {
			t.Fatalf("Engine.Usage mutated events: got %d, want %d (err=%v)", len(eventsMid), len(eventsBefore), err)
		}
		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			var sqlTot int64
			var sqlCost float64
			if err := db.QueryRow(`SELECT total_tokens, cost_usd FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&sqlTot, &sqlCost); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
			if sqlTot != 450 || sqlCost != 0.22 {
				t.Fatalf("SQLite usage_by_label TOTAL = (tokens=%d, cost=%v), want (450, 0.22)", sqlTot, sqlCost)
			}
		}

		// 3. DrainEndedHeadless reads the already-exited stream ONCE (not twice), commits MetadataAttachedData, and prunes RetiredHeadless.
		streamReads := 0
		readHeadlessStreamHook = func(_, out string) {
			if out == p.outPath(sp.Pid) {
				streamReads++
			}
		}
		defer func() { readHeadlessStreamHook = nil }()

		e.DrainEndedHeadless(run, time.Second)
		if streamReads != 1 {
			t.Fatalf("DrainEndedHeadless stream reads on already-exited child = %d, want 1", streamReads)
		}
		_, _, _, metaAfterDrain := readStoreMeta()
		var afterDrainMeta cachedRunMeta
		if err := json.Unmarshal(metaAfterDrain, &afterDrainMeta); err != nil {
			t.Fatal(err)
		}
		if len(afterDrainMeta.RetiredHeadless) != 0 {
			t.Fatalf("RetiredHeadless after finalization = %+v, want pruned empty", afterDrainMeta.RetiredHeadless)
		}

		streamReads = 0
		e.DrainEndedHeadless(run, time.Second)
		if streamReads != 0 {
			t.Fatalf("second DrainEndedHeadless stream reads = %d, want 0", streamReads)
		}
	})

	t.Run("zero_token_exited_stream_and_custom_headless_cmd_seal_cleanly", func(t *testing.T) {
		type (
			workStep    struct{}
			ans         struct{ OK bool }
			doneStep    struct{}
			stoppedStep struct{}
		)
		mkDef := func(name string) *Def {
			d := New(name)
			a := NewAgent[workStep, ans](d)
			done := NewTerminal[doneStep](d, Success)
			stopped := NewTerminal[stoppedStep](d, Stopped)
			d.OnFailure(Blocked, stopped)
			d.OnFailure(Unavailable, stopped)
			a.Spec(PromptText("work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
			toDone := a.To(done, "ok")
			a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
			return d
		}

		// Case A: mid-turn Done with empty 0-token stream, then process exits with 0 tokens -> DrainEndedHeadless finalizes & seals once.
		dZero := mkDef("hl-zero-stream")
		stateZero := t.TempDir()
		pZero := newUsageTestHeadlessProc()
		eZero := NewEngine(FileJournal(stateZero), NewAdapters(), EngineOptions{
			Defs:            []*Def{dZero},
			RunID:           "r-zero",
			StateRoot:       stateZero,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: pZero,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		runZ, err := eZero.Run(dZero, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c-zero", Program: true}
		insZ, err := eZero.HandOutAs(runZ, 1, co)
		if err != nil || len(insZ) != 1 {
			t.Fatalf("HandOutAs zero = %v, %v", insZ, err)
		}
		spZ, err := eZero.Spawn(runZ, insZ[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eZero.PromptClaim(runZ, insZ[0].Name, insZ[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := eZero.Done(runZ, insZ[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 17}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pZero.outPath(spZ.Pid), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		pZero.setExited(spZ.Pid)
		eZero.DrainEndedHeadless(runZ, time.Second)
		recsZ, err := ReadJournal(stateZero, runZ)
		if err != nil {
			t.Fatal(err)
		}
		eZero.DrainEndedHeadless(runZ, time.Second)
		recsZ2, err := ReadJournal(stateZero, runZ)
		if err != nil || len(recsZ2) != len(recsZ) {
			t.Fatalf("0-token DrainEndedHeadless was not idempotent: %d -> %d (err=%v)", len(recsZ), len(recsZ2), err)
		}
		repZ, err := eZero.Usage(runZ)
		if err != nil {
			t.Fatal(err)
		}
		if rowZ, ok := findUnitRow(repZ, insZ[0].Name); !ok || rowZ.TotalTokens != 17 {
			t.Fatalf("0-token stream harvest overwrote explicit 17 tokens: %+v (ok=%v)", rowZ, ok)
		}

		// Case B: --headless-cmd run seals store_meta.usage_seq/usage_complete even when custom command process is still running at Done.
		dCmd := mkDef("hl-custom-cmd")
		stateCmd := t.TempDir()
		pCmd := newUsageTestHeadlessProc()
		binCmd := filepath.Join(t.TempDir(), "custom-claude")
		if err := os.WriteFile(binCmd, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		eCmd := NewEngine(FileJournal(stateCmd), NewAdapters(), EngineOptions{
			Defs:            []*Def{dCmd},
			RunID:           "r-cmd-hl",
			StateRoot:       stateCmd,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			Headless:        &HeadlessConfig{Cmd: map[string][]string{"claude": {binCmd, "{prompt_file}"}}},
			HeadlessProcess: pCmd,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		runC, err := eCmd.Run(dCmd, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		insC, err := eCmd.HandOutAs(runC, 1, co)
		if err != nil || len(insC) != 1 {
			t.Fatalf("HandOutAs cmd = %v, %v", insC, err)
		}
		if _, err := eCmd.Spawn(runC, insC[0].Claim, co, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := eCmd.PromptClaim(runC, insC[0].Name, insC[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := eCmd.Done(runC, insC[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		dbCmd, err := sql.Open("sqlite", filepath.Join(stateCmd, "runs", string(runC), "run.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer dbCmd.Close()
		var cmdCachedSeq int64
		var cmdUsageSeq int64
		var cmdUsageComplete int
		if err := dbCmd.QueryRow(`SELECT cached_seq, CAST(usage_seq AS INTEGER), usage_complete FROM store_meta WHERE id = 1`).Scan(&cmdCachedSeq, &cmdUsageSeq, &cmdUsageComplete); err != nil {
			t.Fatal(err)
		}
		if cmdUsageSeq != cmdCachedSeq || cmdUsageComplete != 1 {
			t.Fatalf("--headless-cmd completed run store_meta = (usage_seq=%d, usage_complete=%d), want (%d, 1)", cmdUsageSeq, cmdUsageComplete, cmdCachedSeq)
		}
	})
}

type usageSnapshotWorld struct{}

func (usageSnapshotWorld) Ops() []string                                         { return []string{"world.read"} }
func (usageSnapshotWorld) Read(string, ObservationDesc) (json.RawMessage, error) { return nil, nil }
func (usageSnapshotWorld) Apply(string, ExternalEffect) (json.RawMessage, error) { return nil, nil }
func (usageSnapshotWorld) Check(string, ExternalEffect) (EffectStatus, error)    { return EffectDone, nil }
func (usageSnapshotWorld) SnapshotPreflight(SnapshotRequest) error               { return nil }
func (usageSnapshotWorld) SnapshotStamp(SnapshotRequest) (string, error) {
	return "stable", nil
}
func (usageSnapshotWorld) Snapshot(SnapshotRequest) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (usageSnapshotWorld) Restore(q RestoreRequest, _ json.RawMessage) error {
	return os.MkdirAll(q.Workspace, 0o700)
}

func TestUsageForkSnapshotExcludesForkOrphansClearsRetiredHeadlessAndResetsCoord(t *testing.T) {
	type (
		prepStep    struct{}
		fanStep     struct{}
		rootDone    struct{}
		rootStopped struct{}
		natStep     struct{}
		hlStep      struct{}
		qMapStep    struct{}
		afterQStep  struct{}
		qSeatStep   struct{}
		childOK     struct{}
		childStop   struct{}
		qItem       struct{ Key string }
		nodeIn      struct{ Key string }
		ans         struct{ OK bool }
	)

	// Child template 1: native agent.
	natDef := New("fork-nat")
	natA := NewAgent[natStep, ans](natDef)
	natA.n.labels = []string{"nat"}
	natOK := NewTerminal[childOK](natDef, Success)
	natStop := NewTerminal[childStop](natDef, Stopped)
	natDef.OnFailure(Blocked, natStop)
	natA.Spec(PromptText("native work"), Retry[natStep](Const(2), natA.To(natStop, "exhausted")).NoRecovery())
	natToOK := natA.To(natOK, "ok")
	natA.Route(func(ans, Ctx) Edge[natStep] { return natToOK }, natToOK)
	Yield(natOK, func(Ctx) ans { return ans{OK: true} })
	Yield(natStop, func(Ctx) ans { return ans{} })
	natTyped := Typed[nodeIn, ans](natDef).Def()

	// Child template 2: headless agent (on codex while coordinator is claude).
	hlDef := New("fork-hl")
	hlA := NewAgent[hlStep, ans](hlDef)
	hlA.n.labels = []string{"hl"}
	hlOK := NewTerminal[childOK](hlDef, Success)
	hlStop := NewTerminal[childStop](hlDef, Stopped)
	hlDef.OnFailure(Blocked, hlStop)
	hlDef.OnFailure(Unavailable, hlStop)
	hlA.Spec(PromptText("headless work"), Retry[hlStep](Const(2), hlA.To(hlStop, "exhausted")).NoRecovery())
	hlToOK := hlA.To(hlOK, "ok")
	hlA.Route(func(ans, Ctx) Edge[hlStep] { return hlToOK }, hlToOK)
	hlA.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
	Yield(hlOK, func(Ctx) ans { return ans{OK: true} })
	Yield(hlStop, func(Ctx) ans { return ans{} })
	hlTyped := Typed[nodeIn, ans](hlDef).Def()

	// Child template 3: Quorum(1) map of 2 seats -> afterQStep (checkpoint taken
	// before afterQStep while the losing seat is Settled && live+claimed).
	qSeatDef := New("fork-qseat")
	qSeatA := NewAgent[qSeatStep, ans](qSeatDef)
	qSeatA.n.labels = []string{"qseat"}
	qSeatOK := NewTerminal[childOK](qSeatDef, Success)
	qSeatStop := NewTerminal[childStop](qSeatDef, Stopped)
	qSeatDef.OnFailure(Blocked, qSeatStop)
	qSeatA.Spec(PromptText("quorum seat"), Retry[qSeatStep](Const(1), qSeatA.To(qSeatStop, "exhausted")).NoRecovery())
	qSeatToOK := qSeatA.To(qSeatOK, "ok")
	qSeatA.Route(func(ans, Ctx) Edge[qSeatStep] { return qSeatToOK }, qSeatToOK)
	Yield(qSeatOK, func(Ctx) ans { return ans{OK: true} })
	Yield(qSeatStop, func(Ctx) ans { return ans{} })

	qDef := New("fork-quorum")
	qMap := NewMap[qMapStep, qItem, string, ans](qDef, FromValues(qItem{Key: "q1"}, qItem{Key: "q2"}), func(i qItem) string { return i.Key }, Typed[qItem, ans](qSeatDef))
	afterQ := NewAgent[afterQStep, ans](qDef)
	afterQ.n.labels = []string{"postq"}
	qOK := NewTerminal[childOK](qDef, Success)
	qStop := NewTerminal[childStop](qDef, Stopped)
	qDef.OnFailure(Blocked, qStop)
	qMap.Join(Quorum(1), qMap.To(afterQ, "met"), qMap.To(qStop, "partial"))
	afterQ.Spec(PromptText("after quorum"), Retry[afterQStep](Const(1), afterQ.To(qStop, "exhausted")).NoRecovery())
	afterQToOK := afterQ.To(qOK, "ok")
	afterQ.Route(func(ans, Ctx) Edge[afterQStep] { return afterQToOK }, afterQToOK)
	Yield(qOK, func(Ctx) ans { return ans{OK: true} })
	Yield(qStop, func(Ctx) ans { return ans{} })
	qTyped := Typed[nodeIn, ans](qDef).Def()

	// Root def: prep (headless) -> fan (SpawnGraph with native, headless, quorum) -> rootDone.
	root := New("fork-usage").Labels("root")
	prep := NewAgent[prepStep, ans](root)
	prep.n.labels = []string{"prep"}
	fan := NewSpawnGraph[fanStep](root, func(Ctx) (GraphSpec, error) {
		return GraphSpec{Nodes: []NodeSpec{
			{ID: "nat", Template: "nat", Input: nodeIn{Key: "nat"}},
			{ID: "hl", Template: "hl", Input: nodeIn{Key: "hl"}},
			{ID: "q", Template: "q", Input: nodeIn{Key: "q"}},
		}}, nil
	})
	fan.Template("nat", natTyped).Template("hl", hlTyped).Template("q", qTyped)
	fan.Bounds(GraphBounds{MaxNodes: 5, MaxDepth: 2, MaxExpandRounds: 1})
	done := NewTerminal[rootDone](root, Success)
	stopped := NewTerminal[rootStopped](root, Stopped)
	root.OnFailure(Blocked, stopped)
	root.OnFailure(Unavailable, stopped)

	prep.Spec(PromptText("prep headless"), Retry[prepStep](Const(1), prep.To(stopped, "exhausted")).NoRecovery())
	prep.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
	prepToFan := prep.To(fan, "ok")
	prep.Route(func(ans, Ctx) Edge[prepStep] { return prepToFan }, prepToFan)
	fan.Join(AllOK(), fan.To(done, "met"), fan.To(stopped, "partial"))

	ws := t.TempDir()
	stateDir := t.TempDir()
	reg := NewAdapters()
	if err := reg.Register(usageSnapshotWorld{}); err != nil {
		t.Fatal(err)
	}
	srcProc := newUsageTestHeadlessProc()
	var srcStoppedPids []int
	srcProc.onStop = func(pid int, _ string) {
		srcStoppedPids = append(srcStoppedPids, pid)
	}
	srcRoot := t.TempDir()
	srcCoordPath := claudeCoordTranscriptPath(srcRoot, "coord-src")
	writeClaudeTranscriptFile(t, srcCoordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "src-pre", in: 400, out: 100})

	opts := EngineOptions{
		Defs:            []*Def{root},
		RunID:           "fork-u1",
		StateRoot:       stateDir,
		Workspace:       ws,
		Harness:         "claude",
		Snapshots:       true,
		RunDir:          func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		HeadlessProcess: srcProc,
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}
	e := NewEngine(FileJournal(stateDir), reg, opts).(*Engine)
	run, err := e.Run(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coSrc := Coordinator{Harness: "claude", Session: "coord-src", Root: srcRoot}

	// Step 1: complete prep#1 headlessly while leaving srcProc running so
	// st.retiredHeadless["prep#1"] is non-nil and unfinalized at the fork point.
	insPrep, err := e.HandOutAs(run, 1, coSrc)
	if err != nil || len(insPrep) != 1 {
		t.Fatalf("HandOutAs prep = %v, %v", insPrep, err)
	}
	spPrep, err := e.Spawn(run, insPrep[0].Claim, coSrc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, insPrep[0].Name, insPrep[0].Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, insPrep[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 45}); err != nil {
		t.Fatal(err)
	}
	if spPrep.Pid == 0 {
		t.Fatal("expected non-zero prep headless pid")
	}

	// Grow source coordinator transcript before fanning out.
	writeClaudeTranscriptFile(t, srcCoordPath,
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "src-pre", in: 400, out: 100},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "src-mid", in: 200, out: 50},
	)

	// Step 2: hand out all 4 parallel units (nat, hl, q1, q2).
	insFan, err := e.HandOutAs(run, 5, coSrc)
	if err != nil || len(insFan) != 4 {
		t.Fatalf("HandOutAs fan = %d, %v", len(insFan), err)
	}
	var natIns, hlIns, q1Ins, q2Ins Instruction
	for _, in := range insFan {
		switch in.State {
		case "fork-nat/natStep":
			natIns = in
		case "fork-hl/hlStep":
			hlIns = in
		case "fork-quorum/fork-qseat/qSeatStep":
			if q1Ins.Name == "" {
				q1Ins = in
			} else {
				q2Ins = in
			}
		}
	}
	if natIns.Name == "" || hlIns.Name == "" || q1Ins.Name == "" || q2Ins.Name == "" {
		t.Fatalf("unexpected fan instructions: %+v", insFan)
	}

	// Claim all 4: natIns (native + transcript 900), hlIns (headless + stream 800),
	// q1Ins (will finish and settle Quorum(1)), q2Ins (settled late voter + transcript 700).
	natTranscript := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "nat-orphan.jsonl"), struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "nat-1", in: 800, out: 100})
	if _, err := e.PromptClaim(run, natIns.Name, natIns.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StartedNote(run, natIns.Name, Claim{Harness: "claude", Session: "s-nat-orphan", Agent: "a-nat", Transcript: natTranscript}); err != nil {
		t.Fatal(err)
	}

	spHL, err := e.Spawn(run, hlIns.Claim, coSrc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, hlIns.Name, hlIns.Claim); err != nil {
		t.Fatal(err)
	}
	hlOrphanStream := `{"type":"turn.completed","usage":{"input_tokens":700,"cached_input_tokens":0,"output_tokens":100}}` + "\n"
	if err := os.WriteFile(srcProc.outPath(spHL.Pid), []byte(hlOrphanStream), 0o600); err != nil {
		t.Fatal(err)
	}

	q2Transcript := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "q2-orphan.jsonl"), struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "q2-1", in: 600, out: 100})
	if _, err := e.PromptClaim(run, q1Ins.Name, q1Ins.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, q2Ins.Name, q2Ins.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StartedNote(run, q2Ins.Name, Claim{Harness: "claude", Session: "s-q2-orphan", Agent: "a-q2", Transcript: q2Transcript}); err != nil {
		t.Fatal(err)
	}

	// Completing q1Ins settles Quorum(1) (marking q2Ins Settled && Running:true)
	// and transitions the quorum child to afterQStep, taking a WorldSnapshot while
	// natIns, hlIns, and q2Ins are all live and claimed, and prep#1 is in retiredHeadless.
	if _, err := e.Done(run, q1Ins.Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 60}); err != nil {
		t.Fatal(err)
	}
	// Trigger issuing afterQStep so a fresh WorldSnapshot is recorded while
	// natIns, hlIns, and settled q2Ins are all live and claimed.
	if _, err := e.HandOutAs(run, 1, coSrc); err != nil {
		t.Fatal(err)
	}

	srcRecs, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	var snapSeq int64
	for _, r := range srcRecs {
		if r.Kind == JournalWorldSnapshot {
			var w WorldSnapshotData
			if json.Unmarshal(r.Data, &w) == nil && w.Unavailable == "" {
				snapSeq = r.Seq
			}
		}
	}
	if snapSeq == 0 {
		t.Fatal("no available WorldSnapshot recorded before afterQStep")
	}

	// Verify source state has non-nil retiredHeadless before forking.
	if err := e.withReadOnly(run, func(c *cycle) error {
		if _, ok := c.st.retiredHeadless[insPrep[0].Name]; !ok {
			t.Fatalf("source st.retiredHeadless missing %q before fork: %+v", insPrep[0].Name, c.st.retiredHeadless)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Fork at the checkpoint!
	fork, err := e.ForkSnapshot(run, snapSeq, filepath.Join(t.TempDir(), "fork"))
	if err != nil {
		t.Fatalf("ForkSnapshot: %v", err)
	}

	forkProc := newUsageTestHeadlessProc()
	forkOpts := opts
	forkOpts.Workspace = fork.Workspace
	forkOpts.StateRoot = fork.StateDir
	forkOpts.RunDir = func(r RunID) string { return filepath.Join(fork.StateDir, "runs", string(r)) }
	forkOpts.HeadlessProcess = forkProc
	fe := NewEngine(FileJournal(fork.StateDir), reg, forkOpts).(*Engine)

	// Immediately after ForkSnapshot (folding JournalRewound):
	// - retiredHeadless must be cleared
	// - coordSpans and activeCoordSpan must be cleared (source coordinator not inherited)
	// - forkOrphans must contain natIns, hlIns, and q2Ins
	if err := fe.withReadOnly(fork.Run, func(c *cycle) error {
		if len(c.st.retiredHeadless) != 0 {
			t.Fatalf("fork st.retiredHeadless = %+v, want empty after rewind", c.st.retiredHeadless)
		}
		if len(c.st.coordSpans) != 0 || c.st.activeCoordSpan != 0 {
			t.Fatalf("fork st.coordSpans = %+v (active=%d), want empty after ForkSnapshot", c.st.coordSpans, c.st.activeCoordSpan)
		}
		for _, wantOrphan := range []string{natIns.Name, hlIns.Name, q2Ins.Name} {
			if !c.st.forkOrphans[wantOrphan] {
				t.Fatalf("fork st.forkOrphans missing %q: %+v", wantOrphan, c.st.forkOrphans)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Drive the fork with a fresh coordinator session that already has 1000 pre-fork tokens.
	forkRoot := t.TempDir()
	forkCoordPath := claudeCoordTranscriptPath(forkRoot, "coord-fork")
	writeClaudeTranscriptFile(t, forkCoordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "fk-pre", in: 800, out: 200})
	coFork := Coordinator{Harness: "claude", Session: "coord-fork", Root: forkRoot}

	// First HandOutAs in the fork triggers loseForkOrphans():
	// - natIns & hlIns -> AttemptLost(LostCauseFork), reissued as #2
	// - q2Ins (settled late voter) -> Withdrawn (fork orphan), NOT reissued
	// - afterQStep -> offered
	forkIns, err := fe.HandOutAs(fork.Run, 5, coFork)
	if err != nil || len(forkIns) != 3 {
		t.Fatalf("fork HandOutAs = %d (%+v), err=%v; want 3 (nat#2, hl#2, afterQ#1)", len(forkIns), forkIns, err)
	}

	// Confirm the fork journal recorded LostCauseFork for natIns & hlIns and Withdrawn for q2Ins.
	forkRecs, err := ReadJournal(fork.StateDir, fork.Run)
	if err != nil {
		t.Fatal(err)
	}
	lostForkNames := map[string]bool{}
	withdrawnForkNames := map[string]bool{}
	for _, r := range forkRecs {
		switch r.Kind {
		case JournalAttemptLost:
			var d AttemptLostData
			if json.Unmarshal(r.Data, &d) == nil && d.Cause == LostCauseFork {
				lostForkNames[d.Name] = true
			}
		case JournalWithdrawn:
			var d WithdrawnData
			if json.Unmarshal(r.Data, &d) == nil {
				withdrawnForkNames[d.Name] = true
			}
		}
	}
	if !lostForkNames[natIns.Name] || !lostForkNames[hlIns.Name] {
		t.Fatalf("expected LostCauseFork for %q and %q, got %+v", natIns.Name, hlIns.Name, lostForkNames)
	}
	if !withdrawnForkNames[q2Ins.Name] {
		t.Fatalf("expected fork-orphan Withdrawn for settled %q, got %+v", q2Ins.Name, withdrawnForkNames)
	}

	// Complete the 3 post-fork units: nat#2 (40), hl#2 (headless stream 50), afterQ#1 (30).
	var nat2, hl2, afterQIns Instruction
	for _, in := range forkIns {
		switch in.State {
		case "fork-nat/natStep":
			nat2 = in
		case "fork-hl/hlStep":
			hl2 = in
		case "fork-quorum/afterQStep":
			afterQIns = in
		}
	}
	if nat2.Name == "" || hl2.Name == "" || afterQIns.Name == "" {
		t.Fatalf("unexpected fork instructions: %+v", forkIns)
	}

	if _, err := fe.PromptClaim(fork.Run, nat2.Name, nat2.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := fe.Done(fork.Run, nat2.Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 40}); err != nil {
		t.Fatal(err)
	}

	spHL2, err := fe.Spawn(fork.Run, hl2.Claim, coFork, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fe.PromptClaim(fork.Run, hl2.Name, hl2.Claim); err != nil {
		t.Fatal(err)
	}
	hl2Stream := `{"type":"turn.completed","usage":{"input_tokens":40,"cached_input_tokens":0,"output_tokens":10}}` + "\n"
	if err := os.WriteFile(forkProc.outPath(spHL2.Pid), []byte(hl2Stream), 0o600); err != nil {
		t.Fatal(err)
	}
	forkProc.setExited(spHL2.Pid)
	if _, err := fe.Done(fork.Run, hl2.Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Grow fork coordinator transcript by +120 tokens (1000 -> 1120) before final Done.
	writeClaudeTranscriptFile(t, forkCoordPath,
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "fk-pre", in: 800, out: 200},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "fk-post", in: 90, out: 30},
	)

	if _, err := fe.PromptClaim(fork.Run, afterQIns.Name, afterQIns.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := fe.Done(fork.Run, afterQIns.Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 30}); err != nil {
		t.Fatal(err)
	}

	fe.DrainEndedHeadless(fork.Run, time.Second)
	if len(srcStoppedPids) != 0 {
		t.Fatalf("fork unexpectedly stopped source headless pids: %v", srcStoppedPids)
	}

	rep, err := fe.Usage(fork.Run)
	if err != nil {
		t.Fatalf("fork Usage: %v", err)
	}
	if rep.Phase != RunEnded {
		t.Fatalf("fork Usage phase = %q, want %q", rep.Phase, RunEnded)
	}

	// Fork orphans (native, headless, and settled late voter) must all be excluded.
	for _, excluded := range []string{natIns.Name, hlIns.Name, q2Ins.Name} {
		if row, found := findUnitRow(rep, excluded); found {
			t.Fatalf("fork orphan %q leaked into UsageReport: %+v", excluded, row)
		}
	}

	wantTokens := map[string]int64{
		insPrep[0].Name: 45,
		q1Ins.Name:      60,
		nat2.Name:       40,
		hl2.Name:        50,
		afterQIns.Name:  30,
		"coordinator":   120,
	}
	for name, want := range wantTokens {
		row, ok := findUnitRow(rep, name)
		if !ok {
			t.Fatalf("missing unit row %q in fork UsageReport: %+v", name, rep.Units)
		}
		if row.TotalTokens != want {
			t.Fatalf("unit %q TotalTokens = %d, want %d (row=%+v)", name, row.TotalTokens, want, row)
		}
	}
	if rep.Total.UnitCount != 6 || rep.Total.TotalTokens != 345 {
		t.Fatalf("fork Total = %+v, want UnitCount=6 TotalTokens=345", rep.Total)
	}
}

func TestUsageRewindIntoResetsCoordinatorBaselineAndExcludesPostCheckpointWork(t *testing.T) {
	type (
		step1       struct{}
		step2       struct{}
		doneStep    struct{}
		stoppedStep struct{}
		ans         struct{ OK bool }
	)

	d := New("rewind-into-usage").Labels("rw")
	a1 := NewAgent[step1, ans](d)
	a1.n.labels = []string{"phase1"}
	a2 := NewAgent[step2, ans](d)
	a2.n.labels = []string{"phase2"}
	done := NewTerminal[doneStep](d, Success)
	stopped := NewTerminal[stoppedStep](d, Stopped)
	d.OnFailure(Blocked, stopped)
	d.OnFailure(Unavailable, stopped)

	a1.Spec(PromptText("step 1 headless"), Retry[step1](Const(1), a1.To(stopped, "exhausted")).NoRecovery())
	a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
	a1ToA2 := a1.To(a2, "next")
	a1.Route(func(ans, Ctx) Edge[step1] { return a1ToA2 }, a1ToA2)

	a2.Spec(PromptText("step 2 native"), Retry[step2](Const(1), a2.To(stopped, "exhausted")).NoRecovery())
	a2ToDone := a2.To(done, "ok")
	a2.Route(func(ans, Ctx) Edge[step2] { return a2ToDone }, a2ToDone)

	ws := t.TempDir()
	stateDir := t.TempDir()
	reg := NewAdapters()
	if err := reg.Register(usageSnapshotWorld{}); err != nil {
		t.Fatal(err)
	}
	srcProc := newUsageTestHeadlessProc()
	srcRoot := t.TempDir()
	srcCoordPath := claudeCoordTranscriptPath(srcRoot, "coord-src-rw")
	writeClaudeTranscriptFile(t, srcCoordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "rw-src-pre", in: 300, out: 100})

	opts := EngineOptions{
		Defs:            []*Def{d},
		RunID:           "rw-into-1",
		StateRoot:       stateDir,
		Workspace:       ws,
		Harness:         "claude",
		Snapshots:       true,
		RunDir:          func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		HeadlessProcess: srcProc,
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}
	e := NewEngine(FileJournal(stateDir), reg, opts).(*Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coSrc := Coordinator{Harness: "claude", Session: "coord-src-rw", Root: srcRoot}

	// Complete step1#1 headlessly (process left running so retiredHeadless is non-nil).
	ins1, err := e.HandOutAs(run, 1, coSrc)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs step1 = %v, %v", ins1, err)
	}
	if _, err := e.Spawn(run, ins1[0].Claim, coSrc, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 45}); err != nil {
		t.Fatal(err)
	}

	// Grow source coordinator transcript and fail step2#1 so the run dies.
	writeClaudeTranscriptFile(t, srcCoordPath,
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "rw-src-pre", in: 300, out: 100},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "rw-src-die", in: 200, out: 50},
	)
	ins2, err := e.HandOutAs(run, 1, coSrc)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs step2 = %v, %v", ins2, err)
	}
	deadTranscript := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "step2-dead.jsonl"), struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "dead-1", in: 250, out: 50})
	if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StartedNote(run, ins2[0].Name, Claim{Harness: "claude", Session: "s-dead", Agent: "a-dead", Transcript: deadTranscript}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Failed(run, ins2[0].Name, "boom"); err != nil {
		t.Fatal(err)
	}

	// RewindInto("died") restores the checkpoint before step2.
	rewound, err := e.RewindInto(run, "died", filepath.Join(t.TempDir(), "rewind"))
	if err != nil {
		t.Fatalf("RewindInto(died): %v", err)
	}

	rwOpts := opts
	rwOpts.Workspace = rewound.Workspace
	rwOpts.StateRoot = rewound.StateDir
	rwOpts.RunDir = func(r RunID) string { return filepath.Join(rewound.StateDir, "runs", string(r)) }
	rwOpts.HeadlessProcess = newUsageTestHeadlessProc()
	re := NewEngine(FileJournal(rewound.StateDir), reg, rwOpts).(*Engine)

	// Confirm retiredHeadless & source coordinator were cleared on rewind.
	if err := re.withReadOnly(rewound.Run, func(c *cycle) error {
		if len(c.st.retiredHeadless) != 0 || len(c.st.coordSpans) != 0 || c.st.activeCoordSpan != 0 {
			t.Fatalf("post-RewindInto state not cleared: retiredHeadless=%+v coordSpans=%+v activeCoordSpan=%d", c.st.retiredHeadless, c.st.coordSpans, c.st.activeCoordSpan)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Drive the rewound run with a fresh coordinator (2000 -> 2085, delta = 85).
	rwRoot := t.TempDir()
	rwCoordPath := claudeCoordTranscriptPath(rwRoot, "coord-rw-fresh")
	writeClaudeTranscriptFile(t, rwCoordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "rw-pre", in: 1600, out: 400})
	coRW := Coordinator{Harness: "claude", Session: "coord-rw-fresh", Root: rwRoot}

	rwIns, err := re.HandOutAs(rewound.Run, 1, coRW)
	if err != nil || len(rwIns) != 1 || rwIns[0].State != "step2" {
		t.Fatalf("rewound HandOutAs = %+v, %v", rwIns, err)
	}
	if _, err := re.PromptClaim(rewound.Run, rwIns[0].Name, rwIns[0].Claim); err != nil {
		t.Fatal(err)
	}
	writeClaudeTranscriptFile(t, rwCoordPath,
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "rw-pre", in: 1600, out: 400},
		struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "rw-post", in: 60, out: 25},
	)
	if _, err := re.Done(rewound.Run, rwIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 75}); err != nil {
		t.Fatal(err)
	}

	rep, err := re.Usage(rewound.Run)
	if err != nil {
		t.Fatalf("rewound Usage: %v", err)
	}
	if rep.Phase != RunEnded {
		t.Fatalf("rewound Usage phase = %q, want %q", rep.Phase, RunEnded)
	}
	for name, want := range map[string]int64{ins1[0].Name: 45, rwIns[0].Name: 75, "coordinator": 85} {
		row, ok := findUnitRow(rep, name)
		if !ok || row.TotalTokens != want {
			t.Fatalf("rewound unit %q = %+v (ok=%v), want TotalTokens=%d", name, row, ok, want)
		}
	}
	if rep.Total.UnitCount != 3 || rep.Total.TotalTokens != 205 {
		t.Fatalf("rewound Total = %+v, want UnitCount=3 TotalTokens=205", rep.Total)
	}

	// Verify SQLite usage_units / usage_by_label in the rewound run.db match.
	db, err := sql.Open("sqlite", filepath.Join(rewound.StateDir, "runs", string(rewound.Run), "run.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var unitCount int
	var totalTokens int64
	if err := db.QueryRow(`SELECT unit_count, total_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(rewound.Run)).Scan(&unitCount, &totalTokens); err != nil {
		t.Fatal(err)
	}
	if unitCount != 3 || totalTokens != 205 {
		t.Fatalf("rewound SQLite TOTAL = (units=%d, tokens=%d), want (3, 205)", unitCount, totalTokens)
	}
}

type captureOrderHeadlessProc struct {
	*usageTestHeadlessProc
	onState func(HeadlessStartedData)
}

func (p *captureOrderHeadlessProc) State(h HeadlessStartedData) HeadlessState {
	if p.onState != nil {
		p.onState(h)
	}
	return p.usageTestHeadlessProc.State(h)
}

func TestCaptureUnitUsagePollsExitBeforeReadingHeadlessStream(t *testing.T) {
	type (
		workStep    struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	finalStream := `{"type":"system","subtype":"init","model":"claude-opus-4-6"}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":300,"output_tokens":200},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.50}}}` + "\n"
	partialStream := `{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":80,"output_tokens":40},"content":[{"type":"text","text":"working"}]}}` + "\n"

	cases := []struct {
		name           string
		initialStream  string
		explicitTokens int
	}{
		{
			name:           "empty_before_exit",
			initialStream:  "",
			explicitTokens: 0,
		},
		{
			name:           "stale_pre_exit_partial_with_explicit_tokens",
			initialStream:  partialStream,
			explicitTokens: 120,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := New("capture-order-" + tc.name)
			a := NewAgent[workStep, ans](d)
			done := NewTerminal[doneStep](d, Success)
			stopped := NewTerminal[stoppedStep](d, Stopped)
			d.OnFailure(Blocked, stopped)
			d.OnFailure(Unavailable, stopped)
			a.Spec(PromptText("do headless work"), Retry[workStep](Const(1), a.To(stopped, "exhausted")))
			toDone := a.To(done, "ok")
			a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

			stateDir := t.TempDir()
			baseProc := newUsageTestHeadlessProc()
			var (
				donePhase  bool
				streamRead bool
				order      []string
			)
			proc := &captureOrderHeadlessProc{
				usageTestHeadlessProc: baseProc,
				onState: func(h HeadlessStartedData) {
					if !donePhase {
						return
					}
					order = append(order, "state")
					// Simulate the TOCTOU window: if captureUnitUsage read hs.Out
					// before polling exit state, the child flushes its final result
					// and exits between the read and the poll.
					if streamRead {
						if err := os.WriteFile(h.Out, []byte(finalStream), 0o600); err != nil {
							t.Errorf("write final stream in race window: %v", err)
						}
						baseProc.setExited(h.Pid)
					}
				},
			}

			e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           RunID("hl-order-" + tc.name),
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)

			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: "codex", Session: "coord-" + tc.name, Program: true}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs = %v, %v", ins, err)
			}
			sp, err := e.Spawn(run, ins[0].Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}
			outPath := baseProc.outPath(sp.Pid)
			if err := os.WriteFile(outPath, []byte(tc.initialStream), 0o600); err != nil {
				t.Fatal(err)
			}

			readHeadlessStreamHook = func(_, out string) {
				if donePhase && out == outPath {
					order = append(order, "read")
					streamRead = true
				}
			}
			defer func() { readHeadlessStreamHook = nil }()

			donePhase = true
			if _, err := e.Done(run, ins[0].Name, Submission{
				Output: json.RawMessage(`{"OK":true}`),
				Tokens: tc.explicitTokens,
			}); err != nil {
				t.Fatal(err)
			}
			donePhase = false

			if len(order) < 2 || order[0] != "state" || order[1] != "read" {
				t.Fatalf("captureUnitUsage call order = %v, want state before read", order)
			}

			// Child now flushes its final stream-json result and exits.
			if err := os.WriteFile(outPath, []byte(finalStream), 0o600); err != nil {
				t.Fatal(err)
			}
			baseProc.setExited(sp.Pid)

			e.DrainEndedHeadless(run, time.Second)
			rep, err := e.Usage(run)
			if err != nil {
				t.Fatalf("Usage: %v", err)
			}
			row, ok := findUnitRow(rep, ins[0].Name)
			if !ok {
				t.Fatalf("unit %q missing from UsageReport: %+v", ins[0].Name, rep.Units)
			}
			if row.TotalTokens != 500 || !row.CostReported || row.CostUSD != 0.50 || row.Model != "claude-opus-4-6" {
				t.Fatalf("final harvested row = %+v, want TotalTokens=500 CostReported=true CostUSD=0.50 Model=claude-opus-4-6", row)
			}
		})
	}
}

// freshPathCoordTestAdapter resolves deterministic coordinator transcript paths
// before the file is created on disk so tests can exercise os.ErrNotExist on a
// resolved transcript path during baseline capture.
type freshPathCoordTestAdapter struct {
	harness.Generic
}

func (freshPathCoordTestAdapter) Name() string { return "fresh-path-coord-test" }

func (a freshPathCoordTestAdapter) Transcripts() harness.TranscriptReader { return a }
func (a freshPathCoordTestAdapter) Telemetry() harness.Telemetry          { return a }
func (freshPathCoordTestAdapter) Resolve(string, string, []harness.Want) map[harness.Want]harness.Child {
	return nil
}
func (freshPathCoordTestAdapter) EndVerdict(string) harness.EndVerdict { return harness.EndNo }
func (freshPathCoordTestAdapter) ChildLive(string) (bool, error)       { return false, nil }
func (freshPathCoordTestAdapter) ReadAny(string, []string) (bool, bool) {
	return false, false
}
func (freshPathCoordTestAdapter) InspectCoordinator(string, []string) harness.CoordinatorEvidence {
	return harness.CoordinatorEvidence{}
}

func (freshPathCoordTestAdapter) CoordinatorTranscript(root, session string) string {
	if root == "" || session == "" {
		return ""
	}
	return filepath.Join(root, session+".jsonl")
}

func (freshPathCoordTestAdapter) Usage(path string) (int, bool) {
	return harness.For("claude").Transcripts().Telemetry().Usage(path)
}

func (freshPathCoordTestAdapter) Tail(path string) (string, string) {
	return harness.For("claude").Transcripts().Telemetry().Tail(path)
}

func (freshPathCoordTestAdapter) UsageDetail(path string) (harness.Usage, bool) {
	u, ok := harness.For("claude").Transcripts().Telemetry().UsageDetail(path)
	if !ok {
		return harness.Usage{}, false
	}
	u.Harness = "fresh-path-coord-test"
	return u, true
}

func init() {
	if err := harness.Register(freshPathCoordTestAdapter{}); err != nil {
		panic(err)
	}
}

func writeClaudeTranscriptWithCost(t *testing.T, path string, msgs ...struct {
	id      string
	in, out int
	costUSD float64
}) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	for i, m := range msgs {
		id := m.id
		if id == "" {
			id = "msg-" + strconv.Itoa(i+1)
		}
		line, err := json.Marshal(map[string]any{
			"type":    "assistant",
			"costUSD": m.costUSD,
			"message": map[string]any{
				"id":    id,
				"model": "claude-opus-4-6",
				"usage": map[string]any{
					"input_tokens":  m.in,
					"output_tokens": m.out,
				},
				"content": []map[string]any{{"type": "text", "text": "ok"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, line...)
		raw = append(raw, '\n')
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCoordinatorBaselineFreshUnavailableAndKnownSubtraction(t *testing.T) {
	type (
		step1    struct{}
		ans      struct{ OK bool }
		doneStep struct{}
		stopStep struct{}
	)
	mkDef := func(name string) *Def {
		d := New(name)
		a := NewAgent[step1, ans](d).Labels("worker")
		done := NewTerminal[doneStep](d, Success)
		stop := NewTerminal[stopStep](d, Stopped)
		d.OnFailure(Blocked, stop)
		a.Spec(PromptText("work"), Retry[step1](Const(1), a.To(stop, "exhausted")).NoRecovery())
		a.Then(a.To(done, "ok"))
		return d
	}

	// 1. Unavailable baseline at bind (missing resolved path, malformed non-empty file,
	// or unreadable file) + later reused session final of 1,010 tokens & $0.11:
	// must set CoordinatorPartial=true and exclude the unattributable 1,010 tokens / $0.11
	// from totals, label rows, and SQLite usage_units / usage_by_label.
	for _, tc := range []struct {
		name        string
		harnessName string
		setupBind   func(t *testing.T, coordRoot, session string) (coordPath string, cleanup func())
	}{
		{
			name:        "unavailable_baseline_unresolved_path",
			harnessName: "claude",
			setupBind: func(t *testing.T, coordRoot, session string) (string, func()) {
				// claude's CoordinatorTranscript globs projects/*/<session>.jsonl and returns ""
				// when absent/inaccessible at bind.
				return claudeCoordTranscriptPath(coordRoot, session), func() {}
			},
		},
		{
			name:        "unavailable_baseline_malformed_nonempty_transcript",
			harnessName: "fresh-path-coord-test",
			setupBind: func(t *testing.T, coordRoot, session string) (string, func()) {
				p := filepath.Join(coordRoot, session+".jsonl")
				if err := os.WriteFile(p, []byte("not-valid-json\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return p, func() {}
			},
		},
		{
			name:        "unavailable_baseline_unreadable_transcript",
			harnessName: "fresh-path-coord-test",
			setupBind: func(t *testing.T, coordRoot, session string) (string, func()) {
				p := filepath.Join(coordRoot, session+".jsonl")
				if err := os.WriteFile(p, nil, 0o000); err != nil {
					t.Fatal(err)
				}
				return p, func() { _ = os.Chmod(p, 0o600) }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unavailable_baseline_unreadable_transcript" && os.Geteuid() == 0 {
				t.Skip("root bypasses chmod 0000 read checks")
			}
			d := mkDef("coord-unavail-" + tc.name)
			stateDir := t.TempDir()
			ws := t.TempDir()
			coordRoot := t.TempDir()
			session := "reused-sess"
			coordPath, cleanup := tc.setupBind(t, coordRoot, session)
			defer cleanup()

			e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
				Defs:      []*Def{d},
				StateRoot: stateDir,
				Workspace: ws,
				Harness:   tc.harnessName,
			}).(*Engine)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: tc.harnessName, Session: session, Root: coordRoot}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs = %v, %v", ins, err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}

			// Reused session transcript becomes available before Done with 1,010 tokens and $0.11.
			cleanup()
			writeClaudeTranscriptWithCost(t, coordPath, struct {
				id      string
				in, out int
				costUSD float64
			}{id: "pre-and-run", in: 900, out: 110, costUSD: 0.11})

			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
				t.Fatal(err)
			}

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if !rep.CoordinatorPartial {
				t.Fatalf("CoordinatorPartial = false, want true")
			}
			if cRow, ok := findUnitRow(rep, "coordinator"); ok {
				t.Fatalf("unattributable coordinator history unexpectedly included in Units: %+v", cRow)
			}
			if rep.Total.UnitCount != 1 || rep.Total.TotalTokens != 50 || rep.Total.CostUSD != 0 {
				t.Fatalf("Total = %+v, want 1 unit / 50 tokens / $0 (excluding 1,010 tokens & $0.11)", rep.Total)
			}
			for _, lu := range rep.ByLabel {
				if lu.Label == "coordinator" {
					t.Fatalf("ByLabel unexpectedly contains coordinator row: %+v", lu)
				}
			}

			// Verify rendered summary and JSON surface CoordinatorPartial=true.
			rendered := RenderUsage(rep)
			if !strings.Contains(rendered, "Note: coordinator usage is partial (baseline unavailable, or transcript rotated/compacted)\n") {
				t.Fatalf("RenderUsage missing partial note:\n%s", rendered)
			}
			rawJSON, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(rawJSON), `"coordinatorPartial":true`) {
				t.Fatalf("JSON missing coordinatorPartial:true: %s", string(rawJSON))
			}

			// Verify materialized SQLite usage_units and usage_by_label exclude the unattributable history.
			dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var coordUnitRows, coordLabelRows, totalUnits int
			var totalTokens int64
			var totalCost float64
			if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE run_id = ? AND unit_name = 'coordinator'`, string(run)).Scan(&coordUnitRows); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT COUNT(*) FROM usage_by_label WHERE run_id = ? AND is_total = 0 AND label = 'coordinator'`, string(run)).Scan(&coordLabelRows); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT unit_count, total_tokens, cost_usd FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&totalUnits, &totalTokens, &totalCost); err != nil {
				t.Fatal(err)
			}
			if coordUnitRows != 0 || coordLabelRows != 0 || totalUnits != 1 || totalTokens != 50 || totalCost != 0 {
				t.Fatalf("SQLite materialized = (coordUnits=%d, coordLabels=%d, totalUnits=%d, totalTokens=%d, totalCost=%v), want (0, 0, 1, 50, 0)",
					coordUnitRows, coordLabelRows, totalUnits, totalTokens, totalCost)
			}
		})
	}

	// 2. Legitimate fresh unflushed transcript: resolved transcript path does not exist yet
	// at bind (os.ErrNotExist) or is a 0-byte empty file -> positively established zero baseline,
	// exact attribution when flushed, CoordinatorPartial=false.
	for _, tc := range []struct {
		name        string
		harnessName string
		setupBind   func(t *testing.T, coordRoot, session string) string
	}{
		{
			name:        "fresh_unflushed_resolved_not_exist",
			harnessName: "fresh-path-coord-test",
			setupBind: func(t *testing.T, coordRoot, session string) string {
				// Path resolves deterministically via freshPathCoordTestAdapter, file does not exist yet.
				return filepath.Join(coordRoot, session+".jsonl")
			},
		},
		{
			name:        "fresh_empty_zero_byte_file",
			harnessName: "claude",
			setupBind: func(t *testing.T, coordRoot, session string) string {
				p := claudeCoordTranscriptPath(coordRoot, session)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := mkDef("coord-fresh-" + tc.name)
			stateDir := t.TempDir()
			ws := t.TempDir()
			coordRoot := t.TempDir()
			session := "fresh-sess"
			coordPath := tc.setupBind(t, coordRoot, session)

			e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
				Defs:      []*Def{d},
				StateRoot: stateDir,
				Workspace: ws,
				Harness:   tc.harnessName,
			}).(*Engine)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: tc.harnessName, Session: session, Root: coordRoot}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs = %v, %v", ins, err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}

			// Transcript flushes with final usage of 1,010 tokens & $0.11.
			writeClaudeTranscriptWithCost(t, coordPath, struct {
				id      string
				in, out int
				costUSD float64
			}{id: "m1", in: 900, out: 110, costUSD: 0.11})

			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
				t.Fatal(err)
			}

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if rep.CoordinatorPartial {
				t.Fatalf("CoordinatorPartial = true, want false for confirmed fresh baseline")
			}
			cRow, ok := findUnitRow(rep, "coordinator")
			if !ok || cRow.TotalTokens != 1010 || !cRow.CostReported || math.Abs(cRow.CostUSD-0.11) > 1e-9 || cRow.Partial {
				t.Fatalf("coordinator row = %+v (ok=%v), want 1010 tokens, $0.11, CostReported=true, Partial=false", cRow, ok)
			}
			if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 1060 || math.Abs(rep.Total.CostUSD-0.11) > 1e-9 {
				t.Fatalf("Total = %+v, want 2 units / 1060 tokens / $0.11", rep.Total)
			}
		})
	}

	// 3. Ordinary known before/after subtraction: non-zero baseline at bind + higher final
	// -> exact after - before attribution, CoordinatorPartial=false.
	t.Run("known_before_after_subtraction", func(t *testing.T) {
		d := mkDef("coord-known-sub")
		stateDir := t.TempDir()
		ws := t.TempDir()
		coordRoot := t.TempDir()
		session := "known-sess"
		coordPath := claudeCoordTranscriptPath(coordRoot, session)
		writeClaudeTranscriptWithCost(t, coordPath, struct {
			id      string
			in, out int
			costUSD float64
		}{id: "pre", in: 800, out: 200, costUSD: 0.10})

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: session, Root: coordRoot}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}

		writeClaudeTranscriptWithCost(t, coordPath,
			struct {
				id      string
				in, out int
				costUSD float64
			}{id: "pre", in: 800, out: 200, costUSD: 0.10},
			struct {
				id      string
				in, out int
				costUSD float64
			}{id: "run", in: 200, out: 50, costUSD: 0.04},
		)

		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.CoordinatorPartial {
			t.Fatalf("CoordinatorPartial = true, want false")
		}
		cRow, ok := findUnitRow(rep, "coordinator")
		if !ok || cRow.InputTokens != 200 || cRow.OutputTokens != 50 || cRow.TotalTokens != 250 || !cRow.CostReported || math.Abs(cRow.CostUSD-0.04) > 1e-9 || cRow.Partial {
			t.Fatalf("coordinator row = %+v (ok=%v), want 200 in / 50 out / 250 total / $0.04 / CostReported=true / Partial=false", cRow, ok)
		}
		if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 300 || math.Abs(rep.Total.CostUSD-0.04) > 1e-9 {
			t.Fatalf("Total = %+v, want 2 units / 300 tokens / $0.04", rep.Total)
		}
	})
}

func TestUsageSQLiteTurnCacheDropsForkParityAndV3SchemaUpgrade(t *testing.T) {
	type (
		s1          struct{}
		s2          struct{}
		s3          struct{}
		doneStep    struct{}
		stoppedStep struct{}
		ans         struct {
			OK bool `json:"OK"`
		}
	)
	d := New("sq-drop-fork-v4")
	d.labels = []string{"pipeline"}
	a1 := NewAgent[s1, ans](d)
	a1.n.labels = []string{"scout"}
	a2 := NewAgent[s2, ans](d)
	a2.n.labels = []string{"review"}
	a3 := NewAgent[s3, ans](d)
	a3.n.labels = []string{"finish"}
	done := NewTerminal[doneStep](d, Success)
	stopped := NewTerminal[stoppedStep](d, Stopped)
	d.OnFailure(Blocked, stopped)
	d.OnFailure(Unavailable, stopped)
	a1.Spec(PromptText("scout"), Retry[s1](Const(1), a1.To(stopped, "x")))
	toA2 := a1.To(a2, "next")
	a1.Route(func(ans, Ctx) Edge[s1] { return toA2 }, toA2)
	a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
	a2.Spec(PromptText("review"), Retry[s2](Const(1), a2.To(stopped, "x")))
	toA3 := a2.To(a3, "finish")
	a2.Route(func(ans, Ctx) Edge[s2] { return toA3 }, toA3)
	a2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")), ForkFrom(a1))
	a3.Spec(PromptText("finish"), Retry[s3](Const(1), a3.To(stopped, "x")))
	toDone := a3.To(done, "ok")
	a3.Route(func(ans, Ctx) Edge[s3] { return toDone }, toDone)

	stateDir := t.TempDir()
	ws := t.TempDir()
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := newUsageTestHeadlessProc()
	reg := NewAdapters()
	if err := reg.Register(usageSnapshotWorld{}); err != nil {
		t.Fatal(err)
	}
	mkEngine := func() *Engine {
		eng := NewEngine(FileJournal(stateDir), reg, EngineOptions{
			Defs:            []*Def{d},
			RunID:           "sq-v4",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			Snapshots:       true,
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
			RunDir: func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*Engine)
		eng.skipForkSessionVerify = true
		return eng
	}
	e := mkEngine()
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "coord-v4"}
	env := []string{"PATH=" + binDir}

	// Unit 1 (scout): 2 turns with a mid-session cache drop (10000 -> 3000 = 7000 lost), final context = 9200.
	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
	}
	sp1, err := e.SpawnWith(run, ins1[0].Claim, co, env, SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	stream1 := `{"type":"system","subtype":"init","session_id":"s-parent","model":"claude-opus-4-6"}` + "\n" +
		`{"type":"assistant","message":{"id":"t1","model":"claude-opus-4-6","usage":{"input_tokens":200,"cache_creation_input_tokens":10000,"cache_read_input_tokens":0,"output_tokens":30},"content":[{"type":"text","text":"turn1"}]}}` + "\n" +
		`{"type":"assistant","message":{"id":"t2","model":"claude-opus-4-6","usage":{"input_tokens":6200,"cache_creation_input_tokens":0,"cache_read_input_tokens":3000,"output_tokens":40},"content":[{"type":"text","text":"turn2"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":2,"usage":{"input_tokens":6400,"cache_creation_input_tokens":10000,"cache_read_input_tokens":3000,"output_tokens":70},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.15}}}` + "\n"
	if err := os.WriteFile(p.outPath(sp1.Pid), []byte(stream1), 0o600); err != nil {
		t.Fatal(err)
	}
	p.setExited(sp1.Pid)
	if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Unit 2 (review, ForkFrom scout): turn-1 cacheRead = 1000 (< 9200/2 = 4600) -> ForkCacheMiss!
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
	}
	sp2, err := e.SpawnWith(run, ins2[0].Claim, co, env, SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	if sp2.ForkOf == "" {
		t.Fatalf("expected SpawnWith to fork upstream scout, got %+v", sp2)
	}
	stream2 := `{"type":"system","subtype":"init","session_id":"s-child","model":"claude-opus-4-6"}` + "\n" +
		`{"type":"assistant","message":{"id":"c1","model":"claude-opus-4-6","usage":{"input_tokens":8500,"cache_creation_input_tokens":0,"cache_read_input_tokens":1000,"output_tokens":50},"content":[{"type":"text","text":"done"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"usage":{"input_tokens":8500,"cache_creation_input_tokens":0,"cache_read_input_tokens":1000,"output_tokens":50},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.09}}}` + "\n"
	if err := os.WriteFile(p.outPath(sp2.Pid), []byte(stream2), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	// Child exits AFTER Done (before DrainEndedHeadless): pre-drain Usage() must match post-drain Usage()!
	p.setExited(sp2.Pid)
	repPreDrain, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	e.DrainEndedHeadless(run, time.Second)
	recsPostDrain, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	seqPostDrain := recsPostDrain[len(recsPostDrain)-1].Seq
	repPostDrain, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(repPreDrain.ForkCacheWarnings) != 1 || len(repPostDrain.ForkCacheWarnings) != 1 ||
		repPreDrain.ForkCacheWarnings[0] != repPostDrain.ForkCacheWarnings[0] ||
		RenderUsage(repPreDrain) != RenderUsage(repPostDrain) {
		t.Fatalf("pre-drain vs post-drain Usage mismatch:\npre:  %+v\npost: %+v", repPreDrain, repPostDrain)
	}
	rendered := RenderUsage(repPostDrain)
	if !strings.Contains(rendered, "Warning: 1 mid-session cache drop(s) across 1 unit(s) (7,000 cached tokens lost)\n") ||
		!strings.Contains(rendered, "Fork cache parity: 0/1 hit on turn 1\n") ||
		!strings.Contains(rendered, "Warning: fork cache miss on s2#1 (claude") ||
		strings.Contains(rendered, "disabled further forking") {
		t.Fatalf("unexpected RenderUsage output:\n%s", rendered)
	}

	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	checkSQLiteV4Cols := func() {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		var ftIn, ftCW, dropLost int64
		var dropCnt int
		if err := db.QueryRow(`SELECT first_turn_input_tokens, first_turn_cache_write_tokens, cache_drop_count, cache_drop_lost_tokens FROM usage_units WHERE run_id = ? AND unit_name = 's1#1'`, string(run)).
			Scan(&ftIn, &ftCW, &dropCnt, &dropLost); err != nil {
			t.Fatal(err)
		}
		if ftIn != 200 || ftCW != 10000 || dropCnt != 1 || dropLost != 7000 {
			t.Fatalf("s1#1 usage_units = (%d, %d, %d, %d)", ftIn, ftCW, dropCnt, dropLost)
		}

		var ftCR, fkCtx int64
		var fkStatus string
		if err := db.QueryRow(`SELECT first_turn_cache_read_tokens, fork_cache_status, fork_parent_context FROM usage_units WHERE run_id = ? AND unit_name = 's2#1'`, string(run)).
			Scan(&ftCR, &fkStatus, &fkCtx); err != nil {
			t.Fatal(err)
		}
		if ftCR != 1000 || fkStatus != "miss" || fkCtx != 9200 {
			t.Fatalf("s2#1 usage_units = (%d, %q, %d)", ftCR, fkStatus, fkCtx)
		}

		var totDrops int
		var totLost int64
		if err := db.QueryRow(`SELECT cache_drop_count, cache_drop_lost_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).
			Scan(&totDrops, &totLost); err != nil {
			t.Fatal(err)
		}
		if totDrops != 1 || totLost != 7000 {
			t.Fatalf("TOTAL usage_by_label drops = (%d, %d), want (1, 7000)", totDrops, totLost)
		}
	}
	checkSQLiteV4Cols()

	// Also hand out s3 before downgrading run.db so a post-upgrade Done() exercises
	// state_cache save/reload at sqliteCacheVersion = 5 under foldcheck.
	ins3, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins3) != 1 {
		t.Fatalf("HandOutAs 3 = %v, %v", ins3, err)
	}
	if _, err := e.PromptClaim(run, ins3[0].Name, ins3[0].Claim); err != nil {
		t.Fatal(err)
	}

	// Downgrade run.db in place to pre-upgrade v3 schema (old usage_units and usage_by_label
	// without the 7+2 new columns, cache_schema_version = 3, usage_seq = cached_seq, usage_complete = 1).
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`
			DROP TABLE usage_units;
			DROP TABLE usage_by_label;
			CREATE TABLE usage_units (
				run_id TEXT NOT NULL,
				unit_name TEXT NOT NULL,
				ord INTEGER NOT NULL,
				instance_id TEXT NOT NULL,
				state TEXT NOT NULL,
				harness TEXT NOT NULL,
				model TEXT NOT NULL,
				labels_json TEXT NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL,
				cache_write_tokens INTEGER NOT NULL,
				reasoning_tokens INTEGER NOT NULL,
				total_tokens INTEGER NOT NULL,
				cost_usd REAL NOT NULL,
				cost_reported INTEGER NOT NULL,
				partial INTEGER NOT NULL DEFAULT 0,
				ended_at TEXT NOT NULL,
				PRIMARY KEY (run_id, unit_name)
			);
			CREATE TABLE usage_by_label (
				run_id TEXT NOT NULL,
				label TEXT NOT NULL,
				is_total INTEGER NOT NULL DEFAULT 0,
				ord INTEGER NOT NULL,
				unit_count INTEGER NOT NULL,
				unreported_cost_units INTEGER NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL,
				cache_write_tokens INTEGER NOT NULL,
				reasoning_tokens INTEGER NOT NULL,
				total_tokens INTEGER NOT NULL,
				cost_usd REAL NOT NULL,
				cost_reported INTEGER NOT NULL,
				PRIMARY KEY (run_id, label)
			);
			UPDATE store_meta SET cache_schema_version = 3, usage_seq = cached_seq, usage_complete = 1 WHERE id = 1;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
	}

	// Fresh Engine open: Usage() detects missing columns via sqliteUsageTablesHaveCurrentCols,
	// recreates and repopulates usage_units and usage_by_label cleanly, and Done() rebuilds
	// state_cache from v4 to sqliteCacheVersion = 5 cleanly under foldcheck while preserving v4 usage columns.
	eUpgraded := mkEngine()
	repUpgraded, err := eUpgraded.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(repUpgraded.ForkCacheWarnings) != 1 || repUpgraded.Total.CacheDropCount != 1 {
		t.Fatalf("repUpgraded = %+v", repUpgraded)
	}
	checkSQLiteV4Cols()

	// Also verify upgrading from cache_schema_version = 4 (with v4 usage columns already present) to sqliteCacheVersion = 5.
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = 4 WHERE id = 1; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
	}
	eUpgraded = mkEngine()

	// Finish s3 to trigger a locked write cycle and full state_cache rebuild to version 5.
	if _, err := eUpgraded.Done(run, ins3[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	stUpgraded, err := eUpgraded.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(stUpgraded.ForkCacheWarnings) != 1 || stUpgraded.ForkCacheWarnings[0].Unit != "s2#1" {
		t.Fatalf("stUpgraded.ForkCacheWarnings = %+v", stUpgraded.ForkCacheWarnings)
	}
	checkSQLiteV4Cols()
	dbCheck, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	var gotCacheVer int
	if err := dbCheck.QueryRow(`SELECT cache_schema_version FROM store_meta WHERE id = 1`).Scan(&gotCacheVer); err != nil {
		t.Fatal(err)
	}
	if gotCacheVer != sqliteCacheVersion {
		t.Fatalf("cache_schema_version = %d, want %d", gotCacheVer, sqliteCacheVersion)
	}

	// 1. RewindInto("before:sq-drop-fork-v4/s3") cuts at the checkpoint emitted during s2#1's Done()
	// BEFORE s2#1 exited and before DrainEndedHeadless attached ForkCacheMiss; clearUnfinalizedCoordOnRewind
	// drops unfinalized retiredHeadless so stRew.ForkCacheWarnings is empty.
	rewound, err := eUpgraded.RewindInto(run, "before:sq-drop-fork-v4/s3", filepath.Join(t.TempDir(), "rewind"))
	if err != nil {
		t.Fatalf("RewindInto: %v", err)
	}
	eRew := NewEngine(FileJournal(rewound.StateDir), reg, EngineOptions{
		Defs:            []*Def{d},
		StateRoot:       rewound.StateDir,
		Workspace:       rewound.Workspace,
		Harness:         "codex",
		Snapshots:       true,
		HeadlessProcess: newUsageTestHeadlessProc(),
		RunDir:          func(r RunID) string { return filepath.Join(rewound.StateDir, "runs", string(r)) },
	}).(*Engine)
	stRew, err := eRew.Status(rewound.Run)
	if err != nil {
		t.Fatal(err)
	}
	if len(stRew.ForkCacheWarnings) != 0 {
		t.Fatalf("pre-drain checkpoint rewound run ForkCacheWarnings = %+v, want empty", stRew.ForkCacheWarnings)
	}

	// 2. RewindInto at the post-drain checkpoint (cps[len(cps)-1].Seq > seqPostDrain, after
	// DrainEndedHeadless finalized s2#1's ForkCacheMiss) keeps s2#1's miss in the historical
	// prefix: full-run Status reflects [s2#1] without disabling forking, while
	// UsageSince(rewindSeq) has empty ForkCacheWarnings.
	cps, err := eUpgraded.Checkpoints(run)
	if err != nil || len(cps) == 0 || cps[len(cps)-1].Seq <= seqPostDrain {
		t.Fatalf("Checkpoints = %+v, err=%v (want last checkpoint > seqPostDrain=%d)", cps, err, seqPostDrain)
	}
	rewoundPost, err := eUpgraded.RewindInto(run, strconv.FormatInt(cps[len(cps)-1].Seq, 10), filepath.Join(t.TempDir(), "rewind-post"))
	if err != nil {
		t.Fatalf("RewindInto(seqPostDrain): %v", err)
	}
	eRewPost := NewEngine(FileJournal(rewoundPost.StateDir), reg, EngineOptions{
		Defs:            []*Def{d},
		StateRoot:       rewoundPost.StateDir,
		Workspace:       rewoundPost.Workspace,
		Harness:         "codex",
		Snapshots:       true,
		HeadlessProcess: newUsageTestHeadlessProc(),
		RunDir:          func(r RunID) string { return filepath.Join(rewoundPost.StateDir, "runs", string(r)) },
	}).(*Engine)
	stRewPost, err := eRewPost.Status(rewoundPost.Run)
	if err != nil {
		t.Fatal(err)
	}
	if len(stRewPost.ForkCacheWarnings) != 1 || stRewPost.ForkCacheWarnings[0].Unit != "s2#1" {
		t.Fatalf("post-drain rewound run ForkCacheWarnings = %+v, want historical prefix [s2#1]", stRewPost.ForkCacheWarnings)
	}
	rewRecs, err := ReadJournal(rewoundPost.StateDir, rewoundPost.Run)
	if err != nil {
		t.Fatal(err)
	}
	var rewindSeq int64
	for _, rr := range rewRecs {
		if rr.Kind == JournalRewound {
			rewindSeq = rr.Seq
		}
	}
	if rewindSeq == 0 {
		t.Fatal("missing JournalRewound record in rewound run")
	}
	repRewSince, err := eRewPost.UsageSince(rewoundPost.Run, rewindSeq)
	if err != nil {
		t.Fatal(err)
	}
	if len(repRewSince.ForkCacheWarnings) != 0 {
		t.Fatalf("UsageSince(rewindSeq).ForkCacheWarnings = %+v, want empty", repRewSince.ForkCacheWarnings)
	}
}

func TestUsageSQLitePartialAndUnavailableColumnsAndV5SelfHealUpgrade(t *testing.T) {
	type (
		s1    struct{}
		s2    struct{}
		s3    struct{}
		ans   struct{ OK bool }
		doneS struct{}
		stopS struct{}
	)
	d := New("sq-a2-partial-unknown").Labels("suite")
	a1 := NewAgent[s1, ans](d).Labels("claude-step")
	a2 := NewAgent[s2, ans](d).Labels("codex-step")
	a3 := NewAgent[s3, ans](d).Labels("final-step")
	done := NewTerminal[doneS](d, Success)
	stopped := NewTerminal[stopS](d, Stopped)
	d.OnFailure(Blocked, stopped)
	d.OnFailure(Unavailable, stopped)

	to2 := a1.To(a2, "next")
	a1.Spec(PromptText("step 1"), Retry[s1](Const(2), a1.To(stopped, "fail")))
	a1.Route(func(ans, Ctx) Edge[s1] { return to2 }, to2)
	a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

	to3 := a2.To(a3, "next")
	a2.Spec(PromptText("step 2"), Retry[s2](Const(2), a2.To(stopped, "fail")))
	a2.Route(func(ans, Ctx) Edge[s2] { return to3 }, to3)
	a2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))

	toDone := a3.To(done, "ok")
	a3.Spec(PromptText("step 3"), Retry[s3](Const(1), a3.To(stopped, "fail")))
	a3.Route(func(ans, Ctx) Edge[s3] { return toDone }, toDone)

	stateDir := t.TempDir()
	ws := t.TempDir()
	p := newUsageTestHeadlessProc()
	mkEngine := func() *Engine {
		return NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-sq-a2",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "generic",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
			RunDir: func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*Engine)
	}

	e := mkEngine()
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "generic", Session: "coord-a2", Program: true}

	// Step 1 (Claude): writes partial mid-turn usage, then is stopped via Engine.Stop -> Partial=true, UsageUnavailable=false.
	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
	}
	sp1, err := e.Spawn(run, ins1[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outPath(sp1.Pid), []byte(`{"type":"assistant","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":500,"output_tokens":100}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(run, "pause step 1"); err != nil {
		t.Fatal(err)
	}
	if err := e.Resume(run); err != nil {
		t.Fatal(err)
	}

	// Complete Step 1 attempt #2 cleanly.
	ins1b, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1b) != 1 {
		t.Fatalf("HandOutAs 1b = %v, %v", ins1b, err)
	}
	sp1b, err := e.Spawn(run, ins1b[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins1b[0].Name, ins1b[0].Claim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outPath(sp1b.Pid), []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.15,"usage":{"input_tokens":700,"output_tokens":200}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.setExited(sp1b.Pid)
	if _, err := e.Done(run, ins1b[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Step 2 (Codex): writes no turn.completed, then is stopped via Engine.Stop -> Partial=true, UsageUnavailable=true.
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
	}
	sp2, err := e.Spawn(run, ins2[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outPath(sp2.Pid), []byte(`{"type":"turn.started"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(run, "pause step 2"); err != nil {
		t.Fatal(err)
	}
	if err := e.Resume(run); err != nil {
		t.Fatal(err)
	}

	// Complete Step 2 attempt #2 cleanly.
	ins2b, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2b) != 1 {
		t.Fatalf("HandOutAs 2b = %v, %v", ins2b, err)
	}
	sp2b, err := e.Spawn(run, ins2b[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins2b[0].Name, ins2b[0].Claim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outPath(sp2b.Pid), []byte(`{"type":"turn.completed","usage":{"input_tokens":400,"cached_input_tokens":100,"output_tokens":50}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.setExited(sp2b.Pid)
	if _, err := e.Done(run, ins2b[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Hand out and claim Step 3 (leave open across pre-A2 downgrade so Done triggers a locked state_cache rebuild to v6).
	ins3, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins3) != 1 {
		t.Fatalf("HandOutAs 3 = %v, %v", ins3, err)
	}
	if _, err := e.PromptClaim(run, ins3[0].Name, ins3[0].Claim); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	checkA2Cols := func(wantUnits, wantUnknown, wantPartial int) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		var p1, u1, p1b, u1b, p2, u2 int
		if err := db.QueryRow(`SELECT partial, usage_unavailable FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(run), ins1[0].Name).Scan(&p1, &u1); err != nil {
			t.Fatalf("query %s: %v", ins1[0].Name, err)
		}
		if p1 != 1 || u1 != 0 {
			t.Fatalf("%s (partial, usage_unavailable) = (%d, %d), want (1, 0)", ins1[0].Name, p1, u1)
		}
		if err := db.QueryRow(`SELECT partial, usage_unavailable FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(run), ins1b[0].Name).Scan(&p1b, &u1b); err != nil {
			t.Fatalf("query %s: %v", ins1b[0].Name, err)
		}
		if p1b != 0 || u1b != 0 {
			t.Fatalf("%s (partial, usage_unavailable) = (%d, %d), want (0, 0)", ins1b[0].Name, p1b, u1b)
		}
		if err := db.QueryRow(`SELECT partial, usage_unavailable FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(run), ins2[0].Name).Scan(&p2, &u2); err != nil {
			t.Fatalf("query %s: %v", ins2[0].Name, err)
		}
		if p2 != 1 || u2 != 1 {
			t.Fatalf("%s (partial, usage_unavailable) = (%d, %d), want (1, 1)", ins2[0].Name, p2, u2)
		}

		var totUnits, totUnk, totPart int
		if err := db.QueryRow(`SELECT unit_count, unknown_usage_units, partial_units FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).
			Scan(&totUnits, &totUnk, &totPart); err != nil {
			t.Fatalf("query TOTAL usage_by_label: %v", err)
		}
		if totUnits != wantUnits || totUnk != wantUnknown || totPart != wantPartial {
			t.Fatalf("TOTAL usage_by_label = (units=%d, unknown=%d, partial=%d), want (%d, %d, %d)",
				totUnits, totUnk, totPart, wantUnits, wantUnknown, wantPartial)
		}
	}
	checkA2Cols(4, 1, 2)

	// Downgrade run.db in place to pre-A2 v0.24.0 schema (cache_schema_version = 5,
	// usage_units missing usage_unavailable, usage_by_label missing unknown_usage_units & partial_units).
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`
			DROP TABLE usage_units;
			DROP TABLE usage_by_label;
			CREATE TABLE usage_units (
				run_id TEXT NOT NULL,
				unit_name TEXT NOT NULL,
				ord INTEGER NOT NULL,
				instance_id TEXT NOT NULL,
				state TEXT NOT NULL,
				harness TEXT NOT NULL,
				model TEXT NOT NULL,
				labels_json TEXT NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL,
				cache_write_tokens INTEGER NOT NULL,
				reasoning_tokens INTEGER NOT NULL,
				total_tokens INTEGER NOT NULL,
				first_turn_input_tokens INTEGER NOT NULL DEFAULT 0,
				first_turn_cache_read_tokens INTEGER NOT NULL DEFAULT 0,
				first_turn_cache_write_tokens INTEGER NOT NULL DEFAULT 0,
				cache_drop_count INTEGER NOT NULL DEFAULT 0,
				cache_drop_lost_tokens INTEGER NOT NULL DEFAULT 0,
				fork_cache_status TEXT NOT NULL DEFAULT '',
				fork_parent_context INTEGER NOT NULL DEFAULT 0,
				cost_usd REAL NOT NULL,
				cost_reported INTEGER NOT NULL,
				partial INTEGER NOT NULL DEFAULT 0,
				ended_at TEXT NOT NULL,
				PRIMARY KEY (run_id, unit_name)
			);
			CREATE TABLE usage_by_label (
				run_id TEXT NOT NULL,
				label TEXT NOT NULL,
				is_total INTEGER NOT NULL DEFAULT 0,
				ord INTEGER NOT NULL,
				unit_count INTEGER NOT NULL,
				unreported_cost_units INTEGER NOT NULL,
				input_tokens INTEGER NOT NULL,
				output_tokens INTEGER NOT NULL,
				cache_read_tokens INTEGER NOT NULL,
				cache_write_tokens INTEGER NOT NULL,
				reasoning_tokens INTEGER NOT NULL,
				total_tokens INTEGER NOT NULL,
				cache_drop_count INTEGER NOT NULL DEFAULT 0,
				cache_drop_lost_tokens INTEGER NOT NULL DEFAULT 0,
				cost_usd REAL NOT NULL,
				cost_reported INTEGER NOT NULL,
				PRIMARY KEY (run_id, label)
			);
			UPDATE store_meta SET cache_schema_version = 5, usage_seq = cached_seq, usage_complete = 1 WHERE id = 1;
			PRAGMA wal_checkpoint(TRUNCATE);
		`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
	}

	// Reopen fresh Engine: Usage() self-heals usage_units and usage_by_label to include the new columns.
	eUp := mkEngine()
	repUp, err := eUp.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if repUp.Total.UnitCount != 4 || repUp.Total.UnknownUsageUnits != 1 || repUp.Total.PartialUnits != 2 {
		t.Fatalf("upgraded UsageReport.Total = %+v", repUp.Total)
	}
	checkA2Cols(4, 1, 2)

	// Finish Step 3 (with no transcript and 0 tokens -> unknown usage) to trigger locked state_cache rebuild to version 6 under foldcheck.
	if _, err := eUp.Done(run, ins3[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	checkA2Cols(5, 2, 2)

	dbCheck, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dbCheck.Close()
	var gotCacheVer int
	if err := dbCheck.QueryRow(`SELECT cache_schema_version FROM store_meta WHERE id = 1`).Scan(&gotCacheVer); err != nil {
		t.Fatal(err)
	}
	if gotCacheVer != sqliteCacheVersion || sqliteCacheVersion != 11 {
		t.Fatalf("cache_schema_version = %d, want %d (11)", gotCacheVer, sqliteCacheVersion)
	}
}
