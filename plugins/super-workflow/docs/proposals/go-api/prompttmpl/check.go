package prompttmpl

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// Program is one checked entry and its includes. It is independent of the
// source maps and schema supplied to Parse and Check.
type Program struct {
	nodes  []checkedNode
	inputs []string
	unused []string
	shared bool
}

// HasShared reports whether the entry declares a #shared part.
func (p *Program) HasShared() bool { return p.shared }

type checkedNode struct {
	source      node
	ref         resolvedRef
	placement   placement
	binding     int
	body, other []checkedNode
	arms        map[string][]checkedNode
}

type resolvedRef struct {
	binding int
	path    []string // excludes the root binding
	fields  []Field  // one for the root and one for each path component
}

func (r resolvedRef) field() Field { return r.fields[len(r.fields)-1] }

type checkScope struct {
	names   map[string]resolvedRef
	present []resolvedRef
	loop    bool
	// shared: inside a #shared block. included: inside an include.
	shared, included bool
}

type checker struct {
	shared   bool // the entry has a #shared block
	set      *Set
	targets  map[string][]string
	visiting map[Entry]bool
	used     []bool
	next     int
	problems []Diagnostic
}

// Check resolves the selected entry and its includes against schema without
// input values. All branches of the selected entry are checked.
func (s *Set) Check(entry Entry, schema Schema) (*Program, []Diagnostic) {
	c := checker{
		set:      s,
		targets:  map[string][]string{"@model": schema.Families, "@class": schema.Classes},
		visiting: map[Entry]bool{entry: true},
	}
	pos := Position{File: entry.File, Line: 1, Column: 1}
	nodes, ok := c.entryNodes(entry, pos)
	if !ok {
		return nil, c.problems
	}
	inputs := slices.Sorted(maps.Keys(schema.Inputs))
	c.used = make([]bool, len(inputs))
	c.next = len(inputs)
	scope := checkScope{names: make(map[string]resolvedRef, len(inputs))}
	copied := map[*Type]*Type{}
	for i, name := range inputs {
		field := schema.Inputs[name]
		if !validName(name) {
			c.issue(InvalidSchema, pos, "invalid input name %q", name)
		}
		field.Type = c.copyType(field.Type, copied, pos)
		scope.names[name] = resolvedRef{binding: i, fields: []Field{field}}
	}
	for _, key := range []string{"@model", "@class"} {
		c.checkVocabulary(c.targets[key], pos, key)
	}
	if len(c.problems) != 0 {
		return nil, c.problems
	}
	body, end, slots := c.sequence(nodes, scope, markdownState{})
	if end.openFence() {
		c.issue(FenceState, pos, "template ends inside a code fence")
	}
	if !end.labelHeading() && end.labelHeadingAtEOF() {
		c.issue(InvalidPlacement, pos, "a label may become part of a Setext heading")
	}
	var unused []string
	for i, name := range inputs {
		if !c.used[i] {
			unused = append(unused, name)
			if slots.must&slotBit(InputsSlot) == 0 {
				c.issue(UnusedInput, pos, "input %q is not used and @inputs does not appear on every path", name)
			}
		}
	}
	if len(c.problems) != 0 {
		return nil, c.problems
	}
	return &Program{nodes: body, inputs: inputs, unused: unused, shared: c.shared}, nil
}

func (c *checker) issue(code Code, pos Position, message string, args ...any) {
	c.problems = append(c.problems, Diagnostic{Code: code, Pos: pos, Message: fmt.Sprintf(message, args...)})
}

func (c *checker) entryNodes(entry Entry, pos Position) ([]node, bool) {
	d, ok := c.set.docs[entry.File]
	if !ok {
		c.issue(UnknownInclude, pos, "unknown template %q", entry.File)
		return nil, false
	}
	if entry.Section == "" {
		return d.nodes, true
	}
	body, ok := d.sections[entry.Section]
	if !ok {
		c.issue(UnknownSection, pos, "unknown section %q in %q", entry.Section, entry.File)
	}
	return body, ok
}

func (c *checker) copyType(typ *Type, copied map[*Type]*Type, pos Position) *Type {
	if typ == nil || typ.Kind < Path || typ.Kind > JSON {
		c.issue(InvalidSchema, pos, "a declared input or field has no valid type")
		return nil
	}
	if d := copied[typ]; d != nil {
		return d
	}
	d := &Type{Kind: typ.Kind}
	copied[typ] = d
	switch typ.Kind {
	case Record:
		d.Fields = make(map[string]Field, len(typ.Fields))
		for _, name := range slices.Sorted(maps.Keys(typ.Fields)) {
			field := typ.Fields[name]
			field.Type = c.copyType(field.Type, copied, pos)
			d.Fields[name] = field
		}
	case List:
		d.Elem = c.copyType(typ.Elem, copied, pos)
		d.ElemOptional = typ.ElemOptional
	case Enum:
		if len(typ.Values) == 0 {
			c.issue(InvalidSchema, pos, "an enum requires at least one value")
		}
		c.checkVocabulary(typ.Values, pos, "enum")
		d.Values = slices.Clone(typ.Values)
		if len(typ.WireValues) != 0 {
			if len(typ.WireValues) != len(typ.Values) {
				c.issue(InvalidSchema, pos, "enum case names and JSON values must have the same length")
				break
			}
			d.WireValues = make([]json.RawMessage, len(typ.WireValues))
			for i, raw := range typ.WireValues {
				value, err := decodeInput(raw)
				if key, scalar := scalarEnumCase(value); err != nil || !scalar || key != typ.Values[i] {
					c.issue(InvalidSchema, pos, "enum case %q must match its scalar JSON value", typ.Values[i])
				}
				d.WireValues[i] = slices.Clone(raw)
			}
		}
	case Label:
		if typ.LabelLimit < 0 {
			c.issue(InvalidSchema, pos, "label length must be nonnegative")
		}
		d.LabelLimit = typ.LabelLimit
	}
	return d
}

// ScalarEnum builds a template enum from declared JSON literals. Each wire
// value must have a unique case spelling representable in the language.
func ScalarEnum(values []json.RawMessage) (*Type, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("enum must declare at least one scalar JSON value")
	}
	typ := &Type{Kind: Enum, Values: make([]string, 0, len(values)), WireValues: make([]json.RawMessage, 0, len(values))}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		decoded, err := decodeInput(value)
		if err != nil {
			return nil, err
		}
		key, scalar := scalarEnumCase(decoded)
		if !scalar || !validEnumWord(key) || seen[key] {
			return nil, fmt.Errorf("JSON enum value %s needs a distinct template case word", value)
		}
		seen[key] = true
		typ.Values = append(typ.Values, key)
		typ.WireValues = append(typ.WireValues, slices.Clone(value))
	}
	return typ, nil
}

func (c *checker) checkVocabulary(values []string, pos Position, what string) {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if !validEnumWord(value) || seen[value] {
			c.issue(InvalidSchema, pos, "invalid or duplicate %s value %q", what, value)
		}
		seen[value] = true
	}
}

type slotFlow struct{ may, must uint8 }

func slotBit(kind SlotKind) uint8 { return 1 << (kind - 1) }

func (a slotFlow) either(b slotFlow) slotFlow {
	return slotFlow{may: a.may | b.may, must: a.must & b.must}
}

func (c *checker) sequence(nodes []node, scope checkScope, state markdownState) ([]checkedNode, markdownState, slotFlow) {
	out := make([]checkedNode, 0, len(nodes))
	var slots slotFlow
	for _, n := range nodes {
		il, flow := c.checkNode(n, scope, &state)
		if slots.may&flow.may != 0 {
			c.issue(DuplicateSlot, n.pos, "an engine slot may appear twice on the same path")
		}
		slots.may |= flow.may
		slots.must |= flow.must
		out = append(out, il)
	}
	return out, state, slots
}

func (c *checker) checkNode(n node, scope checkScope, state *markdownState) (checkedNode, slotFlow) {
	il := checkedNode{source: n}
	var slots slotFlow
	switch n.kind {
	case textNode:
		wasHeading := state.labelHeading()
		state.feed(n.text)
		if !wasHeading && state.labelHeading() {
			c.issue(InvalidPlacement, n.pos, "a label may become part of a Setext heading")
		}
	case valueNode, jsonNode:
		il.ref = c.resolve(n.ref, scope, n.pos, true)
		il.placement = state.placement(n)
		if len(il.ref.fields) != 0 {
			kind := il.ref.field().Type.Kind
			c.checkPlacement(n, kind, il.placement)
			if scope.shared {
				c.checkShared(n, kind, il.placement)
			}
			switch {
			case kind == Label && n.kind == valueNode:
				state.feedLabel()
				return il, slots
			case kind == AuthorText && n.kind == valueNode && !il.placement.fence:
				state.feedAuthor()
				return il, slots
			}
		}
		state.feedValue()
	case indexNode:
		if !scope.loop {
			c.issue(UnknownName, n.pos, "@n is only available in the body of #each")
		}
		il.placement = state.placement(n)
		if il.placement.shell {
			c.issue(InvalidPlacement, n.pos, "@n is not a shell word")
		}
		state.feedValue()
	case slotNode:
		p := state.placement(n)
		if !blockPosition(p) {
			c.issue(InvalidPlacement, n.pos, "an engine slot must occupy a top-level line outside code")
		}
		if scope.shared && n.slot.Kind != ContractSlot {
			c.issue(InvalidPlacement, n.pos, "a shared part takes no engine slot but @contract: the others differ for each unit")
		}
		bit := slotBit(n.slot.Kind)
		slots = slotFlow{may: bit, must: bit}
		state.feedValue()
	case ifNode:
		il, slots = c.checkIf(il, scope, state)
	case eachNode:
		il, slots = c.checkEach(il, scope, state)
	case matchNode:
		il, slots = c.checkMatch(il, scope, state)
	case includeNode:
		il, slots = c.checkInclude(il, scope, state)
	case sectionNode:
		il.body, *state, slots = c.block(n.body, scope, *state, n.pos)
	case sharedNode:
		if scope.included {
			c.issue(InvalidPlacement, n.pos, "#shared belongs to the entry template, not to an include")
		}
		if !blockPosition(state.placement(n)) {
			c.issue(InvalidPlacement, n.pos, "#shared must occupy a top-level line outside code")
		}
		inner := scope
		inner.shared = true
		il.body, *state, slots = c.block(n.body, inner, *state, n.pos)
		c.shared = true
	}
	return il, slots
}

// checkShared holds a value of a #shared block to the block's rule: text a
// run supplied enters it only as data on a line of its own, which
// RenderShared returns apart from the instructions around it. A value of a
// closed form (an enum's declared word, a commit) may stand inline: the
// renderer checks each against its form, and neither can carry prose. An id
// is any one token its producer chose, so it is not one of them.
func (c *checker) checkShared(n node, kind Kind, p placement) {
	switch {
	case n.kind == jsonNode || kind == UntrustedText:
		// Already a top-level data block (checkPlacement).
	case kind == AuthorText:
		if !blockPosition(p) {
			c.issue(InvalidPlacement, n.pos, "in a shared part, author text must occupy a top-level line of its own: it is delivered as data")
		}
	case kind == Enum, kind == Commit:
	default:
		c.issue(InvalidPlacement, n.pos, "a shared part cannot hold a value of kind %s inline: text a run supplies is data there; use it outside #shared", kind)
	}
}

func blockPosition(p placement) bool {
	return p.standalone && !p.fence && !p.heading && !p.inlineCode && !p.container && !p.unsafeInline
}

func (c *checker) checkPlacement(n node, kind Kind, p placement) {
	if n.limit > 0 && kind != AuthorText && kind != UntrustedText {
		c.issue(TypeMismatch, n.pos, "max is only available for author or untrusted text")
	}
	if n.kind == jsonNode || kind == UntrustedText {
		if !blockPosition(p) {
			c.issue(InvalidPlacement, n.pos, "data must occupy a top-level line outside code")
		}
		return
	}
	switch kind {
	case Record, List, JSON:
		c.issue(TypeMismatch, n.pos, "use a field, #each or @json for a structured value")
	case Label:
		if p.fence || p.heading || p.inlineCode || p.unsafeInline {
			c.issue(InvalidPlacement, n.pos, "a label requires an ordinary prose or list position")
		}
	case ShellWord, ShellWords:
		if !p.fence || !p.literalShellWord {
			c.issue(InvalidPlacement, n.pos, "a shell value must be at a bare argument position inside a code fence")
		}
	case AuthorText:
		if p.shell {
			c.issue(InvalidPlacement, n.pos, "a shell fence requires explicit shell words")
		}
	case Enum, Commit:
		if p.shell || !p.fence && !p.allInlineCode && (p.inlineCode || p.unsafeInline) {
			c.issue(InvalidPlacement, n.pos, "the value cannot be placed in this code context")
		}
	default:
		if p.shell || !p.fence && (p.inlineCode || p.unsafeInline) {
			c.issue(InvalidPlacement, n.pos, "the value cannot be placed in this code context")
		}
	}
}

func (c *checker) block(nodes []node, scope checkScope, start markdownState, pos Position) ([]checkedNode, markdownState, slotFlow) {
	out, end, slots := c.sequence(nodes, scope, start)
	if !start.compatible(end) {
		c.issue(FenceState, pos, "a block or include must leave its surrounding fence state unchanged")
	}
	return out, end, slots
}

func (c *checker) resolve(parts []string, scope checkScope, pos Position, guarded bool) resolvedRef {
	r, ok := scope.names[parts[0]]
	if !ok {
		c.issue(UnknownName, pos, "unknown input %q", parts[0])
		return resolvedRef{}
	}
	r.path = slices.Clone(r.path)
	r.fields = slices.Clone(r.fields)
	for _, name := range parts[1:] {
		f := r.field()
		child, ok := f.Type.Fields[name]
		if !ok {
			c.issue(UnknownName, pos, "unknown field in %q", parts)
			return resolvedRef{}
		}
		r.path = append(r.path, name)
		r.fields = append(r.fields, child)
	}
	if r.binding < len(c.used) {
		c.used[r.binding] = true
	}
	if guarded {
		for i, field := range r.fields {
			if field.Optional && !scope.hasPresence(r.binding, r.path[:i]) {
				c.issue(UnguardedOptional, pos, "optional reference %q needs a present guard", parts)
				break
			}
		}
	}
	return r
}

func (s checkScope) hasPresence(binding int, prefix []string) bool {
	for _, guard := range s.present {
		if guard.binding == binding && len(guard.path) >= len(prefix) && slices.Equal(guard.path[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

func (s checkScope) withPresence(ref resolvedRef) checkScope {
	s.present = append(slices.Clone(s.present), ref)
	return s
}

func (c *checker) checkIf(il checkedNode, scope checkScope, state *markdownState) (checkedNode, slotFlow) {
	n, cond := il.source, il.source.cond
	il.ref = c.resolve(cond.ref, scope, n.pos, cond.op != presentCond)
	yes, no := scope, scope
	if len(il.ref.fields) != 0 {
		typ := il.ref.field().Type
		switch cond.op {
		case presentCond:
			if cond.not {
				no = no.withPresence(il.ref)
			} else {
				yes = yes.withPresence(il.ref)
			}
		case truthCond:
			if typ.Kind != Flag && typ.Kind != List {
				c.issue(TypeMismatch, n.pos, "a truth test requires a flag or list")
			}
		case isCond, inCond:
			if typ.Kind != Enum {
				c.issue(TypeMismatch, n.pos, "is and in require an enum")
				break
			}
			for _, value := range cond.values {
				if !slices.Contains(typ.Values, value) {
					c.issue(EnumCoverage, n.pos, "unknown enum value %q", value)
				}
			}
		}
	}
	var thenState, elseState markdownState
	var thenSlots, elseSlots slotFlow
	il.body, thenState, thenSlots = c.block(n.body, yes, *state, n.pos)
	il.other, elseState, elseSlots = c.block(n.other, no, *state, n.pos)
	*state = joinMarkdown(thenState, elseState)
	return il, thenSlots.either(elseSlots)
}

func (c *checker) checkEach(il checkedNode, scope checkScope, state *markdownState) (checkedNode, slotFlow) {
	n := il.source
	il.ref = c.resolve(n.ref, scope, n.pos, true)
	il.binding = c.next
	c.next++
	item := Field{Type: &Type{Kind: JSON}}
	if len(il.ref.fields) != 0 {
		typ := il.ref.field().Type
		if typ.Kind == List {
			item = Field{Type: typ.Elem, Optional: typ.ElemOptional}
		} else {
			c.issue(TypeMismatch, n.pos, "#each requires a list")
		}
	}
	inner := scope
	inner.names = maps.Clone(scope.names)
	inner.names[n.name] = resolvedRef{binding: il.binding, fields: []Field{item}}
	inner.loop = true
	var bodyState, emptyState markdownState
	var bodySlots, emptySlots slotFlow
	il.body, bodyState, bodySlots = c.block(n.body, inner, *state, n.pos)
	if bodySlots.may != 0 {
		c.issue(DuplicateSlot, n.pos, "an engine slot in a repeated loop body may appear twice")
	}
	// A later iteration starts either where the loop began or where a
	// previous iteration ended. Check the union and require it to be
	// stable. Otherwise text accumulated across iterations can change the
	// placement of a value or fence before or after the loop.
	repeated := joinMarkdown(*state, bodyState)
	if !sameMarkdownStart(*state, repeated) {
		il.body, bodyState, bodySlots = c.block(n.body, inner, repeated, n.pos)
		if !sameMarkdownStart(repeated, joinMarkdown(repeated, bodyState)) {
			c.issue(InvalidPlacement, n.pos, "a repeated loop must preserve its Markdown context; end the body on its own line")
		}
	}
	il.other, emptyState, emptySlots = c.block(n.other, scope, *state, n.pos)
	*state = joinMarkdown(bodyState, emptyState)
	return il, bodySlots.either(emptySlots)
}

func (c *checker) checkMatch(il checkedNode, scope checkScope, state *markdownState) (checkedNode, slotFlow) {
	n := il.source
	var vocabulary []string
	model := len(n.ref) == 1 && (n.ref[0] == "@model" || n.ref[0] == "@class")
	if model {
		vocabulary = c.targets[n.ref[0]]
		if !n.hasElse {
			c.issue(EnumCoverage, n.pos, "a model or class match requires #otherwise")
		}
	} else {
		il.ref = c.resolve(n.ref, scope, n.pos, true)
		if len(il.ref.fields) != 0 {
			typ := il.ref.field().Type
			if typ.Kind != Enum {
				c.issue(TypeMismatch, n.pos, "#match requires an enum")
			} else {
				vocabulary = typ.Values
			}
		}
	}
	il.arms = make(map[string][]checkedNode, len(n.arms))
	var merged markdownState
	var slots slotFlow
	first := true
	merge := func(end markdownState, flow slotFlow) {
		if first {
			merged, slots, first = end, flow, false
		} else {
			merged, slots = joinMarkdown(merged, end), slots.either(flow)
		}
	}
	for _, arm := range n.arms {
		if _, repeated := il.arms[arm.value]; repeated {
			c.issue(EnumCoverage, arm.pos, "duplicate case value %q", arm.value)
		}
		if !slices.Contains(vocabulary, arm.value) {
			c.issue(EnumCoverage, arm.pos, "unknown case value %q", arm.value)
		}
		body, end, flow := c.block(arm.body, scope, *state, arm.pos)
		il.arms[arm.value] = body
		merge(end, flow)
	}
	if n.hasElse {
		var end markdownState
		var flow slotFlow
		il.other, end, flow = c.block(n.other, scope, *state, n.pos)
		merge(end, flow)
	} else if !model {
		for _, value := range vocabulary {
			if _, ok := il.arms[value]; !ok {
				c.issue(EnumCoverage, n.pos, "match is missing case %q", value)
			}
		}
	}
	*state = merged
	return il, slots
}

func (c *checker) checkInclude(il checkedNode, scope checkScope, state *markdownState) (checkedNode, slotFlow) {
	n := il.source
	if !blockPosition(state.placement(n)) {
		c.issue(InvalidPlacement, n.pos, "an include must occupy a top-level line outside code")
	}
	entry := Entry{File: n.text, Section: n.section}
	if c.visiting[entry] {
		c.issue(IncludeCycle, n.pos, "include cycle through %q", entry.File)
		return il, slotFlow{}
	}
	body, ok := c.entryNodes(entry, n.pos)
	if !ok {
		return il, slotFlow{}
	}
	inner := scope
	inner.included = true
	inner.names = maps.Clone(scope.names)
	for _, alias := range n.aliases {
		r := c.resolve(alias.ref, scope, n.pos, false)
		if len(r.fields) != 0 {
			inner.names[alias.name] = r
		}
	}
	c.visiting[entry] = true
	checked, end, slots := c.sequence(body, inner, *state)
	il.body = checked
	delete(c.visiting, entry)
	wasHeading := end.labelHeading()
	end.endLine(n.eol)
	if !wasHeading && end.labelHeading() {
		c.issue(InvalidPlacement, n.pos, "a label may become part of a Setext heading")
	}
	if !state.compatible(end) {
		c.issue(FenceState, n.pos, "an include must leave its surrounding fence state unchanged")
	}
	*state = end
	return il, slots
}
