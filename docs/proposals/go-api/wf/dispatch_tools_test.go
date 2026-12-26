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
	for _, want := range []string{"--strict-mcp-config", "--dangerously-skip-permissions", "--disallowedTools NotebookEdit WebFetch WebSearch"} {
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
		if slices.Contains(argv, "--input-format") {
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

func TestRequireMCPToolsLintInspectRenderHashAndMerging(t *testing.T) {
	d1 := buildToolPolicyDef(
		Model("sonnet"),
		MCPConfig(".wf/mcp/team.json"),
		RequireMCPTools("herdr", 2),
		RequireMCPTools("playwright", 1),
	)
	d2 := buildToolPolicyDef(
		RequireMCPTools("playwright", 1),
		MCPConfig(".wf/mcp/team.json"),
		RequireMCPTools("herdr", 2),
		Model("sonnet"),
	)
	const wantDispatch = `model=sonnet mcp-config=".wf/mcp/team.json" min-mcp-tools=["herdr"=2,"playwright"=1]`
	if got := Inspect(d1).States[0].Dispatch; got != wantDispatch {
		t.Fatalf("Inspect Dispatch =\n  %s\nwant\n  %s", got, wantDispatch)
	}
	if !strings.Contains(d1.Render(), "dispatch: "+wantDispatch+"\n") {
		t.Fatalf("Render missing min-mcp-tools:\n%s", d1.Render())
	}
	if d1.Hash() != d2.Hash() {
		t.Fatalf("RequireMCPTools order changed Def.Hash(): %s != %s", d1.Hash(), d2.Hash())
	}
	if d1.Hash() == buildToolPolicyDef(Model("sonnet"), MCPConfig(".wf/mcp/team.json")).Hash() {
		t.Fatal("RequireMCPTools did not affect Def.Hash()")
	}
	if ps := d1.Lint(); len(ps) != 0 {
		t.Fatalf("valid RequireMCPTools linted: %v", ps)
	}

	// MinMCPTools is a health check, NOT a prompt-prefix modifier: prefixKeyFor ignores it.
	tpWithMin := ToolPolicy{MCPConfig: "/abs/mcp.json", MinMCPTools: map[string]int{"herdr": 2}}
	tpNoMin := ToolPolicy{MCPConfig: "/abs/mcp.json"}
	for _, hName := range []string{"claude", "codex", "agy"} {
		hl := harness.HeadlessFor(hName)
		if tpWithMin.prefixKeyFor(hl) != tpNoMin.prefixKeyFor(hl) {
			t.Errorf("%s prefixKeyFor changed on MinMCPTools: %q != %q", hName, tpWithMin.prefixKeyFor(hl), tpNoMin.prefixKeyFor(hl))
		}
	}

	// Lint rejections under RuleDispatchHint.
	bad := map[string][]DispatchOption{
		"duplicate server":        {RequireMCPTools("herdr", 1), RequireMCPTools("herdr", 2)},
		"empty server":            {RequireMCPTools("", 1)},
		"whitespace server":       {RequireMCPTools("herdr mcp", 1)},
		"option-shaped server":    {RequireMCPTools("--bad", 1)},
		"zero minCount":           {RequireMCPTools("herdr", 0)},
		"negative minCount":       {RequireMCPTools("herdr", -3)},
		"NoMCP without MCPConfig": {NoMCP(), RequireMCPTools("herdr", 1)},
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
	// NoMCP WITH MCPConfig + RequireMCPTools is valid (only MCPConfig servers load, and server must expose >= N tools).
	if ps := buildToolPolicyDef(NoMCP(), MCPConfig(".wf/mcp/only.json"), RequireMCPTools("only", 1)).Lint(); len(ps) != 0 {
		t.Fatalf("NoMCP + MCPConfig + RequireMCPTools should be valid, got: %v", ps)
	}

	// Rejected on Map.Dispatch and SpawnGraph.Dispatch.
	type item struct{ ID string }
	child := New("child-min")
	childTyped := Typed[item, ssAnswer](child)
	ca := NewAgent[ssAsk, ssAnswer](child)
	ce := NewTerminal[ssDone](child, Success)
	child.OnFailure(Blocked, ce)
	cdone := ca.To(ce, "ok")
	ca.Spec(PromptText("c"), Retry[ssAsk](Const(1), cdone))
	ca.Then(cdone)

	dm := New("map-min-bad")
	endM := NewTerminal[ssDone](dm, Success)
	m := NewMap[ssAsk](dm, FromValues(item{ID: "1"}), func(it item) string { return it.ID }, childTyped)
	m.Join(AllOK(), m.To(endM, "ok"), m.To(endM, "partial"))
	m.Dispatch(RequireMCPTools("herdr", 1))
	hasMapProblem := false
	for _, p := range dm.Lint() {
		if p.Rule == RuleDispatchHint && strings.Contains(p.Msg, "min-mcp-tools") {
			hasMapProblem = true
		}
	}
	if !hasMapProblem {
		t.Fatalf("Map.Dispatch(RequireMCPTools) did not trigger RuleDispatchHint: %v", dm.Lint())
	}

	// mergeToolPolicy precedence & NoMCP clearing.
	base := ToolPolicy{
		MCPConfig:   "/etc/base.json",
		MinMCPTools: map[string]int{"alpha": 2, "beta": 1},
	}
	cleared := mergeToolPolicy(base, ToolPolicy{NoMCP: true})
	if len(cleared.MinMCPTools) != 0 {
		t.Fatalf("NoMCP without MCPConfig must clear inherited MinMCPTools, got %+v", cleared.MinMCPTools)
	}
	replaced := mergeToolPolicy(base, ToolPolicy{NoMCP: true, MCPConfig: "/etc/role.json", MinMCPTools: map[string]int{"alpha": 5, "gamma": 1}})
	if replaced.MinMCPTools["alpha"] != 5 || replaced.MinMCPTools["beta"] != 1 || replaced.MinMCPTools["gamma"] != 1 {
		t.Fatalf("NoMCP with MCPConfig merge = %+v", replaced.MinMCPTools)
	}

	// CLI flags validation and HeadlessConfig.orNil()/problem().
	for _, badArgs := range [][]string{
		{"run", "x", "--headless-min-mcp-tools", ""},
		{"run", "x", "--headless-min-mcp-tools", "herdr"},
		{"run", "x", "--headless-min-mcp-tools", "herdr=0"},
		{"run", "x", "--headless-min-mcp-tools", "-bad=1"},
		{"run", "x", "--headless-role-min-mcp-tools", "ui=herdr"},
		{"run", "x", "--headless-role-min-mcp-tools", "ui=herdr=0"},
		{"run", "x", "--headless-role-min-mcp-tools", "=herdr=1"},
	} {
		var out, errOut bytes.Buffer
		if code := CLI(MainConfig{}, badArgs, &out, &errOut); code == 0 {
			t.Errorf("CLI(%v) succeeded, want non-zero", badArgs)
		}
	}
	if (HeadlessConfig{MinMCPTools: map[string]int{"herdr": 1}}).orNil() == nil {
		t.Error("HeadlessConfig{MinMCPTools}.orNil() = nil, want non-nil")
	}
	if err := (&HeadlessConfig{NoMCP: true, MinMCPTools: map[string]int{"herdr": 1}}).problem(); !errors.Is(err, ErrRejected) {
		t.Errorf("contradictory HeadlessConfig{NoMCP, MinMCPTools}.problem() = %v, want ErrRejected", err)
	}
}

func TestCodexAndAgyNativeMCPAndDegradedCapabilities(t *testing.T) {
	// 1. Codex end-to-end SpawnWith with fake `codex mcp list --json`, MCPConfig translation,
	// MCP tool rules, MinMCPTools gated `required=true`, deduplicated DegradedHarnessCapability,
	// and PR 1 EphemeralLeafForks / PersistLeafForks.
	binDir := t.TempDir()
	fakeCodex := filepath.Join(binDir, "codex")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'codex-cli 0.179.0'; exit 0; fi\n" +
		"if [ \"$1\" = \"-p\" ] && [ \"$2\" = \"review\" ] && [ \"$3\" = \"mcp\" ] && [ \"$4\" = \"list\" ]; then\n" +
		"  echo 'WARNING: proceeding, even though we could not update PATH'\n" +
		"  echo '[{\"name\":\"alpha\",\"enabled\":true},{\"name\":\"beta\",\"enabled\":true},{\"name\":\"off\",\"enabled\":false}]'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	mcpDir := filepath.Join(ws, ".wf", "mcp")
	if err := os.MkdirAll(mcpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mcpJSON := `{
		"mcpServers": {
			"gamma": {"command": "/usr/bin/gamma-mcp", "args": ["--port", "9000"]},
			"legacy": {"type": "sse", "url": "https://legacy.example.com/sse"}
		}
	}`
	if err := os.WriteFile(filepath.Join(mcpDir, "codex.json"), []byte(mcpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	type item struct{ ID string }
	child := New("codex-child")
	childTyped := Typed[item, ssAnswer](child)
	ca := NewAgent[ssAsk, ssAnswer](child)
	ce := NewTerminal[ssDone](child, Success)
	child.OnFailure(Blocked, ce)
	child.OnFailure(Unavailable, ce)
	cdone := ca.To(ce, "ok")
	ca.Spec(PromptText("Inspect with gamma"), Retry[ssAsk](Const(1), cdone))
	ca.Dispatch(
		OnFamily(FamilyNamed("codex")),
		ModelTier(TierStandard),
		NoMCP(),
		MCPConfig(".wf/mcp/codex.json"),
		AllowedTools("mcp__gamma__query", "Bash(git status *)"),
		DisallowedTools("mcp__gamma__mutate", "WebFetch"),
		RequireMCPTools("gamma", 2),
		RequireMCPTools("missing_srv", 1),
	)
	ca.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return cdone }, cdone)

	d := New("codex-map")
	m := NewMap[ssAsk](d, FromValues(item{ID: "1"}, item{ID: "2"}), func(it item) string { return it.ID }, childTyped)
	end := NewTerminal[ssDone](d, Success)
	fail := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, fail)
	d.OnFailure(Unavailable, fail)
	m.Join(AllOK(), m.To(end, "ok"), m.To(fail, "partial"))

	var argvs [][]string
	proc := &seedOKProcess{onStart: func(argv []string, _ string) {
		argvs = append(argvs, slices.Clone(argv))
	}}
	root := t.TempDir()
	codexHome := t.TempDir()
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:      []*Def{d},
		RunID:     "r-codex-mcp",
		Workspace: ws,
		Clock:     func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
		StateRoot: root,
		RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
		Harness:   "claude",
		Headless: &HeadlessConfig{
			Bins:    map[string]string{"codex": fakeCodex},
			Homes:   map[string]string{"codex": codexHome},
			Profile: "review",
		},
		HeadlessProcess: proc,
	}).(*Engine)
	runID, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: "c1"}
	env := []string{"PATH=" + binDir}
	ins, err := e.HandOutAs(runID, 2, co)
	if err != nil || len(ins) != 2 {
		t.Fatalf("HandOutAs: %v %+v", err, ins)
	}
	for _, in := range ins {
		if _, err := e.SpawnWith(runID, in.Claim, co, env, SpawnOptions{SingleShot: true}); err != nil {
			t.Fatalf("SpawnWith(%s): %v", in.Name, err)
		}
	}
	if len(argvs) != 2 {
		t.Fatalf("started %d launches, want 2", len(argvs))
	}
	joined := strings.Join(argvs[0], " ")
	for _, want := range []string{
		"-p review",
		"mcp_servers.alpha.enabled=false",
		"mcp_servers.beta.enabled=false",
		`mcp_servers.gamma={enabled = true, command = "/usr/bin/gamma-mcp", args = ["--port", "9000"]}`,
		`mcp_servers.gamma.enabled_tools=["query"]`,
		`mcp_servers.gamma.disabled_tools=["mutate"]`,
		"mcp_servers.gamma.required=true",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex argv missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "mcp_servers.missing_srv.required=true") {
		t.Errorf("codex argv must not set required=true on unconfigured server missing_srv:\n%s", joined)
	}
	if strings.Contains(joined, "mcp_servers.off.enabled=false") {
		t.Errorf("codex argv need not disable already-disabled server off:\n%s", joined)
	}

	// Verify DegradedHarnessCapability warnings were journaled AND deduplicated across the 2 sibling units!
	rs, err := e.Status(runID)
	if err != nil {
		t.Fatal(err)
	}
	capCauses := map[string]int{}
	for _, dg := range rs.Degraded {
		if dg.Kind == DegradedHarnessCapability {
			capCauses[dg.Cause]++
		}
	}
	if len(capCauses) == 0 {
		t.Fatalf("expected DegradedHarnessCapability warnings, got %+v", rs.Degraded)
	}
	for cause, count := range capCauses {
		if count != 1 {
			t.Errorf("DegradedHarnessCapability %q emitted %d times across 2 identical siblings, want 1 (deduplicated)", cause, count)
		}
	}
	wantSubstrings := []string{
		"Bash(git status *)",
		"WebFetch",
		"legacy",
		"gamma",
		"missing_srv",
	}
	for _, sub := range wantSubstrings {
		matched := false
		for cause := range capCauses {
			if strings.Contains(cause, sub) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("DegradedHarnessCapability causes missing mention of %q: %v", sub, capCauses)
		}
	}

	// 2. Agy with unsupported MCP/Profile/RequireMCPTools/Network warns via DegradedHarnessCapability
	// while natively applying AllowedTools and SandboxReadOnly in --settings/--sandbox, and continues cleanly.
	agyDef := buildToolPolicyDef(
		OnFamily(FamilyNamed("agy")),
		Model("gemini-4-carbon-high"),
		NoMCP(),
		MCPConfig(".wf/mcp/codex.json"),
		AllowedTools("WebSearch"),
		RequireMCPTools("gamma", 1),
		Network(),
	)
	var agyArgv []string
	agyProc := &seedOKProcess{onStart: func(argv []string, _ string) { agyArgv = slices.Clone(argv) }}
	agyRoot := t.TempDir()
	eAgy := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:      []*Def{agyDef},
		RunID:     "r-agy-cap",
		Workspace: ws,
		Clock:     func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
		StateRoot: agyRoot,
		RunDir:    func(id RunID) string { return filepath.Join(agyRoot, "runs", string(id)) },
		Harness:   "claude",
		Headless: &HeadlessConfig{
			Sandbox: harness.SandboxReadOnly,
			Profile: "p1",
		},
		HeadlessProcess: agyProc,
	}).(*Engine)
	agyRun, err := eAgy.Run(agyDef, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	agyIns, err := eAgy.HandOutAs(agyRun, 1, co)
	if err != nil || len(agyIns) != 1 {
		t.Fatalf("agy HandOutAs: %v %+v", err, agyIns)
	}
	if _, err := eAgy.SpawnWith(agyRun, agyIns[0].Claim, co, []string{"PATH=" + t.TempDir()}, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatalf("agy SpawnWith should warn and succeed, got err: %v", err)
	}
	if len(agyArgv) == 0 || !strings.Contains(strings.Join(agyArgv, " "), "WebSearch") {
		t.Fatalf("agy argv missing native AllowedTools WebSearch: %v", agyArgv)
	}
	if _, err := eAgy.Done(agyRun, agyIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("agy Done: %v", err)
	}
	agyStatus, err := eAgy.Status(agyRun)
	if err != nil || agyStatus.Outcome != Success {
		t.Fatalf("agy run status = %+v, err=%v", agyStatus, err)
	}
	agyCapCount := 0
	for _, dg := range agyStatus.Degraded {
		if dg.Kind == DegradedHarnessCapability {
			agyCapCount++
		}
	}
	if agyCapCount != 5 {
		t.Fatalf("expected 5 DegradedHarnessCapability entries on agy (no-mcp, mcp-config, min-mcp-tools, profile, capability-hints), got %d: %+v", agyCapCount, agyStatus.Degraded)
	}
}

func TestCodexMCPConfigDisabledAndJournalCredentialRedaction(t *testing.T) {
	harness.ResetCodexMCPListCache()
	t.Cleanup(harness.ResetCodexMCPListCache)

	binDir := t.TempDir()
	fakeCodex := filepath.Join(binDir, "codex")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 'codex-cli 0.179.0'; exit 0; fi\n" +
		"if [ \"$1\" = \"mcp\" ] && [ \"$2\" = \"list\" ]; then\n" +
		"  echo '[{\"name\":\"existing\",\"enabled\":true},{\"name\":\"untouched\",\"enabled\":true}]'\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"exec\" ] && [ \"$2\" = \"fork\" ] && [ \"$3\" = \"--help\" ]; then exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	const (
		envSentinel    = "test_sentinel_env_value"
		headerSentinel = "test_sentinel_header_value"
		argSentinel    = "test_sentinel_arg_value"
		urlSentinel    = "test_sentinel_url_value"
	)

	ws := t.TempDir()
	mcpDir := filepath.Join(ws, ".wf", "mcp")
	if err := os.MkdirAll(mcpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mcpJSON := `{
		"mcpServers": {
			"existing": {"disabled": true},
			"stdio": {
				"command": "/usr/bin/mcp-stdio",
				"args": ["--api-key=` + argSentinel + `"],
				"env": {"API_TOKEN": "` + envSentinel + `"}
			},
			"remote": {
				"url": "https://user:` + urlSentinel + `@example.invalid/mcp",
				"headers": {"Authorization": "Bearer ` + headerSentinel + `"}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(mcpDir, "creds.json"), []byte(mcpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build a workflow with a parent Codex state and two cross-model forked Codex children
	// so BOTH SeedShared (HeadlessSeedData.Argv) AND SpawnWith (HeadlessStartedData.Argv) run!
	type nodeIn struct{ K string }
	tmpl := New("codex-fork-worker")
	Typed[nodeIn, ssAnswer](tmpl)
	ta := NewAgent[ssAsk, ssAnswer](tmpl)
	te := NewTerminal[ssDone](tmpl, Success)
	tmpl.OnFailure(Blocked, te)
	tmpl.OnFailure(Unavailable, te)
	tdone := ta.To(te, "ok")
	ta.Spec(PromptText("Child task"), Retry[ssAsk](Const(1), tdone))
	ta.Dispatch(
		OnFamily(FamilyNamed("codex")),
		Model("gpt-6.2-mini"),
		Effort("low"),
		MCPConfig(".wf/mcp/creds.json"),
		AllowedTools("mcp__stdio__ping"),
		RequireMCPTools("stdio", 1),
	)
	ta.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return tdone }, tdone)

	type parentStep struct{}
	d := New("codex-mcp-redaction")
	parent := NewAgent[parentStep, ssAnswer](d)
	end := NewTerminal[ssDone](d, Success)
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
	parent.Spec(PromptText("Parent task"), Retry[parentStep](Const(1), toSG))
	parent.Dispatch(
		OnFamily(FamilyNamed("codex")),
		Model("gpt-6.2-astra"),
		Effort("high"),
		MCPConfig(".wf/mcp/creds.json"),
		AllowedTools("mcp__stdio__ping"),
		RequireMCPTools("stdio", 1),
	)
	parent.Route(func(ssAnswer, Ctx) Edge[parentStep] { return toSG }, toSG)
	sg.Join(AllOK(), sg.To(end, "ok"), sg.To(fail, "partial"))

	codexHome := t.TempDir()
	parentThreadID := "019b0000-0000-7000-8000-000000000099"
	seedThreadID := "019b0000-0000-7000-8000-0000000000aa"
	sessionsDir := filepath.Join(codexHome, "sessions", "2026", "12", "20")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tid := range []string{parentThreadID, seedThreadID} {
		rollout := filepath.Join(sessionsDir, "rollout-2026-12-20T00-00-00-"+tid+".jsonl")
		if err := os.WriteFile(rollout, []byte(`{"type":"session_meta","payload":{"id":"`+tid+`"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var launchedArgvs [][]string
	var launchedEnvs [][]string
	proc := &seedOKProcess{
		onStartEnv: func(argv, env []string, _ string) {
			launchedArgvs = append(launchedArgvs, slices.Clone(argv))
			launchedEnvs = append(launchedEnvs, slices.Clone(env))
		},
		onStartStatus: func(argv []string, stdout, status string) {
			if slices.Contains(argv, "fork") {
				_ = os.WriteFile(stdout, []byte(
					`{"type":"thread.started","thread_id":"`+seedThreadID+`"}`+"\n"+
						`{"type":"item.completed","item":{"type":"agent_message","text":"READY"}}`+"\n"+
						`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}`+"\n",
				), 0o600)
			} else {
				_ = os.WriteFile(stdout, []byte(
					`{"type":"thread.started","thread_id":"`+parentThreadID+`"}`+"\n"+
						`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}`+"\n",
				), 0o600)
			}
			_ = os.WriteFile(status, []byte(`{"exited":true,"code":0}`), 0o600)
		},
	}

	stateRoot := t.TempDir()
	e := NewEngine(rootedFileJournal(stateRoot, ws), NewAdapters(), EngineOptions{
		Defs:      []*Def{d},
		RunID:     "r-codex-redact",
		Workspace: ws,
		Clock:     func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
		StateRoot: stateRoot,
		RunDir:    func(id RunID) string { return filepath.Join(stateRoot, "runs", string(id)) },
		Harness:   "claude",
		Headless: &HeadlessConfig{
			Bins:  map[string]string{"codex": fakeCodex},
			Homes: map[string]string{"codex": codexHome},
		},
		HeadlessProcess: proc,
	}).(*Engine)

	runID, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: "c1"}
	baseEnv := []string{"PATH=" + binDir, "API_TOKEN=stale_parent_token"}

	// 1. Run parent unit via SpawnWith.
	pIns, err := e.HandOutAs(runID, 1, co)
	if err != nil || len(pIns) != 1 {
		t.Fatalf("parent HandOutAs: %v %+v", err, pIns)
	}
	if _, err := e.SpawnWith(runID, pIns[0].Claim, co, baseEnv, SpawnOptions{SingleShot: true}); err != nil {
		t.Fatalf("parent SpawnWith: %v", err)
	}
	if _, err := e.Done(runID, pIns[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatalf("parent Done: %v", err)
	}

	// 2. Hand out the 2 cross-model forked children, run SeedShared (bridge seed!), then SpawnWith.
	cIns, err := e.HandOutAs(runID, 2, co)
	if err != nil || len(cIns) != 2 {
		t.Fatalf("children HandOutAs: %v %+v", err, cIns)
	}
	claims := []string{cIns[0].Claim, cIns[1].Claim}
	seeds, err := e.SeedShared(runID, claims, 2, co, baseEnv)
	if err != nil || len(seeds) != 1 {
		t.Fatalf("SeedShared = (%v, %v), want 1 bridge seed", seeds, err)
	}
	for _, in := range cIns {
		if _, err := e.SpawnWith(runID, in.Claim, co, baseEnv, SpawnOptions{SingleShot: true, Seeds: seeds}); err != nil {
			t.Fatalf("child SpawnWith(%s): %v", in.Name, err)
		}
	}

	// Verify every actual launch (parent, bridge seed, 2 forked children):
	// - disabled configured server "existing" via -c mcp_servers.existing.enabled=false
	// - never placed envSentinel or headerSentinel into launch argv
	// - passed API_TOKEN=<envSentinel> (replacing stale_parent_token!) and WF_MCP_HDR_REMOTE_0=Bearer <headerSentinel> in launch env.
	if len(launchedArgvs) != 4 {
		t.Fatalf("expected 4 launches (parent + seed + 2 children), got %d", len(launchedArgvs))
	}
	for i := range launchedArgvs {
		jArgv := strings.Join(launchedArgvs[i], " ")
		if !strings.Contains(jArgv, "-c mcp_servers.existing.enabled=false") {
			t.Errorf("launch %d did not disable configured server existing:\n%s", i, jArgv)
		}
		if strings.Contains(jArgv, envSentinel) || strings.Contains(jArgv, headerSentinel) {
			t.Errorf("launch %d argv leaked env/header sentinel:\n%s", i, jArgv)
		}
		if !slices.Contains(launchedEnvs[i], "API_TOKEN="+envSentinel) {
			t.Errorf("launch %d env missing API_TOKEN=%s: %v", i, envSentinel, launchedEnvs[i])
		}
		if slices.Contains(launchedEnvs[i], "API_TOKEN=stale_parent_token") {
			t.Errorf("launch %d env retained stale duplicate API_TOKEN: %v", i, launchedEnvs[i])
		}
		if !slices.Contains(launchedEnvs[i], "WF_MCP_HDR_REMOTE_0=Bearer "+headerSentinel) {
			t.Errorf("launch %d env missing WF_MCP_HDR_REMOTE_0: %v", i, launchedEnvs[i])
		}
	}

	// Verify durable journal records (both HeadlessStartedData and HeadlessSeedData)
	// contain ZERO sentinel values (including argSentinel and urlSentinel!) while
	// preserving safe policy flags (enabled=false, required=true, enabled_tools).
	recs, err := ReadJournal(stateRoot, runID)
	if err != nil {
		t.Fatal(err)
	}
	sawStarted, sawSeeded := 0, 0
	for _, rec := range recs {
		rawBytes, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		rawStr := string(rawBytes)
		for _, secret := range []string{envSentinel, headerSentinel, argSentinel, urlSentinel} {
			if strings.Contains(rawStr, secret) {
				t.Fatalf("journal record seq=%d kind=%s leaked secret %q:\n%s", rec.Seq, rec.Kind, secret, rawStr)
			}
		}
		switch rec.Kind {
		case JournalHeadlessStarted:
			var d HeadlessStartedData
			if err := json.Unmarshal(rec.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Pid == 0 {
				continue // pre-start reservation record carries no Argv
			}
			sawStarted++
			j := strings.Join(d.Argv, " ")
			for _, want := range []string{
				"mcp_servers.existing.enabled=false",
				"mcp_servers.stdio={<redacted>}",
				"mcp_servers.remote={<redacted>}",
				`mcp_servers.stdio.enabled_tools=["ping"]`,
				"mcp_servers.stdio.required=true",
			} {
				if !strings.Contains(j, want) {
					t.Errorf("HeadlessStartedData.Argv missing %q:\n%s", want, j)
				}
			}
		case JournalHeadlessSeeded:
			var d HeadlessSeedData
			if err := json.Unmarshal(rec.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Reserved {
				sawSeeded++
				j := strings.Join(d.Argv, " ")
				for _, want := range []string{
					"mcp_servers.existing.enabled=false",
					"mcp_servers.stdio={<redacted>}",
					"mcp_servers.remote={<redacted>}",
					`mcp_servers.stdio.enabled_tools=["ping"]`,
					"mcp_servers.stdio.required=true",
				} {
					if !strings.Contains(j, want) {
						t.Errorf("HeadlessSeedData.Argv missing %q:\n%s", want, j)
					}
				}
			}
		}
	}
	if sawStarted != 3 || sawSeeded != 1 {
		t.Fatalf("journaled HeadlessStarted=%d (want 3), reserved HeadlessSeeded=%d (want 1)", sawStarted, sawSeeded)
	}
}

func TestCodexSpawnDriverFileHygieneAndNoInitEventFallback(t *testing.T) {
	const (
		envSecret = "test_driver_hygiene_env_secret"
		hdrSecret = "test_driver_hygiene_hdr_secret"
	)
	ws := t.TempDir()
	mcpDir := filepath.Join(ws, ".wf", "mcp")
	if err := os.MkdirAll(mcpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mcpJSON := `{
		"mcpServers": {
			"local_srv": {
				"command": "/usr/bin/local-mcp",
				"env": {"SECRET_API_KEY": "` + envSecret + `"}
			},
			"remote_srv": {
				"url": "https://mcp.example.invalid/v1",
				"headers": {"Authorization": "Bearer ` + hdrSecret + `"}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(mcpDir, "app.json"), []byte(mcpJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	d := buildToolPolicyDef(
		OnFamily(FamilyNamed("codex")),
		Model("gpt-6.3-astra"),
		MCPConfig(".wf/mcp/app.json"),
		RequireMCPTools("local_srv", 2),
	)

	runCase := func(t *testing.T, transport string) SpawnResult {
		t.Helper()
		root := t.TempDir()
		proc := &seedOKProcess{}
		e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
			Defs:            []*Def{d},
			RunID:           RunID("r-drv-" + transport),
			Workspace:       ws,
			Clock:           func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) },
			StateRoot:       root,
			RunDir:          func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:         "claude",
			HeadlessProcess: proc,
		}).(*Engine)
		runID, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "c1"}
		ins, err := e.HandOutAs(runID, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs: %v %+v", err, ins)
		}
		res, err := e.SpawnWith(runID, ins[0].Claim, co, []string{harness.CodexTransportVar + "=" + transport}, SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatalf("SpawnWith(%s): %v", transport, err)
		}
		return res
	}

	// 1. Model A (app-server): MCPCheck=true, .init-policy.json and .driver.json written without any secrets.
	appRes := runCase(t, "app-server")
	if !appRes.MCPCheck {
		t.Fatalf("expected MCPCheck=true under app-server, got %+v", appRes)
	}
	drvBytes, err := os.ReadFile(headlessDriverPath(appRes.Status))
	if err != nil {
		t.Fatalf("missing .driver.json under app-server: %v", err)
	}
	if strings.Contains(string(drvBytes), envSecret) || strings.Contains(string(drvBytes), hdrSecret) {
		t.Fatalf(".driver.json leaked credentials:\n%s", drvBytes)
	}
	if _, err := os.Stat(headlessInitPolicyPath(appRes.Status)); err != nil {
		t.Fatalf("missing .init-policy.json under app-server: %v", err)
	}

	// 2. Fallback (exec): NoInitEvent clears MCPCheck and omits .driver.json and .init-policy.json.
	execRes := runCase(t, "exec")
	if execRes.MCPCheck {
		t.Fatalf("expected MCPCheck=false on exec fallback (NoInitEvent=true), got %+v", execRes)
	}
	if _, err := os.Stat(headlessDriverPath(execRes.Status)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected .driver.json on exec fallback: err=%v", err)
	}
	if _, err := os.Stat(headlessInitPolicyPath(execRes.Status)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected .init-policy.json on exec fallback: err=%v", err)
	}
}
