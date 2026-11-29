package wf

import (
	"maps"
	"slices"
)

// ResultField identifies a JSON field in the declared output of an agent
// state. State is the qualified state path. Field is the field's location
// inside the result, with [] for array items and .* for map values.
type ResultField struct {
	State string
	Field string
}

// UndescribedResultFields lists agent result fields without a description
// tag. It uses the same visible fields as output schemas and includes
// nested definitions. The order is declaration order by agent, then field
// path order within each agent.
func UndescribedResultFields(d *Def) []ResultField {
	var out []ResultField
	var collect func(DefView)
	collect = func(v DefView) {
		for _, state := range v.States {
			for _, field := range undescribedFields(state.node) {
				out = append(out, ResultField{State: state.Path, Field: field})
			}
		}
		for _, child := range v.Children {
			collect(child)
		}
	}
	collect(inspectStructure(d))
	return out
}

func ruleResultDescription(c *lintCtx) []Problem {
	var out []Problem
	for _, state := range c.states {
		for _, field := range undescribedFields(state.node) {
			p := state.node.problem(RuleResultDescription, "result field %s has no description tag", field)
			p.Severity = SeverityWarning
			out = append(out, p)
		}
	}
	return out
}

func undescribedFields(n *node) []string {
	k, ok := n.kind.(*agentKind)
	if !ok {
		return nil
	}
	var out []string
	var visit func(map[string]any, string)
	visit = func(s map[string]any, path string) {
		if fields, ok := s["properties"].(map[string]any); ok {
			for _, name := range slices.Sorted(maps.Keys(fields)) {
				p := name
				if path != "" {
					p = path + "." + name
				}
				property := fields[name].(map[string]any)
				if description, _ := property["description"].(string); description == "" {
					out = append(out, p)
				}
				visit(property, p)
			}
		}
		if item, ok := s["items"].(map[string]any); ok {
			visit(item, path+"[]")
		}
		if value, ok := s["additionalProperties"].(map[string]any); ok {
			if path != "" {
				path += "."
			}
			visit(value, path+"*")
		}
	}
	visit(resultSchema(k.outT, n.def.enums), "")
	return out
}
