package wf_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func idempotentBuild(c *wf.Command[cRun]) { keyedBuild(c); c.Idempotent() }

// intentData decodes the run's effect_intent records in order.
func intentData(t *testing.T, c *crashHarness, run wf.RunID) ([]wf.JournalRecord, []wf.EffectIntentData) {
	t.Helper()
	recs := c.kind(run, wf.JournalEffectIntent)
	out := make([]wf.EffectIntentData, len(recs))
	for i, r := range recs {
		if err := json.Unmarshal(r.Data, &out[i]); err != nil {
			t.Fatal(err)
		}
	}
	return recs, out
}

// crashAgain lets the open intent's next apply die before its result is
// journaled, then resumes on a fresh engine.
func crashAgain(t *testing.T, c *crashHarness, run wf.RunID) {
	t.Helper()
	c.e = wf.NewEngine(c.cj, c.reg, wf.EngineOptions{Defs: []*wf.Def{c.d}, Clock: func() time.Time { return c.now }})
	c.cj.armed = true
	if _, err := c.e.Next(run, ""); !errors.Is(err, errCrash) {
		t.Fatalf("Next error = %v, want the re-run to crash", err)
	}
	c.resume()
}

// One crash: the idempotent command re-runs for free, as a fresh
// effect_intent naming the open one, with no Check and no attempt spent.
func TestIdempotentCrashRerunIsJournaledAndFree(t *testing.T) {
	w := newWorld()
	c, run := crashedCommand(t, w, nil, idempotentBuild)
	w.runs = []wf.RunResult{{Exit: 0}}
	if ins := c.next(run); len(ins) != 0 {
		t.Fatalf("instructions = %+v, want none", ins)
	}
	statusOf(t, c.status(run), wf.RunEnded, "cOK")
	if w.appliedCount() != 2 || w.checks != 0 {
		t.Fatalf("applied = %d, checks = %d, want one re-run and no Check", w.appliedCount(), w.checks)
	}
	recs, data := intentData(t, c, run)
	if len(data) != 2 || data[1].Rerun == nil || !data[1].Rerun.Inline || data[1].Rerun.Of != recs[0].Seq || data[1].Rerun.Crashed != 1 {
		t.Fatalf("effect_intent records = %+v, want a fresh inline re-run of %d", data, recs[0].Seq)
	}
	if recs[1].Attempt != recs[0].Attempt {
		t.Fatalf("re-run attempt = %d, want %d: a crash re-run spends no attempt", recs[1].Attempt, recs[0].Attempt)
	}
	if res := resultsOf(t, c.harness, run); len(res) != 1 || res[0].Intent != recs[1].Seq {
		t.Fatalf("effect_result = %+v, want the re-run's own result", res)
	}
}

// Two crashes: the re-run's intent is found open with one crashed apply
// counted, the bound. Recovery asks the key's Check and honours done; nothing
// is applied again.
func TestIdempotentSecondCrashGoesToCheck(t *testing.T) {
	uncertainRoute := func(c *wf.Command[cRun], fail *wf.Terminal[cFail]) wf.RetryPolicy[cRun] {
		return wf.Retry[cRun](wf.Const(2), c.To(fail, "gave up")).OnClass(wf.Uncertain, c.To(fail, "uncertain"))
	}
	crashedTwice := func(t *testing.T, w *world, retry func(*wf.Command[cRun], *wf.Terminal[cFail]) wf.RetryPolicy[cRun]) (*crashHarness, wf.RunID) {
		t.Helper()
		c, run := crashedCommand(t, w, retry, idempotentBuild)
		crashAgain(t, c, run)
		if w.appliedCount() != 2 || w.checks != 0 {
			t.Fatalf("applied = %d, checks = %d after the second crash, want 2 and 0", w.appliedCount(), w.checks)
		}
		return c, run
	}
	t.Run("landed is done with no re-run", func(t *testing.T) {
		w := newWorld()
		w.status["build/t1"] = wf.EffectDone
		c, run := crashedTwice(t, w, nil)
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "cOK")
		if w.appliedCount() != 2 || w.checks != 1 {
			t.Fatalf("applied = %d, checks = %d, want 2 and one Check", w.appliedCount(), w.checks)
		}
		recs, _ := intentData(t, c, run)
		if res := resultsOf(t, c.harness, run); len(res) != 1 || res[0].Intent != recs[1].Seq || res[0].Outcome != "done" {
			t.Fatalf("effect_result = %+v, want the re-run settled done by Check", res)
		}
	})
	t.Run("not done is Uncertain: the bound applies nothing", func(t *testing.T) {
		w := newWorld()
		w.status["build/t1"] = wf.EffectNotDone
		c, run := crashedTwice(t, w, uncertainRoute)
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "cFail")
		if w.appliedCount() != 2 || w.checks != 1 {
			t.Fatalf("applied = %d, checks = %d, want 2 and one Check", w.appliedCount(), w.checks)
		}
		if recs, _ := intentData(t, c, run); len(recs) != 2 {
			t.Fatalf("effect_intent records = %d, want 2: nothing is journaled or applied at the bound", len(recs))
		}
	})
	t.Run("unknown takes the Uncertain route", func(t *testing.T) {
		w := newWorld()
		c, run := crashedTwice(t, w, uncertainRoute)
		if ins := c.next(run); len(ins) != 0 {
			t.Fatalf("instructions = %+v, want none: the Uncertain route is taken", ins)
		}
		statusOf(t, c.status(run), wf.RunEnded, "cFail")
		if w.appliedCount() != 2 || w.checks != 1 {
			t.Fatalf("applied = %d, checks = %d, want 2 and one Check", w.appliedCount(), w.checks)
		}
	})
	t.Run("unknown without a route is manual verification", func(t *testing.T) {
		w := newWorld()
		c, run := crashedTwice(t, w, nil)
		ins := c.next(run)
		recs, _ := intentData(t, c, run)
		if len(ins) != 1 || ins[0].Kind != wf.InstructionManualVerification || ins[0].Effect != recs[1].Seq {
			t.Fatalf("instructions = %+v, want manual verification of the re-run %d", ins, recs[1].Seq)
		}
		if w.appliedCount() != 2 {
			t.Fatalf("applied = %d, want 2", w.appliedCount())
		}
	})
}
