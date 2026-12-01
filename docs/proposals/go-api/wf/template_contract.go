package wf

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

// ContractForm selects how a template's output contract is written.
type ContractForm = prompttmpl.ContractForm

const (
	ContractJSON  ContractForm = prompttmpl.JSONContract
	ContractTypes ContractForm = prompttmpl.TypesContract
)

// ContractForm sets the default for template contracts on this definition.
// A template may choose a different form at its contract slot.
func (d *Def) ContractForm(form ContractForm) *Def {
	if d.sealed {
		d.misuse("ContractForm after the definition was used")
	} else if form != ContractJSON && form != ContractTypes {
		d.misuse(fmt.Sprintf("unknown contract form %d", form))
	} else {
		d.contractForm = form
	}
	return d
}

func (d *Def) effectiveContractForm() ContractForm {
	if d.contractForm == 0 {
		return ContractJSON
	}
	return d.contractForm
}

// templateContractFingerprint adds the result shape, its annotations and
// the effective default form to a template state's definition hash.
func templateContractFingerprint(n *node) string {
	schema := outputSchema(n.kind.(*agentKind).outT, n.def.enums)
	return hashBytes(append([]byte{byte(n.def.effectiveContractForm())}, schema...))
}

func templateContractFence(n *node, form prompttmpl.ContractForm) (string, feedBlock, error) {
	if form == prompttmpl.DefaultContract {
		form = n.def.effectiveContractForm()
	}
	k := n.kind.(*agentKind)
	schema := resultSchema(k.outT, n.def.enums)

	var text, language string
	switch form {
	case ContractJSON:
		raw, err := json.MarshalIndent(schema, "", "  ")
		if err != nil {
			return "", feedBlock{}, fmt.Errorf("encoding result schema: %w", err)
		}
		text, language = string(raw), "json"
	case ContractTypes:
		var out compactContract
		out.comments(schema, "")
		out.writeType(schema, "")
		if out.err != nil {
			return "", feedBlock{}, fmt.Errorf("encoding result types: %w", out.err)
		}
		text, language = out.body.String(), "text"
	default:
		return "", feedBlock{}, fmt.Errorf("unknown contract form %d", form)
	}
	fence := strings.Repeat("`", max(3, longestRun(text, '`')+1))
	fenced := fence + language + "\n" + text + "\n" + fence
	return fenced, feedBlock{Info: language, Payload: text, Instruction: true}, nil
}

func templateContractFences(n *node) (map[string]feedBlock, error) {
	fences := make(map[string]feedBlock, 2)
	for _, form := range [...]prompttmpl.ContractForm{ContractJSON, ContractTypes} {
		fenced, block, err := templateContractFence(n, form)
		if err != nil {
			return nil, err
		}
		fences[joinedLines(readableLines(fenced))] = block
	}
	return fences, nil
}

func templateContractBlock(n *node, form prompttmpl.ContractForm) (string, error) {
	fenced, _, err := templateContractFence(n, form)
	if err != nil {
		return "", err
	}
	return "## Output Contract\n\nWrite JSON matching this contract.\n\n" + fenced, nil
}

type compactContract struct {
	body strings.Builder
	err  error
}

func (c *compactContract) literal(value any) string {
	b, err := json.Marshal(value)
	if err != nil {
		c.err = err
	}
	return string(b)
}

func (c *compactContract) writeType(s map[string]any, indent string) {
	switch allowed := s["enum"].(type) {
	case []any:
		c.union(allowed)
		return
	case []string:
		c.union(allowed)
		return
	}

	switch s["type"] {
	case "array":
		c.body.WriteString("Array<")
		c.nestedType(s["items"].(map[string]any), indent)
		c.body.WriteByte('>')
	case "object":
		if fields, ok := s["properties"].(map[string]any); ok {
			c.object(fields, s, indent)
		} else if items, ok := s["additionalProperties"].(map[string]any); ok {
			c.body.WriteString("Record<string, ")
			c.nestedType(items, indent)
			c.body.WriteByte('>')
		} else {
			c.body.WriteString("object")
		}
	case "string", "integer", "number", "boolean":
		c.body.WriteString(s["type"].(string))
	default:
		c.body.WriteString("unknown")
	}
}

func (c *compactContract) union(values any) {
	// form.Schema provides []string and wf.Enum provides []any.
	write := func(i int, value any) {
		if i > 0 {
			c.body.WriteString(" | ")
		}
		c.body.WriteString(c.literal(value))
	}
	switch vs := values.(type) {
	case []any:
		if len(vs) == 0 {
			c.body.WriteString("never")
		}
		for i, value := range vs {
			write(i, value)
		}
	case []string:
		if len(vs) == 0 {
			c.body.WriteString("never")
		}
		for i, value := range vs {
			write(i, value)
		}
	}
}

func (c *compactContract) nestedType(s map[string]any, indent string) {
	child := indent + "  "
	if c.writeComments(c.annotationLines(s), child, "\n") {
		c.body.WriteString(child)
		c.writeType(s, child)
		c.body.WriteByte('\n')
		c.body.WriteString(indent)
		return
	}
	c.writeType(s, indent)
}

func (c *compactContract) object(fields map[string]any, s map[string]any, indent string) {
	c.body.WriteByte('{')
	closed := s["additionalProperties"] == false
	if len(fields) > 0 || closed {
		c.body.WriteByte('\n')
	}
	child := indent + "  "
	required, _ := s["required"].([]string)
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		property := fields[name].(map[string]any)
		c.comments(property, child)
		c.body.WriteString(child)
		c.body.WriteString(c.literal(name))
		if !slices.Contains(required, name) {
			c.body.WriteByte('?')
		}
		c.body.WriteString(": ")
		c.writeType(property, child)
		c.body.WriteString(",\n")
	}
	if closed {
		c.body.WriteString(child + "// Additional properties are forbidden.\n")
	}
	if len(fields) > 0 || closed {
		c.body.WriteString(indent)
	}
	c.body.WriteByte('}')
}

func (c *compactContract) comments(s map[string]any, indent string) {
	c.writeComments(c.annotationLines(s), indent, "")
}

func (c *compactContract) writeComments(comments []string, indent, prefix string) bool {
	if len(comments) == 0 {
		return false
	}
	c.body.WriteString(prefix)
	for _, comment := range comments {
		for line := range strings.Lines(comment) {
			c.body.WriteString(indent + "// ")
			c.body.WriteString(strings.TrimSpace(line))
			c.body.WriteByte('\n')
		}
	}
	return true
}

func (c *compactContract) annotationLines(s map[string]any) []string {
	var comments []string
	if text, ok := s["description"].(string); ok && text != "" {
		comments = append(comments, text)
	}
	if members, ok := s["anyOf"].([]map[string]any); ok {
		for _, member := range members {
			if text, ok := member["description"].(string); ok && text != "" {
				comments = append(comments, c.literal(member["const"])+" means "+text)
			}
		}
	}
	if pattern, ok := s["pattern"].(string); ok {
		comments = append(comments, "Matches "+c.literal(pattern)+".")
	}
	if limit, ok := s["minLength"].(int); ok {
		comments = append(comments, fmt.Sprintf("Minimum length %d.", limit))
	}
	if limit, ok := s["maxLength"].(int); ok {
		comments = append(comments, fmt.Sprintf("Maximum length %d.", limit))
	}
	if limit, ok := s["minimum"].(json.Number); ok {
		comments = append(comments, "Minimum "+string(limit)+".")
	}
	if examples, ok := s["examples"].([]string); ok {
		for _, example := range examples {
			comments = append(comments, "Example "+c.literal(example)+".")
		}
	}
	return comments
}
