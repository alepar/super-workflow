package wf

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

type mcpSimChild struct {
	running bool
	drains  int
	stopped bool
	stdout  string
}

type mcpSimProcess struct {
	children    []*mcpSimChild
	byOut       map[string]*mcpSimChild
	onSpawn     func(idx int, argv []string, c *mcpSimChild)
	drainPolls  int // extra HeadlessDraining polls after Stop before HeadlessExited
	stopCalls   int
	startCounts int
}

func (p *mcpSimProcess) Start(argv, _ []string, _, _, stdout, _, _ string) (int, uint64, error) {
	p.startCounts++
	c := &mcpSimChild{running: true, drains: p.drainPolls, stdout: stdout}
	p.children = append(p.children, c)
	if p.byOut == nil {
		p.byOut = map[string]*mcpSimChild{}
	}
	p.byOut[stdout] = c
	if p.onSpawn != nil {
		p.onSpawn(len(p.children), slices.Clone(argv), c)
	}
	return 1000 + len(p.children), uint64(len(p.children)), nil
}

func (p *mcpSimProcess) State(h HeadlessStartedData) HeadlessState {
	c := p.byOut[h.Out]
	if c == nil {
		return HeadlessExited
	}
	if c.running && !c.stopped {
		return HeadlessRunning
	}
	if h.SingleShot && c.drains > 0 {
		c.drains--
		return HeadlessDraining
	}
	return HeadlessExited
}

func (p *mcpSimProcess) Stop(h HeadlessStartedData) error {
	p.stopCalls++
	if c := p.byOut[h.Out]; c != nil {
		c.stopped = true
		c.running = false
	}
	return nil
}

func (*mcpSimProcess) Sandboxed() string { return "" }

func newMCPTestDef(name string, opts ...DispatchOption) *Def {
	d := New(name)
	a := NewAgent[ssAsk, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	gaveUp := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, gaveUp)
	d.OnFailure(Unavailable, gaveUp)
	a.Spec(PromptText("Do work."), Retry[ssAsk](Const(1), a.To(gaveUp, "gave up")))
	next := a.To(done, "ok")
	a.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return next }, next)
	baseOpts := []DispatchOption{OnFamily(FamilyNamed("claude")), ModelTier(TierLight)}
	a.Dispatch(append(baseOpts, opts...)...)
	return d
}

func TestHeadlessMCPHealthTransientAutoRetryInDrive(t *testing.T) {
	d := newMCPTestDef("mcp-transient")
	j := MemJournal()
	root := t.TempDir()
	runDir := func(id RunID) string { return filepath.Join(root, "runs", string(id)) }
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var e *Engine
	var runID RunID
	proc := &mcpSimProcess{}
	proc.onSpawn = func(idx int, _ []string, c *mcpSimChild) {
		switch idx {
		case 1:
			// Attempt 1 fails MCP init while still running (no result event).
			stream := `{"type":"system","subtype":"init","session_id":"s1","mcp_servers":[{"name":"ok","status":"connected"},{"name":"my-mcp","status":"failed"}]}` + "\n"
			if err := os.WriteFile(c.stdout, []byte(stream), 0o600); err != nil {
				t.Fatal(err)
			}
		case 2:
			// Attempt 2 connects cleanly.
			stream := `{"type":"system","subtype":"init","session_id":"s2","mcp_servers":[{"name":"ok","status":"connected"},{"name":"my-mcp","status":"connected"}]}` + "\n"
			if err := os.WriteFile(c.stdout, []byte(stream), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	e = NewEngine(j, NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-mcp",
		Clock:           func() time.Time { return now },
		StateRoot:       root,
		RunDir:          runDir,
		Harness:         "codex",
		Headless:        &HeadlessConfig{All: "claude"},
		HeadlessProcess: proc,
	}).(*Engine)
	var err error
	runID, err = e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	driver := &RunDriver{
		Run:         runID,
		Coordinator: Coordinator{Harness: "codex", Session: "drv"},
		Environ:     []string{"PATH=" + t.TempDir()},
		SingleShot:  true,
		Out:         &out,
	}

	// Step 1 spawns attempt 1 (which writes failed MCP init while running).
	st, err := driver.Step(e)
	if err != nil || st != DriveGoing || proc.startCounts != 1 {
		t.Fatalf("Step 1 = (%v, %v), starts=%d; want DriveGoing, 1 start", st, err, proc.startCounts)
	}

	// Step 2 sees failed MCP on attempt 1, stops it, emits DegradedMCPFailed +
	// AttemptLost(LostCauseMCPFailed), and immediately spawns attempt 2 without pausing!
	st, err = driver.Step(e)
	if err != nil || st != DriveGoing {
		t.Fatalf("Step 2 = (%v, %v), pauses=%+v; want DriveGoing without pause", st, err, driver.Paused)
	}
	if proc.stopCalls == 0 || proc.startCounts != 2 {
		t.Fatalf("after Step 2: stopCalls=%d startCounts=%d, want >=1 stop and 2 starts", proc.stopCalls, proc.startCounts)
	}

	// Complete attempt 2 and verify run succeeds with Retry Const(1) unspent on attempt 1.
	rs, err := e.Status(runID)
	if err != nil {
		t.Fatal(err)
	}
	liveUnit := ""
	for _, u := range rs.Units {
		if u.State == UnitRunning.String() || u.State == UnitStarted.String() {
			liveUnit = u.Name
		}
	}
	if liveUnit == "" {
		t.Fatalf("expected live attempt-2 unit, got units %+v", rs.Units)
	}
	if _, err := e.Done(runID, liveUnit, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("Done on attempt 2: %v", err)
	}

	st, err = driver.Step(e)
	if err != nil || st != DriveSucceeded {
		t.Fatalf("Step 3 = (%v, %v), want DriveSucceeded", st, err)
	}

	rs, err = e.Status(runID)
	if err != nil {
		t.Fatal(err)
	}
	foundDegraded := false
	for _, dg := range rs.Degraded {
		if dg.Kind == DegradedMCPFailed && strings.Contains(dg.Cause, "my-mcp (failed)") && dg.Action == "offered again" {
			foundDegraded = true
		}
	}
	if !foundDegraded {
		t.Fatalf("missing DegradedMCPFailed record in %+v", rs.Degraded)
	}

	unlock, _ := j.Lock(runID)
	recs, _ := j.Records(runID)
	unlock()
	sawLost := false
	for _, rec := range recs {
		if rec.Kind == JournalRecoveryOffered {
			t.Fatalf("unexpected JournalRecoveryOffered on MCP init failure")
		}
		if rec.Kind == JournalAttemptLost {
			var al AttemptLostData
			_ = json.Unmarshal(rec.Data, &al)
			if al.Cause == LostCauseMCPFailed {
				sawLost = true
			}
		}
	}
	if !sawLost {
		t.Fatal("missing JournalAttemptLost with LostCauseMCPFailed")
	}
}

func TestHeadlessMCPHealthNonSingleShotAndDrainSafety(t *testing.T) {
	t.Run("non-single-shot UnitHanded child failing MCP init is re-offered immediately without waiting UnstartedGrace", func(t *testing.T) {
		d := newMCPTestDef("mcp-handed")
		proc := &mcpSimProcess{
			onSpawn: func(idx int, _ []string, c *mcpSimChild) {
				if idx == 1 {
					_ = os.WriteFile(c.stdout, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"herdr","status":"needs-auth"}]}`+"\n"), 0o600)
				}
			},
		}
		root := t.TempDir()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-handed",
			Clock:           func() time.Time { return now }, // frozen clock: 0s elapsed (< 5m UnstartedGrace)
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:         "codex",
			HeadlessProcess: proc,
		}).(*Engine)
		id, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c1"}
		ins1, err := e.HandOutAs(id, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("first HandOutAs: %v %+v", err, ins1)
		}
		// Non-single-shot spawn leaves unit in UnitHanded.
		if _, err := e.SpawnWith(id, ins1[0].Claim, co, []string{"PATH=" + t.TempDir()}, SpawnOptions{SingleShot: false}); err != nil {
			t.Fatalf("SpawnWith: %v", err)
		}

		// Frozen clock (0s elapsed): next HandOutAs kills failed-MCP UnitHanded child and immediately hands out attempt 2!
		ins2, err := e.HandOutAs(id, 1, co)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("second HandOutAs: %v %+v", err, ins2)
		}
		if ins2[0].Attempt != 2 || ins2[0].Claim == ins1[0].Claim {
			t.Fatalf("want attempt 2 with fresh claim, got attempt=%d claim=%q (first=%q)", ins2[0].Attempt, ins2[0].Claim, ins1[0].Claim)
		}
	})

	t.Run("draining process group defers AttemptLost until HeadlessExited", func(t *testing.T) {
		d := newMCPTestDef("mcp-drain")
		proc := &mcpSimProcess{
			drainPolls: 2, // stays HeadlessDraining on the poll right after Stop
			onSpawn: func(idx int, _ []string, c *mcpSimChild) {
				if idx == 1 {
					_ = os.WriteFile(c.stdout, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"db","status":"failed"}]}`+"\n"), 0o600)
				}
			},
		}
		root := t.TempDir()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-drain",
			Clock:           func() time.Time { return now },
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:         "codex",
			HeadlessProcess: proc,
		}).(*Engine)
		id, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c1"}
		ins1, _ := e.HandOutAs(id, 1, co)
		if _, err := e.SpawnWith(id, ins1[0].Claim, co, []string{"PATH=" + t.TempDir()}, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}

		// Poll 1: detects failed MCP, sends Stop, sees HeadlessDraining -> must NOT offer replacement yet!
		insDraining, err := e.HandOutAs(id, 1, co)
		if err != nil || len(insDraining) != 0 {
			t.Fatalf("while draining, HandOutAs must offer nothing: err=%v ins=%+v", err, insDraining)
		}
		if proc.stopCalls == 0 {
			t.Fatal("expected Stop while draining")
		}

		// Poll 2: group finished draining (HeadlessExited) -> now loses attempt 1 and offers attempt 2!
		insExited, err := e.HandOutAs(id, 1, co)
		if err != nil || len(insExited) != 1 || insExited[0].Attempt != 2 {
			t.Fatalf("after drain completed, want attempt 2 offer: err=%v ins=%+v", err, insExited)
		}
	})
}

func TestHeadlessMCPHealthPermanentFailureHitsLostCapAndPauses(t *testing.T) {
	d := newMCPTestDef("mcp-cap")
	proc := &mcpSimProcess{
		onSpawn: func(_ int, _ []string, c *mcpSimChild) {
			_ = os.WriteFile(c.stdout, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"broken","status":"failed"}]}`+"\n"), 0o600)
		},
	}
	root := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-cap",
		LostCap:         3,
		Clock:           func() time.Time { return now },
		StateRoot:       root,
		RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:         "codex",
		Headless:        &HeadlessConfig{All: "claude"},
		HeadlessProcess: proc,
	}).(*Engine)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	driver := &RunDriver{
		Run:         id,
		Coordinator: Coordinator{Harness: "codex", Session: "drv"},
		Environ:     []string{"PATH=" + t.TempDir()},
		SingleShot:  true,
		Out:         &out,
	}
	var final DriveState
	for range 6 {
		var err error
		final, err = driver.Step(e)
		if err != nil {
			t.Fatal(err)
		}
		if final == DrivePaused {
			break
		}
	}
	if final != DrivePaused || proc.startCounts != 3 {
		t.Fatalf("final=%v starts=%d, want DrivePaused after LostCap=3 attempts; out:\n%s", final, proc.startCounts, out.String())
	}
}

func TestHeadlessMCPHealthDisabledAndRoleScopedCases(t *testing.T) {
	runOnce := func(t *testing.T, cfg *HeadlessConfig, opts ...DispatchOption) (reoffered bool, starts int) {
		t.Helper()
		d := newMCPTestDef("mcp-case", opts...)
		proc := &mcpSimProcess{
			onSpawn: func(_ int, _ []string, c *mcpSimChild) {
				// Emit a failed MCP init event to verify whether checking is active or disabled.
				_ = os.WriteFile(c.stdout, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"bad","status":"failed"}]}`+"\n"), 0o600)
			},
		}
		root := t.TempDir()
		ws := t.TempDir()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r",
			Workspace:       ws,
			Clock:           func() time.Time { return now },
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:         "codex",
			Headless:        cfg,
			HeadlessProcess: proc,
		}).(*Engine)
		id, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "c1"}
		ins1, _ := e.HandOutAs(id, 1, co)
		if _, err := e.SpawnWith(id, ins1[0].Claim, co, []string{"PATH=" + t.TempDir()}, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		ins2, err := e.HandOutAs(id, 1, co)
		if err != nil {
			t.Fatal(err)
		}
		return len(ins2) == 1 && ins2[0].Attempt == 2, proc.stopCalls
	}

	if reoffered, stops := runOnce(t, nil, NoMCP()); reoffered || stops != 0 {
		t.Errorf("NoMCP() without MCPConfig should disable MCP check: reoffered=%v stops=%d", reoffered, stops)
	}
	if reoffered, stops := runOnce(t, &HeadlessConfig{SkipMCPCheck: true}); reoffered || stops != 0 {
		t.Errorf("SkipMCPCheck should disable MCP check: reoffered=%v stops=%d", reoffered, stops)
	}
	if reoffered, stops := runOnce(t, &HeadlessConfig{Cmd: map[string][]string{"claude": {"/bin/echo", "{unit}"}}}); reoffered || stops != 0 {
		t.Errorf("custom --headless-cmd should disable MCP check: reoffered=%v stops=%d", reoffered, stops)
	}
	if reoffered, stops := runOnce(t, nil, NoMCP(), MCPConfig(".wf/mcp/role.json")); !reoffered || stops == 0 {
		t.Errorf("NoMCP() WITH MCPConfig must keep MCP check active: reoffered=%v stops=%d", reoffered, stops)
	}
}

func TestHeadlessMCPHealthRejectsDegradedBridgeSeedAndSurfacesInTail(t *testing.T) {
	// 1. Bridge seed with failed MCP in init is marked OK=false and never returned by SeedShared.
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "claude")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	type scoutStep struct{}
	d := New("mcp-seed")
	scout := NewAgent[scoutStep, ssAnswer](d)
	worker := NewAgent[ssAsk, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	gaveUp := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, gaveUp)
	d.OnFailure(Unavailable, gaveUp)
	scout.Spec(PromptText("Scout."), Retry[scoutStep](Const(1), scout.To(gaveUp, "x")))
	scout.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierTop))
	scout.Then(scout.To(worker, "next"))
	worker.Spec(PromptText("Work."), Retry[ssAsk](Const(1), worker.To(gaveUp, "x")))
	worker.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierLight), ForkFrom(scout))
	worker.Then(worker.To(done, "ok"))

	launches := 0
	proc := &seedOKProcess{onStartStatus: func(_ []string, stdout, status string) {
		launches++
		if launches == 1 {
			_ = os.WriteFile(stdout, []byte(`{"type":"system","subtype":"init","session_id":"scout-1","mcp_servers":[{"name":"gh","status":"connected"}]}`+"\n"+`{"type":"result","subtype":"success","is_error":false}`+"\n"), 0o600)
			_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
			return
		}
		// Valid BridgeOK stream EXCEPT system/init reports a failed MCP server!
		guard := `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
		initBadMCP := `{"type":"system","subtype":"init","session_id":"bridge-bad","permissionMode":"dontAsk","mcp_servers":[{"name":"gh","status":"failed"}]}` + "\n"
		ready := `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n"
		okEv := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1}` + "\n"
		_ = os.WriteFile(stdout, []byte(guard+initBadMCP+ready+okEv), 0o600)
		_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
	}}
	root := t.TempDir()
	j := MemJournal()
	e := NewEngine(j, NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-seed-mcp",
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
		StateRoot:       root,
		RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:         "codex",
		Headless:        &HeadlessConfig{Bins: map[string]string{"claude": binPath}},
		HeadlessProcess: proc,
	}).(*Engine)
	SkipForkSessionVerify(e)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "c1"}
	env := []string{"PATH=" + binDir}
	sIns, _ := e.HandOutAs(id, 1, co)
	if _, err := e.SpawnWith(id, sIns[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(id, sIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	wIns, _ := e.HandOutAs(id, 1, co)
	seeds, err := e.SeedShared(id, []string{wIns[0].Claim}, 1, co, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(seeds) != 0 {
		t.Fatalf("failed-MCP bridge seed must be rejected, got seeds=%v", seeds)
	}
	unlock, _ := j.Lock(id)
	recs, _ := j.Records(id)
	unlock()
	var finalSeed *HeadlessSeedData
	for _, r := range recs {
		if r.Kind == JournalHeadlessSeeded {
			var sd HeadlessSeedData
			_ = json.Unmarshal(r.Data, &sd)
			if !sd.Reserved {
				finalSeed = &sd
			}
		}
	}
	if finalSeed == nil || finalSeed.OK || !strings.Contains(finalSeed.Detail, "mcp init failed: gh (failed)") {
		t.Fatalf("final bridge seed = %+v, want OK=false Detail containing 'mcp init failed: gh (failed)'", finalSeed)
	}

	// 2. RenderUnitTail surfaces MCPFailed cleanly.
	tailText := RenderUnitTail(UnitTail{
		Unit:      "ssAsk#1",
		State:     "running",
		Harness:   "claude",
		Pid:       1234,
		Stream:    "/tmp/out.stdout",
		MCPFailed: []harness.HeadlessMCPServer{{Name: "gh", Status: "failed"}, {Name: "herdr", Status: "needs-auth"}},
	})
	if !strings.Contains(tailText, "failed mcp servers: gh (failed), herdr (needs-auth)\n") {
		t.Errorf("RenderUnitTail missing failed mcp servers line:\n%s", tailText)
	}
	if strings.Contains(tailText, "holds nothing this reader knows") {
		t.Errorf("RenderUnitTail should not say stream holds nothing when MCPFailed is present:\n%s", tailText)
	}

	// 3. CLI `tail --json` populates mcpFailed from the child's stdout stream.
	tailStateDir := t.TempDir()
	tailDef := newMCPTestDef("mcp-tail-cli")
	tailProc := &mcpSimProcess{
		onSpawn: func(_ int, _ []string, c *mcpSimChild) {
			_ = os.WriteFile(c.stdout, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"gh","status":"failed"},{"name":"ok","status":"connected"}]}`+"\n"), 0o600)
		},
	}
	tailEng := NewEngine(rootedFileJournal(tailStateDir, ""), NewAdapters(), EngineOptions{
		Defs:            []*Def{tailDef},
		RunID:           "r-tail",
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
		StateRoot:       tailStateDir,
		RunDir:          func(id RunID) string { return filepath.Join(tailStateDir, "runs", string(id)) },
		Harness:         "codex",
		HeadlessProcess: tailProc,
	}).(*Engine)
	tailRunID, err := tailEng.Run(tailDef, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tIns, _ := tailEng.HandOutAs(tailRunID, 1, co)
	if _, err := tailEng.SpawnWith(tailRunID, tIns[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	var tailOut, tailErr bytes.Buffer
	code := CLI(MainConfig{Defs: []Registration{{Def: tailDef}}}, []string{"tail", string(tailRunID), tIns[0].Name, "--state-dir", tailStateDir, "--json"}, &tailOut, &tailErr)
	if code != 0 {
		t.Fatalf("CLI tail --json exited %d: %s", code, tailErr.String())
	}
	var parsedTail UnitTail
	if err := json.Unmarshal(tailOut.Bytes(), &parsedTail); err != nil {
		t.Fatalf("unmarshal UnitTail: %v (%s)", err, tailOut.String())
	}
	wantFailed := []harness.HeadlessMCPServer{{Name: "gh", Status: "failed"}}
	if !slices.Equal(parsedTail.MCPFailed, wantFailed) {
		t.Fatalf("tail --json MCPFailed = %+v, want %+v", parsedTail.MCPFailed, wantFailed)
	}
}

func TestHeadlessMCPHealthAbortsWarmStaggerEarly(t *testing.T) {
	// Cold leader with failed MCP in init aborts warm-up wait immediately instead of holding sibling for full Stagger.
	streamFile := filepath.Join(t.TempDir(), "leader.stdout")
	if err := os.WriteFile(streamFile, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"gh","status":"failed"}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	slept := time.Duration(0)
	drv := &RunDriver{
		Stagger: 5 * time.Second,
		Sleep:   func(d time.Duration) { slept += d },
	}
	responded, exited, ok := drv.pollWarmEntry(&mcpSimProcess{}, warmEntry{
		harness:  "claude",
		stream:   streamFile,
		mcpCheck: true,
	})
	if responded || !exited || !ok || slept != 0 {
		t.Fatalf("pollWarmEntry = (responded=%v, exited=%v, ok=%v), slept=%s; want (false, true, true) with 0 sleep", responded, exited, ok, slept)
	}
}

func TestHeadlessMinMCPToolsSupervisorAndEngineEnforcement(t *testing.T) {
	// 1. Engine + RunDriver end-to-end: attempt 1 connects "herdr" with only 1 tool (< want 2),
	// gets stopped at byte-0 with DegradedMCPFailed + LostCauseMCPFailed without spending Retry(Const(1)),
	// and attempt 2 connects "herdr" with 2 tools and succeeds.
	d := newMCPTestDef("mcp-min-tools", RequireMCPTools("herdr", 2))
	proc := &mcpSimProcess{}
	proc.onSpawn = func(idx int, _ []string, c *mcpSimChild) {
		switch idx {
		case 1:
			stream := `{"type":"system","subtype":"init","session_id":"s1","mcp_servers":[{"name":"herdr","status":"connected"}],"tools":["Read","mcp__herdr__list"]}` + "\n"
			_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
		case 2:
			stream := `{"type":"system","subtype":"init","session_id":"s2","mcp_servers":[{"name":"herdr","status":"connected"}],"tools":["Read","mcp__herdr__list","mcp__herdr__send"]}` + "\n"
			_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
		}
	}
	root := t.TempDir()
	j := MemJournal()
	e := NewEngine(j, NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-min-tools",
		Clock:           func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
		StateRoot:       root,
		RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:         "codex",
		Headless:        &HeadlessConfig{All: "claude"},
		HeadlessProcess: proc,
	}).(*Engine)
	runID, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	driver := &RunDriver{
		Run:         runID,
		Coordinator: Coordinator{Harness: "codex", Session: "drv"},
		Environ:     []string{"PATH=" + t.TempDir()},
		SingleShot:  true,
		Out:         &bytes.Buffer{},
	}
	if st, err := driver.Step(e); err != nil || st != DriveGoing || proc.startCounts != 1 {
		t.Fatalf("Step 1 = (%v, %v), starts=%d", st, err, proc.startCounts)
	}
	if st, err := driver.Step(e); err != nil || st != DriveGoing || proc.startCounts != 2 || proc.stopCalls == 0 {
		t.Fatalf("Step 2 = (%v, %v), starts=%d stops=%d", st, err, proc.startCounts, proc.stopCalls)
	}
	rs, err := e.Status(runID)
	if err != nil {
		t.Fatal(err)
	}
	foundMinViolation := false
	for _, dg := range rs.Degraded {
		if dg.Kind == DegradedMCPFailed && strings.Contains(dg.Cause, "herdr (got 1 tools, want >= 2") {
			foundMinViolation = true
		}
	}
	if !foundMinViolation {
		t.Fatalf("expected DegradedMCPFailed mentioning herdr tool count violation, got %+v", rs.Degraded)
	}
	liveUnit := ""
	for _, u := range rs.Units {
		if u.State == UnitRunning.String() || u.State == UnitStarted.String() {
			liveUnit = u.Name
		}
	}
	if _, err := e.Done(runID, liveUnit, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("Done: %v", err)
	}
	if st, err := driver.Step(e); err != nil || st != DriveSucceeded {
		t.Fatalf("Step 3 = (%v, %v), want DriveSucceeded", st, err)
	}

	// 2. Real RunHeadlessSupervisor subprocess enforcement via --init-policy:
	// kills sleeping child process at byte-0 when MinMCPTools is violated and records MCPToolViolations in status.
	supDir := t.TempDir()
	fakeChild := filepath.Join(supDir, "fake-claude")
	childScript := "#!/bin/sh\n" +
		"echo '{\"type\":\"system\",\"subtype\":\"init\",\"mcp_servers\":[{\"name\":\"herdr\",\"status\":\"connected\"}],\"tools\":[\"Read\"]}'\n" +
		"sleep 30\n"
	if err := os.WriteFile(fakeChild, []byte(childScript), 0o755); err != nil {
		t.Fatal(err)
	}
	stdinPath := filepath.Join(supDir, "in.brief")
	stdoutPath := filepath.Join(supDir, "out.stdout")
	stderrPath := filepath.Join(supDir, "err.stderr")
	statusPath := filepath.Join(supDir, "child.status")
	if err := os.WriteFile(stdinPath, []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pol := supervisorInitPolicy{
		Harness:     "claude",
		CheckFailed: true,
		MinMCPTools: map[string]int{"herdr": 2},
	}
	if err := writeInitPolicy(statusPath, pol); err != nil {
		t.Fatal(err)
	}
	var supErr bytes.Buffer
	startAt := time.Now()
	exitCode := RunHeadlessSupervisor([]string{
		"--status", statusPath,
		"--dir", supDir,
		"--stdin", stdinPath,
		"--stdout", stdoutPath,
		"--stderr", stderrPath,
		"--beat", "200ms",
		"--init-policy", headlessInitPolicyPath(statusPath),
		"--", fakeChild,
	}, &supErr)
	if exitCode != 0 {
		t.Fatalf("RunHeadlessSupervisor exited %d: %s", exitCode, supErr.String())
	}
	if elapsed := time.Since(startAt); elapsed >= 10*time.Second {
		t.Fatalf("supervisor did not terminate 30s sleeping child early (elapsed %s)", elapsed)
	}
	st, err := readHeadlessStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exited || !st.Quiet || len(st.MCPToolViolations) != 1 || st.MCPToolViolations[0].Server != "herdr" || st.MCPToolViolations[0].GotCount != 0 || st.MCPToolViolations[0].WantMin != 2 {
		t.Fatalf("supervisor status = %+v, want Exited Quiet with herdr 0 < 2 violation", st)
	}
}

func TestHeadlessForkMCPAndToolParity(t *testing.T) {
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "worker.tmpl.md"), []byte("{{#if FORKED}}FORKED=true{{else}}FORKED=false{{/if}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "claude")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	buildForkDef := func(name string, scoutTier, workerTier Tier, extraOpts ...DispatchOption) *Def {
		type scoutStep struct{}
		d := New(name)
		d.Assets(assets)
		scout := NewAgent[scoutStep, ssAnswer](d)
		worker := NewAgent[ssAsk, ssAnswer](d)
		done := NewTerminal[ssDone](d, Success)
		gaveUp := NewTerminal[ssGaveUp](d, Stopped)
		d.OnFailure(Blocked, gaveUp)
		d.OnFailure(Unavailable, gaveUp)

		scout.Spec(PromptText("Scout."), Retry[scoutStep](Const(1), scout.To(gaveUp, "x")))
		scoutOpts := append([]DispatchOption{OnFamily(FamilyNamed("claude")), ModelTier(scoutTier)}, extraOpts...)
		scout.Dispatch(scoutOpts...)
		scout.Then(scout.To(worker, "next"))

		worker.Spec(PromptTemplate("{assets}/worker.tmpl.md", Forked()), Retry[ssAsk](Const(1), worker.To(gaveUp, "x")))
		workerOpts := append([]DispatchOption{OnFamily(FamilyNamed("claude")), ModelTier(workerTier), ForkFrom(scout)}, extraOpts...)
		worker.Dispatch(workerOpts...)
		worker.Then(worker.To(done, "ok"))
		return d
	}

	t.Run("missing parent MCP server on forked child loses with DegradedForkMCPMismatch and retries fresh", func(t *testing.T) {
		d := buildForkDef("fork-missing-mcp", TierStandard, TierStandard)
		var workerArgvs [][]string
		var workerBriefs []string
		proc := &mcpSimProcess{}
		proc.onSpawn = func(idx int, argv []string, c *mcpSimChild) {
			switch idx {
			case 1:
				// Scout connects "herdr" with 2 tools and exits cleanly.
				stream := `{"type":"system","subtype":"init","session_id":"scout-1","mcp_servers":[{"name":"herdr","status":"connected"}],"tools":["Read","mcp__herdr__list","mcp__herdr__send"]}` + "\n" +
					`{"type":"result","subtype":"success","is_error":false}` + "\n"
				_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
				c.running = false
			case 2:
				// Worker attempt 1 (forked): silently omits "herdr" (0 failed servers, missing from ConnectedMCP!).
				workerArgvs = append(workerArgvs, argv)
				briefBytes, _ := os.ReadFile(strings.TrimSuffix(c.stdout, ".stdout") + ".brief")
				workerBriefs = append(workerBriefs, string(briefBytes))
				stream := `{"type":"system","subtype":"init","session_id":"w-fork","mcp_servers":[],"tools":["Read"]}` + "\n"
				_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
			case 3:
				// Worker attempt 2 (retried fresh, non-forked): even without "herdr", it is no longer a fork so it runs cleanly!
				workerArgvs = append(workerArgvs, argv)
				briefBytes, _ := os.ReadFile(strings.TrimSuffix(c.stdout, ".stdout") + ".brief")
				workerBriefs = append(workerBriefs, string(briefBytes))
				stream := `{"type":"system","subtype":"init","session_id":"w-fresh","mcp_servers":[],"tools":["Read"]}` + "\n"
				_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
			}
		}
		root := t.TempDir()
		j := MemJournal()
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-fork-parity",
			Clock:           func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:         "codex",
			Headless:        &HeadlessConfig{All: "claude", Bins: map[string]string{"claude": binPath}},
			HeadlessProcess: proc,
		}).(*Engine)
		SkipForkSessionVerify(e)
		runID, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "codex", Session: "drv"}
		env := []string{"PATH=" + binDir}

		// Finish scout.
		sIns, _ := e.HandOutAs(runID, 1, co)
		if _, err := e.SpawnWith(runID, sIns[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(runID, sIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Spawn worker attempt 1 (forked).
		wIns1, err := e.HandOutAs(runID, 1, co)
		if err != nil || len(wIns1) != 1 {
			t.Fatalf("worker HandOutAs 1: %v %+v", err, wIns1)
		}
		res1, err := e.SpawnWith(runID, wIns1[0].Claim, co, env, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if res1.ForkOf == "" || !slices.Contains(workerArgvs[0], "--fork-session") || !strings.Contains(workerBriefs[0], "FORKED=true") {
			t.Fatalf("worker attempt 1 should be forked: ForkOf=%q argv=%v brief=%q", res1.ForkOf, workerArgvs[0], workerBriefs[0])
		}

		// Next HandOutAs detects fork MCP mismatch, stops attempt 1, journals DegradedForkMCPMismatch +
		// LostCauseForkMCPMismatch, and offers attempt 2!
		wIns2, err := e.HandOutAs(runID, 1, co)
		if err != nil || len(wIns2) != 1 || wIns2[0].Attempt != 2 {
			t.Fatalf("worker HandOutAs 2: %v %+v; want attempt 2", err, wIns2)
		}
		res2, err := e.SpawnWith(runID, wIns2[0].Claim, co, env, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if res2.ForkOf != "" || slices.Contains(workerArgvs[1], "--fork-session") || !strings.Contains(workerBriefs[1], "FORKED=false") {
			t.Fatalf("worker attempt 2 must fall back to fresh non-forked launch: ForkOf=%q argv=%v brief=%q", res2.ForkOf, workerArgvs[1], workerBriefs[1])
		}
		if _, err := e.Done(runID, wIns2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatalf("Done on fresh retry: %v", err)
		}
		rs, err := e.Status(runID)
		if err != nil || rs.Outcome != Success {
			t.Fatalf("Status = %+v, err=%v", rs, err)
		}
		sawMismatch := false
		for _, dg := range rs.Degraded {
			if dg.Kind == DegradedForkMCPMismatch && strings.Contains(dg.Cause, "missing connected MCP server(s): herdr") {
				sawMismatch = true
			}
		}
		if !sawMismatch {
			t.Fatalf("expected DegradedForkMCPMismatch naming missing herdr, got %+v", rs.Degraded)
		}
		unlock, _ := j.Lock(runID)
		recs, _ := j.Records(runID)
		unlock()
		sawLostCause := false
		for _, rec := range recs {
			if rec.Kind == JournalAttemptLost {
				var al AttemptLostData
				_ = json.Unmarshal(rec.Data, &al)
				if al.Cause == LostCauseForkMCPMismatch {
					sawLostCause = true
				}
			}
		}
		if !sawLostCause {
			t.Fatal("missing JournalAttemptLost with LostCauseForkMCPMismatch")
		}
	})

	t.Run("same-model fork under NoMCP still enforces built-in tool digest parity", func(t *testing.T) {
		d := buildForkDef("fork-nomcp-tools", TierStandard, TierStandard, NoMCP())
		proc := &mcpSimProcess{}
		proc.onSpawn = func(idx int, _ []string, c *mcpSimChild) {
			switch idx {
			case 1:
				stream := `{"type":"system","subtype":"init","session_id":"scout-nm","mcp_servers":[],"tools":["Read","Grep","Glob"]}` + "\n" +
					`{"type":"result","subtype":"success","is_error":false}` + "\n"
				_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
				c.running = false
			case 2:
				// Forked child drops Grep and Glob under NoMCP()!
				stream := `{"type":"system","subtype":"init","session_id":"w-nm","mcp_servers":[],"tools":["Read"]}` + "\n"
				_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
			}
		}
		root := t.TempDir()
		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-nomcp-parity",
			Clock:           func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:         "codex",
			Headless:        &HeadlessConfig{All: "claude", Bins: map[string]string{"claude": binPath}},
			HeadlessProcess: proc,
		}).(*Engine)
		SkipForkSessionVerify(e)
		runID, _ := e.Run(d, nil, nil)
		co := Coordinator{Harness: "codex", Session: "drv"}
		env := []string{"PATH=" + binDir}

		sIns, _ := e.HandOutAs(runID, 1, co)
		_, _ = e.SpawnWith(runID, sIns[0].Claim, co, env, SpawnOptions{SingleShot: true})
		_, _ = e.Done(runID, sIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)})

		wIns1, _ := e.HandOutAs(runID, 1, co)
		res1, err := e.SpawnWith(runID, wIns1[0].Claim, co, env, SpawnOptions{SingleShot: true})
		if err != nil || !res1.MCPCheck {
			t.Fatalf("SpawnWith under NoMCP on fork must keep MCPCheck=true for tool parity: res=%+v err=%v", res1, err)
		}
		wIns2, err := e.HandOutAs(runID, 1, co)
		if err != nil || len(wIns2) != 1 || wIns2[0].Attempt != 2 {
			t.Fatalf("expected re-offer on built-in tool drift under NoMCP, got err=%v ins=%+v", err, wIns2)
		}
	})

	t.Run("cross-model bridge SeedShared rejects missing parent MCP server and accepts model-specific built-in tool diff", func(t *testing.T) {
		runBridgeCase := func(t *testing.T, bridgeInit string) ([]string, *HeadlessSeedData) {
			t.Helper()
			d := buildForkDef("bridge-parity", TierTop, TierLight)
			launches := 0
			proc := &seedOKProcess{onStartStatus: func(_ []string, stdout, status string) {
				launches++
				if launches == 1 {
					stream := `{"type":"system","subtype":"init","session_id":"scout-top","mcp_servers":[{"name":"herdr","status":"connected"}],"tools":["Read","ToolSearch","mcp__herdr__list"]}` + "\n" +
						`{"type":"result","subtype":"success","is_error":false}` + "\n"
					_ = os.WriteFile(stdout, []byte(stream), 0o600)
					_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
					return
				}
				guard := `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
				ready := `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n"
				okEv := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1}` + "\n"
				_ = os.WriteFile(stdout, []byte(guard+bridgeInit+"\n"+ready+okEv), 0o600)
				_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
			}}
			root := t.TempDir()
			j := MemJournal()
			e := NewEngine(j, NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           "r-bridge",
				Clock:           func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
				StateRoot:       root,
				RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
				Harness:         "codex",
				Headless:        &HeadlessConfig{Bins: map[string]string{"claude": binPath}},
				HeadlessProcess: proc,
			}).(*Engine)
			SkipForkSessionVerify(e)
			id, _ := e.Run(d, nil, nil)
			co := Coordinator{Harness: "codex", Session: "c1"}
			env := []string{"PATH=" + binDir}
			sIns, _ := e.HandOutAs(id, 1, co)
			_, _ = e.SpawnWith(id, sIns[0].Claim, co, env, SpawnOptions{SingleShot: true})
			_, _ = e.Done(id, sIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)})
			wIns, _ := e.HandOutAs(id, 1, co)
			seeds, err := e.SeedShared(id, []string{wIns[0].Claim}, 1, co, env)
			if err != nil {
				t.Fatal(err)
			}
			unlock, _ := j.Lock(id)
			recs, _ := j.Records(id)
			unlock()
			var finalSeed *HeadlessSeedData
			for _, r := range recs {
				if r.Kind == JournalHeadlessSeeded {
					var sd HeadlessSeedData
					_ = json.Unmarshal(r.Data, &sd)
					if !sd.Reserved {
						finalSeed = &sd
					}
				}
			}
			return seeds, finalSeed
		}

		// Bridge drops "herdr" -> rejected!
		badSeeds, badData := runBridgeCase(t, `{"type":"system","subtype":"init","session_id":"b-bad","permissionMode":"dontAsk","mcp_servers":[],"tools":["Read"]}`)
		if len(badSeeds) != 0 || badData == nil || badData.OK || !strings.Contains(badData.Detail, "missing connected MCP server(s): herdr") {
			t.Fatalf("bridge missing herdr: seeds=%v data=%+v", badSeeds, badData)
		}

		// Bridge keeps "herdr" with 1 tool, omits model-specific built-in "ToolSearch" -> accepted!
		okSeeds, okData := runBridgeCase(t, `{"type":"system","subtype":"init","session_id":"b-ok","permissionMode":"dontAsk","mcp_servers":[{"name":"herdr","status":"connected"}],"tools":["Read","mcp__herdr__list"]}`)
		if len(okSeeds) != 1 || okData == nil || !okData.OK || okData.Init == nil || !okData.Init.Observed {
			t.Fatalf("bridge with matching MCP servers: seeds=%v data=%+v", okSeeds, okData)
		}
	})
}

func TestHeadlessResumeMCPAndParityRoutesToRecoveryOffer(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "claude")
	// Fake claude passes `--resume --help` probe if invoked.
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	d := newMCPTestDef("resume-parity")
	proc := &mcpSimProcess{}
	proc.onSpawn = func(idx int, _ []string, c *mcpSimChild) {
		switch idx {
		case 1:
			// Initial launch connects "herdr" with 2 tools, starts working, and exits without `done`.
			stream := `{"type":"system","subtype":"init","session_id":"s-orig","mcp_servers":[{"name":"herdr","status":"connected"}],"tools":["Read","mcp__herdr__list","mcp__herdr__send"]}` + "\n" +
				`{"type":"assistant","message":{"content":[{"type":"text","text":"halfway done"}]}}` + "\n" +
				`{"type":"result","subtype":"success","is_error":false}` + "\n"
			_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
			c.running = false
		case 2:
			// Resumed launch (`ResumeOf != ""`): "herdr" silently disappears from ConnectedMCP while running!
			stream := `{"type":"system","subtype":"init","session_id":"s-orig","mcp_servers":[],"tools":["Read"]}` + "\n"
			_ = os.WriteFile(c.stdout, []byte(stream), 0o600)
		}
	}

	root := t.TempDir()
	j := MemJournal()
	e := NewEngine(j, NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-resume-parity",
		Clock:           func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
		StateRoot:       root,
		RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:         "codex",
		Headless:        &HeadlessConfig{Bins: map[string]string{"claude": binPath}},
		HeadlessProcess: proc,
	}).(*Engine)
	runID, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "c1"}
	env := []string{"PATH=" + binDir}

	// 1. Spawn initial attempt.
	ins1, _ := e.HandOutAs(runID, 1, co)
	if _, err := e.SpawnWith(runID, ins1[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}

	// 2. Child exited without done -> engine offers Recovery with ResumeSession.
	recIns1, err := e.HandOutAs(runID, 1, co)
	if err != nil || len(recIns1) != 1 || recIns1[0].Kind != InstructionRecovery || recIns1[0].Recovery == nil || recIns1[0].Recovery.ResumeSession == "" {
		t.Fatalf("want resumable recovery offer, got err=%v ins=%+v", err, recIns1)
	}

	// 3. Operator answers RecoveryResume and spawns resumed child.
	if err := e.Recover(runID, ins1[0].Name, RecoveryResume); err != nil {
		t.Fatalf("Recover(RecoveryResume): %v", err)
	}
	resumeOffer, err := e.HandOutAs(runID, 1, co)
	if err != nil || len(resumeOffer) != 1 || resumeOffer[0].Claim == "" {
		t.Fatalf("want resume hand-out: %v %+v", err, resumeOffer)
	}
	resumeRes, err := e.SpawnWith(runID, resumeOffer[0].Claim, co, env, SpawnOptions{SingleShot: true})
	if err != nil || resumeRes.ResumeOf == "" {
		t.Fatalf("SpawnWith resume: res=%+v err=%v", resumeRes, err)
	}

	// 4. Next HandOutAs detects MCP parity mismatch against prior launch's InitSnapshot,
	// stops the resumed launch, and routes to offerEnded (InstructionRecovery) instead of AttemptLost!
	recIns2, err := e.HandOutAs(runID, 1, co)
	if err != nil || len(recIns2) != 1 || recIns2[0].Kind != InstructionRecovery || recIns2[0].Recovery == nil {
		t.Fatalf("resumed init parity fault must route to InstructionRecovery (preserving prior turns), got err=%v ins=%+v", err, recIns2)
	}
	if !strings.Contains(recIns2[0].Recovery.Cause, "diverged from prior session MCP/tool inventory") || !strings.Contains(recIns2[0].Recovery.Cause, "herdr") {
		t.Fatalf("unexpected recovery cause: %q", recIns2[0].Recovery.Cause)
	}
	unlock, _ := j.Lock(runID)
	recs, _ := j.Records(runID)
	unlock()
	for _, rec := range recs {
		if rec.Kind == JournalAttemptLost {
			t.Fatalf("resumed launch init fault must not emit JournalAttemptLost (would discard prior turns): %+v", rec)
		}
	}
}
