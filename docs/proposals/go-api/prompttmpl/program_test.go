package prompttmpl

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func checked(t *testing.T, sources map[string]string, entry Entry, schema Schema) *Program {
	t.Helper()
	set, problems := Parse(sources)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	p, problems := set.Check(entry, schema)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	return p
}

func input(kind Kind) Field { return Field{Type: &Type{Kind: kind}} }

func values(t *testing.T, obj string) Values {
	t.Helper()
	var v Values
	if err := json.Unmarshal([]byte(obj), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestProgramIncludesSectionsAndVariants(t *testing.T) {
	p := checked(t, map[string]string{
		"main.tmpl.md":        "Overview\n{{#section detail}}\n{{> shared/card focus=tasks}}\n{{@contract form=types}}\n{{/section}}\n",
		"shared/card.tmpl.md": "{{#match @model}}\n{{#when gpt}}\n{{#match @class}}\n{{#when light}}\nCheck each task.\n{{#otherwise}}\nReview each task.\n{{/match}}\n{{#otherwise}}\nTasks\n{{/match}}\n{{#each focus as task}}\n{{@n}}. {{task.title}}\n{{else}}\nNone.\n{{/each}}\n",
	}, Entry{File: "main.tmpl.md", Section: "detail"}, Schema{
		Families: []string{"claude", "gpt", "gemini", "open"}, Classes: []string{"light", "standard", "strong", "top"},
		Inputs: map[string]Field{"tasks": {Type: &Type{Kind: List, Elem: &Type{Kind: Record, Fields: map[string]Field{"title": input(Label)}}}}},
	})
	v := values(t, `{"tasks":[{"title":"Inspect `+"`"+`x`+"`"+`"}]}`)
	want := Result{Parts: []Part{{Text: "Check each task.\n1. `` Inspect `x` ``\n"}, {Slot: Slot{Kind: ContractSlot, Form: TypesContract}}, {Text: "\n"}}}
	got, err := p.Render(v, Target{Family: "gpt", Class: "light"})
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("render = %#v, %v, want %#v", got, err, want)
	}
	again, err := p.Render(v, Target{Family: "gpt", Class: "light"})
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("repeat = %#v, %v", again, err)
	}
	fallback, err := p.Render(values(t, `{"tasks":[]}`), Target{Family: "future"})
	if err != nil || len(fallback.Parts) < 1 || fallback.Parts[0].Text != "Tasks\nNone.\n" {
		t.Fatalf("fallback = %#v, %v", fallback, err)
	}
}

func TestPresenceDistinguishesFalseAndEmptyFromAbsence(t *testing.T) {
	p := checked(t, map[string]string{"p.tmpl.md": "{{#if not present task.flag}}Absent{{else}}{{#if task.flag}}On{{else}}Off{{/if}}{{/if}}"}, Entry{File: "p.tmpl.md"}, Schema{
		Inputs: map[string]Field{"task": {Optional: true, Type: &Type{Kind: Record, Fields: map[string]Field{"flag": {Optional: true, Type: &Type{Kind: Flag}}}}}},
	})
	for _, tc := range []struct{ in, want string }{
		{`{}`, "Absent"}, {`{"task":null}`, "Absent"}, {`{"task":{}}`, "Absent"},
		{`{"task":{"flag":false}}`, "Off"}, {`{"task":{"flag":true}}`, "On"},
	} {
		out, err := p.Render(values(t, tc.in), Target{})
		if err != nil || !reflect.DeepEqual(out.Parts, []Part{{Text: tc.want}}) {
			t.Errorf("%s rendered %#v, %v", tc.in, out, err)
		}
	}
	_, err := p.Render(values(t, `{"task":{"flag":"false"}}`), Target{})
	var d Diagnostic
	if !errors.As(err, &d) || d.Code != InvalidValue {
		t.Fatalf("malformed flag: %v", err)
	}

	list := checked(t, map[string]string{"p.tmpl.md": "{{#if present items}}\n{{#each items as item}}\n{{item}}\n{{else}}\nEmpty\n{{/each}}\n{{else}}\nMissing\n{{/if}}\n"}, Entry{File: "p.tmpl.md"}, Schema{
		Inputs: map[string]Field{"items": {Optional: true, Type: &Type{Kind: List, Elem: &Type{Kind: Label}}}},
	})
	for _, tc := range []struct{ in, want string }{
		{`{}`, "Missing\n"}, {`{"items":[]}`, "Empty\n"}, {`{"items":["Task"]}`, "`Task`\n"},
	} {
		out, err := list.Render(values(t, tc.in), Target{})
		if err != nil || !reflect.DeepEqual(out.Parts, []Part{{Text: tc.want}}) {
			t.Errorf("%s rendered %#v, %v", tc.in, out, err)
		}
	}
}

func TestCheckDiagnostics(t *testing.T) {
	flag := input(Flag)
	optional := Field{Optional: true, Type: &Type{Kind: Flag}}
	roles := Field{Type: &Type{Kind: Enum, Values: []string{"reader", "writer"}}}
	for _, tc := range []struct {
		name, source string
		inputs       map[string]Field
		code         Code
	}{
		{"unknown", "{{x}}", nil, UnknownName},
		{"optional truth", "{{#if x}}yes{{/if}}", map[string]Field{"x": optional}, UnguardedOptional},
		{"guard leaks", "{{#if present x}}{{else}}{{x}}{{/if}}", map[string]Field{"x": optional}, UnguardedOptional},
		{"wrong predicate", "{{#if x is reader}}yes{{/if}}", map[string]Field{"x": flag}, TypeMismatch},
		{"incomplete", "{{#match r}}{{#when reader}}R{{/match}}", map[string]Field{"r": roles}, EnumCoverage},
		{"repeated case", "{{#match r}}{{#when reader}}R{{#when reader}}S{{#otherwise}}W{{/match}}", map[string]Field{"r": roles}, EnumCoverage},
		{"bad case", "{{#match r}}{{#when admin}}R{{#otherwise}}W{{/match}}", map[string]Field{"r": roles}, EnumCoverage},
		{"missing family default", "{{#match @model}}{{#when gpt}}G{{/match}}", nil, EnumCoverage},
		{"inline data", "Text {{x}}", map[string]Field{"x": input(UntrustedText)}, InvalidPlacement},
		{"label in heading", "# {{x}}", map[string]Field{"x": input(Label)}, InvalidPlacement},
		{"label in code", "```\n{{x}}\n```", map[string]Field{"x": input(Label)}, InvalidPlacement},
		{"author gap in heading", "#{{gap}} {{x}}", map[string]Field{"gap": input(AuthorText), "x": input(Label)}, InvalidPlacement},
		{"loop accumulates code indent", "{{#each xs as item}} {{/each}}{{x}}", map[string]Field{"xs": {Type: &Type{Kind: List, Elem: &Type{Kind: Flag}}}, "x": input(Label)}, InvalidPlacement},
		{"inline code", "Text `{{x}}`", map[string]Field{"x": input(Label)}, InvalidPlacement},
		{"unused", "text", map[string]Field{"x": flag}, UnusedInput},
		{"conditional inputs", "{{#if ok}}\n{{@inputs}}\n{{/if}}", map[string]Field{"ok": flag, "x": flag}, UnusedInput},
		{"malformed schema", "text", map[string]Field{"x": {}}, InvalidSchema},
		{"fence crosses if", "{{#if ok}}\n~~~\n{{/if}}\n~~~\n", map[string]Field{"ok": flag}, FenceState},
		{"fence crosses each", "{{#each x as item}}\n~~~\n{{item}}\n{{/each}}\n~~~\n", map[string]Field{"x": {Type: &Type{Kind: List, Elem: &Type{Kind: Flag}}}}, FenceState},
		{"duplicate slot", "{{@contract}}\n{{@contract form=types}}", nil, DuplicateSlot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, problems := Parse(map[string]string{"p.tmpl.md": tc.source})
			if len(problems) != 0 {
				t.Fatal(problems)
			}
			p, problems := set.Check(Entry{File: "p.tmpl.md"}, Schema{Inputs: tc.inputs, Families: []string{"gpt"}})
			for _, problem := range problems {
				if problem.Code == tc.code && problem.Pos.File == "p.tmpl.md" && problem.Pos.Line > 0 && p == nil {
					return
				}
			}
			t.Fatalf("check = %v, %v, want %s", p, problems, tc.code)
		})
	}
}

func TestIncludeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		src, include string
		code         Code
	}{
		{"{{> missing}}\n", "", UnknownInclude},
		{"{{> shared#missing}}\n", "body", UnknownSection},
		{"{{> shared}}\n", "{{> p}}\n", IncludeCycle},
		{"{{> shared}}\n", "~~~\nbody\n", FenceState},
	} {
		set, probs := Parse(map[string]string{"p.tmpl.md": tc.src, "shared.tmpl.md": tc.include})
		if len(probs) != 0 {
			t.Fatal(probs)
		}
		_, probs = set.Check(Entry{File: "p.tmpl.md"}, Schema{})
		found := false
		for _, p := range probs {
			found = found || p.Code == tc.code
		}
		if !found {
			t.Errorf("%q + %q produced %v, want %s", tc.src, tc.include, probs, tc.code)
		}
	}
}

func TestRuntimeDiagnostics(t *testing.T) {
	p := checked(t, map[string]string{"p.tmpl.md": "- {{item}}\n"}, Entry{File: "p.tmpl.md"}, Schema{Inputs: map[string]Field{"item": input(Label)}})
	for _, tc := range []struct {
		input, codeText string
		code            Code
	}{
		{`{}`, "missing", MissingValue},
		{`{"item":null}`, "null", InvalidValue},
		{`{"item":4}`, "number", InvalidValue},
		{`{"item":"two\nlines"}`, "line break", InvalidValue},
		{`{"item":"bad\u202eorder"}`, "bidi", InvalidValue},
		{`{"item":"bad\u200btext"}`, "zero width", InvalidValue},
	} {
		t.Run(tc.codeText, func(t *testing.T) {
			_, err := p.Render(values(t, tc.input), Target{})
			var diagnostic Diagnostic
			if !errors.As(err, &diagnostic) || diagnostic.Code != tc.code || diagnostic.Pos.Line != 1 {
				t.Fatalf("render = %v, want %v", err, tc.code)
			}
		})
	}
}

func TestInputsSlotUsesAllBranches(t *testing.T) {
	p := checked(t, map[string]string{
		"p.tmpl.md": "{{#if flag}}\n{{brief}}\n{{/if}}\n{{@inputs}}\n",
	}, Entry{File: "p.tmpl.md"}, Schema{Inputs: map[string]Field{
		"flag": input(Flag), "brief": input(UntrustedText), "other": input(AuthorText),
	}})
	out, err := p.Render(values(t, `{"flag":false}`), Target{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.UnusedInputs, []string{"other"}) {
		t.Fatalf("unused inputs = %v, want [other]", out.UnusedInputs)
	}
}

func TestIncludeInheritsPresenceAndSourceLine(t *testing.T) {
	p := checked(t, map[string]string{
		"p.tmpl.md":       "{{#if present own}}\r\n{{> partial value=own}}\r\nContinue.\r\n{{/if}}",
		"partial.tmpl.md": "Value: {{value}}",
	}, Entry{File: "p.tmpl.md"}, Schema{Inputs: map[string]Field{
		"own": {Optional: true, Type: &Type{Kind: Enum, Values: []string{"ready"}}},
	}})
	out, err := p.Render(values(t, `{"own":"ready"}`), Target{})
	if err != nil || !reflect.DeepEqual(out.Parts, []Part{{Text: "Value: `ready`\r\nContinue.\r\n"}}) {
		t.Fatalf("render = %#v, %v", out, err)
	}
}

func TestNestedLoopRestoresIndex(t *testing.T) {
	p := checked(t, map[string]string{
		"p.tmpl.md": "{{#each groups as group}}\nGroup {{@n}}\n{{#each group as item}}\n- {{@n}} {{item}}\n{{else}}\nNo items.\n{{/each}}\nEnd {{@n}}\n{{/each}}\n",
	}, Entry{File: "p.tmpl.md"}, Schema{Inputs: map[string]Field{
		"groups": {Type: &Type{Kind: List, Elem: &Type{Kind: List, Elem: &Type{Kind: Label}}}},
	}})
	out, err := p.Render(values(t, `{"groups":[["A","B"],[]]}`), Target{})
	want := []Part{{Text: "Group 1\n- 1 `A`\n- 2 `B`\nEnd 1\nGroup 2\nNo items.\nEnd 2\n"}}
	if err != nil || !reflect.DeepEqual(out.Parts, want) {
		t.Fatalf("render = %#v, %v, want %#v", out, err, want)
	}
}

func TestCheckedSchemaIsIndependent(t *testing.T) {
	role := &Type{Kind: Enum, Values: []string{"reader", "writer"}}
	p := checked(t, map[string]string{"p.tmpl.md": "{{#if role in reader, writer}}Role {{role}}{{/if}}"}, Entry{File: "p.tmpl.md"}, Schema{
		Inputs: map[string]Field{"role": {Type: role}},
	})
	role.Values[0] = "admin"
	out, err := p.Render(values(t, `{"role":"reader"}`), Target{})
	if err != nil || !reflect.DeepEqual(out.Parts, []Part{{Text: "Role `reader`"}}) {
		t.Fatalf("render after mutating caller schema = %#v, %v", out, err)
	}
}

func TestMatchedEnumUsesRegisteredVocabulary(t *testing.T) {
	p := checked(t, map[string]string{
		"p.tmpl.md": "{{#match mode}}\n{{#when code}}\nCode\n{{#when pr}}\nPR\n{{/match}}",
	}, Entry{File: "p.tmpl.md"}, Schema{Inputs: map[string]Field{
		"mode": {Type: &Type{Kind: Enum, Values: []string{"code", "pr"}}},
	}})
	out, err := p.Render(values(t, `{"mode":"pr"}`), Target{})
	if err != nil || !reflect.DeepEqual(out.Parts, []Part{{Text: "PR\n"}}) {
		t.Fatalf("render = %#v, %v", out, err)
	}
}

func TestIncludeMayEndWithCompleteFence(t *testing.T) {
	p := checked(t, map[string]string{
		"p.tmpl.md":       "{{> partial}}\nContinue.\n",
		"partial.tmpl.md": "~~~text\ncontent\n~~~",
	}, Entry{File: "p.tmpl.md"}, Schema{})
	out, err := p.Render(nil, Target{})
	if err != nil || !reflect.DeepEqual(out.Parts, []Part{{Text: "~~~text\ncontent\n~~~\nContinue.\n"}}) {
		t.Fatalf("render = %#v, %v", out, err)
	}
}

func TestOmitFromInputsField(t *testing.T) {
	schema := Schema{Inputs: map[string]Field{
		"MODEL_CLASS": {
			Type:           &Type{Kind: Enum, Values: []string{"compact", "standard", "frontier", "unknown"}},
			OmitFromInputs: true,
		},
		"FORKED": {
			Type:           &Type{Kind: Flag},
			OmitFromInputs: true,
		},
		"task": input(Label),
	}}

	t.Run("unreferenced without @inputs passes check and omits from UnusedInputs", func(t *testing.T) {
		p := checked(t, map[string]string{
			"p.tmpl.md": "Task: {{task}}\n",
		}, Entry{File: "p.tmpl.md"}, schema)
		var called []string
		out, err := p.RenderWith(func(name string) (json.RawMessage, bool, error) {
			called = append(called, name)
			if name == "task" {
				return json.RawMessage(`"ship"`), true, nil
			}
			return nil, false, nil
		}, Target{})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.UnusedInputs) != 0 {
			t.Fatalf("UnusedInputs = %v, want empty", out.UnusedInputs)
		}
		if !reflect.DeepEqual(called, []string{"task"}) {
			t.Fatalf("source calls = %v, want [task]", called)
		}
	})

	t.Run("unreferenced with @inputs keeps domain unused inputs and omits OmitFromInputs", func(t *testing.T) {
		withExtra := Schema{Inputs: map[string]Field{
			"MODEL_CLASS": schema.Inputs["MODEL_CLASS"],
			"FORKED":      schema.Inputs["FORKED"],
			"task":        input(Label),
			"extra":       input(AuthorText),
		}}
		p := checked(t, map[string]string{
			"p.tmpl.md": "Task: {{task}}\n{{@inputs}}\n",
		}, Entry{File: "p.tmpl.md"}, withExtra)
		out, err := p.Render(values(t, `{"task":"ship"}`), Target{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out.UnusedInputs, []string{"extra"}) {
			t.Fatalf("UnusedInputs = %v, want [extra]", out.UnusedInputs)
		}
	})

	t.Run("regular unreferenced field without @inputs still fails UnusedInput", func(t *testing.T) {
		withExtra := Schema{Inputs: map[string]Field{
			"MODEL_CLASS": schema.Inputs["MODEL_CLASS"],
			"task":        input(Label),
			"extra":       input(AuthorText),
		}}
		set, ds := Parse(map[string]string{"p.tmpl.md": "Task: {{task}}\n"})
		if len(ds) != 0 {
			t.Fatalf("parse diagnostics = %v", ds)
		}
		_, ds = set.Check(Entry{File: "p.tmpl.md"}, withExtra)
		if len(ds) != 1 || ds[0].Code != UnusedInput || ds[0].Message == "" {
			t.Fatalf("check diagnostics = %v, want single UnusedInput for extra", ds)
		}
	})
}
