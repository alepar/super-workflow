package wf_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	faOwn       struct{}
	faOwnUnc    struct{}
	faDefault   struct{}
	faHeld      struct{}
	faStop      struct{}
	faUncertain struct{}
	faStopped   struct{}
	faDone      struct{}
)

// edgesOf is the inspected edges of state, by label.
func edgesOf(t *testing.T, d *wf.Def, state string) map[string]wf.EdgeView {
	t.Helper()
	for _, s := range wf.Inspect(d).States {
		if s.Name == state {
			out := map[string]wf.EdgeView{}
			for _, e := range s.Edges {
				out[e.Label] = e
			}
			return out
		}
	}
	t.Fatalf("no state %s", state)
	return nil
}

// OnFailureAs(Uncertain, Blocked) gives every state without an Uncertain route
// of its own an Uncertain edge to its Blocked route's target, with that
// route's effects: its own Blocked route, or the definition default. A state
// with its own Uncertain route keeps it, and a state with no Blocked route
// gets none.
func TestOnFailureAsTakesEachStatesOwnRoute(t *testing.T) {
	d := wf.New("as")
	spent := d.Counter("spent")
	own := wf.NewCompute[faOwn](d, func(wf.Ctx) (int, error) { return 0, nil })
	ownUnc := wf.NewCompute[faOwnUnc](d, func(wf.Ctx) (int, error) { return 0, nil })
	byDefault := wf.NewCompute[faDefault](d, func(wf.Ctx) (int, error) { return 0, nil })
	stop := wf.NewTerminal[faStop](d, wf.Stopped)
	uncertain := wf.NewTerminal[faUncertain](d, wf.Stopped)
	stopped := wf.NewTerminal[faStopped](d, wf.Stopped)
	done := wf.NewTerminal[faDone](d, wf.Success)
	own.ThenTo(ownUnc, "next")
	ownUnc.ThenTo(byDefault, "next")
	byDefault.ThenTo(done, "done")
	own.Retry(wf.Attempts(1, own.To(stop, "own gave up")).OnClass(wf.Blocked, own.To(stop, "own blocked: hand back").With(spent.Inc())))
	ownUnc.Retry(wf.Attempts(1, ownUnc.To(stop, "gave up")).OnClass(wf.Blocked, ownUnc.To(stop, "blocked")).
		OnClass(wf.Uncertain, ownUnc.To(uncertain, "its own uncertain route")))
	d.OnFailure(wf.Blocked, stopped)
	d.OnFailureAs(wf.Uncertain, wf.Blocked)
	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("lint: %v", ps)
	}

	alias := edgesOf(t, d, "faOwn")["uncertain as blocked: own blocked: hand back"]
	if alias.To != "faStop" || alias.Class != "uncertain" || !slices.Contains(alias.Effects, "inc spent") {
		t.Errorf("faOwn's uncertain edge = %+v, want the own Blocked route's target and effects", alias)
	}
	ownEdges := edgesOf(t, d, "faOwnUnc")
	if e, ok := ownEdges["its own uncertain route"]; !ok || e.To != "faUncertain" {
		t.Errorf("faOwnUnc edges = %v, want its own Uncertain route kept", ownEdges)
	}
	for label := range ownEdges {
		if strings.HasPrefix(label, "uncertain as blocked") {
			t.Errorf("faOwnUnc gained %q though it routes Uncertain itself", label)
		}
	}
	if e := edgesOf(t, d, "faDefault")["uncertain as blocked: default blocked route"]; e.To != "faStopped" || e.Class != "uncertain" {
		t.Errorf("faDefault's uncertain edge = %+v, want the default Blocked route's target", e)
	}

	// No Blocked route at all: nothing is added.
	bare := wf.New("bare")
	held := wf.NewCompute[faHeld](bare, func(wf.Ctx) (int, error) { return 0, nil })
	held.ThenTo(wf.NewTerminal[faDone](bare, wf.Success), "done")
	bare.OnFailureAs(wf.Uncertain, wf.Blocked)
	for label, e := range edgesOf(t, bare, "faHeld") {
		if e.Class == "uncertain" {
			t.Errorf("faHeld gained %q with no Blocked route to take", label)
		}
	}
}

// Misuse is a build problem: accepted on either side, a class aliased to
// itself, or a declaration after the definition was used.
func TestOnFailureAsMisuse(t *testing.T) {
	for name, declare := range map[string]func(*wf.Def){
		"accepted":      func(d *wf.Def) { d.OnFailureAs(wf.Accepted, wf.Blocked) },
		"as accepted":   func(d *wf.Def) { d.OnFailureAs(wf.Uncertain, wf.Accepted) },
		"its own class": func(d *wf.Def) { d.OnFailureAs(wf.Blocked, wf.Blocked) },
		"after use": func(d *wf.Def) {
			_ = wf.Inspect(d)
			d.OnFailureAs(wf.Uncertain, wf.Blocked)
		},
	} {
		d := wf.New("misuse")
		s := wf.NewCompute[faOwn](d, func(wf.Ctx) (int, error) { return 0, nil })
		s.ThenTo(wf.NewTerminal[faDone](d, wf.Success), "done")
		declare(d)
		if ps := d.Lint(); len(ps) == 0 || ps[0].Rule != wf.RuleBuild || !strings.Contains(ps[0].Msg, "OnFailureAs") {
			t.Errorf("%s: lint %v, want an OnFailureAs build problem", name, ps)
		}
	}
}

// At runtime a keyed command crashed past the engine's bound is Uncertain,
// and with OnFailureAs(Uncertain, Blocked) it takes the state's Blocked
// route, with the failure's reasons and no attempt spent, instead of waiting
// for manual verification.
func TestOnFailureAsRoutesAnUncertainEffect(t *testing.T) {
	w := newWorld()
	w.status["build/t1"] = wf.EffectNotDone
	d, cmd := commandDef(func(c *wf.Command[cRun], fail *wf.Terminal[cFail]) wf.RetryPolicy[cRun] {
		return wf.Retry[cRun](wf.Const(2), c.To(fail, "gave up")).OnClass(wf.Blocked, c.To(fail, "blocked: hand back"))
	})
	keyedBuild(cmd)
	d.OnFailureAs(wf.Uncertain, wf.Blocked)
	c := newCrashHarness(t, d, w, wf.JournalEffectResult)
	run := c.run(d, map[string]string{"topic": "t1"})
	c.cj.armed = true
	if _, err := c.e.Next(run, ""); !errors.Is(err, errCrash) {
		t.Fatalf("Next error = %v, want the crash", err)
	}
	c.resume()
	crashAgain(t, c, run)
	if ins := c.next(run); len(ins) != 0 {
		t.Fatalf("instructions = %+v, want none: the Blocked route is taken, no manual verification", ins)
	}
	statusOf(t, c.status(run), wf.RunEnded, "cFail")
	uncertainRefusal(t, c.harness, run)
	var took bool
	for _, r := range c.kind(run, wf.JournalRefused) {
		var rd wf.RefusedData
		if err := json.Unmarshal(r.Data, &rd); err != nil {
			t.Fatal(err)
		}
		if rd.Plan == nil || len(rd.Reasons) == 0 {
			t.Fatalf("refused = %+v, want a planned route carrying the failure's reasons", rd)
		}
		for _, step := range rd.Plan.Steps {
			took = took || step.Label == "uncertain as blocked: blocked: hand back"
		}
	}
	if !took {
		t.Fatalf("refused records %v: want the plan through %q", c.kind(run, wf.JournalRefused), "uncertain as blocked: blocked: hand back")
	}
}

type faSeen struct{}

// The alias route's target reads the failure's reasons as its BlockedCause,
// as the Blocked route's target does: a workflow that tells a failed write
// from an agent's report by the cause sees an Uncertain write the same way.
func TestOnFailureAsGivesTheTargetTheBlockedCause(t *testing.T) {
	w := newWorld()
	w.status["build/t1"] = wf.EffectNotDone
	d := wf.New("command")
	d.Param("topic")
	exits := wf.NewEnum(d, "c-exit", cExit(0), cExit(1))
	cmd := wf.NewCommand[cRun](d, "make", "{topic}")
	ok := wf.NewTerminal[cOK](d, wf.Success)
	fail := wf.NewTerminal[cFail](d, wf.Stopped)
	seen := wf.NewCompute[faSeen](d, func(c wf.Ctx) (string, error) { return wf.BlockedCause(c), nil })
	seen.ThenTo(fail, "cause read")
	cmd.RouteCases(wf.Cases[cRun, wf.RunResult](wf.ExitAs[cExit], exits,
		wf.On(cExit(0), cmd.To(ok, "passes")),
		wf.On(cExit(1), cmd.To(fail, "fails"))))
	cmd.Retry(wf.Retry[cRun](wf.Const(2), cmd.To(fail, "gave up")).OnClass(wf.Blocked, cmd.To(seen, "blocked: read the cause")))
	keyedBuild(cmd)
	d.OnFailureAs(wf.Uncertain, wf.Blocked)
	c := newCrashHarness(t, d, w, wf.JournalEffectResult)
	run := c.run(d, map[string]string{"topic": "t1"})
	c.cj.armed = true
	if _, err := c.e.Next(run, ""); !errors.Is(err, errCrash) {
		t.Fatalf("Next error = %v, want the crash", err)
	}
	c.resume()
	crashAgain(t, c, run)
	if ins := c.next(run); len(ins) != 0 {
		t.Fatalf("instructions = %+v, want none", ins)
	}
	statusOf(t, c.status(run), wf.RunEnded, "cFail")
	refused := c.kind(run, wf.JournalRefused)
	if len(refused) != 1 {
		t.Fatalf("refused = %+v, want one", refused)
	}
	var rd wf.RefusedData
	if err := json.Unmarshal(refused[0].Data, &rd); err != nil {
		t.Fatal(err)
	}
	if refused[0].Class != wf.Uncertain || rd.RoutedAs != wf.Blocked || len(rd.Reasons) == 0 {
		t.Fatalf("refused = %+v class %s, want Uncertain routed as Blocked with its reasons", rd, refused[0].Class)
	}
	var cause string
	for _, r := range c.kind(run, wf.JournalAccepted) {
		if r.State == "faSeen" {
			var a struct{ Output string }
			if err := json.Unmarshal(r.Data, &a); err != nil {
				t.Fatal(err)
			}
			cause = a.Output
		}
	}
	if want := strings.Join(rd.Reasons, "; "); cause != want {
		t.Fatalf("the alias target read BlockedCause %q, want the failure's reasons %q", cause, want)
	}
}
