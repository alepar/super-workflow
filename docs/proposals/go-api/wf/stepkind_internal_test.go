package wf

import (
	"reflect"
	"slices"
	"testing"
)

// multiChildKind is a synthetic multi-template composite stepKind (the shape
// wf.SpawnGraph uses) that verifies every engine walker handles >1 child *Def
// and delegates through stepKind without type-switching on concrete kinds.
type multiChildKind struct {
	base
	defs    []*Def
	obs     []ObservationDesc
	outT    reflect.Type
	byClass map[OutcomeClass]edgeUse
	trigs   []trigger
}

func (k *multiChildKind) lint(*node) []Problem                   { return nil }
func (k *multiChildKind) execute(*cycle, *instance, *node) error { return nil }
func (k *multiChildKind) childDefs() []*Def                      { return k.defs }
func (k *multiChildKind) observations() []ObservationDesc        { return k.obs }
func (k *multiChildKind) outputType() reflect.Type               { return k.outT }
func (k *multiChildKind) classRoutes() map[OutcomeClass]edgeUse  { return k.byClass }
func (k *multiChildKind) triggers(*node) []trigger               { return k.trigs }

func TestStepKindMultiTemplate(t *testing.T) {
	type parentOut struct {
		Shared string `json:"shared"`
	}
	type synthJoinOut struct {
		Count int `json:"count"`
	}

	// Build two distinct child templates: tmplA (1 agent) and tmplB (2 sequential
	// agents + exported artifact).
	tmplA := New("tmpl-a")
	type aStep struct{}
	type aDone struct{}
	aAgent := NewAgent[aStep, struct{}](tmplA)
	aTerm := NewTerminal[aDone](tmplA, Success)
	aAgent.Spec(PromptText("a"), Retry(Const(1), aAgent.To(aTerm, "exhausted")))
	aAgent.Then(aAgent.To(aTerm, "ok"))

	tmplB := New("tmpl-b")
	type bStep1 struct{}
	type bStep2 struct{}
	type bDone struct{}
	bAgent1 := NewAgent[bStep1, struct{}](tmplB)
	bAgent2 := NewAgent[bStep2, struct{}](tmplB)
	bTerm := NewTerminal[bDone](tmplB, Success)
	bArt := NewArtifact[string](bAgent1, "b-report.md")
	Export(tmplB, bArt)
	bAgent1.Spec(PromptText("b1"), Retry(Const(1), bAgent1.To(bTerm, "exhausted")))
	bAgent1.Then(bAgent1.To(bAgent2, "next"))
	bAgent2.Spec(PromptText("b2"), Retry(Const(1), bAgent2.To(bTerm, "exhausted")))
	bAgent2.Then(bAgent2.To(bTerm, "ok"))

	parent := New("parent")
	type prep struct{}
	type done struct{}
	type stopped struct{}
	pPrep := NewCompute[prep, parentOut](parent, func(Ctx) (parentOut, error) { return parentOut{}, nil })
	pDone := NewTerminal[done](parent, Success)
	pStopped := NewTerminal[stopped](parent, Stopped)
	parent.OnFailure(Blocked, pStopped)

	obs := ObservationDesc{Adapter: "fsx", Op: "exists", Args: map[string]any{"path": "a.txt"}}
	k := &multiChildKind{
		base: base{"synth-graph"},
		defs: []*Def{tmplA, tmplB},
		obs:  []ObservationDesc{obs},
		outT: reflect.TypeFor[synthJoinOut](),
	}
	n := parent.add("Graph", k)
	parent.children = append(parent.children, tmplA, tmplB)

	doneEdge := n.to(pDone, "met")
	blockedEdge := n.to(pStopped, "own-blocked")
	k.byClass = map[OutcomeClass]edgeUse{Blocked: {e: blockedEdge}}
	k.trigs = []trigger{{u: edgeUse{e: doneEdge}, what: "synth join met", single: "no", why: "all nodes settled"}}
	n.routed = true

	pPrep.Then(pPrep.To(nodeState{n}, "start"))

	// 1. spawnedChild resolves both templates by name.
	if got := parent.spawnedChild("Graph", "tmpl-a"); got != tmplA {
		t.Fatalf("spawnedChild(tmpl-a) = %v, want tmplA", got)
	}
	if got := parent.spawnedChild("Graph", "tmpl-b"); got != tmplB {
		t.Fatalf("spawnedChild(tmpl-b) = %v, want tmplB", got)
	}

	// 2. childExport resolves exports from the second template too.
	ref := &artifactData{name: "b-report.md", via: n}
	if ex := childExport(ref); ex == nil || ex.name != "b-report.md" {
		t.Fatalf("childExport from second template = %v, want b-report.md", ex)
	}

	// 3. scopeBinds walks through multi-template entries into tmplB.
	if !scopeBinds([]*Def{parent, tmplB}, bAgent1.node(), "shared") {
		t.Fatal("scopeBinds failed to see parent field inside second child template")
	}

	// 4. templateOutputType treats multi-child composites like Sub/Map (no direct wf.Out).
	if got := templateOutputType(n); got != nil {
		t.Fatalf("templateOutputType(multi-child) = %v, want nil", got)
	}
	if got := n.kind.outputType(); got != reflect.TypeFor[synthJoinOut]() {
		t.Fatalf("stepKind.outputType() = %v, want synthJoinOut", got)
	}

	// 5. nodeReads & StateView.ObservationKinds delegate to stepKind.observations().
	if reads := nodeReads(n); len(reads) != 1 || reads[0].Adapter != "fsx" || reads[0].Op != "exists" {
		t.Fatalf("nodeReads = %+v", reads)
	}
	var sv StateView
	for _, s := range ownStates(parent) {
		if s.Name == "Graph" {
			sv = s
			break
		}
	}
	if kinds := sv.ObservationKinds(); len(kinds) != 1 || kinds[0] != (EffectKind{Adapter: "fsx", Op: "exists"}) {
		t.Fatalf("ObservationKinds = %+v", kinds)
	}

	// 6. ownClassRoute & sealDefaults honor stepKind.classRoutes().
	if u, ok := ownClassRoute(n, Blocked); !ok || u.e != blockedEdge {
		t.Fatalf("ownClassRoute(Blocked) = (%v, %v), want own-blocked", u, ok)
	}
	if _, hasDefault := n.defaults[Blocked]; hasDefault {
		t.Fatal("sealDefaults added default Blocked edge despite kind-owned classRoutes()")
	}

	// 7. triggersOf includes stepKind.triggers(n).
	trigs := triggersOf(n)
	if !slices.ContainsFunc(trigs, func(tr trigger) bool { return tr.what == "synth join met" }) {
		t.Fatalf("triggersOf missing custom kind trigger: %+v", trigs)
	}

	// 8. agentsAhead sums agents across both templates (1 in tmplA + 2 in tmplB = 3).
	if got := agentsAhead(parent, "Graph", true, map[*Def]bool{parent: true}); got != 3 {
		t.Fatalf("agentsAhead = %d, want 3 (1 + 2 across both templates)", got)
	}

	// 9. computeDepths uses max depth across templates (max(1, 2) = 2).
	dd := computeDepths(parent, map[*Def]bool{})
	if got := dd.at["Graph"]; got != 2 {
		t.Fatalf("computeDepths.at[Graph] = %d, want 2", got)
	}

	// 10. childNameClashes walks all templates and catches a same-name/different-shape clash.
	clash := New("tmpl-a")
	type clashDone struct{}
	NewTerminal[clashDone](clash, Stopped)
	k.defs = append(k.defs, clash)
	clashes := childNameClashes(parent)
	if len(clashes) != 1 || clashes[0].name != "tmpl-a" {
		t.Fatalf("childNameClashes = %+v, want 1 clash on tmpl-a", clashes)
	}
}

type nodeState struct{ n *node }

func (s nodeState) node() *node { return s.n }
