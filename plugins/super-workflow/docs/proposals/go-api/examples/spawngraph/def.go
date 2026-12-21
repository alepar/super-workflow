// Package spawngraph demonstrates a bounded runtime dynamic sub-DAG using
// wf.SpawnGraph: Triage lists bounded distinct findings, Panel spawns
// per-finding seat judges over allowlisted child templates, OnNodeSettled
// conditionally expands a TierStrong refute node carrying both seats' verdicts
// and evidence when they disagree, and Assess computes one immutable
// RunAssessment deterministically from TriageOut and wf.GraphJoined.
package spawngraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

const maxFindings = 8

// State marker types (parent, then child templates).
type (
	Triage  struct{}
	Panel   struct{}
	Assess  struct{}
	Done    struct{}
	Stopped struct{}

	SeatStep   struct{}
	SeatOK     struct{}
	SeatFail   struct{}
	RefuteStep struct{}
	RefuteOK   struct{}
	RefuteFail struct{}
)

// SeatVerdict is a judge's typed classification of a finding.
type SeatVerdict string

const (
	Confirmed SeatVerdict = "confirmed"
	Dismissed SeatVerdict = "dismissed"
)

// TriageOut lists the finding IDs discovered for the judge panel.
type TriageOut struct {
	Findings []string `json:"findings" description:"Distinct non-empty finding IDs (at most 8) to evaluate in the judge panel"`
}

// SeatIn is the typed input for one independent seat judge.
type SeatIn struct {
	Finding string
	Role    string
}

// SeatOut is one seat judge's typed verdict and supporting evidence.
type SeatOut struct {
	Verdict  SeatVerdict `json:"verdict" description:"Whether the finding is confirmed or dismissed"`
	Evidence string      `json:"evidence" description:"Observed file, symbol, or test evidence supporting the verdict"`
}

// RefuteIn is the typed input for a round-1 tie-breaker judge, carrying both
// seats' verdicts and evidence.
type RefuteIn struct {
	Finding        string
	GroundVerdict  SeatVerdict
	GroundEvidence string
	ReproVerdict   SeatVerdict
	ReproEvidence  string
}

// RefuteOut is the tie-breaker judge's typed resolution.
type RefuteOut struct {
	Finding   string      `json:"finding" description:"Finding ID whose split verdicts were resolved"`
	Final     SeatVerdict `json:"final" description:"Resolved verdict after comparing both seat positions"`
	Rationale string      `json:"rationale" description:"Brief justification for the resolved verdict"`
}

// RunAssessment is the single immutable assessment derived from TriageOut and GraphJoined.
type RunAssessment struct {
	Completed int
	Failed    int
	Dropped   int
	Refuted   []string
	Verdicts  map[string]SeatVerdict
	Gaps      []string
	Ready     bool
}

type panelMeta struct {
	Findings []string
}

func registerVerdictEnum(d *wf.Def) wf.Enum[SeatVerdict] {
	return wf.NewEnum(d, "seat_verdict", Confirmed, Dismissed).
		Describe(Confirmed, "The finding is corroborated by evidence").
		Describe(Dismissed, "The finding could not be reproduced or grounded")
}

func seatChild() *wf.Def {
	d := wf.New("spawngraph-seat")
	registerVerdictEnum(d)
	s := wf.NewAgent[SeatStep, SeatOut](d)
	ok := wf.NewTerminal[SeatOK](d, wf.Success)
	fail := wf.NewTerminal[SeatFail](d, wf.Stopped)
	d.OnFailures(fail, wf.Blocked, wf.Unavailable, wf.Uncertain)
	s.Spec(
		wf.PromptText("Evaluate finding {{item}} and cite supporting evidence.", wf.ChildInput()),
		wf.Attempts(2, s.To(fail, "seat judge produced no verdict")),
		wf.Checkf("evidence cited", func(out SeatOut, _ wf.Ctx) error {
			if strings.TrimSpace(out.Evidence) == "" {
				return errors.New("seat verdict requires supporting evidence")
			}
			return nil
		}).Accepts(SeatOut{Verdict: Confirmed, Evidence: "pkg/race.go:42"}).
			Refuses(SeatOut{Verdict: Confirmed}, "seat verdict requires supporting evidence"),
	)
	s.ThenTo(ok, "verdict recorded")
	wf.Yield(ok, func(c wf.Ctx) SeatOut { return wf.OutputOf(c, s) })
	wf.Yield(fail, func(wf.Ctx) SeatOut { return SeatOut{} })
	return wf.Typed[SeatIn, SeatOut](d).Def()
}

func refuteChild() *wf.Def {
	d := wf.New("spawngraph-refute")
	registerVerdictEnum(d)
	s := wf.NewAgent[RefuteStep, RefuteOut](d)
	ok := wf.NewTerminal[RefuteOK](d, wf.Success)
	fail := wf.NewTerminal[RefuteFail](d, wf.Stopped)
	d.OnFailures(fail, wf.Blocked, wf.Unavailable, wf.Uncertain)
	s.Spec(
		wf.PromptText("Resolve split verdicts and evidence for {{item}} and explain the rationale.", wf.ChildInput()),
		wf.Attempts(2, s.To(fail, "refute judge produced no verdict")),
		wf.Checkf("finding and rationale supplied", func(out RefuteOut, _ wf.Ctx) error {
			if strings.TrimSpace(out.Finding) == "" {
				return errors.New("refute verdict requires a finding ID")
			}
			if strings.TrimSpace(out.Rationale) == "" {
				return errors.New("refute verdict requires a rationale")
			}
			return nil
		}).Accepts(RefuteOut{Finding: "F1", Final: Dismissed, Rationale: "path is guarded by mutex"}).
			Refuses(RefuteOut{Final: Dismissed, Rationale: "guarded"}, "refute verdict requires a finding ID").
			Refuses(RefuteOut{Finding: "F1", Final: Dismissed}, "refute verdict requires a rationale"),
	)
	s.ThenTo(ok, "split resolved")
	wf.Yield(ok, func(c wf.Ctx) RefuteOut { return wf.OutputOf(c, s) })
	wf.Yield(fail, func(wf.Ctx) RefuteOut { return RefuteOut{} })
	return wf.Typed[RefuteIn, RefuteOut](d).Def()
}

// Definition builds the bounded dynamic judge-panel workflow.
func Definition() *wf.Def {
	d := wf.New("spawngraph")
	goal := d.Param("goal")

	triage := wf.NewAgent[Triage, TriageOut](d)
	done := wf.NewTerminal[Done](d, wf.Success)
	stopped := wf.NewTerminal[Stopped](d, wf.Stopped)
	d.OnFailures(stopped, wf.Blocked, wf.Unavailable, wf.Uncertain)

	triage.Spec(
		wf.PromptText("Identify distinct findings to judge for goal: {{goal}}.", goal),
		wf.Attempts(2, triage.To(stopped, "triage produced no findings").Ends("No valid findings list was produced")),
		wf.Checkf("distinct bounded findings", func(out TriageOut, _ wf.Ctx) error {
			if len(out.Findings) == 0 {
				return errors.New("triage must list at least one finding")
			}
			if len(out.Findings) > maxFindings {
				return fmt.Errorf("triage may list at most %d findings, got %d", maxFindings, len(out.Findings))
			}
			seen := make(map[string]bool, len(out.Findings))
			for _, f := range out.Findings {
				if strings.TrimSpace(f) == "" {
					return errors.New("finding ID cannot be blank")
				}
				if seen[f] {
					return fmt.Errorf("duplicate finding ID %q", f)
				}
				seen[f] = true
			}
			return nil
		}).Accepts(TriageOut{Findings: []string{"F1", "F2"}}).
			Refuses(TriageOut{}, "triage must list at least one finding").
			Refuses(TriageOut{Findings: []string{"F1", "F1"}}, `duplicate finding ID "F1"`).
			Refuses(TriageOut{Findings: []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9"}}, "triage may list at most 8 findings"),
	)

	panel := wf.NewSpawnGraph[Panel](d, func(c wf.Ctx) (wf.GraphSpec, error) {
		findings := wf.OutputOf(c, triage).Findings
		metaRaw, err := json.Marshal(panelMeta{Findings: findings})
		if err != nil {
			return wf.GraphSpec{}, err
		}
		var nodes []wf.NodeSpec
		for _, f := range findings {
			nodes = append(nodes,
				wf.NodeSpec{ID: f + "-ground", Template: "seat", Input: SeatIn{Finding: f, Role: "ground"}},
				wf.NodeSpec{ID: f + "-reproduce", Template: "seat", Input: SeatIn{Finding: f, Role: "reproduce"}},
			)
		}
		return wf.GraphSpec{Nodes: nodes, Meta: metaRaw}, nil
	})
	panel.Templates(map[string]*wf.Def{
		"seat":   seatChild(),
		"refute": refuteChild(),
	})
	panel.Bounds(wf.GraphBounds{
		MaxNodes:        maxFindings * 3,
		MaxDepth:        4,
		MaxExpandRounds: maxFindings,
	})
	panel.Parallel(4)
	panel.OnSiblingFailure(wf.ContinueSiblings)
	panel.OnNodeSettled(expandSplitRefute)

	assess := wf.NewCompute[Assess, RunAssessment](d, func(c wf.Ctx) (RunAssessment, error) {
		findings := wf.OutputOf(c, triage).Findings
		res := wf.GraphJoined(c, panel)
		out := RunAssessment{
			Completed: len(res.Completed),
			Failed:    len(res.Failed),
			Dropped:   len(res.Dropped),
			Verdicts:  make(map[string]SeatVerdict, len(findings)),
		}
		if res.SourceError != "" {
			out.Gaps = append(out.Gaps, "panel source error: "+res.SourceError)
		}
		completed := make(map[string]wf.SettledNode, len(res.Completed))
		for _, n := range res.Completed {
			completed[n.ID] = n
		}
		for _, f := range findings {
			gNode, gOK := completed[f+"-ground"]
			rNode, rOK := completed[f+"-reproduce"]
			if !gOK || !rOK {
				out.Gaps = append(out.Gaps, fmt.Sprintf("%s: incomplete seat results", f))
				continue
			}
			gOut, err := wf.DecodeNodeResult[SeatOut](gNode)
			if err != nil {
				return RunAssessment{}, err
			}
			rOut, err := wf.DecodeNodeResult[SeatOut](rNode)
			if err != nil {
				return RunAssessment{}, err
			}
			if gOut.Verdict == rOut.Verdict {
				out.Verdicts[f] = gOut.Verdict
				continue
			}
			refNode, refOK := completed[f+"-refute"]
			if !refOK {
				out.Gaps = append(out.Gaps, fmt.Sprintf("%s: split seats (%s vs %s) lack completed refute", f, gOut.Verdict, rOut.Verdict))
				continue
			}
			refOut, err := wf.DecodeNodeResult[RefuteOut](refNode)
			if err != nil {
				return RunAssessment{}, err
			}
			if refOut.Finding != f {
				out.Gaps = append(out.Gaps, fmt.Sprintf("%s: refute output finding %q does not match %q", f, refOut.Finding, f))
				continue
			}
			out.Refuted = append(out.Refuted, refNode.ID)
			out.Verdicts[f] = refOut.Final
		}
		slices.Sort(out.Refuted)
		out.Ready = res.SourceError == "" && len(res.Failed) == 0 && len(res.Dropped) == 0 && len(out.Gaps) == 0 && len(out.Verdicts) == len(findings)
		return out, nil
	})

	done.PartialWhen(func(c wf.Ctx) bool {
		return !wf.ComputedOf(c, assess).Ready
	})

	triage.ThenTo(panel, "findings listed")
	panel.Join(wf.AllSettled(),
		panel.To(assess, "panel settled"),
		panel.To(stopped, "panel failed to start").Ends("Panel graph specification failed before spawning judges"))
	assess.ThenTo(done, "assessment recorded")
	return d
}

func expandSplitRefute(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error) {
	if settled.Template != "seat" {
		return wf.GraphDelta{}, nil
	}
	var meta panelMeta
	if err := json.Unmarshal(snap.Meta, &meta); err != nil {
		return wf.GraphDelta{}, err
	}
	for _, f := range meta.Findings {
		gID := f + "-ground"
		rID := f + "-reproduce"
		if settled.ID != gID && settled.ID != rID {
			continue
		}
		gView, gOK := snap.Nodes[gID]
		rView, rOK := snap.Nodes[rID]
		if !gOK || !rOK || gView.Status != wf.GraphNodeCompleted || rView.Status != wf.GraphNodeCompleted {
			return wf.GraphDelta{}, nil
		}
		gOut, err := wf.DecodeNodeResult[SeatOut](wf.SettledNode{Result: gView.Result})
		if err != nil {
			return wf.GraphDelta{}, err
		}
		rOut, err := wf.DecodeNodeResult[SeatOut](wf.SettledNode{Result: rView.Result})
		if err != nil {
			return wf.GraphDelta{}, err
		}
		if gOut.Verdict == rOut.Verdict {
			return wf.GraphDelta{}, nil
		}
		refID := f + "-refute"
		if _, exists := snap.Nodes[refID]; exists {
			return wf.GraphDelta{}, nil
		}
		return wf.GraphDelta{
			Nodes: []wf.NodeSpec{{
				ID:       refID,
				Template: "refute",
				Input: RefuteIn{
					Finding:        f,
					GroundVerdict:  gOut.Verdict,
					GroundEvidence: gOut.Evidence,
					ReproVerdict:   rOut.Verdict,
					ReproEvidence:  rOut.Evidence,
				},
				Tier: wf.TierStrong,
			}},
			Edges: []wf.EdgeSpec{
				{After: gID, Node: refID},
				{After: rID, Node: refID},
			},
		}, nil
	}
	return wf.GraphDelta{}, nil
}
