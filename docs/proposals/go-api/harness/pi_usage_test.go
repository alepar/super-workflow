package harness

import (
	"path/filepath"
	"strings"
	"testing"
)

// The fixture is built from the documented pi 1.5.2 session format, not
// recorded from a live session. It holds one entry of each kind that records
// usage: assistant message 100+5+20, tool-result message 7+1+3, usage entry
// 11+2+13, compaction 300+0+40, branch_summary 17+23+19. Cache reads and
// reasoning are left out of every figure.
const piUsageHeader = `{"type":"session","version":3,"id":"usage-fixture","timestamp":"2026-11-19T00:00:00.000Z","cwd":"/work"}`

func TestPiUsageCountsEveryKind(t *testing.T) {
	n, ok := For("pi").Transcripts().Telemetry().Usage("testdata/usage/pi-all-kinds.jsonl")
	if !ok || n != 561 {
		t.Fatalf("Usage = (%d, %v), want (561, true); the old assistant-only rule gives 125", n, ok)
	}
}

func TestPiUsageEachKindAlone(t *testing.T) {
	lines := []struct {
		kind string
		line string
		want int
	}{
		{"assistant message", `{"type":"message","id":"m2","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"x"}],"usage":{"input":100,"output":20,"cacheRead":1000,"cacheWrite":5,"reasoning":7,"totalTokens":1125}}}`, 125},
		{"tool-result message", `{"type":"message","id":"m3","message":{"role":"toolResult","toolCallId":"c1","content":[{"type":"text","text":"a"}],"usage":{"input":7,"output":3,"cacheRead":50,"cacheWrite":1}}}`, 11},
		{"usage entry", `{"type":"usage","id":"u1","kind":"auxiliary","usage":{"input":11,"output":13,"cacheRead":900,"cacheWrite":2}}`, 26},
		{"compaction", `{"type":"compaction","id":"k1","summary":"s","usage":{"input":300,"output":40,"cacheRead":0,"cacheWrite":0}}`, 340},
		{"branch_summary", `{"type":"branch_summary","id":"b1","summary":"s","usage":{"input":17,"output":19,"cacheRead":400,"cacheWrite":23}}`, 59},
	}
	for _, c := range lines {
		t.Run(c.kind, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "s.jsonl")
			writeFile(t, p, strings.Join([]string{piUsageHeader, c.line}, "\n")+"\n")
			n, ok := For("pi").Transcripts().Telemetry().Usage(p)
			if !ok || n != c.want {
				t.Fatalf("Usage = (%d, %v), want (%d, true)", n, ok, c.want)
			}
		})
	}
}

func TestPiUsageNothingRecorded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	writeFile(t, p, strings.Join([]string{
		piUsageHeader,
		`{"type":"message","id":"m1","message":{"role":"user","content":[{"type":"text","text":"go"}]}}`,
		`{"type":"message","id":"m2","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"done"}]}}`,
		`{"type":"compaction","id":"k1","summary":"s"}`,
	}, "\n")+"\n")
	tel := For("pi").Transcripts().Telemetry()
	if n, ok := tel.Usage(p); ok || n != 0 {
		t.Fatalf("Usage = (%d, %v), want (0, false)", n, ok)
	}
	if n, ok := tel.Usage(filepath.Join(t.TempDir(), "missing.jsonl")); ok || n != 0 {
		t.Fatalf("missing file: Usage = (%d, %v), want (0, false)", n, ok)
	}
}

func TestPiUsageDetailR2(t *testing.T) {
	t.Parallel()
	ud := For("pi").Transcripts().Telemetry()

	t.Run("all five kinds fixture", func(t *testing.T) {
		got, ok := ud.UsageDetail("testdata/usage/pi-all-kinds.jsonl")
		want := Usage{
			InputTokens:      435,
			OutputTokens:     95,
			CacheReadTokens:  2350,
			CacheWriteTokens: 31,
			ReasoningTokens:  7,
			TotalTokens:      561,
			CostUSD:          0,
			CostReported:     false,
			UnpricedTurns:    5,
			Model:            "deepseek/deepseek-v4.1-flash-1017",
			Harness:          "pi",
		}
		if !ok || got != want {
			t.Fatalf("UsageDetail(pi-all-kinds) =\n%+v (ok=%v)\nwant\n%+v", got, ok, want)
		}
	})

	t.Run("fully priced across all five entry kinds with object models", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "priced.jsonl")
		writeFile(t, p, strings.Join([]string{
			piUsageHeader,
			`{"type":"message","id":"m1","message":{"role":"assistant","model":"cfg-model","responseModel":{"id":"openrouter/anthropic/claude-sonnet-4-6"},"content":[{"type":"text","text":"x"}],"usage":{"input":100,"output":30,"cacheRead":500,"cacheWrite":20,"reasoning":10,"cost":{"input":0.01,"output":0.02,"cacheRead":0.005,"cacheWrite":0.005,"total":0.04}}}}`,
			`{"type":"message","id":"m2","message":{"role":"toolResult","content":[{"type":"text","text":"ok"}],"usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.01}}}}`,
			`{"type":"usage","id":"u1","model":{"name":"aux-model"},"usage":{"input":20,"output":10,"cacheRead":100,"cacheWrite":5,"reasoning":4,"cost":{"total":0.02}}}`,
			`{"type":"compaction","id":"c1","usage":{"input":200,"output":50,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.05}}}`,
			`{"type":"branch_summary","id":"b1","responseModel":"final-branch-model","usage":{"input":30,"output":15,"cacheRead":50,"cacheWrite":10,"reasoning":2,"cost":{"total":0.03}}}`,
		}, "\n")+"\n")
		got, ok := ud.UsageDetail(p)
		if !ok {
			t.Fatal("expected ok == true")
		}
		if diff := got.CostUSD - 0.15; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("CostUSD = %v, want 0.15", got.CostUSD)
		}
		got.CostUSD = 0.15
		want := Usage{
			InputTokens:      360,
			OutputTokens:     110,
			CacheReadTokens:  650,
			CacheWriteTokens: 35,
			ReasoningTokens:  16,
			TotalTokens:      505,
			CostUSD:          0.15,
			CostReported:     true,
			UnpricedTurns:    0,
			Model:            "final-branch-model",
			Harness:          "pi",
		}
		if got != want {
			t.Fatalf("got\n%+v\nwant\n%+v", got, want)
		}
	})

	t.Run("mixed priced and unpriced entries plus bare-float cost rejection", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "mixed.jsonl")
		writeFile(t, p, strings.Join([]string{
			piUsageHeader,
			// Priced entry ($0.08).
			`{"type":"message","id":"m1","message":{"role":"assistant","model":"priced-m","content":[],"usage":{"input":100,"output":20,"reasoning":5,"cost":{"total":0.08}}}}`,
			// Unpriced subscription/free entry: cost.total == 0 alongside non-zero tokens.
			`{"type":"message","id":"m2","message":{"role":"assistant","model":"sub-m","content":[],"usage":{"input":50,"output":10,"cost":{"total":0}}}}`,
			// Non-schema bare float cost and speculative costUSD/reasoningTokens aliases are rejected as cost without dropping tokens.
			`{"type":"usage","id":"u1","costUSD":9.99,"usage":{"input":30,"output":5,"reasoningTokens":99,"cost":0.42}}`,
		}, "\n")+"\n")
		got, ok := ud.UsageDetail(p)
		if !ok {
			t.Fatal("expected ok == true")
		}
		want := Usage{
			InputTokens:     180,
			OutputTokens:    35,
			ReasoningTokens: 5,
			TotalTokens:     215,
			CostUSD:         0.08,
			CostReported:    false,
			UnpricedTurns:   2,
			Model:           "sub-m",
			Harness:         "pi",
		}
		if got != want {
			t.Fatalf("got\n%+v\nwant\n%+v", got, want)
		}
	})
}
