package wf

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type hdMockLaunch struct {
	outFile    string
	state      HeadlessState
	stateCalls int
	stopCalls  int
	onStop     func() HeadlessState
}

type hdMockProc struct {
	mu      sync.Mutex
	nextPid int
	byPid   map[int]*hdMockLaunch
}

func newHDMockProc() *hdMockProc {
	return &hdMockProc{
		nextPid: 7000,
		byPid:   map[int]*hdMockLaunch{},
	}
}

func (p *hdMockProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	pid := p.nextPid
	p.byPid[pid] = &hdMockLaunch{
		outFile: outFile,
		state:   HeadlessRunning,
	}
	return pid, uint64(pid), nil
}

func (p *hdMockProc) State(h HeadlessStartedData) HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.byPid[h.Pid]
	if !ok {
		return HeadlessExited
	}
	l.stateCalls++
	return l.state
}

func (p *hdMockProc) Stop(h HeadlessStartedData) error {
	p.mu.Lock()
	l, ok := p.byPid[h.Pid]
	var fn func() HeadlessState
	if ok {
		l.stopCalls++
		fn = l.onStop
		if fn == nil {
			l.state = HeadlessExited
		}
	}
	p.mu.Unlock()
	if fn != nil {
		next := fn()
		p.mu.Lock()
		if ok {
			l.state = next
		}
		p.mu.Unlock()
	}
	return nil
}

func (p *hdMockProc) Sandboxed() string { return "" }

func (p *hdMockProc) setState(pid int, st HeadlessState, onStop func() HeadlessState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.byPid[pid]; ok {
		l.state = st
		l.onStop = onStop
	}
}

func (p *hdMockProc) outPath(pid int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.byPid[pid]; ok {
		return l.outFile
	}
	return ""
}

func (p *hdMockProc) counts(pid int) (stateCalls, stopCalls int, st HeadlessState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.byPid[pid]; ok {
		return l.stateCalls, l.stopCalls, l.state
	}
	return 0, 0, HeadlessExited
}

func (p *hdMockProc) resetCounts(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.byPid[pid]; ok {
		l.stateCalls = 0
		l.stopCalls = 0
	}
}

func hdFindUnitRow(rep UsageReport, unitName string) (UnitUsageRow, bool) {
	for _, r := range rep.Units {
		if r.UnitName == unitName {
			return r, true
		}
	}
	return UnitUsageRow{}, false
}

func hdQuerySQLiteUsageSeq(t *testing.T, stateDir string, run RunID) (usageSeq, cachedSeq int64) {
	t.Helper()
	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	err := withSQLiteReadOnly(dbPath, func(db *sql.DB) error {
		return db.QueryRow(`SELECT CAST(usage_seq AS INTEGER), cached_seq FROM store_meta WHERE id = 1`).Scan(&usageSeq, &cachedSeq)
	})
	if err != nil {
		t.Fatalf("query store_meta: %v", err)
	}
	return usageSeq, cachedSeq
}

func TestSingleShotDrainingRetiredHeadlessStopsSupervisorAndHarvestsUsage(t *testing.T) {
	t.Run("mock draining, pending, and drain timeout", func(t *testing.T) {
		type (
			s1    struct{}
			s2    struct{}
			ans   struct{ OK bool }
			doneS struct{}
			stopS struct{}
		)
		d := New("draining-2step").Labels("pipe")
		a1 := NewAgent[s1, ans](d).Labels("step1")
		a2 := NewAgent[s2, ans](d).Labels("step2")
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)

		a1.Spec(PromptText("step 1"), Retry[s1](Const(1), a1.To(stopped, "s1-fail")))
		to2 := a1.To(a2, "to-2")
		a1.Route(func(ans, Ctx) Edge[s1] { return to2 }, to2)
		a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		a2.Spec(PromptText("step 2"), Retry[s2](Const(1), a2.To(stopped, "s2-fail")))
		toDone := a2.To(done, "ok")
		a2.Route(func(ans, Ctx) Edge[s2] { return toDone }, toDone)
		a2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "drain-mock",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			RunBudget:       RunBudget{Tokens: 5000},
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-drain", Program: true}

		ins1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
		}
		sp1, err := e.SpawnWith(run, ins1[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		// Step 1 calls Done while CLI is running, then flushes stream usage and enters HeadlessDraining.
		if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		stream1 := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","total_cost_usd":0.42,"usage":{"input_tokens":1000,"cache_creation_input_tokens":200,"output_tokens":300}}` + "\n"
		if err := os.WriteFile(p.outPath(sp1.Pid), []byte(stream1), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp1.Pid, HeadlessDraining, func() HeadlessState { return HeadlessExited })

		// Next drive (HandOutAs for step 2) stops HeadlessDraining sp1 and harvests 1500 tokens / $0.42.
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
		}
		if _, stops1, st1 := p.counts(sp1.Pid); stops1 != 1 || st1 != HeadlessExited {
			t.Fatalf("step 1 draining launch: stops=%d state=%d, want 1 and HeadlessExited", stops1, st1)
		}
		if st, err := e.Status(run); err != nil || st.Tokens != 1500 {
			t.Fatalf("after step 1 draining harvest: tokens=%d err=%v, want 1500", st.Tokens, err)
		}

		sp2, err := e.SpawnWith(run, ins2[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Step 2 transitions from HeadlessRunning -> HeadlessDraining once DrainEndedHeadless starts polling.
		stream2 := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","total_cost_usd":0.10,"usage":{"input_tokens":250,"cache_creation_input_tokens":50,"output_tokens":100}}` + "\n"
		readyCh := make(chan struct{})
		go func() {
			<-readyCh
			_ = os.WriteFile(p.outPath(sp2.Pid), []byte(stream2), 0o600)
			p.setState(sp2.Pid, HeadlessDraining, func() HeadlessState { return HeadlessExited })
		}()
		close(readyCh)

		start := time.Now()
		e.DrainEndedHeadless(run, 3*time.Second)
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("DrainEndedHeadless took %s on HeadlessDraining launch, want fast stop+harvest", elapsed)
		}
		if _, stops2, st2 := p.counts(sp2.Pid); stops2 != 1 || st2 != HeadlessExited {
			t.Fatalf("step 2 draining launch: stops=%d state=%d, want 1 and HeadlessExited", stops2, st2)
		}

		st, err := e.Status(run)
		if err != nil || st.Tokens != 1900 {
			t.Fatalf("final RunStatus.Tokens = %d (err=%v), want 1900", st.Tokens, err)
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.TotalTokens != 1900 || !rep.Total.CostReported || math.Abs(rep.Total.CostUSD-0.52) > 1e-9 {
			t.Fatalf("final UsageReport.Total = %+v, want 1900 tokens and $0.52", rep.Total)
		}
		usageSeq, cachedSeq := hdQuerySQLiteUsageSeq(t, stateDir, run)
		if usageSeq <= 0 || usageSeq != cachedSeq {
			t.Fatalf("store_meta usage_seq=%d cached_seq=%d, want usage_seq == cached_seq > 0", usageSeq, cachedSeq)
		}
	})

	t.Run("drain timeout stops hung non-exited retired launch", func(t *testing.T) {
		type (
			s1    struct{}
			ans   struct{ OK bool }
			doneS struct{}
			stopS struct{}
		)
		d := New("drain-timeout")
		a := NewAgent[s1, ans](d)
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("step"), Retry[s1](Const(1), a.To(stopped, "fail")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[s1] { return toDone }, toDone)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "drain-to",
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
		co := Coordinator{Harness: "codex", Session: "coord-to", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		// Keep launch in HeadlessRunning until Stop is called on timeout.
		p.setState(sp.Pid, HeadlessRunning, func() HeadlessState { return HeadlessRunning })
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		if _, stopsBefore, _ := p.counts(sp.Pid); stopsBefore != 0 {
			t.Fatalf("killAllHeadless stopped running Done CLI prematurely (stops=%d)", stopsBefore)
		}
		e.DrainEndedHeadless(run, 120*time.Millisecond)
		if _, stopsAfter, _ := p.counts(sp.Pid); stopsAfter != 1 {
			t.Fatalf("DrainEndedHeadless timeout stops = %d, want 1", stopsAfter)
		}
	})

	t.Run("real osProcess supervisor with lingering process group member", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX process groups required")
		}
		type (
			s1    struct{}
			ans   struct{ OK bool }
			doneS struct{}
			stopS struct{}
		)
		d := New("real-sup-drain").Labels("e2e")
		a := NewAgent[s1, ans](d).Labels("worker")
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("do single-shot work"), Retry[s1](Const(1), a.To(stopped, "fail")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[s1] { return toDone }, toDone)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		binDir := t.TempDir()
		readyFile := filepath.Join(t.TempDir(), "cli-ready")
		goFile := filepath.Join(t.TempDir(), "cli-go")
		fakeClaude := filepath.Join(binDir, "claude")
		script := "#!/bin/sh\n" +
			"sleep 60 </dev/null >/dev/null 2>&1 &\n" +
			"touch " + readyFile + "\n" +
			"while [ ! -f " + goFile + " ]; do sleep 0.02; done\n" +
			`printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","total_cost_usd":0.42,"usage":{"input_tokens":1000,"cache_creation_input_tokens":200,"output_tokens":300}}'` + "\n" +
			"exit 0\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		stateDir := t.TempDir()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "real-drain",
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "codex",
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-real", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, os.Environ(), SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-sp.Pid, syscall.SIGKILL) })

		for deadline := time.Now().Add(5 * time.Second); ; {
			if _, err := os.Stat(readyFile); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for fake claude to start")
			}
			time.Sleep(20 * time.Millisecond)
		}

		// Child submits Done mid-turn, then flushes stream-json result and exits 0 leaving sleep 60 in group.
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goFile, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		e.DrainEndedHeadless(run, headlessExitDrainBound)
		elapsed := time.Since(start)
		if elapsed >= 4*time.Second {
			t.Fatalf("DrainEndedHeadless stalled for %s, want fast stop of lingering group", elapsed)
		}

		for deadline := time.Now().Add(2 * time.Second); groupMembers(sp.Pid) && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		if groupMembers(sp.Pid) {
			t.Fatalf("lingering process group -%d survived DrainEndedHeadless", sp.Pid)
		}

		st, err := e.Status(run)
		if err != nil || st.Tokens != 1500 {
			t.Fatalf("RunStatus.Tokens = %d (err=%v), want 1500", st.Tokens, err)
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.TotalTokens != 1500 || !rep.Total.CostReported || math.Abs(rep.Total.CostUSD-0.42) > 1e-9 {
			t.Fatalf("UsageReport.Total = %+v, want 1500 tokens and $0.42", rep.Total)
		}
		usageSeq, cachedSeq := hdQuerySQLiteUsageSeq(t, stateDir, run)
		if usageSeq <= 0 || usageSeq != cachedSeq {
			t.Fatalf("store_meta usage_seq=%d cached_seq=%d, want usage_seq == cached_seq > 0", usageSeq, cachedSeq)
		}
	})
}

func TestChildSettledLateMetadataAttachedPreservesSettledElapsedAndOrder(t *testing.T) {
	for _, backend := range []string{"sqlite", "mem"} {
		t.Run(backend, func(t *testing.T) {
			type (
				item      struct{ Key string }
				seatStep  struct{}
				ans       struct{ OK bool }
				seatOK    struct{}
				seatStop  struct{}
				mapStep   struct{}
				recovStep struct{}
				finalStep struct{}
				rootOK    struct{}
				rootStop  struct{}
			)
			child := New("cs-seat")
			a := NewAgent[seatStep, ans](child).Labels("seat")
			cOK := NewTerminal[seatOK](child, Success)
			Yield(cOK, func(Ctx) ans { return ans{OK: true} })
			cStop := NewTerminal[seatStop](child, Stopped)
			a.Spec(PromptText("seat"), Retry[seatStep](Const(1), a.To(cStop, "seat-failed")).NoRecovery())
			toCOK := a.To(cOK, "ok")
			a.Route(func(ans, Ctx) Edge[seatStep] { return toCOK }, toCOK)
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

			root := New("cs-root-" + backend)
			m := NewMap[mapStep, item, string, ans](
				root,
				FromValues(item{Key: "item-1"}, item{Key: "item-2"}),
				func(i item) string { return i.Key },
				Typed[item, ans](child),
			)
			recov := NewAgent[recovStep, ans](root).Labels("recover")
			fin := NewAgent[finalStep, ans](root).Labels("final")
			rOK := NewTerminal[rootOK](root, Success)
			rStop := NewTerminal[rootStop](root, Stopped)
			root.OnFailure(Blocked, rStop)
			root.OnFailure(Unavailable, rStop)
			m.OnSiblingFailure(CancelSiblings)
			m.Join(AllOK(), m.To(rOK, "all-ok"), m.To(recov, "recover"))

			recov.Spec(PromptText("recover"), Retry[recovStep](Const(1), recov.To(rStop, "recov-fail")))
			toFin := recov.To(fin, "to-final")
			recov.Route(func(ans, Ctx) Edge[recovStep] { return toFin }, toFin)
			recov.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

			fin.Spec(PromptText("final"), Retry[finalStep](Const(1), fin.To(rStop, "fin-fail")))
			toROK := fin.To(rOK, "recovered")
			fin.Route(func(ans, Ctx) Edge[finalStep] { return toROK }, toROK)
			fin.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

			t0 := time.Date(2026, 12, 15, 6, 0, 0, 0, time.UTC)
			now := t0
			stateDir := t.TempDir()
			var j Journal
			if backend == "sqlite" {
				j = FileJournal(stateDir)
			} else {
				j = MemJournal()
			}
			p := newHDMockProc()
			e := NewEngine(j, NewAdapters(), EngineOptions{
				Defs:            []*Def{root},
				RunID:           "cs-late",
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         "codex",
				Clock:           func() time.Time { return now },
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)

			run, err := e.Run(root, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: "codex", Session: "coord-cs", Program: true}

			// Start both Map children at t = 00:01.
			now = t0.Add(1 * time.Second)
			ins, err := e.HandOutAs(run, 2, co)
			if err != nil || len(ins) != 2 {
				t.Fatalf("HandOutAs map = %v, %v", ins, err)
			}
			sp1, err := e.Spawn(run, ins[0].Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			sp2, err := e.Spawn(run, ins[1].Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}
			if _, err := e.PromptClaim(run, ins[1].Name, ins[1].Claim); err != nil {
				t.Fatal(err)
			}
			p.setState(sp1.Pid, HeadlessExited, nil)

			// At t = 00:10, item-1 fails, cancelling mid-turn item-2 via JournalChildSettled on parent.ID.
			now = t0.Add(10 * time.Second)
			if _, err := e.Failed(run, ins[0].Name, "boom"); err != nil {
				t.Fatal(err)
			}
			recovIns, err := e.HandOutAs(run, 1, co)
			if err != nil || len(recovIns) != 1 {
				t.Fatalf("HandOutAs recov = %v, %v", recovIns, err)
			}

			// Start recoverStep#1 at t = 00:12 and settle it at t = 00:20 (run remains active at finalStep).
			now = t0.Add(12 * time.Second)
			spRecov, err := e.Spawn(run, recovIns[0].Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.PromptClaim(run, recovIns[0].Name, recovIns[0].Claim); err != nil {
				t.Fatal(err)
			}
			p.setState(spRecov.Pid, HeadlessExited, nil)

			now = t0.Add(20 * time.Second)
			if _, err := e.Done(run, recovIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}

			// At t = 30:00 (while run is still active), item-2 finishes flushing mid-turn assistant usage and exits;
			// HandOutAs drives harvestHeadlessUsage() and appends late JournalMetadataAttached onto item-2's instance.
			now = t0.Add(30 * time.Minute)
			midStream := `{"type":"assistant","message":{"id":"msg_mid","model":"claude-sonnet-4-6","usage":{"input_tokens":220,"output_tokens":80}}}` + "\n"
			if err := os.WriteFile(p.outPath(sp2.Pid), []byte(midStream), 0o600); err != nil {
				t.Fatal(err)
			}
			p.setState(sp2.Pid, HeadlessExited, nil)
			finIns, err := e.HandOutAs(run, 1, co)
			if err != nil || len(finIns) != 1 {
				t.Fatalf("HandOutAs final = %v, %v", finIns, err)
			}

			checkSettledOrderAndElapsed := func(phase string, wantNewest string) {
				t.Helper()
				st, err := e.Status(run)
				if err != nil {
					t.Fatal(err)
				}
				var settled []UnitStatus
				for _, u := range st.Units {
					if u.State == UnitDone.String() || u.State == UnitFailed.String() || u.State == UnitWithdrawn.String() {
						settled = append(settled, u)
					}
				}
				if len(settled) < 3 {
					t.Fatalf("%s: settled units = %+v, want >= 3", phase, settled)
				}
				if settled[0].Name != wantNewest {
					t.Fatalf("%s: newest settled unit = %s (%+v), want %s", phase, settled[0].Name, settled, wantNewest)
				}
				var item2Status UnitStatus
				item2Idx := -1
				recovIdx := -1
				for idx, u := range settled {
					if u.Name == recovIns[0].Name {
						recovIdx = idx
					}
					if u.Name == ins[1].Name {
						item2Idx = idx
						item2Status = u
					}
				}
				if item2Idx < 0 || recovIdx < 0 {
					t.Fatalf("%s: missing units in settled: %+v", phase, settled)
				}
				if item2Status.State != UnitWithdrawn.String() {
					t.Fatalf("%s: item-2 state = %q, want %q", phase, item2Status.State, UnitWithdrawn.String())
				}
				if item2Status.Elapsed != 9*time.Second {
					t.Fatalf("%s: item-2 Elapsed = %s, want 9s", phase, item2Status.Elapsed)
				}
				if item2Idx <= recovIdx {
					t.Fatalf("%s: item-2 (idx %d) ordered ahead of recoverStep#1 (idx %d): %+v", phase, item2Idx, recovIdx, settled)
				}
			}

			checkSettledOrderAndElapsed("active-run harvestHeadlessUsage", recovIns[0].Name)

			// Finish finalStep at t = 31:00 and run DrainEndedHeadless at t = 35:00.
			now = t0.Add(31 * time.Minute)
			spFin, err := e.Spawn(run, finIns[0].Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.PromptClaim(run, finIns[0].Name, finIns[0].Claim); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, finIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}
			now = t0.Add(35 * time.Minute)
			p.setState(spFin.Pid, HeadlessExited, nil)
			e.DrainEndedHeadless(run, time.Second)

			checkSettledOrderAndElapsed("post-RunEnded DrainEndedHeadless", finIns[0].Name)

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			row2, ok := hdFindUnitRow(rep, ins[1].Name)
			if !ok || row2.TotalTokens != 300 {
				t.Fatalf("item-2 harvested usage row = %+v (ok=%v), want 300 tokens", row2, ok)
			}
		})
	}
}

func TestZeroUsageExitedHeadlessStreamFinalizedOnceWithoutRescan(t *testing.T) {
	nonUsageStream := strings.Repeat(`{"type":"system","subtype":"log","message":"rate limited before first LLM turn"}`+"\n", 800)

	t.Run("exited before retirement and exited after retirement", func(t *testing.T) {
		for _, mode := range []string{"exited-at-retire", "exited-post-retire", "explicit-tokens-preserved"} {
			t.Run(mode, func(t *testing.T) {
				type (
					s1    struct{}
					s2    struct{}
					ans   struct{ OK bool }
					doneS struct{}
					stopS struct{}
				)
				d := New("zero-stream-" + mode)
				a1 := NewAgent[s1, ans](d).Labels("s1")
				a2 := NewAgent[s2, ans](d).Labels("s2")
				done := NewTerminal[doneS](d, Success)
				stopped := NewTerminal[stopS](d, Stopped)
				d.OnFailure(Blocked, stopped)
				d.OnFailure(Unavailable, stopped)

				a1.Spec(PromptText("step 1"), Retry[s1](Const(1), a1.To(stopped, "fail1")))
				to2 := a1.To(a2, "to2")
				a1.Route(func(ans, Ctx) Edge[s1] { return to2 }, to2)
				a1.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

				a2.Spec(PromptText("step 2"), Retry[s2](Const(1), a2.To(stopped, "fail2")))
				toDone := a2.To(done, "ok")
				a2.Route(func(ans, Ctx) Edge[s2] { return toDone }, toDone)
				a2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

				stateDir := t.TempDir()
				p := newHDMockProc()
				e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
					Defs:            []*Def{d},
					RunID:           RunID("zs-" + mode),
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
				co := Coordinator{Harness: "codex", Session: "coord-zs", Program: true}
				ins1, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins1) != 1 {
					t.Fatal(err)
				}
				sp1, err := e.Spawn(run, ins1[0].Claim, co, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.PromptClaim(run, ins1[0].Name, ins1[0].Claim); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p.outPath(sp1.Pid), []byte(nonUsageStream), 0o600); err != nil {
					t.Fatal(err)
				}

				if mode == "exited-at-retire" {
					p.setState(sp1.Pid, HeadlessExited, nil)
				}
				explicitTok := 0
				if mode == "explicit-tokens-preserved" {
					explicitTok = 42
				}
				if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: explicitTok}); err != nil {
					t.Fatal(err)
				}

				if mode != "exited-at-retire" {
					p.setState(sp1.Pid, HeadlessExited, nil)
					// First drive post-exit harvests and marks HeadlessFinal=true.
					if _, err := e.HandOutAs(run, 0, co); err != nil {
						t.Fatal(err)
					}
				}

				// Reset call counters after step 1 has reached HeadlessExited and finalized,
				// and overwrite step 1's stream file with sentinel tokens to prove ReadStream
				// is never invoked again across future drives, DrainEndedHeadless, or Engine.Usage.
				p.resetCounts(sp1.Pid)
				poisonStream := `{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":99999,"output_tokens":1}}` + "\n"
				if err := os.WriteFile(p.outPath(sp1.Pid), []byte(poisonStream), 0o600); err != nil {
					t.Fatal(err)
				}

				for i := 0; i < 4; i++ {
					if _, err := e.HandOutAs(run, 0, co); err != nil {
						t.Fatal(err)
					}
				}
				ins2, err := e.HandOutAs(run, 1, co)
				if err != nil || len(ins2) != 1 {
					t.Fatal(err)
				}
				sp2, err := e.Spawn(run, ins2[0].Claim, co, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.PromptClaim(run, ins2[0].Name, ins2[0].Claim); err != nil {
					t.Fatal(err)
				}
				stream2 := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","total_cost_usd":0.05,"usage":{"input_tokens":100,"output_tokens":20}}` + "\n"
				if err := os.WriteFile(p.outPath(sp2.Pid), []byte(stream2), 0o600); err != nil {
					t.Fatal(err)
				}
				p.setState(sp2.Pid, HeadlessExited, nil)
				if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
					t.Fatal(err)
				}

				// At RunEnded, store_meta.usage_seq must already equal cached_seq (not "0").
				usageSeq, cachedSeq := hdQuerySQLiteUsageSeq(t, stateDir, run)
				if usageSeq <= 0 || usageSeq != cachedSeq {
					t.Fatalf("at RunEnded (%s): usage_seq=%d cached_seq=%d, want equal > 0", mode, usageSeq, cachedSeq)
				}

				e.DrainEndedHeadless(run, time.Second)
				for i := 0; i < 3; i++ {
					rep, err := e.Usage(run)
					if err != nil {
						t.Fatal(err)
					}
					row1, ok := hdFindUnitRow(rep, ins1[0].Name)
					if !ok {
						t.Fatalf("missing step 1 row in UsageReport: %+v", rep.Units)
					}
					if mode == "explicit-tokens-preserved" && row1.TotalTokens != 42 {
						t.Fatalf("explicit tokens clobbered by 0-usage stream: got %d, want 42", row1.TotalTokens)
					}
					if mode != "explicit-tokens-preserved" && row1.TotalTokens != 0 {
						t.Fatalf("unexpected tokens on 0-usage stream: got %d, want 0", row1.TotalTokens)
					}
				}

				if stCalls, _, _ := p.counts(sp1.Pid); stCalls != 0 {
					t.Fatalf("post-finalization State() calls on 0-usage step 1 (%s) = %d, want 0", mode, stCalls)
				}
			})
		}
	})

	t.Run("customCmd launch is immediately HeadlessFinal with zero post-retirement checks", func(t *testing.T) {
		type (
			s1    struct{}
			ans   struct{ OK bool }
			doneS struct{}
			stopS struct{}
		)
		d := New("custom-cmd-final")
		a := NewAgent[s1, ans](d)
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("step"), Retry[s1](Const(1), a.To(stopped, "fail")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[s1] { return toDone }, toDone)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "custom-hl",
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "codex",
			Headless: &HeadlessConfig{
				Cmd: map[string][]string{"claude": {"custom-claude-wrapper", "--batch"}},
			},
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-cust", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		p.resetCounts(sp.Pid)
		p.setState(sp.Pid, HeadlessExited, nil)
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		p.resetCounts(sp.Pid)
		e.DrainEndedHeadless(run, time.Second)
		if _, err := e.Usage(run); err != nil {
			t.Fatal(err)
		}
		if stCalls, _, _ := p.counts(sp.Pid); stCalls != 0 {
			t.Fatalf("post-retirement State() calls for customCmd launch = %d, want 0", stCalls)
		}
		usageSeq, cachedSeq := hdQuerySQLiteUsageSeq(t, stateDir, run)
		if usageSeq <= 0 || usageSeq != cachedSeq {
			t.Fatalf("customCmd RunEnded: usage_seq=%d cached_seq=%d, want equal > 0", usageSeq, cachedSeq)
		}
	})
}

func TestHeadlessSettledChildrenSurviveRunEndedAndCancelTree(t *testing.T) {
	type (
		childIn   struct{ Key string }
		ans       struct{ OK bool }
		workStep  struct{}
		childDone struct{}
		childStop struct{}
		wrapStep  struct{}
		rootDone  struct{}
		rootStop  struct{}
	)

	t.Run("Sub child settled via UnitFailed halted without TransitionData survives RunEnded", func(t *testing.T) {
		child := New("sub-fail-child").Labels("sub-child")
		a := NewAgent[workStep, ans](child).Labels("worker")
		cDone := NewTerminal[childDone](child, Success)
		Yield(cDone, func(Ctx) ans { return ans{OK: true} })
		cStop := NewTerminal[childStop](child, Stopped)
		// Route returns an off-candidates edge: child halts with JournalRouteOffCandidates -> UnitFailed (no TransitionData),
		// Sub settles child Blocked, and root transitions to rStop (RunEnded -> killAllHeadless).
		a.Spec(PromptText("do sub work"), Retry[workStep](Const(1), a.To(cStop, "exhausted")).NoRecovery())
		toOK := a.To(cDone, "ok")
		a.Route(func(ans, Ctx) Edge[workStep] { return Edge[workStep]{} }, toOK)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))

		root := New("sub-fail-root")
		sub := NewSub[wrapStep](root, Typed[childIn, ans](child), func(Ctx) childIn { return childIn{Key: "s1"} })
		rDone := NewTerminal[rootDone](root, Success)
		rStop := NewTerminal[rootStop](root, Stopped)
		root.OnFailure(Blocked, rStop)
		sub.Exits(OnExit[childDone](sub.To(rDone, "ok")))

		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{root},
			RunID:           "r-sub-fail",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(root, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-sub", Program: true}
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
		// Child submits Done -> off-candidates route halts child with UnitFailed (no TransitionData) while its CLI is still running.
		// Sub settles child Blocked and root transitions to rStop (RunEnded -> killAllHeadless).
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		st, err := e.Status(run)
		if err != nil || st.Phase != RunEnded {
			t.Fatalf("Status = (%+v, %v), want RunEnded", st, err)
		}
		if _, stops, _ := p.counts(sp.Pid); stops != 0 {
			t.Fatalf("killAllHeadless prematurely stopped already-settled UnitFailed Sub child (stops=%d, want 0)", stops)
		}

		// Child now flushes its closing result event and exits cleanly.
		closing := `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.33,"usage":{"input_tokens":900,"cache_creation_input_tokens":100,"cache_read_input_tokens":2000,"output_tokens":250}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(closing), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp.Pid, HeadlessExited, nil)
		e.DrainEndedHeadless(run, time.Second)

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := hdFindUnitRow(rep, ins[0].Name)
		if !ok || row.TotalTokens != 1250 || !row.CostReported || math.Abs(row.CostUSD-0.33) > 1e-6 || row.Partial || row.UsageUnavailable {
			t.Fatalf("harvested Sub row = %+v (ok=%v), want 1250 tokens $0.33 Partial=false UsageUnavailable=false", row, ok)
		}
	})

	for _, loserMode := range []string{"late_vote", "late_failure"} {
		t.Run("Map_"+loserMode+"_survives_RunEnded", func(t *testing.T) {
			child := New("map-late-child").Labels("map-child")
			a := NewAgent[workStep, ans](child)
			cDone := NewTerminal[childDone](child, Success)
			Yield(cDone, func(Ctx) ans { return ans{OK: true} })
			cStop := NewTerminal[childStop](child, Stopped)
			a.Spec(PromptText("do map seat"), Retry[workStep](Const(1), a.To(cStop, "fail")))
			toOK := a.To(cDone, "ok")
			a.Route(func(ans, Ctx) Edge[workStep] { return toOK }, toOK)
			a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))

			type pubStep struct{}
			root := New("map-late-root")
			m := NewMap[wrapStep, childIn, string, ans](root,
				FromValues(childIn{Key: "a"}, childIn{Key: "b"}),
				func(x childIn) string { return x.Key },
				Typed[childIn, ans](child))
			pub := NewAgent[pubStep, ans](root)
			rDone := NewTerminal[rootDone](root, Success)
			rStop := NewTerminal[rootStop](root, Stopped)
			root.OnFailure(Blocked, rStop)
			m.Join(Quorum(1), m.To(pub, "quorum"), m.To(rStop, "short"))
			toEnd := pub.To(rDone, "published")
			pub.Spec(PromptText("publish"), Retry[pubStep](Const(1), pub.To(rStop, "fail")))
			pub.Route(func(ans, Ctx) Edge[pubStep] { return toEnd }, toEnd)

			stateDir := t.TempDir()
			p := newHDMockProc()
			e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{root},
				RunID:           RunID("r-map-" + loserMode),
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         "claude",
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)

			run, err := e.Run(root, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: "claude", Session: "coord-map", Program: true}
			ins, err := e.HandOutAs(run, 2, co)
			if err != nil || len(ins) != 2 {
				t.Fatalf("HandOutAs = %v, %v", ins, err)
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

			// Winner (seat 0) completes and exits cleanly; Map settles seat 1 with Running=true and moves root to pub.
			stream0 := `{"type":"turn.completed","usage":{"input_tokens":200,"cached_input_tokens":50,"output_tokens":40}}` + "\n"
			if err := os.WriteFile(p.outPath(sp0.Pid), []byte(stream0), 0o600); err != nil {
				t.Fatal(err)
			}
			p.setState(sp0.Pid, HeadlessExited, nil)
			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}

			// Loser (seat 1) settles via LateVote (UnitDone) or late failure (UnitWithdrawn) while its Codex CLI is still running.
			if loserMode == "late_vote" {
				if _, err := e.Done(run, ins[1].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := e.Failed(run, ins[1].Name, "too late"); err != nil {
					t.Fatal(err)
				}
			}

			// Root pub finishes, triggering RunEnded -> killAllHeadless while seat 1's settled CLI is still flushing turn.completed.
			pubIns, err := e.HandOutAs(run, 1, co)
			if err != nil || len(pubIns) != 1 {
				t.Fatalf("HandOutAs pub = %v, %v", pubIns, err)
			}
			if _, err := e.PromptClaim(run, pubIns[0].Name, pubIns[0].Claim); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, pubIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
				t.Fatal(err)
			}

			if _, stops, _ := p.counts(sp1.Pid); stops != 0 {
				t.Fatalf("killAllHeadless prematurely stopped settled %s child (stops=%d, want 0)", loserMode, stops)
			}

			// Seat 1's Codex CLI flushes turn.completed and exits cleanly.
			stream1 := `{"type":"turn.completed","usage":{"input_tokens":700,"cached_input_tokens":300,"output_tokens":150}}` + "\n"
			if err := os.WriteFile(p.outPath(sp1.Pid), []byte(stream1), 0o600); err != nil {
				t.Fatal(err)
			}
			p.setState(sp1.Pid, HeadlessExited, nil)
			e.DrainEndedHeadless(run, time.Second)

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			row1, ok := hdFindUnitRow(rep, ins[1].Name)
			// Codex input_tokens=700 includes cached_input_tokens=300 -> non-cached input=400 + output=150 = 550 total tokens.
			if !ok || row1.TotalTokens != 550 || row1.CacheReadTokens != 300 || row1.Partial || row1.UsageUnavailable {
				t.Fatalf("harvested %s row = %+v (ok=%v), want TotalTokens=550 CacheRead=300 Partial=false UsageUnavailable=false", loserMode, row1, ok)
			}
		})
	}

	t.Run("SpawnGraph CancelSiblings skips settled backoff child and marks live cancelled sibling partial", func(t *testing.T) {
		backoffChild := New("sg-backoff-child")
		ba := NewAgent[workStep, ans](backoffChild)
		bcDone := NewTerminal[childDone](backoffChild, Success)
		Yield(bcDone, func(Ctx) ans { return ans{OK: true} })
		bcStop := NewTerminal[childStop](backoffChild, Stopped)
		ba.Spec(PromptText("backoff node"),
			Retry[workStep](Const(1), ba.To(bcStop, "fail")).NoRecovery().
				OnClassBackoff(Aborted, ba.To(bcStop, "aborted"), time.Hour))
		bToOK := ba.To(bcDone, "ok")
		ba.Route(func(ans, Ctx) Edge[workStep] { return bToOK }, bToOK)
		ba.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		Typed[childIn, ans](backoffChild)

		failChild := New("sg-fail-child")
		fa := NewAgent[workStep, ans](failChild)
		fcDone := NewTerminal[childDone](failChild, Success)
		Yield(fcDone, func(Ctx) ans { return ans{OK: true} })
		fcStop := NewTerminal[childStop](failChild, Stopped)
		fa.Spec(PromptText("fail node"), Retry[workStep](Const(1), fa.To(fcStop, "fail")).NoRecovery())
		fToOK := fa.To(fcDone, "ok")
		fa.Route(func(ans, Ctx) Edge[workStep] { return fToOK }, fToOK)
		fa.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("claude")))
		Typed[childIn, ans](failChild)

		root := New("sg-cancel-root")
		g := NewSpawnGraph[wrapStep](root, func(Ctx) (GraphSpec, error) {
			return GraphSpec{
				Nodes: []NodeSpec{
					{ID: "n1", Template: "backoff", Input: childIn{Key: "n1"}},
					{ID: "n2", Template: "fail", Input: childIn{Key: "n2"}},
					{ID: "n3", Template: "backoff", Input: childIn{Key: "n3"}},
				},
			}, nil
		}).Template("backoff", backoffChild).Template("fail", failChild).
			OnSiblingFailure(CancelSiblings).
			Bounds(GraphBounds{MaxNodes: 4, MaxDepth: 2})
		rDone := NewTerminal[rootDone](root, Success)
		rStop := NewTerminal[rootStop](root, Stopped)
		g.Join(AllOK(), g.To(rDone, "ok"), g.To(rStop, "stopped"))

		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{root},
			RunID:           "r-sg-cancel",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)

		run, err := e.Run(root, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "coord-sg", Program: true}
		ins, err := e.HandOutAs(run, 3, co)
		if err != nil || len(ins) != 3 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		byChild := map[string]Instruction{}
		pids := map[string]int{}
		for _, in := range ins {
			byChild[in.Child] = in
			sp, err := e.Spawn(run, in.Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			pids[in.Child] = sp.Pid
			if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
				t.Fatal(err)
			}
		}

		n1, n2, n3 := byChild["wrapStep[n1]"], byChild["wrapStep[n2]"], byChild["wrapStep[n3]"]
		// n3 writes mid-turn assistant usage before being cancelled.
		midN3 := `{"type":"assistant","message":{"model":"claude-sonnet-4-6","usage":{"input_tokens":300,"output_tokens":60}}}` + "\n"
		if err := os.WriteFile(p.outPath(pids[n3.Child]), []byte(midN3), 0o600); err != nil {
			t.Fatal(err)
		}

		// n1 settles its attempt into 1h backoff (UnitFailed, no TransitionData) while its CLI is still flushing result.
		if _, err := e.Failed(run, n1.Name, "rate limited"); err != nil {
			t.Fatal(err)
		}
		// n2 fails terminally -> CancelSiblings runs cancelTree on n1 and n3 -> root transitions to rStop (RunEnded -> killAllHeadless).
		// Keep n2's CLI live too until DrainEndedHeadless so we verify neither n1 nor n2 is killed after settling!
		if _, err := e.Failed(run, n2.Name, "fatal node failure"); err != nil {
			t.Fatal(err)
		}

		if _, stopsN1, _ := p.counts(pids[n1.Child]); stopsN1 != 0 {
			t.Fatalf("settled backoff child n1 was prematurely stopped by cancelTree/killAllHeadless (stops=%d, want 0)", stopsN1)
		}
		if _, stopsN2, _ := p.counts(pids[n2.Child]); stopsN2 != 0 {
			t.Fatalf("settled failed child n2 was prematurely stopped by killAllHeadless (stops=%d, want 0)", stopsN2)
		}
		if _, stopsN3, _ := p.counts(pids[n3.Child]); stopsN3 == 0 {
			t.Fatalf("live active sibling n3 was not stopped by cancelTree")
		}

		// n1 and n2 now flush their closing result events and exit cleanly.
		resN1 := `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.10,"usage":{"input_tokens":400,"output_tokens":80}}` + "\n"
		resN2 := `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.20,"usage":{"input_tokens":500,"output_tokens":100}}` + "\n"
		if err := os.WriteFile(p.outPath(pids[n1.Child]), []byte(resN1), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.outPath(pids[n2.Child]), []byte(resN2), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(pids[n1.Child], HeadlessExited, nil)
		p.setState(pids[n2.Child], HeadlessExited, nil)
		e.DrainEndedHeadless(run, time.Second)

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row1, ok1 := hdFindUnitRow(rep, n1.Name)
		row2, ok2 := hdFindUnitRow(rep, n2.Name)
		row3, ok3 := hdFindUnitRow(rep, n3.Name)
		if !ok1 || row1.TotalTokens != 480 || row1.Partial || row1.UsageUnavailable {
			t.Fatalf("n1 row = %+v (ok=%v), want 480 tokens Partial=false", row1, ok1)
		}
		if !ok2 || row2.TotalTokens != 600 || row2.Partial || row2.UsageUnavailable {
			t.Fatalf("n2 row = %+v (ok=%v), want 600 tokens Partial=false", row2, ok2)
		}
		if !ok3 || row3.TotalTokens != 360 || !row3.Partial || row3.UsageUnavailable {
			t.Fatalf("n3 cancelled live row = %+v (ok=%v), want 360 tokens Partial=true UsageUnavailable=false", row3, ok3)
		}
	})
}

func TestDrainEndedHeadlessTimeoutHarvestsPartialAndUnknown(t *testing.T) {
	type (
		s1    struct{}
		ans   struct{ OK bool }
		doneS struct{}
		stopS struct{}
	)
	mkDef := func(name, family string) *Def {
		d := New(name).Labels("timeout-suite")
		a := NewAgent[s1, ans](d).Labels(family + "-worker")
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)
		a.Spec(PromptText("work"), Retry[s1](Const(1), a.To(stopped, "fail")))
		toDone := a.To(done, "ok")
		a.Route(func(ans, Ctx) Edge[s1] { return toDone }, toDone)
		a.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed(family)))
		return d
	}

	t.Run("Claude partial stream harvested on timeout while still running and sealed monotonically on later exit", func(t *testing.T) {
		d := mkDef("drain-timeout-claude", "claude")
		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-to-claude",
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
		co := Coordinator{Harness: "codex", Session: "coord-to-cl", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		// Keep launch HeadlessRunning even after p.Stop (simulating async osProcess supervisor).
		p.setState(sp.Pid, HeadlessRunning, func() HeadlessState { return HeadlessRunning })

		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		// Child writes mid-turn assistant usage AFTER Done and BEFORE DrainEndedHeadless times out, but hangs before exiting.
		midStream := `{"type":"assistant","message":{"id":"msg_1","model":"claude-opus-4-6","usage":{"input_tokens":1200,"cache_read_input_tokens":5000,"output_tokens":300}}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(midStream), 0o600); err != nil {
			t.Fatal(err)
		}

		e.DrainEndedHeadless(run, 100*time.Millisecond)
		if _, stops, _ := p.counts(sp.Pid); stops != 1 {
			t.Fatalf("timeout stops = %d, want 1", stops)
		}

		repMid, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		rowMid, ok := hdFindUnitRow(repMid, ins[0].Name)
		if !ok || rowMid.TotalTokens != 1500 || rowMid.CacheReadTokens != 5000 || !rowMid.Partial || rowMid.UsageUnavailable {
			t.Fatalf("post-timeout Claude row = %+v (ok=%v), want 1500 tokens CacheRead=5000 Partial=true UsageUnavailable=false", rowMid, ok)
		}
		renderedMid := RenderUsage(repMid)
		if !strings.Contains(renderedMid, "Note: 1 unit had partial usage (stopped before clean exit)\n") {
			t.Fatalf("RenderUsage missing partial usage note:\n%s", renderedMid)
		}

		// Verify HeadlessFinal is still false and a repeat timeout with no new stream bytes emits no duplicate journal record.
		recs1, err := ReadJournal(stateDir, run)
		if err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, 60*time.Millisecond)
		recs2, err := ReadJournal(stateDir, run)
		if err != nil || len(recs2) != len(recs1) {
			t.Fatalf("repeat timeout emitted duplicate record: %d -> %d (err=%v)", len(recs1), len(recs2), err)
		}

		// Async supervisor finishes killing child after it flushes closing result; next DrainEndedHeadless seals HeadlessFinal=true while preserving Partial=true.
		finalStream := midStream + `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.44,"usage":{"input_tokens":1400,"cache_read_input_tokens":5000,"output_tokens":350}}` + "\n"
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(finalStream), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp.Pid, HeadlessExited, nil)
		e.DrainEndedHeadless(run, time.Second)

		repFinal, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		rowFinal, ok := hdFindUnitRow(repFinal, ins[0].Name)
		if !ok || rowFinal.TotalTokens != 1750 || !rowFinal.CostReported || math.Abs(rowFinal.CostUSD-0.44) > 1e-6 || !rowFinal.Partial || rowFinal.UsageUnavailable {
			t.Fatalf("sealed post-exit Claude row = %+v (ok=%v), want 1750 tokens $0.44 Partial=true UsageUnavailable=false", rowFinal, ok)
		}
		p.resetCounts(sp.Pid)
		e.DrainEndedHeadless(run, time.Second)
		if stCalls, _, _ := p.counts(sp.Pid); stCalls != 0 {
			t.Fatalf("expected HeadlessFinal=true (0 State calls), got %d", stCalls)
		}
	})

	t.Run("Codex without turn.completed on timeout marks Partial and UsageUnavailable and renders dashes", func(t *testing.T) {
		d := mkDef("drain-timeout-codex", "codex")
		stateDir := t.TempDir()
		p := newHDMockProc()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-to-codex",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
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
		co := Coordinator{Harness: "claude", Session: "coord-to-cx", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		sp, err := e.SpawnWith(run, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.outPath(sp.Pid), []byte(`{"type":"thread.started","thread_id":"th-cx-1"}`+"\n"+`{"type":"turn.started"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p.setState(sp.Pid, HeadlessRunning, func() HeadlessState { return HeadlessRunning })

		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, 100*time.Millisecond)

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := hdFindUnitRow(rep, ins[0].Name)
		if !ok || !row.Partial || !row.UsageUnavailable || row.TotalTokens != 0 {
			t.Fatalf("post-timeout Codex row = %+v (ok=%v), want Partial=true UsageUnavailable=true TotalTokens=0", row, ok)
		}
		if rep.Total.UnknownUsageUnits != 1 || rep.Total.PartialUnits != 1 {
			t.Fatalf("Total = %+v, want UnknownUsageUnits=1 PartialUnits=1", rep.Total)
		}
		rendered := RenderUsage(rep)
		for _, line := range strings.Split(strings.TrimSuffix(rendered, "\n"), "\n") {
			if strings.HasPrefix(line, "codex-worker ") || strings.HasPrefix(line, "TOTAL ") {
				fields := strings.Fields(line)
				if len(fields) != 7 || fields[1] != "1" {
					t.Fatalf("unexpected fields %v in:\n%s", fields, rendered)
				}
				for col := 2; col < 7; col++ {
					if fields[col] != "--" {
						t.Fatalf("expected \"--\" in col %d of %q, got %q", col, line, fields[col])
					}
				}
			}
		}
		if !strings.Contains(rendered, "Note: 1 unit had unknown usage (no usage emitted before exit or transcript unavailable)\n") {
			t.Fatalf("RenderUsage missing unknown-usage note:\n%s", rendered)
		}
	})
}
