package wf_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	e6ChildDone struct{}
	e6Sub       struct{}
	e6Check     struct{}
	e6Cmd       struct{}
	e6Comp      struct{}
	e6RefAgent  struct{}
	e6RetryA    struct{}
	e6Fallback  struct{}
	e6OkEnd     struct{}
	e6BadEnd    struct{}
)

func TestExampleChildResultCalibration(t *testing.T) {
	child := wf.New("e6-child")
	cdone := wf.NewTerminal[e6ChildDone](child, wf.Success)
	wf.Yield(cdone, func(wf.Ctx) string { return "live-child" })

	d := wf.New("e6-example-child")
	sub := wf.NewSub[e6Sub, string, string](d, wf.Typed[string, string](child), func(wf.Ctx) string { return "in" })
	current := wf.NewAgent[e6Check, string](d)
	done, bad := twoTerminals(d)
	d.OnFailure(wf.Blocked, bad)
	sub.Exits(wf.OnExit[e6ChildDone](sub.To(current, "next")))
	current.Spec(
		wf.PromptText("check"),
		wf.Retry[e6Check](wf.Const(1), current.To(bad, "exhausted")),
		wf.Checkf("matches-child", func(out string, c wf.Ctx) error {
			if wf.ChildResult(c, sub) != out {
				return fmt.Errorf("child mismatch")
			}
			return nil
		}),
	)
	current.Then(current.To(done, "done"))

	ex := wf.ExampleChildResult(sub, "override-child")
	if !strings.HasPrefix(ex.String(), "ChildResult(") {
		t.Fatalf("ExampleChildResult.String() = %q, want ChildResult(...) prefix", ex.String())
	}

	h := newHarness(t, d, nil)
	run := h.run(d, nil)
	ins := h.next(run)
	if len(ins) != 1 {
		t.Fatalf("next = %v", ins)
	}
	before := h.records(run)
	refusals, err := h.e.(*wf.Engine).CheckOutput(run, ins[0].Name, json.RawMessage(`"override-child"`), "matches-child", ex)
	if err != nil || len(refusals) != 0 {
		t.Fatalf("CheckOutput with ExampleChildResult refused: %v %v", refusals, err)
	}
	refusals, err = h.e.(*wf.Engine).CheckOutput(run, ins[0].Name, json.RawMessage(`"live-child"`), "matches-child")
	if err != nil || len(refusals) != 0 {
		t.Fatalf("CheckOutput without override refused: %v %v", refusals, err)
	}
	if !reflect.DeepEqual(before, h.records(run)) {
		t.Fatal("ExampleChildResult mutated journal")
	}
}

func TestCommandOutputOfReadsRunResult(t *testing.T) {
	d := wf.New("e6-cmd-output")
	cmd := wf.NewCommand[e6Cmd](d, "echo", "hi")
	comp := wf.NewCompute[e6Comp, string](d, func(c wf.Ctx) (string, error) {
		rr := wf.CommandOutputOf(c, cmd)
		return fmt.Sprintf("exit=%d stdout=%s stderr=%s", rr.Exit, rr.Stdout, rr.Stderr), nil
	})
	done, bad := twoTerminals(d)
	d.OnFailure(wf.Blocked, bad)
	cmd.Then(cmd.To(comp, "ran"))
	comp.Then(comp.To(done, "ok"))

	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint: %v", ps)
	}

	w := newWorld()
	w.runs = []wf.RunResult{{Exit: 0, Stdout: "hello", Stderr: "warn"}}
	h := newHarness(t, d, w)
	run := h.run(d, nil)
	h.next(run)
	status, err := h.e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if status.Outcome != wf.Success {
		t.Fatalf("outcome = %v, want success", status.Outcome)
	}
	var got string
	for _, r := range h.kind(run, wf.JournalAccepted) {
		if r.State == "e6Comp" {
			var ad wf.AcceptedData
			if err := json.Unmarshal(r.Data, &ad); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(ad.Output, &got); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got != "exit=0 stdout=hello stderr=warn" {
		t.Fatalf("CommandOutputOf produced %q, want %q", got, "exit=0 stdout=hello stderr=warn")
	}
}

func TestLastRefusalInputInTemplateAndText(t *testing.T) {
	for _, mode := range []string{"template", "text"} {
		t.Run(mode, func(t *testing.T) {
			d := wf.New("e6-last-refusal-" + mode)
			a := wf.NewAgent[e6RefAgent, string](d)
			done, bad := twoTerminals(d)
			d.OnFailure(wf.Blocked, bad)

			var prompt wf.Prompt
			if mode == "template" {
				assetsDir := t.TempDir()
				if err := os.WriteFile(filepath.Join(assetsDir, "retry.tmpl.md"), []byte("Work.\n\n{{#if present lastRefusal}}\nPrior refusals:\n\n{{#each lastRefusal as reason}}\n{{reason}}\n\n{{/each}}\n{{else}}\nFirst attempt.\n{{/if}}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				d.Assets(assetsDir)
				prompt = wf.PromptTemplate("{assets}/retry.tmpl.md", wf.LastRefusal())
			} else {
				prompt = wf.PromptText("Work.\n{{lastRefusal}}", wf.LastRefusal())
			}

			a.Spec(
				prompt,
				wf.Retry[e6RefAgent](wf.Const(2), a.To(bad, "exhausted")).NoRecovery(),
				wf.Checkf("must-be-good", func(out string, _ wf.Ctx) error {
					if out != "good" {
						return fmt.Errorf("expected good, got %s", out)
					}
					return nil
				}),
			)
			a.Then(a.To(done, "ok"))

			if ps := d.Lint(); len(ps) != 0 {
				t.Fatalf("Lint: %v", ps)
			}

			h := newHarness(t, d, nil)
			run := h.run(d, nil)
			first := h.next(run)[0]
			if mode == "template" {
				if !strings.Contains(first.Prompt, "First attempt.") || strings.Contains(first.Prompt, "Prior refusals:") {
					t.Fatalf("attempt 1 prompt = %q", first.Prompt)
				}
			} else {
				if first.Inputs["lastRefusal"] != "" {
					t.Fatalf("attempt 1 lastRefusal = %q, want empty", first.Inputs["lastRefusal"])
				}
			}

			// Submit a refused value; attempt 2 should expose the refusal reason via LastRefusal().
			h.submit(run, first, `"nope"`)
			second := h.next(run)[0]
			if !strings.Contains(second.Prompt, "expected good, got nope") {
				t.Fatalf("attempt 2 prompt missing refusal reason:\n%s", second.Prompt)
			}
			if mode == "template" && !strings.Contains(second.Prompt, "Prior refusals:") {
				t.Fatalf("attempt 2 template prompt did not enter #if lastRefusal:\n%s", second.Prompt)
			}
			if mode == "text" && !strings.Contains(second.Inputs["lastRefusal"], "expected good, got nope") {
				t.Fatalf("attempt 2 text input = %q", second.Inputs["lastRefusal"])
			}

			h.submit(run, second, `"good"`)
			st, err := h.e.Status(run)
			if err != nil || st.Outcome != wf.Success {
				t.Fatalf("final status = %+v, %v", st, err)
			}
		})
	}
}

func TestRetryRouteDynamicExhaustionEdge(t *testing.T) {
	makeDef := func(offCandidate bool) *wf.Def {
		d := wf.New("e6-retry-route")
		mode := d.Param("mode")
		a := wf.NewAgent[e6RetryA, string](d)
		done := wf.NewTerminal[e6OkEnd](d, wf.Success)
		fallback := wf.NewTerminal[e6Fallback](d, wf.Partial)
		bad := wf.NewTerminal[e6BadEnd](d, wf.Stopped)
		d.OnFailure(wf.Blocked, bad)

		toFallback := a.To(fallback, "fallback")
		toBad := a.To(bad, "stop")
		undeclared := a.To(done, "undeclared")

		a.Spec(
			wf.PromptText("work"),
			wf.RetryRoute[e6RetryA](wf.Const(1), func(c wf.Ctx) wf.Edge[e6RetryA] {
				if offCandidate {
					return undeclared
				}
				if c.Param(mode) == "fallback" {
					return toFallback
				}
				return toBad
			}, toFallback, toBad).NoRecovery(),
			wf.Checkf("always-refuse", func(string, wf.Ctx) error {
				return fmt.Errorf("not ready")
			}),
		)
		a.Then(a.To(done, "ok"))
		return d
	}

	d := makeDef(false)
	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint: %v", ps)
	}
	rv := wf.Inspect(d).States[0].Retry
	if rv == nil || !reflect.DeepEqual(rv.ExhaustedCandidates, []string{"fallback", "stop"}) {
		t.Fatalf("RetryView = %+v", rv)
	}
	if de, err := d.DeadEnds(nil); err != nil || len(de) == 0 {
		t.Fatalf("DeadEnds = %v, %v; expected exhaustion candidates", de, err)
	}

	// Verify runtime routes to each candidate dynamically based on Ctx.
	for _, tc := range []struct {
		mode string
		want wf.Outcome
	}{
		{"fallback", wf.Partial},
		{"stop", wf.Stopped},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			h := newHarness(t, d, nil)
			run := h.run(d, map[string]string{"mode": tc.mode})
			in := h.next(run)[0]
			h.submit(run, in, `"bad"`)
			st, err := h.e.Status(run)
			if err != nil {
				t.Fatal(err)
			}
			if st.Outcome != tc.want {
				t.Fatalf("mode=%s outcome=%v, want %v", tc.mode, st.Outcome, tc.want)
			}
		})
	}

	// Returning an edge outside declared candidates halts cleanly instead of taking it.
	badDef := makeDef(true)
	h := newHarness(t, badDef, nil)
	run := h.run(badDef, map[string]string{"mode": "fallback"})
	in := h.next(run)[0]
	h.submit(run, in, `"bad"`)
	st, err := h.e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != wf.RunBlocked || len(st.Instances) == 0 || !strings.Contains(st.Instances[0].Reason, "outside its declared candidates") {
		t.Fatalf("off-candidate exhaustion status = %+v", st)
	}

	// Lint catches nil fn, empty candidates, and zero Edge candidate.
	for name, build := range map[string]func(*wf.Def, *wf.Agent[e6RetryA, string], wf.Edge[e6RetryA]) wf.RetryPolicy[e6RetryA]{
		"nil fn": func(_ *wf.Def, _ *wf.Agent[e6RetryA, string], e wf.Edge[e6RetryA]) wf.RetryPolicy[e6RetryA] {
			return wf.RetryRoute[e6RetryA](wf.Const(1), nil, e)
		},
		"no candidates": func(_ *wf.Def, _ *wf.Agent[e6RetryA, string], e wf.Edge[e6RetryA]) wf.RetryPolicy[e6RetryA] {
			return wf.RetryRoute[e6RetryA](wf.Const(1), func(wf.Ctx) wf.Edge[e6RetryA] { return e })
		},
		"zero candidate": func(_ *wf.Def, _ *wf.Agent[e6RetryA, string], e wf.Edge[e6RetryA]) wf.RetryPolicy[e6RetryA] {
			return wf.RetryRoute[e6RetryA](wf.Const(1), func(wf.Ctx) wf.Edge[e6RetryA] { return e }, wf.Edge[e6RetryA]{})
		},
	} {
		t.Run("lint-"+name, func(t *testing.T) {
			ld := wf.New("lint-" + name)
			a := wf.NewAgent[e6RetryA, string](ld)
			done := wf.NewTerminal[e6OkEnd](ld, wf.Success)
			e := a.To(done, "done")
			a.Spec(wf.PromptText("p"), build(ld, a, e))
			a.Then(e)
			if len(ld.Lint()) == 0 {
				t.Fatalf("%s was not reported by Lint", name)
			}
		})
	}
}
