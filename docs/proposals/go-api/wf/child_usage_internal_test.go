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

	// 4. Multi-call aggregated child turn 1 with cumulative cacheRead >= parentCtx/2 cannot confirm first-request cache reuse -> parity unchecked.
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

	// 5. Ephemeral multi-call aggregated child turn 1 against exact parent (!baseline.LastTurnAggregated)
	// whose cumulative FirstTurnCacheReadTokens * 2 < parentCtx (200 * 2 < 13000) mathematically
	// proves call_1_cached * 2 < parentCtx -> ForkCacheMiss, parentCtx.
	aggMissChild := harness.HeadlessReading{
		LastTurnAggregated: true,
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "test-model",
			InputTokens:              18000,
			CacheReadTokens:          8200,
			TotalTokens:              18200,
			FirstTurnInputTokens:     18000,
			FirstTurnCacheReadTokens: 8200,
			FirstTurnAggregated:      true,
			LastTurnContextTokens:    18000,
			LastTurnAggregated:       true,
		},
	}
	deltaAggMiss, _, ok := normalizeForkedHeadlessUsage(aggMissChild, "codex", "test-model", "parent", &base)
	if !ok {
		t.Fatal("aggMissChild must be reportable")
	}
	if deltaAggMiss.FirstTurnCacheReadTokens != 200 || !deltaAggMiss.FirstTurnAggregated {
		t.Fatalf("deltaAggMiss = %+v, want FirstTurnCacheReadTokens=200 FirstTurnAggregated=true", deltaAggMiss)
	}
	if status, ctx := evalForkCacheParity("parent", false, &base, deltaAggMiss); status != ForkCacheMiss || ctx != 13000 {
		t.Fatalf("aggregated upper-bound miss produced (%q, %d), want (miss, 13000)", status, ctx)
	}

	// 6. Aggregated parent (baseline.LastTurnAggregated == true) with aggregated child and small
	// FirstTurnCacheReadTokens cannot bound parent context -> remains ForkCacheUnchecked, 0.
	deltaAggBoth, _, ok := normalizeForkedHeadlessUsage(aggMissChild, "codex", "test-model", "parent", &aggParent)
	if !ok {
		t.Fatal("aggMissChild from aggParent must be reportable")
	}
	if status, ctx := evalForkCacheParity("parent", false, &aggParent, deltaAggBoth); status != ForkCacheUnchecked || ctx != 0 {
		t.Fatalf("aggregated parent + aggregated child produced (%q, %d), want (unchecked, 0)", status, ctx)
	}
}

func TestPerCallTurnUsageForkAndResumeNormalization(t *testing.T) {
	// 1. Forked Codex child enriched from rollout (PerCallTurnUsage=true):
	// FirstTurnInputTokens (5189) < parent cumulative InputTokens (50000) must NOT
	// trigger rolledBack or subtract parent baseline from FirstTurn* / LastTurnContextTokens,
	// while cumulative totals still subtract parent baseline.
	parentBase := harness.Usage{
		Harness:               "codex",
		Model:                 "gpt-6.2-astra",
		InputTokens:           50000,
		CacheReadTokens:       36000,
		OutputTokens:          420,
		ReasoningTokens:       180,
		TotalTokens:           50420,
		LastTurnContextTokens: 30913,
		LastTurnAggregated:    false,
	}
	childHit := harness.HeadlessReading{
		PerCallTurnUsage: true,
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "gpt-6.2-astra",
			InputTokens:              61189,
			CacheReadTokens:          102720,
			OutputTokens:             750,
			ReasoningTokens:          310,
			TotalTokens:              61939,
			FirstTurnInputTokens:     5189,
			FirstTurnCacheReadTokens: 30720,
			FirstTurnAggregated:      false,
			LastTurnContextTokens:    42000,
			LastTurnAggregated:       false,
			CacheDropCount:           1,
			CacheDropLostTokens:      6500,
		},
	}
	delta, raw, ok := normalizeForkedHeadlessUsage(childHit, "codex", "gpt-6.2-astra", "thread-parent", &parentBase)
	if !ok {
		t.Fatal("normalizeForkedHeadlessUsage returned !ok")
	}
	if delta.InputTokens != 11189 || delta.CacheReadTokens != 66720 || delta.OutputTokens != 330 ||
		delta.ReasoningTokens != 130 || delta.TotalTokens != 11519 {
		t.Fatalf("cumulative totals not baseline-subtracted: delta=%+v", delta)
	}
	if delta.FirstTurnInputTokens != 5189 || delta.FirstTurnCacheReadTokens != 30720 || delta.FirstTurnAggregated ||
		delta.LastTurnContextTokens != 42000 || delta.LastTurnAggregated || raw.LastTurnContextTokens != 42000 ||
		delta.CacheDropCount != 1 || delta.CacheDropLostTokens != 6500 {
		t.Fatalf("PerCallTurnUsage fork normalization corrupted turn telemetry: delta=%+v raw=%+v", delta, raw)
	}
	if st, ctx := evalForkCacheParity("thread-parent", false, &parentBase, delta); st != ForkCacheHit || ctx != 30913 {
		t.Fatalf("evalForkCacheParity(hit) = (%q, %d), want (hit, 30913)", st, ctx)
	}

	childMiss := childHit
	childMiss.Usage.FirstTurnCacheReadTokens = 1200
	deltaMiss, _, ok := normalizeForkedHeadlessUsage(childMiss, "codex", "gpt-6.2-astra", "thread-parent", &parentBase)
	if !ok {
		t.Fatal("normalizeForkedHeadlessUsage(miss) returned !ok")
	}
	if st, ctx := evalForkCacheParity("thread-parent", false, &parentBase, deltaMiss); st != ForkCacheMiss || ctx != 30913 {
		t.Fatalf("evalForkCacheParity(miss) = (%q, %d), want (miss, 30913)", st, ctx)
	}

	// 2. Resumed Codex launch (hs.ResumeOf != "") with PerCallTurnUsage=true:
	// Launch 1 had 1 cache drop (8000 lost); Launch 2 appends to the same rollout file
	// and adds 1 more drop (9000 lost -> cumulative curRaw has 2 drops / 17000 lost).
	// normalizeHeadlessLaunchUsage must subtract Launch 1's drops so combineResumedUsage
	// reports 2 total drops (17000 lost), never 3 (25000 lost).
	launch1Accum := harness.Usage{
		Harness:                  "codex",
		Model:                    "gpt-6.2-astra",
		InputTokens:              4500,
		CacheReadTokens:          13000,
		OutputTokens:             120,
		TotalTokens:              4620,
		FirstTurnInputTokens:     2000,
		FirstTurnCacheReadTokens: 10000,
		LastTurnContextTokens:    5500,
		CacheDropCount:           1,
		CacheDropLostTokens:      8000,
		UnpricedTurns:            1,
	}
	launch1Base := launch1Accum
	hsResumed := HeadlessStartedData{
		Harness:           "codex",
		Model:             "gpt-6.2-astra",
		ResumeOf:          "thread-res-1",
		ResumeBaseline:    &launch1Base,
		ResumeAccumulated: &launch1Accum,
	}
	launch2Reading := harness.HeadlessReading{
		PerCallTurnUsage:     true,
		CumulativeCacheDrops: true,
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "gpt-6.2-astra",
			InputTokens:              10000,
			CacheReadTokens:          26000,
			OutputTokens:             260,
			TotalTokens:              10260,
			FirstTurnInputTokens:     2000,
			FirstTurnCacheReadTokens: 10000,
			LastTurnContextTokens:    6000,
			CacheDropCount:           2,
			CacheDropLostTokens:      17000,
			UnpricedTurns:            2,
		},
	}
	resDelta, resRaw, ok := normalizeHeadlessLaunchUsage(launch2Reading, hsResumed, "codex", "gpt-6.2-astra")
	if !ok {
		t.Fatal("normalizeHeadlessLaunchUsage(resumed) returned !ok")
	}
	if resDelta.CacheDropCount != 2 || resDelta.CacheDropLostTokens != 17000 ||
		resRaw.CacheDropCount != 2 || resRaw.CacheDropLostTokens != 17000 {
		t.Fatalf("resumed cache drops double-counted: delta=(%d,%d) raw=(%d,%d), want (2,17000)",
			resDelta.CacheDropCount, resDelta.CacheDropLostTokens, resRaw.CacheDropCount, resRaw.CacheDropLostTokens)
	}
	if resDelta.FirstTurnInputTokens != 2000 || resDelta.FirstTurnCacheReadTokens != 10000 ||
		resDelta.LastTurnContextTokens != 6000 || resRaw.LastTurnContextTokens != 6000 {
		t.Fatalf("resumed PerCallTurnUsage turn context mismatch: delta=%+v raw=%+v", resDelta, resRaw)
	}
	if resDelta.InputTokens != 10000 || resDelta.CacheReadTokens != 26000 || resDelta.OutputTokens != 260 || resDelta.TotalTokens != 10260 {
		t.Fatalf("resumed cumulative token totals mismatch: delta=%+v", resDelta)
	}

	// 2b. Resumed Codex app-server launch (PerCallTurnUsage=true, CumulativeCacheDrops=false):
	// .stdout contains only Launch 2's API calls (1 cache drop / 9000 lost), while
	// cumulative token totals still include Launch 1's baseline. Launch 2's cache drop
	// must NOT be swallowed by subtracting Launch 1's 1 baseline drop (total = 1 + 1 = 2).
	launch2AppServer := harness.HeadlessReading{
		PerCallTurnUsage:     true,
		CumulativeCacheDrops: false,
		Usage: harness.Usage{
			Harness:                  "codex",
			Model:                    "gpt-6.2-astra",
			InputTokens:              10000,
			CacheReadTokens:          26000,
			OutputTokens:             260,
			TotalTokens:              10260,
			FirstTurnInputTokens:     1500,
			FirstTurnCacheReadTokens: 11000,
			LastTurnContextTokens:    6000,
			CacheDropCount:           1,
			CacheDropLostTokens:      9000,
			UnpricedTurns:            1,
		},
	}
	appDelta, appRaw, ok := normalizeHeadlessLaunchUsage(launch2AppServer, hsResumed, "codex", "gpt-6.2-astra")
	if !ok {
		t.Fatal("normalizeHeadlessLaunchUsage(resumed app-server) returned !ok")
	}
	if appDelta.CacheDropCount != 2 || appDelta.CacheDropLostTokens != 17000 ||
		appRaw.CacheDropCount != 2 || appRaw.CacheDropLostTokens != 17000 {
		t.Fatalf("app-server resumed cache drops swallowed or miscounted: delta=(%d,%d) raw=(%d,%d), want (2,17000)",
			appDelta.CacheDropCount, appDelta.CacheDropLostTokens, appRaw.CacheDropCount, appRaw.CacheDropLostTokens)
	}
	if appDelta.FirstTurnInputTokens != 2000 || appDelta.FirstTurnCacheReadTokens != 10000 ||
		appDelta.LastTurnContextTokens != 6000 || appRaw.LastTurnContextTokens != 6000 {
		t.Fatalf("app-server resumed turn context mismatch: delta=%+v raw=%+v", appDelta, appRaw)
	}

	// 3. headlessHomeEnv pins hs.Home even when empty, isolating from operator CODEX_HOME.
	t.Setenv("CODEX_HOME", "/operator/override/codex")
	t.Setenv("HOME", "/child/default/home")
	envEmpty := headlessHomeEnv("codex", "")
	if got := envEmpty("CODEX_HOME"); got != "" {
		t.Fatalf("headlessHomeEnv(codex, empty)(CODEX_HOME) = %q, want empty", got)
	}
	if got := envEmpty("HOME"); got != "/child/default/home" {
		t.Fatalf("headlessHomeEnv(codex, empty)(HOME) = %q, want /child/default/home", got)
	}
}
