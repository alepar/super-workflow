package wftest_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type (
	jpJudge    struct{}
	jpGather   struct{}
	jpDone     struct{}
	jpPartial  struct{}
	jpSeatStep struct{}
	jpSeatOK   struct{}
	jpSeatFail struct{}
	jpRefStep  struct{}
	jpRefOK    struct{}
	jpRefFail  struct{}
	jpIDStep   struct{}
	jpIDOK     struct{}
	jpIDFail   struct{}
)

type jpSeatIn struct {
	Finding string
	Role    string
}

type jpSeatOut struct {
	Verdict string
}

type jpRefuteIn struct {
	Finding string
	Ground  string
	Repro   string
}

type jpRefuteOut struct {
	Final string
}

type jpIdentityIn struct {
	Finding string
}

type jpIdentityOut struct {
	Finding string
	Final   string
}

type jpSummary struct {
	Completed int
	Failed    int
	Dropped   int
	Refuted   []string
	Rounds    map[string]int
}

type jpMeta struct {
	Findings []string
}

func jpSeatChild() *wf.Def {
	d := wf.New("jp-seat")
	s := wf.NewAgent[jpSeatStep, jpSeatOut](d)
	ok := wf.NewTerminal[jpSeatOK](d, wf.Success)
	fail := wf.NewTerminal[jpSeatFail](d, wf.Stopped)
	d.OnFailure(wf.Blocked, fail)
	s.Spec(wf.PromptText("seat {{in}}", wf.As("in", wf.ChildInput())), wf.Retry[jpSeatStep](wf.Const(1), s.To(fail, "fail")).GraphRecovery())
	s.Then(s.To(ok, "ok"))
	wf.Yield(ok, func(c wf.Ctx) jpSeatOut { return wf.OutputOf(c, s) })
	wf.Yield(fail, func(c wf.Ctx) jpSeatOut { return jpSeatOut{} })
	return wf.Typed[jpSeatIn, jpSeatOut](d).Def()
}

func jpRefuteChild() *wf.Def {
	d := wf.New("jp-refute")
	s := wf.NewAgent[jpRefStep, jpRefuteOut](d)
	ok := wf.NewTerminal[jpRefOK](d, wf.Success)
	fail := wf.NewTerminal[jpRefFail](d, wf.Stopped)
	d.OnFailure(wf.Blocked, fail)
	s.Spec(wf.PromptText("refute {{in}}", wf.As("in", wf.ChildInput())), wf.Retry[jpRefStep](wf.Const(1), s.To(fail, "fail")))
	s.Then(s.To(ok, "ok"))
	wf.Yield(ok, func(c wf.Ctx) jpRefuteOut { return wf.OutputOf(c, s) })
	wf.Yield(fail, func(c wf.Ctx) jpRefuteOut { return jpRefuteOut{} })
	return wf.Typed[jpRefuteIn, jpRefuteOut](d).Def()
}

func jpIdentityChild() *wf.Def {
	d := wf.New("jp-identity")
	s := wf.NewAgent[jpIDStep, jpIdentityOut](d)
	ok := wf.NewTerminal[jpIDOK](d, wf.Success)
	fail := wf.NewTerminal[jpIDFail](d, wf.Stopped)
	d.OnFailure(wf.Blocked, fail)
	s.Spec(wf.PromptText("identity {{in}}", wf.As("in", wf.ChildInput())), wf.Retry[jpIDStep](wf.Const(1), s.To(fail, "fail")))
	s.Then(s.To(ok, "ok"))
	wf.Yield(ok, func(c wf.Ctx) jpIdentityOut { return wf.OutputOf(c, s) })
	wf.Yield(fail, func(c wf.Ctx) jpIdentityOut { return jpIdentityOut{} })
	return wf.Typed[jpIdentityIn, jpIdentityOut](d).Def()
}

func judgePanelDef() (*wf.Def, *wf.SpawnGraph[jpJudge], *wf.Terminal[jpDone], *wf.Terminal[jpPartial]) {
	d := wf.New("judge-panel")
	seat := jpSeatChild()
	refute := jpRefuteChild()
	identity := jpIdentityChild()

	findings := make([]string, 12)
	for i := range findings {
		findings[i] = fmt.Sprintf("f%02d", i+1)
	}
	metaRaw, _ := json.Marshal(jpMeta{Findings: findings})

	g := wf.NewSpawnGraph[jpJudge](d, func(wf.Ctx) (wf.GraphSpec, error) {
		var nodes []wf.NodeSpec
		var edges []wf.EdgeSpec
		for _, f := range findings {
			gID := f + "-ground"
			rID := f + "-reproduce"
			iID := f + "-identity"
			nodes = append(nodes,
				wf.NodeSpec{ID: gID, Template: "seat", Input: jpSeatIn{Finding: f, Role: "ground"}},
				wf.NodeSpec{ID: rID, Template: "seat", Input: jpSeatIn{Finding: f, Role: "reproduce"}},
				wf.NodeSpec{ID: iID, Template: "identity", Input: jpIdentityIn{Finding: f}},
			)
			edges = append(edges,
				wf.EdgeSpec{After: gID, Node: iID},
				wf.EdgeSpec{After: rID, Node: iID},
			)
		}
		return wf.GraphSpec{Nodes: nodes, Edges: edges, Meta: metaRaw}, nil
	})
	g.Templates(map[string]*wf.Def{
		"seat":     seat,
		"refute":   refute,
		"identity": identity,
	})
	g.Bounds(wf.GraphBounds{MaxNodes: 60, MaxDepth: 4, MaxExpandRounds: 1})
	g.OnNodeSettled(func(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error) {
		if settled.Template != "seat" {
			return wf.GraphDelta{}, nil
		}
		var meta jpMeta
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
			gOut, err := wf.DecodeNodeResult[jpSeatOut](wf.SettledNode{Result: gView.Result})
			if err != nil {
				return wf.GraphDelta{}, err
			}
			rOut, err := wf.DecodeNodeResult[jpSeatOut](wf.SettledNode{Result: rView.Result})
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
			idNode := f + "-identity"
			return wf.GraphDelta{
				Nodes: []wf.NodeSpec{{
					ID:       refID,
					Template: "refute",
					Input:    jpRefuteIn{Finding: f, Ground: gOut.Verdict, Repro: rOut.Verdict},
					Tier:     wf.TierStrong,
				}},
				Edges: []wf.EdgeSpec{
					{After: gID, Node: refID},
					{After: rID, Node: refID},
					{After: refID, Node: idNode},
				},
			}, nil
		}
		return wf.GraphDelta{}, nil
	})

	gather := wf.NewCompute[jpGather, jpSummary](d, func(c wf.Ctx) (jpSummary, error) {
		res := wf.GraphJoined(c, g)
		sum := jpSummary{
			Completed: len(res.Completed),
			Failed:    len(res.Failed),
			Dropped:   len(res.Dropped),
			Rounds:    map[string]int{},
		}
		for _, n := range res.Completed {
			sum.Rounds[n.ID] = n.ExpandRound
			if n.Template == "refute" {
				sum.Refuted = append(sum.Refuted, n.ID)
			}
		}
		slices.Sort(sum.Refuted)
		return sum, nil
	})
	done := wf.NewTerminal[jpDone](d, wf.Success)
	partial := wf.NewTerminal[jpPartial](d, wf.Partial)

	g.Join(wf.AllSettled(), g.To(gather, "met"), g.To(partial, "partial"))
	gather.Then(gather.To(done, "done"))
	d.OnFailure(wf.Blocked, partial)
	return d, g, done, partial
}

func TestJudgePanel12FindingsNoGlobalBarrier(t *testing.T) {
	splits := map[string]bool{"f03": true, "f07": true, "f11": true}
	var steps []wftest.Step

	// f01 agrees first and its identity node must become runnable immediately
	// before f02..f12 even finish (proving there is no global barrier).
	steps = append(steps,
		wftest.SubmitNode("f01-ground", "jpSeatStep", jpSeatOut{Verdict: "valid"}),
		wftest.SubmitNode("f01-reproduce", "jpSeatStep", jpSeatOut{Verdict: "valid"}),
		wftest.SubmitNode("f01-identity", "jpIDStep", jpIdentityOut{Finding: "f01", Final: "valid"}),
	)

	for i := 2; i <= 12; i++ {
		f := fmt.Sprintf("f%02d", i)
		if splits[f] {
			steps = append(steps,
				wftest.SubmitNode(f+"-ground", "jpSeatStep", jpSeatOut{Verdict: "valid"}),
				wftest.SubmitNode(f+"-reproduce", "jpSeatStep", jpSeatOut{Verdict: "invalid"}),
				wftest.SubmitNode(f+"-refute", "jpRefStep", jpRefuteOut{Final: "valid"}),
				wftest.SubmitNode(f+"-identity", "jpIDStep", jpIdentityOut{Finding: f, Final: "valid"}),
			)
		} else {
			steps = append(steps,
				wftest.SubmitNode(f+"-ground", "jpSeatStep", jpSeatOut{Verdict: "valid"}),
				wftest.SubmitNode(f+"-reproduce", "jpSeatStep", jpSeatOut{Verdict: "valid"}),
				wftest.SubmitNode(f+"-identity", "jpIDStep", jpIdentityOut{Finding: f, Final: "valid"}),
			)
		}
	}

	// Also build a Cap(8)-compatible step order: submit each round in FIFO order
	// (seats first, then refutes/identities as slots open).
	var cap8Steps []wftest.Step
	for i := 1; i <= 12; i++ {
		f := fmt.Sprintf("f%02d", i)
		verdict := "valid"
		if splits[f] {
			verdict = "invalid"
		}
		cap8Steps = append(cap8Steps,
			wftest.SubmitNode(f+"-ground", "jpSeatStep", jpSeatOut{Verdict: "valid"}),
			wftest.SubmitNode(f+"-reproduce", "jpSeatStep", jpSeatOut{Verdict: verdict}),
		)
	}
	// Also build a Cap(8)-compatible step order: seats first, then non-split
	// identities + refutes in FIFO spawn order, then split identities.
	for i := 1; i <= 12; i++ {
		f := fmt.Sprintf("f%02d", i)
		if splits[f] {
			cap8Steps = append(cap8Steps, wftest.SubmitNode(f+"-refute", "jpRefStep", jpRefuteOut{Final: "valid"}))
		} else {
			cap8Steps = append(cap8Steps, wftest.SubmitNode(f+"-identity", "jpIDStep", jpIdentityOut{Finding: f, Final: "valid"}))
		}
	}
	for i := 1; i <= 12; i++ {
		f := fmt.Sprintf("f%02d", i)
		if splits[f] {
			cap8Steps = append(cap8Steps, wftest.SubmitNode(f+"-identity", "jpIDStep", jpIdentityOut{Finding: f, Final: "valid"}))
		}
	}

	d, _, done, _ := judgePanelDef()
	if ps := d.Lint(); len(ps) > 0 {
		t.Fatalf("Lint problems: %v", ps)
	}

	cases := []struct {
		name  string
		sim   *wftest.Sim
		steps []wftest.Step
	}{
		{"wave", wftest.New(d, wftest.WithTB(t)), steps},
		{"cap40", wftest.New(d, wftest.WithTB(t), wftest.Cap(40)), steps},
		{"cap8", wftest.New(d, wftest.WithTB(t), wftest.Cap(8)), cap8Steps},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := tc.sim.Run(tc.steps...)
			wftest.AssertTerminal(t, tr, done)

			var gatherOut json.RawMessage
			var expanded int
			var accepted wf.GraphResult
			for _, rec := range tr.Journal() {
				switch rec.Kind {
				case wf.JournalGraphExpanded:
					expanded++
				case wf.JournalAccepted:
					if rec.Instance == "" && rec.State == "jpJudge" {
						var ad wf.AcceptedData
						_ = json.Unmarshal(rec.Data, &ad)
						_ = json.Unmarshal(ad.Output, &accepted)
					}
					if rec.Instance == "" && rec.State == "jpGather" {
						var ad wf.AcceptedData
						_ = json.Unmarshal(rec.Data, &ad)
						gatherOut = ad.Output
					}
				}
			}

			var sum jpSummary
			if err := json.Unmarshal(gatherOut, &sum); err != nil {
				t.Fatalf("unmarshal gather output: %v", err)
			}
			if sum.Completed != 39 || sum.Failed != 0 || sum.Dropped != 0 {
				t.Fatalf("summary = %+v, want 39 completed, 0 failed, 0 dropped", sum)
			}
			wantRefuted := []string{"f03-refute", "f07-refute", "f11-refute"}
			if !slices.Equal(sum.Refuted, wantRefuted) {
				t.Fatalf("refuted = %v, want %v", sum.Refuted, wantRefuted)
			}
			for _, rid := range wantRefuted {
				if sum.Rounds[rid] != 1 {
					t.Fatalf("node %s ExpandRound = %d, want 1", rid, sum.Rounds[rid])
				}
			}
			if n, ok := accepted.ByID("f03-refute"); !ok || n.ExpandRound != 1 {
				t.Fatalf("ByID(f03-refute) = %+v, %v", n, ok)
			} else if out, err := wf.DecodeNodeResult[jpRefuteOut](n); err != nil || out.Final != "valid" {
				t.Fatalf("DecodeNodeResult = %+v, %v", out, err)
			}
			// Round 0 + 39 settled nodes each journaling JournalGraphExpanded (including empty deltas).
			if expanded != 40 {
				t.Fatalf("JournalGraphExpanded count = %d, want 40", expanded)
			}
		})
	}
}

func TestSpawnGraphDropPropagationAndCrashResume(t *testing.T) {
	d := wf.New("drop-crash")
	seat := jpSeatChild()
	var expandCalls int
	g := wf.NewSpawnGraph[jpJudge](d, func(wf.Ctx) (wf.GraphSpec, error) {
		return wf.GraphSpec{
			Nodes: []wf.NodeSpec{
				{ID: "a", Template: "seat", Input: jpSeatIn{Finding: "a", Role: "root"}},
				{ID: "b", Template: "seat", Input: jpSeatIn{Finding: "b", Role: "child"}},
				{ID: "c", Template: "seat", Input: jpSeatIn{Finding: "c", Role: "grandchild"}},
				{ID: "d", Template: "seat", Input: jpSeatIn{Finding: "d", Role: "independent"}},
			},
			Edges: []wf.EdgeSpec{
				{After: "a", Node: "b"},
				{After: "b", Node: "c"},
			},
		}, nil
	})
	g.Template("seat", seat)
	g.Bounds(wf.GraphBounds{MaxNodes: 10, MaxDepth: 4, MaxExpandRounds: 1})
	g.OnNodeSettled(func(snap wf.GraphSnapshot, settled wf.SettledNode) (wf.GraphDelta, error) {
		expandCalls++
		return wf.GraphDelta{}, nil
	})

	gather := wf.NewCompute[jpGather, wf.GraphResult](d, func(c wf.Ctx) (wf.GraphResult, error) {
		return wf.GraphJoined(c, g), nil
	})
	done := wf.NewTerminal[jpDone](d, wf.Success)
	partial := wf.NewTerminal[jpPartial](d, wf.Partial)
	g.Join(wf.AllSettled(), g.To(gather, "met"), g.To(partial, "partial"))
	gather.Then(gather.To(done, "done"))

	tr := wftest.New(d, wftest.WithTB(t)).Run(
		wftest.CrashAt(wf.JournalGraphExpanded),
		wftest.Resume(),
		wftest.FailNode("a", "jpSeatStep", wf.FailBlocked, "upstream failed"),
		wftest.CrashAt(wf.JournalGraphNodeDropped),
		wftest.Resume(),
		wftest.SubmitNode("d", "jpSeatStep", jpSeatOut{Verdict: "ok"}),
		wftest.CrashAt(wf.JournalGraphExpanded),
		wftest.Resume(),
	)
	wftest.AssertTerminal(t, tr, done)
	if expandCalls != 2 {
		t.Fatalf("OnNodeSettled called %d times, want 2 (no duplicate call across CrashAt/Resume)", expandCalls)
	}

	var degraded []wf.DegradedData
	var gatherOut json.RawMessage
	for _, rec := range tr.Journal() {
		if rec.Kind == wf.JournalDegraded {
			var dd wf.DegradedData
			_ = json.Unmarshal(rec.Data, &dd)
			degraded = append(degraded, dd)
		}
		if rec.Kind == wf.JournalAccepted && rec.Instance == "" && rec.State == "jpGather" {
			var ad wf.AcceptedData
			_ = json.Unmarshal(rec.Data, &ad)
			gatherOut = ad.Output
		}
	}
	if len(degraded) != 1 || degraded[0].Kind != wf.DegradedJoin {
		t.Fatalf("degraded = %+v, want 1 DegradedJoin", degraded)
	}
	var res wf.GraphResult
	if err := json.Unmarshal(gatherOut, &res); err != nil {
		t.Fatalf("unmarshal GraphResult: %v", err)
	}
	if len(res.Completed) != 1 || res.Completed[0].ID != "d" {
		t.Fatalf("Completed = %+v, want [d]", res.Completed)
	}
	if len(res.Failed) != 1 || res.Failed[0].ID != "a" {
		t.Fatalf("Failed = %+v, want [a]", res.Failed)
	}
	if len(res.Dropped) != 2 || res.Dropped[0].ID != "b" || res.Dropped[0].BlockedBy != "a" || res.Dropped[1].ID != "c" || res.Dropped[1].BlockedBy != "b" {
		t.Fatalf("Dropped = %+v, want b (blocked by a) and c (blocked by b)", res.Dropped)
	}
}

func init() {
	crashPoints[wf.JournalGraphExpanded] = simPoint(wf.JournalGraphExpanded, func(_ *testing.T, crash bool) (*wf.Def, []wftest.Option, []wftest.Step) {
		d := wf.New("crash-graph-expanded")
		seat := jpSeatChild()
		g := wf.NewSpawnGraph[jpJudge](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{Nodes: []wf.NodeSpec{{ID: "n1", Template: "seat", Input: jpSeatIn{Finding: "f1", Role: "ground"}}}}, nil
		})
		g.Template("seat", seat).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
		done := wf.NewTerminal[jpDone](d, wf.Success)
		partial := wf.NewTerminal[jpPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))
		return d, nil, before(crash, wf.JournalGraphExpanded,
			wftest.SubmitNode("n1", "jpSeatStep", jpSeatOut{Verdict: "ok"}),
		)
	})

	crashPoints[wf.JournalGraphNodeDropped] = simPoint(wf.JournalGraphNodeDropped, func(_ *testing.T, crash bool) (*wf.Def, []wftest.Option, []wftest.Step) {
		d := wf.New("crash-graph-dropped")
		seat := jpSeatChild()
		g := wf.NewSpawnGraph[jpJudge](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{
					{ID: "a", Template: "seat", Input: jpSeatIn{Finding: "a", Role: "root"}},
					{ID: "b", Template: "seat", Input: jpSeatIn{Finding: "b", Role: "child"}},
				},
				Edges: []wf.EdgeSpec{{After: "a", Node: "b"}},
			}, nil
		})
		g.Template("seat", seat).Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 2})
		done := wf.NewTerminal[jpDone](d, wf.Success)
		partial := wf.NewTerminal[jpPartial](d, wf.Partial)
		g.Join(wf.AllSettled(), g.To(done, "met"), g.To(partial, "partial"))
		return d, nil, after(crash, wf.JournalGraphNodeDropped,
			wftest.FailNode("a", "jpSeatStep", wf.FailBlocked, "upstream failed"),
		)
	})
}
