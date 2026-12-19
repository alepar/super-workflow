package wf_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	ucSubState   struct{}
	ucJudgeState struct{}
	ucSubDone    struct{}
	ucSubFailed  struct{}
	ucRootDone   struct{}
	ucRootStop   struct{}
)

func labeledRoastDef(name string) *wf.Def {
	child := wf.New(name + "-child")
	childHandle := wf.Typed[struct{}, clAnswer](child)
	judge := wf.NewAgent[ucJudgeState, clAnswer](child).Labels("judge")
	subDone := wf.NewTerminal[ucSubDone](child, wf.Success)
	subFail := wf.NewTerminal[ucSubFailed](child, wf.Stopped)
	child.OnFailure(wf.Blocked, subFail)
	judge.Spec(wf.PromptText("Judge the design."), wf.Retry[ucJudgeState](wf.Const(1), judge.To(subFail, "exhausted")))
	toDone := judge.To(subDone, "judged")
	judge.Route(func(clAnswer, wf.Ctx) wf.Edge[ucJudgeState] { return toDone }, toDone)
	wf.Yield(subDone, func(c wf.Ctx) clAnswer { return wf.OutputOf(c, judge) })
	wf.Yield(subFail, func(wf.Ctx) clAnswer { return clAnswer{} })

	root := wf.New(name)
	sub := wf.NewSub[ucSubState](root, childHandle, func(wf.Ctx) struct{} { return struct{}{} }).Labels("roast", "roast-design")
	done := wf.NewTerminal[ucRootDone](root, wf.Success)
	stop := wf.NewTerminal[ucRootStop](root, wf.Stopped)
	root.OnFailure(wf.Blocked, stop)
	sub.Exits(
		wf.OnExit[ucSubDone](sub.To(done, "ok")),
		wf.OnExit[ucSubFailed](sub.To(stop, "stopped")),
	)
	return root
}

func labeledHeadlessDef(name, target string) *wf.Def {
	d := wf.New(name).Labels("pipeline")
	a := wf.NewAgent[clAsk, clAnswer](d).Labels("worker")
	done := wf.NewTerminal[clDone](d, wf.Success)
	gaveUp := wf.NewTerminal[clGaveUp](d, wf.Stopped)
	d.OnFailure(wf.Blocked, gaveUp)
	d.OnFailure(wf.Unavailable, gaveUp)
	a.Spec(wf.PromptText("Run headless work."), wf.Retry[clAsk](wf.Const(1), a.To(gaveUp, "gave up")))
	toDone := a.To(done, "ok")
	a.Route(func(clAnswer, wf.Ctx) wf.Edge[clAsk] { return toDone }, toDone)
	a.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(target)))
	return d
}

func writePiTranscript(t *testing.T, path string, inTok, outTok, crTok, cwTok, reasonTok int, cost *float64) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	usage := map[string]any{
		"input":      inTok,
		"output":     outTok,
		"cacheRead":  crTok,
		"cacheWrite": cwTok,
		"reasoning":  reasonTok,
	}
	if cost != nil {
		usage["cost"] = map[string]any{"total": *cost}
	}
	entry := map[string]any{
		"type": "message",
		"message": map[string]any{
			"role":          "assistant",
			"responseModel": "claude-opus-4-6",
			"usage":         usage,
		},
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeClaudeSessionTranscript(t *testing.T, root, session string, msgs ...[4]int) string {
	t.Helper()
	path := filepath.Join(root, "projects", "-workspace", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for i, m := range msgs {
		line, err := json.Marshal(map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"id":    "m-" + string(rune('a'+i)),
				"model": "claude-sonnet-4-6",
				"usage": map[string]any{
					"input_tokens":                m[0],
					"cache_creation_input_tokens": m[1],
					"cache_read_input_tokens":     m[2],
					"output_tokens":               m[3],
				},
				"content": []map[string]any{{"type": "text", "text": "step"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRenderUsageTableAndNotes(t *testing.T) {
	rep := wf.UsageReport{
		Run:   "r-spec",
		Phase: wf.RunEnded,
		// Pass unsorted ByLabel to verify canonical lexicographical sorting.
		ByLabel: []wf.LabelUsage{
			{Label: "roast-design", UnitCount: 2, ReportedCostUnits: 2, InputTokens: 38500, OutputTokens: 9400, CacheReadTokens: 210000, CacheWriteTokens: 16000, ReasoningTokens: 3200, TotalTokens: 63900, CostUSD: 0.48, CostReported: true},
			{Label: "coordinator", UnitCount: 1, UnreportedCostUnits: 1, InputTokens: 14200, OutputTokens: 2100, CacheReadTokens: 92000, CacheWriteTokens: 8400, ReasoningTokens: 0, TotalTokens: 24700, CostUSD: 0, CostReported: false},
			{Label: "roast", UnitCount: 2, ReportedCostUnits: 2, InputTokens: 38500, OutputTokens: 9400, CacheReadTokens: 210000, CacheWriteTokens: 16000, ReasoningTokens: 3200, TotalTokens: 63900, CostUSD: 0.48, CostReported: true},
			{Label: "judge", UnitCount: 2, ReportedCostUnits: 2, InputTokens: 38500, OutputTokens: 9400, CacheReadTokens: 210000, CacheWriteTokens: 16000, ReasoningTokens: 3200, TotalTokens: 63900, CostUSD: 0.48, CostReported: true},
		},
		Total: wf.LabelUsage{
			Label:               "TOTAL",
			IsTotal:             true,
			UnitCount:           3,
			ReportedCostUnits:   2,
			UnreportedCostUnits: 1,
			InputTokens:         52700,
			OutputTokens:        11500,
			CacheReadTokens:     302000,
			CacheWriteTokens:    24400,
			ReasoningTokens:     3200,
			TotalTokens:         88600,
			CostUSD:             0.48,
			CostReported:        false,
		},
	}

	got := wf.RenderUsage(rep)
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 8 {
		t.Fatalf("line count = %d, want 8:\n%s", len(lines), got)
	}
	if !strings.Contains(lines[0], "LABEL") || !strings.Contains(lines[0], "REASONING") || !strings.HasSuffix(lines[0], "COST") {
		t.Fatalf("unexpected header: %q", lines[0])
	}
	wantLabelOrder := []string{"coordinator", "judge", "roast", "roast-design"}
	for i, wantPrefix := range wantLabelOrder {
		if !strings.HasPrefix(lines[i+1], wantPrefix+" ") {
			t.Errorf("row %d = %q, want prefix %q", i+1, lines[i+1], wantPrefix)
		}
	}
	if !strings.HasSuffix(lines[1], "  --") {
		t.Errorf("unpriced coordinator row should end with --: %q", lines[1])
	}
	if !strings.Contains(lines[2], "210,000") || !strings.Contains(lines[2], "3,200") || !strings.HasSuffix(lines[2], "$0.48") {
		t.Errorf("judge row formatting mismatch: %q", lines[2])
	}
	if lines[5] != strings.Repeat("-", len(lines[0])) {
		t.Errorf("separator width = %d (%q), want %d dashes", len(lines[5]), lines[5], len(lines[0]))
	}
	if !strings.HasPrefix(lines[6], "TOTAL ") || !strings.Contains(lines[6], "302,000") || !strings.HasSuffix(lines[6], "$0.48") {
		t.Errorf("TOTAL row mismatch: %q", lines[6])
	}
	if lines[7] != "Note: 1 transcript had no reported cost" {
		t.Errorf("footer note = %q, want singular unreported-cost note", lines[7])
	}

	// No reasoning tokens, sub-cent $%.4f cost, plural unreported transcripts, and compaction note.
	subCent := wf.UsageReport{
		Run:   "r-subcent",
		Phase: wf.RunEnded,
		ByLabel: []wf.LabelUsage{
			{Label: "fast", UnitCount: 3, ReportedCostUnits: 1, UnreportedCostUnits: 2, InputTokens: 1234567, OutputTokens: 890, CostUSD: 0.0042},
		},
		Total: wf.LabelUsage{
			Label:               "TOTAL",
			IsTotal:             true,
			UnitCount:           3,
			ReportedCostUnits:   1,
			UnreportedCostUnits: 2,
			InputTokens:         1234567,
			OutputTokens:        890,
			CostUSD:             0.0042,
		},
		CoordinatorPartial: true,
	}
	gotSub := wf.RenderUsage(subCent)
	if strings.Contains(gotSub, "REASONING") {
		t.Errorf("REASONING column should be omitted when zero:\n%s", gotSub)
	}
	for _, want := range []string{
		"1,234,567",
		"$0.0042",
		"Note: 2 transcripts had no reported cost\n",
		"Note: coordinator usage is partial (baseline unavailable, or transcript rotated/compacted)\n",
	} {
		if !strings.Contains(gotSub, want) {
			t.Errorf("sub-cent render missing %q:\n%s", want, gotSub)
		}
	}

	// Empty 0-unit report shows $0.00 and no footer notes.
	empty := wf.RenderUsage(wf.UsageReport{
		Run:   "r-empty",
		Phase: wf.RunEnded,
		Total: wf.LabelUsage{Label: "TOTAL", IsTotal: true},
	})
	if !strings.Contains(empty, "$0.00") || strings.Contains(empty, "Note:") {
		t.Errorf("empty report render mismatch:\n%s", empty)
	}
}

type pollExitTrigger struct {
	remaining int
	ch        chan struct{}
}

type delayedExitHeadlessProc struct {
	mu       sync.Mutex
	nextPid  int
	live     map[int]bool
	outs     map[int]string
	statuses map[int]string
	triggers map[int]*pollExitTrigger
}

func newDelayedExitHeadlessProc() *delayedExitHeadlessProc {
	return &delayedExitHeadlessProc{
		nextPid:  9000,
		live:     map[int]bool{},
		outs:     map[int]string{},
		statuses: map[int]string{},
		triggers: map[int]*pollExitTrigger{},
	}
}

func (p *delayedExitHeadlessProc) Start(_, _ []string, _, _, outFile, _, statusFile string) (int, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	pid := p.nextPid
	p.live[pid] = true
	p.outs[pid] = outFile
	p.statuses[pid] = statusFile
	return pid, uint64(pid), nil
}

func (p *delayedExitHeadlessProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.triggers[h.Pid]; tr != nil {
		tr.remaining--
		if tr.remaining <= 0 {
			delete(p.triggers, h.Pid)
			close(tr.ch)
		}
		return wf.HeadlessRunning
	}
	if p.live[h.Pid] {
		return wf.HeadlessRunning
	}
	return wf.HeadlessExited
}

func (p *delayedExitHeadlessProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	delete(p.triggers, h.Pid)
	p.live[h.Pid] = false
	p.mu.Unlock()
	return nil
}

func (p *delayedExitHeadlessProc) Sandboxed() string { return "" }

// finishAfterPolls flushes stream and marks pid exited only after triggerPolls
// State(pid) observations have returned HeadlessRunning, deterministically
// exercising DrainEndedHeadless's polling loop without blind wall-clock sleeps.
func (p *delayedExitHeadlessProc) finishAfterPolls(t *testing.T, pid, triggerPolls int, stream string) {
	t.Helper()
	ch := make(chan struct{})
	cleanup := make(chan struct{})
	t.Cleanup(func() { close(cleanup) })
	p.mu.Lock()
	out := p.outs[pid]
	p.triggers[pid] = &pollExitTrigger{remaining: triggerPolls, ch: ch}
	p.mu.Unlock()
	go func() {
		select {
		case <-ch:
		case <-cleanup:
			return
		}
		_ = os.WriteFile(out, []byte(stream), 0o600)
		p.mu.Lock()
		p.live[pid] = false
		p.mu.Unlock()
	}()
}

func TestNextWaitAndRenderNextTerminalUsageSummary(t *testing.T) {
	t.Run("labeled native run with coordinator diff", func(t *testing.T) {
		stateDir := t.TempDir()
		claudeRoot := t.TempDir()
		coordSess := "coord-roast-1"
		// Pre-run baseline: 1,000 in, 200 out.
		writeClaudeSessionTranscript(t, claudeRoot, coordSess, [4]int{1000, 100, 500, 200})

		d := labeledRoastDef("roast-flow")
		e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:      []*wf.Def{d},
			RunID:     "r-roast",
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		co := wf.Coordinator{Harness: "claude", Session: coordSess, Root: claudeRoot}
		nr, err := e.NextWait(run, 1, co, time.Second)
		if err != nil || len(nr.Instructions) != 1 {
			t.Fatalf("NextWait offer = %+v, %v", nr, err)
		}
		unit := nr.Instructions[0]
		cost := 0.36
		piTranscript := writePiTranscript(t, filepath.Join(t.TempDir(), "judge.jsonl"), 12000, 3400, 48000, 4000, 1100, &cost)
		if _, err := e.StartedNote(run, unit.Name, wf.Claim{
			Harness:    "pi",
			Session:    coordSess,
			Agent:      "agent-judge",
			Transcript: piTranscript,
		}); err != nil {
			t.Fatal(err)
		}

		// Coordinator grows during the run (+2,500 in, +300 cw, +8,000 cr, +600 out).
		writeClaudeSessionTranscript(t, claudeRoot, coordSess,
			[4]int{1000, 100, 500, 200},
			[4]int{2500, 300, 8000, 600},
		)
		if _, err := e.Done(run, unit.Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		endRes, err := e.NextWait(run, 1, co, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		rendered := wf.RenderNext(endRes, "claude", func(v string, a ...string) string { return v })
		for _, want := range []string{
			"ended: ucRootDone, outcome success, cause ok\n",
			"  Usage by label:\n",
			"    LABEL",
			"REASONING",
			"    coordinator",
			"    judge",
			"    roast ",
			"    roast-design",
			"    TOTAL",
			"$0.36",
			"    Note: 1 transcript had no reported cost\n",
		} {
			if !strings.Contains(rendered, want) {
				t.Errorf("RenderNext missing %q:\n%s", want, rendered)
			}
		}
		// Every line after the opening "ended:" header must stay indented by >= 2 spaces.
		lines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
		for i, line := range lines[1:] {
			if !strings.HasPrefix(line, "  ") {
				t.Errorf("line %d under ended: is not 2+ space indented: %q", i+2, line)
			}
		}
	})

	t.Run("agentless command run omits usage block", func(t *testing.T) {
		stateDir := t.TempDir()
		d := clCommandDef()
		reg := wf.NewAdapters()
		if err := reg.Register(clWorld{}); err != nil {
			t.Fatal(err)
		}
		e := wf.NewEngine(wf.FileJournal(stateDir), reg, wf.EngineOptions{
			Defs:      []*wf.Def{d},
			RunID:     "r-cmd",
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "generic",
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		endRes, err := e.NextWait(run, 1, wf.Coordinator{}, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		rendered := wf.RenderNext(endRes, "generic", func(v string, a ...string) string { return v })
		if strings.Contains(rendered, "Usage by label:") {
			t.Errorf("agentless run should not print Usage by label:\n%s", rendered)
		}
	})

	t.Run("terminal NextWait drains exiting headless stream", func(t *testing.T) {
		stateDir := t.TempDir()
		d := labeledHeadlessDef("hl-drain", "claude")
		proc := newDelayedExitHeadlessProc()
		e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-drain",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "coord-hl", Program: true}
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
		// Child calls Done mid-turn while CLI process is still HeadlessRunning;
		// once DrainEndedHeadless observes it running in its poll loop (after
		// handOutCycle + withReadOnly + first drain poll), the CLI flushes
		// stream-json result and exits.
		if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		stream := `{"type":"system","subtype":"init","model":"claude-opus-4-6"}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":4100,"cache_creation_input_tokens":500,"cache_read_input_tokens":19000,"output_tokens":750},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.19}}}` + "\n"
		proc.finishAfterPolls(t, sp.Pid, 3, stream)

		endRes, err := e.NextWait(run, 1, co, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		rendered := wf.RenderNext(endRes, "codex", func(v string, a ...string) string { return v })
		for _, want := range []string{"  Usage by label:\n", "4,100", "19,000", "$0.19", "pipeline", "worker"} {
			if !strings.Contains(rendered, want) {
				t.Errorf("drained terminal RenderNext missing %q:\n%s", want, rendered)
			}
		}
	})
}

func TestRunDriverTerminalUsageAndOuterShellSuppression(t *testing.T) {
	runCase := func(t *testing.T, asJSON bool) {
		stateDir := t.TempDir()
		ws := t.TempDir()
		outerRoot := t.TempDir()
		// Simulate an outer Claude shell session with heavy token activity that
		// must NOT be attributed to the headless wf drive run.
		writeClaudeSessionTranscript(t, outerRoot, "outer-claude-shell",
			[4]int{50000, 5000, 120000, 9000},
		)

		d := labeledHeadlessDef("drive-labeled", "claude")
		proc := newDelayedExitHeadlessProc()
		mkEngine := func() *wf.Engine {
			return wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           "r-drive",
				StateRoot:       stateDir,
				Workspace:       ws,
				Harness:         "generic",
				Headless:        &wf.HeadlessConfig{All: "claude"},
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
			}).(*wf.Engine)
		}

		e := mkEngine()
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		driver := &wf.RunDriver{
			Run: run,
			Coordinator: wf.Coordinator{
				Harness: "claude",
				Session: "outer-claude-shell",
				Root:    outerRoot,
			},
			SingleShot: true,
			Out:        &out,
			JSON:       asJSON,
		}

		st, err := driver.Step(e)
		if err != nil || st != wf.DriveGoing {
			t.Fatalf("first Step = (%v, %v), want DriveGoing", st, err)
		}

		// Grow the outer shell transcript further before run end.
		writeClaudeSessionTranscript(t, outerRoot, "outer-claude-shell",
			[4]int{50000, 5000, 120000, 9000},
			[4]int{30000, 2000, 80000, 4000},
		)

		rs, err := e.Status(run)
		if err != nil || len(rs.Units) != 1 {
			t.Fatalf("Status = %+v, %v", rs, err)
		}
		u := rs.Units[0]
		if _, err := e.Done(run, u.Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		stream := `{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":3200,"cache_creation_input_tokens":400,"cache_read_input_tokens":15000,"output_tokens":620},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.25}}}` + "\n"
		proc.finishAfterPolls(t, u.Pid, 3, stream)

		st, err = driver.Step(e)
		if err != nil || st != wf.DriveSucceeded {
			t.Fatalf("terminal Step = (%v, %v), want DriveSucceeded", st, err)
		}

		if asJSON {
			var ended wf.DriveEndedReport
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ended); err != nil || !ended.Ended || ended.Outcome != wf.Success {
				t.Fatalf("drive --json output = %q (%v)", out.String(), err)
			}
		} else {
			got := out.String()
			for _, want := range []string{"ended: success at clDone\nUsage by label:\n", "pipeline", "worker", "3,200", "15,000", "$0.25"} {
				if !strings.Contains(got, want) {
					t.Errorf("drive output missing %q:\n%s", want, got)
				}
			}
			for _, unwanted := range []string{"coordinator", "transcript had no reported cost"} {
				if strings.Contains(got, unwanted) {
					t.Errorf("drive output misattributed outer shell (%q):\n%s", unwanted, got)
				}
			}
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.UnitCount != 1 || !rep.Total.CostReported || rep.Total.UnreportedCostUnits != 0 || rep.Total.InputTokens != 3200 {
			t.Fatalf("UsageReport.Total = %+v", rep.Total)
		}
		for _, row := range rep.Units {
			if row.UnitName == "coordinator" {
				t.Fatalf("unexpected coordinator row on programmatic drive run: %+v", row)
			}
		}

		// Verify SQLite run.db has materialized the drained stream usage and zero coordinator rows.
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var coordRows, totalInputs int
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE run_id = ? AND unit_name = 'coordinator'`, string(run)).Scan(&coordRows); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT input_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&totalInputs); err != nil {
			t.Fatal(err)
		}
		if coordRows != 0 || totalInputs != 3200 {
			t.Fatalf("SQLite usage tables = (coordRows=%d, totalInputs=%d), want (0, 3200)", coordRows, totalInputs)
		}
	}

	t.Run("text", func(t *testing.T) { runCase(t, false) })
	t.Run("json", func(t *testing.T) { runCase(t, true) })
}

func TestUsageCLIVerbMultiNamedAndChildAccess(t *testing.T) {
	def := labeledRoastDef("cli-roast")
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	claudeRoot := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeRoot)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "coord-cli-1")

	// Start with a larger coordinator transcript, then compact it mid-run to
	// exercise both live and ended coordinator compaction notes through CLI.
	writeClaudeSessionTranscript(t, claudeRoot, "coord-cli-1",
		[4]int{9000, 1000, 20000, 3000},
	)

	multiCfg := wf.MainConfig{
		Adapters: clConfig().Adapters,
		Defs:     []wf.Registration{{Def: def}},
	}
	namedCfg := wf.MainConfig{
		Adapters: clConfig().Adapters,
		Defs:     []wf.Registration{{Def: def}},
		Binary:   "super",
	}

	callCfg := func(cfg wf.MainConfig, args ...string) (int, string, string) {
		var out, er bytes.Buffer
		code := fixtureCLI(cfg, args, &out, &er)
		return code, out.String(), er.String()
	}
	mustCfg := func(cfg wf.MainConfig, args ...string) string {
		t.Helper()
		code, out, er := callCfg(cfg, args...)
		if code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, er)
		}
		return out
	}

	runID := strings.TrimSpace(mustCfg(namedCfg, "run", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r1"))
	if runID != "r1" {
		t.Fatalf("runID = %q, want r1", runID)
	}

	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(mustCfg(multiCfg, "next", "r1", "1", "--json", "--state-dir", stateDir)), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next r1 1 --json = %v, %v", ins, err)
	}

	// Live mid-run usage query (both text and JSON, multi and named).
	var liveRep wf.UsageReport
	if err := json.Unmarshal([]byte(mustCfg(multiCfg, "usage", "r1", "--json", "--state-dir", stateDir)), &liveRep); err != nil {
		t.Fatal(err)
	}
	if liveRep.Run != "r1" || liveRep.Phase != wf.RunRunning {
		t.Fatalf("live usage --json = %+v, want r1 running", liveRep)
	}
	liveText := mustCfg(namedCfg, "wf", "usage", "--state-dir", stateDir)
	if !strings.Contains(liveText, "coordinator") || !strings.Contains(liveText, "TOTAL") {
		t.Fatalf("live ./super wf usage output:\n%s", liveText)
	}

	// Claim and complete the labeled judge unit with a priced Pi transcript + reasoning tokens.
	cost := 0.0075
	piPath := writePiTranscript(t, filepath.Join(t.TempDir(), "pi-judge.jsonl"), 6400, 1250, 32000, 2100, 450, &cost)
	mustCfg(multiCfg, "dev", "started", "r1", ins[0].Name, "--harness", "pi", "--session", "coord-cli-1", "--agent", "a1", "--transcript", piPath, "--state-dir", stateDir)

	// Simulate coordinator transcript compaction (after < before) prior to RunEnded.
	writeClaudeSessionTranscript(t, claudeRoot, "coord-cli-1",
		[4]int{1500, 100, 4000, 300},
	)
	mustCfg(multiCfg, "done", "r1", ins[0].Name, "--claim", ins[0].Claim, "--output", writeAllocated(t, ins[0].Output, `{"OK":true}`), "--state-dir", stateDir)

	// 1. workflow usage <run> (text)
	textPos := mustCfg(multiCfg, "usage", "r1", "--state-dir", stateDir)
	for _, want := range []string{
		"REASONING",
		"coordinator",
		"judge",
		"roast",
		"roast-design",
		"32,000",
		"$0.0075",
		"Note: 1 transcript had no reported cost\n",
		"Note: coordinator usage is partial (baseline unavailable, or transcript rotated/compacted)\n",
	} {
		if !strings.Contains(textPos, want) {
			t.Errorf("workflow usage r1 missing %q:\n%s", want, textPos)
		}
	}
	if strings.Contains(textPos, "had partial usage") || strings.Contains(textPos, "had unknown usage") {
		t.Errorf("coordinator-only compaction printed unexpected unit partial/unknown note:\n%s", textPos)
	}

	// 2. workflow usage --run-id <id> and workflow usage --json --run-id <id>
	textFlag := mustCfg(multiCfg, "usage", "--run-id", "r1", "--state-dir", stateDir)
	if textFlag != textPos {
		t.Fatalf("workflow usage --run-id r1 differed from positional:\n%s\nvs\n%s", textFlag, textPos)
	}
	jsonFlag := mustCfg(multiCfg, "usage", "--json", "--run-id", "r1", "--state-dir", stateDir)
	var rep wf.UsageReport
	if err := json.Unmarshal([]byte(jsonFlag), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Run != "r1" || rep.Phase != wf.RunEnded || !rep.CoordinatorPartial || rep.Total.UnitCount != 2 || rep.Total.UnreportedCostUnits != 1 {
		t.Fatalf("UsageReport = %+v", rep)
	}
	gotLabels := make([]string, len(rep.ByLabel))
	for i, l := range rep.ByLabel {
		gotLabels[i] = l.Label
	}
	if !slices.Equal(gotLabels, []string{"coordinator", "judge", "roast", "roast-design"}) {
		t.Fatalf("ByLabel = %v", gotLabels)
	}

	// 3. Named binary ./super wf usage [--run-id <id>] [--json] across multiple runs.
	if got := mustCfg(namedCfg, "wf", "usage", "--state-dir", stateDir); got != textPos {
		t.Fatalf("./super wf usage differed:\n%s", got)
	}
	// Start a second run r2 in the same stateDir (which overwrites <state-dir>/run-id to r2),
	// then verify ./super wf usage --run-id r1 still queries r1 while default queries r2.
	mustCfg(namedCfg, "run", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r2")
	var r2Rep wf.UsageReport
	if err := json.Unmarshal([]byte(mustCfg(namedCfg, "wf", "usage", "--json", "--state-dir", stateDir)), &r2Rep); err != nil || r2Rep.Run != "r2" {
		t.Fatalf("default ./super wf usage --json = %+v, %v; want r2", r2Rep, err)
	}
	var r1ViaNamed wf.UsageReport
	if err := json.Unmarshal([]byte(mustCfg(namedCfg, "wf", "usage", "--run-id", "r1", "--json", "--state-dir", stateDir)), &r1ViaNamed); err != nil || r1ViaNamed.Run != "r1" || r1ViaNamed.Total.UnitCount != 2 {
		t.Fatalf("./super wf usage --run-id r1 --json = %+v, %v", r1ViaNamed, err)
	}

	// 4. Child caller access (childReadVerbs["usage"] == true).
	childEnv := func(k string) string {
		switch k {
		case "CODEX_SESSION_ID":
			return "parent-sess"
		case "CODEX_THREAD_ID":
			return "child-thread-1"
		}
		return ""
	}
	var cOut, cErr bytes.Buffer
	// Verify childEnv really is treated as a child (coordinator verb `stop` is rejected with exit 4).
	if code := wf.CLIWithEnv(multiCfg, []string{"stop", "r2", "--state-dir", stateDir}, &cOut, &cErr, childEnv); code != 4 {
		t.Fatalf("child stop exited %d, want 4: %s", code, cErr.String())
	}
	cOut.Reset()
	cErr.Reset()
	if code := wf.CLIWithEnv(multiCfg, []string{"usage", "--run-id", "r1", "--state-dir", stateDir}, &cOut, &cErr, childEnv); code != 0 || cOut.String() != textPos {
		t.Fatalf("child usage --run-id r1 = (%d, %q, %q)", code, cOut.String(), cErr.String())
	}
	cOut.Reset()
	cErr.Reset()
	if code := wf.CLIWithEnv(namedCfg, []string{"wf", "usage", "--run-id", "r1", "--json", "--state-dir", stateDir}, &cOut, &cErr, childEnv); code != 0 || !strings.Contains(cOut.String(), `"run": "r1"`) {
		t.Fatalf("child ./super wf usage --run-id r1 --json = (%d, %q, %q)", code, cOut.String(), cErr.String())
	}

	// 5. Help and error exits.
	if code, helpOut, _ := callCfg(multiCfg, "usage", "--help"); code != 0 || !strings.Contains(helpOut, "usage <run id> [flags]") {
		t.Errorf("workflow usage --help = (%d, %q)", code, helpOut)
	}
	if code, helpOut, _ := callCfg(namedCfg, "wf", "usage", "--help"); code != 0 || !strings.Contains(helpOut, "usage: super wf usage [flags]") {
		t.Errorf("super wf usage --help = (%d, %q)", code, helpOut)
	}
	if code, _, unkErr := callCfg(namedCfg, "wf", "no-such-verb"); code != 2 || !strings.Contains(unkErr, "\n  usage    ") {
		t.Errorf("named wf verbs list missing usage: (%d, %q)", code, unkErr)
	}
	for _, bad := range []struct {
		args []string
		want int
	}{
		{[]string{"usage"}, 2},
		{[]string{"usage", "--state-dir", stateDir}, 2},
		{[]string{"usage", "--json", "--state-dir", stateDir}, 2},
		{[]string{"usage", "r1", "--run-id", "r2", "--state-dir", stateDir}, 2},
		{[]string{"usage", "--run-id", "r1", "extra", "--state-dir", stateDir}, 2},
		{[]string{"usage", "--run-id", "r1", "--workspace", filepath.Join(ws, "no-such-dir"), "--state-dir", stateDir}, 2},
		{[]string{"usage", "no-such-run", "--state-dir", stateDir}, 3},
		{[]string{"usage", "--run-id", "no-such-run", "--state-dir", stateDir}, 3},
	} {
		if code, _, _ := callCfg(multiCfg, bad.args...); code != bad.want {
			t.Errorf("%v exited %d, want %d", bad.args, code, bad.want)
		}
	}
}

func TestUsageCLIVerbUnfinalizedHeadlessStreamOverlayAndSealing(t *testing.T) {
	def := labeledHeadlessDef("cli-hl-live", "claude")
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	proc := newDelayedExitHeadlessProc()

	e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{def},
		RunID:           "r-hl-cli",
		StateRoot:       stateDir,
		Workspace:       ws,
		Harness:         "codex",
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
	}).(*wf.Engine)

	run, err := e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "codex", Session: "coord-hl-cli", Program: true}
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

	proc.mu.Lock()
	outPath := proc.outs[sp.Pid]
	statusPath := proc.statuses[sp.Pid]
	proc.mu.Unlock()

	// Write supervisor status + fresh heartbeat file so CLI's osProcess.State
	// also observes HeadlessRunning while the child finishes its closing turn.
	if err := os.MkdirAll(filepath.Dir(statusPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusPath, []byte(`{"Pid":9001}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusPath+".alive", []byte("alive\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Child flushes mid-turn assistant usage while still running.
	midStream := `{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}` + "\n" +
		`{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":1400,"cache_creation_input_tokens":200,"cache_read_input_tokens":6000,"output_tokens":350},"content":[{"type":"text","text":"finishing"}]}}` + "\n"
	if err := os.WriteFile(outPath, []byte(midStream), 0o600); err != nil {
		t.Fatal(err)
	}

	multiCfg := wf.MainConfig{Defs: []wf.Registration{{Def: def}}}
	namedCfg := wf.MainConfig{Defs: []wf.Registration{{Def: def}}, Binary: "super"}
	mustCLI := func(cfg wf.MainConfig, args ...string) string {
		t.Helper()
		var out, er bytes.Buffer
		if code := fixtureCLI(cfg, args, &out, &er); code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, er.String())
		}
		return out.String()
	}

	midText := mustCLI(multiCfg, "usage", string(run), "--state-dir", stateDir)
	for _, want := range []string{"pipeline", "worker", "1,400", "6,000"} {
		if !strings.Contains(midText, want) {
			t.Errorf("mid-drain workflow usage missing %q:\n%s", want, midText)
		}
	}
	var midJSON wf.UsageReport
	if err := json.Unmarshal([]byte(mustCLI(namedCfg, "wf", "usage", "--run-id", string(run), "--json", "--state-dir", stateDir)), &midJSON); err != nil {
		t.Fatal(err)
	}
	if midJSON.Total.TotalTokens != 1950 || midJSON.Total.CostReported {
		t.Fatalf("mid-drain wf usage --json Total = %+v, want 1950 unpriced tokens", midJSON.Total)
	}

	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	checkUsageSeq := func(wantSealed bool) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var cachedSeq int64
		var usageSeq string
		var usageComplete int
		if err := db.QueryRow(`SELECT cached_seq, usage_seq, usage_complete FROM store_meta WHERE id = 1`).Scan(&cachedSeq, &usageSeq, &usageComplete); err != nil {
			t.Fatal(err)
		}
		wantComp := 0
		if wantSealed {
			wantComp = 1
		}
		if usageSeq != strconv.FormatInt(cachedSeq, 10) || usageComplete != wantComp {
			t.Fatalf("store_meta = (usage_seq=%q, usage_complete=%d), want (usage_seq=%q, usage_complete=%d)", usageSeq, usageComplete, strconv.FormatInt(cachedSeq, 10), wantComp)
		}
	}
	checkUsageSeq(false)

	// Child flushes final result with reported cost and supervisor marks it exited/quiet,
	// still before any next/drive/DrainEndedHeadless harvest runs.
	finalStream := midStream +
		`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":1800,"cache_creation_input_tokens":250,"cache_read_input_tokens":7500,"output_tokens":450},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.17}}}` + "\n"
	if err := os.WriteFile(outPath, []byte(finalStream), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statusPath, []byte(`{"Pid":9001,"Exited":true,"Quiet":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	finalText := mustCLI(namedCfg, "wf", "usage", "--run-id", string(run), "--state-dir", stateDir)
	for _, want := range []string{"1,800", "7,500", "$0.17"} {
		if !strings.Contains(finalText, want) {
			t.Errorf("post-exit pre-harvest wf usage missing %q:\n%s", want, finalText)
		}
	}
	var finalJSON wf.UsageReport
	if err := json.Unmarshal([]byte(mustCLI(multiCfg, "usage", "--run-id", string(run), "--json", "--state-dir", stateDir)), &finalJSON); err != nil {
		t.Fatal(err)
	}
	if finalJSON.Total.TotalTokens != 2500 || !finalJSON.Total.CostReported || finalJSON.Total.CostUSD != 0.17 {
		t.Fatalf("post-exit pre-harvest usage --json Total = %+v", finalJSON.Total)
	}
	checkUsageSeq(true)
}

func TestRenderUsageUnknownAndPartialNotes(t *testing.T) {
	t.Run("all-unknown report renders dashes and singular note", func(t *testing.T) {
		rep := wf.UsageReport{
			Run:   "r-unknown-1",
			Phase: wf.RunEnded,
			ByLabel: []wf.LabelUsage{
				{
					Label:               "codex-worker",
					UnitCount:           1,
					UnreportedCostUnits: 1,
					UnknownUsageUnits:   1,
					PartialUnits:        1,
				},
			},
			Total: wf.LabelUsage{
				Label:               "TOTAL",
				IsTotal:             true,
				UnitCount:           1,
				UnreportedCostUnits: 1,
				UnknownUsageUnits:   1,
				PartialUnits:        1,
			},
			Units: []wf.UnitUsageRow{
				{
					RunID:            "r-unknown-1",
					UnitName:         "Work#1",
					State:            "Work",
					Harness:          "codex",
					Labels:           []string{"codex-worker"},
					Partial:          true,
					UsageUnavailable: true,
				},
			},
		}
		got := wf.RenderUsage(rep)
		lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
		// Header, codex-worker, separator, TOTAL, unreported cost note, unknown usage note.
		if len(lines) != 6 {
			t.Fatalf("line count = %d, want 6:\n%s", len(lines), got)
		}
		for _, rowLine := range []string{lines[1], lines[3]} {
			fields := strings.Fields(rowLine)
			// LABEL, UNITS ("1"), INPUT ("--"), OUTPUT ("--"), CACHE READ ("--"), CACHE WRITE ("--"), COST ("--")
			if len(fields) != 7 || fields[1] != "1" {
				t.Fatalf("unexpected row fields %v in:\n%s", fields, got)
			}
			for col := 2; col < 7; col++ {
				if fields[col] != "--" {
					t.Errorf("col %d = %q, want \"--\" in row %q", col, fields[col], rowLine)
				}
			}
		}
		if !strings.Contains(got, "Note: 1 unit had unknown usage (no usage emitted before exit or transcript unavailable)\n") {
			t.Errorf("missing singular unknown usage note:\n%s", got)
		}
		if strings.Contains(got, "had partial usage") {
			t.Errorf("unknown-usage unit should not duplicate partial-usage note:\n%s", got)
		}
	})

	t.Run("mixed known and unknown labels with reasoning and partial known units", func(t *testing.T) {
		rep := wf.UsageReport{
			Run:   "r-mixed",
			Phase: wf.RunEnded,
			ByLabel: []wf.LabelUsage{
				{
					Label:               "all-unknown",
					UnitCount:           2,
					UnreportedCostUnits: 2,
					UnknownUsageUnits:   2,
					PartialUnits:        2,
				},
				{
					Label:               "mixed",
					UnitCount:           3,
					ReportedCostUnits:   1,
					UnreportedCostUnits: 2,
					UnknownUsageUnits:   1,
					PartialUnits:        2,
					InputTokens:         1500,
					OutputTokens:        300,
					CacheReadTokens:     4000,
					CacheWriteTokens:    200,
					ReasoningTokens:     120,
					TotalTokens:         1920,
					CostUSD:             0.25,
					CostReported:        false,
				},
			},
			Total: wf.LabelUsage{
				Label:               "TOTAL",
				IsTotal:             true,
				UnitCount:           4,
				ReportedCostUnits:   1,
				UnreportedCostUnits: 3,
				UnknownUsageUnits:   2,
				PartialUnits:        4,
				InputTokens:         2500,
				OutputTokens:        500,
				CacheReadTokens:     4000,
				CacheWriteTokens:    200,
				ReasoningTokens:     120,
				TotalTokens:         3120,
				CostUSD:             0.25,
			},
			Units: []wf.UnitUsageRow{
				{UnitName: "U1#1", Labels: []string{"all-unknown", "mixed"}, Partial: true, UsageUnavailable: true},
				{UnitName: "U2#1", Labels: []string{"all-unknown"}, Partial: true, UsageUnavailable: true},
				{UnitName: "C1#1", Labels: []string{"mixed"}, InputTokens: 1500, OutputTokens: 300, CacheReadTokens: 4000, CacheWriteTokens: 200, ReasoningTokens: 120, TotalTokens: 1920, CostUSD: 0.25, CostReported: true, Partial: true},
				{UnitName: "C2#1", Labels: []string{"mixed"}, InputTokens: 1000, OutputTokens: 200, TotalTokens: 1200, Partial: true},
			},
		}
		got := wf.RenderUsage(rep)
		lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
		if !strings.Contains(lines[0], "REASONING") {
			t.Fatalf("expected REASONING column:\n%s", got)
		}
		// all-unknown row must show "--" across all 6 numeric token/cost columns (including REASONING).
		unknownFields := strings.Fields(lines[1])
		if len(unknownFields) != 8 || unknownFields[0] != "all-unknown" || unknownFields[1] != "2" {
			t.Fatalf("unexpected all-unknown fields %v:\n%s", unknownFields, got)
		}
		for col := 2; col < 8; col++ {
			if unknownFields[col] != "--" {
				t.Errorf("all-unknown col %d = %q, want \"--\"", col, unknownFields[col])
			}
		}
		// mixed row must show partial known sums rather than "--".
		if !strings.Contains(lines[2], "1,500") || !strings.Contains(lines[2], "4,000") || !strings.Contains(lines[2], "120") || !strings.HasSuffix(lines[2], "$0.25") {
			t.Errorf("mixed row mismatch: %q", lines[2])
		}
		for _, want := range []string{
			"Note: 2 units had unknown usage (no usage emitted before exit or transcript unavailable)\n",
			"Note: 2 units had partial usage (stopped before clean exit)\n",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
	})

	t.Run("singular partial usage note and synthetic Units-free fallback", func(t *testing.T) {
		synth := wf.UsageReport{
			Run:   "r-synth-partial",
			Phase: wf.RunEnded,
			ByLabel: []wf.LabelUsage{
				{Label: "claude", UnitCount: 1, UnreportedCostUnits: 1, PartialUnits: 1, InputTokens: 800, OutputTokens: 150, TotalTokens: 950},
			},
			Total: wf.LabelUsage{
				Label:               "TOTAL",
				IsTotal:             true,
				UnitCount:           2,
				UnreportedCostUnits: 2,
				PartialUnits:        2,
				InputTokens:         1000,
				OutputTokens:        200,
				TotalTokens:         1200,
			},
			CoordinatorPartial: true,
		}
		got := wf.RenderUsage(synth)
		for _, want := range []string{
			"Note: coordinator usage is partial (baseline unavailable, or transcript rotated/compacted)\n",
			"Note: 1 unit had partial usage (stopped before clean exit)\n",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("synthetic partial report missing %q:\n%s", want, got)
			}
		}
	})
}
