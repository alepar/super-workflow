package wf

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

// RuleTemplateModelDeferred identified model selectors before claim pinning.
//
// Deprecated: the checker now supports model selectors.
const RuleTemplateModelDeferred prompttmpl.Code = "model-selector-deferred"

type templateSpec struct {
	section string
	err     error
}

// PromptTemplate declares a typed Markdown prompt under the definition's
// assets root. Use a source such as "{assets}/review.tmpl.md".
func PromptTemplate(file string, inputs ...Input) Prompt {
	p := Prompt{path: file, template: &templateSpec{}}
	for i, input := range inputs {
		if input == nil {
			p.template.err = fmt.Errorf("prompt template input %d is nil", i+1)
			continue
		}
		p.inputs = append(p.inputs, input)
	}
	return p
}

// Section selects one named section of a PromptTemplate. Without a section,
// the whole template renders.
func (p Prompt) Section(name string) Prompt {
	if p.template == nil || p.item != nil {
		p.template = &templateSpec{err: errors.New("Section requires a fixed PromptTemplate")}
		return p
	}
	t := *p.template
	t.section = name
	if name == "" {
		t.err = errors.New("Section requires a name")
	}
	p.template = &t
	return p
}

// PromptTemplateFor selects a section for each item of a Typed child. The
// selector runs when rendering the item. Static checks cover every candidate.
func PromptTemplateFor[I any](sel func(I) string, file string, sections []string, inputs ...Input) Prompt {
	p := PromptTemplate(file, inputs...)
	p.item = reflect.TypeFor[I]()
	p.candidates = slices.Clone(sections)
	if sel != nil {
		p.sel = func(item any) string { return sel(item.(I)) }
	}
	return p
}

func (p Prompt) templateSections() []string {
	if p.item != nil {
		return p.candidates
	}
	return []string{p.template.section}
}

func (p Prompt) selectTemplateSection(item any) (string, error) {
	if p.item == nil {
		return p.template.section, nil
	}
	if p.sel == nil {
		return "", fmt.Errorf("%w: PromptTemplateFor has no selector", ErrRejected)
	}
	section := p.sel(item)
	if !slices.Contains(p.candidates, section) {
		return "", fmt.Errorf("%w: PromptTemplateFor selected undeclared section %q", ErrRejected, section)
	}
	return section, nil
}

func templateEntries(n *node, p Prompt) ([]prompttmpl.Entry, error) {
	if p.template.err != nil {
		return nil, p.template.err
	}
	ref, err := form.Parse[form.TemplateAssetRef](p.path)
	if err != nil {
		return nil, err
	}
	if p.item != nil && (p.sel == nil || p.item != n.def.input || len(p.candidates) == 0) {
		return nil, errors.New("PromptTemplateFor requires a selector, a Typed child of the selector's type, and section candidates")
	}
	file := form.TemplatePathOf(ref).String()
	var entries []prompttmpl.Entry
	seen := map[string]bool{}
	for _, section := range p.templateSections() {
		if p.item != nil && section == "" {
			return nil, errors.New("PromptTemplateFor candidates must name sections")
		}
		if seen[section] {
			return nil, fmt.Errorf("section candidate %q is listed twice", section)
		}
		seen[section] = true
		entries = append(entries, prompttmpl.Entry{File: file, Section: section})
	}
	return entries, nil
}

type checkedTemplate struct {
	entry    string
	sections []string
	sources  map[string]string
	includes []string
	families []string
	schema   prompttmpl.Schema
	programs map[string]*prompttmpl.Program
}

func captureTemplate(n *node, assets assetFS) (*checkedTemplate, *prompttmpl.Set, []prompttmpl.ModelSelector, error) {
	p := n.kind.(*agentKind).prompt
	t := &checkedTemplate{sources: map[string]string{}}
	entries, err := templateEntries(n, p)
	if err != nil {
		return t, nil, nil, prompttmpl.Diagnostic{
			Code: prompttmpl.InvalidSource, Pos: prompttmpl.Position{File: p.path, Line: 1, Column: 1},
			Message: err.Error(),
		}
	}
	t.entry = entries[0].File
	t.sections = slices.Clone(p.templateSections())
	if h := onTemplateParseHook; h != nil {
		h(t.entry)
	}
	set, selectors, diagnostics := prompttmpl.ParseReachable(entries, func(file string) (string, error) {
		data, err := assets.ReadFile(file)
		if err != nil {
			return "", err
		}
		t.sources[file] = string(data)
		return t.sources[file], nil
	})
	for _, file := range slices.Sorted(maps.Keys(t.sources)) {
		if file != t.entry {
			t.includes = append(t.includes, file)
		}
	}
	return t, set, selectors, joinTemplateDiagnostics(diagnostics)
}

func joinTemplateDiagnostics(ds []prompttmpl.Diagnostic) error {
	errs := make([]error, 0, len(ds))
	for _, d := range ds {
		errs = append(errs, d)
	}
	return errors.Join(errs...)
}

func loadTemplate(n *node, assets assetFS) (*checkedTemplate, error) {
	t, set, selectors, err := captureTemplate(n, assets)
	if err != nil {
		return t, err
	}
	t.schema, err = templateInputSchema(n)
	if err != nil {
		return t, prompttmpl.Diagnostic{
			Code: prompttmpl.InvalidSchema, Pos: prompttmpl.Position{File: t.entry, Line: 1, Column: 1},
			Message: err.Error(),
		}
	}
	t.schema.Families = templateModelFamilies
	t.schema.Classes = templateModelClasses
	families := map[string]bool{}
	for _, selector := range selectors {
		if selector.Key == "@model" {
			for _, family := range selector.Arms {
				families[family] = true
			}
		}
	}
	t.families = slices.Sorted(maps.Keys(families))
	t.programs = make(map[string]*prompttmpl.Program, len(t.sections))
	var problems []error
	for _, section := range t.sections {
		p, ds := set.Check(prompttmpl.Entry{File: t.entry, Section: section}, t.schema)
		if err := joinTemplateDiagnostics(ds); err != nil {
			problems = append(problems, err)
			continue
		}
		t.programs[section] = p
	}
	return t, errors.Join(problems...)
}

func openTemplateAssets(root string) (assetFS, func()) {
	if root == "" {
		return failedAssets{err: errors.New("declare Assets(root)")}, func() {}
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return failedAssets{err: err}, func() {}
	}
	return confinedAssets{r: r}, func() { _ = r.Close() }
}

func loadTemplateAt(n *node, root string) (*checkedTemplate, error) {
	assets, closeRoot := openTemplateAssets(root)
	defer closeRoot()
	if t, ok := lookupCheckedTemplateCache(n, root, assets); ok {
		return t, nil
	}
	t, err := loadTemplate(n, assets)
	if err == nil {
		storeCheckedTemplateCache(n, root, assets, t)
	}
	return t, err
}

// templateAssetView provides the captured bytes to the hash for the source
// entry it is about to render. Legacy reads still use their original asset FS.
type templateAssetView struct {
	assetFS
	templates assetFS
}

type forkTemplateAssets struct {
	assetFS
	cycle *cycle
	root  string
	err   error
}

func (f *forkTemplateAssets) ReadFile(name string) ([]byte, error) {
	if f.err == nil {
		f.err = f.cycle.checkForkFile(filepath.Join(f.root, name), "prompt template source")
	}
	if f.err != nil {
		return nil, f.err
	}
	return f.assetFS.ReadFile(name)
}

func (c *cycle) checkedTemplate(in *instance, n *node) (*checkedTemplate, error) {
	root, _ := c.scope(in).lookup("assets")
	confined, closeRoot := openTemplateAssets(root)
	defer closeRoot()
	if t, ok := lookupCheckedTemplateCache(n, root, confined); ok {
		if root != "" && len(c.forkSources()) != 0 {
			for _, name := range slices.Sorted(maps.Keys(t.sources)) {
				if err := c.checkForkFile(filepath.Join(root, name), "prompt template source"); err != nil {
					return nil, err
				}
			}
		}
		if c.st.hash != "" {
			roots := c.selectedAssetRoots(c.st.def)
			sum, herr := definitionHashAssetsChecked(c.st.def, roots)
			if herr != nil {
				return nil, herr
			}
			if sum != c.st.hash {
				return nil, fmt.Errorf("%w: run %s pinned other template bytes (or another definition)", ErrDefChanged, c.run)
			}
		}
		return t, nil
	}
	assets := &cachedTemplateAssets{assetFS: confined, reads: map[string]templateAssetRead{}}
	var source assetFS = assets
	var fork *forkTemplateAssets
	if root != "" && len(c.forkSources()) != 0 {
		fork = &forkTemplateAssets{assetFS: assets, cycle: c, root: root}
		source = fork
	}
	t, err := loadTemplate(n, source)
	if fork != nil && fork.err != nil {
		return nil, fork.err
	}
	if err == nil {
		storeCheckedTemplateCache(n, root, confined, t)
	}
	if c.st.hash != "" {
		roots := c.selectedAssetRoots(c.st.def)
		sum, herr := definitionHashAssetsInChecked(c.st.def, roots, func(dir string) assetFS {
			regular := hostAssets(dir)
			if dir != root {
				return regular
			}
			return templateAssetView{assetFS: regular, templates: assets}
		})
		if herr != nil {
			return nil, herr
		}
		if sum != c.st.hash {
			return nil, fmt.Errorf("%w: run %s pinned other template bytes (or another definition)", ErrDefChanged, c.run)
		}
	}
	return t, err
}

// CheckTemplates checks the definition's typed templates and literal typed
// bound inputs without resolving run scope or calling selectors.
func CheckTemplates(d *Def) []Problem {
	return checkTemplatesAt(d, assetRoots(d, ""))
}

func checkTemplatesAt(d *Def, roots map[string]string) []Problem {
	var out []Problem
	var walk func(DefView, string)
	walk = func(v DefView, prefix string) {
		key := prefix + v.Name
		for _, s := range v.States {
			k, ok := s.node.kind.(*agentKind)
			if !ok || k.prompt.template == nil {
				continue
			}
			if err := templateOptionScope(s.node, d); err != nil {
				out = append(out, templateProblems(s.Path, err)...)
				continue
			}
			t, err := loadTemplateAt(s.node, roots[key])
			out = append(out, templateProblems(s.Path, err)...)
			if err == nil {
				out = append(out, templateBoundLiteralProblems(k.prompt.inputs, s.Path, t.entry)...)
			}
			out = append(out, templateFenceNotes(s.node, s.Path, roots[key])...)
		}
		for _, child := range v.Children {
			walk(child, key+"/")
		}
	}
	walk(inspectStructure(d), "")
	return out
}

func templateBoundLiteralProblems(inputs []Input, state, entry string) []Problem {
	var problems []Problem
	for _, in := range inputs {
		d := in.inputRef()
		if d.typed.boundKind == 0 {
			continue
		}
		value := boundPromptText(d.tmpl)
		if bindPattern.MatchString(value) {
			continue
		}
		if _, err := templateBoundWireValue(d.typed.boundKind, value); err != nil {
			problems = append(problems, templateProblems(state, prompttmpl.Diagnostic{
				Code:    prompttmpl.InvalidValue,
				Pos:     prompttmpl.Position{File: entry, Line: 1, Column: 1},
				Message: fmt.Sprintf("template input %q: %v", templateInputName(d), err),
			})...)
		}
	}
	return problems
}

func templateProblems(state string, err error) []Problem {
	if err == nil {
		return nil
	}
	if many, ok := err.(interface{ Unwrap() []error }); ok {
		var out []Problem
		for _, item := range many.Unwrap() {
			out = append(out, templateProblems(state, item)...)
		}
		return out
	}
	p := Problem{Rule: RulePromptTemplate, Path: state, Msg: err.Error()}
	var d prompttmpl.Diagnostic
	if errors.As(err, &d) {
		p.TemplateDiagnostic = &d
	}
	return []Problem{p}
}

type templateView struct {
	Sections []string
	Schema   prompttmpl.Schema
	Sources  []templateInputOrigin
	Contract string
}

func templateViewOf(n *node) *templateView {
	p := n.kind.(*agentKind).prompt
	schema, _ := templateInputSchema(n)
	return &templateView{
		Sections: slices.Clone(p.templateSections()),
		Schema:   schema,
		Sources:  templateInputSources(n),
		Contract: templateContractFingerprint(n),
	}
}

func templateAssetFiles(root string, backing assetFS) (assetFS, func()) {
	assets, closeRoot := backing, func() {}
	switch fsys := backing.(type) {
	case hostAssets:
		assets, closeRoot = openTemplateAssets(root)
	case templateAssetView:
		assets = fsys.templates
	}
	return &cachedTemplateAssets{assetFS: assets, reads: map[string]templateAssetRead{}}, closeRoot
}

type cachedTemplateAssets struct {
	assetFS
	reads map[string]templateAssetRead
}

type templateAssetRead struct {
	bytes []byte
	err   error
}

func (c *cachedTemplateAssets) ReadFile(name string) ([]byte, error) {
	r, ok := c.reads[name]
	if !ok {
		r.bytes, r.err = c.assetFS.ReadFile(name)
		c.reads[name] = r
	}
	return r.bytes, r.err
}
