package wf_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	sgState   struct{}
	sgDone    struct{}
	sgPartial struct{}
	sgAlt     struct{}
	sgWork    struct{}
	sgOK      struct{}
	sgStop    struct{}
)

type sgIn struct {
	Key  string `pattern:"^[a-z][a-z0-9-]*$"`
	Mode string
}

type sgOut struct {
	OK   bool
	Note string
}

func sgChildDef(name string, enums ...wf.Enum[string]) *wf.Def {
	d := wf.New(name)
	_ = enums
	w := wf.NewAgent[sgWork, sgOut](d)
	ok := wf.NewTerminal[sgOK](d, wf.Success)
	stop := wf.NewTerminal[sgStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	w.Spec(wf.PromptText("work {{in}}", wf.As("in", wf.ChildInput())), wf.Retry[sgWork](wf.Const(1), w.To(stop, "exhausted")))
	toOK, toStop := w.To(ok, "ok"), w.To(stop, "stop")
	w.Route(func(o sgOut, _ wf.Ctx) wf.Edge[sgWork] {
		if o.OK {
			return toOK
		}
		return toStop
	}, toOK, toStop)
	wf.Yield(ok, func(c wf.Ctx) sgOut { return wf.OutputOf(c, w) })
	wf.Yield(stop, func(c wf.Ctx) sgOut { return sgOut{} })
	return wf.Typed[sgIn, sgOut](d).Def()
}

func sgEnumChildDef(name string) (*wf.Def, wf.Enum[sgEnumVal]) {
	d := wf.New(name)
	ev := wf.NewEnum(d, "mode", sgEnumA, sgEnumB)
	w := wf.NewAgent[sgWork, sgOut](d)
	ok := wf.NewTerminal[sgOK](d, wf.Success)
	stop := wf.NewTerminal[sgStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	w.Spec(wf.PromptText("work {{in}}", wf.As("in", wf.ChildInput())), wf.Retry[sgWork](wf.Const(1), w.To(stop, "exhausted")))
	w.Then(w.To(ok, "ok"))
	wf.Yield(ok, func(c wf.Ctx) sgOut { return wf.OutputOf(c, w) })
	wf.Yield(stop, func(c wf.Ctx) sgOut { return sgOut{} })
	return wf.Typed[sgEnumIn, sgOut](d).Def(), ev
}

type sgEnumVal string

const (
	sgEnumA sgEnumVal = "a"
	sgEnumB sgEnumVal = "b"
)

type sgEnumIn struct {
	Mode sgEnumVal
}

func TestSpawnGraphLintAndHashDeterminism(t *testing.T) {
	a := sgChildDef("sg-tmpl-a")
	b := sgChildDef("sg-tmpl-b")

	build := func(order int) *wf.Def {
		d := wf.New("sg-det")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{}, nil
		})
		switch order {
		case 0:
			g.Template("alpha", a).Template("beta", b)
		case 1:
			g.Template("beta", b).Template("alpha", a)
		case 2:
			g.Templates(map[string]*wf.Def{"beta": b, "alpha": a})
		}
		g.Bounds(wf.GraphBounds{MaxNodes: 5, MaxDepth: 2, MaxExpandRounds: 1})
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))
		return d
	}

	d0, d1, d2 := build(0), build(1), build(2)
	if ps := d0.Lint(); len(ps) > 0 {
		t.Fatalf("valid def lint problems: %v", ps)
	}
	if d0.Hash() != d1.Hash() || d0.Hash() != d2.Hash() {
		t.Fatalf("hashes differ across template registration order: %s vs %s vs %s", d0.Hash(), d1.Hash(), d2.Hash())
	}
	v0, v1, v2 := wf.Inspect(d0), wf.Inspect(d1), wf.Inspect(d2)
	if !reflect.DeepEqual(v0.Children, v1.Children) || !reflect.DeepEqual(v0.Children, v2.Children) {
		t.Fatalf("Inspect children differ across template registration order")
	}
	if len(v0.Children) != 2 || v0.Children[0].Name != "sg-tmpl-a" || v0.Children[1].Name != "sg-tmpl-b" {
		t.Fatalf("Inspect children order = %v, want [sg-tmpl-a sg-tmpl-b]", v0.Children)
	}

	t.Run("lint errors", func(t *testing.T) {
		// Untyped template + missing bounds + unsupported join + same met/partial.
		untyped := wf.New("untyped-child")
		wf.NewTerminal[sgOK](untyped, wf.Success)
		d := wf.New("sg-bad")
		g := wf.NewSpawnGraph[sgState](d, nil)
		g.Template("bad", untyped)
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.Quorum(1), g.To(done, "met"), g.To(partial, "partial"))
		ps := d.Lint()
		var rules []wf.RuleID
		for _, p := range ps {
			rules = append(rules, p.Rule)
		}
		if !slices.Contains(rules, wf.RuleBuild) {
			t.Errorf("expected RuleBuild in %v", ps)
		}
		if !slices.Contains(rules, wf.RuleSubResultType) {
			t.Errorf("expected RuleSubResultType in %v", ps)
		}
		if !slices.Contains(rules, wf.RuleMapJoin) {
			t.Errorf("expected RuleMapJoin in %v", ps)
		}

		// Non-distinct met/partial.
		dSame := wf.New("sg-same-edge")
		gSame := wf.NewSpawnGraph[sgState](dSame, func(wf.Ctx) (wf.GraphSpec, error) { return wf.GraphSpec{}, nil })
		gSame.Template("a", a).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		endSame := wf.NewTerminal[sgDone](dSame, wf.Success)
		edge := gSame.To(endSame, "same")
		gSame.Join(wf.AllOK(), edge, edge)
		if !hasRule(dSame.Lint(), wf.RuleMapPartialFailure) {
			t.Errorf("expected RuleMapPartialFailure, got %v", dSame.Lint())
		}

		// No templates.
		dNoTmpl := wf.New("sg-no-tmpl")
		gNoTmpl := wf.NewSpawnGraph[sgState](dNoTmpl, func(wf.Ctx) (wf.GraphSpec, error) { return wf.GraphSpec{}, nil })
		gNoTmpl.Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		e1 := wf.NewTerminal[sgDone](dNoTmpl, wf.Success)
		e2 := wf.NewTerminal[sgPartial](dNoTmpl, wf.Partial)
		gNoTmpl.Join(wf.AllOK(), gNoTmpl.To(e1, "m"), gNoTmpl.To(e2, "p"))
		if !hasRule(dNoTmpl.Lint(), wf.RuleBuild) {
			t.Errorf("expected RuleBuild for empty templates, got %v", dNoTmpl.Lint())
		}

		// Invalid UTF-8 template name.
		dBadUTF8 := wf.New("sg-bad-utf8-tmpl")
		gBadUTF8 := wf.NewSpawnGraph[sgState](dBadUTF8, func(wf.Ctx) (wf.GraphSpec, error) { return wf.GraphSpec{}, nil })
		gBadUTF8.Template("bad-\xff", a).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		eu1 := wf.NewTerminal[sgDone](dBadUTF8, wf.Success)
		eu2 := wf.NewTerminal[sgPartial](dBadUTF8, wf.Partial)
		gBadUTF8.Join(wf.AllOK(), gBadUTF8.To(eu1, "m"), gBadUTF8.To(eu2, "p"))
		if !hasRule(dBadUTF8.Lint(), wf.RuleBuild) {
			t.Errorf("expected RuleBuild for invalid UTF-8 template name, got %v", dBadUTF8.Lint())
		}
	})
}

func TestSpawnGraphValidationRejections(t *testing.T) {
	tmpl := sgChildDef("sg-val-child")
	enumTmpl, _ := sgEnumChildDef("sg-enum-child")

	runSpec := func(t *testing.T, bounds wf.GraphBounds, spec wf.GraphSpec, delta *wf.GraphDelta, targetActive bool) (wf.RunStatus, []wf.JournalRecord) {
		t.Helper()
		d := wf.New("sg-val")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) { return spec, nil })
		g.Template("child", tmpl).Template("enum", enumTmpl).Bounds(bounds)
		if delta != nil {
			g.OnNodeSettled(func(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error) {
				if targetActive {
					// Target a still-active node distinct from settled.ID.
					if _, ok := snap.Nodes["b"]; ok {
						return wf.GraphDelta{Edges: []wf.EdgeSpec{{After: settled.ID, Node: "b"}}}, nil
					}
				}
				return *delta, nil
			})
		}
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))
		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		if delta != nil {
			ins := h.next(run)
			if len(ins) > 0 {
				h.submit(run, ins[0], `{"OK":true}`)
			}
		} else {
			_ = h.next(run)
		}
		return h.status(run), h.records(run)
	}

	dup4096 := make([]wf.EdgeSpec, 4096)
	for i := range dup4096 {
		dup4096[i] = wf.EdgeSpec{After: "a", Node: "b"}
	}

	cases := []struct {
		name         string
		bounds       wf.GraphBounds
		spec         wf.GraphSpec
		delta        *wf.GraphDelta
		targetActive bool
		wantSubstr   string
	}{
		{
			name:   "unlisted template",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "n1", Template: "nope", Input: sgIn{Key: "ok"}},
			}},
			wantSubstr: "unknown template",
		},
		{
			name:   "invalid utf8 template at runtime",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "n1", Template: "bad-\xff", Input: sgIn{Key: "ok"}},
			}},
			wantSubstr: "invalid template name",
		},
		{
			name:   "control byte in id",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "bad\nid", Template: "child", Input: sgIn{Key: "ok"}},
			}},
			wantSubstr: "invalid id",
		},
		{
			name:   "distinct invalid utf8 node ids rejected before journaling",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "n-\xff", Template: "child", Input: sgIn{Key: "ok"}},
				{ID: "n-\xfe", Template: "child", Input: sgIn{Key: "ok"}},
			}},
			wantSubstr: "invalid id",
		},
		{
			name:   "duplicate id",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "dup", Template: "child", Input: sgIn{Key: "ok"}},
				{ID: "dup", Template: "child", Input: sgIn{Key: "ok"}},
			}},
			wantSubstr: "duplicate node id",
		},
		{
			name:   "4096 duplicate edges in initial admission rejected",
			bounds: wf.GraphBounds{MaxNodes: 2, MaxDepth: 2},
			spec: wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
				},
				Edges: dup4096,
			},
			wantSubstr: "duplicate edge",
		},
		{
			name:   "duplicate edges within delta rejected",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 3, MaxExpandRounds: 1},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
			}},
			delta: &wf.GraphDelta{
				Nodes: []wf.NodeSpec{{ID: "b", Template: "child", Input: sgIn{Key: "b"}}},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}, {After: "a", Node: "b"}},
			},
			wantSubstr: "duplicate edge",
		},
		{
			name:   "duplicate edge across repeated delta rejected",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 3, MaxExpandRounds: 1},
			spec: wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}},
			},
			delta: &wf.GraphDelta{
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}},
			},
			wantSubstr: "duplicate edge",
		},
		{
			name:   "cycle",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 3},
			spec: wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}, {After: "b", Node: "a"}},
			},
			wantSubstr: "cycle",
		},
		{
			name:   "MaxNodes exceeded",
			bounds: wf.GraphBounds{MaxNodes: 1, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
				{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
			}},
			wantSubstr: "MaxNodes",
		},
		{
			name:   "MaxDepth exceeded",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 1},
			spec: wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}},
			},
			wantSubstr: "MaxDepth",
		},
		{
			name:   "bad typed input",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "child", Input: "wrong-type"},
			}},
			wantSubstr: "does not match template",
		},
		{
			name:   "pattern tag violation",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "child", Input: sgIn{Key: "INVALID_KEY"}},
			}},
			wantSubstr: "pattern",
		},
		{
			name:   "enum violation",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 2},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "enum", Input: sgEnumIn{Mode: "bogus"}},
			}},
			wantSubstr: "outside enum",
		},
		{
			name:   "MaxExpandRounds exceeded by delta",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 3, MaxExpandRounds: 0},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
			}},
			delta:      &wf.GraphDelta{Nodes: []wf.NodeSpec{{ID: "b", Template: "child", Input: sgIn{Key: "b"}}}},
			wantSubstr: "MaxExpandRounds",
		},
		{
			name:   "delta targets active or settled node",
			bounds: wf.GraphBounds{MaxNodes: 5, MaxDepth: 3, MaxExpandRounds: 1},
			spec: wf.GraphSpec{Nodes: []wf.NodeSpec{
				{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
				{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
			}},
			delta:        &wf.GraphDelta{},
			targetActive: true,
			wantSubstr:   "non-pending node",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, recs := runSpec(t, tc.bounds, tc.spec, tc.delta, tc.targetActive)
			if st.Phase != wf.RunBlocked {
				t.Fatalf("Phase = %s, want %s (reason=%q)", st.Phase, wf.RunBlocked, st.Instances[0].Reason)
			}
			if !strings.Contains(st.Instances[0].Reason, tc.wantSubstr) {
				t.Fatalf("Reason = %q, want substring %q", st.Instances[0].Reason, tc.wantSubstr)
			}
			expanded := 0
			spawned := 0
			for _, r := range recs {
				switch r.Kind {
				case wf.JournalGraphExpanded:
					expanded++
				case wf.JournalChildSpawned:
					spawned++
				}
			}
			if tc.delta == nil && (expanded != 0 || spawned != 0) {
				t.Fatalf("initial rejection journaled expanded=%d spawned=%d, want 0/0", expanded, spawned)
			}
			if tc.delta != nil && expanded > 1 {
				t.Fatalf("delta rejection journaled %d GraphExpanded records, want <= 1 (round 0 only)", expanded)
			}
		})
	}

	t.Run("max int MaxNodes admits valid 2-node 1-edge graph", func(t *testing.T) {
		d := wf.New("sg-maxint-bounds")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}},
			}, nil
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: math.MaxInt, MaxDepth: 4})
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		insA := h.next(run)
		if len(insA) != 1 {
			t.Fatalf("expected 1 runnable node, got %d (phase=%s)", len(insA), h.status(run).Phase)
		}
		h.submit(run, insA[0], `{"OK":true}`)
		insB := h.next(run)
		if len(insB) != 1 {
			t.Fatalf("expected 1 runnable downstream node, got %d", len(insB))
		}
		h.submit(run, insB[0], `{"OK":true}`)
		statusOf(t, h.status(run), wf.RunEnded, "sgDone")
	})
}

func TestSpawnGraphBuilderFailureAndRoutes(t *testing.T) {
	tmpl := sgChildDef("sg-src-child")

	t.Run("default takes Join.partial with SourceError", func(t *testing.T) {
		d := wf.New("sg-src-partial")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{}, errors.New("boom source")
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgPartial")
		var res wf.GraphResult
		for _, r := range h.records(run) {
			if r.Kind == wf.JournalAccepted && r.State == "sgState" {
				var ad wf.AcceptedData
				_ = json.Unmarshal(r.Data, &ad)
				_ = json.Unmarshal(ad.Output, &res)
			}
		}
		if res.SourceError != "boom source" {
			t.Fatalf("SourceError = %q, want %q", res.SourceError, "boom source")
		}
	})

	t.Run("Retry OnClass routes initial Unavailable error", func(t *testing.T) {
		d := wf.New("sg-src-onclass")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{}, fmt.Errorf("%w: db offline", wf.ErrUnavailable)
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		alt := wf.NewTerminal[sgAlt](d, wf.Stopped)
		g.Retry(wf.Retry[sgState](wf.Const(1), g.To(partial, "exhausted")).OnClass(wf.Unavailable, g.To(alt, "unavailable")))
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgAlt")
	})

	t.Run("OnClass routes initial Refused error", func(t *testing.T) {
		d := wf.New("sg-src-refused")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{}, errors.New("bad input")
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		alt := wf.NewTerminal[sgAlt](d, wf.Stopped)
		g.OnClass(wf.Refused, g.To(alt, "refused"))
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgAlt")
	})
}

func TestSpawnGraphParallelWritesTierAndBudgetStopped(t *testing.T) {
	tmpl := sgChildDef("sg-pw-child")

	t.Run("Parallel and Writes overlap serialization", func(t *testing.T) {
		d := wf.New("sg-pw")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "w1", Template: "child", Input: sgIn{Key: "w1"}, Writes: []string{"pkg/a/*"}, Tier: wf.TierStrong},
					{ID: "w2", Template: "child", Input: sgIn{Key: "w2"}, Writes: []string{"pkg/a/foo.go"}},
					{ID: "w3", Template: "child", Input: sgIn{Key: "w3"}, Writes: []string{"pkg/b/bar.go"}},
				},
			}, nil
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 5, MaxDepth: 1}).Parallel(2)
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "claude"})
		run := h.run(d, nil)
		ins := h.next(run)
		if len(ins) != 2 {
			t.Fatalf("got %d initial instructions, want 2 (w1 and w3; w2 serialized by Writes)", len(ins))
		}
		if !strings.Contains(ins[0].Name, "/w1/") || !strings.Contains(ins[1].Name, "/w3/") {
			t.Fatalf("initial instructions = [%s, %s], want w1 and w3", ins[0].Name, ins[1].Name)
		}
		if ins[0].Dispatch.Tier != wf.TierStrong || ins[0].Dispatch.Model == "" {
			t.Fatalf("w1 dispatch = %+v, want TierStrong resolved to concrete model", ins[0].Dispatch)
		}
		h.submit(run, ins[0], `{"OK":true}`)
		ins2 := h.next(run)
		if len(ins2) != 2 {
			t.Fatalf("after w1 settles, got %d instructions (w3 + w2)", len(ins2))
		}
		for _, in := range ins2 {
			h.submit(run, in, `{"OK":true}`)
		}
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgDone")
	})

	t.Run("BudgetStopped child settles as Failed", func(t *testing.T) {
		d := wf.New("sg-budget")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}},
					{ID: "n2", Template: "child", Input: sgIn{Key: "n2"}},
				},
			}, nil
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 5, MaxDepth: 1}).Parallel(1)
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarnessOpts(t, d, nil, wf.EngineOptions{RunBudget: wf.RunBudget{Turns: 1}})
		run := h.run(d, nil)
		ins := h.next(run)
		if len(ins) != 1 {
			t.Fatalf("got %d instructions, want 1", len(ins))
		}
		h.submit(run, ins[0], `{"OK":true}`)
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgDone")
		var res wf.GraphResult
		for _, r := range h.records(run) {
			if r.Kind == wf.JournalAccepted && r.State == "sgState" {
				var ad wf.AcceptedData
				_ = json.Unmarshal(r.Data, &ad)
				_ = json.Unmarshal(ad.Output, &res)
			}
		}
		if len(res.Completed) != 1 || len(res.Failed) != 1 || !res.Failed[0].BudgetStopped {
			t.Fatalf("GraphResult = %+v, want 1 completed and 1 BudgetStopped failed", res)
		}
	})
}

func TestSpawnGraphCancelSiblingsReplayRewindAndSQLiteCache(t *testing.T) {
	tmpl := sgChildDef("sg-rr-child")

	build := func() *wf.Def {
		d := wf.New("sg-rr")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
					{ID: "c", Template: "child", Input: sgIn{Key: "c"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "c"}},
			}, nil
		})
		g.Template("child", tmpl).
			Bounds(wf.GraphBounds{MaxNodes: 10, MaxDepth: 3, MaxExpandRounds: 1}).
			OnNodeSettled(func(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error) {
				if settled.ID == "a" && settled.Class == wf.Accepted {
					return wf.GraphDelta{
						Nodes: []wf.NodeSpec{{ID: "d", Template: "child", Input: sgIn{Key: "d"}}},
						Edges: []wf.EdgeSpec{{After: "a", Node: "d"}},
					}, nil
				}
				return wf.GraphDelta{}, nil
			})
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))
		return d
	}

	t.Run("Replay and Rewind", func(t *testing.T) {
		d := build()
		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		// a and b start; fail a via child terminal sgStop -> c is dropped -> AllOK takes sgPartial.
		ins := h.next(run)
		h.submit(run, ins[0], `{"OK":false}`)
		h.submit(run, ins[1], `{"OK":true}`)
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgPartial")

		recs := h.records(run)
		rep, err := wf.Replay(recs, d, "")
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if len(rep.Differences) != 0 || rep.Stop.Kind != "ended" || rep.Retraced == 0 {
			t.Fatalf("Replay = %+v, want 0 differences and ended", rep)
		}

		rw, err := h.e.(*wf.Engine).Rewind(run, "died")
		if err != nil {
			t.Fatalf("Rewind: %v", err)
		}
		// Resume the rewound fork and complete all nodes cleanly (a succeeds -> spawns c and d).
		ins = h.next(rw.Run)
		for len(ins) > 0 {
			for _, in := range ins {
				h.submit(rw.Run, in, `{"OK":true}`)
			}
			ins = h.next(rw.Run)
		}
		statusOf(t, h.status(rw.Run), wf.RunEnded, "sgDone")
	})

	t.Run("CancelSiblings", func(t *testing.T) {
		d := wf.New("sg-cancel")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "child", Input: sgIn{Key: "a"}},
					{ID: "b", Template: "child", Input: sgIn{Key: "b"}},
					{ID: "c", Template: "child", Input: sgIn{Key: "c"}},
				},
				Edges: []wf.EdgeSpec{{After: "b", Node: "c"}},
			}, nil
		})
		g.Template("child", tmpl).
			Bounds(wf.GraphBounds{MaxNodes: 5, MaxDepth: 2}).
			OnSiblingFailure(wf.CancelSiblings)
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarness(t, d, nil)
		run := h.run(d, nil)
		ins := h.next(run)
		if len(ins) != 2 {
			t.Fatalf("got %d instructions, want 2", len(ins))
		}
		h.submit(run, ins[0], `{"OK":false}`)
		h.next(run)
		statusOf(t, h.status(run), wf.RunEnded, "sgPartial")
	})

	t.Run("FileJournal SQLite state cache parity", func(t *testing.T) {
		d := build()
		dir := t.TempDir()
		fj := wf.FileJournal(dir)
		reg := wf.NewAdapters()
		e := wf.NewEngine(fj, reg, wf.EngineOptions{Defs: []*wf.Def{d}, RunDir: func(id wf.RunID) string {
			return filepath.Join(dir, "runs", string(id))
		}})
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for {
			ins, err := e.Next(run, "")
			if err != nil {
				t.Fatal(err)
			}
			ins = withoutEnded(ins)
			if len(ins) == 0 {
				break
			}
			for _, in := range ins {
				if _, err := e.Submit(run, wf.Submission{Token: in.Token, Child: in.Child, Output: json.RawMessage(`{"OK":true}`)}); err != nil {
					t.Fatal(err)
				}
			}
		}
		st, err := e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		statusOf(t, st, wf.RunEnded, "sgDone")
	})
}

func TestSpawnGraphSpecParallelOverride(t *testing.T) {
	tmpl := sgChildDef("sg-spec-par-child")

	buildDef := func(name string, staticPar, specPar int) *wf.Def {
		d := wf.New(name)
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Parallel: specPar,
				Nodes: []wf.NodeSpec{
					{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}},
					{ID: "n2", Template: "child", Input: sgIn{Key: "n2"}},
					{ID: "n3", Template: "child", Input: sgIn{Key: "n3"}},
					{ID: "n4", Template: "child", Input: sgIn{Key: "n4"}},
				},
			}, nil
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 5, MaxDepth: 1}).Parallel(staticPar)
		done := wf.NewTerminal[sgDone](d, wf.Success)
		partial := wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))
		return d
	}

	t.Run("override and fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			static, specPar int
			wantBatch       int
		}{
			{"spec higher than static", 1, 3, 3},
			{"spec lower than static", 5, 2, 2},
			{"spec zero falls back to static", 2, 0, 2},
			{"spec negative falls back to static", 2, -1, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d := buildDef("sg-par", tc.static, tc.specPar)
				h := newHarness(t, d, nil)
				run := h.run(d, nil)
				ins := h.next(run)
				if len(ins) != tc.wantBatch {
					t.Fatalf("initial batch = %d, want %d", len(ins), tc.wantBatch)
				}
			})
		}
	})

	t.Run("DefHash excludes GraphSpec.Parallel", func(t *testing.T) {
		d1 := buildDef("sg-hash", 1, 2)
		d2 := buildDef("sg-hash", 1, 4)
		if d1.Hash() != d2.Hash() {
			t.Fatalf("Def.Hash() changed across GraphSpec.Parallel: %s vs %s", d1.Hash(), d2.Hash())
		}
	})

	t.Run("survives resume and replay", func(t *testing.T) {
		d := buildDef("sg-par-resume", 1, 2)
		dir := t.TempDir()
		newEng := func() wf.Executor {
			return wf.NewEngine(wf.FileJournal(dir), wf.NewAdapters(), wf.EngineOptions{
				Defs: []*wf.Def{d},
				RunDir: func(id wf.RunID) string {
					return filepath.Join(dir, "runs", string(id))
				},
			})
		}
		e1 := newEng()
		run, err := e1.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ins1, err := e1.Next(run, "")
		if err != nil {
			t.Fatal(err)
		}
		ins1 = withoutEnded(ins1)
		if len(ins1) != 2 {
			t.Fatalf("initial batch = %d, want 2 (spec.Parallel overriding static Parallel(1))", len(ins1))
		}
		// Reopen a fresh Engine (simulating process restart/resume) and settle one node.
		e2 := newEng()
		if _, err := e2.Submit(run, wf.Submission{Token: ins1[0].Token, Child: ins1[0].Child, Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		ins2, err := e2.Next(run, "")
		if err != nil {
			t.Fatal(err)
		}
		ins2 = withoutEnded(ins2)
		if len(ins2) != 2 {
			t.Fatalf("resumed batch = %d, want 2 (remaining active + newly spawned)", len(ins2))
		}
		for len(ins2) > 0 {
			for _, in := range ins2 {
				if _, err := e2.Submit(run, wf.Submission{Token: in.Token, Child: in.Child, Output: json.RawMessage(`{"OK":true}`)}); err != nil {
					t.Fatal(err)
				}
			}
			ins2, err = e2.Next(run, "")
			if err != nil {
				t.Fatal(err)
			}
			ins2 = withoutEnded(ins2)
		}
		st, err := e2.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		statusOf(t, st, wf.RunEnded, "sgDone")

		recs, err := wf.ReadJournal(dir, run)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := wf.Replay(recs, d, "")
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if len(rep.Differences) != 0 || rep.Stop.Kind != "ended" || rep.Retraced == 0 {
			t.Fatalf("Replay = %+v, want 0 differences and ended", rep)
		}
	})
}

type (
	sgOuterState struct{}
	sgInnerState struct{}
	sgOuterOK    struct{}
	sgOuterStop  struct{}
)

func TestSpawnGraphNodeModelAndEffortOverrides(t *testing.T) {
	t.Run("Model override clears template Tier and tier effort and updates MODEL_CLASS", func(t *testing.T) {
		assetsDir := t.TempDir()
		writeFile(t, assetsDir, "node.tmpl.md", "Node key:\n\n{{in.Key}}\n\nclass={{MODEL_CLASS}}.\n")

		child := wf.New("sg-model-child")
		child.Assets(assetsDir)
		w := wf.NewAgent[sgWork, sgOut](child)
		ok, stop := wf.NewTerminal[sgOK](child, wf.Success), wf.NewTerminal[sgStop](child, wf.Stopped)
		child.OnFailure(wf.Blocked, stop)
		w.Spec(
			wf.PromptTemplate("{assets}/node.tmpl.md", wf.As("in", wf.ChildInput()), wf.ModelClass()),
			wf.Retry[sgWork](wf.Const(1), w.To(stop, "exhausted")),
		)
		// Template sets TierStrong (claude default: opus / high).
		w.Dispatch(wf.ModelTier(wf.TierStrong))
		w.Then(w.To(ok, "ok"))
		wf.Yield(ok, func(c wf.Ctx) sgOut { return wf.OutputOf(c, w) })
		wf.Yield(stop, func(wf.Ctx) sgOut { return sgOut{} })
		tmpl := wf.Typed[sgIn, sgOut](child).Def()

		d := wf.New("sg-model-override")
		d.Assets(assetsDir)
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					// Literal Model overrides template TierStrong without leaking TierStrong's "high" effort.
					{ID: "cheap", Template: "child", Input: sgIn{Key: "cheap"}, Model: "haiku"},
					// Both Model and Tier on one NodeSpec: Model wins and clears Tier.
					{ID: "both", Template: "child", Input: sgIn{Key: "both"}, Model: "sonnet", Tier: wf.TierLight, Effort: "low"},
					// Default inherits template TierStrong (opus / high / frontier).
					{ID: "base", Template: "child", Input: sgIn{Key: "base"}},
				},
			}, nil
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 5, MaxDepth: 1}).Parallel(3)
		done, partial := wf.NewTerminal[sgDone](d, wf.Success), wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))
		if ps := d.Lint(); len(ps) != 0 {
			t.Fatalf("Lint: %v", ps)
		}

		h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "claude"})
		run := h.run(d, nil)
		ins := h.next(run)
		if len(ins) != 3 {
			t.Fatalf("Next len = %d, want 3", len(ins))
		}
		byKey := map[string]wf.Instruction{}
		for _, in := range ins {
			for _, k := range []string{"cheap", "both", "base"} {
				if strings.Contains(in.Child, "["+k+"]") {
					byKey[k] = in
				}
			}
		}
		if got := byKey["cheap"]; got.Dispatch.Model != "haiku" || got.Dispatch.Tier != "" || got.Dispatch.Effort != "" || got.Inputs["MODEL_CLASS"] != "compact" {
			t.Fatalf("cheap dispatch=%+v class=%q, want Model=haiku Tier='' Effort='' class=compact", got.Dispatch, got.Inputs["MODEL_CLASS"])
		}
		if got := byKey["both"]; got.Dispatch.Model != "sonnet" || got.Dispatch.Tier != "" || got.Dispatch.Effort != "low" || got.Inputs["MODEL_CLASS"] != "standard" {
			t.Fatalf("both dispatch=%+v class=%q, want Model=sonnet Tier='' Effort=low class=standard", got.Dispatch, got.Inputs["MODEL_CLASS"])
		}
		if got := byKey["base"]; got.Dispatch.Model != "opus" || got.Dispatch.Effort != "high" || got.Inputs["MODEL_CLASS"] != "frontier" {
			t.Fatalf("base dispatch=%+v class=%q, want Model=opus Effort=high class=frontier", got.Dispatch, got.Inputs["MODEL_CLASS"])
		}
	})

	t.Run("Effort override beats StartEffort on k=0 and escalates on k>=1 unless NoEscalateRetries", func(t *testing.T) {
		buildRetryGraph := func(name string) *wf.Def {
			child := wf.New(name + "-child")
			w := wf.NewAgent[sgWork, sgOut](child)
			ok, stop := wf.NewTerminal[sgOK](child, wf.Success), wf.NewTerminal[sgStop](child, wf.Stopped)
			child.OnFailure(wf.Blocked, stop)
			w.Spec(
				wf.PromptText("work {{in}}", wf.As("in", wf.ChildInput())),
				wf.Retry[sgWork](wf.Const(3), w.To(stop, "exhausted")).StartEffort("low").NoProgressAfter(3),
				wf.Checkf("must-pass", func(o sgOut, _ wf.Ctx) error {
					if !o.OK {
						return errors.New("not ok yet")
					}
					return nil
				}),
			)
			w.Dispatch(wf.ModelTier(wf.TierStrong), wf.Effort("high"))
			w.Then(w.To(ok, "ok"))
			wf.Yield(ok, func(c wf.Ctx) sgOut { return wf.OutputOf(c, w) })
			wf.Yield(stop, func(wf.Ctx) sgOut { return sgOut{} })
			tmpl := wf.Typed[sgIn, sgOut](child).Def()

			d := wf.New(name)
			g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
				return wf.GraphSpec{
					Nodes: []wf.NodeSpec{
						{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Effort: "medium"},
					},
				}, nil
			})
			g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
			done, partial := wf.NewTerminal[sgDone](d, wf.Success), wf.NewTerminal[sgPartial](d, wf.Partial)
			g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))
			return d
		}

		// Default escalation enabled: k=0 -> "medium" (beats template "high" & StartEffort "low"); k=1 -> "high".
		d1 := buildRetryGraph("sg-effort-esc")
		h1 := newHarnessOpts(t, d1, nil, wf.EngineOptions{Harness: "claude"})
		run1 := h1.run(d1, nil)
		ins0 := h1.next(run1)
		if ins0[0].Dispatch.Effort != "medium" {
			t.Fatalf("k=0 Dispatch.Effort = %q, want medium", ins0[0].Dispatch.Effort)
		}
		if res, err := h1.e.Submit(run1, wf.Submission{Token: ins0[0].Token, Child: ins0[0].Child, Output: json.RawMessage(`{"OK":false}`)}); err != nil || res.Class != wf.Refused {
			t.Fatalf("submit refusal = %+v, %v", res, err)
		}
		ins1 := h1.next(run1)
		if ins1[0].Dispatch.Effort != "high" {
			t.Fatalf("k=1 escalated Dispatch.Effort = %q, want high", ins1[0].Dispatch.Effort)
		}

		// NoEscalateRetries: true pins node Effort across retries.
		d2 := buildRetryGraph("sg-effort-noesc")
		h2 := newHarnessOpts(t, d2, nil, wf.EngineOptions{Harness: "claude", NoEscalateRetries: true})
		run2 := h2.run(d2, nil)
		ins2_0 := h2.next(run2)
		if ins2_0[0].Dispatch.Effort != "medium" {
			t.Fatalf("NoEscalateRetries k=0 Dispatch.Effort = %q, want medium", ins2_0[0].Dispatch.Effort)
		}
		if _, err := h2.e.Submit(run2, wf.Submission{Token: ins2_0[0].Token, Child: ins2_0[0].Child, Output: json.RawMessage(`{"OK":false}`)}); err != nil {
			t.Fatal(err)
		}
		ins2_1 := h2.next(run2)
		if ins2_1[0].Dispatch.Effort != "medium" {
			t.Fatalf("NoEscalateRetries k=1 Dispatch.Effort = %q, want medium", ins2_1[0].Dispatch.Effort)
		}
	})

	t.Run("Explicit RetryPolicy.Escalate honors node Model and Effort on k=0 and escalates on k=1", func(t *testing.T) {
		buildLadderGraph := func(name string) *wf.Def {
			child := wf.New(name + "-child")
			w := wf.NewAgent[sgWork, sgOut](child)
			ok, stop := wf.NewTerminal[sgOK](child, wf.Success), wf.NewTerminal[sgStop](child, wf.Stopped)
			child.OnFailure(wf.Blocked, stop)
			w.Spec(
				wf.PromptText("work {{in}}", wf.As("in", wf.ChildInput())),
				wf.Retry[sgWork](wf.Const(2), w.To(stop, "exhausted")).Escalate(
					wf.EscalationStep{Tier: wf.TierLight, Effort: "low"},
					wf.EscalationStep{Tier: wf.TierStrong, Effort: "high"},
				),
				wf.Checkf("must-pass", func(o sgOut, _ wf.Ctx) error {
					if !o.OK {
						return errors.New("refused")
					}
					return nil
				}),
			)
			w.Dispatch(wf.ModelTier(wf.TierStandard))
			w.Then(w.To(ok, "ok"))
			wf.Yield(ok, func(c wf.Ctx) sgOut { return wf.OutputOf(c, w) })
			wf.Yield(stop, func(wf.Ctx) sgOut { return sgOut{} })
			tmpl := wf.Typed[sgIn, sgOut](child).Def()

			d := wf.New(name)
			g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
				return wf.GraphSpec{
					Nodes: []wf.NodeSpec{
						{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: "sonnet", Effort: "medium"},
					},
				}, nil
			})
			g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
			done, partial := wf.NewTerminal[sgDone](d, wf.Success), wf.NewTerminal[sgPartial](d, wf.Partial)
			g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))
			return d
		}

		d1 := buildLadderGraph("sg-ladder-esc")
		h1 := newHarnessOpts(t, d1, nil, wf.EngineOptions{Harness: "claude"})
		run1 := h1.run(d1, nil)
		ins0 := h1.next(run1)
		if ins0[0].Dispatch.Model != "sonnet" || ins0[0].Dispatch.Effort != "medium" {
			t.Fatalf("k=0 dispatch = %+v, want Model=sonnet Effort=medium (beating rung0 light/low)", ins0[0].Dispatch)
		}
		if _, err := h1.e.Submit(run1, wf.Submission{Token: ins0[0].Token, Child: ins0[0].Child, Output: json.RawMessage(`{"OK":false}`)}); err != nil {
			t.Fatal(err)
		}
		ins1 := h1.next(run1)
		if ins1[0].Dispatch.Model != "opus" || ins1[0].Dispatch.Effort != "high" {
			t.Fatalf("k=1 dispatch = %+v, want Model=opus Effort=high (rung1 escalation)", ins1[0].Dispatch)
		}

		d2 := buildLadderGraph("sg-ladder-noesc")
		h2 := newHarnessOpts(t, d2, nil, wf.EngineOptions{Harness: "claude", NoEscalateRetries: true})
		run2 := h2.run(d2, nil)
		ins2_0 := h2.next(run2)
		if _, err := h2.e.Submit(run2, wf.Submission{Token: ins2_0[0].Token, Child: ins2_0[0].Child, Output: json.RawMessage(`{"OK":false}`)}); err != nil {
			t.Fatal(err)
		}
		ins2_1 := h2.next(run2)
		if ins2_1[0].Dispatch.Model != "sonnet" || ins2_1[0].Dispatch.Effort != "medium" {
			t.Fatalf("NoEscalateRetries k=1 dispatch = %+v, want pinned Model=sonnet Effort=medium", ins2_1[0].Dispatch)
		}
	})

	t.Run("ModelMap remaps NodeSpec.Model on coordinator and dynamic cross-harness Family", func(t *testing.T) {
		tmpl := sgChildDef("sg-map-child")
		d := wf.New("sg-map-override")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "own", Template: "child", Input: sgIn{Key: "own"}, Model: "opus"},
					{ID: "cross", Template: "child", Input: sgIn{Key: "cross"}, Family: wf.FamilyNamed("codex"), Model: "gpt-6.2-astra", Effort: "xhigh"},
				},
			}, nil
		})
		g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 1}).Parallel(2)
		done, partial := wf.NewTerminal[sgDone](d, wf.Success), wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

		h := newHarnessOpts(t, d, nil, wf.EngineOptions{
			Harness: "claude",
			ModelMap: map[string]string{
				"opus":                "sonnet",
				"codex.gpt-6.2-astra": "gpt-6.2-sol",
			},
		})
		run := h.run(d, nil)
		ins := h.next(run)
		if len(ins) != 2 {
			t.Fatalf("Next len = %d, want 2", len(ins))
		}
		byKey := map[string]wf.Instruction{}
		for _, in := range ins {
			if strings.Contains(in.Child, "[own]") {
				byKey["own"] = in
			} else if strings.Contains(in.Child, "[cross]") {
				byKey["cross"] = in
			}
		}
		if got := byKey["own"]; got.Dispatch.Model != "sonnet" || got.Dispatch.Family != "" {
			t.Fatalf("own dispatch = %+v, want Model=sonnet Family=''", got.Dispatch)
		}
		if got := byKey["cross"]; got.Dispatch.Model != "gpt-6.2-sol" || got.Dispatch.Family != "codex" || got.Dispatch.Effort != "xhigh" {
			t.Fatalf("cross dispatch = %+v, want Model=gpt-6.2-sol Family=codex Effort=xhigh", got.Dispatch)
		}
	})

	t.Run("Nested SpawnGraph precedence: inner Effort keeps outer Model and inner Tier clears outer Model", func(t *testing.T) {
		leaf := sgChildDef("sg-nested-leaf")

		mid := wf.New("sg-nested-mid")
		ig := wf.NewSpawnGraph[sgInnerState](mid, func(c wf.Ctx) (wf.GraphSpec, error) {
			in := wf.InputOf[sgIn](c)
			if in.Mode == "tier-clears-model" {
				return wf.GraphSpec{
					Nodes: []wf.NodeSpec{
						{ID: "leaf1", Template: "leaf", Input: sgIn{Key: "tierleaf"}, Tier: wf.TierLight},
					},
				}, nil
			}
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "leaf1", Template: "leaf", Input: sgIn{Key: "effleaf"}, Effort: "low"},
				},
			}, nil
		})
		ig.Template("leaf", leaf).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		mOK, mStop := wf.NewTerminal[sgOuterOK](mid, wf.Success), wf.NewTerminal[sgOuterStop](mid, wf.Stopped)
		ig.Join(wf.AllOK(), ig.To(mOK, "met"), ig.To(mStop, "partial"))
		wf.Yield(mOK, func(wf.Ctx) sgOut { return sgOut{OK: true} })
		wf.Yield(mStop, func(wf.Ctx) sgOut { return sgOut{} })
		midTmpl := wf.Typed[sgIn, sgOut](mid).Def()

		root := wf.New("sg-nested-root")
		og := wf.NewSpawnGraph[sgOuterState](root, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "keepmodel", Template: "mid", Input: sgIn{Key: "m1", Mode: "keep-model"}, Model: "opus", Effort: "high"},
					{ID: "cleartier", Template: "mid", Input: sgIn{Key: "m2", Mode: "tier-clears-model"}, Model: "opus", Effort: "high"},
				},
			}, nil
		})
		og.Template("mid", midTmpl).Bounds(wf.GraphBounds{MaxNodes: 3, MaxDepth: 1}).Parallel(2)
		done, partial := wf.NewTerminal[sgDone](root, wf.Success), wf.NewTerminal[sgPartial](root, wf.Partial)
		og.Join(wf.AllOK(), og.To(done, "met"), og.To(partial, "partial"))

		h := newHarnessOpts(t, root, nil, wf.EngineOptions{Harness: "claude"})
		run := h.run(root, nil)
		ins := h.next(run)
		if len(ins) != 2 {
			t.Fatalf("Next len = %d, want 2", len(ins))
		}
		var effLeaf, tierLeaf wf.Instruction
		for _, in := range ins {
			if strings.Contains(in.Prompt, "effleaf") {
				effLeaf = in
			} else if strings.Contains(in.Prompt, "tierleaf") {
				tierLeaf = in
			}
		}
		if effLeaf.Dispatch.Model != "opus" || effLeaf.Dispatch.Effort != "low" {
			t.Fatalf("inner Effort + outer Model dispatch = %+v, want Model=opus Effort=low", effLeaf.Dispatch)
		}
		if tierLeaf.Dispatch.Model != "haiku" || tierLeaf.Dispatch.Tier != wf.TierLight || tierLeaf.Dispatch.Effort != "high" {
			t.Fatalf("inner Tier clearing outer Model dispatch = %+v, want Model=haiku Tier=light Effort=high", tierLeaf.Dispatch)
		}
	})

	t.Run("GraphSnapshot view, crash recovery, and replay preserve Model and Effort", func(t *testing.T) {
		tmpl := sgChildDef("sg-snap-child")
		var seenView wf.GraphNodeView
		d := wf.New("sg-snap-recover")
		g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "first", Template: "child", Input: sgIn{Key: "first"}, Model: "haiku", Effort: "low"},
					{ID: "second", Template: "child", Input: sgIn{Key: "second"}, Model: "opus", Effort: "high"},
				},
				Edges: []wf.EdgeSpec{{After: "first", Node: "second"}},
			}, nil
		})
		g.Template("child", tmpl).
			Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 2, MaxExpandRounds: 1}).
			OnNodeSettled(func(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error) {
				if settled.ID == "first" {
					seenView = snap.Nodes["second"]
				}
				return wf.GraphDelta{}, nil
			})
		done, partial := wf.NewTerminal[sgDone](d, wf.Success), wf.NewTerminal[sgPartial](d, wf.Partial)
		g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

		dir := t.TempDir()
		newEng := func() wf.Executor {
			return wf.NewEngine(wf.FileJournal(dir), wf.NewAdapters(), wf.EngineOptions{
				Defs:    []*wf.Def{d},
				Harness: "claude",
				RunDir: func(id wf.RunID) string {
					return filepath.Join(dir, "runs", string(id))
				},
			})
		}
		e1 := newEng()
		run, err := e1.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ins1, err := e1.Next(run, "")
		if err != nil {
			t.Fatal(err)
		}
		ins1 = withoutEnded(ins1)
		if len(ins1) != 1 || ins1[0].Dispatch.Model != "haiku" || ins1[0].Dispatch.Effort != "low" {
			t.Fatalf("first node = %+v, want Model=haiku Effort=low", ins1)
		}

		// Reopen fresh engine from SQLite FileJournal before settling "first" (pending "second" lives only in GraphNodeRecord).
		e2 := newEng()
		if _, err := e2.Submit(run, wf.Submission{Token: ins1[0].Token, Child: ins1[0].Child, Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		if seenView.Model != "opus" || seenView.Effort != "high" {
			t.Fatalf("GraphSnapshot.Nodes[second] = %+v, want Model=opus Effort=high", seenView)
		}
		ins2, err := e2.Next(run, "")
		if err != nil {
			t.Fatal(err)
		}
		ins2 = withoutEnded(ins2)
		if len(ins2) != 1 || ins2[0].Dispatch.Model != "opus" || ins2[0].Dispatch.Effort != "high" {
			t.Fatalf("recovered second node = %+v, want Model=opus Effort=high", ins2)
		}

		// Reopen a third engine while "second" is active (ChildSpawnedData recovery) and finish.
		e3 := newEng()
		if _, err := e3.Submit(run, wf.Submission{Token: ins2[0].Token, Child: ins2[0].Child, Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		st, err := e3.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		statusOf(t, st, wf.RunEnded, "sgDone")

		recs, err := wf.ReadJournal(dir, run)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := wf.Replay(recs, d, "")
		if err != nil {
			t.Fatalf("Replay: %v", err)
		}
		if len(rep.Differences) != 0 || rep.Stop.Kind != "ended" {
			t.Fatalf("Replay = %+v, want 0 differences and ended", rep)
		}
	})

	t.Run("Validation rejects invalid Effort and whitespace or newline Model", func(t *testing.T) {
		tmpl := sgChildDef("sg-bad-child")
		for _, tc := range []struct {
			name   string
			spec   wf.NodeSpec
			substr string
		}{
			{
				name:   "invalid effort",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Effort: "turbo"},
				substr: "invalid effort",
			},
			{
				name:   "whitespace-only model",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: "   "},
				substr: "invalid model",
			},
			{
				name:   "newline in model",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: "opus\n"},
				substr: "invalid model",
			},
			{
				name:   "leading space in model",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: " opus"},
				substr: "invalid model",
			},
			{
				name:   "option-shaped model --version",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: "--version"},
				substr: "invalid model",
			},
			{
				name:   "option-shaped model trim -x",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: " -x"},
				substr: "invalid model",
			},
			{
				name:   "internal space in model",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Model: "claude sonnet"},
				substr: "invalid model",
			},
			{
				name:   "option-shaped NodeSpec.Tools AllowedTools",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Tools: &wf.ToolPolicy{AllowedTools: []string{"--version"}}},
				substr: "must not start with '-'",
			},
			{
				name:   "option-shaped NodeSpec.Tools DisallowedTools",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Tools: &wf.ToolPolicy{DisallowedTools: []string{" --foo"}}},
				substr: "must not start with '-'",
			},
			{
				name:   "option-shaped NodeSpec.Tools MCPConfig",
				spec:   wf.NodeSpec{ID: "n1", Template: "child", Input: sgIn{Key: "n1"}, Tools: &wf.ToolPolicy{MCPConfig: "--version"}},
				substr: "must not start with '-'",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				d := wf.New("sg-bad-" + strings.ReplaceAll(tc.name, " ", "-"))
				g := wf.NewSpawnGraph[sgState](d, func(wf.Ctx) (wf.GraphSpec, error) {
					return wf.GraphSpec{Nodes: []wf.NodeSpec{tc.spec}}, nil
				})
				g.Template("child", tmpl).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
				done, partial := wf.NewTerminal[sgDone](d, wf.Success), wf.NewTerminal[sgPartial](d, wf.Partial)
				g.Join(wf.AllOK(), g.To(done, "met"), g.To(partial, "partial"))

				h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "claude"})
				run := h.run(d, nil)
				h.next(run)
				st := h.status(run)
				if st.Phase != wf.RunBlocked || !strings.Contains(st.NothingReadyReason, tc.substr) {
					t.Fatalf("status = %+v, want blocked with %q", st, tc.substr)
				}
			})
		}
	})
}
