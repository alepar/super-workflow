package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func stream(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.stdout")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The claude lines are the shapes `claude -p --output-format stream-json
// --verbose` wrote in a probe (2.x, 2026-12-02), cut to the fields read.
const (
	claudeInit      = `{"type":"system","subtype":"init","session_id":"s","model":"m"}`
	claudeTool      = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"I will run\nthe tests."},{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`
	claudeText      = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"All done."}]}}`
	claudeAllowed   = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1796731200,"rateLimitType":"seven_day"}}`
	claudeRejected  = `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796731200,"rateLimitType":"five_hour"}}`
	claudeSuccess   = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","api_error_status":null,"num_turns":3}`
	claudeWithUsage = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","result":"Final summary.","usage":{"input_tokens":120,"cache_creation_input_tokens":80,"cache_read_input_tokens":5000,"output_tokens":45}}`
	claudeServerUse = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"server_tool_use","name":"web_search","input":{"query":"go 1.26"}}]}}`
	claudeTaskProg  = `{"type":"system","subtype":"task_progress","last_tool_name":"Grep","description":"searching tests"}`
	claudeTopError  = `{"type":"error","error":{"message":"overloaded_error"}}`
	claudeErrList   = `{"type":"result","is_error":true,"errors":["budget exceeded"]}`
	claudeMaxTurns  = `{"type":"result","subtype":"error_max_turns","is_error":true,"terminal_reason":"max_turns","api_error_status":null}`
	claudeRefused   = `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":null}`
	claudeHTTP429   = `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"api_error","api_error_status":429}`
	claudeHTTPError = `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"api_error","api_error_status":500}`
)

func TestClaudeHeadlessRead(t *testing.T) {
	hl := harness.HeadlessFor("claude")
	read := hl.ReadStream
	readTail := hl.ReadTail
	resets := time.Unix(1796731200, 0).UTC()
	for name, c := range map[string]struct {
		lines []string
		want  harness.HeadlessReading
	}{
		"a turn that ended normally": {[]string{claudeInit, claudeTool, claudeAllowed, claudeText, claudeSuccess},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, Detail: "success completed", LastTool: `Bash {"command":"go test ./..."}`, LastMessage: "All done.", Session: "s", ResponseStarted: true}},
		"killed mid-turn: no final event": {[]string{claudeInit, claudeTool, claudeAllowed},
			harness.HeadlessReading{LastTool: `Bash {"command":"go test ./..."}`, LastMessage: "I will run the tests.", Session: "s", ResponseStarted: true}},
		"a failed turn": {[]string{claudeInit, claudeTool, claudeMaxTurns},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "error_max_turns max_turns", LastTool: `Bash {"command":"go test ./..."}`, LastMessage: "I will run the tests.", Session: "s", ResponseStarted: true}},
		"refused by the usage limit": {[]string{claudeInit, claudeRejected, claudeRefused},
			harness.HeadlessReading{End: harness.HeadlessEndLimit, Detail: "success api_error", ResetsAt: resets, Session: "s", ResponseStarted: true}},
		"a 429 with no limit event": {[]string{claudeInit, claudeHTTP429},
			harness.HeadlessReading{End: harness.HeadlessEndLimit, Detail: "error_during_execution api_error", Session: "s", ResponseStarted: true}},
		"another API error under an allowed limit": {[]string{claudeInit, claudeAllowed, claudeHTTPError},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "error_during_execution api_error", Session: "s", ResponseStarted: true}},
		"a limit that was lifted before the end": {[]string{claudeRejected, claudeAllowed, claudeSuccess},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, Detail: "success completed", ResponseStarted: true}},
		"lines that are not events": {[]string{"warning: something", `{"type":`, claudeSuccess},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, Detail: "success completed", ResponseStarted: true}},
		"result usage excludes cache reads and falls back to result text": {[]string{claudeInit, claudeTool, claudeWithUsage},
			harness.HeadlessReading{
				End:             harness.HeadlessEndTurn,
				Detail:          "success completed",
				LastTool:        `Bash {"command":"go test ./..."}`,
				LastMessage:     "I will run the tests.",
				Tokens:          245,
				Session:         "s",
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:               120,
					OutputTokens:              45,
					CacheReadTokens:           5000,
					CacheWriteTokens:          80,
					TotalTokens:               245,
					FirstTurnInputTokens:      120,
					FirstTurnCacheReadTokens:  5000,
					FirstTurnCacheWriteTokens: 80,
					LastTurnContextTokens:     5200,
					UnpricedTurns:             1,
					Model:                     "m",
					Harness:                   "claude",
				},
			}},
		"result text fills empty last message": {[]string{claudeInit, claudeWithUsage},
			harness.HeadlessReading{
				End:             harness.HeadlessEndTurn,
				Detail:          "success completed",
				LastMessage:     "Final summary.",
				Tokens:          245,
				Session:         "s",
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:               120,
					OutputTokens:              45,
					CacheReadTokens:           5000,
					CacheWriteTokens:          80,
					TotalTokens:               245,
					FirstTurnInputTokens:      120,
					FirstTurnCacheReadTokens:  5000,
					FirstTurnCacheWriteTokens: 80,
					LastTurnContextTokens:     5200,
					UnpricedTurns:             1,
					Model:                     "m",
					Harness:                   "claude",
				},
			}},
		"server_tool_use and task_progress": {[]string{claudeInit, claudeServerUse, claudeTaskProg},
			harness.HeadlessReading{LastTool: "Grep searching tests", Session: "s", ResponseStarted: true}},
		"server_tool_use alone": {[]string{claudeInit, claudeServerUse},
			harness.HeadlessReading{LastTool: `web_search {"query":"go 1.26"}`, Session: "s", ResponseStarted: true}},
		"top-level error event": {[]string{claudeInit, claudeTopError},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "overloaded_error", Session: "s", ResponseStarted: true}},
		"result errors fallback": {[]string{claudeInit, claudeErrList},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "budget exceeded", Session: "s", ResponseStarted: true}},
	} {
		p := stream(t, c.lines...)
		if got := read(p); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
		wantTail := harness.HeadlessReading{
			End:             c.want.End,
			Detail:          c.want.Detail,
			ResetsAt:        c.want.ResetsAt,
			LastTool:        c.want.LastTool,
			LastMessage:     c.want.LastMessage,
			ResponseStarted: c.want.ResponseStarted,
		}
		if gotTail := readTail(p); gotTail != wantTail {
			t.Errorf("%s (ReadTailStream):\n got %+v\nwant %+v", name, gotTail, wantTail)
		}
	}
	absent := filepath.Join(t.TempDir(), "absent")
	if got := read(absent); got != (harness.HeadlessReading{}) {
		t.Errorf("a missing stream reads as %+v", got)
	}
	if got := readTail(absent); got != (harness.HeadlessReading{}) {
		t.Errorf("a missing tail stream reads as %+v", got)
	}
}

// The codex lines follow the ThreadEvent schema of `codex exec --json`
// (codex-rs exec_events.rs): the event's type, an item with its own type
// and fields beside it, a turn's error message.
func TestCodexHeadlessRead(t *testing.T) {
	hl := harness.HeadlessFor("codex")
	read := hl.ReadStream
	readTail := hl.ReadTail
	const (
		started    = `{"type":"thread.started","thread_id":"t"}`
		turn       = `{"type":"turn.started"}`
		cmd        = `{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"bash -lc 'go test ./...'","aggregated_output":"ok","exit_code":0,"status":"completed"}}`
		msg        = `{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"Tests pass.\nDone."}}`
		fileChg    = `{"type":"item.completed","item":{"id":"i3","type":"file_change","changes":[{"path":"wf/engine.go","kind":"update"}]}}`
		webSearch  = `{"type":"item.updated","item":{"id":"i4","type":"web_search","query":"codex jsonl"}}`
		reasoning  = `{"type":"item.completed","item":{"id":"i5","type":"reasoning","text":"Checking edge cases."}}`
		itemErr    = `{"type":"item.completed","item":{"id":"i6","type":"error","message":"tool timed out"}}`
		completed  = `{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":4,"output_tokens":2}}`
		completed2 = `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":30,"output_tokens":25}}`
		overCached = `{"type":"turn.completed","usage":{"input_tokens":5,"cached_input_tokens":20,"output_tokens":7}}`
		failed     = `{"type":"turn.failed","error":{"message":"stream disconnected"}}`
		errEvent   = `{"type":"error","message":"usage limit reached"}`
	)
	for name, c := range map[string]struct {
		lines []string
		want  harness.HeadlessReading
	}{
		"a turn that ended normally": {[]string{started, turn, cmd, msg, completed},
			harness.HeadlessReading{
				End:                harness.HeadlessEndTurn,
				LastTool:           "bash -lc 'go test ./...'",
				LastMessage:        "Tests pass. Done.",
				Tokens:             8,
				Session:            "t",
				ResponseStarted:    true,
				LastTurnAggregated: true,
				Usage: harness.Usage{
					InputTokens:              6,
					OutputTokens:             2,
					CacheReadTokens:          4,
					TotalTokens:              8,
					FirstTurnInputTokens:     6,
					FirstTurnCacheReadTokens: 4,
					FirstTurnAggregated:      true,
					LastTurnContextTokens:    6,
					LastTurnAggregated:       true,
					UnpricedTurns:            1,
					Harness:                  "codex",
				},
			}},
		"multiple turns accumulate usage": {[]string{started, turn, cmd, completed, turn, fileChg, msg, completed2},
			harness.HeadlessReading{
				End:                harness.HeadlessEndTurn,
				LastTool:           "file_change update wf/engine.go",
				LastMessage:        "Tests pass. Done.",
				Tokens:             103,
				Session:            "t",
				ResponseStarted:    true,
				LastTurnAggregated: true,
				Usage: harness.Usage{
					InputTokens:              76,
					OutputTokens:             27,
					CacheReadTokens:          34,
					TotalTokens:              103,
					FirstTurnInputTokens:     6,
					FirstTurnCacheReadTokens: 4,
					FirstTurnAggregated:      true,
					LastTurnContextTokens:    70,
					LastTurnAggregated:       true,
					UnpricedTurns:            2,
					Harness:                  "codex",
				},
			}},
		"cached exceeding input is clamped to zero": {[]string{started, turn, overCached},
			harness.HeadlessReading{
				End:             harness.HeadlessEndTurn,
				Tokens:          7,
				Session:         "t",
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:              0,
					OutputTokens:             7,
					CacheReadTokens:          20,
					TotalTokens:              7,
					FirstTurnCacheReadTokens: 20,
					LastTurnContextTokens:    20,
					UnpricedTurns:            1,
					Harness:                  "codex",
				},
			}},
		"web_search and reasoning items": {[]string{started, turn, webSearch, reasoning},
			harness.HeadlessReading{LastTool: "web_search codex jsonl", LastMessage: "Checking edge cases.", Session: "t", ResponseStarted: true}},
		"error item updates last message": {[]string{started, turn, itemErr},
			harness.HeadlessReading{LastMessage: "tool timed out", Session: "t", ResponseStarted: true}},
		"killed mid-turn": {[]string{started, turn, cmd},
			harness.HeadlessReading{LastTool: "bash -lc 'go test ./...'", Session: "t", ResponseStarted: true}},
		"a failed turn": {[]string{started, turn, cmd, failed},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "stream disconnected", LastTool: "bash -lc 'go test ./...'", Session: "t", ResponseStarted: true}},
		// Codex types no limit: its message is for people, and stays one.
		"an error event": {[]string{started, turn, errEvent},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "usage limit reached", Session: "t", ResponseStarted: true}},
	} {
		p := stream(t, c.lines...)
		if got := read(p); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
		wantTail := harness.HeadlessReading{
			End:             c.want.End,
			Detail:          c.want.Detail,
			ResetsAt:        c.want.ResetsAt,
			LastTool:        c.want.LastTool,
			LastMessage:     c.want.LastMessage,
			ResponseStarted: c.want.ResponseStarted,
		}
		if gotTail := readTail(p); gotTail != wantTail {
			t.Errorf("%s (ReadTailStream):\n got %+v\nwant %+v", name, gotTail, wantTail)
		}
	}
	if got := readTail(filepath.Join(t.TempDir(), "absent")); got != (harness.HeadlessReading{}) {
		t.Errorf("a missing codex tail stream reads as %+v", got)
	}
}

// A single tool_result or output line larger than the 256 KiB tail window
// must not erase LastTool, LastMessage, or earlier turn token usage, and
// falling back to a full scan must not double-count tokens.
func TestHeadlessReadSurvivesHugeToolResultLine(t *testing.T) {
	huge := strings.Repeat("x", 300<<10)
	t.Run("claude", func(t *testing.T) {
		toolResult := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + huge + `"}]}}`
		p := stream(t, claudeInit, claudeTool, toolResult, claudeWithUsage)
		got := harness.HeadlessFor("claude").ReadStream(p)
		want := harness.HeadlessReading{
			End:             harness.HeadlessEndTurn,
			Detail:          "success completed",
			LastTool:        `Bash {"command":"go test ./..."}`,
			LastMessage:     "I will run the tests.",
			Tokens:          245,
			Session:         "s",
			ResponseStarted: true,
			Usage: harness.Usage{
				InputTokens:               120,
				OutputTokens:              45,
				CacheReadTokens:           5000,
				CacheWriteTokens:          80,
				TotalTokens:               245,
				FirstTurnInputTokens:      120,
				FirstTurnCacheReadTokens:  5000,
				FirstTurnCacheWriteTokens: 80,
				LastTurnContextTokens:     5200,
				UnpricedTurns:             1,
				Model:                     "m",
				Harness:                   "claude",
			},
		}
		if got != want {
			t.Fatalf("claude with >256KiB tool_result:\n got %+v\nwant %+v", got, want)
		}
		wantTail := harness.HeadlessReading{
			End:             want.End,
			Detail:          want.Detail,
			LastTool:        want.LastTool,
			LastMessage:     want.LastMessage,
			ResponseStarted: true,
		}
		if gotTail := harness.HeadlessFor("claude").ReadTail(p); gotTail != wantTail {
			t.Fatalf("claude ReadTailStream with >256KiB tool_result:\n got %+v\nwant %+v", gotTail, wantTail)
		}
		midTurn := stream(t, claudeInit, claudeTool, toolResult)
		wantMidTail := harness.HeadlessReading{
			LastTool:        want.LastTool,
			LastMessage:     want.LastMessage,
			ResponseStarted: true,
		}
		if gotTail := harness.HeadlessFor("claude").ReadTail(midTurn); gotTail != wantMidTail {
			t.Fatalf("claude ReadTailStream mid-turn with >256KiB tool_result:\n got %+v\nwant %+v", gotTail, wantMidTail)
		}
		hugeResult := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","result":"` + huge + `"}`
		pHugeResult := stream(t, claudeInit, claudeTool, hugeResult)
		if gotTail := harness.HeadlessFor("claude").ReadTail(pHugeResult); gotTail != wantTail {
			t.Fatalf("claude ReadTailStream with >256KiB result line:\n got %+v\nwant %+v", gotTail, wantTail)
		}
	})
	t.Run("codex", func(t *testing.T) {
		hugeCmd := `{"type":"item.completed","item":{"id":"i9","type":"command_execution","command":"cat big.log","aggregated_output":"` + huge + `","exit_code":0,"status":"completed"}}`
		p := stream(t,
			`{"type":"thread.started","thread_id":"t"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"Before huge output."}}`,
			`{"type":"turn.completed","usage":{"input_tokens":50,"cached_input_tokens":10,"output_tokens":5}}`,
			`{"type":"turn.started"}`,
			hugeCmd,
			`{"type":"turn.completed","usage":{"input_tokens":80,"cached_input_tokens":20,"output_tokens":15}}`,
		)
		got := harness.HeadlessFor("codex").ReadStream(p)
		want := harness.HeadlessReading{
			End:                harness.HeadlessEndTurn,
			LastTool:           "cat big.log",
			LastMessage:        "Before huge output.",
			Tokens:             45 + 75,
			Session:            "t",
			ResponseStarted:    true,
			LastTurnAggregated: true,
			Usage: harness.Usage{
				InputTokens:              100,
				OutputTokens:             20,
				CacheReadTokens:          30,
				TotalTokens:              120,
				FirstTurnInputTokens:     40,
				FirstTurnCacheReadTokens: 10,
				LastTurnContextTokens:    60,
				LastTurnAggregated:       true,
				UnpricedTurns:            2,
				Harness:                  "codex",
			},
		}
		if got != want {
			t.Fatalf("codex with >256KiB output:\n got %+v\nwant %+v", got, want)
		}
		wantTail := harness.HeadlessReading{
			End:             want.End,
			LastTool:        want.LastTool,
			LastMessage:     want.LastMessage,
			ResponseStarted: true,
		}
		if gotTail := harness.HeadlessFor("codex").ReadTail(p); gotTail != wantTail {
			t.Fatalf("codex ReadTailStream with >256KiB command_execution:\n got %+v\nwant %+v", gotTail, wantTail)
		}
		midTurn := stream(t,
			`{"type":"thread.started","thread_id":"t"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"Before huge output."}}`,
			hugeCmd,
		)
		wantMidTail := harness.HeadlessReading{
			LastTool:        want.LastTool,
			LastMessage:     want.LastMessage,
			ResponseStarted: true,
		}
		if gotTail := harness.HeadlessFor("codex").ReadTail(midTurn); gotTail != wantMidTail {
			t.Fatalf("codex ReadTailStream mid-turn with >256KiB command_execution:\n got %+v\nwant %+v", gotTail, wantMidTail)
		}
	})
}

func TestClaudeHeadlessUsageAndCostR1R2(t *testing.T) {
	t.Parallel()
	read := harness.HeadlessFor("claude").ReadStream
	huge := strings.Repeat("x", 300<<10)

	t.Run("resume fork-session prefers model_usage_since_last_result deltas over seed total_cost_usd", func(t *testing.T) {
		p := stream(t,
			`{"type":"system","subtype":"init","session_id":"fork-1","model":"sonnet"}`,
			`{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":40,"cache_creation_input_tokens":10,"cache_read_input_tokens":8000,"output_tokens":25},"content":[{"type":"text","text":"Turn 1."}]}}`,
			// total_cost_usd includes $0.30 from the resumed seed session; model_usage_since_last_result carries only this process's delta ($0.05 + $0.01 = $0.06).
			`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.36,"usage":{"input_tokens":40,"cache_creation_input_tokens":10,"cache_read_input_tokens":8000,"output_tokens":25},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.05},"claude-haiku-4-5":{"costUSD":0.01}}}`,
			`{"type":"assistant","message":{"id":"m2","model":"<synthetic>","content":[{"type":"text","text":"Note."}]}}`,
			// Second turn cumulative total_cost_usd is $0.40; delta is $0.04.
			`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.40,"usage":{"input_tokens":30,"cache_creation_input_tokens":0,"cache_read_input_tokens":8200,"output_tokens":15},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.04}}}`,
		)
		got := read(p)
		if got.Tokens != 120 || got.Usage.InputTokens != 70 || got.Usage.CacheWriteTokens != 10 ||
			got.Usage.CacheReadTokens != 16200 || got.Usage.OutputTokens != 40 || got.Usage.TotalTokens != 120 ||
			!got.Usage.CostReported || got.Usage.UnpricedTurns != 0 || got.CumulativeCost || got.Session != "fork-1" ||
			got.Usage.Model != "claude-sonnet-4-6" || got.Usage.Harness != "claude" {
			t.Fatalf("unexpected Usage: %+v", got)
		}
		if diff := got.Usage.CostUSD - 0.10; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("CostUSD = %v, want 0.10 (sum of per-result deltas, not 0.36+0.40 or 0.40)", got.Usage.CostUSD)
		}
	})

	t.Run("empty model_usage_since_last_result on zero-token resumed failure reports zero cost", func(t *testing.T) {
		p := stream(t,
			`{"type":"system","subtype":"init","model":{"id":"claude-sonnet-4-6"}}`,
			`{"type":"result","subtype":"error_during_execution","is_error":true,"total_cost_usd":0.30,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"model_usage_since_last_result":{}}`,
		)
		got := read(p)
		want := harness.Usage{
			CostUSD:      0,
			CostReported: true,
			Model:        "claude-sonnet-4-6",
			Harness:      "claude",
		}
		if got.End != harness.HeadlessEndError || got.Usage != want {
			t.Fatalf("got %+v, want Usage=%+v", got, want)
		}
	})

	t.Run("falls back to final result total_cost_usd without summing across results", func(t *testing.T) {
		p := stream(t,
			`{"type":"system","subtype":"init","model":"claude-opus-4-6"}`,
			`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.05,"usage":{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":500,"output_tokens":30}}`,
			`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.12,"usage":{"input_tokens":80,"cache_creation_input_tokens":0,"cache_read_input_tokens":900,"output_tokens":40}}`,
		)
		got := read(p)
		if got.Tokens != 270 || got.Usage.TotalTokens != 270 || !got.Usage.CostReported || got.Usage.UnpricedTurns != 0 || got.Usage.CostUSD != 0.12 || !got.CumulativeCost {
			t.Fatalf("got %+v, want TotalTokens=270, CostReported=true, CostUSD=0.12, CumulativeCost=true", got)
		}
	})

	t.Run("crash result zeroing total_cost_usd after token-bearing turn marks cost unreported", func(t *testing.T) {
		p := stream(t,
			`{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}`,
			`{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.05,"usage":{"input_tokens":100,"output_tokens":20}}`,
			`{"type":"result","subtype":"error_during_execution","is_error":true,"total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0}}`,
		)
		got := read(p)
		if got.Usage.TotalTokens != 120 || got.Usage.CostReported || got.Usage.UnpricedTurns == 0 {
			t.Fatalf("zeroed crash total_cost_usd must not claim $0 reported cost: %+v", got.Usage)
		}
	})

	t.Run("mid-turn kill falls back to deduplicated assistant usage and preserves >256KiB init model", func(t *testing.T) {
		hugeToolResult := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + huge + `"}]}}`
		p := stream(t,
			`{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}`,
			`{"type":"assistant","message":{"id":"a1","usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":1000,"output_tokens":5},"content":[{"type":"text","text":"Starting."}]}}`,
			`{"type":"assistant","message":{"id":"a1","usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":1000,"output_tokens":25},"content":[{"type":"tool_use","name":"Bash","input":{"command":"cat huge"}}]}}`,
			hugeToolResult,
			`{"type":"assistant","message":{"id":"a2","model":"<synthetic>","usage":{"input_tokens":60,"cache_creation_input_tokens":0,"cache_read_input_tokens":1200,"output_tokens":15},"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test"}},{"type":"text","text":"Running tests."}]}}`,
		)
		got := read(p)
		want := harness.HeadlessReading{
			End:             harness.HeadlessEndNone,
			LastTool:        `Bash {"command":"go test"}`,
			LastMessage:     "Running tests.",
			Tokens:          250,
			ResponseStarted: true,
			Usage: harness.Usage{
				InputTokens:               160,
				OutputTokens:              40,
				CacheReadTokens:           2200,
				CacheWriteTokens:          50,
				TotalTokens:               250,
				FirstTurnInputTokens:      100,
				FirstTurnCacheReadTokens:  1000,
				FirstTurnCacheWriteTokens: 50,
				LastTurnContextTokens:     1260,
				CostUSD:                   0,
				CostReported:              false,
				UnpricedTurns:             2,
				Model:                     "claude-sonnet-4-6",
				Harness:                   "claude",
			},
		}
		if got != want {
			t.Fatalf("mid-turn >256KiB claude fallback:\n got %+v\nwant %+v", got, want)
		}
	})

	t.Run(">256KiB completed multi-turn stream preserves byte-0 init model and earlier result usage", func(t *testing.T) {
		hugeToolResult := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + huge + `"}]}}`
		p := stream(t,
			`{"type":"system","subtype":"init","model":"claude-opus-4-6"}`,
			`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":90,"cache_creation_input_tokens":10,"cache_read_input_tokens":400,"output_tokens":20},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.07}}}`,
			hugeToolResult,
			claudeTool,
			claudeText,
			`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":50,"cache_creation_input_tokens":5,"cache_read_input_tokens":600,"output_tokens":30},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.05}}}`,
		)
		got := read(p)
		if got.Tokens != 205 || got.Usage.Model != "claude-opus-4-6" || !got.Usage.CostReported ||
			got.Usage.CacheReadTokens != 1000 || got.Usage.CacheWriteTokens != 15 {
			t.Fatalf("got %+v", got)
		}
		if diff := got.Usage.CostUSD - 0.12; diff < -1e-9 || diff > 1e-9 {
			t.Fatalf("CostUSD = %v, want 0.12", got.Usage.CostUSD)
		}
	})

	t.Run("cache_creation TTL split on result, assistant-only crash,turn fallback, and result.session_id fallback", func(t *testing.T) {
		// 1. result.usage carries cache_creation + result.session_id when system/init is absent.
		pResult := stream(t,
			`{"type":"result","subtype":"success","is_error":false,"session_id":"res-sess-1","usage":{"input_tokens":50,"cache_creation_input_tokens":300,"cache_read_input_tokens":1000,"output_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":100}},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.09}}}`,
		)
		gotRes := read(pResult)
		if gotRes.Session != "res-sess-1" || gotRes.Usage.CacheWriteTokens != 300 || gotRes.Usage.CacheWrite5mTokens != 200 || gotRes.Usage.CacheWrite1hTokens != 100 {
			t.Fatalf("result TTL + session fallback = %+v", gotRes)
		}

		// 2. result omits cache_creation while assistant turns carry it -> falls back to deduplicated turns; system/init session_id takes precedence.
		pFallback := stream(t,
			`{"type":"system","subtype":"init","session_id":"init-sess-1","model":"claude-opus-4-6"}`,
			`{"type":"assistant","message":{"id":"t1","usage":{"input_tokens":40,"cache_creation_input_tokens":150,"cache_read_input_tokens":0,"output_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":999,"ephemeral_1h_input_tokens":999}}}}`,
			`{"type":"assistant","message":{"id":"t1","usage":{"input_tokens":40,"cache_creation_input_tokens":150,"cache_read_input_tokens":0,"output_tokens":15,"cache_creation":{"ephemeral_5m_input_tokens":110,"ephemeral_1h_input_tokens":40}}}}`,
			`{"type":"result","subtype":"success","is_error":false,"session_id":"res-sess-ignored","usage":{"input_tokens":40,"cache_creation_input_tokens":150,"cache_read_input_tokens":0,"output_tokens":15},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.05}}}`,
		)
		gotFb := read(pFallback)
		if gotFb.Session != "init-sess-1" || gotFb.Usage.CacheWriteTokens != 150 || gotFb.Usage.CacheWrite5mTokens != 110 || gotFb.Usage.CacheWrite1hTokens != 40 {
			t.Fatalf("turn fallback TTL + init session = %+v", gotFb)
		}

		// 3. assistant-only crashed stream (no result event) sums deduplicated turns' 5m/1h counters.
		pCrash := stream(t,
			`{"type":"system","subtype":"init","session_id":"crash-sess-1","model":"claude-sonnet-4-6"}`,
			`{"type":"assistant","message":{"id":"a1","usage":{"input_tokens":30,"cache_creation_input_tokens":90,"cache_read_input_tokens":200,"output_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":65,"ephemeral_1h_input_tokens":25}}}}`,
		)
		gotCr := read(pCrash)
		if gotCr.Session != "crash-sess-1" || gotCr.Usage.CacheWriteTokens != 90 || gotCr.Usage.CacheWrite5mTokens != 65 || gotCr.Usage.CacheWrite1hTokens != 25 {
			t.Fatalf("crashed assistant TTL = %+v", gotCr)
		}

		// 4. unsplit result followed by unsettled trailing assistant turn must not leak tail TTL writes onto settled result aggregate.
		pResultAndTail := stream(t,
			`{"type":"assistant","message":{"id":"first","model":"claude-sonnet-4-6","usage":{"input_tokens":5,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":100},"output_tokens":2}}}`,
			`{"type":"result","subtype":"success","session_id":"u1","num_turns":1,"usage":{"input_tokens":5,"cache_creation_input_tokens":100,"output_tokens":2}}`,
			`{"type":"assistant","message":{"id":"tail","model":"claude-sonnet-4-6","usage":{"input_tokens":7,"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_1h_input_tokens":500},"output_tokens":4}}}`,
		)
		gotTail := read(pResultAndTail)
		if gotTail.Usage.CacheWriteTokens != 100 || gotTail.Usage.CacheWrite5mTokens != 100 || gotTail.Usage.CacheWrite1hTokens != 0 {
			t.Fatalf("result + unsettled tail TTL = %+v, want cw=100, 5m=100, 1h=0", gotTail.Usage)
		}

		// 5. ambiguous turn span (assistant cw != result cw) or malformed split exceeding total leaves split zero.
		pAmbiguous := stream(t,
			`{"type":"assistant","message":{"id":"first","usage":{"input_tokens":5,"cache_creation_input_tokens":60,"cache_creation":{"ephemeral_5m_input_tokens":60},"output_tokens":2}}}`,
			`{"type":"result","subtype":"success","num_turns":2,"usage":{"input_tokens":10,"cache_creation_input_tokens":100,"output_tokens":4}}`,
		)
		gotAmb := read(pAmbiguous)
		if gotAmb.Usage.CacheWriteTokens != 100 || gotAmb.Usage.CacheWrite5mTokens != 0 || gotAmb.Usage.CacheWrite1hTokens != 0 {
			t.Fatalf("ambiguous span TTL = %+v, want cw=100, 5m=0, 1h=0", gotAmb.Usage)
		}
		pMalformed := stream(t,
			`{"type":"result","subtype":"success","num_turns":1,"usage":{"input_tokens":10,"cache_creation_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":30},"output_tokens":4}}`,
		)
		gotMal := read(pMalformed)
		if gotMal.Usage.CacheWriteTokens != 50 || gotMal.Usage.CacheWrite5mTokens != 0 || gotMal.Usage.CacheWrite1hTokens != 0 {
			t.Fatalf("malformed split exceeding total = %+v, want cw=50, 5m=0, 1h=0", gotMal.Usage)
		}
	})
}

func TestCodexHeadlessUsageAndHugeMidTurnR2(t *testing.T) {
	t.Parallel()
	read := harness.HeadlessFor("codex").ReadStream
	huge := strings.Repeat("y", 300<<10)

	t.Run("decodes cache_write_input_tokens and reasoning_output_tokens with CostReported false", func(t *testing.T) {
		p := stream(t,
			`{"type":"thread.started","thread_id":"t1","model":"ignored-speculative-model"}`,
			`{"type":"turn.started"}`,
			`{"type":"turn.completed","cost_usd":9.99,"usage":{"input_tokens":500,"cached_input_tokens":300,"cache_write_input_tokens":40,"output_tokens":80,"reasoning_output_tokens":25}}`,
			`{"type":"turn.started"}`,
			`{"type":"turn.completed","total_cost_usd":9.99,"usage":{"input_tokens":600,"cached_input_tokens":450,"cache_write_input_tokens":10,"output_tokens":70,"reasoning_output_tokens":15}}`,
		)
		got := read(p)
		want := harness.HeadlessReading{
			End:             harness.HeadlessEndTurn,
			Tokens:          500,
			Session:         "t1",
			ResponseStarted: true,
			Usage: harness.Usage{
				InputTokens:               350,
				OutputTokens:              150,
				CacheReadTokens:           750,
				CacheWriteTokens:          50,
				ReasoningTokens:           40,
				TotalTokens:               500,
				FirstTurnInputTokens:      200,
				FirstTurnCacheReadTokens:  300,
				FirstTurnCacheWriteTokens: 40,
				LastTurnContextTokens:     610,
				CostUSD:                   0,
				CostReported:              false,
				UnpricedTurns:             2,
				Model:                     "",
				Harness:                   "codex",
			},
		}
		if got != want {
			t.Fatalf("codex R2 stream:\n got %+v\nwant %+v", got, want)
		}
	})

	t.Run(">256KiB mid-turn stream preserves earlier turn.completed usage", func(t *testing.T) {
		hugeCmd := `{"type":"item.completed","item":{"id":"i2","type":"command_execution","command":"cat huge.log","aggregated_output":"` + huge + `","exit_code":0,"status":"completed"}}`
		p := stream(t,
			`{"type":"thread.started","thread_id":"t2"}`,
			`{"type":"turn.started"}`,
			`{"type":"turn.completed","usage":{"input_tokens":200,"cached_input_tokens":50,"cache_write_input_tokens":20,"output_tokens":30,"reasoning_output_tokens":10}}`,
			`{"type":"turn.started"}`,
			hugeCmd,
			`{"type":"item.completed","item":{"id":"i3","type":"agent_message","text":"Still working on turn 2."}}`,
		)
		got := read(p)
		want := harness.HeadlessReading{
			End:             harness.HeadlessEndNone,
			LastTool:        "cat huge.log",
			LastMessage:     "Still working on turn 2.",
			Tokens:          180,
			Session:         "t2",
			ResponseStarted: true,
			Usage: harness.Usage{
				InputTokens:               150,
				OutputTokens:              30,
				CacheReadTokens:           50,
				CacheWriteTokens:          20,
				ReasoningTokens:           10,
				TotalTokens:               180,
				FirstTurnInputTokens:      150,
				FirstTurnCacheReadTokens:  50,
				FirstTurnCacheWriteTokens: 20,
				LastTurnContextTokens:     220,
				UnpricedTurns:             1,
				Harness:                   "codex",
			},
		}
		if got != want {
			t.Fatalf("codex >256KiB mid-turn:\n got %+v\nwant %+v", got, want)
		}
	})
}

func TestHeadlessReadTailStreamWindowAndBoundedAllocs(t *testing.T) {
	padChunk := strings.Repeat("p", 4096)

	t.Run("claude reads only 256KiB tail window with O(1) allocs while ReadStream scans byte 0", func(t *testing.T) {
		hl := harness.HeadlessFor("claude")
		padLine := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + padChunk + `"}]}}`
		toolOnlyTail := `{"type":"assistant","message":{"id":"tail-1","content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`

		buildStream := func(padLines int) string {
			lines := make([]string, 0, padLines+5)
			lines = append(lines,
				`{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}`,
				`{"type":"assistant","message":{"id":"early-1","content":[{"type":"text","text":"Early byte-0 message."}]}}`,
				`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":300,"cache_creation_input_tokens":50,"cache_read_input_tokens":1000,"output_tokens":40},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.06}}}`,
			)
			for range padLines {
				lines = append(lines, padLine)
			}
			lines = append(lines, toolOnlyTail)
			return stream(t, lines...)
		}

		// ~512 KiB vs ~4 MiB streams with identical last 256 KiB tail windows
		// and no assistant text inside the tail window (tool-only loop).
		p512K := buildStream(120)
		p4M := buildStream(960)

		gotTail := hl.ReadTail(p4M)
		wantTail := harness.HeadlessReading{
			LastTool:        `Bash {"command":"go test ./..."}`,
			ResponseStarted: true,
		}
		if gotTail != wantTail {
			t.Fatalf("claude ReadTailStream on 4MiB tool-only tail:\n got %+v\nwant %+v", gotTail, wantTail)
		}

		gotFull := hl.ReadStream(p4M)
		if gotFull.LastTool != wantTail.LastTool || gotFull.LastMessage != "Early byte-0 message." ||
			gotFull.Tokens != 390 || gotFull.Usage.Model != "claude-sonnet-4-6" ||
			!gotFull.Usage.CostReported || gotFull.Usage.TotalTokens != 390 {
			t.Fatalf("claude ReadStream lost byte-0 fields: %+v", gotFull)
		}

		allocs512K := testing.AllocsPerRun(5, func() {
			if r := hl.ReadTail(p512K); r != wantTail {
				t.Fatal(r)
			}
		})
		allocs4M := testing.AllocsPerRun(5, func() {
			if r := hl.ReadTail(p4M); r != wantTail {
				t.Fatal(r)
			}
		})
		if allocs4M > allocs512K*1.25+16 {
			t.Fatalf("claude ReadTailStream allocs scaled with file size: 512KiB=%.1f vs 4MiB=%.1f", allocs512K, allocs4M)
		}
	})

	t.Run("codex reads only 256KiB tail window with O(1) allocs while ReadStream scans byte 0", func(t *testing.T) {
		hl := harness.HeadlessFor("codex")
		// Non-tool/non-message item lines carrying 4 KiB output so LastMessage from byte 0 falls outside 256 KiB.
		padLine := `{"type":"item.completed","item":{"id":"p","type":"command_execution","command":"echo step","aggregated_output":"` + padChunk + `"}}`
		tailCmd := `{"type":"item.completed","item":{"id":"tail","type":"command_execution","command":"go vet ./..."}}`

		buildStream := func(padLines int) string {
			lines := make([]string, 0, padLines+6)
			lines = append(lines,
				`{"type":"thread.started","thread_id":"t-tail"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"m0","type":"agent_message","text":"Early codex message."}}`,
				`{"type":"turn.completed","usage":{"input_tokens":200,"cached_input_tokens":50,"output_tokens":30}}`,
				`{"type":"turn.started"}`,
			)
			for range padLines {
				lines = append(lines, padLine)
			}
			lines = append(lines, tailCmd)
			return stream(t, lines...)
		}

		p512K := buildStream(120)
		p4M := buildStream(960)

		gotTail := hl.ReadTail(p4M)
		wantTail := harness.HeadlessReading{
			LastTool:        "go vet ./...",
			ResponseStarted: true,
		}
		if gotTail != wantTail {
			t.Fatalf("codex ReadTailStream on 4MiB tool-only tail:\n got %+v\nwant %+v", gotTail, wantTail)
		}

		gotFull := hl.ReadStream(p4M)
		if gotFull.LastTool != wantTail.LastTool || gotFull.LastMessage != "Early codex message." ||
			gotFull.Tokens != 180 || gotFull.Usage.TotalTokens != 180 {
			t.Fatalf("codex ReadStream lost byte-0 fields: %+v", gotFull)
		}

		allocs512K := testing.AllocsPerRun(5, func() {
			if r := hl.ReadTail(p512K); r != wantTail {
				t.Fatal(r)
			}
		})
		allocs4M := testing.AllocsPerRun(5, func() {
			if r := hl.ReadTail(p4M); r != wantTail {
				t.Fatal(r)
			}
		})
		if allocs4M > allocs512K*1.25+16 {
			t.Fatalf("codex ReadTailStream allocs scaled with file size: 512KiB=%.1f vs 4MiB=%.1f", allocs512K, allocs4M)
		}
	})
}

// A seed launch names the tools a copy's allow list adds, so both send the
// same tools, but for a path that does not exist: it allows nothing,
// whatever kind of child it is a seed for, and its own hook refuses every
// tool call. Its stdin is two user messages.
func TestClaudeSeedLaunchRefusesEveryToolCall(t *testing.T) {
	h := harness.HeadlessFor("claude")
	want := []string{"--allowedTools", "Grep(//wf-seed-none/**)", "Glob(//wf-seed-none/**)"}
	for _, writable := range []bool{false, true} {
		argv := buildArgv(t, h, harness.HeadlessSpawn{Seed: true, Writable: writable, Session: "s", StateDir: "/state", WF: "/bin/wf", Workspace: "/ws"})
		mode, settings, input := "", "", ""
		for i, a := range argv[:len(argv)-1] {
			switch a {
			case "--permission-mode":
				mode = argv[i+1]
			case "--settings":
				settings = argv[i+1]
			case "--input-format":
				input = argv[i+1]
			}
		}
		var s struct {
			Hooks struct {
				PreToolUse []struct {
					Matcher string
					Hooks   []struct{ Type, Command string }
				}
			}
		}
		if err := json.Unmarshal([]byte(settings), &s); err != nil || len(s.Hooks.PreToolUse) != 1 || s.Hooks.PreToolUse[0].Matcher != "*" || s.Hooks.PreToolUse[0].Hooks[0].Command != "exit 2" {
			t.Errorf("writable %v: the seed's settings refuse no tool call: %q (%v)", writable, settings, err)
		}
		if mode != "dontAsk" || input != "stream-json" || !slices.Equal(argv[slices.Index(argv, "--allowedTools"):], want) {
			t.Errorf("writable %v: the seed's launch: %q", writable, argv)
		}
	}
}

func TestClaudeBridgePromptAndBridgeOK(t *testing.T) {
	fork := harness.HeadlessFor("claude").Fork()
	if fork == nil || fork.Bridge() == nil {
		t.Fatal("claude Fork().Bridge() is nil")
	}
	bridge := fork.Bridge()
	lines := strings.Split(strings.TrimSpace(bridge.Prompt()), "\n")
	if len(lines) != 1 {
		t.Fatalf("claude BridgePrompt line count = %d, want 1", len(lines))
	}
	var m struct {
		Type    string
		Message struct{ Role, Content string }
	}
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil || m.Type != "user" || m.Message.Role != "user" || !strings.Contains(m.Message.Content, "READY") {
		t.Fatalf("claude BridgePrompt JSON: %+v (%v)", m, err)
	}

	const (
		hookGuard = `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}`
		initLine  = `{"type":"system","subtype":"init","session_id":"b-1","permissionMode":"dontAsk"}`
		readyMsg  = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"READY"}]}}`
		toolMsg   = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}`
		resOK     = `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"READY"}`
	)
	if !bridge.VerifyStream(stream(t, hookGuard, initLine, readyMsg, resOK)) {
		t.Error("valid 1-turn guarded claude bridge stream was rejected")
	}
	if !bridge.VerifyStream(stream(t, "[wrapper] activating toolbox", hookGuard, "direnv: loading .envrc", initLine, readyMsg, resOK, "[wrapper] exit 0")) {
		t.Error("valid 1-turn guarded claude bridge stream with stray non-JSON wrapper stdout lines was rejected")
	}
	if bridge.VerifyStream(stream(t, "[wrapper] activating toolbox", "not json at all")) {
		t.Error("stray-only non-JSON stdout stream must be rejected")
	}
	if bridge.VerifyStream("testdata/seed/claude-ready.jsonl") {
		t.Error("2-turn seed stream must be rejected by 1-turn BridgeOK")
	}
	if bridge.VerifyStream(stream(t, "[wrapper] banner", hookGuard, initLine, toolMsg, resOK)) {
		t.Error("bridge stream with tool_use must be rejected")
	}
	if bridge.VerifyStream(stream(t, "[wrapper] banner", initLine, readyMsg, resOK)) {
		t.Error("bridge stream without SessionStart guard hook must be rejected")
	}
	for name, badEvent := range map[string]string{
		"truncated tool_use object":      `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]`,
		"indented malformed json object": `  {"type":"assistant","message":`,
		"type-mismatched message field":  `{"type":"assistant","message":"not-an-object"}`,
	} {
		if bridge.VerifyStream(stream(t, "[wrapper] entering container", hookGuard, initLine, badEvent, readyMsg, resOK)) {
			t.Errorf("claude BridgeOK accepted %s", name)
		}
	}
	trunc := filepath.Join(t.TempDir(), "claude-trunc.jsonl")
	if err := os.WriteFile(trunc, []byte(strings.Join([]string{hookGuard, initLine, readyMsg, resOK}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if bridge.VerifyStream(trunc) {
		t.Error("unterminated trailing line without newline must be rejected by claude BridgeOK")
	}
}

func TestCodexBridgeVerification(t *testing.T) {
	fork := harness.HeadlessFor("codex").Fork()
	if fork == nil || fork.Bridge() == nil {
		t.Fatal("codex Fork().Bridge() is nil")
	}
	bridge := fork.Bridge()
	if !strings.Contains(bridge.Prompt(), "READY") {
		t.Errorf("unexpected codex BridgePrompt: %q", bridge.Prompt())
	}

	const (
		started   = `{"type":"thread.started","thread_id":"019d-seed"}`
		noID      = `{"type":"thread.started","thread_id":""}`
		turnStart = `{"type":"turn.started"}`
		reason    = `{"type":"item.completed","item":{"id":"i0","type":"reasoning","text":"acknowledging"}}`
		msg       = `{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"READY"}}`
		cmd       = `{"type":"item.completed","item":{"id":"i2","type":"command_execution","command":"ls"}}`
		mcp       = `{"type":"item.started","item":{"id":"i3","type":"mcp_tool_call","server":"s","tool":"t"}}`
		fileChg   = `{"type":"item.completed","item":{"id":"i4","type":"file_change","changes":[{"path":"a","kind":"update"}]}}`
		webSearch = `{"type":"item.updated","item":{"id":"i5","type":"web_search","query":"q"}}`
		turnDone  = `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":5}}`
		turnFail  = `{"type":"turn.failed","error":{"message":"boom"}}`
		topErr    = `{"type":"error","message":"boom"}`
	)

	if !bridge.VerifyStream(stream(t, started, turnStart, reason, msg, turnDone)) {
		t.Fatal("valid 1-turn codex bridge stream was rejected")
	}
	if !bridge.VerifyStream(stream(t, started, turnStart, msg, turnDone)) {
		t.Fatal("valid 1-turn codex bridge stream was rejected")
	}
	if !bridge.VerifyStream(stream(t, "[wrapper] entering container", started, "nvm: using node v22", turnStart, reason, msg, turnDone, "[wrapper] done")) {
		t.Fatal("valid 1-turn codex bridge stream with stray non-JSON wrapper stdout lines was rejected")
	}

	rejects := map[string][]string{
		"stray non-JSON only":             {"[wrapper] banner", "still not json"},
		"truncated command_execution obj": {"[wrapper] entering container", started, turnStart, `{"type":"item.completed","item":{"type":"command_execution","command":"ls"}`, msg, turnDone},
		"indented malformed json object":  {"[wrapper] entering container", started, turnStart, `  {"type":"item.completed"`, msg, turnDone},
		"type-mismatched item field":      {"[wrapper] entering container", started, turnStart, `{"type":"item.completed","item":"not-an-object"}`, msg, turnDone},
		"missing thread_id":               {noID, turnStart, msg, turnDone},
		"missing thread.started":          {turnStart, msg, turnDone},
		"command_execution item":          {started, turnStart, cmd, turnDone},
		"mcp_tool_call item":              {started, turnStart, mcp, turnDone},
		"file_change item":                {started, turnStart, fileChg, turnDone},
		"web_search item":                 {started, turnStart, webSearch, turnDone},
		"turn.failed":                     {started, turnStart, msg, turnFail},
		"top-level error":                 {started, turnStart, msg, topErr},
		"zero turn.completed":             {started, turnStart, msg},
		"two turn.completed":              {started, turnStart, msg, turnDone, turnStart, msg, turnDone},
		"duplicate thread.started":        {started, started, turnStart, msg, turnDone},
	}
	for name, lines := range rejects {
		if bridge.VerifyStream(stream(t, lines...)) {
			t.Errorf("%s was accepted by codexBridgeOK", name)
		}
	}

	// Truncated trailing line (no newline) must be rejected.
	trunc := filepath.Join(t.TempDir(), "trunc.jsonl")
	raw := strings.Join([]string{started, turnStart, msg, turnDone}, "\n")
	if err := os.WriteFile(trunc, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if bridge.VerifyStream(trunc) {
		t.Error("truncated trailing line without newline was accepted by codexBridgeOK")
	}
}

func TestHeadlessReadingResponseStartedAndHasResponse(t *testing.T) {
	t.Parallel()

	// Custom HeadlessProfile fallback via HasResponse().
	if (harness.HeadlessReading{}).HasResponse() {
		t.Fatal("zero HeadlessReading reported HasResponse")
	}
	for _, custom := range []harness.HeadlessReading{
		{ResponseStarted: true},
		{LastMessage: "hi"},
		{LastTool: "ls"},
		{End: harness.HeadlessEndTurn},
		{End: harness.HeadlessEndError},
	} {
		if !custom.HasResponse() {
			t.Errorf("custom HeadlessReading %+v: HasResponse() = false, want true", custom)
		}
	}

	writeRaw := func(t *testing.T, raw string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "raw.stdout")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("claude", func(t *testing.T) {
		hl := harness.HeadlessFor("claude")
		for _, tc := range []struct {
			name string
			raw  string
			want bool
			has  bool
		}{
			{"empty", "", false, false},
			{"init only", claudeInit + "\n", false, false},
			{"init and hook events", claudeInit + "\n" + `{"type":"system","subtype":"hook_started"}` + "\n" + `{"type":"system","subtype":"hook_response","exit_code":0}` + "\n", false, false},
			{"init and user", claudeInit + "\n" + `{"type":"user","message":{"role":"user","content":"hi"}}` + "\n", false, false},
			{"init and rate_limit_event", claudeInit + "\n" + claudeAllowed + "\n", false, false},
			{"init and partial truncated assistant json", claudeInit + "\n" + `{"type":"assistant","message":{"content":[`, false, false},
			{"task_progress sets LastTool without ResponseStarted", claudeInit + "\n" + claudeTaskProg + "\n", false, true},
			{"assistant thinking-only", claudeInit + "\n" + `{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"}]}}` + "\n", true, true},
			{"assistant empty content", claudeInit + "\n" + `{"type":"assistant","message":{"role":"assistant","content":[]}}` + "\n", true, true},
			{"stream_event", claudeInit + "\n" + `{"type":"stream_event","event":{"type":"message_start"}}` + "\n", true, true},
			{"assistant text", claudeInit + "\n" + claudeText + "\n", true, true},
			{"result event", claudeInit + "\n" + claudeSuccess + "\n", true, true},
			{"error event", claudeInit + "\n" + claudeTopError + "\n", true, true},
		} {
			p := writeRaw(t, tc.raw)
			full := hl.ReadStream(p)
			tail := hl.ReadTail(p)
			if full.ResponseStarted != tc.want || full.HasResponse() != tc.has {
				t.Errorf("%s (ReadStream): ResponseStarted=%v HasResponse=%v, want (%v, %v)", tc.name, full.ResponseStarted, full.HasResponse(), tc.want, tc.has)
			}
			if tail.ResponseStarted != tc.want || tail.HasResponse() != tc.has {
				t.Errorf("%s (ReadTailStream): ResponseStarted=%v HasResponse=%v, want (%v, %v)", tc.name, tail.ResponseStarted, tail.HasResponse(), tc.want, tc.has)
			}
		}

		// Interleaved --include-partial-messages stream_event chunks (carrying
		// message_start and message_delta usage) must set ResponseStarted on the
		// initial message_start without double-counting tokens/cost or altering
		// End/LastTool/LastMessage on completed or mid-turn killed streams.
		partialChunks := []string{
			`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":40,"cache_creation_input_tokens":10,"cache_read_input_tokens":8000,"output_tokens":1}}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Done."}}}`,
			`{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}}`,
			`{"type":"stream_event","event":{"type":"message_stop"}}`,
		}
		pCompleted := stream(t, append(append([]string{
			`{"type":"system","subtype":"init","session_id":"s-part","model":"claude-sonnet-4-6"}`,
		}, partialChunks...),
			`{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":40,"cache_creation_input_tokens":10,"cache_read_input_tokens":8000,"output_tokens":25},"content":[{"type":"tool_use","name":"Bash","input":{"command":"ls"}},{"type":"text","text":"Done."}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","total_cost_usd":0.05,"usage":{"input_tokens":40,"cache_creation_input_tokens":10,"cache_read_input_tokens":8000,"output_tokens":25},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.05}}}`,
		)...)
		gotCompleted := hl.ReadStream(pCompleted)
		wantCompleted := harness.HeadlessReading{
			End:             harness.HeadlessEndTurn,
			Detail:          "success completed",
			LastTool:        `Bash {"command":"ls"}`,
			LastMessage:     "Done.",
			Tokens:          75,
			Session:         "s-part",
			ResponseStarted: true,
			Usage: harness.Usage{
				InputTokens:               40,
				OutputTokens:              25,
				CacheReadTokens:           8000,
				CacheWriteTokens:          10,
				TotalTokens:               75,
				FirstTurnInputTokens:      40,
				FirstTurnCacheReadTokens:  8000,
				FirstTurnCacheWriteTokens: 10,
				LastTurnContextTokens:     8050,
				CostUSD:                   0.05,
				CostReported:              true,
				Model:                     "claude-sonnet-4-6",
				Harness:                   "claude",
			},
		}
		if gotCompleted != wantCompleted {
			t.Fatalf("claude ReadStream with partial stream_event chunks:\n got %+v\nwant %+v", gotCompleted, wantCompleted)
		}
		gotCompletedTail := hl.ReadTail(pCompleted)
		wantCompletedTail := harness.HeadlessReading{
			End:             wantCompleted.End,
			Detail:          wantCompleted.Detail,
			LastTool:        wantCompleted.LastTool,
			LastMessage:     wantCompleted.LastMessage,
			ResponseStarted: true,
		}
		if gotCompletedTail != wantCompletedTail {
			t.Fatalf("claude ReadTailStream with partial stream_event chunks:\n got %+v\nwant %+v", gotCompletedTail, wantCompletedTail)
		}

		// Mid-turn killed stream after turn 1 assistant + turn 2 partial chunks:
		// folds only deduplicated assistant usage (no double count, End == None).
		pMid := stream(t, append([]string{
			`{"type":"system","subtype":"init","session_id":"s-mid","model":"claude-sonnet-4-6"}`,
			`{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-4-6","usage":{"input_tokens":40,"cache_creation_input_tokens":10,"cache_read_input_tokens":8000,"output_tokens":25},"content":[{"type":"text","text":"Step 1."}]}}`,
		}, partialChunks...)...)
		gotMid := hl.ReadStream(pMid)
		if gotMid.End != harness.HeadlessEndNone || !gotMid.ResponseStarted || gotMid.Tokens != 75 || gotMid.Usage.TotalTokens != 75 || gotMid.LastMessage != "Step 1." {
			t.Fatalf("claude mid-turn ReadStream with partial stream_event chunks = %+v", gotMid)
		}
	})

	t.Run("codex", func(t *testing.T) {
		hl := harness.HeadlessFor("codex")
		const started = `{"type":"thread.started","thread_id":"t"}`
		const turn = `{"type":"turn.started"}`
		for _, tc := range []struct {
			name string
			raw  string
			want bool
		}{
			{"empty", "", false},
			{"thread.started + turn.started only", started + "\n" + turn + "\n", false},
			{"partial truncated item.started line", started + "\n" + turn + "\n" + `{"type":"item.started","item":{"type":"reasoning"`, false},
			{"item.started reasoning empty text", started + "\n" + turn + "\n" + `{"type":"item.started","item":{"id":"i0","type":"reasoning","text":""}}` + "\n", true},
			{"item.updated", started + "\n" + turn + "\n" + `{"type":"item.updated","item":{"id":"i0","type":"reasoning","text":"..."}}` + "\n", true},
			{"item.completed", started + "\n" + turn + "\n" + `{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"ok"}}` + "\n", true},
			{"turn.completed", started + "\n" + turn + "\n" + `{"type":"turn.completed"}` + "\n", true},
			{"turn.failed", started + "\n" + turn + "\n" + `{"type":"turn.failed","error":{"message":"err"}}` + "\n", true},
			{"error", started + "\n" + turn + "\n" + `{"type":"error","message":"err"}` + "\n", true},
		} {
			p := writeRaw(t, tc.raw)
			full := hl.ReadStream(p)
			tail := hl.ReadTail(p)
			if full.ResponseStarted != tc.want || full.HasResponse() != tc.want {
				t.Errorf("%s (ReadStream): ResponseStarted=%v HasResponse=%v, want %v", tc.name, full.ResponseStarted, full.HasResponse(), tc.want)
			}
			if tail.ResponseStarted != tc.want || tail.HasResponse() != tc.want {
				t.Errorf("%s (ReadTailStream): ResponseStarted=%v HasResponse=%v, want %v", tc.name, tail.ResponseStarted, tail.HasResponse(), tc.want)
			}
		}
	})
}

func TestHeadlessTurnCacheTelemetryAndDropFlagging(t *testing.T) {
	t.Parallel()
	claudeRead := harness.HeadlessFor("claude").ReadStream
	codexRead := harness.HeadlessFor("codex").ReadStream

	t.Run("claude multi-turn cache drops, arrival order, synthetic skips, and result-only multi-turn guard", func(t *testing.T) {
		// 1. Turn-1 cacheWrite -> turn-2 cacheRead bust (>5000), exact 5000 threshold (no drop),
		// 5001 threshold (drop), non-overlapping drop to 0 across two turns, <synthetic> 0-token
		// message skipped, and interleaved anonymous + deduplicated ID arrival order.
		p := stream(t,
			`{"type":"system","subtype":"init","session_id":"c-drop","model":"claude-sonnet-4-6"}`,
			// Turn 1 (anonymous arrival first): cacheWrite=9000, cacheRead=0 -> prevCached=9000.
			`{"type":"assistant","message":{"usage":{"input_tokens":50,"cache_creation_input_tokens":9000,"cache_read_input_tokens":0,"output_tokens":10},"content":[{"type":"text","text":"t1"}]}}`,
			// Turn 2 (id m2, streaming chunk 1 then final chunk 2): cacheRead=4000 -> drop = 9000 - 4000 = 5000 (NOT > 5000, no drop!).
			`{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":40,"cache_creation_input_tokens":0,"cache_read_input_tokens":100,"output_tokens":2},"content":[{"type":"text","text":"partial"}]}}`,
			// Zero-token <synthetic> message between chunks must be skipped without false drop.
			`{"type":"assistant","message":{"id":"syn","model":"<synthetic>","usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"content":[{"type":"text","text":"note"}]}}`,
			`{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":40,"cache_creation_input_tokens":1001,"cache_read_input_tokens":4000,"output_tokens":20},"content":[{"type":"text","text":"t2"}]}}`,
			// Turn 3 (id m3): prevCached = 4000 + 1001 = 5001, cacheRead = 0 -> drop = 5001 (> 5000 -> drop #1!).
			`{"type":"assistant","message":{"id":"m3","usage":{"input_tokens":6000,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":15},"content":[{"type":"text","text":"t3"}]}}`,
			// Turn 4 (id m4): prevCached = 0, cacheRead = 0 -> non-overlapping (NOT double-counted!).
			`{"type":"assistant","message":{"id":"m4","usage":{"input_tokens":6200,"cache_creation_input_tokens":50,"cache_read_input_tokens":0,"output_tokens":25},"content":[{"type":"text","text":"t4"}]}}`,
			`{"type":"result","subtype":"success","is_error":false,"num_turns":4,"usage":{"input_tokens":12290,"cache_creation_input_tokens":10051,"cache_read_input_tokens":4000,"output_tokens":70},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.25}}}`,
		)
		got := claudeRead(p)
		if got.Usage.FirstTurnInputTokens != 50 || got.Usage.FirstTurnCacheWriteTokens != 9000 || got.Usage.FirstTurnCacheReadTokens != 0 {
			t.Fatalf("FirstTurn* = (%d, %d, %d), want (50, 0, 9000)",
				got.Usage.FirstTurnInputTokens, got.Usage.FirstTurnCacheReadTokens, got.Usage.FirstTurnCacheWriteTokens)
		}
		if got.Usage.LastTurnContextTokens != 6250 {
			t.Fatalf("LastTurnContextTokens = %d, want 6250", got.Usage.LastTurnContextTokens)
		}
		if got.Usage.CacheDropCount != 1 || got.Usage.CacheDropLostTokens != 5001 {
			t.Fatalf("CacheDrop = (%d, %d), want (1, 5001)", got.Usage.CacheDropCount, got.Usage.CacheDropLostTokens)
		}

		// 2. Result-only stream with num_turns > 1 leaves FirstTurn* and LastTurnContextTokens zero
		// rather than misreporting a multi-turn aggregate as turn 1.
		pMultiResOnly := stream(t,
			`{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}`,
			`{"type":"result","subtype":"success","is_error":false,"num_turns":3,"usage":{"input_tokens":300,"cache_creation_input_tokens":100,"cache_read_input_tokens":9000,"output_tokens":80}}`,
		)
		gotMulti := claudeRead(pMultiResOnly)
		if gotMulti.Usage.FirstTurnInputTokens != 0 || gotMulti.Usage.FirstTurnCacheReadTokens != 0 ||
			gotMulti.Usage.FirstTurnCacheWriteTokens != 0 || gotMulti.Usage.LastTurnContextTokens != 0 {
			t.Fatalf("multi-turn result-only stream must leave per-turn fields zero: %+v", gotMulti.Usage)
		}
	})

	t.Run("codex multi-turn cache drops skip aggregate boundaries and track LastTurnAggregated", func(t *testing.T) {
		// 1. Comparable single-call turns (no tool items):
		// Turn 1: cached=12000 -> Turn 2: cached=4000 (drop=8000 > 5000) -> Turn 3: cached=0 (drop=4000 <= 5000, not flagged).
		p := stream(t,
			`{"type":"thread.started","thread_id":"cx-drop"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"Turn 1 no tools."}}`,
			`{"type":"turn.completed","usage":{"input_tokens":13000,"cached_input_tokens":12000,"output_tokens":50}}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"Turn 2 no tools."}}`,
			`{"type":"turn.completed","usage":{"input_tokens":13500,"cached_input_tokens":4000,"output_tokens":40}}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i3","type":"reasoning","text":"Turn 3 reasoning only."}}`,
			`{"type":"turn.completed","usage":{"input_tokens":14000,"cached_input_tokens":0,"output_tokens":30}}`,
		)
		got := codexRead(p)
		if got.LastTurnAggregated || got.Usage.FirstTurnAggregated || got.Usage.LastTurnAggregated {
			t.Fatalf("unexpected aggregation flags on single-call turns: %+v", got)
		}
		if got.Usage.FirstTurnInputTokens != 1000 || got.Usage.FirstTurnCacheReadTokens != 12000 {
			t.Fatalf("FirstTurn = (%d, %d), want (1000, 12000)", got.Usage.FirstTurnInputTokens, got.Usage.FirstTurnCacheReadTokens)
		}
		if got.Usage.LastTurnContextTokens != 14000 {
			t.Fatalf("LastTurnContextTokens = %d, want 14000", got.Usage.LastTurnContextTokens)
		}
		if got.Usage.CacheDropCount != 1 || got.Usage.CacheDropLostTokens != 8000 {
			t.Fatalf("CacheDrop = (%d, %d), want (1, 8000)", got.Usage.CacheDropCount, got.Usage.CacheDropLostTokens)
		}

		// 2. Multi-call turn (with tool items) -> single-call turn is an API-call-count
		// change (e.g. 2 calls x 10k = 20k vs 1 call x 10k = 10k), NOT a cache drop, and
		// single-call turn -> multi-call turn is likewise non-comparable.
		pAggBoundaries := stream(t,
			`{"type":"thread.started","thread_id":"cx-no-drop"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"tool1","type":"command_execution","command":"ls"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":22000,"cached_input_tokens":20000,"output_tokens":100}}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"msg2","type":"agent_message","text":"Done"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":11000,"cached_input_tokens":10000,"output_tokens":50}}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"tool3","type":"mcp_tool_call","server":"srv","tool":"lookup"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":4000,"cached_input_tokens":2000,"output_tokens":40}}`,
		)
		gotNoDrop := codexRead(pAggBoundaries)
		if gotNoDrop.Usage.CacheDropCount != 0 || gotNoDrop.Usage.CacheDropLostTokens != 0 {
			t.Fatalf("aggregate call-count boundaries flagged as cache drop: %+v", gotNoDrop.Usage)
		}
		if !gotNoDrop.Usage.FirstTurnAggregated || !gotNoDrop.Usage.LastTurnAggregated || !gotNoDrop.LastTurnAggregated {
			t.Fatalf("expected FirstTurnAggregated and LastTurnAggregated true: %+v", gotNoDrop)
		}

		// 3. Final turn with web_search sets LastTurnAggregated=true and uses in + cacheWrite for LastTurnContextTokens.
		pAgg := stream(t,
			`{"type":"thread.started","thread_id":"cx-agg"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.updated","item":{"id":"w1","type":"web_search","query":"q"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":31000,"cached_input_tokens":30000,"cache_write_input_tokens":200,"output_tokens":60}}`,
		)
		gotAgg := codexRead(pAgg)
		if !gotAgg.LastTurnAggregated || !gotAgg.Usage.LastTurnAggregated || !gotAgg.Usage.FirstTurnAggregated || gotAgg.Usage.LastTurnContextTokens != 1200 {
			t.Fatalf("gotAgg = (LastTurnAggregated=%v, Usage=%+v), want (true, LastTurnContextTokens=1200)",
				gotAgg.LastTurnAggregated, gotAgg.Usage)
		}
	})
}

func TestClaudeHeadlessReadInit(t *testing.T) {
	hl := harness.HeadlessFor("claude")
	for _, h := range []string{"claude", "codex"} {
		hp := harness.HeadlessFor(h)
		if !hp.Capabilities().InitMCPStatus.Supported() || !hp.Capabilities().InitToolList.Supported() {
			t.Fatalf("%s must declare InitMCPStatus and InitToolList supported", h)
		}
		if got := hp.ReadInit("/no/such/file"); got.Observed || got.FailedMCP() != nil {
			t.Errorf("%s ReadInit = %+v, want zero", h, got)
		}
	}
	for _, h := range []string{"agy"} {
		hp := harness.HeadlessFor(h)
		if hp.Capabilities().InitMCPStatus.Supported() || hp.Capabilities().InitToolList.Supported() {
			t.Errorf("%s unexpectedly claims InitMCPStatus or InitToolList", h)
		}
		if got := hp.ReadInit("/no/such/file"); got.Observed || got.FailedMCP() != nil {
			t.Errorf("%s ReadInit = %+v, want zero", h, got)
		}
	}

	t.Run("all connected", func(t *testing.T) {
		p := stream(t, `{"type":"system","subtype":"init","session_id":"s1","mcp_servers":[{"name":"github","status":"connected"},{"name":"herdr","status":"connected"}]}`)
		got := hl.ReadInit(p)
		if !got.Observed || len(got.MCPServers) != 2 || got.FailedMCP() != nil {
			t.Fatalf("got = %+v, failed = %+v", got, got.FailedMCP())
		}
	})

	t.Run("connected and disabled", func(t *testing.T) {
		p := stream(t, `{"type":"system","subtype":"init","mcp_servers":[{"name":"github","status":"connected"},{"name":"unused","status":"disabled"}]}`)
		got := hl.ReadInit(p)
		if !got.Observed || got.FailedMCP() != nil {
			t.Fatalf("got = %+v, failed = %+v, want nil failed", got, got.FailedMCP())
		}
	})

	t.Run("empty mcp_servers array under strict no-mcp", func(t *testing.T) {
		p := stream(t, `{"type":"system","subtype":"init","mcp_servers":[]}`)
		got := hl.ReadInit(p)
		if !got.Observed || got.FailedMCP() != nil {
			t.Fatalf("got = %+v, failed = %+v", got, got.FailedMCP())
		}
	})

	t.Run("failed needs-auth pending and empty status", func(t *testing.T) {
		p := stream(t, `{"type":"system","subtype":"init","mcp_servers":[{"name":"ok","status":"connected"},{"name":"gh","status":"failed"},{"name":"dis","status":"disabled"},{"name":"herdr","status":"needs-auth"},{"name":"slow","status":"pending"},{"name":"blank","status":""}]}`)
		got := hl.ReadInit(p)
		want := []harness.HeadlessMCPServer{
			{Name: "gh", Status: "failed"},
			{Name: "herdr", Status: "needs-auth"},
			{Name: "slow", Status: "pending"},
			{Name: "blank", Status: ""},
		}
		if !got.Observed || !slices.Equal(got.FailedMCP(), want) {
			t.Fatalf("Observed=%v FailedMCP=%+v, want %+v", got.Observed, got.FailedMCP(), want)
		}
	})

	t.Run("preceded by hooks and non-JSON warnings", func(t *testing.T) {
		p := stream(t,
			"[wrapper] starting container",
			`{"type":"system","subtype":"hook_started","hook_event":"SessionStart"}`,
			`{"type":"system","subtype":"hook_response","hook_event":"SessionStart","exit_code":0}`,
			`{"type":"system","subtype":"init","mcp_servers":[{"name":"my-mcp","status":"failed"}]}`,
			claudeText,
		)
		got := hl.ReadInit(p)
		want := []harness.HeadlessMCPServer{{Name: "my-mcp", Status: "failed"}}
		if !got.Observed || !slices.Equal(got.FailedMCP(), want) {
			t.Fatalf("Observed=%v FailedMCP=%+v, want %+v", got.Observed, got.FailedMCP(), want)
		}
	})

	t.Run("stops immediately when turn starts without init", func(t *testing.T) {
		p := stream(t,
			claudeText,
			`{"type":"system","subtype":"init","mcp_servers":[{"name":"late","status":"failed"}]}`,
		)
		got := hl.ReadInit(p)
		if got.Observed || got.FailedMCP() != nil {
			t.Fatalf("got = %+v, want zero when assistant precedes init", got)
		}
	})

	t.Run("missing empty and partial unterminated JSON line", func(t *testing.T) {
		if got := hl.ReadInit(filepath.Join(t.TempDir(), "missing.stdout")); got.Observed || got.FailedMCP() != nil {
			t.Fatalf("missing file: %+v", got)
		}
		empty := filepath.Join(t.TempDir(), "empty.stdout")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := hl.ReadInit(empty); got.Observed || got.FailedMCP() != nil {
			t.Fatalf("empty file: %+v", got)
		}
		partial := filepath.Join(t.TempDir(), "partial.stdout")
		// No trailing newline: simulates a live CLI mid-write on system/init.
		if err := os.WriteFile(partial, []byte(`{"type":"system","subtype":"init","mcp_servers":[{"name":"x","status":"failed"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := hl.ReadInit(partial); got.Observed || got.FailedMCP() != nil {
			t.Fatalf("partial unterminated line must wait for newline: %+v", got)
		}
	})

	t.Run("huge multi-megabyte file after byte-0 init stays fast and bounded", func(t *testing.T) {
		huge := filepath.Join(t.TempDir(), "huge.stdout")
		var b strings.Builder
		b.WriteString(`{"type":"system","subtype":"init","mcp_servers":[{"name":"db","status":"disconnected"}]}` + "\n")
		bigChunk := strings.Repeat("x", 64<<10)
		for range 16 { // > 1 MiB trailing stream
			b.WriteString(`{"type":"assistant","message":{"content":[{"type":"text","text":"` + bigChunk + `"}]}}` + "\n")
		}
		if err := os.WriteFile(huge, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		got := hl.ReadInit(huge)
		want := []harness.HeadlessMCPServer{{Name: "db", Status: "disconnected"}}
		if !got.Observed || !slices.Equal(got.FailedMCP(), want) {
			t.Fatalf("huge file: Observed=%v FailedMCP=%+v, want %+v", got.Observed, got.FailedMCP(), want)
		}
	})

	t.Run("tools inventory per-server counts snapshot minToolViolations and parity", func(t *testing.T) {
		p := stream(t, `{"type":"system","subtype":"init","mcp_servers":[{"name":"github","status":"connected"},{"name":"empty_srv","status":"connected"},{"name":"srv__v2","status":"connected"},{"name":"off","status":"disabled"}],"tools":["Bash","Read","mcp__github__get_issue","mcp__github__list_prs","mcp__srv__v2__ping"]}`)
		got := hl.ReadInit(p)
		if !got.Observed || !got.ToolsObserved || len(got.Tools) != 5 {
			t.Fatalf("got = %+v", got)
		}
		if got.MCPToolCounts["github"] != 2 || got.MCPToolCounts["empty_srv"] != 0 || got.MCPToolCounts["srv__v2"] != 1 {
			t.Fatalf("MCPToolCounts = %+v", got.MCPToolCounts)
		}
		if _, hasOff := got.MCPToolCounts["off"]; hasOff {
			t.Fatalf("disabled server without tools should not be seeded in MCPToolCounts: %+v", got.MCPToolCounts)
		}
		if viols := got.MinToolViolations(map[string]int{"github": 2, "srv__v2": 1}); len(viols) != 0 {
			t.Fatalf("unexpected MinToolViolations: %+v", viols)
		}
		viols := got.MinToolViolations(map[string]int{"github": 3, "empty_srv": 1, "off": 1, "missing_srv": 1})
		if len(viols) != 4 {
			t.Fatalf("MinToolViolations = %+v, want 4 violations", viols)
		}

		snap := got.Snapshot()
		if diff := got.CompareParity(snap); diff != nil {
			t.Fatalf("CompareParity against own Snapshot() = %+v, want nil", diff)
		}

		// Forked child missing srv__v2 and exposing only 1 github tool:
		childP := stream(t, `{"type":"system","subtype":"init","mcp_servers":[{"name":"github","status":"connected"},{"name":"empty_srv","status":"connected"}],"tools":["Bash","Read","mcp__github__get_issue"]}`)
		childInit := hl.ReadInit(childP)
		diff := childInit.CompareParity(snap)
		if diff == nil || !slices.Equal(diff.MissingServers, []string{"srv__v2"}) || len(diff.ToolCountDiffs) != 2 || !diff.ToolsDigestDiff {
			t.Fatalf("CompareParity diff = %+v", diff)
		}
	})
}

func TestCodexHeadlessReadInitAndAppServerStream(t *testing.T) {
	var _ = (harness.HeadlessReading{} == harness.HeadlessReading{})

	cx := harness.HeadlessFor("codex")
	t.Run("thread.init byte-0 observation and fallback fast exit", func(t *testing.T) {
		p := stream(t,
			`{"type":"thread.started","thread_id":"019b0000-0000-7000-8000-000000000101","model":"gpt-6.3-astra"}`,
			`{"type":"thread.init","thread_id":"019b0000-0000-7000-8000-000000000101","mcp_servers":[{"name":"github","status":"connected"},{"name":"herdr","status":"failed"},{"name":"off","status":"disabled"}],"tools":["mcp__github__get_issue","mcp__github__list_prs"]}`,
			`{"type":"turn.started"}`,
		)
		got := cx.ReadInit(p)
		if !got.Observed || !got.ToolsObserved || got.MCPToolCounts["github"] != 2 {
			t.Fatalf("ReadInit = %+v", got)
		}
		wantFailed := []harness.HeadlessMCPServer{{Name: "herdr", Status: "failed"}}
		if !slices.Equal(got.FailedMCP(), wantFailed) {
			t.Fatalf("FailedMCP = %+v, want %+v", got.FailedMCP(), wantFailed)
		}
		viols := got.MinToolViolations(map[string]int{"github": 2, "herdr": 1})
		if len(viols) != 1 || viols[0].Server != "herdr" || viols[0].Status != "failed" {
			t.Fatalf("MinToolViolations = %+v", viols)
		}

		execStream := stream(t,
			`{"type":"thread.started","thread_id":"019b0000-0000-7000-8000-000000000102"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"ok"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":10}}`,
		)
		if execInit := cx.ReadInit(execStream); execInit.Observed {
			t.Fatalf("fallback codex exec stream unexpectedly observed init: %+v", execInit)
		}
	})

	t.Run("per-call token_usage deduplication cache drops model and enrich short-circuit", func(t *testing.T) {
		tid := "019b0000-0000-7000-8000-000000000103"
		p := stream(t,
			`{"type":"thread.started","thread_id":"`+tid+`","model":"gpt-6.3-astra"}`,
			`{"type":"thread.init","thread_id":"`+tid+`","model":"gpt-6.3-astra","mcp_servers":[],"tools":[]}`,
			`{"type":"turn.started"}`,
			`{"type":"token_usage","last":{"input_tokens":14000,"cached_input_tokens":12000,"output_tokens":80,"reasoning_output_tokens":30,"total_tokens":14080},"total":{"input_tokens":64000,"cached_input_tokens":48000,"output_tokens":500,"reasoning_output_tokens":210,"total_tokens":64500},"model_context_window":272000}`,
			// Consecutive duplicate total frame must be ignored.
			`{"type":"token_usage","last":{"input_tokens":14000,"cached_input_tokens":12000,"output_tokens":80,"reasoning_output_tokens":30,"total_tokens":14080},"total":{"input_tokens":64000,"cached_input_tokens":48000,"output_tokens":500,"reasoning_output_tokens":210,"total_tokens":64500},"model_context_window":272000}`,
			`{"type":"item.completed","item":{"id":"c1","type":"command_execution","command":"ls"}}`,
			// Call 2 drops cached tokens from 12000 -> 4000 (lost 8000 > 5000).
			`{"type":"token_usage","last":{"input_tokens":7000,"cached_input_tokens":4000,"output_tokens":60,"reasoning_output_tokens":20,"total_tokens":7060},"total":{"input_tokens":71000,"cached_input_tokens":52000,"output_tokens":560,"reasoning_output_tokens":230,"total_tokens":71560},"model_context_window":272000}`,
			`{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"done"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":71000,"cached_input_tokens":52000,"output_tokens":560,"reasoning_output_tokens":230,"total_tokens":71560}}`,
		)
		r := cx.ReadStream(p)
		if r.Session != tid || r.End != harness.HeadlessEndTurn || !r.PerCallTurnUsage || r.CumulativeCacheDrops || r.LastTurnAggregated {
			t.Fatalf("ReadStream = %+v", r)
		}
		if r.Usage.Model != "gpt-6.3-astra" || r.Usage.FirstTurnInputTokens != 2000 || r.Usage.FirstTurnCacheReadTokens != 12000 ||
			r.Usage.FirstTurnAggregated || r.Usage.LastTurnContextTokens != 7000 || r.Usage.LastTurnAggregated ||
			r.Usage.CacheDropCount != 1 || r.Usage.CacheDropLostTokens != 8000 {
			t.Fatalf("Usage = %+v", r.Usage)
		}
		// EnrichUsage must short-circuit without setting CumulativeCacheDrops=true even if a rollout exists.
		codexHome := t.TempDir()
		writeCodexRolloutFile(t, codexHome, tid, `{"type":"turn_context","payload":{"model":"other-model"}}`)
		cx.EnrichUsage(func(k string) string {
			if k == "CODEX_HOME" {
				return codexHome
			}
			return ""
		}, tid, &r)
		if r.CumulativeCacheDrops || r.Usage.Model != "gpt-6.3-astra" {
			t.Fatalf("EnrichUsage should short-circuit when PerCallTurnUsage is already true: %+v", r)
		}
	})

	t.Run("mid-turn killed partial usage and rate-limit classification", func(t *testing.T) {
		partial := stream(t,
			`{"type":"thread.started","thread_id":"t-kill","model":"gpt-6.3-astra"}`,
			`{"type":"thread.init","thread_id":"t-kill","model":"gpt-6.3-astra","mcp_servers":[],"tools":[]}`,
			`{"type":"turn.started"}`,
			`{"type":"token_usage","last":{"input_tokens":5000,"cached_input_tokens":4000,"output_tokens":40,"reasoning_output_tokens":10,"total_tokens":5040},"total":{"input_tokens":5000,"cached_input_tokens":4000,"output_tokens":40,"reasoning_output_tokens":10,"total_tokens":5040}}`,
		)
		pr := cx.ReadStream(partial)
		if pr.End != harness.HeadlessEndNone || !pr.PerCallTurnUsage || pr.Usage.InputTokens != 1000 || pr.Usage.CacheReadTokens != 4000 || pr.Usage.OutputTokens != 40 || pr.Usage.UnpricedTurns != 1 {
			t.Fatalf("partial ReadStream = %+v", pr)
		}

		for _, code := range []string{"usageLimitExceeded", "rateLimitExceeded", "http_429"} {
			lim := stream(t,
				`{"type":"thread.started","thread_id":"t-lim"}`,
				`{"type":"turn.failed","error":{"message":"quota reached","code":"`+code+`"}}`,
			)
			lr := cx.ReadStream(lim)
			if lr.End != harness.HeadlessEndLimit || lr.Detail != "quota reached" {
				t.Fatalf("code %s: ReadStream = %+v, want HeadlessEndLimit", code, lr)
			}
			tr := cx.ReadTail(lim)
			if tr.End != harness.HeadlessEndLimit || tr.Detail != "quota reached" {
				t.Fatalf("code %s: ReadTail = %+v, want HeadlessEndLimit", code, tr)
			}
		}
	})
}

func writeCodexRolloutFile(t *testing.T, codexHome, sessionID string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(codexHome, "sessions", "2026", "12", "20")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-12-20T03-00-00-"+sessionID+".jsonl")
	body := ""
	if len(lines) > 0 {
		body = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCodexEnrichUsage(t *testing.T) {
	hl := harness.HeadlessFor("codex")

	t.Run("multi-call parent and multi-call forked child recover exact Call-1 and final context", func(t *testing.T) {
		codexHome := t.TempDir()
		env := func(k string) string {
			if k == "CODEX_HOME" {
				return codexHome
			}
			return ""
		}

		// Parent multi-call stdout (saw command_execution -> FirstTurnAggregated=true, LastTurnAggregated=true).
		parentOut := stream(t,
			`{"type":"thread.started","thread_id":"thread-parent-1"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":54913,"cached_input_tokens":36000,"output_tokens":420,"reasoning_output_tokens":180}}`,
		)
		parentR := hl.ReadStream(parentOut)
		if !parentR.Usage.FirstTurnAggregated || !parentR.LastTurnAggregated || parentR.PerCallTurnUsage {
			t.Fatalf("pre-enrich parent reading = %+v", parentR)
		}

		writeCodexRolloutFile(t, codexHome, "thread-parent-1",
			`{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":null}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":24000,"cached_input_tokens":12000,"output_tokens":200,"reasoning_output_tokens":80,"total_tokens":24200},"last_token_usage":{"input_tokens":24000,"cached_input_tokens":12000,"output_tokens":200,"reasoning_output_tokens":80,"total_tokens":24200}}}}`,
			// Duplicate consecutive total_token_usage (rate-limit header refresh) must be deduplicated.
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":24000,"cached_input_tokens":12000,"output_tokens":200,"reasoning_output_tokens":80,"total_tokens":24200},"last_token_usage":{"input_tokens":24000,"cached_input_tokens":12000,"output_tokens":200,"reasoning_output_tokens":80,"total_tokens":24200}}}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":54913,"cached_input_tokens":36000,"output_tokens":420,"reasoning_output_tokens":180,"total_tokens":55333},"last_token_usage":{"input_tokens":30913,"cached_input_tokens":24000,"output_tokens":220,"reasoning_output_tokens":100,"total_tokens":31133}}}}`,
		)
		hl.EnrichUsage(env, parentR.Session, &parentR)
		if !parentR.PerCallTurnUsage || parentR.LastTurnAggregated || parentR.Usage.FirstTurnAggregated || parentR.Usage.LastTurnAggregated {
			t.Fatalf("enriched parent flags = %+v", parentR)
		}
		if parentR.Usage.FirstTurnInputTokens != 12000 || parentR.Usage.FirstTurnCacheReadTokens != 12000 ||
			parentR.Usage.LastTurnContextTokens != 30913 || parentR.Usage.Model != "gpt-6.2-astra" {
			t.Fatalf("enriched parent usage = %+v", parentR.Usage)
		}

		// Forked child multi-call stdout + rollout: Call 1 input=35909, cached=30720 -> uncached=5189, cacheRead=30720.
		childOut := stream(t,
			`{"type":"thread.started","thread_id":"thread-child-1"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"git status"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":132822,"cached_input_tokens":102720,"output_tokens":750,"reasoning_output_tokens":310}}`,
		)
		childR := hl.ReadStream(childOut)
		writeCodexRolloutFile(t, codexHome, "thread-child-1",
			`{"type":"turn_context","payload":{"model":{"id":"gpt-6.2-astra"}}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":90822,"cached_input_tokens":66720,"output_tokens":570,"reasoning_output_tokens":230,"total_tokens":91392},"last_token_usage":{"input_tokens":35909,"cached_input_tokens":30720,"output_tokens":150,"reasoning_output_tokens":50,"total_tokens":36059}}}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":132822,"cached_input_tokens":102720,"output_tokens":750,"reasoning_output_tokens":310,"total_tokens":133572},"last_token_usage":{"input_tokens":42000,"cached_input_tokens":36000,"output_tokens":180,"reasoning_output_tokens":80,"total_tokens":42180}}}}`,
		)
		hl.EnrichUsage(env, childR.Session, &childR)
		if !childR.PerCallTurnUsage || childR.Usage.FirstTurnAggregated || childR.Usage.LastTurnAggregated {
			t.Fatalf("enriched child flags = %+v", childR)
		}
		if childR.Usage.FirstTurnInputTokens != 5189 || childR.Usage.FirstTurnCacheReadTokens != 30720 ||
			childR.Usage.LastTurnContextTokens != 42000 || childR.Usage.Model != "gpt-6.2-astra" {
			t.Fatalf("enriched child usage = %+v", childR.Usage)
		}
		// Cumulative stdout totals remain intact for baseline subtraction in wf.
		if childR.Usage.InputTokens != 30102 || childR.Usage.CacheReadTokens != 102720 || childR.Usage.OutputTokens != 750 {
			t.Fatalf("enriched child unexpectedly altered cumulative stdout totals: %+v", childR.Usage)
		}
		// HeadlessReading remains ==-comparable.
		copyR := childR
		if copyR != childR {
			t.Fatal("HeadlessReading equality broken")
		}
	})

	t.Run("mid-session cache drops detected across rollout calls without double-counting stdout drops", func(t *testing.T) {
		codexHome := t.TempDir()
		env := func(k string) string {
			if k == "CODEX_HOME" {
				return codexHome
			}
			return ""
		}
		// Multi-turn stdout without tools already recorded 1 drop on stdout (12000 -> 2000 = 10000 lost).
		out := stream(t,
			`{"type":"thread.started","thread_id":"thread-drop-1"}`,
			`{"type":"turn.started"}`,
			`{"type":"turn.completed","usage":{"input_tokens":13000,"cached_input_tokens":12000,"output_tokens":50}}`,
			`{"type":"turn.started"}`,
			`{"type":"turn.completed","usage":{"input_tokens":4000,"cached_input_tokens":2000,"output_tokens":50}}`,
		)
		r := hl.ReadStream(out)
		if r.Usage.CacheDropCount != 1 || r.Usage.CacheDropLostTokens != 10000 {
			t.Fatalf("pre-enrich stdout drops = (%d, %d), want (1, 10000)", r.Usage.CacheDropCount, r.Usage.CacheDropLostTokens)
		}
		r.Usage.Model = "explicit-model"
		writeCodexRolloutFile(t, codexHome, "thread-drop-1",
			`{"type":"turn_context","payload":{"model":"rollout-model"}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":13000,"cached_input_tokens":12000,"output_tokens":50,"total_tokens":13050},"last_token_usage":{"input_tokens":13000,"cached_input_tokens":12000,"output_tokens":50,"total_tokens":13050}}}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":17000,"cached_input_tokens":14000,"output_tokens":100,"total_tokens":17100},"last_token_usage":{"input_tokens":4000,"cached_input_tokens":2000,"output_tokens":50,"total_tokens":4050}}}}`,
		)
		hl.EnrichUsage(env, "thread-drop-1", &r)
		// Drop count must be 1 (10000 lost), NOT double-counted to 2 (20000 lost), and existing Model is preserved.
		if r.Usage.CacheDropCount != 1 || r.Usage.CacheDropLostTokens != 10000 || r.Usage.Model != "explicit-model" {
			t.Fatalf("post-enrich drops/model = (count=%d, lost=%d, model=%q), want (1, 10000, explicit-model)",
				r.Usage.CacheDropCount, r.Usage.CacheDropLostTokens, r.Usage.Model)
		}
	})

	t.Run("graceful fallback on zero usage missing empty info-null unreadable and invalid sessionID", func(t *testing.T) {
		codexHome := t.TempDir()
		env := func(k string) string {
			if k == "CODEX_HOME" {
				return codexHome
			}
			return ""
		}

		// 1. Zero Usage (mid-turn killed child before turn.completed) must stay IsZero() == true.
		writeCodexRolloutFile(t, codexHome, "thread-zero",
			`{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":9000,"cached_input_tokens":8000,"output_tokens":50}}}}`,
		)
		zeroOut := stream(t, `{"type":"thread.started","thread_id":"thread-zero"}`, `{"type":"turn.started"}`)
		zeroR := hl.ReadStream(zeroOut)
		beforeZero := zeroR
		hl.EnrichUsage(env, "thread-zero", &zeroR)
		if zeroR != beforeZero || !zeroR.Usage.IsZero() || zeroR.PerCallTurnUsage {
			t.Fatalf("zero-usage reading was mutated: %+v", zeroR)
		}

		// Base multi-call reading for fallback cases.
		baseOut := stream(t,
			`{"type":"thread.started","thread_id":"thread-fb"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"pwd"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":10000,"cached_input_tokens":8000,"output_tokens":50}}`,
		)
		orig := hl.ReadStream(baseOut)

		// 2. Missing rollout file.
		rMissing := orig
		hl.EnrichUsage(env, "thread-missing", &rMissing)
		if rMissing != orig {
			t.Fatalf("missing rollout mutated reading: %+v", rMissing)
		}

		// 3. Empty rollout file.
		writeCodexRolloutFile(t, codexHome, "thread-empty")
		rEmpty := orig
		hl.EnrichUsage(env, "thread-empty", &rEmpty)
		if rEmpty != orig {
			t.Fatalf("empty rollout mutated reading: %+v", rEmpty)
		}

		// 4. Only info: null events.
		writeCodexRolloutFile(t, codexHome, "thread-null",
			`{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":null}}`,
		)
		rNull := orig
		hl.EnrichUsage(env, "thread-null", &rNull)
		if rNull != orig {
			t.Fatalf("info-null rollout mutated reading: %+v", rNull)
		}

		// 5. Unreadable rollout file (when not running as root).
		if os.Geteuid() != 0 {
			unreadable := writeCodexRolloutFile(t, codexHome, "thread-unreadable",
				`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":9000,"cached_input_tokens":8000,"output_tokens":50}}}}`,
			)
			if err := os.Chmod(unreadable, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
			rUnreadable := orig
			hl.EnrichUsage(env, "thread-unreadable", &rUnreadable)
			if rUnreadable != orig {
				t.Fatalf("unreadable rollout mutated reading: %+v", rUnreadable)
			}
		}

		// 6. Invalid session IDs (glob metacharacters / path traversal) and non-codex harnesses.
		writeCodexRolloutFile(t, codexHome, "thread-glob-target",
			`{"type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":9000,"cached_input_tokens":8000,"output_tokens":50}}}}`,
		)
		for _, badID := range []string{"", ".", "..", "../thread-glob-target", "a/b", `a\b`, "thread-*", "thread-?", "thread-[g]lob-target"} {
			rBad := orig
			hl.EnrichUsage(env, badID, &rBad)
			if rBad != orig {
				t.Fatalf("bad sessionID %q mutated reading: %+v", badID, rBad)
			}
		}
		for _, h := range []string{"claude", "agy"} {
			rOther := orig
			harness.HeadlessFor(h).EnrichUsage(env, "thread-glob-target", &rOther)
			if rOther != orig {
				t.Fatalf("headless %q EnrichUsage mutated reading: %+v", h, rOther)
			}
		}
	})

	t.Run("HOME/.codex fallback and CODEX_HOME override precedence", func(t *testing.T) {
		fakeHome := t.TempDir()
		overrideCodex := t.TempDir()
		// Both rollouts match the completed stdout totals (20000 input, 15000 cached, 40 output)
		// with different 2-call splits so LastTurnContextTokens proves which directory won.
		writeCodexRolloutFile(t, filepath.Join(fakeHome, ".codex"), "thread-home",
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":13000,"cached_input_tokens":10000,"output_tokens":20},"last_token_usage":{"input_tokens":13000,"cached_input_tokens":10000,"output_tokens":20}}}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":20000,"cached_input_tokens":15000,"output_tokens":40},"last_token_usage":{"input_tokens":7000,"cached_input_tokens":5000,"output_tokens":20}}}}`,
		)
		writeCodexRolloutFile(t, overrideCodex, "thread-home",
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":10},"last_token_usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":10}}}}`,
			`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":20000,"cached_input_tokens":15000,"output_tokens":40},"last_token_usage":{"input_tokens":19000,"cached_input_tokens":15000,"output_tokens":30}}}}`,
		)
		out := stream(t,
			`{"type":"thread.started","thread_id":"thread-home"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":20000,"cached_input_tokens":15000,"output_tokens":40}}`,
		)

		// Unset CODEX_HOME falls back to $HOME/.codex.
		rHome := hl.ReadStream(out)
		hl.EnrichUsage(func(k string) string {
			if k == "HOME" {
				return fakeHome
			}
			return ""
		}, "thread-home", &rHome)
		if !rHome.PerCallTurnUsage || rHome.Usage.LastTurnContextTokens != 7000 {
			t.Fatalf("$HOME/.codex fallback failed: %+v", rHome)
		}

		// Explicit CODEX_HOME takes precedence over $HOME/.codex.
		rOverride := hl.ReadStream(out)
		hl.EnrichUsage(func(k string) string {
			switch k {
			case "CODEX_HOME":
				return overrideCodex
			case "HOME":
				return fakeHome
			default:
				return ""
			}
		}, "thread-home", &rOverride)
		if !rOverride.PerCallTurnUsage || rOverride.Usage.LastTurnContextTokens != 19000 {
			t.Fatalf("CODEX_HOME precedence failed: %+v", rOverride)
		}
	})

	t.Run("bounds enrichment to completed stdout usage across lagging ahead forked resumed and multi-turn rollouts", func(t *testing.T) {
		const (
			tc1    = `{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`
			tc2    = `{"type":"turn_context","payload":{"model":"gpt-6.2-future-wrong"}}`
			first  = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":20000,"cached_input_tokens":10000,"output_tokens":100,"reasoning_output_tokens":30},"last_token_usage":{"input_tokens":20000,"cached_input_tokens":10000,"output_tokens":100,"reasoning_output_tokens":30}}}}`
			second = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":50000,"cached_input_tokens":30000,"output_tokens":200,"reasoning_output_tokens":75},"last_token_usage":{"input_tokens":30000,"cached_input_tokens":20000,"output_tokens":100,"reasoning_output_tokens":45}}}}`
			future = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":90000,"cached_input_tokens":31000,"output_tokens":300,"reasoning_output_tokens":110},"last_token_usage":{"input_tokens":40000,"cached_input_tokens":1000,"output_tokens":100,"reasoning_output_tokens":35}}}}`
		)

		// 1. Fresh single-turn lagging vs ahead (note stdout omits reasoning_output_tokens as codex exec --json does,
		// while rollout includes reasoning_output_tokens > 0 and a future turn_context model change).
		for _, tc := range []struct {
			name    string
			records []string
			lagged  bool
		}{
			{name: "lagging rollout retains stdout fallback untouched", records: []string{tc1, first}, lagged: true},
			{name: "diverged rollout retains stdout fallback untouched", records: []string{tc1, `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":50000,"cached_input_tokens":29999,"output_tokens":200},"last_token_usage":{"input_tokens":30000,"cached_input_tokens":19999,"output_tokens":100}}}}`}, lagged: true},
			{name: "rollout ahead of completed stdout bounds to matching call", records: []string{tc1, first, second, tc2, future}, lagged: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				env := func(k string) string {
					if k == "CODEX_HOME" {
						return home
					}
					return ""
				}
				out := stream(t,
					`{"type":"thread.started","thread_id":"thread-boundary"}`,
					`{"type":"turn.started"}`,
					`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}`,
					`{"type":"turn.completed","usage":{"input_tokens":50000,"cached_input_tokens":30000,"output_tokens":200}}`,
				)
				before := hl.ReadStream(out)
				r := before
				writeCodexRolloutFile(t, home, "thread-boundary", tc.records...)
				hl.EnrichUsage(env, r.Session, &r)
				if tc.lagged {
					if r != before {
						t.Fatalf("lagging/diverged rollout mutated reading:\nbefore=%+v\nafter =%+v", before, r)
					}
					return
				}
				if !r.PerCallTurnUsage || r.LastTurnAggregated || r.Usage.FirstTurnAggregated || r.Usage.LastTurnAggregated {
					t.Fatalf("ahead rollout flags = %+v", r)
				}
				if r.Usage.FirstTurnInputTokens != 10000 || r.Usage.FirstTurnCacheReadTokens != 10000 ||
					r.Usage.LastTurnContextTokens != 30000 || r.Usage.CacheDropCount != 0 || r.Usage.CacheDropLostTokens != 0 ||
					r.Usage.Model != "gpt-6.2-astra" {
					t.Fatalf("ahead rollout contaminated completed boundary: %+v", r.Usage)
				}
			})
		}

		// 2. Forked rollout with parent cumulative prefix (parent = 30k input, 20k cached, 40 cw, 150 out):
		// Child Call 1: last=(20k, 10k, 10 cw, 100 out) -> tot=(50k, 30k, 50 cw, 250 out)
		// Child Call 2: last=(30k, 25k,  0 cw, 100 out) -> tot=(80k, 55k, 50 cw, 350 out) [completed stdout!]
		// Child Call 3 (future): last=(45k, 2k, 0 cw, 90 out) -> tot=(125k, 57k, 50 cw, 440 out) [23k drop]
		t.Run("forked rollout with parent prefix lagging and ahead", func(t *testing.T) {
			const (
				fkCall1  = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":50000,"cached_input_tokens":30000,"cache_write_input_tokens":50,"output_tokens":250},"last_token_usage":{"input_tokens":20000,"cached_input_tokens":10000,"cache_write_input_tokens":10,"output_tokens":100}}}}`
				fkCall2  = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80000,"cached_input_tokens":55000,"cache_write_input_tokens":50,"output_tokens":350},"last_token_usage":{"input_tokens":30000,"cached_input_tokens":25000,"cache_write_input_tokens":0,"output_tokens":100}}}}`
				fkFuture = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":125000,"cached_input_tokens":57000,"cache_write_input_tokens":50,"output_tokens":440},"last_token_usage":{"input_tokens":45000,"cached_input_tokens":2000,"cache_write_input_tokens":0,"output_tokens":90}}}}`
			)
			home := t.TempDir()
			env := func(k string) string {
				if k == "CODEX_HOME" {
					return home
				}
				return ""
			}
			fkOut := stream(t,
				`{"type":"thread.started","thread_id":"thread-fk-bound"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"git diff"}}`,
				`{"type":"turn.completed","usage":{"input_tokens":80000,"cached_input_tokens":55000,"cache_write_input_tokens":50,"output_tokens":350}}`,
			)
			before := hl.ReadStream(fkOut)

			// Lagging forked rollout (only fkCall1 flushed).
			writeCodexRolloutFile(t, home, "thread-fk-bound", tc1, fkCall1)
			rLag := before
			hl.EnrichUsage(env, "thread-fk-bound", &rLag)
			if rLag != before {
				t.Fatalf("lagging forked rollout mutated reading: %+v", rLag)
			}

			// Ahead forked rollout (fkCall1, fkCall2, tc2, fkFuture).
			writeCodexRolloutFile(t, home, "thread-fk-bound", tc1, fkCall1, fkCall2, tc2, fkFuture)
			rAhead := before
			hl.EnrichUsage(env, "thread-fk-bound", &rAhead)
			if !rAhead.PerCallTurnUsage || rAhead.Usage.FirstTurnInputTokens != 10000 ||
				rAhead.Usage.FirstTurnCacheReadTokens != 10000 || rAhead.Usage.FirstTurnCacheWriteTokens != 10 ||
				rAhead.Usage.LastTurnContextTokens != 30000 || rAhead.Usage.CacheDropCount != 0 ||
				rAhead.Usage.Model != "gpt-6.2-astra" {
				t.Fatalf("ahead forked rollout boundary mismatch: %+v", rAhead.Usage)
			}
		})

		// 3. Resumed rollout: Launch 1's stdout is enriched after Launch 2 already appended
		// future calls (with a cache drop and a model switch) to the shared rollout file.
		t.Run("resumed rollout enriches Launch 1 stdout without Launch 2 future calls or model", func(t *testing.T) {
			home := t.TempDir()
			env := func(k string) string {
				if k == "CODEX_HOME" {
					return home
				}
				return ""
			}
			writeCodexRolloutFile(t, home, "thread-resumed-shared",
				`{"type":"turn_context","payload":{"model":"gpt-6.2-launch1"}}`,
				first,
				second,
				`{"type":"turn_context","payload":{"model":"gpt-6.2-launch2"}}`,
				future,
			)
			launch1Out := stream(t,
				`{"type":"thread.started","thread_id":"thread-resumed-shared"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}`,
				`{"type":"turn.completed","usage":{"input_tokens":50000,"cached_input_tokens":30000,"output_tokens":200}}`,
			)
			r1 := hl.ReadStream(launch1Out)
			hl.EnrichUsage(env, "thread-resumed-shared", &r1)
			if !r1.PerCallTurnUsage || r1.Usage.LastTurnContextTokens != 30000 ||
				r1.Usage.CacheDropCount != 0 || r1.Usage.Model != "gpt-6.2-launch1" {
				t.Fatalf("Launch 1 reading leaked Launch 2 records: %+v", r1.Usage)
			}

			launch2Out := stream(t,
				`{"type":"thread.started","thread_id":"thread-resumed-shared"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"i2","type":"command_execution","command":"make"}}`,
				`{"type":"turn.completed","usage":{"input_tokens":90000,"cached_input_tokens":31000,"output_tokens":300}}`,
			)
			r2 := hl.ReadStream(launch2Out)
			hl.EnrichUsage(env, "thread-resumed-shared", &r2)
			if !r2.PerCallTurnUsage || r2.Usage.LastTurnContextTokens != 40000 ||
				r2.Usage.CacheDropCount != 1 || r2.Usage.CacheDropLostTokens != 19000 ||
				r2.Usage.Model != "gpt-6.2-launch2" {
				t.Fatalf("Launch 2 reading mismatch: %+v", r2.Usage)
			}
		})

		// 4. Multi-turn stdout (2 completed turns + in-flight 3rd turn on stdout and rollout):
		// Turn 1 completed (20k/10k/100) + Turn 2 completed (30k/20k/100) -> cumulative stdout 50k/30k/200,
		// while Turn 3 is mid-turn on stdout and already wrote `future` (40k/1k/100) to the rollout.
		t.Run("multi-turn stdout with in-flight turn bounds to last completed turn", func(t *testing.T) {
			home := t.TempDir()
			env := func(k string) string {
				if k == "CODEX_HOME" {
					return home
				}
				return ""
			}
			writeCodexRolloutFile(t, home, "thread-multiturn", tc1, first, second, tc2, future)
			mtOut := stream(t,
				`{"type":"thread.started","thread_id":"thread-multiturn"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"ls"}}`,
				`{"type":"turn.completed","usage":{"input_tokens":20000,"cached_input_tokens":10000,"output_tokens":100}}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"i2","type":"command_execution","command":"pwd"}}`,
				`{"type":"turn.completed","usage":{"input_tokens":30000,"cached_input_tokens":20000,"output_tokens":100}}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"i3","type":"command_execution","command":"still-running"}}`,
			)
			rMT := hl.ReadStream(mtOut)
			hl.EnrichUsage(env, "thread-multiturn", &rMT)
			if !rMT.PerCallTurnUsage || rMT.End != harness.HeadlessEndNone ||
				rMT.Usage.LastTurnContextTokens != 30000 || rMT.Usage.CacheDropCount != 0 ||
				rMT.Usage.Model != "gpt-6.2-astra" {
				t.Fatalf("multi-turn mid-turn reading leaked in-flight turn 3: %+v", rMT)
			}
		})
	})
}
