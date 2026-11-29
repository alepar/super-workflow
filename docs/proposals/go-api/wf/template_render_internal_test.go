package wf

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

type templateAssemblyState struct{}

type templateAssemblyResult struct {
	Verdict string `json:"verdict" description:"Evidence review outcome"`
}

func templateProgram(t *testing.T, text string, schema prompttmpl.Schema) *checkedTemplate {
	t.Helper()
	sources, issues := prompttmpl.Parse(map[string]string{"test.tmpl.md": text})
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	program, issues := sources.Check(prompttmpl.Entry{File: "test.tmpl.md"}, schema)
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	return &checkedTemplate{schema: schema, programs: map[string]*prompttmpl.Program{"": program}}
}

func templateFixtureSource(values prompttmpl.Values) prompttmpl.ValueSource {
	return func(name string) (json.RawMessage, bool, error) {
		value, ok := values[name]
		return value, ok, nil
	}
}

func TestTemplateAssemblyPlacesContractOnce(t *testing.T) {
	d := New("template-parts")
	n := NewAgent[templateAssemblyState, templateAssemblyResult](d).node()
	program := templateProgram(t, "Work.\n\n{{@contract}}\n\nFinish.\n", prompttmpl.Schema{})
	artifacts := templateArtifactBlock([]templateArtifact{{Name: "report", Path: "/out/report"}})
	out, err := assembleTemplate(n, program, "", templateFixtureSource(nil), templateRenderContext{
		workspace: "/work", output: "/out/result.json", submit: "wf done --claim token", artifacts: &artifacts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.Prompt, `"verdict"`) != 2 {
		t.Fatalf("expected one properties/required definition\n%s", out.Prompt)
	}
	for _, word := range []string{"## Output Contract", "Finish.", "## Artifacts", "## Submission", "wf done --claim token"} {
		_, tail, ok := strings.Cut(out.Prompt, word)
		if !ok {
			t.Fatalf("missing or misplaced %q", word)
		}
		out.Prompt = tail
	}
	if len(out.Unresolved) != 0 {
		t.Fatalf("live slots unresolved: %v", out.Unresolved)
	}
}

func TestTemplateAssemblyOfflineReportsUnresolvedSlots(t *testing.T) {
	d := New("template-preview")
	n := NewAgent[templateAssemblyState, templateAssemblyResult](d).node()
	program := templateProgram(t, "Start.\n{{@submission}}\nContinue.\n", prompttmpl.Schema{})
	out, err := assembleTemplate(n, program, "", templateFixtureSource(nil), templateRenderContext{})
	if err != nil {
		t.Fatal(err)
	}
	want := []prompttmpl.SlotKind{prompttmpl.SubmissionSlot, prompttmpl.ArtifactsSlot}
	if !reflect.DeepEqual(out.Unresolved, want) || strings.Contains(out.Prompt, "wf done") {
		t.Fatalf("offline render supplied fake context: %#v", out)
	}
	slots := []prompttmpl.SlotKind{}
	for _, part := range out.Parts {
		if part.Slot.Kind != 0 {
			slots = append(slots, part.Slot.Kind)
		}
	}
	if !reflect.DeepEqual(slots, want) {
		t.Fatalf("unresolved slots lost their placement: %+v", out.Parts)
	}
}

func TestTemplateAssemblySubmissionGuidance(t *testing.T) {
	d := New("template-submission")
	n := NewAgent[templateAssemblyState, templateAssemblyResult](d).node()
	program := templateProgram(t, "Work.\n\n{{@submission}}\n", prompttmpl.Schema{})
	const worktreeWarning = "A result file left in a worktree stops its removal."
	for _, tc := range []struct {
		name, output, guidance string
	}{
		{"outside worktree", "", worktreeWarning},
		{"allocated file", "/out/result.json", "Write your result as JSON to this allocated output file: /out/result.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := assembleTemplate(n, program, "", templateFixtureSource(nil), templateRenderContext{
				workspace: "/work", output: tc.output, submit: "wf done --claim token",
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.Prompt, tc.guidance) {
				t.Fatalf("submission guidance %q missing from prompt:\n%s", tc.guidance, out.Prompt)
			}
			if tc.output != "" && strings.Contains(out.Prompt, worktreeWarning) {
				t.Fatalf("allocated submission included worktree warning:\n%s", out.Prompt)
			}
		})
	}
}

func TestTemplateInputsSlotUsesOnlyStaticallyUnusedValues(t *testing.T) {
	d := New("template-unused")
	n := NewAgent[templateAssemblyState, templateAssemblyResult](d).node()
	schema := prompttmpl.Schema{Inputs: map[string]prompttmpl.Field{
		"switch": {Type: &prompttmpl.Type{Kind: prompttmpl.Flag}},
		"hidden": {Type: &prompttmpl.Type{Kind: prompttmpl.UntrustedText}},
		"extra":  {Type: &prompttmpl.Type{Kind: prompttmpl.UntrustedText}},
	}}
	program := templateProgram(t, "{{#if switch}}\n{{hidden}}\n{{/if}}\n{{@inputs}}\n", schema)
	var reached []string
	source := func(name string) (json.RawMessage, bool, error) {
		reached = append(reached, name)
		return templateFixtureSource(prompttmpl.Values{"switch": []byte("false"), "extra": []byte(`"extra data"`)})(name)
	}
	out, err := assembleTemplate(n, program, "", source, templateRenderContext{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reached, []string{"switch", "extra"}) || !strings.Contains(out.Prompt, "extra data") {
		t.Fatalf("reached %v, rendered %q", reached, out.Prompt)
	}
}

func TestComposedTemplateOptionsBelongToRunRoot(t *testing.T) {
	type options struct{ Enabled bool }
	root := New("template-root").Assets(t.TempDir())
	if err := os.WriteFile(filepath.Join(root.assets, "entry.tmpl.md"), []byte("{{#if Enabled}}Enabled{{/if}}"), 0600); err != nil {
		t.Fatal(err)
	}
	child := New("template-child")
	field := Field(Options[options](child), func(o *options) *bool { return &o.Enabled })
	a := NewAgent[templateAssemblyState, templateAssemblyResult](child)
	a.Spec(PromptTemplate("{assets}/entry.tmpl.md", field), RetryPolicy[templateAssemblyState]{})
	NewSub[templateAssemblyState](root, Typed[struct{}, struct{}](child), func(Ctx) struct{} { return struct{}{} })
	for _, issues := range [][]Problem{CheckTemplates(root), root.Lint()} {
		found := false
		for _, issue := range issues {
			found = found || strings.Contains(issue.Msg, "belongs to the run's root")
		}
		if !found {
			t.Fatalf("child-owned run options passed template checks: %v", issues)
		}
	}
}
