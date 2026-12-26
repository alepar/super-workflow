package wf

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func TestUsageBoundHeadlessArgvInvariants(t *testing.T) {
	t.Parallel()

	if got := boundHeadlessArgv(nil); got != nil {
		t.Fatalf("boundHeadlessArgv(nil) = %#v, want nil", got)
	}
	if got := boundHeadlessArgv([]string{}); got != nil {
		t.Fatalf("boundHeadlessArgv([]string{}) = %#v, want nil (never non-nil empty slice)", got)
	}

	// Defensive copy: mutating caller's argv does not affect stored slice.
	src := []string{"/usr/bin/codex", "exec", "--json"}
	cp := boundHeadlessArgv(src)
	src[0] = "/mutated"
	if !slices.Equal(cp, []string{"/usr/bin/codex", "exec", "--json"}) {
		t.Fatalf("boundHeadlessArgv aliased input: got %v", cp)
	}

	// Oversized arg truncated on a valid UTF-8 boundary with "..." suffix.
	// Place a 4-byte emoji (😀) right across byte 4093 (maxJournalArgvElemBytes - 3).
	prefix := strings.Repeat("a", maxJournalArgvElemBytes-5) + "😀" + strings.Repeat("b", 100)
	gotUTF8 := boundHeadlessArgv([]string{"/bin/cli", prefix})
	if len(gotUTF8) != 2 {
		t.Fatalf("len(gotUTF8) = %d, want 2", len(gotUTF8))
	}
	if !utf8.ValidString(gotUTF8[1]) {
		t.Fatalf("truncated UTF-8 arg is invalid UTF-8")
	}
	if len(gotUTF8[1]) > maxJournalArgvElemBytes || !strings.HasSuffix(gotUTF8[1], "...") {
		t.Fatalf("truncated arg len=%d suffix=%q", len(gotUTF8[1]), gotUTF8[1][len(gotUTF8[1])-6:])
	}
	if strings.ContainsRune(gotUTF8[1], '😀') {
		t.Fatalf("split 4-byte rune was not excluded at boundary")
	}

	// Oversized arg count capped at maxJournalArgvArgs + summary element.
	many := make([]string, maxJournalArgvArgs+19)
	for i := range many {
		many[i] = "x"
	}
	gotMany := boundHeadlessArgv(many)
	if len(gotMany) != maxJournalArgvArgs+1 || gotMany[len(gotMany)-1] != "...(+19 args)" {
		t.Fatalf("oversized count = len %d, last %q", len(gotMany), gotMany[len(gotMany)-1])
	}

	// Total byte budget cap across elements.
	chunk := strings.Repeat("z", 4000)
	gotBudget := boundHeadlessArgv([]string{chunk, chunk, chunk, chunk, chunk, chunk})
	if len(gotBudget) != 5 || gotBudget[4] != "...(+2 args)" {
		t.Fatalf("oversized total bytes = len %d, last %q", len(gotBudget), gotBudget[len(gotBudget)-1])
	}
}

func TestUsageHeadlessArgvJournalingSeedAndRelocation(t *testing.T) {
	type (
		scoutS  struct{}
		fanMapS struct{}
		revS    struct{}
		doneS   struct{}
		stopS   struct{}
		outT    struct {
			Summary string `json:"summary"`
		}
	)

	revDef := New("argv-rev-child").Labels("review")
	rev := NewAgent[revS, outT](revDef).Labels("reviewer")
	revDone := NewTerminal[doneS](revDef, Success)
	revStop := NewTerminal[stopS](revDef, Stopped)
	revDef.OnFailure(Blocked, revStop)
	revDef.OnFailure(Unavailable, revStop)
	rev.Spec(PromptText("review"), Retry[revS](Const(1), rev.To(revStop, "x")))
	rev.Dispatch(ModelTier(TierStandard), Effort("medium"), OnFamily(FamilyNamed("claude")))
	rev.Then(rev.To(revDone, "ok"))
	Yield(revDone, func(Ctx) outT { return outT{Summary: "ok"} })
	Yield(revStop, func(Ctx) outT { return outT{} })

	root := New("argv-seed-root").Labels("pipe")
	scout := NewAgent[scoutS, outT](root).Labels("scout")
	fan := NewMap[fanMapS](root, FromValues("a", "b", "c"), func(s string) string { return s }, Typed[string, outT](revDef)).Labels("fan")
	rootDone := NewTerminal[doneS](root, Success)
	rootStop := NewTerminal[stopS](root, Stopped)
	root.OnFailure(Blocked, rootStop)
	root.OnFailure(Unavailable, rootStop)

	scout.Spec(PromptText("scout"), Retry[scoutS](Const(1), scout.To(rootStop, "x")))
	scout.Dispatch(ModelTier(TierTop), Effort("high"), OnFamily(FamilyNamed("claude")))
	scout.Then(scout.To(fan, "fan"))

	fan.Dispatch(ForkFrom(scout))
	fan.Join(AllSettled(), fan.To(rootDone, "done"), fan.To(rootStop, "fail"))

	stateDir := t.TempDir()
	wsDir := t.TempDir()
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	// Fake claude executable supporting --version and subscription check if invoked.
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '2.1.76 (Claude Code)'; exit 0; fi\necho '{\"loggedIn\":true,\"subscriptionType\":\"max\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	seedGuard := `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
	seedInit := `{"type":"system","subtype":"init","session_id":"s-bridge","permissionMode":"dontAsk","model":"claude-sonnet-4-6"}` + "\n"
	seedTurn := seedInit +
		`{"type":"assistant","message":{"id":"b1","model":"claude-sonnet-4-6","content":[{"type":"text","text":"READY"}],"usage":{"input_tokens":50,"cache_creation_input_tokens":300,"cache_read_input_tokens":1000,"output_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":100}}}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"total_cost_usd":0.06,"usage":{"input_tokens":50,"cache_creation_input_tokens":300,"cache_read_input_tokens":1000,"output_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":100}}}` + "\n"
	seedStream := seedGuard + seedTurn + seedTurn

	var startedArgvs [][]string
	proc := &argvCaptureProc{
		onStart: func(idx int, argv []string, outFile string) {
			startedArgvs = append(startedArgvs, slices.Clone(argv))
			switch idx {
			case 1:
				// Scout (opus, high)
				s := `{"type":"system","subtype":"init","session_id":"s-scout","model":"claude-opus-4-6"}` + "\n" +
					`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"total_cost_usd":0.04,"usage":{"input_tokens":100,"cache_creation_input_tokens":1200,"cache_read_input_tokens":0,"output_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":800,"ephemeral_1h_input_tokens":400}}}` + "\n"
				_ = os.WriteFile(outFile, []byte(s), 0o600)
			case 2:
				// Cross-model/effort bridge seed (sonnet, medium)
				_ = os.WriteFile(outFile, []byte(seedStream), 0o600)
			default:
				// Reviewer children forked from bridge seed
				s := `{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}` + "\n" +
					`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"total_cost_usd":0.09,"usage":{"input_tokens":30,"cache_creation_input_tokens":60,"cache_read_input_tokens":1300,"output_tokens":25,"cache_creation":{"ephemeral_5m_input_tokens":60,"ephemeral_1h_input_tokens":0}}}` + "\n"
				_ = os.WriteFile(outFile, []byte(s), 0o600)
			}
		},
	}

	mkEngine := func(j Journal) *Engine {
		eng := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:            []*Def{root, revDef},
			RunID:           "r-argv-seed",
			StateRoot:       stateDir,
			Workspace:       wsDir,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
			RunDir: func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*Engine)
		eng.skipForkSessionVerify = true
		return eng
	}

	j1 := FileJournal(stateDir)
	e := mkEngine(j1)
	run, err := e.Run(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	drv := &RunDriver{
		Run:         run,
		Coordinator: Coordinator{Harness: "codex", Session: "coord-1"},
		Environ:     []string{"PATH=" + binDir, "SECRET_API_TOKEN=do-not-journal"},
		SingleShot:  true,
		ForkMin:     3,
		Out:         &bytes.Buffer{},
	}
	if _, err := drv.Step(e); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, "scoutS#1", Submission{Output: json.RawMessage(`{"summary":"explored"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := drv.Step(e); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b", "c"} {
		if _, err := e.Done(run, "fanMapS/"+k+"/revS#1", Submission{Output: json.RawMessage(`{"summary":"lgtm"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	e.DrainEndedHeadless(run, time.Second)

	// Inspect journaled HeadlessStartedData and HeadlessSeedData records.
	recs, err := e.readRecords(run)
	if err != nil {
		t.Fatal(err)
	}
	var pendingCount, startedCount, seedReservedCount, seedFinalCount int
	for _, rec := range recs {
		switch rec.Kind {
		case JournalHeadlessStarted:
			var hs HeadlessStartedData
			if err := json.Unmarshal(rec.Data, &hs); err != nil {
				t.Fatal(err)
			}
			if hs.Pid == 0 {
				pendingCount++
				if hs.Argv != nil {
					t.Fatalf("pending Pid==0 HeadlessStartedData.Argv = %v, want nil", hs.Argv)
				}
				if bytes.Contains(rec.Data, []byte(`"argv"`)) {
					t.Fatalf("pending Pid==0 record did not omit argv: %s", rec.Data)
				}
			} else {
				startedCount++
				if len(hs.Argv) == 0 || hs.Argv[0] != "claude" {
					t.Fatalf("started HeadlessStartedData.Argv = %v, want claude at argv[0]", hs.Argv)
				}
				for _, a := range hs.Argv {
					if strings.Contains(a, "do-not-journal") || strings.Contains(a, "SECRET_API_TOKEN") {
						t.Fatalf("HeadlessStartedData.Argv leaked env secret: %v", hs.Argv)
					}
				}
			}
		case JournalHeadlessSeeded:
			var sd HeadlessSeedData
			if err := json.Unmarshal(rec.Data, &sd); err != nil {
				t.Fatal(err)
			}
			if len(sd.Argv) == 0 || sd.Argv[0] != fakeClaude {
				t.Fatalf("HeadlessSeedData(Reserved=%v).Argv = %v, want pinned %s", sd.Reserved, sd.Argv, fakeClaude)
			}
			if sd.Reserved {
				seedReservedCount++
			} else {
				seedFinalCount++
			}
		}
	}
	if pendingCount != 4 || startedCount != 4 || seedReservedCount != 1 || seedFinalCount != 1 {
		t.Fatalf("record counts: pending=%d started=%d seedRes=%d seedFin=%d, want 4,4,1,1",
			pendingCount, startedCount, seedReservedCount, seedFinalCount)
	}

	// Verify CheckJournalRelocation succeeds with paths inside HeadlessStartedData.Argv and HeadlessSeedData.Argv.
	if err := CheckJournalRelocation(recs, PathRoots{Workspace: wsDir, State: stateDir}); err != nil {
		t.Fatalf("CheckJournalRelocation failed on journal with Argv: %v", err)
	}

	// Reload from fresh SQLite state_cache (exercises foldcheck DeepEqual on Argv + new usage fields).
	e2 := mkEngine(FileJournal(stateDir))
	rep, err := e2.Usage(run)
	if err != nil {
		t.Fatal(err)
	}

	// Verify Effort, Attempt, SessionID, CacheWrite5mTokens, CacheWrite1hTokens on Scout, Seed, Reviewers, ByLabel, Total, RenderUsage, and SQLite.
	scoutRow, ok := hdFindUnitRow(rep, "scoutS#1")
	if !ok || scoutRow.Effort != "high" || scoutRow.Attempt != 1 || scoutRow.SessionID == "" ||
		scoutRow.CacheWrite5mTokens != 800 || scoutRow.CacheWrite1hTokens != 400 {
		t.Fatalf("scoutRow = %+v", scoutRow)
	}
	var seedRow UnitUsageRow
	var foundSeed bool
	for _, r := range rep.Units {
		if strings.HasPrefix(r.UnitName, "seed:") {
			seedRow, foundSeed = r, true
			break
		}
	}
	if !foundSeed || seedRow.Effort != "medium" || seedRow.Attempt != 0 || seedRow.SessionID == "" ||
		"seed:"+seedRow.SessionID != seedRow.UnitName ||
		seedRow.CacheWrite5mTokens != 400 || seedRow.CacheWrite1hTokens != 200 {
		t.Fatalf("seedRow = %+v (found=%v)", seedRow, foundSeed)
	}
	revRow, ok := hdFindUnitRow(rep, "fanMapS/a/revS#1")
	if !ok || revRow.Effort != "medium" || revRow.Attempt != 1 || revRow.SessionID == "" ||
		revRow.CacheWrite5mTokens != 60 || revRow.CacheWrite1hTokens != 0 {
		t.Fatalf("revRow = %+v", revRow)
	}
	// Total 5m = 800 + 400 + 3*60 = 1380; Total 1h = 400 + 200 + 0 = 600.
	if rep.Total.CacheWrite5mTokens != 1380 || rep.Total.CacheWrite1hTokens != 600 {
		t.Fatalf("rep.Total TTL = (5m=%d, 1h=%d), want (1380, 600)", rep.Total.CacheWrite5mTokens, rep.Total.CacheWrite1hTokens)
	}
	rendered := RenderUsage(rep)
	if !strings.Contains(rendered, "Cache write TTL: 5m 1,380, 1h 600\n") {
		t.Fatalf("RenderUsage missing TTL footer:\n%s", rendered)
	}

	// Verify SQLite usage_units and usage_by_label columns match directly.
	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	if err := withSQLiteReadOnly(dbPath, func(db *sql.DB) error {
		var eff, sess string
		var att int
		var cw5m, cw1h int64
		if err := db.QueryRow(`SELECT effort, attempt, session_id, cache_write_5m_tokens, cache_write_1h_tokens FROM usage_units WHERE run_id = ? AND unit_name = 'scoutS#1'`, string(run)).
			Scan(&eff, &att, &sess, &cw5m, &cw1h); err != nil {
			return err
		}
		if eff != "high" || att != 1 || sess != scoutRow.SessionID || cw5m != 800 || cw1h != 400 {
			t.Fatalf("SQLite scoutS#1 = (%q, %d, %q, %d, %d)", eff, att, sess, cw5m, cw1h)
		}
		var tot5m, tot1h int64
		if err := db.QueryRow(`SELECT cache_write_5m_tokens, cache_write_1h_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).
			Scan(&tot5m, &tot1h); err != nil {
			return err
		}
		if tot5m != 1380 || tot1h != 600 {
			t.Fatalf("SQLite TOTAL TTL = (%d, %d), want (1380, 600)", tot5m, tot1h)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Also verify custom --headless-cmd HeadlessStartedData.Argv journaling.
	t.Run("custom_headless_cmd_argv", func(t *testing.T) {
		type (
			workS struct{}
			doneS struct{}
			stopS struct{}
			ans   struct{ OK bool }
		)
		cd := New("custom-argv")
		w := NewAgent[workS, ans](cd)
		dn := NewTerminal[doneS](cd, Success)
		st := NewTerminal[stopS](cd, Stopped)
		cd.OnFailure(Blocked, st)
		cd.OnFailure(Unavailable, st)
		w.Spec(PromptText("w"), Retry[workS](Const(1), w.To(st, "x")))
		w.Dispatch(OnFamily(FamilyNamed("codex")))
		w.Then(w.To(dn, "ok"))

		cState := t.TempDir()
		cWS := t.TempDir()
		cProc := newHDMockProc()
		ce := NewEngine(FileJournal(cState), NewAdapters(), EngineOptions{
			Defs:            []*Def{cd},
			RunID:           "r-custom-argv",
			StateRoot:       cState,
			Workspace:       cWS,
			Harness:         "claude",
			HeadlessProcess: cProc,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
			Headless: &HeadlessConfig{
				Cmd: map[string][]string{"codex": {"/opt/custom/my-codex", "--unit", "{unit}", "--run", "{run}"}},
			},
			RunDir: func(r RunID) string { return filepath.Join(cState, "runs", string(r)) },
		}).(*Engine)
		cRun, err := ce.Run(cd, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "c-custom", Program: true}
		ins, err := ce.HandOutAs(cRun, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := ce.SpawnWith(cRun, ins[0].Claim, co, nil, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		cRecs, err := ce.readRecords(cRun)
		if err != nil {
			t.Fatal(err)
		}
		var gotCustomArgv []string
		for _, rec := range cRecs {
			if rec.Kind == JournalHeadlessStarted {
				var hs HeadlessStartedData
				if err := json.Unmarshal(rec.Data, &hs); err != nil {
					t.Fatal(err)
				}
				if hs.Pid > 0 {
					gotCustomArgv = hs.Argv
				}
			}
		}
		wantCustom := []string{"/opt/custom/my-codex", "--unit", ins[0].Name, "--run", string(cRun)}
		if !slices.Equal(gotCustomArgv, wantCustom) {
			t.Fatalf("custom HeadlessStartedData.Argv = %v, want %v", gotCustomArgv, wantCustom)
		}

		// Also verify SubscriptionOnly pins verified absolute binary path at argv[0] for Codex.
		subBin := t.TempDir()
		fakeCodex := filepath.Join(subBin, "codex")
		if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\necho 'Logged in using ChatGPT'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		se := NewEngine(FileJournal(cState), NewAdapters(), EngineOptions{
			Defs:            []*Def{cd},
			RunID:           "r-sub-pin-argv",
			StateRoot:       cState,
			Workspace:       cWS,
			Harness:         "claude",
			Headless:        &HeadlessConfig{SubscriptionOnly: true},
			HeadlessProcess: cProc,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
			RunDir: func(r RunID) string { return filepath.Join(cState, "runs", string(r)) },
		}).(*Engine)
		sRun, err := se.Run(cd, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sIns, err := se.HandOutAs(sRun, 1, co)
		if err != nil || len(sIns) != 1 {
			t.Fatalf("HandOutAs sub = %v, %v", sIns, err)
		}
		if _, err := se.SpawnWith(sRun, sIns[0].Claim, co, []string{"PATH=" + subBin}, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		sRecs, err := se.readRecords(sRun)
		if err != nil {
			t.Fatal(err)
		}
		var pinnedArgv []string
		for _, rec := range sRecs {
			if rec.Kind == JournalHeadlessStarted {
				var hs HeadlessStartedData
				if err := json.Unmarshal(rec.Data, &hs); err != nil {
					t.Fatal(err)
				}
				if hs.Pid > 0 {
					pinnedArgv = hs.Argv
				}
			}
		}
		if len(pinnedArgv) == 0 || pinnedArgv[0] != fakeCodex {
			t.Fatalf("SubscriptionOnly pinned Argv = %v, want argv[0]=%s", pinnedArgv, fakeCodex)
		}
	})
}

type argvCaptureProc struct {
	count   int
	onStart func(idx int, argv []string, outFile string)
}

func (p *argvCaptureProc) Start(argv, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.count++
	if p.onStart != nil {
		p.onStart(p.count, argv, outFile)
	}
	return 8000 + p.count, uint64(8000 + p.count), nil
}

func (*argvCaptureProc) State(HeadlessStartedData) HeadlessState { return HeadlessExited }
func (*argvCaptureProc) Stop(HeadlessStartedData) error          { return nil }
func (*argvCaptureProc) Sandboxed() string                       { return "" }

func TestUsageHeadlessSessionIDAcrossFailedLostWithdrawnHeldAndAgy(t *testing.T) {
	codexStream := func(threadID string, inTok, outTok int64) string {
		var b strings.Builder
		if threadID != "" {
			b.WriteString(`{"type":"thread.started","thread_id":"` + threadID + `"}` + "\n")
		}
		b.WriteString(`{"type":"turn.started"}` + "\n")
		if inTok > 0 || outTok > 0 {
			b.WriteString(`{"type":"turn.completed","usage":{"input_tokens":` + strconvItoa(inTok) + `,"cached_input_tokens":0,"output_tokens":` + strconvItoa(outTok) + `}}` + "\n")
		}
		return b.String()
	}

	t.Run("codex wf failed transient, approval hold, blocked, rejected no-op, and attempt 1->2", func(t *testing.T) {
		type (
			workS struct{}
			fbS   struct{}
			doneS struct{}
			stopS struct{}
			ans   struct{ OK bool }
		)
		d := New("cx-failed-sess").Labels("suite")
		w := NewAgent[workS, ans](d).Labels("work")
		fb := NewAgent[fbS, ans](d).Labels("fallback")
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Unavailable, stopped)

		toDone := w.To(done, "ok")
		toFB := w.To(fb, "blocked-route")
		w.Spec(PromptText("work"), Retry[workS](Const(3), w.To(stopped, "exhausted")).OnClass(Blocked, toFB))
		w.Route(func(ans, Ctx) Edge[workS] { return toDone }, toDone)
		w.Dispatch(Effort("high"), OnFamily(FamilyNamed("codex")))

		fbDone := fb.To(done, "fb-ok")
		fb.Spec(PromptText("fb"), Retry[fbS](Const(1), fb.To(stopped, "fb-stop")).OnClass(Blocked, fb.To(stopped, "fb-blk")))
		fb.Route(func(ans, Ctx) Edge[fbS] { return fbDone }, fbDone)
		fb.Dispatch(ModelTier(TierLight), Effort("low"), OnFamily(FamilyNamed("agy")))

		stateDir := t.TempDir()
		wsDir := t.TempDir()
		p := newHDMockProc()
		mkEngine := func(caller harness.Caller, claim string) *Engine {
			e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           "r-cx-fail",
				StateRoot:       stateDir,
				Workspace:       wsDir,
				Harness:         "claude",
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)
			e.opts.caller = caller
			e.opts.childClaim = claim
			return e
		}

		eCoord := mkEngine(harness.Caller{}, "")
		run, err := eCoord.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-s", Program: true}

		// Attempt 1: spawned on Codex; child calls wf failed (FailTransient) with CODEX_THREAD_ID in env.
		ins1, err := eCoord.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
		}
		sp1, err := eCoord.SpawnWith(run, ins1[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(p.outPath(sp1.Pid), []byte(codexStream("019c-attempt-1", 200, 40)), 0o600)
		p.setState(sp1.Pid, HeadlessExited, nil)

		// Library Engine.Fail with bad token and FromEnv=true must reject without emitting metadata_attached.
		eBadChild := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-should-not-attach", Is: harness.IsChild, FromEnv: true}, ins1[0].Claim)
		if res, _ := eBadChild.Fail(run, "bogus-token", "nope"); res.Class != Rejected {
			t.Fatalf("Fail(bogus-token) = %+v, want Rejected", res)
		}

		eChild1 := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-attempt-1", Is: harness.IsChild, FromEnv: true}, ins1[0].Claim)
		if _, err := eChild1.FailedAs(run, ins1[0].Name, "flaky network", FailTransient); err != nil {
			t.Fatal(err)
		}

		// Attempt 2: child calls wf failed --class approval -> UnitHeld, then released via Retry, then Attempt 3 calls FailBlocked -> routes to Agy fallback!
		ins2, err := eCoord.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
		}
		sp2, err := eCoord.SpawnWith(run, ins2[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(p.outPath(sp2.Pid), []byte(codexStream("019c-attempt-2-held", 150, 30)), 0o600)
		p.setState(sp2.Pid, HeadlessExited, nil)

		eChild2 := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-attempt-2-held", Is: harness.IsChild, FromEnv: true}, ins2[0].Claim)
		if _, err := eChild2.FailedAs(run, ins2[0].Name, "git push origin main", FailApproval); err != nil {
			t.Fatal(err)
		}

		// Check usage while held: workS#2 has effort="high", attempt=2, sessionId="019c-attempt-2-held".
		repHeld, err := eCoord.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row1, ok := hdFindUnitRow(repHeld, "workS#1")
		if !ok || row1.SessionID != "019c-attempt-1" || row1.Effort != "high" || row1.Attempt != 1 {
			t.Fatalf("workS#1 row = %+v", row1)
		}
		row2Held, ok := hdFindUnitRow(repHeld, "workS#2")
		if !ok || row2Held.SessionID != "019c-attempt-2-held" || row2Held.Effort != "high" || row2Held.Attempt != 2 {
			t.Fatalf("workS#2 held row = %+v", row2Held)
		}

		// Release hold (does not spend retry, so next hand-out is still Attempt 2: workS#3 with Attempt == 2), then FailBlocked.
		stHeld, err := eCoord.Status(run)
		if err != nil || len(stHeld.Held) != 1 {
			t.Fatalf("Status held = %+v, %v", stHeld, err)
		}
		if err := eCoord.ReleaseApproval(run, "", stHeld.Held[0].ApprovalHold); err != nil {
			t.Fatal(err)
		}
		ins3, err := eCoord.HandOutAs(run, 1, co)
		if err != nil || len(ins3) != 1 {
			t.Fatalf("HandOutAs 3 = %v, %v", ins3, err)
		}
		sp3, err := eCoord.SpawnWith(run, ins3[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(p.outPath(sp3.Pid), []byte(codexStream("019c-attempt-2b-blocked", 180, 20)), 0o600)
		p.setState(sp3.Pid, HeadlessExited, nil)

		eChild3 := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-attempt-2b-blocked", Is: harness.IsChild, FromEnv: true}, ins3[0].Claim)
		if _, err := eChild3.FailedAs(run, ins3[0].Name, "missing credentials", FailBlocked); err != nil {
			t.Fatal(err)
		}
		if err := eCoord.Recover(run, ins3[0].Name, RecoveryGiveUp); err != nil {
			t.Fatal(err)
		}

		// Fallback state runs on Agy headless stream (no env Agent needed when harvested from init.conversation_id!).
		insFB, err := eCoord.HandOutAs(run, 1, co)
		if err != nil || len(insFB) != 1 || insFB[0].Claim == "" {
			t.Fatalf("HandOutAs fb = %+v, %v", insFB, err)
		}
		spFB, err := eCoord.SpawnWith(run, insFB[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		agyStream := `{"event":"init","init":{"conversation_id":"agy-conv-99","model":"gemini-4-hydrogen-low","permission_mode":"auto"}}` + "\n" +
			`{"event":"result","result":{"status":"SUCCESS","response":"ok","num_turns":1,"usage":{"input_tokens":90,"output_tokens":15,"thinking_tokens":5,"cache_read_tokens":0,"total_tokens":105}}}` + "\n"
		_ = os.WriteFile(p.outPath(spFB.Pid), []byte(agyStream), 0o600)
		// Call Done via library (no FromEnv) while Agy process is already HeadlessExited so needsSessionHarvest triggers DrainEndedHeadless harvest!
		p.setState(spFB.Pid, HeadlessExited, nil)
		if _, err := eCoord.Done(run, insFB[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		eCoord.DrainEndedHeadless(run, time.Second)

		// Reload fresh engine (foldcheck active) and verify all 4 units in UsageReport and SQLite!
		eReload := mkEngine(harness.Caller{}, "")
		rep, err := eReload.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []struct {
			unit    string
			effort  string
			attempt int
			sess    string
		}{
			{"workS#1", "high", 1, "019c-attempt-1"},
			{"workS#2", "high", 2, "019c-attempt-2-held"},
			{"workS#3", "high", 3, "019c-attempt-2b-blocked"},
			{"fbS#1", "low", 1, "agy-conv-99"},
		} {
			row, ok := hdFindUnitRow(rep, want.unit)
			if !ok || row.Effort != want.effort || row.Attempt != want.attempt || row.SessionID != want.sess {
				t.Fatalf("unit %s = %+v, want effort=%q attempt=%d sess=%q", want.unit, row, want.effort, want.attempt, want.sess)
			}
		}

		// Verify bogus-token never emitted metadata_attached.
		recs, err := eReload.readRecords(run)
		if err != nil {
			t.Fatal(err)
		}
		var sawAgyAttach bool
		for _, rec := range recs {
			if rec.Kind == JournalMetadataAttached {
				var md MetadataAttachedData
				if err := json.Unmarshal(rec.Data, &md); err != nil {
					t.Fatal(err)
				}
				if md.Agent == "019c-should-not-attach" {
					t.Fatalf("rejected Fail emitted metadata_attached: %+v", md)
				}
				if md.Name == "fbS#1" && md.Agent == "agy-conv-99" && md.Resolved {
					sawAgyAttach = true
				}
			}
		}
		if !sawAgyAttach {
			t.Fatalf("expected harvestHeadlessUsage to emit metadata_attached with Agent=agy-conv-99 for fbS#1")
		}
	})

	t.Run("codex AttemptLost (exited-at-loss, running-at-loss, zero-usage crash) and manual Started stays ErrRejected", func(t *testing.T) {
		type (
			workS struct{}
			doneS struct{}
			stopS struct{}
			ans   struct{ OK bool }
		)
		d := New("cx-lost-sess")
		w := NewAgent[workS, ans](d).Labels("work")
		done := NewTerminal[doneS](d, Success)
		stopped := NewTerminal[stopS](d, Stopped)
		d.OnFailure(Blocked, stopped)
		d.OnFailure(Unavailable, stopped)

		toDone := w.To(done, "ok")
		w.Spec(PromptText("work"), Retry[workS](Const(4), w.To(stopped, "exhausted")))
		w.Route(func(ans, Ctx) Edge[workS] { return toDone }, toDone)
		w.Dispatch(Effort("medium"), OnFamily(FamilyNamed("codex")))

		stateDir := t.TempDir()
		p := newHDMockProc()
		mkEngine := func() *Engine {
			return NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{d},
				RunID:           "r-cx-lost",
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         "claude",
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
		co := Coordinator{Harness: "claude", Session: "coord-lost", Program: true}

		// 1. Already exited at loss (loseGoneHeadless -> Recover restart): stream has thread.started + tokens.
		ins1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
		}
		sp1, err := e.SpawnWith(run, ins1[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(p.outPath(sp1.Pid), []byte(codexStream("019c-lost-exited", 300, 60)), 0o600)
		p.setState(sp1.Pid, HeadlessExited, nil)

		// Next cycle sees gone headless and offers recovery; Recover(RecoveryRestart) emits AttemptLost and drives harvestHeadlessUsage!
		if _, err := e.HandOutAs(run, 1, co); err != nil {
			t.Fatal(err)
		}
		if err := e.Recover(run, ins1[0].Name, RecoveryRestart); err != nil {
			t.Fatal(err)
		}

		// Manual Started on AttemptLost unit MUST remain ErrRejected (not in endedUnits!).
		if err := e.Started(run, ins1[0].Name, Claim{Harness: "codex", Agent: "late-manual"}); !errors.Is(err, ErrRejected) {
			t.Fatalf("manual Started on lost unit = %v, want ErrRejected", err)
		}

		// 2. Running at loss (wf stop while running, stream only has thread.started so far -> live sample surfaces sessionID with UsageUnavailable=true, then exits and harvests!).
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
		}
		sp2, err := e.SpawnWith(run, ins2[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		// Keep running across Stop's drain timeout by ignoring Stop initially, with empty file at stop time, then emitting thread.started!
		_ = os.WriteFile(p.outPath(sp2.Pid), nil, 0o600)
		p.setState(sp2.Pid, HeadlessRunning, func() HeadlessState { return HeadlessRunning })
		if err := e.Stop(run, "pause"); err != nil {
			t.Fatal(err)
		}
		// Now stream flushes thread.started while still running -> read-only Usage() must surface sessionID via liveHeadlessSample while keeping UsageUnavailable=true!
		_ = os.WriteFile(p.outPath(sp2.Pid), []byte(`{"type":"thread.started","thread_id":"019c-lost-running"}`+"\n"), 0o600)
		repMid, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		row2Mid, ok := hdFindUnitRow(repMid, ins2[0].Name)
		if !ok || row2Mid.SessionID != "019c-lost-running" || !row2Mid.UsageUnavailable || !row2Mid.Partial {
			t.Fatalf("mid-drain live sample row2 = %+v, want SessionID=019c-lost-running, UsageUnavailable=true, Partial=true", row2Mid)
		}
		// Repeat forced DrainEndedHeadless while sp2 stays stuck in HeadlessRunning:
		// first drain attaches Agent="019c-lost-running" once; second and third forced drains must dedupe and append zero duplicate records!
		e.DrainEndedHeadless(run, 15*time.Millisecond)
		recsAfterDrain1, err := e.readRecords(run)
		if err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, 15*time.Millisecond)
		e.DrainEndedHeadless(run, 15*time.Millisecond)
		recsAfterDrain3, err := e.readRecords(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(recsAfterDrain3) != len(recsAfterDrain1) {
			t.Fatalf("repeat forced DrainEndedHeadless appended duplicate records: len went from %d to %d", len(recsAfterDrain1), len(recsAfterDrain3))
		}
		// Now sp2 flushes turn.completed and exits; Resume + DrainEndedHeadless commits final token usage.
		_ = os.WriteFile(p.outPath(sp2.Pid), []byte(codexStream("019c-lost-running", 220, 45)), 0o600)
		p.setState(sp2.Pid, HeadlessExited, nil)
		if err := e.Resume(run); err != nil {
			t.Fatal(err)
		}

		// 3. Zero-usage crash (no thread.started, empty stream): HeadlessFinal seals immediately on AttemptLost with zero post-retirement State() polls!
		ins3, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins3) != 1 {
			t.Fatalf("HandOutAs 3 = %v, %v", ins3, err)
		}
		sp3, err := e.SpawnWith(run, ins3[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(p.outPath(sp3.Pid), nil, 0o600)
		p.setState(sp3.Pid, HeadlessExited, nil)
		if _, err := e.HandOutAs(run, 1, co); err != nil {
			t.Fatal(err)
		}
		if err := e.Recover(run, ins3[0].Name, RecoveryRestart); err != nil {
			t.Fatal(err)
		}
		p.resetCounts(sp3.Pid)
		e.DrainEndedHeadless(run, time.Second)
		if stateCalls, _, _ := p.counts(sp3.Pid); stateCalls != 0 {
			t.Fatalf("zero-usage crash polled State() %d times after retirement, want 0", stateCalls)
		}

		// Reload fresh engine under foldcheck and verify journal records + UsageReport.
		eReload := mkEngine()
		rep, err := eReload.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r1, ok := hdFindUnitRow(rep, ins1[0].Name)
		if !ok || r1.SessionID != "019c-lost-exited" || r1.Attempt != 1 || r1.Effort != "medium" || r1.TotalTokens != 360 {
			t.Fatalf("lost-exited row = %+v", r1)
		}
		r2, ok := hdFindUnitRow(rep, ins2[0].Name)
		if !ok || r2.SessionID != "019c-lost-running" || r2.Attempt != 2 || r2.Effort != "medium" || r2.TotalTokens != 265 || !r2.Partial {
			t.Fatalf("lost-running row = %+v", r2)
		}
		r3, ok := hdFindUnitRow(rep, ins3[0].Name)
		if !ok || r3.SessionID != "" || !r3.UsageUnavailable || r3.Attempt != 3 {
			t.Fatalf("zero-crash row = %+v", r3)
		}

		// Verify AttemptLostData.UnitUsage.SessionID (immediate finalization on already-exited loss)
		// and single deduplicated MetadataAttachedData.Agent on running-at-loss harvest.
		recs, err := eReload.readRecords(run)
		if err != nil {
			t.Fatal(err)
		}
		var sawLostSnapSess bool
		var lostAttach1Count, lostAttach2AgentCount int
		for _, rec := range recs {
			switch rec.Kind {
			case JournalAttemptLost:
				var al AttemptLostData
				if err := json.Unmarshal(rec.Data, &al); err != nil {
					t.Fatal(err)
				}
				if al.Name == ins1[0].Name && al.UnitUsage != nil && al.UnitUsage.SessionID == "019c-lost-exited" && al.UnitUsage.HeadlessFinal {
					sawLostSnapSess = true
				}
			case JournalMetadataAttached:
				var md MetadataAttachedData
				if err := json.Unmarshal(rec.Data, &md); err != nil {
					t.Fatal(err)
				}
				if md.Name == ins1[0].Name {
					lostAttach1Count++
				}
				if md.Name == ins2[0].Name && md.Agent == "019c-lost-running" && md.Resolved {
					lostAttach2AgentCount++
				}
			}
		}
		if !sawLostSnapSess || lostAttach1Count != 0 || lostAttach2AgentCount != 1 {
			t.Fatalf("lost journal checks: snapSess=%v attach1=%d (want 0) attach2Agent=%d (want 1)", sawLostSnapSess, lostAttach1Count, lostAttach2AgentCount)
		}
	})

	t.Run("quorum early-settled Codex late wf done, late wf failed, and withdrawSettledUnit at RunEnded", func(t *testing.T) {
		type (
			fanS  struct{}
			seatS struct{}
			holdS struct{}
			doneS struct{}
			stopS struct{}
			ans   struct{ OK bool }
		)
		seatDef := New("quorum-seat")
		seat := NewAgent[seatS, ans](seatDef).Labels("seat")
		seatDone := NewTerminal[doneS](seatDef, Success)
		seatStop := NewTerminal[stopS](seatDef, Stopped)
		seatDef.OnFailure(Blocked, seatStop)
		seatDef.OnFailure(Unavailable, seatStop)
		toSeatDone := seat.To(seatDone, "ok")
		seat.Spec(PromptText("seat"), Retry[seatS](Const(1), seat.To(seatStop, "x")))
		seat.Route(func(ans, Ctx) Edge[seatS] { return toSeatDone }, toSeatDone)
		seat.Dispatch(Effort("low"), OnFamily(FamilyNamed("codex")))
		Yield(seatDone, func(Ctx) ans { return ans{OK: true} })
		Yield(seatStop, func(Ctx) ans { return ans{} })

		root := New("quorum-late-sess")
		fan := NewMap[fanS](root, FromValues("s1", "s2", "s3", "s4"), func(s string) string { return s }, Typed[string, ans](seatDef))
		hold := NewAgent[holdS, ans](root).Labels("finisher")
		rootDone := NewTerminal[doneS](root, Success)
		rootStop := NewTerminal[stopS](root, Stopped)
		root.OnFailure(Blocked, rootStop)
		root.OnFailure(Unavailable, rootStop)

		fan.Join(Quorum(1), fan.To(hold, "quorum-met"), fan.To(rootStop, "quorum-fail"))
		toRootDone := hold.To(rootDone, "finish")
		hold.Spec(PromptText("finish"), Retry[holdS](Const(1), hold.To(rootStop, "x")))
		hold.Route(func(ans, Ctx) Edge[holdS] { return toRootDone }, toRootDone)
		hold.Dispatch(Effort("medium"), OnFamily(FamilyNamed("codex")))

		stateDir := t.TempDir()
		p := newHDMockProc()
		mkEngine := func(caller harness.Caller, claim string) *Engine {
			e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
				Defs:            []*Def{root, seatDef},
				RunID:           "r-quorum-sess",
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         "claude",
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
					return HarnessCheckedData{Available: true}
				},
			}).(*Engine)
			e.opts.caller = caller
			e.opts.childClaim = claim
			return e
		}
		e := mkEngine(harness.Caller{}, "")
		run, err := e.Run(root, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-q", Program: true}

		ins, err := e.HandOutAs(run, 4, co)
		if err != nil || len(ins) != 4 {
			t.Fatalf("HandOutAs 4 = %v, %v", ins, err)
		}
		byName := map[string]Instruction{}
		byPid := map[string]int{}
		for i, in := range ins {
			byName[in.Name] = in
			sp, err := e.SpawnWith(run, in.Claim, co, nil, SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatal(err)
			}
			byPid[in.Name] = sp.Pid
			_ = os.WriteFile(p.outPath(sp.Pid), []byte(codexStream("019c-seat-"+strconvItoa(int64(i+1)), 100, 20)), 0o600)
		}

		// s1 finishes first -> meets Quorum(1), transitions root to holdS while s2, s3, s4 stay running as early-settled seats!
		u1 := "fanS/s1/seatS#1"
		p.setState(byPid[u1], HeadlessExited, nil)
		e1 := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-seat-1", Is: harness.IsChild, FromEnv: true}, byName[u1].Claim)
		if _, err := e1.Done(run, u1, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// s2 submits late wf done with CODEX_THREAD_ID in env -> LateVote + metadata_attached!
		u2 := "fanS/s2/seatS#1"
		p.setState(byPid[u2], HeadlessExited, nil)
		e2 := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-seat-2", Is: harness.IsChild, FromEnv: true}, byName[u2].Claim)
		if _, err := e2.Done(run, u2, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// s3 submits late wf failed with CODEX_THREAD_ID in env -> Withdrawn + metadata_attached!
		u3 := "fanS/s3/seatS#1"
		p.setState(byPid[u3], HeadlessExited, nil)
		e3 := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-seat-3", Is: harness.IsChild, FromEnv: true}, byName[u3].Claim)
		if _, err := e3.FailedAs(run, u3, "late transient error", FailTransient); err != nil {
			t.Fatal(err)
		}

		// s4 is still running when holdS finishes the run -> retireRunningHeadless withdraws s4, stops it, and DrainEndedHeadless harvests 019c-seat-4!
		insHold, err := e.HandOutAs(run, 1, co)
		if err != nil || len(insHold) != 1 {
			t.Fatalf("HandOutAs hold = %v, %v", insHold, err)
		}
		spHold, err := e.SpawnWith(run, insHold[0].Claim, co, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(p.outPath(spHold.Pid), []byte(codexStream("019c-finisher", 140, 30)), 0o600)
		p.setState(spHold.Pid, HeadlessExited, nil)
		eHold := mkEngine(harness.Caller{Harness: "codex", Agent: "019c-finisher", Is: harness.IsChild, FromEnv: true}, insHold[0].Claim)
		if _, err := eHold.Done(run, insHold[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, time.Second)

		// Reload under foldcheck and verify all 5 units carry their exact Codex thread_ids!
		eReload := mkEngine(harness.Caller{}, "")
		rep, err := eReload.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []struct {
			unit string
			sess string
		}{
			{"fanS/s1/seatS#1", "019c-seat-1"},
			{"fanS/s2/seatS#1", "019c-seat-2"},
			{"fanS/s3/seatS#1", "019c-seat-3"},
			{"fanS/s4/seatS#1", "019c-seat-4"},
			{"holdS#1", "019c-finisher"},
		} {
			row, ok := hdFindUnitRow(rep, want.unit)
			if !ok || row.SessionID != want.sess {
				t.Fatalf("unit %s row = %+v, want SessionID=%q", want.unit, row, want.sess)
			}
		}
	})
}

func TestUsageNativeEffortOnlyLateAgentBackfillCoordinatorSessionAndSQLiteV5V6V7ToV8Upgrade(t *testing.T) {
	type (
		s1    struct{}
		s2    struct{}
		s3    struct{}
		doneS struct{}
		stopS struct{}
		ans   struct{ OK bool }
	)
	d := New("upgrade-v5-v6-v7-v8").Labels("pipe")
	a1 := NewAgent[s1, ans](d).Labels("step1")
	a2 := NewAgent[s2, ans](d).Labels("step2")
	a3 := NewAgent[s3, ans](d).Labels("step3")
	done := NewTerminal[doneS](d, Success)
	stopped := NewTerminal[stopS](d, Stopped)
	d.OnFailure(Blocked, stopped)
	d.OnFailure(Unavailable, stopped)

	to2 := a1.To(a2, "to-2")
	// Effort-only dispatch (no ModelTier / model override) to test (*unit).offer Effort retention!
	a1.Spec(PromptText("step 1"), Retry[s1](Const(1), a1.To(stopped, "x")))
	a1.Route(func(ans, Ctx) Edge[s1] { return to2 }, to2)
	a1.Dispatch(Effort("high"))

	to3 := a2.To(a3, "to-3")
	a2.Spec(PromptText("step 2"), Retry[s2](Const(1), a2.To(stopped, "x")))
	a2.Route(func(ans, Ctx) Edge[s2] { return to3 }, to3)
	a2.Dispatch(Effort("low"))

	toDone := a3.To(done, "ok")
	a3.Spec(PromptText("step 3"), Retry[s3](Const(1), a3.To(stopped, "x")))
	a3.Route(func(ans, Ctx) Edge[s3] { return toDone }, toDone)
	a3.Dispatch(Effort("medium"))

	stateDir := t.TempDir()
	wsDir := t.TempDir()
	claudeRoot := t.TempDir()
	coordSession := "coord-claude-77"
	projDir := filepath.Join(claudeRoot, "projects", "proj-1")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	coordTranscript := filepath.Join(projDir, coordSession+".jsonl")
	// Brand-new empty coordinator transcript at bind time.
	if err := os.WriteFile(coordTranscript, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	child1Transcript := filepath.Join(t.TempDir(), "child1.jsonl")
	child1JSONL := `{"type":"assistant","costUSD":0.08,"message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":120,"cache_creation_input_tokens":300,"cache_read_input_tokens":900,"output_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":250,"ephemeral_1h_input_tokens":50}}}}` + "\n"
	if err := os.WriteFile(child1Transcript, []byte(child1JSONL), 0o600); err != nil {
		t.Fatal(err)
	}

	mkEngine := func() *Engine {
		return NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "r-up-v7",
			StateRoot: stateDir,
			Workspace: wsDir,
			Harness:   "claude",
		}).(*Engine)
	}

	e := mkEngine()
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: coordSession, Root: claudeRoot}

	// Step 1: native child with parent Session != child Agent -> SessionID must be child Agent ("native-agent-1"), NEVER parent coordSession!
	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
	}
	if err := e.Started(run, ins1[0].Name, Claim{
		Harness:    "claude",
		Session:    coordSession,
		Agent:      "native-agent-1",
		Transcript: child1Transcript,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Step 2: settles with no Agent initially, then late Started(s2#1, Agent: "late-agent-2") backfills usage_units.session_id!
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
	}
	if err := e.Started(run, ins2[0].Name, Claim{Harness: "claude", Session: coordSession}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 50}); err != nil {
		t.Fatal(err)
	}
	// Materialize SQLite usage tables before late agent attach so dirtyUsageForRecord partial upsert is exercised!
	repBeforeAttach, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if r2, ok := hdFindUnitRow(repBeforeAttach, ins2[0].Name); !ok || r2.SessionID != "" || r2.Effort != "low" {
		t.Fatalf("before late attach s2#1 = %+v, want empty SessionID and Effort=low", r2)
	}
	if err := e.Started(run, ins2[0].Name, Claim{Agent: "late-agent-2"}); err != nil {
		t.Fatal(err)
	}
	repAfterAttach, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if r2, ok := hdFindUnitRow(repAfterAttach, ins2[0].Name); !ok || r2.SessionID != "late-agent-2" {
		t.Fatalf("after late attach s2#1 = %+v, want SessionID=late-agent-2", r2)
	}

	// Append coordinator usage with 5m/1h TTL split before Step 3 finishes the run.
	coordJSONL := `{"type":"assistant","costUSD":0.05,"message":{"id":"cm1","model":"claude-opus-4-6","usage":{"input_tokens":80,"cache_creation_input_tokens":200,"cache_read_input_tokens":400,"output_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":150,"ephemeral_1h_input_tokens":50}}}}` + "\n"
	if err := os.WriteFile(coordTranscript, []byte(coordJSONL), 0o600); err != nil {
		t.Fatal(err)
	}

	ins3, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins3) != 1 {
		t.Fatalf("HandOutAs 3 = %v, %v", ins3, err)
	}
	if err := e.Started(run, ins3[0].Name, Claim{Harness: "claude", Session: coordSession, Agent: "native-agent-3"}); err != nil {
		t.Fatal(err)
	}
	// Strip Effort/Attempt/SessionID from events' UnitUsage JSON after Step 3 settles when simulating v5/v6 legacy events below.
	if _, err := e.Done(run, ins3[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	repFull, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	cRow, ok := hdFindUnitRow(repFull, "coordinator")
	if !ok || cRow.SessionID != coordSession || cRow.Effort != "" || cRow.Attempt != 0 ||
		cRow.CacheWrite5mTokens != 150 || cRow.CacheWrite1hTokens != 50 {
		t.Fatalf("coordinator row = %+v", cRow)
	}
	r1Full, ok := hdFindUnitRow(repFull, "s1#1")
	if !ok || r1Full.SessionID != "native-agent-1" || r1Full.Effort != "high" || r1Full.Attempt != 1 ||
		r1Full.CacheWrite5mTokens != 250 || r1Full.CacheWrite1hTokens != 50 {
		t.Fatalf("s1#1 row = %+v", r1Full)
	}
	r3Full, ok := hdFindUnitRow(repFull, "s3#1")
	if !ok || r3Full.SessionID != "native-agent-3" || r3Full.Effort != "medium" || r3Full.Attempt != 1 || !r3Full.UsageUnavailable {
		t.Fatalf("s3#1 row = %+v", r3Full)
	}

	// Verify UsageSince(0) == Usage and UsageSince(seqBeforeStep2) preserves new fields.
	recs, err := e.readRecords(run)
	if err != nil {
		t.Fatal(err)
	}
	var cutSeq int64
	for _, rec := range recs {
		if rec.Kind == JournalAccepted && rec.State == "s1" {
			cutSeq = rec.Seq
			break
		}
	}
	repSlice, err := e.UsageSince(run, cutSeq)
	if err != nil {
		t.Fatal(err)
	}
	if r2Slice, ok := hdFindUnitRow(repSlice, "s2#1"); !ok || r2Slice.Effort != "low" || r2Slice.Attempt != 1 || r2Slice.SessionID != "late-agent-2" {
		t.Fatalf("UsageSince s2#1 = %+v", r2Slice)
	}

	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")

	// Strip effort/attempt/sessionId from persisted UnitUsage JSON in events to simulate pre-PR-B1 v0.24.0 / v0.26.0 / v0.28.0 journal payloads!
	stripUnitUsageIdentityInEvents(t, dbPath)

	verifyUpgradedV8 := func(label string) {
		t.Helper()
		eRead := mkEngine()
		// 1. Read-only Usage() detects missing columns, drops/recreates usage tables, and backfills Effort/Attempt/SessionID from events!
		repUp, err := eRead.Usage(run)
		if err != nil {
			t.Fatalf("%s Usage: %v", label, err)
		}
		if got1, ok := hdFindUnitRow(repUp, "s1#1"); !ok || got1.Effort != "high" || got1.Attempt != 1 || got1.SessionID != "native-agent-1" || got1.CacheWrite5mTokens != 250 {
			t.Fatalf("%s s1#1 = %+v", label, got1)
		}
		if got2, ok := hdFindUnitRow(repUp, "s2#1"); !ok || got2.Effort != "low" || got2.Attempt != 1 || got2.SessionID != "late-agent-2" {
			t.Fatalf("%s s2#1 = %+v", label, got2)
		}
		if got3, ok := hdFindUnitRow(repUp, "s3#1"); !ok || got3.Effort != "medium" || got3.Attempt != 1 || got3.SessionID != "native-agent-3" || !got3.UsageUnavailable {
			t.Fatalf("%s s3#1 = %+v", label, got3)
		}
		if gotC, ok := hdFindUnitRow(repUp, "coordinator"); !ok || gotC.SessionID != coordSession || gotC.CacheWrite5mTokens != 150 {
			t.Fatalf("%s coordinator = %+v", label, gotC)
		}
		if repUp.Total.UnknownUsageUnits != 1 || repUp.Total.CacheWrite5mTokens != 400 || repUp.Total.CacheWrite1hTokens != 100 {
			t.Fatalf("%s Total = %+v", label, repUp.Total)
		}

		// 2. Write operation triggers locked sqliteInitSchema + state_cache rebuild to sqliteCacheVersion = 9 under foldcheck!
		if err := eRead.withRun(run, func(c *cycle) error {
			return c.emitAs("", "", 0, JournalNote, 0, NoteData{Text: "upgrade-" + label})
		}); err != nil {
			t.Fatalf("%s write rebuild: %v", label, err)
		}
		if err := withSQLiteReadOnly(dbPath, func(db *sql.DB) error {
			var cacheVer int
			if err := db.QueryRow(`SELECT cache_schema_version FROM store_meta WHERE id = 1`).Scan(&cacheVer); err != nil {
				return err
			}
			if cacheVer != sqliteCacheVersion || sqliteCacheVersion != 13 {
				t.Fatalf("%s cache_schema_version = %d, want 13", label, cacheVer)
			}
			colsOK, err := sqliteUsageTablesHaveCurrentCols(db)
			if err != nil || !colsOK {
				t.Fatalf("%s sqliteUsageTablesHaveCurrentCols = (%v, %v), want (true, nil)", label, colsOK, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Test Upgrade Path A: v5 (v0.24.0 schema without A2 or B1 columns, cache_schema_version = 5) -> v8.
	downgradeRunDBToV5(t, dbPath)
	verifyUpgradedV8("v5->v8")

	// Test Upgrade Path B: v6 (v0.26.0 schema with A2 columns present, missing B1's 5+2 columns, cache_schema_version = 6) -> v8.
	downgradeRunDBToPreB1(t, dbPath, 6)
	verifyUpgradedV8("v6->v8")

	// Test Upgrade Path C: v7 (v0.28.0 schema with A2 columns + OpenRefusal cache_schema_version = 7, missing B1's 5+2 columns) -> v8.
	downgradeRunDBToPreB1(t, dbPath, 7)
	verifyUpgradedV8("v7->v8")
}

func stripUnitUsageIdentityInEvents(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	rows, err := db.Query(`SELECT seq, data FROM events`)
	if err != nil {
		t.Fatal(err)
	}
	type patch struct {
		seq  int64
		data []byte
	}
	var patches []patch
	for rows.Next() {
		var seq int64
		var raw []byte
		if err := rows.Scan(&seq, &raw); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		uu, ok := m["UnitUsage"].(map[string]any)
		if !ok || uu == nil {
			continue
		}
		delete(uu, "effort")
		delete(uu, "attempt")
		delete(uu, "sessionId")
		updated, err := json.Marshal(m)
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		patches = append(patches, patch{seq: seq, data: updated})
	}
	rows.Close()
	for _, p := range patches {
		if _, err := db.Exec(`UPDATE events SET data = ? WHERE seq = ?`, p.data, p.seq); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

func downgradeRunDBToV5(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		DROP TABLE IF EXISTS usage_units;
		DROP TABLE IF EXISTS usage_by_label;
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
		t.Fatal(err)
	}
}

func downgradeRunDBToPreB1(t *testing.T, dbPath string, cacheVer int) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		DROP TABLE IF EXISTS usage_units;
		DROP TABLE IF EXISTS usage_by_label;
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
			usage_unavailable INTEGER NOT NULL DEFAULT 0,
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
			unknown_usage_units INTEGER NOT NULL DEFAULT 0,
			partial_units INTEGER NOT NULL DEFAULT 0,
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
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = ?, usage_seq = cached_seq, usage_complete = 1 WHERE id = 1`, cacheVer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

func TestUsageRenderCacheWriteTTLFooterConditional(t *testing.T) {
	t.Parallel()

	withoutTTL := UsageReport{
		Run:   "r-no-ttl",
		Phase: RunEnded,
		ByLabel: []LabelUsage{{
			Label:             "work",
			UnitCount:         1,
			ReportedCostUnits: 1,
			InputTokens:       100,
			CacheWriteTokens:  500,
			OutputTokens:      20,
			TotalTokens:       620,
			CostUSD:           0.05,
			CostReported:      true,
		}},
		Total: LabelUsage{
			Label:             "TOTAL",
			IsTotal:           true,
			UnitCount:         1,
			ReportedCostUnits: 1,
			InputTokens:       100,
			CacheWriteTokens:  500,
			OutputTokens:      20,
			TotalTokens:       620,
			CostUSD:           0.05,
			CostReported:      true,
		},
	}
	if out := RenderUsage(withoutTTL); strings.Contains(out, "Cache write TTL:") {
		t.Fatalf("unexpected TTL footer when 5m==0 && 1h==0:\n%s", out)
	}

	withTTL := withoutTTL
	withTTL.Total.CacheWrite5mTokens = 12500
	withTTL.Total.CacheWrite1hTokens = 3400
	out := RenderUsage(withTTL)
	if !strings.Contains(out, "Cache write TTL: 5m 12,500, 1h 3,400\n") {
		t.Fatalf("missing expected grouped TTL footer:\n%s", out)
	}
	// Table header columns remain compact and unchanged.
	firstLine, _, _ := strings.Cut(out, "\n")
	for _, col := range []string{"EFFORT", "ATTEMPT", "SESSION", "5M", "1H"} {
		if strings.Contains(firstLine, col) {
			t.Fatalf("RenderUsage header unexpectedly added %q: %s", col, firstLine)
		}
	}
}

func TestUsageCoordinatorMultiSessionAndForkedTTLInvariants(t *testing.T) {
	t.Run("normalizeHeadlessUsage and normalizeForkedHeadlessUsage preserve TTL split <= aggregate", func(t *testing.T) {
		// Direct reading with malformed TTL split exceeding CacheWriteTokens clears split.
		uMal, ok := normalizeHeadlessUsage(harness.HeadlessReading{
			Usage: harness.Usage{
				InputTokens:        10,
				CacheWriteTokens:   50,
				CacheWrite5mTokens: 40,
				CacheWrite1hTokens: 30,
				TotalTokens:        60,
			},
		}, "claude", "claude-sonnet-4-6")
		if !ok || uMal.CacheWriteTokens != 50 || uMal.CacheWrite5mTokens != 0 || uMal.CacheWrite1hTokens != 0 {
			t.Fatalf("normalizeHeadlessUsage(malformed) = (%+v, %v), want cw=50, 5m=0, 1h=0", uMal, ok)
		}

		// Cumulative fork harness ("codex") with complete valid baseline split preserves delta split.
		baseComplete := &harness.Usage{
			InputTokens:        20,
			CacheWriteTokens:   100,
			CacheWrite5mTokens: 60,
			CacheWrite1hTokens: 40,
			TotalTokens:        120,
		}
		readingAfter := harness.HeadlessReading{
			Usage: harness.Usage{
				InputTokens:        30,
				CacheWriteTokens:   150,
				CacheWrite5mTokens: 100,
				CacheWrite1hTokens: 50,
				TotalTokens:        180,
				Harness:            "codex",
			},
		}
		dComplete, _, ok := normalizeForkedHeadlessUsage(readingAfter, "codex", "gpt-5", "seed-1", baseComplete)
		if !ok || dComplete.CacheWriteTokens != 50 || dComplete.CacheWrite5mTokens != 40 || dComplete.CacheWrite1hTokens != 10 {
			t.Fatalf("normalizeForkedHeadlessUsage(complete baseline) = (%+v, %v), want cw=50, 5m=40, 1h=10", dComplete, ok)
		}

		// Legacy unsplit baseline (CacheWriteTokens=100, 5m=0, 1h=0) must NOT emit 5m=100, 1h=50 over delta cw=50.
		baseLegacy := &harness.Usage{
			InputTokens:      20,
			CacheWriteTokens: 100,
			TotalTokens:      120,
		}
		dLegacy, _, ok := normalizeForkedHeadlessUsage(readingAfter, "codex", "gpt-5", "seed-1", baseLegacy)
		if !ok || dLegacy.CacheWriteTokens != 50 || dLegacy.CacheWrite5mTokens != 0 || dLegacy.CacheWrite1hTokens != 0 {
			t.Fatalf("normalizeForkedHeadlessUsage(legacy baseline) = (%+v, %v), want cw=50, 5m=0, 1h=0", dLegacy, ok)
		}

		// Mixed rollback (total CacheWriteTokens shrank while 5m grew) zeroes TTL split.
		baseMixed := &harness.Usage{
			InputTokens:        20,
			CacheWriteTokens:   200,
			CacheWrite5mTokens: 100,
			CacheWrite1hTokens: 100,
			TotalTokens:        220,
		}
		readingMixed := harness.HeadlessReading{
			Usage: harness.Usage{
				InputTokens:        30,
				CacheWriteTokens:   150,
				CacheWrite5mTokens: 120,
				CacheWrite1hTokens: 30,
				TotalTokens:        180,
				Harness:            "codex",
			},
		}
		dMixed, _, ok := normalizeForkedHeadlessUsage(readingMixed, "codex", "gpt-5", "seed-1", baseMixed)
		if !ok || dMixed.CacheWriteTokens != 0 || dMixed.CacheWrite5mTokens != 0 || dMixed.CacheWrite1hTokens != 0 {
			t.Fatalf("normalizeForkedHeadlessUsage(mixed rollback) = (%+v, %v), want cw=0, 5m=0, 1h=0", dMixed, ok)
		}
	})

	t.Run("coordinator SessionID preserved across multi-span single session and omitted across distinct sessions", func(t *testing.T) {
		type (
			s1    struct{}
			s2    struct{}
			doneS struct{}
			stopS struct{}
			ans   struct{ OK bool }
		)
		buildDef := func(name string) *Def {
			d := New(name)
			a1 := NewAgent[s1, ans](d).Labels("step1")
			a2 := NewAgent[s2, ans](d).Labels("step2")
			done := NewTerminal[doneS](d, Success)
			stopped := NewTerminal[stopS](d, Stopped)
			d.OnFailure(Blocked, stopped)
			d.OnFailure(Unavailable, stopped)

			to2 := a1.To(a2, "to-2")
			a1.Spec(PromptText("step 1"), Retry[s1](Const(1), a1.To(stopped, "x")))
			a1.Route(func(ans, Ctx) Edge[s1] { return to2 }, to2)

			toDone := a2.To(done, "ok")
			a2.Spec(PromptText("step 2"), Retry[s2](Const(1), a2.To(stopped, "x")))
			a2.Route(func(ans, Ctx) Edge[s2] { return toDone }, toDone)
			return d
		}

		claudeTurn := func(id string, inTok, outTok int64, cost float64) string {
			return `{"type":"assistant","costUSD":` + jsonFloat(cost) + `,"message":{"id":"` + id + `","model":"claude-opus-4-6","usage":{"input_tokens":` + strconvItoa(inTok) + `,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":` + strconvItoa(outTok) + `}}}` + "\n"
		}

		// 1. Single coordinator session across two spans (interrupted by a Program: true driver) keeps SessionID.
		dSingle := buildDef("coord-single-multispan")
		stateSingle := t.TempDir()
		claudeRoot1 := t.TempDir()
		proj1 := filepath.Join(claudeRoot1, "projects", "p1")
		if err := os.MkdirAll(proj1, 0o755); err != nil {
			t.Fatal(err)
		}
		tSingle := filepath.Join(proj1, "coord-same.jsonl")
		if err := os.WriteFile(tSingle, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		eSingle := NewEngine(FileJournal(stateSingle), NewAdapters(), EngineOptions{
			Defs:      []*Def{dSingle},
			RunID:     "r-coord-same",
			StateRoot: stateSingle,
			Workspace: t.TempDir(),
			Harness:   "claude",
		}).(*Engine)
		runSingle, err := eSingle.Run(dSingle, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coSame := Coordinator{Harness: "claude", Session: "coord-same", Root: claudeRoot1}
		coProg := Coordinator{Harness: "claude", Session: "prog-driver", Program: true}

		ins1, err := eSingle.HandOutAs(runSingle, 1, coSame)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOutAs 1 = %v, %v", ins1, err)
		}
		if err := os.WriteFile(tSingle, []byte(claudeTurn("t1", 40, 10, 0.02)), 0o600); err != nil {
			t.Fatal(err)
		}
		// Program coordinator closes span 1 of coord-same.
		if _, err := eSingle.HandOutAs(runSingle, 1, coProg); err != nil {
			t.Fatal(err)
		}
		if err := eSingle.Started(runSingle, ins1[0].Name, Claim{Harness: "claude", Session: "coord-same", Agent: "child-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eSingle.Done(runSingle, ins1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		// coord-same resumes for span 2.
		ins2, err := eSingle.HandOutAs(runSingle, 1, coSame)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs 2 = %v, %v", ins2, err)
		}
		if err := os.WriteFile(tSingle, []byte(claudeTurn("t1", 40, 10, 0.02)+claudeTurn("t2", 60, 15, 0.03)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := eSingle.Started(runSingle, ins2[0].Name, Claim{Harness: "claude", Session: "coord-same", Agent: "child-2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eSingle.Done(runSingle, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		repSingle, err := eSingle.Usage(runSingle)
		if err != nil {
			t.Fatal(err)
		}
		cSame, ok := hdFindUnitRow(repSingle, "coordinator")
		if !ok || cSame.SessionID != "coord-same" || cSame.TotalTokens != 125 {
			t.Fatalf("single-session multi-span coordinator row = %+v, want SessionID=coord-same, TotalTokens=125", cSame)
		}

		// 2. Two distinct coordinator sessions (coord-a then coord-b) leave coordinator SessionID unset ("").
		dMulti := buildDef("coord-multi-session")
		stateMulti := t.TempDir()
		claudeRoot2 := t.TempDir()
		proj2 := filepath.Join(claudeRoot2, "projects", "p2")
		if err := os.MkdirAll(proj2, 0o755); err != nil {
			t.Fatal(err)
		}
		tA := filepath.Join(proj2, "coord-a.jsonl")
		tB := filepath.Join(proj2, "coord-b.jsonl")
		if err := os.WriteFile(tA, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tB, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		eMulti := NewEngine(FileJournal(stateMulti), NewAdapters(), EngineOptions{
			Defs:      []*Def{dMulti},
			RunID:     "r-coord-multi",
			StateRoot: stateMulti,
			Workspace: t.TempDir(),
			Harness:   "claude",
		}).(*Engine)
		runMulti, err := eMulti.Run(dMulti, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coA := Coordinator{Harness: "claude", Session: "coord-a", Root: claudeRoot2}
		coB := Coordinator{Harness: "claude", Session: "coord-b", Root: claudeRoot2}

		mIns1, err := eMulti.HandOutAs(runMulti, 1, coA)
		if err != nil || len(mIns1) != 1 {
			t.Fatalf("multi HandOutAs 1 = %v, %v", mIns1, err)
		}
		if err := os.WriteFile(tA, []byte(claudeTurn("a1", 50, 10, 0.02)), 0o600); err != nil {
			t.Fatal(err)
		}
		// Record cutAcrossA while coord-a is still open, then close coord-a via coProg while s1#1 is still in flight.
		recsAcrossA, err := eMulti.readRecords(runMulti)
		if err != nil {
			t.Fatal(err)
		}
		cutAcrossA := recsAcrossA[len(recsAcrossA)-1].Seq

		if _, err := eMulti.HandOutAs(runMulti, 1, coProg); err != nil {
			t.Fatal(err)
		}
		if err := eMulti.Started(runMulti, mIns1[0].Name, Claim{Harness: "claude", Session: "coord-a", Agent: "child-a"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eMulti.Done(runMulti, mIns1[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		recsBeforeB, err := eMulti.readRecords(runMulti)
		if err != nil {
			t.Fatal(err)
		}
		cutBeforeB := recsBeforeB[len(recsBeforeB)-1].Seq

		// coord-b takes over for step 2.
		mIns2, err := eMulti.HandOutAs(runMulti, 1, coB)
		if err != nil || len(mIns2) != 1 {
			t.Fatalf("multi HandOutAs 2 = %v, %v", mIns2, err)
		}
		if err := os.WriteFile(tB, []byte(claudeTurn("b1", 70, 20, 0.04)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := eMulti.Started(runMulti, mIns2[0].Name, Claim{Harness: "claude", Session: "coord-b", Agent: "child-b"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eMulti.Done(runMulti, mIns2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		repMulti, err := eMulti.Usage(runMulti)
		if err != nil {
			t.Fatal(err)
		}
		cMulti, ok := hdFindUnitRow(repMulti, "coordinator")
		if !ok || cMulti.SessionID != "" || cMulti.TotalTokens != 150 || cMulti.Partial {
			t.Fatalf("multi-session coordinator row = %+v, want SessionID=\"\", TotalTokens=150, Partial=false", cMulti)
		}

		// Slice cut while coord-a was still open sees coord-a's unbaselined closing PrevFinal + coord-b -> Partial=true, SessionID="".
		repAcrossA, err := eMulti.UsageSince(runMulti, cutAcrossA)
		if err != nil {
			t.Fatal(err)
		}
		cAcrossA, ok := hdFindUnitRow(repAcrossA, "coordinator")
		if !ok || cAcrossA.SessionID != "" || !cAcrossA.Partial || cAcrossA.TotalTokens != 90 {
			t.Fatalf("slice across open coord-a = %+v, want SessionID=\"\", Partial=true, TotalTokens=90", cAcrossA)
		}

		// Slice cut after coord-a closed counts only coord-b -> Partial=false, SessionID="coord-b".
		repSliceB, err := eMulti.UsageSince(runMulti, cutBeforeB)
		if err != nil {
			t.Fatal(err)
		}
		cSliceB, ok := hdFindUnitRow(repSliceB, "coordinator")
		if !ok || cSliceB.SessionID != "coord-b" || cSliceB.Partial || cSliceB.TotalTokens != 90 {
			t.Fatalf("post-close single-session slice coordinator row = %+v, want SessionID=coord-b, Partial=false, TotalTokens=90", cSliceB)
		}
	})
}

func jsonFloat(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func strconvItoa(n int64) string {
	return jsonNumber(n)
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
