package harness

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func floatPtr(v float64) *float64 { return &v }

func TestUsageIsZeroAndHasTokens(t *testing.T) {
	t.Parallel()
	var zero Usage
	if !zero.IsZero() {
		t.Fatal("zero Usage must report IsZero() == true")
	}
	if zero.HasTokens() {
		t.Fatal("zero Usage must report HasTokens() == false")
	}

	metaOnly := []Usage{
		{CostUSD: 0.12},
		{CostReported: true},
		{UnpricedTurns: 1},
		{Model: "claude-sonnet-4-6"},
		{Harness: "claude"},
	}
	for i, u := range metaOnly {
		if u.IsZero() {
			t.Errorf("metaOnly[%d] (%+v) reported IsZero() == true", i, u)
		}
		if u.HasTokens() {
			t.Errorf("metaOnly[%d] (%+v) reported HasTokens() == true", i, u)
		}
	}

	tokenBearers := []Usage{
		{InputTokens: 1},
		{OutputTokens: 1},
		{CacheReadTokens: 1},
		{CacheWriteTokens: 1},
		{ReasoningTokens: 1},
		{TotalTokens: 1},
	}
	for i, u := range tokenBearers {
		if u.IsZero() {
			t.Errorf("tokenBearers[%d] (%+v) reported IsZero() == true", i, u)
		}
		if !u.HasTokens() {
			t.Errorf("tokenBearers[%d] (%+v) must report HasTokens() == true", i, u)
		}
	}

	// Verify encoding/json omitzero compatibility via IsZero().
	type holder struct {
		U Usage `json:"u,omitzero"`
	}
	b, err := json.Marshal(holder{})
	if err != nil || string(b) != `{}` {
		t.Fatalf("Marshal(zero holder) = %s, %v; want {}", b, err)
	}
	b, err = json.Marshal(holder{U: Usage{CacheReadTokens: 42}})
	if err != nil || string(b) != `{"u":{"cacheReadTokens":42}}` {
		t.Fatalf("Marshal(non-zero holder) = %s, %v", b, err)
	}

	// New per-turn cache telemetry fields satisfy IsZero() == false, HasTokens() == false,
	// and round-trip cleanly with omitempty.
	turnScalars := []Usage{
		{FirstTurnInputTokens: 10},
		{FirstTurnCacheReadTokens: 20},
		{FirstTurnCacheWriteTokens: 30},
		{FirstTurnAggregated: true},
		{LastTurnContextTokens: 60},
		{LastTurnAggregated: true},
		{CacheDropCount: 1},
		{CacheDropLostTokens: 6000},
	}
	for i, u := range turnScalars {
		if u.IsZero() {
			t.Errorf("turnScalars[%d] (%+v) reported IsZero() == true", i, u)
		}
		if u.HasTokens() {
			t.Errorf("turnScalars[%d] (%+v) reported HasTokens() == true", i, u)
		}
		raw, err := json.Marshal(u)
		if err != nil {
			t.Fatalf("Marshal(turnScalars[%d]): %v", i, err)
		}
		var roundTrip Usage
		if err := json.Unmarshal(raw, &roundTrip); err != nil || roundTrip != u {
			t.Fatalf("round-trip turnScalars[%d]: got %+v (%v), want %+v", i, roundTrip, err, u)
		}
	}
}

func TestEntryCost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		cost      *float64
		hasTokens bool
		wantUSD   float64
		wantOK    bool
	}{
		{"nil without tokens", nil, false, 0, false},
		{"nil with tokens", nil, true, 0, false},
		{"NaN", floatPtr(math.NaN()), true, 0, false},
		{"+Inf", floatPtr(math.Inf(1)), true, 0, false},
		{"-Inf", floatPtr(math.Inf(-1)), false, 0, false},
		{"negative", floatPtr(-0.01), true, 0, false},
		{"zero without tokens", floatPtr(0), false, 0, true},
		{"negative zero without tokens", floatPtr(math.Copysign(0, -1)), false, 0, true},
		{"zero with tokens (unpriced subscription/free turn)", floatPtr(0), true, 0, false},
		{"positive with tokens", floatPtr(0.0425), true, 0.0425, true},
		{"positive without tokens", floatPtr(0.01), false, 0.01, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			usd, ok := entryCost(tc.cost, tc.hasTokens)
			if usd != tc.wantUSD || ok != tc.wantOK {
				t.Fatalf("entryCost(%v, %v) = (%v, %v), want (%v, %v)", tc.cost, tc.hasTokens, usd, ok, tc.wantUSD, tc.wantOK)
			}
		})
	}
}

func TestUsageAdd(t *testing.T) {
	t.Parallel()
	pricedA := Usage{
		InputTokens:      100,
		OutputTokens:     20,
		CacheReadTokens:  500,
		CacheWriteTokens: 30,
		ReasoningTokens:  5,
		TotalTokens:      150,
		CostUSD:          0.25,
		CostReported:     true,
		Model:            "claude-haiku-4-5",
		Harness:          "claude",
	}
	pricedB := Usage{
		InputTokens:      200,
		OutputTokens:     40,
		CacheReadTokens:  700,
		CacheWriteTokens: 10,
		ReasoningTokens:  15,
		TotalTokens:      250,
		CostUSD:          0.50,
		CostReported:     true,
		Model:            "claude-sonnet-4-6",
		Harness:          "claude",
	}

	// Additive identity laws.
	if got := (Usage{}).Add(Usage{}); got != (Usage{}) {
		t.Fatalf("zero.Add(zero) = %+v, want zero", got)
	}
	if got := (Usage{}).Add(pricedA); got != pricedA {
		t.Fatalf("zero.Add(pricedA) = %+v, want %+v", got, pricedA)
	}
	if got := pricedA.Add(Usage{}); got != pricedA {
		t.Fatalf("pricedA.Add(zero) = %+v, want %+v", got, pricedA)
	}

	// Two priced readings sum counters and costs, keep CostReported true, and
	// take the newer non-empty model.
	got := pricedA.Add(pricedB)
	want := Usage{
		InputTokens:      300,
		OutputTokens:     60,
		CacheReadTokens:  1200,
		CacheWriteTokens: 40,
		ReasoningTokens:  20,
		TotalTokens:      400,
		CostUSD:          0.75,
		CostReported:     true,
		UnpricedTurns:    0,
		Model:            "claude-sonnet-4-6",
		Harness:          "claude",
	}
	if got != want {
		t.Fatalf("pricedA.Add(pricedB) =\n%+v\nwant\n%+v", got, want)
	}

	// Empty other.Model keeps u.Model; empty u.Harness falls back to other.Harness.
	u1 := Usage{InputTokens: 10, TotalTokens: 10, CostUSD: 0.01, CostReported: true, Model: "m1"}
	u2 := Usage{InputTokens: 20, TotalTokens: 20, CostUSD: 0.02, CostReported: true, Harness: "pi"}
	merged := u1.Add(u2)
	if merged.Model != "m1" || merged.Harness != "pi" || !merged.CostReported {
		t.Fatalf("u1.Add(u2) = %+v", merged)
	}

	// Mixing a priced reading with an unpriced reading keeps known CostUSD, sums
	// UnpricedTurns, and sets CostReported = false.
	unpriced := Usage{
		InputTokens:   50,
		OutputTokens:  10,
		TotalTokens:   60,
		CostReported:  false,
		UnpricedTurns: 2,
		Harness:       "pi",
	}
	mixed := pricedA.Add(unpriced)
	if mixed.CostReported || mixed.UnpricedTurns != 2 || mixed.CostUSD != 0.25 || mixed.TotalTokens != 210 {
		t.Fatalf("pricedA.Add(unpriced) = %+v", mixed)
	}

	// Non-zero UnpricedTurns forces CostReported false even if CostReported was set.
	inconsistent := Usage{TotalTokens: 10, CostUSD: 0.01, CostReported: true, UnpricedTurns: 1}
	if got := pricedA.Add(inconsistent); got.CostReported || got.UnpricedTurns != 1 {
		t.Fatalf("pricedA.Add(inconsistent) = %+v, want CostReported=false, UnpricedTurns=1", got)
	}

	// Per-turn telemetry combination rules: keep left FirstTurn* triple when non-zero
	// (falling back to right when left's triple is all zero), take right LastTurnContextTokens
	// when non-zero (else left), and sum CacheDropCount / CacheDropLostTokens.
	turnA := Usage{
		InputTokens:               100,
		TotalTokens:               100,
		FirstTurnInputTokens:      80,
		FirstTurnCacheReadTokens:  1000,
		FirstTurnCacheWriteTokens: 20,
		FirstTurnAggregated:       true,
		LastTurnContextTokens:     1500,
		LastTurnAggregated:        true,
		CacheDropCount:            1,
		CacheDropLostTokens:       7000,
	}
	turnB := Usage{
		InputTokens:               200,
		TotalTokens:               200,
		FirstTurnInputTokens:      50,
		FirstTurnCacheReadTokens:  2000,
		FirstTurnCacheWriteTokens: 10,
		FirstTurnAggregated:       false,
		LastTurnContextTokens:     3200,
		LastTurnAggregated:        false,
		CacheDropCount:            2,
		CacheDropLostTokens:       11000,
	}
	sumTurn := turnA.Add(turnB)
	if sumTurn.FirstTurnInputTokens != 80 || sumTurn.FirstTurnCacheReadTokens != 1000 || sumTurn.FirstTurnCacheWriteTokens != 20 ||
		!sumTurn.FirstTurnAggregated || sumTurn.LastTurnContextTokens != 3200 || sumTurn.LastTurnAggregated ||
		sumTurn.CacheDropCount != 3 || sumTurn.CacheDropLostTokens != 18000 {
		t.Fatalf("turnA.Add(turnB) = %+v", sumTurn)
	}
	noFirst := Usage{InputTokens: 50, TotalTokens: 50, LastTurnContextTokens: 900, LastTurnAggregated: true}
	withSecond := noFirst.Add(Usage{
		InputTokens:              30,
		TotalTokens:              30,
		FirstTurnCacheReadTokens: 4000,
		FirstTurnAggregated:      true,
	})
	if withSecond.FirstTurnCacheReadTokens != 4000 || !withSecond.FirstTurnAggregated ||
		withSecond.LastTurnContextTokens != 900 || !withSecond.LastTurnAggregated {
		t.Fatalf("noFirst.Add(withSecond) = %+v", withSecond)
	}
}

func TestUsageDiff(t *testing.T) {
	t.Parallel()

	t.Run("zero diff zero", func(t *testing.T) {
		delta, clamped := (Usage{}).Diff(Usage{})
		if clamped || delta != (Usage{}) {
			t.Fatalf("zero.Diff(zero) = (%+v, %v), want (zero, false)", delta, clamped)
		}
	})

	t.Run("priced coordinator delta", func(t *testing.T) {
		before := Usage{
			InputTokens:      1000,
			OutputTokens:     200,
			CacheReadTokens:  5000,
			CacheWriteTokens: 400,
			ReasoningTokens:  50,
			TotalTokens:      1600,
			CostUSD:          0.20,
			CostReported:     true,
			Model:            "claude-sonnet-4-6",
			Harness:          "claude",
		}
		after := Usage{
			InputTokens:      1500,
			OutputTokens:     350,
			CacheReadTokens:  9000,
			CacheWriteTokens: 600,
			ReasoningTokens:  80,
			TotalTokens:      2450,
			CostUSD:          0.45,
			CostReported:     true,
			Model:            "claude-opus-4-6",
			Harness:          "claude",
		}
		delta, clamped := after.Diff(before)
		if clamped {
			t.Fatal("unexpected clamp on monotone increase")
		}
		if delta.InputTokens != 500 || delta.OutputTokens != 150 || delta.CacheReadTokens != 4000 ||
			delta.CacheWriteTokens != 200 || delta.ReasoningTokens != 30 || delta.TotalTokens != 850 ||
			!delta.CostReported || math.Abs(delta.CostUSD-0.25) > 1e-9 ||
			delta.Model != "claude-opus-4-6" || delta.Harness != "claude" {
			t.Fatalf("after.Diff(before) = %+v", delta)
		}
	})

	t.Run("pre-run unpriced turns do not discard priced run delta", func(t *testing.T) {
		before := Usage{
			InputTokens:   800,
			OutputTokens:  100,
			TotalTokens:   900,
			CostUSD:       0,
			CostReported:  false,
			UnpricedTurns: 3,
			Model:         "openrouter/free",
			Harness:       "pi",
		}
		after := Usage{
			InputTokens:   1200,
			OutputTokens:  200,
			TotalTokens:   1400,
			CostUSD:       0.18,
			CostReported:  false, // whole transcript has UnpricedTurns == 3 > 0
			UnpricedTurns: 3,     // zero new unpriced turns during the run
			Model:         "anthropic/claude-sonnet-4-6",
			Harness:       "pi",
		}
		delta, clamped := after.Diff(before)
		if clamped || !delta.CostReported || delta.UnpricedTurns != 0 || math.Abs(delta.CostUSD-0.18) > 1e-9 || delta.TotalTokens != 500 {
			t.Fatalf("after.Diff(before) = (%+v, %v), want CostReported=true, CostUSD=0.18", delta, clamped)
		}
	})

	t.Run("mid-run unpriced turn sets CostReported false while keeping CostUSD delta", func(t *testing.T) {
		before := Usage{
			InputTokens:   100,
			TotalTokens:   100,
			CostUSD:       0.10,
			CostReported:  true,
			UnpricedTurns: 0,
			Harness:       "pi",
		}
		after := Usage{
			InputTokens:   600,
			TotalTokens:   600,
			CostUSD:       0.25,
			CostReported:  false,
			UnpricedTurns: 1,
			Harness:       "pi",
		}
		delta, clamped := after.Diff(before)
		if clamped || delta.CostReported || delta.UnpricedTurns != 1 || math.Abs(delta.CostUSD-0.15) > 1e-9 {
			t.Fatalf("after.Diff(before) = (%+v, %v), want CostReported=false, UnpricedTurns=1, CostUSD=0.15", delta, clamped)
		}
	})

	t.Run("no turns during run preserves priced vs unpriced CostReported", func(t *testing.T) {
		priced := Usage{InputTokens: 100, TotalTokens: 100, CostUSD: 0.48, CostReported: true, Harness: "pi"}
		d1, c1 := priced.Diff(priced)
		if c1 || !d1.CostReported || d1.CostUSD != 0 || d1.HasTokens() {
			t.Fatalf("priced idle diff = (%+v, %v), want CostReported=true, CostUSD=0", d1, c1)
		}

		mixedPreRun := Usage{InputTokens: 200, TotalTokens: 200, CostUSD: 0.48, CostReported: false, UnpricedTurns: 1, Harness: "pi"}
		d2, c2 := mixedPreRun.Diff(mixedPreRun)
		if c2 || !d2.CostReported || d2.CostUSD != 0 {
			t.Fatalf("mixedPreRun idle diff = (%+v, %v), want CostReported=true, CostUSD=0", d2, c2)
		}

		unpriced := Usage{InputTokens: 100, TotalTokens: 100, CostUSD: 0, CostReported: false, UnpricedTurns: 2, Harness: "codex"}
		d3, c3 := unpriced.Diff(unpriced)
		if c3 || d3.CostReported || d3.CostUSD != 0 {
			t.Fatalf("unpriced idle diff = (%+v, %v), want CostReported=false, CostUSD=0", d3, c3)
		}
	})

	t.Run("compaction or rotation clamps negative fields and clears cost", func(t *testing.T) {
		before := Usage{
			InputTokens:     5000,
			OutputTokens:    800,
			CacheReadTokens: 20000,
			TotalTokens:     5800,
			CostUSD:         0.60,
			CostReported:    true,
			Model:           "m-before",
			Harness:         "claude",
		}
		after := Usage{
			InputTokens:     1200, // compacted below before
			OutputTokens:    950,  // grew above before
			CacheReadTokens: 3000, // compacted below before
			TotalTokens:     2150, // compacted below before
			CostUSD:         0.70, // even if higher, token clamp forces CostUSD=0, CostReported=false
			CostReported:    true,
		}
		delta, clamped := after.Diff(before)
		if !clamped {
			t.Fatal("expected clamped == true when counters decreased")
		}
		if delta.InputTokens != 0 || delta.OutputTokens != 150 || delta.CacheReadTokens != 0 ||
			delta.TotalTokens != 0 || delta.CostUSD != 0 || delta.CostReported ||
			delta.Model != "m-before" || delta.Harness != "claude" {
			t.Fatalf("clamped delta = %+v", delta)
		}

		// Cost decrease alone also clamps.
		costDropped := before
		costDropped.CostUSD = 0.20
		dCost, cCost := costDropped.Diff(before)
		if !cCost || dCost.CostUSD != 0 || dCost.CostReported {
			t.Fatalf("cost-drop diff = (%+v, %v)", dCost, cCost)
		}

		// Per-turn cache fields in Diff: FirstTurn* stay zero, CacheDrop* diff
		// (and clamp on decrease), LastTurnContextTokens comes from after.
		bTurn := Usage{
			InputTokens:              500,
			TotalTokens:              500,
			FirstTurnInputTokens:     500,
			FirstTurnCacheReadTokens: 2000,
			LastTurnContextTokens:    2500,
			CacheDropCount:           1,
			CacheDropLostTokens:      6000,
		}
		aTurn := Usage{
			InputTokens:              900,
			TotalTokens:              900,
			FirstTurnInputTokens:     500,
			FirstTurnCacheReadTokens: 2000,
			FirstTurnAggregated:      true,
			LastTurnContextTokens:    4100,
			LastTurnAggregated:       true,
			CacheDropCount:           3,
			CacheDropLostTokens:      19000,
		}
		dTurn, cTurn := aTurn.Diff(bTurn)
		if cTurn || dTurn.FirstTurnInputTokens != 0 || dTurn.FirstTurnCacheReadTokens != 0 || dTurn.FirstTurnCacheWriteTokens != 0 ||
			dTurn.FirstTurnAggregated || dTurn.LastTurnContextTokens != 4100 || !dTurn.LastTurnAggregated ||
			dTurn.CacheDropCount != 2 || dTurn.CacheDropLostTokens != 13000 {
			t.Fatalf("aTurn.Diff(bTurn) = (%+v, %v)", dTurn, cTurn)
		}
	})
}

func TestDecodeModelName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty raw", ``, ""},
		{"null", `null`, ""},
		{"plain string", `"claude-sonnet-4-6"`, "claude-sonnet-4-6"},
		{"trimmed string", `"  gpt-6.2-sol  "`, "gpt-6.2-sol"},
		{"object with id", `{"id":"claude-opus-4-6"}`, "claude-opus-4-6"},
		{"object with name", `{"name":"gemini-2.5-pro"}`, "gemini-2.5-pro"},
		{"object prefers id over name", `{"id":"primary-id","name":"fallback-name"}`, "primary-id"},
		{"empty object", `{}`, ""},
		{"number", `42`, ""},
		{"boolean", `true`, ""},
		{"array", `["m"]`, ""},
		{"malformed", `{"id":`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodeModelName(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("decodeModelName(%s) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

type detailerTestAdapter struct {
	Generic
	u  Usage
	ok bool
}

func (d detailerTestAdapter) UsageDetail(string) (Usage, bool) {
	return d.u, d.ok
}

func (d detailerTestAdapter) Usage(string) (int, bool) {
	// Should never be called by ReadUsage when UsageDetailer is implemented.
	return 999999, true
}

func (detailerTestAdapter) Tail(string) (string, string)                { return "", "" }
func (detailerTestAdapter) CoordinatorTranscript(string, string) string { return "" }

type telemetryOnlyTestAdapter struct {
	Generic
	tokens int
	ok     bool
}

func (t telemetryOnlyTestAdapter) Usage(string) (int, bool)                  { return t.tokens, t.ok }
func (telemetryOnlyTestAdapter) Tail(string) (string, string)                { return "", "" }
func (telemetryOnlyTestAdapter) CoordinatorTranscript(string, string) string { return "" }

type unwrapTestDecorator struct {
	Adapter
	overrideName string
	nonComp      []string
}

func (u unwrapTestDecorator) Name() string {
	if u.overrideName != "" {
		return u.overrideName
	}
	return u.Adapter.Name()
}

func (u unwrapTestDecorator) Unwrap() Adapter { return u.Adapter }

type cyclicUsageAdapter struct {
	Generic
	next Adapter
}

func (c *cyclicUsageAdapter) Unwrap() Adapter { return c.next }

func TestReadUsageAndHeadlessReadingComparable(t *testing.T) {
	t.Parallel()

	if u, ok := ReadUsage(nil, "any"); ok || !u.IsZero() {
		t.Fatalf("ReadUsage(nil) = (%+v, %v), want (zero, false)", u, ok)
	}
	for _, name := range []string{"generic", "opencode", "hermes"} {
		if u, ok := ReadUsage(For(name), "any"); ok || !u.IsZero() {
			t.Fatalf("ReadUsage(For(%q)) = (%+v, %v), want (zero, false)", name, u, ok)
		}
	}

	// UsageDetailer fills empty Harness from outer adapter's Name() and preserves
	// explicit Harness when already populated.
	inner := detailerTestAdapter{
		Generic: Generic{name: "inner"},
		u:       Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15, CostUSD: 0.02, CostReported: true, Model: "m1"},
		ok:      true,
	}
	wrapped := unwrapTestDecorator{
		Adapter:      inner,
		overrideName: "outer-harness",
		nonComp:      []string{"tag"},
	}
	got, ok := ReadUsage(wrapped, "t.jsonl")
	if !ok || got.Harness != "outer-harness" || got.TotalTokens != 15 || !got.CostReported {
		t.Fatalf("ReadUsage(wrapped detailer) = (%+v, %v)", got, ok)
	}

	explicit := inner
	explicit.u.Harness = "explicit-harness"
	if got, ok := ReadUsage(unwrapTestDecorator{Adapter: explicit, overrideName: "outer"}, "t.jsonl"); !ok || got.Harness != "explicit-harness" {
		t.Fatalf("ReadUsage(explicit harness) = (%+v, %v)", got, ok)
	}

	// When UsageDetailer returns ok=false, ReadUsage returns (zero, false)
	// without falling back to Telemetry.Usage.
	failingDetailer := inner
	failingDetailer.ok = false
	if got, ok := ReadUsage(failingDetailer, "missing.jsonl"); ok || !got.IsZero() {
		t.Fatalf("ReadUsage(failing detailer) = (%+v, %v), want (zero, false)", got, ok)
	}

	// Unwrap depth bound: 15 decorators (16 total layers) succeeds; 16 decorators
	// (17 total layers) exceeds maxUnwrapDepth (16) and returns false.
	var chain Adapter = inner
	for range maxUnwrapDepth - 1 {
		chain = unwrapTestDecorator{Adapter: chain, nonComp: []string{"layer"}}
	}
	if _, ok := ReadUsage(chain, "t.jsonl"); !ok {
		t.Fatal("ReadUsage failed at maxUnwrapDepth (16 total layers)")
	}
	tooDeep := unwrapTestDecorator{Adapter: chain}
	if u, ok := ReadUsage(tooDeep, "t.jsonl"); ok || !u.IsZero() {
		t.Fatalf("ReadUsage beyond maxUnwrapDepth = (%+v, %v), want (zero, false)", u, ok)
	}

	// Cyclic Unwrap() chain terminates cleanly.
	cycA := &cyclicUsageAdapter{Generic: Generic{name: "cyc"}}
	cycB := &cyclicUsageAdapter{Generic: Generic{name: "cyc"}, next: cycA}
	cycA.next = cycB
	if u, ok := ReadUsage(cycA, "t.jsonl"); ok || !u.IsZero() {
		t.Fatalf("ReadUsage(cyclic) = (%+v, %v), want (zero, false)", u, ok)
	}

	// Telemetry fallback when no layer implements UsageDetailer.
	tel := unwrapTestDecorator{
		Adapter:      telemetryOnlyTestAdapter{Generic: Generic{name: "tel-inner"}, tokens: 320, ok: true},
		overrideName: "tel-outer",
	}
	if got, ok := ReadUsage(tel, "t.jsonl"); !ok || got != (Usage{TotalTokens: 320, UnpricedTurns: 1, Harness: "tel-outer"}) {
		t.Fatalf("ReadUsage(telemetry fallback >0) = (%+v, %v)", got, ok)
	}
	telZero := telemetryOnlyTestAdapter{Generic: Generic{name: "tel-zero"}, tokens: 0, ok: true}
	if got, ok := ReadUsage(telZero, "t.jsonl"); !ok || got != (Usage{TotalTokens: 0, UnpricedTurns: 0, Harness: "tel-zero"}) {
		t.Fatalf("ReadUsage(telemetry fallback 0) = (%+v, %v)", got, ok)
	}
	telFail := telemetryOnlyTestAdapter{Generic: Generic{name: "tel-fail"}, ok: false}
	if got, ok := ReadUsage(telFail, "t.jsonl"); ok || !got.IsZero() {
		t.Fatalf("ReadUsage(telemetry fail) = (%+v, %v), want (zero, false)", got, ok)
	}

	// HeadlessReading embeds Usage and stays comparable via ==.
	r1 := HeadlessReading{End: HeadlessEndTurn, Tokens: 15, Usage: got}
	r2 := HeadlessReading{End: HeadlessEndTurn, Tokens: 15, Usage: got}
	if r1 != r2 {
		t.Fatalf("HeadlessReading equality broken: %+v != %+v", r1, r2)
	}

	// Real built-in adapters work through Unwrap() decorator chains.
	dir := t.TempDir()
	claudeFile := filepath.Join(dir, "claude.jsonl")
	if err := os.WriteFile(claudeFile, []byte(`{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":25,"cache_creation_input_tokens":5,"cache_read_input_tokens":100,"output_tokens":10}}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	decoratedClaude := unwrapTestDecorator{Adapter: unwrapTestDecorator{Adapter: For("claude")}}
	cu, cok := ReadUsage(decoratedClaude, claudeFile)
	if !cok || cu.TotalTokens != 40 || cu.CacheReadTokens != 100 || cu.Model != "claude-sonnet-4-6" || cu.Harness != "claude" || cu.CostReported {
		t.Fatalf("ReadUsage(decorated claude) = (%+v, %v)", cu, cok)
	}
	for _, unsupported := range []string{"opencode", "hermes", "generic"} {
		dec := unwrapTestDecorator{Adapter: For(unsupported)}
		if u, ok := ReadUsage(dec, claudeFile); ok || !u.IsZero() {
			t.Fatalf("ReadUsage(decorated %s) = (%+v, %v), want (zero, false)", unsupported, u, ok)
		}
	}
}
