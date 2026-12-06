package prompttmpl

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

const templateSuffix = ".tmpl.md"

// Set is a set of parsed, root-relative template sources. It does not read
// files. Check resolves an entry and its includes within the set.
type Set struct {
	docs map[string]*document
}

type document struct {
	nodes    []node
	sections map[string][]node
}

// Parse reads every supplied source in path order. Diagnostics identify the
// first syntax error in each invalid source. A set is returned only if all
// sources parse. Source names must be clean slash-separated paths ending in
// .tmpl.md. Lines and columns are one-based, with columns measured in bytes.
func Parse(sources map[string]string) (*Set, []Diagnostic) {
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	set := &Set{docs: make(map[string]*document, len(names))}
	var diagnostics []Diagnostic
	for _, name := range names {
		doc, err := parseDocument(name, sources[name])
		if err != nil {
			diagnostics = append(diagnostics, *err)
			continue
		}
		set.docs[name] = doc
	}
	if len(diagnostics) != 0 {
		return nil, diagnostics
	}
	return set, nil
}

func parseDocument(name, source string) (*document, *Diagnostic) {
	start := Position{File: name, Line: 1, Column: 1}
	_, pathError := form.Parse[form.RepoPath](name)
	if pathError != nil || !ends(name, templateSuffix) || len(name) == len(templateSuffix) || name[len(name)-len(templateSuffix)-1] == '/' || strings.ContainsRune(name, '\\') {
		return nil, parseIssue(InvalidSource, start, "source name must be a clean root-relative .tmpl.md path")
	}
	if !utf8.ValidString(source) {
		return nil, parseIssue(InvalidSource, start, "template source is not valid UTF-8")
	}
	tokens, err := lex(name, source)
	if err != nil {
		return nil, err
	}
	p := parser{tokens: tokens, sections: map[string][]node{}}
	nodes, err := p.sequence(true)
	if err != nil {
		return nil, err
	}
	if len(p.tokens) != 0 {
		t := p.tokens[0]
		return nil, parseIssue(Syntax, t.pos, "unexpected tag %q", t.text)
	}
	return &document{nodes: nodes, sections: p.sections}, nil
}

func parseIssue(code Code, pos Position, format string, args ...any) *Diagnostic {
	return &Diagnostic{Code: code, Pos: pos, Message: fmt.Sprintf(format, args...)}
}

type parser struct {
	tokens   []token
	sections map[string][]node
	// depth counts the enclosing #if, #each and #match blocks; shared is
	// set inside a #shared block.
	depth  int
	shared bool
}

// sequence leaves its terminating tag for the enclosing block. The owner of
// the block checks both its delimiter and whether that delimiter takes args.
func (p *parser) sequence(atRoot bool) ([]node, *Diagnostic) {
	var nodes []node
	for len(p.tokens) != 0 {
		t := p.tokens[0]
		if !t.tag {
			nodes = append(nodes, node{kind: textNode, text: t.text, pos: t.pos})
			p.tokens = p.tokens[1:]
			continue
		}
		kw, args := tagHeader(t.text)
		if kw == "else" || kw == "#when" || kw == "#otherwise" || begins(kw, "/") {
			break
		}
		p.tokens = p.tokens[1:]
		n, err := p.parseNode(t, kw, args, atRoot)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

func (p *parser) parseNode(t token, kw string, args tagReader, atRoot bool) (node, *Diagnostic) {
	n := node{pos: t.pos, standalone: t.standalone, after: t.after, eol: t.eol}
	var err *Diagnostic
	switch kw {
	case "#if":
		n.kind = ifNode
		n.cond, err = parseCondition(args, t.pos)
		if err == nil {
			err = p.twoArms(&n, "/if")
		}
	case "#each":
		n.kind = eachNode
		n.ref, err = parseReference(args.next(), t.pos)
		if err != nil {
			break
		}
		as, name := args.next(), args.next()
		if as != "as" || !validName(name) || args.more() {
			err = parseIssue(Syntax, t.pos, "expected #each list as name")
			break
		}
		n.name = name
		err = p.twoArms(&n, "/each")
	case "#match":
		n.kind = matchNode
		err = p.parseMatch(&n, args)
	case "#section":
		n.kind = sectionNode
		err = p.parseSection(&n, args, atRoot)
	case "#shared":
		n.kind = sharedNode
		err = p.parseShared(&n, args)
	case ">":
		n.kind = includeNode
		err = parseInclude(&n, args)
	case "@n":
		n.kind = indexNode
		err = noArguments(args, t.pos, kw)
	case "@json":
		n.kind = jsonNode
		n.ref, err = parseReference(args.next(), t.pos)
		if err == nil {
			err = noArguments(args, t.pos, kw)
		}
	case "@contract", "@submission", "@inputs", "@artifacts":
		n.kind = slotNode
		n.slot, err = parseSlot(kw, args, t.pos)
	default:
		if kw == "" || kw[0] == '#' || kw[0] == '@' {
			err = parseIssue(Syntax, t.pos, "unknown tag %q", t.text)
			break
		}
		n.kind = valueNode
		n.ref, err = parseReference(kw, t.pos)
		if err == nil {
			n.limit, err = parseLimit(args, t.pos)
		}
	}
	return n, err
}

// parseShared reads a #shared block. Every unit of a step gets the same
// one, so it stands outside every conditional and loop, and never inside
// another.
func (p *parser) parseShared(n *node, args tagReader) *Diagnostic {
	if err := noArguments(args, n.pos, "#shared"); err != nil {
		return err
	}
	if p.depth != 0 || p.shared {
		return parseIssue(Syntax, n.pos, "#shared cannot be inside #if, #each, #match or another #shared")
	}
	if !n.standalone {
		return parseIssue(InvalidPlacement, n.pos, "#shared must occupy its own line")
	}
	p.shared = true
	body, err := p.sequence(false)
	p.shared = false
	if err != nil {
		return err
	}
	n.body = body
	return p.close("/shared", n.pos, true)
}

func (p *parser) twoArms(n *node, close string) *Diagnostic {
	p.depth++
	defer func() { p.depth-- }()
	var err *Diagnostic
	n.body, err = p.sequence(false)
	if err != nil {
		return err
	}
	if p.head() == "else" {
		n.hasElse = true
		if err = p.close("else", n.pos, false); err != nil {
			return err
		}
		n.other, err = p.sequence(false)
		if err != nil {
			return err
		}
	}
	return p.close(close, n.pos, false)
}

func (p *parser) head() string {
	if len(p.tokens) == 0 || !p.tokens[0].tag {
		return ""
	}
	kw, _ := tagHeader(p.tokens[0].text)
	return kw
}

func (p *parser) close(want string, open Position, standalone bool) *Diagnostic {
	if len(p.tokens) == 0 {
		return parseIssue(Syntax, open, "unclosed block; expected %s", want)
	}
	t := p.tokens[0]
	kw, args := tagHeader(t.text)
	if kw != want {
		return parseIssue(Syntax, t.pos, "expected %s, got %q", want, t.text)
	}
	if standalone && !t.standalone {
		return parseIssue(InvalidPlacement, t.pos, "%s must occupy its own line", want)
	}
	if err := noArguments(args, t.pos, want); err != nil {
		return err
	}
	p.tokens = p.tokens[1:]
	return nil
}

func (p *parser) parseSection(n *node, args tagReader, atRoot bool) *Diagnostic {
	if !atRoot {
		return parseIssue(Syntax, n.pos, "sections can only be declared at the top level")
	}
	if !n.standalone {
		return parseIssue(InvalidPlacement, n.pos, "section tag must occupy its own line")
	}
	name := args.next()
	if !validName(name) || args.more() {
		return parseIssue(Syntax, n.pos, "expected #section name")
	}
	if _, present := p.sections[name]; present {
		return parseIssue(Syntax, n.pos, "duplicate section %q", name)
	}
	body, err := p.sequence(false)
	if err != nil {
		return err
	}
	if err = p.close("/section", n.pos, true); err != nil {
		return err
	}
	n.text, n.body = name, body
	p.sections[name] = body
	return nil
}

func (p *parser) parseMatch(n *node, args tagReader) *Diagnostic {
	name := args.next()
	if err := noArguments(args, n.pos, "#match name"); err != nil {
		return err
	}
	var err *Diagnostic
	if name == "@model" || name == "@class" {
		n.ref = []string{name}
	} else if n.ref, err = parseReference(name, n.pos); err != nil {
		return err
	}
	p.depth++
	defer func() { p.depth-- }()
	before, err := p.sequence(false)
	if err != nil {
		return err
	}
	for _, v := range before {
		if v.kind != textNode || strings.TrimSpace(v.text) != "" {
			return parseIssue(Syntax, v.pos, "expected #when or #otherwise before match content")
		}
	}
	for p.head() == "#when" {
		t := p.tokens[0]
		_, words := tagHeader(t.text)
		value := words.next()
		if !validEnumWord(value) || words.more() {
			return parseIssue(Syntax, t.pos, "expected #when value")
		}
		p.tokens = p.tokens[1:]
		body, err := p.sequence(false)
		if err != nil {
			return err
		}
		n.arms = append(n.arms, matchArm{pos: t.pos, value: value, body: body})
	}
	if p.head() == "#otherwise" {
		n.hasElse = true
		if err = p.close("#otherwise", n.pos, false); err != nil {
			return err
		}
		n.other, err = p.sequence(false)
		if err != nil {
			return err
		}
	}
	if err = p.close("/match", n.pos, false); err != nil {
		return err
	}
	if len(n.arms) == 0 && !n.hasElse {
		return parseIssue(Syntax, n.pos, "match must have a #when or #otherwise arm")
	}
	return nil
}

func parseCondition(args tagReader, pos Position) (condition, *Diagnostic) {
	var c condition
	name := args.next()
	if name == "not" && args.more() {
		c.not = true
		name = args.next()
	}
	var err *Diagnostic
	op := args.next()
	if name == "present" && op != "" && !args.more() {
		c.op = presentCond
		c.ref, err = parseReference(op, pos)
		return c, err
	}
	c.ref, err = parseReference(name, pos)
	if err != nil {
		return c, err
	}
	switch op {
	case "":
		c.op = truthCond
	case "is":
		word := args.next()
		if !validEnumWord(word) || args.more() {
			return c, parseIssue(Syntax, pos, "expected name is value")
		}
		c.op, c.values = isCond, []string{word}
	case "in":
		values, ok := args.enumList()
		if !ok {
			return c, parseIssue(Syntax, pos, "expected a comma-separated set of enum values")
		}
		c.op, c.values = inCond, values
	default:
		return c, parseIssue(Syntax, pos, "expected a flag, list, presence test, or enum comparison")
	}
	return c, nil
}

func parseInclude(n *node, args tagReader) *Diagnostic {
	if !n.standalone {
		return parseIssue(InvalidPlacement, n.pos, "include must occupy its own line")
	}
	path, section, selected := splitAt(args.next(), '#')
	_, pathError := form.Parse[form.RepoPath](path)
	if pathError != nil || ends(path, templateSuffix) || strings.ContainsRune(path, '\\') {
		return parseIssue(InvalidReference, n.pos, "include needs a clean root-relative path without .tmpl.md")
	}
	if selected && !validName(section) {
		return parseIssue(InvalidReference, n.pos, "invalid include section %q", section)
	}
	n.text, n.section = path+templateSuffix, section
	seen := map[string]bool{}
	for args.more() {
		name, value, ok := splitAt(args.next(), '=')
		if !ok || !validName(name) {
			return parseIssue(Syntax, n.pos, "expected include binding name=reference")
		}
		if seen[name] {
			return parseIssue(Syntax, n.pos, "duplicate include binding %q", name)
		}
		ref, err := parseReference(value, n.pos)
		if err != nil {
			return err
		}
		seen[name] = true
		n.aliases = append(n.aliases, binding{name: name, ref: ref})
	}
	return nil
}

func parseSlot(name string, args tagReader, pos Position) (Slot, *Diagnostic) {
	var slot Slot
	switch name {
	case "@contract":
		slot.Kind = ContractSlot
		if !args.more() {
			slot.Form = DefaultContract
			return slot, nil
		}
		switch args.next() {
		case "form=types":
			slot.Form = TypesContract
		case "form=json":
			slot.Form = JSONContract
		default:
			return Slot{}, parseIssue(Syntax, pos, "contract format must be form=types, form=json or omitted")
		}
		return slot, noArguments(args, pos, name)
	case "@submission":
		slot.Kind = SubmissionSlot
	case "@inputs":
		slot.Kind = InputsSlot
	case "@artifacts":
		slot.Kind = ArtifactsSlot
	}
	return slot, noArguments(args, pos, name)
}

func parseLimit(args tagReader, pos Position) (int, *Diagnostic) {
	if !args.more() {
		return 0, nil
	}
	key, value, ok := splitAt(args.next(), '=')
	if !ok || key != "max" || value == "" || args.more() {
		return 0, parseIssue(Syntax, pos, "expected max=positive-integer")
	}
	for i := range len(value) {
		if !digit(value[i]) {
			return 0, parseIssue(Syntax, pos, "expected max=positive-integer")
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, parseIssue(Syntax, pos, "expected max=positive-integer")
	}
	return n, nil
}

func noArguments(args tagReader, pos Position, name string) *Diagnostic {
	if args.more() {
		return parseIssue(Syntax, pos, "unexpected arguments to %s", name)
	}
	return nil
}

func parseReference(raw string, pos Position) ([]string, *Diagnostic) {
	var path []string
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i < len(raw) && raw[i] != '.' {
			continue
		}
		part := raw[start:i]
		if !validName(part) {
			return nil, parseIssue(InvalidReference, pos, "invalid reference %q", raw)
		}
		path = append(path, part)
		start = i + 1
	}
	return path, nil
}

func validName(s string) bool {
	if len(s) == 0 || !(letter(s[0]) || s[0] == '_') {
		return false
	}
	return validEnumWord(s)
}

func validEnumWord(s string) bool {
	if s == "" {
		return false
	}
	word, number := true, digit(s[0]) || s[0] == '-'
	for i := range len(s) {
		b := s[i]
		word = word && (letter(b) || digit(b) || b == '_' || b == '-')
		number = number && (digit(b) || b == '.' || b == '+' || b == '-' || b == 'e' || b == 'E')
	}
	return word || number && json.Valid([]byte(s))
}

type tagReader struct{ rest string }

func tagHeader(s string) (string, tagReader) {
	if begins(s, ">") {
		return ">", tagReader{rest: s[1:]}
	}
	r := tagReader{rest: s}
	return r.next(), r
}

func (r *tagReader) next() string {
	r.rest = strings.TrimLeft(r.rest, " \t")
	end := 0
	for end < len(r.rest) && r.rest[end] != ' ' && r.rest[end] != '\t' {
		end++
	}
	word := r.rest[:end]
	r.rest = r.rest[end:]
	return word
}

func (r tagReader) more() bool { return !horizontalSpace(r.rest) }

func (r *tagReader) enumList() ([]string, bool) {
	var values []string
	for {
		word, rest, more := splitAt(r.rest, ',')
		word = strings.Trim(word, " \t")
		if !validEnumWord(word) {
			return nil, false
		}
		values = append(values, word)
		if !more {
			return values, true
		}
		r.rest = rest
	}
}

func splitAt(s string, sep byte) (left, right string, found bool) {
	for i := range len(s) {
		if s[i] == sep {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}
