package wf

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

// oversizedFence is a fenced block an author wrote that is larger than a
// page of the default envelope: Line is its opening fence, one-based.
type oversizedFence struct{ Line, Bytes, Lines int }

// oversizedFences finds, in a prompt's source text, each closed fenced
// block that no page of the default envelope can hold. A paged run never
// cuts a fenced block, so a unit whose prompt holds one fails blocked at its
// first fetch. The size is known without values: a placeholder inside the
// fence can only make it larger. A labelled data block is not counted; its
// value goes to a file.
func oversizedFences(source string) []oversizedFence {
	env := harness.PromptEnvelopeFor("", nil)
	lines := readableLines(source)
	data := prompttmpl.DataFences(lines)
	var out []oversizedFence
	for _, f := range prompttmpl.CodeFences(lines) {
		for len(data) > 0 && data[0].Close < f.Open {
			data = data[1:]
		}
		if !f.Closed || len(data) > 0 && data[0].Label < f.Open {
			continue
		}
		size := 0
		for _, l := range lines[f.Open : f.Close+1] {
			size += len(l) + 1
		}
		if rows := f.Close - f.Open + 1; size > env.Bytes || rows > env.Lines {
			out = append(out, oversizedFence{Line: f.Open + 1, Bytes: size, Lines: rows})
		}
	}
	return out
}

func (f oversizedFence) message(where string) string {
	env := harness.PromptEnvelopeFor("", nil)
	return fmt.Sprintf("%sthe fenced block at line %d is %d bytes and %d lines, more than one page of a paged run holds (%d bytes, %d lines); a paged run never cuts a fenced block, so this state's unit would fail blocked at its first fetch: shorten the block, or put its content in a file and give the path",
		where, f.Line, f.Bytes, f.Lines, env.Bytes, env.Lines)
}

// ruleAuthorFence notes an agent state whose prompt source holds a fenced
// block larger than a page: inline prompt text and typed templates with
// their includes. It is a note, because only a paged run is affected; the
// run-time refusal is the backstop.
func ruleAuthorFence(c *lintCtx) []Problem {
	root := c.d.assets
	for i := len(c.ancestors) - 1; root == "" && i >= 0; i-- {
		root = c.ancestors[i].assets
	}
	var out []Problem
	for _, n := range c.d.nodes {
		k, ok := n.kind.(*agentKind)
		if !ok {
			continue
		}
		path := n.def.name + "/" + n.name
		if k.prompt.template != nil {
			out = append(out, templateFenceNotes(n, path, root)...)
		} else if k.prompt.path == "" && k.prompt.item == nil {
			for _, f := range oversizedFences(k.prompt.text) {
				out = append(out, Problem{Rule: RuleAuthorFence, Path: path, Msg: f.message(""), Severity: SeverityNote})
			}
		}
	}
	return out
}

// templateFenceNotes is the oversized fences of n's template sources under
// root, as notes. A template that cannot be read reports nothing here: the
// template check reports that.
func templateFenceNotes(n *node, path, root string) []Problem {
	if root == "" {
		return nil
	}
	assets, closeRoot := openTemplateAssets(root)
	defer closeRoot()
	t, _, _, _ := captureTemplate(n, assets)
	var out []Problem
	for _, file := range slices.Sorted(maps.Keys(t.sources)) {
		for _, f := range oversizedFences(t.sources[file]) {
			d := prompttmpl.Diagnostic{Code: prompttmpl.FenceTooLarge, Pos: prompttmpl.Position{File: file, Line: f.Line, Column: 1}, Message: strings.TrimSpace(f.message(""))}
			out = append(out, Problem{Rule: RuleAuthorFence, Path: path, Msg: f.message(file + ": "), Severity: SeverityNote, TemplateDiagnostic: &d})
		}
	}
	return out
}
