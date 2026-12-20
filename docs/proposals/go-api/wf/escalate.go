package wf

import (
	"slices"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// escalationIndex is the verifier-failure escalation index k for in at state n:
// 0 on an initial attempt, incremented by each submitted validation refusal on
// this visit and by any SendBack/Reject return round that entered this visit.
// Transient aborts, lease losses, Stale reissues, Unavailable backoffs, and
// Blocked recovery restarts leave k unchanged.
func escalationIndex(in *instance, n *node) int {
	if in == nil {
		return 0
	}
	k := in.SubmittedRefusals
	if n != nil {
		if r := in.ReturnedTo[n.name]; r != nil {
			k += max(r.Round, 1)
		}
	}
	return k
}

// applyEscalationHints applies an explicit RetryPolicy.Escalate ladder rung
// before spawnDispatch resolves tiers and model maps. On the initial attempt
// (k <= 0), SpawnGraph per-node Model/Tier/Effort overrides take precedence
// over rung 0.
func applyEscalationHints(h DispatchHints, r *retryData, k int, noEscalateRun bool, ov nodeOverrides) DispatchHints {
	if noEscalateRun || r == nil || len(r.escalate) == 0 {
		return h
	}
	idx := min(max(k, 0), len(r.escalate)-1)
	rung := r.escalate[idx]
	if k <= 0 {
		if rung.Tier != "" && !ov.modelOrTier {
			h.Tier = rung.Tier
			h.Model = ""
			if !ov.effort {
				h.Effort = ""
			}
		}
		if rung.Effort != "" && !ov.effort {
			h.Effort = rung.Effort
		}
		return h
	}
	if rung.Tier != "" {
		h.Tier = rung.Tier
		h.Model = ""
		h.Effort = ""
	}
	if rung.Effort != "" {
		h.Effort = rung.Effort
	}
	return h
}

// applyDefaultEffortEscalation applies RetryPolicy.StartEffort and automatic
// upward effort escalation along target's effort ladder after spawnDispatch.
// When nodeEffort is true, a SpawnGraph NodeSpec.Effort override wins over
// StartEffort on k == 0 and serves as the escalation base on k >= 1.
func applyDefaultEffortEscalation(d DispatchHints, r *retryData, k int, target string, headless, noEscalateRun, nodeEffort bool) DispatchHints {
	if noEscalateRun {
		return d
	}
	if r != nil && (len(r.escalate) > 0 || r.noEscalate) {
		return d
	}
	ladder := harness.EffortLadder(target, headless)
	if len(ladder) == 0 {
		return d
	}
	base := d.Effort
	hasStart := r != nil && r.startEffort != "" && !nodeEffort
	if hasStart {
		base = r.startEffort
	}
	if base == "" {
		return d
	}
	if k <= 0 {
		if hasStart {
			d.Effort = snapEffort(base, ladder)
		}
		return d
	}
	topRank := effortRank(ladder[len(ladder)-1])
	if baseRank := effortRank(base); baseRank >= 0 && topRank >= 0 && baseRank >= topRank {
		d.Effort = base
		return d
	}
	snapped := snapEffort(base, ladder)
	idx := slices.Index(ladder, snapped)
	if idx < 0 {
		idx = 0
	}
	d.Effort = ladder[min(idx+k, len(ladder)-1)]
	return d
}

func effortRank(e string) int {
	return slices.Index(dispatchEfforts, e)
}

// snapEffort returns the highest effort in ladder whose canonical rank is <=
// base's rank, or ladder[0] when every entry in ladder ranks above base.
func snapEffort(base string, ladder []string) string {
	br := effortRank(base)
	best := ladder[0]
	for _, item := range ladder {
		if ir := effortRank(item); ir >= 0 && ir <= br {
			best = item
		}
	}
	return best
}

// retryForkCandidateUnit returns the cleanly-settled prior unit of in's current
// state eligible for retry-forking, or "" when none applies or retry-forking is
// disabled for the run or state.
func (c *cycle) retryForkCandidateUnit(in *instance) string {
	if c == nil || c.st == nil || in == nil || in.def == nil {
		return ""
	}
	if c.st.started != nil && c.st.started.NoForkRetries {
		return ""
	}
	n := in.node()
	if n == nil {
		return ""
	}
	if r := retryOf(n); r != nil && r.noForkRetry {
		return ""
	}
	if in.LastRefusedUnit != "" {
		return in.LastRefusedUnit
	}
	if in.ReturnedTo[n.name] != nil && in.Attempt <= 1 {
		return in.AcceptedUnits[n.name]
	}
	return ""
}

// canBeForkedOnRetry reports whether a forked launch of in at state n may
// itself be forked on a subsequent retry, SendBack, or wf.Reject return, so
// CLIs with ephemeral forked rollouts (Codex) must persist its rollout file.
func canBeForkedOnRetry(st *runState, in *instance, n *node, d DispatchHints, fork *harness.HeadlessFork) bool {
	if st == nil || in == nil || in.def == nil || n == nil || fork == nil {
		return false
	}
	if st.started != nil && st.started.NoForkRetries {
		return false
	}
	r := retryOf(n)
	if r != nil && r.noForkRetry {
		return false
	}
	if d.Writable && !fork.WritableFork {
		return false
	}
	if r != nil && in.Spent+1 < in.eval(r.max) {
		return true
	}
	return hasRemainingIncomingSendBack(in, n) || canReceiveAutoReject(in, n)
}

func budgetHasCounterTerm(b Budget) bool {
	for _, t := range b.terms {
		if t.c != nil {
			return true
		}
	}
	return false
}

func hasRemainingIncomingSendBack(in *instance, target *node) bool {
	for _, m := range in.def.nodes {
		for _, e := range m.edges {
			if e.sendBack == nil || e.to != target {
				continue
			}
			if budgetHasCounterTerm(e.sendBack.max) {
				return true
			}
			if in.Returns[sendBackKey(m.name, e.label)] < evalCounters(e.sendBack.max, in.Counters) {
				return true
			}
		}
	}
	return false
}

func canReceiveAutoReject(in *instance, target *node) bool {
	rb := in.def.returnsBudget()
	dynamicBudget := budgetHasCounterTerm(rb)
	limit := evalCounters(rb, in.Counters)
	if !dynamicBudget && limit <= 0 {
		return false
	}
	reached := reach(target)
	for _, m := range in.def.nodes {
		if m == target || !reached[m] {
			continue
		}
		_, isCompute := m.kind.(*computeKind)
		ak, isAgent := m.kind.(*agentKind)
		if !isCompute && (!isAgent || len(ak.checkNames) == 0) {
			continue
		}
		if dynamicBudget || in.Returns[sendBackKey(m.name, "return to "+target.name)] < limit {
			return true
		}
	}
	return false
}
