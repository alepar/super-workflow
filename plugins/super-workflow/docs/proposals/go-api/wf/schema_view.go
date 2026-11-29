package wf

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
)

// OutputSchema returns an agent state's declared JSON result schema, using
// the same enums and field rules as its delivered prompt. Other state kinds
// return nil. Reading it never runs a user closure or changes the definition.
func (s StateView) OutputSchema() json.RawMessage {
	if s.node == nil {
		return nil
	}
	agent, ok := s.node.kind.(*agentKind)
	if !ok {
		return nil
	}
	return json.RawMessage(outputSchema(agent.ops.(outputTyper).outputType(), s.node.def.enums))
}

// OutputExample returns a filled example of an agent state's declared
// result: every field present, with a form value's grammar example and an
// Enum's first value. Other state kinds return nil. It is not part of the
// delivered prompt.
func (s StateView) OutputExample() json.RawMessage {
	if s.node == nil {
		return nil
	}
	agent, ok := s.node.kind.(*agentKind)
	if !ok {
		return nil
	}
	return json.RawMessage(outputExample(agent.ops.(outputTyper).outputType(), s.node.def.enums))
}

// AgentOutputSchema is an agent state's declared JSON result schema paired
// with its full StateView path, including the root and any child definitions.
type AgentOutputSchema struct {
	Path   string
	Schema json.RawMessage
}

// AgentOutputSchemas returns the declared result schemas of d and its child
// definitions, sorted by full state path. It does not read prompt assets
// or run workflow steps.
func AgentOutputSchemas(d *Def) []AgentOutputSchema {
	var schemas []AgentOutputSchema
	var collect func(DefView)
	collect = func(view DefView) {
		for _, state := range view.States {
			if schema := state.OutputSchema(); schema != nil {
				schemas = append(schemas, AgentOutputSchema{Path: state.Path, Schema: schema})
			}
		}
		for _, child := range view.Children {
			collect(child)
		}
	}
	collect(inspectStructure(d))
	slices.SortFunc(schemas, func(a, b AgentOutputSchema) int {
		return strings.Compare(a.Path, b.Path)
	})
	return schemas
}

// OutputSchemaFor returns the same JSON schema an agent returning T would
// receive in d. Use it for typed result contracts outside agent states.
// A nil definition supplies no registered enums.
func OutputSchemaFor[T any](d *Def) json.RawMessage {
	var enums []*enumData
	if d != nil {
		enums = d.enums
	}
	return json.RawMessage(outputSchema(reflect.TypeFor[T](), enums))
}
