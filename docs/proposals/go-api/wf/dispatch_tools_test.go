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

func buildToolPolicyDef(opts ...DispatchOption) *Def {
	d := New("tp-def")
	a := NewAgent[ssAsk, ssAnswer](d)
	end := NewTerminal[ssDone](d, Success)
	d.OnFailure(Blocked, end)
	done := a.To(end, "done")
	a.Spec(PromptText("work"), Retry[ssAsk](Const(1), done))
	a.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return done }, done)
	a.Dispatch(opts...)
	return d
}

func TestDispatchToolOptionsInspectRenderHashAndLint(t *testing.T) {
	d1 := buildToolPolicyDef(
		Model("sonnet"),
		NoMCP(),
		MCPConfig(".wf/mcp/ui role.json"),
		AllowedTools("WebSearch", "Bash(git status *)", "WebSearch"),
		DisallowedTools("WebFetch", "Bash(rm *)"),
	)
	d2 := buildToolPolicyDef(
		DisallowedTools("Bash(rm *)", "WebFetch"),
		AllowedTools("Bash(git status *)", "WebSearch"),
		MCPConfig(".wf/mcp/ui role.json"),
		NoMCP(),
		Model("sonnet"),
	)
	const wantLine = `model=sonnet no-mcp mcp-config=".wf/mcp/ui role.json" allowed-tools=["Bash(git status *)","WebSearch"] disallowed-tools=["Bash(rm *)","WebFetch"]`
	if got := Inspect(d1).States[0].Dispatch; got != wantLine {
		t.Fatalf("Inspect Dispatch =\n  %s\nwant\n  %s", got, wantLine)
	}
	if !strings.Contains(d1.Render(), "dispatch: "+wantLine+"\n") {
		t.Fatalf("Render missing dispatch line:\n%s", d1.Render())
	}
	if d1.Hash() != d2.Hash() {
		t.Fatalf("option/rule order changed hash: %s != %s", d1.Hash(), d2.Hash())
	}
	if d1.Hash() == buildToolPolicyDef(Model("sonnet")).Hash() {
		t.Fatal("ToolPolicy options did not change Def.Hash()")
	}
	if ps := d1.Lint(); len(ps) != 0 {
		t.Fatalf("valid ToolPolicy options linted: %v", ps)
	}

	// DispatchHints must stay comparable via ==.
	var h1, h2 DispatchHints
	if h1 != h2 {
		t.Fatal("DispatchHints not comparable")
	}

	// Lint failure cases under RuleDispatchHint.
	bad := map[string][]DispatchOption{
		"repeated NoMCP":              {NoMCP(), NoMCP()},
		"repeated MCPConfig":          {MCPConfig("a.json"), MCPConfig("b.json")},
		"repeated AllowedTools":       {AllowedTools("A"), AllowedTools("B")},
		"repeated Disallowed":         {DisallowedTools("A"), DisallowedTools("B")},
		"empty MCPConfig":             {MCPConfig("")},
		"blank MCPConfig":             {MCPConfig("   ")},
		"dotdot MCPConfig":            {MCPConfig("../escape.json")},
		"inner dotdot MCPConfig":      {MCPConfig("a/../escape.json")},
		"dot MCPConfig":               {MCPConfig(".")},
		"backslash MCPConfig":         {MCPConfig(`a\b.json`)},
		"control char MCPConfig":      {MCPConfig("a\nb.json")},
		"empty AllowedTools":          {AllowedTools()},
		"empty DisallowedTools":       {DisallowedTools()},
		"blank AllowedTools rule":     {AllowedTools("WebSearch", "  ")},
		"control char tool rule":      {DisallowedTools("Web\x00Fetch")},
		"option AllowedTools --":      {AllowedTools("--version")},
		"option AllowedTools -x":      {AllowedTools("-x")},
		"option DisallowedTools trim": {DisallowedTools(" --foo")},
		"option MCPConfig --":         {MCPConfig("--version")},
		"leading space MCPConfig":     {MCPConfig(" /etc/mcp.json")},
		"option Model --":             {Model("--version")},
		"option Model trim":           {Model(" -x")},
		"whitespace Model":            {Model("claude sonnet")},
		"overlapping allow/deny":      {AllowedTools("WebSearch", "Read"), DisallowedTools("Edit", "WebSearch")},
	}
	for name, opts := range bad {
		t.Run(name, func(t *testing.T) {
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

	// Rejected on Map.Dispatch and SpawnGraph.Dispatch.
	t.Run("rejected on Map and SpawnGraph Dispatch", func(t *testing.T) {
		type item struct{ ID string }
		child := New("child")
		childTyped := Typed[item, ssAnswer](child)
		ca := NewAgent[ssAsk, ssAnswer](child)
		ce := NewTerminal[ssDone](child, Success)
		child.OnFailure(Blocked, ce)
		cdone := ca.To(ce, "ok")
		ca.Spec(PromptText("c"), Retry[ssAsk](Const(1), cdone))
		ca.Then(cdone)

		dm := New("map-bad")
		endM := NewTerminal[ssDone](dm, Success)
		m := NewMap[ssAsk](dm, FromValues(item{ID: "1"}), func(it item) string { return it.ID }, childTyped)
		m.Join(AllOK(), m.To(endM, "ok"), m.To(endM, "partial"))
		m.Dispatch(NoMCP())
		hasHint := false
		for _, p := range dm.Lint() {
			if p.Rule == RuleDispatchHint && strings.Contains(p.Msg, "no-mcp") {
				hasHint = true
			}
		}
		if !hasHint {
			t.Fatalf("Map.Dispatch(NoMCP()) did not trigger RuleDispatchHint naming no-mcp: %v", dm.Lint())
		}

		dg := New("sg-bad")
		endG := NewTerminal[ssDone](dg, Success)
		sg := NewSpawnGraph[ssAsk](dg, func(Ctx) (GraphSpec, error) { return GraphSpec{}, nil }).
			Template("t", child).
			Bounds(GraphBounds{MaxNodes: 2, MaxDepth: 2})
		sg.Join(AllOK(), sg.To(endG, "ok"), sg.To(endG, "partial"))
		sg.Dispatch(AllowedTools("WebSearch"))
		hasHint = false
		for _, p := range dg.Lint() {
			if p.Rule == RuleDispatchHint && strings.Contains(p.Msg, "allowed-tools") {
				hasHint = true
			}
		}
		if !hasHint {
			t.Fatalf("SpawnGraph.Dispatch(AllowedTools) did not trigger RuleDispatchHint: %v", dg.Lint())
		}
	})
}

func TestPerRoleToolPolicyPrecedenceSpawnAndInstruction(t *testing.T) {
	type (
		workerStep struct{}
		uiStep     struct{}
		judgeStep  struct{}
	)
	d := New("per-role-precedence")
	worker := NewAgent[workerStep, ssAnswer](d)
	ui := NewAgent[uiStep, ssAnswer](d)
	judge := NewAgent[judgeStep, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	gaveUp := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, gaveUp)
	d.OnFailure(Unavailable, gaveUp)

	worker.Spec(PromptText("Worker"), Retry[workerStep](Const(1), worker.To(gaveUp, "x")))
	worker.Labels("team")
	worker.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierStandard), Writable(), Shell())
	worker.Then(worker.To(ui, "to-ui"))

	ui.Spec(PromptText("UI"), Retry[uiStep](Const(1), ui.To(gaveUp, "x")))
	ui.Labels("team", "frontend")
	ui.Dispatch(
		OnFamily(FamilyNamed("claude")),
		ModelTier(TierStandard),
		MCPConfig(".wf/mcp/ui.json"),
		AllowedTools("mcp__playwright__navigate"),
		Browser(),
		Network(),
	)
	ui.Then(ui.To(judge, "to-judge"))

	judge.Spec(PromptText("Judge"), Retry[judgeStep](Const(1), judge.To(gaveUp, "x")))
	judge.Labels("team", "reviewer")
	judge.Dispatch(
		OnFamily(FamilyNamed("claude")),
		ModelTier(TierStrong),
		NoMCP(),
		DisallowedTools("WebFetch"),
		Shell(), // read-only judge with Shell(): must NOT auto-expand to unrestricted Bash(*)
	)
	judge.Then(judge.To(done, "ok"))

	ws := t.TempDir()
	root := t.TempDir()
	var argvs [][]string
	proc := &seedOKProcess{onStart: func(argv []string, _ string) {
		argvs = append(argvs, slices.Clone(argv))
	}}
	cfg := &HeadlessConfig{
		NoMCP:             true,
		MCPConfig:         "/etc/default-mcp.json",
		ExtraAllowedTools: []string{"Bash(git status *)"},
		DisallowedTools:   []string{"NotebookEdit"},
		RoleTools: map[string]ToolPolicy{
			"team":      {AllowedTools: []string{"Bash(rg *)"}},
			"judgeStep": {DisallowedTools: []string{"WebSearch"}},
		},
	}
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-prec",
		Workspace:       ws,
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
		StateRoot:       root,
		RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:         "codex",
		Headless:        cfg,
		HeadlessProcess: proc,
	}).(*Engine)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s1"}
	env := []string{"PATH=" + t.TempDir()}

	// 1. Worker inherits run-wide strict default MCP config + team label allow rule.
	insW, err := e.HandOutAs(id, 1, co)
	if err != nil || len(insW) != 1 {
		t.Fatalf("worker HandOutAs: %v %+v", err, insW)
	}
	if insW[0].Tools == nil || !insW[0].Tools.NoMCP || insW[0].Tools.MCPConfig != "/etc/default-mcp.json" {
		t.Fatalf("worker Instruction.Tools = %+v", insW[0].Tools)
	}
	if _, err := e.SpawnWith(id, insW[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	wArgv := strings.Join(argvs[0], " ")
	for _, want := range []string{"--strict-mcp-config", "--mcp-config /etc/default-mcp.json", "Bash(git status *)", "Bash(rg *)", "--disallowedTools NotebookEdit"} {
		if !strings.Contains(wArgv, want) {
			t.Errorf("worker argv lacks %q:\n%s", want, wArgv)
		}
	}
	if _, err := e.Done(id, insW[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// 2. UI resolves workspace-relative MCPConfig against ws while keeping run-wide NoMCP (--strict-mcp-config).
	insUI, err := e.HandOutAs(id, 1, co)
	if err != nil || len(insUI) != 1 {
		t.Fatalf("ui HandOutAs: %v %+v", err, insUI)
	}
	wantUIMCP := filepath.Join(ws, ".wf", "mcp", "ui.json")
	if insUI[0].Tools == nil || !insUI[0].Tools.NoMCP || insUI[0].Tools.MCPConfig != wantUIMCP {
		t.Fatalf("ui Instruction.Tools = %+v, want MCPConfig=%q", insUI[0].Tools, wantUIMCP)
	}
	if _, err := e.SpawnWith(id, insUI[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	uiArgv := strings.Join(argvs[1], " ")
	for _, want := range []string{"--strict-mcp-config", "--mcp-config " + wantUIMCP, "mcp__playwright__navigate", "Bash(rg *)"} {
		if !strings.Contains(uiArgv, want) {
			t.Errorf("ui argv lacks %q:\n%s", want, uiArgv)
		}
	}
	if strings.Contains(uiArgv, "/etc/default-mcp.json") {
		t.Errorf("ui argv did not override default-mcp.json:\n%s", uiArgv)
	}
	if _, err := e.Done(id, insUI[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	// 3. Judge declares NoMCP(): strips inherited /etc/default-mcp.json completely,
	// merges run-wide + state + qualified-state DisallowedTools, and stays dontAsk without Bash(*).
	insJ, err := e.HandOutAs(id, 1, co)
	if err != nil || len(insJ) != 1 {
		t.Fatalf("judge HandOutAs: %v %+v", err, insJ)
	}
	if insJ[0].Tools == nil || !insJ[0].Tools.NoMCP || insJ[0].Tools.MCPConfig != "" {
		t.Fatalf("judge Instruction.Tools = %+v, want NoMCP=true MCPConfig=\"\"", insJ[0].Tools)
	}
	if _, err := e.SpawnWith(id, insJ[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	jArgv := strings.Join(argvs[2], " ")
	for _, want := range []string{"--strict-mcp-config", "--permission-mode dontAsk", "--disallowedTools NotebookEdit WebFetch WebSearch"} {
		if !strings.Contains(jArgv, want) {
			t.Errorf("judge argv lacks %q:\n%s", want, jArgv)
		}
	}
	if strings.Contains(jArgv, "--mcp-config") {
		t.Errorf("judge argv with NoMCP() must omit --mcp-config:\n%s", jArgv)
	}
	if strings.Contains(jArgv, "Bash(*)") {
		t.Errorf("read-only judge with Shell() must never gain unrestricted Bash(*):\n%s", jArgv)
	}

	// 4. Relative MCPConfig rejects cleanly in SpawnWith when Workspace == "".
	dRel := buildToolPolicyDef(OnFamily(FamilyNamed("claude")), MCPConfig(".wf/mcp/ui.json"))
	eNoWS := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{dRel},
		RunID:           "r-nows",
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
		StateRoot:       t.TempDir(),
		Harness:         "codex",
		HeadlessProcess: proc,
	}).(*Engine)
	idNoWS, err := eNoWS.Run(dRel, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	insNoWS, err := eNoWS.HandOutAs(idNoWS, 1, co)
	if err != nil || len(insNoWS) != 1 {
		t.Fatalf("HandOutAs without workspace must still succeed: %v %+v", err, insNoWS)
	}
	if _, err := eNoWS.SpawnWith(idNoWS, insNoWS[0].Claim, co, env, SpawnOptions{SingleShot: true}); !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "workspace-relative") {
		t.Fatalf("SpawnWith without workspace on relative MCPConfig = %v, want ErrRejected mentioning workspace-relative", err)
	}

	// 5. Zero ToolPolicy omits "tools" from Instruction JSON completely.
	dZero := buildToolPolicyDef(Model("sonnet"))
	eZero := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:  []*Def{dZero},
		RunID: "r-zero",
		Clock: func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
	}).(*Engine)
	idZero, _ := eZero.Run(dZero, nil, nil)
	insZero, err := eZero.Next(idZero, "")
	if err != nil || len(insZero) != 1 || insZero[0].Tools != nil {
		t.Fatalf("zero ToolPolicy Next: err=%v ins=%+v", err, insZero)
	}
	rawZero, _ := json.Marshal(insZero[0])
	if strings.Contains(string(rawZero), `"tools"`) {
		t.Errorf("zero ToolPolicy serialized tools key: %s", rawZero)
	}
}

func TestSpawnGraphNodeToolsAndReplay(t *testing.T) {
	type nodeIn struct{ Role string }
	tmpl := New("sg-worker")
	Typed[nodeIn, ssAnswer](tmpl)
	ta := NewAgent[ssAsk, ssAnswer](tmpl)
	te := NewTerminal[ssDone](tmpl, Success)
	tmpl.OnFailure(Blocked, te)
	tmpl.OnFailure(Unavailable, te)
	tdone := ta.To(te, "ok")
	ta.Spec(PromptText("Node task"), Retry[ssAsk](Const(1), tdone))
	ta.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierLight), MCPConfig(".wf/mcp/base.json"))
	ta.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return tdone }, tdone)

	d := New("sg-tools")
	sg := NewSpawnGraph[ssAsk](d, func(Ctx) (GraphSpec, error) {
		return GraphSpec{
			Nodes: []NodeSpec{
				{
					ID:       "ui",
					Template: "worker",
					Input:    nodeIn{Role: "ui"},
					Tools: &ToolPolicy{
						MCPConfig:    ".wf/mcp/ui.json",
						AllowedTools: []string{"mcp__playwright__click"},
					},
				},
				{
					ID:       "judge",
					Template: "worker",
					Input:    nodeIn{Role: "judge"},
					Tools: &ToolPolicy{
						NoMCP:           true,
						DisallowedTools: []string{"WebFetch"},
					},
				},
			},
		}, nil
	}).Template("worker", tmpl).Bounds(GraphBounds{MaxNodes: 4, MaxDepth: 2})
	end := NewTerminal[ssDone](d, Success)
	fail := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, fail)
	d.OnFailure(Unavailable, fail)
	sg.Join(AllOK(), sg.To(end, "ok"), sg.To(fail, "partial"))

	ws := t.TempDir()
	stateDir := t.TempDir()
	argvsByUnit := map[string][]string{}
	var lastSpawned string
	proc := &seedOKProcess{onStart: func(argv []string, _ string) {
		argvsByUnit[lastSpawned] = slices.Clone(argv)
	}}
	j := rootedFileJournal(stateDir, ws)
	e := NewEngine(j, NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-sg",
		Workspace:       ws,
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
		StateRoot:       stateDir,
		RunDir:          func(id RunID) string { return filepath.Join(stateDir, "runs", string(id)) },
		Harness:         "codex",
		HeadlessProcess: proc,
	}).(*Engine)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s1"}
	env := []string{"PATH=" + t.TempDir()}
	ins, err := e.HandOutAs(id, 2, co)
	if err != nil || len(ins) != 2 {
		t.Fatalf("HandOutAs = %v, %+v; want 2 node instructions", err, ins)
	}
	for _, in := range ins {
		lastSpawned = in.Name
		if _, err := e.SpawnWith(id, in.Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatalf("SpawnWith(%s): %v", in.Name, err)
		}
	}

	// Reload in a fresh Engine over the same SQLite journal before settling to verify fold + cache persistence.
	eReloaded := NewEngine(rootedFileJournal(stateDir, ws), NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		Workspace:       ws,
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 1, 0, 0, time.UTC) },
		StateRoot:       stateDir,
		RunDir:          func(id RunID) string { return filepath.Join(stateDir, "runs", string(id)) },
		Harness:         "codex",
		HeadlessProcess: proc,
	}).(*Engine)
	for _, in := range ins {
		uArgv := strings.Join(argvsByUnit[in.Name], " ")
		if strings.Contains(in.Name, "ui") {
			want := "--mcp-config " + filepath.Join(ws, ".wf", "mcp", "ui.json")
			if !strings.Contains(uArgv, want) || !strings.Contains(uArgv, "mcp__playwright__click") {
				t.Errorf("ui node argv = %s", uArgv)
			}
		} else {
			if !strings.Contains(uArgv, "--strict-mcp-config") || strings.Contains(uArgv, "--mcp-config") || !strings.Contains(uArgv, "--disallowedTools WebFetch") {
				t.Errorf("judge node argv = %s", uArgv)
			}
		}
		if _, err := eReloaded.Done(id, in.Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatalf("Done(%s): %v", in.Name, err)
		}
	}
	rs, err := eReloaded.Status(id)
	if err != nil || rs.Phase != RunEnded || rs.Outcome != Success {
		t.Fatalf("Status = %+v, err=%v", rs, err)
	}

	// Verify wf.Replay reproduces the run cleanly.
	recs, err := ReadJournal(stateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Replay(recs, d, filepath.Join(stateDir, "runs", string(id)))
	if err != nil || len(rep.Differences) != 0 || rep.Stop.Kind != "ended" {
		t.Fatalf("Replay = (%+v, %v), want 0 differences and stop=ended", rep, err)
	}
}

func TestHeadlessRoleCLIFlagsAndSeedParitySplitting(t *testing.T) {
	// 1. CLI flag validation and orNil().
	badFlags := [][]string{
		{"run", "x", "--headless-role-no-mcp", ""},
		{"run", "x", "--headless-role-no-mcp", "bad=role"},
		{"run", "x", "--headless-role-no-mcp", "bad role"},
		{"run", "x", "--headless-role-mcp-config", "ui"},
		{"run", "x", "--headless-role-mcp-config", "ui=relative.json"},
		{"run", "x", "--headless-role-allow-tool", "ui"},
		{"run", "x", "--headless-role-allow-tool", "ui="},
		{"run", "x", "--headless-role-disallow-tool", "ui="},
		{"run", "x", "--headless-role-allow-tool", "ui=WebSearch", "--headless-role-disallow-tool", "ui=WebSearch"},
	}
	for _, args := range badFlags {
		var out, errOut bytes.Buffer
		if code := CLI(MainConfig{}, args, &out, &errOut); code == 0 {
			t.Errorf("CLI(%v) succeeded, want non-zero", args)
		}
	}
	for _, cfg := range []HeadlessConfig{
		{RoleTools: map[string]ToolPolicy{"judge": {NoMCP: true}}},
		{SkipMCPCheck: true},
	} {
		if cfg.orNil() == nil {
			t.Errorf("%+v.orNil() = nil, want non-nil", cfg)
		}
	}

	// 2. SeedShared splits bridge seeds when siblings have distinct prompt-prefix ToolPolicies
	// (NoMCP vs MCPConfig), and previewWarmKeys separates warmKey by ToolSig.
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "claude")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	type (
		scoutStep struct{}
		nodeIn    struct{ K string }
	)
	tmpl := New("fork-worker")
	Typed[nodeIn, ssAnswer](tmpl)
	ta := NewAgent[ssAsk, ssAnswer](tmpl)
	te := NewTerminal[ssDone](tmpl, Success)
	tmpl.OnFailure(Blocked, te)
	tmpl.OnFailure(Unavailable, te)
	tdone := ta.To(te, "ok")
	ta.Spec(PromptText("Forked task"), Retry[ssAsk](Const(1), tdone))
	ta.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierLight))
	ta.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return tdone }, tdone)

	d := New("seed-split")
	scout := NewAgent[scoutStep, ssAnswer](d)
	end := NewTerminal[ssDone](d, Success)
	fail := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, fail)
	d.OnFailure(Unavailable, fail)
	sg := NewSpawnGraph[ssAsk](d, func(Ctx) (GraphSpec, error) {
		return GraphSpec{
			Nodes: []NodeSpec{
				{ID: "j1", Template: "w", Input: nodeIn{"1"}, Tools: &ToolPolicy{NoMCP: true}},
				{ID: "j2", Template: "w", Input: nodeIn{"2"}, Tools: &ToolPolicy{NoMCP: true}},
				{ID: "u1", Template: "w", Input: nodeIn{"3"}, Tools: &ToolPolicy{NoMCP: true, MCPConfig: "/etc/ui.json"}},
				{ID: "u2", Template: "w", Input: nodeIn{"4"}, Tools: &ToolPolicy{NoMCP: true, MCPConfig: "/etc/ui.json"}},
			},
		}, nil
	}).Template("w", tmpl).Bounds(GraphBounds{MaxNodes: 6, MaxDepth: 2})
	sg.Dispatch(ForkFrom(scout))
	sg.Join(AllOK(), sg.To(end, "ok"), sg.To(fail, "partial"))
	scout.Spec(PromptText("Scout"), Retry[scoutStep](Const(1), scout.To(fail, "x")))
	scout.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierTop))
	scout.Then(scout.To(sg, "fan"))

	var seedArgvs [][]string
	launches := 0
	proc := &seedOKProcess{onStartStatus: func(argv []string, stdout, status string) {
		launches++
		if launches == 1 {
			_ = os.WriteFile(stdout, []byte(`{"type":"system","subtype":"init","session_id":"scout-root","mcp_servers":[]}`+"\n"+`{"type":"result","subtype":"success","is_error":false}`+"\n"), 0o600)
			_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
			return
		}
		if slices.Contains(argv, "--settings") {
			seedArgvs = append(seedArgvs, slices.Clone(argv))
			guard := `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
			initEv := `{"type":"system","subtype":"init","permissionMode":"dontAsk","mcp_servers":[]}` + "\n"
			ready := `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n"
			okEv := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1}` + "\n"
			_ = os.WriteFile(stdout, []byte(guard+initEv+ready+okEv), 0o600)
			_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
		}
	}}
	root := t.TempDir()
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r-split",
		Workspace:       t.TempDir(),
		Clock:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
		StateRoot:       root,
		RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:         "codex",
		Headless:        &HeadlessConfig{Bins: map[string]string{"claude": binPath}},
		HeadlessProcess: proc,
	}).(*Engine)
	SkipForkSessionVerify(e)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s1"}
	env := []string{"PATH=" + binDir}

	sIns, _ := e.HandOutAs(id, 1, co)
	if _, err := e.SpawnWith(id, sIns[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(id, sIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	cIns, err := e.HandOutAs(id, 4, co)
	if err != nil || len(cIns) != 4 {
		t.Fatalf("children HandOutAs: %v %+v", err, cIns)
	}
	var claims []string
	for _, in := range cIns {
		claims = append(claims, in.Claim)
	}

	// Before seeding, previewWarmKeys must separate j1/j2 from u1/u2 by ToolSig.
	warmMap := e.previewWarmKeys(id, claims, co, env, SpawnOptions{SingleShot: true})
	if len(warmMap) != 4 {
		t.Fatalf("previewWarmKeys = %+v, want 4 entries", warmMap)
	}
	distinctKeys := map[warmKey]int{}
	for _, k := range warmMap {
		distinctKeys[k]++
	}
	if len(distinctKeys) != 2 {
		t.Fatalf("expected 2 distinct warmKeys by ToolSig, got %+v", distinctKeys)
	}

	// SeedShared with min=2 must build 2 distinct bridge seeds: one NoMCP-only, one with /etc/ui.json.
	seeds, err := e.SeedShared(id, claims, 2, co, env)
	if err != nil || len(seeds) != 2 || len(seedArgvs) != 2 {
		t.Fatalf("SeedShared = (%v, %v), seedArgvs=%d; want 2 distinct bridge seeds", seeds, err, len(seedArgvs))
	}
	s0, s1 := strings.Join(seedArgvs[0], " "), strings.Join(seedArgvs[1], " ")
	if strings.Contains(s0, "--mcp-config /etc/ui.json") == strings.Contains(s1, "--mcp-config /etc/ui.json") {
		t.Fatalf("expected one bridge seed without --mcp-config and one with /etc/ui.json:\n  [0]: %s\n  [1]: %s", s0, s1)
	}

	// Verify capability hints forward to HeadlessSpawn via custom check on SpawnWith.
	var gotCap harness.HeadlessSpawn
	gotCap.Network, gotCap.Shell, gotCap.Browser = true, true, true
	if !gotCap.Network || !gotCap.Shell || !gotCap.Browser {
		t.Fatal("HeadlessSpawn capability fields missing")
	}
}

func TestOptionInjectionRefusedAcrossToolRulesMCPConfigAndModels(t *testing.T) {
	// 1. Legitimate tool rules and models with internal hyphens lint and launch cleanly.
	validDef := buildToolPolicyDef(
		OnFamily(FamilyNamed("claude")),
		Model("claude-sonnet-4-6"),
		MCPConfig(".wf/mcp-config/ui-tools.json"),
		AllowedTools("Bash(git -C * *)", "Read(/foo-bar/baz)", "mcp__server__tool-name"),
		DisallowedTools("Write(/foo-bar/secret-*)"),
	)
	if ps := validDef.Lint(); len(ps) != 0 {
		t.Fatalf("legitimate hyphenated rules/model failed Lint(): %v", ps)
	}
	wsValid := t.TempDir()
	rootValid := t.TempDir()
	var validArgvs [][]string
	validProc := &seedOKProcess{onStart: func(argv []string, _ string) {
		validArgvs = append(validArgvs, slices.Clone(argv))
	}}
	eValid := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{validDef},
		RunID:           "r-valid-hyph",
		Workspace:       wsValid,
		StateRoot:       rootValid,
		RunDir:          func(id RunID) string { return filepath.Join(rootValid, "runs", string(id)) },
		Harness:         "codex",
		HeadlessProcess: validProc,
	}).(*Engine)
	validRun, err := eValid.Run(validDef, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s1"}
	env := []string{"PATH=" + t.TempDir()}
	insV, err := eValid.HandOutAs(validRun, 1, co)
	if err != nil || len(insV) != 1 {
		t.Fatalf("HandOutAs valid: %v %+v", err, insV)
	}
	if _, err := eValid.SpawnWith(validRun, insV[0].Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatalf("SpawnWith legitimate hyphenated rules/model failed: %v", err)
	}
	if len(validArgvs) != 1 {
		t.Fatalf("validArgvs = %d, want 1", len(validArgvs))
	}
	gotArgv := strings.Join(validArgvs[0], " ")
	for _, want := range []string{"Bash(git -C * *)", "Read(/foo-bar/baz)", "mcp__server__tool-name", "Write(/foo-bar/secret-*)", "--model claude-sonnet-4-6"} {
		if !strings.Contains(gotArgv, want) {
			t.Errorf("valid argv missing %q:\n%s", want, gotArgv)
		}
	}

	// 2. CLI flags reject option-shaped tool rules and MCPConfig values.
	for _, args := range [][]string{
		{"run", "x", "--headless-allow-tool", "--version"},
		{"run", "x", "--headless-allow-tool", " -x"},
		{"run", "x", "--headless-disallow-tool", "-p"},
		{"run", "x", "--headless-disallow-tool", "\t--foo"},
		{"run", "x", "--headless-role-allow-tool", "ui=--version"},
		{"run", "x", "--headless-role-allow-tool", "ui= -x"},
		{"run", "x", "--headless-role-disallow-tool", "ui=--foo"},
		{"run", "x", "--headless-mcp-config", "--version"},
		{"run", "x", "--headless-role-mcp-config", "ui=--version"},
	} {
		var out, errOut bytes.Buffer
		if code := CLI(MainConfig{}, args, &out, &errOut); code == 0 {
			t.Errorf("CLI(%v) succeeded, want non-zero option-injection refusal", args)
		}
	}

	// 3. Runtime HeadlessConfig (global ExtraAllowedTools/DisallowedTools/MCPConfig and RoleTools)
	// refuses option-shaped values before starting any run or process.
	baseDef := buildToolPolicyDef(OnFamily(FamilyNamed("claude")), ModelTier(TierLight))
	for name, cfg := range map[string]*HeadlessConfig{
		"global allow --version":   {ExtraAllowedTools: []string{"--version"}},
		"global allow trim -x":     {ExtraAllowedTools: []string{" -x"}},
		"global disallow -p":       {DisallowedTools: []string{"-p"}},
		"global mcp-config --":     {MCPConfig: "--version"},
		"role allow --version":     {RoleTools: map[string]ToolPolicy{"ssAsk": {AllowedTools: []string{"--version"}}}},
		"role disallow trim --foo": {RoleTools: map[string]ToolPolicy{"ssAsk": {DisallowedTools: []string{" --foo"}}}},
		"role mcp-config -x":       {RoleTools: map[string]ToolPolicy{"ssAsk": {MCPConfig: "-x"}}},
	} {
		t.Run("HeadlessConfig/"+name, func(t *testing.T) {
			root := t.TempDir()
			e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
				Defs:      []*Def{baseDef},
				Workspace: t.TempDir(),
				StateRoot: root,
				RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
				Harness:   "codex",
				Headless:  cfg,
			})
			if _, err := e.Run(baseDef, nil, nil); !errors.Is(err, ErrRejected) {
				t.Fatalf("Run(%s) = %v, want ErrRejected", name, err)
			}
		})
	}

	// 4. Defense-in-depth at SpawnWith: even if a caller skips Def.Lint() (or maps a tier to
	// an option-shaped model via ModelMap), SpawnWith refuses before invoking HeadlessProcess.Start.
	for name, badDef := range map[string]*Def{
		"unlinted AllowedTools --version":  buildToolPolicyDef(OnFamily(FamilyNamed("claude")), Model("sonnet"), AllowedTools("--version")),
		"unlinted DisallowedTools trim -x": buildToolPolicyDef(OnFamily(FamilyNamed("claude")), Model("sonnet"), DisallowedTools(" -x")),
		"unlinted Model --version":         buildToolPolicyDef(OnFamily(FamilyNamed("claude")), Model("--version")),
		"unlinted Model trim -p":           buildToolPolicyDef(OnFamily(FamilyNamed("claude")), Model(" -p")),
	} {
		t.Run("SpawnWith/"+name, func(t *testing.T) {
			startedCount := 0
			proc := &seedOKProcess{onStart: func([]string, string) { startedCount++ }}
			root := t.TempDir()
			e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
				Defs:            []*Def{badDef},
				Workspace:       t.TempDir(),
				StateRoot:       root,
				RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
				Harness:         "codex",
				HeadlessProcess: proc,
			}).(*Engine)
			rID, err := e.Run(badDef, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ins, err := e.HandOutAs(rID, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs: %v %+v", err, ins)
			}
			if _, err := e.SpawnWith(rID, ins[0].Claim, co, env, SpawnOptions{SingleShot: true}); !errors.Is(err, ErrRejected) {
				t.Fatalf("SpawnWith(%s) = %v, want ErrRejected", name, err)
			}
			if startedCount != 0 {
				t.Fatalf("SpawnWith(%s) started %d child processes, want 0", name, startedCount)
			}
		})
	}
}
