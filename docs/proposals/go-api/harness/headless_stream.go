package harness

import (
	"encoding/json"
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
// turn ended and, for display, where it stopped.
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
}

// claude: `claude -p --output-format stream-json --verbose`. An assistant
// event carries a message's content; a rate_limit_event carries the
// account's limit status; the result event ends the turn with its subtype,
// is_error and, for a failed API call, the HTTP status.
func claudeHeadlessRead(stdout string) HeadlessReading {
	var r HeadlessReading
	var limited bool
	var resets time.Time
	tailLines(stdout, func(line []byte) {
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
			Subtype        string `json:"subtype"`
			IsError        bool   `json:"is_error"`
			TerminalReason string `json:"terminal_reason"`
			APIErrorStatus int    `json:"api_error_status"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "assistant":
			for _, c := range e.Message.Content {
				switch c.Type {
				case "tool_use":
					r.LastTool = oneLineCut(c.Name + " " + string(c.Input))
				case "text":
					if strings.TrimSpace(c.Text) != "" {
						r.LastMessage = oneLineCut(c.Text)
					}
				}
			}
		case "rate_limit_event":
			limited, resets = e.RateLimit.Status == claudeLimitRejected, time.Time{}
			if limited && e.RateLimit.ResetsAt > 0 {
				resets = time.Unix(e.RateLimit.ResetsAt, 0).UTC()
			}
		case "result":
			r.Detail = oneLineCut(strings.TrimSpace(e.Subtype + " " + e.TerminalReason))
			switch {
			case !e.IsError && e.Subtype == claudeResultSuccess:
				r.End = HeadlessEndTurn
			case limited || e.APIErrorStatus == httpTooManyRequests:
				r.End, r.ResetsAt = HeadlessEndLimit, resets
			default:
				r.End = HeadlessEndError
			}
		}
	})
	return r
}

// The words of Claude's stream this reader depends on.
const (
	claudeLimitRejected = "rejected" // rate_limit_info.status of a refused request
	claudeResultSuccess = "success"  // result.subtype of a turn that ended normally
	httpTooManyRequests = 429
)

// codex: `codex exec --json`, the ThreadEvent stream. turn.completed ends a
// turn normally; turn.failed and error carry a message for people, so a
// usage limit is not told apart from any other failure here. An item is an
// agent_message (text), a command_execution (command) or another kind.
func codexHeadlessRead(stdout string) HeadlessReading {
	var r HeadlessReading
	tailLines(stdout, func(line []byte) {
		var e struct {
			Type string `json:"type"`
			Item struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Command string `json:"command"`
				Server  string `json:"server"`
				Tool    string `json:"tool"`
			} `json:"item"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "item.started", "item.completed":
			switch e.Item.Type {
			case "agent_message":
				if strings.TrimSpace(e.Item.Text) != "" {
					r.LastMessage = oneLineCut(e.Item.Text)
				}
			case "command_execution":
				r.LastTool = oneLineCut(e.Item.Command)
			case "mcp_tool_call":
				r.LastTool = oneLineCut(e.Item.Server + " " + e.Item.Tool)
			}
		case "turn.started":
			r.End, r.Detail = HeadlessEndNone, ""
		case "turn.completed":
			r.End, r.Detail = HeadlessEndTurn, ""
		case "turn.failed":
			r.End, r.Detail = HeadlessEndError, oneLineCut(e.Error.Message)
		case "error":
			r.End, r.Detail = HeadlessEndError, oneLineCut(e.Message)
		}
	})
	return r
}
