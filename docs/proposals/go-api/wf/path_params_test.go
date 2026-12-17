package wf

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPathParamsNormalizeAndResolve(t *testing.T) {
	workspace, state, outside := t.TempDir(), t.TempDir(), t.TempDir()
	runDir := filepath.Join(state, "runs/r")
	d := New("paths")
	for _, name := range []string{"workspace", "run", "external", "relative", "root"} {
		d.Param(name).Path(WorkspaceRelative)
	}
	d.Param("runRelative").Path(RunRelative)
	original := map[string]string{"workspace": filepath.Join(workspace, "config"), "run": filepath.Join(runDir, "input"), "external": filepath.Join(outside, "driver"), "relative": "cfg/input", "root": workspace, "runRelative": "records/input", "ordinary": filepath.Join(state, "opaque")}
	normalized, bases, err := normalizePathParams(d, original, workspace, runDir, state)
	if err != nil {
		t.Fatal(err)
	}
	if normalized["workspace"] != "config" || normalized["run"] != "input" || normalized["root"] != "." || bases["run"] != RunRelative || bases["external"] != externalPathBase {
		t.Fatalf("normalized: %v %v", normalized, bases)
	}
	if normalized["ordinary"] != original["ordinary"] || original["workspace"] != filepath.Join(workspace, "config") {
		t.Fatal("ordinary value or caller map changed")
	}
	forkWorkspace, forkRun := t.TempDir(), t.TempDir()
	c := &cycle{run: "r", e: &Engine{opts: EngineOptions{RunDir: func(RunID) string { return forkRun }}}, st: &runState{started: &RunStartedData{Workspace: forkWorkspace, Params: normalized, ParamPaths: bases}}}
	for name, want := range map[string]string{"workspace": filepath.Join(forkWorkspace, "config"), "run": filepath.Join(forkRun, "input"), "root": forkWorkspace, "external": original["external"], "ordinary": original["ordinary"], "runRelative": filepath.Join(forkRun, "records/input")} {
		if got, err := c.paramValue(name); err != nil || got != want {
			t.Errorf("%s = %q %v, want %q", name, got, err, want)
		}
	}
}

func TestPathParamsRejectInvalidAndSourceState(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	run := filepath.Join(state, "runs/current")
	d := New("paths")
	d.Param("path").Path(WorkspaceRelative)
	for _, value := range []string{"", "../escape", "a/../b", "a//b", filepath.Join(state, "runs/other/file"), state} {
		if _, _, err := normalizePathParams(d, map[string]string{"path": value}, workspace, run, state); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	if _, _, err := normalizePathParams(d, nil, workspace, run, state); err != nil {
		t.Fatalf("missing optional parameter: %v", err)
	}
}

func TestPathParamDeclarationHashAndLint(t *testing.T) {
	makeDef := func(base PathBase) *Def {
		d := New("path-hash")
		p := d.Param("path")
		if base != "" {
			p.Path(base)
		}
		NewTerminal[runPathDone](d, Success)
		return d
	}
	ordinary := makeDef("")
	raw, _ := json.Marshal(Inspect(ordinary))
	if strings.Contains(string(raw), "ParamPaths") {
		t.Fatal("ordinary definition gained path metadata")
	}
	a, b := makeDef(WorkspaceRelative), makeDef(RunRelative)
	if a.Hash() == b.Hash() || a.Hash() == ordinary.Hash() {
		t.Fatal("path declaration missing from hash")
	}
	if !reflect.DeepEqual(Inspect(a).ParamPaths, map[string]PathBase{"path": WorkspaceRelative}) {
		t.Fatal("inspect omitted declarations")
	}
	for _, d := range []*Def{makeDef(PathBase("bad")), func() *Def { d := makeDef(WorkspaceRelative); d.Param("path").Path(RunRelative); return d }()} {
		if len(d.Lint()) == 0 {
			t.Fatal("invalid/conflicting declaration not linted")
		}
	}
}

func TestPathParamSymlinkRefusedByContext(t *testing.T) {
	root, source := t.TempDir(), t.TempDir()
	if err := os.Symlink(source, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	d := New("path-context")
	param := d.Param("input").Path(WorkspaceRelative)
	c := &cycle{st: &runState{started: &RunStartedData{Workspace: root, Params: map[string]string{"input": "escape/file"}, ParamPaths: map[string]PathBase{"input": WorkspaceRelative}}}}
	ctx := &runCtx{c: c, in: &instance{def: d}}
	if got := ctx.Param(param); got != "" || !ctx.blocked {
		t.Fatalf("context followed escape: %q blocked=%v", got, ctx.blocked)
	}
}

func TestPathParamsRunStartPersistsNormalizedMetadata(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	d := New("path-start")
	d.Param("input").Path(WorkspaceRelative)
	NewTerminal[runPathDone](d, Success)
	journal := MemJournal()
	engine := NewEngine(journal, NewAdapters(), EngineOptions{Workspace: workspace, StateRoot: state, RunID: "r", RunDir: func(id RunID) string { return filepath.Join(state, "runs", string(id)) }})
	run, err := engine.Run(d, map[string]string{"input": filepath.Join(workspace, "input"), "plain": "unchanged"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := journal.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	records, err := journal.Records(run)
	if err != nil {
		t.Fatal(err)
	}
	var started RunStartedData
	if err := json.Unmarshal(records[0].Data, &started); err != nil {
		t.Fatal(err)
	}
	if started.Params["input"] != "input" || started.ParamPaths["input"] != WorkspaceRelative || started.Params["plain"] != "unchanged" {
		t.Fatalf("started: %+v", started)
	}
}

func TestPathParamsSuccessorPreservesRecordedBase(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	oldRun, newRun := filepath.Join(state, "runs/old"), filepath.Join(state, "runs/new")
	d := New("successor")
	d.Param("input").Path(WorkspaceRelative)
	previous := &RunStartedData{Workspace: workspace, Params: map[string]string{"input": "records/input"}, ParamPaths: map[string]PathBase{"input": RunRelative}}
	for _, params := range []map[string]string{nil, {"input": "records/input"}, {"input": filepath.Join(oldRun, "records/input")}} {
		values, bases, err := normalizeSuccessorPathParams(d, params, workspace, newRun, state, oldRun, previous)
		if err != nil || values["input"] != "records/input" || bases["input"] != RunRelative {
			t.Fatalf("successor = %v %v %v", values, bases, err)
		}
	}
}

type pathParamSub struct{}
type pathParamMap struct{}

func TestPathParamsCollectChildDeclarations(t *testing.T) {
	for _, kind := range []string{"sub", "map"} {
		t.Run(kind, func(t *testing.T) {
			child := New("path-child")
			child.Param("config").Path(WorkspaceRelative)
			terminal := NewTerminal[runPathDone](child, Success)
			Yield(terminal, func(Ctx) bool { return true })
			parent := New("path-parent")
			typed := Typed[string, bool](child)
			if kind == "sub" {
				NewSub[pathParamSub](parent, typed, func(Ctx) string { return "item" })
			} else {
				NewMap[pathParamMap](parent, FromObservation(Observe[[]string]("test", "items", nil)), func(s string) string { return s }, typed)
			}
			root := t.TempDir()
			values, bases, err := normalizePathParams(parent, map[string]string{"config": filepath.Join(root, "config")}, root, "", "")
			if err != nil || values["config"] != "config" || bases["config"] != WorkspaceRelative {
				t.Fatalf("child path declaration ignored: %v %v %v", values, bases, err)
			}
			parent.Param("config").Path(RunRelative)
			if _, _, err := normalizePathParams(parent, nil, root, root, ""); err == nil {
				t.Fatal("conflicting parent/child bases accepted")
			}
			conflict := false
			for _, problem := range parent.Lint() {
				if strings.Contains(problem.Msg, "conflicting path bases") {
					conflict = true
				}
			}
			if !conflict {
				t.Fatal("lint missed conflicting parent/child bases")
			}
		})
	}
}

func TestPathParamsRelativeStateCandidatesMatchAbsolute(t *testing.T) {
	workspace := t.TempDir()
	state := filepath.Join(workspace, ".state")
	run := filepath.Join(state, "runs/current")
	d := New("equivalent-paths")
	d.Param("input").Path(WorkspaceRelative)
	for _, relative := range []string{".state", ".state/runs/other/input", ".state/runs/current/input", "config"} {
		relValues, relBases, relErr := normalizePathParams(d, map[string]string{"input": relative}, workspace, run, state)
		absValues, absBases, absErr := normalizePathParams(d, map[string]string{"input": filepath.Join(workspace, relative)}, workspace, run, state)
		if (relErr == nil) != (absErr == nil) || !reflect.DeepEqual(relValues, absValues) || !reflect.DeepEqual(relBases, absBases) {
			t.Errorf("%s differs: relative %v %v %v; absolute %v %v %v", relative, relValues, relBases, relErr, absValues, absBases, absErr)
		}
		if relative == ".state/runs/current/input" && (relBases["input"] != RunRelative || relValues["input"] != "input") {
			t.Errorf("own run path not normalized: %v %v", relValues, relBases)
		}
	}
}

type optPathAgent struct{}
type optPathCmd struct{}

func TestOptionalPathParamNormalizeResolveLintAndTemplate(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	run := filepath.Join(state, "runs/current")

	d := New("opt-paths")
	spec := d.Param("spec").OptionalPath(WorkspaceRelative)
	NewTerminal[runPathDone](d, Success)

	// Absent and empty string both normalize cleanly without adding to ParamPaths.
	for _, params := range []map[string]string{nil, {}, {"spec": ""}} {
		vals, bases, err := normalizePathParams(d, params, workspace, run, state)
		if err != nil {
			t.Fatalf("normalizePathParams(%v): %v", params, err)
		}
		if _, ok := bases["spec"]; ok {
			t.Fatalf("empty/absent optional path param recorded in ParamPaths: %v", bases)
		}
		c := &cycle{st: &runState{started: &RunStartedData{Workspace: workspace, Params: vals, ParamPaths: bases}}}
		if got, err := c.paramValue("spec"); err != nil || got != "" {
			t.Fatalf("paramValue(%v) = %q, %v; want empty", params, got, err)
		}
	}

	// Non-empty valid value normalizes and resolves like Path(WorkspaceRelative).
	vals, bases, err := normalizePathParams(d, map[string]string{"spec": filepath.Join(workspace, "docs/spec.md")}, workspace, run, state)
	if err != nil {
		t.Fatalf("normalizePathParams(valid): %v", err)
	}
	if vals["spec"] != "docs/spec.md" || bases["spec"] != WorkspaceRelative {
		t.Fatalf("got vals=%v bases=%v", vals, bases)
	}
	c := &cycle{st: &runState{started: &RunStartedData{Workspace: workspace, Params: vals, ParamPaths: bases}}}
	if got, err := c.paramValue("spec"); err != nil || got != filepath.Join(workspace, "docs/spec.md") {
		t.Fatalf("paramValue(valid) = %q, %v", got, err)
	}

	// Invalid non-empty path is still rejected.
	if _, _, err := normalizePathParams(d, map[string]string{"spec": "../escape"}, workspace, run, state); err == nil {
		t.Fatal("accepted invalid optional path param")
	}

	// Inspect and Hash reflect OptionalPath and differ from required Path.
	req := New("opt-paths")
	req.Param("spec").Path(WorkspaceRelative)
	NewTerminal[runPathDone](req, Success)
	if d.Hash() == req.Hash() {
		t.Fatal("OptionalPath and Path produced the same hash")
	}
	view := Inspect(d)
	if !reflect.DeepEqual(view.OptionalParamPaths, []string{"spec"}) {
		t.Fatalf("OptionalParamPaths = %v, want [spec]", view.OptionalParamPaths)
	}
	reqJSON, _ := json.Marshal(Inspect(req))
	if strings.Contains(string(reqJSON), "OptionalParamPaths") {
		t.Fatal("required Path gained OptionalParamPaths in Inspect JSON")
	}

	// Lint catches invalid and conflicting bases; LintExec accepts optional path param.
	bad := New("bad-opt-path")
	bad.Param("spec").OptionalPath(PathBase("bogus"))
	NewTerminal[runPathDone](bad, Success)
	if len(bad.Lint()) == 0 {
		t.Fatal("invalid OptionalPath base not linted")
	}
	_ = spec

	cmdDef := New("opt-path-exec")
	cmdDef.Param("spec").OptionalPath(WorkspaceRelative)
	cmd := NewCommand[optPathCmd](cmdDef, "echo", "{spec}")
	done := NewTerminal[runPathDone](cmdDef, Success)
	cmd.Then(cmd.To(done, "ok"))
	if ps := cmdDef.LintExec(); len(ps) != 0 {
		t.Fatalf("LintExec rejected optional path param: %v", ps)
	}

	// PromptTemplate binds OptionalPath as optional Path: absent when "", present when set.
	assetsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(assetsDir, "opt.tmpl.md"), []byte("{{#if present spec}}Spec: {{spec}}{{else}}No spec{{/if}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmplDef := New("opt-path-tmpl").Assets(assetsDir)
	p := tmplDef.Param("spec").OptionalPath(WorkspaceRelative)
	a := NewAgent[optPathAgent, string](tmplDef)
	tDone := NewTerminal[runPathDone](tmplDef, Success)
	tmplDef.OnFailure(Blocked, tDone)
	a.Spec(PromptTemplate("{assets}/opt.tmpl.md", p), Retry(Const(1), a.To(tDone, "done")))
	a.Then(a.To(tDone, "ok"))
	if ps := tmplDef.Lint(); len(ps) != 0 {
		t.Fatalf("PromptTemplate with OptionalPath linted: %v", ps)
	}
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{Workspace: workspace, StateRoot: state, RunDir: func(id RunID) string { return filepath.Join(state, "runs", string(id)) }})
	rEmpty, err := e.Run(tmplDef, map[string]string{"spec": ""}, nil)
	if err != nil {
		t.Fatalf("Run empty optional path: %v", err)
	}
	insEmpty, err := e.Next(rEmpty, "")
	if err != nil || len(insEmpty) != 1 || !strings.Contains(insEmpty[0].Prompt, "No spec") {
		t.Fatalf("empty prompt = %v, %v", insEmpty, err)
	}
	rSet, err := e.Run(tmplDef, map[string]string{"spec": "docs/spec.md"}, nil)
	if err != nil {
		t.Fatalf("Run set optional path: %v", err)
	}
	insSet, err := e.Next(rSet, "")
	if err != nil || len(insSet) != 1 || !strings.Contains(insSet[0].Prompt, "docs/spec.md") {
		t.Fatalf("set prompt = %v, %v", insSet, err)
	}
}

func TestRewoundPathBaseCarriesToSuccessor(t *testing.T) {
	workspace, state, external := t.TempDir(), t.TempDir(), t.TempDir()
	cfg := filepath.Join(external, "cfg")
	started, err := json.Marshal(RunStartedData{
		Def: "boundary", Workspace: workspace,
		Params:     map[string]string{"input": "old"},
		ParamPaths: map[string]PathBase{"input": WorkspaceRelative},
	})
	if err != nil {
		t.Fatal(err)
	}
	rewound, err := json.Marshal(RewoundData{
		From: "prior", Seq: 1,
		Params:     map[string]string{"input": cfg},
		ParamPaths: map[string]PathBase{"input": externalPathBase},
	})
	if err != nil {
		t.Fatal(err)
	}
	pred, err := endedStart([]JournalRecord{
		{Kind: JournalRunStarted, Data: started},
		{Kind: JournalRewound, Data: rewound},
		{Kind: JournalRunEnded},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := New("boundary")
	d.Param("input").Path(WorkspaceRelative)
	values, bases, err := normalizeSuccessorPathParams(d, nil, workspace, filepath.Join(state, "runs/new"), state, filepath.Join(state, "runs/old"), pred)
	if err != nil || values["input"] != cfg || bases["input"] != externalPathBase {
		t.Fatalf("successor rejected valid rewind path override: values=%v bases=%v error=%v", values, bases, err)
	}
}

func TestForkIdentityUnambiguousAndCompatible(t *testing.T) {
	// Legacy format without boundary overrides stays identical.
	if got := forkIdentity(RewoundData{From: "r1", Seq: 7}); got != "r1 7" {
		t.Fatalf("legacy forkIdentity = %q, want %q", got, "r1 7")
	}
	if got := forkIdentity(RewoundData{From: "r1", Seq: 7, ModelMap: map[string]string{"a": "b"}}); got != "r1 7 model-map a=b" {
		t.Fatalf("legacy model-map forkIdentity = %q", got)
	}
	// Comma in param value vs two separate params must differ.
	a := forkIdentity(RewoundData{From: "r1", Seq: 7, Params: map[string]string{"label": "a,topic=b"}})
	b := forkIdentity(RewoundData{From: "r1", Seq: 7, Params: map[string]string{"label": "a", "topic": "b"}})
	if a == b {
		t.Fatalf("comma collision in forkIdentity Params: %q", a)
	}
	// Comma in HaltBefore element vs two elements must differ.
	h1 := forkIdentity(RewoundData{From: "r1", Seq: 7, HaltBeforeSet: true, HaltBefore: []string{"a,b"}})
	h2 := forkIdentity(RewoundData{From: "r1", Seq: 7, HaltBeforeSet: true, HaltBefore: []string{"a", "b"}})
	if h1 == h2 {
		t.Fatalf("comma collision in forkIdentity HaltBefore: %q", h1)
	}
	// HaltBeforeSet=true with empty clears and must differ from unset.
	hEmpty := forkIdentity(RewoundData{From: "r1", Seq: 7, HaltBeforeSet: true})
	hEmptySlice := forkIdentity(RewoundData{From: "r1", Seq: 7, HaltBeforeSet: true, HaltBefore: []string{}})
	if hEmpty == "r1 7" {
		t.Fatalf("HaltBeforeSet=true collided with unset: %q", hEmpty)
	}
	if hEmpty != hEmptySlice {
		t.Fatalf("nil vs empty HaltBefore slice differed: %q vs %q", hEmpty, hEmptySlice)
	}
	// Order of HaltBefore is canonicalized.
	hRev := forkIdentity(RewoundData{From: "r1", Seq: 7, HaltBeforeSet: true, HaltBefore: []string{"b", "a"}})
	if h2 != hRev {
		t.Fatalf("HaltBefore order affected forkIdentity: %q vs %q", h2, hRev)
	}
}
