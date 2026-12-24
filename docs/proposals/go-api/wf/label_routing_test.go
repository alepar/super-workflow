package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type (
	lrtStepA   struct{}
	lrtStepB   struct{}
	lrtStepC   struct{}
	lrtSub     struct{}
	lrtGraph   struct{}
	lrtDone    struct{}
	lrtStopped struct{}

	lrtOut struct {
		OK bool `json:"ok"`
	}
)

func lastHandOutHarness(t *testing.T, recs []wf.JournalRecord) string {
	t.Helper()
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Kind != wf.JournalHandedOut {
			continue
		}
		var d wf.HandedOutData
		if err := json.Unmarshal(recs[i].Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Spawn != nil {
			return d.Spawn.Harness
		}
		return ""
	}
	t.Fatal("no handed_out record")
	return ""
}

func buildMultiLabelDef(name string) *wf.Def {
	sub := wf.New("research-sub").Labels("design")
	a := wf.NewAgent[lrtStepA, lrtOut](sub).Labels("research")
	b := wf.NewAgent[lrtStepB, lrtOut](sub).Labels("roast")
	subOK := wf.NewTerminal[lrtDone](sub, wf.Success)
	subStop := wf.NewTerminal[lrtStopped](sub, wf.Stopped)
	sub.OnFailure(wf.Blocked, subStop)
	a.Spec(wf.PromptText("research"), wf.Retry[lrtStepA](wf.Const(1), a.To(subStop, "stop")))
	a.Dispatch(wf.ModelTier(wf.TierStrong))
	a.Then(a.To(b, "to-roast"))
	b.Spec(wf.PromptText("roast"), wf.Retry[lrtStepB](wf.Const(1), b.To(subStop, "stop")))
	b.Dispatch(wf.ModelTier(wf.TierStandard))
	b.Then(b.To(subOK, "done"))
	wf.Yield(subOK, func(wf.Ctx) lrtOut { return lrtOut{OK: true} })
	wf.Yield(subStop, func(wf.Ctx) lrtOut { return lrtOut{} })

	root := wf.New(name)
	s := wf.NewSub[lrtSub](root, wf.Typed[string, lrtOut](sub), func(wf.Ctx) string { return "in" })
	done := wf.NewTerminal[lrtDone](root, wf.Success)
	stop := wf.NewTerminal[lrtStopped](root, wf.Stopped)
	s.Exits(
		wf.OnExit[lrtDone](s.To(done, "ok")),
		wf.OnExit[lrtStopped](s.To(stop, "stopped")),
	)
	return root
}

func TestLabelRoutingMultiLabelPrecedenceAndComposition(t *testing.T) {
	def := buildMultiLabelDef("lr-multi")

	// lrtSub/lrtStepA carries inherited "design" + own "research".
	t.Run("research_before_design", func(t *testing.T) {
		mm, rules, err := wf.ParseModelMapSpec("@research=sonnet,@design=opus")
		if err != nil {
			t.Fatal(err)
		}
		h := newHarnessOpts(t, def, nil, wf.EngineOptions{Harness: "claude", ModelMap: mm, LabelRules: rules})
		run := h.run(def, nil)
		e := h.e.(*wf.Engine)
		ins, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins)) != 1 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		if got := agentsOf(ins)[0].Dispatch.Model; got != "sonnet" {
			t.Fatalf("Dispatch.Model = %q, want sonnet (@research wins over @design)", got)
		}
	})

	t.Run("design_before_research_repeatable_flags", func(t *testing.T) {
		mm, rules, err := wf.ParseModelMapSpec("@design=opus", "@research=sonnet")
		if err != nil {
			t.Fatal(err)
		}
		h := newHarnessOpts(t, def, nil, wf.EngineOptions{Harness: "claude", ModelMap: mm, LabelRules: rules})
		run := h.run(def, nil)
		e := h.e.(*wf.Engine)
		ins, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins)) != 1 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		if got := agentsOf(ins)[0].Dispatch.Model; got != "opus" {
			t.Fatalf("Dispatch.Model = %q, want opus (@design wins over @research)", got)
		}
	})

	t.Run("per_dimension_independent_composition_and_agy_display_name", func(t *testing.T) {
		// lrtSub/lrtStepB carries ["design", "roast"]:
		// @design.effort=low sets effort on both lrtStepA and lrtStepB, while @roast=Gemini Carbon (High)
		// sets model on lrtStepB and @roast.effort=high loses to earlier @design.effort=low.
		mm, rules, err := wf.ParseModelMapSpec("@design.effort=low,@roast=Gemini Carbon (High),@roast.effort=high")
		if err != nil {
			t.Fatal(err)
		}
		h := newHarnessOpts(t, def, nil, wf.EngineOptions{Harness: "agy", ModelMap: mm, LabelRules: rules})
		run := h.run(def, nil)
		e := h.e.(*wf.Engine)

		insA, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "agy", Session: "agy-1"})
		if err != nil || len(agentsOf(insA)) != 1 {
			t.Fatalf("stepA HandOutAs = %+v, %v", insA, err)
		}
		uA := agentsOf(insA)[0]
		if uA.Dispatch.Model != "inherit" || uA.Dispatch.Effort != "low" {
			t.Fatalf("stepA Dispatch = %+v, want model=inherit effort=low", uA.Dispatch)
		}
		if _, err := e.PromptFetchAs(run, uA.Name, claimToken(t, uA), segChild("agy", "agy-1", "kid-a")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, uA.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}

		insB, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "agy", Session: "agy-1"})
		if err != nil || len(agentsOf(insB)) != 1 {
			t.Fatalf("stepB HandOutAs = %+v, %v", insB, err)
		}
		uB := agentsOf(insB)[0]
		if uB.Dispatch.Model != "Gemini Carbon (High)" || uB.Dispatch.Effort != "low" {
			t.Fatalf("stepB Dispatch = %+v, want model=%q effort=low", uB.Dispatch, "Gemini Carbon (High)")
		}
	})
}

func TestLabelRoutingCrossHarnessModelBarrier(t *testing.T) {
	def := buildMultiLabelDef("lr-barrier")

	cases := []struct {
		name        string
		spec        string
		wantHarness string
		wantModel   string
	}{
		{
			name:        "later_unqualified_label_does_not_leak_across_harness_switch",
			spec:        "@research.harness=codex,@design=opus",
			wantHarness: "codex",
			wantModel:   "gpt-6.2-astra",
		},
		{
			name:        "same_label_model_before_harness",
			spec:        "@research=gpt-6.2-sol,@research.harness=codex",
			wantHarness: "codex",
			wantModel:   "gpt-6.2-sol",
		},
		{
			name:        "same_label_model_after_harness",
			spec:        "@research.harness=codex,@research=gpt-6.2-sol",
			wantHarness: "codex",
			wantModel:   "gpt-6.2-sol",
		},
		{
			name:        "later_label_with_matching_target_harness_applies",
			spec:        "@research.harness=codex,@design.harness=codex,@design=gpt-6.2-sol",
			wantHarness: "codex",
			wantModel:   "gpt-6.2-sol",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mm, rules, err := wf.ParseModelMapSpec(tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			h := newHarnessOpts(t, def, nil, wf.EngineOptions{
				Harness:    "claude",
				ModelMap:   mm,
				LabelRules: rules,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
			})
			run := h.run(def, nil)
			e := h.e.(*wf.Engine)
			ins, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
			if err != nil || len(agentsOf(ins)) != 1 {
				t.Fatalf("HandOutAs = %+v, %v", ins, err)
			}
			u := agentsOf(ins)[0]
			if gotH := lastHandOutHarness(t, h.records(run)); gotH != tc.wantHarness {
				t.Fatalf("HandOutSpawn.Harness = %q, want %q", gotH, tc.wantHarness)
			}
			if u.Dispatch.Model != tc.wantModel {
				t.Fatalf("Dispatch.Model = %q, want %q", u.Dispatch.Model, tc.wantModel)
			}
		})
	}
}

func TestLabelRoutingStaticOnFamilyPrimaryHarnessGuard(t *testing.T) {
	// Models super-plan's DesignRoast subgraph: shared label "roast-design" covers a
	// primary-harness reviewer and a static OnFamily(FamilyOther) peer reviewer.
	d := wf.New("lr-roast-family").Labels("roast-design")
	primary := wf.NewAgent[lrtStepA, lrtOut](d)
	peer := wf.NewAgent[lrtStepB, lrtOut](d)
	done := wf.NewTerminal[lrtDone](d, wf.Success)
	stop := wf.NewTerminal[lrtStopped](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)

	primary.Spec(wf.PromptText("primary roast"), wf.Retry[lrtStepA](wf.Const(1), primary.To(stop, "stop")))
	primary.Dispatch(wf.ModelTier(wf.TierStrong))
	primary.Then(primary.To(peer, "to-peer"))

	peer.Spec(wf.PromptText("peer roast"), wf.Retry[lrtStepB](wf.Const(1), peer.To(stop, "stop")))
	peer.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyOther))
	peer.Then(peer.To(done, "done"))

	mm, rules, err := wf.ParseModelMapSpec("@roast-design=sonnet")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Harness:    "claude",
		ModelMap:   mm,
		LabelRules: rules,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
	})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)

	// Unit 1 (primary claude): @roast-design=sonnet applies.
	ins1, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
	if err != nil || len(agentsOf(ins1)) != 1 {
		t.Fatalf("primary HandOutAs = %+v, %v", ins1, err)
	}
	u1 := agentsOf(ins1)[0]
	if gotH := lastHandOutHarness(t, h.records(run)); gotH != "" || u1.Dispatch.Model != "sonnet" {
		t.Fatalf("primary unit = harness %q model %q, want native claude model sonnet", gotH, u1.Dispatch.Model)
	}
	if _, err := e.PromptFetchAs(run, u1.Name, claimToken(t, u1), segChild("claude", "cl-1", "kid-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, u1.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
		t.Fatal(err)
	}

	// Unit 2 (peer OnFamily(FamilyOther) -> codex): unqualified @roast-design=sonnet does NOT cross onto codex.
	ins2, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
	if err != nil || len(agentsOf(ins2)) != 1 {
		t.Fatalf("peer HandOutAs = %+v, %v", ins2, err)
	}
	u2 := agentsOf(ins2)[0]
	if gotH := lastHandOutHarness(t, h.records(run)); gotH != "codex" || u2.Dispatch.Model != "gpt-6.2-astra" {
		t.Fatalf("peer unit = harness %q model %q, want codex model gpt-6.2-astra", gotH, u2.Dispatch.Model)
	}
}

func TestLabelRoutingDispatchPrecedenceAndEscalation(t *testing.T) {
	t.Run("overrides_nodespec_static_dispatch_tier_map_and_untiered_states", func(t *testing.T) {
		worker := wf.New("sg-worker")
		wa := wf.NewAgent[lrtStepA, lrtOut](worker).Labels("worker")
		wOK := wf.NewTerminal[lrtDone](worker, wf.Success)
		wStop := wf.NewTerminal[lrtStopped](worker, wf.Stopped)
		worker.OnFailure(wf.Blocked, wStop)
		wa.Spec(wf.PromptText("worker"), wf.Retry[lrtStepA](wf.Const(1), wa.To(wStop, "stop")))
		wa.Dispatch(wf.Model("haiku"), wf.Effort("max"), wf.OnFamily(wf.FamilyNamed("claude")))
		wa.Then(wa.To(wOK, "done"))
		wf.Yield(wOK, func(wf.Ctx) lrtOut { return lrtOut{OK: true} })
		wf.Yield(wStop, func(wf.Ctx) lrtOut { return lrtOut{} })

		d := wf.New("lr-precedence")
		g := wf.NewSpawnGraph[lrtGraph](d, func(wf.Ctx) (wf.GraphSpec, error) {
			return wf.GraphSpec{
				Nodes: []wf.NodeSpec{{
					ID:       "n1",
					Template: "w",
					Input:    "x",
					Model:    "sonnet",
					Tier:     wf.TierLight,
					Effort:   "low",
					Family:   wf.FamilyNamed("claude"),
				}},
			}, nil
		})
		g.Template("w", wf.Typed[string, lrtOut](worker).Def())
		g.Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 2})

		untiered := wf.NewAgent[lrtStepB, lrtOut](d).Labels("plain")
		clearEff := wf.NewAgent[lrtStepC, lrtOut](d).Labels("clear")
		done := wf.NewTerminal[lrtDone](d, wf.Success)
		stop := wf.NewTerminal[lrtStopped](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)

		g.Join(wf.AllSettled(), g.To(untiered, "to-plain"), g.To(stop, "partial"))

		// Untiered agent state (no ModelTier, no Model).
		untiered.Spec(wf.PromptText("untiered"), wf.Retry[lrtStepB](wf.Const(1), untiered.To(stop, "stop")))
		untiered.Then(untiered.To(clearEff, "to-clear"))

		// Agent state with static wf.Effort("high") cleared by @clear.effort=harness default.
		clearEff.Spec(wf.PromptText("clear effort"), wf.Retry[lrtStepC](wf.Const(1), clearEff.To(stop, "stop")))
		clearEff.Dispatch(wf.ModelTier(wf.TierStrong), wf.Effort("high"))
		clearEff.Then(clearEff.To(done, "done"))

		mm, rules, err := wf.ParseModelMapSpec(
			"all=haiku,all.effort=max",
			"@worker.harness=codex,@worker=gpt-6.2-sol,@worker.effort=medium",
			"@plain=sonnet,@plain.effort=low",
			"@clear.effort=harness default",
		)
		if err != nil {
			t.Fatal(err)
		}
		h := newHarnessOpts(t, d, nil, wf.EngineOptions{
			Harness:    "claude",
			ModelMap:   mm,
			LabelRules: rules,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
		})
		run := h.run(d, nil)
		e := h.e.(*wf.Engine)

		// 1. SpawnGraph NodeSpec + static Agent.Dispatch are both overridden by @worker.* rules.
		ins1, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins1)) != 1 {
			t.Fatalf("graph node HandOutAs = %+v, %v", ins1, err)
		}
		u1 := agentsOf(ins1)[0]
		if gotH := lastHandOutHarness(t, h.records(run)); gotH != "codex" || u1.Dispatch.Model != "gpt-6.2-sol" || u1.Dispatch.Effort != "medium" {
			t.Fatalf("graph unit = harness=%q dispatch=%+v, want codex / gpt-6.2-sol / medium", gotH, u1.Dispatch)
		}
		if _, err := e.PromptFetchAs(run, u1.Name, claimToken(t, u1), segChild("codex", "cl-1", "kid-1")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, u1.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}

		// 2. Untiered state is matched by @plain=sonnet,@plain.effort=low (whereas all=haiku does not touch untiered states).
		ins2, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins2)) != 1 {
			t.Fatalf("untiered HandOutAs = %+v, %v", ins2, err)
		}
		u2 := agentsOf(ins2)[0]
		if u2.Dispatch.Model != "sonnet" || u2.Dispatch.Effort != "low" {
			t.Fatalf("untiered Dispatch = %+v, want model=sonnet effort=low", u2.Dispatch)
		}
		if _, err := e.PromptFetchAs(run, u2.Name, claimToken(t, u2), segChild("claude", "cl-1", "kid-2")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, u2.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}

		// 3. @clear.effort=harness default clears static wf.Effort("high") and all.effort=max to "".
		ins3, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins3)) != 1 {
			t.Fatalf("clearEffort HandOutAs = %+v, %v", ins3, err)
		}
		u3 := agentsOf(ins3)[0]
		if u3.Dispatch.Model != "haiku" || u3.Dispatch.Effort != "" {
			t.Fatalf("clearEffort Dispatch = %+v, want model=haiku effort=\"\"", u3.Dispatch)
		}
	})

	t.Run("retry_escalation_from_label_effort_base", func(t *testing.T) {
		for _, noEsc := range []bool{false, true} {
			name := "escalates"
			if noEsc {
				name = "pinned_when_disabled"
			}
			t.Run(name, func(t *testing.T) {
				d := wf.New("lr-esc-" + name)
				a := wf.NewAgent[lrtStepA, lrtOut](d).Labels("focus")
				done := wf.NewTerminal[lrtDone](d, wf.Success)
				stop := wf.NewTerminal[lrtStopped](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				a.Spec(
					wf.PromptText("try"),
					wf.Retry[lrtStepA](wf.Const(2), a.To(stop, "exhausted")),
					wf.Checkf[lrtOut]("ok", func(o lrtOut, _ wf.Ctx) error {
						if !o.OK {
							return errors.New("not ok")
						}
						return nil
					}),
				)
				a.Dispatch(wf.ModelTier(wf.TierStrong), wf.Effort("high"))
				a.Then(a.To(done, "ok"))

				_, rules, err := wf.ParseModelMapSpec("@focus.effort=low")
				if err != nil {
					t.Fatal(err)
				}
				h := newHarnessOpts(t, d, nil, wf.EngineOptions{
					Harness:           "claude",
					LabelRules:        rules,
					NoEscalateRetries: noEsc,
				})
				run := h.run(d, nil)
				e := h.e.(*wf.Engine)

				ins1, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
				if err != nil || len(agentsOf(ins1)) != 1 {
					t.Fatalf("attempt 1 HandOutAs = %+v, %v", ins1, err)
				}
				u1 := agentsOf(ins1)[0]
				if u1.Dispatch.Effort != "low" {
					t.Fatalf("attempt 1 effort = %q, want low", u1.Dispatch.Effort)
				}
				if _, err := e.PromptFetchAs(run, u1.Name, claimToken(t, u1), segChild("claude", "cl-1", "kid-1")); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Done(run, u1.Name, wf.Submission{Output: json.RawMessage(`{"ok":false}`)}); err != nil {
					t.Fatal(err)
				}

				ins2, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
				if err != nil || len(agentsOf(ins2)) != 1 {
					t.Fatalf("attempt 2 HandOutAs = %+v, %v", ins2, err)
				}
				want2 := "medium"
				if noEsc {
					want2 = "low"
				}
				if got2 := agentsOf(ins2)[0].Dispatch.Effort; got2 != want2 {
					t.Fatalf("attempt 2 effort = %q, want %q", got2, want2)
				}
			})
		}
	})
}

func TestLabelRoutingLifecycleJournalAndReplay(t *testing.T) {
	def := buildMultiLabelDef("lr-lifecycle")

	// 1. Legacy journal records without LabelRules fold cleanly.
	t.Run("legacy_journal_without_label_rules", func(t *testing.T) {
		h := newHarnessOpts(t, def, nil, wf.EngineOptions{})
		unlock, err := h.j.Lock("legacy-lr")
		if err != nil {
			t.Fatal(err)
		}
		rawStarted := json.RawMessage(`{"Def":"lr-lifecycle","Harness":"claude","Models":{"strong":"opus","standard":"sonnet"}}`)
		rawBind, _ := json.Marshal(wf.CoordinatorData{Harness: "claude", Session: "cl-legacy", SegmentStart: 1})
		for _, r := range []wf.JournalRecord{
			{Kind: wf.JournalRunStarted, Run: "legacy-lr", Seq: 1, DefHash: def.Hash(), At: h.now, Data: rawStarted},
			{Kind: wf.JournalCoordinator, Run: "legacy-lr", Seq: 2, DefHash: def.Hash(), At: h.now, Data: rawBind},
		} {
			if err := h.j.Append(r); err != nil {
				t.Fatal(err)
			}
		}
		unlock()
		st, err := h.e.(*wf.Engine).Status("legacy-lr")
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Segments) != 1 || len(st.Segments[0].LabelRules) != 0 {
			t.Fatalf("legacy Status.Segments = %+v", st.Segments)
		}
	})

	// 2. Boundary-only label rules (ModelMap == nil, len(LabelRules) > 0), stop -> resume order flip,
	//    live attach order sensitivity, replay, and --continue inheritance.
	t.Run("resume_replay_continue_and_attach_order_sensitivity", func(t *testing.T) {
		for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "HERMES_SESSION_ID"} {
			t.Setenv(k, "")
		}
		state := filepath.Join(t.TempDir(), "state")
		ws := t.TempDir()

		// Start via CLI with repeatable --model-map flags (only @label rules, zero tier keys).
		code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-lr",
			"--harness", "claude", "--model-map", "@research=sonnet", "--model-map", "@design=opus")
		if code != 0 {
			t.Fatalf("run create failed (%d): %s", code, er)
		}

		// Live attach with identical rule order succeeds; swapped rule order is refused.
		if code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-lr",
			"--harness", "claude", "--model-map", "@research=sonnet,@design=opus"); code != 0 {
			t.Fatalf("attach with matching order failed (%d): %s", code, er)
		}
		if code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-lr",
			"--harness", "claude", "--model-map", "@design=opus,@research=sonnet"); code != 2 || !strings.Contains(er, "already running with --model-map") {
			t.Fatalf("attach with swapped rule order = (%d, %q), want exit 2 refusal", code, er)
		}

		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:      []*wf.Def{def},
			StateRoot: state,
			Workspace: ws,
			Snapshots: true,
			RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)

		wantRules1 := []wf.LabelRule{
			{Label: "research", Attr: wf.LabelRuleModel, Value: "sonnet"},
			{Label: "design", Attr: wf.LabelRuleModel, Value: "opus"},
		}
		st1, err := e.Status("r-lr")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(st1.Models.LabelRules, wantRules1) || st1.Models.From != "start" {
			t.Fatalf("initial status models = %+v", st1.Models)
		}
		// Bind segment 1 via HandOutAs and verify SegmentView carries ModelsFromMap and LabelRules.
		if _, err := e.HandOutAs("r-lr", 1, wf.Coordinator{Harness: "claude", Session: "cl-1"}); err != nil {
			t.Fatal(err)
		}
		st1Bound, err := e.Status("r-lr")
		if err != nil {
			t.Fatal(err)
		}
		if st1Bound.Segments[0].ModelsFrom != "start" || !reflect.DeepEqual(st1Bound.Segments[0].LabelRules, wantRules1) {
			t.Fatalf("bound segment 0 = %+v", st1Bound.Segments[0])
		}

		// Stop and resume with reversed label rule order (@design=opus before @research=sonnet).
		mustSingle(t, def, "wf", "stop", "--state-dir", state, "--reason", "flip-priority")
		if code, _, er := singleCLI(def, "wf", "resume", "--state-dir", state, "--operator", "op", "--reason", "flip",
			"--model-map", "@design=opus,@research=sonnet"); code != 0 {
			t.Fatalf("resume failed (%d): %s", code, er)
		}

		ins, err := e.HandOutAs("r-lr", 1, wf.Coordinator{Harness: "claude", Session: "cl-2"})
		if err != nil || len(agentsOf(ins)) != 1 {
			t.Fatalf("HandOutAs after resume = %+v, %v", ins, err)
		}
		uA := agentsOf(ins)[0]
		if uA.Dispatch.Model != "opus" {
			t.Fatalf("after priority flip, Dispatch.Model = %q, want opus", uA.Dispatch.Model)
		}
		st2Bound, err := e.Status("r-lr")
		if err != nil {
			t.Fatal(err)
		}
		if len(st2Bound.Segments) < 2 || st2Bound.Segments[1].ModelsFrom != wf.ModelsFromMap {
			t.Fatalf("resumed segment 1 = %+v, want ModelsFromMap", st2Bound.Segments)
		}

		// Replay verifies deterministic fold across RunStarted + Resumed LabelRules.
		recs, err := wf.ReadJournal(state, "r-lr")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wf.Replay(recs, def, filepath.Join(state, "runs", "r-lr")); err != nil {
			t.Fatalf("Replay failed: %v", err)
		}

		// Complete both steps so we can test --continue inheritance.
		if _, err := e.PromptFetchAs("r-lr", uA.Name, claimToken(t, uA), segChild("claude", "cl-2", "kid-a")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done("r-lr", uA.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}
		insB, err := e.HandOutAs("r-lr", 1, wf.Coordinator{Harness: "claude", Session: "cl-2"})
		if err != nil || len(agentsOf(insB)) != 1 {
			t.Fatalf("stepB HandOutAs = %+v, %v", insB, err)
		}
		uB := agentsOf(insB)[0]
		if _, err := e.PromptFetchAs("r-lr", uB.Name, claimToken(t, uB), segChild("claude", "cl-2", "kid-b")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done("r-lr", uB.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Settle the parent Sub -> root terminal transition so r-lr is Ended.
		endIns, err := e.HandOutAs("r-lr", 1, wf.Coordinator{Harness: "claude", Session: "cl-2"})
		if err != nil || len(endIns) != 1 || endIns[0].Kind != wf.InstructionEnded {
			t.Fatalf("final HandOutAs = %+v, %v; want InstructionEnded", endIns, err)
		}

		// --continue successor run without --model-map inherits the active segment's LabelRules in order.
		keyedDef := buildMultiLabelDef("lr-lifecycle-keyed")
		keyedDef.RunKey(keyedDef.Param("topic"))
		kState, kWs := filepath.Join(t.TempDir(), "kstate"), t.TempDir()
		_, firstOut, er := singleCLI(keyedDef, "run", "--state-dir", kState, "--workspace", kWs,
			"--param", "topic=t1", "--harness", "claude", "--model-map", "@design=opus,@research=sonnet")
		if er == "" {
			t.Fatal("expected bootstrap output")
		}
		firstID := wf.RunID(strings.TrimSpace(firstOut))
		ke := wf.NewEngine(wf.FileJournal(kState), wf.NewAdapters(), wf.EngineOptions{
			Defs:      []*wf.Def{keyedDef},
			StateRoot: kState,
			Workspace: kWs,
			RunDir:    func(r wf.RunID) string { return filepath.Join(kState, "runs", string(r)) },
		}).(*wf.Engine)
		for range 2 {
			kins, err := ke.HandOutAs(firstID, 1, wf.Coordinator{Harness: "claude", Session: "kcl"})
			if err != nil || len(agentsOf(kins)) != 1 {
				t.Fatalf("keyed HandOutAs = %+v, %v", kins, err)
			}
			ku := agentsOf(kins)[0]
			if _, err := ke.PromptFetchAs(firstID, ku.Name, claimToken(t, ku), segChild("claude", "kcl", "kkid")); err != nil {
				t.Fatal(err)
			}
			if _, err := ke.Done(firstID, ku.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := ke.HandOutAs(firstID, 1, wf.Coordinator{Harness: "claude", Session: "kcl"}); err != nil {
			t.Fatal(err)
		}

		wantRules2 := []wf.LabelRule{
			{Label: "design", Attr: wf.LabelRuleModel, Value: "opus"},
			{Label: "research", Attr: wf.LabelRuleModel, Value: "sonnet"},
		}
		codeNext, nextOut, er := singleCLI(keyedDef, "run", "--state-dir", kState, "--workspace", kWs,
			"--param", "topic=t1", "--continue", string(firstID), "--harness", "claude")
		if codeNext != 0 {
			t.Fatalf("run --continue failed (%d): %s", codeNext, er)
		}
		nextRun := wf.RunID(strings.TrimSpace(nextOut))
		if nextRun != firstID+".2" {
			t.Fatalf("successor run ID = %q, want %s.2", nextRun, firstID)
		}
		stNext, err := ke.Status(nextRun)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stNext.Models.LabelRules, wantRules2) {
			t.Fatalf("successor LabelRules = %+v, want %+v", stNext.Models.LabelRules, wantRules2)
		}
	})

	// 3. Rewind fork identity distinguishes swapped @label rule order.
	t.Run("rewind_fork_id_distinguishes_rule_order", func(t *testing.T) {
		ld := wf.New("lr-died-def").Labels("design")
		la := wf.NewAgent[lrtStepA, lrtOut](ld).Labels("research")
		lOK := wf.NewTerminal[lrtDone](ld, wf.Success)
		lStop := wf.NewTerminal[lrtStopped](ld, wf.Stopped)
		ld.OnFailure(wf.Blocked, lStop)
		la.Spec(
			wf.PromptText("work"),
			wf.Retry[lrtStepA](wf.Const(1), la.To(lStop, "exhausted")),
		)
		toOK, toDied := la.To(lOK, "ok"), la.To(lStop, "died")
		la.Route(func(o lrtOut, _ wf.Ctx) wf.Edge[lrtStepA] {
			if !o.OK {
				return toDied
			}
			return toOK
		}, toOK, toDied)

		lh := newHarnessOpts(t, ld, nil, wf.EngineOptions{Harness: "claude"})
		lrun := lh.run(ld, nil)
		le := lh.e.(*wf.Engine)
		ins, err := le.HandOutAs(lrun, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins)) != 1 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		u := agentsOf(ins)[0]
		if _, err := le.PromptFetchAs(lrun, u.Name, claimToken(t, u), segChild("claude", "cl-1", "kid")); err != nil {
			t.Fatal(err)
		}
		if _, err := le.Done(lrun, u.Name, wf.Submission{Output: json.RawMessage(`{"ok":false}`)}); err != nil {
			t.Fatal(err)
		}

		_, rulesA, _ := wf.ParseModelMapSpec("@research=sonnet,@design=opus")
		_, rulesB, _ := wf.ParseModelMapSpec("@design=opus,@research=sonnet")
		beA := wf.NewEngine(lh.j, lh.reg, wf.EngineOptions{Defs: []*wf.Def{ld}, Clock: func() time.Time { return lh.now }, BoundaryLabelRules: rulesA}).(*wf.Engine)
		beB := wf.NewEngine(lh.j, lh.reg, wf.EngineOptions{Defs: []*wf.Def{ld}, Clock: func() time.Time { return lh.now }, BoundaryLabelRules: rulesB}).(*wf.Engine)

		repA, err := beA.Rewind(lrun, "died")
		if err != nil {
			t.Fatalf("Rewind A: %v", err)
		}
		repB, err := beB.Rewind(lrun, "died")
		if err != nil {
			t.Fatalf("Rewind B: %v", err)
		}
		if repA.Run == repB.Run {
			t.Fatalf("swapped label rule order collided on rewind run ID %q", repA.Run)
		}
	})
}

func TestLabelRoutingValidationAndRefusals(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "HERMES_SESSION_ID"} {
		t.Setenv(k, "")
	}
	labeledDef := buildMultiLabelDef("lr-val")
	unlabeledDef := tierDef("lr-unlabeled", wf.ModelTier(wf.TierStrong))

	t.Run("unknown_label_at_run_resume_rewind_and_fanout", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		ws := t.TempDir()

		// 1. Definition with labels lists valid @ labels.
		code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-bad",
			"--harness", "claude", "--model-map", "@typo=opus")
		if code != 2 || !strings.Contains(er, `unknown label "@typo"`) || !strings.Contains(er, "@design, @research, @roast") {
			t.Fatalf("run unknown label = (%d, %q)", code, er)
		}

		// 2. Definition with zero agent labels says so explicitly.
		code, _, er = singleCLI(unlabeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-nolbl",
			"--harness", "claude", "--model-map", "@anything=opus")
		if code != 2 || !strings.Contains(er, "declares no agent labels") {
			t.Fatalf("run unlabeled def = (%d, %q)", code, er)
		}

		// 3. Start a valid run, stop it, and check resume / dev rewind / dev fanout.
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-ok",
			"--harness", "claude"); code != 0 {
			t.Fatalf("run ok = (%d, %s)", code, er)
		}
		mustSingle(t, labeledDef, "wf", "stop", "--state-dir", state, "--reason", "check")

		if code, _, er := singleCLI(labeledDef, "wf", "resume", "--state-dir", state, "--operator", "op", "--reason", "r",
			"--model-map", "@typo=opus"); code != 2 || !strings.Contains(er, `unknown label "@typo"`) {
			t.Fatalf("resume unknown label = (%d, %q)", code, er)
		}
		multiCfg := wf.MainConfig{Defs: []wf.Registration{{Def: labeledDef}}}
		if code, _, er := cliCall(multiCfg, "dev", "rewind", "r-ok", "--to", "died", "--state-dir", state,
			"--model-map", "@typo=opus"); code != 2 || !strings.Contains(er, `unknown label "@typo"`) {
			t.Fatalf("rewind unknown label = (%d, %q)", code, er)
		}
		if code, _, er := cliCall(multiCfg, "dev", "fanout", "r-ok", "--state-dir", state,
			"--out", t.TempDir(), "--coordinator-cmd", `["true"]`, "--model-map", "@typo=opus"); code != 2 || !strings.Contains(er, `unknown label "@typo"`) {
			t.Fatalf("fanout unknown label = (%d, %q)", code, er)
		}
	})

	t.Run("invalid_effort_and_unknown_harness", func(t *testing.T) {
		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-eff", "--harness", "claude",
			"--model-map", "@design.effort=turbo"); code != 2 || !strings.Contains(er, "effort \"turbo\" is not one of") || !strings.Contains(er, "harness default") {
			t.Fatalf("bad effort = (%d, %q)", code, er)
		}
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-h", "--harness", "claude",
			"--model-map", "@design.harness=bogus"); code != 2 || !strings.Contains(er, `unknown harness "bogus"`) {
			t.Fatalf("bad harness = (%d, %q)", code, er)
		}
	})

	t.Run("non_headless_pi_target_harness_checks", func(t *testing.T) {
		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()

		// Headless claude refuses @design.harness=pi.
		_, rules, _ := wf.ParseModelMapSpec("@design.harness=pi")
		eHL := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:       []*wf.Def{labeledDef},
			StateRoot:  state,
			Workspace:  ws,
			Headless:   &wf.HeadlessConfig{All: "claude"},
			LabelRules: rules,
		})
		if _, err := eHL.Run(labeledDef, nil, nil); err == nil || !strings.Contains(err.Error(), "bad --model-map") || !strings.Contains(err.Error(), "harness pi has no headless launch") {
			t.Fatalf("headless claude -> pi = %v, want headless refusal", err)
		}

		// Interactive claude coordinator refuses @design.harness=pi.
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-cl-pi",
			"--harness", "claude", "--model-map", "@design.harness=pi"); code != 2 || !strings.Contains(er, "harness pi has no headless launch for claude coordinator") {
			t.Fatalf("interactive claude -> pi = (%d, %q)", code, er)
		}

		// Interactive pi coordinator accepts @design.harness=pi (native self-harness dispatch).
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-pi-pi",
			"--harness", "pi", "--model-map", "@design.harness=pi"); code != 0 {
			t.Fatalf("interactive pi -> pi failed (%d): %s", code, er)
		}
	})

	t.Run("agy_interactive_vs_headless_model_validation", func(t *testing.T) {
		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()

		// Interactive agy accepts both tier alias "flash" and display name "Gemini Neon (High)", and refuses headless slug.
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-agy-1",
			"--harness", "agy", "--model-map", "@research=flash,@roast=Gemini Neon (High)"); code != 0 {
			t.Fatalf("interactive agy valid models failed (%d): %s", code, er)
		}
		if code, _, er := singleCLI(labeledDef, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-agy-bad",
			"--harness", "agy", "--model-map", "@research=gemini-3.8-flash-high"); code != 2 || !strings.Contains(er, "inherit, flash_lite, flash, pro") {
			t.Fatalf("interactive agy headless slug = (%d, %q)", code, er)
		}

		// Headless agy refuses interactive tier alias "flash" and display name "Gemini Neon (High)", and accepts canonical slug.
		for _, bad := range []string{"@research=flash", "@research=Gemini Neon (High)"} {
			_, rules, err := wf.ParseModelMapSpec(bad)
			if err != nil {
				t.Fatal(err)
			}
			e := wf.NewEngine(wf.FileJournal(t.TempDir()), wf.NewAdapters(), wf.EngineOptions{
				Defs:       []*wf.Def{labeledDef},
				Headless:   &wf.HeadlessConfig{All: "agy"},
				LabelRules: rules,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
			})
			if _, err := e.Run(labeledDef, nil, nil); err == nil || !strings.Contains(err.Error(), "bad --model-map") {
				t.Fatalf("headless agy unexpectedly accepted %q: %v", bad, err)
			}
		}

		_, okRules, _ := wf.ParseModelMapSpec("@research=gemini-3.8-flash-high")
		eOK := wf.NewEngine(wf.FileJournal(t.TempDir()), wf.NewAdapters(), wf.EngineOptions{
			Defs:       []*wf.Def{labeledDef},
			Headless:   &wf.HeadlessConfig{All: "agy"},
			LabelRules: okRules,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
		})
		if _, err := eOK.Run(labeledDef, nil, nil); err != nil {
			t.Fatalf("headless agy canonical slug failed: %v", err)
		}
	})

	t.Run("direct_go_model_map_rejects_at_keys", func(t *testing.T) {
		e := wf.NewEngine(wf.FileJournal(t.TempDir()), wf.NewAdapters(), wf.EngineOptions{
			Defs:     []*wf.Def{labeledDef},
			Harness:  "claude",
			ModelMap: map[string]string{"@design": "opus"},
		})
		if _, err := e.Run(labeledDef, nil, nil); err == nil || !strings.Contains(err.Error(), "use LabelRules / ParseModelMapSpec") {
			t.Fatalf("direct ModelMap[@design] = %v, want bad --model-map error", err)
		}
	})
}

func TestLabelRoutingCrossHarnessDispatchAndTemplates(t *testing.T) {
	assets := t.TempDir()
	const tmpl = `UNIT={{ITEM}}
CLASS={{MODEL_CLASS}}
{{#match @model}}
{{#when claude}}
FAMILY=CLAUDE
{{#when gpt}}
FAMILY=GPT
{{#when gemini}}
FAMILY=GEMINI
{{#otherwise}}
FAMILY=OTHER
{{/match}}
{{#match @class}}
{{#when light}}
TCLASS=LIGHT
{{#when standard}}
TCLASS=STANDARD
{{#when strong}}
TCLASS=STRONG
{{#when top}}
TCLASS=TOP
{{#otherwise}}
TCLASS=OTHER
{{/match}}
`
	if err := os.WriteFile(filepath.Join(assets, "work.tmpl.md"), []byte(tmpl), 0o600); err != nil {
		t.Fatal(err)
	}

	buildTwoStep := func(name string) *wf.Def {
		d := wf.New(name)
		d.Assets(assets)
		s1 := wf.NewAgent[lrtStepA, lrtOut](d).Labels("design")
		s2 := wf.NewAgent[lrtStepB, lrtOut](d).Labels("code")
		done := wf.NewTerminal[lrtDone](d, wf.Success)
		stop := wf.NewTerminal[lrtStopped](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		s1.Spec(
			wf.PromptTemplate("{assets}/work.tmpl.md", wf.ModelClass(), wf.Label("ITEM", wf.Bound("ITEM", "design-step"))),
			wf.Retry[lrtStepA](wf.Const(1), s1.To(stop, "stop")),
		)
		s1.Dispatch(wf.ModelTier(wf.TierStrong))
		s1.Then(s1.To(s2, "to-code"))

		s2.Spec(
			wf.PromptTemplate("{assets}/work.tmpl.md", wf.ModelClass(), wf.Label("ITEM", wf.Bound("ITEM", "code-step"))),
			wf.Retry[lrtStepB](wf.Const(1), s2.To(stop, "stop")),
		)
		s2.Dispatch(wf.ModelTier(wf.TierStrong))
		s2.Then(s2.To(done, "done"))
		return d
	}

	t.Run("interactive_claude_coordinator_preflights_and_spawns_codex_child", func(t *testing.T) {
		def := buildTwoStep("lr-interactive-xh")
		mm, rules, err := wf.ParseModelMapSpec("@design=opus,@code.harness=codex,@code=gpt-6.2-sol")
		if err != nil {
			t.Fatal(err)
		}
		var checkedHarnesses []string
		state, ws := t.TempDir(), t.TempDir()
		j := wf.FileJournal(state)
		e := wf.NewEngine(j, wf.NewAdapters(), wf.EngineOptions{
			Defs:       []*wf.Def{def},
			StateRoot:  state,
			Workspace:  ws,
			Binary:     "workflow",
			Harness:    "claude",
			ModelMap:   mm,
			LabelRules: rules,
			HeadlessCheck: func(target, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				checkedHarnesses = append(checkedHarnesses, target)
				return wf.HarnessCheckedData{Harness: target, Available: true}
			},
		}).(*wf.Engine)

		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		st, err := e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := st.Models.Children["codex"]; !ok {
			t.Fatalf("Status.Models.Children = %+v, want codex child table populated", st.Models.Children)
		}

		// Step 1 (@design) binds the segment (triggering checkChildHarnesses for codex!) and hands out native claude.
		ins1, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins1)) != 1 {
			t.Fatalf("step 1 HandOutAs = %+v, %v", ins1, err)
		}
		if !slices.Contains(checkedHarnesses, "codex") {
			t.Fatalf("checkedHarnesses = %v, want codex preflighted on segment bind", checkedHarnesses)
		}
		u1 := agentsOf(ins1)[0]
		recs1, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		if gotH := lastHandOutHarness(t, recs1); gotH != "" || u1.Dispatch.Model != "opus" || u1.Spawn != "" {
			t.Fatalf("step 1 = harness=%q model=%q spawn=%q", gotH, u1.Dispatch.Model, u1.Spawn)
		}
		pf1, err := e.PromptFetchAs(run, u1.Name, claimToken(t, u1), segChild("claude", "cl-1", "kid-1"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pf1.Prompt, "CLASS=`frontier`") || !strings.Contains(pf1.Prompt, "FAMILY=CLAUDE") {
			t.Fatalf("step 1 prompt missing claude/frontier classification:\n%s", pf1.Prompt)
		}
		if _, err := e.Done(run, u1.Name, wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Step 2 (@code) routes cross-harness via workflow spawn --claim ... onto codex with gpt-6.2-sol.
		ins2, err := e.HandOutAs(run, 1, wf.Coordinator{Harness: "claude", Session: "cl-1"})
		if err != nil || len(agentsOf(ins2)) != 1 {
			t.Fatalf("step 2 HandOutAs = %+v, %v", ins2, err)
		}
		u2 := agentsOf(ins2)[0]
		recs2, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		if gotH := lastHandOutHarness(t, recs2); gotH != "codex" || u2.Dispatch.Model != "gpt-6.2-sol" || !strings.Contains(u2.Spawn, "workflow spawn ") || !strings.Contains(u2.Spawn, " --claim ") {
			t.Fatalf("step 2 = harness=%q model=%q spawn=%q, want codex spawn --claim", gotH, u2.Dispatch.Model, u2.Spawn)
		}
		pf2, err := e.PromptFetchAs(run, u2.Name, claimToken(t, u2), segChild("codex", "cl-1", "kid-2"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(pf2.Prompt, "CLASS=`standard`") || !strings.Contains(pf2.Prompt, "FAMILY=GPT") {
			t.Fatalf("step 2 prompt missing gpt/standard classification:\n%s", pf2.Prompt)
		}
	})

	t.Run("headless_cross_harness_dispatch_launches_claude_then_codex", func(t *testing.T) {
		def := buildTwoStep("lr-headless-xh")
		mm, rules, err := wf.ParseModelMapSpec("@design=opus,@code.harness=codex,@code=gpt-6.2-sol")
		if err != nil {
			t.Fatal(err)
		}
		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx int, _ int, argv []string, out string) {
			if idx == 1 {
				sid := argAfter(argv, "--session-id")
				_ = os.WriteFile(out, []byte(claudeAgentTurnStream(sid, "claude-opus-4-6", 200, 0, 0, 20)), 0o600)
			} else {
				_ = os.WriteFile(out, []byte(codexTurnStream("thread-code-1", 200, 0, 20)), 0o600)
			}
		}

		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-hl-xh",
			StateRoot:       state,
			Workspace:       ws,
			Headless:        &wf.HeadlessConfig{All: "claude"},
			ModelMap:        mm,
			LabelRules:      rules,
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)

		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "hl-1"},
			Environ:     []string{"PATH=" + bin, "CODEX_HOME=" + t.TempDir()},
			SingleShot:  true,
			Out:         &bytes.Buffer{},
		}

		// Launch 1: @design on claude with --model opus.
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("step 1 Drive = %v, %v", st, err)
		}
		if filepath.Base(proc.argvs[0][0]) != "claude" || argAfter(proc.argvs[0], "--model") != "opus" {
			t.Fatalf("step 1 argv = %q, want claude --model opus", proc.argvs[0])
		}
		if !strings.Contains(proc.stdins[0], "CLASS=`frontier`") || !strings.Contains(proc.stdins[0], "FAMILY=CLAUDE") {
			t.Fatalf("step 1 stdin:\n%s", proc.stdins[0])
		}
		if _, err := e.Done(run, "lrtStepA#1", wf.Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Launch 2: @code on codex with -m gpt-6.2-sol.
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("step 2 Drive = %v, %v", st, err)
		}
		if filepath.Base(proc.argvs[1][0]) != "codex" || argAfter(proc.argvs[1], "-m") != "gpt-6.2-sol" {
			t.Fatalf("step 2 argv = %q, want codex -m gpt-6.2-sol", proc.argvs[1])
		}
		if !strings.Contains(proc.stdins[1], "CLASS=`standard`") || !strings.Contains(proc.stdins[1], "FAMILY=GPT") {
			t.Fatalf("step 2 stdin:\n%s", proc.stdins[1])
		}
	})

	t.Run("wftest_with_model_map_spec_and_label_rules_agy_display_models", func(t *testing.T) {
		def := buildTwoStep("lr-wftest-agy")
		tr := wftest.New(def,
			wftest.WithTB(t),
			wftest.WithHarness("agy"),
			wftest.WithModelMapSpec("@design=Gemini Neon (High),@code=Gemini Hydrogen (Low)"),
		).Run(
			wftest.SubmitAt("lrtStepA", lrtOut{OK: true}),
			wftest.SubmitAt("lrtStepB", lrtOut{OK: true}),
		)

		var issued []wf.InstructionIssuedData
		for _, r := range tr.Journal() {
			if r.Kind == wf.JournalInstructionIssued {
				var d wf.InstructionIssuedData
				if err := json.Unmarshal(r.Data, &d); err != nil {
					t.Fatal(err)
				}
				issued = append(issued, d)
			}
		}
		if len(issued) != 2 {
			t.Fatalf("issued = %d, want 2", len(issued))
		}
		if issued[0].Dispatch.Model != "Gemini Neon (High)" || issued[0].ModelClass != hn.ModelClassFrontier ||
			!strings.Contains(issued[0].Prompt, "FAMILY=GEMINI") || !strings.Contains(issued[0].Prompt, "TCLASS=TOP") {
			t.Fatalf("step 1 issued = model=%q class=%q prompt:\n%s", issued[0].Dispatch.Model, issued[0].ModelClass, issued[0].Prompt)
		}
		if issued[1].Dispatch.Model != "Gemini Hydrogen (Low)" || issued[1].ModelClass != hn.ModelClassCompact ||
			!strings.Contains(issued[1].Prompt, "FAMILY=GEMINI") || !strings.Contains(issued[1].Prompt, "TCLASS=LIGHT") {
			t.Fatalf("step 2 issued = model=%q class=%q prompt:\n%s", issued[1].Dispatch.Model, issued[1].ModelClass, issued[1].Prompt)
		}

		// Also verify wftest.WithLabelRules directly.
		tr2 := wftest.New(def,
			wftest.WithTB(t),
			wftest.WithHarness("claude"),
			wftest.WithLabelRules(wf.LabelRule{Label: "design", Attr: wf.LabelRuleModel, Value: "haiku"}),
		).Run(
			wftest.SubmitAt("lrtStepA", lrtOut{OK: true}),
			wftest.SubmitAt("lrtStepB", lrtOut{OK: true}),
		)
		if tr2.Terminal() != "lrtDone" {
			t.Fatalf("WithLabelRules terminal = %q, want lrtDone", tr2.Terminal())
		}
	})
}

func TestEarlyModelDiscoveryRefusalAndHint(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "HERMES_SESSION_ID"} {
		t.Setenv(k, "")
	}
	hn.ResetModelDiscoveryCache()
	t.Cleanup(hn.ResetModelDiscoveryCache)

	def := buildMultiLabelDef("lr-discover")

	t.Run("agy_live_models_list_validates_interactive_and_headless_at_run", func(t *testing.T) {
		fakeBin := t.TempDir()
		fakeAgy := filepath.Join(fakeBin, "agy")
		const agyScript = "#!/bin/sh\n" +
			"if [ \"$1\" = \"models\" ]; then\n" +
			"  printf 'Fetching available models...\\n'\n" +
			"  printf 'gemini-4-neon-high\\tGemini Neon (High)\\n'\n" +
			"  printf 'gemini-4-carbon-high\\tGemini Carbon (High)\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		hn.ResetModelDiscoveryCache()

		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()

		// Supported interactive display name from `agy models` col 2 succeeds.
		if code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-agy-ok",
			"--harness", "agy", "--model-map", "@roast=Gemini Neon (High)"); code != 0 {
			t.Fatalf("supported agy display model failed (%d): %s", code, er)
		}

		// Structurally valid display name NOT in `agy models` col 2 fails fast at `run` (exit 2) with DiscoveryHint!
		code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-agy-missing",
			"--harness", "agy", "--model-map", "@roast=Gemini Nonexistent (High)")
		if code != 2 {
			t.Fatalf("unsupported agy display model exit = %d, want 2; stderr:\n%s", code, er)
		}
		for _, want := range []string{
			"refused:",
			`model "Gemini Nonexistent (High)" is not in agy's supported models`,
			`"Gemini Neon (High)"`,
			"fix: run agy models",
		} {
			if !strings.Contains(er, want) {
				t.Errorf("agy refusal stderr missing %q:\n%s", want, er)
			}
		}

		// Headless agy checks col 1 slugs from `agy models` (+ inherit).
		_, okRules, _ := wf.ParseModelMapSpec("@roast=gemini-4-neon-high")
		eOK := wf.NewEngine(wf.FileJournal(t.TempDir()), wf.NewAdapters(), wf.EngineOptions{
			Defs:       []*wf.Def{def},
			Headless:   &wf.HeadlessConfig{All: "agy", Bins: map[string]string{"agy": fakeAgy}},
			LabelRules: okRules,
		})
		if _, err := eOK.Run(def, nil, nil); err != nil {
			t.Fatalf("supported headless agy slug failed: %v", err)
		}

		_, badRules, _ := wf.ParseModelMapSpec("@roast=gemini-4-bogus-slug")
		eBad := wf.NewEngine(wf.FileJournal(t.TempDir()), wf.NewAdapters(), wf.EngineOptions{
			Defs:       []*wf.Def{def},
			Headless:   &wf.HeadlessConfig{All: "agy", Bins: map[string]string{"agy": fakeAgy}},
			LabelRules: badRules,
		})
		if _, err := eBad.Run(def, nil, nil); err == nil || !strings.Contains(err.Error(), "not in agy's supported models") || !strings.Contains(err.Error(), "fix: run agy models") {
			t.Fatalf("unsupported headless agy slug = %v, want discovery refusal with fix hint", err)
		}
	})

	t.Run("codex_models_cache_validates_early_at_run_resume_rewind_and_fanout", func(t *testing.T) {
		codexHome := t.TempDir()
		const cacheJSON = `{"models":[{"slug":"gpt-5.3-codex"},{"slug":"gpt-5.4-mini"}]}`
		if err := os.WriteFile(filepath.Join(codexHome, "models_cache.json"), []byte(cacheJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CODEX_HOME", codexHome)
		hn.ResetModelDiscoveryCache()

		state, ws := filepath.Join(t.TempDir(), "state"), t.TempDir()

		// Supported slug from models_cache.json succeeds.
		if code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-cx-ok",
			"--harness", "codex", "--model-map", "strong=gpt-5.3-codex"); code != 0 {
			t.Fatalf("supported codex slug failed (%d): %s", code, er)
		}

		// Unsupported slug fails immediately at `run` with exit 2, preview, and jq fix hint.
		code, _, er := singleCLI(def, "run", "--state-dir", state, "--workspace", ws, "--run-id", "r-cx-bad",
			"--harness", "codex", "--model-map", "strong=gpt-5.9-bogus")
		if code != 2 {
			t.Fatalf("unsupported codex slug exit = %d, want 2; stderr:\n%s", code, er)
		}
		for _, want := range []string{
			"refused:",
			`model "gpt-5.9-bogus" is not in codex's supported models (gpt-5.3-codex, gpt-5.4-mini)`,
			"fix: run jq -r '.models[].slug'",
		} {
			if !strings.Contains(er, want) {
				t.Errorf("codex run refusal stderr missing %q:\n%s", want, er)
			}
		}

		// Start and stop a claude run, then verify resume, dev rewind, and dev fanout fail fast on explicit codex bad models!
		bState, bWs := filepath.Join(t.TempDir(), "bstate"), t.TempDir()
		if code, _, er := singleCLI(def, "run", "--state-dir", bState, "--workspace", bWs, "--run-id", "r-bnd",
			"--harness", "claude"); code != 0 {
			t.Fatalf("boundary setup run failed (%d): %s", code, er)
		}
		mustSingle(t, def, "wf", "stop", "--state-dir", bState, "--reason", "test-boundary")

		for _, badSpec := range []string{"codex.strong=gpt-5.9-bogus", "@research.harness=codex,@research=gpt-5.9-bogus"} {
			code, _, er := singleCLI(def, "wf", "resume", "--state-dir", bState, "--operator", "op", "--reason", "r",
				"--model-map", badSpec)
			if code != 2 || !strings.Contains(er, "refused:") || !strings.Contains(er, "gpt-5.9-bogus") || !strings.Contains(er, "fix: run jq -r '.models[].slug'") {
				t.Fatalf("resume(%s) = (%d, %q), want exit 2 discovery refusal", badSpec, code, er)
			}

			multiCfg := wf.MainConfig{Defs: []wf.Registration{{Def: def}}}
			code, _, er = cliCall(multiCfg, "dev", "rewind", "r-bnd", "--to", "died", "--state-dir", bState,
				"--model-map", badSpec)
			if code != 2 || !strings.Contains(er, "refused:") || !strings.Contains(er, "gpt-5.9-bogus") || !strings.Contains(er, "fix: run jq -r '.models[].slug'") {
				t.Fatalf("rewind(%s) = (%d, %q), want exit 2 discovery refusal", badSpec, code, er)
			}

			code, _, er = cliCall(multiCfg, "dev", "fanout", "r-bnd", "--state-dir", bState,
				"--out", t.TempDir(), "--coordinator-cmd", `["true"]`, "--model-map", badSpec)
			if code != 2 || !strings.Contains(er, "refused:") || !strings.Contains(er, "gpt-5.9-bogus") || !strings.Contains(er, "fix: run jq -r '.models[].slug'") {
				t.Fatalf("fanout(%s) = (%d, %q), want exit 2 discovery refusal", badSpec, code, er)
			}
		}
	})
}
