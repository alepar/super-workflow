package prompttmpl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

// Render evaluates the checked entry using the supplied values. It returns
// text and unresolved engine slots in order. Only reached inputs are read.
func (p *Program) Render(values Values, target Target) (Result, error) {
	return p.RenderWith(func(name string) (json.RawMessage, bool, error) {
		value, ok := values[name]
		return value, ok, nil
	}, target)
}

// RenderWith evaluates the checked entry with inputs obtained on first use.
// A reference to an input in an untaken branch does not call source.
func (p *Program) RenderWith(source ValueSource, target Target) (Result, error) {
	r := renderer{
		inputs: p.inputs,
		source: source,
		target: target,
		bound:  make(map[int]runtimeValue),
	}
	if err := r.nodes(p.nodes, 0); err != nil {
		return Result{}, err
	}
	if err := r.flush(); err != nil {
		return Result{}, err
	}
	return Result{Parts: r.parts, UnusedInputs: slices.Clone(p.unused), SharedSlots: r.omitted}, nil
}

// slotsIn adds the engine slots anywhere in nodes to kinds.
func slotsIn(nodes []checkedNode, kinds []SlotKind) []SlotKind {
	for _, ch := range nodes {
		if ch.source.kind == slotNode && !slices.Contains(kinds, ch.source.slot.Kind) {
			kinds = append(kinds, ch.source.slot.Kind)
		}
		kinds = slotsIn(ch.body, kinds)
		kinds = slotsIn(ch.other, kinds)
		for _, arm := range ch.arms {
			kinds = slotsIn(arm, kinds)
		}
	}
	return kinds
}

// RenderShared evaluates only the entry's #shared parts, in order, and
// returns each run-supplied value apart from the text around it. It returns
// nil for an entry without one. Target.OmitShared does not apply.
func (p *Program) RenderShared(source ValueSource, target Target) ([]SharedPart, error) {
	if !p.shared {
		return nil, nil
	}
	target.OmitShared = false
	r := renderer{
		inputs:     p.inputs,
		source:     source,
		target:     target,
		bound:      make(map[int]runtimeValue),
		onlyShared: true,
	}
	if err := r.sharedOf(p.nodes); err != nil {
		return nil, err
	}
	return r.shared, nil
}

// sharedOf renders the #shared blocks among nodes and in their sections:
// the only places the parser lets one stand.
func (r *renderer) sharedOf(nodes []checkedNode) error {
	for _, ch := range nodes {
		switch ch.source.kind {
		case sectionNode:
			if err := r.sharedOf(ch.body); err != nil {
				return err
			}
		case sharedNode:
			if err := r.nodes(ch.body, 0); err != nil {
				return err
			}
			if err := r.flushShared(); err != nil {
				return err
			}
		}
	}
	return nil
}

// flushShared moves the text rendered so far to the shared parts.
func (r *renderer) flushShared() error {
	if err := r.flush(); err != nil {
		return err
	}
	for _, part := range r.parts {
		r.shared = append(r.shared, SharedPart{Text: part.Text, Slot: part.Slot})
	}
	r.parts = nil
	return nil
}

// sharedData emits a run-supplied value of a #shared part as data, on a
// line of its own, apart from the text before and after it.
func (r *renderer) sharedData(n node, text string, isJSON bool) error {
	if r.out.needsBlockBreak() {
		eol := n.eol
		if eol == "" {
			eol = "\n"
		}
		r.out.literal(eol)
	}
	if err := r.flushShared(); err != nil {
		return err
	}
	r.shared = append(r.shared, SharedPart{Data: &SharedData{Name: referenceName(n), Text: text, JSON: isJSON}})
	return nil
}

type runtimeValue struct {
	value   any
	present bool
}

type renderer struct {
	inputs []string
	source ValueSource
	target Target
	bound  map[int]runtimeValue
	out    markdownOutput
	parts  []Part
	// onlyShared: this render is RenderShared's; shared are its parts.
	onlyShared bool
	shared     []SharedPart
	omitted    []SlotKind // the slots of the #shared parts OmitShared left out

	rawAuthor bool
	lastLabel node
}

func (r *renderer) flush() error {
	if r.out.cursor.badLabel || r.out.cursor.setextHeading() {
		return renderProblem(r.lastLabel, InvalidPlacement, "a label is no longer in an ordinary prose or list position")
	}
	if s := r.out.finish(); s != "" {
		r.parts = append(r.parts, Part{Text: s})
	}
	r.out = markdownOutput{}
	r.rawAuthor = false
	return nil
}

func (r *renderer) nodes(nodes []checkedNode, index int) error {
	for _, ch := range nodes {
		n := ch.source
		switch n.kind {
		case textNode:
			r.out.literal(n.text)
		case indexNode:
			r.out.value(strconv.Itoa(index))
		case slotNode:
			if r.rawAuthor && !blockPosition(r.out.cursor.placement(n)) {
				return renderProblem(n, InvalidPlacement, "an engine slot must occupy a top-level line outside code")
			}
			if err := r.flush(); err != nil {
				return err
			}
			r.parts = append(r.parts, Part{Slot: n.slot})
		case includeNode:
			if err := r.include(ch, index); err != nil {
				return err
			}
		case sectionNode:
			if err := r.nodes(ch.body, index); err != nil {
				return err
			}
		case sharedNode:
			if r.target.OmitShared {
				r.omitted = slotsIn(ch.body, r.omitted)
				continue
			}
			if err := r.nodes(ch.body, index); err != nil {
				return err
			}
		case matchNode:
			if err := r.match(ch, index); err != nil {
				return err
			}
		case ifNode:
			v, _, err := r.resolve(ch, n.cond.op == presentCond)
			if err != nil {
				return err
			}
			branch := ch.other
			if evaluate(n.cond, v) {
				branch = ch.body
			}
			if err := r.nodes(branch, index); err != nil {
				return err
			}
		case eachNode:
			if err := r.each(ch, index); err != nil {
				return err
			}
		case valueNode, jsonNode:
			v, typ, err := r.resolve(ch, false)
			if err != nil {
				return err
			}
			if err := r.interpolate(ch, v.value, typ); err != nil {
				return err
			}
		}
	}
	return nil
}

// include restores the directive's line ending only when nonempty included
// output did not end its own line.
func (r *renderer) include(ch checkedNode, index int) error {
	beforeParts, beforeBytes := len(r.parts), r.out.len()
	if err := r.nodes(ch.body, index); err != nil {
		return err
	}
	switch {
	case len(r.parts) > beforeParts && r.out.len() == 0:
		r.out.literal(ch.source.eol)
	case (len(r.parts) > beforeParts || r.out.len() != beforeBytes) && !r.out.endsLine():
		r.out.literal(ch.source.eol)
	}
	return nil
}

func (r *renderer) match(ch checkedNode, index int) error {
	var key string
	switch ch.source.ref[0] {
	case "@model":
		key = r.target.Family
	case "@class":
		key = r.target.Class
	default:
		v, _, err := r.resolve(ch, false)
		if err != nil {
			return err
		}
		key, _ = scalarEnumCase(v.value)
	}
	body, found := ch.arms[key]
	if !found {
		body = ch.other
	}
	return r.nodes(body, index)
}

func (r *renderer) each(ch checkedNode, index int) error {
	v, typ, err := r.resolve(ch, false)
	if err != nil {
		return err
	}
	items := v.value.([]any)
	if len(items) == 0 {
		return r.nodes(ch.other, index)
	}
	defer delete(r.bound, ch.binding)
	for i, item := range items {
		if item != nil || !typ.ElemOptional {
			if err := checkValueShape(item, typ.Elem); err != nil {
				return renderProblem(ch.source, InvalidValue, "list item %d: %v", i+1, err)
			}
		}
		r.bound[ch.binding] = runtimeValue{value: item, present: true}
		if err := r.nodes(ch.body, i+1); err != nil {
			return err
		}
	}
	return nil
}

func evaluate(c condition, v runtimeValue) bool {
	var yes bool
	switch c.op {
	case presentCond:
		yes = v.present
	case truthCond:
		switch raw := v.value.(type) {
		case bool:
			yes = raw
		case []any:
			yes = len(raw) != 0
		}
	case isCond, inCond:
		key, _ := scalarEnumCase(v.value)
		yes = slices.Contains(c.values, key)
	}
	return yes != c.not
}

func (r *renderer) resolve(ch checkedNode, presence bool) (runtimeValue, *Type, error) {
	ref := ch.ref
	cur, bound := r.bound[ref.binding]
	if !bound {
		name := r.inputs[ref.binding]
		raw, found, err := r.source(name)
		if err != nil {
			pos := ch.source.pos
			return runtimeValue{}, nil, fmt.Errorf("%s:%d:%d: input %q: %w", pos.File, pos.Line, pos.Column, name, err)
		}
		cur.present = found
		if found {
			value, err := decodeInput(raw)
			if err != nil {
				return runtimeValue{}, nil, renderProblem(ch.source, InvalidValue, "input %q contains invalid JSON", r.inputs[ref.binding])
			}
			cur.value = value
		}
		r.bound[ref.binding] = cur
	}
	for i, field := range ref.fields {
		if !cur.present || cur.value == nil && field.Optional {
			if field.Optional && presence {
				return runtimeValue{}, field.Type, nil
			}
			return runtimeValue{}, nil, renderProblem(ch.source, MissingValue, "value %q is absent", referenceName(ch.source))
		}
		if err := checkValueShape(cur.value, field.Type); err != nil {
			return runtimeValue{}, nil, renderProblem(ch.source, InvalidValue, "value %q: %v", referenceName(ch.source), err)
		}
		if i == len(ref.path) {
			return cur, field.Type, nil
		}
		obj := cur.value.(map[string]any)
		cur.value, cur.present = obj[ref.path[i]]
	}
	panic("prompttmpl: checked reference has no fields")
}

func referenceName(n node) string {
	ref := n.ref
	if n.kind == ifNode {
		ref = n.cond.ref
	}
	var name strings.Builder
	for i, step := range ref {
		if i != 0 {
			name.WriteByte('.')
		}
		name.WriteString(step)
	}
	return name.String()
}

func decodeInput(data json.RawMessage) (any, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil, fmt.Errorf("invalid UTF-8 or JSON")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// checkValueShape validates the portion used to follow a reference or make a
// branch decision. JSON projection checks a whole subtree.
func checkValueShape(value any, typ *Type) error {
	switch typ.Kind {
	case JSON:
		return nil
	case Record:
		if _, ok := value.(map[string]any); ok {
			return nil
		}
		return fmt.Errorf("expected a record")
	case List, ShellWords:
		if _, ok := value.([]any); ok {
			return nil
		}
		return fmt.Errorf("expected a list")
	case Enum:
		if matchesEnum(value, typ) {
			return nil
		}
		return fmt.Errorf("value is outside the declared enum")
	case Flag:
		if _, ok := value.(bool); ok {
			return nil
		}
		return fmt.Errorf("expected a flag")
	}

	s, ok := value.(string)
	if !ok {
		return fmt.Errorf("expected text")
	}
	switch typ.Kind {
	case Path:
		return ValidatePath(s)
	case Commit:
		_, err := form.Parse[form.CommitID](s)
		return err
	case Branch:
		_, err := ParseBranch(s)
		return err
	case ID:
		// The producer owns the ID vocabulary and minting. The renderer only
		// requires a nonempty, single-token representation for delivery.
		if s == "" || !singleLine(s) || strings.ContainsFunc(s, unicode.IsSpace) {
			return fmt.Errorf("expected a nonempty identifier without whitespace or controls")
		}
	case ShellWord:
		return checkWord(s)
	case Label:
		if !labelValid(s, typ.LabelLimit) {
			return fmt.Errorf("label exceeds its length limit or contains control characters")
		}
	}
	return nil
}

// ParseBranch parses a Git branch name that can be presented on one prompt line.
func ParseBranch(s string) (form.Of[form.BranchName], error) {
	if !singleLine(s) {
		return form.Of[form.BranchName]{}, fmt.Errorf("branch must fit on one line")
	}
	return form.Parse[form.BranchName](s)
}

// ValidatePath checks the string accepted by a template Path value.
func ValidatePath(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("path is not valid UTF-8")
	}
	if !singleLine(s) {
		return fmt.Errorf("path must fit on one line")
	}
	if len(s) > 0 && s[0] == '/' {
		_, err := form.Parse[form.AbsPath](s)
		return err
	}
	_, err := form.Parse[form.RepoPath](s)
	return err
}

func scalarEnumCase(value any) (string, bool) {
	switch value := value.(type) {
	case string:
		return value, true
	case json.Number:
		return value.String(), true
	case bool:
		return strconv.FormatBool(value), true
	}
	return "", false
}

func matchesEnum(value any, typ *Type) bool {
	if len(typ.WireValues) == 0 {
		s, ok := value.(string)
		return ok && slices.Contains(typ.Values, s)
	}
	key, scalar := scalarEnumCase(value)
	if !scalar {
		return false
	}
	i := slices.Index(typ.Values, key)
	if i < 0 || i >= len(typ.WireValues) {
		return false
	}
	want, err := decodeInput(typ.WireValues[i])
	return err == nil && want == value
}

// FormatInput validates a declared whole input and presents it as a data block.
// Text declared UntrustedText is presented directly; the other kinds use JSON
// so their wire values and types remain visible.
func FormatInput(field Field, raw json.RawMessage) (string, error) {
	value, err := decodeInput(raw)
	if err != nil {
		return "", err
	}
	if field.Type == nil {
		return "", fmt.Errorf("input has no declared type")
	}
	if field.Optional && value == nil {
		return "", nil
	}
	if err := checkWholeValue(node{}, value, field.Type); err != nil {
		return "", err
	}
	if field.Type.Kind == UntrustedText {
		return dataFence(value.(string), ""), nil
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", err
	}
	return dataFence(string(data), "json"), nil
}

func checkWholeValue(n node, value any, typ *Type) error {
	if err := checkValueShape(value, typ); err != nil {
		return renderProblem(n, InvalidValue, "%v", err)
	}
	switch typ.Kind {
	case Record:
		obj := value.(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(obj)) {
			if _, ok := typ.Fields[name]; !ok {
				return renderProblem(n, InvalidValue, "undeclared record field %q", name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(typ.Fields)) {
			field := typ.Fields[name]
			child, ok := obj[name]
			if field.Optional && (!ok || child == nil) {
				continue
			}
			if !ok {
				return renderProblem(n, MissingValue, "field %q is absent", name)
			}
			if err := checkWholeValue(n, child, field.Type); err != nil {
				return err
			}
		}
	case List:
		for _, item := range value.([]any) {
			if item == nil && typ.ElemOptional {
				continue
			}
			if err := checkWholeValue(n, item, typ.Elem); err != nil {
				return err
			}
		}
	case ShellWords:
		_, err := shellWords(n, value)
		return err
	}
	return nil
}

func (r *renderer) interpolate(ch checkedNode, value any, typ *Type) error {
	n, place := ch.source, ch.placement
	if r.rawAuthor {
		if err := r.checkDataPlacement(n, typ.Kind); err != nil {
			return err
		}
	}
	if n.kind == jsonNode {
		if err := checkWholeValue(n, value, typ); err != nil {
			return err
		}
		out, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return renderProblem(n, InvalidValue, "encode JSON: %v", err)
		}
		if r.onlyShared {
			return r.sharedData(n, string(out), true)
		}
		r.block(n, dataFence(string(out), "json"))
		return nil
	}

	var text string
	switch typ.Kind {
	case ShellWord:
		text = sink.Quote(value.(string))
	case ShellWords:
		var err error
		text, err = shellWords(n, value)
		if err != nil {
			return err
		}
	case AuthorText:
		if r.onlyShared {
			return r.sharedData(n, truncate(value.(string), n.limit), false)
		}
		return r.authorText(ch, truncate(value.(string), n.limit))
	case Label:
		if r.out.cursor.badLabel {
			return renderProblem(r.lastLabel, InvalidPlacement, "a label is no longer in an ordinary prose or list position")
		}
		r.lastLabel = n
		r.out.label(inlineCode(value.(string)))
		return nil
	case UntrustedText:
		if r.onlyShared {
			return r.sharedData(n, truncate(value.(string), n.limit), false)
		}
		r.block(n, dataFence(truncate(value.(string), n.limit), ""))
		return nil
	default:
		text, _ = scalarEnumCase(value)
		if !place.fence && !place.inlineCode {
			text = inlineCode(text)
		}
	}
	r.out.value(text)
	return nil
}

// Raw author Markdown can change the actual context around later slots or
// data. Check the rendered prefix for protected interpolations as well as
// their statically known source context.
func (r *renderer) checkDataPlacement(n node, kind Kind) error {
	p := r.out.cursor.placement(n)
	switch {
	case n.kind == jsonNode || kind == UntrustedText:
		if !blockPosition(p) {
			return renderProblem(n, InvalidPlacement, "data must occupy a top-level line outside code")
		}
	case kind == Label:
		if p.fence || p.heading || p.inlineCode || p.unsafeInline {
			return renderProblem(n, InvalidPlacement, "a label requires an ordinary prose or list position")
		}
	}
	return nil
}

func (r *renderer) block(n node, text string) {
	if r.out.needsBlockBreak() {
		eol := n.eol
		if eol == "" {
			eol = "\n"
		}
		r.out.literal(eol)
	}
	r.out.value(text)
}

func (r *renderer) authorText(ch checkedNode, text string) error {
	n, place := ch.source, ch.placement
	multiline := strings.ContainsAny(text, "\r\n\u2028\u2029")
	switch {
	case place.indentedCode && multiline:
		return renderProblem(n, InvalidPlacement, "multiline author text needs an explicit code fence")
	case place.fence:
		r.out.value(text)
	case place.standalone && (addsSection(text) || authorInlineRisk(text)):
		r.block(n, fencedBlock(text, ""))
	case !place.standalone && (multiline || authorInlineRisk(text) || place.lineStart && addsSection(text+firstLine(n.after))):
		return renderProblem(n, InvalidPlacement, "author text needs a standalone line")
	default:
		r.rawAuthor = r.rawAuthor || text != ""
		r.out.literal(text)
	}
	return nil
}

func firstLine(s string) string {
	for i := range len(s) {
		if s[i] == '\r' || s[i] == '\n' {
			return s[:i]
		}
	}
	return s
}

func shellWords(n node, value any) (string, error) {
	items := value.([]any)
	words := make(sink.Argv, 0, len(items))
	for i, item := range items {
		s, ok := item.(string)
		if !ok {
			return "", renderProblem(n, InvalidValue, "shell word %d must be text", i+1)
		}
		if err := checkWord(s); err != nil {
			return "", renderProblem(n, InvalidValue, "shell word %d: %v", i+1, err)
		}
		words = append(words, s)
	}
	return words.Line(), nil
}

func checkWord(s string) error {
	if err := sink.CheckArg(s); err != nil {
		return err
	}
	if !singleLine(s) {
		return fmt.Errorf("shell word must fit on one line without control characters")
	}
	return nil
}

func singleLine(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

const truncated = "… [%d code points omitted]"

func truncate(s string, limit int) string {
	if limit == 0 {
		return s
	}
	count := 0
	cut := 0
	for at := range s {
		if count == limit {
			cut = at
		}
		count++
	}
	if count <= limit {
		return s
	}
	return s[:cut] + fmt.Sprintf(truncated, count-limit)
}

func renderProblem(n node, code Code, format string, args ...any) Diagnostic {
	return Diagnostic{Code: code, Pos: n.pos, Message: fmt.Sprintf(format, args...)}
}
