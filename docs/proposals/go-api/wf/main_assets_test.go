package wf_test

import (
	"bytes"
	"encoding/json"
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
	call := func(args ...string) (string, string) {
		var out, errout bytes.Buffer
		args = append(args, "--state-dir", state, "--assets", root)
		if code := wf.CLI(cfg, args, &out, &errout); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &errout)
		}
		return out.String(), errout.String()
	}
	call("run", d.Name(), "--run-id", "asset-run")
	call("wf", "next", "--assets", root, "0", "--json", "--run-id", "asset-run")
	call("next", "--assets", root, "--run-id", "asset-run")
	_, errout := call("wf", "next", "1", "--json", "--run-id", "asset-run")
	_ = errout
	out, _ := call("wf", "prompt", "pfA#1", "--json", "--run-id", "asset-run")
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(out), &fetched); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fetched.Prompt, "--assets "+root) {
		t.Fatalf("child commands dropped override: %s", fetched.Prompt)
	}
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

func TestEmittedChildCommandsCarryRecordedAssets(t *testing.T) {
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

	d := wf.New("child-assets").Assets(globalDir)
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
		if code := fixtureCLI(cfg, append(args, "--state-dir", state), &out, &er); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, &er)
		}
		return out.String()
	}

	call("run", d.Name(), "--workspace", ws, "--run-id", "ca1")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(call("wf", "next", "1", "--json")), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next without --assets: %+v (%v)", ins, err)
	}
	if !strings.Contains(ins[0].Brief, "--assets "+repoDir) {
		t.Fatalf("emitted brief lacks --assets %s:\n%s", repoDir, ins[0].Brief)
	}

	// Simulate a sandboxed child with a different $HOME.
	t.Setenv("HOME", t.TempDir())
	tok := claimToken(t, ins[0])
	out := call("wf", "prompt", "--claim", tok, "--assets", repoDir, "--json")
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(out), &fetched); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"wf done ", "wf failed "} {
		idx := strings.Index(fetched.Prompt, verb)
		if idx < 0 {
			t.Fatalf("prompt lacks %q:\n%s", verb, fetched.Prompt)
		}
		line, _, _ := strings.Cut(fetched.Prompt[idx:], "\n")
		if !strings.Contains(line, "--assets "+repoDir) {
			t.Fatalf("%q line lacks --assets %s:\n%s", verb, repoDir, line)
		}
		if verb == "wf done " && !strings.Contains(line, "--stdin") {
			t.Fatalf("%q line lacks --stdin:\n%s", verb, line)
		}
	}

	outFile := writeAllocated(t, ins[0].Output, `"done"`)
	call("wf", "validate", "--claim", tok, "--assets", repoDir)
	call("wf", "done", "--claim", tok, "--assets", repoDir, "--output", outFile)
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
