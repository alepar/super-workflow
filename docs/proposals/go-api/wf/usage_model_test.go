package wf

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func TestCanonicalLabels(t *testing.T) {
	t.Parallel()

	if got := canonicalLabels(nil); got != nil {
		t.Fatalf("canonicalLabels(nil) = %#v, want nil", got)
	}
	if got := canonicalLabels([]string{}); got != nil {
		t.Fatalf("canonicalLabels([]string{}) = %#v, want nil", got)
	}

	raw := []string{"roast-design", "judge", "roast", "judge", "a"}
	orig := slices.Clone(raw)
	got := canonicalLabels(raw)
	want := []string{"a", "judge", "roast", "roast-design"}
	if !slices.Equal(got, want) {
		t.Fatalf("canonicalLabels(%v) = %v, want %v", orig, got, want)
	}
	if !slices.Equal(raw, orig) {
		t.Fatalf("canonicalLabels mutated input slice: got %v, want %v", raw, orig)
	}
}

type (
	umRootSub    struct{}
	umSubMap     struct{}
	umMapGraph   struct{}
	umLeafJudge  struct{}
	umLeafScribe struct{}
	umLeafEnd    struct{}
	umItem       struct{ ID string }
	umRes        struct{}
)

func TestEffectiveLabelsInheritance(t *testing.T) {
	t.Parallel()

	// Nil safety on empty/nil state or instance.
	var nilState *runState
	if got := nilState.effectiveLabels(nil, "x"); got != nil {
		t.Fatalf("nilState.effectiveLabels(nil) = %v, want nil", got)
	}

	// Spec worked example: root Def spawns Sub labeled "roast", "roast-design" ->
	// child Def contains Agent labeled "judge" -> ["judge", "roast", "roast-design"].
	childDef := New("roast-child")
	judge := NewAgent[umLeafJudge, string](childDef)
	scribe := NewAgent[umLeafScribe, string](childDef)
	childEnd := NewTerminal[umLeafEnd](childDef, Success)
	judge.n.labels = []string{"judge"}
	scribe.n.labels = []string{"scribe"}
	jDone := judge.To(childEnd, "done")
	judge.Spec(PromptText("judge"), Retry(Const(1), jDone).OnClass(Blocked, judge.To(childEnd, "blocked")))
	judge.Route(func(string, Ctx) Edge[umLeafJudge] { return jDone }, jDone)
	sDone := scribe.To(childEnd, "done")
	scribe.Spec(PromptText("scribe"), Retry(Const(1), sDone).OnClass(Blocked, scribe.To(childEnd, "blocked")))
	scribe.Route(func(string, Ctx) Edge[umLeafScribe] { return sDone }, sDone)
	Yield(childEnd, func(Ctx) umRes { return umRes{} })

	rootDef := New("root")
	sub := NewSub[umRootSub](rootDef, Typed[umItem, umRes](childDef), func(Ctx) umItem { return umItem{} })
	sub.n.labels = []string{"roast", "roast-design"}
	rootEnd := NewTerminal[umLeafEnd](rootDef, Success)
	sub.Exits(OnExit[umLeafEnd](sub.To(rootEnd, "done")))

	rootInst := newInstance("", "", rootDef)
	subInst := newInstance("umRootSub#1", "", childDef)
	subInst.Spawner = "umRootSub"
	st := &runState{
		def: rootDef,
		insts: map[string]*instance{
			"":            rootInst,
			"umRootSub#1": subInst,
		},
	}

	got := st.effectiveLabels(subInst, "umLeafJudge")
	want := []string{"judge", "roast", "roast-design"}
	if !slices.Equal(got, want) {
		t.Fatalf("worked example effectiveLabels = %v, want %v", got, want)
	}
	// Sibling state in the same child definition inherits ancestor labels + its
	// own label without leaking "judge".
	gotScribe := st.effectiveLabels(subInst, "umLeafScribe")
	wantScribe := []string{"roast", "roast-design", "scribe"}
	if !slices.Equal(gotScribe, wantScribe) {
		t.Fatalf("sibling effectiveLabels = %v, want %v", gotScribe, wantScribe)
	}

	// 4-level hierarchy: root Def -> Sub -> Map -> SpawnGraph -> Agent, with Def
	// and node labels at every level and overlapping duplicates.
	leafDef := New("leaf").Labels("leaf-def", "shared")
	leafAgent := NewAgent[umLeafJudge, string](leafDef)
	leafAgent.n.labels = []string{"judge", "shared"}

	graphHostDef := New("graph-host").Labels("graph-def")
	graphNode := graphHostDef.add("umMapGraph", &subKind{})
	graphNode.labels = []string{"spawn-graph", "roast"}

	mapHostDef := New("map-host").Labels("map-def")
	mapNode := mapHostDef.add("umSubMap", &subKind{})
	mapNode.labels = []string{"batch-map"}

	topDef := New("top").Labels("top-def").Labels("shared")
	topNode := topDef.add("umRootSub", &subKind{})
	topNode.labels = []string{"roast", "roast-design"}

	in0 := &instance{ID: "", def: topDef}
	in1 := &instance{ID: "sub#1", Parent: "", Spawner: "umRootSub", def: mapHostDef}
	in2 := &instance{ID: "sub#1/map[k]", Parent: "sub#1", Spawner: "umSubMap", def: graphHostDef}
	in3 := &instance{ID: "sub#1/map[k]/graph[n]", Parent: "sub#1/map[k]", Spawner: "umMapGraph", def: leafDef}
	deepSt := &runState{
		def: topDef,
		insts: map[string]*instance{
			in0.ID: in0,
			in1.ID: in1,
			in2.ID: in2,
			in3.ID: in3,
		},
	}
	gotDeep := deepSt.effectiveLabels(in3, "umLeafJudge")
	wantDeep := []string{
		"batch-map",
		"graph-def",
		"judge",
		"leaf-def",
		"map-def",
		"roast",
		"roast-design",
		"shared",
		"spawn-graph",
		"top-def",
	}
	if !slices.Equal(gotDeep, wantDeep) {
		t.Fatalf("4-level effectiveLabels =\n%v\nwant\n%v", gotDeep, wantDeep)
	}

	// Unlabeled tree returns nil.
	plainDef := New("plain")
	NewAgent[umLeafJudge, string](plainDef)
	plainInst := &instance{ID: "", def: plainDef}
	plainSt := &runState{def: plainDef, insts: map[string]*instance{"": plainInst}}
	if got := plainSt.effectiveLabels(plainInst, "umLeafJudge"); got != nil {
		t.Fatalf("unlabeled effectiveLabels = %#v, want nil", got)
	}

	// Malformed cyclic Parent map terminates cleanly.
	cycA := &instance{ID: "a", Parent: "b", Spawner: "umSubMap", def: topDef}
	cycB := &instance{ID: "b", Parent: "a", Spawner: "umRootSub", def: mapHostDef}
	cycSt := &runState{insts: map[string]*instance{"a": cycA, "b": cycB}}
	if got := cycSt.effectiveLabels(cycA, "umRootSub"); !slices.Equal(got, []string{"batch-map", "map-def", "roast", "roast-design", "shared", "top-def"}) {
		t.Fatalf("cyclic parent guard returned %v", got)
	}
}

func TestRuleLabelLintOnDefAndNode(t *testing.T) {
	t.Parallel()

	d := New("labeled").Labels("roast", "phase_1")
	a := NewAgent[umLeafJudge, string](d)
	a.n.labels = []string{"judge"}
	end := NewTerminal[umLeafEnd](d, Success)
	done := a.To(end, "done")
	a.Spec(PromptText("p"), Retry(Const(1), done).OnClass(Blocked, a.To(end, "blocked")))
	a.Route(func(string, Ctx) Edge[umLeafJudge] { return done }, done)
	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("valid labels failed Lint: %v", ps)
	}

	// Raw invalid strings (empty, leading '-', uppercase) on Def and node both fire RuleLabel.
	d.Labels("")
	a.n.labels = append(a.n.labels, "-bad", "TOTAL")
	var labelPaths []string
	for _, p := range d.Lint() {
		if p.Rule == RuleLabel {
			labelPaths = append(labelPaths, p.Path)
		}
	}
	wantPaths := []string{"labeled", "labeled/umLeafJudge", "labeled/umLeafJudge"}
	if !slices.Equal(labelPaths, wantPaths) {
		t.Fatalf("RuleLabel paths = %v, want %v", labelPaths, wantPaths)
	}
}

func TestUsageSnapshotsAndReportJSONAndComparability(t *testing.T) {
	t.Parallel()

	// CoordinatorUsageSnapshot must be comparable via ==.
	c1 := CoordinatorUsageSnapshot{
		Harness: "claude",
		Session: "sess-1",
		Root:    "/home/test/.claude",
		Usage: harness.Usage{
			InputTokens:     1200,
			OutputTokens:    300,
			CacheReadTokens: 8000,
			TotalTokens:     1500,
			UnpricedTurns:   1,
			Model:           "claude-opus-4-6",
			Harness:         "claude",
		},
		Known: true,
	}
	c2 := c1
	if c1 != c2 {
		t.Fatal("CoordinatorUsageSnapshot must be comparable")
	}

	// Zero Usage omits "usage" via omitzero on both snapshot types.
	emptyUnitSnap := UnitUsageSnapshot{Unit: "Work#1", State: "Work"}
	rawEmpty, err := json.Marshal(emptyUnitSnap)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawEmpty) != `{"unit":"Work#1","state":"Work"}` {
		t.Fatalf("Marshal(emptyUnitSnap) = %s", rawEmpty)
	}

	fullUnitSnap := UnitUsageSnapshot{
		Unit:          "TaskGraph/T1/TaskWorker#1",
		Instance:      "TaskGraph[T1]",
		State:         "TaskWorker",
		Effort:        "high",
		Attempt:       2,
		SessionID:     "sess-worker-1",
		Labels:        []string{"implement", "worker"},
		Usage:         harness.Usage{InputTokens: 100, OutputTokens: 50, CacheWriteTokens: 30, CacheWrite5mTokens: 20, CacheWrite1hTokens: 10, TotalTokens: 180, CostUSD: 0.12, CostReported: true, Model: "claude-sonnet-4-6", Harness: "claude"},
		HasUsage:      true,
		HeadlessFinal: true,
		Partial:       true,
	}
	rawFull, err := json.Marshal(fullUnitSnap)
	if err != nil {
		t.Fatal(err)
	}
	var decodedSnap UnitUsageSnapshot
	if err := json.Unmarshal(rawFull, &decodedSnap); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedSnap, fullUnitSnap) {
		t.Fatalf("round-trip UnitUsageSnapshot =\n%+v\nwant\n%+v", decodedSnap, fullUnitSnap)
	}

	// Zero-valued UnitUsageRow and LabelUsage omit partial / unknown fields.
	zeroRow := UnitUsageRow{RunID: "r1", UnitName: "Work#1", State: "Work", Labels: []string{}}
	rawZeroRow, err := json.Marshal(zeroRow)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawZeroRow) != `{"runId":"r1","unitName":"Work#1","state":"Work","labels":[],"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":0,"costUSD":0,"costReported":false}` {
		t.Fatalf("Marshal(zeroRow) = %s", rawZeroRow)
	}
	zeroLabel := LabelUsage{Label: "work"}
	rawZeroLabel, err := json.Marshal(zeroLabel)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawZeroLabel) != `{"label":"work","unitCount":0,"reportedCostUnits":0,"unreportedCostUnits":0,"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":0,"costUSD":0,"costReported":false}` {
		t.Fatalf("Marshal(zeroLabel) = %s", rawZeroLabel)
	}

	rep := UsageReport{
		Run:   "demo-0123456789ab",
		Phase: "done",
		ByLabel: []LabelUsage{
			{
				Label:              "judge",
				UnitCount:          1,
				ReportedCostUnits:  1,
				InputTokens:        100,
				OutputTokens:       50,
				CacheWriteTokens:   30,
				CacheWrite5mTokens: 20,
				CacheWrite1hTokens: 10,
				TotalTokens:        180,
				CostUSD:            0.12,
				CostReported:       true,
			},
			{
				Label:               "worker",
				UnitCount:           1,
				UnreportedCostUnits: 1,
				UnknownUsageUnits:   1,
				PartialUnits:        1,
			},
		},
		Total: LabelUsage{
			Label:               "TOTAL",
			IsTotal:             true,
			UnitCount:           3,
			ReportedCostUnits:   1,
			UnreportedCostUnits: 2,
			UnknownUsageUnits:   1,
			PartialUnits:        2,
			InputTokens:         200,
			OutputTokens:        75,
			CacheWriteTokens:    30,
			CacheWrite5mTokens:  20,
			CacheWrite1hTokens:  10,
			ReasoningTokens:     10,
			TotalTokens:         305,
			CostUSD:             0.12,
			CostReported:        false,
		},
		Units: []UnitUsageRow{
			{
				RunID:        "demo-0123456789ab",
				UnitName:     "coordinator",
				State:        "coordinator",
				Harness:      "codex",
				SessionID:    "coord-sess-1",
				Labels:       []string{"coordinator"},
				InputTokens:  100,
				OutputTokens: 25,
				TotalTokens:  125,
				Partial:      true,
			},
			{
				RunID:              "demo-0123456789ab",
				UnitName:           "Judge#1",
				State:              "Judge",
				Harness:            "claude",
				Model:              "claude-sonnet-4-6",
				Effort:             "high",
				Attempt:            1,
				SessionID:          "judge-sess-1",
				Labels:             []string{"judge"},
				InputTokens:        100,
				OutputTokens:       50,
				CacheWriteTokens:   30,
				CacheWrite5mTokens: 20,
				CacheWrite1hTokens: 10,
				TotalTokens:        180,
				CostUSD:            0.12,
				CostReported:       true,
				EndedAt:            "2026-12-15T01:59:08Z",
			},
			{
				RunID:            "demo-0123456789ab",
				UnitName:         "Worker#1",
				State:            "Worker",
				Harness:          "codex",
				Effort:           "medium",
				Attempt:          2,
				Labels:           []string{"worker"},
				Partial:          true,
				UsageUnavailable: true,
				EndedAt:          "2026-12-15T01:59:09Z",
			},
		},
		CoordinatorPartial: true,
	}
	rawRep, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var decodedRep UsageReport
	if err := json.Unmarshal(rawRep, &decodedRep); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedRep, rep) {
		t.Fatalf("round-trip UsageReport =\n%+v\nwant\n%+v", decodedRep, rep)
	}
}
