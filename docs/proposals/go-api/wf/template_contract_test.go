package wf

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

type contractAgent struct{}
type contractDone struct{}
type contractCode int64

type contractDetail struct {
	Note string `json:"note"`
}
type contractOut struct {
	Status contractCode    `json:"status" description:"Machine outcome chosen from the declared values."`
	Detail *contractDetail `json:"detail,omitempty" description:"Optional explanation."`
	Names  []string        `json:"names" description:"Names examined." maxlen:"12"`
	Hidden string          `json:"-"`
}

func contractDef() (*Def, *node) {
	d := New("contract")
	outcomes := NewEnum(d, "outcome", contractCode(0), contractCode(9007199254740993)).
		Describe(0, "The check passed.").
		Describe(9007199254740993, "Retry with corrected input.")
	a := NewAgent[contractAgent, contractOut](d)
	end := NewTerminal[contractDone](d, Success)
	d.OnFailure(Blocked, end)
	a.Spec(PromptText("Work."), Retry[contractAgent](Const(1), a.To(end, "failed")))
	a.RouteCases(Cases(func(out contractOut) contractCode { return out.Status }, outcomes,
		On(contractCode(0), a.To(end, "done")),
		On(contractCode(9007199254740993), a.To(end, "retry requested")),
	))
	return d, a.n
}

func TestContractDescriptionsShareJSONAndCompactShapes(t *testing.T) {
	d, n := contractDef()
	d.ContractForm(ContractTypes)
	schema := StateView{node: n}.OutputSchema()
	var got struct {
		Properties map[string]struct {
			Description string
			Enum        []int64
			AnyOf       []struct {
				Const       int64
				Description string
			}
		}
		Required []string
	}
	if err := json.Unmarshal(schema, &got); err != nil {
		t.Fatal(err)
	}
	status := got.Properties["status"]
	if status.Description != "Machine outcome chosen from the declared values." ||
		!slices.Equal(status.Enum, []int64{0, 9007199254740993}) ||
		len(status.AnyOf) != 2 || status.AnyOf[0].Const != 0 ||
		status.AnyOf[1].Const != 9007199254740993 ||
		status.AnyOf[1].Description != "Retry with corrected input." {
		t.Fatalf("JSON status schema = %+v", status)
	}
	if !slices.Equal(got.Required, []string{"status", "names"}) {
		t.Fatalf("required fields = %v", got.Required)
	}
	compact, err := templateContractBlock(n, prompttmpl.DefaultContract)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"// Machine outcome chosen from the declared values.",
		"// 0 means The check passed.",
		"// 9007199254740993 means Retry with corrected input.",
		`"status": 0 | 9007199254740993`,
		`"detail"?: {`,
		"// Maximum length 12.",
	} {
		if !strings.Contains(compact, want) {
			t.Errorf("compact contract does not contain %q:\n%s", want, compact)
		}
	}
	explicit, err := templateContractBlock(n, prompttmpl.JSONContract)
	if err != nil || !strings.Contains(explicit, string(schema)) {
		t.Fatalf("explicit JSON contract = %q, %v", explicit, err)
	}
}

func TestResultDescriptionsWarnForNestedFields(t *testing.T) {
	d, n := contractDef()
	want := []ResultField{{State: d.name + "/" + n.name, Field: "detail.note"}}
	if got := UndescribedResultFields(d); !reflect.DeepEqual(got, want) {
		t.Fatalf("undescribed result fields = %+v, want %+v", got, want)
	}
	problems := d.Notes()
	if len(problems) != 1 || problems[0].Rule != RuleResultDescription ||
		problems[0].Severity != SeverityWarning || !strings.Contains(problems[0].String(), "detail.note") {
		t.Fatalf("notes = %+v", problems)
	}
	if problems := d.Lint(); len(problems) != 0 {
		t.Fatalf("advisory result documentation fails lint: %+v", problems)
	}
}

func TestEnumDescribeChecksRegisteredValues(t *testing.T) {
	d := New("commented-enum")
	e := NewEnum(d, "result", contractCode(0))
	e.Describe(1, "Unknown outcome.")
	if len(d.problems) != 1 || d.problems[0].Rule != RuleBuild {
		t.Fatalf("describing an undeclared enum value gave %+v", d.problems)
	}
	if got := e.Values(); !slices.Equal(got, []contractCode{0}) {
		t.Fatalf("declared enum values changed: %v", got)
	}
}

func TestTemplateContractFingerprintIncludesEffectiveForm(t *testing.T) {
	d, n := contractDef()
	before := templateContractFingerprint(n)
	d.ContractForm(ContractJSON)
	if got := templateContractFingerprint(n); got != before {
		t.Errorf("explicit JSON produced %q, default JSON produced %q", got, before)
	}
	d.ContractForm(ContractTypes)
	if got := templateContractFingerprint(n); got == before {
		t.Error("compact type default did not change the contract fingerprint")
	}
}
