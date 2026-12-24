package wf_test

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	mvDesign     struct{}
	mvRoastSub   struct{}
	mvRoastExp   struct{}
	mvRoastJudge struct{}
	mvImplMap    struct{}
	mvImplWork   struct{}
	mvGraph      struct{}
	mvGraphFast  struct{}
	mvGraphDeep  struct{}
	mvDone       struct{}
	mvStopped    struct{}
	mvSimpleOut  struct{ OK bool }
)

func buildModelsIntrospectionDef() *wf.Def {
	roast := wf.New("roast-sub").Labels("roast")
	re := wf.NewAgent[mvRoastExp, mvSimpleOut](roast).Labels("research")
	rj := wf.NewAgent[mvRoastJudge, mvSimpleOut](roast)
	rOK := wf.NewTerminal[mvDone](roast, wf.Success)
	rStop := wf.NewTerminal[mvStopped](roast, wf.Stopped)
	roast.OnFailure(wf.Blocked, rStop)
	re.Spec(wf.PromptText("explore"), wf.Retry[mvRoastExp](wf.Const(1), re.To(rStop, "stop")))
	re.Dispatch(wf.ModelTier(wf.TierLight))
	re.Then(re.To(rj, "judge"))
	rj.Spec(
		wf.PromptText("judge"),
		wf.Retry[mvRoastJudge](wf.Const(2), rj.To(rStop, "stop")).Escalate(wf.EscalationStep{Tier: wf.TierTop}),
	)
	rj.Dispatch(wf.ModelTier(wf.TierStrong), wf.Effort("high"))
	rj.Then(rj.To(rOK, "ok"))
	wf.Yield(rOK, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{OK: true} })
	wf.Yield(rStop, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{} })

	mapChild := wf.New("map-child")
	mw := wf.NewAgent[mvImplWork, mvSimpleOut](mapChild).Labels("code")
	mOK := wf.NewTerminal[mvDone](mapChild, wf.Success)
	mStop := wf.NewTerminal[mvStopped](mapChild, wf.Stopped)
	mapChild.OnFailure(wf.Blocked, mStop)
	mw.Spec(wf.PromptText("code"), wf.Retry[mvImplWork](wf.Const(1), mw.To(mStop, "stop")))
	mw.Dispatch(wf.ModelTier(wf.TierStandard))
	mw.Then(mw.To(mOK, "ok"))
	wf.Yield(mOK, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{OK: true} })
	wf.Yield(mStop, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{} })

	tplFast := wf.New("fast")
	gf := wf.NewAgent[mvGraphFast, mvSimpleOut](tplFast).Labels("verify")
	gfOK := wf.NewTerminal[mvDone](tplFast, wf.Success)
	gfStop := wf.NewTerminal[mvStopped](tplFast, wf.Stopped)
	tplFast.OnFailure(wf.Blocked, gfStop)
	gf.Spec(wf.PromptText("fast"), wf.Retry[mvGraphFast](wf.Const(1), gf.To(gfStop, "stop")))
	gf.Dispatch(wf.ModelTier(wf.TierLight))
	gf.Then(gf.To(gfOK, "ok"))
	wf.Yield(gfOK, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{OK: true} })
	wf.Yield(gfStop, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{} })

	tplDeep := wf.New("deep")
	gd := wf.NewAgent[mvGraphDeep, mvSimpleOut](tplDeep).Labels("audit")
	gdOK := wf.NewTerminal[mvDone](tplDeep, wf.Success)
	gdStop := wf.NewTerminal[mvStopped](tplDeep, wf.Stopped)
	tplDeep.OnFailure(wf.Blocked, gdStop)
	gd.Spec(wf.PromptText("deep"), wf.Retry[mvGraphDeep](wf.Const(1), gd.To(gdStop, "stop")))
	gd.Dispatch(wf.ModelTier(wf.TierTop))
	gd.Then(gd.To(gdOK, "ok"))
	wf.Yield(gdOK, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{OK: true} })
	wf.Yield(gdStop, func(wf.Ctx) mvSimpleOut { return mvSimpleOut{} })

	d := wf.New("mv-plan").Labels("plan")
	design := wf.NewAgent[mvDesign, mvSimpleOut](d).Labels("design")
	sub := wf.NewSub[mvRoastSub](d, wf.Typed[string, mvSimpleOut](roast), func(wf.Ctx) string { return "in" }).Labels("roast-design")
	mp := wf.NewMap[mvImplMap](d, wf.FromValues("a"), func(s string) string { return s }, wf.Typed[string, mvSimpleOut](mapChild)).Labels("impl")
	sg := wf.NewSpawnGraph[mvGraph](d, func(wf.Ctx) (wf.GraphSpec, error) {
		return wf.GraphSpec{Nodes: []wf.NodeSpec{}}, nil
	}).Labels("graph")
	sg.Template("fast", wf.Typed[string, mvSimpleOut](tplFast).Def())
	sg.Template("deep", wf.Typed[string, mvSimpleOut](tplDeep).Def())
	sg.Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 2})

	done := wf.NewTerminal[mvDone](d, wf.Success)
	stop := wf.NewTerminal[mvStopped](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)

	design.Spec(wf.PromptText("design"), wf.Retry[mvDesign](wf.Const(1), design.To(stop, "stop")))
	design.Dispatch(wf.ModelTier(wf.TierStrong))
	design.Then(design.To(sub, "to-roast"))
	sub.Exits(wf.OnExit[mvDone](sub.To(mp, "to-map")), wf.OnExit[mvStopped](sub.To(stop, "stop")))
	mp.Join(wf.AllSettled(), mp.To(sg, "to-graph"), mp.To(stop, "partial"))
	sg.Join(wf.AllSettled(), sg.To(done, "done"), sg.To(stop, "partial"))
	return d
}

func TestInspectModelsAndRenderModelsHelp(t *testing.T) {
	def := buildModelsIntrospectionDef()
	got := wf.InspectModels(def)

	want := wf.DefModels{
		Def: "mv-plan",
		Tiers: map[wf.Tier][]string{
			wf.TierLight:    {"mvGraphFast", "mvRoastExp"},
			wf.TierStandard: {"mvImplWork"},
			wf.TierStrong:   {"mvDesign", "mvRoastJudge"},
			wf.TierTop:      {"mvGraphDeep", "mvRoastJudge"},
		},
		OwnEfforts: []string{"mvRoastJudge=high"},
		Labels: []wf.DefLabelModels{
			{Label: "audit", States: []string{"mvGraph/deep/mvGraphDeep"}},
			{Label: "code", States: []string{"mvImplMap/mvImplWork"}},
			{Label: "design", States: []string{"mvDesign"}},
			{Label: "graph", States: []string{"mvGraph/deep/mvGraphDeep", "mvGraph/fast/mvGraphFast"}},
			{Label: "impl", States: []string{"mvImplMap/mvImplWork"}},
			{
				Label: "plan",
				States: []string{
					"mvDesign",
					"mvGraph/deep/mvGraphDeep",
					"mvGraph/fast/mvGraphFast",
					"mvImplMap/mvImplWork",
					"mvRoastSub/mvRoastExp",
					"mvRoastSub/mvRoastJudge",
				},
			},
			{Label: "research", States: []string{"mvRoastSub/mvRoastExp"}},
			{Label: "roast", States: []string{"mvRoastSub/mvRoastExp", "mvRoastSub/mvRoastJudge"}},
			{Label: "roast-design", States: []string{"mvRoastSub/mvRoastExp", "mvRoastSub/mvRoastJudge"}},
			{Label: "verify", States: []string{"mvGraph/fast/mvGraphFast"}},
		},
		ModelDiscovery: got.ModelDiscovery,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("InspectModels mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	wantHarnesses := map[string]string{
		"agy":    "agy models",
		"claude": "opus, sonnet, haiku, opusplan, default",
		"codex":  "models_cache.json",
		"pi":     "pi --list-models",
	}
	foundHarnesses := map[string]string{}
	for _, md := range got.ModelDiscovery {
		foundHarnesses[md.Harness] = md.Hint
	}
	for h, substr := range wantHarnesses {
		if !strings.Contains(foundHarnesses[h], substr) {
			t.Fatalf("ModelDiscovery[%s] = %q, want substring %q (all=%+v)", h, foundHarnesses[h], substr, got.ModelDiscovery)
		}
	}

	help := wf.RenderModelsHelp(def)
	for _, needle := range []string{
		"--model-map <entry>[,<entry>...] (repeatable)",
		"@<label>=<model>",
		"@<label>.effort=<effort>",
		"@<label>.harness=<harness>",
		"tiers mv-plan uses, and the steps each runs:",
		"labels mv-plan uses, and the agent states each covers:",
		"@roast-design mvRoastSub/mvRoastExp, mvRoastSub/mvRoastJudge",
		"@audit        mvGraph/deep/mvGraphDeep",
		"@<label>.effort does",
		"mvRoastJudge=high",
		"Model discovery by harness:",
		"agy models",
		"models_cache.json",
		"opus, sonnet, haiku, opusplan, default",
		"pi --list-models",
	} {
		if !strings.Contains(help, needle) {
			t.Errorf("RenderModelsHelp missing %q:\n%s", needle, help)
		}
	}

	// Definition with zero agent states / tiers / labels renders (none) cleanly and still includes ModelDiscovery.
	cmdDef := clCommandDef()
	emptyModels := wf.InspectModels(cmdDef)
	if emptyModels.Def != "cmd-cli" || len(emptyModels.Tiers) != 0 || len(emptyModels.Labels) != 0 || len(emptyModels.OwnEfforts) != 0 || len(emptyModels.ModelDiscovery) < 4 {
		t.Fatalf("InspectModels(cmdDef) = %+v, want empty tiers/labels with ModelDiscovery populated", emptyModels)
	}
	emptyHelp := wf.RenderModelsHelp(cmdDef)
	if !strings.Contains(emptyHelp, "(none)") || strings.Contains(emptyHelp, "labels cmd-cli uses") || !strings.Contains(emptyHelp, "Model discovery by harness:") {
		t.Fatalf("RenderModelsHelp(cmdDef) unexpected:\n%s", emptyHelp)
	}
}

func TestModelsCLISubcommand(t *testing.T) {
	def := buildModelsIntrospectionDef()
	multiCfg := wf.MainConfig{Defs: []wf.Registration{{Def: def}, {Def: clCommandDef()}}}
	namedCfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: def}}}

	runCLI := func(cfg wf.MainConfig, args ...string) (int, string, string) {
		var out, er bytes.Buffer
		code := wf.CLI(cfg, args, &out, &er)
		return code, out.String(), er.String()
	}

	// 1. Multi-definition binary: `models <def>` and `models <def> --json` / `models --json <def>`.
	code, out, er := runCLI(multiCfg, "models", "mv-plan")
	if code != 0 || out != wf.RenderModelsHelp(def) {
		t.Fatalf("models mv-plan = (%d, %q, %q)", code, out, er)
	}
	for _, args := range [][]string{{"models", "mv-plan", "--json"}, {"models", "--json", "mv-plan"}} {
		code, out, er = runCLI(multiCfg, args...)
		if code != 0 {
			t.Fatalf("%v failed (%d): %s", args, code, er)
		}
		var parsed wf.DefModels
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("%v invalid JSON: %v\n%s", args, err, out)
		}
		if !reflect.DeepEqual(parsed, wf.InspectModels(def)) {
			t.Fatalf("%v JSON = %+v, want %+v", args, parsed, wf.InspectModels(def))
		}
	}

	// 2. Multi-definition binary error cases: missing <def>, unknown <def>, extra positional arg.
	if code, _, er := runCLI(multiCfg, "models"); code != 2 || !strings.Contains(er, "expected <definition>") {
		t.Fatalf("models (no arg) = (%d, %q)", code, er)
	}
	if code, _, er := runCLI(multiCfg, "models", "no-such-def"); code != 2 || !strings.Contains(er, "unknown definition no-such-def") {
		t.Fatalf("models unknown = (%d, %q)", code, er)
	}
	if code, _, er := runCLI(multiCfg, "models", "mv-plan", "extra"); code != 2 {
		t.Fatalf("models extra arg = (%d, %q)", code, er)
	}

	// 3. Single-definition named binary: `super models [--json]` and `super wf models [--json]`.
	for _, args := range [][]string{{"models"}, {"wf", "models"}} {
		code, out, er := runCLI(namedCfg, args...)
		if code != 0 || out != wf.RenderModelsHelp(def) {
			t.Fatalf("named %v = (%d, %q, %q)", args, code, out, er)
		}
	}
	for _, args := range [][]string{{"models", "--json"}, {"wf", "models", "--json"}} {
		code, out, er := runCLI(namedCfg, args...)
		if code != 0 {
			t.Fatalf("named %v failed (%d): %s", args, code, er)
		}
		var parsed wf.DefModels
		if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.Def != "mv-plan" {
			t.Fatalf("named %v JSON = %+v, %v", args, parsed, err)
		}
	}
}

func TestStatusBootstrapAndUsageLabelRoutesDisplay(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "HERMES_SESSION_ID"} {
		t.Setenv(k, "")
	}
	def := buildMultiLabelDef("mv-display")
	state := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()

	code, _, bootErr := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-disp",
		"--harness", "agy",
		"--model-map", "strong=Gemini Carbon (High)",
		"--model-map", "@research.effort=low,@roast=Gemini Neon (High)")
	if code != 0 {
		t.Fatalf("run failed (%d): %s", code, bootErr)
	}

	wantQuotedTier := `strong="Gemini Carbon (High)"`
	wantLabelLine := `label routes (priority order): @research.effort=low, @roast="Gemini Neon (High)"`
	if !strings.Contains(bootErr, wantQuotedTier) || !strings.Contains(bootErr, wantLabelLine) {
		t.Fatalf("bootstrap output missing quoted tier or label routes:\n%s", bootErr)
	}

	// Bind the segment with one hand-out so Segments[0] is bound as well as RunStatus.Models.
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:      []*wf.Def{def},
		StateRoot: state,
		Workspace: ws,
	}).(*wf.Engine)
	if _, err := e.HandOutAs("r-disp", 1, wf.Coordinator{Harness: "agy", Session: "agy-disp"}); err != nil {
		t.Fatal(err)
	}

	statusText := mustSingle(t, def, "wf", "status", "--state-dir", state)
	if !strings.Contains(statusText, wantQuotedTier) || !strings.Contains(statusText, wantLabelLine) {
		t.Fatalf("wf status missing quoted tier or label routes:\n%s", statusText)
	}

	var stJSON wf.RunStatus
	if err := json.Unmarshal([]byte(mustSingle(t, def, "wf", "status", "--json", "--state-dir", state)), &stJSON); err != nil {
		t.Fatal(err)
	}
	wantRules := []wf.LabelRule{
		{Label: "research", Attr: wf.LabelRuleEffort, Value: "low"},
		{Label: "roast", Attr: wf.LabelRuleModel, Value: "Gemini Neon (High)"},
	}
	if stJSON.Models == nil || !reflect.DeepEqual(stJSON.Models.LabelRules, wantRules) {
		t.Fatalf("RunStatus.Models = %+v, want LabelRules %+v", stJSON.Models, wantRules)
	}
	if len(stJSON.Segments) == 0 || !reflect.DeepEqual(stJSON.Segments[0].LabelRules, wantRules) {
		t.Fatalf("RunStatus.Segments = %+v, want LabelRules %+v", stJSON.Segments, wantRules)
	}

	usageText := mustSingle(t, def, "wf", "usage", "--state-dir", state)
	wantUsageFooter := `Label routing (priority order): @research.effort=low, @roast="Gemini Neon (High)"`
	if !strings.Contains(usageText, wantUsageFooter) {
		t.Fatalf("wf usage missing footer %q:\n%s", wantUsageFooter, usageText)
	}

	var rep wf.UsageReport
	if err := json.Unmarshal([]byte(mustSingle(t, def, "wf", "usage", "--json", "--state-dir", state)), &rep); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rep.LabelRules, wantRules) {
		t.Fatalf("UsageReport.LabelRules = %+v, want %+v", rep.LabelRules, wantRules)
	}
}
