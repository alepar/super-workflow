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
	claudeMaxTurns  = `{"type":"result","subtype":"error_max_turns","is_error":true,"terminal_reason":"max_turns","api_error_status":null}`
	claudeRefused   = `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error","api_error_status":null}`
	claudeHTTP429   = `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"api_error","api_error_status":429}`
	claudeHTTPError = `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"api_error","api_error_status":500}`
)

func TestClaudeHeadlessRead(t *testing.T) {
	read := harness.HeadlessProfileFor("claude").ReadStream
	resets := time.Unix(1796731200, 0).UTC()
	for name, c := range map[string]struct {
		lines []string
		want  harness.HeadlessReading
	}{
		"a turn that ended normally": {[]string{claudeInit, claudeTool, claudeAllowed, claudeText, claudeSuccess},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, Detail: "success completed", LastTool: `Bash {"command":"go test ./..."}`, LastMessage: "All done."}},
		"killed mid-turn: no final event": {[]string{claudeInit, claudeTool, claudeAllowed},
			harness.HeadlessReading{LastTool: `Bash {"command":"go test ./..."}`, LastMessage: "I will run the tests."}},
		"a failed turn": {[]string{claudeInit, claudeTool, claudeMaxTurns},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "error_max_turns max_turns", LastTool: `Bash {"command":"go test ./..."}`, LastMessage: "I will run the tests."}},
		"refused by the usage limit": {[]string{claudeInit, claudeRejected, claudeRefused},
			harness.HeadlessReading{End: harness.HeadlessEndLimit, Detail: "success api_error", ResetsAt: resets}},
		"a 429 with no limit event": {[]string{claudeInit, claudeHTTP429},
			harness.HeadlessReading{End: harness.HeadlessEndLimit, Detail: "error_during_execution api_error"}},
		"another API error under an allowed limit": {[]string{claudeInit, claudeAllowed, claudeHTTPError},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "error_during_execution api_error"}},
		"a limit that was lifted before the end": {[]string{claudeRejected, claudeAllowed, claudeSuccess},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, Detail: "success completed"}},
		"lines that are not events": {[]string{"warning: something", `{"type":`, claudeSuccess},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, Detail: "success completed"}},
	} {
		if got := read(stream(t, c.lines...)); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
	}
	if got := read(filepath.Join(t.TempDir(), "absent")); got != (harness.HeadlessReading{}) {
		t.Errorf("a missing stream reads as %+v", got)
	}
}

// The codex lines follow the ThreadEvent schema of `codex exec --json`
// (codex-rs exec_events.rs): the event's type, an item with its own type
// and fields beside it, a turn's error message.
func TestCodexHeadlessRead(t *testing.T) {
	read := harness.HeadlessProfileFor("codex").ReadStream
	const (
		started   = `{"type":"thread.started","thread_id":"t"}`
		turn      = `{"type":"turn.started"}`
		cmd       = `{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"bash -lc 'go test ./...'","aggregated_output":"ok","exit_code":0,"status":"completed"}}`
		msg       = `{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"Tests pass.\nDone."}}`
		completed = `{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":4,"output_tokens":2}}`
		failed    = `{"type":"turn.failed","error":{"message":"stream disconnected"}}`
		errEvent  = `{"type":"error","message":"usage limit reached"}`
	)
	for name, c := range map[string]struct {
		lines []string
		want  harness.HeadlessReading
	}{
		"a turn that ended normally": {[]string{started, turn, cmd, msg, completed},
			harness.HeadlessReading{End: harness.HeadlessEndTurn, LastTool: "bash -lc 'go test ./...'", LastMessage: "Tests pass. Done."}},
		"killed mid-turn": {[]string{started, turn, cmd},
			harness.HeadlessReading{LastTool: "bash -lc 'go test ./...'"}},
		"a failed turn": {[]string{started, turn, cmd, failed},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "stream disconnected", LastTool: "bash -lc 'go test ./...'"}},
		// Codex types no limit: its message is for people, and stays one.
		"an error event": {[]string{started, turn, errEvent},
			harness.HeadlessReading{End: harness.HeadlessEndError, Detail: "usage limit reached"}},
	} {
		if got := read(stream(t, c.lines...)); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
	}
}

// A seed launch names the tools a copy's allow list adds, so both send the
// same tools, but for a path that does not exist: it allows nothing,
// whatever kind of child it is a seed for, and its own hook refuses every
// tool call. Its stdin is two user messages.
func TestClaudeSeedLaunchRefusesEveryToolCall(t *testing.T) {
	h := harness.HeadlessFor("claude")
	want := []string{"--allowedTools", "Grep(//wf-seed-none/**)", "Glob(//wf-seed-none/**)"}
	for _, writable := range []bool{false, true} {
		argv := h.HeadlessArgv(harness.HeadlessSpawn{Seed: true, Writable: writable, Session: "s", StateDir: "/state", WF: "/bin/wf", Workspace: "/ws"})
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
	var texts []string
	for _, line := range strings.Split(strings.TrimSpace(harness.HeadlessProfileFor("claude").Fork.SeedPrompt("SHARED")), "\n") {
		var m struct {
			Type    string
			Message struct{ Role, Content string }
		}
		if err := json.Unmarshal([]byte(line), &m); err != nil || m.Type != "user" || m.Message.Role != "user" {
			t.Fatalf("the seed's stdin line %q: %v", line, err)
		}
		texts = append(texts, m.Message.Content)
	}
	if len(texts) != 2 || !strings.HasPrefix(texts[0], "SHARED") || strings.Contains(texts[1], "SHARED") {
		t.Errorf("the seed's two messages: %q", texts)
	}
}

// A real seed's stream of two turns (claude 2.1.335, captured 2026-12-03
// and cut down to the fields a reader may use) is accepted, with a hook of
// the user's own running beside the seed's; without the seed's guard line
// it is not.
func TestClaudeSeedOKReadsARealStream(t *testing.T) {
	const file = "testdata/seed/claude-ready.jsonl"
	ok := harness.HeadlessProfileFor("claude").Fork.SeedOK
	if !ok(file) {
		t.Fatalf("%s is not accepted", file)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		if !strings.Contains(line, "wf-seed-guard") {
			kept = append(kept, line)
		}
	}
	unguarded := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(unguarded, []byte(strings.Join(kept, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(kept) != strings.Count(string(raw), "\n") || ok(unguarded) {
		t.Errorf("a stream without the seed's guard is accepted (%d lines kept)", len(kept))
	}
}
