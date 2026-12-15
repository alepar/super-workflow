package wf

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"
)

type internalHangHeadlessProc struct {
	mu      sync.Mutex
	nextPid int
	live    map[int]bool
	outs    map[int]string
}

func newInternalHangHeadlessProc() *internalHangHeadlessProc {
	return &internalHangHeadlessProc{
		nextPid: 7000,
		live:    map[int]bool{},
		outs:    map[int]string{},
	}
}

func (p *internalHangHeadlessProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	pid := p.nextPid
	p.live[pid] = true
	p.outs[pid] = outFile
	return pid, uint64(pid), nil
}

func (p *internalHangHeadlessProc) State(h HeadlessStartedData) HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live[h.Pid] {
		return HeadlessRunning
	}
	return HeadlessExited
}

func (p *internalHangHeadlessProc) Stop(h HeadlessStartedData) error {
	p.mu.Lock()
	p.live[h.Pid] = false
	p.mu.Unlock()
	return nil
}

func (p *internalHangHeadlessProc) Sandboxed() string { return "" }

func TestDrainEndedHeadlessAndNextWaitClampToJournalLockDeadline(t *testing.T) {
	type (
		askStep  struct{}
		ans      struct{ OK bool }
		doneStep struct{}
		stopStep struct{}
	)
	buildDef := func(name string) *Def {
		d := New(name).Labels("suite")
		a := NewAgent[askStep, ans](d).Labels("worker")
		done := NewTerminal[doneStep](d, Success)
		stop := NewTerminal[stopStep](d, Stopped)
		d.OnFailure(Blocked, stop)
		d.OnFailure(Unavailable, stop)
		a.Spec(PromptText("work"), Retry[askStep](Const(1), a.To(stop, "exhausted")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[askStep] { return toDone }, toDone)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		return d
	}

	t.Run("DrainEndedHeadless polling loop clamps to lockDeadline", func(t *testing.T) {
		stateDir := t.TempDir()
		d := buildDef("drain-ld")
		proc := newInternalHangHeadlessProc()
		setupJ := FileJournal(stateDir)
		setupEng := NewEngine(setupJ, NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-ld-1",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		run, err := setupEng.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-ld", Program: true}
		ins, err := setupEng.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := setupEng.Spawn(run, ins[0].Claim, co, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := setupEng.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := setupEng.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// New CLI-style budgeted journal with a 250ms lockDeadline, while caller
		// passes the 5s headlessExitDrainBound.
		j := FileJournal(stateDir)
		setLockDeadline(j, time.Now().Add(250*time.Millisecond))
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			StateRoot:       stateDir,
			HeadlessProcess: proc,
		}).(*Engine)

		start := time.Now()
		e.DrainEndedHeadless(run, headlessExitDrainBound)
		if elapsed := time.Since(start); elapsed >= 2500*time.Millisecond {
			t.Fatalf("DrainEndedHeadless(5s) with 250ms lockDeadline took %s, want clamped well below 5s", elapsed)
		}
	})

	t.Run("NextWait clamps drain to lockDeadline even when passed a larger timeout", func(t *testing.T) {
		stateDir := t.TempDir()
		ws := t.TempDir()
		d := buildDef("next-ld")
		proc := newInternalHangHeadlessProc()
		setupEng := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-ld-2",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		run, err := setupEng.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-ld-2", Program: true}
		ins, err := setupEng.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		sp, err := setupEng.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(proc.outs[sp.Pid], []byte(`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":75,"output_tokens":25}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := setupEng.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if _, err := setupEng.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		j := FileJournal(stateDir)
		setLockDeadline(j, time.Now().Add(450*time.Millisecond))
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			StateRoot:       stateDir,
			Workspace:       ws,
			HeadlessProcess: proc,
		}).(*Engine)

		start := time.Now()
		res, err := e.NextWait(run, 1, co, 5*time.Second)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Instructions) != 1 || res.Instructions[0].Kind != InstructionEnded {
			t.Fatalf("NextWait = %+v, want InstructionEnded", res)
		}
		if res.usage == nil || res.usage.Total.TotalTokens != 100 {
			t.Fatalf("NextWait res.usage = %+v, want 100 live-sampled tokens", res.usage)
		}
		if elapsed >= 2500*time.Millisecond {
			t.Fatalf("NextWait(5s) with 450ms lockDeadline took %s, want clamped well below 5s", elapsed)
		}
	})
}
