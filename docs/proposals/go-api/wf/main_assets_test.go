package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func TestCLIExplicitAssetsReplaceMissingDefault(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "prompt.md", "chosen")
	d := wf.New("asset-cli").Assets(filepath.Join(root, "missing"))
	a := wf.NewAgent[pfA, string](d)
	end := wf.NewTerminal[pfEnd](d, wf.Success)
	d.OnFailure(wf.Blocked, end)
	edge := a.To(end, "done")
	a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
	a.Then(edge)
	cfg := wf.MainConfig{Binary: "asset-cli", Defs: []wf.Registration{{Def: d}}}
	state := filepath.Join(t.TempDir(), "state")
	callWithAssets := func(args ...string) (string, string) {
		t.Helper()
		var out, errout bytes.Buffer
		args = append(args, "--state-dir", state, "--assets", root)
		if code := wf.CLI(cfg, args, &out, &errout); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &errout)
		}
		return out.String(), errout.String()
	}
	callChild := func(args ...string) string {
		t.Helper()
		var out, errout bytes.Buffer
		args = append(args, "--state-dir", state)
		if code := wf.CLI(cfg, args, &out, &errout); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &errout)
		}
		return out.String()
	}
	callWithAssets("run", d.Name(), "--run-id", "asset-run")
	callWithAssets("wf", "next", "--assets", root, "0", "--json", "--run-id", "asset-run")
	callWithAssets("next", "--assets", root, "--run-id", "asset-run")
	nextOut, _ := callWithAssets("wf", "next", "1", "--json", "--run-id", "asset-run")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(nextOut), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next: %+v (%v)", ins, err)
	}
	if strings.Contains(ins[0].Brief, "--assets") {
		t.Fatalf("emitted brief should omit --assets: %s", ins[0].Brief)
	}
	out := callChild("wf", "prompt", "pfA#1", "--json", "--run-id", "asset-run")
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(out), &fetched); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fetched.Prompt, "chosen") {
		t.Fatalf("prompt missing asset content: %s", fetched.Prompt)
	}
	if strings.Contains(fetched.Prompt, "--assets") {
		t.Fatalf("child commands should omit --assets: %s", fetched.Prompt)
	}
	outFile := writeAllocated(t, ins[0].Output, `"done"`)
	callChild("wf", "validate", "pfA#1", "--run-id", "asset-run")
	callChild("wf", "done", "pfA#1", "--output", outFile, "--run-id", "asset-run")
}

func TestRunContextCarriesEffectiveAssets(t *testing.T) {
	base, selected := t.TempDir(), t.TempDir()
	d := promptHashDef("answer").Assets(base)
	d.Param("metadata")
	seen := ""
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d, Params: []wf.ParamSpec{{Name: "metadata", Derive: func(c wf.RunContext) (string, error) {
		b, _ := json.Marshal(c)
		var fields struct{ Assets string }
		_ = json.Unmarshal(b, &fields)
		seen = fields.Assets
		return "version", nil
	}}}}}}
	for _, root := range []string{selected, base} {
		args := []string{"run", d.Name(), "--state-dir", filepath.Join(t.TempDir(), "state"), "--run-id", "asset-test"}
		if root == selected {
			args = append(args, "--assets", root)
		}
		var out, errout bytes.Buffer
		if code := wf.CLI(cfg, args, &out, &errout); code != 0 {
			t.Fatalf("run: %d %s", code, &errout)
		}
		if seen != root {
			t.Fatalf("derived metadata used %q, want selected root %q", seen, root)
		}
	}
}

func TestCLIAdoptReportsHashesAndCarriedInstances(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	old, newDef := promptHashDef("old"), promptHashDef("new")
	call := func(d *wf.Def, args ...string) string {
		var out, errout bytes.Buffer
		args = append(args, "--state-dir", state)
		if code := wf.CLI(wf.MainConfig{Defs: []wf.Registration{{Def: d}}}, args, &out, &errout); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &errout)
		}
		return errout.String()
	}
	call(old, "run", old.Name(), "--run-id", "adoption-report")
	call(old, "next", "adoption-report", "0", "--json")
	report := call(newDef, "resume", "adoption-report", "--adopt")
	for _, want := range []string{old.Hash(), newDef.Hash(), "carried root: pfA"} {
		if !strings.Contains(report, want) {
			t.Fatalf("adoption report missing %q: %s", want, report)
		}
	}
}

func TestCLIRemembersAssetRootAcrossCalls(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	for _, dir := range []string{root, other} {
		writeFile(t, dir, "prompt.md", "chosen")
	}
	d := wf.New("remember-assets").Assets(filepath.Join(root, "missing-default"))
	a := wf.NewAgent[pfA, string](d)
	end := wf.NewTerminal[pfEnd](d, wf.Success)
	edge := a.To(end, "done")
	d.OnFailure(wf.Blocked, end)
	a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
	a.Then(edge)
	cfg := wf.MainConfig{Binary: "asset-cli", Defs: []wf.Registration{{Def: d}}}
	state := filepath.Join(t.TempDir(), "state")
	call := func(want int, args ...string) string {
		t.Helper()
		var out, errout bytes.Buffer
		args = append(args, "--state-dir", state)
		if code := wf.CLI(cfg, args, &out, &errout); code != want {
			t.Fatalf("%v: code %d want %d: %s", args, code, want, &errout)
		}
		return out.String()
	}
	call(0, "run", d.Name(), "--run-id", "remember", "--assets", root)
	call(0, "run", d.Name(), "--run-id", "remember")
	call(2, "run", d.Name(), "--run-id", "remember", "--workspace", t.TempDir())
	call(0, "wf", "status", "--json")
	var instructions []wf.Instruction
	if err := json.Unmarshal([]byte(call(0, "wf", "next", "1", "--json")), &instructions); err != nil {
		t.Fatal(err)
	}
	out := call(0, "wf", "prompt", "pfA#1", "--json")
	if !strings.Contains(out, "chosen") {
		t.Fatalf("wrong prompt: %s", out)
	}
	// Equal content does not authorize switching filesystem roots.
	call(6, "wf", "status", "--assets", other)
	call(0, "wf", "resume", "--adopt", "--assets", other)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	call(0, "wf", "status", "--json")
	call(0, "wf", "prompt", "pfA#1", "--json")
	output := writeAllocated(t, instructions[0].Output, `"done"`)
	call(0, "wf", "done", "pfA#1", "--output", output)
}

func TestCLIOmittedAssetsPrefersRepoLocalOverHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".agents", "skills")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, globalDir, "prompt.md", "global")

	makeDef := func() *wf.Def {
		d := wf.New("repo-local-assets").Assets(globalDir)
		a := wf.NewAgent[pfA, string](d)
		end := wf.NewTerminal[pfEnd](d, wf.Success)
		edge := a.To(end, "done")
		d.OnFailure(wf.Blocked, end)
		a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
		a.Then(edge)
		return d
	}

	for _, tc := range []struct {
		name     string
		rel      string
		wantText string
	}{
		{"agents-over-home", filepath.Join(".agents", "skills"), "repo-agents"},
		{"claude-over-home", filepath.Join(".claude", "skills"), "repo-claude"},
		{"fallback-home", "", "global"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			wantRoot := globalDir
			if tc.rel != "" {
				wantRoot = filepath.Join(ws, tc.rel)
				if err := os.MkdirAll(wantRoot, 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, wantRoot, "prompt.md", tc.wantText)
			}
			d := makeDef()
			cfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: d}}}
			state := filepath.Join(t.TempDir(), "state")
			call := func(args ...string) string {
				t.Helper()
				var out, er bytes.Buffer
				if code := wf.CLI(cfg, append(args, "--state-dir", state), &out, &er); code != 0 {
					t.Fatalf("%v: exit %d: %s", args, code, &er)
				}
				return out.String()
			}
			// Verify ResolveAssets without a run resolves the same root.
			resolved, _, err := wf.ResolveAssets(cfg, []string{"--state-dir", state, "--workspace", ws})
			if err != nil || resolved.Root != wantRoot {
				t.Fatalf("ResolveAssets = %q (%v), want %q", resolved.Root, err, wantRoot)
			}
			call("run", d.Name(), "--workspace", ws, "--run-id", "rl1")
			var ins []wf.Instruction
			if err := json.Unmarshal([]byte(call("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
				t.Fatalf("next: %+v (%v)", ins, err)
			}
			out := call("wf", "prompt", ins[0].Name, "--json")
			var fetched wf.PromptFetch
			if err := json.Unmarshal([]byte(out), &fetched); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(fetched.Prompt, tc.wantText) {
				t.Fatalf("prompt lacks %q:\n%s", tc.wantText, fetched.Prompt)
			}
			var st wf.RunStatus
			if err := json.Unmarshal([]byte(call("wf", "status", "--json")), &st); err != nil {
				t.Fatal(err)
			}
			if j := call("wf", "journal"); !strings.Contains(j, wantRoot) {
				t.Fatalf("journal did not record asset root %q:\n%s", wantRoot, j)
			}
		})
	}
}

func TestEmittedChildCommandsOmitRecordedAssetsAndWorkInSandbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".agents", "skills")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, globalDir, "prompt.md", "global")

	ws := t.TempDir()
	repoDir := filepath.Join(ws, ".agents", "skills")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, repoDir, "prompt.md", "repo-local")

	makeDef := func(declared string) *wf.Def {
		d := wf.New("child-assets").Assets(declared)
		a := wf.NewAgent[pfA, string](d)
		end := wf.NewTerminal[pfEnd](d, wf.Success)
		edge := a.To(end, "done")
		d.OnFailure(wf.Blocked, end)
		a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
		a.Then(edge)
		return d
	}

	coordCfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: makeDef(globalDir)}}}
	state := filepath.Join(t.TempDir(), "state")
	callAs := func(c wf.MainConfig, args ...string) string {
		t.Helper()
		var out, er bytes.Buffer
		if code := fixtureCLI(c, append(args, "--state-dir", state), &out, &er); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, &er)
		}
		return out.String()
	}

	callAs(coordCfg, "run", "child-assets", "--workspace", ws, "--run-id", "ca1")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(callAs(coordCfg, "wf", "next", "1", "--json", "--workspace", ws, "--assets", repoDir)), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next with --workspace and --assets: %+v (%v)", ins, err)
	}
	for _, flag := range []string{"--assets", "--workspace"} {
		if strings.Contains(ins[0].Brief, flag) {
			t.Fatalf("emitted brief unexpectedly contains %s:\n%s", flag, ins[0].Brief)
		}
	}

	// Simulate a sandboxed child with a fresh $HOME and a binary whose
	// declared d.Assets(...) points at a missing or different path under that
	// sandbox $HOME.
	sandboxHome := t.TempDir()
	t.Setenv("HOME", sandboxHome)
	sandboxMissingCfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: makeDef(filepath.Join(sandboxHome, ".agents", "missing"))}}}
	sandboxDiffDir := filepath.Join(sandboxHome, ".agents", "skills")
	if err := os.MkdirAll(sandboxDiffDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, sandboxDiffDir, "prompt.md", "sandbox-different")
	sandboxDiffCfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: makeDef(sandboxDiffDir)}}}

	tok := claimToken(t, ins[0])
	out := callAs(sandboxMissingCfg, "wf", "prompt", "--claim", tok, "--json")
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(out), &fetched); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fetched.Prompt, "repo-local") || strings.Contains(fetched.Prompt, "sandbox-different") {
		t.Fatalf("prompt did not render recorded repo-local assets:\n%s", fetched.Prompt)
	}
	for _, verb := range []string{"wf done ", "wf failed "} {
		idx := strings.Index(fetched.Prompt, verb)
		if idx < 0 {
			t.Fatalf("prompt lacks %q:\n%s", verb, fetched.Prompt)
		}
		line, _, _ := strings.Cut(fetched.Prompt[idx:], "\n")
		for _, flag := range []string{"--assets", "--workspace"} {
			if strings.Contains(line, flag) {
				t.Fatalf("%q line unexpectedly contains %s:\n%s", verb, flag, line)
			}
		}
		if verb == "wf done " && !strings.Contains(line, "--stdin") {
			t.Fatalf("%q line lacks --stdin:\n%s", verb, line)
		}
	}

	// Passing matching --assets (including via a symlink alias) remains backwards compatible.
	aliasDir := filepath.Join(t.TempDir(), "repo-skills-alias")
	if err := os.Symlink(repoDir, aliasDir); err != nil {
		t.Fatal(err)
	}
	callAs(sandboxDiffCfg, "wf", "prompt", "--claim", tok, "--assets", repoDir, "--json")
	callAs(sandboxDiffCfg, "wf", "prompt", "--claim", tok, "--assets", aliasDir, "--json")

	outFile := writeAllocated(t, ins[0].Output, `"done"`)
	callAs(sandboxDiffCfg, "wf", "validate", "--claim", tok)
	callAs(sandboxMissingCfg, "wf", "validate", "--claim", tok, "--assets", aliasDir)
	callAs(sandboxDiffCfg, "wf", "done", "--claim", tok, "--output", outFile)
}

func TestCLIOmittedAssetsPreservesProjectDefAssetsUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := t.TempDir()
	repoSkills := filepath.Join(ws, ".agents", "skills")
	if err := os.MkdirAll(repoSkills, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, repoSkills, "prompt.md", "repo-local")

	projectSkills := filepath.Join(home, "AleCode", "myproj", "skills")
	claudeSkills := filepath.Join(home, ".claude", "skills")
	agentsSkills := filepath.Join(home, ".agents", "skills")
	for dir, body := range map[string]string{
		projectSkills: "project-under-home",
		claudeSkills:  "global-claude",
		agentsSkills:  "global-agents",
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, "prompt.md", body)
	}

	for _, tc := range []struct {
		name     string
		declared string
		wantRoot string
		wantText string
	}{
		{"home-project-preserved", projectSkills, projectSkills, "project-under-home"},
		{"home-dot-claude-overridden", claudeSkills, repoSkills, "repo-local"},
		{"home-dot-agents-overridden", agentsSkills, repoSkills, "repo-local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := wf.New("home-scope").Assets(tc.declared)
			a := wf.NewAgent[pfA, string](d)
			end := wf.NewTerminal[pfEnd](d, wf.Success)
			edge := a.To(end, "done")
			d.OnFailure(wf.Blocked, end)
			a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
			a.Then(edge)

			cfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: d}}}
			state := filepath.Join(t.TempDir(), "state")
			call := func(args ...string) string {
				t.Helper()
				var out, er bytes.Buffer
				if code := wf.CLI(cfg, append(args, "--state-dir", state), &out, &er); code != 0 {
					t.Fatalf("%v: exit %d: %s", args, code, &er)
				}
				return out.String()
			}

			resolved, _, err := wf.ResolveAssets(cfg, []string{"--state-dir", state, "--workspace", ws})
			if err != nil || resolved.Root != tc.wantRoot {
				t.Fatalf("ResolveAssets = %q (%v), want %q", resolved.Root, err, tc.wantRoot)
			}
			call("run", d.Name(), "--workspace", ws, "--run-id", "hs1")
			var ins []wf.Instruction
			if err := json.Unmarshal([]byte(call("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
				t.Fatalf("next: %+v (%v)", ins, err)
			}
			out := call("wf", "prompt", ins[0].Name, "--json")
			var fetched wf.PromptFetch
			if err := json.Unmarshal([]byte(out), &fetched); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(fetched.Prompt, tc.wantText) {
				t.Fatalf("prompt lacks %q:\n%s", tc.wantText, fetched.Prompt)
			}
			if j := call("wf", "journal"); !strings.Contains(j, tc.wantRoot) {
				t.Fatalf("journal lacks expected asset root %q:\n%s", tc.wantRoot, j)
			}
		})
	}
}

func TestChildVerbMismatchedAssetsIsFixableRefusal(t *testing.T) {
	recordedRoot, wrongRoot := t.TempDir(), t.TempDir()
	writeFile(t, recordedRoot, "prompt.md", "recorded prompt")
	writeFile(t, wrongRoot, "prompt.md", "wrong prompt")

	withAssetsDef := func() *wf.Def {
		d := wf.New("mismatch-assets").Assets(recordedRoot)
		a := wf.NewAgent[pfA, string](d)
		end := wf.NewTerminal[pfEnd](d, wf.Success)
		edge := a.To(end, "done")
		d.OnFailure(wf.Blocked, end)
		a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
		a.Then(edge)
		return d
	}
	noAssetsDef := func() *wf.Def {
		return promptHashDef("inline prompt without assets")
	}

	cases := []struct {
		name         string
		hasAssets    bool
		verb         string
		useStdin     bool
		claimFirst   bool
		writeOutFile bool
	}{
		{name: "prompt", hasAssets: true, verb: "prompt"},
		{name: "validate", hasAssets: true, verb: "validate", claimFirst: true, writeOutFile: true},
		{name: "done", hasAssets: true, verb: "done", claimFirst: true, writeOutFile: true},
		{name: "done-stdin", hasAssets: true, verb: "done", useStdin: true, claimFirst: true},
		{name: "failed", hasAssets: true, verb: "failed", claimFirst: true},
		{name: "no-assets-prompt", hasAssets: false, verb: "prompt"},
		{name: "no-assets-done-stdin", hasAssets: false, verb: "done", useStdin: true, claimFirst: true},
		{name: "no-assets-failed", hasAssets: false, verb: "failed", claimFirst: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			state := filepath.Join(t.TempDir(), "state")
			var d *wf.Def
			if tc.hasAssets {
				d = withAssetsDef()
			} else {
				d = noAssetsDef()
			}
			cfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: d}}}

			mustCall := func(args ...string) string {
				t.Helper()
				var out, er bytes.Buffer
				if code := wf.CLI(cfg, append(args, "--state-dir", state), &out, &er); code != 0 {
					t.Fatalf("%v: exit %d: %s", args, code, &er)
				}
				return out.String()
			}

			runArgs := []string{"run", d.Name(), "--workspace", ws, "--run-id", "m1"}
			if tc.hasAssets {
				runArgs = append(runArgs, "--assets", recordedRoot)
			}
			mustCall(runArgs...)

			var ins []wf.Instruction
			if err := json.Unmarshal([]byte(mustCall("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
				t.Fatalf("next: %+v (%v)", ins, err)
			}
			tok := claimToken(t, ins[0])
			if tc.claimFirst {
				mustCall("wf", "prompt", "--claim", tok, "--json")
			}
			var outFile string
			if tc.writeOutFile {
				outFile = writeAllocated(t, ins[0].Output, `"done"`)
			}
			if tc.useStdin {
				_ = os.RemoveAll(filepath.Dir(ins[0].Output))
			}

			buildArgs := func(withWrongAssets bool) []string {
				args := []string{"wf", tc.verb, "--claim", tok, "--state-dir", state}
				switch {
				case tc.verb == "prompt":
					args = append(args, "--json")
				case tc.verb == "done" && tc.useStdin:
					args = append(args, "--stdin")
				case tc.verb == "done" && outFile != "":
					args = append(args, "--output", outFile)
				case tc.verb == "failed":
					args = append(args, "--reason", "blocked on dependency")
				}
				if withWrongAssets {
					args = append(args, "--assets", wrongRoot)
				}
				return args
			}

			beforeRecs, err := wf.ReadJournal(state, "m1")
			if err != nil {
				t.Fatal(err)
			}

			var code int
			var stderr string
			if tc.useStdin {
				code, _, stderr = runCLIWithStdin(t, cfg, buildArgs(true), `"done"`)
			} else {
				var out, er bytes.Buffer
				code = wf.CLI(cfg, buildArgs(true), &out, &er)
				stderr = er.String()
			}
			if code != 5 {
				t.Fatalf("mismatched --assets on %s: exit %d, want 5:\n%s", tc.verb, code, stderr)
			}
			for _, want := range []string{"your attempt is still open:", wrongRoot, "omit --assets"} {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr missing %q:\n%s", want, stderr)
				}
			}
			if tc.hasAssets {
				if !strings.Contains(stderr, recordedRoot) || !strings.Contains(stderr, "this run already remembers its asset root") {
					t.Fatalf("stderr missing recorded root %q:\n%s", recordedRoot, stderr)
				}
			} else {
				if !strings.Contains(stderr, "this run has no recorded asset root") || strings.Contains(stderr, `--assets ""`) {
					t.Fatalf("stderr wrong for run with no recorded asset root:\n%s", stderr)
				}
			}
			if strings.Contains(stderr, "resume --adopt") {
				t.Fatalf("child refusal leaked coordinator adoption message:\n%s", stderr)
			}
			if tc.verb == "failed" {
				if strings.Contains(stderr, "do not run failed") || strings.Contains(stderr, "run your failed command") {
					t.Fatalf("failed refusal told child to run or avoid failed recursively:\n%s", stderr)
				}
				if !strings.Contains(stderr, "tell your coordinator the exact error and end only your child task. The coordinator continues with next.") {
					t.Fatalf("failed refusal missing child exit tail:\n%s", stderr)
				}
			} else {
				if !strings.Contains(stderr, "do not run failed") {
					t.Fatalf("%s refusal missing 'do not run failed':\n%s", tc.verb, stderr)
				}
				if !strings.Contains(stderr, wf.FixableRefusalTail) {
					t.Fatalf("%s refusal missing FixableRefusalTail:\n%s", tc.verb, stderr)
				}
			}

			afterRecs, err := wf.ReadJournal(state, "m1")
			if err != nil {
				t.Fatal(err)
			}
			if len(afterRecs) != len(beforeRecs) {
				t.Fatalf("mismatched --assets mutated journal: %d records before, %d after", len(beforeRecs), len(afterRecs))
			}
			if tc.useStdin {
				if _, err := os.Stat(ins[0].Output); !os.IsNotExist(err) {
					t.Fatalf("mismatched --assets on done --stdin created allocated file: err=%v", err)
				}
			}

			// Re-running the exact verb without --assets recovers in the same attempt.
			if tc.useStdin {
				code, _, stderr = runCLIWithStdin(t, cfg, buildArgs(false), `"done"`)
			} else {
				var out, er bytes.Buffer
				code = wf.CLI(cfg, buildArgs(false), &out, &er)
				stderr = er.String()
			}
			if code != 0 {
				t.Fatalf("recovery without --assets failed (%d):\n%s", code, stderr)
			}
		})
	}

	// Coordinator verbs still exit 6 (exitInfra) with the adoption message.
	t.Run("coordinator-verbs-stay-exit-6", func(t *testing.T) {
		ws := t.TempDir()
		state := filepath.Join(t.TempDir(), "state")
		d := withAssetsDef()
		cfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: d}}}
		var out, er bytes.Buffer
		if code := wf.CLI(cfg, []string{"run", d.Name(), "--workspace", ws, "--run-id", "c1", "--assets", recordedRoot, "--state-dir", state}, &out, &er); code != 0 {
			t.Fatalf("run: %d %s", code, &er)
		}
		for _, argv := range [][]string{
			{"wf", "status", "--assets", wrongRoot, "--state-dir", state},
			{"wf", "next", "1", "--json", "--assets", wrongRoot, "--state-dir", state},
		} {
			out.Reset()
			er.Reset()
			code := wf.CLI(cfg, argv, &out, &er)
			if code != 6 {
				t.Fatalf("%v: exit %d, want 6: %s", argv, code, &er)
			}
			if !strings.Contains(er.String(), "requires resume --adopt --assets <root>") {
				t.Fatalf("%v: stderr missing adoption requirement:\n%s", argv, &er)
			}
		}
	})
}

func TestRelocatedRunChildCommandsKeepWorkspace(t *testing.T) {
	base := t.TempDir()
	oldRoot := filepath.Join(base, "old")
	newRoot := filepath.Join(base, "moved")
	oldWS := filepath.Join(oldRoot, "workspace")
	oldAssets := filepath.Join(oldWS, "assets")
	if err := os.MkdirAll(oldAssets, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, oldAssets, "prompt.md", "work in {{workspace}}")

	d := wf.New("relocated-child-ws").Assets(filepath.Join(base, "missing"))
	a := wf.NewAgent[pfA, string](d)
	end := wf.NewTerminal[pfEnd](d, wf.Success)
	edge := a.To(end, "done")
	d.OnFailure(wf.Blocked, end)
	a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
	a.Then(edge)
	cfg := wf.MainConfig{Binary: "move-cli", Defs: []wf.Registration{{Def: d}}}

	call := func(root string, args ...string) string {
		t.Helper()
		var out, er bytes.Buffer
		args = append(args, "--state-dir", filepath.Join(root, "state"), "--workspace", filepath.Join(root, "workspace"))
		if code := wf.CLI(cfg, args, &out, &er); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, &er)
		}
		return out.String()
	}

	call(oldRoot, "run", d.Name(), "--run-id", "reloc1", "--assets", oldAssets)
	if err := os.Rename(oldRoot, newRoot); err != nil {
		t.Fatal(err)
	}

	newState := filepath.Join(newRoot, "state")
	newWS := filepath.Join(newRoot, "workspace")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(call(newRoot, "wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next after relocation: %+v (%v)", ins, err)
	}
	if !strings.Contains(ins[0].Brief, "--workspace "+newWS) {
		t.Fatalf("relocated brief dropped --workspace %s:\n%s", newWS, ins[0].Brief)
	}
	if strings.Contains(ins[0].Brief, "--assets") || strings.Contains(ins[0].Brief, oldRoot) {
		t.Fatalf("relocated brief carried --assets or oldRoot:\n%s", ins[0].Brief)
	}

	tok := claimToken(t, ins[0])
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(call(newRoot, "wf", "prompt", "--claim", tok, "--json")), &fetched); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fetched.Prompt, "work in "+newWS) || strings.Contains(fetched.Prompt, oldRoot) {
		t.Fatalf("relocated prompt wrong:\n%s", fetched.Prompt)
	}
	for _, verb := range []string{"wf done ", "wf failed "} {
		idx := strings.Index(fetched.Prompt, verb)
		if idx < 0 {
			t.Fatalf("prompt lacks %q:\n%s", verb, fetched.Prompt)
		}
		line, _, _ := strings.Cut(fetched.Prompt[idx:], "\n")
		if !strings.Contains(line, "--workspace "+newWS) {
			t.Fatalf("relocated %q line dropped --workspace %s:\n%s", verb, newWS, line)
		}
		if strings.Contains(line, "--assets") {
			t.Fatalf("relocated %q line carried --assets:\n%s", verb, line)
		}
	}

	code, _, stderr := runCLIWithStdin(t, cfg, []string{"wf", "done", "--claim", tok, "--stdin", "--state-dir", newState, "--workspace", newWS}, `"done"`)
	if code != 0 {
		t.Fatalf("relocated done --stdin without --assets failed (%d): %s", code, stderr)
	}
	if _, err := os.Stat(oldRoot); !os.IsNotExist(err) {
		t.Fatalf("original root recreated: %v", err)
	}
}

func TestAssetReadErrorOnENOENT(t *testing.T) {
	root := t.TempDir()
	promptPath := filepath.Join(root, "prompt.md")
	writeFile(t, root, "prompt.md", "live prompt")

	makeDef := func(dir string) *wf.Def {
		d := wf.New("enoent-assets").Assets(dir)
		a := wf.NewAgent[pfA, string](d)
		end := wf.NewTerminal[pfEnd](d, wf.Success)
		edge := a.To(end, "done")
		d.OnFailure(wf.Blocked, end)
		a.Spec(wf.PromptFile("{assets}/prompt.md"), wf.Retry(wf.Const(1), edge))
		a.Then(edge)
		return d
	}

	assertAssetENOENT := func(err error, label string) {
		t.Helper()
		var are *wf.AssetReadError
		if !errors.As(err, &are) {
			t.Fatalf("%s: err = %T (%v), want *wf.AssetReadError", label, err, err)
		}
		if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, wf.ErrDefChanged) {
			t.Fatalf("%s: err = %v; want ErrNotExist=true, ErrDefChanged=false", label, err)
		}
		for _, want := range []string{"asset read failed:", "fix:", "--assets"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: message missing %q:\n%s", label, want, err.Error())
			}
		}
	}

	// 1. Engine.Run fails loudly on ENOENT without memoizing.
	missingDir := filepath.Join(t.TempDir(), "missing-root")
	dMissing := makeDef(missingDir)
	state0 := t.TempDir()
	e0 := wf.NewEngine(wf.FileJournal(state0), wf.NewAdapters(), wf.EngineOptions{
		Defs: []*wf.Def{dMissing}, Workspace: t.TempDir(), StateRoot: state0,
	}).(*wf.Engine)
	_, err := e0.Run(dMissing, nil, nil)
	assertAssetENOENT(err, "Engine.Run missing dir")
	// Restore missingDir and verify non-memoization in the same process.
	if err := os.MkdirAll(missingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, missingDir, "prompt.md", "restored")
	if _, err := e0.Run(dMissing, nil, nil); err != nil {
		t.Fatalf("Engine.Run after restoring missing dir failed: %v", err)
	}

	// 2. Start a valid run, then remove its pinned asset file -> Next, AdoptOnly,
	// Assets.Read, and CLI fail with *AssetReadError (never exit-6 ErrDefChanged).
	d := makeDef(root)
	state := t.TempDir()
	ws := t.TempDir()
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs: []*wf.Def{d}, Workspace: ws, StateRoot: state,
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: d}}}
	resolved, _, err := wf.ResolveAssets(cfg, []string{"--state-dir", state, "--run-id", string(run)})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(promptPath); err != nil {
		t.Fatal(err)
	}

	_, err = e.Next(run, "1")
	assertAssetENOENT(err, "Engine.Next after asset removed")

	eAdopt := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs: []*wf.Def{d}, Workspace: ws, StateRoot: state, Adopt: true,
	}).(*wf.Engine)
	_, _, err = eAdopt.AdoptOnly(run)
	assertAssetENOENT(err, "Engine.AdoptOnly missing asset")

	_, err = resolved.Read("prompt.md")
	assertAssetENOENT(err, "Assets.Read missing asset")

	var out, er bytes.Buffer
	code := wf.CLI(cfg, []string{"wf", "next", "1", "--json", "--state-dir", state, "--run-id", string(run)}, &out, &er)
	if code == 0 || code == 6 || !strings.Contains(er.String(), "fix:") {
		t.Fatalf("CLI next on missing asset exited %d (must not be 0 or 6):\n%s", code, &er)
	}

	// Restore prompt.md and confirm recovery in the same process.
	writeFile(t, root, "prompt.md", "live prompt")
	if ins, err := e.HandOut(run, 1); err != nil || len(ins) != 1 {
		t.Fatalf("HandOut after restoring asset failed: %v, %v", ins, err)
	}
}

func TestAssetReadErrorOnEPERM(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 0000 does not trigger EPERM as root")
	}
	root := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	writeFile(t, root, "prompt.tmpl.md", "Hello.\n")

	d := wf.New("eperm-cli").Assets(root)
	a := wf.NewAgent[pfA, string](d)
	end := wf.NewTerminal[pfEnd](d, wf.Success)
	edge := a.To(end, "done")
	d.OnFailure(wf.Blocked, end)
	a.Spec(wf.PromptTemplate("{assets}/prompt.tmpl.md"), wf.Retry(wf.Const(1), edge))
	a.Then(edge)

	state := t.TempDir()
	ws := t.TempDir()
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs: []*wf.Def{d}, Workspace: ws, StateRoot: state,
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := wf.MainConfig{Binary: "super", Defs: []wf.Registration{{Def: d}}}
	resolved, _, err := wf.ResolveAssets(cfg, []string{"--state-dir", state, "--run-id", string(run)})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(root, 0o000); err != nil {
		t.Fatal(err)
	}

	assertPerm := func(err error, label string) {
		t.Helper()
		var are *wf.AssetReadError
		if !errors.As(err, &are) {
			t.Fatalf("%s: err = %T (%v), want *wf.AssetReadError", label, err, err)
		}
		if !errors.Is(err, fs.ErrPermission) || errors.Is(err, wf.ErrDefChanged) {
			t.Fatalf("%s: err = %v; want ErrPermission=true, ErrDefChanged=false", label, err)
		}
		for _, want := range []string{"asset read failed:", "fix:", "--assets"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: message missing %q:\n%s", label, want, err.Error())
			}
		}
	}

	_, err = e.Next(run, "1")
	assertPerm(err, "Engine.Next EPERM")

	_, err = resolved.Read("prompt.tmpl.md")
	assertPerm(err, "Assets.Read EPERM")

	var out, er bytes.Buffer
	code := wf.CLI(cfg, []string{"wf", "status", "--state-dir", state, "--run-id", string(run)}, &out, &er)
	if code == 0 || code == 6 || !strings.Contains(er.String(), "fix:") {
		t.Fatalf("CLI status on EPERM asset exited %d (must not be 0 or 6):\n%s", code, &er)
	}

	// Restore permissions and confirm non-memoization in the same process.
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if ins, err := e.HandOut(run, 1); err != nil || len(ins) != 1 {
		t.Fatalf("HandOut after chmod 0755 failed: %v, %v", ins, err)
	}
}
