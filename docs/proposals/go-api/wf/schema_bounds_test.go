package wf

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type schemaBoundFields struct {
	Name     string   `json:"name" minlen:"1" maxlen:"5"`
	Alias    *string  `json:"alias,omitempty" minlen:"0"`
	Labels   []string `json:"labels" minlen:"2"`
	Count    int      `json:"count" minimum:"0"`
	Score    *float64 `json:"score,omitempty" minimum:"-1.25"`
	Sequence uint64   `json:"sequence" minimum:"9007199254740993"`
}

func TestOutputSchemaRendersLowerBounds(t *testing.T) {
	type property struct {
		MinLength *int        `json:"minLength"`
		MaxLength *int        `json:"maxLength"`
		Minimum   json.Number `json:"minimum"`
		Items     *property
	}
	var schema struct {
		Properties map[string]property
		Required   []string
	}
	if err := json.Unmarshal(OutputSchemaFor[schemaBoundFields](nil), &schema); err != nil {
		t.Fatal(err)
	}
	p := schema.Properties
	for field, want := range map[string]int{"name": 1, "alias": 0, "labels": 2} {
		got := p[field].MinLength
		if field == "labels" {
			got = p[field].Items.MinLength
		}
		if got == nil || *got != want {
			t.Errorf("%s minLength = %v, want %d", field, got, want)
		}
	}
	if got := p["name"].MaxLength; got == nil || *got != 5 {
		t.Errorf("name maxLength = %v, want 5", got)
	}
	for field, want := range map[string]json.Number{"count": "0", "score": "-1.25", "sequence": "9007199254740993"} {
		if got := p[field].Minimum; got != want {
			t.Errorf("%s minimum = %q, want %q", field, got, want)
		}
	}
	if want := []string{"name", "labels", "count", "sequence"}; !reflect.DeepEqual(schema.Required, want) {
		t.Errorf("required = %v, want %v", schema.Required, want)
	}
	var compact compactContract
	compact.writeType(resultSchema(reflect.TypeFor[schemaBoundFields](), nil), "")
	for _, want := range []string{"Minimum length 1.", "Minimum -1.25."} {
		if !strings.Contains(compact.body.String(), want) {
			t.Errorf("compact contract lacks %q:\n%s", want, compact.body.String())
		}
	}
}

func TestOutputSchemaOmitsMalformedAndInapplicableLowerBounds(t *testing.T) {
	type output struct {
		InvalidText string `minlen:"-1"`
		InvalidNum  int    `minimum:"true"`
		Text        string `minimum:"1"`
		Count       int    `minlen:"2"`
	}
	schema := string(OutputSchemaFor[output](nil))
	if strings.Contains(schema, "minLength") || strings.Contains(schema, "minimum") {
		t.Fatalf("unexpected bounds in schema:\n%s", schema)
	}
}
