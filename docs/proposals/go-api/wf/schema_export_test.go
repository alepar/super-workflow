package wf_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	exportAnswer struct{}
	exportAlpha  struct{}
	exportZeta   struct{}
	exportDone   struct{}
	exportValue  string
	exportResult struct {
		Value exportValue `json:"value"`
	}
)

func exportAgent(d *wf.Def, agent *wf.Agent[exportAnswer, exportResult], value exportValue, target wf.State) {
	wf.NewEnum(d, "result", value)
	next := agent.To(target, "confirmed")
	agent.Spec(wf.PromptText("Return the result."), wf.Retry[exportAnswer](wf.Const(1), next))
	agent.Route(func(exportResult, wf.Ctx) wf.Edge[exportAnswer] { return next }, next)
}

func exportChild(name string, value exportValue) wf.Child[struct{}, struct{}] {
	d := wf.New(name)
	agent := wf.NewAgent[exportAnswer, exportResult](d)
	done := wf.NewTerminal[exportDone](d, wf.Success)
	exportAgent(d, agent, value, done)
	wf.Yield(done, func(wf.Ctx) struct{} { return struct{}{} })
	return wf.Typed[struct{}, struct{}](d)
}

func TestAgentOutputSchemasByStatePath(t *testing.T) {
	d := wf.New("export")
	agent := wf.NewAgent[exportAnswer, exportResult](d)
	emptyInput := func(wf.Ctx) struct{} { return struct{}{} }
	zeta := wf.NewSub[exportZeta](d, exportChild("zeta", "last"), emptyInput)
	alpha := wf.NewSub[exportAlpha](d, exportChild("alpha", "first"), emptyInput)
	done := wf.NewTerminal[exportDone](d, wf.Success)
	exportAgent(d, agent, "root", zeta)
	zeta.Exits(wf.OnExit[exportDone](zeta.To(alpha, "next")))
	alpha.Exits(wf.OnExit[exportDone](alpha.To(done, "done")))

	before := d.Hash()
	schemas := wf.AgentOutputSchemas(d)
	var paths []string
	for _, s := range schemas {
		paths = append(paths, s.Path)
	}
	wantPaths := []string{"export/alpha/exportAnswer", "export/exportAnswer", "export/zeta/exportAnswer"}
	if !slices.Equal(paths, wantPaths) {
		t.Fatalf("paths = %v, want %v", paths, wantPaths)
	}
	for i, want := range []exportValue{"first", "root", "last"} {
		checkExportEnum(t, schemas[i].Schema, want)
	}
	if d.Hash() != before {
		t.Fatal("schema export changed the definition hash")
	}

	h := newHarness(t, d, nil)
	run, instruction := handOneUnit(t, h, d)
	prompt := fetchPrompt(t, h, run, instruction, "schema-export")
	if !strings.Contains(prompt, "\n\n"+string(schemas[1].Schema)+"\n\n") {
		t.Fatalf("handout does not show the exported schema:\n%s", prompt)
	}
}

func TestOutputSchemaForTypeWithoutAgent(t *testing.T) {
	d := wf.New("external-result")
	wf.NewEnum(d, "result", exportValue("external"))
	checkExportEnum(t, wf.OutputSchemaFor[exportResult](d), "external")
}

func checkExportEnum(t *testing.T, raw json.RawMessage, want exportValue) {
	t.Helper()
	var schema struct {
		Properties map[string]struct {
			Type string
			Enum []exportValue
		}
		Required []string
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	value := schema.Properties["value"]
	if value.Type != "string" || !slices.Equal(value.Enum, []exportValue{want}) || !slices.Equal(schema.Required, []string{"value"}) {
		t.Fatalf("schema = %s, want a required string with enum %q", raw, want)
	}
}
