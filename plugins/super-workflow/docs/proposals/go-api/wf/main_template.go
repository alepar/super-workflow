package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

// templateCommand recognizes only the new leading subverbs. In a named
// binary, the legacy run and child flags are still parsed under wf prompt.
func templateCommand(cfg MainConfig, args []string) (verb string, rest []string, ok bool) {
	if cfg.named() {
		if len(args) == 0 || args[0] != "wf" {
			return "", nil, false
		}
		args = args[1:]
	}
	if len(args) >= 2 && args[0] == "prompt" {
		switch args[1] {
		case "check", "list", "render":
			if !promptUsesRunArguments(cfg, args[2:]) {
				return args[1], args[2:], true
			}
		}
	}
	return "", nil, false
}

// A leading inspection name can also be a positional run ID in the
// unnamed CLI, or a unit name under a named CLI. Parse the remaining
// arguments with the run verb's flags, then distinguish the arguments
// that inspection can also accept.
func promptUsesRunArguments(cfg MainConfig, args []string) bool {
	if len(args) == 0 {
		return false
	}
	hasUnit := !cfg.named() && (args[0] == "" || args[0][0] != '-')
	if hasUnit {
		args = args[1:]
	}
	c := cli{cfg: cfg, stderr: io.Discard}
	var f flags
	fs := c.flagSet(Subcommand{Name: "prompt", define: promptFlagDefinitions}, &f)
	if cfg.named() {
		fs.Func("run-id", "run identifier", runIDFlag(&f.runID))
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return false
	}
	hasRunArgs := hasUnit
	fs.Visit(func(f *flag.Flag) {
		hasRunArgs = hasRunArgs || f.Name != "assets" && f.Name != "json"
	})
	return hasRunArgs
}

type promptTemplateFlags struct {
	def, assets, state, section, inputs, context, model, harness string
	split                                                        bool
}

func (c *cli) promptTemplateCommand(verb string, args []string) int {
	name := "prompt " + verb
	f := promptTemplateFlags{}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fs.StringVar(&f.def, "def", "", "registered definition name")
	fs.StringVar(&f.assets, "assets", "", "override the definition asset root")
	asJSON := fs.Bool("json", true, "print structured JSON output")
	if verb == "render" {
		fs.StringVar(&f.state, "state", "", "agent state name or qualified state path")
		fs.StringVar(&f.section, "section", "", "declared section to render")
		fs.StringVar(&f.inputs, "inputs", "", "path to the JSON object of input values")
		fs.StringVar(&f.context, "context", "", "path to the JSON object of trusted submission and artifact context")
		fs.StringVar(&f.model, "model", "", "concrete model ID for template variants")
		fs.StringVar(&f.harness, "harness", "", "harness name for model classification and template variants")
		fs.BoolVar(&f.split, "split", false, "render the #shared part separately from the per-unit prompt")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if !*asJSON {
		return c.failf(exitUsage, "%s: output is JSON", name)
	}
	if fs.NArg() != 0 {
		return c.failf(exitUsage, "%s: unexpected argument %q", name, fs.Arg(0))
	}
	if verb == "render" && f.state == "" {
		return c.failf(exitUsage, "%s: --state is required", name)
	}
	defs, err := c.promptTemplateDefs(f.def)
	if err != nil {
		return c.failf(exitUsage, "%s: %v", name, err)
	}
	var states []previewTemplateState
	for _, d := range defs {
		states = previewTemplateStates(states, inspectStructure(d), d, assetRoots(d, f.assets), "")
	}
	switch verb {
	case "check":
		var problems = []Problem{}
		for _, d := range defs {
			problems = append(problems, checkTemplatesAt(d, assetRoots(d, f.assets))...)
		}
		code := c.printJSON(struct {
			Checked  int       `json:"checked"`
			Problems []Problem `json:"problems"`
		}{len(states), problems})
		// A note (an author fence larger than a page) prints and does not
		// fail the check: only a paged run is affected.
		failed := slices.ContainsFunc(problems, func(p Problem) bool { return p.Severity != SeverityNote })
		if failed && code == exitOK {
			return exitCheckFailed
		}
		return code
	case "list":
		return c.listPromptTemplates(name, states)
	default:
		return c.previewPromptTemplate(name, states, f)
	}
}

func (c *cli) promptTemplateDefs(name string) ([]*Def, error) {
	if name == "" {
		defs := make([]*Def, 0, len(c.cfg.Defs))
		for _, reg := range c.cfg.Defs {
			defs = append(defs, reg.Def)
		}
		return defs, nil
	}
	reg := c.registration(name)
	if reg == nil {
		return nil, fmt.Errorf("unknown definition %q", name)
	}
	return []*Def{reg.Def}, nil
}

type previewTemplateState struct {
	node *node
	run  *Def
	path string
	root string
}

func previewTemplateStates(out []previewTemplateState, view DefView, run *Def, roots map[string]string, prefix string) []previewTemplateState {
	key := prefix + view.Name
	root := roots[key]
	for _, state := range view.States {
		if agent, ok := state.node.kind.(*agentKind); ok && agent.prompt.template != nil {
			out = append(out, previewTemplateState{node: state.node, run: run, path: state.Path, root: root})
		}
	}
	for _, child := range view.Children {
		out = previewTemplateStates(out, child, run, roots, key+"/")
	}
	return out
}

func (s previewTemplateState) load() (*checkedTemplate, error) {
	if err := templateOptionScope(s.node, s.run); err != nil {
		return nil, err
	}
	return loadTemplateAt(s.node, s.root)
}

type templateInputInfo struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Optional bool   `json:"optional,omitempty"`
}

type templateInfo struct {
	State    string              `json:"state"`
	File     string              `json:"file"`
	Sections []string            `json:"sections"`
	Includes []string            `json:"includes"`
	Inputs   []templateInputInfo `json:"inputs"`
	Families []string            `json:"families"`
	Shared   bool                `json:"shared"`
}

func (c *cli) listPromptTemplates(name string, states []previewTemplateState) int {
	rows := make([]templateInfo, 0, len(states))
	for _, state := range states {
		t, err := state.load()
		if err != nil {
			return c.failf(exitCheckFailed, "%s: %s: %v", name, state.path, err)
		}
		inputs := make([]templateInputInfo, 0, len(t.schema.Inputs))
		for _, name := range slices.Sorted(maps.Keys(t.schema.Inputs)) {
			binding := t.schema.Inputs[name]
			inputs = append(inputs, templateInputInfo{
				Name: name, Kind: binding.Type.Kind.String(), Optional: binding.Optional,
			})
		}
		hasShared := false
		for _, prog := range t.programs {
			if prog != nil && prog.HasShared() {
				hasShared = true
				break
			}
		}
		rows = append(rows, templateInfo{
			State: state.path, File: t.entry, Sections: append([]string{}, t.sections...),
			Includes: append([]string{}, t.includes...), Inputs: inputs, Families: append([]string{}, t.families...),
			Shared: hasShared,
		})
	}
	return c.printJSON(struct {
		Templates []templateInfo `json:"templates"`
	}{rows})
}

func findPreviewTemplate(states []previewTemplateState, name string) (previewTemplateState, error) {
	var found previewTemplateState
	for _, state := range states {
		if state.path == name {
			return state, nil
		}
		if state.node.name == name {
			if found.node != nil {
				return previewTemplateState{}, fmt.Errorf("state %q is ambiguous; specify --def or a qualified state path", name)
			}
			found = state
		}
	}
	if found.node == nil {
		return previewTemplateState{}, fmt.Errorf("unknown template state %q", name)
	}
	return found, nil
}

func (c *cli) previewPromptTemplate(name string, states []previewTemplateState, f promptTemplateFlags) int {
	state, err := findPreviewTemplate(states, f.state)
	if err != nil {
		return c.failf(exitUsage, "%s: %v", name, err)
	}
	t, err := state.load()
	if err != nil {
		return c.failf(exitCheckFailed, "%s: %s: %v", name, state.path, err)
	}
	section := f.section
	if section == "" && len(t.programs) == 1 {
		for candidate := range t.programs {
			section = candidate
		}
	}
	if _, ok := t.programs[section]; !ok {
		if section == "" {
			return c.failf(exitUsage, "%s: %s: --section is required for a prompt with multiple candidates", name, state.path)
		}
		return c.failf(exitUsage, "%s: %s: section %q is not a declared candidate", name, state.path, section)
	}

	var values prompttmpl.Values
	if f.inputs != "" {
		values, err = readTemplateObject[prompttmpl.Values](f.inputs)
		if err != nil {
			return c.failf(exitUsage, "%s: --inputs: %v", name, err)
		}
		for _, input := range slices.Sorted(maps.Keys(values)) {
			if _, ok := t.schema.Inputs[input]; !ok {
				return c.failf(exitUsage, "%s: undeclared input %q", name, input)
			}
		}
	}
	ctx, err := promptPreviewContext(state.node, f.context)
	if err != nil {
		return c.failf(exitUsage, "%s: --context: %v", name, err)
	}
	ctx.target = templateTarget(f.model, f.harness)
	modelClassInputs := map[string]bool{}
	forkedInputs := map[string]bool{}
	for _, in := range state.node.kind.(*agentKind).prompt.inputs {
		if in != nil {
			switch d := in.inputRef(); d.kind {
			case "model-class":
				modelClassInputs[templateInputName(d)] = true
			case "forked":
				forkedInputs[templateInputName(d)] = true
			}
		}
	}
	lookup := func(name string) (json.RawMessage, bool, error) {
		if value, ok := values[name]; ok {
			return value, true, nil
		}
		if modelClassInputs[name] {
			raw, _ := json.Marshal(resolveModelClass(f.model, f.harness))
			return raw, true, nil
		}
		if forkedInputs[name] {
			return json.RawMessage("false"), true, nil
		}
		return nil, false, nil
	}
	if f.split {
		program := t.programs[section]
		var sharedText string
		var sharedData []string
		if program != nil && program.HasShared() {
			parts, err := program.RenderShared(lookup, ctx.target)
			if err != nil {
				return c.failf(exitCheckFailed, "%s: %s: %v", name, state.path, err)
			}
			sharedText, sharedData, err = renderSharedParts(state.node, parts)
			if err != nil {
				return c.failf(exitCheckFailed, "%s: %s: %v", name, state.path, err)
			}
			ctx.target.OmitShared = true
		}
		result, err := assembleTemplate(state.node, t, section, lookup, ctx)
		if err != nil {
			return c.failf(exitCheckFailed, "%s: %s: %v", name, state.path, err)
		}
		out := previewTemplateOutput(result)
		out.Shared = &sharedText
		out.SharedData = sharedData
		return c.printJSON(out)
	}
	result, err := assembleTemplate(state.node, t, section, lookup, ctx)
	if err != nil {
		return c.failf(exitCheckFailed, "%s: %s: %v", name, state.path, err)
	}
	return c.printJSON(previewTemplateOutput(result))
}

type templatePreviewOutput struct {
	Shared     *string               `json:"shared,omitempty"`
	SharedData []string              `json:"shared_data,omitempty"`
	Prompt     string                `json:"prompt"`
	Parts      []templatePreviewPart `json:"parts"`
	Unresolved []string              `json:"unresolved,omitempty"`
}

type templatePreviewPart struct {
	Text string `json:"text,omitempty"`
	Slot string `json:"slot,omitempty"`
}

func previewTemplateOutput(result templateRenderResult) templatePreviewOutput {
	out := templatePreviewOutput{
		Prompt: result.Prompt,
		Parts:  make([]templatePreviewPart, 0, len(result.Parts)),
	}
	for _, part := range result.Parts {
		if part.Slot.Kind == 0 {
			out.Parts = append(out.Parts, templatePreviewPart{Text: part.Text})
		} else {
			out.Parts = append(out.Parts, templatePreviewPart{Slot: templateSlotName(part.Slot.Kind)})
		}
	}
	for _, kind := range result.Unresolved {
		out.Unresolved = append(out.Unresolved, templateSlotName(kind))
	}
	return out
}

func templateSlotName(kind prompttmpl.SlotKind) string {
	switch kind {
	case prompttmpl.ContractSlot:
		return "contract"
	case prompttmpl.SubmissionSlot:
		return "submission"
	case prompttmpl.InputsSlot:
		return "inputs"
	case prompttmpl.ArtifactsSlot:
		return "artifacts"
	default:
		return ""
	}
}

func readTemplateObject[T any](file string) (T, error) {
	var zero T
	raw, err := os.ReadFile(file)
	if err != nil {
		return zero, err
	}
	if !utf8.Valid(raw) {
		return zero, fmt.Errorf("%s: expected a UTF-8 JSON object", file)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var value *T
	if err := d.Decode(&value); err != nil {
		return zero, fmt.Errorf("%s: expected a JSON object: %w", file, err)
	}
	if value == nil {
		return zero, fmt.Errorf("%s: expected a JSON object", file)
	}
	if err := d.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return zero, fmt.Errorf("%s: expected a single JSON object", file)
	}
	return *value, nil
}

type previewTemplateContext struct {
	Workspace string            `json:"workspace"`
	Output    string            `json:"output"`
	Submit    sink.Argv         `json:"submit"`
	Artifacts map[string]string `json:"artifacts"`
}

func promptPreviewContext(n *node, file string) (templateRenderContext, error) {
	var result templateRenderContext
	declared := allocatedOf(n)
	if len(declared) == 0 {
		empty := ""
		result.artifacts = &empty
	}
	if file == "" {
		return result, nil
	}
	ctx, err := readTemplateObject[previewTemplateContext](file)
	if err != nil {
		return result, err
	}
	if ctx.Workspace != "" || ctx.Output != "" || ctx.Submit != nil {
		if ctx.Workspace == "" || len(ctx.Submit) == 0 || ctx.Submit[0] == "" {
			return result, errors.New("submission context needs workspace and a nonempty submit argv")
		}
		if _, err := form.Parse[form.AbsPath](ctx.Workspace); err != nil {
			return result, fmt.Errorf("workspace: %w", err)
		}
		if ctx.Output != "" {
			if _, err := form.Parse[form.AbsPath](ctx.Output); err != nil {
				return result, fmt.Errorf("output: %w", err)
			}
		}
		for i, arg := range ctx.Submit {
			if strings.ContainsFunc(arg, unicode.IsControl) {
				return result, fmt.Errorf("submit argv item %d contains a control character", i)
			}
			if err := sink.CheckArg(arg); err != nil {
				return result, fmt.Errorf("submit argv item %d: %w", i, err)
			}
		}
		result.workspace, result.output, result.submit = ctx.Workspace, ctx.Output, ctx.Submit.Line()
	}
	if ctx.Artifacts != nil {
		artifacts := make([]templateArtifact, 0, len(declared))
		for _, artifact := range declared {
			path, ok := ctx.Artifacts[artifact.name]
			if !ok {
				return result, fmt.Errorf("missing artifact path %q", artifact.name)
			}
			if _, err := form.Parse[form.AbsPath](path); err != nil {
				return result, fmt.Errorf("artifact %q: %w", artifact.name, err)
			}
			artifacts = append(artifacts, templateArtifact{Name: artifact.name, Path: path, Optional: artifact.optional})
		}
		if len(artifacts) != len(ctx.Artifacts) {
			return result, errors.New("artifact context contains an undeclared artifact")
		}
		block := templateArtifactBlock(artifacts)
		result.artifacts = &block
	}
	return result, nil
}
