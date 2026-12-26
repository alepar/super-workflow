package wf

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness/agytest"
)

func writeNativeClaudeSubagentTranscript(t *testing.T, root, session, agentID, claimToken string, inTok, cwTok, crTok, outTok int, costUSD float64) string {
	t.Helper()
	dir := filepath.Join(root, "projects", "-repo", session, "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-"+agentID+".jsonl")

	userLine, err := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": "wf prompt --claim " + claimToken,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	asstLine, err := json.Marshal(map[string]any{
		"type":    "assistant",
		"costUSD": costUSD,
		"message": map[string]any{
			"id":    "msg-" + agentID,
			"model": "claude-opus-4-6",
			"usage": map[string]any{
				"input_tokens":                inTok,
				"cache_creation_input_tokens": cwTok,
				"cache_read_input_tokens":     crTok,
				"output_tokens":               outTok,
			},
			"content": []map[string]any{{"type": "text", "text": "done"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := append(userLine, '\n')
	raw = append(raw, asstLine...)
	raw = append(raw, '\n')
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertUnitTokensAndCost(t *testing.T, rep UsageReport, unitName string, wantTokens int64, wantCost float64) {
	t.Helper()
	row, ok := findUnitRow(rep, unitName)
	if !ok {
		t.Fatalf("missing unit row %q in %+v", unitName, rep.Units)
	}
	if row.TotalTokens != wantTokens {
		t.Fatalf("unit %s TotalTokens = %d, want %d (row=%+v)", unitName, row.TotalTokens, wantTokens, row)
	}
	if !row.CostReported || math.Abs(row.CostUSD-wantCost) > 1e-6 {
		t.Fatalf("unit %s cost = (%v, %.4f), want (true, %.4f) (row=%+v)", unitName, row.CostReported, row.CostUSD, wantCost, row)
	}
}

func TestNativeChildTranscriptUsageResolvedOnHeartbeatDeathPaths(t *testing.T) {
	type (
		item        struct{ Key string }
		ans         struct{ OK bool }
		seatStep    struct{}
		seatOK      struct{}
		seatStopped struct{}
		mapStep     struct{}
		rootOK      struct{}
		rootStopped struct{}
	)

	mkDef := func(name string, keys ...string) *Def {
		child := New(name + "-seat")
		a := NewAgent[seatStep, ans](child).Labels("worker")
		okTerm := NewTerminal[seatOK](child, Success)
		Yield(okTerm, func(Ctx) ans { return ans{OK: true} })
		stopTerm := NewTerminal[seatStopped](child, Stopped)
		a.Spec(PromptText("do work"), Retry[seatStep](Const(2), a.To(stopTerm, "exhausted")).NoRecovery())
		toOK := a.To(okTerm, "ok")
		a.Route(func(ans, Ctx) Edge[seatStep] { return toOK }, toOK)

		var items []item
		for _, k := range keys {
			items = append(items, item{Key: k})
		}
		root := New(name).Labels("suite")
		m := NewMap[mapStep, item, string, ans](root, FromValues(items...), func(i item) string { return i.Key }, Typed[item, ans](child)).Labels("batch")
		done := NewTerminal[rootOK](root, Success)
		stopped := NewTerminal[rootStopped](root, Stopped)
		root.OnFailure(Blocked, stopped)
		m.Join(AllSettled(), m.To(done, "done"), m.To(stopped, "partial"))
		return root
	}

	t.Run("unit_died_below_cap_at_cap_and_orphan", func(t *testing.T) {
		d := mkDef("native-hb-unit", "k1")
		stateDir := t.TempDir()
		root := t.TempDir()
		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
			RunID:     "hb-unit-run",
			LostCap:   2,
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co1 := Coordinator{Harness: "claude", Session: "sess-hb1", Root: root}

		// Attempt 1: claim purely via PromptFetchAs (Transcript == ""), then
		// warm resolveChildren on empty subagents dir via HandOutAs(0) so
		// searchedAt is populated within resolveSearchEvery (5s), then write
		// the native transcript and immediately report Heartbeat died.
		ins1, err := e.HandOutAs(run, 1, co1)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs #1 = %v, %v", ins1, err)
		}
		caller1 := harness.Caller{Harness: "claude", Session: co1.Session, Root: root, FromEnv: true}
		if _, err := e.PromptFetchAs(run, "", ins1[0].Claim, caller1); err != nil {
			t.Fatal(err)
		}
		if _, err := e.HandOutAs(run, 0, co1); err != nil {
			t.Fatal(err)
		}
		writeNativeClaudeSubagentTranscript(t, root, co1.Session, "hb-a1", ins1[0].Claim, 80, 20, 300, 40, 0.14)
		if err := e.HeartbeatAs(run, HeartbeatTarget{Name: ins1[0].Name}, false, co1); err != nil {
			t.Fatal(err)
		}

		// Attempt 2: hits LostCap=2 on HeartbeatAs(..., false) -> LostCauseCap.
		ins2, err := e.HandOutAs(run, 1, co1)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs #2 = %v, %v", ins2, err)
		}
		if _, err := e.PromptFetchAs(run, "", ins2[0].Claim, caller1); err != nil {
			t.Fatal(err)
		}
		writeNativeClaudeSubagentTranscript(t, root, co1.Session, "hb-a2", ins2[0].Claim, 110, 30, 500, 60, 0.22)
		if err := e.HeartbeatAs(run, HeartbeatTarget{Name: ins2[0].Name}, false, co1); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		assertUnitTokensAndCost(t, rep, ins1[0].Name, 140, 0.14)
		assertUnitTokensAndCost(t, rep, ins2[0].Name, 200, 0.22)
		if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 340 || !rep.Total.CostReported || math.Abs(rep.Total.CostUSD-0.36) > 1e-6 {
			t.Fatalf("Total = %+v, want 2 units, 340 tokens, $0.36", rep.Total)
		}
	})

	t.Run("operator_orphan_session_loss_and_coordinator_replacement", func(t *testing.T) {
		d := mkDef("native-hb-sess", "k1", "k2", "k3")
		stateDir := t.TempDir()
		root := t.TempDir()
		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
			RunID:     "hb-sess-run",
		}).(*Engine)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co1 := Coordinator{Harness: "claude", Session: "sess-s1", Root: root}
		ins, err := e.HandOutAs(run, 3, co1)
		if err != nil || len(ins) != 3 {
			t.Fatalf("HandOutAs 3 = %v, %v", ins, err)
		}
		caller1 := harness.Caller{Harness: "claude", Session: co1.Session, Root: root, FromEnv: true}
		for _, in := range ins {
			if _, err := e.PromptFetchAs(run, "", in.Claim, caller1); err != nil {
				t.Fatal(err)
			}
		}
		// Warm searchedAt before writing transcripts so all subsequent losses
		// occur inside resolveSearchEvery (5s).
		if _, err := e.HandOutAs(run, 0, co1); err != nil {
			t.Fatal(err)
		}

		writeNativeClaudeSubagentTranscript(t, root, co1.Session, "s1-a0", ins[0].Claim, 50, 10, 100, 20, 0.08)
		writeNativeClaudeSubagentTranscript(t, root, co1.Session, "s1-a1", ins[1].Claim, 90, 10, 200, 30, 0.13)
		writeNativeClaudeSubagentTranscript(t, root, co1.Session, "s1-a2", ins[2].Claim, 140, 20, 300, 40, 0.20)

		// 1) Operator died report on ins[0] -> loseOrphan path.
		e.opts.operatorChild = true
		if err := e.Heartbeat(run, HeartbeatTarget{Name: ins[0].Name}, false); err != nil {
			t.Fatal(err)
		}
		e.opts.operatorChild = false

		// 2) Unknown session died report -> pure no-op on losses.
		if err := e.HeartbeatAs(run, HeartbeatTarget{Session: "no-such-session"}, false, co1); err != nil {
			t.Fatal(err)
		}

		// 3) Session died report on sess-s1 -> loseSession resolves and loses ins[1] & ins[2].
		if err := e.HeartbeatAs(run, HeartbeatTarget{Session: co1.Session}, false, co1); err != nil {
			t.Fatal(err)
		}

		// 4) Re-hand-out one unit to co1, warm searchedAt, write transcript,
		// then replace co1 with co2 (meetCoordinator -> loseOrphan within 5s).
		reIns, err := e.HandOutAs(run, 1, co1)
		if err != nil || len(reIns) != 1 {
			t.Fatalf("HandOutAs re-offer = %v, %v", reIns, err)
		}
		if _, err := e.PromptFetchAs(run, "", reIns[0].Claim, caller1); err != nil {
			t.Fatal(err)
		}
		if _, err := e.HandOutAs(run, 0, co1); err != nil {
			t.Fatal(err)
		}
		writeNativeClaudeSubagentTranscript(t, root, co1.Session, "s1-re0", reIns[0].Claim, 60, 15, 100, 25, 0.10)

		co2 := Coordinator{Harness: "claude", Session: "sess-s2", Root: root}
		if _, err := e.HandOutAs(run, 0, co2); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		assertUnitTokensAndCost(t, rep, ins[0].Name, 80, 0.08)
		assertUnitTokensAndCost(t, rep, ins[1].Name, 130, 0.13)
		assertUnitTokensAndCost(t, rep, ins[2].Name, 200, 0.20)
		assertUnitTokensAndCost(t, rep, reIns[0].Name, 100, 0.10)
	})
}

func TestNativeChildTranscriptUsageResolvedOnEarlyJoinLateVotesAndFailures(t *testing.T) {
	type (
		item        struct{ Key string }
		ans         struct{ OK bool }
		seatStep    struct{}
		seatOK      struct{}
		seatStopped struct{}
		mapStep     struct{}
		rootOK      struct{}
		rootStopped struct{}
	)

	cases := []struct {
		name string
		join JoinPolicy
	}{
		{
			name: "quorum",
			join: Quorum(1),
		},
		{
			name: "join_when",
			join: JoinWhen("first_ok", func(r MapResult[string, ans]) bool {
				for _, it := range r.Items {
					if it.Class == Accepted {
						return true
					}
				}
				return false
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			child := New("early-seat-" + tc.name)
			a := NewAgent[seatStep, ans](child).Labels("voter")
			okTerm := NewTerminal[seatOK](child, Success)
			Yield(okTerm, func(Ctx) ans { return ans{OK: true} })
			stopTerm := NewTerminal[seatStopped](child, Stopped)
			a.Spec(PromptText("vote"), Retry[seatStep](Const(1), a.To(stopTerm, "failed")).NoRecovery())
			toOK := a.To(okTerm, "ok")
			a.Route(func(ans, Ctx) Edge[seatStep] { return toOK }, toOK)

			items := []item{{Key: "k1"}, {Key: "k2"}, {Key: "k3"}, {Key: "k4"}}
			rootDef := New("early-map-" + tc.name).Labels("election")
			m := NewMap[mapStep, item, string, ans](rootDef, FromValues(items...), func(i item) string { return i.Key }, Typed[item, ans](child)).Labels("panel")
			done := NewTerminal[rootOK](rootDef, Success)
			stopped := NewTerminal[rootStopped](rootDef, Stopped)
			rootDef.OnFailure(Blocked, stopped)
			m.Join(tc.join, m.To(done, "met"), m.To(stopped, "partial"))

			stateDir := t.TempDir()
			root := t.TempDir()
			e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
				Defs:      []*Def{rootDef},
				StateRoot: stateDir,
				Workspace: t.TempDir(),
				Harness:   "claude",
				RunID:     RunID("early-" + tc.name),
			}).(*Engine)

			run, err := e.Run(rootDef, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := Coordinator{Harness: "claude", Session: "sess-" + tc.name, Root: root}
			ins, err := e.HandOutAs(run, 4, co)
			if err != nil || len(ins) != 4 {
				t.Fatalf("HandOutAs 4 = %v, %v", ins, err)
			}
			caller := harness.Caller{Harness: "claude", Session: co.Session, Root: root, FromEnv: true}

			// Claim seats 0, 1, 2 purely via PromptFetchAs (NO e.Started); seat 3 stays unclaimed.
			for i := 0; i < 3; i++ {
				if _, err := e.PromptFetchAs(run, "", ins[i].Claim, caller); err != nil {
					t.Fatal(err)
				}
			}

			// Seat 0 flushes transcript and calls Done -> meets early join,
			// settles seats 1 & 2 with ChildSettledData{Running: true},
			// withdraws unclaimed seat 3, and ends the run.
			writeNativeClaudeSubagentTranscript(t, root, co.Session, "ag-0", ins[0].Claim, 60, 10, 100, 30, 0.10)
			e.opts.childClaim = ins[0].Claim
			e.opts.caller = caller
			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}
			st, err := e.Status(run)
			if err != nil || st.Phase != RunEnded {
				t.Fatalf("status after early join = %+v, %v; want RunEnded", st, err)
			}

			// Seats 1 and 2 flush their transcripts AFTER early join settlement
			// (in.Settled == true, st.ended == true) with no intermediate drive().
			writeNativeClaudeSubagentTranscript(t, root, co.Session, "ag-1", ins[1].Claim, 120, 30, 200, 50, 0.20)
			e.opts.childClaim = ins[1].Claim
			if _, err := e.Done(run, ins[1].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}

			writeNativeClaudeSubagentTranscript(t, root, co.Session, "ag-2", ins[2].Claim, 180, 40, 300, 80, 0.30)
			e.opts.childClaim = ins[2].Claim
			if _, err := e.Failed(run, ins[2].Name, "late error"); err != nil {
				t.Fatal(err)
			}
			e.opts.childClaim = ""
			e.opts.caller = harness.Caller{}

			rep, err := e.Usage(run)
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Units) != 3 {
				t.Fatalf("len(rep.Units) = %d (%+v), want 3 claimed units (unclaimed seat excluded)", len(rep.Units), rep.Units)
			}
			assertUnitTokensAndCost(t, rep, ins[0].Name, 100, 0.10)
			assertUnitTokensAndCost(t, rep, ins[1].Name, 200, 0.20)
			assertUnitTokensAndCost(t, rep, ins[2].Name, 300, 0.30)
			if _, hasUnclaimed := findUnitRow(rep, ins[3].Name); hasUnclaimed {
				t.Fatalf("unclaimed unit %s unexpectedly present in usage report", ins[3].Name)
			}
			if rep.Total.UnitCount != 3 || rep.Total.TotalTokens != 600 || !rep.Total.CostReported || math.Abs(rep.Total.CostUSD-0.60) > 1e-6 {
				t.Fatalf("Total = %+v, want 3 units, 600 tokens, $0.60", rep.Total)
			}

			// Verify SQLite run.db usage_units and usage_by_label reflect all 3 resolved units.
			dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var dbUnits int
			var dbTokens int64
			var dbCost float64
			var dbCostReported int
			if err := db.QueryRow(`SELECT unit_count, total_tokens, cost_usd, cost_reported FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&dbUnits, &dbTokens, &dbCost, &dbCostReported); err != nil {
				t.Fatalf("query usage_by_label TOTAL: %v", err)
			}
			if dbUnits != 3 || dbTokens != 600 || dbCostReported != 1 || math.Abs(dbCost-0.60) > 1e-6 {
				t.Fatalf("SQLite TOTAL = (units=%d, tokens=%d, cost=%.4f, reported=%d), want (3, 600, 0.60, 1)", dbUnits, dbTokens, dbCost, dbCostReported)
			}
		})
	}
}

func TestNativeChildTranscriptUsageResolvedOnSecondMissingOutputRefusal(t *testing.T) {
	type (
		workStep    struct{}
		ans         struct{ OK bool }
		doneStep    struct{}
		stoppedStep struct{}
	)
	d := New("missing-output-native").Labels("suite")
	a := NewAgent[workStep, ans](d).Labels("worker")
	done := NewTerminal[doneStep](d, Success)
	stopped := NewTerminal[stoppedStep](d, Stopped)
	d.OnFailure(Blocked, stopped)
	a.Spec(PromptText("write output"), Retry[workStep](Const(1), a.To(stopped, "exhausted")).NoRecovery())
	toDone := a.To(done, "ok")
	a.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)

	stateDir := t.TempDir()
	root := t.TempDir()
	e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
		Defs:      []*Def{d},
		StateRoot: stateDir,
		Workspace: t.TempDir(),
		Harness:   "claude",
		RunID:     "missing-out-run",
	}).(*Engine)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: "sess-mo", Root: root}
	ins, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs = %v, %v", ins, err)
	}
	caller := harness.Caller{Harness: "claude", Session: co.Session, Root: root, FromEnv: true}
	if _, err := e.PromptFetchAs(run, "", ins[0].Claim, caller); err != nil {
		t.Fatal(err)
	}
	writeNativeClaudeSubagentTranscript(t, root, co.Session, "mo-a1", ins[0].Claim, 90, 20, 150, 40, 0.15)

	e.opts.childClaim = ins[0].Claim
	e.opts.caller = caller
	missingPath := filepath.Join(stateDir, "runs", string(run), "out", "missing.json")
	if _, err := e.refuseMissingOutput(run, ins[0].Name, missingPath, nil); !errors.Is(err, errOutputMissing) {
		t.Fatalf("first refuseMissingOutput err = %v, want errOutputMissing", err)
	}
	if _, err := e.refuseMissingOutput(run, ins[0].Name, missingPath, nil); err != nil {
		t.Fatalf("second refuseMissingOutput err = %v, want nil", err)
	}
	e.opts.childClaim = ""
	e.opts.caller = harness.Caller{}

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	assertUnitTokensAndCost(t, rep, ins[0].Name, 150, 0.15)
}

func prependLeadingSystemSDKInTest(t *testing.T, transcriptPath string, at time.Time) {
	t.Helper()
	orig, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s0, err := json.Marshal(map[string]any{
		"step_index": 0,
		"source":     "SYSTEM_SDK",
		"type":       "SYSTEM_MESSAGE",
		"status":     "DONE",
		"created_at": at.UTC().Format(time.RFC3339),
		"content":    "SessionStart hook output",
	})
	if err != nil {
		t.Fatal(err)
	}
	out.Write(s0)
	out.WriteByte('\n')
	for _, line := range bytes.Split(orig, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatal(err)
		}
		if rawIdx, ok := m["step_index"].(float64); ok {
			m["step_index"] = int(rawIdx) + 1
		}
		rewritten, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(rewritten)
		out.WriteByte('\n')
	}
	if err := os.WriteFile(transcriptPath, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxedNativeChildResolvedViaHandOutFallback(t *testing.T) {
	type (
		item        struct{ Key string }
		ans         struct{ OK bool }
		seatStep    struct{}
		seatOK      struct{}
		seatStopped struct{}
		mapStep     struct{}
		rootOK      struct{}
		rootStopped struct{}
	)
	mkDef := func(name string, keys ...string) *Def {
		child := New(name + "-seat")
		a := NewAgent[seatStep, ans](child).Labels("worker")
		okTerm := NewTerminal[seatOK](child, Success)
		Yield(okTerm, func(Ctx) ans { return ans{OK: true} })
		stopTerm := NewTerminal[seatStopped](child, Stopped)
		a.Spec(PromptText("do work"), Retry[seatStep](Const(1), a.To(stopTerm, "exhausted")).NoRecovery())
		toOK := a.To(okTerm, "ok")
		a.Route(func(ans, Ctx) Edge[seatStep] { return toOK }, toOK)

		var items []item
		for _, k := range keys {
			items = append(items, item{Key: k})
		}
		root := New(name).Labels("suite")
		m := NewMap[mapStep, item, string, ans](root, FromValues(items...), func(i item) string { return i.Key }, Typed[item, ans](child)).Labels("batch")
		done := NewTerminal[rootOK](root, Success)
		stopped := NewTerminal[rootStopped](root, Stopped)
		root.OnFailure(Blocked, stopped)
		m.Join(AllSettled(), m.To(done, "done"), m.To(stopped, "partial"))
		return root
	}

	const coordID = "11111111-2222-4333-8444-555555555555"
	// Sandboxed agy child: cannot read <root>/brain/<parent>, so agyCaller returns IsUnknown
	// with empty Session, Agent, and Root.
	sandboxCaller := harness.Caller{Harness: "agy", FromEnv: true}

	t.Run("case_a_live_resolve_before_done", func(t *testing.T) {
		d := mkDef("sandbox-live-agy", "k1")
		stateDir := t.TempDir()
		tr := agytest.New(t)
		tStart := time.Now().UTC().Truncate(time.Second)
		tr.Coordinator(coordID, tStart.Add(-10*time.Second))

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "agy",
			RunID:     "sb-case-a",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "agy", Session: coordID, Root: tr.Root}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		childID := "aaaaaaaa-0000-4000-8000-000000000001"
		tr.Start(agytest.Launch{Coordinator: coordID, Child: childID, Brief: ins[0].Brief, At: time.Now().UTC()})
		prependLeadingSystemSDKInTest(t, tr.Transcript(childID), time.Now().UTC())

		if _, err := e.PromptFetchAs(run, "", ins[0].Claim, sandboxCaller); err != nil {
			t.Fatal(err)
		}
		// Coordinator calls next while child is still live -> resolveChildren backfills identity.
		if _, err := e.HandOutAs(run, 0, co); err != nil {
			t.Fatal(err)
		}
		tr.Respond(childID, time.Now().UTC(), "gemini-3.1-pro", 1000, 150, "done")

		e.opts.childClaim = ins[0].Claim
		e.opts.caller = sandboxCaller
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		e.opts.childClaim = ""
		e.opts.caller = harness.Caller{}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := findUnitRow(rep, ins[0].Name)
		if !ok || row.SessionID != childID || row.TotalTokens != 1150 || row.UsageUnavailable {
			t.Fatalf("Case A row = %+v (ok=%v), want SessionID=%s TotalTokens=1150 UsageUnavailable=false", row, ok, childID)
		}
	})

	t.Run("case_b_fast_child_done_before_next_harvested_in_drive", func(t *testing.T) {
		d := mkDef("sandbox-fast-agy", "k1", "k2")
		stateDir := t.TempDir()
		tr := agytest.New(t)
		tStart := time.Now().UTC().Truncate(time.Second)
		tr.Coordinator(coordID, tStart.Add(-10*time.Second))

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "agy",
			RunID:     "sb-case-b",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "agy", Session: coordID, Root: tr.Root}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs 1 = %v, %v", ins, err)
		}
		child1 := "aaaaaaaa-0000-4000-8000-000000000011"
		tr.Start(agytest.Launch{Coordinator: coordID, Child: child1, Brief: ins[0].Brief, At: time.Now().UTC()})
		prependLeadingSystemSDKInTest(t, tr.Transcript(child1), time.Now().UTC())
		tr.Respond(child1, time.Now().UTC(), "gemini-3.1-pro", 2000, 250, "done")

		// Fast child claims AND calls Done inside sandbox before coordinator runs HandOutAs again.
		// Simulate sandbox hiding <root>/brain/<coordID> during child's PromptFetch and Done!
		hiddenCoordDir := filepath.Join(tr.Root, "brain", coordID+"-hidden")
		realCoordDir := filepath.Join(tr.Root, "brain", coordID)
		if err := os.Rename(realCoordDir, hiddenCoordDir); err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptFetchAs(run, "", ins[0].Claim, sandboxCaller); err != nil {
			t.Fatal(err)
		}
		e.opts.childClaim = ins[0].Claim
		e.opts.caller = sandboxCaller
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		e.opts.childClaim = ""
		e.opts.caller = harness.Caller{}
		if err := os.Rename(hiddenCoordDir, realCoordDir); err != nil {
			t.Fatal(err)
		}

		// Coordinator runs next -> driveOnce() runs harvestEndedNativeUsage() and emits late MetadataAttached.
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs #2 = %v, %v", ins2, err)
		}

		// Verify SQLite usage_units already reflects resolved session_id and tokens for ins[0].
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var sessID string
		var totTok int64
		var unavail int
		if err := db.QueryRow(`SELECT session_id, total_tokens, usage_unavailable FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(run), ins[0].Name).Scan(&sessID, &totTok, &unavail); err != nil {
			t.Fatalf("query usage_units: %v", err)
		}
		if sessID != child1 || totTok != 2250 || unavail != 0 {
			t.Fatalf("Case B SQLite usage_units = (session=%q, tokens=%d, unavail=%d), want (%q, 2250, 0)", sessID, totTok, unavail, child1)
		}
	})

	t.Run("case_c_retroactive_ended_run_usage_and_missing_transcript_graceful", func(t *testing.T) {
		d := mkDef("sandbox-retro-agy", "k1", "k2")
		stateDir := t.TempDir()
		ws := t.TempDir()
		tr := agytest.New(t)
		tStart := time.Now().UTC().Truncate(time.Second)
		tr.Coordinator(coordID, tStart.Add(-10*time.Second))

		e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "agy",
			RunID:     "sb-case-c",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "agy", Session: coordID, Root: tr.Root}
		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs 2 = %v, %v", ins, err)
		}
		c1 := "aaaaaaaa-0000-4000-8000-000000000021"
		c2 := "aaaaaaaa-0000-4000-8000-000000000022"
		tr.StartAll(coordID, time.Now().UTC(),
			agytest.Launch{Coordinator: coordID, Child: c1, Brief: ins[0].Brief, At: time.Now().UTC()},
			agytest.Launch{Coordinator: coordID, Child: c2, Brief: ins[1].Brief, At: time.Now().UTC()},
		)
		for i, cid := range []string{c1, c2} {
			prependLeadingSystemSDKInTest(t, tr.Transcript(cid), time.Now().UTC())
			tr.Respond(cid, time.Now().UTC(), "gemini-3.1-pro", 1500+i*100, 120, "done")
		}

		// Both children finish inside sandbox while <root>/brain/<coordID> is hidden ->
		// run ends with ZERO MetadataAttached records and usage_complete=1 in store_meta!
		hiddenCoordDir := filepath.Join(tr.Root, "brain", coordID+"-hidden")
		realCoordDir := filepath.Join(tr.Root, "brain", coordID)
		if err := os.Rename(realCoordDir, hiddenCoordDir); err != nil {
			t.Fatal(err)
		}
		for _, in := range ins {
			if _, err := e.PromptFetchAs(run, "", in.Claim, sandboxCaller); err != nil {
				t.Fatal(err)
			}
			e.opts.childClaim = in.Claim
			e.opts.caller = sandboxCaller
			if _, err := e.Done(run, in.Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}
		}
		e.opts.childClaim = ""
		e.opts.caller = harness.Caller{}
		if err := os.Rename(hiddenCoordDir, realCoordDir); err != nil {
			t.Fatal(err)
		}

		// Delete c2's transcript after launch to verify graceful fallback (usage_unavailable=1)
		// when a child transcript is missing, while c1 resolves completely!
		if err := os.Remove(tr.Transcript(c2)); err != nil {
			t.Fatal(err)
		}

		// Simulate a pre-v13 cache entry in store_meta (cache_schema_version = 12) so we also
		// prove bumping sqliteCacheVersion to 13 triggers a clean refold of endedUnits!
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = 12 WHERE id = 1`); err != nil {
			t.Fatal(err)
		}
		var beforeEventCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&beforeEventCount); err != nil {
			t.Fatal(err)
		}

		eFresh := NewEngine(FileJournal(stateDir), nil, EngineOptions{
			Defs:      []*Def{d},
			StateRoot: stateDir,
			Workspace: ws,
		}).(*Engine)
		rep, err := eFresh.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r1, ok1 := findUnitRow(rep, ins[0].Name)
		if !ok1 || r1.SessionID != c1 || r1.TotalTokens != 1620 || r1.UsageUnavailable {
			t.Fatalf("Case C unit 1 = %+v (ok=%v), want SessionID=%s TotalTokens=1620 UsageUnavailable=false", r1, ok1, c1)
		}
		r2, ok2 := findUnitRow(rep, ins[1].Name)
		if !ok2 || !r2.UsageUnavailable || r2.TotalTokens != 0 {
			t.Fatalf("Case C missing-transcript unit 2 = %+v (ok=%v), want UsageUnavailable=true TotalTokens=0", r2, ok2)
		}

		// Verify SQLite usage_units materialized c1's resolved session_id & tokens without mutating events!
		var afterEventCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&afterEventCount); err != nil {
			t.Fatal(err)
		}
		if afterEventCount != beforeEventCount {
			t.Fatalf("read-only Usage mutated events count: %d -> %d", beforeEventCount, afterEventCount)
		}
		var sess1 string
		var tok1 int64
		var unavail1 int
		if err := db.QueryRow(`SELECT session_id, total_tokens, usage_unavailable FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(run), ins[0].Name).Scan(&sess1, &tok1, &unavail1); err != nil {
			t.Fatal(err)
		}
		if sess1 != c1 || tok1 != 1620 || unavail1 != 0 {
			t.Fatalf("Case C SQLite usage_units[0] = (%q, %d, %d), want (%q, 1620, 0)", sess1, tok1, unavail1, c1)
		}
		var unavail2 int
		if err := db.QueryRow(`SELECT usage_unavailable FROM usage_units WHERE run_id = ? AND unit_name = ?`, string(run), ins[1].Name).Scan(&unavail2); err != nil {
			t.Fatal(err)
		}
		if unavail2 != 1 {
			t.Fatalf("Case C SQLite usage_units[1] usage_unavailable = %d, want 1", unavail2)
		}
		_ = fmt.Sprint(rep.Total.TotalTokens)
	})
}
