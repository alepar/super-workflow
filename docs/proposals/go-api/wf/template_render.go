package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

// templateRenderContext holds the run-owned details an offline preview may
// omit. A nil artifacts pointer means allocation is unknown; an empty block
// means the state has no artifact paths to display.
type templateRenderContext struct {
	workspace, output, submit string
	fileSubmit                bool
	artifacts                 *string
	notes                     string
	returned                  json.RawMessage
	target                    prompttmpl.Target
}

type templateRenderResult struct {
	Prompt     string                `json:"prompt"`
	Parts      []prompttmpl.Part     `json:"parts"`
	Unresolved []prompttmpl.SlotKind `json:"unresolved,omitempty"`
}

// assembleTemplate is shared by live delivery and preview. An unresolved
// slot stays in Parts so a caller can identify both its kind and position.
func assembleTemplate(n *node, t *checkedTemplate, section string, source prompttmpl.ValueSource, ctx templateRenderContext) (templateRenderResult, error) {
	program, ok := t.programs[section]
	if !ok {
		return templateRenderResult{}, fmt.Errorf("template section %q was not checked", section)
	}
	rendered, err := program.RenderWith(source, ctx.target)
	if err != nil {
		return templateRenderResult{}, err
	}
	var out templateRenderResult
	var body strings.Builder
	var placed [prompttmpl.ArtifactsSlot + 1]bool
	write := func(text string) {
		if text != "" {
			body.WriteString(text)
			out.Parts = append(out.Parts, prompttmpl.Part{Text: text})
		}
	}
	fill := func(slot prompttmpl.Slot, appended bool) error {
		var text string
		var err error
		known := true
		switch slot.Kind {
		case prompttmpl.InputsSlot:
			text, err = templateInputsBlock(t.entry, t.schema, source, rendered.UnusedInputs, ctx.returned)
		case prompttmpl.ArtifactsSlot:
			known = ctx.artifacts != nil
			if known {
				text = *ctx.artifacts
			}
		case prompttmpl.ContractSlot:
			text, err = templateContractBlock(n, slot.Form)
		case prompttmpl.SubmissionSlot:
			known = ctx.workspace != "" && ctx.submit != ""
			if known {
				text = templateSubmissionBlock(ctx)
			}
		}
		if err != nil {
			return err
		}
		if !known {
			out.Unresolved = append(out.Unresolved, slot.Kind)
			out.Parts = append(out.Parts, prompttmpl.Part{Slot: slot})
		} else if text != "" {
			if appended && body.Len() != 0 {
				if rendered := body.String(); rendered[len(rendered)-1] == '\n' {
					write("\n")
				} else {
					write("\n\n")
				}
			}
			write(text)
		}
		if slot.Kind == prompttmpl.ArtifactsSlot && known && ctx.notes != "" {
			if text != "" {
				write("\n\n")
				write(ctx.notes)
			} else if appended && body.Len() != 0 {
				if rendered := body.String(); rendered[len(rendered)-1] == '\n' {
					write("\n")
				} else {
					write("\n\n")
				}
				write(ctx.notes)
			} else {
				write(ctx.notes)
			}
		}
		return nil
	}
	for _, part := range rendered.Parts {
		if part.Slot.Kind == 0 {
			write(part.Text)
			continue
		}
		placed[part.Slot.Kind] = true
		if err := fill(part.Slot, false); err != nil {
			return templateRenderResult{}, err
		}
	}
	for _, kind := range [...]prompttmpl.SlotKind{
		prompttmpl.InputsSlot,
		prompttmpl.ArtifactsSlot,
		prompttmpl.ContractSlot,
		prompttmpl.SubmissionSlot,
	} {
		if !placed[kind] {
			if err := fill(prompttmpl.Slot{Kind: kind}, true); err != nil {
				return templateRenderResult{}, err
			}
		}
	}
	out.Prompt = body.String()
	return out, nil
}

func templateInputsBlock(entry string, schema prompttmpl.Schema, source prompttmpl.ValueSource, names []string, returned json.RawMessage) (string, error) {
	var b strings.Builder
	add := func(name, text string) {
		if b.Len() == 0 {
			b.WriteString("## Inputs\n")
		}
		fmt.Fprintf(&b, "\n### %s\n\n%s\n", name, text)
	}
	for _, name := range names {
		field := schema.Inputs[name]
		if field.OmitFromInputs {
			continue
		}
		raw, present, err := source(name)
		if err != nil {
			return "", err
		}
		if field.Optional && (!present || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))) {
			continue
		}
		if !present {
			return "", prompttmpl.Diagnostic{Code: prompttmpl.MissingValue,
				Pos: prompttmpl.Position{File: entry, Line: 1, Column: 1}, Message: fmt.Sprintf("prompt input %q is absent", name)}
		}
		text, err := prompttmpl.FormatInput(field, raw)
		if err != nil {
			return "", fmt.Errorf("prompt input %q: %w", name, err)
		}
		add(name, text)
	}
	if len(returned) > 0 {
		text, err := prompttmpl.FormatInput(prompttmpl.Field{Type: &prompttmpl.Type{Kind: prompttmpl.JSON}}, returned)
		if err != nil {
			return "", fmt.Errorf("return context: %w", err)
		}
		add("returned", text)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func templateSubmissionBlock(ctx templateRenderContext) string {
	if ctx.output != "" {
		if ctx.fileSubmit {
			return fmt.Sprintf("## Submission\n\nWork in %s. Use absolute paths under it for every file you read, edit or test.\n\nWrite your result as JSON to this allocated output file: %s\n\nThen run this exact command:\n\n%s",
				ctx.workspace, ctx.output, ctx.submit)
		}
		return fmt.Sprintf("## Submission\n\nWork in %s. Use absolute paths under it for every file you read, edit or test.\n\nSubmit your JSON result in one command via stdin (writes %s, validates without spending an attempt on error, and settles):\n\n%s <<'EOF'\n<JSON>\nEOF",
			ctx.workspace, ctx.output, ctx.submit)
	}
	return fmt.Sprintf("## Submission\n\nWork in %s. Use absolute paths under it for every file you read, edit or test.\n\nWhen the work is done, write your result as JSON to a file outside %s and outside any other git worktree, for example in a directory made by mktemp -d. A result file left in a worktree stops its removal.\n\nThen run this exact command, with <file> replaced by that file's absolute path:\n\n%s",
		ctx.workspace, ctx.workspace, ctx.submit)
}

type templateArtifact struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Optional bool   `json:"optional,omitempty"`
}

func templateArtifactBlock(artifacts []templateArtifact) string {
	if len(artifacts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Artifacts\n\nWrite each artifact this step produces to its allocated path, exactly as printed (each directory already exists); done is refused while a required one is missing.\n\n")
	for _, artifact := range artifacts {
		opt := ""
		if artifact.Optional {
			opt = " (optional: leave it unwritten when there is nothing to record)"
		}
		fmt.Fprintf(&b, "- %s: %s%s\n", artifact.Name, artifact.Path, opt)
	}
	return strings.TrimRight(b.String(), "\n")
}

func templateNotesBlock(path string) string {
	if path == "" {
		return ""
	}
	return fmt.Sprintf("## Scratch Notes\n\nNotes file (optional, persists across retries of this step): %s\n\nYou may write checkpoint notes or intermediate findings here so a retry of this step can resume without redoing finished work. This file is optional and is not submitted as an artifact.", path)
}

func (c *cycle) renderTypedTemplate(in *instance, n *node, submit string, target prompttmpl.Target, modelClass string) (string, map[string]string, []ObservedData, bool, error) {
	full, _, originals, reads, ok, err := c.renderTypedTemplateBoth(in, n, promptSubmit{canonical: submit, delivered: submit}, target, modelClass, forkNone)
	return full, originals, reads, ok, err
}

func forkedInputNames(k *agentKind) map[string]bool {
	var out map[string]bool
	for _, in := range k.prompt.inputs {
		if in == nil {
			continue
		}
		if d := in.inputRef(); d.kind == "forked" {
			if out == nil {
				out = map[string]bool{}
			}
			out[templateInputName(d)] = true
		}
	}
	return out
}

func (c *cycle) renderTypedTemplateBoth(in *instance, n *node, submit promptSubmit, target prompttmpl.Target, modelClass string, fork forkDelivery) (string, string, map[string]string, []ObservedData, bool, error) {
	k := n.kind.(*agentKind)
	t, err := c.checkedTemplate(in, n)
	if errors.Is(err, ErrDefChanged) {
		return "", "", nil, nil, false, err
	}
	if err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	section, err := c.templateSection(in, k.prompt)
	if err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	artifacts, err := c.artifactsBlock(in, n)
	if err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	notesPath, err := c.notesFilePath(in, n)
	if err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	workspace := c.workdir(in)
	if workspace == "" {
		// Library callers may leave Workspace unset; commands then run
		// in their working directory.
		workspace = "."
	}
	ctx := templateRenderContext{workspace: workspace, submit: submit.canonical, artifacts: &artifacts, notes: templateNotesBlock(notesPath), target: target}
	if in.Unit != nil && (in.Unit.State == UnitHanded || in.Unit.State.claimed()) {
		ctx.output, err = c.outputPath(in.Unit.Name)
		if err != nil {
			return "", "", nil, nil, false, err
		}
	}
	sc := c.scopeWithModelClass(in, modelClass)
	if in.ReturnedTo[n.name] != nil && !bindsReturned(k) {
		document, err := sc.returnedDocument(n)
		if err != nil {
			return "", "", nil, nil, false, c.failErr(in, n, err)
		}
		ctx.returned = json.RawMessage(document)
	}
	type cachedInput struct {
		value   json.RawMessage
		present bool
	}
	var originals map[string]string
	var resolved map[string]cachedInput
	source := func(name string) (json.RawMessage, bool, error) {
		if resolved != nil {
			if hit, ok := resolved[name]; ok {
				return hit.value, hit.present, nil
			}
		}
		value, present, err := sc.templateInput(n, name)
		if err != nil {
			return value, present, err
		}
		if resolved == nil {
			resolved = map[string]cachedInput{}
		}
		resolved[name] = cachedInput{value: value, present: present}
		if !present {
			return value, false, nil
		}
		if originals == nil {
			originals = map[string]string{}
		}
		var text string
		if trimmed := bytes.TrimSpace(value); len(trimmed) > 0 && trimmed[0] == '"' && json.Unmarshal(trimmed, &text) == nil {
			originals[name] = text
		} else {
			originals[name] = string(value)
		}
		return value, true, nil
	}
	rendered, err := assembleTemplate(n, t, section, source, ctx)
	if errors.Is(err, ErrUnavailable) {
		return "", "", nil, nil, false, c.fail(in, n, Unavailable, []string{err.Error()}, "")
	}
	if err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	if len(rendered.Unresolved) != 0 {
		err := fmt.Errorf("live template is missing context for slots %v", rendered.Unresolved)
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	if err := c.adoptBaseline(in, n, k); err != nil {
		return "", "", nil, nil, false, err
	}
	descs, err := c.bindDescs(in, k.observes)
	if err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	reads := make([]ObservedData, 0, len(descs))
	for _, d := range descs {
		od, err := c.readObs(in, d, "issue", false)
		if err != nil {
			return "", "", nil, nil, false, err
		}
		reads = append(reads, od)
	}
	if err := c.copyReturnedArtifacts(in, n); err != nil {
		return "", "", nil, nil, false, c.failErr(in, n, err)
	}
	preamble := c.promptPreamble(in, n, notesPath)
	fullText := preamble + rendered.Prompt
	deliveredText := fullText
	forkedNames := forkedInputNames(k)
	needForked := fork.forked() && len(forkedNames) > 0
	if needForked || submit.file {
		deliveredCtx := ctx
		deliveredCtx.submit = submit.delivered
		deliveredCtx.fileSubmit = submit.file
		deliveredSource := source
		if needForked {
			scDelivered := c.scopeWithPromptContext(in, modelClass, true)
			deliveredSource = func(name string) (json.RawMessage, bool, error) {
				if forkedNames[name] {
					return scDelivered.templateInput(n, name)
				}
				return source(name)
			}
		}
		delivered, err := assembleTemplate(n, t, section, deliveredSource, deliveredCtx)
		if errors.Is(err, ErrUnavailable) {
			return "", "", nil, nil, false, c.fail(in, n, Unavailable, []string{err.Error()}, "")
		}
		if err != nil {
			return "", "", nil, nil, false, c.failErr(in, n, err)
		}
		if len(delivered.Unresolved) != 0 {
			err := fmt.Errorf("live template is missing context for slots %v", delivered.Unresolved)
			return "", "", nil, nil, false, c.failErr(in, n, err)
		}
		deliveredText = c.promptPreambleWithForked(in, n, fork.priorTurn(), notesPath) + delivered.Prompt
	} else if fork.priorTurn() && isRetryOrReturn(in, n) {
		deliveredText = c.promptPreambleWithForked(in, n, true, notesPath) + rendered.Prompt
	}
	return fullText, deliveredText, originals, reads, true, nil
}

func (c *cycle) templateSection(in *instance, p Prompt) (string, error) {
	if p.item == nil {
		return p.selectTemplateSection(nil)
	}
	item := reflect.New(p.item)
	if len(in.Input) > 0 {
		raw, err := c.decodeOwnedPathValues(in.Input)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(raw, item.Interface()); err != nil {
			return "", fmt.Errorf("instance input does not decode as the template selector item: %w", err)
		}
	}
	return p.selectTemplateSection(item.Elem().Interface())
}

// issueTemplateTarget freezes the selectors before the issue prompt is rendered.
// Replay keeps the original facts, including no facts in an old issue.
func (c *cycle) issueTemplateTarget(in *instance, dispatch DispatchHints) *prompttmpl.Target {
	if rm := c.e.replayModels; rm != nil {
		n := c.st.issuedAt[replayKey(in.ID, in.Cur)]
		if target, ok := rm.issueTemplateTarget(in.ID, in.Cur, n); ok {
			return target
		}
	}
	h := string(dispatch.Family)
	if h == "" {
		h = c.segmentHarness(len(c.st.segments) - 1)
	}
	target := templateTarget(dispatch.Model, h)
	return &target
}

// offerTemplateTarget classifies the concrete dispatch of a new offer.
func (c *cycle) offerTemplateTarget(in *instance, dispatch DispatchHints) *prompttmpl.Target {
	k, ok := in.node().kind.(*agentKind)
	if !ok || k.prompt.template == nil {
		return nil
	}
	if rm := c.e.replayModels; rm != nil {
		n := c.st.issuedAt[replayKey(in.ID, in.Cur)] - 1
		if spawn, ok := rm.templateOffer(in.ID, in.Cur, n); ok {
			if spawn != nil {
				return spawn.TemplateTarget
			}
			return nil
		}
		if target, ok := rm.issueTemplateTarget(in.ID, in.Cur, n); ok {
			return target
		}
	}
	h := string(dispatch.Family)
	if h == "" {
		h = c.coordinatorDispatchHarness()
	}
	target := templateTarget(dispatch.Model, h)
	return &target
}

func templateTargetValue(pin *prompttmpl.Target) prompttmpl.Target {
	if pin == nil {
		return prompttmpl.Target{}
	}
	return *pin
}

// fetchTemplateTarget takes the target of the offer validated for this fetch.
// Name-only reads use the bound offer or, before binding, the latest offer.
func fetchTemplateTarget(in *instance, u *unit, claim string) prompttmpl.Target {
	// The wave alias delivers the issued prompt inline.
	if u.Claim != nil && u.Claim.Harness == waveSession {
		return templateTargetValue(in.Issued.TemplateTarget)
	}
	if claim == "" {
		claim = u.Bound
		if claim == "" && len(u.Offered) != 0 {
			claim = u.Offered[len(u.Offered)-1]
		}
	}
	if spawn := u.Origins[claim].Spawn; spawn != nil {
		return templateTargetValue(spawn.TemplateTarget)
	}
	return templateTargetValue(in.Issued.TemplateTarget)
}

// ambiguousTemplateOffer protects the first delivery from picking a variant
// on behalf of a name-only caller when different offers can still bind.
func (c *cycle) ambiguousTemplateOffer(in *instance, u *unit) bool {
	if u.Bound != "" || len(u.Offered) < 2 {
		return false
	}
	k, ok := in.node().kind.(*agentKind)
	if !ok {
		return false
	}
	checkTarget := k.prompt.template != nil
	checkClass := bindsModelClass(k)
	if !checkTarget && !checkClass {
		return false
	}
	var target prompttmpl.Target
	if checkTarget {
		target = fetchTemplateTarget(in, u, "")
	}
	var class string
	if checkClass {
		class = c.fetchModelClass(in, u, "")
	}
	for _, claim := range u.Offered {
		if c.expiredOffer(u, claim) {
			continue
		}
		if checkTarget && fetchTemplateTarget(in, u, claim) != target {
			return true
		}
		if checkClass && c.fetchModelClass(in, u, claim) != class {
			return true
		}
	}
	return false
}

// issueModelClass freezes the resolved model class before the issue prompt is
// rendered, for states that bind wf.ModelClass(). Replay keeps the recorded
// class so adapter table changes do not alter historical prompts.
func (c *cycle) issueModelClass(in *instance, dispatch DispatchHints) string {
	if rm := c.e.replayModels; rm != nil {
		n := c.st.issuedAt[replayKey(in.ID, in.Cur)]
		if cls, ok := rm.issueModelClass(in.ID, in.Cur, n); ok && cls != "" {
			return cls
		}
	}
	return c.dispatchModelClass(dispatch, c.segmentHarness(len(c.st.segments)-1))
}

// offerModelClass freezes the resolved model class of a new offer for states
// that bind wf.ModelClass(). Non-consuming states return "".
func (c *cycle) offerModelClass(in *instance, dispatch DispatchHints) string {
	k, ok := in.node().kind.(*agentKind)
	if !ok || !bindsModelClass(k) {
		return ""
	}
	if rm := c.e.replayModels; rm != nil {
		n := c.st.issuedAt[replayKey(in.ID, in.Cur)] - 1
		if spawn, ok := rm.templateOffer(in.ID, in.Cur, n); ok {
			if spawn != nil && spawn.ModelClass != "" {
				return spawn.ModelClass
			}
		}
		if cls, ok := rm.issueModelClass(in.ID, in.Cur, n); ok && cls != "" {
			return cls
		}
	}
	return c.dispatchModelClass(dispatch, c.coordinatorDispatchHarness())
}

func (c *cycle) dispatchModelClass(dispatch DispatchHints, fallbackHarness string) string {
	if c.e.opts.ModelClass != "" {
		return c.e.opts.ModelClass
	}
	h := string(dispatch.Family)
	if h == "" {
		h = fallbackHarness
	}
	return resolveModelClass(dispatch.Model, h)
}

func (c *cycle) fetchModelClass(in *instance, u *unit, claim string) string {
	if in == nil || in.node() == nil {
		return ""
	}
	if k, ok := in.node().kind.(*agentKind); !ok || !bindsModelClass(k) {
		return ""
	}
	if u != nil && u.Claim != nil && u.Claim.Harness == waveSession {
		return c.instanceModelClass(in)
	}
	if u != nil {
		if claim == "" {
			claim = u.Bound
			if claim == "" && len(u.Offered) != 0 {
				claim = u.Offered[len(u.Offered)-1]
			}
		}
		if spawn := u.Origins[claim].Spawn; spawn != nil {
			if spawn.ModelClass != "" {
				return spawn.ModelClass
			}
			h := spawn.Harness
			if h == "" {
				h = c.st.unitHarness(u)
			}
			if h == "" {
				h = c.coordinatorDispatchHarness()
			}
			return resolveModelClass(spawn.Model, h)
		}
	}
	return c.instanceModelClass(in)
}

func (c *cycle) instanceModelClass(in *instance) string {
	if in == nil || in.Issued == nil {
		return harness.ModelClassUnknown
	}
	if in.Issued.ModelClass != "" {
		return in.Issued.ModelClass
	}
	if c.e.opts.ModelClass != "" {
		return c.e.opts.ModelClass
	}
	h := string(in.Issued.Dispatch.Family)
	if h == "" && in.Unit != nil {
		h = c.st.unitHarness(in.Unit)
	}
	if h == "" {
		h = c.segmentHarness(len(c.st.segments) - 1)
	}
	return resolveModelClass(in.Issued.Dispatch.Model, h)
}
