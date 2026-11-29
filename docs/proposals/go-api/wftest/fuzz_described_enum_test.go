package wftest_test

import (
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type (
	deSeat  struct{}
	deLocal struct{}
	deOther struct{}
)

type deKind string

type deOut struct {
	Kind deKind `json:"kind"`
}

// A workflow that describes an enum and fuzzes it (sw-7tuq): the agent's
// output schema carries Enum.Describe's anyOf branches, and the fuzzer draws
// the field from them, reaching both routes with no schema finding.
func TestFuzzDescribedEnumOutput(t *testing.T) {
	d := wf.New("described-enum")
	kinds := wf.NewEnum(d, "de-kind", deKind("local"), deKind("redesign")).
		Describe("local", "fix the finding where it is").
		Describe("redesign", "change the decision that owns it")
	seat := wf.NewAgent[deSeat, deOut](d)
	local := wf.NewTerminal[deLocal](d, wf.Success)
	other := wf.NewTerminal[deOther](d, wf.Success)
	seat.Spec(wf.PromptText("Decide."), wf.Retry[deSeat](wf.Const(1), seat.To(local, "gave up")))
	seat.RouteCases(wf.Cases(func(o deOut) deKind { return o.Kind }, kinds,
		wf.On(deKind("local"), seat.To(local, "local")), wf.On(deKind("redesign"), seat.To(other, "redesign"))))
	ends := map[string]bool{}
	for seed := int64(0); seed < 8 && len(ends) < 2; seed++ {
		got := wftest.Fuzz(func() *wftest.Sim { return wftest.New(d) }, wftest.FuzzConfig{MaxSteps: 8, FailPercent: -1, Seed: seed})
		if got.Finding != nil {
			t.Fatalf("seed %d: finding %v", seed, got.Finding)
		}
		ends[got.Status.Terminal] = true
	}
	if !ends["deLocal"] || !ends["deOther"] {
		t.Fatalf("terminals reached %v, want both described values drawn", ends)
	}
}
