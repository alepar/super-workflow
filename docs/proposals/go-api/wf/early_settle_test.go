package wf

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

type earlySettleCaptureProc struct {
	argvs   [][]string
	envs    [][]string
	statuss []string
	outs    []string
	exited  map[string]bool
	nextPid int
}

func (p *earlySettleCaptureProc) Start(argv, env []string, _, _, stdout, _, status string) (int, uint64, error) {
	p.nextPid++
	p.argvs = append(p.argvs, slices.Clone(argv))
	p.envs = append(p.envs, slices.Clone(env))
	p.statuss = append(p.statuss, status)
	p.outs = append(p.outs, stdout)
	_ = os.WriteFile(stdout, []byte(`{"type":"system","subtype":"init","session_id":"sess-es"}`+"\n"), 0o600)
	_ = os.WriteFile(status, []byte(`{"pid":100}`), 0o600)
	return 100 + p.nextPid, 1, nil
}

func (p *earlySettleCaptureProc) State(hs HeadlessStartedData) HeadlessState {
	if p.exited != nil && p.exited[hs.Status] {
		return HeadlessExited
	}
	return HeadlessRunning
}
func (p *earlySettleCaptureProc) Stop(hs HeadlessStartedData) error {
	if p.exited == nil {
		p.exited = map[string]bool{}
	}
	p.exited[hs.Status] = true
	return nil
}
func (p *earlySettleCaptureProc) Sandboxed() string { return "" }

func TestEarlySettleEngineEligibilityAndMarker(t *testing.T) {
	type outT struct {
		OK bool `json:"ok"`
	}
	type esWork struct{}
	type esCheck struct{}
	type esDone struct{}
	type esFail struct{}

	fileExists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}

	makeEngine := func(t *testing.T, d *Def, cfg *HeadlessConfig, proc HeadlessProcess) (*Engine, RunID) {
		t.Helper()
		root := t.TempDir()
		e := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           "r-es",
			Workspace:       t.TempDir(),
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Clock:           func() time.Time { return time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC) },
			Harness:         "codex",
			Headless:        cfg,
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *HeadlessConfig, _ string) HarnessCheckedData {
				return HarnessCheckedData{Available: true}
			},
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return e, run
	}

	t.Run("accepted_done_writes_settled_open_refusal_and_file_refusal_and_approval_do_not", func(t *testing.T) {
		d := New("es-leaf")
		work := NewAgent[esWork, outT](d)
		done := NewTerminal[esDone](d, Success)
		fail := NewTerminal[esFail](d, Stopped)
		work.Spec(
			PromptText("Do work"),
			Retry[esWork](Const(3), work.To(fail, "exhausted")),
			Checkf("must-ok", func(o outT, _ Ctx) error {
				if !o.OK {
					return errors.New("not ok")
				}
				return nil
			}),
		)
		work.Dispatch(OnFamily(FamilyNamed("claude")))
		work.Then(work.To(done, "ok"))

		proc := &earlySettleCaptureProc{}
		e, run := makeEngine(t, d, nil, proc)
		ins, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		sr, err := e.SpawnWith(run, ins[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"},
			[]string{harness.SettleFileVar + "=/stale/parent.settled"}, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatalf("SpawnWith: %v", err)
		}
		settledPath := headlessSettledPath(sr.Status)
		if len(proc.argvs) != 1 || !slices.Contains(proc.argvs[0], "--settings") {
			t.Fatalf("expected --settings on leaf claude launch, got %v", proc.argvs)
		}
		wantEnv := harness.SettleFileVar + "=" + settledPath
		if !slices.Contains(proc.envs[0], wantEnv) {
			t.Fatalf("expected %q in child env, got %v", wantEnv, proc.envs[0])
		}
		if slices.Contains(proc.envs[0], harness.SettleFileVar+"=/stale/parent.settled") {
			t.Fatalf("inherited parent %s was not scrubbed", harness.SettleFileVar)
		}
		if fileExists(settledPath) {
			t.Fatal(".settled must not exist before settlement")
		}

		// Open refusal (done --stdin) must NOT write .settled.
		res, err := e.Done(run, sr.Unit, Submission{Output: json.RawMessage(`{"ok":false}`), keepAttemptOpen: true})
		if err != nil || res.Class != Refused || !res.AttemptOpen {
			t.Fatalf("open refusal = %+v, %v", res, err)
		}
		if fileExists(settledPath) {
			t.Fatal(".settled must NOT be written on open JournalSubmissionRefused")
		}

		// File-mode refusal (JournalRefused) must NOT write .settled.
		res, err = e.Done(run, sr.Unit, Submission{Output: json.RawMessage(`{"ok":false}`)})
		if err != nil || res.Class != Refused || res.AttemptOpen {
			t.Fatalf("file refusal = %+v, %v", res, err)
		}
		if fileExists(settledPath) {
			t.Fatal(".settled must NOT be written on file-mode refusal")
		}

		// Attempt 2: approval hold (UnitHeld) must NOT write .settled.
		ins2, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOutAs #2 = %v, %v", ins2, err)
		}
		sr2, err := e.SpawnWith(run, ins2[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatalf("SpawnWith #2: %v", err)
		}
		settled2 := headlessSettledPath(sr2.Status)
		if _, err := e.FailedAs(run, sr2.Unit, "git push origin main", FailApproval); err != nil {
			t.Fatalf("FailedAs(FailApproval): %v", err)
		}
		if fileExists(settled2) {
			t.Fatal(".settled must NOT be written on FailApproval (UnitHeld)")
		}
		stHeld, err := e.Status(run)
		if err != nil || len(stHeld.Held) != 1 {
			t.Fatalf("Status held = %+v, %v", stHeld.Held, err)
		}
		if err := e.ReleaseApproval(run, "", stHeld.Held[0].ApprovalHold); err != nil {
			t.Fatalf("ReleaseApproval: %v", err)
		}

		// Attempt 3: accepted done MUST write .settled.
		ins3, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(ins3) != 1 {
			t.Fatalf("HandOutAs #3 = %v, %v", ins3, err)
		}
		sr3, err := e.SpawnWith(run, ins3[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatalf("SpawnWith #3: %v", err)
		}
		settled3 := headlessSettledPath(sr3.Status)
		res, err = e.Done(run, sr3.Unit, Submission{Output: json.RawMessage(`{"ok":true}`), keepAttemptOpen: true})
		if err != nil || res.Class != Accepted {
			t.Fatalf("Done accepted = %+v, %v", res, err)
		}
		if !fileExists(settled3) {
			t.Fatalf("expected %s to exist after accepted done", settled3)
		}
	})

	t.Run("terminal_failed_writes_settled_rejected_token_does_not", func(t *testing.T) {
		d := New("es-fail")
		work := NewAgent[esWork, outT](d)
		done := NewTerminal[esDone](d, Success)
		fail := NewTerminal[esFail](d, Stopped)
		work.Spec(PromptText("Do work"), Retry[esWork](Const(2), work.To(fail, "exhausted")))
		work.Dispatch(OnFamily(FamilyNamed("claude")))
		work.Then(work.To(done, "ok"))

		proc := &earlySettleCaptureProc{}
		e, run := makeEngine(t, d, nil, proc)
		ins, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs: %v, %v", ins, err)
		}
		sr, err := e.SpawnWith(run, ins[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatalf("SpawnWith: %v", err)
		}
		settledPath := headlessSettledPath(sr.Status)

		// Wrong token via Fail (JournalRejected) must NOT write .settled.
		rejRes, err := e.Fail(run, "wrong-token", "bogus")
		if err != nil || rejRes.Class != Rejected {
			t.Fatalf("Fail(wrong-token) = %+v, %v", rejRes, err)
		}
		if fileExists(settledPath) {
			t.Fatal(".settled must NOT be written on rejected token")
		}

		// Terminal wf failed (UnitFailed) MUST write .settled.
		if _, err := e.FailedAs(run, sr.Unit, "cannot complete", FailTransient); err != nil {
			t.Fatalf("FailedAs: %v", err)
		}
		if !fileExists(settledPath) {
			t.Fatalf("expected %s to exist after terminal failed", settledPath)
		}
	})

	t.Run("fork_target_and_sendback_and_reject_targets_disable_early_settle", func(t *testing.T) {
		// 1. ForkFrom target: Scout disabled, downstream leaf enabled.
		dFork := New("es-fork")
		scout := NewAgent[esWork, outT](dFork)
		leaf := NewAgent[esCheck, outT](dFork)
		done := NewTerminal[esDone](dFork, Success)
		fail := NewTerminal[esFail](dFork, Stopped)
		scout.Spec(PromptText("Scout"), Retry[esWork](Const(1), scout.To(fail, "x")))
		scout.Dispatch(OnFamily(FamilyNamed("claude")))
		scout.Then(scout.To(leaf, "next"))
		leaf.Spec(PromptText("Leaf"), Retry[esCheck](Const(1), leaf.To(fail, "x")))
		leaf.Dispatch(OnFamily(FamilyNamed("claude")), ForkFrom(scout))
		leaf.Then(leaf.To(done, "ok"))

		proc := &earlySettleCaptureProc{}
		e, run := makeEngine(t, dFork, nil, proc)
		ins, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		srScout, err := e.SpawnWith(run, ins[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(proc.argvs[0], "--settings") {
			t.Fatalf("ForkFrom target Scout must omit --settings, got %v", proc.argvs[0])
		}
		if _, err := e.Done(run, srScout.Unit, Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		_ = proc.Stop(HeadlessStartedData{Status: srScout.Status})
		if fileExists(headlessSettledPath(srScout.Status)) {
			t.Fatal("ForkFrom target Scout must not write .settled")
		}
		ins2, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(ins2) != 1 {
			t.Fatal(err)
		}
		srLeaf, err := e.SpawnWith(run, ins2[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(proc.argvs[1], "--settings") {
			t.Fatalf("non-target Leaf should enable --settings early settle, got %v", proc.argvs[1])
		}
		if _, err := e.Done(run, srLeaf.Unit, Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		if !fileExists(headlessSettledPath(srLeaf.Status)) {
			t.Fatal("non-target Leaf should write .settled on accepted done")
		}

		// 2. Explicit SendBack target: Draft disabled, Review enabled.
		dSB := New("es-sendback")
		draft := NewAgent[esWork, outT](dSB)
		review := NewAgent[esCheck, outT](dSB)
		sbDone := NewTerminal[esDone](dSB, Success)
		sbFail := NewTerminal[esFail](dSB, Stopped)
		draft.Spec(PromptText("Draft"), Retry[esWork](Const(1), draft.To(sbFail, "x")))
		draft.Dispatch(OnFamily(FamilyNamed("claude")))
		draft.Then(draft.To(review, "review"))
		sb := review.SendBack(draft, "revise", func(outT) []string { return []string{"fix"} }, Const(1), review.To(sbFail, "sb-spent"))
		okEdge := review.To(sbDone, "ok")
		review.Spec(PromptText("Review"), Retry[esCheck](Const(1), review.To(sbFail, "x")))
		review.Dispatch(OnFamily(FamilyNamed("claude")))
		review.Route(func(o outT, _ Ctx) Edge[esCheck] {
			if o.OK {
				return okEdge
			}
			return sb
		}, okEdge, sb)

		procSB := &earlySettleCaptureProc{}
		eSB, runSB := makeEngine(t, dSB, nil, procSB)
		insSB, err := eSB.HandOutAs(runSB, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(insSB) != 1 {
			t.Fatal(err)
		}
		srDraft, err := eSB.SpawnWith(runSB, insSB[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(procSB.argvs[0], "--settings") {
			t.Fatalf("SendBack target Draft must omit --settings, got %v", procSB.argvs[0])
		}
		if _, err := eSB.Done(runSB, srDraft.Unit, Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		if fileExists(headlessSettledPath(srDraft.Status)) {
			t.Fatal("SendBack target Draft must not write .settled")
		}
		insSB2, err := eSB.HandOutAs(runSB, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(insSB2) != 1 {
			t.Fatal(err)
		}
		if _, err := eSB.SpawnWith(runSB, insSB2[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(procSB.argvs[1], "--settings") {
			t.Fatalf("non-target Review should enable --settings, got %v", procSB.argvs[1])
		}

		// 3. Automatic wf.Reject target (downstream Compute): disabled with default Returns(1), enabled with Returns(0).
		for _, tc := range []struct {
			name        string
			returnsZero bool
			wantSettle  bool
		}{
			{"default_returns_disables_early_settle", false, false},
			{"returns_zero_enables_early_settle", true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dRej := New("es-rej-" + tc.name)
				if tc.returnsZero {
					dRej.Returns(Const(0))
				}
				w := NewAgent[esWork, outT](dRej)
				ck := NewCompute[esCheck, outT](dRej, func(Ctx) (outT, error) { return outT{OK: true}, nil })
				rd := NewTerminal[esDone](dRej, Success)
				rf := NewTerminal[esFail](dRej, Stopped)
				w.Spec(PromptText("Work"), Retry[esWork](Const(1), w.To(rf, "x")))
				w.Dispatch(OnFamily(FamilyNamed("claude")))
				w.Then(w.To(ck, "check"))
				ck.Then(ck.To(rd, "ok"))

				procR := &earlySettleCaptureProc{}
				eR, runR := makeEngine(t, dRej, nil, procR)
				insR, err := eR.HandOutAs(runR, 1, Coordinator{Harness: "codex", Session: "coord-1"})
				if err != nil || len(insR) != 1 {
					t.Fatal(err)
				}
				if _, err := eR.SpawnWith(runR, insR[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true}); err != nil {
					t.Fatal(err)
				}
				got := slices.Contains(procR.argvs[0], "--settings")
				if got != tc.wantSettle {
					t.Fatalf("has --settings = %v, want %v (argv=%v)", got, tc.wantSettle, procR.argvs[0])
				}
			})
		}
	})

	t.Run("unsupported_agy_and_custom_cmd_disable_early_settle", func(t *testing.T) {
		// AGY (EarlySettle Unsupported)
		dAgy := New("es-agy")
		wAgy := NewAgent[esWork, outT](dAgy)
		doneAgy := NewTerminal[esDone](dAgy, Success)
		failAgy := NewTerminal[esFail](dAgy, Stopped)
		wAgy.Spec(PromptText("Work"), Retry[esWork](Const(1), wAgy.To(failAgy, "x")))
		wAgy.Dispatch(OnFamily(FamilyNamed("agy")))
		wAgy.Then(wAgy.To(doneAgy, "ok"))

		procAgy := &earlySettleCaptureProc{}
		eAgy, runAgy := makeEngine(t, dAgy, nil, procAgy)
		insAgy, err := eAgy.HandOutAs(runAgy, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(insAgy) != 1 {
			t.Fatal(err)
		}
		srAgy, err := eAgy.SpawnWith(runAgy, insAgy[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eAgy.Done(runAgy, srAgy.Unit, Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		if fileExists(headlessSettledPath(srAgy.Status)) {
			t.Fatal("agy must not write .settled")
		}

		// Custom --headless-cmd on Claude
		dCmd := New("es-custom")
		wCmd := NewAgent[esWork, outT](dCmd)
		doneCmd := NewTerminal[esDone](dCmd, Success)
		failCmd := NewTerminal[esFail](dCmd, Stopped)
		wCmd.Spec(PromptText("Work"), Retry[esWork](Const(1), wCmd.To(failCmd, "x")))
		wCmd.Dispatch(OnFamily(FamilyNamed("claude")))
		wCmd.Then(wCmd.To(doneCmd, "ok"))

		procCmd := &earlySettleCaptureProc{}
		eCmd, runCmd := makeEngine(t, dCmd, &HeadlessConfig{Cmd: map[string][]string{"claude": {"/bin/true"}}}, procCmd)
		insCmd, err := eCmd.HandOutAs(runCmd, 1, Coordinator{Harness: "codex", Session: "coord-1"})
		if err != nil || len(insCmd) != 1 {
			t.Fatal(err)
		}
		srCmd, err := eCmd.SpawnWith(runCmd, insCmd[0].Claim, Coordinator{Harness: "codex", Session: "coord-1"}, nil, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eCmd.Done(runCmd, srCmd.Unit, Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		if fileExists(headlessSettledPath(srCmd.Status)) {
			t.Fatal("custom --headless-cmd must not write .settled")
		}
	})
}

func TestHandoutEarlyEndWording(t *testing.T) {
	type outT struct {
		OK bool `json:"ok"`
	}
	type hoWork struct{}
	type hoDone struct{}
	type hoFail struct{}

	d := New("es-handout")
	work := NewAgent[hoWork, outT](d)
	done := NewTerminal[hoDone](d, Success)
	fail := NewTerminal[hoFail](d, Stopped)
	work.Spec(PromptText("Do work"), Retry[hoWork](Const(1), work.To(fail, "x")))
	work.Then(work.To(done, "ok"))

	root := t.TempDir()
	e := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
		Defs:      []*Def{d},
		RunID:     "r-ho",
		Workspace: t.TempDir(),
		StateRoot: root,
		RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:   "claude",
	}).(*Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e.HandOutAs(run, 1, Coordinator{Harness: "claude", Session: "coord-1"})
	if err != nil || len(ins) != 1 {
		t.Fatal(err)
	}
	pf, err := e.PromptFetchAs(run, ins[0].Name, ins[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "kid-1", Is: harness.IsChild, FromEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pf.Prompt, "run no further commands and end immediately without a closing summary") {
		t.Fatalf("childRules missing early-end sentence:\n%s", pf.Prompt)
	}
	if !strings.Contains(pf.Delivered, "run no further commands and end immediately") {
		t.Fatalf("childPage missing early-end sentence:\n%s", pf.Delivered)
	}
}
