package wf

import (
	"slices"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// UnitOutcome classifies how a materialized usage row's unit ended (or
// identifies synthetic seed and coordinator rows).
type UnitOutcome string

const (
	UnitOutcomeAccepted    UnitOutcome = "accepted"
	UnitOutcomeRefused     UnitOutcome = "refused"
	UnitOutcomeFailed      UnitOutcome = "failed"
	UnitOutcomeLost        UnitOutcome = "lost"
	UnitOutcomeWithdrawn   UnitOutcome = "withdrawn"
	UnitOutcomeBackoff     UnitOutcome = "backoff"
	UnitOutcomeHeld        UnitOutcome = "held"
	UnitOutcomeLateVote    UnitOutcome = "late_vote"
	UnitOutcomeSeed        UnitOutcome = "seed"
	UnitOutcomeCoordinator UnitOutcome = "coordinator"
)

// LaunchCause classifies why an agent unit attempt was launched.
type LaunchCause string

const (
	LaunchCauseInitial  LaunchCause = "initial"
	LaunchCauseRefusal  LaunchCause = "refusal"
	LaunchCauseSendBack LaunchCause = "send_back"
	LaunchCauseLost     LaunchCause = "lost"
	LaunchCauseBackoff  LaunchCause = "backoff"
	LaunchCauseStale    LaunchCause = "stale"
	LaunchCauseFailed   LaunchCause = "failed"
	LaunchCauseHeld     LaunchCause = "held"
	LaunchCauseRetry    LaunchCause = "retry"
)

// UnitUsageSnapshot records harvested transcript/stream usage and resolved
// labels for a settled or held agent unit.
type UnitUsageSnapshot struct {
	Unit               string                `json:"unit"`
	Instance           string                `json:"instance,omitempty"`
	State              string                `json:"state"`
	Effort             string                `json:"effort,omitempty"`
	Attempt            int                   `json:"attempt,omitempty"`
	SessionID          string                `json:"sessionId,omitempty"`
	Outcome            UnitOutcome           `json:"outcome,omitempty"`
	SubmissionRefusals int                   `json:"submissionRefusals,omitempty"`
	LaunchCause        LaunchCause           `json:"launchCause,omitempty"`
	Labels             []string              `json:"labels,omitempty"`
	Usage              harness.Usage         `json:"usage,omitzero"`
	CumulativeUsage    *harness.Usage        `json:"cumulativeUsage,omitempty"`
	HasUsage           bool                  `json:"hasUsage,omitempty"`
	HeadlessFinal      bool                  `json:"headlessFinal,omitempty"`
	Partial            bool                  `json:"partial,omitempty"`
	ForkCacheStatus    ForkCacheStatus       `json:"forkCacheStatus,omitempty"`
	ForkParentContext  int64                 `json:"forkParentContext,omitempty"`
	Init               *harness.InitSnapshot `json:"init,omitempty"`
}

// CoordinatorUsageSnapshot records a baseline or final transcript reading for
// one driving coordinator session. All fields are comparable scalars.
type CoordinatorUsageSnapshot struct {
	Harness string        `json:"harness,omitempty"`
	Session string        `json:"session,omitempty"`
	Root    string        `json:"root,omitempty"`
	Usage   harness.Usage `json:"usage,omitzero"`
	Known   bool          `json:"known,omitempty"`
}

// UnitUsageRow is one materialized per-unit, prompt-cache seed, or coordinator
// usage row.
type UnitUsageRow struct {
	RunID                     RunID           `json:"runId"`
	UnitName                  string          `json:"unitName"`
	InstanceID                string          `json:"instanceId,omitempty"`
	State                     string          `json:"state"`
	Harness                   string          `json:"harness,omitempty"`
	Model                     string          `json:"model,omitempty"`
	Effort                    string          `json:"effort,omitempty"`
	Attempt                   int             `json:"attempt,omitempty"`
	SessionID                 string          `json:"sessionId,omitempty"`
	Outcome                   UnitOutcome     `json:"outcome,omitempty"`
	SubmissionRefusals        int             `json:"submissionRefusals,omitempty"`
	LaunchCause               LaunchCause     `json:"launchCause,omitempty"`
	Labels                    []string        `json:"labels"`
	InputTokens               int64           `json:"inputTokens"`
	OutputTokens              int64           `json:"outputTokens"`
	CacheReadTokens           int64           `json:"cacheReadTokens"`
	CacheWriteTokens          int64           `json:"cacheWriteTokens"`
	CacheWrite5mTokens        int64           `json:"cacheWrite5mTokens,omitempty"`
	CacheWrite1hTokens        int64           `json:"cacheWrite1hTokens,omitempty"`
	ReasoningTokens           int64           `json:"reasoningTokens,omitempty"`
	TotalTokens               int64           `json:"totalTokens"`
	FirstTurnInputTokens      int64           `json:"firstTurnInputTokens,omitempty"`
	FirstTurnCacheReadTokens  int64           `json:"firstTurnCacheReadTokens,omitempty"`
	FirstTurnCacheWriteTokens int64           `json:"firstTurnCacheWriteTokens,omitempty"`
	CacheDropCount            int             `json:"cacheDropCount,omitempty"`
	CacheDropLostTokens       int64           `json:"cacheDropLostTokens,omitempty"`
	ForkCacheStatus           ForkCacheStatus `json:"forkCacheStatus,omitempty"`
	ForkParentContext         int64           `json:"forkParentContext,omitempty"`
	CostUSD                   float64         `json:"costUSD"`
	CostReported              bool            `json:"costReported"`
	Partial                   bool            `json:"partial,omitempty"`
	UsageUnavailable          bool            `json:"usageUnavailable,omitempty"`
	EndedAt                   string          `json:"endedAt,omitempty"`
}

// LabelUsage holds inclusive token and reported cost totals for one usage label
// (or the deduped TOTAL row when IsTotal is true).
type LabelUsage struct {
	Label               string  `json:"label"`
	IsTotal             bool    `json:"isTotal,omitempty"`
	UnitCount           int     `json:"unitCount"`
	ReportedCostUnits   int     `json:"reportedCostUnits"`
	UnreportedCostUnits int     `json:"unreportedCostUnits"`
	UnknownUsageUnits   int     `json:"unknownUsageUnits,omitempty"`
	PartialUnits        int     `json:"partialUnits,omitempty"`
	InputTokens         int64   `json:"inputTokens"`
	OutputTokens        int64   `json:"outputTokens"`
	CacheReadTokens     int64   `json:"cacheReadTokens"`
	CacheWriteTokens    int64   `json:"cacheWriteTokens"`
	CacheWrite5mTokens  int64   `json:"cacheWrite5mTokens,omitempty"`
	CacheWrite1hTokens  int64   `json:"cacheWrite1hTokens,omitempty"`
	ReasoningTokens     int64   `json:"reasoningTokens,omitempty"`
	TotalTokens         int64   `json:"totalTokens"`
	CacheDropCount      int     `json:"cacheDropCount,omitempty"`
	CacheDropLostTokens int64   `json:"cacheDropLostTokens,omitempty"`
	CostUSD             float64 `json:"costUSD"`
	CostReported        bool    `json:"costReported"`
}

// UsageReport is the immutable usage summary of a workflow run.
type UsageReport struct {
	Run                RunID              `json:"run"`
	Phase              string             `json:"phase"`
	ByLabel            []LabelUsage       `json:"byLabel"`
	Total              LabelUsage         `json:"total"`
	Units              []UnitUsageRow     `json:"units"`
	CoordinatorPartial bool               `json:"coordinatorPartial,omitempty"`
	ForkCacheWarnings  []ForkCacheWarning `json:"forkCacheWarnings,omitempty"`
	LabelRules         []LabelRule        `json:"labelRules,omitempty"`
}

// canonicalLabels returns a sorted, deduplicated copy of labels, or nil when
// labels is empty.
func canonicalLabels(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	out := slices.Clone(labels)
	slices.Sort(out)
	return slices.Clip(slices.Compact(out))
}

// effectiveLabels resolves the sorted, deduplicated union of labels inherited
// from state, its owning definition, and every ancestor spawner state and
// definition up to the root instance.
func (st *runState) effectiveLabels(in *instance, state string) []string {
	var collected []string
	var seen map[string]bool
	cur, curState := in, state
	for cur != nil {
		if cur.def != nil {
			collected = append(collected, cur.def.labels...)
			if curState != "" {
				if n := cur.def.find(curState); n != nil {
					collected = append(collected, n.labels...)
				}
			}
		}
		if cur.ID == "" || st == nil {
			break
		}
		if seen == nil {
			seen = map[string]bool{}
		}
		if seen[cur.ID] {
			break
		}
		seen[cur.ID] = true
		curState = cur.Spawner
		cur = st.insts[cur.Parent]
	}
	return canonicalLabels(collected)
}
