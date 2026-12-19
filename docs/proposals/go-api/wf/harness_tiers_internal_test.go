package wf

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func TestHarnessTiersRows(t *testing.T) {
	if _, ok := harnessTiers()["generic"]; ok {
		t.Fatal("generic must have no tier row")
	}
	want := map[Tier]TierModel{TierLight: {"haiku", "low"}, TierStandard: {"sonnet", "medium"}, TierStrong: {"opus", "high"}, TierTop: {"fable", "high"}}
	if !reflect.DeepEqual(harnessTiers()["claude"], want) {
		t.Fatalf("claude row = %v", harnessTiers()["claude"])
	}
	for _, h := range []string{"claude", "codex"} {
		models, un, _ := resolveTiers(h, dispatchTiers, nil)
		if len(un) != 0 || len(models) != len(dispatchTiers) {
			t.Fatalf("%s: models=%v unresolved=%v", h, models, un)
		}
	}
	for tier, m := range harnessTiers()["codex"] {
		if !strings.HasPrefix(m.Model, "gpt-") {
			t.Fatalf("codex %s = %q, want a GPT id", tier, m)
		}
	}
	wantAgy := map[Tier]TierModel{}
	for _, tier := range dispatchTiers {
		wantAgy[tier] = TierModel{Model: "inherit"}
	}
	if !reflect.DeepEqual(harnessTiers()["agy"], wantAgy) {
		t.Fatalf("agy row = %v", harnessTiers()["agy"])
	}
	wantPi := map[Tier]TierModel{
		TierLight:    {"openrouter/deepseek/deepseek-v4.1-flash-1017", "low"},
		TierStandard: {"openrouter/deepseek/deepseek-v4.1-flash-1017", "high"},
		TierStrong:   {"openrouter/z-ai/glm-5.3-flash", "high"},
		TierTop:      {"openrouter/z-ai/glm-5.3-flash", "high"},
	}
	if !reflect.DeepEqual(harnessTiers()["pi"], wantPi) {
		t.Fatalf("pi row = %v", harnessTiers()["pi"])
	}
	for _, h := range []string{"hermes", "opencode"} {
		if _, ok := harnessTiers()[h]; ok {
			t.Fatalf("%s must have no tier row", h)
		}
	}
}

func TestResolveTiersMapPrecedence(t *testing.T) {
	tiers := []Tier{TierLight, TierStandard}
	// tier key replaces the table model
	m, _, _ := resolveTiers("claude", tiers, map[string]string{"light": "x"})
	if m["light"].Model != "x" || m["standard"].Model != "sonnet" {
		t.Fatalf("tier key: %v", m)
	}
	// model key replaces the table model
	m, _, _ = resolveTiers("claude", tiers, map[string]string{"sonnet": "y"})
	if m["standard"].Model != "y" || m["light"].Model != "haiku" {
		t.Fatalf("model key: %v", m)
	}
	// both match the same tier: tier key wins
	m, _, _ = resolveTiers("claude", tiers, map[string]string{"standard": "t", "sonnet": "mdl"})
	if m["standard"].Model != "t" {
		t.Fatalf("tier key must win: %v", m)
	}
	// chained: applied once only
	m, _, _ = resolveTiers("claude", tiers, map[string]string{"sonnet": "a", "a": "b", "standard": "standard2", "standard2": "z"})
	if m["standard"].Model != "standard2" {
		t.Fatalf("tier chain: %v", m)
	}
	m, _, _ = resolveTiers("claude", tiers, map[string]string{"sonnet": "a", "a": "b"})
	if m["standard"].Model != "a" {
		t.Fatalf("model chain: %v", m)
	}
	// a tier key resolves a harness with no row
	m, un, _ := resolveTiers("generic", tiers, map[string]string{"light": "g"})
	if m["light"].Model != "g" || !reflect.DeepEqual(un, []Tier{TierStandard}) {
		t.Fatalf("generic: %v %v", m, un)
	}
}

func agentWithTier(d *Def, t Tier) {
	a := NewAgent[struct{}, struct{}](d)
	a.Dispatch(ModelTier(t))
}

func TestCollectTiersIncludesChildren(t *testing.T) {
	child := New("child")
	agentWithTier(child, TierTop)
	parent := New("parent")
	agentWithTier(parent, TierLight)
	parent.children = append(parent.children, child, child)
	got := collectTiers(parent)
	if !reflect.DeepEqual(got, []Tier{TierLight, TierTop}) {
		t.Fatalf("tiers = %v", got)
	}
}

func TestCollectTiersIncludesGrandchildren(t *testing.T) {
	grandchild := New("grandchild")
	agentWithTier(grandchild, TierStrong)
	child := New("child")
	child.children = append(child.children, grandchild)
	parent := New("parent")
	agentWithTier(parent, TierLight)
	parent.children = append(parent.children, child)
	if got := collectTiers(parent); !reflect.DeepEqual(got, []Tier{TierLight, TierStrong}) {
		t.Fatalf("tiers = %v", got)
	}
}

func TestModelTiersCheck(t *testing.T) {
	d := New("d")
	agentWithTier(d, TierStandard)
	agentWithTier(d, TierTop)
	check := modelTiersCheck(d)
	if check.Name != "model-tiers" {
		t.Fatal(check.Name)
	}
	for _, h := range []string{"claude", "codex"} {
		if r := check.Run(PreflightContext{Harness: h}); r != nil {
			t.Fatalf("%s refused: %+v", h, r)
		}
	}
	r0 := check.Run(PreflightContext{Harness: "agy", ModelMap: map[string]string{"light": "gemini-3.8-flash-high"}})
	if r0 == nil || !strings.Contains(r0.Cause, "light=gemini-3.8-flash-high") || !strings.Contains(r0.Cause, "inherit, flash_lite, flash, pro") {
		t.Fatalf("agy model id refusal = %+v", r0)
	}
	if r := check.Run(PreflightContext{Harness: "agy", ModelMap: map[string]string{"light": "flash"}}); r != nil {
		t.Fatalf("agy flash refused: %+v", r)
	}
	// A3c: tiers are hints; a harness with no map is never refused.
	if r := check.Run(PreflightContext{Harness: "generic"}); r != nil {
		t.Fatalf("generic refused: %+v", r)
	}
	if r := check.Run(PreflightContext{Harness: "generic", ModelMap: map[string]string{"standard": "a", "top": "b"}}); r != nil {
		t.Fatalf("mapped generic refused: %+v", r)
	}
	r := check.Run(PreflightContext{Harness: "codex", ModelMap: map[string]string{"top.effort": "huge"}})
	if r == nil || !strings.Contains(r.Cause, "top.effort") {
		t.Fatalf("invalid effort refusal = %+v", r)
	}
	if r := check.Run(PreflightContext{Harness: "codex", ModelMap: map[string]string{"top.effort": EffortHarnessDefault}}); r != nil {
		t.Fatalf("harness default effort refused: %+v", r)
	}
	if r := modelTiersCheck(New("none")).Run(PreflightContext{Harness: "generic"}); r != nil {
		t.Fatalf("untiered refused: %+v", r)
	}
}

// an earlier revision: all=<model> pins every tier, on a harness with a table or without;
// a tier key still wins over it, and a model key no longer reaches a tier.
// all.effort sets every tier's effort; a <tier>.effort key wins over it.
func TestResolveTiersAll(t *testing.T) {
	for _, h := range []string{"claude", "codex", "generic", "hermes"} {
		m, un, err := resolveTiers(h, dispatchTiers, map[string]string{"all": "gpt-6.1-terra"})
		if err != nil || len(un) != 0 {
			t.Fatalf("%s: unresolved=%v err=%v", h, un, err)
		}
		for _, tier := range dispatchTiers {
			if m[string(tier)].Model != "gpt-6.1-terra" {
				t.Fatalf("%s: %s = %v, want gpt-6.1-terra", h, tier, m[string(tier)])
			}
		}
	}
	m, _, _ := resolveTiers("codex", dispatchTiers, map[string]string{"all": "terra", "top": "astra", "gpt-6-luna": "luna2"})
	if m["top"].Model != "astra" || m["light"].Model != "terra" || m["strong"].Effort != "high" {
		t.Fatalf("all with a tier key and a model key: %v", m)
	}
	m, _, _ = resolveTiers("codex", dispatchTiers, map[string]string{"all.effort": "low", "top.effort": "xhigh"})
	if m["light"].Effort != "low" || m["strong"].Effort != "low" || m["top"].Effort != "xhigh" || m["strong"].Model != "gpt-6.2-astra" {
		t.Fatalf("all.effort: %v", m)
	}
}

// an earlier revision: a --model-map key is a tier, all, their .effort forms, or a model
// some harness table or the definition's own untiered hints name; anything
// else is refused with the valid keys listed.
func TestCheckModelMapKeys(t *testing.T) {
	d := New("keys")
	a := NewAgent[struct{}, struct{}](d)
	a.Dispatch(Model("my-own-model"))
	for _, ok := range []map[string]string{
		nil,
		{"light": "x", "standard": "x", "strong": "x", "top": "x"},
		{"all": "gpt-6.1-terra", "all.effort": "low", "top.effort": EffortHarnessDefault},
		{"gpt-6.2-astra": "gpt-6.1-terra", "opus": "sonnet", "my-own-model": "y"},
	} {
		if err := checkModelMap(d, ok); err != nil {
			t.Fatalf("%v refused: %v", ok, err)
		}
	}
	for key, m := range map[string]map[string]string{
		"lite":        {"lite": "x"},
		"gpt-7":       {"gpt-7": "x"},
		"lite.effort": {"lite.effort": "low"},
		"all.effort":  {"all.effort": "huge"},
	} {
		err := checkModelMap(d, m)
		if err == nil || !errors.Is(err, errBadModelMap) || !strings.Contains(err.Error(), key) {
			t.Fatalf("%v = %v, want refused naming %q", m, err, key)
		}
		if key != "all.effort" && !strings.Contains(err.Error(), "light, standard, strong, top, all") || key != "all.effort" && !strings.Contains(err.Error(), "gpt-6.2-astra") || key != "all.effort" && !strings.Contains(err.Error(), "my-own-model") {
			t.Fatalf("%v: the refusal does not list the valid keys: %v", m, err)
		}
	}
}

// an earlier revision: the --model-map check is split. checkModelMap, at every verb
// entry, checks keys and efforts only; a value is checked once, by
// checkModelValues inside resolveTiers, against the harness that binds.
func TestModelMapChecksSplit(t *testing.T) {
	d := New("agy-values")
	agentWithTier(d, TierLight)
	bad := map[string]string{"light": "gemini-3.8-flash-high"}
	if err := checkModelMap(d, bad); err != nil {
		t.Fatalf("a value is not checked at the verb: %v", err)
	}
	if err := checkModelMap(d, map[string]string{"lite": "x"}); !errors.Is(err, errBadModelMap) {
		t.Fatalf("an unknown key = %v, want errBadModelMap", err)
	}
	if err := checkModelMap(d, map[string]string{"all.effort": "huge"}); !errors.Is(err, errBadModelMap) {
		t.Fatalf("a bad effort = %v, want errBadModelMap", err)
	}
	err := checkModelValues("agy", bad)
	if !errors.Is(err, errBadModelMap) {
		t.Fatalf("err = %v, want errBadModelMap", err)
	}
	for _, want := range []string{"light", "gemini-3.8-flash-high", "inherit, flash_lite, flash, pro"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%v does not name %q", err, want)
		}
	}
	for _, ok := range []map[string]string{
		{"light": "flash"},
		{"all": "pro"},
		{"all": "inherit", "top.effort": EffortHarnessDefault},
		{"inherit": "flash"},
	} {
		if err := checkModelValues("agy", ok); err != nil {
			t.Fatalf("%v refused: %v", ok, err)
		}
	}
	if err := checkModelValues("agy", map[string]string{"inherit": "opus"}); err == nil || !strings.Contains(err.Error(), "inherit=opus") {
		t.Fatalf("inherit=opus = %v", err)
	}
	for _, h := range []string{"claude", "codex", "generic", ""} {
		if err := checkModelValues(h, bad); err != nil {
			t.Fatalf("%q refused: %v", h, err)
		}
	}
	// resolveSegment returns the refusal, never a models-less value a binding
	// would journal.
	c := &cycle{st: &runState{def: d}}
	sm, err := c.resolveSegment("agy", bad, ModelsFromMap)
	if !errors.Is(err, errBadModelMap) || sm.ModelMap != nil || sm.Models != nil || sm.From != "" {
		t.Fatalf("resolveSegment(agy, bad) = %+v, %v; want zero and errBadModelMap", sm, err)
	}
	if sm, err := c.resolveSegment("codex", bad, ModelsFromMap); err != nil || sm.Models["light"] != "gemini-3.8-flash-high" {
		t.Fatalf("resolveSegment(codex, bad) = %+v, %v", sm, err)
	}
	tiers := []Tier{"light", "standard", "strong", "top"}
	m, un, err := resolveTiers("agy", tiers, nil)
	if err != nil || len(un) != 0 {
		t.Fatalf("resolve: un=%v err=%v", un, err)
	}
	for _, tier := range tiers {
		if m[string(tier)] != (TierModel{Model: "inherit"}) {
			t.Fatalf("%s = %v", tier, m[string(tier)])
		}
	}
	if _, _, err := resolveTiers("agy", tiers, map[string]string{"light": "gemini-x"}); !errors.Is(err, errBadModelMap) {
		t.Fatalf("resolve gemini-x = %v", err)
	}
	m, _, err = resolveTiers("agy", tiers, map[string]string{"light": "flash"})
	if err != nil || m["light"].Model != "flash" || m["top"].Model != "inherit" {
		t.Fatalf("resolve flash: %v %v", m, err)
	}
}

func TestHeadlessAllBareModelMapKeysAndPrecedence(t *testing.T) {
	type (
		hmOwn   struct{}
		hmOther struct{}
		hmPin   struct{}
		hmDone  struct{}
		hmOut   struct{ OK bool }
	)
	buildMixedDef := func(name string) *Def {
		d := New(name)
		own := NewAgent[hmOwn, hmOut](d)
		other := NewAgent[hmOther, hmOut](d)
		pin := NewAgent[hmPin, hmOut](d)
		done := NewTerminal[hmDone](d, Success)
		d.OnFailure(Blocked, done)
		own.Spec(PromptText("own"), Retry[hmOwn](Const(1), own.To(done, "x")))
		own.Dispatch(ModelTier(TierStrong))
		own.Then(own.To(other, "next"))
		other.Spec(PromptText("other"), Retry[hmOther](Const(1), other.To(done, "x")))
		other.Dispatch(OnFamily(FamilyOther), ModelTier(TierStrong))
		other.Then(other.To(pin, "next"))
		pin.Spec(PromptText("pin"), Retry[hmPin](Const(1), pin.To(done, "x")))
		pin.Dispatch(Model("opus"))
		pin.Then(pin.To(done, "done"))
		return d
	}

	t.Run("bare keys reach default headless target without leaking to FamilyOther", func(t *testing.T) {
		d := buildMixedDef("hm-bare-no-leak")
		cfg := &HeadlessConfig{All: "claude"}
		tables, err := childTables(d, "codex", map[string]string{"strong": "sonnet"}, cfg)
		if err != nil {
			t.Fatalf("childTables: %v", err)
		}
		if tables["claude"].Models["strong"] != "sonnet" || tables["claude"].From != ModelsFromMap {
			t.Fatalf("claude child table = %+v, want strong=sonnet from map", tables["claude"])
		}
		if tables["codex"].Models["strong"] != "gpt-6.2-astra" || tables["codex"].From != ModelsFromDefaults {
			t.Fatalf("codex child table = %+v, want untouched codex defaults (no leak)", tables["codex"])
		}

		// Non-headless mixed run: bare strong=opus on claude coordinator must NOT leak to codex child.
		nonHeadless, err := childTables(d, "claude", map[string]string{"strong": "opus"}, nil)
		if err != nil {
			t.Fatalf("non-headless childTables: %v", err)
		}
		if nonHeadless["codex"].Models["strong"] != "gpt-6.2-astra" || nonHeadless["codex"].From != ModelsFromDefaults {
			t.Fatalf("non-headless codex child table = %+v, want untouched codex defaults", nonHeadless["codex"])
		}
	})

	t.Run("precedence between qualified and bare tier, all, effort, and model keys", func(t *testing.T) {
		d := New("hm-precedence")
		agentWithTier(d, TierLight)
		agentWithTier(d, TierStrong)
		cfg := &HeadlessConfig{All: "claude"}

		cases := []struct {
			name       string
			modelMap   map[string]string
			wantLight  string
			wantStrong string
			wantEffort string
		}{
			{
				name:       "qualified tier beats bare tier",
				modelMap:   map[string]string{"strong": "sonnet", "claude.strong": "haiku"},
				wantLight:  "haiku",
				wantStrong: "haiku",
				wantEffort: "high",
			},
			{
				name:       "qualified all beats bare tier",
				modelMap:   map[string]string{"strong": "haiku", "claude.all": "sonnet"},
				wantLight:  "sonnet",
				wantStrong: "sonnet",
				wantEffort: "high",
			},
			{
				name:       "qualified tier beats qualified all and bare tier",
				modelMap:   map[string]string{"strong": "haiku", "claude.all": "sonnet", "claude.strong": "opus"},
				wantLight:  "sonnet",
				wantStrong: "opus",
				wantEffort: "high",
			},
			{
				name:       "bare all applies with qualified tier override",
				modelMap:   map[string]string{"all": "sonnet", "claude.strong": "haiku"},
				wantLight:  "sonnet",
				wantStrong: "haiku",
				wantEffort: "high",
			},
			{
				name:       "qualified all.effort beats bare tier.effort",
				modelMap:   map[string]string{"strong.effort": "low", "claude.all.effort": "medium"},
				wantLight:  "haiku",
				wantStrong: "opus",
				wantEffort: "medium",
			},
			{
				name:       "bare model key remaps tiered table model",
				modelMap:   map[string]string{"opus": "sonnet"},
				wantLight:  "haiku",
				wantStrong: "sonnet",
				wantEffort: "high",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tables, err := childTables(d, "claude", tc.modelMap, cfg)
				if err != nil {
					t.Fatalf("childTables: %v", err)
				}
				cm := tables["claude"]
				if cm.Models["light"] != tc.wantLight || cm.Models["strong"] != tc.wantStrong || cm.Efforts["strong"] != tc.wantEffort {
					t.Fatalf("claude table = %+v, want light=%s strong=%s effort=%s", cm, tc.wantLight, tc.wantStrong, tc.wantEffort)
				}
			})
		}
	})

	t.Run("bare model key remaps untiered wf.Model state and resume updates headless child table", func(t *testing.T) {
		d := buildMixedDef("hm-run-resume")
		j := MemJournal()
		cfg := &HeadlessConfig{All: "claude"}
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:     []*Def{d},
			RunID:    "r-hm",
			Harness:  "codex",
			ModelMap: map[string]string{"strong": "sonnet", "opus": "haiku"},
			Headless: cfg,
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		co := Coordinator{Harness: "codex", Session: "c1"}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 || ins[0].Dispatch.Model != "sonnet" || ins[0].Dispatch.Family != "claude" {
			t.Fatalf("first offer = %+v (%v), want claude headless child with sonnet", ins, err)
		}
		// Advance through hmOwn and hmOther to reach untiered hmPin(wf.Model("opus")).
		if _, err := e.PromptFetchWhole(run, "", ins[0].Claim, harness.Caller{Harness: "claude", Session: "c1", Agent: "a1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		ins2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins2) != 1 || ins2[0].Dispatch.Model != "gpt-6.2-astra" || ins2[0].Dispatch.Family != "codex" {
			t.Fatalf("FamilyOther offer = %+v (%v), want codex child with gpt-6.2-astra", ins2, err)
		}
		if _, err := e.PromptFetchWhole(run, "", ins2[0].Claim, harness.Caller{Harness: "codex", Session: "c1", Agent: "a2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		ins3, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins3) != 1 || ins3[0].Dispatch.Model != "haiku" || ins3[0].Dispatch.Family != "claude" {
			t.Fatalf("untiered wf.Model(\"opus\") offer = %+v (%v), want remapped to haiku", ins3, err)
		}

		// Stop and resume with a new bare BoundaryModelMap updates the headless child table.
		if err := e.Stop(run, "switch bare model map"); err != nil {
			t.Fatal(err)
		}
		e2 := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:             []*Def{d},
			Harness:          "codex",
			BoundaryModelMap: map[string]string{"opus": "sonnet"},
		}).(*Engine)
		if err := e2.Resume(run); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		insResumed, err := e2.HandOutAs(run, 1, co)
		if err != nil || len(insResumed) != 1 || insResumed[0].Dispatch.Model != "sonnet" {
			t.Fatalf("resumed offer = %+v (%v), want remapped to sonnet", insResumed, err)
		}
	})

	t.Run("headless agy validates bare keys against headless agy rules and replays cleanly", func(t *testing.T) {
		d := New("hm-agy-headless")
		type agyStep struct{}
		type agyDone struct{}
		a := NewAgent[agyStep, hmOut](d)
		done := NewTerminal[agyDone](d, Success)
		d.OnFailure(Blocked, done)
		a.Spec(PromptText("work"), Retry[agyStep](Const(1), a.To(done, "x")))
		a.Dispatch(ModelTier(TierTop))
		a.Then(a.To(done, "ok"))

		check := modelTiersCheck(d)
		cfg := &HeadlessConfig{All: "agy"}
		goodMap := map[string]string{"top": "gemini-4-neon-medium"}
		if r := check.Run(PreflightContext{Harness: "agy", ModelMap: goodMap, Headless: cfg}); r != nil {
			t.Fatalf("preflight refused valid headless agy bare key: %+v", r)
		}
		badMap := map[string]string{"top": "flash_lite"}
		if r := check.Run(PreflightContext{Harness: "agy", ModelMap: badMap, Headless: cfg}); r == nil || !strings.Contains(r.Cause, "flash_lite") {
			t.Fatalf("preflight accepted interactive alias under --headless agy: %+v", r)
		}

		eBad := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs: []*Def{d}, Harness: "agy", ModelMap: badMap, Headless: cfg,
		}).(*Engine)
		if _, err := eBad.Run(d, nil, nil); !errors.Is(err, errBadModelMap) {
			t.Fatalf("Engine.Run(--headless agy, top=flash_lite) = %v, want errBadModelMap", err)
		}

		j := MemJournal()
		eGood := NewEngine(j, NewAdapters(), EngineOptions{
			Defs: []*Def{d}, RunID: "r-agy-hl", Harness: "agy", ModelMap: goodMap, Headless: cfg,
		}).(*Engine)
		run, err := eGood.Run(d, nil, nil)
		if err != nil {
			t.Fatalf("Engine.Run(--headless agy, top=gemini-4-neon-medium): %v", err)
		}
		co := Coordinator{Harness: "agy", Session: "agy-coord"}
		ins, err := eGood.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 || ins[0].Dispatch.Model != "gemini-4-neon-medium" {
			t.Fatalf("offer = %+v (%v), want gemini-4-neon-medium", ins, err)
		}
		if _, err := eGood.PromptFetchWhole(run, "", ins[0].Claim, harness.Caller{Harness: "agy", Session: "agy-coord", Agent: "agy-kid"}); err != nil {
			t.Fatal(err)
		}
		if _, err := eGood.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		unlock, err := j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := j.Records(run)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if rep, err := Replay(recs, d, ""); err != nil || len(rep.Differences) != 0 || rep.Stop.Kind != "ended" {
			t.Fatalf("Replay(--headless agy from agy coordinator) = %+v, %v", rep, err)
		}
	})

	t.Run("opencode coordinator with --headless claude emits zero DegradedTiers records", func(t *testing.T) {
		d := New("hm-opencode-coord")
		type ocStep struct{}
		type ocDone struct{}
		a := NewAgent[ocStep, hmOut](d)
		done := NewTerminal[ocDone](d, Success)
		d.OnFailure(Blocked, done)
		a.Spec(PromptText("work"), Retry[ocStep](Const(1), a.To(done, "x")))
		a.Dispatch(ModelTier(TierStrong))
		a.Then(a.To(done, "ok"))

		j := MemJournal()
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:     []*Def{d},
			RunID:    "r-oc-hl",
			Harness:  "opencode",
			ModelMap: map[string]string{"strong": "sonnet"},
			Headless: &HeadlessConfig{All: "claude"},
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatalf("Engine.Run: %v", err)
		}
		ins, err := e.HandOutAs(run, 1, Coordinator{Harness: "opencode", Session: "oc-1"})
		if err != nil || len(ins) != 1 || ins[0].Dispatch.Model != "sonnet" {
			t.Fatalf("offer = %+v (%v), want sonnet", ins, err)
		}
		unlock, err := j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := j.Records(run)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Kind == JournalDegraded {
				var dd DegradedData
				if json.Unmarshal(r.Data, &dd) == nil && dd.Kind == DegradedTiers {
					t.Fatalf("unexpected DegradedTiers record under --headless claude: %+v", dd)
				}
			}
		}
	})

	t.Run("dynamic SpawnGraph node tier resolves bare --model-map key under --headless claude", func(t *testing.T) {
		type (
			sgGraph struct{}
			sgWork  struct{}
			sgOK    struct{}
			sgDone  struct{}
		)
		child := New("hm-sg-child")
		w := NewAgent[sgWork, hmOut](child)
		okT := NewTerminal[sgOK](child, Success)
		child.OnFailure(Blocked, okT)
		w.Spec(PromptText("task {{in}}", As("in", ChildInput())), Retry[sgWork](Const(1), w.To(okT, "x")))
		w.Then(w.To(okT, "ok"))
		Yield(okT, func(Ctx) hmOut { return hmOut{OK: true} })

		d := New("hm-sg-parent")
		g := NewSpawnGraph[sgGraph](d, func(Ctx) (GraphSpec, error) {
			return GraphSpec{
				Nodes: []NodeSpec{{ID: "n1", Template: "work", Input: "item", Tier: TierStrong}},
			}, nil
		})
		g.Template("work", Typed[string, hmOut](child).Def()).Bounds(GraphBounds{MaxNodes: 2, MaxDepth: 1})
		doneT := NewTerminal[sgDone](d, Success)
		g.Join(AllSettled(), g.To(doneT, "done"), g.To(doneT, "partial"))

		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:     []*Def{d},
			RunID:    "r-sg-hl",
			Harness:  "codex",
			ModelMap: map[string]string{"strong": "sonnet"},
			Headless: &HeadlessConfig{All: "claude"},
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatalf("Engine.Run: %v", err)
		}
		ins, err := e.HandOutAs(run, 1, Coordinator{Harness: "codex", Session: "c1"})
		if err != nil || len(ins) != 1 || ins[0].Dispatch.Model != "sonnet" || ins[0].Dispatch.Family != "claude" {
			t.Fatalf("dynamic SpawnGraph node offer = %+v (%v), want claude sonnet", ins, err)
		}
	})
}
