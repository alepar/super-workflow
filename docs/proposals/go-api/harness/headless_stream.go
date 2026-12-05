package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// HeadlessEnd is how a headless child's CLI says its turn ended, read from
// the CLI's own event stream on stdout (its public output, not a
// transcript). It is evidence for whoever decides the unit's recovery: no
// run transition depends on it.
type HeadlessEnd string

const (
	// HeadlessEndNone: the stream holds no final event. The process was
	// killed, crashed, or is still working.
	HeadlessEndNone HeadlessEnd = ""
	// HeadlessEndTurn: the CLI finished its turn normally. A child that
	// then reported no done or failed chose to stop, or thought it was
	// finished.
	HeadlessEndTurn HeadlessEnd = "turn-ended"
	// HeadlessEndError: the CLI reported that its turn failed.
	HeadlessEndError HeadlessEnd = "error"
	// HeadlessEndLimit: the CLI reported that its account's usage limit
	// refused the turn. A restart before the limit resets ends the same way.
	HeadlessEndLimit HeadlessEnd = "limit"
)

// HeadlessReading is what a headless child's stdout stream says: how its
// turn ended, where it stopped, and the token usage its CLI reported on stdout.
type HeadlessReading struct {
	End HeadlessEnd
	// Detail is the CLI's own word for the end (a result subtype, an error
	// message), on one line. It is shown, never parsed.
	Detail string
	// ResetsAt is when the refusing limit resets, for HeadlessEndLimit when
	// the CLI says; zero otherwise.
	ResetsAt time.Time
	// LastTool and LastMessage are the child's last tool call and last
	// message, each cut to one line; "" for what the stream does not hold.
	LastTool, LastMessage string
	// Tokens is the non-cached token usage reported by the CLI's public stdout
	// event stream (0 when the stream reports none).
	Tokens int
}

// claude: `claude -p --output-format stream-json --verbose`. An assistant
// event carries a message's content; a rate_limit_event carries the
// account's limit status; the result event ends the turn with its subtype,
// is_error, usage and, for a failed API call, the HTTP status.
func claudeHeadlessRead(stdout string) HeadlessReading {
	var r HeadlessReading
	var limited bool
	var resets time.Time
	parse := func(line []byte) {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type  string          `json:"type"`
					Text  string          `json:"text"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
			RateLimit struct {
				Status   string `json:"status"`
				ResetsAt int64  `json:"resetsAt"`
			} `json:"rate_limit_info"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage *struct {
				Input      int `json:"input_tokens"`
				CacheWrite int `json:"cache_creation_input_tokens"`
				Output     int `json:"output_tokens"`
			} `json:"usage"`
			Subtype        string   `json:"subtype"`
			IsError        bool     `json:"is_error"`
			TerminalReason string   `json:"terminal_reason"`
			APIErrorStatus int      `json:"api_error_status"`
			Result         string   `json:"result"`
			Errors         []string `json:"errors"`
			LastToolName   string   `json:"last_tool_name"`
			Description    string   `json:"description"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "assistant":
			for _, c := range e.Message.Content {
				switch c.Type {
				case "tool_use", "server_tool_use":
					r.LastTool = oneLineCut(c.Name + " " + string(c.Input))
				case "text":
					if strings.TrimSpace(c.Text) != "" {
						r.LastMessage = oneLineCut(c.Text)
					}
				}
			}
		case "system":
			if e.Subtype == "task_progress" && strings.TrimSpace(e.LastToolName) != "" {
				r.LastTool = oneLineCut(strings.TrimSpace(e.LastToolName + " " + e.Description))
			}
		case "rate_limit_event":
			limited, resets = e.RateLimit.Status == claudeLimitRejected, time.Time{}
			if limited && e.RateLimit.ResetsAt > 0 {
				resets = time.Unix(e.RateLimit.ResetsAt, 0).UTC()
			}
		case "error":
			r.End = HeadlessEndError
			if e.Error != nil && strings.TrimSpace(e.Error.Message) != "" {
				r.Detail = oneLineCut(e.Error.Message)
			}
		case "result":
			r.Detail = oneLineCut(strings.TrimSpace(e.Subtype + " " + e.TerminalReason))
			if r.Detail == "" && len(e.Errors) > 0 {
				r.Detail = oneLineCut(e.Errors[0])
			}
			if r.LastMessage == "" && strings.TrimSpace(e.Result) != "" {
				r.LastMessage = oneLineCut(e.Result)
			}
			if e.Usage != nil {
				if n := e.Usage.Input + e.Usage.CacheWrite + e.Usage.Output; n > 0 {
					r.Tokens += n
				}
			}
			switch {
			case !e.IsError && e.Subtype == claudeResultSuccess:
				r.End = HeadlessEndTurn
			case limited || e.APIErrorStatus == httpTooManyRequests:
				r.End, r.ResetsAt = HeadlessEndLimit, resets
			default:
				r.End = HeadlessEndError
			}
		}
	}
	if ok, truncated := tailLinesWindow(stdout, parse); ok && truncated && (r.LastTool == "" || r.LastMessage == "" || (r.End != HeadlessEndNone && r.Tokens == 0)) {
		r, limited, resets = HeadlessReading{}, false, time.Time{}
		eachLine(stdout, parse)
	}
	return r
}

// The words of Claude's stream this reader depends on.
const (
	claudeLimitRejected = "rejected" // rate_limit_info.status of a refused request
	claudeResultSuccess = "success"  // result.subtype of a turn that ended normally
	httpTooManyRequests = 429
)

// codex: `codex exec --json`, the ThreadEvent stream. turn.completed ends a
// turn normally and reports its token usage; turn.failed and error carry a
// message for people, so a usage limit is not told apart from any other
// failure here. An item is an agent_message, reasoning, command_execution,
// mcp_tool_call, file_change, web_search, error, or another kind.
func codexHeadlessRead(stdout string) HeadlessReading {
	var r HeadlessReading
	parse := func(line []byte) {
		var e struct {
			Type string `json:"type"`
			Item struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Command string `json:"command"`
				Server  string `json:"server"`
				Tool    string `json:"tool"`
				Query   string `json:"query"`
				Message string `json:"message"`
				Changes []struct {
					Path string `json:"path"`
					Kind string `json:"kind"`
				} `json:"changes"`
			} `json:"item"`
			Usage *struct {
				Input  int `json:"input_tokens"`
				Cached int `json:"cached_input_tokens"`
				Output int `json:"output_tokens"`
			} `json:"usage"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "item.started", "item.updated", "item.completed":
			switch e.Item.Type {
			case "agent_message", "reasoning":
				if strings.TrimSpace(e.Item.Text) != "" {
					r.LastMessage = oneLineCut(e.Item.Text)
				}
			case "command_execution":
				if strings.TrimSpace(e.Item.Command) != "" {
					r.LastTool = oneLineCut(e.Item.Command)
				}
			case "mcp_tool_call":
				if s := strings.TrimSpace(e.Item.Server + " " + e.Item.Tool); s != "" {
					r.LastTool = oneLineCut(s)
				}
			case "file_change":
				if len(e.Item.Changes) > 0 {
					var b strings.Builder
					b.WriteString("file_change")
					for _, ch := range e.Item.Changes {
						if ch.Kind != "" {
							b.WriteByte(' ')
							b.WriteString(ch.Kind)
						}
						if ch.Path != "" {
							b.WriteByte(' ')
							b.WriteString(ch.Path)
						}
					}
					r.LastTool = oneLineCut(b.String())
				}
			case "web_search":
				if strings.TrimSpace(e.Item.Query) != "" {
					r.LastTool = oneLineCut("web_search " + e.Item.Query)
				}
			case "error":
				if strings.TrimSpace(e.Item.Message) != "" {
					r.LastMessage = oneLineCut(e.Item.Message)
				}
			}
		case "turn.started":
			r.End, r.Detail = HeadlessEndNone, ""
		case "turn.completed":
			r.End, r.Detail = HeadlessEndTurn, ""
			if e.Usage != nil {
				in := e.Usage.Input - e.Usage.Cached
				if in < 0 {
					in = 0
				}
				if n := in + e.Usage.Output; n > 0 {
					r.Tokens += n
				}
			}
		case "turn.failed":
			r.End, r.Detail = HeadlessEndError, oneLineCut(e.Error.Message)
		case "error":
			r.End, r.Detail = HeadlessEndError, oneLineCut(e.Message)
		}
	}
	if ok, truncated := tailLinesWindow(stdout, parse); ok && truncated && (r.LastTool == "" || r.LastMessage == "" || r.End != HeadlessEndNone || r.Tokens > 0) {
		r = HeadlessReading{}
		eachLine(stdout, parse)
	}
	return r
}

// claudeSeedClose ends a seed session's first turn: the model has the
// shared text and does nothing with it yet.
const claudeSeedClose = "\nThe text above is shared context for a task that follows in a later message. Do nothing with it yet and call no tools: reply with exactly `READY` and nothing else.\n"

// claudeSeedAgain is the seed's second turn. A copy does not read the
// first turn of its seed from cache as the seed sent it (the CLI sends a
// session's opening message differently when it replays it), but it does
// read what the second turn's request cached: the opening message as
// replayed, shared text included.
const claudeSeedAgain = "Reply with exactly `READY` once more and nothing else. Call no tools."

// claudeSeedPrompt is the seed's stdin: its two turns as the user messages
// of the CLI's stream-json input, one a line.
//
// #shared is sent in the first user turn rather than via
// --append-system-prompt-file because Claude's --resume <seed> --fork-session
// forks the persisted conversation transcript (user/assistant turns), not
// per-invocation CLI flags. Placing #shared in the first turn ensures every
// forked copy inherits it from the session transcript and reads the cached
// prefix through the replayed first turn without passing a system-prompt file.
func claudeSeedPrompt(shared string) string {
	var b strings.Builder
	for _, text := range []string{shared + claudeSeedClose, claudeSeedAgain} {
		var m struct {
			Type    string `json:"type"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		m.Type, m.Message.Role, m.Message.Content = "user", "user", text
		line, _ := json.Marshal(m) // strings only: cannot fail
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// claudeSeedNowhere scopes the seed's allow rules to a path nothing has.
const claudeSeedNowhere = "//wf-seed-none/**"

// claudeSeedGuard is what the seed's own session-start hook writes to its
// stderr: seen in the stream, it shows the seed's settings' hooks ran.
const claudeSeedGuard = "wf-seed-guard"

// claudeSeedSettings is the seed launch's own settings: a hook that
// refuses every tool call before it runs (a PreToolUse command that exits
// 2 blocks the call), and one at session start that only marks the stream.
const claudeSeedSettings = `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"exit 2"}]}],` +
	`"SessionStart":[{"hooks":[{"type":"command","command":"echo ` + claudeSeedGuard + ` >&2"}]}]}}`

// claudeSeedOK: every line of the stream is an event; the session says it
// ran in the mode that denies what is not allowed, and that the seed's own
// session-start hook ran, so its tool-refusing hook was in force; no event
// is a tool call or its result; and there are exactly two result events,
// one for each message it was sent, each a success after one turn.
func claudeSeedOK(stdout string) bool {
	file, err := os.Open(stdout)
	if err != nil {
		return false
	}
	defer file.Close()
	r := bufio.NewReader(file)
	results, denies, guarded := 0, false, false
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			// What follows the last newline is an event cut short.
			return results == 2 && guarded && len(bytes.TrimSpace(line)) == 0
		}
		if err != nil {
			return false // not wholly read
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
			Subtype        string `json:"subtype"`
			IsError        bool   `json:"is_error"`
			NumTurns       int    `json:"num_turns"`
			PermissionMode string `json:"permissionMode"`
			HookEvent      string `json:"hook_event"`
			Stderr         string `json:"stderr"`
			ExitCode       *int   `json:"exit_code"`
		}
		if json.Unmarshal(line, &e) != nil {
			return false
		}
		for _, c := range e.Message.Content {
			if c.Type == "tool_use" || c.Type == "tool_result" {
				return false
			}
		}
		switch {
		case e.Type == "system" && e.Subtype == "init":
			if e.PermissionMode != "dontAsk" {
				return false
			}
			denies = true
		case e.Type == "system" && e.Subtype == "hook_response" && e.HookEvent == "SessionStart":
			if strings.TrimSpace(e.Stderr) == claudeSeedGuard && e.ExitCode != nil && *e.ExitCode == 0 && results == 0 {
				guarded = true
			}
		case e.Type == "result":
			// Each turn names its mode before it ends.
			if !denies || !guarded || e.Subtype != "success" || e.IsError || e.NumTurns != 1 {
				return false
			}
			results, denies = results+1, false
		}
	}
}
