package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func buildForkRetryDef(t *testing.T, name, childHarness string, maxAttempts int, checkFn func(o ffOut, ctx wf.Ctx) error) *wf.Def {
	t.Helper()
	assets := t.TempDir()
	const revTmpl = "{{#if FORKED}}FORKED-RETRY-OK{{else}}FRESH-FALLBACK{{/if}}\n"
	if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte(revTmpl), 0o600); err != nil {
		t.Fatal(err)
	}
	d := wf.New(name)
	scout := wf.NewAgent[ffScout, ffOut](d)
	rev := wf.NewAgent[ffReview, ffOut](d)
	done := wf.NewTerminal[ffDone](d, wf.Success)
	stop := wf.NewTerminal[ffStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)))
	scout.Then(scout.To(rev, "next"))

	retry := wf.Retry[ffReview](wf.Const(maxAttempts), rev.To(stop, "x")).
		OnClassBackoff(wf.Unavailable, rev.To(stop, "unavail"), time.Second)
	var checks []wf.Check[ffOut]
	if checkFn != nil {
		checks = append(checks, wf.Checkf("check-out", checkFn))
	}
	rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), retry, checks...)
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)), wf.ForkFrom(scout))
	rev.Then(rev.To(done, "done"))
	d.Assets(assets)
	return d
}

func TestForkFromRetryAfterLossAndFailureModes(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	setup := func(t *testing.T, name, childHarness string, maxAttempts int, checkFn func(o ffOut, ctx wf.Ctx) error) (*wf.Engine, wf.RunID, string, *ffScriptedProc, wf.Coordinator, []string, *time.Time) {
		t.Helper()
		d := buildForkRetryDef(t, name, childHarness, maxAttempts, checkFn)
		coordHarness := "claude"
		if childHarness == "claude" {
			coordHarness = "codex"
		}
		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			if childHarness == "codex" {
				tid := "cx-scout"
				if idx > 1 {
					tid = "cx-rev-" + jsonNumber(int64(idx))
				}
				_ = os.WriteFile(out, []byte(codexTurnStream(tid, 200, 0, 20)), 0o600)
				return
			}
			_ = os.WriteFile(out, []byte(drTurnEnded), 0o600)
		}
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			StateRoot:       state,
			Workspace:       ws,
			Harness:         coordHarness,
			Clock:           func() time.Time { return now },
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: coordHarness, Session: "coord-" + name}
		env := []string{"PATH=" + bin}

		sIns, err := e.HandOutAs(run, 1, co)
		if err != nil || len(sIns) != 1 {
			t.Fatalf("scout HandOut = %+v, %v", sIns, err)
		}
		if _, err := e.SpawnWith(run, sIns[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, sIns[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"scout"}`)}); err != nil {
			t.Fatal(err)
		}
		return e, run, state, proc, co, env, &now
	}

	assertUpstreamFork := func(t *testing.T, childHarness string, proc *ffScriptedProc, idx int, scoutSess string, wantLostNote bool) {
		t.Helper()
		argv := proc.argvs[idx]
		stdin := proc.stdins[idx]
		if childHarness == "claude" {
			if argAfter(argv, "--resume") != scoutSess || !slices.Contains(argv, "--fork-session") {
				t.Fatalf("claude launch %d did not fork upstream %s: %q", idx, scoutSess, argv)
			}
		} else {
			if !slices.Contains(argv, "fork") || !slices.Contains(argv, scoutSess) {
				t.Fatalf("codex launch %d did not fork upstream %s: %q", idx, scoutSess, argv)
			}
		}
		if !strings.Contains(stdin, "FORKED-RETRY-OK") || strings.Contains(stdin, "FRESH-FALLBACK") {
			t.Fatalf("launch %d stdin must render FORKED=true:\n%s", idx, stdin)
		}
		if strings.Contains(stdin, "resumes a forked copy of your prior session") {
			t.Fatalf("launch %d stdin must NOT say resumes prior session:\n%s", idx, stdin)
		}
		if wantLostNote && !strings.Contains(stdin, "was lost while running") {
			t.Fatalf("launch %d stdin missing lost-predecessor note:\n%s", idx, stdin)
		}
	}

	t.Run("attempt_lost_died_re_forks_upstream_and_pins_prompt_hash", func(t *testing.T) {
		e, run, state, proc, co, env, _ := setup(t, "lost-died", "claude", 3, nil)
		scoutSess := argAfter(proc.argvs[0], "--session-id")

		ins1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOut 1 = %+v, %v", ins1, err)
		}
		res1, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res1.ForkOf != scoutSess {
			t.Fatalf("Spawn 1 = %+v, %v; want ForkOf=%s", res1, err, scoutSess)
		}
		// Child exited turn-ended -> next HandOutAs offers recovery -> Recover(restart) journals AttemptLost(LostCauseDied).
		recIns, err := e.HandOutAs(run, 1, co)
		if err != nil || len(recIns) != 1 || recIns[0].Kind != wf.InstructionRecovery {
			t.Fatalf("recovery HandOut = %+v, %v", recIns, err)
		}
		if err := e.Recover(run, recIns[0].Recovery.Unit, wf.RecoveryRestart); err != nil {
			t.Fatal(err)
		}

		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Attempt != 2 {
			t.Fatalf("HandOut 2 = %+v, %v", ins2, err)
		}
		res2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res2.ForkOf != scoutSess {
			t.Fatalf("Spawn 2 = %+v, %v; want ForkOf=%s", res2, err, scoutSess)
		}
		assertUpstreamFork(t, "claude", proc, 2, scoutSess, true)

		// PromptHash on forked single-shot attempt 2 must match non-forked PromptFetch (pinned to FORKED=false).
		nonForked, err := e.PromptFetch(run, ins2[0].Name, ins2[0].Claim)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(nonForked.Prompt, "FRESH-FALLBACK") {
			t.Fatalf("non-forked PromptFetch must render FORKED=false:\n%s", nonForked.Prompt)
		}
		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		var attempt2Hashes []string
		for _, r := range recs {
			if r.Kind == wf.JournalPromptFetched && r.Attempt == 2 {
				var pf wf.PromptFetchedData
				if json.Unmarshal(r.Data, &pf) == nil && pf.PromptHash != "" {
					attempt2Hashes = append(attempt2Hashes, pf.PromptHash)
				}
			}
		}
		if len(attempt2Hashes) < 2 || attempt2Hashes[0] != nonForked.PromptHash {
			t.Fatalf("PromptHash drift on attempt 2: hashes=%v vs nonForked=%s", attempt2Hashes, nonForked.PromptHash)
		}
	})

	t.Run("attempt_lost_lease_re_forks_upstream", func(t *testing.T) {
		e, run, state, proc, co, env, now := setup(t, "lost-lease", "codex", 3, nil)
		proc.mu.Lock()
		origOnStart := proc.onStart
		proc.onStart = func(idx, pid int, argv []string, out string) {
			origOnStart(idx, pid, argv, out)
			if idx == 2 {
				proc.mu.Lock()
				proc.states[pid] = wf.HeadlessRunning
				proc.mu.Unlock()
			}
		}
		proc.mu.Unlock()

		ins1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOut 1 = %+v, %v", ins1, err)
		}
		res1, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res1.ForkOf != "cx-scout" {
			t.Fatalf("Spawn 1 = %+v, %v; want ForkOf=cx-scout", res1, err)
		}
		// Record AttemptLost(LostCauseLease) for the fetched unit and re-open the run.
		j := wf.FileJournal(state)
		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		var fetchedRec wf.JournalRecord
		for _, r := range recs {
			if r.Kind == wf.JournalPromptFetched && r.State == "ffReview" {
				fetchedRec = r
			}
		}
		if fetchedRec.Kind == 0 {
			t.Fatal("missing PromptFetched record for ffReview")
		}
		*now = now.Add(2 * time.Hour)
		data, err := json.Marshal(wf.AttemptLostData{Name: ins1[0].Name, Cause: wf.LostCauseLease})
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		err = j.Append(wf.JournalRecord{
			Kind: wf.JournalAttemptLost, Run: run, Instance: fetchedRec.Instance, State: fetchedRec.State,
			Attempt: fetchedRec.Attempt, DefHash: fetchedRec.DefHash, At: *now, Data: data,
		})
		unlock()
		if err != nil {
			t.Fatal(err)
		}

		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Attempt != 2 {
			t.Fatalf("HandOut 2 after lease = %+v, %v", ins2, err)
		}
		res2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res2.ForkOf != "cx-scout" {
			t.Fatalf("Spawn 2 = %+v, %v; want ForkOf=cx-scout", res2, err)
		}
		assertUpstreamFork(t, "codex", proc, 2, "cx-scout", true)
	})

	t.Run("failed_transient_re_forks_upstream", func(t *testing.T) {
		e, run, _, proc, co, env, _ := setup(t, "transient", "claude", 3, nil)
		scoutSess := argAfter(proc.argvs[0], "--session-id")

		ins1, _ := e.HandOutAs(run, 1, co)
		if _, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.FailedAs(run, ins1[0].Name, "temporary upstream blip", wf.FailTransient); err != nil {
			t.Fatal(err)
		}
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Attempt != 2 {
			t.Fatalf("HandOut 2 after transient = %+v, %v", ins2, err)
		}
		res2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res2.ForkOf != scoutSess {
			t.Fatalf("Spawn 2 = %+v, %v; want ForkOf=%s", res2, err, scoutSess)
		}
		assertUpstreamFork(t, "claude", proc, 2, scoutSess, false)
	})

	t.Run("failed_unavailable_re_forks_upstream", func(t *testing.T) {
		var calls int
		checkUnavail := func(_ ffOut, _ wf.Ctx) error {
			calls++
			if calls == 1 {
				return wf.ErrUnavailable
			}
			return nil
		}
		e, run, _, proc, co, env, now := setup(t, "unavailable", "codex", 3, checkUnavail)

		ins1, _ := e.HandOutAs(run, 1, co)
		if _, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		sr, err := e.Done(run, ins1[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"try1"}`)})
		if err != nil || sr.Class != wf.Unavailable {
			t.Fatalf("Done 1 = %+v, %v; want Unavailable", sr, err)
		}
		*now = now.Add(5 * time.Second)
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Name != "ffReview#2" {
			t.Fatalf("HandOut 2 after unavailable = %+v, %v", ins2, err)
		}
		res2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res2.ForkOf != "cx-scout" {
			t.Fatalf("Spawn 2 = %+v, %v; want ForkOf=cx-scout", res2, err)
		}
		assertUpstreamFork(t, "codex", proc, 2, "cx-scout", false)
	})

	t.Run("refused_then_ephemeral_kill_attempt3_re_forks_upstream", func(t *testing.T) {
		requireOK := func(o ffOut, _ wf.Ctx) error {
			if o.Summary != "ok" {
				return errors.New("summary must be ok")
			}
			return nil
		}
		// Codex leaf forks are ephemeral: Attempt 1 Refused -> Attempt 2 re-forks upstream ->
		// Attempt 2 dies (LostCauseDied) -> Attempt 3 still re-forks upstream!
		e, run, _, proc, co, env, _ := setup(t, "refused-ephem-kill", "codex", 4, requireOK)

		ins1, _ := e.HandOutAs(run, 1, co)
		res1, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res1.ForkOf != "cx-scout" {
			t.Fatalf("Spawn 1 = %+v, %v", res1, err)
		}
		sr, err := e.Done(run, ins1[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"bad"}`)})
		if err != nil || sr.Class != wf.Refused {
			t.Fatalf("Done 1 = %+v, %v; want Refused", sr, err)
		}

		// Attempt 2: ephemeral LastRefusedUnit -> re-forks upstream cx-scout.
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Attempt != 2 {
			t.Fatalf("HandOut 2 = %+v, %v", ins2, err)
		}
		res2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res2.ForkOf != "cx-scout" {
			t.Fatalf("Spawn 2 = %+v, %v; want ForkOf=cx-scout", res2, err)
		}
		assertUpstreamFork(t, "codex", proc, 2, "cx-scout", false)

		// Attempt 2 dies without Done -> recovery restart -> Attempt 3 re-forks upstream!
		recIns, err := e.HandOutAs(run, 1, co)
		if err != nil || len(recIns) != 1 || recIns[0].Kind != wf.InstructionRecovery {
			t.Fatalf("recovery HandOut = %+v, %v", recIns, err)
		}
		if err := e.Recover(run, recIns[0].Recovery.Unit, wf.RecoveryRestart); err != nil {
			t.Fatal(err)
		}
		ins3, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins3) != 1 || ins3[0].Attempt != 3 {
			t.Fatalf("HandOut 3 = %+v, %v", ins3, err)
		}
		res3, err := e.SpawnWith(run, ins3[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res3.ForkOf != "cx-scout" {
			t.Fatalf("Spawn 3 = %+v, %v; want ForkOf=cx-scout", res3, err)
		}
		assertUpstreamFork(t, "codex", proc, 3, "cx-scout", true)
	})

	t.Run("refused_persisted_then_kill_attempt3_re_forks_upstream", func(t *testing.T) {
		requireOK := func(o ffOut, _ wf.Ctx) error {
			if o.Summary != "ok" {
				return errors.New("summary must be ok")
			}
			return nil
		}
		// Claude leaf forks persist: Attempt 1 Refused -> Attempt 2 forks Attempt 1 (priorAttempt) ->
		// Attempt 2 dies -> LastRefusedUnit clears -> Attempt 3 re-forks upstream scout!
		e, run, _, proc, co, env, _ := setup(t, "refused-persist-kill", "claude", 4, requireOK)
		scoutSess := argAfter(proc.argvs[0], "--session-id")

		ins1, _ := e.HandOutAs(run, 1, co)
		res1, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res1.ForkOf != scoutSess {
			t.Fatalf("Spawn 1 = %+v, %v", res1, err)
		}
		sr, err := e.Done(run, ins1[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"bad"}`)})
		if err != nil || sr.Class != wf.Refused {
			t.Fatalf("Done 1 = %+v, %v; want Refused", sr, err)
		}

		// Attempt 2 forks Attempt 1's session (priorAttempt).
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Attempt != 2 {
			t.Fatalf("HandOut 2 = %+v, %v", ins2, err)
		}
		res2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res2.ForkOf != res1.Session {
			t.Fatalf("Spawn 2 = %+v, %v; want ForkOf=%s (attempt 1)", res2, err, res1.Session)
		}
		if !strings.Contains(proc.stdins[2], "resumes a forked copy of your prior session") {
			t.Fatalf("attempt 2 priorAttempt stdin should mention resuming prior session:\n%s", proc.stdins[2])
		}

		// Attempt 2 dies -> Recover(restart) -> Attempt 3 re-forks upstream scout (NOT attempt 2, NOT fresh).
		recIns, err := e.HandOutAs(run, 1, co)
		if err != nil || len(recIns) != 1 || recIns[0].Kind != wf.InstructionRecovery {
			t.Fatalf("recovery HandOut = %+v, %v", recIns, err)
		}
		if err := e.Recover(run, recIns[0].Recovery.Unit, wf.RecoveryRestart); err != nil {
			t.Fatal(err)
		}
		ins3, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins3) != 1 || ins3[0].Attempt != 3 {
			t.Fatalf("HandOut 3 = %+v, %v", ins3, err)
		}
		res3, err := e.SpawnWith(run, ins3[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil || res3.ForkOf != scoutSess {
			t.Fatalf("Spawn 3 = %+v, %v; want ForkOf=%s (upstream)", res3, err, scoutSess)
		}
		assertUpstreamFork(t, "claude", proc, 3, scoutSess, true)
	})
}

func TestSeedSharedCountsRetriesAndCrossDriveReusesBridgeSeeds(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	buildFanDef := func(t *testing.T, name string) *wf.Def {
		t.Helper()
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "child.tmpl.md"), []byte("{{#if FORKED}}FORKED {{item}}{{else}}FRESH {{item}}{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New(name + "-item")
		rev := wf.NewAgent[ffReview, ffOut](cd)
		cok := wf.NewTerminal[ffDone](cd, wf.Success)
		cstop := wf.NewTerminal[ffStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(
			wf.PromptTemplate("{assets}/child.tmpl.md", wf.Forked(), wf.Label("item", wf.ChildInput())),
			wf.Retry[ffReview](wf.Const(4), rev.To(cstop, "x")),
		)
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("claude")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) ffOut { return ffOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) ffOut { return ffOut{} })
		cd.Assets(assets)

		def := wf.New(name)
		scout := wf.NewAgent[ffScout, ffOut](def)
		fan := wf.NewMap[ffMap](def, wf.FromValues("a", "b", "c"), func(s string) string { return s }, wf.Typed[string, ffOut](cd))
		done := wf.NewTerminal[ffDone](def, wf.Success)
		stop := wf.NewTerminal[ffStop](def, wf.Stopped)
		def.OnFailure(wf.Blocked, stop)
		def.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptText("scout"), wf.Retry[ffScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		scout.Then(scout.To(fan, "fan"))
		fan.Dispatch(wf.ForkFrom(scout))
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
		def.Assets(assets)
		return def
	}

	t.Run("seed_shared_counts_retries_after_kill", func(t *testing.T) {
		def := buildFanDef(t, "seed-retries")
		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(_ int, _ int, argv []string, out string) {
			if slices.Contains(argv, "--settings") {
				_ = os.WriteFile(out, []byte(sdSeedGuard+sdSeedTurn), 0o600)
				return
			}
			_ = os.WriteFile(out, []byte(drTurnEnded), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-seed-retries",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "coord-sr"}
		env := []string{"PATH=" + bin}

		// Finish scout.
		sIns, _ := e.HandOutAs(run, 1, co)
		if _, err := e.SpawnWith(run, sIns[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, sIns[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
			t.Fatal(err)
		}

		// Wave 1 without bridge seeding (direct cross-model fork for all 3 items).
		fan1, err := e.HandOutAs(run, 3, co)
		if err != nil || len(fan1) != 3 {
			t.Fatalf("fan1 = %+v, %v", fan1, err)
		}
		for _, in := range fan1 {
			if _, err := e.SpawnWith(run, in.Claim, co, env, wf.SpawnOptions{SingleShot: true, NoBridgeSeeds: true}); err != nil {
				t.Fatal(err)
			}
		}

		// All 3 die without done -> recover restart -> Attempt 2 handed out.
		recs, err := e.HandOutAs(run, 3, co)
		if err != nil || len(recs) != 3 {
			t.Fatalf("recovery = %+v, %v", recs, err)
		}
		for _, r := range recs {
			if err := e.Recover(run, r.Recovery.Unit, wf.RecoveryRestart); err != nil {
				t.Fatal(err)
			}
		}
		fan2, err := e.HandOutAs(run, 3, co)
		if err != nil || len(fan2) != 3 {
			t.Fatalf("fan2 = %+v, %v", fan2, err)
		}
		claims2 := []string{fan2[0].Claim, fan2[1].Claim, fan2[2].Claim}

		// SeedShared with min=3 must count all 3 retried units and create 1 bridge seed!
		seeds, err := e.SeedShared(run, claims2, 3, co, env)
		if err != nil || len(seeds) != 1 {
			t.Fatalf("SeedShared on retries = (%v, %v), want 1 bridge seed", seeds, err)
		}
	})

	t.Run("restarted_driver_reuses_journaled_bridge_while_no_bridge_seeds_skips_it", func(t *testing.T) {
		def := buildFanDef(t, "cross-drive-bridge")
		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(_ int, _ int, argv []string, out string) {
			if slices.Contains(argv, "--settings") {
				_ = os.WriteFile(out, []byte(sdSeedGuard+sdSeedTurn), 0o600)
				return
			}
			_ = os.WriteFile(out, []byte(drTurnEnded), 0o600)
		}
		mkEngine := func() *wf.Engine {
			eng := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{def},
				RunID:           "r-cross-drive",
				StateRoot:       state,
				Workspace:       ws,
				Harness:         "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(eng)
			return eng
		}
		e1 := mkEngine()
		run, err := e1.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "coord-cd"}
		env := []string{"PATH=" + bin}

		drv1 := &wf.RunDriver{
			Run:         run,
			Coordinator: co,
			Environ:     env,
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv1.Step(e1); err != nil {
			t.Fatal(err)
		}
		if _, err := e1.Done(run, "ffScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"scout"}`)}); err != nil {
			t.Fatal(err)
		}
		// Driver 1 seeds 1 bridge (index 1) and spawns 3 children (indices 2..4).
		if _, err := drv1.Step(e1); err != nil {
			t.Fatal(err)
		}
		if proc.starts != 5 {
			t.Fatalf("after drv1 fan: starts = %d, want 5", proc.starts)
		}
		scoutSess := argAfter(proc.argvs[0], "--session-id")
		bridgeSess := argAfter(proc.argvs[1], "--session-id")

		// Restarted driver (brand new RunDriver with empty in-memory state + fresh Engine) recovers and respawns!
		e2 := mkEngine()
		drv2 := &wf.RunDriver{
			Run:         run,
			Coordinator: co,
			Environ:     env,
			SingleShot:  true,
			ForkMin:     3,
			Out:         &bytes.Buffer{},
		}
		// Step 1 recovers all 3 ended children; Step 2 spawns Attempt 2 reusing the journaled bridge (NO new bridge started).
		if _, err := drv2.Step(e2); err != nil {
			t.Fatal(err)
		}
		if _, err := drv2.Step(e2); err != nil {
			t.Fatal(err)
		}
		if proc.starts != 8 {
			t.Fatalf("after drv2 retry: starts = %d, want 8 (no duplicate bridge)", proc.starts)
		}
		for i := 5; i < 8; i++ {
			if argAfter(proc.argvs[i], "--resume") != bridgeSess || !slices.Contains(proc.argvs[i], "--fork-session") {
				t.Fatalf("drv2 child %d did not reuse journaled bridge %s: %q", i, bridgeSess, proc.argvs[i])
			}
			if !strings.Contains(proc.stdins[i], "FORKED ") {
				t.Fatalf("drv2 child %d stdin missing FORKED:\n%s", i, proc.stdins[i])
			}
		}

		// Now restart with ForkMin=0 (--seed-fork=false -> NoBridgeSeeds: true): must skip the journaled bridge
		// and fall back to direct upstream fork of scoutSess!
		e3 := mkEngine()
		drv3 := &wf.RunDriver{
			Run:         run,
			Coordinator: co,
			Environ:     env,
			SingleShot:  true,
			ForkMin:     0,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv3.Step(e3); err != nil {
			t.Fatal(err)
		}
		if _, err := drv3.Step(e3); err != nil {
			t.Fatal(err)
		}
		if proc.starts != 11 {
			t.Fatalf("after drv3 (--seed-fork=false) retry: starts = %d, want 11", proc.starts)
		}
		for i := 8; i < 11; i++ {
			if argAfter(proc.argvs[i], "--resume") != scoutSess || !slices.Contains(proc.argvs[i], "--fork-session") {
				t.Fatalf("drv3 (--seed-fork=false) child %d should direct-fork scout %s instead of bridge %s: %q", i, scoutSess, bridgeSess, proc.argvs[i])
			}
		}
	})
}
