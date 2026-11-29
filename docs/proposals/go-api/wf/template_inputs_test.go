package wf

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

type templateTestCode int

type templateTestEmbedded struct {
	Flag bool `json:"flag"`
}

type templateTestRow struct {
	Title string `json:"title" prompt:"label"`
}

type templateTestResult struct {
	*templateTestEmbedded
	Flag   bool                   `json:"top_flag,omitempty"`
	Code   templateTestCode       `json:"code"`
	Commit form.Of[form.CommitID] `json:"commit"`
	Rows   []*templateTestRow     `json:"rows"`
	Detail string                 `json:"detail"`
}

func TestTemplateInputSchemaUsesGoWireTypes(t *testing.T) {
	d := New("example")
	NewEnum(d, "code", templateTestCode(0), templateTestCode(2))
	producer := NewAgent[struct{ Producer int }, templateTestResult](d)
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	consumer.k.prompt.inputs = []Input{As("work", Out(producer)), As("selected", OutField(producer, "top_flag"))}
	schema, err := templateInputSchema(consumer.n)
	if err != nil {
		t.Fatal(err)
	}
	record := schema.Inputs["work"].Type.Fields
	if record["flag"].Type.Kind != prompttmpl.Flag || !record["flag"].Optional {
		t.Fatalf("promoted nil-able field = %+v", record["flag"])
	}
	if record["commit"].Type.Kind != prompttmpl.Commit || record["detail"].Type.Kind != prompttmpl.UntrustedText {
		t.Fatalf("wrong commit or text type: %+v", record)
	}
	if !record["rows"].Type.ElemOptional || record["rows"].Type.Elem.Fields["title"].Type.Kind != prompttmpl.Label {
		t.Fatal("nullable list item label was not represented")
	}
	if code := record["code"].Type; code.Kind != prompttmpl.Enum || !reflect.DeepEqual(code.Values, []string{"0", "2"}) || string(code.WireValues[1]) != "2" {
		t.Fatalf("enum schema = %+v", code)
	}
	if projected := schema.Inputs["selected"]; !projected.Optional || projected.Type.Kind != prompttmpl.Flag {
		t.Fatalf("projected field = %+v", projected)
	}
}

func TestTemplateInputKeepsAbsentFalseAndNumericValuesDistinct(t *testing.T) {
	d := New("example")
	producer := NewAgent[struct{ Producer int }, templateTestResult](d)
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	p := d.Param("enabled")
	code := NewEnum(d, "code", templateTestCode(0), templateTestCode(2))
	consumer.k.prompt.inputs = []Input{
		OptionalInput(As("record", Out(producer))),
		As("selected", OutField(producer, "top_flag")), BoolParam(p), EnumParam(d.Param("mode"), code),
	}
	scope := scope{
		in: &instance{def: d, Outputs: make(map[string]json.RawMessage)},
		c:  &cycle{st: &runState{def: d, started: &RunStartedData{Params: map[string]string{"enabled": "false", "mode": "2"}}}},
	}
	assertValue := func(name, want string, present bool) {
		t.Helper()
		raw, ok, err := scope.templateInput(consumer.n, name)
		if err != nil || ok != present || string(raw) != want {
			t.Fatalf("%s = %q, present %t, err %v; want %q, present %t", name, raw, ok, err, want, present)
		}
	}
	assertValue("record", "", false)
	assertValue("enabled", "false", true)
	assertValue("mode", "2", true)

	scope.in.Outputs[producer.n.name] = json.RawMessage(`{"code":2,"top_flag":false,"rows":[]}`)
	assertValue("selected", "false", true)
	scope.in.Outputs[producer.n.name] = json.RawMessage(`{"code":2,"rows":[]}`)
	assertValue("selected", "", false)
	scope.c.st.started.Params["enabled"] = "0"
	if _, _, err := scope.templateInput(consumer.n, "enabled"); err == nil {
		t.Fatal("ambiguous param synonym accepted as boolean")
	}
}

func TestTemplateInputOptionUsesGoDefaultAndRegisteredEnum(t *testing.T) {
	type opts struct {
		Code templateTestCode `json:"decision,omitempty"`
	}
	d := New("example")
	options := Options[opts](d)
	field := Field(options, func(v *opts) *templateTestCode { return &v.Code })
	NewEnum(d, "decision", templateTestCode(0), templateTestCode(2))
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	consumer.k.prompt.inputs = []Input{As("decision", field)}
	schema, err := templateInputSchema(consumer.n)
	if err != nil || schema.Inputs["decision"].Type.Kind != prompttmpl.Enum {
		t.Fatalf("option type = %+v, %v", schema, err)
	}
	s := scope{in: &instance{def: d}, c: &cycle{st: &runState{def: d, started: &RunStartedData{Options: json.RawMessage(`{}`)}}}}
	raw, ok, err := s.templateInput(consumer.n, "decision")
	if err != nil || !ok || string(raw) != "0" {
		t.Fatalf("absent options key = %q, %t, %v", raw, ok, err)
	}
	s.c.st.started.Options = json.RawMessage(`{"decision":2}`)
	raw, ok, err = s.templateInput(consumer.n, "decision")
	if err != nil || !ok || string(raw) != "2" {
		t.Fatalf("option JSON field = %q, %t, %v", raw, ok, err)
	}
}

func TestTemplateInputDeclarationsRejectUnsupportedPresentation(t *testing.T) {
	cases := []struct {
		in      Input
		message string
	}{
		{Reference(ShellBound("word", "text"), true), "deprecated; large inputs go to a file"},
		{Reference(ShellBound("word", "text"), false), "deprecated; large inputs go to a file"},
		{Bound("dynamic", "{workspace}"), "provenance"},
		{Untrusted("text", ShellWords("words", "a b")), "text"},
	}
	for _, tc := range cases {
		d := New("example")
		consumer := NewAgent[struct{ Consumer int }, struct{}](d)
		consumer.k.prompt.inputs = []Input{tc.in}
		_, err := templateInputSchema(consumer.n)
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("schema %v, want %q", err, tc.message)
		}
	}
}

// A Go-typed path is operational even when its JSON encoding is a string.
// Plain upstream text with the same bytes can still be shown as evidence.
func TestTemplateInputForkChecksTypedPathsWithoutChangingCitations(t *testing.T) {
	type result struct {
		Path     form.Of[form.AbsPath] `json:"path"`
		Citation string                `json:"citation"`
	}
	d := New("example")
	producer := NewAgent[struct{ Producer int }, result](d)
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	fork, source := t.TempDir(), t.TempDir()
	sourcePath := filepath.Join(source, "answer.txt")
	consumer.k.prompt.inputs = []Input{
		OutField(producer, "path"),
		Label("labelled_path", OutField(producer, "path")),
		JSONInput("whole_result", Out(producer)),
		OutField(producer, "citation"),
		BoundPath("bound_path", sourcePath),
		Label("labelled_bound_path", BoundPath("bound_path", sourcePath)),
		JSONInput("json_bound_path", BoundPath("bound_path", sourcePath)),
	}
	raw, err := json.Marshal(result{Path: form.MustParse[form.AbsPath](sourcePath), Citation: sourcePath})
	if err != nil {
		t.Fatal(err)
	}
	roots := []ForkSource{{Workspace: source}}
	s := scope{
		in: &instance{def: d, Outputs: map[string]json.RawMessage{producer.n.name: raw}},
		c:  &cycle{e: &Engine{}, forkRoots: &roots, st: &runState{started: &RunStartedData{Workspace: fork}}},
	}
	for _, name := range []string{"path", "labelled_path", "whole_result", "bound_path", "labelled_bound_path", "json_bound_path"} {
		if _, _, err := s.templateInput(consumer.n, name); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s typed source path = %v", name, err)
		}
	}
	raw, ok, err := s.templateInput(consumer.n, "citation")
	var citation string
	if err != nil || !ok || json.Unmarshal(raw, &citation) != nil || citation != sourcePath {
		t.Fatalf("citation = %q, %t, %v", raw, ok, err)
	}
}

func TestTemplateInputReturnedIncludesTypedPrior(t *testing.T) {
	d := New("example")
	NewEnum(d, "code", templateTestCode(0), templateTestCode(2))
	producer := NewAgent[struct{ Producer int }, templateTestResult](d)
	producer.k.prompt.inputs = []Input{Returned()}
	schema, err := templateInputSchema(producer.n)
	if err != nil {
		t.Fatal(err)
	}
	ret := schema.Inputs["returned"]
	prior := ret.Type.Fields["prior"]
	if !ret.Optional || !prior.Optional || prior.Type.Fields["code"].Type.Kind != prompttmpl.Enum ||
		ret.Type.Fields["artifacts"].Type.Kind != prompttmpl.JSON {
		t.Fatalf("schema for returned = %+v", ret)
	}
	s := scope{in: &instance{def: d}}
	if raw, ok, err := s.templateInput(producer.n, "returned"); len(raw) != 0 || ok || err != nil {
		t.Fatalf("first visit return = %q, present %t, err %v", raw, ok, err)
	}
}

func TestTemplateBoundRejectsInvalidUTF8BeforeJSONEncoding(t *testing.T) {
	d := New("example")
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	consumer.k.prompt.inputs = []Input{ShellBound("word", "invalid\xff")}
	s := scope{in: &instance{def: d}, c: &cycle{}}
	if raw, ok, err := s.templateInput(consumer.n, "word"); err == nil {
		t.Fatalf("input was silently coerced to %q, present %t", raw, ok)
	}
}

func TestTemplateOptionMustBelongToConsumingTree(t *testing.T) {
	type opts struct{ Enabled bool }
	owner := New("owner")
	options := Options[opts](owner)
	field := Field(options, func(v *opts) *bool { return &v.Enabled })
	child := New("child")
	consumer := NewAgent[struct{ Consumer int }, struct{}](child)
	consumer.k.prompt.inputs = []Input{As("enabled", field)}
	if _, err := templateInputSchema(consumer.n); err == nil {
		t.Fatal("unrelated option field accepted")
	}
	owner.children = append(owner.children, child)
	if _, err := templateInputSchema(consumer.n); err != nil {
		t.Fatalf("child cannot use its root option: %v", err)
	}
}

func TestTemplateBoundPathWithJSONInput(t *testing.T) {
	d := New("example")
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	consumer.k.prompt.inputs = []Input{
		JSONInput("path", BoundPath("path", "/work/report`2026.md")),
		JSONInput("invalid", BoundPath("invalid", `["src/../outside"]`)),
	}
	s := scope{
		in: &instance{def: d},
		c:  &cycle{e: &Engine{}, st: &runState{started: &RunStartedData{}}},
	}
	t.Run("path remains a JSON string", func(t *testing.T) {
		got, present, err := s.templateInput(consumer.n, "path")
		if err != nil || !present || string(got) != "\"/work/report`2026.md\"" {
			t.Fatalf("bound path = %q, present %t, err %v", got, present, err)
		}
	})
	t.Run("JSON cannot stand in for a path", func(t *testing.T) {
		if _, _, err := s.templateInput(consumer.n, "invalid"); !errors.Is(err, form.ErrNotRepoPath) {
			t.Fatalf("non-path JSON = %v, want %v", err, form.ErrNotRepoPath)
		}
	})
}

func TestTemplateBoundPathKeepsItsSourceFingerprint(t *testing.T) {
	d := New("example")
	consumer := NewAgent[struct{ Consumer int }, struct{}](d)
	consumer.k.prompt.inputs = []Input{BoundPath("path", "{workspace}/report.md")}
	got, err := json.Marshal(templateInputSources(consumer.n))
	if want := `[{"Source":"bound path = {workspace}/report.md","BoundPath":true}]`; err != nil || string(got) != want {
		t.Fatalf("BoundPath fingerprint = %s, %v, want %s", got, err, want)
	}
}
