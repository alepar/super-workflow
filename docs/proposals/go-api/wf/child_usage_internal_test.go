package wf

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

const agyProbeChild = "00000000-0000-4000-8000-000000000001"

func agyProbeTranscript() string {
	return filepath.Join("..", "harness", "testdata", "agy", "probe", "brain",
		agyProbeChild, ".system_generated", "logs", "transcript_full.jsonl")
}

func TestFanoutEvidenceCountsChildTokens(t *testing.T) {
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	started := func(path, h string) []JournalRecord {
		data, err := json.Marshal(AttemptStartedData{Transcript: path, Harness: h})
		if err != nil {
			t.Fatal(err)
		}
		return []JournalRecord{{Seq: 2, Kind: JournalAttemptStarted, Data: data}}
	}

	var agy fanoutResult
	collectFanoutEvidence(&agy, started(agyProbeTranscript(), "agy"), 0, "")
	if agy.ChildTokens == nil || *agy.ChildTokens != 378 {
		t.Fatalf("agy child tokens = %v", agy.ChildTokens)
	}

	path := filepath.Join(t.TempDir(), "claude.jsonl")
	lines := `{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":10,"output_tokens":40}}}
{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":3,"output_tokens":7}}}
`
	if err := os.WriteFile(path, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	var cl fanoutResult
	collectFanoutEvidence(&cl, started(path, "claude"), 0, "")
	if cl.ChildTokens == nil || *cl.ChildTokens != 60 {
		t.Fatalf("claude child tokens = %v", cl.ChildTokens)
	}
}

func TestForkParityRolloverAndAggregateTelemetryUnchecked(t *testing.T) {
	base := harness.Usage{
		Harness:               "codex",
		Model:                 "test-model",
		InputTokens:           5000,
		CacheReadTokens:       8000,
		TotalTokens:           5100,
		LastTurnContextTokens: 13000,
	}

	// 1. Partially rolled-back cumulative sample (cacheRead < baseline while input > baseline):
	// clamped totals stay reportable, but fork cache parity stays unchecked (not a false miss).
	partialRollback := harness.HeadlessReading{
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "test-model",
			InputTokens:              10000,
			CacheReadTokens:          100,
			TotalTokens:              10100,
			FirstTurnInputTokens:     10000,
			FirstTurnCacheReadTokens: 100,
			LastTurnContextTokens:    10100,
		},
	}
	delta, raw, ok := normalizeForkedHeadlessUsage(partialRollback, "codex", "test-model", "parent", &base)
	if !ok || delta.InputTokens != 5000 || delta.TotalTokens != 5000 || delta.CacheReadTokens != 0 {
		t.Fatalf("partially rolled-back usage not clamped/reportable: ok=%v delta=%+v", ok, delta)
	}
	if status, ctx := evalForkCacheParity("parent", false, &base, delta); status != ForkCacheUnchecked || ctx != 0 {
		t.Fatalf("partial cumulative cache rollback produced parity (%q, %d), want unchecked; delta=%+v", status, ctx, delta)
	}
	if raw.LastTurnContextTokens != 0 {
		t.Fatalf("rolled-back cumulative raw.LastTurnContextTokens = %d, want 0", raw.LastTurnContextTokens)
	}

	// 2. Uncached input counter rollback (input < baseline while cacheRead > baseline) also stays unchecked.
	inputRollback := harness.HeadlessReading{
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "test-model",
			InputTokens:              1000,
			CacheReadTokens:          20000,
			TotalTokens:              1100,
			FirstTurnInputTokens:     1000,
			FirstTurnCacheReadTokens: 20000,
			LastTurnContextTokens:    21000,
		},
	}
	deltaIn, _, ok := normalizeForkedHeadlessUsage(inputRollback, "codex", "test-model", "parent", &base)
	if !ok {
		t.Fatal("input rollback must remain reportable")
	}
	if status, _ := evalForkCacheParity("parent", false, &base, deltaIn); status != ForkCacheUnchecked {
		t.Fatalf("input counter rollback produced parity %q, want unchecked", status)
	}

	// 3. Multi-call aggregated parent context is only an estimate -> parity unchecked,
	// while a single-call child forked from it recovers exact non-aggregated context.
	aggParent := harness.Usage{
		Harness:               "codex",
		Model:                 "test-model",
		InputTokens:           5500,
		CacheReadTokens:       5000,
		TotalTokens:           5600,
		LastTurnContextTokens: 5500,
		LastTurnAggregated:    true,
	}
	singleCallChild := harness.HeadlessReading{
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "test-model",
			InputTokens:              11500,
			CacheReadTokens:          5100,
			TotalTokens:              11650,
			FirstTurnInputTokens:     11500,
			FirstTurnCacheReadTokens: 5100,
			LastTurnContextTokens:    16600,
		},
	}
	deltaFromAggParent, rawFromAggParent, ok := normalizeForkedHeadlessUsage(singleCallChild, "codex", "test-model", "parent", &aggParent)
	if !ok {
		t.Fatal("singleCallChild must be reportable")
	}
	if status, _ := evalForkCacheParity("parent", false, &aggParent, deltaFromAggParent); status != ForkCacheUnchecked {
		t.Fatalf("aggregated parent produced parity %q, want unchecked", status)
	}
	if deltaFromAggParent.LastTurnAggregated || rawFromAggParent.LastTurnAggregated || deltaFromAggParent.LastTurnContextTokens != 6100 {
		t.Fatalf("single-call child after aggregated parent: delta=%+v raw=%+v, want exact LastTurnContextTokens=6100", deltaFromAggParent, rawFromAggParent)
	}

	// 4. Multi-call aggregated child turn 1 cannot confirm first-request cache reuse -> parity unchecked.
	aggChild := harness.HeadlessReading{
		LastTurnAggregated: true,
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "test-model",
			InputTokens:              7000,
			CacheReadTokens:          28000,
			TotalTokens:              7200,
			FirstTurnInputTokens:     7000,
			FirstTurnCacheReadTokens: 28000,
			FirstTurnAggregated:      true,
			LastTurnContextTokens:    7000,
			LastTurnAggregated:       true,
		},
	}
	deltaAggChild, _, ok := normalizeForkedHeadlessUsage(aggChild, "codex", "test-model", "parent", &base)
	if !ok {
		t.Fatal("aggChild must be reportable")
	}
	if status, _ := evalForkCacheParity("parent", false, &base, deltaAggChild); status != ForkCacheUnchecked {
		t.Fatalf("aggregated child turn 1 produced parity %q, want unchecked", status)
	}
}
