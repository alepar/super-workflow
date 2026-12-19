package wf

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

// Output schema: the JSON schema of an agent's output type, derived by
// reflection, and the Submission block the Engine appends to an agent
// instruction.
//
// Owns: the schema text an agent follows (object, properties, required, the
// JSON primitive types, arrays, maps, enums of registered Enum-typed fields,
// json tags, omitempty and the pattern tag of string fields, form.Of values),
// the block's wording, and the filled example of an output type.
// Does not: validate submissions (Submit decodes into O and runs the checks;
// a pattern tag is shown to the agent here and checked by validateAgentTags),
// share a layer with fsx's schema-subset validator (a different direction), or
// choose the submit command line (the caller passes it verbatim).
// Extend by: a new supported Go type shape is one case in schemaWalk.shape.

const submissionFormat = `## Submission

Work in %[1]s. Use absolute paths under it for every file you read, edit or test.

When the work is done, write your result as JSON to a file outside %[1]s and outside any other git worktree, for example in a directory made by mktemp -d: a result file left in a worktree stops its removal. It must match this JSON schema:

%[2]s

Then run this exact command, with <file> replaced by that file's absolute path:

%[3]s
`

// submissionBlock renders the Submission block for output type t. enums are the
// definition's registered Enums; submit is the exact command line, with its
// <file> placeholder.
func submissionBlock(t reflect.Type, enums []*enumData, workspace, submit string, output ...string) string {
	out := ""
	if len(output) != 0 {
		out = output[0]
	}
	return submissionBlockWithMode(t, enums, workspace, submit, out, true)
}

func submissionBlockWithMode(t reflect.Type, enums []*enumData, workspace, submit, output string, stdinSubmit bool) string {
	if output != "" {
		if stdinSubmit {
			return fmt.Sprintf("## Submission\n\nWork in %s. Use absolute paths under it for every file you read, edit or test.\n\nSubmit your JSON result matching this schema:\n\n%s\n\nPipe JSON directly in one command (writes %s, validates without spending an attempt on error, and settles):\n\n%s <<'EOF'\n<JSON>\nEOF\n", workspace, outputSchema(t, enums), output, submit)
		}
		return fmt.Sprintf("## Submission\n\nWork in %s. Use absolute paths under it for every file you read, edit or test.\n\nWrite your result as JSON to this allocated output file: %s\nIt must match this JSON schema:\n\n%s\n\nThen run this exact command:\n\n%s\n", workspace, output, outputSchema(t, enums), submit)
	}
	return fmt.Sprintf(submissionFormat, workspace, outputSchema(t, enums), submit)
}

// outputSchema returns the indented JSON schema of t. Keys are sorted, so the
// text is deterministic for a fixed type and Enum set.
func outputSchema(t reflect.Type, enums []*enumData) string {
	b, err := json.MarshalIndent(resultSchema(t, enums), "", "  ")
	if err != nil {
		panic("wf: marshalling an output schema: " + err.Error()) // maps of strings and Enum values
	}
	return string(b)
}

// resultSchema is the shared set of wire-format facts for both contract
// renderers and the schema export.
func resultSchema(t reflect.Type, enums []*enumData) map[string]any {
	w := &schemaWalk{enums: enums, active: map[reflect.Type]bool{}}
	return w.of(t)
}

type schemaWalk struct {
	enums  []*enumData
	active map[reflect.Type]bool // structs being walked, to stop on recursion
}

func (w *schemaWalk) of(t reflect.Type) map[string]any {
	s := w.shape(t)
	if e := enumFor(t, w.enums); e != nil {
		vals := enumSchemaValues(e)
		s["enum"] = vals
		if len(e.descriptions) > 0 {
			// Keep the original value set for existing consumers. Each
			// const branch carries the annotation for that wire value.
			alternatives := make([]map[string]any, len(vals))
			for i, value := range vals {
				item := map[string]any{"const": value}
				if text := e.descriptions[i]; text != "" {
					item["description"] = text
				}
				alternatives[i] = item
			}
			s["anyOf"] = alternatives
		}
	}
	return s
}

// enumValues returns the registered Enum values of t. Only a named type can
// identify an Enum: NewEnum over plain strings must not constrain every string.
func (w *schemaWalk) enumValues(t reflect.Type) []any {
	if e := enumFor(t, w.enums); e != nil {
		return enumSchemaValues(e)
	}
	return nil
}

func enumSchemaValues(e *enumData) []any {
	vals := reflect.ValueOf(e.vals)
	out := make([]any, vals.Len())
	for i := range out {
		out[i] = vals.Index(i).Interface()
	}
	return out
}

var (
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
	formSchemaType    = reflect.TypeFor[formSchemer]()
)

// formSchemer is a form.Of value: text whose grammar states its schema.
type formSchemer interface{ Schema() form.Schema }

// formSchema returns the schema facts of a form.Of type or a pointer to one.
func formSchema(t reflect.Type) (form.Schema, bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if !t.Implements(formSchemaType) {
		return form.Schema{}, false
	}
	return reflect.Zero(t).Interface().(formSchemer).Schema(), true
}

// ownEncoding reports a type whose Go shape says nothing about its wire shape.
func ownEncoding(t reflect.Type) bool {
	for _, x := range []reflect.Type{t, reflect.PointerTo(t)} {
		if x.Implements(jsonMarshalerType) || x.Implements(textMarshalerType) {
			return true
		}
	}
	return false
}

func (w *schemaWalk) shape(t reflect.Type) map[string]any {
	if t == reflect.TypeFor[RunPath]() {
		return map[string]any{"type": "object", "properties": map[string]any{runPathMarker: map[string]any{"type": "string", "minLength": 1, "description": "Clean relative path inside RunDir; no absolute path or traversal."}}, "required": []string{runPathMarker}, "additionalProperties": false}
	}
	if fs, ok := formSchema(t); ok {
		s := map[string]any{"type": "string"}
		if fs.Pattern != "" {
			s["pattern"] = fs.Pattern
		}
		if fs.Values != nil {
			s["enum"] = fs.Values
		}
		if fs.Example != "" {
			s["examples"] = []string{fs.Example}
		}
		return s
	}
	if ownEncoding(t) {
		return map[string]any{}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return w.of(t.Elem())
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": "string"} // encoding/json: base64
		}
		return map[string]any{"type": "array", "items": w.of(t.Elem())}
	case reflect.Array:
		return map[string]any{"type": "array", "items": w.of(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": w.of(t.Elem())}
	case reflect.Struct:
		return w.object(t)
	}
	return map[string]any{} // interface: any JSON value
}

func (w *schemaWalk) object(t reflect.Type) map[string]any {
	if w.active[t] {
		return map[string]any{"type": "object"}
	}
	w.active[t] = true
	defer delete(w.active, t)
	props := map[string]any{}
	var required []string
	w.fields(t, props, &required)
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// fields follows encoding/json: "-" skips a field, an untagged embedded struct
// flattens, unexported fields are skipped, and omitempty or omitzero means not
// required. A pattern:"..." tag on a string field becomes its "pattern", and
// minlen:"N" and maxlen:"N" tags become "minLength" and "maxLength" on a
// string or each item of a string array. A minimum tag on a numeric field
// becomes "minimum". The description tag documents the field's purpose.
func (w *schemaWalk) fields(t reflect.Type, props map[string]any, required *[]string) {
	for _, f := range jsonFields(t) {
		fs := w.of(f.field.Type)
		if description := strings.TrimSpace(f.field.Tag.Get("description")); description != "" {
			fs["description"] = description
		}
		if p, ok := f.field.Tag.Lookup("pattern"); ok && fs["type"] == "string" {
			fs["pattern"] = p
		}
		text := fs
		if fs["type"] == "array" {
			text, _ = fs["items"].(map[string]any)
		}
		if text["type"] == "string" {
			if n, ok, err := maxlenOf(f.field.Tag); ok && err == nil {
				text["maxLength"] = n
			}
			if raw, ok := f.field.Tag.Lookup("minlen"); ok {
				if n, err := strconv.Atoi(raw); err == nil && n >= 0 && strconv.Itoa(n) == raw {
					text["minLength"] = n
				}
			}
		}
		if raw, ok := f.field.Tag.Lookup("minimum"); ok && (fs["type"] == "integer" || fs["type"] == "number") {
			var n json.Number
			if json.Unmarshal([]byte(raw), &n) == nil && string(n) == raw {
				fs["minimum"] = n
			}
		}
		props[f.name] = fs
		if !f.optional {
			*required = append(*required, f.name)
		}
	}
}

// outputExample returns an indented JSON value of type t with every field
// filled: a form.Of value with its grammar's example, an Enum-typed value
// with its first value, a list and a map with one element, and an
// optional field like a required one. A type with its own encoding is
// null. Keys are sorted.
func outputExample(t reflect.Type, enums []*enumData) string {
	w := &schemaWalk{enums: enums, active: map[reflect.Type]bool{}}
	b, err := json.MarshalIndent(w.example(t), "", "  ")
	if err != nil {
		panic("wf: marshalling an output example: " + err.Error()) // built from JSON values only
	}
	return string(b)
}

func (w *schemaWalk) example(t reflect.Type) any {
	if t == reflect.TypeFor[RunPath]() {
		return map[string]any{runPathMarker: "path/in/run-dir"}
	}
	if fs, ok := formSchema(t); ok {
		return fs.Example
	}
	if vals := w.enumValues(t); len(vals) > 0 {
		return vals[0]
	}
	if ownEncoding(t) {
		return nil
	}
	switch t.Kind() {
	case reflect.Pointer:
		return w.example(t.Elem())
	case reflect.String:
		return "text"
	case reflect.Bool:
		return false
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return 0
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return ""
		}
		return []any{w.example(t.Elem())}
	case reflect.Array:
		return []any{w.example(t.Elem())}
	case reflect.Map:
		key := "key"
		if fs, ok := formSchema(t.Key()); ok {
			key = fs.Example
		}
		return map[string]any{key: w.example(t.Elem())}
	case reflect.Struct:
		if w.active[t] {
			return nil
		}
		w.active[t] = true
		defer delete(w.active, t)
		out := map[string]any{}
		for _, f := range jsonFields(t) {
			out[f.name] = w.example(f.field.Type)
		}
		return out
	}
	return nil // interface: any JSON value
}
