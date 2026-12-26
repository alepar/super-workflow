package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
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
	// Usage is the structured token and reported cost reading extracted from
	// the CLI's stdout event stream (zero when the stream reports none).
	Usage Usage
	// Session is the session or thread identifier reported by the CLI's
	// byte-0 initialization event ("" when absent or outside a tail read).
	Session string
	// CumulativeCost reports whether Usage.CostUSD came from a cumulative
	// session total (Claude's result.total_cost_usd when
	// model_usage_since_last_result is absent) that includes parent lineage
	// cost on forked sessions.
	CumulativeCost bool
	// ResponseStarted reports whether the stdout stream contains any event
	// emitted by the model or API after prompt ingestion (e.g. an assistant
	// message, thinking/tool step, or terminal result/error), indicating that
	// any prompt cache write for the turn has been committed.
	ResponseStarted bool
	// LastTurnAggregated is true when Usage.LastTurnContextTokens was derived
	// from a multi-call turn summary (Codex turn.completed with tool items),
	// where cumulative fork subtraction adds delta uncached input onto parent
	// LastTurnContextTokens rather than subtracting parent cached tokens.
	LastTurnAggregated bool
	// PerCallTurnUsage is true when Usage's per-turn cache telemetry
	// (FirstTurn*, LastTurnContextTokens, CacheDrop*) was populated from exact
	// per-API-call records (for example Codex rollout info.last_token_usage)
	// rather than cumulative session counters from stdout, so cumulative fork
	// and resume normalization must not subtract parent/prior lineage totals
	// from FirstTurn* or LastTurnContextTokens.
	PerCallTurnUsage bool
	// CumulativeCacheDrops reports whether Usage.CacheDropCount and
	// Usage.CacheDropLostTokens come from a full multi-launch session rollout
	// scan (codexEnrichUsage on a resumed session) rather than the current
	// launch's stdout stream alone, so resume normalization subtracts the prior
	// launch's baseline cache drops iff CumulativeCacheDrops is true.
	CumulativeCacheDrops bool
}

// HasResponse reports whether the stream shows the model has begun responding
// or ended its turn. Falls back to LastTool/LastMessage/End for custom
// Headless readers that do not set ResponseStarted explicitly.
func (r HeadlessReading) HasResponse() bool {
	return r.ResponseStarted || r.LastTool != "" || r.LastMessage != "" || r.End != HeadlessEndNone
}

// HeadlessMCPServer is one MCP server's initialization status as reported by a
// headless CLI's byte-0 init event (for example Claude's system/init
// mcp_servers array).
type HeadlessMCPServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// HeadlessInit is the initialization health reading parsed from the head of a
// headless child's stdout stream.
type HeadlessInit struct {
	// Observed is true once the CLI's init event has been parsed from stdout.
	Observed bool
	// MCPServers are the MCP servers reported in the init event, in stream order.
	MCPServers []HeadlessMCPServer
	// ToolsObserved is true when the init event carried a non-null tools array (even if empty).
	ToolsObserved bool
	// Tools are the tool names reported in the init event, in stream order.
	Tools []string
	// MCPToolCounts maps each MCP server name to its observed tool count (nil when !ToolsObserved).
	MCPToolCounts map[string]int
}

// InitSnapshot is the compact, journal-safe summary of a HeadlessInit reading
// persisted for fork and resume MCP/tool parity checks.
type InitSnapshot struct {
	Observed      bool           `json:"observed,omitempty"`
	ConnectedMCP  []string       `json:"connectedMCP,omitempty"`
	ToolsObserved bool           `json:"toolsObserved,omitempty"`
	ToolCount     int            `json:"toolCount,omitempty"`
	ToolsDigest   string         `json:"toolsDigest,omitempty"`
	MCPToolCounts map[string]int `json:"mcpToolCounts,omitempty"`
}

// MCPToolCountViolation describes one server that failed a minimum MCP tool count requirement.
type MCPToolCountViolation struct {
	Server   string `json:"server"`
	WantMin  int    `json:"wantMin"`
	GotCount int    `json:"gotCount"`
	Status   string `json:"status,omitempty"`
}

// MCPCountDiff records a per-server tool count discrepancy between an upstream
// (fork parent or prior resume launch) and a child launch.
type MCPCountDiff struct {
	Server      string `json:"server"`
	ParentCount int    `json:"parentCount"`
	ChildCount  int    `json:"childCount"`
}

// ForkMCPParityDiff summarizes any MCP server or tool inventory discrepancy
// between an expected upstream InitSnapshot and an observed child HeadlessInit.
type ForkMCPParityDiff struct {
	MissingServers  []string       `json:"missingServers,omitempty"`
	ExtraServers    []string       `json:"extraServers,omitempty"`
	ToolCountDiffs  []MCPCountDiff `json:"toolCountDiffs,omitempty"`
	ToolsDigestDiff bool           `json:"toolsDigestDiff,omitempty"`
	ParentToolCount int            `json:"parentToolCount,omitempty"`
	ChildToolCount  int            `json:"childToolCount,omitempty"`
}

// FailedMCP returns the servers whose status is neither "connected" nor
// "disabled". Returns nil when all servers connected, were disabled, or none
// were reported.
func (hi HeadlessInit) FailedMCP() []HeadlessMCPServer {
	var failed []HeadlessMCPServer
	for _, s := range hi.MCPServers {
		if s.Name == "" {
			continue
		}
		if s.Status != claudeMCPConnected && s.Status != claudeMCPDisabled {
			failed = append(failed, s)
		}
	}
	return failed
}

// Snapshot builds a canonical, compact InitSnapshot from hi. Empty slices and
// maps remain nil so JSON round-tripping preserves equality.
func (hi HeadlessInit) Snapshot() InitSnapshot {
	if !hi.Observed {
		return InitSnapshot{}
	}
	var connected []string
	for _, s := range hi.MCPServers {
		if s.Name != "" && s.Status == claudeMCPConnected {
			connected = append(connected, s.Name)
		}
	}
	if len(connected) > 0 {
		slices.Sort(connected)
		connected = slices.Compact(connected)
	}
	snap := InitSnapshot{
		Observed:     true,
		ConnectedMCP: connected,
	}
	if !hi.ToolsObserved {
		return snap
	}
	var sortedTools []string
	for _, t := range hi.Tools {
		if t != "" {
			sortedTools = append(sortedTools, t)
		}
	}
	slices.Sort(sortedTools)
	sortedTools = slices.Compact(sortedTools)
	h := sha256.New()
	for i, t := range sortedTools {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(t))
	}
	var counts map[string]int
	if len(hi.MCPToolCounts) > 0 {
		counts = make(map[string]int, len(hi.MCPToolCounts))
		for k, v := range hi.MCPToolCounts {
			if k != "" {
				counts[k] = v
			}
		}
		if len(counts) == 0 {
			counts = nil
		}
	}
	snap.ToolsObserved = true
	snap.ToolCount = len(sortedTools)
	snap.ToolsDigest = hex.EncodeToString(h.Sum(nil))
	snap.MCPToolCounts = counts
	return snap
}

// MinToolViolations checks every positive entry in minTools in sorted server
// order, reporting missing or non-connected servers, unobserved tool lists, or
// tool counts below the required minimum.
func (hi HeadlessInit) MinToolViolations(minTools map[string]int) []MCPToolCountViolation {
	if len(minTools) == 0 {
		return nil
	}
	var servers []string
	for srv, want := range minTools {
		if srv != "" && want > 0 {
			servers = append(servers, srv)
		}
	}
	if len(servers) == 0 {
		return nil
	}
	slices.Sort(servers)
	statusByServer := make(map[string]string, len(hi.MCPServers))
	for _, s := range hi.MCPServers {
		if s.Name != "" {
			statusByServer[s.Name] = s.Status
		}
	}
	var out []MCPToolCountViolation
	for _, srv := range servers {
		want := minTools[srv]
		status, present := statusByServer[srv]
		got := hi.MCPToolCounts[srv]
		switch {
		case !present:
			out = append(out, MCPToolCountViolation{Server: srv, WantMin: want, GotCount: got, Status: "missing"})
		case status != claudeMCPConnected:
			st := status
			if st == "" {
				st = "unknown"
			}
			out = append(out, MCPToolCountViolation{Server: srv, WantMin: want, GotCount: got, Status: st})
		case !hi.ToolsObserved:
			out = append(out, MCPToolCountViolation{Server: srv, WantMin: want, GotCount: 0, Status: "tools-unobserved"})
		case got < want:
			out = append(out, MCPToolCountViolation{Server: srv, WantMin: want, GotCount: got, Status: status})
		}
	}
	return out
}

// CompareParity compares hi against expected, checking connected MCP servers,
// per-server MCP tool counts, and full tool-digest parity. Returns nil when
// both sides match (or either side was not observed).
func (hi HeadlessInit) CompareParity(expected InitSnapshot) *ForkMCPParityDiff {
	return hi.CompareParityWith(expected, true)
}

// CompareParityWith compares hi against expected. When checkBuiltinTools is
// false (for example on a cross-model fork or bridge whose target model may
// expose different built-in tools), connected MCP servers and per-server MCP
// tool counts are still checked while built-in ToolsDigest differences are
// ignored.
func (hi HeadlessInit) CompareParityWith(expected InitSnapshot, checkBuiltinTools bool) *ForkMCPParityDiff {
	if !hi.Observed || !expected.Observed {
		return nil
	}
	actual := hi.Snapshot()
	var diff ForkMCPParityDiff
	for _, srv := range expected.ConnectedMCP {
		if !slices.Contains(actual.ConnectedMCP, srv) {
			diff.MissingServers = append(diff.MissingServers, srv)
		}
	}
	for _, srv := range actual.ConnectedMCP {
		if !slices.Contains(expected.ConnectedMCP, srv) {
			diff.ExtraServers = append(diff.ExtraServers, srv)
		}
	}
	if expected.ToolsObserved {
		if actual.ToolsObserved {
			var allServers []string
			for srv := range expected.MCPToolCounts {
				allServers = append(allServers, srv)
			}
			for srv := range actual.MCPToolCounts {
				if !slices.Contains(allServers, srv) {
					allServers = append(allServers, srv)
				}
			}
			slices.Sort(allServers)
			for _, srv := range allServers {
				pCnt := expected.MCPToolCounts[srv]
				cCnt := actual.MCPToolCounts[srv]
				if pCnt != cCnt {
					diff.ToolCountDiffs = append(diff.ToolCountDiffs, MCPCountDiff{
						Server:      srv,
						ParentCount: pCnt,
						ChildCount:  cCnt,
					})
				}
			}
			if checkBuiltinTools && expected.ToolsDigest != actual.ToolsDigest {
				diff.ToolsDigestDiff = true
				diff.ParentToolCount = expected.ToolCount
				diff.ChildToolCount = actual.ToolCount
			}
		} else {
			var servers []string
			for srv, pCnt := range expected.MCPToolCounts {
				if pCnt > 0 {
					servers = append(servers, srv)
				}
			}
			slices.Sort(servers)
			for _, srv := range servers {
				diff.ToolCountDiffs = append(diff.ToolCountDiffs, MCPCountDiff{
					Server:      srv,
					ParentCount: expected.MCPToolCounts[srv],
					ChildCount:  0,
				})
			}
			if checkBuiltinTools && expected.ToolsDigest != "" {
				diff.ToolsDigestDiff = true
				diff.ParentToolCount = expected.ToolCount
				diff.ChildToolCount = 0
			}
		}
	}
	if len(diff.MissingServers) == 0 && len(diff.ExtraServers) == 0 && len(diff.ToolCountDiffs) == 0 && !diff.ToolsDigestDiff {
		return nil
	}
	return &diff
}

const (
	claudeMCPConnected       = "connected"
	claudeMCPDisabled        = "disabled"
	headlessInitMaxLineBytes = 32 << 20
	claudeInitScanLines      = 200
)

func parseHeadlessInitEvent(rawServers []HeadlessMCPServer, rawTools json.RawMessage) HeadlessInit {
	var servers []HeadlessMCPServer
	var knownNames []string
	for _, s := range rawServers {
		name := strings.TrimSpace(s.Name)
		status := strings.TrimSpace(s.Status)
		if name == "" {
			continue
		}
		servers = append(servers, HeadlessMCPServer{Name: name, Status: status})
		knownNames = append(knownNames, name)
	}
	hi := HeadlessInit{Observed: true, MCPServers: servers}
	trimmedTools := bytes.TrimSpace(rawTools)
	if len(trimmedTools) > 0 && !bytes.Equal(trimmedTools, []byte("null")) {
		var rawList []string
		if json.Unmarshal(trimmedTools, &rawList) == nil {
			hi.ToolsObserved = true
			counts := make(map[string]int)
			for _, s := range servers {
				if s.Status == claudeMCPConnected {
					counts[s.Name] = 0
				}
			}
			for _, rawTool := range rawList {
				t := strings.TrimSpace(rawTool)
				if t == "" {
					continue
				}
				hi.Tools = append(hi.Tools, t)
				if srv, toolName, ok := form.ParseMCPToolServer(t, knownNames); ok && toolName != "*" {
					counts[srv]++
				}
			}
			if len(counts) > 0 {
				hi.MCPToolCounts = counts
			}
		}
	}
	return hi
}

// claudeHeadlessReadInit performs a bounded O(1) head scan of Claude's
// stream-json stdout for the byte-0 system/init event, its mcp_servers status
// list, and its observed tools inventory, stopping immediately once
// system/init or the first turn/result event is observed.
func claudeHeadlessReadInit(stdout string) HeadlessInit {
	if stdout == "" {
		return HeadlessInit{}
	}
	file, err := os.Open(stdout)
	if err != nil {
		return HeadlessInit{}
	}
	defer file.Close()
	r := bufio.NewReaderSize(io.LimitReader(file, headlessInitMaxLineBytes), 64<<10)
	for lines := 0; lines < claudeInitScanLines; {
		line, err := readBoundedJSONRPCLine(r, headlessInitMaxLineBytes)
		if err != nil {
			// Wait for a complete newline-terminated JSONL event line.
			return HeadlessInit{}
		}
		lines++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var e struct {
			Type       string              `json:"type"`
			Subtype    string              `json:"subtype"`
			MCPServers []HeadlessMCPServer `json:"mcp_servers"`
			RawTools   json.RawMessage     `json:"tools"`
		}
		if json.Unmarshal(trimmed, &e) != nil {
			continue
		}
		switch e.Type {
		case "system":
			if e.Subtype != "init" {
				continue
			}
			return parseHeadlessInitEvent(e.MCPServers, e.RawTools)
		case "assistant", "stream_event", "result", "error":
			return HeadlessInit{}
		}
	}
	return HeadlessInit{}
}

// codexHeadlessReadInit performs a bounded O(1) head scan of Codex's JSONL
// stdout for the byte-0 thread.init event emitted by the app-server driver,
// stopping immediately once thread.init or the first turn/item/result/error
// event is observed (fast O(1) exit on fallback codex exec --json streams).
func codexHeadlessReadInit(stdout string) HeadlessInit {
	if stdout == "" {
		return HeadlessInit{}
	}
	file, err := os.Open(stdout)
	if err != nil {
		return HeadlessInit{}
	}
	defer file.Close()
	r := bufio.NewReaderSize(io.LimitReader(file, headlessInitMaxLineBytes), 64<<10)
	for lines := 0; lines < claudeInitScanLines; {
		line, err := readBoundedJSONRPCLine(r, headlessInitMaxLineBytes)
		if err != nil {
			return HeadlessInit{}
		}
		lines++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue
		}
		var e struct {
			Type       string              `json:"type"`
			MCPServers []HeadlessMCPServer `json:"mcp_servers"`
			RawTools   json.RawMessage     `json:"tools"`
		}
		if json.Unmarshal(trimmed, &e) != nil {
			continue
		}
		switch e.Type {
		case "thread.init":
			return parseHeadlessInitEvent(e.MCPServers, e.RawTools)
		case "turn.started", "item.started", "item.updated", "item.completed", "turn.completed", "turn.failed", "error":
			return HeadlessInit{}
		}
	}
	return HeadlessInit{}
}

const cacheDropThreshold int64 = 5000

type turnCacheSample struct {
	input      int64 // uncached input tokens
	cacheRead  int64
	cacheWrite int64
	aggregated bool // multi-call turn summary (e.g. Codex turn with tool items)
}

func applyTurnCacheTelemetry(u *Usage, turns []turnCacheSample) {
	var valid []turnCacheSample
	for _, t := range turns {
		if t.input+t.cacheRead+t.cacheWrite > 0 {
			valid = append(valid, t)
		}
	}
	if len(valid) == 0 {
		return
	}
	u.FirstTurnInputTokens = valid[0].input
	u.FirstTurnCacheReadTokens = valid[0].cacheRead
	u.FirstTurnCacheWriteTokens = valid[0].cacheWrite
	u.FirstTurnAggregated = valid[0].aggregated
	last := valid[len(valid)-1]
	u.LastTurnAggregated = last.aggregated
	if last.aggregated {
		u.LastTurnContextTokens = last.input + last.cacheWrite
	} else {
		u.LastTurnContextTokens = last.input + last.cacheRead + last.cacheWrite
	}
	for i := 1; i < len(valid); i++ {
		if valid[i-1].aggregated || valid[i].aggregated {
			continue
		}
		prevCached := valid[i-1].cacheRead + valid[i-1].cacheWrite
		if drop := prevCached - valid[i].cacheRead; drop > cacheDropThreshold {
			u.CacheDropCount++
			u.CacheDropLostTokens += drop
		}
	}
}

func decodeClaudeSinceLastCost(raw json.RawMessage) (present bool, usd float64, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return false, 0, false
	}
	var byModel map[string]struct {
		CostUSD *float64 `json:"costUSD"`
	}
	if json.Unmarshal(trimmed, &byModel) != nil {
		return true, 0, false
	}
	ok = true
	for _, entry := range byModel {
		c := entry.CostUSD
		if c == nil || math.IsNaN(*c) || math.IsInf(*c, 0) || *c < 0 {
			ok = false
			continue
		}
		usd += *c
	}
	return true, usd, ok
}

type claudeHeadlessContent struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type claudeHeadlessTailFields struct {
	Type      string `json:"type"`
	RateLimit struct {
		Status   string `json:"status"`
		ResetsAt int64  `json:"resetsAt"`
	} `json:"rate_limit_info"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Subtype        string   `json:"subtype"`
	IsError        bool     `json:"is_error"`
	TerminalReason string   `json:"terminal_reason"`
	APIErrorStatus int      `json:"api_error_status"`
	Result         string   `json:"result"`
	Errors         []string `json:"errors"`
	LastToolName   string   `json:"last_tool_name"`
	Description    string   `json:"description"`
}

func applyClaudeHeadlessContent(r *HeadlessReading, content []claudeHeadlessContent) {
	for _, c := range content {
		switch c.Type {
		case "tool_use", "server_tool_use":
			r.LastTool = oneLineCut(c.Name + " " + string(c.Input))
		case "text":
			if strings.TrimSpace(c.Text) != "" {
				r.LastMessage = oneLineCut(c.Text)
			}
		}
	}
}

func applyClaudeHeadlessTail(r *HeadlessReading, limited *bool, resets *time.Time, e *claudeHeadlessTailFields) {
	switch e.Type {
	case "stream_event":
		r.ResponseStarted = true
	case "system":
		if e.Subtype == "task_progress" && strings.TrimSpace(e.LastToolName) != "" {
			r.LastTool = oneLineCut(strings.TrimSpace(e.LastToolName + " " + e.Description))
		}
	case "rate_limit_event":
		*limited, *resets = e.RateLimit.Status == claudeLimitRejected, time.Time{}
		if *limited && e.RateLimit.ResetsAt > 0 {
			*resets = time.Unix(e.RateLimit.ResetsAt, 0).UTC()
		}
	case "error":
		r.ResponseStarted = true
		r.End = HeadlessEndError
		if e.Error != nil && strings.TrimSpace(e.Error.Message) != "" {
			r.Detail = oneLineCut(e.Error.Message)
		}
	case "result":
		r.ResponseStarted = true
		r.Detail = oneLineCut(strings.TrimSpace(e.Subtype + " " + e.TerminalReason))
		if r.Detail == "" && len(e.Errors) > 0 {
			r.Detail = oneLineCut(e.Errors[0])
		}
		if r.LastMessage == "" && strings.TrimSpace(e.Result) != "" {
			r.LastMessage = oneLineCut(e.Result)
		}
		switch {
		case !e.IsError && e.Subtype == claudeResultSuccess:
			r.End = HeadlessEndTurn
		case *limited || e.APIErrorStatus == httpTooManyRequests:
			r.End, r.ResetsAt = HeadlessEndLimit, *resets
		default:
			r.End = HeadlessEndError
		}
	}
}

// claudeHeadlessReadTail reads the last tailWindow bytes of Claude's
// stream-json stdout for status and tail views (End, Detail, ResetsAt,
// LastTool, LastMessage), falling back to a full tail-only scan when a
// truncated window leaves LastTool empty (for example after a >256 KiB
// tool_result or result line), and leaving Tokens and Usage zero.
func claudeHeadlessReadTail(stdout string) HeadlessReading {
	var r HeadlessReading
	var limited bool
	var resets time.Time
	parse := func(line []byte) {
		var e struct {
			claudeHeadlessTailFields
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		if e.Type == "assistant" {
			r.ResponseStarted = true
			var msg struct {
				Content []claudeHeadlessContent `json:"content"`
			}
			if len(e.Message) > 0 && json.Unmarshal(e.Message, &msg) == nil {
				applyClaudeHeadlessContent(&r, msg.Content)
			}
			return
		}
		applyClaudeHeadlessTail(&r, &limited, &resets, &e.claudeHeadlessTailFields)
	}
	ok, truncated := tailLinesWindow(stdout, parse)
	if !ok {
		return HeadlessReading{}
	}
	if truncated && r.LastTool == "" {
		r, limited, resets = HeadlessReading{}, false, time.Time{}
		if !eachLine(stdout, parse) {
			return HeadlessReading{}
		}
	}
	return r
}

// claude: `claude -p --output-format stream-json --verbose`. An assistant
// event carries a message's content; a rate_limit_event carries the
// account's limit status; the result event ends the turn with its subtype,
// is_error, usage, reported cost, and, for a failed API call, the HTTP status.
func claudeHeadlessRead(stdout string) HeadlessReading {
	type claudeTurnSlot struct {
		usage   claudeAssistantUsage
		costUSD *float64
	}
	type resultEntry struct {
		usage        claudeAssistantUsage
		numTurns     int
		turnStart    int
		turnEnd      int
		totalCostUSD *float64
		hasSinceLast bool
		sinceLastUSD float64
		sinceLastOK  bool
	}

	var r HeadlessReading
	var limited bool
	var resets time.Time
	var streamModel string
	var turns []claudeTurnSlot
	turnIdxByID := map[string]int{}
	turnSpanStart := 0
	var results []resultEntry

	parse := func(line []byte) {
		var e struct {
			claudeHeadlessTailFields
			SessionID    string                `json:"session_id"`
			RawModel     json.RawMessage       `json:"model"`
			CostUSD      *float64              `json:"costUSD"`
			Message      json.RawMessage       `json:"message"`
			NumTurns     int                   `json:"num_turns"`
			Usage        *claudeAssistantUsage `json:"usage"`
			TotalCostUSD *float64              `json:"total_cost_usd"`
			SinceLastRaw json.RawMessage       `json:"model_usage_since_last_result"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "assistant":
			r.ResponseStarted = true
			var msg struct {
				ID       string                  `json:"id"`
				RawModel json.RawMessage         `json:"model"`
				Usage    *claudeAssistantUsage   `json:"usage"`
				Content  []claudeHeadlessContent `json:"content"`
			}
			if len(e.Message) == 0 || json.Unmarshal(e.Message, &msg) != nil {
				return
			}
			if m := decodeModelName(msg.RawModel); isRealClaudeModel(m) {
				streamModel = m
			}
			if msg.Usage != nil {
				entry := claudeTurnSlot{usage: *msg.Usage, costUSD: e.CostUSD}
				if msg.ID != "" {
					if idx, seen := turnIdxByID[msg.ID]; seen && idx >= turnSpanStart {
						turns[idx] = entry
					} else {
						turnIdxByID[msg.ID] = len(turns)
						turns = append(turns, entry)
					}
				} else {
					turns = append(turns, entry)
				}
			}
			applyClaudeHeadlessContent(&r, msg.Content)
		case "system":
			if e.Subtype == "init" {
				if e.SessionID != "" {
					r.Session = e.SessionID
				}
				if m := decodeModelName(e.RawModel); isRealClaudeModel(m) {
					streamModel = m
				}
			}
			applyClaudeHeadlessTail(&r, &limited, &resets, &e.claudeHeadlessTailFields)
		case "result":
			hasResTokens := e.Usage != nil && (e.Usage.Input != 0 || e.Usage.CacheWrite != 0 || e.Usage.CacheRead != 0 || e.Usage.Output != 0)
			if r.Session == "" && e.SessionID != "" && (!e.IsError || e.NumTurns > 0 || len(turns) > 0 || hasResTokens) {
				r.Session = e.SessionID
			}
			applyClaudeHeadlessTail(&r, &limited, &resets, &e.claudeHeadlessTailFields)
			if e.Usage != nil {
				hasSL, slUSD, slOK := decodeClaudeSinceLastCost(e.SinceLastRaw)
				results = append(results, resultEntry{
					usage:        *e.Usage,
					numTurns:     e.NumTurns,
					turnStart:    turnSpanStart,
					turnEnd:      len(turns),
					totalCostUSD: e.TotalCostUSD,
					hasSinceLast: hasSL,
					sinceLastUSD: slUSD,
					sinceLastOK:  slOK,
				})
				turnSpanStart = len(turns)
			}
		default:
			applyClaudeHeadlessTail(&r, &limited, &resets, &e.claudeHeadlessTailFields)
		}
	}
	if !eachLine(stdout, parse) {
		return HeadlessReading{}
	}

	buildTurnSamples := func() []turnCacheSample {
		if len(turns) == 0 {
			if len(results) == 1 && results[0].numTurns <= 1 {
				return []turnCacheSample{{
					input:      results[0].usage.Input,
					cacheRead:  results[0].usage.CacheRead,
					cacheWrite: results[0].usage.CacheWrite,
				}}
			}
			return nil
		}
		samples := make([]turnCacheSample, len(turns))
		for i, m := range turns {
			samples[i] = turnCacheSample{
				input:      m.usage.Input,
				cacheRead:  m.usage.CacheRead,
				cacheWrite: m.usage.CacheWrite,
			}
		}
		return samples
	}

	switch {
	case len(results) > 0:
		var u Usage
		anySinceLast := false
		for _, res := range results {
			w5m, w1h := res.usage.cacheWriteSplit()
			if w5m == 0 && w1h == 0 && res.usage.CacheCreation == nil && res.usage.CacheWrite > 0 && res.turnEnd > res.turnStart {
				var spanCW, span5m, span1h int64
				for _, m := range turns[res.turnStart:res.turnEnd] {
					if m.usage.CacheWrite > 0 {
						spanCW += m.usage.CacheWrite
					}
					m5, m1 := m.usage.cacheWriteSplit()
					span5m += m5
					span1h += m1
				}
				if spanCW == res.usage.CacheWrite && span5m <= res.usage.CacheWrite-span1h {
					w5m, w1h = span5m, span1h
				}
			}
			u.InputTokens += res.usage.Input
			u.CacheWriteTokens += res.usage.CacheWrite
			u.CacheWrite5mTokens += w5m
			u.CacheWrite1hTokens += w1h
			u.CacheReadTokens += res.usage.CacheRead
			u.OutputTokens += res.usage.Output
			if res.hasSinceLast {
				anySinceLast = true
			}
		}
		u.TotalTokens = u.InputTokens + u.CacheWriteTokens + u.OutputTokens
		if anySinceLast {
			for _, res := range results {
				w5m, w1h := res.usage.cacheWriteSplit()
				hasTokens := res.usage.Input != 0 || res.usage.CacheWrite != 0 || w5m != 0 || w1h != 0 || res.usage.CacheRead != 0 || res.usage.Output != 0
				if !res.hasSinceLast {
					u.UnpricedTurns++
					continue
				}
				u.CostUSD += res.sinceLastUSD
				if !res.sinceLastOK {
					u.UnpricedTurns++
					continue
				}
				if _, ok := entryCost(&res.sinceLastUSD, hasTokens); !ok {
					u.UnpricedTurns++
				}
			}
		} else {
			for _, res := range results {
				w5m, w1h := res.usage.cacheWriteSplit()
				hasTokens := res.usage.Input != 0 || res.usage.CacheWrite != 0 || w5m != 0 || w1h != 0 || res.usage.CacheRead != 0 || res.usage.Output != 0
				if _, ok := entryCost(res.totalCostUSD, hasTokens); !ok {
					u.UnpricedTurns++
				}
			}
			last := results[len(results)-1]
			if usd, ok := entryCost(last.totalCostUSD, u.HasTokens()); ok {
				u.CostUSD = usd
				r.CumulativeCost = true
			} else if u.UnpricedTurns == 0 {
				u.UnpricedTurns = 1
			}
		}
		applyTurnCacheTelemetry(&u, buildTurnSamples())
		u.CostReported = u.UnpricedTurns == 0
		u.Model = streamModel
		u.Harness = "claude"
		r.Usage = u
		if u.TotalTokens > 0 {
			r.Tokens = int(u.TotalTokens)
		}
	case len(turns) > 0:
		var u Usage
		for _, m := range turns {
			w5m, w1h := m.usage.cacheWriteSplit()
			u.InputTokens += m.usage.Input
			u.CacheWriteTokens += m.usage.CacheWrite
			u.CacheWrite5mTokens += w5m
			u.CacheWrite1hTokens += w1h
			u.CacheReadTokens += m.usage.CacheRead
			u.OutputTokens += m.usage.Output
			hasTokens := m.usage.Input != 0 || m.usage.CacheWrite != 0 || w5m != 0 || w1h != 0 || m.usage.CacheRead != 0 || m.usage.Output != 0
			if usd, ok := entryCost(m.costUSD, hasTokens); ok {
				u.CostUSD += usd
			} else {
				u.UnpricedTurns++
			}
		}
		applyTurnCacheTelemetry(&u, buildTurnSamples())
		u.TotalTokens = u.InputTokens + u.CacheWriteTokens + u.OutputTokens
		u.CostReported = u.UnpricedTurns == 0
		u.Model = streamModel
		u.Harness = "claude"
		r.Usage = u
		if u.TotalTokens > 0 {
			r.Tokens = int(u.TotalTokens)
		}
	}
	return r
}

// The words of Claude's stream this reader depends on.
const (
	claudeLimitRejected = "rejected" // rate_limit_info.status of a refused request
	claudeResultSuccess = "success"  // result.subtype of a turn that ended normally
	httpTooManyRequests = 429
)

type codexHeadlessTailEvent struct {
	Type string `json:"type"`
	Code string `json:"code"`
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
	Error struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
	Message string `json:"message"`
}

func isCodexLimitCode(code string) bool {
	switch strings.TrimSpace(code) {
	case "usageLimitExceeded", "rateLimitExceeded", "http_429",
		"apiKeySpendLimitExceeded", "projectSpendLimitExceeded",
		"organizationSpendLimitExceeded", "gatewaySpendLimitExceeded":
		return true
	default:
		return false
	}
}

func applyCodexHeadlessTail(r *HeadlessReading, e *codexHeadlessTailEvent) {
	switch e.Type {
	case "token_usage":
		r.ResponseStarted = true
	case "item.started", "item.updated", "item.completed":
		r.ResponseStarted = true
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
		r.ResponseStarted = true
		r.End, r.Detail = HeadlessEndTurn, ""
	case "turn.failed":
		r.ResponseStarted = true
		endKind := HeadlessEndError
		if isCodexLimitCode(cmp.Or(e.Error.Code, e.Code)) {
			endKind = HeadlessEndLimit
		}
		r.End, r.Detail = endKind, oneLineCut(e.Error.Message)
	case "error":
		r.ResponseStarted = true
		endKind := HeadlessEndError
		if isCodexLimitCode(cmp.Or(e.Code, e.Error.Code)) {
			endKind = HeadlessEndLimit
		}
		r.End, r.Detail = endKind, oneLineCut(cmp.Or(e.Message, e.Error.Message))
	}
}

// codexHeadlessReadTail reads the last tailWindow bytes of Codex's
// ThreadEvent stdout for status and tail views (End, Detail, LastTool,
// LastMessage), falling back to a full tail-only scan when a truncated
// window leaves LastTool empty (for example after a >256 KiB
// command_execution line), and leaving Tokens and Usage zero.
func codexHeadlessReadTail(stdout string) HeadlessReading {
	var r HeadlessReading
	parse := func(line []byte) {
		var e codexHeadlessTailEvent
		if json.Unmarshal(line, &e) != nil {
			return
		}
		applyCodexHeadlessTail(&r, &e)
	}
	ok, truncated := tailLinesWindow(stdout, parse)
	if !ok {
		return HeadlessReading{}
	}
	if truncated && r.LastTool == "" {
		r = HeadlessReading{}
		if !eachLine(stdout, parse) {
			return HeadlessReading{}
		}
	}
	return r
}

// codex: `codex app-server --stdio` normalized JSONL stream (and `codex exec --json`
// fallback ThreadEvent stream). turn.completed ends a turn normally and reports
// its cumulative token usage; app-server also emits per-API-call token_usage
// events, byte-0 thread.init MCP/tool observations, thread.started model, and
// structured rate-limit codes on turn.failed / error.
func codexHeadlessRead(stdout string) HeadlessReading {
	var r HeadlessReading
	var u Usage
	var streamModel string
	hasUsage := false
	var turns []turnCacheSample
	var perCallTurns []turnCacheSample
	var prevTotal codexRolloutTokenUsage
	hasPrevTotal := false
	var lastTotal codexRolloutTokenUsage
	hasLastTotal := false
	var fallbackTotal codexRolloutTokenUsage
	var sawToolInTurn bool
	parse := func(line []byte) {
		var e struct {
			codexHeadlessTailEvent
			ThreadID string                  `json:"thread_id"`
			RawModel json.RawMessage         `json:"model"`
			Last     *codexRolloutTokenUsage `json:"last"`
			Total    *codexRolloutTokenUsage `json:"total"`
			Usage    *struct {
				Input      int64 `json:"input_tokens"`
				Cached     int64 `json:"cached_input_tokens"`
				CacheWrite int64 `json:"cache_write_input_tokens"`
				Output     int64 `json:"output_tokens"`
				Reasoning  int64 `json:"reasoning_output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Type {
		case "thread.started":
			if e.ThreadID != "" {
				r.Session = e.ThreadID
			}
		case "thread.init":
			if m := decodeModelName(e.RawModel); m != "" {
				streamModel = m
			}
		case "turn.started":
			sawToolInTurn = false
		case "item.started", "item.updated", "item.completed":
			switch e.Item.Type {
			case "", "agent_message", "reasoning", "error":
			default:
				sawToolInTurn = true
			}
		}
		applyCodexHeadlessTail(&r, &e.codexHeadlessTailEvent)
		if e.Type == "token_usage" && e.Last != nil {
			if e.Total != nil {
				tot := *e.Total
				if hasPrevTotal && tot == prevTotal {
					return
				}
				prevTotal = tot
				hasPrevTotal = true
				lastTotal = tot
				hasLastTotal = true
			} else {
				fallbackTotal.Input += e.Last.Input
				fallbackTotal.Cached += e.Last.Cached
				fallbackTotal.CacheWrite += e.Last.CacheWrite
				fallbackTotal.Output += e.Last.Output
				fallbackTotal.Reasoning += e.Last.Reasoning
				lastTotal = fallbackTotal
				hasLastTotal = true
			}
			in := max(int64(0), e.Last.Input-e.Last.Cached)
			cr := max(int64(0), e.Last.Cached)
			cw := max(int64(0), e.Last.CacheWrite)
			perCallTurns = append(perCallTurns, turnCacheSample{
				input:      in,
				cacheRead:  cr,
				cacheWrite: cw,
				aggregated: false,
			})
		}
		if e.Type == "turn.completed" && e.Usage != nil {
			hasUsage = true
			in := max(int64(0), e.Usage.Input-e.Usage.Cached)
			u.InputTokens += in
			u.CacheReadTokens += e.Usage.Cached
			u.CacheWriteTokens += e.Usage.CacheWrite
			u.OutputTokens += e.Usage.Output
			u.ReasoningTokens += e.Usage.Reasoning
			if in != 0 || e.Usage.Cached != 0 || e.Usage.CacheWrite != 0 || e.Usage.Output != 0 || e.Usage.Reasoning != 0 {
				u.UnpricedTurns++
			}
			turns = append(turns, turnCacheSample{
				input:      in,
				cacheRead:  e.Usage.Cached,
				cacheWrite: e.Usage.CacheWrite,
				aggregated: sawToolInTurn,
			})
			sawToolInTurn = false
		}
	}
	if !eachLine(stdout, parse) {
		return HeadlessReading{}
	}
	if !hasUsage && hasLastTotal {
		in := max(int64(0), lastTotal.Input-lastTotal.Cached)
		u.InputTokens = in
		u.CacheReadTokens = max(int64(0), lastTotal.Cached)
		u.CacheWriteTokens = max(int64(0), lastTotal.CacheWrite)
		u.OutputTokens = max(int64(0), lastTotal.Output)
		u.ReasoningTokens = max(int64(0), lastTotal.Reasoning)
		if in != 0 || u.CacheReadTokens != 0 || u.CacheWriteTokens != 0 || u.OutputTokens != 0 || u.ReasoningTokens != 0 {
			u.UnpricedTurns = 1
			hasUsage = true
		}
	}
	if hasUsage {
		if len(perCallTurns) > 0 {
			applyTurnCacheTelemetry(&u, perCallTurns)
			r.PerCallTurnUsage = true
			r.CumulativeCacheDrops = false
			r.LastTurnAggregated = false
		} else {
			applyTurnCacheTelemetry(&u, turns)
			r.LastTurnAggregated = u.LastTurnAggregated
		}
		u.TotalTokens = u.InputTokens + u.OutputTokens
		u.CostReported = false
		u.CostUSD = 0
		u.Model = cmp.Or(u.Model, streamModel)
		u.Harness = "codex"
		r.Usage = u
		if u.TotalTokens > 0 {
			r.Tokens = int(u.TotalTokens)
		}
	}
	return r
}

type codexRolloutTokenUsage struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Reasoning  int64 `json:"reasoning_output_tokens"`
	Total      int64 `json:"total_tokens"`
}

type codexUsageTotals struct {
	input      int64
	cached     int64
	cacheWrite int64
	output     int64
	reasoning  int64
}

func (got codexUsageTotals) matchesCompletedStdout(u Usage) bool {
	if got.input != u.InputTokens ||
		got.cached != u.CacheReadTokens ||
		got.cacheWrite != u.CacheWriteTokens ||
		got.output != u.OutputTokens {
		return false
	}
	return u.ReasoningTokens == 0 || got.reasoning == u.ReasoningTokens
}

type codexRolloutCall struct {
	sample   turnCacheSample
	last     codexUsageTotals
	total    codexUsageTotals
	hasTotal bool
	model    string
}

func codexEnrichUsage(env Env, sessionID string, r *HeadlessReading) {
	if r == nil || r.PerCallTurnUsage || r.Usage.IsZero() || !validSessionID(sessionID) {
		return
	}
	root := home(env, "CODEX_HOME", ".codex")
	path := (codex{}).CoordinatorTranscript(root, sessionID)
	if path == "" {
		return
	}
	var records []codexRolloutCall
	var curModel string
	var prevTotal codexRolloutTokenUsage
	hasPrevTotal := false
	anyTotal := false
	ok := eachLine(path, func(line []byte) {
		var e struct {
			Type    string `json:"type"`
			Payload struct {
				Type     string          `json:"type"`
				RawModel json.RawMessage `json:"model"`
				Info     *struct {
					Total *codexRolloutTokenUsage `json:"total_token_usage"`
					Last  *codexRolloutTokenUsage `json:"last_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		if e.Type == "turn_context" {
			if m := decodeModelName(e.Payload.RawModel); m != "" {
				curModel = m
			}
			return
		}
		if e.Type != "event_msg" || e.Payload.Type != "token_count" || e.Payload.Info == nil || e.Payload.Info.Last == nil {
			return
		}
		var totTotals codexUsageTotals
		hasTot := false
		if e.Payload.Info.Total != nil {
			tot := *e.Payload.Info.Total
			if hasPrevTotal && tot == prevTotal {
				return
			}
			prevTotal = tot
			hasPrevTotal = true
			hasTot = true
			anyTotal = true
			totTotals = codexUsageTotals{
				input:      max(int64(0), tot.Input-tot.Cached),
				cached:     tot.Cached,
				cacheWrite: tot.CacheWrite,
				output:     tot.Output,
				reasoning:  tot.Reasoning,
			}
		}
		l := e.Payload.Info.Last
		in := max(int64(0), l.Input-l.Cached)
		cr := max(int64(0), l.Cached)
		cw := max(int64(0), l.CacheWrite)
		records = append(records, codexRolloutCall{
			sample: turnCacheSample{
				input:      in,
				cacheRead:  cr,
				cacheWrite: cw,
				aggregated: false,
			},
			last: codexUsageTotals{
				input:      in,
				cached:     l.Cached,
				cacheWrite: l.CacheWrite,
				output:     l.Output,
				reasoning:  l.Reasoning,
			},
			total:    totTotals,
			hasTotal: hasTot,
			model:    curModel,
		})
	})
	if !ok || len(records) == 0 {
		return
	}
	endIdx := -1
	var pref codexUsageTotals
	for i, rec := range records {
		pref.input += rec.last.input
		pref.cached += rec.last.cached
		pref.cacheWrite += rec.last.cacheWrite
		pref.output += rec.last.output
		pref.reasoning += rec.last.reasoning
		switch {
		case rec.hasTotal:
			if rec.total.matchesCompletedStdout(r.Usage) {
				endIdx = i
			}
		case !anyTotal:
			if pref.matchesCompletedStdout(r.Usage) {
				endIdx = i
			}
		}
	}
	if endIdx < 0 {
		return
	}
	calls := make([]turnCacheSample, 0, endIdx+1)
	for _, rec := range records[:endIdx+1] {
		s := rec.sample
		if s.input+s.cacheRead+s.cacheWrite > 0 {
			calls = append(calls, s)
		}
	}
	if len(calls) == 0 {
		return
	}
	// Reset drop counters before re-running applyTurnCacheTelemetry so any
	// stdout-derived drops are never double-counted.
	r.Usage.CacheDropCount = 0
	r.Usage.CacheDropLostTokens = 0
	applyTurnCacheTelemetry(&r.Usage, calls)
	r.LastTurnAggregated = false
	r.PerCallTurnUsage = true
	r.CumulativeCacheDrops = true
	if r.Usage.Model == "" && records[endIdx].model != "" {
		r.Usage.Model = records[endIdx].model
	}
}

const claudeBridgeTurn = "Reply with exactly `READY` and nothing else. Call no tools."

func claudeStreamUserTurns(turns ...string) string {
	var b strings.Builder
	for _, text := range turns {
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

// claudeBridgePrompt is the 1-turn cross-model bridge stdin in stream-json
// input format: it replays and caches the forked parent session under the
// child model without calling tools.
func claudeBridgePrompt() string {
	return claudeStreamUserTurns(claudeBridgeTurn)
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

// claudeSettleSettings installs a PostToolUse Bash hook that stops the claude -p
// session synchronously before the next model turn once SUPER_WF_SETTLE_FILE exists.
const claudeSettleSettings = `{"hooks":{"PostToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"if [ -n \"$SUPER_WF_SETTLE_FILE\" ] && [ -f \"$SUPER_WF_SETTLE_FILE\" ]; then printf '{\"continue\":false,\"stopReason\":\"wf submission accepted\"}'; fi"}]}]}}`

// claudeBridgeOK verifies a 1-turn cross-model bridge launch under dontAsk
// and PreToolUse/SessionStart hook guards.
func claudeBridgeOK(stdout string) bool {
	return claudeSeedStreamOK(stdout, 1)
}

func claudeSeedStreamOK(stdout string, wantResults int) bool {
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
			return results == wantResults && guarded && len(bytes.TrimSpace(line)) == 0
		}
		if err != nil {
			return false // not wholly read
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue // skip blank lines and plain-text wrapper stdout chatter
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
		if json.Unmarshal(trimmed, &e) != nil {
			return false // fail closed on malformed or type-mismatched structured JSONL events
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

const codexBridgeTurn = "Reply with exactly `READY` and nothing else. Do not call any tools or run any commands."

func codexBridgePrompt() string { return codexBridgeTurn }

// codexBridgeOK verifies a 1-turn Codex bridge JSONL stream: plain-text wrapper
// stdout lines are skipped while malformed or type-mismatched JSON object lines
// fail closed, any unterminated trailing line at EOF is rejected,
// thread.started carried a non-empty thread_id, no error or turn.failed event
// appeared, no item outside agent_message or reasoning was emitted, and
// exactly one turn.completed event closed the stream.
func codexBridgeOK(stdout string) bool {
	file, err := os.Open(stdout)
	if err != nil {
		return false
	}
	defer file.Close()
	r := bufio.NewReader(file)
	started, turns := false, 0
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return started && turns == 1 && len(bytes.TrimSpace(line)) == 0
		}
		if err != nil {
			return false
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			continue // skip blank lines and plain-text wrapper stdout chatter
		}
		var e struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Item     struct {
				Type string `json:"type"`
			} `json:"item"`
		}
		if json.Unmarshal(trimmed, &e) != nil {
			return false // fail closed on malformed or type-mismatched structured JSONL events
		}
		switch e.Type {
		case "thread.started":
			if started || e.ThreadID == "" {
				return false
			}
			started = true
		case "turn.failed", "error":
			return false
		case "item.started", "item.updated", "item.completed":
			if e.Item.Type != "agent_message" && e.Item.Type != "reasoning" {
				return false
			}
		case "turn.completed":
			if !started {
				return false
			}
			turns++
		}
	}
}
