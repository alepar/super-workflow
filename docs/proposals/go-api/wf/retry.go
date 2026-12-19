package wf

import (
	"slices"
	"time"
)

// OutcomeClass is the closed outcome vocabulary of a step attempt.
//
// Owns: the vocabulary for per-class fallback routes and for the declared
// journal and executor types.
// Does not: grow per definition; definition-specific stop reasons are terminal
// marker types, not new classes.
// Extend by: nothing; it is deliberately closed.
type OutcomeClass int

// The outcome classes.
const (
	Accepted OutcomeClass = iota + 1
	Rejected
	// Refused: a check, guard or precondition refused the submission or step.
	// It never stands for a transient abort (Aborted) or the executor's run
	// budget (a Map child stopped on the budget is reported by
	// Instance.BudgetStopped).
	Refused
	Unavailable
	Uncertain
	Stale
	Blocked
	// Aborted: an agent attempt was transiently aborted via Fail / Failed /
	// FailedAs(..., FailTransient) without a submitted output (process, network,
	// transport or limit interruption). Distinct from Refused so check-refusal
	// routes (OnClass(Refused, ...)) and transient-abort routes or backoff
	// (OnClass(Aborted, ...), OnClassBackoff(Aborted, ...)) do not conflate.
	Aborted
)

// String returns the lower-case class name.
func (c OutcomeClass) String() string {
	switch c {
	case Accepted:
		return "accepted"
	case Rejected:
		return "rejected"
	case Refused:
		return "refused"
	case Unavailable:
		return "unavailable"
	case Uncertain:
		return "uncertain"
	case Stale:
		return "stale"
	case Blocked:
		return "blocked"
	case Aborted:
		return "aborted"
	}
	return "unknown"
}

type retryData struct {
	max               Budget
	noProgress        int
	fingerprint       string
	fp                func(Ctx) string
	exhausted         edgeUse
	exhaustedRoute    func(Ctx) edgeUse
	exhaustedCands    []edgeUse
	hasExhaustedRoute bool
	stalled           *edgeUse
	byClass           map[OutcomeClass]edgeUse
	backoff           map[OutcomeClass][]time.Duration
	graphRecovery     bool // agent states only: graph handles recovery without offering coordinator recovery first
	startEffort       string
	startEffortSet    bool
	escalate          []EscalationStep
	escalateSet       bool
	noEscalate        bool
	noForkRetry       bool
}

func (r *retryData) exhaustedUses() []edgeUse {
	if r.hasExhaustedRoute {
		return r.exhaustedCands
	}
	if r.exhausted.e != nil {
		return []edgeUse{r.exhausted}
	}
	return nil
}

// RetryPolicy[S] (used by Agent.Spec, Command.Retry and Compute.Retry) bounds attempts of state S and names its fallback edges, all of
// which must be Edge[S].
//
// Owns: a Budget-valued attempt cap, the exhausted and stalled fallbacks,
// per-OutcomeClass fallback edges and the progress-fingerprint closure
// (default: failing check ids plus output digest). Render shows a stall only
// when NoProgressAfter is set below the attempt budget.
// Does not: exist without a fallback; there is no way to build one without an
// exhausted edge.
// Extend by: a new fallback is a builder method taking an Edge[S].
type RetryPolicy[S any] struct{ d *retryData }

// Retry sets the attempt budget and the edge taken when attempts are exhausted.
// NoProgressAfter stays unset (0) until the caller sets it.
func Retry[S any](max Budget, exhausted Edge[S]) RetryPolicy[S] {
	return RetryPolicy[S]{&retryData{max: max, exhausted: exhausted.use()}}
}

// RetryRoute sets the attempt budget and a dynamic exhausted edge chosen from
// candidates when attempts are exhausted. Every edge fn can return must appear
// in candidates.
func RetryRoute[S any](max Budget, fn func(c Ctx) Edge[S], candidates ...Edge[S]) RetryPolicy[S] {
	d := &retryData{
		max:               max,
		hasExhaustedRoute: true,
		exhaustedCands:    make([]edgeUse, len(candidates)),
	}
	if fn != nil {
		d.exhaustedRoute = func(c Ctx) edgeUse { return fn(c).use() }
	}
	for i, e := range candidates {
		d.exhaustedCands[i] = e.use()
	}
	return RetryPolicy[S]{d}
}

// NoProgressAfter stops early when the progress fingerprint is unchanged for n
// consecutive attempts.
func (r RetryPolicy[S]) NoProgressAfter(n int) RetryPolicy[S] {
	d := *r.d
	d.noProgress = n
	return RetryPolicy[S]{&d}
}

// OnStalled sets the edge taken on a stall (defaults to the exhausted edge).
func (r RetryPolicy[S]) OnStalled(e Edge[S]) RetryPolicy[S] {
	d := *r.d
	u := e.use()
	d.stalled = &u
	return RetryPolicy[S]{&d}
}

// OnClass sets the fallback edge for an outcome class (unavailable, blocked, ...).
// The edge is taken immediately, on the first attempt of that class. Class
// fallbacks do not consume the Retry attempt budget: that budget counts only
// attempts of other classes. For retry-then-pause see OnClassBackoff.
func (r RetryPolicy[S]) OnClass(c OutcomeClass, e Edge[S]) RetryPolicy[S] {
	d := *r.d
	d.byClass = make(map[OutcomeClass]edgeUse, len(r.d.byClass)+1)
	for k, v := range r.d.byClass {
		d.byClass[k] = v
	}
	d.byClass[c] = e.use()
	if e.e != nil {
		e.e.class = c
	}
	return RetryPolicy[S]{&d}
}

// OnClassBackoff retries an attempt of class c after each delay in turn; when
// the schedule is spent, the next attempt of class c takes then (the pause
// route). Class retries do not consume the Retry attempt budget. OnClass is
// the zero-delay case: the first attempt of class c takes the edge.
func (r RetryPolicy[S]) OnClassBackoff(c OutcomeClass, then Edge[S], delays ...time.Duration) RetryPolicy[S] {
	p := r.OnClass(c, then)
	d := *p.d
	d.backoff = make(map[OutcomeClass][]time.Duration, len(r.d.backoff)+1)
	for k, v := range r.d.backoff {
		d.backoff[k] = v
	}
	d.backoff[c] = append([]time.Duration(nil), delays...)
	return RetryPolicy[S]{&d}
}

// GraphRecovery declares that the graph itself handles recovery for this
// agent state (via a dedicated non-doomed recovery/fallback state, or a
// parent Sub/Map/SpawnGraph handler), so the engine routes failure edges
// directly without offering coordinator recovery first.
//
// Def.Lint() (RuleAgentRecovery) verifies that every reachable failure edge
// (exhausted, stalled, OnClass, and Def.OnFailure/OnFailureAs defaults) routes
// to a distinct non-terminal recovery/fallback state that can still reach a
// delivered outcome (Success/Partial), or to a parent-handled child stop.
// Applies to agent states only; shown in RetryView.Recovery and included in
// Def.Hash().
func (r RetryPolicy[S]) GraphRecovery() RetryPolicy[S] {
	d := *r.d
	d.graphRecovery = true
	return RetryPolicy[S]{&d}
}

// NoRecovery opts an agent state out of coordinator recovery by declaring
// graph-handled recovery.
//
// Deprecated: use GraphRecovery.
func (r RetryPolicy[S]) NoRecovery() RetryPolicy[S] {
	return r.GraphRecovery()
}

// EscalationStep is one rung on an agent state's retry escalation ladder.
// Index 0 applies on the initial attempt (k=0), index 1 on the first
// verifier-driven retry or SendBack/Reject return (k=1), clamping at the last
// rung. Empty Tier keeps the state's declared tier/model; empty Effort uses
// the resolved tier's effort (or declared effort when Tier is empty).
type EscalationStep struct {
	Tier   Tier   `json:"tier,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// StartEffort sets the initial attempt's reasoning effort on an agent state,
// stepping up the target harness's effort ladder on each verifier-driven retry
// or SendBack/Reject return.
func (r RetryPolicy[S]) StartEffort(effort string) RetryPolicy[S] {
	d := *r.d
	d.startEffort = effort
	d.startEffortSet = true
	return RetryPolicy[S]{&d}
}

// Escalate declares an explicit tier/effort escalation ladder for an agent
// state. Index 0 applies on the initial attempt, index 1 on the first
// verifier-driven retry or SendBack/Reject return, clamping at the last rung.
func (r RetryPolicy[S]) Escalate(steps ...EscalationStep) RetryPolicy[S] {
	d := *r.d
	d.escalate = slices.Clone(steps)
	d.escalateSet = true
	return RetryPolicy[S]{&d}
}

// NoEscalate opts an agent state out of automatic upward effort escalation on
// verifier-driven retries and SendBack/Reject returns.
func (r RetryPolicy[S]) NoEscalate() RetryPolicy[S] {
	d := *r.d
	d.noEscalate = true
	return RetryPolicy[S]{&d}
}

// NoForkRetry opts an agent state out of resuming a forked copy of the prior
// settled headless session on verifier-driven retries and SendBack/Reject
// returns.
func (r RetryPolicy[S]) NoForkRetry() RetryPolicy[S] {
	d := *r.d
	d.noForkRetry = true
	return RetryPolicy[S]{&d}
}

func lintRetryEscalation(n *node, r *retryData, isAgent bool) []Problem {
	if r == nil {
		return nil
	}
	hasOpts := r.startEffortSet || r.escalateSet || len(r.escalate) > 0 || r.noEscalate || r.noForkRetry
	if !isAgent {
		if hasOpts {
			return []Problem{n.problem(RuleAgentRetry, "%s retry policy does not support StartEffort, Escalate, NoEscalate, or NoForkRetry", n.kind.kindName())}
		}
		return nil
	}
	var out []Problem
	if r.startEffortSet && !slices.Contains(dispatchEfforts, r.startEffort) {
		out = append(out, n.problem(RuleDispatchHint, "start effort %q is not one of low, medium, high, xhigh, max", r.startEffort))
	}
	if r.escalateSet && len(r.escalate) == 0 {
		out = append(out, n.problem(RuleAgentRetry, "Escalate requires at least one escalation step"))
	}
	for i, step := range r.escalate {
		if step.Tier == "" && step.Effort == "" {
			out = append(out, n.problem(RuleAgentRetry, "escalation step %d specifies neither Tier nor Effort", i))
		}
		if step.Tier != "" && !slices.Contains(dispatchTiers, step.Tier) {
			out = append(out, n.problem(RuleDispatchHint, "escalation step %d tier %q is not one of light, standard, strong, top", i, step.Tier))
		}
		if step.Effort != "" && !slices.Contains(dispatchEfforts, step.Effort) {
			out = append(out, n.problem(RuleDispatchHint, "escalation step %d effort %q is not one of low, medium, high, xhigh, max", i, step.Effort))
		}
	}
	if r.noEscalate && (r.startEffortSet || r.escalateSet || len(r.escalate) > 0) {
		out = append(out, n.problem(RuleAgentRetry, "NoEscalate cannot be combined with StartEffort or Escalate"))
	}
	if r.startEffortSet && (r.escalateSet || len(r.escalate) > 0) {
		out = append(out, n.problem(RuleAgentRetry, "StartEffort cannot be combined with Escalate"))
	}
	return out
}

// RecoveryRestarts bounds the restarts a coordinator may answer the recovery
// offers of one unit with in a run, across state visits: a route-back cycle
// answered restart every time still ends.
const RecoveryRestarts = 2

// Fingerprint replaces the progress fingerprint; the name is rendered, the
// closure is never run by lint or render.
func (r RetryPolicy[S]) Fingerprint(name string, fn func(c Ctx) string) RetryPolicy[S] {
	d := *r.d
	d.fingerprint, d.fp = name, fn
	return RetryPolicy[S]{&d}
}

// DefaultUnavailableBackoff is the backoff an Unavailable outcome takes on a
// state with no Unavailable route: five tries, then the state halts.
var DefaultUnavailableBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute}
