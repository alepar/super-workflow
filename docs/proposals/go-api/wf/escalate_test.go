package wf_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	escScout   struct{}
	escWork    struct{}
	escVerify  struct{}
	escCompute struct{}
	escSub     struct{}
	escLoop    struct{}
	escDone    struct{}
	escStop    struct{}

	escOut struct {
		Answer string `json:"answer" description:"Worker answer"`
		Pass   bool   `json:"pass,omitempty" description:"Whether submission passes"`
	}
)

func TestEscalationInspectRenderHashAndLint(t *testing.T) {
	t.Parallel()

	mkBase := func(mod func(wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork]) *wf.Def {
		d := wf.New("esc-def")
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		pol := wf.Attempts(3, w.To(stop, "exhausted"))
		if mod != nil {
			pol = mod(pol)
		}
		w.Dispatch(wf.ModelTier(wf.TierStrong))
		w.Spec(wf.PromptText("do work"), pol)
		w.Then(w.To(done, "ok"))
		return d
	}

	plain := mkBase(nil)
	startLow := mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.StartEffort("low")
	})
	explicit := mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.Escalate(
			wf.EscalationStep{Tier: wf.TierStandard, Effort: "low"},
			wf.EscalationStep{Tier: wf.TierStrong},
			wf.EscalationStep{Effort: "high"},
		)
	})
	optOut := mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.NoEscalate().NoForkRetry()
	})

	for name, d := range map[string]*wf.Def{
		"plain":    plain,
		"startLow": startLow,
		"explicit": explicit,
		"optOut":   optOut,
	} {
		if ps := d.Lint(); len(ps) != 0 {
			t.Fatalf("%s.Lint() = %v, want none", name, ps)
		}
	}

	// Plain definition RetryView leaves all four omitempty fields zero and keeps clean render.
	plainView := wf.Inspect(plain)
	if rv := plainView.States[0].Retry; rv == nil || rv.StartEffort != "" || len(rv.Escalate) != 0 || rv.NoEscalate || rv.NoForkRetry {
		t.Fatalf("plain RetryView = %+v, want zero escalation fields", rv)
	}
	if r := plain.Render(); strings.Contains(r, "start-effort") || strings.Contains(r, "escalate=") || strings.Contains(r, "no-escalate") || strings.Contains(r, "no-fork-retry") {
		t.Fatalf("plain Render unexpectedly carries escalation text:\n%s", r)
	}
	// Rebuilding an identical plain definition yields the exact same hash.
	if plain.Hash() != mkBase(nil).Hash() {
		t.Fatalf("plain hash unstable")
	}

	// Explicit options change Def.Hash(), populate Inspect, and render annotations.
	hashes := map[string]string{
		"plain":    plain.Hash(),
		"startLow": startLow.Hash(),
		"explicit": explicit.Hash(),
		"optOut":   optOut.Hash(),
	}
	seenHashes := map[string]string{}
	for name, h := range hashes {
		if prev, dup := seenHashes[h]; dup {
			t.Fatalf("%s and %s collided on hash %s", prev, name, h)
		}
		seenHashes[h] = name
	}
	if got := wf.Inspect(startLow).States[0].Retry.StartEffort; got != "low" {
		t.Fatalf("startLow Inspect StartEffort = %q, want low", got)
	}
	if r := startLow.Render(); !strings.Contains(r, "[retry ≤3, then recovery offer, start-effort=low]") {
		t.Fatalf("startLow Render missing start-effort annotation:\n%s", r)
	}
	if got := wf.Inspect(explicit).States[0].Retry.Escalate; len(got) != 3 || got[0].Tier != wf.TierStandard || got[0].Effort != "low" {
		t.Fatalf("explicit Inspect Escalate = %+v", got)
	}
	if r := explicit.Render(); !strings.Contains(r, "[retry ≤3, then recovery offer, escalate=standard/low→strong→high]") {
		t.Fatalf("explicit Render missing escalate annotation:\n%s", r)
	}
	optRV := wf.Inspect(optOut).States[0].Retry
	if !optRV.NoEscalate || !optRV.NoForkRetry {
		t.Fatalf("optOut Inspect = %+v", optRV)
	}
	if r := optOut.Render(); !strings.Contains(r, "[retry ≤3, then recovery offer, no-escalate, no-fork-retry]") {
		t.Fatalf("optOut Render missing opt-out annotations:\n%s", r)
	}

	// Attempts(1).StartEffort("low") must NOT produce a false-positive lint error
	// because SendBack or dynamic wf.Reject can re-enter the state.
	d1 := wf.New("esc-one-attempt")
	w1 := wf.NewAgent[escWork, escOut](d1)
	done1 := wf.NewTerminal[escDone](d1, wf.Success)
	stop1 := wf.NewTerminal[escStop](d1, wf.Stopped)
	d1.OnFailure(wf.Blocked, stop1)
	d1.OnFailure(wf.Unavailable, stop1)
	w1.Spec(wf.PromptText("one"), wf.Attempts(1, w1.To(stop1, "x")).StartEffort("low"))
	w1.Then(w1.To(done1, "ok"))
	if ps := d1.Lint(); len(ps) != 0 {
		t.Fatalf("Attempts(1).StartEffort(\"low\") Lint() = %v, want none", ps)
	}

	// Static lint checks.
	lintCases := []struct {
		name string
		want wf.RuleID
		mk   func() *wf.Def
	}{
		{
			name: "Command with StartEffort",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				d := wf.New("bad-cmd")
				c := wf.NewCommand[escVerify](d, "true")
				done := wf.NewTerminal[escDone](d, wf.Success)
				stop := wf.NewTerminal[escStop](d, wf.Stopped)
				c.Retry(wf.Attempts(2, c.To(stop, "x")).StartEffort("low"))
				c.Then(c.To(done, "ok"))
				return d
			},
		},
		{
			name: "Compute with NoForkRetry",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				d := wf.New("bad-comp")
				c := wf.NewCompute[escCompute, escOut](d, func(wf.Ctx) (escOut, error) { return escOut{}, nil })
				done := wf.NewTerminal[escDone](d, wf.Success)
				stop := wf.NewTerminal[escStop](d, wf.Stopped)
				c.Retry(wf.Attempts(2, c.To(stop, "x")).NoForkRetry())
				c.Then(c.To(done, "ok"))
				return d
			},
		},
		{
			name: "Sub with NoEscalate",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				cd := wf.New("sub-child")
				ca := wf.NewAgent[escWork, escOut](cd)
				cok := wf.NewTerminal[escDone](cd, wf.Success)
				cst := wf.NewTerminal[escStop](cd, wf.Stopped)
				cd.OnFailure(wf.Blocked, cst)
				ca.Spec(wf.PromptText("c"), wf.Attempts(1, ca.To(cst, "x")))
				ca.Then(ca.To(cok, "ok"))
				wf.Yield(cok, func(wf.Ctx) escOut { return escOut{} })
				wf.Yield(cst, func(wf.Ctx) escOut { return escOut{} })

				d := wf.New("bad-sub")
				s := wf.NewSub[escSub](d, wf.Typed[string, escOut](cd), func(wf.Ctx) string { return "x" })
				done := wf.NewTerminal[escDone](d, wf.Success)
				stop := wf.NewTerminal[escStop](d, wf.Stopped)
				s.Retry(wf.Attempts(2, s.To(stop, "x")).NoEscalate())
				s.Exits(wf.OnExit[escDone](s.To(done, "ok")), wf.OnExit[escStop](s.To(stop, "stop")))
				return d
			},
		},
		{
			name: "StartEffort invalid effort",
			want: wf.RuleDispatchHint,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] { return p.StartEffort("turbo") })
			},
		},
		{
			name: "StartEffort empty effort",
			want: wf.RuleDispatchHint,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] { return p.StartEffort("") })
			},
		},
		{
			name: "Escalate empty slice",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] { return p.Escalate() })
			},
		},
		{
			name: "Escalate empty rung",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
					return p.Escalate(wf.EscalationStep{})
				})
			},
		},
		{
			name: "Escalate invalid tier",
			want: wf.RuleDispatchHint,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
					return p.Escalate(wf.EscalationStep{Tier: "mega"})
				})
			},
		},
		{
			name: "Escalate invalid effort",
			want: wf.RuleDispatchHint,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
					return p.Escalate(wf.EscalationStep{Effort: "minimal"})
				})
			},
		},
		{
			name: "NoEscalate combined with StartEffort",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
					return p.StartEffort("low").NoEscalate()
				})
			},
		},
		{
			name: "NoEscalate combined with Escalate",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
					return p.Escalate(wf.EscalationStep{Effort: "high"}).NoEscalate()
				})
			},
		},
		{
			name: "StartEffort combined with Escalate",
			want: wf.RuleAgentRetry,
			mk: func() *wf.Def {
				return mkBase(func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
					return p.StartEffort("low").Escalate(wf.EscalationStep{Effort: "high"})
				})
			},
		},
	}

	for _, tc := range lintCases {
		t.Run(tc.name, func(t *testing.T) {
			ps := tc.mk().Lint()
			if !hasProblemRule(ps, tc.want) {
				t.Fatalf("Lint() = %v, want rule %s", ps, tc.want)
			}
		})
	}
}

type escObsRuntime struct {
	ver string
}

func (r *escObsRuntime) Ops() []string { return []string{"obs.ver"} }

func (r *escObsRuntime) Read(_ string, _ wf.ObservationDesc) (json.RawMessage, error) {
	return json.Marshal(r.ver)
}

func (r *escObsRuntime) Apply(_ string, _ wf.ExternalEffect) (json.RawMessage, error) {
	return nil, nil
}

func (r *escObsRuntime) Check(_ string, _ wf.ExternalEffect) (wf.EffectStatus, error) {
	return 0, nil
}

func TestDefaultUpwardEffortEscalationAndFaultIsolation(t *testing.T) {
	t.Parallel()

	t.Run("verifier_refusal_escalates_per_harness_ladder_and_ignores_faults", func(t *testing.T) {
		obs := wf.Observe[string]("obs", "ver", nil)
		d := wf.New("esc-default-codex")
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		chk := wf.Checkf("must-pass", func(out escOut, _ wf.Ctx) error {
			if !out.Pass {
				return fmt.Errorf("pass is false")
			}
			return nil
		})
		w.Dispatch(wf.ModelTier(wf.TierStandard))
		w.Observes(obs)
		w.Spec(wf.PromptText("solve"), wf.Attempts(5, w.To(stop, "exhausted")), chk)
		w.Then(w.To(done, "ok"))

		rt := &escObsRuntime{ver: "v1"}
		reg := wf.NewAdapters()
		if err := reg.Register(rt); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		e := wf.NewEngine(wf.MemJournal(), reg, wf.EngineOptions{
			Defs:        []*wf.Def{d},
			Harness:     "codex",
			SpawnWindow: time.Minute,
			Clock:       func() time.Time { return now },
		}).(*wf.Engine)
		co := wf.Coordinator{Harness: "codex", Session: "coord-cx"}

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		claimSeq := 0
		nextClaimed := func() wf.Instruction {
			t.Helper()
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 || ins[0].Kind != wf.InstructionAgent {
				t.Fatalf("HandOutAs = %+v, %v", ins, err)
			}
			claimSeq++
			if err := e.Started(run, ins[0].Name, wf.Claim{Harness: co.Harness, Session: co.Session, Agent: fmt.Sprintf("ag-%d", claimSeq)}); err != nil {
				t.Fatal(err)
			}
			return ins[0]
		}
		nextAgent := func() wf.Instruction {
			t.Helper()
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 || ins[0].Kind != wf.InstructionAgent {
				t.Fatalf("HandOutAs = %+v, %v", ins, err)
			}
			return ins[0]
		}

		// Attempt 1 (k=0): Codex TierStandard starts at declared "medium" (never downgraded to "low").
		in1 := nextClaimed()
		if in1.Dispatch.Effort != "medium" {
			t.Fatalf("attempt 1 effort = %q, want medium", in1.Dispatch.Effort)
		}

		// Fault 1: transient abort (Aborted) must NOT advance k.
		if _, err := e.FailedAs(run, in1.Name, "network glitch", wf.FailTransient); err != nil {
			t.Fatal(err)
		}
		in2 := nextAgent()
		if in2.Dispatch.Effort != "medium" {
			t.Fatalf("after Aborted, effort = %q, want medium (unchanged)", in2.Dispatch.Effort)
		}

		// Fault 2: lost lease (SpawnWindow expiry after Started without prompt fetch) must NOT advance k.
		if err := e.Started(run, in2.Name, wf.Claim{Harness: "codex", Session: "coord-cx", Agent: "ag-lost"}); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Minute)
		in3 := nextClaimed()
		if in3.Dispatch.Effort != "medium" {
			t.Fatalf("after AttemptLost, effort = %q, want medium (unchanged)", in3.Dispatch.Effort)
		}

		// Fault 3: Stale free reissue (input observation changed before Done) must NOT advance k.
		rt.ver = "v2"
		res, err := e.Done(run, in3.Name, wf.Submission{Output: json.RawMessage(`{"answer":"a","pass":true}`)})
		if err != nil || res.Class != wf.Stale {
			t.Fatalf("Done on stale world = %+v, %v, want Stale", res, err)
		}
		in4 := nextClaimed()
		if in4.Dispatch.Effort != "medium" {
			t.Fatalf("after Stale reissue, effort = %q, want medium (unchanged)", in4.Dispatch.Effort)
		}

		// Fault 4: Blocked failure + coordinator recovery restart must NOT advance k.
		if _, err := e.FailedAs(run, in4.Name, "missing tool", wf.FailBlocked); err != nil {
			t.Fatal(err)
		}
		recIns, err := e.HandOutAs(run, 1, co)
		if err != nil || len(recIns) != 1 || recIns[0].Kind != wf.InstructionRecovery {
			t.Fatalf("expected recovery offer after Blocked, got %+v, %v", recIns, err)
		}
		if err := e.Recover(run, in4.Name, wf.RecoveryRestart); err != nil {
			t.Fatal(err)
		}
		in5 := nextClaimed()
		if in5.Dispatch.Effort != "medium" {
			t.Fatalf("after Blocked recovery restart, effort = %q, want medium (unchanged)", in5.Dispatch.Effort)
		}

		// Verifier failure 1: submitted output refused by wf.Check -> k=1 ("high" on Codex).
		res, err = e.Done(run, in5.Name, wf.Submission{Output: json.RawMessage(`{"answer":"draft1","pass":false}`)})
		if err != nil || res.Class != wf.Refused {
			t.Fatalf("Done refusal 1 = %+v, %v", res, err)
		}
		in6 := nextClaimed()
		if in6.Dispatch.Effort != "high" {
			t.Fatalf("after 1st submitted refusal, effort = %q, want high", in6.Dispatch.Effort)
		}

		// Verifier failure 2: submitted output refused again -> k=2 ("xhigh" on Codex).
		res, err = e.Done(run, in6.Name, wf.Submission{Output: json.RawMessage(`{"answer":"draft2","pass":false}`)})
		if err != nil || res.Class != wf.Refused {
			t.Fatalf("Done refusal 2 = %+v, %v", res, err)
		}
		in7 := nextClaimed()
		if in7.Dispatch.Effort != "xhigh" {
			t.Fatalf("after 2nd submitted refusal, effort = %q, want xhigh", in7.Dispatch.Effort)
		}

		// Verifier failure 3: clamps at Codex ceiling ("xhigh", never emits unsupported "max").
		res, err = e.Done(run, in7.Name, wf.Submission{Output: json.RawMessage(`{"answer":"draft3","pass":false}`)})
		if err != nil || res.Class != wf.Refused {
			t.Fatalf("Done refusal 3 = %+v, %v", res, err)
		}
		in8 := nextClaimed()
		if in8.Dispatch.Effort != "xhigh" {
			t.Fatalf("after 3rd submitted refusal, effort = %q, want xhigh (clamped)", in8.Dispatch.Effort)
		}

		if _, err := e.Done(run, in8.Name, wf.Submission{Output: json.RawMessage(`{"answer":"final","pass":true}`)}); err != nil {
			t.Fatal(err)
		}
		st, err := e.Status(run)
		if err != nil || st.Phase != wf.RunEnded || st.Outcome != wf.Success {
			t.Fatalf("final status = %+v, %v", st, err)
		}
	})

	t.Run("sendback_reject_and_normal_loop_reset_and_explicit_max_preserved", func(t *testing.T) {
		d := wf.New("esc-sendback-reject-loop")
		d.Returns(wf.Const(2))

		w := wf.NewAgent[escWork, escOut](d)
		comp := wf.NewCompute[escCompute, escOut](d, func(c wf.Ctx) (escOut, error) {
			return wf.OutputOf(c, w), nil
		})
		loop := wf.NewCompute[escLoop, escOut](d, func(c wf.Ctx) (escOut, error) {
			out := wf.OutputOf(c, w)
			if out.Answer == "reject-me" {
				return escOut{}, wf.Reject("loop rejected answer")
			}
			return out, nil
		})
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		chk := wf.Checkf("non-empty", func(out escOut, _ wf.Ctx) error {
			if out.Answer == "" {
				return fmt.Errorf("empty answer")
			}
			return nil
		})
		w.Dispatch(wf.ModelTier(wf.TierStandard))
		wf.MaxVisits(wf.Const(5), w.To(stop, "visit-cap").Ends(wf.Stopped, "visit cap"))
		w.Spec(wf.PromptText("produce"), wf.Attempts(3, w.To(stop, "exhausted")), chk)
		w.Then(w.To(comp, "to-comp"))

		sendBack := comp.SendBack(w, "revise", func(escOut) []string { return []string{"needs more"} }, wf.Const(1), comp.To(stop, "sb-spent"))
		toLoop := comp.To(loop, "to-loop")
		comp.Route(func(out escOut, _ wf.Ctx) wf.Edge[escCompute] {
			if out.Answer == "sendback-me" {
				return sendBack
			}
			return toLoop
		}, sendBack, toLoop)

		loopAgain := loop.To(w, "normal-loop")
		loopDone := loop.To(done, "finish")
		loop.Route(func(out escOut, c wf.Ctx) wf.Edge[escLoop] {
			if out.Answer == "loop-once" {
				return loopAgain
			}
			return loopDone
		}, loopAgain, loopDone)

		e := wf.NewEngine(wf.MemJournal(), nil, wf.EngineOptions{
			Defs:    []*wf.Def{d},
			Harness: "codex",
		}).(*wf.Engine)
		co := wf.Coordinator{Harness: "codex", Session: "coord-sb"}
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		sbSeq := 0
		nextOffer := func() wf.Instruction {
			t.Helper()
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 || ins[0].Kind != wf.InstructionAgent {
				t.Fatalf("HandOutAs = %+v, %v", ins, err)
			}
			sbSeq++
			if err := e.Started(run, ins[0].Name, wf.Claim{Harness: co.Harness, Session: co.Session, Agent: fmt.Sprintf("sb-%d", sbSeq)}); err != nil {
				t.Fatal(err)
			}
			return ins[0]
		}

		// Visit 1 (k=0): medium. Trigger SendBack from comp.
		o1 := nextOffer()
		if o1.Dispatch.Effort != "medium" {
			t.Fatalf("visit 1 effort = %q, want medium", o1.Dispatch.Effort)
		}
		if _, err := e.Done(run, o1.Name, wf.Submission{Output: json.RawMessage(`{"answer":"sendback-me"}`)}); err != nil {
			t.Fatal(err)
		}

		// Visit 2 (SendBack Round=1 -> k=1): high. Fail inline check once -> k=2: xhigh!
		o2 := nextOffer()
		if o2.Dispatch.Effort != "high" {
			t.Fatalf("visit 2 (SendBack round 1) effort = %q, want high", o2.Dispatch.Effort)
		}
		if res, err := e.Done(run, o2.Name, wf.Submission{Output: json.RawMessage(`{"answer":""}`)}); err != nil || res.Class != wf.Refused {
			t.Fatalf("inline refusal on returned visit = %+v, %v", res, err)
		}
		o2b := nextOffer()
		if o2b.Dispatch.Effort != "xhigh" {
			t.Fatalf("visit 2 + 1 inline refusal (k=2) effort = %q, want xhigh", o2b.Dispatch.Effort)
		}
		// Now trigger wf.Reject from comp -> Visit 3 (auto-return Round=1 -> k=1: high).
		if _, err := e.Done(run, o2b.Name, wf.Submission{Output: json.RawMessage(`{"answer":"reject-me"}`)}); err != nil {
			t.Fatal(err)
		}
		o3 := nextOffer()
		if o3.Dispatch.Effort != "high" {
			t.Fatalf("visit 3 (wf.Reject round 1) effort = %q, want high", o3.Dispatch.Effort)
		}

		// Take normal non-SendBack loop edge -> Visit 4 resets ReturnedTo and SubmittedRefusals -> k=0: medium!
		if _, err := e.Done(run, o3.Name, wf.Submission{Output: json.RawMessage(`{"answer":"loop-once"}`)}); err != nil {
			t.Fatal(err)
		}
		o4 := nextOffer()
		if o4.Dispatch.Effort != "medium" {
			t.Fatalf("visit 4 (normal loop re-entry) effort = %q, want medium (reset to k=0)", o4.Dispatch.Effort)
		}
		if _, err := e.Done(run, o4.Name, wf.Submission{Output: json.RawMessage(`{"answer":"done"}`)}); err != nil {
			t.Fatal(err)
		}

		// Also verify explicit wf.Effort("max") on Claude is never downgraded to "high" on retry.
		dMax := wf.New("esc-explicit-max")
		wm := wf.NewAgent[escWork, escOut](dMax)
		dm := wf.NewTerminal[escDone](dMax, wf.Success)
		sm := wf.NewTerminal[escStop](dMax, wf.Stopped)
		dMax.OnFailure(wf.Blocked, sm)
		wm.Dispatch(wf.Model("opus"), wf.Effort("max"))
		wm.Spec(wf.PromptText("max"), wf.Attempts(2, wm.To(sm, "x")), chk)
		wm.Then(wm.To(dm, "ok"))

		em := wf.NewEngine(wf.MemJournal(), nil, wf.EngineOptions{Defs: []*wf.Def{dMax}, Harness: "claude"}).(*wf.Engine)
		rm, err := em.Run(dMax, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		insM1, _ := em.HandOutAs(rm, 1, wf.Coordinator{Harness: "claude", Session: "c-max"})
		if insM1[0].Dispatch.Effort != "max" {
			t.Fatalf("attempt 1 explicit max = %q", insM1[0].Dispatch.Effort)
		}
		if err := em.Started(rm, insM1[0].Name, wf.Claim{Harness: "claude", Session: "c-max", Agent: "m-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := em.Done(rm, insM1[0].Name, wf.Submission{Output: json.RawMessage(`{"answer":""}`)}); err != nil {
			t.Fatal(err)
		}
		insM2, _ := em.HandOutAs(rm, 1, wf.Coordinator{Harness: "claude", Session: "c-max"})
		if insM2[0].Dispatch.Effort != "max" {
			t.Fatalf("attempt 2 explicit max was downgraded to %q, want max", insM2[0].Dispatch.Effort)
		}
	})
}

func TestStartEffortAndExplicitEscalateLadder(t *testing.T) {
	t.Parallel()

	chk := wf.Checkf("must-pass", func(out escOut, _ wf.Ctx) error {
		if !out.Pass {
			return fmt.Errorf("failed verifier")
		}
		return nil
	})

	t.Run("StartEffort_snaps_on_pi_and_escalates_on_claude", func(t *testing.T) {
		d := wf.New("esc-start-effort")
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		w.Dispatch(wf.ModelTier(wf.TierStrong))
		// "medium" on Pi (whose ladder is ["low", "high"]) snaps to "low" at k=0 and escalates to "high" at k=1.
		w.Spec(wf.PromptText("work"), wf.Attempts(3, w.To(stop, "x")).StartEffort("medium"), chk)
		w.Then(w.To(done, "ok"))

		ePi := wf.NewEngine(wf.MemJournal(), nil, wf.EngineOptions{Defs: []*wf.Def{d}, Harness: "pi"}).(*wf.Engine)
		rPi, err := ePi.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coPi := wf.Coordinator{Harness: "pi", Session: "pi-1"}
		i1, err := ePi.HandOutAs(rPi, 1, coPi)
		if err != nil || len(i1) != 1 {
			t.Fatalf("pi k=0 HandOutAs = %+v, %v", i1, err)
		}
		if i1[0].Dispatch.Effort != "low" {
			t.Fatalf("pi k=0 snapped effort = %q, want low", i1[0].Dispatch.Effort)
		}
		if err := ePi.Started(rPi, i1[0].Name, wf.Claim{Harness: "pi", Session: "pi-1", Agent: "pi-ag-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ePi.Done(rPi, i1[0].Name, wf.Submission{Output: json.RawMessage(`{"answer":"a","pass":false}`)}); err != nil {
			t.Fatal(err)
		}
		i2, err := ePi.HandOutAs(rPi, 1, coPi)
		if err != nil || len(i2) != 1 {
			t.Fatalf("pi k=1 HandOutAs = %+v, %v", i2, err)
		}
		if i2[0].Dispatch.Effort != "high" {
			t.Fatalf("pi k=1 escalated effort = %q, want high", i2[0].Dispatch.Effort)
		}
	})

	t.Run("explicit_Escalate_preresolves_tiers_updates_ModelClass_and_honors_model_map", func(t *testing.T) {
		assets := t.TempDir()
		const tmpl = "Class is {{MODEL_CLASS}}.\n\n{{@contract}}\n\n{{@submission}}\n"
		if err := os.WriteFile(filepath.Join(assets, "work.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}

		d := wf.New("esc-explicit-ladder")
		d.Assets(assets)
		w := wf.NewAgent[escWork, escOut](d)
		cx := wf.NewAgent[escScout, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		// Notice: w declares NO ModelTier in Dispatch — all tiers live in Escalate!
		w.Spec(
			wf.PromptTemplate("{assets}/work.tmpl.md", wf.ModelClass()),
			wf.Attempts(4, w.To(stop, "x")).Escalate(
				wf.EscalationStep{Tier: wf.TierLight, Effort: "low"},
				wf.EscalationStep{Tier: wf.TierStandard},
				wf.EscalationStep{Tier: wf.TierStrong, Effort: "high"},
			),
			chk,
		)
		w.Then(w.To(cx, "next"))

		// Cross-family child state also declares tiers only in Escalate -> verifies ChildModels pre-collection.
		cx.Dispatch(wf.OnFamily(wf.FamilyNamed("codex")))
		cx.Spec(
			wf.PromptText("codex child"),
			wf.Attempts(2, cx.To(stop, "x")).Escalate(
				wf.EscalationStep{Tier: wf.TierLight},
				wf.EscalationStep{Tier: wf.TierStrong, Effort: "xhigh"},
			),
			chk,
		)
		cx.Then(cx.To(done, "done"))

		if ps := d.Lint(); len(ps) != 0 {
			t.Fatalf("Lint() = %v", ps)
		}

		j := wf.MemJournal()
		e := wf.NewEngine(j, nil, wf.EngineOptions{
			Defs:     []*wf.Def{d},
			Harness:  "claude",
			ModelMap: map[string]string{"strong": "opus", "codex.strong": "gpt-6.2-custom"},
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Verify run_started pre-collected both coordinator tiers and codex ChildModels from Escalate rungs.
		unlock, err := j.Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := j.Records(run)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		var started wf.RunStartedData
		if err := json.Unmarshal(recs[0].Data, &started); err != nil {
			t.Fatal(err)
		}
		for _, tier := range []string{"light", "standard", "strong"} {
			if started.Models[tier] == "" {
				t.Fatalf("run_started.Models missing pre-collected Escalate tier %q: %+v", tier, started.Models)
			}
		}
		if got := started.ChildModels["codex"].Models["strong"]; got != "gpt-6.2-custom" {
			t.Fatalf("run_started.ChildModels[codex].Models[strong] = %q, want gpt-6.2-custom", got)
		}

		co := wf.Coordinator{Harness: "claude", Session: "coord-cl"}
		wantSteps := []struct {
			model, effort, classWord string
		}{
			{"haiku", "low", "`compact`"},
			{"sonnet", "medium", "`standard`"},
			{"opus", "high", "`frontier`"},
			{"opus", "high", "`frontier`"}, // clamped at last rung
		}
		for idx, want := range wantSteps {
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("attempt %d HandOutAs = %+v, %v", idx+1, ins, err)
			}
			if ins[0].Dispatch.Model != want.model || ins[0].Dispatch.Effort != want.effort {
				t.Fatalf("attempt %d dispatch = (%q, %q), want (%q, %q)", idx+1, ins[0].Dispatch.Model, ins[0].Dispatch.Effort, want.model, want.effort)
			}
			tok := claimToken(t, ins[0])
			if err := e.Started(run, ins[0].Name, wf.Claim{Harness: "claude", Session: "coord-cl", Agent: fmt.Sprintf("ag-%d", idx+1)}); err != nil {
				t.Fatal(err)
			}
			fetch, err := e.PromptFetch(run, ins[0].Name, tok)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(fetch.Delivered, "Class is "+want.classWord) {
				t.Fatalf("attempt %d prompt missing MODEL_CLASS %s:\n%s", idx+1, want.classWord, fetch.Delivered)
			}
			pass := idx == len(wantSteps)-1
			raw, _ := json.Marshal(escOut{Answer: "x", Pass: pass})
			if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: raw}); err != nil {
				t.Fatal(err)
			}
		}

		// Cross-family codex state: rung 0 = TierLight, rung 1 = TierStrong (gpt-6.2-custom / xhigh).
		insCX1, err := e.HandOutAs(run, 1, co)
		if err != nil || len(insCX1) != 1 {
			t.Fatalf("cx1 HandOutAs = %+v, %v", insCX1, err)
		}
		if insCX1[0].Dispatch.Effort != "low" {
			t.Fatalf("cx1 effort = %q, want low", insCX1[0].Dispatch.Effort)
		}
		if err := e.Started(run, insCX1[0].Name, wf.Claim{Harness: "codex", Session: "coord-cl", Agent: "cx-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, insCX1[0].Name, wf.Submission{Output: json.RawMessage(`{"answer":"a","pass":false}`)}); err != nil {
			t.Fatal(err)
		}
		insCX2, err := e.HandOutAs(run, 1, co)
		if err != nil || len(insCX2) != 1 {
			t.Fatalf("cx2 HandOutAs = %+v, %v", insCX2, err)
		}
		if insCX2[0].Dispatch.Model != "gpt-6.2-custom" || insCX2[0].Dispatch.Effort != "xhigh" {
			t.Fatalf("cx2 dispatch = (%q, %q), want (gpt-6.2-custom, xhigh)", insCX2[0].Dispatch.Model, insCX2[0].Dispatch.Effort)
		}
	})
}

type escShellRuntime struct {
	failsLeft int
}

func (s *escShellRuntime) Ops() []string { return []string{"shell.run"} }

func (s *escShellRuntime) Read(_ string, _ wf.ObservationDesc) (json.RawMessage, error) {
	return nil, nil
}

func (s *escShellRuntime) Apply(_ string, _ wf.ExternalEffect) (json.RawMessage, error) {
	exit := 0
	if s.failsLeft > 0 {
		s.failsLeft--
		exit = 1
	}
	return json.Marshal(wf.RunResult{Exit: exit, Stderr: "tests failed"})
}

func (s *escShellRuntime) Check(_ string, _ wf.ExternalEffect) (wf.EffectStatus, error) {
	return 0, nil
}

func TestHeadlessRetryForkingInlineRefusalSendBackAndSafetyGates(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	chk := wf.Checkf("must-pass", func(out escOut, _ wf.Ctx) error {
		if !out.Pass {
			return fmt.Errorf("tests still failing")
		}
		return nil
	})

	t.Run("codex_inline_refusal_drains_prior_forks_escalated_ephemeral_and_subtracts_usage", func(t *testing.T) {
		assets := t.TempDir()
		const tmpl = "{{#if FORKED}}\nFORKED-RETRY-TURN\n{{else}}\nFRESH-FIRST-TURN\n{{/if}}\n\n{{@contract}}\n\n{{@submission}}\n"
		if err := os.WriteFile(filepath.Join(assets, "retry.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}

		d := wf.New("esc-codex-inline-fork")
		d.Assets(assets)
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		w.Dispatch(wf.ModelTier(wf.TierStandard), wf.OnFamily(wf.FamilyNamed("codex")))
		w.Spec(wf.PromptTemplate("{assets}/retry.tmpl.md", wf.Forked()), wf.Attempts(3, w.To(stop, "x")).StartEffort("low"), chk)
		w.Then(w.To(done, "ok"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		// Attempt 1 stays HeadlessRunning until SpawnWith's outside-lock pre-spawn drain waits for it!
		var att1Pid int
		var att1Out string
		var drained bool
		proc.onStart = func(idx, pid int, _ []string, out string) {
			switch idx {
			case 1:
				proc.mu.Lock()
				att1Pid = pid
				att1Out = out
				proc.states[pid] = wf.HeadlessRunning
				proc.mu.Unlock()
			case 2:
				// Cumulative: 2200 input (1000 cached => 1200 uncached) + 200 output = 1400 cumulative (delta = 300).
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-att-2", 2200, 1000, 200)), 0o600)
			case 3:
				// Attempt 2 ran with --ephemeral (no rollout persisted) and escWork has no ForkFrom,
				// so Attempt 3 launches fresh: 200 uncached input + 50 output = 250 tokens.
				_ = os.WriteFile(out, []byte(codexTurnStream("cx-att-3", 200, 0, 50)), 0o600)
			}
		}

		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-cx-retry",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			RunBudget:       wf.RunBudget{Tokens: 2000},
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)

		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "coord-1"},
			Environ:     []string{"PATH=" + bin, "CODEX_HOME=/home/cx"},
			SingleShot:  true,
			ForkMin:     wf.DefaultForkMin,
			Out:         &bytes.Buffer{},
		}

		// Attempt 1: fresh launch at effort=low (ephemeral=false, rollout persisted).
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("attempt 1 Step = %v, %v", st, err)
		}
		if slices.Contains(proc.argvs[0], "fork") || !slices.Contains(proc.argvs[0], "model_reasoning_effort=low") {
			t.Fatalf("attempt 1 argv = %q, want fresh launch at low effort", proc.argvs[0])
		}
		if !strings.Contains(proc.stdins[0], "FRESH-FIRST-TURN") || strings.Contains(proc.stdins[0], "resumes a forked copy") {
			t.Fatalf("attempt 1 stdin unexpected:\n%s", proc.stdins[0])
		}
		// Submit failing output while pid is still HeadlessRunning; flush its closing stream 40ms into Attempt 2's SpawnWith pre-spawn drain.
		if res, err := e.Done(run, "escWork#1", wf.Submission{Output: json.RawMessage(`{"answer":"bad1","pass":false}`)}); err != nil || res.Class != wf.Refused {
			t.Fatalf("attempt 1 Done = %+v, %v", res, err)
		}
		go func() {
			time.Sleep(40 * time.Millisecond)
			_ = os.WriteFile(att1Out, []byte(codexTurnStream("cx-att-1", 1000, 0, 100)), 0o600)
			proc.mu.Lock()
			drained = true
			proc.states[att1Pid] = wf.HeadlessExited
			proc.mu.Unlock()
		}()

		// Attempt 2: drains escWork#1, forks cx-att-1 at effort=medium WITH --ephemeral (preserving parent prompt_cache_key!).
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("attempt 2 Step = %v, %v", st, err)
		}
		proc.mu.Lock()
		wasDrained := drained
		proc.mu.Unlock()
		if !wasDrained {
			t.Fatalf("expected SpawnWith pre-spawn drain to wait for running escWork#1")
		}
		argv2 := proc.argvs[1]
		if !slices.Contains(argv2, "fork") || !slices.Contains(argv2, "cx-att-1") || !slices.Contains(argv2, "model_reasoning_effort=medium") || !slices.Contains(argv2, "--ephemeral") {
			t.Fatalf("attempt 2 argv = %q, want fork cx-att-1 at medium WITH --ephemeral", argv2)
		}
		if !strings.Contains(proc.stdins[1], "FORKED-RETRY-TURN") || !strings.Contains(proc.stdins[1], "This turn resumes a forked copy of your prior session") {
			t.Fatalf("attempt 2 stdin missing FORKED=true or continuation note:\n%s", proc.stdins[1])
		}

		// Attempt 2 also fails verifier -> since escWork#2 ran with --ephemeral (no rollout on disk)
		// and escWork has no ForkFrom parent, Attempt 3 launches fresh at effort=high with zero DegradedForkSessionMissing!
		if res, err := e.Done(run, "escWork#2", wf.Submission{Output: json.RawMessage(`{"answer":"bad2","pass":false}`)}); err != nil || res.Class != wf.Refused {
			t.Fatalf("attempt 2 Done = %+v, %v", res, err)
		}
		if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
			t.Fatalf("attempt 3 Step = %v, %v", st, err)
		}
		argv3 := proc.argvs[2]
		if slices.Contains(argv3, "fork") || slices.Contains(argv3, "--ephemeral") || !slices.Contains(argv3, "model_reasoning_effort=high") {
			t.Fatalf("attempt 3 argv = %q, want fresh launch at high effort", argv3)
		}
		if !strings.Contains(proc.stdins[2], "FRESH-FIRST-TURN") || strings.Contains(proc.stdins[2], "resumes a forked copy") {
			t.Fatalf("attempt 3 stdin unexpected:\n%s", proc.stdins[2])
		}

		if _, err := e.Done(run, "escWork#3", wf.Submission{Output: json.RawMessage(`{"answer":"good","pass":true}`)}); err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, time.Second)
		st, err := e.Status(run)
		if err != nil || st.Phase != wf.RunEnded || st.Outcome != wf.Success || st.BudgetStop != "" {
			t.Fatalf("final status = %+v, %v (budget should not trip on 1650 <= 2000 delta tokens)", st, err)
		}
		for _, dg := range st.Degraded {
			if dg.Kind == wf.DegradedForkSessionMissing {
				t.Fatalf("unexpected DegradedForkSessionMissing on ephemeral Attempt 2 fallback: %+v", dg)
			}
		}
		if st.Tokens != 1650 {
			t.Fatalf("Status.Tokens = %d, want 1650 (1100 + 300 + 250)", st.Tokens)
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.TotalTokens != 1650 || rep.Total.UnitCount != 3 {
			t.Fatalf("Usage.Total = %+v, want 3 units totalling 1650 tokens", rep.Total)
		}
	})

	t.Run("sendback_ephemeral_leaf_reforks_upstream_while_persisted_leaf_takes_precedence_over_ForkFrom", func(t *testing.T) {
		runSendBackCase := func(t *testing.T, persist bool) (*ffScriptedProc, wf.RunStatus) {
			t.Helper()
			d := wf.New("esc-sendback-forkfrom")
			scout := wf.NewAgent[escScout, escOut](d)
			work := wf.NewAgent[escWork, escOut](d)
			verify := wf.NewCommand[escVerify](d, "make", "test")
			done := wf.NewTerminal[escDone](d, wf.Success)
			stop := wf.NewTerminal[escStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)

			scout.Dispatch(wf.ModelTier(wf.TierStandard), wf.OnFamily(wf.FamilyNamed("codex")))
			scout.Spec(wf.PromptText("scout"), wf.Attempts(1, scout.To(stop, "x")))
			scout.Then(scout.To(work, "to-work"))

			// work has Attempts(1) and ForkFrom(scout), plus an incoming Command.SendBack(Const(1)).
			work.Dispatch(wf.ModelTier(wf.TierStandard), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
			wf.MaxVisits(wf.Const(3), work.To(stop, "visits").Ends(wf.Stopped, "visits"))
			work.Spec(wf.PromptText("work"), wf.Attempts(1, work.To(stop, "x")))
			work.Then(work.To(verify, "to-verify"))

			sb := verify.SendBack(work, "test-failed", func(r wf.RunResult) []string { return []string{r.Stderr} }, wf.Const(1), verify.To(stop, "sb-spent"))
			verify.RouteExit(verify.To(done, "tests-green"), sb)

			shellRT := &escShellRuntime{failsLeft: 1}
			reg := wf.NewAdapters()
			if err := reg.Register(shellRT); err != nil {
				t.Fatal(err)
			}
			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			proc := newFFProc()
			threads := []string{"t-scout", "t-work-v1", "t-work-v2"}
			proc.onStart = func(idx, _ int, _ []string, out string) {
				_ = os.WriteFile(out, []byte(codexTurnStream(threads[idx-1], int64(500*idx), 0, 50)), 0o600)
			}

			var hlCfg *wf.HeadlessConfig
			if persist {
				hlCfg = &wf.HeadlessConfig{PersistLeafForks: true}
			}
			e := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           "r-sb-ff",
				StateRoot:       state,
				Workspace:       ws,
				Harness:         "claude",
				Headless:        hlCfg,
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			drv := &wf.RunDriver{
				Run:         run,
				Coordinator: wf.Coordinator{Harness: "claude", Session: "coord-sb"},
				Environ:     []string{"PATH=" + bin},
				SingleShot:  true,
				Out:         &bytes.Buffer{},
			}

			// 1. Scout runs fresh.
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, "escScout#1", wf.Submission{Output: json.RawMessage(`{"answer":"s"}`)}); err != nil {
				t.Fatal(err)
			}
			// 2. Work visit 1 runs, then verify (exit 1) triggers SendBack to work.
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, "escWork#1", wf.Submission{Output: json.RawMessage(`{"answer":"v1"}`)}); err != nil {
				t.Fatal(err)
			}
			// 3. Work visit 2 runs and succeeds.
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, "escWork#2", wf.Submission{Output: json.RawMessage(`{"answer":"v2"}`)}); err != nil {
				t.Fatal(err)
			}
			st, err := e.Status(run)
			if err != nil || st.Phase != wf.RunEnded || st.Outcome != wf.Success {
				t.Fatalf("final status = %+v, %v", st, err)
			}
			return proc, st
		}

		// Default Codex leaf fork: Visit 1 forks t-scout WITH --ephemeral even with SendBack remaining,
		// and Visit 2 cleanly re-forks upstream t-scout WITH --ephemeral at escalated effort=high (zero DegradedForkSessionMissing!).
		epProc, epSt := runSendBackCase(t, false)
		if !slices.Contains(epProc.argvs[1], "t-scout") || !slices.Contains(epProc.argvs[1], "model_reasoning_effort=medium") || !slices.Contains(epProc.argvs[1], "--ephemeral") {
			t.Fatalf("default work visit 1 argv = %q, want fork t-scout at medium WITH --ephemeral", epProc.argvs[1])
		}
		if !slices.Contains(epProc.argvs[2], "t-scout") || slices.Contains(epProc.argvs[2], "t-work-v1") || !slices.Contains(epProc.argvs[2], "model_reasoning_effort=high") || !slices.Contains(epProc.argvs[2], "--ephemeral") {
			t.Fatalf("default work visit 2 argv = %q, want re-fork upstream t-scout at high WITH --ephemeral", epProc.argvs[2])
		}
		if strings.Contains(epProc.stdins[2], "This turn resumes a forked copy of your prior session") {
			t.Fatalf("upstream fallback visit 2 stdin must not claim prior attempt is in session:\n%s", epProc.stdins[2])
		}
		for _, dg := range epSt.Degraded {
			if dg.Kind == wf.DegradedForkSessionMissing {
				t.Fatalf("unexpected DegradedForkSessionMissing on ephemeral SendBack fallback: %+v", dg)
			}
		}

		// PersistLeafForks=true: Visit 1 omits --ephemeral, and Visit 2 forks t-work-v1 (precedence over t-scout) at high effort!
		pProc, _ := runSendBackCase(t, true)
		if !slices.Contains(pProc.argvs[1], "t-scout") || slices.Contains(pProc.argvs[1], "--ephemeral") {
			t.Fatalf("persisted work visit 1 argv = %q, want fork t-scout WITHOUT --ephemeral", pProc.argvs[1])
		}
		if !slices.Contains(pProc.argvs[2], "t-work-v1") || slices.Contains(pProc.argvs[2], "t-scout") || !slices.Contains(pProc.argvs[2], "model_reasoning_effort=high") || slices.Contains(pProc.argvs[2], "--ephemeral") {
			t.Fatalf("persisted work visit 2 argv = %q, want fork t-work-v1 at high WITHOUT --ephemeral", pProc.argvs[2])
		}
		if !strings.Contains(pProc.stdins[2], "This turn resumes a forked copy of your prior session") {
			t.Fatalf("persisted work visit 2 stdin missing continuation preamble:\n%s", pProc.stdins[2])
		}
	})

	t.Run("claude_and_codex_writable_fork_with_shared_inline_and_cost_delta", func(t *testing.T) {
		assets := t.TempDir()
		const tmpl = "SHARED-IMPLEMENTER-SPEC\n\n{{@contract}}\n\n{{#if FORKED}}\nFORKED-FIX\n{{else}}\nFRESH-IMPL\n{{/if}}\n\n{{@submission}}\n"
		if err := os.WriteFile(filepath.Join(assets, "impl.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}

		runWritable := func(targetHarness, coordHarness string) (*ffScriptedProc, *wf.Engine, wf.RunID) {
			d := wf.New("esc-writable-" + targetHarness)
			d.Assets(assets)
			w := wf.NewAgent[escWork, escOut](d)
			done := wf.NewTerminal[escDone](d, wf.Success)
			stop := wf.NewTerminal[escStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)
			w.Dispatch(wf.ModelTier(wf.TierStrong), wf.Writable(), wf.OnFamily(wf.FamilyNamed(targetHarness)))
			w.Spec(wf.PromptTemplate("{assets}/impl.tmpl.md", wf.Forked()), wf.Attempts(2, w.To(stop, "x")).StartEffort("low"), chk)
			w.Then(w.To(done, "ok"))

			state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
			proc := newFFProc()
			proc.onStart = func(idx, _ int, _ []string, out string) {
				if targetHarness == "claude" {
					cost := "0.12"
					if idx == 2 {
						// Cumulative cost 0.30 => delta 0.18!
						cost = "0.30"
					}
					stream := `{"type":"result","subtype":"success","is_error":false,"total_cost_usd":` + cost + `,"usage":{"input_tokens":100,"output_tokens":40}}` + "\n"
					_ = os.WriteFile(out, []byte(stream), 0o600)
					return
				}
				_ = os.WriteFile(out, []byte(codexTurnStream(fmt.Sprintf("cx-w-%d", idx), 300, 0, 30)), 0o600)
			}
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           wf.RunID("r-w-" + targetHarness),
				StateRoot:       state,
				Workspace:       ws,
				Harness:         coordHarness,
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			drv := &wf.RunDriver{
				Run:         run,
				Coordinator: wf.Coordinator{Harness: coordHarness, Session: "c-w"},
				Environ:     []string{"PATH=" + bin},
				SingleShot:  true,
				Out:         &bytes.Buffer{},
			}
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if res, err := e.Done(run, "escWork#1", wf.Submission{Output: json.RawMessage(`{"pass":false}`)}); err != nil || res.Class != wf.Refused {
				t.Fatalf("attempt 1 Done = %+v, %v", res, err)
			}
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, "escWork#2", wf.Submission{Output: json.RawMessage(`{"pass":true}`)}); err != nil {
				t.Fatal(err)
			}
			e.DrainEndedHeadless(run, time.Second)
			return proc, e, run
		}

		// Claude WritableFork == true: attempt 2 forks attempt 1 at medium effort with FORKED=true.
		clProc, clEng, clRun := runWritable("claude", "codex")
		s1 := argAfter(clProc.argvs[0], "--session-id")
		if argAfter(clProc.argvs[0], "--effort") != "low" {
			t.Fatalf("claude attempt 1 argv = %q", clProc.argvs[0])
		}
		if argAfter(clProc.argvs[1], "--resume") != s1 || !slices.Contains(clProc.argvs[1], "--fork-session") || argAfter(clProc.argvs[1], "--effort") != "medium" {
			t.Fatalf("claude writable attempt 2 did not fork %s at medium: %q", s1, clProc.argvs[1])
		}
		if !strings.Contains(clProc.stdins[1], "SHARED-IMPLEMENTER-SPEC") || !strings.Contains(clProc.stdins[1], "FORKED-FIX") {
			t.Fatalf("claude forked retry lost spec or FORKED=true:\nargv=%q\nstdin=%s", clProc.argvs[1], clProc.stdins[1])
		}
		clUsage, err := clEng.Usage(clRun)
		if err != nil {
			t.Fatal(err)
		}
		// 0.12 + (0.30 - 0.12) = 0.30 total USD (not 0.42!).
		if !clUsage.Total.CostReported || math.Abs(clUsage.Total.CostUSD-0.30) > 1e-6 {
			t.Fatalf("claude forked retry CostUSD = %v (reported=%v), want 0.30", clUsage.Total.CostUSD, clUsage.Total.CostReported)
		}

		// Codex WritableFork == true: attempt 2 forks attempt 1 at medium effort with -C ws --add-dir state and FORKED=true!
		cxProc, _, _ := runWritable("codex", "claude")
		if !slices.Contains(cxProc.argvs[1], "fork") || !slices.Contains(cxProc.argvs[1], "cx-w-1") || !slices.Contains(cxProc.argvs[1], "--add-dir") || !slices.Contains(cxProc.argvs[1], "model_reasoning_effort=medium") {
			t.Fatalf("codex writable attempt 2 argv = %q, want writable fork of cx-w-1 at medium effort", cxProc.argvs[1])
		}
		if !strings.Contains(cxProc.stdins[1], "SHARED-IMPLEMENTER-SPEC") || !strings.Contains(cxProc.stdins[1], "FORKED-FIX") || !strings.Contains(cxProc.stdins[1], "resumes a forked copy") {
			t.Fatalf("codex writable forked retry stdin missing #shared or FORKED=true:\n%s", cxProc.stdins[1])
		}
	})

	t.Run("crashed_forked_retry_falls_back_to_fresh_session_on_recovery_restart", func(t *testing.T) {
		d := wf.New("esc-crash-fallback")
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		w.Dispatch(wf.ModelTier(wf.TierStandard), wf.OnFamily(wf.FamilyNamed("codex")))
		w.Spec(wf.PromptText("solve"), wf.Attempts(3, w.To(stop, "x")).StartEffort("low"), chk)
		w.Then(w.To(done, "ok"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			_ = os.WriteFile(out, []byte(codexTurnStream(fmt.Sprintf("cx-crash-%d", idx), 200, 0, 20)), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-crash",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c-crash"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			Out:         &bytes.Buffer{},
		}

		// Launch 1 (escWork#1): fresh at low, fails check -> LastRefusedUnit = "escWork#1".
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		_, _ = e.Done(run, "escWork#1", wf.Submission{Output: json.RawMessage(`{"pass":false}`)})

		// Launch 2 (escWork#2): forks cx-crash-1 at medium, then exits without calling wf done!
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(proc.argvs[1], "fork") || !slices.Contains(proc.argvs[1], "cx-crash-1") {
			t.Fatalf("launch 2 argv = %q, want fork cx-crash-1", proc.argvs[1])
		}

		// RunDriver sees exited headless child without done -> offers & answers RecoveryRestart -> Launch 3 (escWork#3).
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if proc.starts != 3 {
			t.Fatalf("starts = %d, want 3", proc.starts)
		}
		// Launch 3 MUST NOT fork cx-crash-1 or cx-crash-2 (no fork-crash loop), while keeping escalated effort=medium (k=1)!
		if slices.Contains(proc.argvs[2], "fork") || !slices.Contains(proc.argvs[2], "model_reasoning_effort=medium") {
			t.Fatalf("launch 3 after crashed fork argv = %q, want fresh launch at medium effort", proc.argvs[2])
		}
	})

	t.Run("ineligible_retry_candidate_with_ForkFrom_falls_back_fresh_not_stale_upstream", func(t *testing.T) {
		d := wf.New("esc-ineligible-retry-ff")
		scout := wf.NewAgent[escScout, escOut](d)
		work := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		scout.Dispatch(wf.ModelTier(wf.TierStandard), wf.OnFamily(wf.FamilyNamed("codex")))
		scout.Spec(wf.PromptText("scout"), wf.Attempts(1, scout.To(stop, "x")))
		scout.Then(scout.To(work, "to-work"))

		work.Dispatch(wf.ModelTier(wf.TierStandard), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
		work.Spec(wf.PromptText("work"), wf.Attempts(2, work.To(stop, "x")), chk)
		work.Then(work.To(done, "ok"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			switch idx {
			case 1:
				_ = os.WriteFile(out, []byte(codexTurnStream("t-scout-ok", 200, 0, 20)), 0o600)
			case 2:
				// Attempt 1 of work writes an empty stream (no thread_id) -> ineligible retry-fork candidate!
				_ = os.WriteFile(out, nil, 0o600)
			default:
				_ = os.WriteFile(out, []byte(codexTurnStream("t-work-fresh", 200, 0, 20)), 0o600)
			}
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs: []*wf.Def{d}, RunID: "r-inelig", StateRoot: state, Workspace: ws, Harness: "claude",
			Headless:        &wf.HeadlessConfig{PersistLeafForks: true},
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run: run, Coordinator: wf.Coordinator{Harness: "claude", Session: "c-in"},
			Environ: []string{"PATH=" + bin}, SingleShot: true, Out: &bytes.Buffer{},
		}
		_, _ = drv.Step(e)
		_, _ = e.Done(run, "escScout#1", wf.Submission{Output: json.RawMessage(`{"answer":"s","pass":true}`)})
		// Work attempt 1 forks t-scout-ok, then fails chk.
		_, _ = drv.Step(e)
		if !slices.Contains(proc.argvs[1], "t-scout-ok") {
			t.Fatalf("work attempt 1 argv = %q, want fork t-scout-ok", proc.argvs[1])
		}
		_, _ = e.Done(run, "escWork#1", wf.Submission{Output: json.RawMessage(`{"answer":"bad","pass":false}`)})

		// Work attempt 2 has retryCand="escWork#1" whose stream has no thread_id:
		// MUST fall back cleanly to a fresh session (and NOT fork stale t-scout-ok!).
		_, _ = drv.Step(e)
		if slices.Contains(proc.argvs[2], "fork") || slices.Contains(proc.argvs[2], "t-scout-ok") || !slices.Contains(proc.argvs[2], "model_reasoning_effort=high") {
			t.Fatalf("work attempt 2 argv = %q, want fresh launch at high effort without stale t-scout-ok", proc.argvs[2])
		}
	})
}

func TestEscalationOptOutsSQLiteFoldcheckAndReplay(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	chk := wf.Checkf("must-pass", func(out escOut, _ wf.Ctx) error {
		if !out.Pass {
			return fmt.Errorf("not passing")
		}
		return nil
	})

	runOptCase := func(t *testing.T, name string, modPol func(wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork], noEscRun, noForkRun bool) (argvs [][]string) {
		t.Helper()
		d := wf.New("esc-opt-" + name)
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		w.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyNamed("codex")))
		pol := wf.Attempts(2, w.To(stop, "x"))
		if modPol != nil {
			pol = modPol(pol)
		}
		w.Spec(wf.PromptText("opt"), pol, chk)
		w.Then(w.To(done, "ok"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		proc.onStart = func(idx, _ int, _ []string, out string) {
			_ = os.WriteFile(out, []byte(codexTurnStream(fmt.Sprintf("t-opt-%d", idx), 200, 0, 20)), 0o600)
		}
		mkEng := func() *wf.Engine {
			eng := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:              []*wf.Def{d},
				RunID:             "r-opt",
				StateRoot:         state,
				Workspace:         ws,
				Harness:           "claude",
				NoEscalateRetries: noEscRun,
				NoForkRetries:     noForkRun,
				HeadlessProcess:   proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(eng)
			return eng
		}
		e1 := mkEng()
		run, err := e1.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c-opt"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			Out:         &bytes.Buffer{},
		}
		if _, err := drv.Step(e1); err != nil {
			t.Fatal(err)
		}
		if res, err := e1.Done(run, "escWork#1", wf.Submission{Output: json.RawMessage(`{"pass":false}`)}); err != nil || res.Class != wf.Refused {
			t.Fatalf("Done 1 = %+v, %v", res, err)
		}

		// Reopen SQLite FileJournal mid-retry (SubmittedRefusals=1, LastRefusedUnit="escWork#1")
		// so state_cache v5 decode + foldcheck verify exact parity with full event fold.
		e2 := mkEng()
		if _, err := drv.Step(e2); err != nil {
			t.Fatal(err)
		}
		if _, err := e2.Done(run, "escWork#2", wf.Submission{Output: json.RawMessage(`{"pass":true}`)}); err != nil {
			t.Fatal(err)
		}

		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := wf.Replay(recs, d, filepath.Join(state, "runs", string(run)))
		if err != nil {
			t.Fatalf("Replay err: %v", err)
		}
		if rep.Stop.Kind != "ended" || len(rep.Differences) != 0 {
			t.Fatalf("Replay differences: %s", rep)
		}
		return proc.argvs
	}

	// 1. State .NoEscalate(): effort stays at TierStrong ("high") on retry, but retry-forking still forks t-opt-1!
	aNoEsc := runOptCase(t, "state-no-esc", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.NoEscalate()
	}, false, false)
	if !slices.Contains(aNoEsc[1], "fork") || !slices.Contains(aNoEsc[1], "t-opt-1") || !slices.Contains(aNoEsc[1], "model_reasoning_effort=high") {
		t.Fatalf("NoEscalate retry argv = %q, want fork t-opt-1 keeping effort=high", aNoEsc[1])
	}

	// 2. State .NoForkRetry(): effort escalates high -> xhigh, but launch 2 is fresh (no fork)!
	aNoFork := runOptCase(t, "state-no-fork", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.NoForkRetry()
	}, false, false)
	if slices.Contains(aNoFork[1], "fork") || !slices.Contains(aNoFork[1], "model_reasoning_effort=xhigh") {
		t.Fatalf("NoForkRetry retry argv = %q, want fresh launch at effort=xhigh", aNoFork[1])
	}

	// 3. Run --escalate-retries=false with .StartEffort("low"): step is NOT trapped at low — runs at declared TierStrong ("high") on both attempts!
	aRunNoEsc := runOptCase(t, "run-no-esc", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.StartEffort("low")
	}, true, false)
	if !slices.Contains(aRunNoEsc[0], "model_reasoning_effort=high") || !slices.Contains(aRunNoEsc[1], "model_reasoning_effort=high") {
		t.Fatalf("NoEscalateRetries=true should fall back to declared TierStrong=high on both attempts:\n0=%q\n1=%q", aRunNoEsc[0], aRunNoEsc[1])
	}

	// 4. Run --escalate-retries=false with explicit .Escalate(...) ladders (both effort-only and tier+effort):
	// bypasses the explicit ladder completely and retains declared TierStrong ("gpt-6.2-astra", "high") on both attempts!
	aRunNoExplicitEffort := runOptCase(t, "run-no-explicit-effort", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.Escalate(wf.EscalationStep{Effort: "low"}, wf.EscalationStep{Effort: "xhigh"})
	}, true, false)
	if !slices.Contains(aRunNoExplicitEffort[0], "gpt-6.2-astra") || !slices.Contains(aRunNoExplicitEffort[0], "model_reasoning_effort=high") ||
		!slices.Contains(aRunNoExplicitEffort[1], "gpt-6.2-astra") || !slices.Contains(aRunNoExplicitEffort[1], "model_reasoning_effort=high") {
		t.Fatalf("NoEscalateRetries=true must bypass explicit effort ladder and keep declared TierStrong=high:\n0=%q\n1=%q", aRunNoExplicitEffort[0], aRunNoExplicitEffort[1])
	}

	aRunNoExplicitTier := runOptCase(t, "run-no-explicit-tier", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.Escalate(
			wf.EscalationStep{Tier: wf.TierLight, Effort: "low"},
			wf.EscalationStep{Tier: wf.TierStandard, Effort: "medium"},
		)
	}, true, false)
	if !slices.Contains(aRunNoExplicitTier[0], "gpt-6.2-astra") || !slices.Contains(aRunNoExplicitTier[0], "model_reasoning_effort=high") ||
		!slices.Contains(aRunNoExplicitTier[1], "gpt-6.2-astra") || !slices.Contains(aRunNoExplicitTier[1], "model_reasoning_effort=high") {
		t.Fatalf("NoEscalateRetries=true must bypass explicit tier+effort ladder and keep declared TierStrong=(gpt-6.2-astra, high):\n0=%q\n1=%q", aRunNoExplicitTier[0], aRunNoExplicitTier[1])
	}

	// 5. Run --fork-retries=false with .StartEffort("low"): escalates low -> medium, fresh launch on retry!
	aRunNoFork := runOptCase(t, "run-no-fork", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.StartEffort("low")
	}, false, true)
	if !slices.Contains(aRunNoFork[0], "model_reasoning_effort=low") || slices.Contains(aRunNoFork[1], "fork") || !slices.Contains(aRunNoFork[1], "model_reasoning_effort=medium") {
		t.Fatalf("NoForkRetries=true argv:\n0=%q\n1=%q", aRunNoFork[0], aRunNoFork[1])
	}
}

func TestEscalationRetryForkParityAndDisableInteraction(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	runParityCase := func(t *testing.T, name string, mod func(wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork]) ([][]string, []wf.ForkCacheWarning) {
		t.Helper()
		d := wf.New("esc-parity-" + name)
		w := wf.NewAgent[escWork, escOut](d)
		done := wf.NewTerminal[escDone](d, wf.Success)
		stop := wf.NewTerminal[escStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)

		w.Dispatch(wf.OnFamily(wf.FamilyNamed("codex")), wf.ModelTier(wf.TierStrong))
		pol := mod(wf.Attempts(3, w.To(stop, "exhausted")))
		w.Spec(
			wf.PromptText("parity worker"),
			pol,
			wf.Checkf("pass", func(out escOut, _ wf.Ctx) error {
				if !out.Pass {
					return fmt.Errorf("need pass")
				}
				return nil
			}),
		)
		w.Then(w.To(done, "ok"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeStubBins(t)
		proc := newFFProc()
		// Parent context >= 4096 (5000 tokens), and every forked child reports 0 cached tokens.
		proc.onStart = func(idx, _ int, _ []string, out string) {
			_ = os.WriteFile(out, []byte(codexTurnStream(fmt.Sprintf("t-par-%d", idx), int64(5000*idx), 0, 50)), 0o600)
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-par",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			Headless:        &wf.HeadlessConfig{PersistLeafForks: true},
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		wf.SkipForkSessionVerify(e)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "claude", Session: "c-par"},
			Environ:     []string{"PATH=" + bin},
			SingleShot:  true,
			Out:         &bytes.Buffer{},
		}
		for i := 1; i <= 2; i++ {
			if _, err := drv.Step(e); err != nil {
				t.Fatal(err)
			}
			unitName := fmt.Sprintf("escWork#%d", i)
			res, err := e.Done(run, unitName, wf.Submission{Output: json.RawMessage(`{"pass":false}`)})
			if err != nil || res.Class != wf.Refused {
				t.Fatalf("Done %d = %+v, %v", i, res, err)
			}
		}
		if _, err := drv.Step(e); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, "escWork#3", wf.Submission{Output: json.RawMessage(`{"pass":true}`)}); err != nil {
			t.Fatal(err)
		}
		st, err := e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		return proc.argvs, st.ForkCacheWarnings
	}

	// Cross-effort retry-fork (low -> medium -> high) sets ForkCrossModel=true so a 0 turn-1 cache hit
	// on attempt 2 does NOT falsely trigger ForkCacheMiss / ForkCacheWarnings; attempt 3 still forks t-par-2.
	crossArgvs, crossWarnings := runParityCase(t, "cross-effort", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.StartEffort("low")
	})
	if len(crossWarnings) != 0 {
		t.Fatalf("cross-effort retry-fork unexpectedly recorded ForkCacheWarnings: %+v", crossWarnings)
	}
	if len(crossArgvs) != 3 || !slices.Contains(crossArgvs[1], "t-par-1") || !slices.Contains(crossArgvs[2], "t-par-2") {
		t.Fatalf("cross-effort retry-fork argvs = %q, want attempt 2 fork t-par-1 and attempt 3 fork t-par-2", crossArgvs)
	}

	// Same-model + same-effort retry-fork (NoEscalate) checks parity: 0 cache read against 5000 parent context
	// records ForkCacheWarnings without disabling forking, so attempt 3 STILL forks t-par-2 (and records escWork#3 too).
	sameArgvs, sameWarnings := runParityCase(t, "same-effort", func(p wf.RetryPolicy[escWork]) wf.RetryPolicy[escWork] {
		return p.NoEscalate()
	})
	if len(sameWarnings) != 2 || sameWarnings[0].Unit != "escWork#2" || sameWarnings[1].Unit != "escWork#3" {
		t.Fatalf("same-effort retry-fork ForkCacheWarnings = %+v, want [escWork#2, escWork#3]", sameWarnings)
	}
	if len(sameArgvs) != 3 || !slices.Contains(sameArgvs[1], "t-par-1") || !slices.Contains(sameArgvs[2], "t-par-2") {
		t.Fatalf("same-effort retry-fork argvs = %q, want attempt 2 fork t-par-1 and attempt 3 still fork t-par-2", sameArgvs)
	}
}
