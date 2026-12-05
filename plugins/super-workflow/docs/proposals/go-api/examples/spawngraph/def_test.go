package spawngraph_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/examples/spawngraph"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

func TestLintAndRender(t *testing.T) {
	d := spawngraph.Definition()
	for name, ps := range map[string][]wf.Problem{
		"lint":        d.Lint(),
		"lint-exec":   d.LintExec(),
		"lint-sound":  d.LintSound(),
		"lint-checks": d.LintChecks(),
		"lint-reach":  d.LintReachability(),
	} {
		if len(ps) != 0 {
			t.Errorf("%s problems: %v", name, ps)
		}
	}
	out := d.Render()
	for _, want := range []string{
		"▶ Triage",
		"Panel",
		"spawn_graph",
		"join all_settled",
		"Assess",
		"Done",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render lacks %q:\n%s", want, out)
		}
	}
}

func runOutcome(t *testing.T, tr *wftest.Trace) wf.Outcome {
	t.Helper()
	for _, rec := range tr.Journal() {
		if rec.Kind == wf.JournalRunEnded && rec.Instance == "" {
			var ended wf.RunEndedData
			if err := json.Unmarshal(rec.Data, &ended); err != nil {
				t.Fatal(err)
			}
			return ended.Outcome
		}
	}
	t.Fatal("missing root run_ended record")
	return ""
}

func readAssessment(t *testing.T, tr *wftest.Trace) spawngraph.RunAssessment {
	t.Helper()
	for _, rec := range tr.Journal() {
		if rec.Kind == wf.JournalAccepted && rec.Instance == "" && rec.State == "Assess" {
			var ad wf.AcceptedData
			if err := json.Unmarshal(rec.Data, &ad); err != nil {
				t.Fatal(err)
			}
			var out spawngraph.RunAssessment
			if err := json.Unmarshal(ad.Output, &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	t.Fatal("missing Assess accepted output")
	return spawngraph.RunAssessment{}
}

func TestSplitVerdictExpandsRefuteWithSeatEvidenceAndReadyAssessment(t *testing.T) {
	tr := wftest.New(spawngraph.Definition(),
		wftest.WithTB(t),
		wftest.WithParams(map[string]string{"goal": "audit concurrency fixes"}),
	).Run(
		wftest.SubmitAt("Triage", spawngraph.TriageOut{Findings: []string{"F1", "F2"}}),
		// F1 agrees immediately: Assess resolves F1 without a refute node.
		wftest.SubmitNode("F1-ground", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "a.go:10"}),
		wftest.SubmitNode("F1-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "a_test.go:20"}),
		// F2 splits: OnNodeSettled expands F2-refute carrying both seats' verdicts and evidence.
		wftest.SubmitNode("F2-ground", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "b.go:30"}),
		wftest.SubmitNode("F2-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Dismissed, Evidence: "b_test.go:40"}),
		wftest.SubmitNode("F2-refute", "RefuteStep", spawngraph.RefuteOut{Finding: "F2", Final: spawngraph.Dismissed, Rationale: "race was unreachable"}),
	)

	if tr.Terminal() != "Done" || runOutcome(t, tr) != wf.Success {
		t.Fatalf("terminal=%s outcome=%s\n%s", tr.Terminal(), runOutcome(t, tr), tr)
	}

	var refuteIn spawngraph.RefuteIn
	var sawRefute bool
	for _, rec := range tr.Journal() {
		if rec.Kind == wf.JournalChildSpawned && rec.Instance == "" {
			var cs wf.ChildSpawnedData
			if err := json.Unmarshal(rec.Data, &cs); err != nil {
				t.Fatal(err)
			}
			if cs.Key == "F2-refute" {
				sawRefute = true
				raw, err := json.Marshal(cs.Input)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &refuteIn); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	wantIn := spawngraph.RefuteIn{
		Finding:        "F2",
		GroundVerdict:  spawngraph.Confirmed,
		GroundEvidence: "b.go:30",
		ReproVerdict:   spawngraph.Dismissed,
		ReproEvidence:  "b_test.go:40",
	}
	if !sawRefute || refuteIn != wantIn {
		t.Fatalf("F2-refute spawned=%v input=%+v, want %+v", sawRefute, refuteIn, wantIn)
	}

	assessOut := readAssessment(t, tr)
	if !assessOut.Ready || assessOut.Completed != 5 || assessOut.Failed != 0 || assessOut.Dropped != 0 || len(assessOut.Gaps) != 0 {
		t.Fatalf("assessment = %+v, want Ready=true Completed=5 Failed=0 Dropped=0 Gaps=nil", assessOut)
	}
	if !slices.Equal(assessOut.Refuted, []string{"F2-refute"}) {
		t.Fatalf("refuted = %v, want [F2-refute]", assessOut.Refuted)
	}
	if assessOut.Verdicts["F1"] != spawngraph.Confirmed || assessOut.Verdicts["F2"] != spawngraph.Dismissed {
		t.Fatalf("verdicts = %+v, want F1=confirmed F2=dismissed", assessOut.Verdicts)
	}
}

func TestFailedSeatMarksAssessmentPartialAndRecordsGap(t *testing.T) {
	tr := wftest.New(spawngraph.Definition(),
		wftest.WithTB(t),
		wftest.WithParams(map[string]string{"goal": "audit concurrency fixes"}),
	).Run(
		wftest.SubmitAt("Triage", spawngraph.TriageOut{Findings: []string{"F1", "F2"}}),
		wftest.FailNode("F1-ground", "SeatStep", wf.FailBlocked, "missing repro fixture"),
		wftest.SubmitNode("F1-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "a_test.go:20"}),
		wftest.SubmitNode("F2-ground", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "b.go:30"}),
		wftest.SubmitNode("F2-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "b_test.go:40"}),
	)

	if tr.Terminal() != "Done" || runOutcome(t, tr) != wf.Partial {
		t.Fatalf("terminal=%s outcome=%s\n%s", tr.Terminal(), runOutcome(t, tr), tr)
	}

	assessOut := readAssessment(t, tr)
	if assessOut.Ready || assessOut.Completed != 3 || assessOut.Failed != 1 {
		t.Fatalf("assessment = %+v, want Ready=false Completed=3 Failed=1", assessOut)
	}
	if len(assessOut.Gaps) != 1 || !strings.Contains(assessOut.Gaps[0], "F1: incomplete seat results") {
		t.Fatalf("gaps = %v, want F1 incomplete seat results", assessOut.Gaps)
	}
	if assessOut.Verdicts["F2"] != spawngraph.Confirmed {
		t.Fatalf("verdicts = %+v, want F2=confirmed", assessOut.Verdicts)
	}
}

func TestBothFindingsSplitAndTriageValidatesBoundsAndDuplicates(t *testing.T) {
	tr := wftest.New(spawngraph.Definition(),
		wftest.WithTB(t),
		wftest.WithParams(map[string]string{"goal": "audit concurrency fixes"}),
	).Run(
		// Inline validate catches duplicate finding IDs and over-bound lists before SpawnGraph admission.
		wftest.ValidateAt("Triage", spawngraph.TriageOut{Findings: []string{"F1", "F1"}}),
		wftest.ValidateAt("Triage", spawngraph.TriageOut{Findings: []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9"}}),
		wftest.SubmitAt("Triage", spawngraph.TriageOut{Findings: []string{"F1", "F2"}}),
		// Both F1 and F2 split verdicts and independently expand their refute nodes.
		wftest.SubmitNode("F1-ground", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "a.go:10"}),
		wftest.SubmitNode("F1-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Dismissed, Evidence: "a_test.go:20"}),
		wftest.SubmitNode("F1-refute", "RefuteStep", spawngraph.RefuteOut{Finding: "F1", Final: spawngraph.Confirmed, Rationale: "race reproduced under stress"}),
		wftest.SubmitNode("F2-ground", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "b.go:30"}),
		wftest.SubmitNode("F2-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Dismissed, Evidence: "b_test.go:40"}),
		wftest.SubmitNode("F2-refute", "RefuteStep", spawngraph.RefuteOut{Finding: "F2", Final: spawngraph.Dismissed, Rationale: "guarded by mutex"}),
	)

	if tr.Terminal() != "Done" || runOutcome(t, tr) != wf.Success {
		t.Fatalf("terminal=%s outcome=%s\n%s", tr.Terminal(), runOutcome(t, tr), tr)
	}
	vs := tr.Validations()
	if len(vs) != 2 ||
		vs[0].Result.Class != wf.Refused || !strings.Contains(strings.Join(vs[0].Result.Refusal, " "), "duplicate finding ID") ||
		vs[1].Result.Class != wf.Refused || !strings.Contains(strings.Join(vs[1].Result.Refusal, " "), "at most 8 findings") {
		t.Fatalf("validations = %+v, want inline refusals for duplicate and over-bound findings", vs)
	}

	assessOut := readAssessment(t, tr)
	if !assessOut.Ready || assessOut.Completed != 6 || assessOut.Failed != 0 || assessOut.Dropped != 0 || len(assessOut.Gaps) != 0 {
		t.Fatalf("assessment = %+v, want Ready=true Completed=6 Failed=0 Dropped=0", assessOut)
	}
	if !slices.Equal(assessOut.Refuted, []string{"F1-refute", "F2-refute"}) {
		t.Fatalf("refuted = %v, want [F1-refute F2-refute]", assessOut.Refuted)
	}
	if assessOut.Verdicts["F1"] != spawngraph.Confirmed || assessOut.Verdicts["F2"] != spawngraph.Dismissed {
		t.Fatalf("verdicts = %+v, want F1=confirmed F2=dismissed", assessOut.Verdicts)
	}
}

func TestContradictoryRefuteFindingMarksPartial(t *testing.T) {
	tr := wftest.New(spawngraph.Definition(),
		wftest.WithTB(t),
		wftest.WithParams(map[string]string{"goal": "audit concurrency fixes"}),
	).Run(
		wftest.SubmitAt("Triage", spawngraph.TriageOut{Findings: []string{"F1"}}),
		wftest.SubmitNode("F1-ground", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Confirmed, Evidence: "a.go:10"}),
		wftest.SubmitNode("F1-reproduce", "SeatStep", spawngraph.SeatOut{Verdict: spawngraph.Dismissed, Evidence: "a_test.go:20"}),
		wftest.SubmitNode("F1-refute", "RefuteStep", spawngraph.RefuteOut{Finding: "F99", Final: spawngraph.Confirmed, Rationale: "wrong finding id"}),
	)

	if tr.Terminal() != "Done" || runOutcome(t, tr) != wf.Partial {
		t.Fatalf("terminal=%s outcome=%s\n%s", tr.Terminal(), runOutcome(t, tr), tr)
	}

	assessOut := readAssessment(t, tr)
	if assessOut.Ready {
		t.Fatalf("expected Ready=false on mismatched refute finding, got %+v", assessOut)
	}
	if len(assessOut.Gaps) != 1 || !strings.Contains(assessOut.Gaps[0], `refute output finding "F99" does not match "F1"`) {
		t.Fatalf("gaps = %v, want finding mismatch gap", assessOut.Gaps)
	}
}
