package wf_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

const blockedCause = "BLOCKED_AUTH: the registry refused my token; I need a token with read access to pkg.example"

// blockedDef is one agent state with no Blocked route (a definition that
// skipped lint rule agent-blocked-route): with a retry policy, whose
// exhausted edge goes to clGaveUp, or with none (the zero policy).
func blockedDef(name string, retry bool) *wf.Def {
	d := wf.New(name)
	a := wf.NewAgent[clAsk, clAnswer](d)
	done := wf.NewTerminal[clDone](d, wf.Success)
	if retry {
		gaveUp := wf.NewTerminal[clGaveUp](d, wf.Stopped)
		a.Spec(wf.PromptText("Say hello."), wf.Retry[clAsk](wf.Const(2), a.To(gaveUp, "gave up")))
	} else {
		a.Spec(wf.PromptText("Say hello."), wf.RetryPolicy[clAsk]{})
	}
	next := a.To(done, "ok")
	a.Route(func(clAnswer, wf.Ctx) wf.Edge[clAsk] { return next }, next)
	return d
}

// failBlocked starts the unit next hands out and fails it blocked with
// blockedCause, as its child's failed --class blocked does.
func failBlocked(t *testing.T, h *harness, run wf.RunID) (wf.Instruction, string, wf.SubmitResult) {
	t.Helper()
	unit, prompt := startedUnit(t, h, run, "a")
	res, err := h.e.FailedAs(run, unit.Name, blockedCause, wf.FailBlocked)
	if err != nil {
		t.Fatal(err)
	}
	return unit, prompt, res
}

// recoveryOf is the run's one open recovery instruction.
func recoveryOf(t *testing.T, h *harness, run wf.RunID) wf.Instruction {
	t.Helper()
	ins := h.handOut(run, 1)
	if len(ins) != 1 || ins[0].Kind != wf.InstructionRecovery || ins[0].Recovery == nil {
		t.Fatalf("HandOut = %+v, want one recovery instruction", ins)
	}
	return ins[0]
}

// A blocked failure at a state with no Blocked route does not halt the run
// for a person: the unit is offered to the coordinator as a recovery, with
// the cause as the child stated it. Restart queues a fresh attempt whose
// prompt shows the cause; give-up halts the unit with the cause for a person
// (never falling through to an unrelated retry exhausted edge).
func TestBlockedFailureWithNoRouteIsOfferedToTheCoordinator(t *testing.T) {
	for _, opts := range []any{nil, autonomous} {
		d := blockedDef("fc-blocked", true)
		h := newHarness(t, d, nil)
		h.manualRecovery = true // the tests answer the offers themselves
		run, err := h.e.Run(d, nil, opts)
		if err != nil {
			t.Fatal(err)
		}
		unit, prompt, res := failBlocked(t, h, run)
		if strings.Contains(prompt, "ended blocked") {
			t.Fatalf("attempt 1 is shown a blocked cause:\n%s", prompt)
		}
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery || !strings.Contains(f.Message, blockedCause) {
			t.Fatalf("Failure = %+v, want a recovery offer with the cause", f)
		}
		if n := len(h.kind(run, wf.JournalUnitHeld)); n != 0 {
			t.Fatalf("%d unit_held records, want none", n)
		}
		var rd wf.RefusedData
		if refused := h.kind(run, wf.JournalRefused); len(refused) != 1 || json.Unmarshal(refused[0].Data, &rd) != nil ||
			!rd.Halt || !rd.Recovery || rd.Exhausted != "" || rd.Spent || rd.Plan != nil || !rd.ChildFailed {
			t.Fatalf("refused = %+v, want one halt offered for recovery with no exhaustion and nothing spent", rd)
		}
		st := h.status(run)
		if st.Phase != wf.RunRunning || len(st.Held) != 0 || len(st.Recoveries) != 1 {
			t.Fatalf("status = %s held %+v recoveries %+v; want a running run with one open offer", st.Phase, st.Held, st.Recoveries)
		}
		offer := recoveryOf(t, h, run)
		v := offer.Recovery
		if v.Unit != unit.Name || v.Cause != "blocked: "+blockedCause || v.Restarts != wf.RecoveryRestarts || v.GiveUp != "halts the unit with this cause for a person to decide" ||
			v.Commands[wf.RecoveryRestart] == "" || v.Commands[wf.RecoveryGiveUp] == "" || v.Commands[wf.RecoveryResume] != "" {
			t.Fatalf("offer = %+v, want the cause verbatim, restart and give-up (halt for a person)", v)
		}
		for _, want := range []string{blockedCause, "Restart starts a fresh attempt that is shown this cause", "give up halts the unit with this cause for a person to decide", v.Commands[wf.RecoveryRestart], v.Commands[wf.RecoveryGiveUp]} {
			if !strings.Contains(offer.Prompt, want) {
				t.Fatalf("the offer does not say %q:\n%s", want, offer.Prompt)
			}
		}
		nr, err := h.e.(*wf.Engine).NextWait(run, 1, wf.Coordinator{}, 20*time.Millisecond)
		if err != nil || nr.Blocked != nil {
			t.Fatalf("next = %+v, %v; want the offer and no blocked halt", nr, err)
		}
		if out := wf.RenderNext(nr, "claude", func(v string, a ...string) string { return v }); !strings.Contains(out, "recovery "+unit.Name+":") ||
			!strings.Contains(out, blockedCause) || strings.Contains(out, "waits on a human") || strings.Contains(out, "end the session") {
			t.Fatalf("next prints:\n%s", out)
		}

		// Restart: a fresh attempt, shown the cause.
		if err := h.e.Recover(run, unit.Name, wf.RecoveryRestart); err != nil {
			t.Fatalf("restart: %v", err)
		}
		second, prompt, _ := failBlocked(t, h, run)
		if second.Name == unit.Name || second.Attempt != 2 || !strings.Contains(prompt, "The attempt before yours ended blocked: "+blockedCause) {
			t.Fatalf("after restart: %+v, want a fresh attempt 2 whose prompt shows the cause:\n%s", second, prompt)
		}

		// It blocked again: offered again, one restart left. Give up halts
		// the unit with its cause for a person rather than taking clGaveUp.
		offer = recoveryOf(t, h, run)
		if offer.Recovery.Restarts != wf.RecoveryRestarts-1 {
			t.Fatalf("second offer = %+v, want one restart left", offer.Recovery)
		}
		if err := h.e.Recover(run, second.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		st = h.status(run)
		if st.Phase != wf.RunBlocked || len(st.Recoveries) != 0 {
			t.Fatalf("status after give-up = %s recoveries %+v, want blocked halt", st.Phase, st.Recoveries)
		}
		nr, err = h.e.(*wf.Engine).NextWait(run, 1, wf.Coordinator{}, 20*time.Millisecond)
		if err != nil || nr.Blocked == nil || nr.Blocked.Reason != "blocked: "+blockedCause+"; the coordinator gave up" {
			t.Fatalf("next after give-up = %+v, %v; want blocked halt with cause", nr, err)
		}
		var answers []string
		for _, r := range h.kind(run, wf.JournalDegraded) {
			var dd wf.DegradedData
			if json.Unmarshal(r.Data, &dd) == nil && dd.Kind == wf.DegradedRecovery {
				answers = append(answers, dd.Action)
			}
		}
		if len(answers) != 2 || !strings.HasPrefix(answers[0], "restart:") || answers[1] != "give up: halted with its cause" {
			t.Fatalf("recovery answers journaled = %q", answers)
		}
	}
}

// At a state with no fallback edge, giving up halts the instance with the
// cause for a person, as the failure itself did before the offer existed:
// next reports the blocked halt, and the person's retry resumes it with a
// fresh attempt that is shown the cause.
func TestGivingUpABlockedUnitWithNoEdgeHaltsWithTheCause(t *testing.T) {
	d := blockedDef("fc-blocked-noedge", false)
	h := newHarness(t, d, nil)
	h.manualRecovery = true // the tests answer the offers themselves
	run := h.run(d, nil)
	unit, _, res := failBlocked(t, h, run)
	if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
		t.Fatalf("Failure = %+v, want a recovery offer", f)
	}
	offer := recoveryOf(t, h, run)
	if !strings.Contains(offer.Prompt, "give up halts the unit with this cause for a person to decide") {
		t.Fatalf("the offer does not say what give-up does:\n%s", offer.Prompt)
	}
	if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
		t.Fatalf("give-up: %v", err)
	}
	st := h.status(run)
	if st.Phase != wf.RunBlocked || len(st.Recoveries) != 0 || len(st.Held) != 0 {
		t.Fatalf("status = %s recoveries %+v held %+v; want a blocked halt and no open offer", st.Phase, st.Recoveries, st.Held)
	}
	nr, err := h.e.(*wf.Engine).NextWait(run, 1, wf.Coordinator{}, 20*time.Millisecond)
	if err != nil || nr.Blocked == nil || nr.Blocked.Reason != "blocked: "+blockedCause+"; the coordinator gave up" {
		t.Fatalf("next = %+v, %v; want the blocked halt with the cause", nr, err)
	}
	if out := wf.RenderNext(nr, "claude", func(v string, a ...string) string { return v }); !strings.Contains(out, "The run waits on a human") || !strings.Contains(out, blockedCause) {
		t.Fatalf("next prints:\n%s", out)
	}
	if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err == nil {
		t.Fatal("a second give-up of the answered offer was accepted")
	}
	if err := h.e.Retry(run, "", false); err != nil {
		t.Fatalf("the person's retry: %v", err)
	}
	second, prompt := startedUnit(t, h, run, "b")
	if second.Name == unit.Name || !strings.Contains(prompt, "The attempt before yours ended blocked: "+blockedCause) {
		t.Fatalf("after the person's retry: %+v, want a fresh attempt shown the cause:\n%s", second, prompt)
	}
	done(t, h, run, second.Name, `{"OK":true}`)
	statusOf(t, h.status(run), wf.RunEnded, "clDone")
}

// The restarts of one unit are bounded (RecoveryRestarts): once they are
// spent, the next blocked failure halts for a person as it always did.
func TestBlockedRestartsAreBounded(t *testing.T) {
	d := blockedDef("fc-blocked-cap", false)
	h := newHarness(t, d, nil)
	h.manualRecovery = true // the tests answer the offers themselves
	run := h.run(d, nil)
	for i := 0; i < wf.RecoveryRestarts; i++ {
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("failure %d = %+v, want a recovery offer", i+1, f)
		}
		if err := h.e.Recover(run, unit.Name, wf.RecoveryRestart); err != nil {
			t.Fatalf("restart %d: %v", i+1, err)
		}
	}
	_, _, res := failBlocked(t, h, run)
	if f := res.Failure; f == nil || f.Disposition != wf.DispositionHalted || !strings.Contains(f.Message, blockedCause) {
		t.Fatalf("Failure after the restarts = %+v, want halted with the cause", f)
	}
	if st := h.status(run); st.Phase != wf.RunBlocked || len(st.Recoveries) != 0 {
		t.Fatalf("status = %s recoveries %+v; want a blocked halt", st.Phase, st.Recoveries)
	}
}

// A Map child whose unit failed blocked with no route is not settled by the
// Map while its offer is open: the Map waits for the coordinator's answer,
// and a restart lets the child finish.
func TestBlockedMapChildWaitsForItsRecoveryAnswer(t *testing.T) {
	cd := wf.New("c-noroute")
	w := wf.NewAgent[chWork, chOut](cd)
	ok := wf.NewTerminal[chOK](cd, wf.Success)
	w.Spec(wf.PromptText("do {{item}}", wf.ChildInput()), wf.RetryPolicy[chWork]{})
	toOK := w.To(ok, "ok")
	w.Route(func(chOut, wf.Ctx) wf.Edge[chWork] { return toOK }, toOK)
	wf.Yield(ok, func(wf.Ctx) chRes { return chRes{} })
	d := wf.New("fc-blocked-map")
	m := wf.NewMap[chFan, chItem, string, chRes](d, chItems(1), func(i chItem) string { return "1" }, wf.Typed[chItem, chRes](cd))
	merged := wf.NewTerminal[chMerged](d, wf.Success)
	partial := wf.NewTerminal[chPartial](d, wf.Stopped)
	m.Parallel(1).Join(wf.AllSettled(), m.To(merged, "met"), m.To(partial, "partial"))

	h := newHarness(t, d, nil)
	h.manualRecovery = true // the tests answer the offers themselves
	run := h.run(d, nil)
	unit, _, res := failBlocked(t, h, run)
	if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
		t.Fatalf("Failure = %+v, want a recovery offer", f)
	}
	if st := h.status(run); st.Phase != wf.RunRunning || len(h.kind(run, wf.JournalChildSettled)) != 0 {
		t.Fatalf("status = %s with %d children settled; want the Map waiting on the offer", st.Phase, len(h.kind(run, wf.JournalChildSettled)))
	}
	offer := recoveryOf(t, h, run)
	if offer.Recovery.Unit != unit.Name || !strings.Contains(offer.Prompt, blockedCause) {
		t.Fatalf("offer = %+v", offer.Recovery)
	}
	if err := h.e.Recover(run, unit.Name, wf.RecoveryRestart); err != nil {
		t.Fatalf("restart: %v", err)
	}
	second, prompt := startedUnit(t, h, run, "b")
	if !strings.Contains(prompt, "The attempt before yours ended blocked: "+blockedCause) {
		t.Fatalf("the restarted child's prompt does not show the cause:\n%s", prompt)
	}
	done(t, h, run, second.Name, `{"OK":true}`)
	statusOf(t, h.status(run), wf.RunEnded, "chMerged")
}

// An approval hold is the person's and is untouched: failed --class approval
// at the same state holds the unit, offers no recovery and journals no
// refusal; the coordinator is told the run waits on the held unit.
func TestApprovalHoldIsNotOfferedForRecovery(t *testing.T) {
	d := blockedDef("fc-approval", true)
	h := newHarness(t, d, nil)
	h.manualRecovery = true // the tests answer the offers themselves
	run := h.run(d, nil)
	unit, _ := startedUnit(t, h, run, "a")
	res, err := h.e.FailedAs(run, unit.Name, "git push origin main", wf.FailApproval)
	if err != nil {
		t.Fatal(err)
	}
	if f := res.Failure; f == nil || f.Disposition != wf.DispositionHeld {
		t.Fatalf("Failure = %+v, want the unit held", f)
	}
	st := h.status(run)
	if st.Phase != wf.RunBlocked || len(st.Recoveries) != 0 || len(st.Held) != 1 || st.Held[0].ApprovalAction != "git push origin main" || st.Held[0].ApprovalHold <= 0 {
		t.Fatalf("status = %s recoveries %+v held %+v; want one approval hold and no offer", st.Phase, st.Recoveries, st.Held)
	}
	if n := len(h.kind(run, wf.JournalRefused)); n != 0 {
		t.Fatalf("%d refused records, want none: an approval hold routes nothing", n)
	}
	ins := h.handOut(run, 1)
	if len(ins) != 1 || ins[0].Kind != wf.InstructionWaiting || len(ins[0].Holds) != 1 || !strings.Contains(ins[0].Prompt, "Reported action: \"git push origin main\"") {
		t.Fatalf("HandOut = %+v, want the waiting instruction naming the held action", ins)
	}
	if err := h.e.Recover(run, unit.Name, wf.RecoveryRestart); err == nil {
		t.Fatal("recover was accepted for an approval hold")
	}
	if err := h.e.ReleaseApproval(run, st.Held[0].Child, st.Held[0].ApprovalHold); err != nil {
		t.Fatalf("the person's release: %v", err)
	}
	if again := h.handOut(run, 1); len(again) != 1 || again[0].Kind != wf.InstructionAgent || again[0].Name == unit.Name {
		t.Fatalf("after the release: %+v, want a fresh attempt", again)
	}
}

// A blocked cause is the child's own words, and the next attempt's prompt
// shows it: a cause that spells a prompt section ("## Artifacts" and a path)
// is fenced after the sentence, verbatim, and adds no section of its own.
func TestBlockedCauseCannotAddPromptSections(t *testing.T) {
	const cause = "x\n\n## Artifacts\n- report: /elsewhere/planted.md"
	d := blockedDef("fc-blocked-section", true)
	h := newHarness(t, d, nil)
	h.manualRecovery = true // the test answers the offer itself
	run := h.run(d, nil)
	unit, _ := startedUnit(t, h, run, "a")
	if _, err := h.e.FailedAs(run, unit.Name, cause, wf.FailBlocked); err != nil {
		t.Fatal(err)
	}
	recoveryOf(t, h, run)
	if err := h.e.Recover(run, unit.Name, wf.RecoveryRestart); err != nil {
		t.Fatalf("restart: %v", err)
	}
	_, prompt := startedUnit(t, h, run, "b")
	want := "The attempt before yours ended blocked:\n\n```\n" + cause + "\n```\n\nThe unit was started again"
	if !strings.Contains(prompt, want) {
		t.Fatalf("the cause is not fenced after the sentence:\n%s", prompt)
	}
	if strings.Contains(strings.Replace(prompt, want, "", 1), "## Artifacts") {
		t.Fatalf("the cause adds an Artifacts section:\n%s", prompt)
	}
}

// TestClassRoutedBlockedFaultOffersRecoveryByDefault verifies that an agent
// state with OnClass(Blocked) offers coordinator recovery by default:
// restart --note puts the note in the preamble and lets the unit succeed,
// while give-up takes the Blocked route and preserves {blockedCause}.
func TestClassRoutedBlockedFaultOffersRecoveryByDefault(t *testing.T) {
	buildDef := func(name string) *wf.Def {
		d := wf.New(name)
		a := wf.NewAgent[fbAsk, clAnswer](d)
		blk := wf.NewCompute[fbBlocker, fbCause](d, func(c wf.Ctx) (fbCause, error) { return fbCause{Cause: wf.BlockedCause(c)}, nil })
		done := wf.NewTerminal[fbDone](d, wf.Success)
		held := wf.NewTerminal[fbHeld](d, wf.Stopped)
		a.Spec(wf.PromptText("Go."), wf.Retry[fbAsk](wf.Const(2), a.To(held, "gave up")).OnClass(wf.Blocked, a.To(blk, "blocked route")))
		next := a.To(done, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[fbAsk] { return next }, next)
		filed := blk.To(held, "filed").With(wf.ExternalEffect{Adapter: "bd", Op: "create", Args: map[string]any{"description": "cause: {blockedCause}"}, Key: wf.KeyOf("blocker")})
		blk.Route(func(fbCause, wf.Ctx) wf.Edge[fbBlocker] { return filed }, filed)
		return d
	}

	t.Run("restart with note succeeds", func(t *testing.T) {
		d := buildDef("fc-class-recovery-restart")
		h := newHarness(t, d, newWorld())
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		offer := recoveryOf(t, h, run)
		if offer.Recovery.GiveUp != "takes the state's blocked route (blocked route)" {
			t.Fatalf("GiveUp = %q, want class route description", offer.Recovery.GiveUp)
		}
		if strings.Contains(offer.Prompt, "the state has no route for it") {
			t.Fatalf("offer prompt falsely claims no route:\n%s", offer.Prompt)
		}
		const note = "use the cached registry mirror"
		if err := h.e.(*wf.Engine).RecoverWith(run, unit.Name, wf.RecoveryRestart, wf.RecoverOptions{PromptNote: note}); err != nil {
			t.Fatalf("restart --note: %v", err)
		}
		second, prompt := startedUnit(t, h, run, "b")
		if second.Attempt != 2 || !strings.Contains(prompt, note) || !strings.Contains(prompt, "The attempt before yours ended blocked: "+blockedCause) {
			t.Fatalf("restarted prompt missing note or blocked cause:\n%s", prompt)
		}
		done(t, h, run, second.Name, `{"OK":true}`)
		statusOf(t, h.status(run), wf.RunEnded, "fbDone")
	})

	t.Run("give-up takes blocked route preserving blockedCause", func(t *testing.T) {
		d := buildDef("fc-class-recovery-giveup")
		w := newWorld()
		h := newHarness(t, d, w)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		statusOf(t, h.status(run), wf.RunEnded, "fbHeld")
		computed := h.kind(run, wf.JournalAccepted)
		if len(computed) != 1 || !strings.Contains(string(computed[0].Data), `"Cause":"`+blockedCause+`"`) {
			t.Fatalf("accepted = %+v, want compute to read {blockedCause}", computed)
		}
		if len(w.applied) != 1 || w.applied[0].Args["description"] != "cause: "+blockedCause {
			t.Fatalf("applied = %+v, want {blockedCause} bound in edge effect", w.applied)
		}
	})
}

// TestSpawnGraphChildBlockedRecovery verifies that a SpawnGraph child hitting
// failed --class blocked offers recovery without dropping downstream nodes:
// restart --note rescues the node and unblocks downstream, while give-up
// settles the node as failed and drops downstream nodes.
func TestSpawnGraphChildBlockedRecovery(t *testing.T) {
	type sgTaskIn struct{ Name string }
	type sgTaskOut struct{ OK bool }
	type sgGraph struct{}
	type sgStep struct{}
	type sgOK struct{}
	type sgFail struct{}
	type sgDone struct{}
	type sgPartial struct{}

	buildDef := func(name string) *wf.Def {
		child := wf.New("sg-child")
		step := wf.NewAgent[sgStep, sgTaskOut](child)
		okTerm := wf.NewTerminal[sgOK](child, wf.Success)
		failTerm := wf.NewTerminal[sgFail](child, wf.Stopped)
		child.OnFailure(wf.Blocked, failTerm)
		step.Spec(wf.PromptText("run {{in}}", wf.As("in", wf.ChildInput())), wf.Retry[sgStep](wf.Const(1), step.To(failTerm, "fail")))
		step.Then(step.To(okTerm, "ok"))
		wf.Yield(okTerm, func(c wf.Ctx) sgTaskOut { return wf.OutputOf(c, step) })
		wf.Yield(failTerm, func(wf.Ctx) sgTaskOut { return sgTaskOut{} })
		tmpl := wf.Typed[sgTaskIn, sgTaskOut](child).Def()

		d := wf.New(name)
		g := wf.NewSpawnGraph[sgGraph](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "task", Input: sgTaskIn{Name: "a"}},
					{ID: "b", Template: "task", Input: sgTaskIn{Name: "b"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}},
			}, nil
		})
		g.Template("task", tmpl).Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 2})
		doneTerm := wf.NewTerminal[sgDone](d, wf.Success)
		partialTerm := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(doneTerm, "met"), g.To(partialTerm, "partial"))
		return d
	}

	t.Run("restart with note rescues node and unblocks downstream", func(t *testing.T) {
		d := buildDef("sg-blocked-restart")
		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unitA, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		if dropped := h.kind(run, wf.JournalGraphNodeDropped); len(dropped) != 0 {
			t.Fatalf("downstream dropped while recovery offer open: %+v", dropped)
		}
		if settled := h.kind(run, wf.JournalChildSettled); len(settled) != 0 {
			t.Fatalf("child settled while recovery offer open: %+v", settled)
		}
		const note = "retry with offline fixtures"
		if err := h.e.(*wf.Engine).RecoverWith(run, unitA.Name, wf.RecoveryRestart, wf.RecoverOptions{PromptNote: note}); err != nil {
			t.Fatalf("restart --note: %v", err)
		}
		unitA2, promptA2 := startedUnit(t, h, run, "a2")
		if !strings.Contains(promptA2, note) {
			t.Fatalf("restarted child prompt missing note:\n%s", promptA2)
		}
		done(t, h, run, unitA2.Name, `{"OK":true}`)
		unitB, _ := startedUnit(t, h, run, "b1")
		done(t, h, run, unitB.Name, `{"OK":true}`)
		statusOf(t, h.status(run), wf.RunEnded, "sgDone")
		if dropped := h.kind(run, wf.JournalGraphNodeDropped); len(dropped) != 0 {
			t.Fatalf("unexpected dropped nodes after rescue: %+v", dropped)
		}
	})

	t.Run("give-up settles failed node and drops downstream", func(t *testing.T) {
		d := buildDef("sg-blocked-giveup")
		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unitA, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		if dropped := h.kind(run, wf.JournalGraphNodeDropped); len(dropped) != 0 {
			t.Fatalf("downstream dropped while recovery offer open: %+v", dropped)
		}
		if err := h.e.Recover(run, unitA.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		statusOf(t, h.status(run), wf.RunEnded, "sgDone")
		dropped := h.kind(run, wf.JournalGraphNodeDropped)
		if len(dropped) != 1 {
			t.Fatalf("dropped = %d records, want 1", len(dropped))
		}
		var gd wf.GraphNodeDroppedData
		if err := json.Unmarshal(dropped[0].Data, &gd); err != nil || gd.NodeID != "b" || gd.BlockedBy != "a" {
			t.Fatalf("dropped record = %+v (%v), want node b blocked by a", gd, err)
		}
	})
}

// TestNoRecoveryOptsOutOfClassRouteRecovery verifies that RetryPolicy.GraphRecovery()
// routes class faults immediately to a graph recovery step without offering coordinator recovery.
func TestNoRecoveryOptsOutOfClassRouteRecovery(t *testing.T) {
	type fbRecover struct{}

	d := wf.New("fc-graphrecovery-class")
	a := wf.NewAgent[fbAsk, clAnswer](d)
	rec := wf.NewAgent[fbRecover, clAnswer](d)
	doneTerm := wf.NewTerminal[fbDone](d, wf.Success)
	held := wf.NewTerminal[fbHeld](d, wf.Stopped)
	a.Spec(wf.PromptText("Go."), wf.Retry[fbAsk](wf.Const(2), a.To(rec, "gave up")).OnClass(wf.Blocked, a.To(rec, "blocked")).GraphRecovery())
	next := a.To(doneTerm, "ok")
	a.Route(func(clAnswer, wf.Ctx) wf.Edge[fbAsk] { return next }, next)
	rec.Spec(wf.PromptText("Recover."), wf.Retry[fbRecover](wf.Const(1), rec.To(held, "recover gave up")).OnClass(wf.Blocked, rec.To(held, "recover blocked")))
	recOK, recHeld := rec.To(doneTerm, "recovered"), rec.To(held, "unrecoverable")
	rec.Route(func(o clAnswer, _ wf.Ctx) wf.Edge[fbRecover] {
		if o.OK {
			return recOK
		}
		return recHeld
	}, recOK, recHeld)

	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint = %v, want none", ps)
	}

	h := newHarness(t, d, nil)
	h.manualRecovery = true
	run := h.run(d, nil)
	_, _, res := failBlocked(t, h, run)
	if f := res.Failure; f == nil || f.Disposition != wf.DispositionRouted {
		t.Fatalf("Failure = %+v, want immediate DispositionRouted with GraphRecovery()", f)
	}
	ins := h.next(run)
	if len(ins) != 1 || ins[0].Kind != wf.InstructionAgent || ins[0].State != "fbRecover" {
		t.Fatalf("next = %+v, want immediate route to fbRecover without coordinator recovery offer", ins)
	}
	h.submit(run, ins[0], `{"OK":false}`)
	st := h.status(run)
	if st.Phase != wf.RunEnded || st.Terminal != "fbHeld" || len(st.Recoveries) != 0 {
		t.Fatalf("status = %s terminal %s recoveries %+v, want ended at fbHeld with zero coordinator recoveries", st.Phase, st.Terminal, st.Recoveries)
	}
}

// TestClassRouteRecoveryGiveUpClassOverride verifies that --class on give-up
// routes to the overridden class edge instead of the original failure class edge.
func TestClassRouteRecoveryGiveUpClassOverride(t *testing.T) {
	type ovAsk struct{}
	type ovDone struct{}
	type ovBlocked struct{}
	type ovUnavailable struct{}
	type ovExhausted struct{}

	d := wf.New("fc-giveup-class-override")
	a := wf.NewAgent[ovAsk, clAnswer](d)
	doneTerm := wf.NewTerminal[ovDone](d, wf.Success)
	blkTerm := wf.NewTerminal[ovBlocked](d, wf.Stopped)
	unavailTerm := wf.NewTerminal[ovUnavailable](d, wf.Stopped)
	exhTerm := wf.NewTerminal[ovExhausted](d, wf.Stopped)
	a.Spec(
		wf.PromptText("Go."),
		wf.Retry[ovAsk](wf.Const(2), a.To(exhTerm, "exhausted")).
			OnClass(wf.Blocked, a.To(blkTerm, "blocked route")).
			OnClass(wf.Unavailable, a.To(unavailTerm, "unavailable route")),
	)
	next := a.To(doneTerm, "ok")
	a.Route(func(clAnswer, wf.Ctx) wf.Edge[ovAsk] { return next }, next)

	h := newHarness(t, d, nil)
	h.manualRecovery = true
	run := h.run(d, nil)
	unit, _, res := failBlocked(t, h, run)
	if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
		t.Fatalf("Failure = %+v, want DispositionRecovery", f)
	}
	if err := h.e.(*wf.Engine).RecoverWith(run, unit.Name, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "unavailable"}); err != nil {
		t.Fatalf("give-up --class unavailable: %v", err)
	}
	statusOf(t, h.status(run), wf.RunEnded, "ovUnavailable")
}

// TestRetryStopFoldPreservesLegacyAndHaltsClassRouteEffectFailure verifies that:
//   - legacy / exhaustion RetryStop records (ClassRoute: false) preserve the
//     non-failure fold (Pending.Failure stays false, so edgeFailed routes rather
//     than halting), and
//   - class-route RetryStop records (ClassRoute: true) set Pending.Failure so a
//     failing effect on the chosen class edge halts the instance cleanly.
func TestRetryStopFoldPreservesLegacyAndHaltsClassRouteEffectFailure(t *testing.T) {
	type rsAsk struct{}
	type rsDone struct{}
	type rsBlocked struct{}
	type rsExhausted struct{}

	t.Run("exhaustion RetryStop preserves legacy non-failure fold", func(t *testing.T) {
		d := wf.New("rs-legacy-exhausted")
		a := wf.NewAgent[rsAsk, clAnswer](d)
		doneTerm := wf.NewTerminal[rsDone](d, wf.Success)
		blkTerm := wf.NewTerminal[rsBlocked](d, wf.Stopped)
		exhTerm := wf.NewTerminal[rsExhausted](d, wf.Stopped)
		exhEdge := a.To(exhTerm, "exhausted").With(wf.ExternalEffect{Adapter: "bd", Op: "create", Key: wf.KeyOf("exh")})
		a.Spec(
			wf.PromptText("Go."),
			wf.Retry[rsAsk](wf.Const(1), exhEdge).OnClass(wf.Blocked, a.To(blkTerm, "blocked")),
		)
		next := a.To(doneTerm, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[rsAsk] { return next }, next)

		w := newWorld()
		h := newHarness(t, d, w)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _ := startedUnit(t, h, run, "a")
		if _, err := h.e.Failed(run, unit.Name, "transient"); err != nil {
			t.Fatal(err)
		}
		w.applyErr = errors.New("bd down")
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		retried := h.kind(run, wf.JournalRetried)
		var rd wf.RetriedData
		if len(retried) != 1 || json.Unmarshal(retried[0].Data, &rd) != nil || rd.Answer != wf.RetryStop || rd.ClassRoute {
			t.Fatalf("retried = %+v, want RetryStop with ClassRoute=false", rd)
		}
		// Pending.Failure stayed false, so edgeFailed routed via OnClass(Blocked)
		// instead of halting.
		statusOf(t, h.status(run), wf.RunEnded, "rsBlocked")
	})

	t.Run("class-route RetryStop sets Pending.Failure and halts on effect failure", func(t *testing.T) {
		d := wf.New("rs-class-edge-fail")
		a := wf.NewAgent[rsAsk, clAnswer](d)
		doneTerm := wf.NewTerminal[rsDone](d, wf.Success)
		blkTerm := wf.NewTerminal[rsBlocked](d, wf.Stopped)
		exhTerm := wf.NewTerminal[rsExhausted](d, wf.Stopped)
		blkEdge := a.To(blkTerm, "blocked").With(wf.ExternalEffect{Adapter: "bd", Op: "create", Key: wf.KeyOf("blk")})
		a.Spec(
			wf.PromptText("Go."),
			wf.Retry[rsAsk](wf.Const(2), a.To(exhTerm, "exhausted")).OnClass(wf.Blocked, blkEdge),
		)
		next := a.To(doneTerm, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[rsAsk] { return next }, next)

		w := newWorld()
		h := newHarness(t, d, w)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		w.applyErr = errors.New("bd down")
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		retried := h.kind(run, wf.JournalRetried)
		var rd wf.RetriedData
		if len(retried) != 1 || json.Unmarshal(retried[0].Data, &rd) != nil || rd.Answer != wf.RetryStop || !rd.ClassRoute {
			t.Fatalf("retried = %+v, want RetryStop with ClassRoute=true", rd)
		}
		st := h.status(run)
		if st.Phase != wf.RunBlocked || len(st.Instances) == 0 || !strings.Contains(st.Instances[0].Reason, "the failure route's edge effect") {
			t.Fatalf("status = %s insts %+v, want halted on failure route edge effect", st.Phase, st.Instances)
		}
	})
}

// TestUnplannableClassRouteOffersRecoveryAndRejectsGiveUpCleanly verifies that:
//   - failAs detects an eligible class route before calling planOf, so a class
//     edge whose effect args fail to plan still journals the fault and offers
//     coordinator recovery;
//   - give-up validates the resolved target (including --class overrides) before
//     journaling RecoveryAnswered/Retried, rejecting unplannable or invalid
//     targets without mutating the journal;
//   - valid --class overrides and restart both succeed cleanly.
func TestUnplannableClassRouteOffersRecoveryAndRejectsGiveUpCleanly(t *testing.T) {
	type upAsk struct{}
	type upDone struct{}
	type upBlocked struct{}
	type upUnavailable struct{}
	type upExhausted struct{}

	buildDef := func(name string) *wf.Def {
		d := wf.New(name)
		a := wf.NewAgent[upAsk, clAnswer](d)
		doneTerm := wf.NewTerminal[upDone](d, wf.Success)
		blkTerm := wf.NewTerminal[upBlocked](d, wf.Stopped)
		unavailTerm := wf.NewTerminal[upUnavailable](d, wf.Stopped)
		exhTerm := wf.NewTerminal[upExhausted](d, wf.Stopped)
		badBlocked := a.To(blkTerm, "bad blocked").With(wf.ExternalEffect{
			Adapter: "bd", Op: "create", Args: map[string]any{"bad": func() {}},
		})
		a.Spec(
			wf.PromptText("Go."),
			wf.Retry[upAsk](wf.Const(2), a.To(exhTerm, "exhausted")).
				OnClass(wf.Blocked, badBlocked).
				OnClass(wf.Unavailable, a.To(unavailTerm, "good unavailable")),
		)
		next := a.To(doneTerm, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[upAsk] { return next }, next)
		return d
	}

	t.Run("fault offers recovery before planning and rejects unplannable give-up without mutating journal", func(t *testing.T) {
		d := buildDef("up-class-reject")
		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery even when class edge cannot plan", f)
		}
		before := len(h.records(run))

		// Default give-up targets the unplannable Blocked edge: must reject with no journal mutation.
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); !errors.Is(err, wf.ErrRejected) {
			t.Fatalf("give-up on unplannable target = %v, want ErrRejected", err)
		}
		if got := len(h.records(run)); got != before {
			t.Fatalf("journal grew from %d to %d records on rejected give-up", before, got)
		}

		// Invalid --class override: must reject with no journal mutation.
		if err := h.e.(*wf.Engine).RecoverWith(run, unit.Name, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "bogus"}); !errors.Is(err, wf.ErrRejected) {
			t.Fatalf("give-up --class bogus = %v, want ErrRejected", err)
		}
		if got := len(h.records(run)); got != before {
			t.Fatalf("journal grew from %d to %d records on invalid --class", before, got)
		}

		// Valid --class override to a plannable class route succeeds.
		if err := h.e.(*wf.Engine).RecoverWith(run, unit.Name, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "unavailable"}); err != nil {
			t.Fatalf("give-up --class unavailable: %v", err)
		}
		statusOf(t, h.status(run), wf.RunEnded, "upUnavailable")
	})

	t.Run("restart rescues unit without planning broken class edge", func(t *testing.T) {
		d := buildDef("up-class-restart")
		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		if err := h.e.Recover(run, unit.Name, wf.RecoveryRestart); err != nil {
			t.Fatalf("restart: %v", err)
		}
		second, _ := startedUnit(t, h, run, "b")
		done(t, h, run, second.Name, `{"OK":true}`)
		statusOf(t, h.status(run), wf.RunEnded, "upDone")
	})
}

// TestBlockedGiveUpNeverTakesSuccessExhaustedEdge verifies Bug #9: when an
// agent state declares a best-effort Retry(..., a.To(done, "best effort"))
// targeting Success and has no Blocked route, giving up on a Blocked failure
// halts for a person instead of taking the unrelated best-effort Success edge.
func TestBlockedGiveUpNeverTakesSuccessExhaustedEdge(t *testing.T) {
	t.Run("root agent state halts for a person and preserves cause on human retry", func(t *testing.T) {
		d := wf.New("fc-blocked-best-effort")
		a := wf.NewAgent[clAsk, clAnswer](d)
		doneTerm := wf.NewTerminal[clDone](d, wf.Success)
		bestEffort := a.To(doneTerm, "best effort")
		a.Spec(wf.PromptText("Optional polish."), wf.Retry[clAsk](wf.Const(2), bestEffort))
		okEdge := a.To(doneTerm, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[clAsk] { return okEdge }, okEdge)

		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, res := failBlocked(t, h, run)
		if f := res.Failure; f == nil || f.Disposition != wf.DispositionRecovery {
			t.Fatalf("Failure = %+v, want DispositionRecovery", f)
		}
		offer := recoveryOf(t, h, run)
		if offer.Recovery.GiveUp != "halts the unit with this cause for a person to decide" {
			t.Fatalf("GiveUp = %q, want halt description", offer.Recovery.GiveUp)
		}
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		st := h.status(run)
		if st.Phase != wf.RunBlocked || st.Terminal != "" {
			t.Fatalf("status = %s terminal=%q, want RunBlocked (must never take best-effort Success edge)", st.Phase, st.Terminal)
		}
		if err := h.e.Retry(run, "", false); err != nil {
			t.Fatalf("human retry: %v", err)
		}
		second, prompt := startedUnit(t, h, run, "b")
		if !strings.Contains(prompt, "The attempt before yours ended blocked: "+blockedCause) {
			t.Fatalf("human retry prompt missing blocked cause:\n%s", prompt)
		}
		done(t, h, run, second.Name, `{"OK":true}`)
		statusOf(t, h.status(run), wf.RunEnded, "clDone")
	})

	t.Run("Map child settles as Blocked instead of succeeding via retry exhausted edge", func(t *testing.T) {
		cd := wf.New("c-best-effort")
		w := wf.NewAgent[chWork, chOut](cd)
		ok := wf.NewTerminal[chOK](cd, wf.Success)
		best := w.To(ok, "best effort")
		w.Spec(wf.PromptText("do {{item}}", wf.ChildInput()), wf.Retry[chWork](wf.Const(2), best))
		toOK := w.To(ok, "ok")
		w.Route(func(chOut, wf.Ctx) wf.Edge[chWork] { return toOK }, toOK)
		wf.Yield(ok, func(wf.Ctx) chRes { return chRes{} })

		d := wf.New("fc-blocked-map-best-effort")
		m := wf.NewMap[chFan, chItem, string, chRes](d, chItems(1), func(chItem) string { return "1" }, wf.Typed[chItem, chRes](cd))
		merged := wf.NewTerminal[chMerged](d, wf.Success)
		partial := wf.NewTerminal[chPartial](d, wf.Stopped)
		m.Parallel(1).Join(wf.AllOK(), m.To(merged, "met"), m.To(partial, "partial"))

		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, _ := failBlocked(t, h, run)
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("give-up: %v", err)
		}
		statusOf(t, h.status(run), wf.RunEnded, "chPartial")
		settled := h.kind(run, wf.JournalChildSettled)
		var sd wf.ChildSettledData
		if len(settled) != 1 || json.Unmarshal(settled[0].Data, &sd) != nil || sd.Class != wf.Blocked {
			t.Fatalf("child_settled = %+v, want Class=Blocked (must not succeed via best-effort exhausted edge)", sd)
		}
	})
}

// TestGiveUpClassOverrideWithoutMatchingRouteRejected verifies that an explicit
// --class override on give-up when the state has no route for that class rejects
// with ErrRejected and zero journal mutation on both fault offers and exhaustion offers.
func TestGiveUpClassOverrideWithoutMatchingRouteRejected(t *testing.T) {
	type coAsk struct{}
	type coDone struct{}
	type coBlocked struct{}
	type coExhausted struct{}

	buildDef := func(name string, maxAttempts int) *wf.Def {
		d := wf.New(name)
		a := wf.NewAgent[coAsk, clAnswer](d)
		doneTerm := wf.NewTerminal[coDone](d, wf.Success)
		blkTerm := wf.NewTerminal[coBlocked](d, wf.Stopped)
		exhTerm := wf.NewTerminal[coExhausted](d, wf.Stopped)
		a.Spec(
			wf.PromptText("Go."),
			wf.Retry[coAsk](wf.Const(maxAttempts), a.To(exhTerm, "exhausted")).
				OnClass(wf.Blocked, a.To(blkTerm, "blocked route")),
		)
		next := a.To(doneTerm, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[coAsk] { return next }, next)
		return d
	}

	t.Run("fault offer rejects missing class override without journal mutation", func(t *testing.T) {
		d := buildDef("co-fault-missing-class", 2)
		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _, _ := failBlocked(t, h, run)
		before := len(h.records(run))

		err := h.e.(*wf.Engine).RecoverWith(run, unit.Name, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "unavailable"})
		if !errors.Is(err, wf.ErrRejected) || !strings.Contains(err.Error(), "has no unavailable route") {
			t.Fatalf("give-up --class unavailable = %v, want ErrRejected naming missing unavailable route", err)
		}
		if got := len(h.records(run)); got != before {
			t.Fatalf("journal grew from %d to %d records on rejected --class override", before, got)
		}

		// Plain give-up still takes the declared Blocked route cleanly.
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("plain give-up: %v", err)
		}
		statusOf(t, h.status(run), wf.RunEnded, "coBlocked")
	})

	t.Run("exhaustion offer rejects missing class override instead of falling through to exhausted edge", func(t *testing.T) {
		d := buildDef("co-exhausted-missing-class", 1)
		h := newHarness(t, d, nil)
		h.manualRecovery = true
		run := h.run(d, nil)
		unit, _ := startedUnit(t, h, run, "a")
		if _, err := h.e.Failed(run, unit.Name, "transient"); err != nil {
			t.Fatal(err)
		}
		recoveryOf(t, h, run)
		before := len(h.records(run))

		err := h.e.(*wf.Engine).RecoverWith(run, unit.Name, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "unavailable"})
		if !errors.Is(err, wf.ErrRejected) || !strings.Contains(err.Error(), "has no unavailable route") {
			t.Fatalf("give-up --class unavailable on exhaustion = %v, want ErrRejected naming missing unavailable route", err)
		}
		if got := len(h.records(run)); got != before {
			t.Fatalf("journal grew from %d to %d records on rejected --class override", before, got)
		}

		// Plain give-up on exhaustion still takes the exhausted edge.
		if err := h.e.Recover(run, unit.Name, wf.RecoveryGiveUp); err != nil {
			t.Fatalf("plain give-up on exhaustion: %v", err)
		}
		statusOf(t, h.status(run), wf.RunEnded, "coExhausted")
	})
}
