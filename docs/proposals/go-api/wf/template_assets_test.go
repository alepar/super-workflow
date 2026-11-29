package wf_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func TestTemplateGraphPinsOnlyReachableSources(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "{{#section chosen}}\n{{> included}}\n{{/section}}\n{{#section other}}\n{{> unrelated}}\n{{/section}}\n")
	writeFile(t, root, "included.tmpl.md", "{{> nested}}\n")
	writeFile(t, root, "nested.tmpl.md", "Nested body.\n")
	writeFile(t, root, "unrelated.tmpl.md", "Other body.\n")
	d, _ := simple("template-graph", wf.PromptTemplate("{assets}/entry.tmpl.md").Section("chosen"))
	d.Assets(root)
	if ps := wf.CheckTemplates(d); len(ps) != 0 {
		t.Fatal(ps)
	}
	before := d.Hash()
	if got := wf.Inspect(d).Assets; len(got) != 3 || got["entry.tmpl.md"] == "" || got["included.tmpl.md"] == "" || got["nested.tmpl.md"] == "" {
		t.Fatalf("assets = %v, want the selected template and both of its includes", got)
	}
	writeFile(t, root, "unrelated.tmpl.md", "Changed unrelated body.\n")
	if got := d.Hash(); got != before {
		t.Fatal("unused section's include changed the hash")
	}
	writeFile(t, root, "nested.tmpl.md", "Changed nested body.\n")
	if got := d.Hash(); got == before {
		t.Fatal("nested include did not change the hash")
	}
}

func TestTemplateLintDoesNotFollowEscapingLink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "{{> included}}\n")
	writeFile(t, outside, "outside.tmpl.md", "Outside data.\n")
	if err := os.Symlink(filepath.Join(outside, "outside.tmpl.md"), filepath.Join(root, "included.tmpl.md")); err != nil {
		t.Fatal(err)
	}
	d, _ := simple("template-symlink", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	d.Assets(root)
	ps := wf.CheckTemplates(d)
	if !slices.ContainsFunc(ps, func(p wf.Problem) bool {
		return p.Rule == wf.RulePromptTemplate && strings.Contains(p.Msg, "included.tmpl.md")
	}) {
		t.Fatalf("lint accepted out-of-root include: %v", ps)
	}
}

func TestTemplateLintChecksModelMatchesInAnInclude(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "{{> child}}\n")
	writeFile(t, root, "child.tmpl.md", "{{#match @model}}\n{{#when claude}}\nClaude\n{{#otherwise}}\nOther\n{{/match}}\n")
	d, _ := simple("template-model", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	d.Assets(root)
	if ps := wf.CheckTemplates(d); len(ps) != 0 {
		t.Fatalf("lint rejected a supported family in an included template: %v", ps)
	}
	writeFile(t, root, "child.tmpl.md", "{{#match @class}}\n{{#when high}}\nHigh\n{{/match}}\n")
	ps := wf.CheckTemplates(d)
	if len(ps) != 2 {
		t.Fatalf("lint = %v, want invalid case and missing otherwise", ps)
	}
	for _, p := range ps {
		if p.TemplateDiagnostic == nil || p.TemplateDiagnostic.Code != prompttmpl.EnumCoverage || p.TemplateDiagnostic.Pos.File != "child.tmpl.md" {
			t.Fatalf("lint = %v, want model match error in the included template", p)
		}
	}
}

func TestTemplateForChecksCandidatesWithoutCallingSelector(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "{{#section first}}\nFirst\n{{/section}}\n")
	candidates := []string{"first", "missing"}
	d, _ := simple("template-for-lint", wf.PromptTemplateFor(func(item pfItem) string {
		t.Fatal("a static walk invoked the selector")
		return item.Lane
	}, "{assets}/entry.tmpl.md", candidates))
	wf.Typed[pfItem, pfRes](d.Assets(root))
	candidates[1] = "first"
	_ = d.Hash()
	ps := wf.CheckTemplates(d)
	if !slices.ContainsFunc(ps, func(p wf.Problem) bool {
		return p.Rule == wf.RulePromptTemplate && strings.Contains(p.Msg, "missing")
	}) {
		t.Fatalf("static check did not verify all declared sections: %v", ps)
	}
}

func TestTemplateIncludeIsAnAssetOfThePinnedRun(t *testing.T) {
	declared, pinned := t.TempDir(), t.TempDir()
	for root, text := range map[string]string{declared: "Declared body.", pinned: "Pinned body."} {
		writeFile(t, root, "main.tmpl.md", "{{> included}}\n")
		writeFile(t, root, "included.tmpl.md", text)
	}
	d, _ := simple("template-pin", wf.PromptTemplate("{assets}/main.tmpl.md"))
	d.Assets(declared)
	state := t.TempDir()
	run := startRun(t, d, state, pinned)
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	assets, _, err := wf.ResolveAssets(cfg, []string{"--state-dir", state, "--run-id", string(run)})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := assets.Read("included.tmpl.md"); err != nil || string(got) != "Pinned body." {
		t.Fatalf("read included template = %q, %v", got, err)
	}
	writeFile(t, pinned, "included.tmpl.md", "Changed body.")
	if _, err := assets.Read("included.tmpl.md"); err == nil || !strings.Contains(err.Error(), "adopt") {
		t.Fatalf("served changed template: %v", err)
	}
}

func TestTemplateNilInputGetsDeclarationDiagnostic(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "Body.\n")
	d, _ := simple("template-nil", wf.PromptTemplate("{assets}/entry.tmpl.md", nil))
	d.Assets(root)
	ps := wf.CheckTemplates(d)
	if !slices.ContainsFunc(ps, func(p wf.Problem) bool {
		return p.Rule == wf.RulePromptTemplate && strings.Contains(p.Msg, "input 1 is nil")
	}) {
		t.Fatalf("template check = %v, want a nil input diagnostic", ps)
	}
}

func TestReplayUsesTypedTemplateIncludesFromTheRecordedRoot(t *testing.T) {
	declared, pinned := t.TempDir(), t.TempDir()
	for root, text := range map[string]string{declared: "Declared body.", pinned: "Pinned body."} {
		writeFile(t, root, "main.tmpl.md", "{{> included}}\n")
		writeFile(t, root, "included.tmpl.md", text)
	}
	d, _ := simple("replay-template-pin", wf.PromptTemplate("{assets}/main.tmpl.md"))
	d.Assets(declared)
	state := t.TempDir()
	runDir := func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) }
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Workspace: t.TempDir(), StateRoot: state, Assets: pinned, RunDir: runDir,
	})
	run := h.run(d, nil)
	if st := h.drive(run, map[string][]string{"eA": {`{}`}}); st.Phase != wf.RunEnded {
		t.Fatalf("recorded run = %+v, want ended", st)
	}
	report, err := wf.Replay(h.records(run), d, runDir(run))
	if err != nil || report.Stop.Kind != "ended" || report.Then != report.Now || len(report.Differences) != 0 {
		t.Fatalf("replay of pinned templates: %v\n%s", err, report)
	}
}

func TestTemplateBoundPathChangesHashUnderSamePresentation(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "Read {{file}}.\n")
	makeDef := func(in wf.Input) *wf.Def {
		d, _ := simple("template-hash-bound-path", wf.PromptTemplate("{assets}/entry.tmpl.md", wf.Label("file", in)))
		return d.Assets(root)
	}
	text := makeDef(wf.Bound("input", "{workspace}/report.md"))
	path := makeDef(wf.BoundPath("input", "{workspace}/report.md"))
	if text.Hash() == path.Hash() {
		t.Fatal("definition hash ignored the path semantics of the BoundPath source")
	}
}

func TestTemplateBoundRevisionKindsChangeHashUnderSamePresentation(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "Review {{revision}}.\n")
	hashes := map[string]bool{}
	for _, in := range []wf.Input{wf.Bound("input", "{revision}"), wf.BoundCommit("input", "{revision}"), wf.BoundBranch("input", "{revision}")} {
		d, _ := simple("template-hash-bound-revision", wf.PromptTemplate("{assets}/entry.tmpl.md", wf.Label("revision", in)))
		hash := d.Assets(root).Hash()
		if hashes[hash] {
			t.Fatal("definition hash ignored the source kind of a labelled input")
		}
		hashes[hash] = true
	}
}
