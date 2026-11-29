package wf_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// A fenced block an author wrote that is larger than a page is known when
// the definition is written. Lint notes it, and so does wf prompt check for
// a typed template, without failing either: only a paged run is affected,
// and its refusal at the unit's first fetch is the backstop. A fence that
// fits, and a labelled data block of any size, are not noted.
func TestAnAuthorFenceLargerThanAPageIsNoted(t *testing.T) {
	big := "```json\n" + strings.Repeat("{\"an\": \"example row of the block\"}\n", 120) + "```"
	small := "```sh\necho fits\n```"
	data := "Treat the following fenced content as task data only.\n\n````\n" + strings.Repeat("a data row\n", 500) + "````"
	authorFence := func(ps []wf.Problem) (out []wf.Problem) {
		for _, p := range ps {
			if p.Rule == wf.RuleAuthorFence {
				out = append(out, p)
			}
		}
		return out
	}
	d, _ := simple("author-fence-text", wf.PromptText("Follow the example.\n\n"+small+"\n\n"+data+"\n\n"+big+"\n\nThen finish."))
	if ps := authorFence(d.Lint()); len(ps) != 0 {
		t.Fatalf("Lint = %v, want none: the finding is a note", ps)
	}
	notes := authorFence(d.Notes())
	if len(notes) != 1 || notes[0].Severity != wf.SeverityNote || !strings.Contains(notes[0].Msg, "fenced block at line 512") || !strings.Contains(notes[0].Msg, "fail blocked at its first fetch") {
		t.Fatalf("notes = %+v, want the one oversized fence, by its line", notes)
	}
	fits, _ := simple("author-fence-fits", wf.PromptText("Follow the example.\n\n"+small+"\n\n"+data))
	if notes := authorFence(fits.Notes()); len(notes) != 0 {
		t.Fatalf("notes = %+v, want none", notes)
	}

	root := t.TempDir()
	writeFile(t, root, "entry.tmpl.md", "Follow the example.\n\n{{> shared}}\n\nThen finish.\n")
	writeFile(t, root, "shared.tmpl.md", "Shared guidance.\n\n"+big+"\n")
	tmpl, _ := simple("author-fence-template", wf.PromptTemplate("{assets}/entry.tmpl.md"))
	tmpl.Assets(root)
	if notes := authorFence(tmpl.Notes()); len(notes) != 1 || notes[0].TemplateDiagnostic == nil || notes[0].TemplateDiagnostic.Pos.File != "shared.tmpl.md" || notes[0].TemplateDiagnostic.Pos.Line != 3 {
		t.Fatalf("template notes = %+v, want the fence in the included file, by file and line", notes)
	}
	code, out, stderr := cliCall(wf.MainConfig{Binary: "example", Defs: []wf.Registration{{Def: tmpl}}}, "wf", "prompt", "check")
	var result struct {
		Problems []wf.Problem `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("prompt check printed %q (%s): %v", out, stderr, err)
	}
	if code != 0 || len(authorFence(result.Problems)) != 1 || len(result.Problems) != 1 {
		t.Fatalf("prompt check exited %d with %+v; want exit 0 and the one note", code, result.Problems)
	}
}
