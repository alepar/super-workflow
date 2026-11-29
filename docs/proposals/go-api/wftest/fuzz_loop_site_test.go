package wftest

import (
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	loopSiteWork struct{}
	loopSiteDone struct{}
)

// A run that keeps recovering one open command intent is filed at the
// command's state, not at the definition's name: the journal ends in that
// state's effect_intent. The world crashes every apply and its Check always
// answers not done, so a keyed command is re-applied after every crash.
func TestLoopFindingNamesTheOpenIntentState(t *testing.T) {
	factory := func() *Sim {
		d := wf.New("loop-site")
		w := wf.NewCommand[loopSiteWork](d, "work").Key("work")
		ok := wf.NewTerminal[loopSiteDone](d, wf.Success)
		w.Then(w.To(ok, "worked"))
		world := NewWorld()
		world.setEffect("shell", "run", wf.KeyOf("work"), wf.EffectNotDone)
		OnApply(world, func(e wf.ExternalEffect) { panic(crashSignal{e.Adapter, e.Op}) })
		return New(d, WithWorld(world))
	}
	res := Fuzz(factory, FuzzConfig{Seed: 1, MaxSteps: 32})
	if res.Finding == nil {
		t.Fatalf("no finding; want a loop at the command state")
	}
	if res.Finding.Rule != "loops-unbounded" || res.Finding.State != "loop-site/loopSiteWork" {
		t.Fatalf("finding = %+v, want loops-unbounded at loop-site/loopSiteWork", res.Finding)
	}
}
