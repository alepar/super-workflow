package prompttmpl

import (
	"reflect"
	"testing"
)

func TestParseStructureAndWhitespace(t *testing.T) {
	const source = "leading \\{{ stays\r\n  {{! author note }}\r\n" +
		"{{#section review}}\r\n" +
		"{{#if not present row.notes}} missing {{else}} {{row.notes max=12}} {{/if}}\r\n" +
		"  {{> shared/list#body items=row.items}}\r\n" +
		"{{/section}}"
	set, issues := Parse(map[string]string{"root.tmpl.md": source})
	if len(issues) != 0 || set == nil {
		t.Fatalf("Parse = %v, %v", set, issues)
	}
	doc := set.docs["root.tmpl.md"]
	if len(doc.nodes) != 2 || doc.nodes[0].text != "leading {{ stays\r\n" || doc.nodes[1].kind != sectionNode {
		t.Fatalf("top-level nodes = %+v", doc.nodes)
	}
	section, ok := doc.sections["review"]
	if !ok || len(section) != 3 {
		t.Fatalf("review section = %+v, %t", section, ok)
	}
	cond := section[0]
	if cond.kind != ifNode || cond.cond.op != presentCond || !cond.cond.not || !reflect.DeepEqual(cond.cond.ref, []string{"row", "notes"}) || cond.body[0].text != " missing " || len(cond.other) != 3 {
		t.Fatalf("condition = %+v", cond)
	}
	if value := cond.other[1]; value.kind != valueNode || value.limit != 12 || !reflect.DeepEqual(value.ref, []string{"row", "notes"}) {
		t.Fatalf("value = %+v", value)
	}
	if section[1].text != "\r\n" {
		t.Fatalf("inline block moved its trailing line break: %q", section[1].text)
	}
	include := section[2]
	if include.kind != includeNode || include.text != "shared/list.tmpl.md" || include.section != "body" || !include.standalone || !reflect.DeepEqual(include.aliases, []binding{{name: "items", ref: []string{"row", "items"}}}) {
		t.Fatalf("include = %+v", include)
	}
	if got := include.pos; got.File != "root.tmpl.md" || got.Line != 5 || got.Column != 3 || source[got.Offset:got.Offset+2] != "{{" {
		t.Fatalf("include position = %+v", got)
	}
}

func TestParseClosedTagGrammar(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		code         Code
	}{
		{"unclosed tag", "one\n{{x", Syntax},
		{"unclosed block", "{{#if active}} body", Syntax},
		{"wrong close", "{{#if active}}body{{/each}}", Syntax},
		{"unknown tag", "{{@harness}}", Syntax},
		{"bad reference", "{{r..x}}", InvalidReference},
		{"zero limit", "{{x max=0}}", Syntax},
		{"signed limit", "{{x max=+9}}", Syntax},
		{"unknown option", "{{x filter=quoted}}", Syntax},
		{"empty membership", "{{#if mode in code,}}{{/if}}", Syntax},
		{"expression", "{{#if flag and other}}{{/if}}", Syntax},
		{"missing alias", "{{#each xs}}{{/each}}", Syntax},
		{"second else", "{{#each xs as x}}{{else}}{{else}}{{/each}}", Syntax},
		{"preface in match", "{{#match mode}}preface{{#when code}}{{/match}}", Syntax},
		{"empty match", "{{#match mode}}{{/match}}", Syntax},
		{"nonfinal default", "{{#match mode}}{{#otherwise}}default{{#when code}}code{{/match}}", Syntax},
		{"nested section", "{{#if flag}}\n{{#section a}}\n{{/section}}\n{{/if}}", Syntax},
		{"duplicate section", "{{#section a}}\n{{/section}}\n{{#section a}}\n{{/section}}\n", Syntax},
		{"inline include", "prefix {{> child}}", InvalidPlacement},
		{"include traversal", "{{> ../child}}", InvalidReference},
		{"include with extension", "{{> child.tmpl.md}}", InvalidReference},
		{"duplicate alias", "{{> child x=y x=z}}", Syntax},
		{"bad contract form", "{{@contract form=yaml}}", Syntax},
		{"legacy token", "[OLD_INPUT]", LegacyToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, issues := Parse(map[string]string{"root.tmpl.md": tc.source})
			if set != nil || len(issues) != 1 || issues[0].Code != tc.code || issues[0].Pos.File != "root.tmpl.md" {
				t.Fatalf("Parse = %v, %+v, want located %s", set, issues, tc.code)
			}
		})
	}
}

func TestParseValidatesEveryNamedSource(t *testing.T) {
	set, issues := Parse(map[string]string{
		"root.tmpl.md":              "[ABC](https://example.test) [ABC][label] [ ] \\[ABC] [{{f.id}}]",
		"unreachable.tmpl.md":       "{{oops",
		"../outside.tmpl.md":        "outside",
		"plain.md":                  "plain",
		"bad-utf8.tmpl.md":          "\xff",
		"empty.tmpl.md":             "",
		"escapes-and-links.tmpl.md": "[ABC]: /path\n\\{{literal}}",
	})
	if set != nil || len(issues) != 4 {
		t.Fatalf("Parse = %v, %+v", set, issues)
	}
	for i, want := range []struct {
		file string
		code Code
	}{
		{"../outside.tmpl.md", InvalidSource},
		{"bad-utf8.tmpl.md", InvalidSource},
		{"plain.md", InvalidSource},
		{"unreachable.tmpl.md", Syntax},
	} {
		if got := issues[i]; got.Code != want.code || got.Pos.File != want.file || got.Pos.Line != 1 || got.Pos.Column != 1 {
			t.Errorf("issue %d = %+v, want %+v", i, got, want)
		}
	}
}

func TestParseMatchEachAndSlots(t *testing.T) {
	set, issues := Parse(map[string]string{"root.tmpl.md": `{{#match @class}}
{{#when strong}}
{{#each results as row}}
{{@n}}: {{row.value}}
{{else}}
Empty.
{{/each}}
{{#otherwise}}
{{@json results}}
{{/match}}
{{@contract form=types}}
{{@submission}}
{{@inputs}}
{{@artifacts}}`})
	if len(issues) != 0 || set == nil {
		t.Fatalf("Parse = %v, %v", set, issues)
	}
	nodes := set.docs["root.tmpl.md"].nodes
	match := nodes[0]
	if match.kind != matchNode || !reflect.DeepEqual(match.ref, []string{"@class"}) || len(match.arms) != 1 || match.arms[0].value != "strong" || !match.hasElse || match.other[0].kind != jsonNode {
		t.Fatalf("match = %+v", match)
	}
	each := match.arms[0].body[0]
	if each.kind != eachNode || each.name != "row" || each.body[0].kind != indexNode || each.other[0].text != "Empty.\n" {
		t.Fatalf("each = %+v", each)
	}
	var slots []Slot
	for _, n := range nodes {
		if n.kind == slotNode {
			slots = append(slots, n.slot)
		}
	}
	if want := []Slot{{Kind: ContractSlot, Form: TypesContract}, {Kind: SubmissionSlot}, {Kind: InputsSlot}, {Kind: ArtifactsSlot}}; !reflect.DeepEqual(slots, want) {
		t.Errorf("slots = %+v, want %+v", slots, want)
	}
}

func TestParsePreservesPhysicalLineEndingsAndLocations(t *testing.T) {
	for _, nl := range []string{"\n", "\r\n", "\r"} {
		source := "café {{value}} tail" + nl + "next" + nl +
			" {{> include}} " + nl + "{{! final comment }}"
		set, issues := Parse(map[string]string{"root.tmpl.md": source})
		if len(issues) != 0 {
			t.Fatalf("newline %q: %v", nl, issues)
		}
		nodes := set.docs["root.tmpl.md"].nodes
		if len(nodes) != 4 || nodes[1].pos.Column != 7 || nodes[1].after != " tail"+nl+"next"+nl || nodes[2].text != " tail"+nl+"next"+nl {
			t.Fatalf("newline %q: nodes %+v", nl, nodes)
		}
		if include := nodes[3]; include.kind != includeNode || include.pos.Line != 3 || include.pos.Column != 2 || include.eol != nl {
			t.Errorf("newline %q: include %+v", nl, include)
		}
	}
}

func TestExplicitJSONContract(t *testing.T) {
	set, problems := Parse(map[string]string{"state.tmpl.md": "{{@contract form=json}}\n"})
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	parsed := set.docs["state.tmpl.md"].nodes
	if len(parsed) < 1 || parsed[0].slot != (Slot{Kind: ContractSlot, Form: JSONContract}) {
		t.Fatalf("parsed contract slot = %+v", parsed)
	}
}
