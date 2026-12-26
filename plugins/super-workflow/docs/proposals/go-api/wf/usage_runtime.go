package wf

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// foldedUnitUsage is the pure journal-folded usage state of one retired/held
// agent attempt or completed prompt-cache seed session.
type foldedUnitUsage struct {
	Unit               string
	Instance           string
	State              string
	Effort             string      `json:",omitempty"`
	Attempt            int         `json:",omitempty"`
	SessionID          string      `json:",omitempty"`
	Outcome            UnitOutcome `json:",omitempty"`
	SubmissionRefusals int         `json:",omitempty"`
	LaunchCause        LaunchCause `json:",omitempty"`
	Labels             []string
	Usage              harness.Usage
	CumulativeUsage    *harness.Usage `json:",omitempty"`
	HasUsage           bool
	HeadlessFinal      bool
	Partial            bool                  `json:",omitempty"`
	ForkCacheStatus    ForkCacheStatus       `json:",omitempty"`
	ForkParentContext  int64                 `json:",omitempty"`
	Init               *harness.InitSnapshot `json:",omitempty"`
	EndedAt            time.Time
}

// coordUsageSpan is the pure journal-folded baseline/final state of one
// non-program driving interval of a named coordinator session.
type coordUsageSpan struct {
	Session       string
	Harness       string
	Root          string
	Baseline      harness.Usage
	BaselineKnown bool
	Final         harness.Usage
	FinalKnown    bool
	UpdatedAt     time.Time
}

func (st *runState) activeCoord() *coordUsageSpan {
	if st == nil || st.activeCoordSpan <= 0 || st.activeCoordSpan > len(st.coordSpans) {
		return nil
	}
	return &st.coordSpans[st.activeCoordSpan-1]
}

// readHeadlessStreamHook observes headless stream reads in tests; nil in production.
var readHeadlessStreamHook func(harnessName, out string)

func readHeadlessStream(harnessName, out string) harness.HeadlessReading {
	if h := readHeadlessStreamHook; h != nil {
		h(harnessName, out)
	}
	if hl := harness.HeadlessFor(normalizeHarness(harnessName)); hl != nil {
		return hl.ReadStream(out)
	}
	return harness.HeadlessReading{}
}

// headlessHomeEnv builds a harness.Env pinned to the child launch's recorded
// LoginHomeVar value (even when empty, so an unrelated override in the reader's
// process environment cannot redirect default $HOME lookups).
func headlessHomeEnv(harnessName, homeDir string) harness.Env {
	var homeVar string
	if hl := harness.HeadlessFor(normalizeHarness(harnessName)); hl != nil {
		homeVar = hl.EnvSpec().LoginHomeVar
	}
	return func(k string) string {
		if homeVar != "" && k == homeVar {
			return homeDir
		}
		return os.Getenv(k)
	}
}

func (e *Engine) enrichHeadlessReading(harnessName, homeDir, sessionID string, envOverride []string, r *harness.HeadlessReading) {
	if e == nil || e.recordedReplay || r == nil || sessionID == "" {
		return
	}
	// Test-double safety: an in-memory HeadlessProcess double without an
	// explicit isolated login home (hs.Home == "") must never glob the host's
	// real $HOME/.codex directory. Production runs (HeadlessProcess == nil)
	// and tests that pass an isolated CODEX_HOME (hs.Home != "") always enrich.
	if e.opts.HeadlessProcess != nil && homeDir == "" {
		return
	}
	var envFn harness.Env
	if len(envOverride) > 0 {
		envFn = func(k string) string { return envValue(envOverride, k) }
	} else {
		envFn = headlessHomeEnv(harnessName, homeDir)
	}
	if hl := harness.HeadlessFor(normalizeHarness(harnessName)); hl != nil {
		hl.EnrichUsage(envFn, sessionID, r)
	}
}

func (c *cycle) readEnrichedHeadlessStream(hs HeadlessStartedData, fallbackSession string) harness.HeadlessReading {
	r := readHeadlessStream(hs.Harness, hs.Out)
	if !hs.Ephemeral {
		sid := cmp.Or(hs.Session, fallbackSession, r.Session)
		c.e.enrichHeadlessReading(hs.Harness, hs.Home, sid, nil, &r)
	}
	return r
}

// normalizeHeadlessUsage converts a parsed HeadlessReading into a normalized
// harness.Usage (falling back to token-only readings when Usage is zero) and
// fills default harness and model names. ok is true iff r carries stream usage.
func normalizeHeadlessUsage(r harness.HeadlessReading, defaultHarness, defaultModel string) (harness.Usage, bool) {
	var u harness.Usage
	switch {
	case !r.Usage.IsZero():
		u = r.Usage
	case r.Tokens > 0:
		u = harness.Usage{TotalTokens: int64(r.Tokens), UnpricedTurns: 1}
	default:
		return harness.Usage{}, false
	}
	if u.CacheWriteTokens <= 0 || u.CacheWrite5mTokens < 0 || u.CacheWrite1hTokens < 0 ||
		u.CacheWrite5mTokens > u.CacheWriteTokens || u.CacheWrite1hTokens > u.CacheWriteTokens-u.CacheWrite5mTokens {
		u.CacheWrite5mTokens, u.CacheWrite1hTokens = 0, 0
	}
	u.Harness = cmp.Or(u.Harness, normalizeHarness(defaultHarness))
	u.Model = cmp.Or(u.Model, defaultModel)
	return u, true
}

// normalizeForkedHeadlessUsage computes both the per-unit delta usage and the
// raw cumulative lineage usage for a headless reading. For harnesses whose
// forked streams report cumulative lineage counters or cumulative session cost
// (HeadlessFork.CumulativeForkTokens / CumulativeForkCost), baseline is
// subtracted from delta and clamped at zero on rollover.
func normalizeForkedHeadlessUsage(r harness.HeadlessReading, defaultHarness, defaultModel, forkOf string, baseline *harness.Usage) (delta, raw harness.Usage, ok bool) {
	raw, ok = normalizeHeadlessUsage(r, defaultHarness, defaultModel)
	if !ok {
		return harness.Usage{}, harness.Usage{}, false
	}
	delta = raw
	if forkOf == "" || baseline == nil {
		return delta, raw, true
	}
	var fk harness.Forker
	if hl := harness.HeadlessFor(normalizeHarness(delta.Harness)); hl != nil {
		fk = hl.Fork()
	}
	if fk == nil {
		return delta, raw, true
	}
	forkMeta := fk.Meta()
	if forkMeta.CumulativeTokens {
		sub := func(a, b int64) int64 {
			if a <= b {
				return 0
			}
			return a - b
		}
		hasRawFirstTurn := !r.PerCallTurnUsage && (raw.FirstTurnInputTokens != 0 || raw.FirstTurnCacheReadTokens != 0 || raw.FirstTurnCacheWriteTokens != 0)
		rolledBack := raw.InputTokens < baseline.InputTokens ||
			raw.OutputTokens < baseline.OutputTokens ||
			raw.CacheReadTokens < baseline.CacheReadTokens ||
			raw.CacheWriteTokens < baseline.CacheWriteTokens ||
			raw.CacheWrite5mTokens < baseline.CacheWrite5mTokens ||
			raw.CacheWrite1hTokens < baseline.CacheWrite1hTokens ||
			raw.ReasoningTokens < baseline.ReasoningTokens ||
			raw.TotalTokens < baseline.TotalTokens ||
			(hasRawFirstTurn && (raw.FirstTurnInputTokens < baseline.InputTokens ||
				raw.FirstTurnCacheReadTokens < baseline.CacheReadTokens ||
				raw.FirstTurnCacheWriteTokens < baseline.CacheWriteTokens))
		delta.InputTokens = sub(raw.InputTokens, baseline.InputTokens)
		delta.OutputTokens = sub(raw.OutputTokens, baseline.OutputTokens)
		delta.CacheReadTokens = sub(raw.CacheReadTokens, baseline.CacheReadTokens)
		delta.CacheWriteTokens = sub(raw.CacheWriteTokens, baseline.CacheWriteTokens)
		raw5m := sub(raw.CacheWrite5mTokens, baseline.CacheWrite5mTokens)
		raw1h := sub(raw.CacheWrite1hTokens, baseline.CacheWrite1hTokens)
		baselineSplitValid := baseline.CacheWrite5mTokens >= 0 &&
			baseline.CacheWrite1hTokens >= 0 &&
			((baseline.CacheWriteTokens == 0 && baseline.CacheWrite5mTokens == 0 && baseline.CacheWrite1hTokens == 0) ||
				(baseline.CacheWriteTokens > 0 &&
					baseline.CacheWrite5mTokens <= baseline.CacheWriteTokens &&
					baseline.CacheWrite1hTokens == baseline.CacheWriteTokens-baseline.CacheWrite5mTokens))
		if !rolledBack && baselineSplitValid && raw5m <= delta.CacheWriteTokens && raw1h <= delta.CacheWriteTokens-raw5m {
			delta.CacheWrite5mTokens = raw5m
			delta.CacheWrite1hTokens = raw1h
		} else {
			delta.CacheWrite5mTokens = 0
			delta.CacheWrite1hTokens = 0
		}
		delta.ReasoningTokens = sub(raw.ReasoningTokens, baseline.ReasoningTokens)
		delta.TotalTokens = sub(raw.TotalTokens, baseline.TotalTokens)
		if r.PerCallTurnUsage {
			delta.FirstTurnInputTokens = raw.FirstTurnInputTokens
			delta.FirstTurnCacheReadTokens = raw.FirstTurnCacheReadTokens
			delta.FirstTurnCacheWriteTokens = raw.FirstTurnCacheWriteTokens
			delta.FirstTurnAggregated = raw.FirstTurnAggregated
			delta.LastTurnContextTokens = raw.LastTurnContextTokens
			delta.LastTurnAggregated = raw.LastTurnAggregated
			raw.LastTurnContextTokens = delta.LastTurnContextTokens
			raw.LastTurnAggregated = delta.LastTurnAggregated
		} else if rolledBack {
			delta.FirstTurnInputTokens = 0
			delta.FirstTurnCacheReadTokens = 0
			delta.FirstTurnCacheWriteTokens = 0
			delta.FirstTurnAggregated = false
			delta.LastTurnContextTokens = 0
			delta.LastTurnAggregated = false
			raw.LastTurnContextTokens = 0
			raw.LastTurnAggregated = false
		} else {
			delta.FirstTurnInputTokens = sub(raw.FirstTurnInputTokens, baseline.InputTokens)
			delta.FirstTurnCacheReadTokens = sub(raw.FirstTurnCacheReadTokens, baseline.CacheReadTokens)
			delta.FirstTurnCacheWriteTokens = sub(raw.FirstTurnCacheWriteTokens, baseline.CacheWriteTokens)
			lastAgg := r.LastTurnAggregated || raw.LastTurnAggregated
			if lastAgg {
				delta.LastTurnContextTokens = baseline.LastTurnContextTokens + sub(raw.LastTurnContextTokens, baseline.InputTokens+baseline.CacheWriteTokens)
			} else {
				delta.LastTurnContextTokens = sub(raw.LastTurnContextTokens, baseline.InputTokens+baseline.CacheReadTokens+baseline.CacheWriteTokens)
			}
			delta.LastTurnAggregated = lastAgg
			raw.LastTurnContextTokens = delta.LastTurnContextTokens
			raw.LastTurnAggregated = lastAgg
		}
	}
	if forkMeta.CumulativeCost && baseline.CostUSD > 0 {
		if r.CumulativeCost {
			if raw.CostUSD < baseline.CostUSD {
				delta.CostUSD = 0
				delta.CostReported = false
			} else {
				d := raw.CostUSD - baseline.CostUSD
				if d < 1e-12 {
					d = 0
				}
				delta.CostUSD = d
			}
		} else if raw.CostReported {
			raw.CostUSD += baseline.CostUSD
		}
	}
	return delta, raw, true
}

// combineResumedUsage sums a unit's accumulated delta usage from earlier
// headless launches of the same attempt with the delta usage of the latest
// resumed launch.
func combineResumedUsage(accum *harness.Usage, stepDelta harness.Usage) harness.Usage {
	if accum == nil {
		return stepDelta
	}
	a := *accum
	if !a.HasTokens() && a.CostUSD == 0 && a.UnpricedTurns == 0 {
		stepDelta.Harness = cmp.Or(stepDelta.Harness, a.Harness)
		stepDelta.Model = cmp.Or(stepDelta.Model, a.Model)
		return stepDelta
	}
	if !stepDelta.HasTokens() && stepDelta.CostUSD == 0 && stepDelta.UnpricedTurns == 0 {
		a.Harness = cmp.Or(stepDelta.Harness, a.Harness)
		a.Model = cmp.Or(stepDelta.Model, a.Model)
		return a
	}
	sum5m := a.CacheWrite5mTokens + stepDelta.CacheWrite5mTokens
	sum1h := a.CacheWrite1hTokens + stepDelta.CacheWrite1hTokens
	totalCW := a.CacheWriteTokens + stepDelta.CacheWriteTokens
	if totalCW <= 0 || sum5m < 0 || sum1h < 0 || sum5m > totalCW || sum1h > totalCW-sum5m {
		sum5m, sum1h = 0, 0
	}
	out := harness.Usage{
		InputTokens:         a.InputTokens + stepDelta.InputTokens,
		OutputTokens:        a.OutputTokens + stepDelta.OutputTokens,
		CacheReadTokens:     a.CacheReadTokens + stepDelta.CacheReadTokens,
		CacheWriteTokens:    totalCW,
		CacheWrite5mTokens:  sum5m,
		CacheWrite1hTokens:  sum1h,
		ReasoningTokens:     a.ReasoningTokens + stepDelta.ReasoningTokens,
		TotalTokens:         a.TotalTokens + stepDelta.TotalTokens,
		CacheDropCount:      a.CacheDropCount + stepDelta.CacheDropCount,
		CacheDropLostTokens: a.CacheDropLostTokens + stepDelta.CacheDropLostTokens,
		CostUSD:             a.CostUSD + stepDelta.CostUSD,
		CostReported:        a.CostReported && stepDelta.CostReported,
		UnpricedTurns:       a.UnpricedTurns + stepDelta.UnpricedTurns,
		Harness:             cmp.Or(stepDelta.Harness, a.Harness),
		Model:               cmp.Or(stepDelta.Model, a.Model),
	}
	if a.FirstTurnInputTokens != 0 || a.FirstTurnCacheReadTokens != 0 || a.FirstTurnCacheWriteTokens != 0 {
		out.FirstTurnInputTokens = a.FirstTurnInputTokens
		out.FirstTurnCacheReadTokens = a.FirstTurnCacheReadTokens
		out.FirstTurnCacheWriteTokens = a.FirstTurnCacheWriteTokens
		out.FirstTurnAggregated = a.FirstTurnAggregated
	} else {
		out.FirstTurnInputTokens = stepDelta.FirstTurnInputTokens
		out.FirstTurnCacheReadTokens = stepDelta.FirstTurnCacheReadTokens
		out.FirstTurnCacheWriteTokens = stepDelta.FirstTurnCacheWriteTokens
		out.FirstTurnAggregated = stepDelta.FirstTurnAggregated
	}
	if stepDelta.LastTurnContextTokens != 0 {
		out.LastTurnContextTokens = stepDelta.LastTurnContextTokens
		out.LastTurnAggregated = stepDelta.LastTurnAggregated
	} else {
		out.LastTurnContextTokens = a.LastTurnContextTokens
		out.LastTurnAggregated = a.LastTurnAggregated
	}
	return out
}

// normalizeHeadlessLaunchUsage computes both the unit's total delta usage
// across all launches of its attempt and the session's cumulative lineage
// usage after launch hs. Non-resumed launches delegate directly to
// normalizeForkedHeadlessUsage.
func normalizeHeadlessLaunchUsage(r harness.HeadlessReading, hs HeadlessStartedData, defaultHarness, defaultModel string) (delta, raw harness.Usage, ok bool) {
	if hs.ResumeOf == "" {
		return normalizeForkedHeadlessUsage(r, defaultHarness, defaultModel, hs.ForkOf, hs.ForkBaseline)
	}
	accum := hs.ResumeAccumulated
	base := hs.ResumeBaseline
	curRaw, hasCur := normalizeHeadlessUsage(r, defaultHarness, defaultModel)
	if !hasCur {
		if accum != nil {
			delta = *accum
			delta.Harness = cmp.Or(delta.Harness, normalizeHarness(defaultHarness))
			delta.Model = cmp.Or(delta.Model, defaultModel)
			if base != nil {
				raw = *base
			} else {
				raw = delta
			}
			raw.Harness = cmp.Or(raw.Harness, delta.Harness)
			raw.Model = cmp.Or(raw.Model, delta.Model)
			return delta, raw, true
		}
		return harness.Usage{}, harness.Usage{}, false
	}
	var res harness.Resumer
	if hl := harness.HeadlessFor(normalizeHarness(curRaw.Harness)); hl != nil {
		res = hl.Resume()
	}
	stepDelta := curRaw
	newRaw := curRaw
	if res != nil && res.Meta().CumulativeTokens && base != nil {
		sub := func(a, b int64) int64 {
			if a <= b {
				return 0
			}
			return a - b
		}
		hasRawFirstTurn := !r.PerCallTurnUsage && (curRaw.FirstTurnInputTokens != 0 || curRaw.FirstTurnCacheReadTokens != 0 || curRaw.FirstTurnCacheWriteTokens != 0)
		rolledBack := curRaw.InputTokens < base.InputTokens ||
			curRaw.OutputTokens < base.OutputTokens ||
			curRaw.CacheReadTokens < base.CacheReadTokens ||
			curRaw.CacheWriteTokens < base.CacheWriteTokens ||
			curRaw.CacheWrite5mTokens < base.CacheWrite5mTokens ||
			curRaw.CacheWrite1hTokens < base.CacheWrite1hTokens ||
			curRaw.ReasoningTokens < base.ReasoningTokens ||
			curRaw.TotalTokens < base.TotalTokens ||
			(hasRawFirstTurn && (curRaw.FirstTurnInputTokens < base.InputTokens ||
				curRaw.FirstTurnCacheReadTokens < base.CacheReadTokens ||
				curRaw.FirstTurnCacheWriteTokens < base.CacheWriteTokens))
		stepDelta.InputTokens = sub(curRaw.InputTokens, base.InputTokens)
		stepDelta.OutputTokens = sub(curRaw.OutputTokens, base.OutputTokens)
		stepDelta.CacheReadTokens = sub(curRaw.CacheReadTokens, base.CacheReadTokens)
		stepDelta.CacheWriteTokens = sub(curRaw.CacheWriteTokens, base.CacheWriteTokens)
		raw5m := sub(curRaw.CacheWrite5mTokens, base.CacheWrite5mTokens)
		raw1h := sub(curRaw.CacheWrite1hTokens, base.CacheWrite1hTokens)
		baselineSplitValid := base.CacheWrite5mTokens >= 0 &&
			base.CacheWrite1hTokens >= 0 &&
			((base.CacheWriteTokens == 0 && base.CacheWrite5mTokens == 0 && base.CacheWrite1hTokens == 0) ||
				(base.CacheWriteTokens > 0 &&
					base.CacheWrite5mTokens <= base.CacheWriteTokens &&
					base.CacheWrite1hTokens == base.CacheWriteTokens-base.CacheWrite5mTokens))
		if !rolledBack && baselineSplitValid && raw5m <= stepDelta.CacheWriteTokens && raw1h <= stepDelta.CacheWriteTokens-raw5m {
			stepDelta.CacheWrite5mTokens = raw5m
			stepDelta.CacheWrite1hTokens = raw1h
			newRaw.CacheWrite5mTokens = base.CacheWrite5mTokens + stepDelta.CacheWrite5mTokens
			newRaw.CacheWrite1hTokens = base.CacheWrite1hTokens + stepDelta.CacheWrite1hTokens
		} else {
			stepDelta.CacheWrite5mTokens = 0
			stepDelta.CacheWrite1hTokens = 0
			newRaw.CacheWrite5mTokens = 0
			newRaw.CacheWrite1hTokens = 0
		}
		stepDelta.ReasoningTokens = sub(curRaw.ReasoningTokens, base.ReasoningTokens)
		stepDelta.TotalTokens = sub(curRaw.TotalTokens, base.TotalTokens)
		if r.CumulativeCacheDrops {
			stepDelta.CacheDropCount = int(sub(int64(curRaw.CacheDropCount), int64(base.CacheDropCount)))
			stepDelta.CacheDropLostTokens = sub(curRaw.CacheDropLostTokens, base.CacheDropLostTokens)
		}
		newRaw.InputTokens = base.InputTokens + stepDelta.InputTokens
		newRaw.OutputTokens = base.OutputTokens + stepDelta.OutputTokens
		newRaw.CacheReadTokens = base.CacheReadTokens + stepDelta.CacheReadTokens
		newRaw.CacheWriteTokens = base.CacheWriteTokens + stepDelta.CacheWriteTokens
		newRaw.ReasoningTokens = base.ReasoningTokens + stepDelta.ReasoningTokens
		newRaw.TotalTokens = base.TotalTokens + stepDelta.TotalTokens
		newRaw.CacheDropCount = base.CacheDropCount + stepDelta.CacheDropCount
		newRaw.CacheDropLostTokens = base.CacheDropLostTokens + stepDelta.CacheDropLostTokens
		newRaw.UnpricedTurns = base.UnpricedTurns + stepDelta.UnpricedTurns
		if r.PerCallTurnUsage {
			stepDelta.FirstTurnInputTokens = curRaw.FirstTurnInputTokens
			stepDelta.FirstTurnCacheReadTokens = curRaw.FirstTurnCacheReadTokens
			stepDelta.FirstTurnCacheWriteTokens = curRaw.FirstTurnCacheWriteTokens
			stepDelta.FirstTurnAggregated = curRaw.FirstTurnAggregated
			stepDelta.LastTurnContextTokens = curRaw.LastTurnContextTokens
			stepDelta.LastTurnAggregated = curRaw.LastTurnAggregated
			newRaw.LastTurnContextTokens = curRaw.LastTurnContextTokens
			newRaw.LastTurnAggregated = curRaw.LastTurnAggregated
		} else if rolledBack {
			stepDelta.FirstTurnInputTokens = 0
			stepDelta.FirstTurnCacheReadTokens = 0
			stepDelta.FirstTurnCacheWriteTokens = 0
			stepDelta.FirstTurnAggregated = false
			stepDelta.LastTurnContextTokens = 0
			stepDelta.LastTurnAggregated = false
			newRaw.LastTurnContextTokens = 0
			newRaw.LastTurnAggregated = false
		} else {
			stepDelta.FirstTurnInputTokens = sub(curRaw.FirstTurnInputTokens, base.InputTokens)
			stepDelta.FirstTurnCacheReadTokens = sub(curRaw.FirstTurnCacheReadTokens, base.CacheReadTokens)
			stepDelta.FirstTurnCacheWriteTokens = sub(curRaw.FirstTurnCacheWriteTokens, base.CacheWriteTokens)
			lastAgg := r.LastTurnAggregated || curRaw.LastTurnAggregated
			if lastAgg {
				stepDelta.LastTurnContextTokens = base.LastTurnContextTokens + sub(curRaw.LastTurnContextTokens, base.InputTokens+base.CacheWriteTokens)
			} else {
				stepDelta.LastTurnContextTokens = sub(curRaw.LastTurnContextTokens, base.InputTokens+base.CacheReadTokens+base.CacheWriteTokens)
			}
			stepDelta.LastTurnAggregated = lastAgg
			newRaw.LastTurnContextTokens = stepDelta.LastTurnContextTokens
			newRaw.LastTurnAggregated = lastAgg
		}
		if base.FirstTurnInputTokens != 0 || base.FirstTurnCacheReadTokens != 0 || base.FirstTurnCacheWriteTokens != 0 {
			newRaw.FirstTurnInputTokens = base.FirstTurnInputTokens
			newRaw.FirstTurnCacheReadTokens = base.FirstTurnCacheReadTokens
			newRaw.FirstTurnCacheWriteTokens = base.FirstTurnCacheWriteTokens
			newRaw.FirstTurnAggregated = base.FirstTurnAggregated
		}
	} else if base != nil {
		newRaw.InputTokens = base.InputTokens + stepDelta.InputTokens
		newRaw.OutputTokens = base.OutputTokens + stepDelta.OutputTokens
		newRaw.CacheReadTokens = base.CacheReadTokens + stepDelta.CacheReadTokens
		newRaw.CacheWriteTokens = base.CacheWriteTokens + stepDelta.CacheWriteTokens
		sum5m := base.CacheWrite5mTokens + stepDelta.CacheWrite5mTokens
		sum1h := base.CacheWrite1hTokens + stepDelta.CacheWrite1hTokens
		if newRaw.CacheWriteTokens > 0 && sum5m >= 0 && sum1h >= 0 && sum5m <= newRaw.CacheWriteTokens && sum1h <= newRaw.CacheWriteTokens-sum5m {
			newRaw.CacheWrite5mTokens = sum5m
			newRaw.CacheWrite1hTokens = sum1h
		} else {
			newRaw.CacheWrite5mTokens = 0
			newRaw.CacheWrite1hTokens = 0
		}
		newRaw.ReasoningTokens = base.ReasoningTokens + stepDelta.ReasoningTokens
		newRaw.TotalTokens = base.TotalTokens + stepDelta.TotalTokens
		newRaw.CacheDropCount = base.CacheDropCount + stepDelta.CacheDropCount
		newRaw.CacheDropLostTokens = base.CacheDropLostTokens + stepDelta.CacheDropLostTokens
		newRaw.UnpricedTurns = base.UnpricedTurns + stepDelta.UnpricedTurns
		if base.FirstTurnInputTokens != 0 || base.FirstTurnCacheReadTokens != 0 || base.FirstTurnCacheWriteTokens != 0 {
			newRaw.FirstTurnInputTokens = base.FirstTurnInputTokens
			newRaw.FirstTurnCacheReadTokens = base.FirstTurnCacheReadTokens
			newRaw.FirstTurnCacheWriteTokens = base.FirstTurnCacheWriteTokens
			newRaw.FirstTurnAggregated = base.FirstTurnAggregated
		}
		if curRaw.LastTurnContextTokens != 0 {
			newRaw.LastTurnContextTokens = curRaw.LastTurnContextTokens
			newRaw.LastTurnAggregated = curRaw.LastTurnAggregated
		} else {
			newRaw.LastTurnContextTokens = base.LastTurnContextTokens
			newRaw.LastTurnAggregated = base.LastTurnAggregated
		}
	}
	if res != nil && res.Meta().CumulativeCost && base != nil && base.CostUSD > 0 {
		if r.CumulativeCost {
			if curRaw.CostUSD < base.CostUSD {
				stepDelta.CostUSD = 0
				stepDelta.CostReported = false
				if stepDelta.UnpricedTurns == 0 && stepDelta.HasTokens() {
					stepDelta.UnpricedTurns = 1
				}
				newRaw.CostUSD = base.CostUSD
				newRaw.CostReported = false
			} else {
				d := curRaw.CostUSD - base.CostUSD
				if d < 1e-12 {
					d = 0
				}
				stepDelta.CostUSD = d
				newRaw.CostUSD = curRaw.CostUSD
				newRaw.CostReported = (!base.HasTokens() || base.CostReported) && stepDelta.CostReported
			}
		} else {
			stepDelta.CostUSD = curRaw.CostUSD
			newRaw.CostUSD = base.CostUSD + curRaw.CostUSD
			newRaw.CostReported = (!base.HasTokens() || base.CostReported) && stepDelta.CostReported
		}
	} else if base != nil {
		stepDelta.CostUSD = curRaw.CostUSD
		newRaw.CostUSD = base.CostUSD + curRaw.CostUSD
		newRaw.CostReported = (!base.HasTokens() || base.CostReported) && stepDelta.CostReported
	}
	return combineResumedUsage(accum, stepDelta), newRaw, true
}

// isHeadlessFinal reports whether name's retired headless stream usage has been
// finalized in st.usageUnits.
func (st *runState) isHeadlessFinal(name string) bool {
	return st != nil && st.usageUnits[name].HeadlessFinal
}

func (st *runState) headlessConfig() *HeadlessConfig {
	if st == nil || st.started == nil {
		return nil
	}
	return st.started.Headless
}

func hasCoordinatorTelemetry(harnessName string) bool {
	h := normalizeHarness(harnessName)
	if h == "" {
		return false
	}
	tr := harness.For(h).Transcripts()
	return tr != nil && tr.Telemetry() != nil
}

// hasReadableHeadlessStream reports whether hs writes a harness-owned stdout
// stream that wf can parse (non-empty Out and no user --headless-cmd override).
func (st *runState) hasReadableHeadlessStream(hs HeadlessStartedData) bool {
	return hs.Out != "" && st.headlessConfig().customCmd(hs.Harness) == nil
}

// eachUnfinalizedHeadless calls fn in deterministic unit-name order for each
// retired headless launch with a readable stream that is not yet finalized.
// Returning false from fn stops iteration early.
func (st *runState) eachUnfinalizedHeadless(fn func(name string, hs HeadlessStartedData) bool) {
	if st == nil || len(st.retiredHeadless) == 0 {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(st.retiredHeadless)) {
		if st.isHeadlessFinal(name) {
			continue
		}
		hs, ok := st.retiredHeadless[name]
		if !ok || !st.hasReadableHeadlessStream(hs) {
			continue
		}
		if !fn(name, hs) {
			return
		}
	}
}

// unitSpawnModel returns the fallback model recorded on u's bound or latest
// offered hand-out, else on in's open instruction, or "" when none was set.
func (st *runState) unitSpawnModel(in *instance, u *unit) string {
	if u != nil {
		if u.Bound != "" {
			if o, ok := u.Origins[u.Bound]; ok && o.Spawn != nil && o.Spawn.Model != "" {
				return o.Spawn.Model
			}
		}
		if len(u.Offered) > 0 {
			if o, ok := u.Origins[u.Offered[len(u.Offered)-1]]; ok && o.Spawn != nil && o.Spawn.Model != "" {
				return o.Spawn.Model
			}
		}
	}
	if in != nil && in.Issued != nil && in.Issued.Dispatch.Model != "" {
		return in.Issued.Dispatch.Model
	}
	return ""
}

// unitSpawnEffort returns the effort recorded on u's bound or latest offered
// hand-out, else on in's open instruction, or "" when none was set.
func (st *runState) unitSpawnEffort(in *instance, u *unit) string {
	if u != nil {
		if u.Bound != "" {
			if o, ok := u.Origins[u.Bound]; ok && o.Spawn != nil && o.Spawn.Effort != "" {
				return o.Spawn.Effort
			}
		}
		if len(u.Offered) > 0 {
			if o, ok := u.Origins[u.Offered[len(u.Offered)-1]]; ok && o.Spawn != nil && o.Spawn.Effort != "" {
				return o.Spawn.Effort
			}
		}
	}
	if in != nil && in.Issued != nil && in.Issued.Dispatch.Effort != "" {
		return in.Issued.Dispatch.Effort
	}
	return ""
}

func (st *runState) unitAttempt(u *unit, name string) int {
	if u != nil && u.Attempt > 0 {
		return u.Attempt
	}
	if st != nil && name != "" {
		if ref, ok := st.names[name]; ok && ref.Attempt > 0 {
			return ref.Attempt
		}
	}
	return 0
}

// usageUnitHarness returns the normalized harness that ran u.
func (st *runState) usageUnitHarness(u *unit) string {
	if u == nil {
		return ""
	}
	if u.ChildHarness != "" {
		return normalizeHarness(u.ChildHarness)
	}
	if u.Claim != nil && u.Claim.Harness != "" {
		return normalizeHarness(u.Claim.Harness)
	}
	return st.unitHarness(u)
}

// pinnedUnitIdentity resolves name's pinned (instance, graph state, effective
// labels), preserving any already-folded identity so post-settlement metadata
// updates never read a transitioned in.Cur.
func (st *runState) pinnedUnitIdentity(in *instance, name, fallbackState string) (instID, state string, labels []string) {
	if prev, ok := st.usageUnits[name]; ok {
		return prev.Instance, prev.State, prev.Labels
	}
	if ref, ok := st.names[name]; ok {
		instID, state = ref.Instance, ref.State
		inst := st.insts[instID]
		if inst != nil && inst.def != nil && inst.def.find(state) == nil && fallbackState != "" && inst.def.find(fallbackState) != nil {
			state = fallbackState
		}
		return instID, state, st.effectiveLabels(inst, state)
	}
	if in != nil {
		instID = in.ID
		state = cmp.Or(fallbackState, in.Cur)
	} else {
		state = fallbackState
	}
	return instID, state, st.effectiveLabels(st.insts[instID], state)
}

// headlessStreamPresent reports whether hs's output file exists on disk (as
// every real supervised launch creates before starting its child) or hs never
// recorded a started pid (an abandoned pending launch).
func headlessStreamPresent(hs HeadlessStartedData) bool {
	if hs.Pid == 0 {
		return true
	}
	if hs.Out == "" {
		return false
	}
	_, err := os.Stat(hs.Out)
	return err == nil
}

type usageCaptureMode uint8

const (
	captureEnded   usageCaptureMode = iota // enters st.endedUnits (Accepted, Refused, BackoffScheduled, ChildSettled, LateVote, Retried)
	captureRetired                         // retired outside st.endedUnits (AttemptLost, Withdrawn)
	captureHeld                            // stays live as UnitHeld
)

// captureUnitUsage harvests transcript or headless stream usage for a claimed
// (or held) non-wave unit at retirement or hold.
func (c *cycle) captureUnitUsage(in *instance, u *unit, explicitTokens int, mode usageCaptureMode) *UnitUsageSnapshot {
	return c.captureUnitUsageWithPartial(in, u, explicitTokens, mode, false)
}

// captureUnitUsageWithPartial harvests transcript or headless stream usage for
// a claimed (or held) non-wave unit at retirement or hold, marking Partial when
// partial is true (a live headless child was force-stopped mid-turn).
func (c *cycle) captureUnitUsageWithPartial(in *instance, u *unit, explicitTokens int, mode usageCaptureMode, partial bool) *UnitUsageSnapshot {
	if c == nil || c.st == nil || u == nil || u.Name == "" || u.Claim == nil || u.waveClaim() {
		return nil
	}
	if !u.State.claimed() && u.State != UnitHeld {
		return nil
	}
	fallbackState := ""
	if in != nil {
		fallbackState = in.Cur
	}
	instID, stateName, labels := c.st.pinnedUnitIdentity(in, u.Name, fallbackState)
	unitHarness := c.st.usageUnitHarness(u)
	fallbackModel := c.st.unitSpawnModel(in, u)
	effort := c.st.unitSpawnEffort(in, u)
	attempt := c.st.unitAttempt(u, u.Name)
	var sessionID string
	tokens := max(explicitTokens, c.st.unitTokens[u.Name])

	var usage harness.Usage
	var cumulativeUsage *harness.Usage
	var hasUsage, headlessFinal bool
	var forkStatus ForkCacheStatus
	var forkParentCtx int64
	var initSnap *harness.InitSnapshot

	if hs := effectiveHeadlessOf(u); hs != nil {
		unitHarness = cmp.Or(normalizeHarness(hs.Harness), unitHarness)
		fallbackModel = cmp.Or(fallbackModel, hs.Model)
		effort = cmp.Or(effort, hs.Effort)
		readable := c.st.hasReadableHeadlessStream(*hs)
		// Poll exit state before reading hs.Out so HeadlessExited happens-before
		// the stream read and captureUnitUsage never seals HeadlessFinal=true
		// from a pre-exit empty or partial stream.
		exited := readable && !c.headlessInert() && pollRetiredHeadlessState(c.e.headlessProcess(), *hs) == HeadlessExited
		var r harness.HeadlessReading
		if !c.e.recordedReplay && readable {
			r = c.readEnrichedHeadlessStream(*hs, u.Claim.Agent)
			if hl := harness.HeadlessFor(unitHarness); hl != nil && hl.Capabilities().InitMCPStatus.Supported() {
				if snap := hl.ReadInit(hs.Out).Snapshot(); snap.Observed {
					initSnap = &snap
				}
			}
		}
		sessionID = cmp.Or(hs.Session, u.Claim.Agent, r.Session)
		deltaTokens := 0
		if streamUsage, rawUsage, ok := normalizeHeadlessLaunchUsage(r, *hs, unitHarness, fallbackModel); ok {
			usage = streamUsage
			rawCopy := rawUsage
			cumulativeUsage = &rawCopy
			hasUsage = true
			if streamUsage.TotalTokens > 0 {
				deltaTokens = int(streamUsage.TotalTokens)
			}
			if exited {
				forkStatus, forkParentCtx = evalForkCacheParity(hs.ForkOf, hs.ForkCrossModel, hs.ForkBaseline, usage)
			}
		} else {
			if tokens > 0 {
				usage = harness.Usage{TotalTokens: int64(tokens), UnpricedTurns: 1}
				hasUsage = true
			}
			usage.Harness = unitHarness
			usage.Model = fallbackModel
		}
		if !readable {
			headlessFinal = true
		} else {
			hasStreamUsage := !r.Usage.IsZero() || r.Tokens > 0
			needsBudgetHarvest := mode == captureEnded && tokens == 0 && deltaTokens > 0
			needsSessionHarvest := mode == captureEnded && hs.Session == "" && u.Claim.Agent == "" && r.Session != ""
			headlessFinal = exited && (hasStreamUsage || headlessStreamPresent(*hs)) && !needsBudgetHarvest && !needsSessionHarvest
		}
	} else {
		sessionID = u.Claim.Agent
		var readOK bool
		if !c.e.recordedReplay && u.Claim.Transcript != "" {
			usage, readOK = harness.ReadUsage(harness.For(unitHarness), u.Claim.Transcript)
		}
		switch {
		case readOK:
			hasUsage = true
		case tokens > 0:
			usage = harness.Usage{TotalTokens: int64(tokens), UnpricedTurns: 1}
			hasUsage = true
		}
		usage.Harness = cmp.Or(usage.Harness, unitHarness)
		usage.Model = cmp.Or(usage.Model, fallbackModel)
	}

	return &UnitUsageSnapshot{
		Unit:              u.Name,
		Instance:          instID,
		State:             stateName,
		Effort:            effort,
		Attempt:           attempt,
		SessionID:         sessionID,
		Labels:            labels,
		Usage:             usage,
		CumulativeUsage:   cumulativeUsage,
		HasUsage:          hasUsage,
		HeadlessFinal:     headlessFinal,
		Partial:           partial,
		ForkCacheStatus:   forkStatus,
		ForkParentContext: forkParentCtx,
		Init:              initSnap,
	}
}

// captureEndedTranscriptUsage harvests transcript usage when a late StartedNote
// attaches a transcript path to an already-ended native unit lacking rich
// transcript telemetry.
func (c *cycle) captureEndedTranscriptUsage(name string, end endedUnit, merged unitClaim) *UnitUsageSnapshot {
	if c == nil || c.e.recordedReplay || merged.Transcript == "" || end.Headless != nil {
		return nil
	}
	existing, hasExisting := c.st.usageUnits[name]
	if end.Claim.Transcript != "" && hasExisting && existing.HasUsage {
		return nil
	}
	unitHarness := cmp.Or(normalizeHarness(merged.Harness), existing.Usage.Harness, c.st.segmentHarness(len(c.st.segments)-1))
	uRead, ok := harness.ReadUsage(harness.For(unitHarness), merged.Transcript)
	if !ok {
		return nil
	}
	instID, stateName, labels := c.st.pinnedUnitIdentity(nil, name, "")
	uRead.Harness = cmp.Or(uRead.Harness, unitHarness)
	uRead.Model = cmp.Or(uRead.Model, existing.Usage.Model)
	return &UnitUsageSnapshot{
		Unit:      name,
		Instance:  instID,
		State:     stateName,
		Effort:    existing.Effort,
		Attempt:   cmp.Or(existing.Attempt, c.st.unitAttempt(nil, name)),
		SessionID: cmp.Or(merged.Agent, end.Claim.Agent, existing.SessionID),
		Labels:    labels,
		Usage:     uRead,
		HasUsage:  true,
	}
}

// captureAttachedTokenUsage builds a fallback token-only UnitUsageSnapshot for
// Engine.AttachUsage only when the ended unit has no existing usage reading.
func (c *cycle) captureAttachedTokenUsage(name string, end endedUnit, tokens int) *UnitUsageSnapshot {
	if c == nil || c.st == nil {
		return nil
	}
	existing, hasExisting := c.st.usageUnits[name]
	if hasExisting && existing.HasUsage {
		return nil
	}
	instID, stateName, labels := c.st.pinnedUnitIdentity(nil, name, "")
	unitHarness := cmp.Or(existing.Usage.Harness, normalizeHarness(end.Claim.Harness), c.st.segmentHarness(len(c.st.segments)-1))
	var unpriced int64
	if tokens > 0 {
		unpriced = 1
	}
	return &UnitUsageSnapshot{
		Unit:      name,
		Instance:  instID,
		State:     stateName,
		Effort:    existing.Effort,
		Attempt:   cmp.Or(existing.Attempt, c.st.unitAttempt(nil, name)),
		SessionID: cmp.Or(end.Claim.Agent, existing.SessionID),
		Labels:    labels,
		Usage: harness.Usage{
			TotalTokens:   int64(tokens),
			UnpricedTurns: unpriced,
			Harness:       unitHarness,
			Model:         existing.Usage.Model,
		},
		HasUsage: tokens > 0,
	}
}

// buildFinalHeadlessSnapshot builds a post-retirement UnitUsageSnapshot for a
// retired headless launch. final is true when the child reached HeadlessExited;
// partial is true when a drain timeout force-stopped a still-running launch.
func (c *cycle) buildFinalHeadlessSnapshot(name string, hs HeadlessStartedData, r harness.HeadlessReading, final, partial bool) UnitUsageSnapshot {
	existing := c.st.usageUnits[name]
	instID, stateName, labels := c.st.pinnedUnitIdentity(nil, name, "")
	defaultHarness := cmp.Or(normalizeHarness(hs.Harness), existing.Usage.Harness)
	defaultModel := cmp.Or(existing.Usage.Model, hs.Model)
	claimAgent := c.st.endedUnits[name].Claim.Agent
	if claimAgent == "" {
		if _, uLive, ok := c.st.unitByName(name); ok && uLive.Claim != nil {
			claimAgent = uLive.Claim.Agent
		}
	}
	effort := cmp.Or(existing.Effort, hs.Effort)
	attempt := cmp.Or(existing.Attempt, c.st.unitAttempt(nil, name))
	sessionID := cmp.Or(hs.Session, existing.SessionID, claimAgent, r.Session)
	usage, rawUsage, hasUsage := normalizeHeadlessLaunchUsage(r, hs, defaultHarness, defaultModel)
	var cumulativeUsage *harness.Usage
	var forkStatus ForkCacheStatus
	var forkParentCtx int64
	if hasUsage {
		rawCopy := rawUsage
		cumulativeUsage = &rawCopy
		if final {
			forkStatus, forkParentCtx = evalForkCacheParity(hs.ForkOf, hs.ForkCrossModel, hs.ForkBaseline, usage)
		} else {
			forkStatus = existing.ForkCacheStatus
			forkParentCtx = existing.ForkParentContext
		}
	} else {
		cumulativeUsage = existing.CumulativeUsage
		forkStatus = existing.ForkCacheStatus
		forkParentCtx = existing.ForkParentContext
		switch {
		case existing.HasUsage:
			usage = existing.Usage
			usage.Harness = cmp.Or(usage.Harness, defaultHarness)
			hasUsage = true
		case c.st.unitTokens[name] > 0:
			usage = harness.Usage{
				TotalTokens:   int64(c.st.unitTokens[name]),
				UnpricedTurns: 1,
				Harness:       defaultHarness,
				Model:         defaultModel,
			}
			hasUsage = true
		default:
			usage = existing.Usage
			usage.Harness = cmp.Or(usage.Harness, defaultHarness)
			usage.Model = cmp.Or(usage.Model, defaultModel)
		}
	}
	initSnap := existing.Init
	if !c.e.recordedReplay && c.st.hasReadableHeadlessStream(hs) {
		if hl := harness.HeadlessFor(defaultHarness); hl != nil && hl.Capabilities().InitMCPStatus.Supported() {
			if snap := hl.ReadInit(hs.Out).Snapshot(); snap.Observed {
				initSnap = &snap
			}
		}
	}
	return UnitUsageSnapshot{
		Unit:              name,
		Instance:          instID,
		State:             stateName,
		Effort:            effort,
		Attempt:           attempt,
		SessionID:         sessionID,
		Labels:            labels,
		Usage:             usage,
		CumulativeUsage:   cumulativeUsage,
		HasUsage:          hasUsage,
		HeadlessFinal:     final,
		Partial:           partial || existing.Partial,
		ForkCacheStatus:   forkStatus,
		ForkParentContext: forkParentCtx,
		Init:              initSnap,
	}
}

// readCoordinatorUsage resolves and reads a coordinator session transcript via
// the harness adapter's Telemetry + ReadUsage capabilities.
func (e *Engine) readCoordinatorUsage(harnessName, root, session string) (harness.Usage, bool) {
	if e == nil || e.recordedReplay || session == "" {
		return harness.Usage{}, false
	}
	h := normalizeHarness(harnessName)
	if h == "" {
		return harness.Usage{}, false
	}
	a := harness.For(h)
	tr := a.Transcripts()
	if tr == nil || tr.Telemetry() == nil {
		return harness.Usage{}, false
	}
	path := tr.Telemetry().CoordinatorTranscript(root, session)
	if path == "" {
		return harness.Usage{}, false
	}
	u, ok := harness.ReadUsage(a, path)
	if !ok {
		return harness.Usage{}, false
	}
	u.Harness = cmp.Or(u.Harness, h)
	return u, true
}

// readCoordinatorBaseline reads a coordinator session's baseline usage at bind.
// It returns (usage, true) when the transcript is readable, or (zero, true)
// when the adapter resolves a transcript path that is positively confirmed to
// be a brand-new empty session (does not exist yet or is a readable 0-byte
// regular file). When no path resolves, the path cannot be opened/stat'd, or a
// non-empty file yields no usage, it returns (zero, false) so the span stays
// BaselineKnown=false.
func (e *Engine) readCoordinatorBaseline(harnessName, root, session string) (harness.Usage, bool) {
	if e == nil || e.recordedReplay || session == "" {
		return harness.Usage{}, false
	}
	h := normalizeHarness(harnessName)
	if h == "" {
		return harness.Usage{}, false
	}
	a := harness.For(h)
	tr := a.Transcripts()
	if tr == nil || tr.Telemetry() == nil {
		return harness.Usage{}, false
	}
	path := tr.Telemetry().CoordinatorTranscript(root, session)
	if path == "" {
		return harness.Usage{}, false
	}
	if u, ok := harness.ReadUsage(a, path); ok {
		u.Harness = cmp.Or(u.Harness, h)
		return u, true
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return harness.Usage{Harness: h}, true
		}
		return harness.Usage{}, false
	}
	info, statErr := f.Stat()
	_ = f.Close()
	if statErr == nil && !info.IsDir() && info.Size() == 0 {
		return harness.Usage{Harness: h}, true
	}
	return harness.Usage{}, false
}

// coordinatorRecordData builds a JournalCoordinator payload, snapshotting any
// superseded open coordinator span's final reading before checking co.Program
// and capturing co's baseline when opening a new non-program span.
func (c *cycle) coordinatorRecordData(co Coordinator, segStart int64, sm *SegmentModels) CoordinatorData {
	d := CoordinatorData{
		Harness:      co.Harness,
		Session:      co.Session,
		Root:         co.Root,
		SegmentStart: segStart,
		Models:       sm,
		Program:      co.Program,
	}
	if c.st.ended || c.dry {
		return d
	}
	prev := c.st.activeCoord()
	if prev != nil && (co.Program || co.Session == "" || co.Session != prev.Session) && !prev.FinalKnown {
		if u, ok := c.e.readCoordinatorUsage(prev.Harness, prev.Root, prev.Session); ok {
			d.PrevFinal = &CoordinatorUsageSnapshot{
				Harness: prev.Harness,
				Session: prev.Session,
				Root:    prev.Root,
				Usage:   u,
				Known:   true,
			}
		}
	}
	if co.Program || co.Session == "" {
		return d
	}
	h := normalizeHarness(co.Harness)
	if prev == nil || prev.Session != co.Session {
		if u, ok := c.e.readCoordinatorBaseline(h, co.Root, co.Session); ok {
			d.Baseline = &CoordinatorUsageSnapshot{
				Harness: h,
				Session: co.Session,
				Root:    co.Root,
				Usage:   u,
				Known:   true,
			}
		}
	}
	return d
}

// captureCoordinatorFinal snapshots the open driving coordinator span at root
// JournalRunEnded using its stored per-span Root.
func (c *cycle) captureCoordinatorFinal() *CoordinatorUsageSnapshot {
	if c == nil || c.dry || c.e.recordedReplay {
		return nil
	}
	cur := c.st.activeCoord()
	if cur == nil || cur.Session == "" || cur.FinalKnown {
		return nil
	}
	u, ok := c.e.readCoordinatorUsage(cur.Harness, cur.Root, cur.Session)
	if !ok {
		return nil
	}
	return &CoordinatorUsageSnapshot{
		Harness: cur.Harness,
		Session: cur.Session,
		Root:    cur.Root,
		Usage:   u,
		Known:   true,
	}
}

// recordUnitUsage folds snap into st.usageUnits, preserving pinned (Instance,
// State, Labels) across post-settlement updates.
func (st *runState) recordUnitUsage(snap UnitUsageSnapshot, at time.Time, preserveEndedAt bool) {
	if snap.Unit == "" {
		return
	}
	if st.usageUnits == nil {
		st.usageUnits = map[string]foldedUnitUsage{}
	}
	prev, exists := st.usageUnits[snap.Unit]
	instID, stateName, labels := snap.Instance, snap.State, canonicalLabels(snap.Labels)
	if exists {
		instID, stateName, labels = prev.Instance, prev.State, prev.Labels
	} else {
		st.usageOrder = append(st.usageOrder, snap.Unit)
	}
	endedAt := at
	if preserveEndedAt && exists && !prev.EndedAt.IsZero() {
		endedAt = prev.EndedAt
	}
	headlessFinal := snap.HeadlessFinal || (exists && prev.HeadlessFinal)
	if headlessFinal && st.retiredHeadless != nil {
		delete(st.retiredHeadless, snap.Unit)
		if len(st.retiredHeadless) == 0 {
			st.retiredHeadless = nil
		}
	}
	usage := snap.Usage
	cum := snap.CumulativeUsage
	if exists {
		if !snap.HasUsage && prev.HasUsage {
			usage = prev.Usage
		}
		usage.Harness = cmp.Or(usage.Harness, prev.Usage.Harness)
		usage.Model = cmp.Or(usage.Model, prev.Usage.Model)
		if cum == nil {
			cum = prev.CumulativeUsage
		}
	}
	if cum != nil {
		cumCopy := *cum
		cumCopy.Harness = cmp.Or(cumCopy.Harness, usage.Harness)
		cumCopy.Model = cmp.Or(cumCopy.Model, usage.Model)
		cum = &cumCopy
	}
	forkStatus := snap.ForkCacheStatus
	forkParentCtx := snap.ForkParentContext
	if exists && forkStatus == ForkCacheUnchecked {
		forkStatus = prev.ForkCacheStatus
		forkParentCtx = prev.ForkParentContext
	}
	if forkStatus == ForkCacheUnchecked {
		forkParentCtx = 0
	}
	partial := snap.Partial || (exists && prev.Partial)
	effort := snap.Effort
	if exists && effort == "" {
		effort = prev.Effort
	}
	attempt := snap.Attempt
	if attempt == 0 && exists {
		attempt = prev.Attempt
	}
	if attempt == 0 {
		attempt = st.unitAttempt(nil, snap.Unit)
	}
	sessionID := snap.SessionID
	if exists && sessionID == "" {
		sessionID = prev.SessionID
	}
	initSnap := snap.Init
	if initSnap == nil && exists {
		initSnap = prev.Init
	}
	outcome := snap.Outcome
	if exists && outcome == "" {
		outcome = prev.Outcome
	}
	subRefusals := snap.SubmissionRefusals
	if exists && prev.SubmissionRefusals > subRefusals {
		subRefusals = prev.SubmissionRefusals
	}
	launchCause := snap.LaunchCause
	if exists && launchCause == "" {
		launchCause = prev.LaunchCause
	}
	st.usageUnits[snap.Unit] = foldedUnitUsage{
		Unit:               snap.Unit,
		Instance:           instID,
		State:              stateName,
		Effort:             effort,
		Attempt:            attempt,
		SessionID:          sessionID,
		Outcome:            outcome,
		SubmissionRefusals: subRefusals,
		LaunchCause:        launchCause,
		Labels:             labels,
		Usage:              usage,
		CumulativeUsage:    cum,
		HasUsage:           snap.HasUsage || (exists && prev.HasUsage && usage.HasTokens()),
		HeadlessFinal:      headlessFinal,
		Partial:            partial,
		ForkCacheStatus:    forkStatus,
		ForkParentContext:  forkParentCtx,
		Init:               initSnap,
		EndedAt:            endedAt,
	}
}

// recordUnitUsageWith enriches snap with live unit Effort, Attempt, SessionID,
// Outcome, SubmissionRefusals, and LaunchCause, then delegates to
// recordUnitUsage.
func (st *runState) recordUnitUsageWith(in *instance, u *unit, snap UnitUsageSnapshot, outcome UnitOutcome, openRefusals int, at time.Time, preserveEndedAt bool) {
	if outcome != "" {
		snap.Outcome = outcome
	}
	if openRefusals > snap.SubmissionRefusals {
		snap.SubmissionRefusals = openRefusals
	}
	if u != nil {
		if snap.Effort == "" {
			snap.Effort = st.unitSpawnEffort(in, u)
			if hs := effectiveHeadlessOf(u); hs != nil && snap.Effort == "" {
				snap.Effort = hs.Effort
			}
		}
		if snap.Attempt == 0 {
			snap.Attempt = st.unitAttempt(u, snap.Unit)
		}
		if snap.SessionID == "" {
			if hs := effectiveHeadlessOf(u); hs != nil && hs.Session != "" {
				snap.SessionID = hs.Session
			} else if u.Claim != nil && u.Claim.Agent != "" {
				snap.SessionID = u.Claim.Agent
			}
		}
		if snap.LaunchCause == "" {
			snap.LaunchCause = cmp.Or(u.launchCause, LaunchCauseInitial)
		}
	}
	st.recordUnitUsage(snap, at, preserveEndedAt)
}

// recordLegacyUnitUsage synthesizes foldedUnitUsage for pre-feature journal
// records that carry no UnitUsage snapshot.
func (st *runState) recordLegacyUnitUsage(in *instance, u *unit, fallbackState string, outcome UnitOutcome, openRefusals int, at time.Time) {
	if u == nil || u.Name == "" || u.Claim == nil || u.waveClaim() || (!u.State.claimed() && u.State != UnitHeld) {
		return
	}
	instID, stateName, labels := st.pinnedUnitIdentity(in, u.Name, fallbackState)
	tokens := st.unitTokens[u.Name]
	var unpriced int64
	if tokens > 0 {
		unpriced = 1
	}
	effort := st.unitSpawnEffort(in, u)
	sessionID := u.Claim.Agent
	if hs := effectiveHeadlessOf(u); hs != nil {
		effort = cmp.Or(effort, hs.Effort)
		sessionID = cmp.Or(hs.Session, sessionID)
	}
	st.recordUnitUsage(UnitUsageSnapshot{
		Unit:               u.Name,
		Instance:           instID,
		State:              stateName,
		Effort:             effort,
		Attempt:            st.unitAttempt(u, u.Name),
		SessionID:          sessionID,
		Outcome:            outcome,
		SubmissionRefusals: openRefusals,
		LaunchCause:        cmp.Or(u.launchCause, LaunchCauseInitial),
		Labels:             labels,
		Usage: harness.Usage{
			TotalTokens:   int64(tokens),
			UnpricedTurns: unpriced,
			Harness:       st.usageUnitHarness(u),
			Model:         st.unitSpawnModel(in, u),
		},
		HasUsage: tokens > 0,
	}, at, false)
}

// updateLegacyAttachedTokens applies a legacy MetadataAttachedData.Tokens
// reading onto a synthesized legacy unit entry that still lacks usage.
func (st *runState) updateLegacyAttachedTokens(name string) {
	prev, ok := st.usageUnits[name]
	if !ok || prev.HasUsage {
		return
	}
	tokens := st.unitTokens[name]
	if tokens <= 0 {
		return
	}
	prev.Usage.TotalTokens = int64(tokens)
	prev.Usage.UnpricedTurns = 1
	prev.HasUsage = true
	st.usageUnits[name] = prev
}

// recordRetiredHeadless tracks a retired claimed headless launch so post-exit
// stream harvesting can finalize it even when retired via loss or withdrawal.
func (st *runState) recordRetiredHeadless(u *unit) {
	if u == nil || u.Name == "" || u.Claim == nil || u.waveClaim() || (!u.State.claimed() && u.State != UnitHeld) {
		return
	}
	if st.isHeadlessFinal(u.Name) {
		return
	}
	hs := effectiveHeadlessOf(u)
	if hs == nil {
		return
	}
	if st.retiredHeadless == nil {
		st.retiredHeadless = map[string]HeadlessStartedData{}
	}
	st.retiredHeadless[u.Name] = *hs
}

// foldHeadlessSeedUsage folds a completed non-reserved prompt-cache seed record
// with harvested stream usage into st.usageUnits as "seed:<session>".
func (st *runState) foldHeadlessSeedUsage(d HeadlessSeedData, at time.Time) {
	if d.Reserved || d.Session == "" || d.Usage == nil {
		return
	}
	u := *d.Usage
	u.Harness = cmp.Or(u.Harness, normalizeHarness(d.Harness))
	u.Model = cmp.Or(u.Model, d.Model)
	cum := d.CumulativeUsage
	if cum == nil && d.ForkOf == "" {
		uCopy := u
		cum = &uCopy
	}
	st.recordUnitUsage(UnitUsageSnapshot{
		Unit:            "seed:" + d.Session,
		Instance:        "",
		State:           "seed",
		Effort:          d.Effort,
		SessionID:       d.Session,
		Outcome:         UnitOutcomeSeed,
		Labels:          canonicalLabels(d.Labels),
		Usage:           u,
		CumulativeUsage: cum,
		HasUsage:        true,
		Init:            d.Init,
	}, at, false)
}

func (st *runState) finalizeCoordSpan(idx int, snap CoordinatorUsageSnapshot, at time.Time) {
	if idx < 0 || idx >= len(st.coordSpans) {
		return
	}
	sp := &st.coordSpans[idx]
	sp.Harness = cmp.Or(sp.Harness, normalizeHarness(snap.Harness))
	sp.Root = cmp.Or(sp.Root, snap.Root)
	sp.Final = snap.Usage
	sp.Final.Harness = cmp.Or(sp.Final.Harness, normalizeHarness(snap.Harness), sp.Harness)
	sp.FinalKnown = true
	if !at.IsZero() {
		sp.UpdatedAt = at
	}
	if st.activeCoordSpan == idx+1 {
		st.activeCoordSpan = 0
	}
}

// foldCoordinatorData updates st.coordSpans and st.activeCoordSpan from a
// JournalCoordinator record, closing any superseded active span first and
// opening a fresh non-program span per driving interval.
func (st *runState) foldCoordinatorData(d CoordinatorData, at time.Time) {
	prev := st.activeCoord()
	if prev != nil && (d.Program || d.Session == "" || d.Session != prev.Session) {
		if d.PrevFinal != nil && d.PrevFinal.Known && d.PrevFinal.Session == prev.Session {
			st.finalizeCoordSpan(st.activeCoordSpan-1, *d.PrevFinal, at)
			d.PrevFinal = nil
		}
		st.activeCoordSpan = 0
	}
	if d.PrevFinal != nil && d.PrevFinal.Known && d.PrevFinal.Session != "" {
		st.applyCoordinatorFinal(*d.PrevFinal, at)
	}
	if d.Program || d.Session == "" {
		return
	}
	if cur := st.activeCoord(); cur != nil && cur.Session == d.Session {
		cur.Harness = cmp.Or(normalizeHarness(d.Harness), cur.Harness)
		cur.Root = cmp.Or(d.Root, cur.Root)
		if !at.IsZero() {
			cur.UpdatedAt = at
		}
		if !cur.BaselineKnown && d.Baseline != nil && d.Baseline.Known {
			cur.Baseline = d.Baseline.Usage
			cur.Baseline.Harness = cmp.Or(cur.Baseline.Harness, normalizeHarness(d.Baseline.Harness), cur.Harness)
			cur.BaselineKnown = true
			cur.Root = cmp.Or(d.Baseline.Root, cur.Root)
		}
		return
	}
	span := coordUsageSpan{
		Session:   d.Session,
		Harness:   normalizeHarness(d.Harness),
		Root:      d.Root,
		UpdatedAt: at,
	}
	if d.Baseline != nil && d.Baseline.Known {
		span.Baseline = d.Baseline.Usage
		span.Baseline.Harness = cmp.Or(span.Baseline.Harness, normalizeHarness(d.Baseline.Harness), span.Harness)
		span.BaselineKnown = true
		span.Root = cmp.Or(d.Baseline.Root, span.Root)
	}
	st.coordSpans = append(st.coordSpans, span)
	st.activeCoordSpan = len(st.coordSpans)
}

// applyCoordinatorFinal records a finalized coordinator transcript snapshot on
// the active or latest unfinalized span of snap.Session.
func (st *runState) applyCoordinatorFinal(snap CoordinatorUsageSnapshot, at time.Time) {
	if snap.Session == "" || !snap.Known {
		return
	}
	if cur := st.activeCoord(); cur != nil && cur.Session == snap.Session && !cur.FinalKnown {
		st.finalizeCoordSpan(st.activeCoordSpan-1, snap, at)
		return
	}
	for i := len(st.coordSpans) - 1; i >= 0; i-- {
		if st.coordSpans[i].Session == snap.Session && !st.coordSpans[i].FinalKnown {
			st.finalizeCoordSpan(i, snap, at)
			return
		}
	}
	h := normalizeHarness(snap.Harness)
	u := snap.Usage
	u.Harness = cmp.Or(u.Harness, h)
	st.coordSpans = append(st.coordSpans, coordUsageSpan{
		Session:    snap.Session,
		Harness:    h,
		Root:       snap.Root,
		Final:      u,
		FinalKnown: true,
		UpdatedAt:  at,
	})
}

// updateCoordRoot updates the active (or latest unfinalized) coordinator span's
// records root after a DegradedRootChanged record.
func (st *runState) updateCoordRoot(session, root string, at time.Time) {
	if session == "" || root == "" {
		return
	}
	if cur := st.activeCoord(); cur != nil && cur.Session == session {
		cur.Root = root
		if !at.IsZero() {
			cur.UpdatedAt = at
		}
		return
	}
	for i := len(st.coordSpans) - 1; i >= 0; i-- {
		if st.coordSpans[i].Session == session && !st.coordSpans[i].FinalKnown {
			st.coordSpans[i].Root = root
			if !at.IsZero() {
				st.coordSpans[i].UpdatedAt = at
			}
			return
		}
	}
}

// clearUnfinalizedCoordOnRewind drops unfinalized pre-rewind coordinator
// spans and source-run headless tracking on *RewoundData fold so driving a
// rewind fork captures a clean post-rewind baseline.
func (st *runState) clearUnfinalizedCoordOnRewind() {
	st.retiredHeadless = nil
	st.activeCoordSpan = 0
	if len(st.coordSpans) == 0 {
		st.coordSpans = nil
		return
	}
	var kept []coordUsageSpan
	for _, sp := range st.coordSpans {
		if sp.FinalKnown {
			kept = append(kept, sp)
		}
	}
	st.coordSpans = kept
}

// runPhase derives the run's phase using heldAt and waitingOnHolds so
// Engine.Status and Engine.Usage report RunEnded, RunBlocked, and RunRunning
// identically across root and nested Sub, Map, and SpawnGraph instances.
func (c *cycle) runPhase() string {
	if c.st.ended {
		return RunEnded
	}
	if _, held := c.heldAt(); held || c.waitingOnHolds() {
		return RunBlocked
	}
	return RunRunning
}

// endedUsageComplete reports whether run's materialized usage tables have no
// remaining unresolved coordinator transcript or unexited headless stream.
// Active (!st.ended) runs always report true for their committed snapshot.
func (st *runState) endedUsageComplete(liveCoord map[int]harness.Usage, exitedHeadless map[string]bool) bool {
	if st == nil || !st.ended {
		return true
	}
	if idx := st.activeCoordSpan - 1; idx >= 0 && idx < len(st.coordSpans) {
		sp := st.coordSpans[idx]
		if !sp.FinalKnown {
			if _, hasLive := liveCoord[idx]; !hasLive {
				if sp.BaselineKnown || (sp.Root != "" && hasCoordinatorTelemetry(sp.Harness)) {
					return false
				}
			}
		}
	}
	complete := true
	st.eachUnfinalizedHeadless(func(name string, _ HeadlessStartedData) bool {
		if !exitedHeadless[name] {
			complete = false
			return false
		}
		return true
	})
	return complete
}

// usageCacheDelta tracks whether a cycle mutated usage state since cleanFrom
// and which usage_units rows (when !full) changed.
type usageCacheDelta struct {
	cleanFrom int64
	dirty     bool
	full      bool
	units     map[string]bool
}

func claimedInstanceUnitName(st *runState, instID string) string {
	if st == nil {
		return ""
	}
	in := st.insts[instID]
	if in == nil || in.Unit == nil || in.Unit.Name == "" || in.Unit.Claim == nil || in.Unit.waveClaim() {
		return ""
	}
	if !in.Unit.State.claimed() && in.Unit.State != UnitHeld {
		return ""
	}
	return in.Unit.Name
}

// dirtyUsageForRecord reports, before r is applied to st, whether folding r
// can change st.usageReport or st.endedUsageComplete, naming the single affected
// unit row when the change is localized to one unit (or full=true when all
// usage rows may be affected).
func dirtyUsageForRecord(st *runState, r JournalRecord) (unitName string, dirty, full bool) {
	switch r.Kind {
	case JournalRunStarted, JournalRewound, JournalCoordinator:
		return "", true, true
	case JournalRunEnded:
		if r.Instance != "" {
			return "", false, false
		}
		return "", true, false
	case JournalAccepted:
		var d struct {
			Computed  bool
			UnitUsage *UnitUsageSnapshot
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if d.Computed {
			return "", false, false
		}
		if d.UnitUsage != nil && d.UnitUsage.Unit != "" {
			return d.UnitUsage.Unit, true, false
		}
		if name := claimedInstanceUnitName(st, r.Instance); name != "" {
			return name, true, false
		}
		return "", false, false
	case JournalRefused, JournalRouteOffCandidates, JournalPromptOffCandidates,
		JournalBackoffScheduled, JournalRetried:
		var d struct {
			UnitUsage *UnitUsageSnapshot
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if d.UnitUsage != nil && d.UnitUsage.Unit != "" {
			return d.UnitUsage.Unit, true, false
		}
		if st == nil {
			return "", true, true
		}
		if name := claimedInstanceUnitName(st, r.Instance); name != "" {
			return name, true, false
		}
		return "", false, false
	case JournalChildSettled:
		var d struct {
			ID        string
			Running   bool
			UnitUsage *UnitUsageSnapshot
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if d.Running {
			return "", false, false
		}
		if d.UnitUsage != nil && d.UnitUsage.Unit != "" {
			return d.UnitUsage.Unit, true, false
		}
		if st == nil {
			return "", true, true
		}
		if name := claimedInstanceUnitName(st, d.ID); name != "" {
			if ch := st.insts[d.ID]; ch != nil && ch.Unit != nil && !ch.Unit.State.terminal() {
				return name, true, false
			}
		}
		return "", false, false
	case JournalAttemptLost, JournalWithdrawn, JournalUnitHeld, JournalLateVote:
		var d struct {
			Name      string
			Cause     string
			UnitUsage *UnitUsageSnapshot
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if r.Kind == JournalAttemptLost && d.Cause == LostCauseFork {
			return "", false, false
		}
		if d.UnitUsage != nil && d.UnitUsage.Unit != "" {
			return d.UnitUsage.Unit, true, false
		}
		if r.Kind == JournalLateVote {
			if d.Name != "" {
				return d.Name, true, false
			}
			return "", true, true
		}
		if st == nil {
			return "", true, true
		}
		if d.Name != "" {
			if _, u, ok := st.unitByName(d.Name); ok && u.Claim != nil && !u.waveClaim() && (u.State.claimed() || u.State == UnitHeld) {
				return u.Name, true, false
			}
		}
		if name := claimedInstanceUnitName(st, r.Instance); name != "" {
			return name, true, false
		}
		return "", false, false
	case JournalMetadataAttached:
		var d struct {
			Name      string
			Agent     string
			Tokens    int
			UnitUsage *UnitUsageSnapshot
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if d.UnitUsage == nil && d.Tokens <= 0 {
			if d.Agent != "" && d.Name != "" {
				if st == nil {
					return "", true, true
				}
				if _, has := st.usageUnits[d.Name]; has {
					return d.Name, true, false
				}
			}
			return "", false, false
		}
		if d.UnitUsage != nil && d.UnitUsage.Unit != "" {
			return d.UnitUsage.Unit, true, false
		}
		if d.Name != "" {
			return d.Name, true, false
		}
		return "", true, true
	case JournalHeadlessSeeded:
		var d struct {
			Reserved bool
			Session  string
			Usage    *harness.Usage
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if d.Reserved || d.Session == "" || d.Usage == nil {
			return "", false, false
		}
		return "seed:" + d.Session, true, false
	case JournalDegraded:
		var d struct {
			Kind DegradedKind
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if d.Kind == DegradedRootChanged {
			return "", true, false
		}
		return "", false, false
	case JournalEffectSettled:
		var d struct {
			Applied bool
			Refused *RefusedData
		}
		if json.Unmarshal(r.Data, &d) != nil {
			return "", true, true
		}
		if !d.Applied && d.Refused != nil && d.Refused.UnitUsage != nil {
			if d.Refused.UnitUsage.Unit != "" {
				return d.Refused.UnitUsage.Unit, true, false
			}
			return "", true, true
		}
		return "", false, false
	default:
		return "", false, false
	}
}

type liveHeadlessSample struct {
	usage             harness.Usage
	hasUsage          bool
	sessionID         string
	forkCacheStatus   ForkCacheStatus
	forkParentContext int64
}

// usageReport derives an immutable UsageReport from st and optional read-only
// live coordinator/headless samples.
func (st *runState) usageReport(run RunID, phase string, liveCoord map[int]harness.Usage, liveHeadless map[string]liveHeadlessSample) UsageReport {
	if phase == "" {
		if st != nil && st.ended {
			phase = RunEnded
		} else {
			phase = RunRunning
		}
	}
	rep := UsageReport{
		Run:     run,
		Phase:   phase,
		ByLabel: []LabelUsage{},
		Total:   LabelUsage{Label: "TOTAL", IsTotal: true},
		Units:   []UnitUsageRow{},
	}

	for _, name := range st.usageOrder {
		u, ok := st.usageUnits[name]
		if !ok {
			continue
		}
		usage := u.Usage
		hasUsage := u.HasUsage
		sessionID := u.SessionID
		forkStatus := u.ForkCacheStatus
		forkParentCtx := u.ForkParentContext
		if sample, hasLive := liveHeadless[name]; hasLive && !u.HeadlessFinal {
			sessionID = cmp.Or(sessionID, sample.sessionID)
			if sample.hasUsage {
				hasUsage = true
				live := sample.usage
				live.Harness = cmp.Or(live.Harness, usage.Harness)
				live.Model = cmp.Or(live.Model, usage.Model)
				usage = live
				if sample.forkCacheStatus != ForkCacheUnchecked {
					forkStatus = sample.forkCacheStatus
					forkParentCtx = sample.forkParentContext
				}
			}
		}
		labels := []string{}
		if len(u.Labels) > 0 {
			labels = slices.Clone(u.Labels)
		}
		endedAt := ""
		if !u.EndedAt.IsZero() {
			endedAt = u.EndedAt.UTC().Format(time.RFC3339Nano)
		}
		rep.Units = append(rep.Units, UnitUsageRow{
			RunID:                     run,
			UnitName:                  u.Unit,
			InstanceID:                u.Instance,
			State:                     u.State,
			Harness:                   usage.Harness,
			Model:                     usage.Model,
			Effort:                    u.Effort,
			Attempt:                   u.Attempt,
			SessionID:                 sessionID,
			Outcome:                   u.Outcome,
			SubmissionRefusals:        u.SubmissionRefusals,
			LaunchCause:               u.LaunchCause,
			Labels:                    labels,
			InputTokens:               usage.InputTokens,
			OutputTokens:              usage.OutputTokens,
			CacheReadTokens:           usage.CacheReadTokens,
			CacheWriteTokens:          usage.CacheWriteTokens,
			CacheWrite5mTokens:        usage.CacheWrite5mTokens,
			CacheWrite1hTokens:        usage.CacheWrite1hTokens,
			ReasoningTokens:           usage.ReasoningTokens,
			TotalTokens:               usage.TotalTokens,
			FirstTurnInputTokens:      usage.FirstTurnInputTokens,
			FirstTurnCacheReadTokens:  usage.FirstTurnCacheReadTokens,
			FirstTurnCacheWriteTokens: usage.FirstTurnCacheWriteTokens,
			CacheDropCount:            usage.CacheDropCount,
			CacheDropLostTokens:       usage.CacheDropLostTokens,
			ForkCacheStatus:           forkStatus,
			ForkParentContext:         forkParentCtx,
			CostUSD:                   usage.CostUSD,
			CostReported:              usage.CostReported,
			Partial:                   u.Partial,
			UsageUnavailable:          !hasUsage,
			EndedAt:                   endedAt,
		})
	}

	var (
		coordCount         int
		anyClamped         bool
		anyUnknownBaseline bool
		coordAgg           harness.Usage
		coordEndedAt       time.Time
		coordSessionID     string
		coordMultiSession  bool
	)
	noteCoordSession := func(s string) {
		if coordMultiSession {
			return
		}
		if s == "" {
			coordMultiSession = true
			coordSessionID = ""
			return
		}
		if coordSessionID == "" {
			coordSessionID = s
		} else if coordSessionID != s {
			coordMultiSession = true
			coordSessionID = ""
		}
	}
	for _, sp := range st.coordSpans {
		if sp.Session != "" {
			noteCoordSession(sp.Session)
		}
	}
	for i, sp := range st.coordSpans {
		var (
			after        harness.Usage
			hasAfter     bool
			missingFinal bool
		)
		switch {
		case sp.FinalKnown:
			after, hasAfter = sp.Final, true
		case liveCoord != nil:
			if live, ok := liveCoord[i]; ok {
				after, hasAfter = live, true
			}
		}
		if !hasAfter {
			if !st.ended {
				continue
			}
			if sp.BaselineKnown {
				after, hasAfter, missingFinal = sp.Baseline, true, true
			}
		}
		if !sp.BaselineKnown {
			if hasAfter && (after.HasTokens() || after.CostUSD > 0) {
				anyUnknownBaseline = true
			}
			continue
		}
		if !hasAfter {
			continue
		}
		delta, clamped := after.Diff(sp.Baseline)
		if missingFinal {
			delta.UnpricedTurns = max(delta.UnpricedTurns, 1)
			delta.CostReported = false
		}
		delta.Harness = cmp.Or(delta.Harness, sp.Harness)

		if coordCount == 0 {
			coordAgg = delta
		} else {
			coordAgg = coordAgg.Add(delta)
		}
		coordCount++
		noteCoordSession(sp.Session)
		anyClamped = anyClamped || clamped
		if sp.UpdatedAt.After(coordEndedAt) {
			coordEndedAt = sp.UpdatedAt
		}
	}
	if anyClamped || anyUnknownBaseline {
		rep.CoordinatorPartial = true
	}
	if coordCount > 0 {
		if st.endedAt.After(coordEndedAt) {
			coordEndedAt = st.endedAt
		}
		if anyClamped {
			coordAgg.CostUSD = 0
			coordAgg.CostReported = false
		}
		endedAt := ""
		if !coordEndedAt.IsZero() {
			endedAt = coordEndedAt.UTC().Format(time.RFC3339Nano)
		}
		rep.Units = append(rep.Units, UnitUsageRow{
			RunID:               run,
			UnitName:            "coordinator",
			InstanceID:          "",
			State:               "coordinator",
			Harness:             coordAgg.Harness,
			Model:               coordAgg.Model,
			SessionID:           coordSessionID,
			Outcome:             UnitOutcomeCoordinator,
			Labels:              []string{"coordinator"},
			InputTokens:         coordAgg.InputTokens,
			OutputTokens:        coordAgg.OutputTokens,
			CacheReadTokens:     coordAgg.CacheReadTokens,
			CacheWriteTokens:    coordAgg.CacheWriteTokens,
			CacheWrite5mTokens:  coordAgg.CacheWrite5mTokens,
			CacheWrite1hTokens:  coordAgg.CacheWrite1hTokens,
			ReasoningTokens:     coordAgg.ReasoningTokens,
			TotalTokens:         coordAgg.TotalTokens,
			CacheDropCount:      coordAgg.CacheDropCount,
			CacheDropLostTokens: coordAgg.CacheDropLostTokens,
			CostUSD:             coordAgg.CostUSD,
			CostReported:        coordAgg.CostReported,
			Partial:             anyClamped || anyUnknownBaseline,
			EndedAt:             endedAt,
		})
	}

	labelSet := map[string]bool{}
	for _, row := range rep.Units {
		accumulateUsageRow(&rep.Total, row)
		for _, l := range row.Labels {
			labelSet[l] = true
		}
	}
	for _, label := range slices.Sorted(maps.Keys(labelSet)) {
		lu := LabelUsage{Label: label}
		for _, row := range rep.Units {
			if slices.Contains(row.Labels, label) {
				accumulateUsageRow(&lu, row)
			}
		}
		rep.ByLabel = append(rep.ByLabel, lu)
	}
	rep.ForkCacheWarnings = forkCacheWarningsFromUnits(rep.Units)
	return rep
}

func accumulateUsageRow(dst *LabelUsage, row UnitUsageRow) {
	dst.UnitCount++
	if row.CostReported {
		dst.ReportedCostUnits++
	} else {
		dst.UnreportedCostUnits++
	}
	if row.UsageUnavailable {
		dst.UnknownUsageUnits++
	}
	if row.Partial {
		dst.PartialUnits++
	}
	dst.InputTokens += row.InputTokens
	dst.OutputTokens += row.OutputTokens
	dst.CacheReadTokens += row.CacheReadTokens
	dst.CacheWriteTokens += row.CacheWriteTokens
	dst.CacheWrite5mTokens += row.CacheWrite5mTokens
	dst.CacheWrite1hTokens += row.CacheWrite1hTokens
	dst.ReasoningTokens += row.ReasoningTokens
	dst.TotalTokens += row.TotalTokens
	dst.CacheDropCount += row.CacheDropCount
	dst.CacheDropLostTokens += row.CacheDropLostTokens
	dst.CostUSD += row.CostUSD
	dst.CostReported = dst.UnitCount > 0 && dst.UnreportedCostUnits == 0
}

// Usage computes the current or final UsageReport of run without mutating the
// journal events table. Active or sandbox-unfinalized coordinator spans and
// unfinalized retired headless streams are sampled read-only in memory; when
// run is backed by a SQLite run.db with missing, stale, or newly completable
// materialized usage tables, Usage best-effort materializes usage_units and
// usage_by_label.
func (e *Engine) Usage(run RunID) (UsageReport, error) {
	return e.UsageSince(run, 0)
}

// UsageSince computes the UsageReport of run counting only work and coordinator
// spans strictly after journal sequence number sinceSeq. When sinceSeq is 0, it
// returns the full run report and best-effort materializes SQLite usage tables;
// when sinceSeq > 0, it folds from the journal in memory without touching
// cached full-run usage tables.
func (e *Engine) UsageSince(run RunID, sinceSeq int64) (UsageReport, error) {
	if sinceSeq < 0 {
		return UsageReport{}, fmt.Errorf("%w: --since-seq must be 0 or more", ErrRejected)
	}
	if sinceSeq > 0 {
		return e.usageSinceSlice(run, sinceSeq)
	}
	var (
		rep               UsageReport
		lastSeq           int64
		ended             bool
		complete          bool
		resolvedAnyLive   bool
		resolvedNewNative bool
		committedRep      UsageReport
	)
	err := e.withReadOnly(run, func(c *cycle) error {
		rep, committedRep, ended, lastSeq, complete, resolvedAnyLive, resolvedNewNative = c.sampleAndReportUsage(run)
		return nil
	})
	if err != nil {
		return UsageReport{}, err
	}
	e.ensureSQLiteUsageMaterializedWith(run, committedRep, lastSeq, ended, complete, resolvedAnyLive, resolvedNewNative)
	return rep, nil
}

func (e *Engine) usageSinceSlice(run RunID, sinceSeq int64) (UsageReport, error) {
	recs, err := e.readRecords(run)
	if err != nil {
		return UsageReport{}, err
	}
	def, err := e.defFor(recs[0])
	if err != nil {
		return UsageReport{}, err
	}
	st := &runState{def: def, insts: map[string]*instance{}}
	st.initIndex()
	var (
		cutDone     bool
		preCutUnits map[string]bool
	)
	resetUsage := func() {
		if len(st.usageUnits) > 0 {
			preCutUnits = make(map[string]bool, len(st.usageUnits))
			for name := range st.usageUnits {
				preCutUnits[name] = true
			}
		}
		st.usageUnits = nil
		st.usageOrder = nil
		st.retiredHeadless = nil
		st.coordSpans = nil
		st.activeCoordSpan = 0
		cutDone = true
	}
	for i, r := range recs {
		if !cutDone && r.Seq > sinceSeq {
			resetUsage()
		}
		if i == 0 && r.Kind != JournalRunStarted {
			return UsageReport{}, fmt.Errorf("%w: first record is %s, not run_started", ErrCorruptJournal, r.Kind)
		}
		if err := st.apply(r); err != nil {
			return UsageReport{}, err
		}
	}
	if !cutDone {
		resetUsage()
	}
	if len(preCutUnits) > 0 && len(st.usageUnits) > 0 {
		for name := range preCutUnits {
			delete(st.usageUnits, name)
			delete(st.retiredHeadless, name)
		}
		st.usageOrder = slices.DeleteFunc(st.usageOrder, func(name string) bool {
			return preCutUnits[name]
		})
	}
	c := &cycle{
		e:          e,
		run:        run,
		loadedRecs: recs,
		firstRec:   recs[0],
		lastSeq:    recs[len(recs)-1].Seq,
		defHash:    foldedDefHash(def, st),
		st:         st,
		dry:        true,
		lockFree:   true,
	}
	rep, _, _, _, _, _, _ := c.sampleAndReportUsage(run)
	return rep, nil
}

func (c *cycle) sampleUnresolvedNativeUnits(liveSamples *map[string]liveHeadlessSample) bool {
	if c == nil || c.st == nil || len(c.st.endedUnits) == 0 {
		return false
	}
	type key struct{ harness, root, session string }
	type candidate struct {
		name         string
		end          endedUnit
		want         harness.Want
		needIdentity bool
		needUsage    bool
	}
	groups := map[key][]candidate{}
	var order []key
	for _, name := range c.st.usageOrder {
		end, ok := c.st.endedUnits[name]
		if !ok || end.Headless != nil || end.ChildHarness != "" || end.Bound == "" {
			continue
		}
		if end.Claim == (unitClaim{Harness: waveSession, Session: waveSession, Agent: waveSession}) {
			continue
		}
		prev, hasPrev := c.st.usageUnits[name]
		needIdentity := end.Claim.Agent == "" || end.Claim.Transcript == ""
		needUsage := !hasPrev || !prev.HasUsage
		needSession := !hasPrev || prev.SessionID == ""
		if !needUsage && !needSession {
			continue
		}
		resolveHarness := normalizeHarness(cmp.Or(end.Claim.Harness, end.HandHarness))
		resolveRoot := cmp.Or(end.Claim.Root, end.HandRoot)
		resolveSession := cmp.Or(end.Claim.Session, end.HandSession)
		if resolveHarness == "" || (needIdentity && (resolveRoot == "" || resolveSession == "")) {
			continue
		}
		var after time.Time
		if !end.HandedAt.IsZero() {
			after = end.HandedAt.Add(-mtimeSlack)
		}
		w := harness.Want{Token: end.Bound, Agent: end.Claim.Agent, After: after, ErrLog: end.ErrLog}
		k := key{resolveHarness, resolveRoot, resolveSession}
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], candidate{
			name:         name,
			end:          end,
			want:         w,
			needIdentity: needIdentity,
			needUsage:    needUsage,
		})
	}
	if len(order) == 0 {
		return false
	}
	resolvedAny := false
	for _, k := range order {
		cands := groups[k]
		var wants []harness.Want
		for _, cand := range cands {
			if cand.needIdentity {
				wants = append(wants, cand.want)
			}
		}
		var found map[harness.Want]harness.Child
		if len(wants) > 0 && k.root != "" && k.session != "" {
			if tr := harness.For(k.harness).Transcripts(); tr != nil {
				found = tr.Resolve(k.root, k.session, wants)
			}
		}
		for _, cand := range cands {
			agentID := cand.end.Claim.Agent
			transcript := cand.end.Claim.Transcript
			if cand.needIdentity {
				if ch, ok := found[cand.want]; ok {
					if agentID != "" && ch.Agent != "" && agentID != ch.Agent {
						continue
					}
					if agentID == "" {
						agentID = ch.Agent
					}
					if transcript == "" {
						transcript = ch.Transcript
					}
				}
			}
			var uRead harness.Usage
			var readOK bool
			if cand.needUsage && transcript != "" {
				uRead, readOK = harness.ReadUsage(harness.For(k.harness), transcript)
				if readOK {
					uRead.Harness = cmp.Or(uRead.Harness, k.harness)
				}
			}
			prev, hasPrev := c.st.usageUnits[cand.name]
			if readOK {
				if hasPrev {
					uRead.Model = cmp.Or(uRead.Model, prev.Usage.Model)
				}
				if !hasPrev || !prev.HasUsage || uRead != prev.Usage || (agentID != "" && prev.SessionID == "") {
					resolvedAny = true
				}
				if *liveSamples == nil {
					*liveSamples = map[string]liveHeadlessSample{}
				}
				(*liveSamples)[cand.name] = liveHeadlessSample{
					usage:     uRead,
					hasUsage:  true,
					sessionID: agentID,
				}
			} else if agentID != "" && (!hasPrev || prev.SessionID == "") {
				resolvedAny = true
				if *liveSamples == nil {
					*liveSamples = map[string]liveHeadlessSample{}
				}
				(*liveSamples)[cand.name] = liveHeadlessSample{
					sessionID: agentID,
				}
			}
		}
	}
	return resolvedAny
}

func (c *cycle) sampleAndReportUsage(run RunID) (rep, committedRep UsageReport, ended bool, lastSeq int64, complete, resolvedAnyLive, resolvedNewNative bool) {
	var liveCoord map[int]harness.Usage
	var liveHeadless map[string]liveHeadlessSample
	var exitedHeadless map[string]bool
	resolvedNewHeadless := false

	if !c.e.recordedReplay {
		if idx := c.st.activeCoordSpan - 1; idx >= 0 && idx < len(c.st.coordSpans) {
			sp := c.st.coordSpans[idx]
			if !sp.FinalKnown {
				if u, ok := c.e.readCoordinatorUsage(sp.Harness, sp.Root, sp.Session); ok {
					liveCoord = map[int]harness.Usage{idx: u}
				}
			}
		}
		c.st.eachUnfinalizedHeadless(func(name string, hs HeadlessStartedData) bool {
			exited := c.e.headlessProcess().State(hs) == HeadlessExited
			if exited {
				if exitedHeadless == nil {
					exitedHeadless = map[string]bool{}
				}
				exitedHeadless[name] = true
			}
			r := c.readEnrichedHeadlessStream(hs, c.st.usageUnits[name].SessionID)
			sessID := cmp.Or(hs.Session, r.Session)
			if u, _, ok := normalizeHeadlessLaunchUsage(r, hs, hs.Harness, hs.Model); ok {
				var fkStatus ForkCacheStatus
				var fkParentCtx int64
				if exited {
					fkStatus, fkParentCtx = evalForkCacheParity(hs.ForkOf, hs.ForkCrossModel, hs.ForkBaseline, u)
				}
				if prev, hasPrev := c.st.usageUnits[name]; hasPrev {
					u.Harness = cmp.Or(u.Harness, prev.Usage.Harness)
					u.Model = cmp.Or(u.Model, prev.Usage.Model)
					if u != prev.Usage || (fkStatus != ForkCacheUnchecked && fkStatus != prev.ForkCacheStatus) || (sessID != "" && prev.SessionID == "") {
						resolvedNewHeadless = true
					}
				} else {
					resolvedNewHeadless = true
				}
				if liveHeadless == nil {
					liveHeadless = map[string]liveHeadlessSample{}
				}
				liveHeadless[name] = liveHeadlessSample{
					usage:             u,
					hasUsage:          true,
					sessionID:         sessID,
					forkCacheStatus:   fkStatus,
					forkParentContext: fkParentCtx,
				}
			} else if sessID != "" {
				if prev, hasPrev := c.st.usageUnits[name]; !hasPrev || prev.SessionID == "" {
					resolvedNewHeadless = true
				}
				if liveHeadless == nil {
					liveHeadless = map[string]liveHeadlessSample{}
				}
				liveHeadless[name] = liveHeadlessSample{
					sessionID: sessID,
				}
			}
			return true
		})
		resolvedNewNative = c.sampleUnresolvedNativeUnits(&liveHeadless)
	}

	phase := c.runPhase()
	var activeLabelRules []LabelRule
	if len(c.st.segments) > 0 {
		if sm, err := c.currentModels(""); err == nil && len(sm.LabelRules) > 0 {
			activeLabelRules = slices.Clone(sm.LabelRules)
		}
	}
	rep = c.st.usageReport(run, phase, liveCoord, liveHeadless)
	rep.LabelRules = slices.Clone(activeLabelRules)
	ended = c.st.ended
	lastSeq = c.lastSeq
	if !ended {
		committedRep = c.st.usageReport(run, phase, nil, nil)
		committedRep.LabelRules = slices.Clone(activeLabelRules)
		complete = true
		resolvedAnyLive = false
		resolvedNewNative = false
	} else {
		committedRep = rep
		complete = c.st.endedUsageComplete(liveCoord, exitedHeadless)
		resolvedAnyLive = complete || len(liveCoord) > 0 || resolvedNewHeadless || resolvedNewNative || len(exitedHeadless) > 0
	}
	return rep, committedRep, ended, lastSeq, complete, resolvedAnyLive, resolvedNewNative
}
