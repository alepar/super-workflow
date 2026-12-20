package harness

import (
	"cmp"
	"encoding/json"
	"math"
	"strings"
)

// Usage holds normalized token and reported cost metrics for an agent session
// or headless stream.
type Usage struct {
	InputTokens               int64   `json:"inputTokens,omitempty"`
	OutputTokens              int64   `json:"outputTokens,omitempty"`
	CacheReadTokens           int64   `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens          int64   `json:"cacheWriteTokens,omitempty"`
	CacheWrite5mTokens        int64   `json:"cacheWrite5mTokens,omitempty"`
	CacheWrite1hTokens        int64   `json:"cacheWrite1hTokens,omitempty"`
	ReasoningTokens           int64   `json:"reasoningTokens,omitempty"`
	TotalTokens               int64   `json:"totalTokens,omitempty"`
	FirstTurnInputTokens      int64   `json:"firstTurnInputTokens,omitempty"`
	FirstTurnCacheReadTokens  int64   `json:"firstTurnCacheReadTokens,omitempty"`
	FirstTurnCacheWriteTokens int64   `json:"firstTurnCacheWriteTokens,omitempty"`
	FirstTurnAggregated       bool    `json:"firstTurnAggregated,omitempty"`
	LastTurnContextTokens     int64   `json:"lastTurnContextTokens,omitempty"`
	LastTurnAggregated        bool    `json:"lastTurnAggregated,omitempty"`
	CacheDropCount            int     `json:"cacheDropCount,omitempty"`
	CacheDropLostTokens       int64   `json:"cacheDropLostTokens,omitempty"`
	CostUSD                   float64 `json:"costUSD,omitempty"`
	CostReported              bool    `json:"costReported,omitempty"`
	UnpricedTurns             int64   `json:"unpricedTurns,omitempty"`
	Model                     string  `json:"model,omitempty"`
	Harness                   string  `json:"harness,omitempty"`
}

// UsageDetailer is an optional capability on Adapter that extracts structured
// token and reported cost telemetry from a session transcript.
type UsageDetailer interface {
	UsageDetail(transcript string) (Usage, bool)
}

var _ = []UsageDetailer{claude{}, codex{}, pi{}, agy{}}

// IsZero reports whether u is the zero Usage value.
func (u Usage) IsZero() bool { return u == (Usage{}) }

// HasTokens reports whether any token counter on u is non-zero.
func (u Usage) HasTokens() bool {
	return u.InputTokens != 0 ||
		u.OutputTokens != 0 ||
		u.CacheReadTokens != 0 ||
		u.CacheWriteTokens != 0 ||
		u.CacheWrite5mTokens != 0 ||
		u.CacheWrite1hTokens != 0 ||
		u.ReasoningTokens != 0 ||
		u.TotalTokens != 0
}

// entryCost evaluates a single usage entry's reported USD cost pointer.
// A positive finite cost reports (*cost, true); a zero finite cost reports
// (0, true) only when the entry consumed zero tokens (!hasTokens). Missing,
// non-finite, negative, or zero-with-tokens cost values return (0, false).
func entryCost(cost *float64, hasTokens bool) (float64, bool) {
	if cost == nil || math.IsNaN(*cost) || math.IsInf(*cost, 0) || *cost < 0 {
		return 0, false
	}
	if *cost > 0 {
		return *cost, true
	}
	if !hasTokens {
		return 0, true
	}
	return 0, false
}

// Add combines two Usage readings, treating Usage{} as the additive identity.
func (u Usage) Add(other Usage) Usage {
	if u.IsZero() {
		return other
	}
	if other.IsZero() {
		return u
	}
	model := u.Model
	if other.Model != "" && u.Model != other.Model {
		model = other.Model
	}
	unpriced := u.UnpricedTurns + other.UnpricedTurns
	ftIn, ftRead, ftWrite, ftAgg := u.FirstTurnInputTokens, u.FirstTurnCacheReadTokens, u.FirstTurnCacheWriteTokens, u.FirstTurnAggregated
	if ftIn == 0 && ftRead == 0 && ftWrite == 0 {
		ftIn, ftRead, ftWrite, ftAgg = other.FirstTurnInputTokens, other.FirstTurnCacheReadTokens, other.FirstTurnCacheWriteTokens, other.FirstTurnAggregated
	}
	lastCtx, lastAgg := u.LastTurnContextTokens, u.LastTurnAggregated
	if other.LastTurnContextTokens != 0 {
		lastCtx, lastAgg = other.LastTurnContextTokens, other.LastTurnAggregated
	}
	return Usage{
		InputTokens:               u.InputTokens + other.InputTokens,
		OutputTokens:              u.OutputTokens + other.OutputTokens,
		CacheReadTokens:           u.CacheReadTokens + other.CacheReadTokens,
		CacheWriteTokens:          u.CacheWriteTokens + other.CacheWriteTokens,
		CacheWrite5mTokens:        u.CacheWrite5mTokens + other.CacheWrite5mTokens,
		CacheWrite1hTokens:        u.CacheWrite1hTokens + other.CacheWrite1hTokens,
		ReasoningTokens:           u.ReasoningTokens + other.ReasoningTokens,
		TotalTokens:               u.TotalTokens + other.TotalTokens,
		FirstTurnInputTokens:      ftIn,
		FirstTurnCacheReadTokens:  ftRead,
		FirstTurnCacheWriteTokens: ftWrite,
		FirstTurnAggregated:       ftAgg,
		LastTurnContextTokens:     lastCtx,
		LastTurnAggregated:        lastAgg,
		CacheDropCount:            u.CacheDropCount + other.CacheDropCount,
		CacheDropLostTokens:       u.CacheDropLostTokens + other.CacheDropLostTokens,
		CostUSD:                   u.CostUSD + other.CostUSD,
		CostReported:              u.CostReported && other.CostReported && unpriced == 0,
		UnpricedTurns:             unpriced,
		Model:                     model,
		Harness:                   cmp.Or(u.Harness, other.Harness),
	}
}

// Diff computes per-field after - before for coordinator session snapshots,
// clamping negative counter or cost deltas to zero and reporting whether any
// field was clamped.
func (after Usage) Diff(before Usage) (delta Usage, clamped bool) {
	diffCounter := func(a, b int64) int64 {
		if a < b {
			clamped = true
			return 0
		}
		return a - b
	}
	delta.InputTokens = diffCounter(after.InputTokens, before.InputTokens)
	delta.OutputTokens = diffCounter(after.OutputTokens, before.OutputTokens)
	delta.CacheReadTokens = diffCounter(after.CacheReadTokens, before.CacheReadTokens)
	delta.CacheWriteTokens = diffCounter(after.CacheWriteTokens, before.CacheWriteTokens)
	raw5m := diffCounter(after.CacheWrite5mTokens, before.CacheWrite5mTokens)
	raw1h := diffCounter(after.CacheWrite1hTokens, before.CacheWrite1hTokens)
	delta.ReasoningTokens = diffCounter(after.ReasoningTokens, before.ReasoningTokens)
	delta.TotalTokens = diffCounter(after.TotalTokens, before.TotalTokens)
	delta.CacheDropCount = int(diffCounter(int64(after.CacheDropCount), int64(before.CacheDropCount)))
	delta.CacheDropLostTokens = diffCounter(after.CacheDropLostTokens, before.CacheDropLostTokens)
	delta.LastTurnContextTokens = after.LastTurnContextTokens
	delta.LastTurnAggregated = after.LastTurnAggregated
	delta.UnpricedTurns = diffCounter(after.UnpricedTurns, before.UnpricedTurns)

	if after.CostUSD < before.CostUSD {
		clamped = true
	}
	baselineSplitValid := before.CacheWrite5mTokens >= 0 &&
		before.CacheWrite1hTokens >= 0 &&
		((before.CacheWriteTokens == 0 && before.CacheWrite5mTokens == 0 && before.CacheWrite1hTokens == 0) ||
			(before.CacheWriteTokens > 0 &&
				before.CacheWrite5mTokens <= before.CacheWriteTokens &&
				before.CacheWrite1hTokens == before.CacheWriteTokens-before.CacheWrite5mTokens))
	if !clamped && baselineSplitValid && raw5m <= delta.CacheWriteTokens && raw1h <= delta.CacheWriteTokens-raw5m {
		delta.CacheWrite5mTokens = raw5m
		delta.CacheWrite1hTokens = raw1h
	}
	if clamped {
		delta.CostUSD = 0
		delta.CostReported = false
	} else {
		rawCostDelta := after.CostUSD - before.CostUSD
		if after.CostUSD == before.CostUSD || rawCostDelta < 1e-12 {
			rawCostDelta = 0
		}
		delta.CostUSD = rawCostDelta
		delta.CostReported = delta.UnpricedTurns == 0 &&
			((delta.HasTokens() && delta.CostUSD > 0) ||
				(!delta.HasTokens() && delta.CostUSD == 0 &&
					(after.CostReported || (!after.IsZero() && after.UnpricedTurns == before.UnpricedTurns && delta.CostUSD == 0 && after.CostUSD > 0))))
	}
	delta.Model = cmp.Or(after.Model, before.Model)
	delta.Harness = cmp.Or(after.Harness, before.Harness)
	return delta, clamped
}

// decodeModelName decodes a polymorphic JSON model field that may be a string
// or an {"id": ..., "name": ...} object, returning "" on any other shape.
func decodeModelName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return cmp.Or(strings.TrimSpace(obj.ID), strings.TrimSpace(obj.Name))
	}
	return ""
}

// ReadUsage extracts structured transcript usage from a using UsageDetailer,
// unwrapping adapter decorators up to maxUnwrapDepth and falling back to
// Telemetry.Usage when no layer implements UsageDetailer.
func ReadUsage(a Adapter, transcript string) (Usage, bool) {
	if a == nil {
		return Usage{}, false
	}
	cur := a
	for range maxUnwrapDepth {
		if cur == nil {
			break
		}
		if ud, ok := cur.(UsageDetailer); ok {
			u, ok := ud.UsageDetail(transcript)
			if !ok {
				return Usage{}, false
			}
			if u.Harness == "" {
				u.Harness = a.Name()
			}
			return u, true
		}
		uw, ok := cur.(adapterUnwrapper)
		if !ok {
			break
		}
		cur = uw.Unwrap()
	}

	cur = a
	for range maxUnwrapDepth {
		if cur == nil {
			return Usage{}, false
		}
		if tel, ok := cur.(Telemetry); ok {
			n, ok := tel.Usage(transcript)
			if !ok {
				return Usage{}, false
			}
			return Usage{
				TotalTokens:   int64(n),
				UnpricedTurns: boolToInt64(n > 0),
				Harness:       a.Name(),
			}, true
		}
		uw, ok := cur.(adapterUnwrapper)
		if !ok {
			return Usage{}, false
		}
		cur = uw.Unwrap()
	}
	return Usage{}, false
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
