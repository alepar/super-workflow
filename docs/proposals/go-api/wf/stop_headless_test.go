package wf

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestEngineStopTerminatesHeadlessPreservesSettledAndResumesCleanly(t *testing.T) {
	type (
		itemIn    struct{ Key string }
		ans       struct{ OK bool }
		workStep  struct{}
		childDone struct{}
		childStop struct{}
		graphStep struct{}
		rootDone  struct{}
		rootStop  struct{}
	)

	mkLeafDef := func(name, label, family string) *Def {
		d := New(name).Labels(label)
		a := NewAgent[workStep, ans](d)
		cDone := NewTerminal[childDone](d, Success)
		Yield(cDone, func(Ctx) ans { return ans{OK: true} })
		cStop := NewTerminal[childStop](d, Stopped)
		a.Spec(PromptText("work "+name), Retry[workStep](Const(1), a.To(cStop, "exhausted")))
		toOK := a.To(cDone, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toOK }, toOK)
		if family != "" {
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed(family)))
		}
		Typed[itemIn, ans](d)
		return d
	}

	// Early-settled Quorum(1) map child definition so one node holds an early-settled running loser + an already-done draining winner.
	quorumHost := New("stop-quorum-host").Labels("quorum-group")
	qSeat := mkLeafDef("stop-quorum-seat", "quorum-seat", "claude")
	type qMapStep struct{}
	qm := NewMap[qMapStep, itemIn, string, ans](quorumHost,
		FromValues(itemIn{Key: "win"}, itemIn{Key: "lose"}),
		func(x itemIn) string { return x.Key },
		Typed[itemIn, ans](qSeat))
	qDone := NewTerminal[childDone](quorumHost, Success)
	Yield(qDone, func(Ctx) ans { return ans{OK: true} })
	qStop := NewTerminal[childStop](quorumHost, Stopped)
	qm.Join(Quorum(1), qm.To(qDone, "met"), qm.To(qStop, "short"))
	Typed[itemIn, ans](quorumHost)

	claudeLeaf := mkLeafDef("stop-claude-leaf", "claude-only", "claude")
	codexLeaf := mkLeafDef("stop-codex-leaf", "codex-only", "codex")
	handedLeaf := mkLeafDef("stop-handed-leaf", "handed-only", "claude")
	nativeLeaf := mkLeafDef("stop-native-leaf", "native-only", "")

	root := New("stop-all-root")
	g := NewSpawnGraph[graphStep](root, func(Ctx) (GraphSpec, error) {
		return GraphSpec{
			Nodes: []NodeSpec{
				{ID: "cl", Template: "claude", Input: itemIn{Key: "cl"}},
				{ID: "cx", Template: "codex", Input: itemIn{Key: "cx"}},
				{ID: "hd", Template: "handed", Input: itemIn{Key: "hd"}},
				{ID: "qr", Template: "quorum", Input: itemIn{Key: "qr"}},
				{ID: "nt", Template: "native", Input: itemIn{Key: "nt"}},
			},
		}, nil
	}).
		Template("claude", claudeLeaf).
		Template("codex", codexLeaf).
		Template("handed", handedLeaf).
		Template("quorum", quorumHost).
		Template("native", nativeLeaf).
		Bounds(GraphBounds{MaxNodes: 8, MaxDepth: 4})
	rDone := NewTerminal[rootDone](root, Success)
	rStop := NewTerminal[rootStop](root, Stopped)
	g.Join(AllOK(), g.To(rDone, "ok"), g.To(rStop, "stopped"))

	stateDir := t.TempDir()
	p := newHDMockProc()
	e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
		Defs:            []*Def{root},
		RunID:           "r-stop-all",
		StateRoot:       stateDir,
		Workspace:       t.TempDir(),
		Harness:         "generic",
		LostCap:         1, // Verify operator stop never counts toward LostCap even when LostCap == 1.
		HeadlessProcess: p,
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}).(*Engine)

	run, err := e.Run(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "generic", Session: "coord-stop-1", Program: true}
	ins, err := e.HandOutAs(run, 10, co)
	if err != nil || len(ins) != 6 {
		t.Fatalf("HandOutAs = %+v, %v (want 6 units)", ins, err)
	}
	byChild := map[string]Instruction{}
	for _, in := range ins {
		byChild[in.Child] = in
	}
	clIn := byChild["graphStep[cl]"]
	cxIn := byChild["graphStep[cx]"]
	hdIn := byChild["graphStep[hd]"]
	qWinIn := byChild["graphStep[qr]/qMapStep[win]"]
	qLoseIn := byChild["graphStep[qr]/qMapStep[lose]"]
	ntIn := byChild["graphStep[nt]"]

	// Spawn headless children for cl, cx, hd, qWin, qLose.
	clSp, err := e.Spawn(run, clIn.Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	cxSp, err := e.Spawn(run, cxIn.Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	hdSp, err := e.Spawn(run, hdIn.Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	qWinSp, err := e.Spawn(run, qWinIn.Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	qLoseSp, err := e.Spawn(run, qLoseIn.Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Claim cl, cx, qWin, qLose, and native nt; leave hd unclaimed (UnitHanded).
	for _, in := range []Instruction{clIn, cxIn, qWinIn, qLoseIn, ntIn} {
		if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
			t.Fatalf("PromptClaim(%s): %v", in.Name, err)
		}
	}

	// Settle qWin via Done while keeping its process in HeadlessRunning (simulating an already-done child still flushing stdout);
	// Quorum(1) settles qLose early with Running=true while qLose is still running headlessly.
	if _, err := e.Done(run, qWinIn.Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Populate stream contents before Stop:
	// - cl has partial Claude assistant usage
	// - cx has Codex turn.started only (no turn.completed)
	// - qLose has partial Claude assistant usage
	if err := os.WriteFile(p.outPath(clSp.Pid), []byte(`{"type":"assistant","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":800,"cache_read_input_tokens":1200,"output_tokens":150}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outPath(cxSp.Pid), []byte(`{"type":"thread.started","thread_id":"th-1"}`+"\n"+`{"type":"turn.started"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outPath(qLoseSp.Pid), []byte(`{"type":"assistant","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":300,"output_tokens":50}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reset mock counts right before Engine.Stop to observe exact Stop behavior.
	for _, pid := range []int{clSp.Pid, cxSp.Pid, hdSp.Pid, qWinSp.Pid, qLoseSp.Pid} {
		p.resetCounts(pid)
	}

	if err := e.Stop(run, "operator maintenance"); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// 1. Live claimed (cl, cx), handed (hd), and early-settled running loser (qLose) received Stop;
	// already-done settled winner (qWin) did NOT receive Stop.
	for name, pid := range map[string]int{
		"claimed claude":      clSp.Pid,
		"claimed codex":       cxSp.Pid,
		"handed unclaimed":    hdSp.Pid,
		"early-settled loser": qLoseSp.Pid,
	} {
		if _, stops, _ := p.counts(pid); stops == 0 {
			t.Errorf("%s (pid %d) was not stopped by Engine.Stop", name, pid)
		}
	}
	if _, stopsWin, _ := p.counts(qWinSp.Pid); stopsWin != 0 {
		t.Errorf("already-done settled child qWin (pid %d) received %d Stop calls, want 0", qWinSp.Pid, stopsWin)
	}

	// 2. Idempotent second Stop appends nothing (no duplicate JournalPaused).
	recsAfterStop1, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(run, "operator maintenance"); err != nil {
		t.Fatal(err)
	}
	recsAfterStop2, err := ReadJournal(stateDir, run)
	if err != nil || len(recsAfterStop2) != len(recsAfterStop1) {
		t.Fatalf("repeat Stop changed journal len %d -> %d (err=%v)", len(recsAfterStop1), len(recsAfterStop2), err)
	}

	// 3. Check journal records: 1 JournalPaused, 2 JournalAttemptLost(LostCauseStopped), 1 JournalWithdrawn("run stopped"), 0 JournalDegraded(DegradedLost).
	var pausedCount, stoppedLostCount, withdrawnStopCount int
	for _, r := range recsAfterStop1 {
		switch r.Kind {
		case JournalPaused:
			pausedCount++
		case JournalAttemptLost:
			var d AttemptLostData
			if err := json.Unmarshal(r.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Cause != LostCauseStopped || d.Reason != "operator maintenance" {
				t.Errorf("AttemptLostData = %+v, want Cause=%q Reason=%q", d, LostCauseStopped, "operator maintenance")
			}
			stoppedLostCount++
		case JournalWithdrawn:
			var d WithdrawnData
			if err := json.Unmarshal(r.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Name == qLoseIn.Name && d.Reason == LostCauseStopped {
				withdrawnStopCount++
			}
		case JournalDegraded:
			var d DegradedData
			if err := json.Unmarshal(r.Data, &d); err == nil && d.Kind == DegradedLost {
				t.Errorf("unexpected DegradedLost on operator stop: %+v", d)
			}
		}
	}
	if pausedCount != 1 || stoppedLostCount != 2 || withdrawnStopCount != 1 {
		t.Fatalf("journal counts = (paused=%d, stoppedLost=%d, withdrawn=%d), want (1, 2, 1)",
			pausedCount, stoppedLostCount, withdrawnStopCount)
	}

	// 4. Stopped instruction wording & Status notes; native child finishes on its own while stopped.
	stoppedIns, err := e.HandOutAs(run, 1, co)
	if err != nil || len(stoppedIns) != 1 || stoppedIns[0].Kind != InstructionStopped {
		t.Fatalf("HandOutAs while stopped = %+v, %v", stoppedIns, err)
	}
	if !strings.Contains(stoppedIns[0].Prompt, "Live headless children are stopped; any native children already running finish on their own.") {
		t.Errorf("stopped instruction prompt = %q", stoppedIns[0].Prompt)
	}

	st, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	notesByUnit := map[string]UnitStatus{}
	for _, u := range st.Units {
		notesByUnit[u.Name] = u
	}
	for _, stoppedName := range []string{clIn.Name, cxIn.Name} {
		u, ok := notesByUnit[stoppedName]
		if !ok || u.State != "lost" || u.Note != "operator maintenance" {
			t.Errorf("Status unit %s = %+v (ok=%v), want state=lost note='operator maintenance'", stoppedName, u, ok)
		}
	}
	if u := notesByUnit[ntIn.Name]; u.State != "running" {
		t.Errorf("native unit %s state = %q, want running", ntIn.Name, u.State)
	}
	// Native child finishes on its own while run is stopped.
	if _, err := e.Done(run, ntIn.Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 220}); err != nil {
		t.Fatalf("native Done while stopped: %v", err)
	}
	// Already-done qWin flushes its closing result and exits naturally.
	if err := os.WriteFile(p.outPath(qWinSp.Pid), []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.10,"usage":{"input_tokens":200,"output_tokens":50}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.setState(qWinSp.Pid, HeadlessExited, nil)

	// 5. Usage & RenderUsage after Stop: Claude has Partial=true with 950 tokens; Codex has Partial=true, UsageUnavailable=true, rendering "--".
	repStop, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	clRow, okCl := hdFindUnitRow(repStop, clIn.Name)
	cxRow, okCx := hdFindUnitRow(repStop, cxIn.Name)
	loseRow, okLose := hdFindUnitRow(repStop, qLoseIn.Name)
	if !okCl || clRow.TotalTokens != 950 || !clRow.Partial || clRow.UsageUnavailable {
		t.Fatalf("stopped Claude row = %+v (ok=%v), want 950 tokens Partial=true UsageUnavailable=false", clRow, okCl)
	}
	if !okCx || cxRow.TotalTokens != 0 || !cxRow.Partial || !cxRow.UsageUnavailable {
		t.Fatalf("stopped Codex row = %+v (ok=%v), want 0 tokens Partial=true UsageUnavailable=true", cxRow, okCx)
	}
	if !okLose || loseRow.TotalTokens != 350 || !loseRow.Partial || loseRow.UsageUnavailable {
		t.Fatalf("stopped early-settled loser row = %+v (ok=%v), want 350 tokens Partial=true UsageUnavailable=false", loseRow, okLose)
	}
	renderedStop := RenderUsage(repStop)
	for _, line := range strings.Split(strings.TrimSuffix(renderedStop, "\n"), "\n") {
		if strings.HasPrefix(line, "codex-only ") {
			fields := strings.Fields(line)
			for col := 2; col < len(fields); col++ {
				if fields[col] != "--" {
					t.Errorf("codex-only col %d = %q, want \"--\" in:\n%s", col, fields[col], renderedStop)
				}
			}
		}
	}
	for _, want := range []string{
		"Note: 1 unit had unknown usage (no usage emitted before exit or transcript unavailable)\n",
		"Note: 2 units had partial usage (stopped before clean exit)\n",
	} {
		if !strings.Contains(renderedStop, want) {
			t.Errorf("RenderUsage after Stop missing %q:\n%s", want, renderedStop)
		}
	}

	// 6. Resume cleanly re-offers cl and cx as attempt #2 and unclaimed hd as attempt #1 (with no recovery offer).
	if err := e.ResumeAs(run, Operator{Name: "alice", Reason: "ready", Harness: "generic"}); err != nil {
		t.Fatalf("ResumeAs: %v", err)
	}
	co2 := Coordinator{Harness: "generic", Session: "coord-stop-2", Program: true}
	resumedIns, err := e.HandOutAs(run, 10, co2)
	if err != nil || len(resumedIns) != 3 {
		t.Fatalf("HandOutAs after Resume = %+v, %v (want 3 units: cl#2, cx#2, hd#1)", resumedIns, err)
	}
	resumedByChild := map[string]Instruction{}
	for _, in := range resumedIns {
		if in.Kind != InstructionAgent {
			t.Fatalf("unexpected non-agent instruction after Resume (recovery prompt?): %+v", in)
		}
		resumedByChild[in.Child] = in
	}
	if resumedByChild["graphStep[cl]"].Attempt != 2 || resumedByChild["graphStep[cx]"].Attempt != 2 || resumedByChild["graphStep[hd]"].Attempt != 1 {
		t.Fatalf("unexpected attempts after Resume: cl=%d cx=%d hd=%d",
			resumedByChild["graphStep[cl]"].Attempt, resumedByChild["graphStep[cx]"].Attempt, resumedByChild["graphStep[hd]"].Attempt)
	}

	// Stop and resume a SECOND time on cl#2 (with LostCap=1 and Retry=Const(1)) to prove repeated stops never hit LostCap or burn retries.
	cl2 := resumedByChild["graphStep[cl]"]
	cl2Sp, err := e.Spawn(run, cl2.Claim, co2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, cl2.Name, cl2.Claim); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(run, "second pause"); err != nil {
		t.Fatal(err)
	}
	if _, stopsCl2, _ := p.counts(cl2Sp.Pid); stopsCl2 == 0 {
		t.Fatalf("cl#2 was not stopped on second Stop")
	}
	if err := e.ResumeAs(run, Operator{Name: "alice", Reason: "go again", Harness: "generic"}); err != nil {
		t.Fatal(err)
	}

	// Drive remaining 3 units (cl#3, cx#2, hd#1) to completion.
	finalIns, err := e.HandOutAs(run, 10, Coordinator{Harness: "generic", Session: "coord-stop-3", Program: true})
	if err != nil || len(finalIns) != 3 {
		t.Fatalf("HandOutAs after second Resume = %+v, %v", finalIns, err)
	}
	for _, in := range finalIns {
		co3 := Coordinator{Harness: "generic", Session: "coord-stop-3", Program: true}
		sp, err := e.Spawn(run, in.Claim, co3, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
			t.Fatal(err)
		}
		var body string
		if in.Dispatch.Family == FamilyNamed("codex") {
			body = `{"type":"turn.completed","usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":80}}` + "\n"
		} else {
			body = `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.20,"usage":{"input_tokens":600,"output_tokens":120}}` + "\n"
		}
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp.Pid, HeadlessExited, nil)
		if _, err := e.Done(run, in.Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
	}
	e.DrainEndedHeadless(run, time.Second)

	finalSt, err := e.Status(run)
	if err != nil || finalSt.Phase != RunEnded || finalSt.Outcome != Success {
		t.Fatalf("final Status = (%+v, %v), want RunEnded Success", finalSt, err)
	}
}

func TestEngineStopKillsRemainingHeadlessWhenAlreadyPausedByBreakpointOrBudget(t *testing.T) {
	type (
		itemIn    struct{ Key string }
		ans       struct{ OK bool }
		step1     struct{}
		step2     struct{}
		childDone struct{}
		childStop struct{}
		mapStep   struct{}
		rootDone  struct{}
		rootStop  struct{}
	)

	buildParallelTwoStepDef := func(name string) *Def {
		child := New(name + "-child")
		a1 := NewAgent[step1, ans](child)
		a2 := NewAgent[step2, ans](child)
		cDone := NewTerminal[childDone](child, Success)
		Yield(cDone, func(Ctx) ans { return ans{OK: true} })
		cStop := NewTerminal[childStop](child, Stopped)
		to2 := a1.To(a2, "next")
		a1.Spec(PromptText("s1"), Retry[step1](Const(1), a1.To(cStop, "fail")))
		a1.Route(func(ans, Ctx) Edge[step1] { return to2 }, to2)
		a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		toDone := a2.To(cDone, "done")
		a2.Spec(PromptText("s2"), Retry[step2](Const(1), a2.To(cStop, "fail")))
		a2.Route(func(ans, Ctx) Edge[step2] { return toDone }, toDone)
		a2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		root := New(name)
		m := NewMap[mapStep, itemIn, string, ans](root,
			FromValues(itemIn{Key: "a"}, itemIn{Key: "b"}),
			func(x itemIn) string { return x.Key },
			Typed[itemIn, ans](child))
		rDone := NewTerminal[rootDone](root, Success)
		rStop := NewTerminal[rootStop](root, Stopped)
		m.Join(AllOK(), m.To(rDone, "ok"), m.To(rStop, "stop"))
		return root
	}

	t.Run("already paused at breakpoint", func(t *testing.T) {
		d := buildParallelTwoStepDef("bp-stop")
		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-bp-stop",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HaltBefore:      []string{"bp-stop-child/step2"},
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-bp", Program: true}
		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		sp0, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		sp1, err := e.Spawn(run, ins[1].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range ins {
			if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
				t.Fatal(err)
			}
		}

		// Seat a completes step1 and hits HaltBefore on step2 -> run pauses at breakpoint while seat b is still running headlessly!
		p.setState(sp0.Pid, HeadlessExited, nil)
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		bpIns, err := e.HandOutAs(run, 1, co)
		if err != nil || len(bpIns) != 1 || bpIns[0].Kind != InstructionStopped || bpIns[0].Breakpoint == nil {
			t.Fatalf("expected breakpoint stopped instruction, got %+v, %v", bpIns, err)
		}
		if !strings.Contains(bpIns[0].Prompt, "Children already running finish on their own.") {
			t.Errorf("breakpoint stopped prompt changed unexpectedly: %q", bpIns[0].Prompt)
		}
		if _, stops1, _ := p.counts(sp1.Pid); stops1 != 0 {
			t.Fatalf("breakpoint pause alone should not kill running sibling: stops=%d", stops1)
		}

		// Calling Engine.Stop on the breakpoint-paused run kills seat b without appending JournalPaused.
		if err := e.Stop(run, "abort remaining headless work"); err != nil {
			t.Fatal(err)
		}
		if _, stops1, _ := p.counts(sp1.Pid); stops1 == 0 {
			t.Fatalf("Engine.Stop on breakpoint-paused run did not stop live headless sibling")
		}
		recs, err := ReadJournal(stateDir, run)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Kind == JournalPaused {
				t.Fatalf("unexpected JournalPaused emitted on already breakpoint-paused run")
			}
		}
	})

	t.Run("already paused on run budget", func(t *testing.T) {
		type subStep struct{}
		subChild := New("bud-sub-child")
		sa1 := NewAgent[step1, ans](subChild)
		sa2 := NewAgent[step2, ans](subChild)
		scDone := NewTerminal[childDone](subChild, Success)
		Yield(scDone, func(Ctx) ans { return ans{OK: true} })
		scStop := NewTerminal[childStop](subChild, Stopped)
		sTo2 := sa1.To(sa2, "next")
		sa1.Spec(PromptText("s1"), Retry[step1](Const(1), sa1.To(scStop, "fail")))
		sa1.Route(func(ans, Ctx) Edge[step1] { return sTo2 }, sTo2)
		sa1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		sToDone := sa2.To(scDone, "done")
		sa2.Spec(PromptText("s2"), Retry[step2](Const(1), sa2.To(scStop, "fail")))
		sa2.Route(func(ans, Ctx) Edge[step2] { return sToDone }, sToDone)
		sa2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		Typed[itemIn, ans](subChild)

		leafChild := New("bud-leaf-child")
		la := NewAgent[step1, ans](leafChild)
		lcDone := NewTerminal[childDone](leafChild, Success)
		Yield(lcDone, func(Ctx) ans { return ans{OK: true} })
		lcStop := NewTerminal[childStop](leafChild, Stopped)
		lToDone := la.To(lcDone, "done")
		la.Spec(PromptText("leaf"), Retry[step1](Const(1), la.To(lcStop, "fail")))
		la.Route(func(ans, Ctx) Edge[step1] { return lToDone }, lToDone)
		la.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		// Root Sub (wrapping subChild, so Sub budget-stop propagates to root!)? Wait: test root two-step with early-settled Quorum loser running!
		root := New("bud-stop-root")
		m := NewMap[mapStep, itemIn, string, ans](root,
			FromValues(itemIn{Key: "a"}, itemIn{Key: "b"}),
			func(x itemIn) string { return x.Key },
			Typed[itemIn, ans](leafChild))
		after := NewAgent[subStep, ans](root)
		rDone := NewTerminal[rootDone](root, Success)
		rStop := NewTerminal[rootStop](root, Stopped)
		root.OnFailure(Blocked, rStop)
		m.Join(Quorum(1), m.To(after, "quorum"), m.To(rStop, "short"))
		aToDone := after.To(rDone, "done")
		after.Spec(PromptText("after"), Retry[subStep](Const(1), after.To(rStop, "fail")))
		after.Route(func(ans, Ctx) Edge[subStep] { return aToDone }, aToDone)

		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{root},
			RunID:           "r-bud-stop",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			RunBudget:       RunBudget{Turns: 2}, // 2 map seats spend both turns; root 'after' triggers root budget_stopped while seat b still runs!
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(root, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-bud", Program: true}
		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		sp0, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		sp1, err := e.Spawn(run, ins[1].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, in := range ins {
			if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
				t.Fatal(err)
			}
		}
		p.setState(sp0.Pid, HeadlessExited, nil)
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		st, err := e.Status(run)
		if err != nil || !st.Stopped || st.BudgetStop == "" {
			t.Fatalf("expected root budget stop, got %+v, %v", st, err)
		}
		if _, stops1, _ := p.counts(sp1.Pid); stops1 != 0 {
			t.Fatalf("budget pause alone should not kill running loser: stops=%d", stops1)
		}

		if err := e.Stop(run, "kill lingering headless loser"); err != nil {
			t.Fatal(err)
		}
		if _, stops1, _ := p.counts(sp1.Pid); stops1 == 0 {
			t.Fatalf("Engine.Stop on budget-paused run did not stop live headless loser")
		}
		recs, err := ReadJournal(stateDir, run)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Kind == JournalPaused {
				t.Fatalf("unexpected JournalPaused emitted on already budget-paused run")
			}
		}
	})
}

func TestRealSupervisorStopTerminatesHeadlessProcessGroupsAndHarvestsTrapFlush(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process groups required")
	}
	type (
		itemIn   struct{ Key string }
		ans      struct{ OK bool }
		workStep struct{}
		cDone    struct{}
		cStop    struct{}
		gStep    struct{}
		rDone    struct{}
		rStop    struct{}
	)

	mkLeaf := func(name, family string) *Def {
		d := New(name).Labels(family)
		a := NewAgent[workStep, ans](d)
		ok := NewTerminal[cDone](d, Success)
		Yield(ok, func(Ctx) ans { return ans{OK: true} })
		st := NewTerminal[cStop](d, Stopped)
		a.Spec(PromptText("real stop work"), Retry[workStep](Const(1), a.To(st, "fail")))
		toOK := a.To(ok, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return toOK }, toOK)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed(family)))
		Typed[itemIn, ans](d)
		return d
	}

	clDef := mkLeaf("real-stop-cl", "claude")
	cxDef := mkLeaf("real-stop-cx", "codex")
	root := New("real-stop-root")
	g := NewSpawnGraph[gStep](root, func(Ctx) (GraphSpec, error) {
		return GraphSpec{
			Nodes: []NodeSpec{
				{ID: "claimed", Template: "cl", Input: itemIn{Key: "claimed"}},
				{ID: "handed", Template: "cx", Input: itemIn{Key: "handed"}},
			},
		}, nil
	}).Template("cl", clDef).Template("cx", cxDef).Bounds(GraphBounds{MaxNodes: 4, MaxDepth: 2})
	okT := NewTerminal[rDone](root, Success)
	stT := NewTerminal[rStop](root, Stopped)
	g.Join(AllOK(), g.To(okT, "ok"), g.To(stT, "stop"))

	binDir := t.TempDir()
	clReady := filepath.Join(t.TempDir(), "cl-ready")
	cxReady := filepath.Join(t.TempDir(), "cx-ready")

	// Fake claude: spawns a lingering background sleep 60 in its process group, emits turn-1 assistant usage,
	// traps TERM to flush one more assistant usage message and exit 0, and waits.
	clScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'claude 9.9.9'; exit 0; fi\n" +
		"sleep 60 </dev/null >/dev/null 2>&1 &\n" +
		`printf '%s\n' '{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":600,"output_tokens":100}}}'` + "\n" +
		`trap 'printf "%s\n" "{\"type\":\"assistant\",\"message\":{\"id\":\"m2\",\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":400,\"output_tokens\":80}}}"; exit 0' TERM` + "\n" +
		"touch " + clReady + "\n" +
		"while :; do sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(clScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake codex: spawns a lingering background sleep 60 in its process group and hangs without claiming prompt (UnitHanded).
	cxScript := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'codex 9.9.9'; exit 0; fi\n" +
		"sleep 60 </dev/null >/dev/null 2>&1 &\n" +
		"touch " + cxReady + "\n" +
		"while :; do sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(cxScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	stateDir := t.TempDir()
	ws := t.TempDir()
	e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
		Defs:      []*Def{root},
		RunID:     "r-real-stop",
		StateRoot: stateDir,
		Workspace: ws,
		Harness:   "generic",
		HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
			return HarnessCheckedData{Available: true}
		},
	}).(*Engine)

	run, err := e.Run(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "generic", Session: "coord-real-stop", Program: true}
	ins, err := e.HandOutAs(run, 2, co)
	if err != nil || len(ins) != 2 {
		t.Fatalf("HandOutAs = %+v, %v", ins, err)
	}
	var clIn, cxIn Instruction
	for _, in := range ins {
		if in.Child == "gStep[claimed]" {
			clIn = in
		} else {
			cxIn = in
		}
	}

	// Launch claimed child via SingleShot (claims unit immediately) and handed child via regular Spawn (stays UnitHanded).
	clSp, err := e.SpawnWith(run, clIn.Claim, co, os.Environ(), SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-clSp.Pid, syscall.SIGKILL) })

	cxSp, err := e.Spawn(run, cxIn.Claim, co, os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cxSp.Pid, syscall.SIGKILL) })

	for _, ready := range []string{clReady, cxReady} {
		for deadline := time.Now().Add(5 * time.Second); ; {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", ready)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Invoke `wf stop` through the CLI entrypoint to test the full CLI path end-to-end.
	cfg := MainConfig{
		Defs: []Registration{{Def: root}},
	}
	var outBuf, errBuf bytes.Buffer
	start := time.Now()
	code := CLI(cfg, []string{"stop", string(run), "--state-dir", stateDir, "--workspace", ws, "--reason", "cli stop e2e"}, &outBuf, &errBuf)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("wf stop exited %d: stderr=%s stdout=%s", code, errBuf.String(), outBuf.String())
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("wf stop took %s, expected fast drain within headlessStopDrainBound", elapsed)
	}

	// Both process groups (leaders and lingering sleep 60 grandchildren) must be dead before wf stop returns.
	for label, pid := range map[string]int{"claimed claude": clSp.Pid, "handed codex": cxSp.Pid} {
		if procLive(pid, 0) {
			t.Errorf("%s leader pid %d still live after wf stop", label, pid)
		}
		if groupMembers(pid) {
			t.Errorf("%s process group -%d still has members after wf stop", label, pid)
		}
	}

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := hdFindUnitRow(rep, clIn.Name)
	// Turn 1 (600+100=700) + TERM trap flush (400+80=480) = 1180 partial tokens harvested post-stop!
	if !ok || row.TotalTokens != 1180 || !row.Partial || row.UsageUnavailable {
		t.Fatalf("real supervisor stopped Claude row = %+v (ok=%v), want 1180 tokens Partial=true UsageUnavailable=false", row, ok)
	}
}

func TestStopOnApprovalHeldHeadlessMarksPartialHarvestsLateBytesAndPreservesHold(t *testing.T) {
	type (
		step      struct{}
		answer    struct{ OK bool }
		doneState struct{}
		stopState struct{}
	)
	mkDef := func(name string) *Def {
		d := New(name)
		a := NewAgent[step, answer](d).Labels("worker")
		done := NewTerminal[doneState](d, Success)
		stopped := NewTerminal[stopState](d, Stopped)
		a.Spec(PromptText("do work"), Retry[step](Const(1), a.To(stopped, "exhausted")).NoRecovery())
		yes := a.To(done, "ok")
		a.Route(func(answer, Ctx) Edge[step] { return yes }, yes)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		return d
	}

	t.Run("sync_stop_flushes_bytes_preserves_hold_across_repeat_stop_reopen_and_release", func(t *testing.T) {
		d := mkDef("held-stop-sync")
		stateDir := t.TempDir()
		ws := t.TempDir()
		p := newHDMockProc()
		mkEngine := func() *Engine {
			return NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           "r-held-sync",
				StateRoot:       stateDir,
				Workspace:       ws,
				Harness:         "generic",
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)
		}

		e := mkEngine()
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "generic", Session: "coord-held-1", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs: %+v, %v", ins, err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		midBody := `{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":400,"output_tokens":50}}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(midBody), 0o600); err != nil {
			t.Fatal(err)
		}
		// Flush additional closing bytes when Stop signals the child.
		p.setState(sp.Pid, HeadlessRunning, func() HeadlessState {
			finalBody := midBody + `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.18,"usage":{"input_tokens":600,"output_tokens":80}}` + "\n"
			_ = os.WriteFile(p.outPath(sp.Pid), []byte(finalBody), 0o600)
			return HeadlessExited
		})

		if _, err := e.FailedAs(run, ins[0].Name, "need approval", FailApproval); err != nil {
			t.Fatal(err)
		}
		stBefore, err := e.Status(run)
		if err != nil || len(stBefore.Held) != 1 || stBefore.Held[0].ApprovalHold <= 0 {
			t.Fatalf("Status before Stop Held = %+v, %v", stBefore.Held, err)
		}
		holdSeq := stBefore.Held[0].ApprovalHold

		repBefore, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if row, ok := hdFindUnitRow(repBefore, ins[0].Name); !ok || row.Partial || row.TotalTokens != 450 {
			t.Fatalf("Usage before Stop = %+v (ok=%v), want Partial=false TotalTokens=450", row, ok)
		}

		if err := e.Stop(run, "operator stop"); err != nil {
			t.Fatal(err)
		}
		if _, stops, st := p.counts(sp.Pid); stops != 1 || st != HeadlessExited {
			t.Fatalf("held child after Stop: stops=%d state=%v, want 1 HeadlessExited", stops, st)
		}

		// Repeat Stop appends zero duplicate records and leaves the approval hold intact.
		recs1, err := ReadJournal(stateDir, run)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Stop(run, "operator stop again"); err != nil {
			t.Fatal(err)
		}
		recs2, err := ReadJournal(stateDir, run)
		if err != nil || len(recs2) != len(recs1) {
			t.Fatalf("repeat Stop on held unit changed journal len %d -> %d (err=%v)", len(recs1), len(recs2), err)
		}

		// Reopen a fresh Engine over SQLite state_cache (exercising foldcheck parity).
		eReopen := mkEngine()
		stReopen, err := eReopen.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		if !stReopen.Stopped || len(stReopen.Held) != 1 || stReopen.Held[0].ApprovalHold != holdSeq || stReopen.Held[0].ApprovalAction != "need approval" {
			t.Fatalf("Status after reopen: stopped=%v held=%+v, want holdSeq=%d", stReopen.Stopped, stReopen.Held, holdSeq)
		}
		repReopen, err := eReopen.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if row, ok := hdFindUnitRow(repReopen, ins[0].Name); !ok || !row.Partial || row.TotalTokens != 680 || !row.CostReported || math.Abs(row.CostUSD-0.18) > 1e-6 {
			t.Fatalf("Usage after reopen = %+v (ok=%v), want Partial=true TotalTokens=680 CostUSD=0.18", row, ok)
		}

		// Remove stream file before releasing approval hold to prove previously harvested usage is preserved across ReleaseApproval.
		_ = os.Remove(p.outPath(sp.Pid))
		if err := eReopen.ResumeAs(run, Operator{Name: "alice", Reason: "approved", Harness: "generic"}); err != nil {
			t.Fatal(err)
		}
		if err := eReopen.ReleaseApproval(run, "", holdSeq); err != nil {
			t.Fatalf("ReleaseApproval: %v", err)
		}

		// Next attempt (#2) is offered without spending Retry(Const(1)).
		co2 := Coordinator{Harness: "generic", Session: "coord-held-2", Program: true}
		ins2, err := eReopen.HandOutAs(run, 1, co2)
		if err != nil || len(ins2) != 1 || ins2[0].Attempt != 2 {
			t.Fatalf("HandOutAs after ReleaseApproval = %+v, %v (want Attempt=2)", ins2, err)
		}
		sp2, err := eReopen.SpawnWith(run, ins2[0].Claim, co2, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.outPath(sp2.Pid), []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.12,"usage":{"input_tokens":300,"output_tokens":60}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp2.Pid, HeadlessExited, nil)
		if _, err := eReopen.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		finalRep, err := eReopen.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row1, ok1 := hdFindUnitRow(finalRep, ins[0].Name)
		row2, ok2 := hdFindUnitRow(finalRep, ins2[0].Name)
		if !ok1 || !row1.Partial || row1.TotalTokens != 680 || math.Abs(row1.CostUSD-0.18) > 1e-6 {
			t.Fatalf("final attempt #1 row = %+v (ok=%v), want Partial=true TotalTokens=680 CostUSD=0.18", row1, ok1)
		}
		if !ok2 || row2.Partial || row2.TotalTokens != 360 {
			t.Fatalf("final attempt #2 row = %+v (ok=%v), want Partial=false TotalTokens=360", row2, ok2)
		}
	})

	t.Run("async_late_exit_after_stop_timeout_harvested_across_reopen_and_repeat_stop", func(t *testing.T) {
		d := mkDef("held-stop-async")
		stateDir := t.TempDir()
		ws := t.TempDir()
		p := newHDMockProc()
		// Clamp journal lock deadline via fileJournal.until so Stop's post-lock drain times out fast in tests (~120ms instead of 2s).
		mkEngine := func(timeout time.Duration) (*Engine, *fileJournal) {
			fj := FileJournal(stateDir).(*fileJournal)
			if timeout > 0 {
				fj.until = time.Now().Add(timeout)
			}
			eng := NewEngine(fj, NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           "r-held-async",
				StateRoot:       stateDir,
				Workspace:       ws,
				Harness:         "generic",
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)
			return eng, fj
		}

		e, fj := mkEngine(0)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "generic", Session: "coord-async", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		midBody := `{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":250,"output_tokens":50}}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(midBody), 0o600); err != nil {
			t.Fatal(err)
		}
		// Keep HeadlessRunning across Stop's bounded drain so HeadlessFinal stays false initially.
		p.setState(sp.Pid, HeadlessRunning, func() HeadlessState { return HeadlessRunning })

		if _, err := e.FailedAs(run, ins[0].Name, "approve deploy", FailApproval); err != nil {
			t.Fatal(err)
		}
		fj.until = time.Now().Add(150 * time.Millisecond)
		if err := e.Stop(run, "stop async held"); err != nil {
			t.Fatal(err)
		}
		fj.until = time.Time{}

		// Partial=true is already committed while child is still draining.
		eMid, _ := mkEngine(0)
		repMid, err := eMid.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if row, ok := hdFindUnitRow(repMid, ins[0].Name); !ok || !row.Partial || row.TotalTokens != 300 {
			t.Fatalf("mid-drain held row = %+v (ok=%v), want Partial=true TotalTokens=300", row, ok)
		}

		// Repeat Stop while still running and unchanged appends no duplicate journal record.
		recs1, err := ReadJournal(stateDir, run)
		if err != nil {
			t.Fatal(err)
		}
		fj.until = time.Now().Add(120 * time.Millisecond)
		if err := e.Stop(run, "stop async held"); err != nil {
			t.Fatal(err)
		}
		fj.until = time.Time{}
		recs2, err := ReadJournal(stateDir, run)
		if err != nil || len(recs2) != len(recs1) {
			t.Fatalf("repeat Stop while still running changed journal len %d -> %d", len(recs1), len(recs2))
		}

		// Child now flushes late closing bytes and exits; repeat Stop on reopened Engine harvests and seals HeadlessFinal=true.
		lateBody := midBody + `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.30,"usage":{"input_tokens":750,"output_tokens":150}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(lateBody), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp.Pid, HeadlessExited, nil)

		eLate, _ := mkEngine(0)
		if err := eLate.Stop(run, "finalize late held exit"); err != nil {
			t.Fatal(err)
		}
		repFinal, err := eLate.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if row, ok := hdFindUnitRow(repFinal, ins[0].Name); !ok || !row.Partial || row.TotalTokens != 900 || math.Abs(row.CostUSD-0.30) > 1e-6 {
			t.Fatalf("late-harvested held row = %+v (ok=%v), want Partial=true TotalTokens=900 CostUSD=0.30", row, ok)
		}
		p.resetCounts(sp.Pid)
		if err := eLate.Stop(run, "post-seal no-op"); err != nil {
			t.Fatal(err)
		}
		if stCalls, _, _ := p.counts(sp.Pid); stCalls != 0 {
			t.Fatalf("post-seal State() calls = %d, want 0", stCalls)
		}
	})

	t.Run("cleanly_exited_held_child_before_stop_stays_non_partial", func(t *testing.T) {
		d := mkDef("held-clean-exit")
		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-held-clean",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "generic",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "generic", Session: "coord-clean", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.FailedAs(run, ins[0].Name, "approve migration", FailApproval); err != nil {
			t.Fatal(err)
		}
		// Child exits cleanly on its own BEFORE Stop runs.
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.11,"usage":{"input_tokens":420,"output_tokens":100}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp.Pid, HeadlessExited, nil)
		p.resetCounts(sp.Pid)

		if err := e.Stop(run, "operator pause"); err != nil {
			t.Fatal(err)
		}
		if _, stops, _ := p.counts(sp.Pid); stops != 0 {
			t.Fatalf("Stop called p.Stop %d times on already-exited held child, want 0", stops)
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if row, ok := hdFindUnitRow(rep, ins[0].Name); !ok || row.Partial || row.TotalTokens != 520 || math.Abs(row.CostUSD-0.11) > 1e-6 {
			t.Fatalf("cleanly exited held row = %+v (ok=%v), want Partial=false TotalTokens=520 CostUSD=0.11", row, ok)
		}
	})
}

func TestStopPreservesPreexistingExitedHeadlessRecoveryAndLostCap(t *testing.T) {
	type (
		step      struct{}
		answer    struct{ OK bool }
		doneState struct{}
		stopState struct{}
	)
	mkDef := func(name string) *Def {
		d := New(name)
		a := NewAgent[step, answer](d).Labels("worker")
		done := NewTerminal[doneState](d, Success)
		stopped := NewTerminal[stopState](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		// NoRecovery on exhaustion halt so hitting LostCap=1 routes straight to stopped terminal.
		a.Spec(PromptText("do work"), Retry[step](Const(1), a.To(stopped, "exhausted")).NoRecovery())
		yes := a.To(done, "ok")
		a.Route(func(answer, Ctx) Edge[step] { return yes }, yes)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		return d
	}

	for _, observeCrashBeforeStop := range []bool{true, false} {
		subName := "unobserved_crash_before_stop"
		if observeCrashBeforeStop {
			subName = "pending_recovery_offer_before_stop"
		}
		t.Run(subName, func(t *testing.T) {
			d := mkDef("preexit-" + subName)
			stateDir := t.TempDir()
			p := newHDMockProc()
			e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           RunID("r-" + subName),
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         "generic",
				LostCap:         1,
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)

			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: "generic", Session: "coord-crash-1", Program: true}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatal(err)
			}
			sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p.outPath(sp.Pid), []byte(`{"type":"assistant","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":180,"output_tokens":20}}}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Child crashes / exits without done or failed BEFORE Engine.Stop is called.
			p.setState(sp.Pid, HeadlessExited, nil)
			p.resetCounts(sp.Pid)

			if observeCrashBeforeStop {
				recIns, err := e.HandOutAs(run, 1, co)
				if err != nil || len(recIns) != 1 || recIns[0].Kind != InstructionRecovery {
					t.Fatalf("expected recovery instruction before Stop, got %+v, %v", recIns, err)
				}
			}

			// Operator stops the run: must NOT emit LostCauseStopped, must NOT call p.Stop, and must preserve recovery + LostCap.
			if err := e.Stop(run, "operator pause"); err != nil {
				t.Fatal(err)
			}
			if _, stops, _ := p.counts(sp.Pid); stops != 0 {
				t.Fatalf("Stop called p.Stop %d times on pre-exited child, want 0", stops)
			}
			recs, err := ReadJournal(stateDir, run)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range recs {
				if r.Kind == JournalAttemptLost {
					var d AttemptLostData
					_ = json.Unmarshal(r.Data, &d)
					t.Fatalf("Stop emitted unexpected JournalAttemptLost on pre-exited child: %+v", d)
				}
			}
			if observeCrashBeforeStop {
				stPaused, err := e.Status(run)
				if err != nil || len(stPaused.Recoveries) != 1 || stPaused.Recoveries[0].Unit != ins[0].Name {
					t.Fatalf("Status while stopped lost open recovery offer: %+v, %v", stPaused.Recoveries, err)
				}
			}

			// Resume: coordinator must still receive InstructionRecovery (never silently re-offered as a fresh free attempt).
			if err := e.ResumeAs(run, Operator{Name: "alice", Reason: "inspect crash", Harness: "generic"}); err != nil {
				t.Fatal(err)
			}
			co2 := Coordinator{Harness: "generic", Session: "coord-crash-2", Program: true}
			afterResume, err := e.HandOutAs(run, 1, co2)
			if err != nil || len(afterResume) != 1 || afterResume[0].Kind != InstructionRecovery {
				t.Fatalf("HandOutAs after Resume = %+v, %v (want InstructionRecovery)", afterResume, err)
			}

			// Answering RecoveryRestart must count as LostCauseDied -> LostCauseCap at LostCap=1 (never waived by Stop),
			// taking the exhausted route to stopState and recording Partial=false (crashed on its own, not killed by Stop).
			if err := e.Recover(run, ins[0].Name, RecoveryRestart); err != nil {
				t.Fatalf("Recover(restart): %v", err)
			}
			finalSt, err := e.Status(run)
			if err != nil || finalSt.Phase != RunEnded || finalSt.Outcome != Stopped || finalSt.Terminal != "stopState" {
				t.Fatalf("final Status after LostCap=1 recovery restart = (%+v, %v), want RunEnded Stopped at stopState", finalSt, err)
			}
			finalRep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if row, ok := hdFindUnitRow(finalRep, ins[0].Name); !ok || row.Partial || row.TotalTokens != 200 {
				t.Fatalf("pre-exited crashed child usage row = %+v (ok=%v), want Partial=false TotalTokens=200", row, ok)
			}
		})
	}
}
