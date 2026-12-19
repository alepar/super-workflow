package wf_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type earlySettledHeadlessProc struct {
	mu          sync.Mutex
	nextPid     int
	live        map[int]bool
	stopped     map[int]bool
	outs        map[int]string
	afterStop   map[int]int // remaining State calls returning HeadlessRunning after Stop
	onExitFlush map[int]string
}

func newEarlySettledHeadlessProc() *earlySettledHeadlessProc {
	return &earlySettledHeadlessProc{
		nextPid:     9000,
		live:        map[int]bool{},
		stopped:     map[int]bool{},
		outs:        map[int]string{},
		afterStop:   map[int]int{},
		onExitFlush: map[int]string{},
	}
}

func (p *earlySettledHeadlessProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	pid := p.nextPid
	p.live[pid] = true
	p.outs[pid] = outFile
	return pid, uint64(pid), nil
}

func (p *earlySettledHeadlessProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	if p.stopped[h.Pid] && p.live[h.Pid] {
		if p.afterStop[h.Pid] > 0 {
			p.afterStop[h.Pid]--
			p.mu.Unlock()
			return wf.HeadlessRunning
		}
		out := p.outs[h.Pid]
		flush := p.onExitFlush[h.Pid]
		delete(p.onExitFlush, h.Pid)
		p.live[h.Pid] = false
		p.mu.Unlock()
		if flush != "" && out != "" {
			_ = os.WriteFile(out, []byte(flush), 0o600)
		}
		return wf.HeadlessExited
	}
	live := p.live[h.Pid]
	p.mu.Unlock()
	if live {
		return wf.HeadlessRunning
	}
	return wf.HeadlessExited
}

func (p *earlySettledHeadlessProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped[h.Pid] = true
	if p.afterStop[h.Pid] == 0 && p.onExitFlush[h.Pid] == "" {
		p.live[h.Pid] = false
	}
	return nil
}

func (p *earlySettledHeadlessProc) Sandboxed() string { return "" }

func (p *earlySettledHeadlessProc) out(pid int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outs[pid]
}

func (p *earlySettledHeadlessProc) deferExitAfterStop(pid, runningPolls int, flushBody string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.afterStop[pid] = runningPolls
	p.onExitFlush[pid] = flushBody
}

func (p *earlySettledHeadlessProc) markExited(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[pid] = false
}

func (p *earlySettledHeadlessProc) wasStopped(pid int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped[pid]
}

type (
	esItem        struct{ Key string }
	esAns         struct{ OK bool }
	esSeatStep    struct{}
	esSeatOK      struct{}
	esSeatStop    struct{}
	esMapStep     struct{}
	esPublishStep struct{}
	esRootDone    struct{}
	esRootStop    struct{}
)

func buildEarlySettledMapDef(name string, join wf.JoinPolicy, headlessTarget string, withAfterStep bool) *wf.Def {
	child := wf.New("es-seat-def").Labels("child-def")
	seat := wf.NewAgent[esSeatStep, esAns](child).Labels("seat")
	cOK := wf.NewTerminal[esSeatOK](child, wf.Success)
	wf.Yield(cOK, func(wf.Ctx) esAns { return esAns{OK: true} })
	cStop := wf.NewTerminal[esSeatStop](child, wf.Stopped)
	seat.Spec(wf.PromptText("seat work"), wf.Retry[esSeatStep](wf.Const(1), seat.To(cStop, "failed")).NoRecovery())
	toCOK := seat.To(cOK, "ok")
	seat.Route(func(esAns, wf.Ctx) wf.Edge[esSeatStep] { return toCOK }, toCOK)
	if headlessTarget != "" {
		seat.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(headlessTarget)))
	}

	root := wf.New(name).Labels("wf-root")
	items := []esItem{{Key: "k1"}, {Key: "k2"}}
	m := wf.NewMap[esMapStep, esItem, string, esAns](root, wf.FromValues(items...), func(i esItem) string { return i.Key }, wf.Typed[esItem, esAns](child)).Labels("fan")
	m.Parallel(2)

	rDone := wf.NewTerminal[esRootDone](root, wf.Success)
	rStop := wf.NewTerminal[esRootStop](root, wf.Stopped)
	root.OnFailure(wf.Blocked, rStop)
	root.OnFailure(wf.Unavailable, rStop)

	if withAfterStep {
		pub := wf.NewAgent[esPublishStep, esAns](root).Labels("publish")
		pub.Spec(wf.PromptText("publish"), wf.Retry[esPublishStep](wf.Const(1), pub.To(rStop, "failed")).NoRecovery())
		toRDone := pub.To(rDone, "done")
		pub.Route(func(esAns, wf.Ctx) wf.Edge[esPublishStep] { return toRDone }, toRDone)
		m.Join(join, m.To(pub, "met"), m.To(rStop, "partial"))
	} else {
		m.Join(join, m.To(rDone, "met"), m.To(rStop, "partial"))
	}
	return root
}

func claudeHeadlessStreamResult(inTok, outTok int, costUSD float64) string {
	return fmt.Sprintf(
		`{"type":"system","subtype":"init","model":"claude-opus-4-6"}`+"\n"+
			`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":%d,"output_tokens":%d},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":%.2f}}}`+"\n",
		inTok, outTok, costUSD,
	)
}

func writeClaudeSubagentTranscript(t *testing.T, root, session, agentID, claimToken string, inTok, outTok int, ended bool) string {
	t.Helper()
	dir := filepath.Join(root, "projects", "-repo", session, "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-"+agentID+".jsonl")
	lines := []map[string]any{
		{
			"type": "user",
			"message": map[string]any{
				"role":    "user",
				"content": "run wf prompt --claim " + claimToken,
			},
		},
		{
			"type": "assistant",
			"message": map[string]any{
				"id":    "msg-1",
				"model": "claude-sonnet-4-6",
				"usage": map[string]any{
					"input_tokens":  inTok,
					"output_tokens": outTok,
				},
				"content": []map[string]any{{"type": "text", "text": "working"}},
			},
		},
	}
	if ended {
		lines = append(lines, map[string]any{
			"type":         "user",
			"toolEndsTurn": true,
		})
	}
	var raw []byte
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, b...)
		raw = append(raw, '\n')
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertSQLiteTotalRow(t *testing.T, stateDir string, run wf.RunID, wantUnits int, wantTokens int64, wantCost float64) {
	t.Helper()
	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var unitRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE run_id = ?`, string(run)).Scan(&unitRows); err != nil {
		t.Fatalf("query usage_units count: %v", err)
	}
	if unitRows != wantUnits {
		t.Fatalf("usage_units count = %d, want %d", unitRows, wantUnits)
	}

	var gotUnits int
	var gotTokens int64
	var gotCost float64
	if err := db.QueryRow(`SELECT unit_count, total_tokens, cost_usd FROM usage_by_label WHERE run_id = ? AND label = 'TOTAL' AND is_total = 1`, string(run)).
		Scan(&gotUnits, &gotTokens, &gotCost); err != nil {
		t.Fatalf("query usage_by_label TOTAL: %v", err)
	}
	if gotUnits != wantUnits || gotTokens != wantTokens {
		t.Fatalf("SQLite TOTAL = (units=%d, tokens=%d, cost=%.2f), want (units=%d, tokens=%d, cost=%.2f)",
			gotUnits, gotTokens, gotCost, wantUnits, wantTokens, wantCost)
	}
	if diff := gotCost - wantCost; diff < -1e-6 || diff > 1e-6 {
		t.Fatalf("SQLite TOTAL cost_usd = %.4f, want %.4f", gotCost, wantCost)
	}
}

func TestHeadlessEarlySettledLoserUsageAtRunEnded(t *testing.T) {
	joins := []struct {
		name string
		join wf.JoinPolicy
	}{
		{"quorum", wf.Quorum(1)},
		{"join_when", wf.JoinWhen("one ok", func(r wf.MapResult[string, esAns]) bool {
			for _, it := range r.Items {
				if it.Class == wf.Accepted {
					return true
				}
			}
			return false
		})},
	}

	for _, jc := range joins {
		for _, asyncDrain := range []bool{false, true} {
			mode := "sync_stop"
			if asyncDrain {
				mode = "async_drain"
			}
			t.Run(jc.name+"_"+mode, func(t *testing.T) {
				stateDir := t.TempDir()
				d := buildEarlySettledMapDef("hl-ended-"+jc.name+"-"+mode, jc.join, "claude", false)
				p := newEarlySettledHeadlessProc()
				e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{d},
					RunID:           "r1",
					StateRoot:       stateDir,
					Workspace:       t.TempDir(),
					Harness:         "codex",
					HeadlessProcess: p,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
				}).(*wf.Engine)

				run, err := e.Run(d, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				co := wf.Coordinator{Harness: "codex", Session: "coord-1", Program: true}
				ins, err := e.HandOutAs(run, 2, co)
				if err != nil || len(ins) != 2 {
					t.Fatalf("HandOutAs(2) = %v, %v", ins, err)
				}
				sp1, err := e.Spawn(run, ins[0].Claim, co, nil)
				if err != nil {
					t.Fatal(err)
				}
				sp2, err := e.Spawn(run, ins[1].Claim, co, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, in := range ins {
					if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
						t.Fatal(err)
					}
				}

				if err := os.WriteFile(p.out(sp1.Pid), []byte(claudeHeadlessStreamResult(400, 100, 0.50)), 0o600); err != nil {
					t.Fatal(err)
				}
				p.markExited(sp1.Pid)

				if asyncDrain {
					// Stay HeadlessRunning across captureUnitUsage + DrainEndedHeadless's
					// initial read-only pass (2 State checks), then flush and exit on poll.
					p.deferExitAfterStop(sp2.Pid, 2, claudeHeadlessStreamResult(400, 200, 0.75))
				} else {
					if err := os.WriteFile(p.out(sp2.Pid), []byte(claudeHeadlessStreamResult(400, 200, 0.75)), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
					t.Fatal(err)
				}
				if !p.wasStopped(sp2.Pid) {
					t.Fatalf("expected early-settled headless loser pid %d to be stopped at RunEnded", sp2.Pid)
				}

				if asyncDrain {
					e.DrainEndedHeadless(run, time.Second)
				}

				rep, err := e.Usage(run)
				if err != nil {
					t.Fatal(err)
				}
				if rep.Phase != wf.RunEnded {
					t.Fatalf("Phase = %q, want %q", rep.Phase, wf.RunEnded)
				}
				if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 1100 || !rep.Total.CostReported {
					t.Fatalf("Total = %+v, want 2 units, 1100 tokens, CostReported=true", rep.Total)
				}
				if diff := rep.Total.CostUSD - 1.25; diff < -1e-6 || diff > 1e-6 {
					t.Fatalf("Total.CostUSD = %.4f, want 1.25", rep.Total.CostUSD)
				}

				var loserRow wf.UnitUsageRow
				var foundLoser bool
				for _, u := range rep.Units {
					if u.UnitName == ins[1].Name {
						loserRow, foundLoser = u, true
					}
				}
				if !foundLoser || loserRow.TotalTokens != 600 || !loserRow.CostReported || !loserRow.Partial || loserRow.UsageUnavailable {
					t.Fatalf("loser unit row = %+v (found=%v), want 600 tokens CostReported=true Partial=true UsageUnavailable=false", loserRow, foundLoser)
				}
				for _, u := range rep.Units {
					if u.UnitName == ins[0].Name && (u.Partial || u.UsageUnavailable) {
						t.Fatalf("winner unit row unexpectedly marked partial/unavailable: %+v", u)
					}
				}
				wantLabels := []string{"child-def", "fan", "seat", "wf-root"}
				if !slices.Equal(loserRow.Labels, wantLabels) {
					t.Fatalf("loser labels = %v, want %v", loserRow.Labels, wantLabels)
				}
				for _, lbl := range wantLabels {
					found := false
					for _, lr := range rep.ByLabel {
						if lr.Label == lbl {
							found = true
							if lr.UnitCount != 2 || lr.TotalTokens != 1100 {
								t.Fatalf("ByLabel[%s] = %+v, want 2 units 1100 tokens", lbl, lr)
							}
						}
					}
					if !found {
						t.Fatalf("missing label %q in ByLabel %+v", lbl, rep.ByLabel)
					}
				}

				assertSQLiteTotalRow(t, stateDir, run, 2, 1100, 1.25)
			})
		}
	}
}

func TestHeadlessEarlySettledLoserExitsBeforeRunEnded(t *testing.T) {
	stateDir := t.TempDir()
	d := buildEarlySettledMapDef("hl-exit-midrun", wf.Quorum(1), "claude", true)
	p := newEarlySettledHeadlessProc()
	e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r1",
		StateRoot:       stateDir,
		Workspace:       t.TempDir(),
		Harness:         "codex",
		HeadlessProcess: p,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
	}).(*wf.Engine)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "codex", Session: "coord-1", Program: true}
	ins, err := e.HandOutAs(run, 2, co)
	if err != nil || len(ins) != 2 {
		t.Fatalf("HandOutAs(2) = %v, %v", ins, err)
	}
	sp1, err := e.Spawn(run, ins[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	sp2, err := e.Spawn(run, ins[1].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range ins {
		if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(p.out(sp1.Pid), []byte(claudeHeadlessStreamResult(300, 100, 0.40)), 0o600); err != nil {
		t.Fatal(err)
	}
	p.markExited(sp1.Pid)

	// Seat 1 finishes: Quorum(1) settles seat 2 with Running=true while seat 2 is still live,
	// and the run advances to the downstream publish state (!ended).
	if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Seat 2 writes usage and exits without calling Done or Failed before RunEnded.
	if err := os.WriteFile(p.out(sp2.Pid), []byte(claudeHeadlessStreamResult(500, 150, 0.85)), 0o600); err != nil {
		t.Fatal(err)
	}
	p.markExited(sp2.Pid)

	// Next drive reconciles loseGoneHeadless: must withdraw seat 2 with its usage and raise no recovery offer.
	pubIns, err := e.HandOutAs(run, 1, co)
	if err != nil || len(pubIns) != 1 || pubIns[0].Kind != wf.InstructionAgent {
		t.Fatalf("HandOutAs publish = %+v, %v, want 1 agent instruction (no recovery offer)", pubIns, err)
	}
	st, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Recoveries) != 0 {
		t.Fatalf("unexpected recovery offers for early-settled loser: %+v", st.Recoveries)
	}

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Phase != wf.RunRunning {
		t.Fatalf("Phase = %q, want %q", rep.Phase, wf.RunRunning)
	}
	if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 1050 || !rep.Total.CostReported || rep.Total.PartialUnits != 0 || rep.Total.UnknownUsageUnits != 0 {
		t.Fatalf("mid-run Total = %+v, want 2 units, 1050 tokens, CostReported=true, 0 partial/unknown", rep.Total)
	}
	for _, u := range rep.Units {
		if u.Partial || u.UsageUnavailable {
			t.Fatalf("self-exited unit row %q unexpectedly marked partial/unavailable: %+v", u.UnitName, u)
		}
	}
	assertSQLiteTotalRow(t, stateDir, run, 2, 1050, 1.25)
}

func TestNativeEarlySettledLoserTranscriptResolutionAndDeathPaths(t *testing.T) {
	t.Run("late_done_resolves_transcript_on_settled_child", func(t *testing.T) {
		stateDir := t.TempDir()
		claudeRoot := t.TempDir()
		d := buildEarlySettledMapDef("nat-late-done", wf.Quorum(1), "", false)
		e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:      []*wf.Def{d},
			RunID:     "r1",
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
		}).(*wf.Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "claude", Session: "coord-s", Root: claudeRoot, Program: true}
		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs(2) = %v, %v", ins, err)
		}
		childCaller := hn.Caller{Harness: "claude", Session: "coord-s", Root: claudeRoot, FromEnv: true}
		for _, in := range ins {
			if _, err := e.PromptFetchAs(run, "", in.Claim, childCaller); err != nil {
				t.Fatal(err)
			}
		}

		writeClaudeSubagentTranscript(t, claudeRoot, "coord-s", "seat1", ins[0].Claim, 120, 30, false)
		if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Seat 2 writes its transcript only after seat 1 already settled the Map and ended the run.
		writeClaudeSubagentTranscript(t, claudeRoot, "coord-s", "seat2", ins[1].Claim, 250, 100, false)
		if _, err := e.Done(run, ins[1].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 500 {
			t.Fatalf("Total = %+v, want 2 units totaling 500 tokens", rep.Total)
		}
		assertSQLiteTotalRow(t, stateDir, run, 2, 500, 0)
	})

	for _, deathMode := range []string{"heartbeat_unit", "heartbeat_session", "transcript_ended"} {
		t.Run(deathMode, func(t *testing.T) {
			stateDir := t.TempDir()
			claudeRoot := t.TempDir()
			now := time.Now()
			d := buildEarlySettledMapDef("nat-"+deathMode, wf.Quorum(1), "", true)
			e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
				Defs:      []*wf.Def{d},
				RunID:     "r1",
				StateRoot: stateDir,
				Workspace: t.TempDir(),
				Harness:   "claude",
				Clock:     func() time.Time { return now },
			}).(*wf.Engine)

			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := wf.Coordinator{Harness: "claude", Session: "coord-s", Root: claudeRoot, Program: true}
			ins, err := e.HandOutAs(run, 2, co)
			if err != nil || len(ins) != 2 {
				t.Fatalf("HandOutAs(2) = %v, %v", ins, err)
			}
			childCaller := hn.Caller{Harness: "claude", Session: "coord-s", Root: claudeRoot, FromEnv: true}
			for _, in := range ins {
				if _, err := e.PromptFetchAs(run, "", in.Claim, childCaller); err != nil {
					t.Fatal(err)
				}
			}

			writeClaudeSubagentTranscript(t, claudeRoot, "coord-s", "seat1", ins[0].Claim, 100, 50, false)
			if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}

			// Write seat 2's transcript right after Done (inside resolveSearchEvery's 5s throttle window
			// for HeartbeatAs / loseSession, which must search unthrottled).
			writeClaudeSubagentTranscript(t, claudeRoot, "coord-s", "seat2", ins[1].Claim, 300, 120, deathMode == "transcript_ended")

			switch deathMode {
			case "heartbeat_unit":
				if err := e.HeartbeatAs(run, wf.HeartbeatTarget{Name: ins[1].Name}, false, co); err != nil {
					t.Fatal(err)
				}
			case "heartbeat_session":
				if err := e.HeartbeatAs(run, wf.HeartbeatTarget{Session: "coord-s"}, false, co); err != nil {
					t.Fatal(err)
				}
			case "transcript_ended":
				now = now.Add(6 * time.Second)
				pubIns, err := e.HandOutAs(run, 1, co)
				if err != nil || len(pubIns) != 1 || pubIns[0].Kind != wf.InstructionAgent {
					t.Fatalf("HandOutAs publish = %+v, %v", pubIns, err)
				}
			}

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 570 {
				t.Fatalf("%s Total = %+v, want 2 units totaling 570 tokens", deathMode, rep.Total)
			}
			assertSQLiteTotalRow(t, stateDir, run, 2, 570, 0)
		})
	}
}
