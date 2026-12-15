package wf

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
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
