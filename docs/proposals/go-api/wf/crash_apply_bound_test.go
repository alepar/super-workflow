package wf_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// wantRerun fails unless got is an Inline re-run of intent of carrying crashed.
func wantRerun(t *testing.T, what string, got *wf.EffectRerun, of int64, crashed int) {
	t.Helper()
	if got == nil || !got.Inline || got.Of != of || got.Crashed != crashed {
		t.Fatalf("%s Rerun = %+v, want an Inline re-run of %d with Crashed %d", what, got, of, crashed)
	}
}

// uncertainRefusal is the run's one refused record, which must be Uncertain
// and spend no attempt.
func uncertainRefusal(t *testing.T, h *harness, run wf.RunID) {
	t.Helper()
	refused := h.kind(run, wf.JournalRefused)
	if len(refused) != 1 || refused[0].Class != wf.Uncertain {
		t.Fatalf("refused = %+v, want one Uncertain record", refused)
	}
	var d wf.RefusedData
	if err := json.Unmarshal(refused[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Spent || refused[0].Attempt != 1 {
		t.Fatalf("refused = %+v at attempt %d, want no attempt spent", d, refused[0].Attempt)
	}
}

func cmdUncertainRoute(c *wf.Command[cRun], fail *wf.Terminal[cFail]) wf.RetryPolicy[cRun] {
	return wf.Retry[cRun](wf.Const(2), c.To(fail, "gave up")).OnClass(wf.Uncertain, c.To(fail, "uncertain"))
}

// A key-only command whose Check always answers not done (the shell runtime's
// answer for every keyed command) and whose apply stops the coordinator every
// time: the first recovery applies it once more as a fresh Inline intent, the
// second applies nothing.
func TestKeyOnlyCrashedApplyIsBounded(t *testing.T) {
	crashedTwice := func(t *testing.T, retry func(*wf.Command[cRun], *wf.Terminal[cFail]) wf.RetryPolicy[cRun]) (*crashHarness, wf.RunID, []wf.JournalRecord) {
		t.Helper()
		w := newWorld()
		w.status["build/t1"] = wf.EffectNotDone
		c, run := crashedCommand(t, w, retry, keyedBuild)
		crashAgain(t, c, run)
		recs, data := intentData(t, c, run)
		if len(data) != 2 || data[0].Rerun != nil {
			t.Fatalf("effect_intent records = %+v, want the first intent and one re-run", data)
		}
		wantRerun(t, "the first recovery's", data[1].Rerun, recs[0].Seq, 1)
		if recs[1].Attempt != recs[0].Attempt {
			t.Fatalf("re-run attempt = %d, want %d: a crash re-run spends no attempt", recs[1].Attempt, recs[0].Attempt)
		}
		if w.appliedCount() != 2 || w.checks != 1 {
			t.Fatalf("applied = %d, checks = %d after the first recovery, want 2 and 1", w.appliedCount(), w.checks)
		}
		return c, run, recs
	}
	atBound := func(t *testing.T, c *crashHarness, run wf.RunID) {
		t.Helper()
		if recs, _ := intentData(t, c, run); len(recs) != 2 || c.w.appliedCount() != 2 {
			t.Fatalf("effect_intent records = %d, applied = %d, want 2 and 2: nothing is applied at the bound", len(recs), c.w.appliedCount())
		}
	}
	t.Run("the Uncertain route is taken with no attempt spent", func(t *testing.T) {
		c, run, _ := crashedTwice(t, cmdUncertainRoute)
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "cFail")
		atBound(t, c, run)
		uncertainRefusal(t, c.harness, run)
		if c.w.checks != 2 {
			t.Fatalf("checks = %d, want 2: the bound asks Check once more", c.w.checks)
		}
	})
	t.Run("without a route it is manual verification of the newest intent", func(t *testing.T) {
		c, run, recs := crashedTwice(t, nil)
		before := len(c.records(run))
		for i := 0; i < 3; i++ {
			ins := c.next(run)
			if len(ins) != 1 || ins[0].Kind != wf.InstructionManualVerification || ins[0].Effect != recs[1].Seq {
				t.Fatalf("call %d: instructions = %+v, want manual verification of the re-run %d", i, ins, recs[1].Seq)
			}
		}
		atBound(t, c, run)
		if len(c.records(run)) != before {
			t.Fatalf("records %d -> %d: a held effect appends nothing", before, len(c.records(run)))
		}
		if err := settleAs(c.e, run, recs[0].Seq, false); !errors.Is(err, wf.ErrRejected) {
			t.Fatalf("settling the superseded intent %d: %v, want it rejected", recs[0].Seq, err)
		}
		// Not applied: the keyed command is issued again once, on a new chain.
		if err := settleAs(c.e, run, recs[1].Seq, false); err != nil {
			t.Fatal(err)
		}
		c.next(run)
		statusOf(t, c.status(run), wf.RunEnded, "cOK")
		_, data := intentData(t, c, run)
		if len(data) != 3 || data[2].Rerun != nil || c.w.appliedCount() != 3 {
			t.Fatalf("effect_intent records = %+v, applied = %d, want a third intent with no Rerun, applied once", data, c.w.appliedCount())
		}
	})
	t.Run("a done Check at the bound settles", func(t *testing.T) {
		c, run, recs := crashedTwice(t, cmdUncertainRoute)
		c.w.status["build/t1"] = wf.EffectDone
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "cOK")
		atBound(t, c, run)
		if res := resultsOf(t, c.harness, run); len(res) != 1 || res[0].Intent != recs[1].Seq || res[0].Outcome != "done" {
			t.Fatalf("effect_result = %+v, want the re-run settled done by Check", res)
		}
	})
}

// appendIntent appends an effect_intent to the run's journal as an earlier
// engine version would have written it, stamped like the record like.
func appendIntent(t *testing.T, j wf.Journal, like wf.JournalRecord, d wf.EffectIntentData) {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	rec := like
	rec.Seq, rec.Data = 0, raw
	unlock, err := j.Lock(like.Run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := j.Append(rec); err != nil {
		t.Fatal(err)
	}
}

// A run held under v0.4.25 to v0.4.27 with an idempotent command looping: its
// Inline re-run is open with no Crashed, and each recovery re-applied it under
// that seq. It reads Crashed 0, gets one more free re-run and then stops.
func TestHeldInlineRerunWithoutCrashedStopsWithinTwoRecoveries(t *testing.T) {
	w := newWorld()
	w.status["build/t1"] = wf.EffectNotDone
	c, run := crashedCommand(t, w, cmdUncertainRoute, idempotentBuild)
	recs, data := intentData(t, c, run)
	appendIntent(t, c.j, recs[0], wf.EffectIntentData{Command: true, Effect: data[0].Effect,
		Rerun: &wf.EffectRerun{Of: recs[0].Seq, Reason: "the coordinator stopped", Inline: true}})
	held := c.kind(run, wf.JournalEffectIntent)[1].Seq

	crashAgain(t, c, run)
	recs, data = intentData(t, c, run)
	if len(data) != 3 {
		t.Fatalf("effect_intent records = %+v, want one more re-run", data)
	}
	wantRerun(t, "the upgraded engine's", data[2].Rerun, held, 1)
	if w.appliedCount() != 2 || w.checks != 0 {
		t.Fatalf("applied = %d, checks = %d, want one more free re-run with no Check", w.appliedCount(), w.checks)
	}
	if ins := c.next(run); len(ins) != 0 {
		t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
	}
	statusOf(t, c.status(run), wf.RunEnded, "cFail")
	uncertainRefusal(t, c.harness, run)
	if recs, _ := intentData(t, c, run); len(recs) != 3 || w.appliedCount() != 2 {
		t.Fatalf("effect_intent records = %d, applied = %d, want 3 and 2: the second recovery applies nothing", len(recs), w.appliedCount())
	}
}

// boundDetDef is detDef's idempotent detached command, with an Uncertain route
// when route is set.
func boundDetDef(route bool) *wf.Def {
	d := wf.New("detached")
	d.Param("topic")
	exits := wf.NewEnum(d, "d-exit", dExit(0), dExit(1), dExit(124), dExit(125))
	cmd := wf.NewCommand[dRun](d, "make", "{topic}")
	ok := wf.NewTerminal[dOK](d, wf.Success)
	fail := wf.NewTerminal[dFail](d, wf.Stopped)
	cmd.Key("build", "{topic}").Idempotent().Detached(time.Minute)
	cmd.RouteCases(wf.Cases[dRun, wf.RunResult](wf.ExitAs[dExit], exits,
		wf.On(dExit(0), cmd.To(ok, "passes")),
		wf.On(dExit(1), cmd.To(fail, "fails")),
		wf.On(dExit(124), cmd.To(fail, "timed out")),
		wf.On(dExit(125), cmd.To(fail, "runner failed"))))
	if route {
		cmd.Retry(wf.Retry[dRun](wf.Const(2), cmd.To(fail, "gave up")).OnClass(wf.Uncertain, cmd.To(fail, "uncertain")))
	}
	return d
}

// detCrash is a detached-command harness whose journal can stop the
// coordinator before an effect_result is written.
type detCrash struct {
	*harness
	cj   *crashJournal
	opts wf.EngineOptions
	d    *wf.Def
}

func newDetCrash(t *testing.T, d *wf.Def, w *world, fr wf.EffectRunner) *detCrash {
	t.Helper()
	opts := detOpts(t, fr)
	h := newHarnessOpts(t, d, w, opts)
	c := &detCrash{harness: h, cj: &crashJournal{Journal: h.j, kind: wf.JournalEffectResult}, opts: opts, d: d}
	c.opts.Clock, c.opts.Defs = func() time.Time { return h.now }, []*wf.Def{d}
	return c
}

// crash drives the run on a fresh engine and expects the next apply to stop
// it before its result is journaled.
func (c *detCrash) crash(run wf.RunID) {
	c.t.Helper()
	c.e = wf.NewEngine(c.cj, c.reg, c.opts)
	c.cj.armed = true
	if _, err := c.e.Next(run, ""); !errors.Is(err, errCrash) {
		c.t.Fatalf("Next error = %v, want the apply to crash", err)
	}
	c.e = wf.NewEngine(c.j, c.reg, c.opts)
}

// A detached idempotent command stepped down to in-process, whose apply stops
// the coordinator every time. The stepped-down intent is never applied under
// its own seq: it journals an Inline re-run with Crashed 0, which gets one
// free re-run and no more.
func TestSteppedDownCrashedApplyIsBounded(t *testing.T) {
	crashedTwice := func(t *testing.T, route bool) (*detCrash, wf.RunID, *world, []int64) {
		t.Helper()
		notLaunched := fmt.Errorf("%w: launcher failed", wf.ErrNotLaunched)
		lr, w := &ladderRunner{detRunner: newDetRunner(), mode: wf.DetachProcess, fail: map[string]error{wf.DetachProcess: notLaunched}}, newWorld()
		w.status["build/build"] = wf.EffectNotDone
		d := boundDetDef(route)
		c := newDetCrash(t, d, w, lr)
		c.e = wf.NewEngine(c.cj, c.reg, c.opts)
		run := c.run(d, map[string]string{"topic": "build"})
		c.crash(run)
		seqs, data := intentsOf(t, c.harness, run)
		if len(data) != 3 || data[1].Mode != wf.DetachNone || data[1].Rerun == nil || data[1].Rerun.Inline || data[1].Rerun.Of != seqs[0] {
			t.Fatalf("effect_intent records = %v %+v, want the launch, its stepped-down re-run and that re-run's in-process intent", seqs, data)
		}
		wantRerun(t, "the stepped-down re-run's in-process", data[2].Rerun, seqs[1], 0)
		if w.appliedCount() != 1 {
			t.Fatalf("applied = %d, want the one in-process apply", w.appliedCount())
		}
		c.crash(run)
		seqs, data = intentsOf(t, c.harness, run)
		if len(data) != 4 {
			t.Fatalf("effect_intent records = %v %+v, want one free re-run", seqs, data)
		}
		wantRerun(t, "the free", data[3].Rerun, seqs[2], 1)
		if w.appliedCount() != 2 || w.checks != 0 {
			t.Fatalf("applied = %d, checks = %d, want 2 and no Check before the bound", w.appliedCount(), w.checks)
		}
		return c, run, w, seqs
	}
	t.Run("the Uncertain route is taken with no attempt spent", func(t *testing.T) {
		c, run, w, _ := crashedTwice(t, true)
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "dFail")
		uncertainRefusal(t, c.harness, run)
		if seqs, _ := intentsOf(t, c.harness, run); len(seqs) != 4 || w.appliedCount() != 2 {
			t.Fatalf("effect_intent records = %d, applied = %d, want 4 and 2: nothing is applied at the bound", len(seqs), w.appliedCount())
		}
	})
	t.Run("without a route it is manual verification of the newest intent", func(t *testing.T) {
		c, run, w, seqs := crashedTwice(t, false)
		ins := onlyInstruction(t, c.next(run), wf.InstructionManualVerification)
		if ins.Effect != seqs[3] {
			t.Fatalf("manual verification of effect %d, want the newest intent %d", ins.Effect, seqs[3])
		}
		if got, _ := intentsOf(t, c.harness, run); len(got) != 4 || w.appliedCount() != 2 {
			t.Fatalf("effect_intent records = %d, applied = %d, want 4 and 2: nothing is applied at the bound", len(got), w.appliedCount())
		}
		if err := settleAs(c.e, run, seqs[1], false); !errors.Is(err, wf.ErrRejected) {
			t.Fatalf("settling the superseded intent %d: %v, want it rejected", seqs[1], err)
		}
	})
}

// A run held under v0.4.25 to v0.4.27 with a stepped-down re-run looping: the
// re-run is open and each recovery applied it under its own seq, which reads
// the same as one still waiting. It is applied once more as an Inline intent
// with Crashed 0, that intent gets its one free re-run, and the run stops.
func TestHeldSteppedDownRerunStops(t *testing.T) {
	fr, w := &ladderRunner{detRunner: newDetRunner()}, newWorld()
	w.status["build/build"] = wf.EffectNotDone
	d := boundDetDef(true)
	c := newDetCrash(t, d, w, fr)
	run := c.run(d, map[string]string{"topic": "build"})
	c.next(run)
	first := c.kind(run, wf.JournalEffectIntent)[0]
	var launch wf.EffectIntentData
	if err := json.Unmarshal(first.Data, &launch); err != nil {
		t.Fatal(err)
	}
	fr.set(first.Seq, wf.DetachedDead, wf.RunResult{})
	appendIntent(t, c.j, first, wf.EffectIntentData{Command: true, Effect: launch.Effect, Mode: wf.DetachNone,
		Rerun: &wf.EffectRerun{Of: first.Seq, Pid: 100, Pgid: 100, Reason: "detached runner died"}})
	held := c.kind(run, wf.JournalEffectIntent)[1].Seq

	for i, of := range []int64{held, 0} {
		c.crash(run)
		seqs, data := intentsOf(t, c.harness, run)
		if len(data) != 3+i || w.appliedCount() != 1+i {
			t.Fatalf("recovery %d: effect_intent records = %v, applied = %d, want %d and %d", i+1, seqs, w.appliedCount(), 3+i, 1+i)
		}
		if of == 0 {
			of = seqs[len(seqs)-2]
		}
		wantRerun(t, fmt.Sprintf("recovery %d's", i+1), data[len(data)-1].Rerun, of, i)
	}
	if ins := c.next(run); len(ins) != 0 {
		t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
	}
	statusOf(t, c.status(run), wf.RunEnded, "dFail")
	uncertainRefusal(t, c.harness, run)
	if seqs, _ := intentsOf(t, c.harness, run); len(seqs) != 4 || w.appliedCount() != 2 || fr.startCount() != 1 {
		t.Fatalf("effect_intent records = %d, applied = %d, launches = %d, want 4, 2 and 1: the third recovery applies nothing", len(seqs), w.appliedCount(), fr.startCount())
	}
}

func edgeUncertainRoute(a *wf.Agent[eA, eOut], bad *wf.Terminal[eBad]) wf.RetryPolicy[eA] {
	return wf.Retry[eA](wf.Const(2), a.To(bad, "gave up")).OnClass(wf.Uncertain, a.To(bad, "uncertain effect"))
}

// A keyed edge effect whose Check answers not done and whose apply stops the
// coordinator every time: the first recovery applies it once more as a fresh
// Inline intent at the same index, the second applies nothing. An open edge
// intent recorded by an earlier version has this shape too (no Rerun), so a
// held run that is looping stops the same way.
func TestKeyedEdgeEffectCrashedApplyIsBounded(t *testing.T) {
	crashedTwice := func(t *testing.T, retry func(*wf.Agent[eA, eOut], *wf.Terminal[eBad]) wf.RetryPolicy[eA]) (*crashHarness, wf.RunID, []wf.JournalRecord) {
		t.Helper()
		d, _ := effectDef(retry, mergeEffect(wf.KeyOf("merge", "feat")))
		w := newWorld()
		w.status["merge/feat"] = wf.EffectNotDone
		c := newCrashHarness(t, d, w, wf.JournalEffectResult)
		run := c.run(d, nil)
		c.crashAt(run, `{}`)
		// The first recovery's apply stops the coordinator too.
		crashAgain(t, c, run)
		recs, data := intentData(t, c, run)
		if len(data) != 2 || data[0].Rerun != nil || data[1].Index != data[0].Index || data[1].Command {
			t.Fatalf("effect_intent records = %+v, want the first intent and one re-apply at its index", data)
		}
		wantRerun(t, "the first recovery's", data[1].Rerun, recs[0].Seq, 1)
		if w.appliedCount() != 2 {
			t.Fatalf("applied = %d after the first recovery, want 2", w.appliedCount())
		}
		return c, run, recs
	}
	atBound := func(t *testing.T, c *crashHarness, run wf.RunID) {
		t.Helper()
		if recs, _ := intentData(t, c, run); len(recs) != 2 || c.w.appliedCount() != 2 {
			t.Fatalf("effect_intent records = %d, applied = %d, want 2 and 2: nothing is applied at the bound", len(recs), c.w.appliedCount())
		}
	}
	t.Run("the Uncertain route is taken with no attempt spent", func(t *testing.T) {
		c, run, _ := crashedTwice(t, edgeUncertainRoute)
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "eBad")
		atBound(t, c, run)
		uncertainRefusal(t, c.harness, run)
	})
	t.Run("without a route it is manual verification of the newest intent", func(t *testing.T) {
		c, run, recs := crashedTwice(t, nil)
		before := len(c.records(run))
		for i := 0; i < 3; i++ {
			ins := c.next(run)
			if len(ins) != 1 || ins[0].Kind != wf.InstructionManualVerification || ins[0].Effect != recs[1].Seq {
				t.Fatalf("call %d: instructions = %+v, want manual verification of the re-apply %d", i, ins, recs[1].Seq)
			}
		}
		atBound(t, c, run)
		if len(c.records(run)) != before {
			t.Fatalf("records %d -> %d: a held effect appends nothing", before, len(c.records(run)))
		}
		if err := settleAs(c.e, run, recs[0].Seq, true); !errors.Is(err, wf.ErrRejected) {
			t.Fatalf("settling the superseded intent %d: %v, want it rejected", recs[0].Seq, err)
		}
		if err := settleAs(c.e, run, recs[1].Seq, true); err != nil {
			t.Fatal(err)
		}
		statusOf(t, c.status(run), wf.RunEnded, "eDone")
	})
	t.Run("a done Check at the bound settles", func(t *testing.T) {
		c, run, recs := crashedTwice(t, edgeUncertainRoute)
		c.w.status["merge/feat"] = wf.EffectDone
		c.next(run)
		statusOf(t, c.status(run), wf.RunEnded, "eDone")
		atBound(t, c, run)
		res := resultsOf(t, c.harness, run)
		if len(res) != 1 || res[0].Intent != recs[1].Seq || res[0].Outcome != "done" {
			t.Fatalf("effect_result = %+v, want the re-apply settled done by Check", res)
		}
	})
}
