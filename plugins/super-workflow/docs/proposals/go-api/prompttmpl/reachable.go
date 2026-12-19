package prompttmpl

import (
	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

// ModelSelector is a match on the target model's family or class.
type ModelSelector struct {
	Position Position
	Key      string
	Arms     []string // names declared by #when
}

// ParseReachable parses entries and their transitive includes. The caller
// supplies source bytes by name. Each file is read at most once. Only the
// selected section contributes dependencies when an entry selects one.
func ParseReachable(entries []Entry, read func(file string) (string, error)) (*Set, []ModelSelector, []Diagnostic) {
	set := &Set{docs: map[string]*document{}}
	g := sourceGraph{
		set:     set,
		read:    read,
		readSet: map[string]bool{},
		visited: map[Entry]bool{},
	}
	for _, entry := range entries {
		g.visit(entry, Position{File: entry.File, Line: 1, Column: 1})
	}
	if len(g.diagnostics) > 0 {
		return nil, nil, g.diagnostics
	}
	return set, g.selectors, nil
}

type sourceGraph struct {
	set         *Set
	read        func(string) (string, error)
	readSet     map[string]bool
	visited     map[Entry]bool
	selectors   []ModelSelector
	diagnostics []Diagnostic
}

func (g *sourceGraph) document(file string, pos Position) *document {
	if g.readSet[file] {
		return g.set.docs[file]
	}
	g.readSet[file] = true
	if _, err := form.Parse[form.TemplatePath](file); err != nil {
		g.diagnostics = append(g.diagnostics, *parseIssue(InvalidSource, pos, "%v", err))
		return nil
	}
	text, err := g.read(file)
	if err != nil {
		g.diagnostics = append(g.diagnostics, *parseIssue(UnknownInclude, pos, "read template %q: %v", file, err))
		return nil
	}
	doc, diag := parseDocument(file, text)
	if diag != nil {
		g.diagnostics = append(g.diagnostics, *diag)
		return nil
	}
	g.set.docs[file] = doc
	return doc
}

func (g *sourceGraph) visit(entry Entry, pos Position) {
	if g.visited[entry] {
		return
	}
	g.visited[entry] = true
	doc := g.document(entry.File, pos)
	if doc == nil {
		return
	}
	nodes := doc.nodes
	if entry.Section != "" {
		var ok bool
		nodes, ok = doc.sections[entry.Section]
		if !ok {
			g.diagnostics = append(g.diagnostics, *parseIssue(UnknownSection, pos, "unknown section %q in %q", entry.Section, entry.File))
			return
		}
	}
	g.walk(nodes)
}

func (g *sourceGraph) walk(nodes []node) {
	for _, n := range nodes {
		switch n.kind {
		case includeNode:
			g.visit(Entry{File: n.text, Section: n.section}, n.pos)
		case matchNode:
			if len(n.ref) == 1 && (n.ref[0] == "@model" || n.ref[0] == "@class") {
				selector := ModelSelector{Position: n.pos, Key: n.ref[0]}
				for _, arm := range n.arms {
					selector.Arms = append(selector.Arms, arm.value)
				}
				g.selectors = append(g.selectors, selector)
			}
			for _, arm := range n.arms {
				g.walk(arm.body)
			}
		}
		g.walk(n.body)
		g.walk(n.other)
	}
}
