package wftest

import (
	"encoding/json"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	loopSiteWork struct{}
	loopSiteDone struct{}
)

// A run that keeps recovering one command's open intents is filed at the
// command's state, not at the definition's name: the journal ends in that
// state's effect_intent. The engine no longer loops on an open intent by
// itself (a second crashed apply is Uncertain), so the loop here is one the
// workflow owns: the world crashes every apply, its Check always answers not
// done, and the state's Uncertain route leads back to the same state.
func TestLoopFindingNamesTheOpenIntentState(t *testing.T) {
	factory := func() *Sim {
		d := wf.New("loop-site")
		w := wf.NewCommand[loopSiteWork](d, "work").Key("work")
		ok := wf.NewTerminal[loopSiteDone](d, wf.Success)
		w.Then(w.To(ok, "worked"))
		w.Retry(wf.Retry[loopSiteWork](wf.Const(2), w.To(ok, "gave up")).OnClass(wf.Uncertain, w.To(w, "again")))
		world := NewWorld()
		world.setEffect("shell", "run", wf.KeyOf("work"), wf.EffectNotDone)
		OnApply(world, func(e wf.ExternalEffect) { panic(crashSignal{e.Adapter, e.Op}) })
		return New(d, WithWorld(world))
	}
	res := Fuzz(factory, FuzzConfig{Seed: 1, MaxSteps: 32})
	if res.Finding == nil {
		t.Fatalf("no finding; want a loop at the command state: %s", res)
	}
	if res.Finding.Rule != "loops-unbounded" || res.Finding.State != "loop-site/loopSiteWork" {
		t.Fatalf("finding = %+v, want loops-unbounded at loop-site/loopSiteWork", res.Finding)
	}
	// Each visit applies twice and then takes the route: the engine's bound
	// holds inside the workflow's loop.
	visits, crashed := 0, 0
	for _, r := range res.Trace.Journal() {
		if r.Kind == wf.JournalRefused && r.Class == wf.Uncertain {
			visits++
		}
		if r.Kind != wf.JournalEffectIntent {
			continue
		}
		var d wf.EffectIntentData
		if err := json.Unmarshal(r.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Rerun != nil {
			crashed = max(crashed, d.Rerun.Crashed)
		}
	}
	if visits < 2 || crashed != 1 {
		t.Fatalf("Uncertain routes taken = %d, highest Crashed = %d, want the route taken repeatedly and no intent past Crashed 1", visits, crashed)
	}
}
