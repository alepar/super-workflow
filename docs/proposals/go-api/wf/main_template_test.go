package wf_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func TestTemplateCommandsAreInspectionVerbs(t *testing.T) {
	for _, named := range []bool{false, true} {
		cfg := wf.MainConfig{DefaultStateDir: t.TempDir(), Defs: []wf.Registration{{Def: clAgentDef("legacy")}}}
		args := []string{"prompt", "list"}
		if named {
			cfg.Binary = "example"
			args = append([]string{"wf"}, args...)
		}
		code, out, stderr := cliCall(cfg, args...)
		if code != 0 {
			t.Fatalf("named=%t, %v exited %d: %s", named, args, code, stderr)
		}
		var result struct {
			Templates []json.RawMessage `json:"templates"`
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.Templates == nil || len(result.Templates) != 0 {
			t.Fatalf("named=%t, list result = %s, %v", named, out, err)
		}
		if named {
			args = []string{"wf", "prompt", "--claim", "token"}
		} else {
			args = []string{"prompt", "missing", "--claim", "token"}
		}
		code, _, stderr = cliCall(cfg, args...)
		if code == 0 || !strings.Contains(stderr, "run") {
			t.Fatalf("named=%t, existing claim syntax exited %d: %s", named, code, stderr)
		}
	}
}

func TestTemplateCLIStillFetchesLegacyClaims(t *testing.T) {
	def := plainAgentDef("legacy-prompt")
	state := startPlain(t, def, "claude")
	in := handOne(t, def, state)
	out := mustSingle(t, def, "wf", "prompt", "--claim", claimToken(t, in), "--state-dir", state, "--json")
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(out), &fetched); err != nil || !strings.Contains(fetched.Prompt, "Say hello.") {
		t.Fatalf("claim fetch = %s, %v", out, err)
	}
}

func TestTemplateCLIPromptRunIDMatchingInspectionVerb(t *testing.T) {
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: plainAgentDef("legacy")}}}
	state := filepath.Join(t.TempDir(), "state")
	run := "list"
	call := func(args ...string) string {
		t.Helper()
		code, out, stderr := cliCall(cfg, args...)
		if code != 0 {
			t.Fatalf("%v exited %d: %s%s", args, code, out, stderr)
		}
		return out
	}
	call("run", "legacy", "--run-id", run, "--state-dir", state, "--workspace", t.TempDir())
	handed := call("next", run, "1", "--state-dir", state, "--json")
	var instructions []wf.Instruction
	if err := json.Unmarshal([]byte(handed), &instructions); err != nil || len(instructions) != 1 {
		t.Fatalf("handed = %s, %v", handed, err)
	}
	in := instructions[0]
	out := call("prompt", run, in.Name, "--claim", claimToken(t, in), "--state-dir", state, "--json")
	var fetched wf.PromptFetch
	if err := json.Unmarshal([]byte(out), &fetched); err != nil || !strings.Contains(fetched.Prompt, "Say hello.") {
		t.Fatalf("claim fetch = %s, %v", out, err)
	}
}

func TestTemplateCLISharedRenderAndUnresolvedSlots(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "entry.tmpl.md", "{{> content}}\n{{@submission}}\n")
	templateCLIFile(t, root, "content.tmpl.md", "Inspect the records.\n")
	d, _ := simple("preview", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	d.Assets(root)
	state := wf.Inspect(d).States[0].Path
	cfg := wf.MainConfig{
		Binary: "example",
		// A run-driving command would have to use this invalid state path.
		DefaultStateDir: filepath.Join(root, "entry.tmpl.md"),
		Defs:            []wf.Registration{{Def: d}},
	}
	var listed struct {
		Templates []struct {
			State    string   `json:"state"`
			File     string   `json:"file"`
			Includes []string `json:"includes"`
		} `json:"templates"`
	}
	out := templateCLI(t, cfg, "list", "--def", "preview", "--assets", root, "--json")
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Templates) != 1 {
		t.Fatalf("list result = %s", out)
	}
	row := listed.Templates[0]
	if row.State != state || row.File != "entry.tmpl.md" || len(row.Includes) != 1 || row.Includes[0] != "content.tmpl.md" {
		t.Fatalf("list row = %+v", row)
	}
	out = templateCLI(t, cfg, "check", "--def", "preview")
	var checked struct {
		Checked  int               `json:"checked"`
		Problems []json.RawMessage `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &checked); err != nil || checked.Checked != 1 || len(checked.Problems) != 0 {
		t.Fatalf("check = %s, %v", out, err)
	}

	var preview struct {
		Prompt     string   `json:"prompt"`
		Unresolved []string `json:"unresolved"`
	}
	read := func(out string) {
		t.Helper()
		preview.Unresolved = nil
		if err := json.Unmarshal([]byte(out), &preview); err != nil {
			t.Fatal(err)
		}
	}
	read(templateCLI(t, cfg, "render", "--state", state))
	if !strings.Contains(preview.Prompt, "Inspect the records.") || !strings.Contains(preview.Prompt, "## Output Contract") ||
		strings.Contains(preview.Prompt, "Then run") || len(preview.Unresolved) != 1 || preview.Unresolved[0] != "submission" {
		t.Fatalf("preview without submission context = %+v", preview)
	}

	ctx := templateCLIFile(t, root, "context.json", `{"workspace":"/work/preview","output":"/work/result.json","submit":["/wf","done","claim with spaces"]}`)
	read(templateCLI(t, cfg, "render", "--state", state, "--context", ctx))
	if len(preview.Unresolved) != 0 || !strings.Contains(preview.Prompt, "/wf done 'claim with spaces'") ||
		!strings.Contains(preview.Prompt, "/work/result.json") {
		t.Fatalf("preview with real caller-supplied context = %+v", preview)
	}
}

func TestTemplateCLIRejectsInvalidInputFiles(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "entry.tmpl.md", "Simple prompt.\n")
	d, _ := simple("preview", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	d.Assets(root)
	state := wf.Inspect(d).States[0].Path
	cfg := wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: d}}}
	for _, test := range []struct{ body, want string }{
		{`{"misspelled":1}`, "undeclared input"},
		{`{} true`, "single JSON"},
		{`null`, "JSON object"},
		{`[]`, "JSON object"},
	} {
		t.Run(test.body, func(t *testing.T) {
			inputs := templateCLIFile(t, t.TempDir(), "inputs.json", test.body)
			code, _, stderr := cliCall(cfg, "wf", "prompt", "render", "--state", state, "--inputs", inputs)
			if code == 0 || !strings.Contains(stderr, test.want) {
				t.Fatalf("render exited %d: %s", code, stderr)
			}
		})
	}
}

func TestTemplateCLIListsReachableModelFamilies(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "entry.tmpl.md", `{{#section chosen}}
{{> content}}
{{/section}}
{{#section unused}}
{{#match @model}}{{#when open}}Open{{#otherwise}}Other{{/match}}
{{/section}}
`)
	templateCLIFile(t, root, "content.tmpl.md", `{{#match @model}}
{{#when gpt}}{{#match @model}}{{#when gpt}}GPT{{#otherwise}}Other{{/match}}
{{#when claude}}Claude
{{#otherwise}}Other
{{/match}}
{{#match @class}}{{#when top}}Top{{#otherwise}}Other{{/match}}
`)
	d, _ := simple("preview", wf.PromptTemplate("{assets}/entry.tmpl.md").Section("chosen"))
	d.Assets(root)
	cfg := wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: d}}}
	out := templateCLI(t, cfg, "list")
	var listed struct {
		Templates []struct {
			Families []string `json:"families"`
		} `json:"templates"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Templates) != 1 || !slices.Equal(listed.Templates[0].Families, []string{"claude", "gpt"}) {
		t.Fatalf("list = %s, %v, want each reachable family once", out, err)
	}
}

func TestTemplateCLIPreviewsConcreteModel(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "entry.tmpl.md", `{{#match @model}}{{#when gpt}}GPT family{{#otherwise}}Default family{{/match}}
{{#match @class}}{{#when top}}Top class{{#when strong}}Strong class{{#otherwise}}Default class{{/match}}
`)
	d, _ := simple("preview", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	d.Assets(root)
	state := wf.Inspect(d).States[0].Path
	cfg := wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: d}}}
	for _, tc := range []struct {
		model, family, class string
	}{
		{"gpt-6.2-astra", "GPT family", "Top class"},
		{"gpt-6.2-sol", "GPT family", "Strong class"},
		{"gpt-unlisted", "Default family", "Default class"},
		{"", "Default family", "Default class"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			args := []string{"render", "--state", state}
			if tc.model != "" {
				args = append(args, "--model", tc.model)
			}
			out := templateCLI(t, cfg, args...)
			var preview struct {
				Prompt string `json:"prompt"`
			}
			if err := json.Unmarshal([]byte(out), &preview); err != nil || !strings.HasPrefix(preview.Prompt, tc.family+"\n"+tc.class+"\n") {
				t.Fatalf("preview = %s, %v, want %q and %q", out, err, tc.family, tc.class)
			}
		})
	}
}

func TestTemplateCLICheckUsesAssetOverrideAndReportsLocation(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "entry.tmpl.md", "Declared body.\n")
	override := t.TempDir()
	templateCLIFile(t, override, "entry.tmpl.md", "Replacement body.\n{{undeclared}}\n")
	d, _ := simple("preview", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	d.Assets(root)
	cfg := wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: d}}}
	templateCLI(t, cfg, "check")
	code, out, stderr := cliCall(cfg, "wf", "prompt", "check", "--assets", override)
	if code == 0 || !strings.Contains(out+stderr, "entry.tmpl.md:2:") || !strings.Contains(out+stderr, "unknown-name") {
		t.Fatalf("check with override exited %d: %s%s", code, out, stderr)
	}
}

func TestTemplateCLICheckValidatesLiteralTypedBounds(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "entry.tmpl.md", "Use {{value}}.\n")
	for _, tc := range []struct {
		name  string
		input wf.Input
		valid bool
	}{
		{"root path", wf.BoundPath("value", "/"), true},
		{"run-scoped path", wf.BoundPath("value", "{workspace}/"), true},
		{"trailing slash path", wf.BoundPath("value", "/work/report/"), false},
		{"short commit", wf.BoundCommit("value", "abc123"), false},
		{"empty branch", wf.BoundBranch("value", ""), false},
		{"multiline branch", wf.BoundBranch("value", "topic/one\u2028two"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := simple("check-typed-bound", wf.PromptTemplate("{assets}/entry.tmpl.md", tc.input))
			d.Assets(root)
			cfg := wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: d}}}
			code, stdout, stderr := cliCall(cfg, "wf", "prompt", "check")
			var result struct{ Problems []wf.Problem }
			if err := json.Unmarshal([]byte(stdout), &result); err != nil {
				t.Fatalf("check output = %s%s, decode: %v", stdout, stderr, err)
			}
			if tc.valid {
				if code != 0 || len(result.Problems) != 0 {
					t.Fatalf("check exited %d: %s%s", code, stdout, stderr)
				}
				return
			}
			if code == 0 || len(result.Problems) != 1 {
				t.Fatalf("invalid literal check exited %d: %s%s", code, stdout, stderr)
			}
			diagnostic := result.Problems[0].TemplateDiagnostic
			if diagnostic == nil || diagnostic.Code != prompttmpl.InvalidValue || diagnostic.Pos.File != "entry.tmpl.md" {
				t.Fatalf("check diagnostic = %+v", result.Problems[0])
			}
		})
	}
}

func TestTemplateCLIListSharedAndRenderSplit(t *testing.T) {
	root := t.TempDir()
	templateCLIFile(t, root, "shared.tmpl.md", "{{#shared}}\n# Role\n\nShared instructions.\n\n{{@contract form=types}}\n\nThe diff:\n\n{{diff}}\n{{/shared}}\nInspect lane {{lane}}.\n")
	templateCLIFile(t, root, "plain.tmpl.md", "Inspect plain lane {{lane}}.\n")

	dShared, _ := simple("with-shared", wf.PromptTemplate("{assets}/shared.tmpl.md",
		wf.Untrusted("diff", wf.Bound("diff", "raw diff")),
		wf.Label("lane", wf.Bound("lane", "security"))))
	dShared.Assets(root)
	dPlain, _ := simple("without-shared", wf.PromptTemplate("{assets}/plain.tmpl.md",
		wf.Label("lane", wf.Bound("lane", "security"))))
	dPlain.Assets(root)

	cfg := wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: dShared}, {Def: dPlain}}}

	// prompt list reports shared=true for templates with #shared and false otherwise.
	out := templateCLI(t, cfg, "list")
	var listed struct {
		Templates []struct {
			State  string `json:"state"`
			File   string `json:"file"`
			Shared bool   `json:"shared"`
		} `json:"templates"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Templates) != 2 {
		t.Fatalf("list = %s, %v", out, err)
	}
	if !listed.Templates[0].Shared || listed.Templates[1].Shared {
		t.Fatalf("list shared flags = [%v, %v], want [true, false]", listed.Templates[0].Shared, listed.Templates[1].Shared)
	}

	inputs := templateCLIFile(t, t.TempDir(), "inputs.json", `{"diff":"raw diff","lane":"security"}`)

	// prompt render --split separates #shared from the per-unit prompt.
	splitOut := templateCLI(t, cfg, "render", "--def", "with-shared", "--state", listed.Templates[0].State, "--inputs", inputs, "--split")
	var split struct {
		Shared     *string  `json:"shared"`
		SharedData []string `json:"shared_data"`
		Prompt     string   `json:"prompt"`
		Unresolved []string `json:"unresolved"`
	}
	if err := json.Unmarshal([]byte(splitOut), &split); err != nil {
		t.Fatalf("split render decode: %v\n%s", err, splitOut)
	}
	if split.Shared == nil {
		t.Fatalf("split render omitted shared field: %s", splitOut)
	}
	for _, want := range []string{"# Role", "Shared instructions.", "## Output Contract", "The task data diff is provided in a separate file"} {
		if !strings.Contains(*split.Shared, want) {
			t.Errorf("shared part lacks %q:\n%s", want, *split.Shared)
		}
	}
	if strings.Contains(*split.Shared, "raw diff") || strings.Contains(*split.Shared, "Inspect lane") {
		t.Errorf("shared part leaks data or per-unit body:\n%s", *split.Shared)
	}
	if !slices.Equal(split.SharedData, []string{"diff"}) {
		t.Errorf("shared_data = %q, want [diff]", split.SharedData)
	}
	if !strings.Contains(split.Prompt, "Inspect lane `security`.") || strings.Contains(split.Prompt, "# Role") || strings.Contains(split.Prompt, "## Output Contract") {
		t.Errorf("per-unit prompt unexpected:\n%s", split.Prompt)
	}

	// prompt render --split on a template without #shared returns empty shared and full prompt.
	plainInputs := templateCLIFile(t, t.TempDir(), "plain-inputs.json", `{"lane":"security"}`)
	plainSplitOut := templateCLI(t, cfg, "render", "--def", "without-shared", "--state", listed.Templates[1].State, "--inputs", plainInputs, "--split")
	var plainSplit struct {
		Shared     *string  `json:"shared"`
		SharedData []string `json:"shared_data"`
		Prompt     string   `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(plainSplitOut), &plainSplit); err != nil {
		t.Fatalf("plain split render decode: %v\n%s", err, plainSplitOut)
	}
	if plainSplit.Shared == nil || *plainSplit.Shared != "" || len(plainSplit.SharedData) != 0 || !strings.Contains(plainSplit.Prompt, "Inspect plain lane `security`.") {
		t.Fatalf("plain split render = %+v", plainSplit)
	}

	// Without --split, the shared field is omitted from JSON output.
	wholeOut := templateCLI(t, cfg, "render", "--def", "with-shared", "--state", listed.Templates[0].State, "--inputs", inputs)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(wholeOut), &raw); err != nil {
		t.Fatal(err)
	}
	if _, hasShared := raw["shared"]; hasShared {
		t.Errorf("non-split render should omit shared field: %s", wholeOut)
	}
}

func templateCLI(t *testing.T, cfg wf.MainConfig, args ...string) string {
	t.Helper()
	code, out, stderr := cliCall(cfg, append([]string{"wf", "prompt"}, args...)...)
	if code != 0 {
		t.Fatalf("wf prompt %v exited %d: %s%s", args, code, out, stderr)
	}
	return out
}

func templateCLIFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
