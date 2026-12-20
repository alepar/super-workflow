package wf

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

// templateInputSpec carries modifiers without changing the input's graph
// identity. A projected Out still has to name a valid upstream producer.
type templateInputSpec struct {
	boundKind prompttmpl.Kind
	kind      prompttmpl.Kind
	optional  bool
	projected bool
	member    string
	paramFlag bool
	paramEnum *enumData
	optionDef *Def
}

type qualifiedTemplateInput struct {
	base Input
	edit func(*inputDesc)
}

func (i qualifiedTemplateInput) inputRef() inputDesc {
	d := i.base.inputRef()
	d.templateOnly = true
	i.edit(&d)
	return d
}

// OptionalInput declares that a template input can be absent. Templates
// must guard uses of that value with #if present.
func OptionalInput(in Input) Input {
	return qualifiedTemplateInput{in, func(d *inputDesc) { d.typed.optional = true }}
}

// Untrusted binds text as template data fenced by the renderer.
func Untrusted(name string, in Input) Input {
	return textTemplateInput(name, in, prompttmpl.UntrustedText)
}

// BoundPath resolves a scope template as Bound does and supplies the result
// to a PromptTemplate as an operational path. The renderer writes the code
// span in prose. The bound value must be a clean absolute or repository path.
func BoundPath(name, template string) Input {
	return typedBound(name, template, prompttmpl.Path)
}

// BoundCommit resolves a scope template to a full Git commit ID for a
// PromptTemplate. In prose the renderer supplies the code span.
func BoundCommit(name, template string) Input {
	return typedBound(name, template, prompttmpl.Commit)
}

// BoundBranch resolves a scope template to a Git branch name for a
// PromptTemplate. In prose the renderer supplies the code span.
func BoundBranch(name, template string) Input {
	return typedBound(name, template, prompttmpl.Branch)
}

func typedBound(name, template string, kind prompttmpl.Kind) Input {
	return qualifiedTemplateInput{Bound(name, template), func(d *inputDesc) { d.typed.boundKind = kind }}
}

// AuthorText binds text that the definition owns and can present as prose.
func AuthorText(name string, in Input) Input {
	return textTemplateInput(name, in, prompttmpl.AuthorText)
}

// Label binds text as a single inline code span. Nested record fields use
// the prompt:"label" struct tag to make the same declaration.
func Label(name string, in Input) Input {
	return textTemplateInput(name, in, prompttmpl.Label)
}

// JSONInput binds a value as opaque JSON for @json. Use this for a type whose
// wire shape is not described by its Go fields.
func JSONInput(name string, in Input) Input {
	return textTemplateInput(name, in, prompttmpl.JSON)
}

func textTemplateInput(name string, in Input, kind prompttmpl.Kind) Input {
	return qualifiedTemplateInput{in, func(d *inputDesc) {
		d.alias = name
		d.typed.kind = kind
	}}
}

// OutField binds one JSON field of an upstream result. The field keeps its
// declared type and can be renamed with As.
func OutField(s State, jsonName string) Input {
	return qualifiedTemplateInput{Out(s), func(d *inputDesc) {
		d.alias = jsonName
		d.typed.projected, d.typed.member = true, jsonName
	}}
}

// BoolParam binds a string run parameter as a template flag. Its values are
// the JSON boolean spellings true and false.
func BoolParam(p Param) Input {
	return qualifiedTemplateInput{p, func(d *inputDesc) { d.typed.paramFlag = true }}
}

// EnumParam binds a string run parameter using an enum's case spellings. The
// template receives the registered JSON value.
func EnumParam[V comparable](p Param, e Enum[V]) Input {
	return qualifiedTemplateInput{p, func(d *inputDesc) { d.typed.paramEnum = e.e }}
}

type templateInputOrigin struct {
	Source    string
	BoundPath bool   `json:",omitempty"`
	BoundKind string `json:",omitempty"`
	Member    string `json:",omitempty"`
	ParamFlag bool   `json:",omitempty"`
	ParamEnum string `json:",omitempty"`
	OptionDef string `json:",omitempty"`
}

func templateInputSources(n *node) []templateInputOrigin {
	ins := n.kind.(*agentKind).prompt.inputs
	var origins []templateInputOrigin
	for _, in := range ins {
		d := in.inputRef()
		origin := templateInputOrigin{
			Source: inputString(d), Member: d.typed.member,
			ParamFlag: d.typed.paramFlag,
		}
		switch d.typed.boundKind {
		case 0:
		case prompttmpl.Path:
			// Keep the original BoundPath representation in definition hashes.
			origin.BoundPath = true
		default:
			origin.BoundKind = d.typed.boundKind.String()
		}
		if d.typed.paramEnum != nil {
			origin.ParamEnum = d.typed.paramEnum.name
		}
		if d.typed.optionDef != nil {
			origin.OptionDef = d.typed.optionDef.name
		}
		origins = append(origins, origin)
	}
	return origins
}

func templateInputName(d inputDesc) string {
	if d.alias != "" {
		return d.alias
	}
	return d.name
}

func templateInputSchema(n *node) (prompttmpl.Schema, error) {
	schema := prompttmpl.Schema{Inputs: map[string]prompttmpl.Field{}}
	for _, in := range n.kind.(*agentKind).prompt.inputs {
		if in == nil {
			return schema, fmt.Errorf("nil template input")
		}
		d := in.inputRef()
		name := templateInputName(d)
		if d.referenceDeclared {
			return schema, fmt.Errorf("template input %q: Reference is deprecated; large inputs go to a file", name)
		}
		if _, exists := schema.Inputs[name]; exists {
			return schema, fmt.Errorf("duplicate template input %q", name)
		}
		field, err := templateInputField(n, d)
		if err != nil {
			return schema, fmt.Errorf("template input %q: %w", name, err)
		}
		schema.Inputs[name] = field
	}
	return schema, nil
}

func templateInputField(n *node, d inputDesc) (prompttmpl.Field, error) {
	field, err := templateSourceField(n, d)
	if err != nil {
		return prompttmpl.Field{}, err
	}
	field.Optional = field.Optional || d.typed.optional
	if d.typed.kind == 0 {
		return field, nil
	}
	switch d.typed.kind {
	case prompttmpl.JSON:
	case prompttmpl.UntrustedText, prompttmpl.AuthorText, prompttmpl.Label:
		switch field.Type.Kind {
		case prompttmpl.UntrustedText, prompttmpl.AuthorText, prompttmpl.Label, prompttmpl.Path, prompttmpl.Commit, prompttmpl.Branch, prompttmpl.ID:
		default:
			return prompttmpl.Field{}, fmt.Errorf("a text qualifier requires an input with a known text wire type")
		}
	}
	field.Type = &prompttmpl.Type{Kind: d.typed.kind}
	return field, nil
}

func templateSourceField(n *node, d inputDesc) (prompttmpl.Field, error) {
	field := prompttmpl.Field{}
	var typ reflect.Type
	enums := n.def.enums
	switch d.kind {
	case "param":
		_, path := n.def.pathParams[d.name]
		if path && (d.typed.paramFlag || d.typed.paramEnum != nil) {
			return field, fmt.Errorf("a path parameter cannot bind as a flag or enum")
		}
		switch {
		case d.typed.paramFlag:
			field.Type = &prompttmpl.Type{Kind: prompttmpl.Flag}
		case d.typed.paramEnum != nil:
			var err error
			field.Type, err = templateEnumType(d.typed.paramEnum)
			if err != nil {
				return field, err
			}
		case path:
			field.Type = &prompttmpl.Type{Kind: prompttmpl.Path}
			if n.def.optionalPathParams[d.name] {
				field.Optional = true
			}
		default:
			field.Type = &prompttmpl.Type{Kind: prompttmpl.UntrustedText}
		}
		return field, nil
	case "artifact":
		return prompttmpl.Field{Type: &prompttmpl.Type{Kind: prompttmpl.Path}}, nil
	case "bound":
		if d.typed.boundKind != 0 {
			return prompttmpl.Field{Type: &prompttmpl.Type{Kind: d.typed.boundKind}}, nil
		}
		switch d.shell {
		case shellWord:
			return prompttmpl.Field{Type: &prompttmpl.Type{Kind: prompttmpl.ShellWord}}, nil
		case shellWordList:
			return prompttmpl.Field{Type: &prompttmpl.Type{Kind: prompttmpl.ShellWords}}, nil
		}
		if bindPattern.MatchString(d.tmpl) && d.typed.kind == 0 {
			return field, fmt.Errorf("bound interpolation needs explicit text provenance, such as Untrusted or AuthorText")
		}
		return prompttmpl.Field{Type: &prompttmpl.Type{Kind: prompttmpl.AuthorText}}, nil
	case "out":
		if d.node != nil {
			typ = templateOutputType(d.node)
			enums = d.node.def.enums
		}
	case "child-input":
		typ = n.def.input
	case "observed":
		// ObservedAs supplies text produced by its render callback. JSONInput
		// is an explicit request to treat that text as a JSON document.
		return prompttmpl.Field{Type: &prompttmpl.Type{Kind: prompttmpl.UntrustedText}}, nil
	case "returned":
		return templateReturnedField(n), nil
	case "last-refusal":
		return prompttmpl.Field{
			Type:     &prompttmpl.Type{Kind: prompttmpl.List, Elem: &prompttmpl.Type{Kind: prompttmpl.UntrustedText}},
			Optional: true,
		}, nil
	case "model-class":
		return prompttmpl.Field{
			Type:           &prompttmpl.Type{Kind: prompttmpl.Enum, Values: slices.Clone(modelClassValues)},
			OmitFromInputs: true,
		}, nil
	case "forked":
		return prompttmpl.Field{
			Type:           &prompttmpl.Type{Kind: prompttmpl.Flag},
			OmitFromInputs: true,
		}, nil
	case "option-field":
		option, err := templateOptionField(d)
		if err != nil {
			return field, err
		}
		if !templateOptionInTree(d.typed.optionDef, n.def) {
			return field, fmt.Errorf("option field %q does not belong to this definition's run options", d.name)
		}
		typ, enums = option.Type, d.typed.optionDef.enums
	default:
		return field, fmt.Errorf("unsupported source %q", d.kind)
	}
	if typ == nil {
		return field, fmt.Errorf("source %q has no declared Go type", d.name)
	}
	field = templateGoField(typ, enums, map[reflect.Type]bool{})
	if d.typed.projected {
		member, ok := field.Type.Fields[d.typed.member]
		if !ok {
			return prompttmpl.Field{}, fmt.Errorf("source %q has no structured JSON field %q", d.name, d.typed.member)
		}
		member.Optional = member.Optional || field.Optional
		field = member
	}
	return field, nil
}

func templateOutputType(n *node) reflect.Type {
	if len(n.kind.childDefs()) > 0 {
		return nil
	}
	return n.kind.outputType()
}

func templateReturnedField(n *node) prompttmpl.Field {
	field := templateGoField(reflect.TypeFor[returnedPromptDocument](), n.def.enums, map[reflect.Type]bool{})
	field.Optional = true
	if typ := templateOutputType(n); typ != nil {
		prior := templateGoField(typ, n.def.enums, map[reflect.Type]bool{})
		prior.Optional = true
		field.Type.Fields["prior"] = prior
	}
	return field
}

// templateOptionScope checks the composed definition against the options the
// run will actually carry. A child may use an input from its root's options.
func templateOptionScope(n *node, root *Def) error {
	k, ok := n.kind.(*agentKind)
	if !ok || k.prompt.template == nil {
		return nil
	}
	for _, input := range k.prompt.inputs {
		d := input.inputRef()
		if d.kind == "option-field" && d.typed.optionDef != root {
			return fmt.Errorf("template input %q requires an option field that belongs to the run's root definition", templateInputName(d))
		}
	}
	return nil
}

func templateOptionField(d inputDesc) (reflect.StructField, error) {
	o := d.typed.optionDef
	if o == nil || o.options == nil || o.options.typ.Kind() != reflect.Struct {
		return reflect.StructField{}, fmt.Errorf("option field must come from declared run options")
	}
	field, ok := o.options.typ.FieldByName(d.name)
	if !ok || len(field.Index) != 1 || !field.IsExported() {
		return reflect.StructField{}, fmt.Errorf("undeclared run option field %q", d.name)
	}
	return field, nil
}

// An options handle belongs to the definition that registered it and can
// be used by its children. At render the actual root must be that owner.
func templateOptionInTree(owner, def *Def) bool {
	seen := map[*Def]bool{}
	var reaches func(*Def) bool
	reaches = func(current *Def) bool {
		if current == def {
			return true
		}
		if current == nil || seen[current] {
			return false
		}
		seen[current] = true
		return slices.ContainsFunc(current.childDefs(), reaches)
	}
	return reaches(owner)
}

func templateGoField(t reflect.Type, enums []*enumData, active map[reflect.Type]bool) prompttmpl.Field {
	optional := t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice
	return prompttmpl.Field{Type: templateGoType(t, enums, active), Optional: optional}
}

func templateGoType(t reflect.Type, enums []*enumData, active map[reflect.Type]bool) *prompttmpl.Type {
	original := t
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case reflect.TypeFor[form.Of[form.AbsPath]](), reflect.TypeFor[form.Of[form.RepoPath]](), reflect.TypeFor[RunPath]():
		return &prompttmpl.Type{Kind: prompttmpl.Path}
	case reflect.TypeFor[form.Of[form.CommitID]]():
		return &prompttmpl.Type{Kind: prompttmpl.Commit}
	case reflect.TypeFor[form.Of[form.BranchName]]():
		return &prompttmpl.Type{Kind: prompttmpl.Branch}
	case reflect.TypeFor[RunID]():
		return &prompttmpl.Type{Kind: prompttmpl.ID}
	}
	if e := enumFor(t, enums); e != nil {
		if typ, err := templateEnumType(e); err == nil {
			return typ
		}
		return &prompttmpl.Type{Kind: prompttmpl.JSON}
	}
	if f, ok := formSchema(t); ok {
		if len(f.Values) > 0 {
			return &prompttmpl.Type{Kind: prompttmpl.Enum, Values: f.Values}
		}
		for _, registered := range form.Grammars() {
			if _, minted := registered.Grammar.(form.Minted); minted && registered.Grammar.Name() == f.Grammar {
				return &prompttmpl.Type{Kind: prompttmpl.ID}
			}
		}
		return &prompttmpl.Type{Kind: prompttmpl.UntrustedText}
	}
	if ownEncoding(original) || ownEncoding(t) || active[t] {
		return &prompttmpl.Type{Kind: prompttmpl.JSON}
	}
	active[t] = true
	defer delete(active, t)
	switch t.Kind() {
	case reflect.Bool:
		return &prompttmpl.Type{Kind: prompttmpl.Flag}
	case reflect.String:
		return &prompttmpl.Type{Kind: prompttmpl.UntrustedText}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return &prompttmpl.Type{Kind: prompttmpl.UntrustedText} // JSON encodes binary bytes as base64
		}
		fallthrough
	case reflect.Array:
		item := templateGoField(t.Elem(), enums, active)
		return &prompttmpl.Type{Kind: prompttmpl.List, Elem: item.Type, ElemOptional: item.Optional}
	case reflect.Struct:
		fields := map[string]prompttmpl.Field{}
		for _, f := range jsonFields(t) {
			field := templateGoField(f.field.Type, enums, active)
			field.Optional = field.Optional || f.optional || templatePromotedOptional(t, f.index)
			if f.quoted {
				field.Type = &prompttmpl.Type{Kind: prompttmpl.JSON}
			}
			if f.field.Tag.Get("prompt") == "label" && field.Type.Kind == prompttmpl.UntrustedText {
				field.Type = &prompttmpl.Type{Kind: prompttmpl.Label}
			}
			fields[f.name] = field
		}
		return &prompttmpl.Type{Kind: prompttmpl.Record, Fields: fields}
	}
	return &prompttmpl.Type{Kind: prompttmpl.JSON}
}

func templatePromotedOptional(t reflect.Type, index []int) bool {
	for _, i := range index[:len(index)-1] {
		t = t.Field(i).Type
		if t.Kind() == reflect.Pointer {
			return true // encoding/json omits the promoted fields of a nil embedding
		}
	}
	return false
}

func templateEnumType(e *enumData) (*prompttmpl.Type, error) {
	vals := reflect.ValueOf(e.vals)
	wire := make([]json.RawMessage, vals.Len())
	for i := range wire {
		raw, err := json.Marshal(vals.Index(i).Interface())
		if err != nil {
			return nil, err
		}
		wire[i] = raw
	}
	typ, err := prompttmpl.ScalarEnum(wire)
	if err != nil {
		return nil, fmt.Errorf("enum %q: %w", e.name, err)
	}
	return typ, nil
}

// templateInput reads one declared input on demand. The raw JSON retains the
// difference between a missing value and a present zero value.
func (s scope) templateInput(n *node, name string) (json.RawMessage, bool, error) {
	for _, input := range n.kind.(*agentKind).prompt.inputs {
		d := input.inputRef()
		if templateInputName(d) != name {
			continue
		}
		raw, err := s.templateSourceValue(n, d)
		if err != nil || raw == nil {
			return nil, false, err
		}
		if len(s.c.forkSources()) > 0 {
			field, err := templateSourceField(n, d)
			if err != nil {
				return nil, false, err
			}
			if err := s.checkTemplatePaths(raw, field.Type, "template input "+name); err != nil {
				return nil, false, err
			}
		}
		return raw, true, nil
	}
	return nil, false, fmt.Errorf("undeclared template input %q", name)
}

func (s scope) templateSourceValue(n *node, d inputDesc) (json.RawMessage, error) {
	switch d.kind {
	case "param":
		rawVal, ok := s.c.st.started.Params[d.name]
		if !ok {
			return nil, nil
		}
		if rawVal == "" && n.def.optionalPathParams[d.name] {
			return nil, nil
		}
		value, err := s.c.paramValue(d.name)
		if err != nil {
			return nil, err
		}
		if _, typed := s.c.st.started.ParamPaths[d.name]; typed {
			if err := s.c.checkForkValue(value, "template input "+d.name); err != nil {
				return nil, err
			}
		}
		switch {
		case d.typed.paramFlag:
			if value != "false" && value != "true" {
				return nil, fmt.Errorf("%w: parameter %s must be true or false", ErrUnresolved, d.name)
			}
			return json.RawMessage(value), nil
		case d.typed.paramEnum != nil:
			typ, err := templateEnumType(d.typed.paramEnum)
			if err != nil {
				return nil, err
			}
			if i := slices.Index(typ.Values, value); i >= 0 {
				return typ.WireValues[i], nil
			}
			return nil, fmt.Errorf("%w: parameter %s value %q is outside enum %s", ErrUnresolved, d.name, value, d.typed.paramEnum.name)
		}
		return json.Marshal(value)
	case "artifact":
		ref, ok := s.in.Artifacts[d.name]
		if !ok {
			path, err := s.c.artifactPath(s.in, d.art)
			if err != nil {
				return nil, err
			}
			ref.Path = path
		}
		return json.Marshal(ref.Path)
	case "out":
		raw, ok := s.in.Outputs[d.name]
		if !ok {
			raw = s.in.Computed[d.name]
		}
		return s.templateWireDocument(raw, d)
	case "bound":
		value, err := s.boundPromptValue(d)
		if err != nil {
			return nil, err
		}
		if d.typed.boundKind != 0 {
			return templateBoundWireValue(d.typed.boundKind, value)
		}
		if d.shell != "" {
			if !utf8.ValidString(value) {
				return nil, fmt.Errorf("input is not valid UTF-8")
			}
			if err := s.c.checkForkValue(value, "template input "+d.name); err != nil {
				return nil, err
			}
		}
		if d.shell == shellWordList {
			return json.Marshal(boundShellWords(value))
		}
		return templateTextValue(d, value)
	case "observed":
		value, err := s.c.observedInput(s.in, d)
		if err != nil {
			return nil, err
		}
		return templateTextValue(d, value)
	case "returned":
		value, err := s.returnedDocument(n)
		if err != nil || value == "" {
			return nil, err
		}
		return json.RawMessage(value), nil
	case "last-refusal":
		why := previousRefusal(s.in)
		if len(why) == 0 {
			return nil, nil
		}
		return json.Marshal(why)
	case "model-class":
		return json.Marshal(s.resolvedModelClass())
	case "forked":
		return json.Marshal(s.forked)
	case "child-input":
		return s.templateWireDocument(s.in.Input, d)
	case "option-field":
		field, err := templateOptionField(d)
		if err != nil {
			return nil, err
		}
		if d.typed.optionDef != s.c.st.def {
			return nil, fmt.Errorf("option field %q does not belong to this run's options", d.name)
		}
		v := reflect.New(d.typed.optionDef.options.typ)
		if raw := s.c.st.started.Options; len(raw) != 0 {
			if err := json.Unmarshal(raw, v.Interface()); err != nil {
				return nil, err
			}
		}
		return json.Marshal(v.Elem().FieldByIndex(field.Index).Interface())
	}
	return nil, fmt.Errorf("unsupported template input %q", d.kind)
}

func templateBoundWireValue(kind prompttmpl.Kind, value string) (json.RawMessage, error) {
	switch kind {
	case prompttmpl.Path:
		if err := prompttmpl.ValidatePath(value); err != nil {
			return nil, err
		}
		return json.Marshal(value)
	case prompttmpl.Commit:
		commit, err := form.Parse[form.CommitID](value)
		if err != nil {
			return nil, err
		}
		return json.Marshal(commit)
	case prompttmpl.Branch:
		branch, err := prompttmpl.ParseBranch(value)
		if err != nil {
			return nil, err
		}
		return json.Marshal(branch)
	default:
		return nil, fmt.Errorf("unsupported typed bound kind %s", kind)
	}
}

func templateTextValue(d inputDesc, value string) (json.RawMessage, error) {
	if !utf8.ValidString(value) {
		return nil, fmt.Errorf("input is not valid UTF-8")
	}
	if d.typed.kind == prompttmpl.JSON {
		if !json.Valid([]byte(value)) {
			return nil, fmt.Errorf("input is not a JSON document")
		}
		return json.RawMessage(value), nil
	}
	return json.Marshal(value)
}

func (s scope) templateWireDocument(raw json.RawMessage, d inputDesc) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	value, err := s.promptDocument(raw, "template input "+templateInputName(d))
	if err != nil {
		return nil, err
	}
	if !d.typed.projected {
		return json.RawMessage(value), nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &members); err != nil {
		return nil, err
	}
	return members[d.typed.member], nil
}

// A template can give plain JSON text path semantics via its Go declaration.
// In a fork check these operational fields in addition to the owned path
// markers that promptDocument checks while resolving the document.
func (s scope) checkTemplatePaths(raw json.RawMessage, typ *prompttmpl.Type, name string) error {
	switch typ.Kind {
	case prompttmpl.Path:
		var path string
		if json.Unmarshal(raw, &path) == nil {
			return s.c.checkForkValue(path, name)
		}
	case prompttmpl.Record:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for _, key := range slices.Sorted(maps.Keys(fields)) {
				if f, ok := typ.Fields[key]; ok {
					if err := s.checkTemplatePaths(fields[key], f.Type, name+"."+key); err != nil {
						return err
					}
				}
			}
		}
	case prompttmpl.List:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) == nil {
			for _, item := range items {
				if err := s.checkTemplatePaths(item, typ.Elem, name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
