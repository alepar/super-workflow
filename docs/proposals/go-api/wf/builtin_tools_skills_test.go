package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func TestBuiltinToolsAndSkillsDispatchLintHashAndMerge(t *testing.T) {
	// 1. Existing definition without BuiltinTools / NoSkills / DisableSkills keeps identical Dispatch & Hash.
	legacy := buildToolPolicyDef(Model("sonnet"), NoMCP(), AllowedTools("WebSearch"))
	if got, want := Inspect(legacy).States[0].Dispatch, `model=sonnet no-mcp allowed-tools=["WebSearch"]`; got != want {
		t.Fatalf("legacy Inspect Dispatch = %q, want %q", got, want)
	}
	if strings.Contains(ToolPolicy{NoMCP: true}.String(), "builtin-tools") ||
		strings.Contains(ToolPolicy{NoMCP: true}.String(), "no-skills") ||
		strings.Contains(ToolPolicy{NoMCP: true}.String(), "disable-skills") {
		t.Fatalf("empty new fields leaked into ToolPolicy.String(): %q", ToolPolicy{NoMCP: true}.String())
	}

	// 2. Canonicalization, Inspect, Render, Def.Hash() stability for BuiltinTools + NoSkills / DisableSkills.
	d1 := buildToolPolicyDef(
		Model("sonnet"),
		BuiltinTools("Read", "Grep", "Read"),
		NoSkills(),
	)
	d2 := buildToolPolicyDef(
		NoSkills(),
		BuiltinTools("Grep", "Read"),
		Model("sonnet"),
	)
	const wantLine = `model=sonnet builtin-tools=["Grep","Read"] no-skills`
	if got := Inspect(d1).States[0].Dispatch; got != wantLine {
		t.Fatalf("Inspect Dispatch =\n  %s\nwant\n  %s", got, wantLine)
	}
	if !strings.Contains(d1.Render(), "dispatch: "+wantLine+"\n") {
		t.Fatalf("Render missing dispatch line:\n%s", d1.Render())
	}
	if d1.Hash() != d2.Hash() {
		t.Fatalf("option order changed Def.Hash(): %s != %s", d1.Hash(), d2.Hash())
	}
	if d1.Hash() == buildToolPolicyDef(Model("sonnet")).Hash() {
		t.Fatal("BuiltinTools / NoSkills did not affect Def.Hash()")
	}
	if ps := d1.Lint(); len(ps) != 0 {
		t.Fatalf("valid BuiltinTools+NoSkills linted: %v", ps)
	}

	// Sole sentinels "default" and "none", plus DisableSkills canonicalization.
	for _, sentinel := range []string{"default", "none"} {
		ds := buildToolPolicyDef(BuiltinTools(sentinel))
		if ps := ds.Lint(); len(ps) != 0 {
			t.Fatalf("BuiltinTools(%q) linted: %v", sentinel, ps)
		}
		if got, want := Inspect(ds).States[0].Dispatch, `builtin-tools=["`+sentinel+`"]`; got != want {
			t.Fatalf("BuiltinTools(%q) Dispatch = %q, want %q", sentinel, got, want)
		}
	}
	dSkill1 := buildToolPolicyDef(DisableSkills(".skills/b/SKILL.md", ".skills/a/SKILL.md", ".skills/b/SKILL.md"))
	dSkill2 := buildToolPolicyDef(DisableSkills(".skills/a/SKILL.md", ".skills/b/SKILL.md"))
	if ps := dSkill1.Lint(); len(ps) != 0 {
		t.Fatalf("valid DisableSkills linted: %v", ps)
	}
	if dSkill1.Hash() != dSkill2.Hash() {
		t.Fatalf("DisableSkills order changed Def.Hash(): %s != %s", dSkill1.Hash(), dSkill2.Hash())
	}
	if got, want := Inspect(dSkill1).States[0].Dispatch, `disable-skills=[".skills/a/SKILL.md",".skills/b/SKILL.md"]`; got != want {
		t.Fatalf("DisableSkills Dispatch = %q, want %q", got, want)
	}

	// 3. Lint failures under RuleDispatchHint.
	bad := map[string][]DispatchOption{
		"empty BuiltinTools":             {BuiltinTools()},
		"blank BuiltinTools name":        {BuiltinTools("")},
		"leading dash BuiltinTools":      {BuiltinTools("-tools")},
		"parens BuiltinTools":            {BuiltinTools("Bash(git *)")},
		"comma BuiltinTools":             {BuiltinTools("Read,Grep")},
		"space BuiltinTools":             {BuiltinTools("Read Grep")},
		"control BuiltinTools":           {BuiltinTools("Read\x00")},
		"default combined with tool":     {BuiltinTools("default", "Read")},
		"none combined with tool":        {BuiltinTools("none", "Bash")},
		"default combined with none":     {BuiltinTools("default", "none")},
		"repeated BuiltinTools":          {BuiltinTools("Read"), BuiltinTools("Grep")},
		"repeated NoSkills":              {NoSkills(), NoSkills()},
		"empty DisableSkills":            {DisableSkills()},
		"blank DisableSkills":            {DisableSkills("")},
		"dotdot DisableSkills":           {DisableSkills("../escape/SKILL.md")},
		"backslash DisableSkills":        {DisableSkills(`a\b/SKILL.md`)},
		"leading dash DisableSkills":     {DisableSkills("-x/SKILL.md")},
		"repeated DisableSkills":         {DisableSkills("a/SKILL.md"), DisableSkills("b/SKILL.md")},
		"contradictory NoSkills+Disable": {NoSkills(), DisableSkills(".skills/a/SKILL.md")},
	}
	for name, opts := range bad {
		t.Run("lint/"+name, func(t *testing.T) {
			found := false
			for _, p := range buildToolPolicyDef(opts...).Lint() {
				if p.Rule == RuleDispatchHint {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s did not trigger RuleDispatchHint", name)
			}
		})
	}

	// 4. All 3 rejected on Map.Dispatch and SpawnGraph.Dispatch via lintCompositeDispatch.
	type item struct{ ID string }
	child := New("child-bs")
	childTyped := Typed[item, ssAnswer](child)
	ca := NewAgent[ssAsk, ssAnswer](child)
	ce := NewTerminal[ssDone](child, Success)
	child.OnFailure(Blocked, ce)
	cdone := ca.To(ce, "ok")
	ca.Spec(PromptText("c"), Retry[ssAsk](Const(1), cdone))
	ca.Then(cdone)

	for name, opt := range map[string]DispatchOption{
		"BuiltinTools":  BuiltinTools("Read"),
		"NoSkills":      NoSkills(),
		"DisableSkills": DisableSkills("a/SKILL.md"),
	} {
		t.Run("composite/"+name, func(t *testing.T) {
			dm := New("map-" + name)
			endM := NewTerminal[ssDone](dm, Success)
			m := NewMap[ssAsk](dm, FromValues(item{ID: "1"}), func(it item) string { return it.ID }, childTyped)
			m.Join(AllOK(), m.To(endM, "ok"), m.To(endM, "partial"))
			m.Dispatch(opt)
			hasMap := false
			for _, p := range dm.Lint() {
				if p.Rule == RuleDispatchHint {
					hasMap = true
				}
			}
			if !hasMap {
				t.Errorf("Map.Dispatch(%s) did not trigger RuleDispatchHint", name)
			}

			dg := New("sg-" + name)
			endG := NewTerminal[ssDone](dg, Success)
			sg := NewSpawnGraph[ssAsk](dg, func(Ctx) (GraphSpec, error) { return GraphSpec{}, nil }).
				Template("t", child).Bounds(GraphBounds{MaxNodes: 2, MaxDepth: 2})
			sg.Join(AllOK(), sg.To(endG, "ok"), sg.To(endG, "partial"))
			sg.Dispatch(opt)
			hasSG := false
			for _, p := range dg.Lint() {
				if p.Rule == RuleDispatchHint {
					hasSG = true
				}
			}
			if !hasSG {
				t.Errorf("SpawnGraph.Dispatch(%s) did not trigger RuleDispatchHint", name)
			}
		})
	}

	// 5. mergeToolPolicy semantics.
	base := ToolPolicy{
		BuiltinTools:       []string{"Read", "Grep"},
		DisabledSkillPaths: []string{"/skills/a/SKILL.md"},
	}
	// Overlay replaces BuiltinTools.
	replaced := mergeToolPolicy(base, ToolPolicy{BuiltinTools: []string{"Bash"}})
	if !slices.Equal(replaced.BuiltinTools, []string{"Bash"}) {
		t.Fatalf("BuiltinTools replace = %v, want [Bash]", replaced.BuiltinTools)
	}
	// Overlay ["default"] restores harness default (nil).
	reset := mergeToolPolicy(base, ToolPolicy{BuiltinTools: []string{"default"}})
	if len(reset.BuiltinTools) != 0 {
		t.Fatalf("BuiltinTools default reset = %v, want nil", reset.BuiltinTools)
	}
	// Overlay ["none"] replaces inherited BuiltinTools.
	nonePol := mergeToolPolicy(base, ToolPolicy{BuiltinTools: []string{"none"}})
	if !slices.Equal(nonePol.BuiltinTools, []string{"none"}) {
		t.Fatalf("BuiltinTools none = %v, want [none]", nonePol.BuiltinTools)
	}
	// Overlay DisabledSkillPaths appends uniquely.
	appended := mergeToolPolicy(base, ToolPolicy{DisabledSkillPaths: []string{"/skills/a/SKILL.md", "/skills/b/SKILL.md"}})
	if !slices.Equal(appended.DisabledSkillPaths, []string{"/skills/a/SKILL.md", "/skills/b/SKILL.md"}) {
		t.Fatalf("DisabledSkillPaths append = %v", appended.DisabledSkillPaths)
	}
	// Overlay NoSkills with empty DisabledSkillPaths sets NoSkills and clears inherited DisabledSkillPaths.
	cleared := mergeToolPolicy(base, ToolPolicy{NoSkills: true})
	if !cleared.NoSkills || len(cleared.DisabledSkillPaths) != 0 {
		t.Fatalf("NoSkills clear = %+v, want NoSkills=true and empty DisabledSkillPaths", cleared)
	}

	// 6. effectiveToolPolicy resolves relative DisabledSkillPaths against workspace and rejects without workspace.
	ws := t.TempDir()
	dRel := buildToolPolicyDef(OnFamily(FamilyNamed("codex")), DisableSkills(".skills/heavy/SKILL.md"))
	proc := &seedOKProcess{}
	co := Coordinator{Harness: "claude", Session: "c1"}
	eWS := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{dRel},
		RunID:           "r-skill-ws",
		Workspace:       ws,
		Clock:           func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
		StateRoot:       t.TempDir(),
		Harness:         "claude",
		HeadlessProcess: proc,
	}).(*Engine)
	idWS, err := eWS.Run(dRel, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	insWS, err := eWS.HandOutAs(idWS, 1, co)
	if err != nil || len(insWS) != 1 || insWS[0].Tools == nil {
		t.Fatalf("HandOutAs with workspace: err=%v ins=%+v", err, insWS)
	}
	wantAbsSkill := filepath.Join(ws, ".skills", "heavy", "SKILL.md")
	if !slices.Equal(insWS[0].Tools.DisabledSkillPaths, []string{wantAbsSkill}) {
		t.Fatalf("resolved DisabledSkillPaths = %v, want [%s]", insWS[0].Tools.DisabledSkillPaths, wantAbsSkill)
	}

	eNoWS := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{dRel},
		RunID:           "r-skill-nows",
		Clock:           func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
		StateRoot:       t.TempDir(),
		Harness:         "claude",
		HeadlessProcess: proc,
	}).(*Engine)
	idNoWS, err := eNoWS.Run(dRel, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	insNoWS, err := eNoWS.HandOutAs(idNoWS, 1, co)
	if err != nil || len(insNoWS) != 1 {
		t.Fatalf("HandOutAs without workspace: err=%v ins=%+v", err, insNoWS)
	}
	if _, err := eNoWS.SpawnWith(idNoWS, insNoWS[0].Claim, co, []string{"PATH=" + t.TempDir()}, SpawnOptions{SingleShot: true}); !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "workspace-relative") {
		t.Fatalf("SpawnWith without workspace on relative DisableSkills = %v, want ErrRejected mentioning workspace-relative", err)
	}
}

func TestBuiltinToolsAndSkillsCLIAndProfiles(t *testing.T) {
	// 1. HeadlessConfig.orNil() and problem().
	if (HeadlessConfig{BuiltinTools: []string{"Read"}}).orNil() == nil {
		t.Error("HeadlessConfig{BuiltinTools}.orNil() = nil")
	}
	if (HeadlessConfig{NoSkills: true}).orNil() == nil {
		t.Error("HeadlessConfig{NoSkills}.orNil() = nil")
	}
	if (HeadlessConfig{DisabledSkillPaths: []string{"/skills/a/SKILL.md"}}).orNil() == nil {
		t.Error("HeadlessConfig{DisabledSkillPaths}.orNil() = nil")
	}
	for name, badCfg := range map[string]*HeadlessConfig{
		"builtin sentinel combined":   {BuiltinTools: []string{"default", "Read"}},
		"builtin parens":              {BuiltinTools: []string{"Bash(git *)"}},
		"relative disable-skill":      {DisabledSkillPaths: []string{"skills/a/SKILL.md"}},
		"no-skills + disable-skill":   {NoSkills: true, DisabledSkillPaths: []string{"/skills/a/SKILL.md"}},
		"role no-skills + disable":    {RoleTools: map[string]ToolPolicy{"scout": {NoSkills: true, DisabledSkillPaths: []string{"/skills/a/SKILL.md"}}}},
		"role builtin sentinel mix":   {RoleTools: map[string]ToolPolicy{"scout": {BuiltinTools: []string{"none", "Read"}}}},
		"role relative disable-skill": {RoleTools: map[string]ToolPolicy{"scout": {DisabledSkillPaths: []string{"rel/SKILL.md"}}}},
	} {
		if err := badCfg.problem(); !errors.Is(err, ErrRejected) {
			t.Errorf("HeadlessConfig(%s).problem() = %v, want ErrRejected", name, err)
		}
	}

	// 2. CLI flag rejections.
	for _, badArgs := range [][]string{
		{"run", "x", "--headless-builtin-tools", ""},
		{"run", "x", "--headless-builtin-tools", "default,Read"},
		{"run", "x", "--headless-builtin-tools", "none", "--headless-builtin-tools", "Read"},
		{"run", "x", "--headless-builtin-tools", "Bash(git *)"},
		{"run", "x", "--headless-disable-skill", "relative/SKILL.md"},
		{"run", "x", "--headless-role-builtin-tools", "scout"},
		{"run", "x", "--headless-role-builtin-tools", "scout=none,Read"},
		{"run", "x", "--headless-role-disable-skill", "scout=relative/SKILL.md"},
		{"run", "x", "--headless-role-no-skills", "scout", "--headless-role-disable-skill", "scout=/abs/SKILL.md"},
		{"run", "x", "--headless-role-disable-skill", "scout=/abs/SKILL.md", "--headless-role-no-skills", "scout"},
	} {
		var out, errOut bytes.Buffer
		if code := CLI(MainConfig{}, badArgs, &out, &errOut); code == 0 {
			t.Errorf("CLI(%v) succeeded, want non-zero", badArgs)
		}
	}

	// 3. profiles.toml parsing, workflow overrides, and CLI overlay.
	profDir := t.TempDir()
	profPath := filepath.Join(profDir, "profiles.toml")
	tomlText := `
[profiles.p1.headless]
builtin_tools = ["Read", "Grep"]
disable_skills = ["/skills/base/SKILL.md"]
role_builtin_tools = { scout = ["Read"], writer = ["Bash", "Edit"] }
role_no_skills = ["judge"]
role_disable_skills = { scout = ["/skills/scout/SKILL.md"] }

[profiles.p1.workflows.demo.headless]
builtin_tools = ["default"]
no_skills = true
role_builtin_tools = { scout = ["default"], writer = ["none"] }
role_no_skills = ["scout"]
`
	if err := os.WriteFile(profPath, []byte(tomlText), 0o600); err != nil {
		t.Fatal(err)
	}

	// Base profile without workflow override.
	rpBase, err := ResolveProfile("p1", "", ProfileLookupOptions{ProfileFile: profPath})
	if err != nil {
		t.Fatalf("ResolveProfile(base): %v", err)
	}
	if rpBase.Headless == nil || !slices.Equal(rpBase.Headless.BuiltinTools, []string{"Read", "Grep"}) ||
		rpBase.Headless.NoSkills || !slices.Equal(rpBase.Headless.DisabledSkillPaths, []string{"/skills/base/SKILL.md"}) {
		t.Fatalf("base Headless = %+v", rpBase.Headless)
	}
	if !slices.Equal(rpBase.Headless.RoleTools["scout"].BuiltinTools, []string{"Read"}) ||
		!slices.Equal(rpBase.Headless.RoleTools["scout"].DisabledSkillPaths, []string{"/skills/scout/SKILL.md"}) ||
		!rpBase.Headless.RoleTools["judge"].NoSkills {
		t.Fatalf("base RoleTools = %+v", rpBase.Headless.RoleTools)
	}

	// Workflow override clears builtin_tools via ["default"], enables no_skills (clearing base disable_skills),
	// clears scout builtin_tools via ["default"] and sets scout no_skills (clearing scout disable_skills).
	rpWF, err := ResolveProfile("p1", "demo", ProfileLookupOptions{ProfileFile: profPath})
	if err != nil {
		t.Fatalf("ResolveProfile(demo): %v", err)
	}
	if len(rpWF.Headless.BuiltinTools) != 0 || !rpWF.Headless.NoSkills || len(rpWF.Headless.DisabledSkillPaths) != 0 {
		t.Fatalf("workflow override Headless = %+v", rpWF.Headless)
	}
	if len(rpWF.Headless.RoleTools["scout"].BuiltinTools) != 0 || !rpWF.Headless.RoleTools["scout"].NoSkills ||
		len(rpWF.Headless.RoleTools["scout"].DisabledSkillPaths) != 0 ||
		!slices.Equal(rpWF.Headless.RoleTools["writer"].BuiltinTools, []string{"none"}) {
		t.Fatalf("workflow override RoleTools = %+v", rpWF.Headless.RoleTools)
	}

	// CLI overlay onto base profile: --headless-builtin-tools default clears profile builtin_tools,
	// --headless-no-skills clears profile disable_skills; --headless-no-skills=false --headless-disable-skill switches back.
	over1, err := overlayCLIHeadless(rpBase.Headless, HeadlessConfig{
		BuiltinTools: []string{"default"},
		NoSkills:     true,
	}, map[string]bool{
		"headless-builtin-tools": true,
		"headless-no-skills":     true,
	})
	if err != nil {
		t.Fatalf("overlayCLIHeadless 1: %v", err)
	}
	if len(over1.BuiltinTools) != 0 || !over1.NoSkills || len(over1.DisabledSkillPaths) != 0 {
		t.Fatalf("overlay 1 = %+v", over1)
	}

	over2, err := overlayCLIHeadless(rpWF.Headless, HeadlessConfig{
		NoSkills:           false,
		DisabledSkillPaths: []string{"/skills/cli/SKILL.md"},
	}, map[string]bool{
		"headless-no-skills":     true,
		"headless-disable-skill": true,
	})
	if err != nil {
		t.Fatalf("overlayCLIHeadless 2: %v", err)
	}
	if over2.NoSkills || !slices.Equal(over2.DisabledSkillPaths, []string{"/skills/cli/SKILL.md"}) {
		t.Fatalf("overlay 2 = %+v", over2)
	}
}

func TestBridgeSeedToolSigParityAndLegacyCompat(t *testing.T) {
	// 1. Legacy HeadlessSeedData (empty ToolSig, populated NoMCP/MCPConfig/DisallowedTools) matches
	// new wantBridge populated with ToolSig via effectiveToolSig().
	legacySeed := HeadlessSeedData{
		ForkOf:          "up-1",
		Harness:         "claude",
		Model:           "sonnet",
		Workspace:       "/w",
		Program:         "/bin/claude",
		NoMCP:           true,
		MCPConfig:       "/etc/mcp.json",
		DisallowedTools: []string{"WebFetch"},
	}
	newWant := HeadlessSeedData{
		ForkOf:    "up-1",
		Harness:   "claude",
		Model:     "sonnet",
		Workspace: "/w",
		Program:   "/bin/claude",
		ToolSig: ToolPolicy{
			NoMCP:           true,
			MCPConfig:       "/etc/mcp.json",
			DisallowedTools: []string{"WebFetch"},
		}.prefixKeyFor(harness.HeadlessFor("claude")),
	}
	if !legacySeed.sameLaunch(newWant) {
		t.Fatalf("legacy seed %q did not match new want %q", legacySeed.effectiveToolSig(), newWant.effectiveToolSig())
	}

	// Distinct BuiltinTools or NoSkills on Claude have distinct ToolSig and must NOT match.
	withTools := newWant
	withTools.ToolSig = ToolPolicy{
		NoMCP:           true,
		MCPConfig:       "/etc/mcp.json",
		DisallowedTools: []string{"WebFetch"},
		BuiltinTools:    []string{"Read"},
		NoSkills:        true,
	}.prefixKeyFor(harness.HeadlessFor("claude"))
	if legacySeed.sameLaunch(withTools) {
		t.Fatalf("seed without BuiltinTools/NoSkills unexpectedly matched %q", withTools.ToolSig)
	}

	// Distinct Sandbox (SandboxInherit vs SandboxDefault) must NOT match.
	inheritWant := newWant
	inheritWant.Sandbox = harness.SandboxInherit
	if newWant.sameLaunch(inheritWant) {
		t.Fatal("SandboxDefault seed unexpectedly matched SandboxInherit want")
	}

	// 2. End-to-end Claude bridge seed with BuiltinTools + NoSkills:
	// Upstream runs with default tools; two siblings with BuiltinTools("Read","Grep") + NoSkills()
	// share one bridge seed whose argv carries --tools Grep,Read and --disable-slash-commands,
	// while a sibling with BuiltinTools("none") does NOT reuse that bridge seed.
	type nodeIn struct{ K string }
	tmplA := New("cl-tools-a")
	Typed[nodeIn, ssAnswer](tmplA)
	ta := NewAgent[ssAsk, ssAnswer](tmplA)
	teA := NewTerminal[ssDone](tmplA, Success)
	tmplA.OnFailure(Blocked, teA)
	tmplA.OnFailure(Unavailable, teA)
	tdA := ta.To(teA, "ok")
	ta.Spec(PromptText("Task A"), Retry[ssAsk](Const(1), tdA))
	ta.Dispatch(OnFamily(FamilyNamed("claude")), Model("sonnet"), BuiltinTools("Read", "Grep"), NoSkills())
	ta.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return tdA }, tdA)

	tmplB := New("cl-tools-b")
	Typed[nodeIn, ssAnswer](tmplB)
	tb := NewAgent[ssAsk, ssAnswer](tmplB)
	teB := NewTerminal[ssDone](tmplB, Success)
	tmplB.OnFailure(Blocked, teB)
	tmplB.OnFailure(Unavailable, teB)
	tdB := tb.To(teB, "ok")
	tb.Spec(PromptText("Task B"), Retry[ssAsk](Const(1), tdB))
	tb.Dispatch(OnFamily(FamilyNamed("claude")), Model("sonnet"), BuiltinTools("none"), NoSkills())
	tb.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return tdB }, tdB)

	type scoutStep struct{}
	d := New("claude-seed-toolsig")
	scout := NewAgent[scoutStep, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	fail := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, fail)
	d.OnFailure(Unavailable, fail)
	sg := NewSpawnGraph[ssAsk](d, func(Ctx) (GraphSpec, error) {
		return GraphSpec{
			Nodes: []NodeSpec{
				{ID: "a1", Template: "a", Input: nodeIn{K: "1"}},
				{ID: "a2", Template: "a", Input: nodeIn{K: "2"}},
				{ID: "b1", Template: "b", Input: nodeIn{K: "3"}},
			},
		}, nil
	}).Template("a", tmplA).Template("b", tmplB).Bounds(GraphBounds{MaxNodes: 5, MaxDepth: 2})
	sg.Dispatch(ForkFrom(scout))
	toSG := scout.To(sg, "fan")
	scout.Spec(PromptText("Scout"), Retry[scoutStep](Const(1), toSG))
	scout.Dispatch(OnFamily(FamilyNamed("claude")), Model("sonnet"))
	scout.Route(func(ssAnswer, Ctx) Edge[scoutStep] { return toSG }, toSG)
	sg.Join(AllOK(), sg.To(done, "ok"), sg.To(fail, "partial"))

	ws := t.TempDir()
	stateRoot := t.TempDir()
	claudeHome := t.TempDir()
	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\necho '2.1.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	projDir := filepath.Join(claudeHome, "projects", strings.NewReplacer("/", "-", "_", "-").Replace(ws))
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var seedArgv []string
	proc := &seedOKProcess{
		onStartStatus: func(argv []string, stdout, status string) {
			sess := ""
			if idx := slices.Index(argv, "--session-id"); idx >= 0 && idx+1 < len(argv) {
				sess = argv[idx+1]
			}
			if sess != "" {
				_ = os.WriteFile(filepath.Join(projDir, sess+".jsonl"), []byte("{}\n"), 0o600)
			}
			if slices.Contains(argv, "--settings") {
				seedArgv = slices.Clone(argv)
				_ = os.WriteFile(stdout, []byte(
					`{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}`+"\n"+
						`{"type":"system","subtype":"init","session_id":"`+sess+`","permissionMode":"dontAsk"}`+"\n"+
						`{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}`+"\n"+
						`{"type":"result","subtype":"success","session_id":"`+sess+`","is_error":false,"num_turns":1}`+"\n",
				), 0o600)
			} else {
				_ = os.WriteFile(stdout, []byte(
					`{"type":"system","subtype":"init","session_id":"`+sess+`"}`+"\n"+
						`{"type":"result","subtype":"success","session_id":"`+sess+`","is_error":false,"num_turns":1}`+"\n",
				), 0o600)
			}
			_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
		},
	}

	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:      []*Def{d},
		RunID:     "r-cl-seed",
		Workspace: ws,
		Clock:     func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
		StateRoot: stateRoot,
		RunDir:    func(id RunID) string { return filepath.Join(stateRoot, "runs", string(id)) },
		Harness:   "codex",
		Headless: &HeadlessConfig{
			Bins:  map[string]string{"claude": fakeClaude},
			Homes: map[string]string{"claude": claudeHome},
		},
		HeadlessProcess: proc,
	}).(*Engine)
	runID, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s1"}
	env := []string{"PATH=" + binDir}

	pIns, err := e.HandOutAs(runID, 1, co)
	if err != nil || len(pIns) != 1 {
		t.Fatalf("scout HandOutAs: %v %+v", err, pIns)
	}
	pRes, err := e.SpawnWith(runID, pIns[0].Claim, co, env, SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatalf("scout SpawnWith: %v", err)
	}
	if _, err := e.Done(runID, pIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("scout Done: %v", err)
	}

	cIns, err := e.HandOutAs(runID, 3, co)
	if err != nil || len(cIns) != 3 {
		t.Fatalf("children HandOutAs: %v %+v", err, cIns)
	}
	claims := []string{cIns[0].Claim, cIns[1].Claim, cIns[2].Claim}
	// min=2: only the two tmplA siblings qualify (tmplB has distinct BuiltinTools=["none"] so its group size is 1).
	seeds, err := e.SeedShared(runID, claims, 2, co, env)
	if err != nil || len(seeds) != 1 {
		t.Fatalf("SeedShared = (%v, %v), want 1 bridge seed for tmplA group", seeds, err)
	}
	tIdx := slices.Index(seedArgv, "--tools")
	if tIdx < 0 || tIdx+1 >= len(seedArgv) || seedArgv[tIdx+1] != "Grep,Read" || !slices.Contains(seedArgv, "--disable-slash-commands") {
		t.Fatalf("bridge seed argv missing --tools Grep,Read and --disable-slash-commands: %v", seedArgv)
	}

	bySeed := 0
	directUp := 0
	for _, in := range cIns {
		res, err := e.SpawnWith(runID, in.Claim, co, env, SpawnOptions{SingleShot: true, Seeds: seeds})
		if err != nil {
			t.Fatalf("SpawnWith(%s): %v", in.Name, err)
		}
		switch {
		case res.Seed == seeds[0]:
			bySeed++
		case res.Seed == "" && res.ForkOf == pRes.Session:
			directUp++
		default:
			t.Errorf("unexpected fork for %s: Seed=%q ForkOf=%q", in.Name, res.Seed, res.ForkOf)
		}
	}
	if bySeed != 2 || directUp != 1 {
		t.Fatalf("fork distribution: bySeed=%d directUp=%d, want 2 and 1", bySeed, directUp)
	}
}

func TestCodexBridgeSeedSandboxInherit(t *testing.T) {
	runCase := func(t *testing.T, name string, cfgSandbox harness.HeadlessSandbox, roleSandbox map[string]harness.HeadlessSandbox, transport string, wantInherit bool) {
		t.Helper()
		type nodeIn struct{ K string }
		tmpl := New("cx-sb-worker")
		Typed[nodeIn, ssAnswer](tmpl)
		ta := NewAgent[ssAsk, ssAnswer](tmpl)
		ta.Labels("reviewers")
		te := NewTerminal[ssDone](tmpl, Success)
		tmpl.OnFailure(Blocked, te)
		tmpl.OnFailure(Unavailable, te)
		td := ta.To(te, "ok")
		ta.Spec(PromptText("Child"), Retry[ssAsk](Const(1), td))
		ta.Dispatch(OnFamily(FamilyNamed("codex")), Model("gpt-6.2-mini"), Effort("low"))
		ta.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return td }, td)

		type parentStep struct{}
		d := New("cx-sb-" + name)
		parent := NewAgent[parentStep, ssAnswer](d)
		done := NewTerminal[ssDone](d, Success)
		fail := NewTerminal[ssGaveUp](d, Stopped)
		d.OnFailure(Blocked, fail)
		d.OnFailure(Unavailable, fail)
		sg := NewSpawnGraph[ssAsk](d, func(Ctx) (GraphSpec, error) {
			return GraphSpec{
				Nodes: []NodeSpec{
					{ID: "c1", Template: "w", Input: nodeIn{K: "1"}},
					{ID: "c2", Template: "w", Input: nodeIn{K: "2"}},
				},
			}, nil
		}).Template("w", tmpl).Bounds(GraphBounds{MaxNodes: 4, MaxDepth: 2})
		sg.Dispatch(ForkFrom(parent))
		toSG := parent.To(sg, "fan")
		parent.Spec(PromptText("Parent"), Retry[parentStep](Const(1), toSG))
		parent.Dispatch(OnFamily(FamilyNamed("codex")), Model("gpt-6.2-astra"), Effort("high"))
		parent.Route(func(ssAnswer, Ctx) Edge[parentStep] { return toSG }, toSG)
		sg.Join(AllOK(), sg.To(done, "ok"), sg.To(fail, "partial"))

		ws := t.TempDir()
		stateRoot := t.TempDir()
		codexHome := t.TempDir()
		binDir := t.TempDir()
		fakeCodex := filepath.Join(binDir, "codex")
		if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'codex-cli 0.179.0'; exit 0; fi\nif [ \"$1\" = \"exec\" ] && [ \"$2\" = \"fork\" ] && [ \"$3\" = \"--help\" ]; then echo 'Usage: codex exec fork'; exit 0; fi\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		parentTID := "019b0000-0000-7000-8000-000000000101"
		seedTID := "019b0000-0000-7000-8000-000000000102"
		sessionsDir := filepath.Join(codexHome, "sessions", "2026", "12", "20")
		if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, tid := range []string{parentTID, seedTID} {
			if err := os.WriteFile(filepath.Join(sessionsDir, "rollout-2026-12-20T00-00-00-"+tid+".jsonl"), []byte(`{"type":"session_meta","payload":{"id":"`+tid+`"}}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var seedArgv []string
		var seedStatus string
		launchCount := 0
		proc := &seedOKProcess{
			onStartStatus: func(argv []string, stdout, status string) {
				launchCount++
				if launchCount == 1 {
					_ = os.WriteFile(stdout, []byte(
						`{"type":"thread.started","thread_id":"`+parentTID+`"}`+"\n"+
							`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}`+"\n",
					), 0o600)
				} else if launchCount == 2 {
					seedArgv = slices.Clone(argv)
					seedStatus = status
					_ = os.WriteFile(stdout, []byte(
						`{"type":"thread.started","thread_id":"`+seedTID+`"}`+"\n"+
							`{"type":"item.completed","item":{"type":"agent_message","text":"READY"}}`+"\n"+
							`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}`+"\n",
					), 0o600)
				} else {
					_ = os.WriteFile(stdout, []byte(
						`{"type":"thread.started","thread_id":"019b0000-0000-7000-8000-000000000103"}`+"\n"+
							`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}`+"\n",
					), 0o600)
				}
				_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
			},
		}

		j := MemJournal()
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     RunID("r-sb-" + name),
			Workspace: ws,
			Clock:     func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
			StateRoot: stateRoot,
			RunDir:    func(id RunID) string { return filepath.Join(stateRoot, "runs", string(id)) },
			Harness:   "claude",
			Headless: &HeadlessConfig{
				Bins:        map[string]string{"codex": fakeCodex},
				Homes:       map[string]string{"codex": codexHome},
				Sandbox:     cfgSandbox,
				RoleSandbox: roleSandbox,
			},
			HeadlessProcess: proc,
		}).(*Engine)

		runID, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "c1"}
		env := []string{"PATH=" + binDir, harness.CodexTransportVar + "=" + transport}

		pIns, err := e.HandOutAs(runID, 1, co)
		if err != nil || len(pIns) != 1 {
			t.Fatalf("parent HandOutAs: %v", err)
		}
		if _, err := e.SpawnWith(runID, pIns[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatalf("parent SpawnWith: %v", err)
		}
		if _, err := e.Done(runID, pIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatalf("parent Done: %v", err)
		}

		cIns, err := e.HandOutAs(runID, 2, co)
		if err != nil || len(cIns) != 2 {
			t.Fatalf("children HandOutAs: %v", err)
		}
		seeds, err := e.SeedShared(runID, []string{cIns[0].Claim, cIns[1].Claim}, 2, co, env)
		if err != nil || len(seeds) != 1 {
			t.Fatalf("SeedShared = (%v, %v), want 1 seed", seeds, err)
		}
		for _, in := range cIns {
			res, err := e.SpawnWith(runID, in.Claim, co, env, SpawnOptions{SingleShot: true, Seeds: seeds})
			if err != nil {
				t.Fatalf("child SpawnWith: %v", err)
			}
			if res.Seed != seeds[0] {
				t.Errorf("child %s Seed = %q, want %q", in.Name, res.Seed, seeds[0])
			}
		}

		// Verify journaled HeadlessSeedData.Sandbox.
		unlock, err := j.Lock(runID)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := j.Records(runID)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		var seedRec HeadlessSeedData
		for _, rec := range recs {
			if rec.Kind == JournalHeadlessSeeded {
				if err := json.Unmarshal(rec.Data, &seedRec); err != nil {
					t.Fatal(err)
				}
			}
		}
		wantSB := harness.SandboxDefault
		if wantInherit {
			wantSB = harness.SandboxInherit
		}
		if seedRec.Sandbox != wantSB {
			t.Errorf("HeadlessSeedData.Sandbox = %q, want %q", seedRec.Sandbox, wantSB)
		}

		// Verify transport-specific launch configuration.
		if transport == "exec" {
			joined := strings.Join(seedArgv, " ")
			hasRO := strings.Contains(joined, `sandbox_mode="read-only"`)
			if wantInherit && hasRO {
				t.Errorf("exec seed with SandboxInherit must omit sandbox_mode=\"read-only\":\n%s", joined)
			}
			if !wantInherit && !hasRO {
				t.Errorf("exec seed without SandboxInherit must retain sandbox_mode=\"read-only\":\n%s", joined)
			}
		} else {
			drvBytes, err := os.ReadFile(headlessDriverPath(seedStatus))
			if err != nil {
				t.Fatalf("read seed .driver.json: %v", err)
			}
			drvStr := string(drvBytes)
			hasSB := strings.Contains(drvStr, `"sandboxMode"`) || strings.Contains(drvStr, `"sandboxPolicy"`)
			if wantInherit && hasSB {
				t.Errorf("app-server seed with SandboxInherit must omit sandboxMode/sandboxPolicy:\n%s", drvStr)
			}
			if !wantInherit && !strings.Contains(drvStr, `"sandboxMode":"read-only"`) {
				t.Errorf("app-server seed without SandboxInherit must retain read-only sandboxMode:\n%s", drvStr)
			}
		}
	}

	t.Run("run-wide inherit exec", func(t *testing.T) {
		runCase(t, "rw-exec", harness.SandboxInherit, nil, "exec", true)
	})
	t.Run("run-wide inherit app-server", func(t *testing.T) {
		runCase(t, "rw-app", harness.SandboxInherit, nil, "app-server", true)
	})
	t.Run("role-sandbox inherit exec", func(t *testing.T) {
		runCase(t, "role-exec", harness.SandboxReadOnly, map[string]harness.HeadlessSandbox{"reviewers": harness.SandboxInherit}, "exec", true)
	})
	t.Run("role-sandbox inherit app-server", func(t *testing.T) {
		runCase(t, "role-app", harness.SandboxDefault, map[string]harness.HeadlessSandbox{"reviewers": harness.SandboxInherit}, "app-server", true)
	})
	t.Run("role-sandbox overrides run-wide inherit back to read-only", func(t *testing.T) {
		runCase(t, "role-override", harness.SandboxInherit, map[string]harness.HeadlessSandbox{"reviewers": harness.SandboxReadOnly}, "app-server", false)
	})
	t.Run("default sandbox retains read-only", func(t *testing.T) {
		runCase(t, "default-exec", harness.SandboxDefault, nil, "exec", false)
	})
}
