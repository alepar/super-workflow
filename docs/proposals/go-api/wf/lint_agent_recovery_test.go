package wf_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	arWorker      struct{}
	arRecoverPrep struct{}
	arRecover     struct{}
	arFallback    struct{}
	arCleanup1    struct{}
	arCleanup2    struct{}
	arDone        struct{}
	arPartial     struct{}
	arStopped     struct{}
	arStalled     struct{}

	arChildWork struct{}
	arChildDone struct{}
	arChildFail struct{}

	arParentSub   struct{}
	arParentMap   struct{}
	arParentGraph struct{}
	arParentPool  struct{}
	arParentDone  struct{}
	arParentPart  struct{}
	arParentStop  struct{}

	arOut struct {
		OK bool `description:"whether the step recovered"`
	}
)

func assertHasRule(t *testing.T, ps []wf.Problem, want wf.RuleID) []wf.Problem {
	t.Helper()
	var matched []wf.Problem
	for _, p := range ps {
		if p.Rule == want {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		t.Fatalf("Lint() = %v, want at least one %q finding", ps, want)
	}
	return matched
}

func assertNoLintProblems(t *testing.T, d *wf.Def) {
	t.Helper()
	if ps := d.Lint(); len(ps) != 0 {
		t.Fatalf("Lint() = %v, want none", ps)
	}
}

func TestRuleAgentRecoveryRootCases(t *testing.T) {
	t.Run("root agent to Stopped or Stalled fails with GraphRecovery and deprecated NoRecovery", func(t *testing.T) {
		for _, useDeprecated := range []bool{false, true} {
			d := wf.New("ar-root-stop")
			w := wf.NewAgent[arWorker, arOut](d)
			done := wf.NewTerminal[arDone](d, wf.Success)
			stopped := wf.NewTerminal[arStopped](d, wf.Stopped)
			stalled := wf.NewTerminal[arStalled](d, wf.Stalled)
			p := wf.Retry[arWorker](wf.Const(2), w.To(stopped, "gave up")).
				NoProgressAfter(1).
				OnStalled(w.To(stalled, "stalled")).
				OnClass(wf.Blocked, w.To(stopped, "blocked"))
			if useDeprecated {
				p = p.NoRecovery()
			} else {
				p = p.GraphRecovery()
			}
			w.Spec(wf.PromptText("work"), p)
			w.Then(w.To(done, "ok"))

			matched := assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
			if len(matched) != 3 {
				t.Fatalf("got %d agent-recovery findings (%v), want 3 (exhausted, stalled, on blocked)", len(matched), matched)
			}
		}
	})

	t.Run("direct jump to Success or Partial terminal fails without a non-terminal recovery step", func(t *testing.T) {
		for _, outcome := range []wf.Outcome{wf.Success, wf.Partial} {
			t.Run(string(outcome), func(t *testing.T) {
				d := wf.New("ar-direct-" + string(outcome))
				w := wf.NewAgent[arWorker, arOut](d)
				done := wf.NewTerminal[arDone](d, wf.Success)
				target := wf.State(done)
				if outcome == wf.Partial {
					target = wf.NewTerminal[arPartial](d, wf.Partial)
				}
				w.Spec(
					wf.PromptText("work"),
					wf.Retry[arWorker](wf.Const(1), w.To(target, "failed")).
						OnClass(wf.Blocked, w.To(target, "blocked")).
						GraphRecovery(),
				)
				w.Then(w.To(done, "ok"))

				matched := assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
				if len(matched) != 2 {
					t.Fatalf("got %d agent-recovery findings (%v), want 2", len(matched), matched)
				}
			})
		}
	})

	t.Run("root agent to doomed cleanup and doomed cycle fails", func(t *testing.T) {
		d := wf.New("ar-doomed-cycle")
		w := wf.NewAgent[arWorker, arOut](d)
		c1 := wf.NewCompute[arCleanup1, bool](d, func(wf.Ctx) (bool, error) { return true, nil })
		c2 := wf.NewCompute[arCleanup2, bool](d, func(wf.Ctx) (bool, error) { return false, nil })
		done := wf.NewTerminal[arDone](d, wf.Success)
		stopped := wf.NewTerminal[arStopped](d, wf.Stopped)

		w.Spec(
			wf.PromptText("work"),
			wf.Retry[arWorker](wf.Const(1), w.To(c1, "cleanup")).
				OnClass(wf.Blocked, w.To(c1, "blocked cleanup")).
				GraphRecovery(),
		)
		w.Then(w.To(done, "ok"))

		toC2 := c1.To(c2, "step 2")
		c1.Then(toC2)
		backToC1 := c2.To(c1, "loop")
		toStop := c2.To(stopped, "stop")
		c2.Route(func(again bool, _ wf.Ctx) wf.Edge[arCleanup2] {
			if again {
				return backToC1
			}
			return toStop
		}, backToC1, toStop)

		matched := assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		if len(matched) != 2 {
			t.Fatalf("got %d agent-recovery findings (%v), want 2", len(matched), matched)
		}
	})

	t.Run("unoverridden Def.OnFailure and Def.OnFailureAs to Stopped fails naming default route", func(t *testing.T) {
		d := wf.New("ar-default-blocked")
		w := wf.NewAgent[arWorker, arOut](d)
		rec := wf.NewAgent[arRecover, arOut](d)
		done := wf.NewTerminal[arDone](d, wf.Success)
		stopped := wf.NewTerminal[arStopped](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stopped)
		d.OnFailureAs(wf.Uncertain, wf.Blocked)

		w.Spec(wf.PromptText("work"), wf.Retry[arWorker](wf.Const(2), w.To(rec, "exhausted")).GraphRecovery())
		w.Then(w.To(done, "ok"))

		rec.Spec(wf.PromptText("recover"), wf.Retry[arRecover](wf.Const(1), rec.To(stopped, "recover failed")))
		recOK, recStop := rec.To(done, "recovered"), rec.To(stopped, "gave up")
		rec.Route(func(o arOut, _ wf.Ctx) wf.Edge[arRecover] {
			if o.OK {
				return recOK
			}
			return recStop
		}, recOK, recStop)

		matched := assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		var msgs []string
		for _, p := range matched {
			msgs = append(msgs, p.Msg)
		}
		joined := strings.Join(msgs, "\n")
		if !strings.Contains(joined, "default blocked route") || !strings.Contains(joined, "default uncertain route") {
			t.Fatalf("findings = %q, want both default blocked route and default uncertain route named", joined)
		}
	})

	t.Run("self-targeted failure edge fails RuleAgentRecovery in Def.Lint", func(t *testing.T) {
		d := wf.New("ar-self-edge")
		w := wf.NewAgent[arWorker, arOut](d)
		done := wf.NewTerminal[arDone](d, wf.Success)
		self := w.To(w, "retry self")
		w.Spec(
			wf.PromptText("work"),
			wf.Retry[arWorker](wf.Const(1), self).OnClass(wf.Blocked, self).GraphRecovery(),
		)
		w.Then(w.To(done, "ok"))

		matched := assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		if len(matched) != 1 || !strings.Contains(matched[0].Msg, "targets arWorker itself") {
			t.Fatalf("self-target finding = %v, want 1 self-target finding", matched)
		}
	})

	t.Run("RetryRoute candidates must all reach non-terminal recovery", func(t *testing.T) {
		makeDef := func(badMode string) *wf.Def {
			d := wf.New("ar-retry-route")
			w := wf.NewAgent[arWorker, arOut](d)
			rec := wf.NewAgent[arRecover, arOut](d)
			fb := wf.NewCompute[arFallback, string](d, func(wf.Ctx) (string, error) { return "degraded", nil })
			done := wf.NewTerminal[arDone](d, wf.Success)
			partial := wf.NewTerminal[arPartial](d, wf.Partial)
			stopped := wf.NewTerminal[arStopped](d, wf.Stopped)

			toRec := w.To(rec, "recover")
			toFB := w.To(fb, "degraded")
			cands := []wf.Edge[arWorker]{toRec, toFB}
			switch badMode {
			case "stop":
				cands = append(cands, w.To(stopped, "stop"))
			case "direct-partial":
				cands = append(cands, w.To(partial, "direct partial"))
			}

			w.Spec(
				wf.PromptText("work"),
				wf.RetryRoute[arWorker](wf.Const(1), func(wf.Ctx) wf.Edge[arWorker] { return toRec }, cands...).
					OnClass(wf.Blocked, w.To(rec, "blocked")).
					GraphRecovery(),
			)
			w.Then(w.To(done, "ok"))
			fb.Then(fb.To(partial, "partial"))

			rec.Spec(wf.PromptText("recover"), wf.Retry[arRecover](wf.Const(1), rec.To(stopped, "rec stop")).OnClass(wf.Blocked, rec.To(stopped, "rec blocked")))
			rec.Then(rec.To(done, "recovered"))
			return d
		}

		assertNoLintProblems(t, makeDef(""))
		assertHasRule(t, makeDef("stop").Lint(), wf.RuleAgentRecovery)
		assertHasRule(t, makeDef("direct-partial").Lint(), wf.RuleAgentRecovery)
	})

	t.Run("dedicated recovery node in graph passes", func(t *testing.T) {
		d := wf.New("ar-dedicated-recovery")
		w := wf.NewAgent[arWorker, arOut](d)
		prep := wf.NewCompute[arRecoverPrep, string](d, func(wf.Ctx) (string, error) { return "ctx", nil })
		rec := wf.NewAgent[arRecover, arOut](d)
		done := wf.NewTerminal[arDone](d, wf.Success)
		stopped := wf.NewTerminal[arStopped](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stopped)

		w.Spec(
			wf.PromptText("work"),
			wf.Retry[arWorker](wf.Const(2), w.To(prep, "exhausted")).
				OnClass(wf.Blocked, w.To(prep, "blocked")).
				GraphRecovery(),
		)
		w.Then(w.To(done, "ok"))
		prep.Then(prep.To(rec, "prepared"))

		// TaskRecover keeps default coordinator recovery, and can either deliver or stop.
		rec.Spec(wf.PromptText("recover"), wf.Retry[arRecover](wf.Const(1), rec.To(stopped, "recover failed")))
		recOK, recStop := rec.To(done, "recovered"), rec.To(stopped, "unrecoverable")
		rec.Route(func(o arOut, _ wf.Ctx) wf.Edge[arRecover] {
			if o.OK {
				return recOK
			}
			return recStop
		}, recOK, recStop)

		assertNoLintProblems(t, d)
	})

	t.Run("unreachable class edge to Stopped is skipped", func(t *testing.T) {
		d := wf.New("ar-unreachable-class")
		w := wf.NewAgent[arWorker, arOut](d)
		rec := wf.NewAgent[arRecover, arOut](d)
		done := wf.NewTerminal[arDone](d, wf.Success)
		stopped := wf.NewTerminal[arStopped](d, wf.Stopped)

		unreach := w.To(stopped, "no observations").Unreachable("inline prompt has no observations")
		w.Spec(
			wf.PromptText("work"),
			wf.Retry[arWorker](wf.Const(2), w.To(rec, "exhausted")).
				OnClass(wf.Blocked, w.To(rec, "blocked")).
				OnClass(wf.Unavailable, unreach).
				GraphRecovery(),
		)
		w.Then(w.To(done, "ok"))

		rec.Spec(wf.PromptText("recover"), wf.Retry[arRecover](wf.Const(1), rec.To(stopped, "rec stop")).OnClass(wf.Blocked, rec.To(stopped, "rec blocked")))
		rec.Then(rec.To(done, "recovered"))

		assertNoLintProblems(t, d)
	})

	t.Run("composite continuation edges reflect real child eligibility", func(t *testing.T) {
		t.Run("static Map whose child only stops cannot deliver through met", func(t *testing.T) {
			kid := wf.New("ar-only-stops")
			cf := wf.NewTerminal[arChildFail](kid, wf.Stopped)
			wf.Yield(cf, func(wf.Ctx) arOut { return arOut{} })
			stopChild := wf.Typed[string, arOut](kid)

			d := wf.New("ar-ineligible-map-met")
			w := wf.NewAgent[arWorker, arOut](d)
			m := wf.NewMap[arParentMap](d, wf.FromValues("a"), func(s string) string { return s }, stopChild)
			done := wf.NewTerminal[arDone](d, wf.Success)
			stop := wf.NewTerminal[arStopped](d, wf.Stopped)

			w.Spec(wf.PromptText("work"), wf.Retry[arWorker](wf.Const(1), w.To(m, "recover")).OnClass(wf.Blocked, w.To(m, "blocked")).GraphRecovery())
			w.Then(w.To(done, "ok"))
			m.Join(wf.AllOK(), m.To(done, "impossible met"), m.To(stop, "always fails"))

			assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		})

		t.Run("static Map whose child never stops cannot deliver through partial", func(t *testing.T) {
			kid := wf.New("ar-only-succeeds")
			co := wf.NewTerminal[arChildDone](kid, wf.Success)
			wf.Yield(co, func(wf.Ctx) arOut { return arOut{OK: true} })
			okChild := wf.Typed[string, arOut](kid)

			d := wf.New("ar-ineligible-map-partial")
			w := wf.NewAgent[arWorker, arOut](d)
			m := wf.NewMap[arParentMap](d, wf.FromValues("a"), func(s string) string { return s }, okChild)
			done := wf.NewTerminal[arDone](d, wf.Success)
			stop := wf.NewTerminal[arStopped](d, wf.Stopped)

			w.Spec(wf.PromptText("work"), wf.Retry[arWorker](wf.Const(1), w.To(m, "recover")).OnClass(wf.Blocked, w.To(m, "blocked")).GraphRecovery())
			w.Then(w.To(done, "ok"))
			m.Join(wf.AllSettled(), m.To(stop, "always met"), m.To(done, "impossible partial"))

			assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		})

		t.Run("Sub exit for unreachable child terminal does not make Sub deliverable", func(t *testing.T) {
			kid := wf.New("ar-sub-unreach-ok")
			cc := wf.NewCompute[arCleanup1, bool](kid, func(wf.Ctx) (bool, error) { return false, nil })
			co := wf.NewTerminal[arChildDone](kid, wf.Success)
			cf := wf.NewTerminal[arChildFail](kid, wf.Stopped)
			toOK := cc.To(co, "never").Unreachable("never succeeds")
			toFail := cc.To(cf, "always fails")
			cc.Route(func(ok bool, _ wf.Ctx) wf.Edge[arCleanup1] {
				if ok {
					return toOK
				}
				return toFail
			}, toOK, toFail)
			wf.Yield(co, func(wf.Ctx) arOut { return arOut{OK: true} })
			wf.Yield(cf, func(wf.Ctx) arOut { return arOut{} })
			subChild := wf.Typed[string, arOut](kid)

			d := wf.New("ar-ineligible-sub-exit")
			w := wf.NewAgent[arWorker, arOut](d)
			sub := wf.NewSub[arParentSub](d, subChild, func(wf.Ctx) string { return "x" })
			done := wf.NewTerminal[arDone](d, wf.Success)
			stop := wf.NewTerminal[arStopped](d, wf.Stopped)

			w.Spec(wf.PromptText("work"), wf.Retry[arWorker](wf.Const(1), w.To(sub, "recover")).OnClass(wf.Blocked, w.To(sub, "blocked")).GraphRecovery())
			w.Then(w.To(done, "ok"))
			sub.Exits(
				wf.OnExit[arChildDone](sub.To(done, "unreachable ok")),
				wf.OnExit[arChildFail](sub.To(stop, "always stop")),
			)

			assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		})
	})
}

func makeGraphRecoveryChild(name string) wf.Child[string, arOut] {
	d := wf.New(name)
	w := wf.NewAgent[arChildWork, arOut](d)
	ok := wf.NewTerminal[arChildDone](d, wf.Success)
	fail := wf.NewTerminal[arChildFail](d, wf.Stopped)
	d.OnFailure(wf.Blocked, fail)
	w.Spec(wf.PromptText("child"), wf.Retry[arChildWork](wf.Const(1), w.To(fail, "failed")).GraphRecovery())
	w.Then(w.To(ok, "ok"))
	wf.Yield(ok, func(c wf.Ctx) arOut { return wf.OutputOf(c, w) })
	wf.Yield(fail, func(wf.Ctx) arOut { return arOut{} })
	return wf.Typed[string, arOut](d)
}

func TestRuleAgentRecoveryCompositeParentCases(t *testing.T) {
	t.Run("standalone child lint without parent fails", func(t *testing.T) {
		ch := makeGraphRecoveryChild("ar-standalone-child")
		assertHasRule(t, ch.Def().Lint(), wf.RuleAgentRecovery)
	})

	t.Run("child agent jumping directly to child Success terminal fails even under recovering parent", func(t *testing.T) {
		kid := wf.New("ar-child-direct-ok")
		w := wf.NewAgent[arChildWork, arOut](kid)
		ok := wf.NewTerminal[arChildDone](kid, wf.Success)
		w.Spec(wf.PromptText("child"), wf.Retry[arChildWork](wf.Const(1), w.To(ok, "failed")).OnClass(wf.Blocked, w.To(ok, "blocked")).GraphRecovery())
		w.Then(w.To(ok, "ok"))
		wf.Yield(ok, func(wf.Ctx) arOut { return arOut{} })
		ch := wf.Typed[string, arOut](kid)

		d := wf.New("ar-parent-of-direct-ok")
		m := wf.NewMap[arParentMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, ch)
		pool := wf.NewCompute[arParentPool, int](d, func(c wf.Ctx) (int, error) {
			return len(wf.Joined(c, m).Items), nil
		})
		done := wf.NewTerminal[arParentDone](d, wf.Success)
		m.Join(wf.AllSettled(), m.To(pool, "met"), m.To(pool, "partial"))
		pool.Then(pool.To(done, "done"))

		assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
	})

	t.Run("Map join policies check actual child-failure outcome edges", func(t *testing.T) {
		t.Run("AllSettled both met and partial to collector passes (Scout shape)", func(t *testing.T) {
			ch := makeGraphRecoveryChild("ar-map-ok-child")
			d := wf.New("ar-map-ok")
			m := wf.NewMap[arParentMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, ch)
			pool := wf.NewCompute[arParentPool, int](d, func(c wf.Ctx) (int, error) {
				return len(wf.Joined(c, m).Items), nil
			})
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			m.Join(wf.AllSettled(), m.To(pool, "all settled"), m.To(pool, "some failed"))
			pool.Then(pool.To(done, "collected"))

			assertNoLintProblems(t, d)
		})

		t.Run("AllOK partial to Stopped fails", func(t *testing.T) {
			ch := makeGraphRecoveryChild("ar-map-fail-child")
			d := wf.New("ar-map-fail")
			m := wf.NewMap[arParentMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, ch)
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			stop := wf.NewTerminal[arParentStop](d, wf.Stopped)
			m.Join(wf.AllOK(), m.To(done, "all ok"), m.To(stop, "failed"))

			matched := assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
			if !slices.ContainsFunc(matched, func(p wf.Problem) bool {
				return p.Path == "ar-map-fail/ar-map-fail-child/arChildWork"
			}) {
				t.Fatalf("findings = %v, want path ar-map-fail/ar-map-fail-child/arChildWork", matched)
			}
		})

		t.Run("dynamic Requery AllSettled requires met as well as partial because re-admitted key can succeed", func(t *testing.T) {
			build := func(metDelivers bool) *wf.Def {
				ch := makeGraphRecoveryChild("ar-map-requery-child")
				d := wf.New("ar-map-requery")
				obs := wf.Observe[[]string]("bd", "ready", nil)
				m := wf.NewMap[arParentMap](d, wf.FromObservation(obs), func(s string) string { return s }, ch).Requery()
				pool := wf.NewCompute[arParentPool, int](d, func(c wf.Ctx) (int, error) {
					return len(wf.Joined(c, m).Items), nil
				})
				done := wf.NewTerminal[arParentDone](d, wf.Success)
				var metTarget wf.State = done
				if !metDelivers {
					metTarget = wf.NewTerminal[arParentStop](d, wf.Stopped)
				}
				m.Join(wf.AllSettled(), m.To(metTarget, "met"), m.To(pool, "partial"))
				pool.Then(pool.To(done, "recovered"))
				return d
			}

			assertHasRule(t, build(false).Lint(), wf.RuleAgentRecovery)
			assertNoLintProblems(t, build(true))
		})

		t.Run("static Quorum checks whether remaining items can still meet quorum", func(t *testing.T) {
			build := func(items []string, metDelivers bool) *wf.Def {
				ch := makeGraphRecoveryChild("ar-map-quorum-child")
				d := wf.New("ar-map-quorum")
				m := wf.NewMap[arParentMap](d, wf.FromValues(items...), func(s string) string { return s }, ch)
				pool := wf.NewCompute[arParentPool, int](d, func(c wf.Ctx) (int, error) {
					return len(wf.Joined(c, m).Items), nil
				})
				done := wf.NewTerminal[arParentDone](d, wf.Success)
				var metTarget wf.State = pool
				if !metDelivers {
					metTarget = wf.NewTerminal[arParentStop](d, wf.Stopped)
				}
				m.Join(wf.Quorum(2), m.To(metTarget, "quorum met"), m.To(pool, "quorum missed"))
				pool.Then(pool.To(done, "done"))
				return d
			}

			// 2 items with Quorum(2): 1 failure makes met impossible, so partial -> pool recovers.
			assertNoLintProblems(t, build([]string{"a", "b"}, false))
			// 3 items with Quorum(2): 1 failure can still take met, so met -> stop fails.
			assertHasRule(t, build([]string{"a", "b", "c"}, false).Lint(), wf.RuleAgentRecovery)
			assertNoLintProblems(t, build([]string{"a", "b", "c"}, true))
		})
	})

	t.Run("SpawnGraph checks actual met vs partial eligibility per join and sibling policy", func(t *testing.T) {
		buildParent := func(name string, join wf.JoinPolicy, sib wf.SiblingPolicy, metDelivers, partialDelivers bool) *wf.Def {
			ch := makeGraphRecoveryChild(name + "-child")
			d := wf.New(name)
			g := wf.NewSpawnGraph[arParentGraph](d, func(wf.Ctx) (wf.GraphSpec, error) {
				return wf.GraphSpec{Nodes: []wf.NodeSpec{{ID: "n1", Template: "seat", Input: "x"}}}, nil
			})
			g.Template("seat", ch.Def())
			g.Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 2})
			if sib != 0 {
				g.OnSiblingFailure(sib)
			}
			pool := wf.NewCompute[arParentPool, int](d, func(c wf.Ctx) (int, error) {
				return len(wf.GraphJoined(c, g).Completed), nil
			})
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			var stop *wf.Terminal[arParentStop]
			needStop := !metDelivers || !partialDelivers
			if needStop {
				stop = wf.NewTerminal[arParentStop](d, wf.Stopped)
			}
			var metTarget wf.State = pool
			if !metDelivers {
				metTarget = stop
			}
			var partialTarget wf.State = pool
			if !partialDelivers {
				partialTarget = stop
			}
			g.Join(join, g.To(metTarget, "met"), g.To(partialTarget, "partial"))
			pool.Then(pool.To(done, "done"))
			return d
		}

		// AllSettled + ContinueSiblings: failed child settles onto met, never partial.
		assertNoLintProblems(t, buildParent("ar-sg-settled-cont-ok", wf.AllSettled(), wf.ContinueSiblings, true, false))
		assertHasRule(t, buildParent("ar-sg-settled-cont-bad", wf.AllSettled(), wf.ContinueSiblings, false, true).Lint(), wf.RuleAgentRecovery)

		// AllOK: failed child settles onto partial, never met.
		assertHasRule(t, buildParent("ar-sg-allok-stop", wf.AllOK(), wf.ContinueSiblings, true, false).Lint(), wf.RuleAgentRecovery)
		assertNoLintProblems(t, buildParent("ar-sg-allok-rec", wf.AllOK(), wf.ContinueSiblings, false, true))

		// AllSettled + CancelSiblings: failed child settles onto partial, never met.
		assertHasRule(t, buildParent("ar-sg-cancel-stop", wf.AllSettled(), wf.CancelSiblings, true, false).Lint(), wf.RuleAgentRecovery)
		assertNoLintProblems(t, buildParent("ar-sg-cancel-rec", wf.AllSettled(), wf.CancelSiblings, false, true))
	})

	t.Run("Sub OnExit to recovery passes; OnExit to Stopped fails; shared child requires all hosts to recover", func(t *testing.T) {
		t.Run("OnExit to recovery passes", func(t *testing.T) {
			ch := makeGraphRecoveryChild("ar-sub-ok-child")
			d := wf.New("ar-sub-ok")
			sub := wf.NewSub[arParentSub](d, ch, func(wf.Ctx) string { return "x" })
			rec := wf.NewAgent[arRecover, arOut](d)
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			stop := wf.NewTerminal[arParentStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)

			sub.Exits(
				wf.OnExit[arChildDone](sub.To(done, "child ok")),
				wf.OnExit[arChildFail](sub.To(rec, "child failed")),
			)
			rec.Spec(wf.PromptText("recover"), wf.Retry[arRecover](wf.Const(1), rec.To(stop, "gave up")))
			recOK, recStop := rec.To(done, "recovered"), rec.To(stop, "unrecoverable")
			rec.Route(func(o arOut, _ wf.Ctx) wf.Edge[arRecover] {
				if o.OK {
					return recOK
				}
				return recStop
			}, recOK, recStop)

			assertNoLintProblems(t, d)
		})

		t.Run("OnExit to Stopped fails", func(t *testing.T) {
			ch := makeGraphRecoveryChild("ar-sub-stop-child")
			d := wf.New("ar-sub-stop")
			sub := wf.NewSub[arParentSub](d, ch, func(wf.Ctx) string { return "x" })
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			stop := wf.NewTerminal[arParentStop](d, wf.Stopped)
			sub.Exits(
				wf.OnExit[arChildDone](sub.To(done, "child ok")),
				wf.OnExit[arChildFail](sub.To(stop, "child failed")),
			)

			assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		})

		t.Run("shared child hosted by two Subs fails if one host stops", func(t *testing.T) {
			type arParentSub2 struct{}
			ch := makeGraphRecoveryChild("ar-sub-shared-child")
			d := wf.New("ar-sub-shared")
			sub1 := wf.NewSub[arParentSub](d, ch, func(wf.Ctx) string { return "1" })
			sub2 := wf.NewSub[arParentSub2](d, ch, func(wf.Ctx) string { return "2" })
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			part := wf.NewTerminal[arParentPart](d, wf.Partial)
			stop := wf.NewTerminal[arParentStop](d, wf.Stopped)

			sub1.Exits(
				wf.OnExit[arChildDone](sub1.To(sub2, "next")),
				wf.OnExit[arChildFail](sub1.To(part, "handled")),
			)
			sub2.Exits(
				wf.OnExit[arChildDone](sub2.To(done, "done")),
				wf.OnExit[arChildFail](sub2.To(stop, "unhandled")),
			)

			assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
		})
	})
}

func TestGraphRecoveryHashAndInspectParityWithDeprecatedNoRecovery(t *testing.T) {
	build := func(mode string) *wf.Def {
		d := wf.New("ar-hash-parity")
		w := wf.NewAgent[arWorker, arOut](d)
		rec := wf.NewAgent[arRecover, arOut](d)
		done := wf.NewTerminal[arDone](d, wf.Success)
		stopped := wf.NewTerminal[arStopped](d, wf.Stopped)

		p := wf.Retry[arWorker](wf.Const(2), w.To(rec, "exhausted")).OnClass(wf.Blocked, w.To(rec, "blocked"))
		switch mode {
		case "graph":
			p = p.GraphRecovery()
		case "deprecated":
			p = p.NoRecovery()
		}
		w.Spec(wf.PromptText("work"), p)
		w.Then(w.To(done, "ok"))

		rec.Spec(wf.PromptText("recover"), wf.Retry[arRecover](wf.Const(1), rec.To(stopped, "gave up")).OnClass(wf.Blocked, rec.To(stopped, "blocked")))
		rec.Then(rec.To(done, "recovered"))
		return d
	}

	dGraph := build("graph")
	dDepr := build("deprecated")
	dCoord := build("coordinator")

	assertNoLintProblems(t, dGraph)
	assertNoLintProblems(t, dDepr)
	assertNoLintProblems(t, dCoord)

	if dGraph.Hash() != dDepr.Hash() {
		t.Fatalf("GraphRecovery hash %s != NoRecovery hash %s", dGraph.Hash(), dDepr.Hash())
	}
	if dGraph.Hash() == dCoord.Hash() {
		t.Fatalf("GraphRecovery hash %s == default coordinator recovery hash", dGraph.Hash())
	}
	if got := wf.Inspect(dGraph).States[0].Retry.Recovery; got {
		t.Fatalf("GraphRecovery RetryView.Recovery = %v, want false", got)
	}
	if got := wf.Inspect(dCoord).States[0].Retry.Recovery; !got {
		t.Fatalf("default RetryView.Recovery = %v, want true", got)
	}
}

func TestCoordinatorGraphRecoveryReview(t *testing.T) {
	t.Run("direct success is not recovery", func(t *testing.T) {
		d := wf.New("review-direct-success")
		w := wf.NewAgent[arWorker, arOut](d)
		done := wf.NewTerminal[arDone](d, wf.Success)
		w.Spec(wf.PromptText("work"), wf.Retry[arWorker](wf.Const(1), w.To(done, "failed")).OnClass(wf.Blocked, w.To(done, "blocked")).GraphRecovery())
		w.Then(w.To(done, "ok"))
		assertHasRule(t, d.Lint(), wf.RuleAgentRecovery)
	})
	for _, join := range []struct {
		name   string
		policy wf.JoinPolicy
	}{
		{"all-settled", wf.AllSettled()},
		{"all-ok", wf.AllOK()},
	} {
		t.Run(join.name+" partial recovers", func(t *testing.T) {
			ch := makeGraphRecoveryChild("review-map-child")
			d := wf.New("review-map")
			m := wf.NewMap[arParentMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, ch)
			pool := wf.NewCompute[arParentPool, int](d, func(c wf.Ctx) (int, error) {
				return len(wf.Joined(c, m).Items), nil
			})
			done := wf.NewTerminal[arParentDone](d, wf.Success)
			stop := wf.NewTerminal[arParentStop](d, wf.Stopped)
			m.Join(join.policy, m.To(stop, "all succeeded"), m.To(pool, "recover failed seats"))
			pool.Then(pool.To(done, "recovered"))
			assertNoLintProblems(t, d)
		})
	}
}
