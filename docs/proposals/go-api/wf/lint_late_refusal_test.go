package wf_test

import (
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	lrMake  struct{}
	lrCheck struct{}
	lrFix   struct{}
	lrDone  struct{}
	lrStop  struct{}
)

// lateRefusalDef is Make (agent) -> Check -> Done, with Check's red result
// wired by shape: "stop" ends the run, "sendback" returns the work to Make,
// "repair" loops through a second agent, "unreachable" keeps the stop but
// marks it Unreachable. compute makes Check a compute instead of a command.
func lateRefusalDef(shape string, compute bool, returns int) *wf.Def {
	d := wf.New("late-" + shape)
	mk := wf.NewAgent[lrMake, string](d)
	done := wf.NewTerminal[lrDone](d, wf.Success)
	stop := wf.NewTerminal[lrStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	if returns >= 0 {
		d.Returns(wf.Const(returns))
	}
	mk.Spec(wf.PromptText("make"), wf.Retry(wf.Const(1), mk.To(stop, "gave up")))
	if compute {
		ck := wf.NewCompute[lrCheck, bool](d, func(wf.Ctx) (bool, error) { return true, nil })
		mk.Then(mk.To(ck, "made"))
		ck.Retry(wf.Attempts(2, ck.To(stop, "work refused")))
		ck.Then(ck.To(done, "ok"))
		return d
	}
	ck := wf.NewCommand[lrCheck](d, "make", "test")
	mk.Then(mk.To(ck, "made"))
	green := ck.To(done, "green")
	red := ck.To(stop, "red")
	switch shape {
	case "sendback":
		red = ck.SendBack(mk, "return", func(r wf.RunResult) []string { return []string{"red"} }, wf.Const(1),
			ck.To(stop, "still red").Ends(wf.Stopped, "the work was returned once and is still red"))
	case "repair":
		fix := wf.NewAgent[lrFix, string](d)
		fix.Spec(wf.PromptText("fix"), wf.Retry(wf.Const(1), fix.To(stop, "fix gave up")))
		fix.Then(fix.To(ck, "fixed"))
		red = ck.To(fix, "red")
	case "unreachable":
		red = red.Unreachable("the suite is empty in this fixture")
	}
	ck.RouteExit(green, red)
	return d
}

func lateRefusals(t *testing.T, d *wf.Def) []wf.Problem {
	t.Helper()
	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint = %v, want none: the note must not fail a definition", ps)
	}
	var out []wf.Problem
	for _, p := range d.Notes() {
		if p.Rule == wf.RuleLateRefusal {
			out = append(out, p)
		}
	}
	return out
}

// A command that judges after an agent's turn, whose red result only stops
// the run, is noted with the state, the producer and the edge.
func TestLateRefusalNotesACommandThatOnlyStops(t *testing.T) {
	ns := lateRefusals(t, lateRefusalDef("stop", false, -1))
	if len(ns) != 1 || ns[0].Path != "late-stop/lrCheck" || ns[0].Severity != wf.SeverityNote {
		t.Fatalf("notes = %v, want one late-refusal note at late-stop/lrCheck", ns)
	}
	for _, want := range []string{"lrMake", `"red" -> lrStop`, "lrCheck.SendBack", "wf.Check"} {
		if !strings.Contains(ns[0].Msg, want) {
			t.Errorf("message %q does not name %q", ns[0].Msg, want)
		}
	}
}

// A route back to an agent (a send-back, or a loop through a repairing
// agent) and an edge declared Unreachable are not noted.
func TestLateRefusalQuietWhenTheWorkCanReturn(t *testing.T) {
	for _, shape := range []string{"sendback", "repair", "unreachable"} {
		if ns := lateRefusals(t, lateRefusalDef(shape, false, -1)); len(ns) != 0 {
			t.Errorf("%s: notes = %v, want none", shape, ns)
		}
	}
}

// A compute may raise wf.Reject, which lint cannot see: it is noted only
// when the definition switched automatic returns off.
func TestLateRefusalComputeOnlyWithReturnsOff(t *testing.T) {
	if ns := lateRefusals(t, lateRefusalDef("stop", true, -1)); len(ns) != 0 {
		t.Errorf("default returns: notes = %v, want none", ns)
	}
	ns := lateRefusals(t, lateRefusalDef("stop", true, 0))
	if len(ns) != 1 || !strings.Contains(ns[0].Msg, `"work refused" -> lrStop`) || !strings.Contains(ns[0].Msg, "d.Returns") {
		t.Fatalf("returns off: notes = %v, want one naming the exhausted edge and d.Returns", ns)
	}
}

// A command with no agent upstream judges no agent's work.
func TestLateRefusalNeedsAnUpstreamAgent(t *testing.T) {
	d := wf.New("late-noagent")
	ck := wf.NewCommand[lrCheck](d, "make", "test")
	done := wf.NewTerminal[lrDone](d, wf.Success)
	stop := wf.NewTerminal[lrStop](d, wf.Stopped)
	ck.RouteExit(ck.To(done, "green"), ck.To(stop, "red"))
	if ns := lateRefusals(t, d); len(ns) != 0 {
		t.Errorf("notes = %v, want none", ns)
	}
}

// An agent's not-met report is its Blocked class; a Blocked route that
// Def.OnFailureAs added counts as that route for agent-blocked-route.
func TestAgentBlockedRouteCountsAnOnFailureAsAlias(t *testing.T) {
	build := func(alias bool) *wf.Def {
		d := wf.New("blocked-alias")
		a := wf.NewAgent[lrMake, string](d)
		done := wf.NewTerminal[lrDone](d, wf.Success)
		stop := wf.NewTerminal[lrStop](d, wf.Stopped)
		if alias {
			d.OnFailureAs(wf.Blocked, wf.Uncertain)
		}
		a.Spec(wf.PromptText("p"), wf.Retry(wf.Const(1), a.To(stop, "gave up")).OnClass(wf.Uncertain, a.To(stop, "uncertain")))
		a.Then(a.To(done, "done"))
		return d
	}
	fires := func(d *wf.Def) bool {
		for _, p := range d.Lint() {
			if p.Rule == wf.RuleAgentBlockedRoute {
				return true
			}
		}
		return false
	}
	if !fires(build(false)) {
		t.Fatal("an agent with no Blocked route must fail agent-blocked-route")
	}
	if fires(build(true)) {
		t.Fatal("a Blocked route aliased by OnFailureAs must satisfy agent-blocked-route")
	}
}
