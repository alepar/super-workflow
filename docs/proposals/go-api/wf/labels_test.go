package wf

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type (
	lblAgent       struct{}
	lblScribe      struct{}
	lblSub         struct{}
	lblMap         struct{}
	lblGraph       struct{}
	lblEnd         struct{}
	lblStop        struct{}
	lblSubAgent    struct{}
	lblMapAgent    struct{}
	lblGraphAgentA struct{}
	lblGraphAgentB struct{}
	lblNestedSub   struct{}
	lblNestedAgent struct{}
	lblItem        struct {
		Key string `json:"key"`
	}
	lblRes struct {
		OK bool `json:"ok" description:"whether step succeeded"`
	}
)

func lblLeafChildDef(name string) Child[lblItem, lblRes] {
	d := New(name)
	a := NewAgent[lblAgent, lblRes](d)
	ok := NewTerminal[lblEnd](d, Success)
	stop := NewTerminal[lblStop](d, Stopped)
	d.OnFailure(Blocked, stop)
	toOK := a.To(ok, "ok")
	a.Spec(PromptText("leaf {{in}}", As("in", ChildInput())), Retry[lblAgent](Const(1), a.To(stop, "exhausted")))
	a.Then(toOK)
	Yield(ok, func(c Ctx) lblRes { return OutputOf(c, a) })
	Yield(stop, func(Ctx) lblRes { return lblRes{} })
	return Typed[lblItem, lblRes](d)
}

func TestLabelBuildersAccumulateRawAndInspectCanonical(t *testing.T) {
	t.Parallel()

	// Coordinator session has no CoordinatorLabels builder method; it always
	// uses the canonical default ["coordinator"].
	if _, has := reflect.TypeFor[*Def]().MethodByName("CoordinatorLabels"); has {
		t.Fatal("Def must not expose a CoordinatorLabels builder")
	}

	subChild := lblLeafChildDef("lbl-sub-child")
	subChild.Def().Labels("child-b", "child-a").Labels("child-b")

	mapChild := lblLeafChildDef("lbl-map-child")
	tmplA := lblLeafChildDef("lbl-tmpl-a")
	tmplB := lblLeafChildDef("lbl-tmpl-b")
	tmplB.Def().Labels("tmpl-b")

	d := New("lbl-builders").Labels("root-z", "root-a").Labels("root-z")
	ag := NewAgent[lblAgent, lblRes](d).Labels("judge", "alpha").Labels("judge")
	sub := NewSub[lblSub](d, subChild, func(Ctx) lblItem { return lblItem{Key: "s"} }).
		Labels("roast-design", "roast").
		Labels("roast")
	mp := NewMap[lblMap](d, FromValues(lblItem{Key: "k1"}), func(it lblItem) string { return it.Key }, mapChild).
		Labels("fan-b").
		Labels("fan-a", "fan-b")
	sg := NewSpawnGraph[lblGraph](d, func(Ctx) (GraphSpec, error) {
		return GraphSpec{Nodes: []NodeSpec{{ID: "n1", Template: "a", Input: lblItem{Key: "n1"}}}}, nil
	}).
		Template("a", tmplA.Def()).
		Template("b", tmplB.Def()).
		Bounds(GraphBounds{MaxNodes: 4, MaxDepth: 2}).
		Labels("dag-2", "dag-1").
		Labels("dag-2")
	end := NewTerminal[lblEnd](d, Success)
	stop := NewTerminal[lblStop](d, Stopped)
	d.OnFailure(Blocked, stop)

	ag.Spec(PromptText("agent"), Retry[lblAgent](Const(1), ag.To(stop, "exhausted")))
	ag.Then(ag.To(sub, "to sub"))
	sub.Exits(OnExit[lblEnd](sub.To(mp, "sub ok")), OnExit[lblStop](sub.To(stop, "sub stop")))
	mp.Join(AllOK(), mp.To(sg, "map ok"), mp.To(stop, "map partial"))
	sg.Join(AllOK(), sg.To(end, "graph ok"), sg.To(stop, "graph partial"))

	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint() unexpected problems: %v", ps)
	}

	// Raw slices retain caller order and duplicates for Lint inspection.
	if !slices.Equal(d.labels, []string{"root-z", "root-a", "root-z"}) {
		t.Fatalf("Def raw labels = %v", d.labels)
	}
	if !slices.Equal(ag.n.labels, []string{"judge", "alpha", "judge"}) {
		t.Fatalf("Agent raw labels = %v", ag.n.labels)
	}
	if !slices.Equal(sub.n.labels, []string{"roast-design", "roast", "roast"}) {
		t.Fatalf("Sub raw labels = %v", sub.n.labels)
	}
	if !slices.Equal(mp.n.labels, []string{"fan-b", "fan-a", "fan-b"}) {
		t.Fatalf("Map raw labels = %v", mp.n.labels)
	}
	if !slices.Equal(sg.n.labels, []string{"dag-2", "dag-1", "dag-2"}) {
		t.Fatalf("SpawnGraph raw labels = %v", sg.n.labels)
	}

	// Inspect exposes canonical sorted deduplicated slices (and nil when unset).
	view := Inspect(d)
	if !slices.Equal(view.Labels, []string{"root-a", "root-z"}) {
		t.Fatalf("DefView.Labels = %v, want [root-a root-z]", view.Labels)
	}
	byState := map[string]StateView{}
	for _, sv := range view.States {
		byState[sv.Name] = sv
	}
	if !slices.Equal(byState["lblAgent"].Labels, []string{"alpha", "judge"}) {
		t.Fatalf("Agent StateView.Labels = %v", byState["lblAgent"].Labels)
	}
	if !slices.Equal(byState["lblSub"].Labels, []string{"roast", "roast-design"}) {
		t.Fatalf("Sub StateView.Labels = %v", byState["lblSub"].Labels)
	}
	if !slices.Equal(byState["lblMap"].Labels, []string{"fan-a", "fan-b"}) {
		t.Fatalf("Map StateView.Labels = %v", byState["lblMap"].Labels)
	}
	if !slices.Equal(byState["lblGraph"].Labels, []string{"dag-1", "dag-2"}) {
		t.Fatalf("SpawnGraph StateView.Labels = %v", byState["lblGraph"].Labels)
	}
	if byState["lblEnd"].Labels != nil {
		t.Fatalf("unlabeled Terminal StateView.Labels = %#v, want nil", byState["lblEnd"].Labels)
	}

	byChild := map[string]DefView{}
	for _, cv := range view.Children {
		byChild[cv.Name] = cv
	}
	if !slices.Equal(byChild["lbl-sub-child"].Labels, []string{"child-a", "child-b"}) {
		t.Fatalf("sub child DefView.Labels = %v", byChild["lbl-sub-child"].Labels)
	}
	if byChild["lbl-map-child"].Labels != nil {
		t.Fatalf("unlabeled map child DefView.Labels = %#v, want nil", byChild["lbl-map-child"].Labels)
	}
	if !slices.Equal(byChild["lbl-tmpl-b"].Labels, []string{"tmpl-b"}) {
		t.Fatalf("SpawnGraph tmplB DefView.Labels = %v", byChild["lbl-tmpl-b"].Labels)
	}

	// JSON marshaling uses "labels" when non-empty and omits it when nil.
	labeledStateJSON, err := json.Marshal(byState["lblSub"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(labeledStateJSON), `"labels":["roast","roast-design"]`) {
		t.Fatalf("labeled StateView JSON missing canonical labels: %s", labeledStateJSON)
	}
	unlabeledStateJSON, err := json.Marshal(byState["lblEnd"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unlabeledStateJSON), `"labels"`) {
		t.Fatalf("unlabeled StateView JSON did not omit labels: %s", unlabeledStateJSON)
	}
	unlabeledChildJSON, err := json.Marshal(byChild["lbl-map-child"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unlabeledChildJSON), `"labels"`) {
		t.Fatalf("unlabeled DefView JSON did not omit labels: %s", unlabeledChildJSON)
	}
}

func TestLabelInheritanceAcrossEngineHierarchy(t *testing.T) {
	t.Parallel()

	// 1. Worked example from design.md Section 3.3 using public fluent builders:
	// root Def -> Sub.Labels("roast", "roast-design") -> child Def with
	// Agent.Labels("judge") -> ["judge", "roast", "roast-design"].
	roastChild := New("roast-child")
	judge := NewAgent[lblAgent, lblRes](roastChild).Labels("judge")
	scribe := NewAgent[lblScribe, lblRes](roastChild).Labels("scribe")
	cOK := NewTerminal[lblEnd](roastChild, Success)
	cStop := NewTerminal[lblStop](roastChild, Stopped)
	roastChild.OnFailure(Blocked, cStop)
	judge.Spec(PromptText("judge {{in}}", As("in", ChildInput())), Retry[lblAgent](Const(1), judge.To(cStop, "exhausted")))
	judge.Then(judge.To(scribe, "to scribe"))
	scribe.Spec(PromptText("scribe"), Retry[lblScribe](Const(1), scribe.To(cStop, "exhausted")))
	scribe.Then(scribe.To(cOK, "done"))
	Yield(cOK, func(c Ctx) lblRes { return OutputOf(c, scribe) })
	Yield(cStop, func(Ctx) lblRes { return lblRes{} })

	workedRoot := New("worked-root")
	roastSub := NewSub[lblSub](workedRoot, Typed[lblItem, lblRes](roastChild), func(Ctx) lblItem {
		return lblItem{Key: "design"}
	}).Labels("roast", "roast-design")
	wOK := NewTerminal[lblEnd](workedRoot, Success)
	wStop := NewTerminal[lblStop](workedRoot, Stopped)
	workedRoot.OnFailure(Blocked, wStop)
	roastSub.Exits(OnExit[lblEnd](roastSub.To(wOK, "ok")), OnExit[lblStop](roastSub.To(wStop, "stop")))
	if ps := workedRoot.Lint(); len(ps) != 0 {
		t.Fatalf("workedRoot.Lint() = %v", ps)
	}

	j := MemJournal()
	e := NewEngine(j, NewAdapters(), EngineOptions{}).(*Engine)
	runID, err := e.Run(workedRoot, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Next(runID, ""); err != nil {
		t.Fatal(err)
	}
	unlock, err := j.Lock(runID)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := j.Records(runID)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	st, err := foldRun(recs, workedRoot)
	if err != nil {
		t.Fatal(err)
	}
	var subInst *instance
	for _, in := range st.insts {
		if in.ID != "" && in.def == roastChild {
			subInst = in
			break
		}
	}
	if subInst == nil {
		t.Fatal("expected spawned Sub child instance in folded runState")
	}
	if got, want := st.effectiveLabels(subInst, "lblAgent"), []string{"judge", "roast", "roast-design"}; !slices.Equal(got, want) {
		t.Fatalf("worked example Judge effectiveLabels = %v, want %v", got, want)
	}
	if got, want := st.effectiveLabels(subInst, "lblScribe"), []string{"roast", "roast-design", "scribe"}; !slices.Equal(got, want) {
		t.Fatalf("worked example Scribe effectiveLabels = %v, want %v", got, want)
	}

	// 2. Full 4-level live engine run:
	// root Def("root-def", "shared")
	//   -> Sub("roast", "roast-design")
	//     -> subChild Def("sub-def") -> Map("batch", "shared")
	//       -> mapChild Def("map-def") -> SpawnGraph("dag")
	//         -> tmplA Def("tmpl-a") -> Agent("judge", "shared")
	//         -> tmplB Def (no own labels) -> Agent (no own labels; pure ancestor inheritance)
	tmplADef := New("deep-tmpl-a").Labels("tmpl-a")
	gaA := NewAgent[lblGraphAgentA, lblRes](tmplADef).Labels("judge", "shared")
	gaAOK := NewTerminal[lblEnd](tmplADef, Success)
	gaAStop := NewTerminal[lblStop](tmplADef, Stopped)
	tmplADef.OnFailure(Blocked, gaAStop)
	gaA.Spec(PromptText("a {{in}}", As("in", ChildInput())), Retry[lblGraphAgentA](Const(1), gaA.To(gaAStop, "exhausted")))
	gaA.Then(gaA.To(gaAOK, "ok"))
	Yield(gaAOK, func(c Ctx) lblRes { return OutputOf(c, gaA) })
	Yield(gaAStop, func(Ctx) lblRes { return lblRes{} })
	Typed[lblItem, lblRes](tmplADef)

	tmplBDef := New("deep-tmpl-b")
	gaB := NewAgent[lblGraphAgentB, lblRes](tmplBDef)
	gaBOK := NewTerminal[lblEnd](tmplBDef, Success)
	gaBStop := NewTerminal[lblStop](tmplBDef, Stopped)
	tmplBDef.OnFailure(Blocked, gaBStop)
	gaB.Spec(PromptText("b {{in}}", As("in", ChildInput())), Retry[lblGraphAgentB](Const(1), gaB.To(gaBStop, "exhausted")))
	gaB.Then(gaB.To(gaBOK, "ok"))
	Yield(gaBOK, func(c Ctx) lblRes { return OutputOf(c, gaB) })
	Yield(gaBStop, func(Ctx) lblRes { return lblRes{} })
	Typed[lblItem, lblRes](tmplBDef)

	graphHostDef := New("deep-map-child").Labels("map-def")
	sg := NewSpawnGraph[lblGraph](graphHostDef, func(Ctx) (GraphSpec, error) {
		return GraphSpec{
			Nodes: []NodeSpec{
				{ID: "na", Template: "alpha", Input: lblItem{Key: "na"}},
				{ID: "nb", Template: "beta", Input: lblItem{Key: "nb"}},
			},
		}, nil
	}).
		Templates(map[string]*Def{"alpha": tmplADef, "beta": tmplBDef}).
		Bounds(GraphBounds{MaxNodes: 4, MaxDepth: 2}).
		Labels("dag")
	ghOK := NewTerminal[lblEnd](graphHostDef, Success)
	ghStop := NewTerminal[lblStop](graphHostDef, Stopped)
	graphHostDef.OnFailure(Blocked, ghStop)
	sg.Join(AllOK(), sg.To(ghOK, "ok"), sg.To(ghStop, "partial"))
	Yield(ghOK, func(Ctx) lblRes { return lblRes{OK: true} })
	Yield(ghStop, func(Ctx) lblRes { return lblRes{} })

	mapHostDef := New("deep-sub-child").Labels("sub-def")
	mp := NewMap[lblMap](mapHostDef, FromValues(lblItem{Key: "item1"}), func(it lblItem) string { return it.Key }, Typed[lblItem, lblRes](graphHostDef)).
		Labels("batch", "shared")
	mhOK := NewTerminal[lblEnd](mapHostDef, Success)
	mhStop := NewTerminal[lblStop](mapHostDef, Stopped)
	mapHostDef.OnFailure(Blocked, mhStop)
	mp.Join(AllOK(), mp.To(mhOK, "ok"), mp.To(mhStop, "partial"))
	Yield(mhOK, func(Ctx) lblRes { return lblRes{OK: true} })
	Yield(mhStop, func(Ctx) lblRes { return lblRes{} })

	deepRoot := New("deep-root").Labels("root-def", "shared")
	deepSub := NewSub[lblSub](deepRoot, Typed[lblItem, lblRes](mapHostDef), func(Ctx) lblItem {
		return lblItem{Key: "top"}
	}).Labels("roast", "roast-design")
	drOK := NewTerminal[lblEnd](deepRoot, Success)
	drStop := NewTerminal[lblStop](deepRoot, Stopped)
	deepRoot.OnFailure(Blocked, drStop)
	deepSub.Exits(OnExit[lblEnd](deepSub.To(drOK, "ok")), OnExit[lblStop](deepSub.To(drStop, "stop")))

	if ps := deepRoot.Lint(); len(ps) != 0 {
		t.Fatalf("deepRoot.Lint() = %v", ps)
	}

	j2 := MemJournal()
	e2 := NewEngine(j2, NewAdapters(), EngineOptions{}).(*Engine)
	deepRun, err := e2.Run(deepRoot, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e2.HandOut(deepRun, 4); err != nil {
		t.Fatal(err)
	}
	unlock2, err := j2.Lock(deepRun)
	if err != nil {
		t.Fatal(err)
	}
	recs2, err := j2.Records(deepRun)
	unlock2()
	if err != nil {
		t.Fatal(err)
	}
	st2, err := foldRun(recs2, deepRoot)
	if err != nil {
		t.Fatal(err)
	}

	var instA, instB *instance
	for _, in := range st2.insts {
		switch in.def {
		case tmplADef:
			instA = in
		case tmplBDef:
			instB = in
		}
	}
	if instA == nil || instB == nil {
		t.Fatalf("expected spawned SpawnGraph template instances, got instA=%v instB=%v", instA, instB)
	}

	wantAncestors := []string{
		"batch",
		"dag",
		"map-def",
		"roast",
		"roast-design",
		"root-def",
		"shared",
		"sub-def",
	}
	wantA := []string{
		"batch",
		"dag",
		"judge",
		"map-def",
		"roast",
		"roast-design",
		"root-def",
		"shared",
		"sub-def",
		"tmpl-a",
	}
	if got := st2.effectiveLabels(instA, "lblGraphAgentA"); !slices.Equal(got, wantA) {
		t.Fatalf("tmplA effectiveLabels =\n%v\nwant\n%v", got, wantA)
	}
	if got := st2.effectiveLabels(instB, "lblGraphAgentB"); !slices.Equal(got, wantAncestors) {
		t.Fatalf("tmplB (pure ancestor inheritance) effectiveLabels =\n%v\nwant\n%v", got, wantAncestors)
	}
}

func TestRuleLabelLintDiagnosticsAndTransitiveReachability(t *testing.T) {
	t.Parallel()

	// 1. Valid boundary labels pass RuleLabel.
	valid := []string{"a", "0", "9", "judge", "roast-design", "phase_1", "a0-_z9"}
	dValid := New("valid-labels").Labels(valid...)
	aValid := NewAgent[lblAgent, lblRes](dValid).Labels(valid...)
	endValid := NewTerminal[lblEnd](dValid, Success)
	stopValid := NewTerminal[lblStop](dValid, Stopped)
	dValid.OnFailure(Blocked, stopValid)
	aValid.Spec(PromptText("ok"), Retry[lblAgent](Const(1), aValid.To(stopValid, "exhausted")))
	aValid.Then(aValid.To(endValid, "done"))
	if ps := dValid.Lint(); len(ps) != 0 {
		t.Fatalf("valid labels reported problems: %v", ps)
	}

	// 2. Every invalid label syntax class fires RuleLabel ("label-format") at SeverityError.
	invalidCases := []struct {
		name  string
		label string
	}{
		{"empty", ""},
		{"uppercase", "Judge"},
		{"reserved_total_uppercase", "TOTAL"},
		{"internal_space", "roast design"},
		{"leading_space", " judge"},
		{"trailing_space", "judge "},
		{"newline", "judge\n"},
		{"tab", "judge\t1"},
		{"leading_hyphen", "-roast"},
		{"leading_underscore", "_roast"},
		{"dot", "roast.design"},
		{"slash", "roast/design"},
		{"colon", "roast:1"},
		{"non_ascii", "röast"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			d := New("invalid-def").Labels(tc.label)
			a := NewAgent[lblAgent, lblRes](d).Labels(tc.label)
			end := NewTerminal[lblEnd](d, Success)
			stop := NewTerminal[lblStop](d, Stopped)
			d.OnFailure(Blocked, stop)
			a.Spec(PromptText("p"), Retry[lblAgent](Const(1), a.To(stop, "exhausted")))
			a.Then(a.To(end, "done"))

			var gotPaths []string
			for _, p := range d.Lint() {
				if p.Rule != RuleLabel {
					continue
				}
				if p.Severity != SeverityError {
					t.Fatalf("RuleLabel severity = %v, want SeverityError", p.Severity)
				}
				gotPaths = append(gotPaths, p.Path)
			}
			wantPaths := []string{"invalid-def", "invalid-def/lblAgent"}
			if !slices.Equal(gotPaths, wantPaths) {
				t.Fatalf("RuleLabel(%q) paths = %v, want %v", tc.label, gotPaths, wantPaths)
			}
		})
	}

	// 3. Transitive child definitions across Sub, Map, SpawnGraph templates
	// (including nested Sub inside a second SpawnGraph template), plus a custom
	// stepKind exposing a child solely through stepKind.childDefs().
	subLeaf := lblLeafChildDef("sub-kid")
	subLeaf.Def().Labels("BAD_SUB_DEF")
	subLeaf.Def().nodes[0].labels = []string{"-bad-sub-agent"}

	mapLeaf := lblLeafChildDef("map-kid")
	mapLeaf.Def().Labels("bad map def")
	mapLeaf.Def().nodes[0].labels = []string{"_bad_map_agent"}

	nestedLeaf := New("nested-kid").Labels("")
	na := NewAgent[lblNestedAgent, lblRes](nestedLeaf).Labels("BadNested")
	nOK := NewTerminal[lblEnd](nestedLeaf, Success)
	nStop := NewTerminal[lblStop](nestedLeaf, Stopped)
	nestedLeaf.OnFailure(Blocked, nStop)
	na.Spec(PromptText("n {{in}}", As("in", ChildInput())), Retry[lblNestedAgent](Const(1), na.To(nStop, "exhausted")))
	na.Then(na.To(nOK, "ok"))
	Yield(nOK, func(c Ctx) lblRes { return OutputOf(c, na) })
	Yield(nStop, func(Ctx) lblRes { return lblRes{} })

	tmpl1 := lblLeafChildDef("sg-kid-1")
	tmpl1.Def().Labels("-bad-tmpl-1")

	tmpl2 := New("sg-kid-2").Labels("_bad_tmpl_2")
	ns := NewSub[lblNestedSub](tmpl2, Typed[lblItem, lblRes](nestedLeaf), func(Ctx) lblItem { return lblItem{Key: "x"} }).
		Labels("BAD_NESTED_SUB")
	t2OK := NewTerminal[lblEnd](tmpl2, Success)
	t2Stop := NewTerminal[lblStop](tmpl2, Stopped)
	tmpl2.OnFailure(Blocked, t2Stop)
	ns.Exits(OnExit[lblEnd](ns.To(t2OK, "ok")), OnExit[lblStop](ns.To(t2Stop, "stop")))
	Yield(t2OK, func(Ctx) lblRes { return lblRes{OK: true} })
	Yield(t2Stop, func(Ctx) lblRes { return lblRes{} })
	Typed[lblItem, lblRes](tmpl2)

	onlyViaStepKind := New("stepkind-only-kid").Labels("BAD_STEPKIND_DEF")
	skEnd := NewTerminal[lblEnd](onlyViaStepKind, Success)
	_ = skEnd

	root := New("lint-tree").Labels("")
	end := NewTerminal[lblEnd](root, Success)
	stop := NewTerminal[lblStop](root, Stopped)
	root.OnFailure(Blocked, stop)

	sub := NewSub[lblSub](root, subLeaf, func(Ctx) lblItem { return lblItem{Key: "s"} }).Labels("SubUpper")
	mp := NewMap[lblMap](root, FromValues(lblItem{Key: "m"}), func(it lblItem) string { return it.Key }, mapLeaf).Labels("-map-hyphen")
	sg := NewSpawnGraph[lblGraph](root, func(Ctx) (GraphSpec, error) {
		return GraphSpec{}, nil
	}).
		Template("first", tmpl1.Def()).
		Template("second", tmpl2).
		Bounds(GraphBounds{MaxNodes: 2, MaxDepth: 2}).
		Labels("_graph_underscore")

	// Custom stepKind child not appended to root.children, reachable only via stepKind.childDefs().
	synth := root.add("SynthComposite", &multiChildKind{
		base: base{"synth-graph"},
		defs: []*Def{onlyViaStepKind},
	})
	synthDone := synth.to(end, "done")
	synth.routed = true

	sub.Exits(OnExit[lblEnd](sub.To(mp, "ok")), OnExit[lblStop](sub.To(stop, "stop")))
	mp.Join(AllOK(), mp.To(sg, "ok"), mp.To(stop, "partial"))
	sg.Join(AllOK(), sg.To(nodeState{synth}, "ok"), sg.To(stop, "partial"))
	_ = synthDone

	var gotPaths []string
	for _, p := range root.Lint() {
		if p.Rule == RuleLabel {
			gotPaths = append(gotPaths, p.Path)
		}
	}
	wantAll := []string{
		"lint-tree",
		"lint-tree/lblSub",
		"lint-tree/lblMap",
		"lint-tree/lblGraph",
		"lint-tree/sub-kid",
		"lint-tree/sub-kid/lblAgent",
		"lint-tree/map-kid",
		"lint-tree/map-kid/lblAgent",
		"lint-tree/sg-kid-1",
		"lint-tree/sg-kid-2",
		"lint-tree/sg-kid-2/lblNestedSub",
		"lint-tree/sg-kid-2/nested-kid",
		"lint-tree/sg-kid-2/nested-kid/lblNestedAgent",
		"lint-tree/stepkind-only-kid",
	}
	if !slices.Equal(gotPaths, wantAll) {
		t.Fatalf("transitive RuleLabel paths =\n%v\nwant\n%v", gotPaths, wantAll)
	}
}

func TestLabelsRenderAndHashStability(t *testing.T) {
	t.Parallel()

	// 1. Unlabeled definition omits "labels" from Inspect JSON (guaranteeing
	// byte-identical Def.Hash()) and omits "labels=[" in Render().
	baseValid := validDef()
	if strings.Contains(baseValid.Render(), "labels=[") {
		t.Fatalf("unlabeled validDef().Render() unexpectedly contains labels=[:\n%s", baseValid.Render())
	}
	rawValidView, err := json.Marshal(Inspect(baseValid))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawValidView), `"labels"`) {
		t.Fatalf("unlabeled Inspect(validDef()) JSON unexpectedly contains labels field: %s", rawValidView)
	}

	buildComposite := func(labelFn func(root *Def, ag *Agent[lblAgent, lblRes], sub *Sub[lblSub, lblItem, lblRes], mp *Map[lblMap, lblItem, string, lblRes], sg *SpawnGraph[lblGraph], subChild, tmpl *Def)) *Def {
		sc := lblLeafChildDef("hash-sub-child")
		mc := lblLeafChildDef("hash-map-child")
		tc := lblLeafChildDef("hash-sg-tmpl")

		d := New("hash-composite").Version(1)
		ag := NewAgent[lblAgent, lblRes](d)
		sub := NewSub[lblSub](d, sc, func(Ctx) lblItem { return lblItem{Key: "s"} })
		mp := NewMap[lblMap](d, FromValues(lblItem{Key: "k"}), func(it lblItem) string { return it.Key }, mc)
		sg := NewSpawnGraph[lblGraph](d, func(Ctx) (GraphSpec, error) { return GraphSpec{}, nil }).
			Template("only", tc.Def()).
			Bounds(GraphBounds{MaxNodes: 2, MaxDepth: 1})
		end := NewTerminal[lblEnd](d, Success)
		stop := NewTerminal[lblStop](d, Stopped)
		d.OnFailure(Blocked, stop)

		ag.Spec(PromptText("go"), Retry[lblAgent](Const(1), ag.To(stop, "exhausted")))
		ag.Then(ag.To(sub, "to sub"))
		sub.Exits(OnExit[lblEnd](sub.To(mp, "ok")), OnExit[lblStop](sub.To(stop, "stop")))
		mp.Join(AllOK(), mp.To(sg, "ok"), mp.To(stop, "partial"))
		sg.Join(AllOK(), sg.To(end, "ok"), sg.To(stop, "partial"))

		if labelFn != nil {
			labelFn(d, ag, sub, mp, sg, sc.Def(), tc.Def())
		}
		return d
	}

	unlabeled := buildComposite(nil)
	emptyCalls := buildComposite(func(root *Def, ag *Agent[lblAgent, lblRes], sub *Sub[lblSub, lblItem, lblRes], mp *Map[lblMap, lblItem, string, lblRes], sg *SpawnGraph[lblGraph], subChild, tmpl *Def) {
		root.Labels()
		ag.Labels()
		sub.Labels()
		mp.Labels()
		sg.Labels()
		subChild.Labels()
		tmpl.Labels()
	})

	if unlabeled.Hash() != emptyCalls.Hash() {
		t.Fatalf("empty .Labels() changed Def.Hash(): %s vs %s", unlabeled.Hash(), emptyCalls.Hash())
	}
	if unlabeled.Render() != emptyCalls.Render() {
		t.Fatalf("empty .Labels() changed Def.Render():\n%s\nvs\n%s", unlabeled.Render(), emptyCalls.Render())
	}
	if strings.Contains(unlabeled.Render(), "labels=[") {
		t.Fatalf("unlabeled composite Render() contains labels=[:\n%s", unlabeled.Render())
	}

	// Verify validDef() hash invariance when empty .Labels() is called on it.
	validWithEmpty := validDef().Labels()
	if validWithEmpty.Hash() != baseValid.Hash() {
		t.Fatalf("validDef().Labels() changed hash: %s vs %s", validWithEmpty.Hash(), baseValid.Hash())
	}

	// 2. Canonical set semantics: different order and duplicate .Labels(...) calls
	// produce identical Inspect, Render, and Hash.
	labeledOrderA := buildComposite(func(root *Def, ag *Agent[lblAgent, lblRes], sub *Sub[lblSub, lblItem, lblRes], mp *Map[lblMap, lblItem, string, lblRes], sg *SpawnGraph[lblGraph], subChild, tmpl *Def) {
		root.Labels("suite", "ci")
		ag.Labels("judge", "entry")
		sub.Labels("roast-design", "roast")
		mp.Labels("batch")
		sg.Labels("dag", "wave-1")
		subChild.Labels("sub-child-lbl")
		tmpl.Labels("tmpl-lbl")
	})
	labeledOrderB := buildComposite(func(root *Def, ag *Agent[lblAgent, lblRes], sub *Sub[lblSub, lblItem, lblRes], mp *Map[lblMap, lblItem, string, lblRes], sg *SpawnGraph[lblGraph], subChild, tmpl *Def) {
		root.Labels("ci").Labels("suite", "ci")
		ag.Labels("entry", "judge", "entry")
		sub.Labels("roast").Labels("roast-design", "roast")
		mp.Labels("batch", "batch")
		sg.Labels("wave-1").Labels("dag")
		subChild.Labels("sub-child-lbl")
		tmpl.Labels("tmpl-lbl")
	})
	if ps := labeledOrderA.Lint(); len(ps) != 0 {
		t.Fatalf("labeledOrderA.Lint() = %v", ps)
	}
	if labeledOrderA.Hash() != labeledOrderB.Hash() {
		t.Fatalf("canonical label order/dedup produced different hashes: %s vs %s", labeledOrderA.Hash(), labeledOrderB.Hash())
	}
	rendered := labeledOrderA.Render()
	if rendered != labeledOrderB.Render() {
		t.Fatalf("canonical label order/dedup produced different Render:\n%s\nvs\n%s", rendered, labeledOrderB.Render())
	}
	for _, want := range []string{
		"hash-composite v1 — 6 states, start: lblAgent labels=[ci, suite]",
		"agent → lblRes labels=[entry, judge]",
		"sub hash-sub-child labels=[roast, roast-design]",
		`map over values [{"key":"k"}] by string join all_ok labels=[batch]`,
		"spawn_graph join all_ok labels=[dag, wave-1]",
		"hash-sub-child v0 — 3 states, start: lblAgent labels=[sub-child-lbl]",
		"hash-sg-tmpl v0 — 3 states, start: lblAgent labels=[tmpl-lbl]",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("Render() missing %q:\n%s", want, rendered)
		}
	}

	// 3. Sensitivity: adding/changing a label at any site changes Def.Hash() and Def.Render().
	baseHash := unlabeled.Hash()
	mutations := []struct {
		name  string
		apply func(root *Def, ag *Agent[lblAgent, lblRes], sub *Sub[lblSub, lblItem, lblRes], mp *Map[lblMap, lblItem, string, lblRes], sg *SpawnGraph[lblGraph], subChild, tmpl *Def)
	}{
		{"root_def", func(root *Def, _ *Agent[lblAgent, lblRes], _ *Sub[lblSub, lblItem, lblRes], _ *Map[lblMap, lblItem, string, lblRes], _ *SpawnGraph[lblGraph], _, _ *Def) {
			root.Labels("suite")
		}},
		{"agent", func(_ *Def, ag *Agent[lblAgent, lblRes], _ *Sub[lblSub, lblItem, lblRes], _ *Map[lblMap, lblItem, string, lblRes], _ *SpawnGraph[lblGraph], _, _ *Def) {
			ag.Labels("judge")
		}},
		{"sub", func(_ *Def, _ *Agent[lblAgent, lblRes], sub *Sub[lblSub, lblItem, lblRes], _ *Map[lblMap, lblItem, string, lblRes], _ *SpawnGraph[lblGraph], _, _ *Def) {
			sub.Labels("roast")
		}},
		{"map", func(_ *Def, _ *Agent[lblAgent, lblRes], _ *Sub[lblSub, lblItem, lblRes], mp *Map[lblMap, lblItem, string, lblRes], _ *SpawnGraph[lblGraph], _, _ *Def) {
			mp.Labels("batch")
		}},
		{"spawn_graph", func(_ *Def, _ *Agent[lblAgent, lblRes], _ *Sub[lblSub, lblItem, lblRes], _ *Map[lblMap, lblItem, string, lblRes], sg *SpawnGraph[lblGraph], _, _ *Def) {
			sg.Labels("dag")
		}},
		{"sub_child_def", func(_ *Def, _ *Agent[lblAgent, lblRes], _ *Sub[lblSub, lblItem, lblRes], _ *Map[lblMap, lblItem, string, lblRes], _ *SpawnGraph[lblGraph], subChild, _ *Def) {
			subChild.Labels("child")
		}},
		{"spawn_graph_template_def", func(_ *Def, _ *Agent[lblAgent, lblRes], _ *Sub[lblSub, lblItem, lblRes], _ *Map[lblMap, lblItem, string, lblRes], _ *SpawnGraph[lblGraph], _, tmpl *Def) {
			tmpl.Labels("tmpl")
		}},
	}
	seenHashes := map[string]string{"unlabeled": baseHash}
	for _, m := range mutations {
		mut := buildComposite(m.apply)
		h := mut.Hash()
		if prev, exists := seenHashes[h]; exists {
			t.Fatalf("mutation %s collided in Hash (%s) with %s", m.name, h, prev)
		}
		seenHashes[h] = m.name
		if mut.Render() == unlabeled.Render() {
			t.Fatalf("mutation %s did not change Render()", m.name)
		}
	}
}
