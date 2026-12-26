package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

// CodexTransportVar selects the headless Codex transport: "auto" (default:
// probes `codex app-server --help` and falls back to `codex exec --json` when
// unavailable or when `--headless-profile` is set), "app-server", or "exec".
const CodexTransportVar = "SUPER_WF_CODEX_TRANSPORT"

const (
	codexDriverKindAppServer = "codex-app-server-v2"
	codexProbeCacheMax       = 64
	codexRPCMaxLineBytes     = 32 << 20 // 32 MiB safety bound per JSON-RPC frame
	codexRPCInitTimeout      = 15 * time.Second
	codexRPCThreadTimeout    = 30 * time.Second
	codexMCPSettleDefault    = 30 * time.Second
	codexMCPSettlePoll       = 200 * time.Millisecond
	codexMCPMaxPages         = 64
	codexRPCUnsubTimeout     = 2 * time.Second
	codexEarlySettlePoll     = 10 * time.Millisecond
)

// codexEarlySettleTimeout bounds how long driveCodexAppServer waits for
// turn/completed after sending turn/interrupt on an observed .settled marker
// (a var: a test seam).
var codexEarlySettleTimeout = 5 * time.Second

type codexAppServerProbeKey struct {
	bin   string
	mtime int64
	size  int64
}

var (
	codexAppServerProbeMu    sync.Mutex
	codexAppServerProbeCache = map[codexAppServerProbeKey]bool{}
)

// ResetCodexAppServerProbeCache clears the in-process `codex app-server --help`
// capability cache (used in tests).
func ResetCodexAppServerProbeCache() {
	codexAppServerProbeMu.Lock()
	clear(codexAppServerProbeCache)
	codexAppServerProbeMu.Unlock()
}

func probeCodexAppServer(ctx LaunchContext, fallbackBin string) bool {
	if ctx.RunCheck == nil {
		return false
	}
	exe := cmp.Or(ctx.Bin, fallbackBin, "codex")
	var key codexAppServerProbeKey
	cacheable := false
	if st, err := os.Stat(exe); err == nil {
		key = codexAppServerProbeKey{
			bin:   exe,
			mtime: st.ModTime().UnixNano(),
			size:  st.Size(),
		}
		cacheable = true
		codexAppServerProbeMu.Lock()
		if ok, hit := codexAppServerProbeCache[key]; hit {
			codexAppServerProbeMu.Unlock()
			return ok
		}
		codexAppServerProbeMu.Unlock()
	}
	out, exit := ctx.RunCheck([]string{exe, "app-server", "--help"}, ctx.Env, ctx.Dir)
	supported := exit == 0 && bytes.Contains(out, []byte("--stdio"))
	if cacheable {
		codexAppServerProbeMu.Lock()
		if len(codexAppServerProbeCache) >= codexProbeCacheMax {
			clear(codexAppServerProbeCache)
		}
		codexAppServerProbeCache[key] = supported
		codexAppServerProbeMu.Unlock()
	}
	return supported
}

func selectCodexTransport(ctx LaunchContext, req HeadlessSpawn, bin string) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(envSliceValue(ctx.Env, CodexTransportVar)))
	switch raw {
	case "exec":
		return false, nil
	case "app-server":
		if req.Profile != "" {
			return false, errors.New("codex app-server does not support --headless-profile; unset SUPER_WF_CODEX_TRANSPORT or use exec")
		}
		return true, nil
	case "", "auto":
		if req.Profile != "" || ctx.NoDriver || ctx.RunCheck == nil {
			return false, nil
		}
		return probeCodexAppServer(ctx, bin), nil
	default:
		return false, fmt.Errorf("invalid %s=%q (want: auto, app-server, exec)", CodexTransportVar, raw)
	}
}

type codexSandboxPolicy struct {
	Type          string   `json:"type"`
	WritableRoots []string `json:"writableRoots,omitempty"`
	NetworkAccess *bool    `json:"networkAccess,omitempty"`
}

type codexAppServerConfig struct {
	Mode              string              `json:"mode"` // "start" | "fork" | "resume"
	ThreadID          string              `json:"threadId,omitempty"`
	Ephemeral         bool                `json:"ephemeral,omitempty"`
	Model             string              `json:"model,omitempty"`
	Effort            string              `json:"effort,omitempty"`
	Cwd               string              `json:"cwd,omitempty"`
	SandboxMode       string              `json:"sandboxMode,omitempty"`
	SandboxPolicy     *codexSandboxPolicy `json:"sandboxPolicy,omitempty"`
	MCPStartupTimeout time.Duration       `json:"mcpStartupTimeout,omitempty"`
	EarlySettle       bool                `json:"earlySettle,omitempty"`
}

func codexBoolPtr(v bool) *bool { return &v }

func normalizeCodexDirPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return abs
	}
	return filepath.Clean(trimmed)
}

func uniqueCodexRoots(paths ...string) []string {
	var out []string
	for _, p := range paths {
		clean := normalizeCodexDirPath(p)
		if clean != "" && !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	return out
}

func buildCodexAppServerConfig(req HeadlessSpawn) codexAppServerConfig {
	cfg := codexAppServerConfig{
		Model:       req.Model,
		Effort:      req.Effort,
		EarlySettle: !req.Seed && req.SettledPath != "",
	}
	switch {
	case req.ResumeOf != "":
		cfg.Mode = "resume"
		cfg.ThreadID = req.ResumeOf
	case req.ForkOf != "":
		cfg.Mode = "fork"
		cfg.ThreadID = req.ForkOf
		cfg.Ephemeral = !req.Seed && req.Ephemeral
	default:
		cfg.Mode = "start"
	}

	if req.Seed {
		cfg.Cwd = normalizeCodexDirPath(req.StateDir)
		if req.Sandbox == SandboxInherit {
			cfg.SandboxMode = ""
			cfg.SandboxPolicy = nil
		} else {
			cfg.SandboxMode = string(SandboxReadOnly)
			cfg.SandboxPolicy = &codexSandboxPolicy{
				Type:          "readOnly",
				NetworkAccess: codexBoolPtr(false),
			}
		}
		return cfg
	}

	var roots []string
	if req.Writable && req.Workspace != "" {
		cfg.Cwd = normalizeCodexDirPath(req.Workspace)
		roots = uniqueCodexRoots(req.Workspace, req.StateDir)
	} else {
		cfg.Cwd = normalizeCodexDirPath(req.StateDir)
		roots = uniqueCodexRoots(req.StateDir)
	}
	switch req.Sandbox {
	case SandboxInherit:
		cfg.SandboxMode = ""
		cfg.SandboxPolicy = nil
	case SandboxReadOnly:
		cfg.SandboxMode = string(SandboxReadOnly)
		cfg.SandboxPolicy = &codexSandboxPolicy{
			Type:          "readOnly",
			NetworkAccess: codexBoolPtr(false),
		}
	case SandboxWorkspaceWrite:
		cfg.SandboxMode = string(SandboxWorkspaceWrite)
		cfg.SandboxPolicy = &codexSandboxPolicy{
			Type:          "workspaceWrite",
			WritableRoots: roots,
			NetworkAccess: codexBoolPtr(false),
		}
	default:
		cfg.SandboxMode = string(SandboxDangerFullAccess)
		cfg.SandboxPolicy = &codexSandboxPolicy{
			Type: "dangerFullAccess",
		}
	}
	return cfg
}

func buildCodexAppServerLaunchPlan(bin string, req HeadlessSpawn, mcpArgs, mcpEnv []string, unsup []UnsupportedOption) (LaunchPlan, error) {
	cfg := buildCodexAppServerConfig(req)
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		return LaunchPlan{}, err
	}
	argv := make([]string, 0, 5+len(mcpArgs))
	argv = append(argv, bin, "app-server", "-c", `approval_policy="never"`)
	argv = append(argv, mcpArgs...)
	argv = append(argv, "--stdio")
	return LaunchPlan{
		Argv: argv,
		Env:  mcpEnv,
		Driver: &LaunchDriver{
			Harness: "codex",
			Kind:    codexDriverKindAppServer,
			Config:  rawCfg,
		},
		Unsupported: unsup,
	}, nil
}

func driveCodexLaunch(ctx context.Context, dio HeadlessDriveIO) error {
	switch dio.Kind {
	case "", codexDriverKindAppServer:
		return driveCodexAppServer(ctx, dio)
	default:
		return fmt.Errorf("unknown codex launch driver kind %q", dio.Kind)
	}
}

type codexRPCIncoming struct {
	ID     json.RawMessage  `json:"id"`
	Method string           `json:"method"`
	Params json.RawMessage  `json:"params"`
	Result json.RawMessage  `json:"result"`
	Error  *codexRPCErrBody `json:"error"`
}

type codexRPCErrBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type codexReadItem struct {
	line []byte
	err  error
}

func readBoundedJSONRPCLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	frag, err := r.ReadSlice('\n')
	if err == nil {
		if len(frag) > maxBytes {
			return nil, fmt.Errorf("codex app-server JSON-RPC line exceeds %d bytes", maxBytes)
		}
		out := make([]byte, len(frag))
		copy(out, frag)
		return out, nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		if len(frag) > 0 {
			out := make([]byte, len(frag))
			copy(out, frag)
			return out, err
		}
		return nil, err
	}
	buf := make([]byte, 0, len(frag)*2)
	buf = append(buf, frag...)
	for {
		if len(buf) > maxBytes {
			return nil, fmt.Errorf("codex app-server JSON-RPC line exceeds %d bytes", maxBytes)
		}
		frag, err = r.ReadSlice('\n')
		buf = append(buf, frag...)
		if len(buf) > maxBytes {
			return nil, fmt.Errorf("codex app-server JSON-RPC line exceeds %d bytes", maxBytes)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf, err
		}
	}
}

func hasRPCID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func parseRPCIntID(raw json.RawMessage) (int64, bool) {
	var id int64
	if err := json.Unmarshal(bytes.TrimSpace(raw), &id); err != nil {
		return 0, false
	}
	return id, true
}

type codexRPCMCPServerStatus struct {
	Name          string                     `json:"name"`
	RuntimeStatus string                     `json:"runtimeStatus"`
	Tools         map[string]json.RawMessage `json:"tools"`
	ToolsError    string                     `json:"toolsError"`
}

func normalizeCodexMCPServerStatus(runtimeStatus, toolsError, startupState string, toolCount int) string {
	rt := strings.TrimSpace(runtimeStatus)
	tErr := strings.TrimSpace(toolsError)
	st := strings.TrimSpace(startupState)
	switch rt {
	case "connected":
		if tErr != "" {
			return "failed"
		}
		return "connected"
	case "disabled":
		return "disabled"
	case "failed":
		return "failed"
	case "authenticationRequired":
		return "needs-auth"
	case "cancelled":
		return "cancelled"
	case "starting":
		if st == "failed" || tErr != "" {
			return "failed"
		}
		return "starting"
	case "notStarted":
		switch {
		case st == "failed" || tErr != "":
			return "failed"
		case st == "ready":
			return "connected"
		default:
			return "notStarted"
		}
	case "":
		switch {
		case st == "failed" || tErr != "":
			return "failed"
		case st == "ready" || toolCount > 0:
			return "connected"
		case st == "cancelled":
			return "cancelled"
		case st == "starting":
			return "starting"
		default:
			return "unknown"
		}
	default:
		return rt
	}
}

func buildCodexHeadlessInit(servers []codexRPCMCPServerStatus, startupStates map[string]string) HeadlessInit {
	byName := make(map[string]codexRPCMCPServerStatus, len(servers)+len(startupStates))
	for _, s := range servers {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			continue
		}
		s.Name = name
		byName[name] = s
	}
	for rawName := range startupStates {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if _, exists := byName[name]; !exists {
			byName[name] = codexRPCMCPServerStatus{Name: name}
		}
	}
	names := slices.Sorted(maps.Keys(byName))
	mcpServers := make([]HeadlessMCPServer, 0, len(names))
	tools := make([]string, 0)
	counts := make(map[string]int)
	for _, name := range names {
		srv := byName[name]
		st := normalizeCodexMCPServerStatus(srv.RuntimeStatus, srv.ToolsError, startupStates[name], len(srv.Tools))
		mcpServers = append(mcpServers, HeadlessMCPServer{
			Name:   name,
			Status: st,
		})
		if st == "connected" {
			counts[name] = 0
			for _, rawTool := range slices.Sorted(maps.Keys(srv.Tools)) {
				toolName := strings.TrimSpace(rawTool)
				if toolName == "" {
					continue
				}
				tools = append(tools, form.FormatMCPToolName(name, toolName))
				counts[name]++
			}
		}
	}
	slices.Sort(tools)
	tools = slices.Compact(tools)
	if tools == nil {
		tools = []string{}
	}
	if len(counts) == 0 {
		counts = nil
	}
	return HeadlessInit{
		Observed:      true,
		MCPServers:    mcpServers,
		ToolsObserved: true,
		Tools:         tools,
		MCPToolCounts: counts,
	}
}

func normalizeCodexErrorInfo(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s)
	}
	var variants map[string]struct {
		HTTPStatusCode *int `json:"httpStatusCode"`
	}
	if json.Unmarshal(trimmed, &variants) == nil && len(variants) > 0 {
		for _, k := range slices.Sorted(maps.Keys(variants)) {
			v := variants[k]
			if v.HTTPStatusCode != nil && *v.HTTPStatusCode == 429 {
				return "http_429"
			}
		}
		return slices.Sorted(maps.Keys(variants))[0]
	}
	return ""
}

func camelToSnakeASCII(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 && s[i-1] != '_' {
				b.WriteByte('_')
			}
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func parseCodexPatchChangeKind(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		return strings.TrimSpace(obj.Type)
	}
	return ""
}

type codexNormalizedFileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind,omitempty"`
}

type codexNormalizedItem struct {
	ID       string                      `json:"id,omitempty"`
	Type     string                      `json:"type"`
	Text     string                      `json:"text,omitempty"`
	Command  string                      `json:"command,omitempty"`
	ExitCode *int                        `json:"exit_code,omitempty"`
	Server   string                      `json:"server,omitempty"`
	Tool     string                      `json:"tool,omitempty"`
	Status   string                      `json:"status,omitempty"`
	Query    string                      `json:"query,omitempty"`
	Message  string                      `json:"message,omitempty"`
	Changes  []codexNormalizedFileChange `json:"changes,omitempty"`
}

func joinNonEmptyLines(parts []string) string {
	var b strings.Builder
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p)
	}
	return b.String()
}

func normalizeCodexThreadItem(raw json.RawMessage) (codexNormalizedItem, bool) {
	var item struct {
		ID       string   `json:"id"`
		Type     string   `json:"type"`
		Text     string   `json:"text"`
		Summary  []string `json:"summary"`
		Content  []string `json:"content"`
		Command  string   `json:"command"`
		ExitCode *int     `json:"exitCode"`
		Server   string   `json:"server"`
		Tool     string   `json:"tool"`
		Name     string   `json:"name"`
		Status   string   `json:"status"`
		Query    string   `json:"query"`
		Message  string   `json:"message"`
		Changes  []struct {
			Path string          `json:"path"`
			Kind json.RawMessage `json:"kind"`
		} `json:"changes"`
	}
	if json.Unmarshal(raw, &item) != nil || strings.TrimSpace(item.Type) == "" {
		return codexNormalizedItem{}, false
	}
	switch item.Type {
	case "userMessage", "hookPrompt":
		return codexNormalizedItem{}, false
	case "agentMessage", "agent_message":
		return codexNormalizedItem{
			ID:   item.ID,
			Type: "agent_message",
			Text: item.Text,
		}, true
	case "reasoning":
		text := cmp.Or(joinNonEmptyLines(item.Summary), joinNonEmptyLines(item.Content), item.Text)
		return codexNormalizedItem{
			ID:   item.ID,
			Type: "reasoning",
			Text: text,
		}, true
	case "commandExecution", "command_execution":
		return codexNormalizedItem{
			ID:       item.ID,
			Type:     "command_execution",
			Command:  item.Command,
			ExitCode: item.ExitCode,
			Status:   item.Status,
		}, true
	case "mcpToolCall", "mcp_tool_call":
		return codexNormalizedItem{
			ID:     item.ID,
			Type:   "mcp_tool_call",
			Server: item.Server,
			Tool:   item.Tool,
			Status: item.Status,
		}, true
	case "fileChange", "file_change":
		var changes []codexNormalizedFileChange
		if len(item.Changes) > 0 {
			changes = make([]codexNormalizedFileChange, 0, len(item.Changes))
			for _, ch := range item.Changes {
				changes = append(changes, codexNormalizedFileChange{
					Path: ch.Path,
					Kind: parseCodexPatchChangeKind(ch.Kind),
				})
			}
		}
		return codexNormalizedItem{
			ID:      item.ID,
			Type:    "file_change",
			Status:  item.Status,
			Changes: changes,
		}, true
	case "webSearch", "web_search":
		return codexNormalizedItem{
			ID:    item.ID,
			Type:  "web_search",
			Query: item.Query,
		}, true
	case "plan":
		return codexNormalizedItem{
			ID:   item.ID,
			Type: "plan",
			Text: item.Text,
		}, true
	default:
		return codexNormalizedItem{
			ID:      item.ID,
			Type:    camelToSnakeASCII(item.Type),
			Tool:    cmp.Or(item.Tool, item.Name),
			Status:  item.Status,
			Text:    item.Text,
			Message: item.Message,
		}, true
	}
}

type codexRPCTokenBreakdown struct {
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
	TotalTokens           int64 `json:"totalTokens"`
}

func (b codexRPCTokenBreakdown) toStreamUsage() codexRolloutTokenUsage {
	return codexRolloutTokenUsage{
		Input:      b.InputTokens,
		Cached:     b.CachedInputTokens,
		CacheWrite: b.CacheWriteInputTokens,
		Output:     b.OutputTokens,
		Reasoning:  b.ReasoningOutputTokens,
		Total:      b.TotalTokens,
	}
}

func driveCodexAppServer(ctx context.Context, dio HeadlessDriveIO) error {
	if dio.ChildStdin == nil || dio.ChildStdout == nil || dio.StreamOut == nil {
		return errors.New("codex app-server driver requires non-nil ChildStdin, ChildStdout, and StreamOut")
	}
	var closeOnce sync.Once
	closeStdin := func() {
		closeOnce.Do(func() { _ = dio.ChildStdin.Close() })
	}
	defer closeStdin()

	var cfg codexAppServerConfig
	if len(bytes.TrimSpace(dio.Config)) > 0 {
		if err := json.Unmarshal(dio.Config, &cfg); err != nil {
			return fmt.Errorf("decode codex app-server config: %w", err)
		}
	}
	if cfg.Mode == "" {
		cfg.Mode = "start"
	}

	var briefBytes []byte
	if dio.Brief != nil {
		var err error
		briefBytes, err = io.ReadAll(dio.Brief)
		if err != nil {
			return fmt.Errorf("read codex brief: %w", err)
		}
	}

	logf := func(format string, args ...any) {
		if dio.Log != nil {
			_, _ = fmt.Fprintf(dio.Log, format, args...)
		}
	}
	writeJSONLine := func(w io.Writer, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b = append(b, '\n')
		_, err = w.Write(b)
		return err
	}
	emitEvent := func(v any) error {
		return writeJSONLine(dio.StreamOut, v)
	}
	emitErrorEvent := func(msg, code string) {
		_ = emitEvent(struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Code    string `json:"code,omitempty"`
		}{
			Type:    "error",
			Message: msg,
			Code:    code,
		})
	}

	var nextID int64 = 1
	sendRequest := func(method string, params any) (int64, error) {
		id := nextID
		nextID++
		req := struct {
			JSONRPC string `json:"jsonrpc"`
			ID      int64  `json:"id"`
			Method  string `json:"method"`
			Params  any    `json:"params,omitempty"`
		}{
			JSONRPC: "2.0",
			ID:      id,
			Method:  method,
			Params:  params,
		}
		return id, writeJSONLine(dio.ChildStdin, req)
	}
	sendNotification := func(method string, params any) error {
		notif := struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
			Params  any    `json:"params,omitempty"`
		}{
			JSONRPC: "2.0",
			Method:  method,
			Params:  params,
		}
		return writeJSONLine(dio.ChildStdin, notif)
	}
	rejectServerRequest := func(rawID json.RawMessage, method string) {
		logf("codex app-server driver rejected interactive server request %q\n", method)
		resp := struct {
			JSONRPC string           `json:"jsonrpc"`
			ID      json.RawMessage  `json:"id"`
			Error   *codexRPCErrBody `json:"error"`
		}{
			JSONRPC: "2.0",
			ID:      rawID,
			Error: &codexRPCErrBody{
				Code:    -32601,
				Message: "headless wf driver rejects interactive server request: " + method,
			},
		}
		_ = writeJSONLine(dio.ChildStdin, resp)
	}

	readCh := make(chan codexReadItem, 32)
	go func() {
		defer close(readCh)
		br := bufio.NewReaderSize(dio.ChildStdout, 64<<10)
		for {
			line, err := readBoundedJSONRPCLine(br, codexRPCMaxLineBytes)
			if len(line) > 0 {
				readCh <- codexReadItem{line: line}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					readCh <- codexReadItem{err: err}
				}
				return
			}
		}
	}()

	unscopedStartupStates := map[string]string{}
	startupStatesByThread := map[string]map[string]string{}
	var threadID, turnID string
	initEmitted := false
	turnStartSent := false
	turnActive := false
	turnStartedEmitted := false
	terminalEmitted := false
	turnCompleted := false
	var turnCompletedErr error
	var latestTotal codexRolloutTokenUsage
	hasLatestTotal := false
	var lastFatalErrMsg, lastFatalErrCode string
	intentionalSettle := false
	var settleTicker *time.Ticker
	var settleTickCh <-chan time.Time
	var settleDeadlineTimer *time.Timer
	var settleDeadlineCh <-chan time.Time
	defer func() {
		if settleTicker != nil {
			settleTicker.Stop()
		}
		if settleDeadlineTimer != nil {
			settleDeadlineTimer.Stop()
		}
	}()

	emitCleanTurnCompleted := func() error {
		var usagePtr *codexRolloutTokenUsage
		if hasLatestTotal {
			u := latestTotal
			usagePtr = &u
		}
		return emitEvent(struct {
			Type  string                  `json:"type"`
			Usage *codexRolloutTokenUsage `json:"usage,omitempty"`
		}{
			Type:  "turn.completed",
			Usage: usagePtr,
		})
	}

	maybeTriggerEarlySettle := func() {
		if !cfg.EarlySettle || dio.SettledPath == "" || intentionalSettle || turnCompleted || !turnActive || threadID == "" || turnID == "" {
			return
		}
		if _, err := os.Stat(dio.SettledPath); err != nil {
			return
		}
		intentionalSettle = true
		if settleTicker != nil {
			settleTicker.Stop()
			settleTickCh = nil
		}
		_, _ = sendRequest("turn/interrupt", struct {
			ThreadID string `json:"threadId"`
			TurnID   string `json:"turnId"`
		}{ThreadID: threadID, TurnID: turnID})
		settleDeadlineTimer = time.NewTimer(codexEarlySettleTimeout)
		settleDeadlineCh = settleDeadlineTimer.C
	}

	startupStatesForThread := func(tid string) map[string]string {
		merged := make(map[string]string, len(unscopedStartupStates))
		maps.Copy(merged, unscopedStartupStates)
		if tid != "" {
			if scoped, ok := startupStatesByThread[tid]; ok {
				maps.Copy(merged, scoped)
			}
		}
		return merged
	}

	acceptTurnNotification := func(notifThreadID, notifTurnID string) bool {
		if !turnStartSent || !turnActive || turnCompleted || threadID == "" {
			return false
		}
		nt := strings.TrimSpace(notifThreadID)
		if nt != "" && nt != threadID {
			return false
		}
		nu := strings.TrimSpace(notifTurnID)
		if turnID != "" && nu != "" && nu != turnID {
			return false
		}
		return true
	}

	handleNotification := func(method string, params json.RawMessage) error {
		switch method {
		case "mcpServer/startupStatus/updated":
			if initEmitted {
				return nil
			}
			var p struct {
				ThreadID string `json:"threadId"`
				Name     string `json:"name"`
				Status   string `json:"status"`
			}
			if json.Unmarshal(params, &p) != nil {
				return nil
			}
			name := strings.TrimSpace(p.Name)
			if name == "" {
				return nil
			}
			nt := strings.TrimSpace(p.ThreadID)
			if nt == "" {
				unscopedStartupStates[name] = strings.TrimSpace(p.Status)
				return nil
			}
			if threadID != "" && nt != threadID {
				return nil
			}
			if startupStatesByThread[nt] == nil {
				startupStatesByThread[nt] = map[string]string{}
			}
			startupStatesByThread[nt][name] = strings.TrimSpace(p.Status)
		case "turn/started":
			if !turnStartSent || turnCompleted || threadID == "" {
				return nil
			}
			var p struct {
				ThreadID string `json:"threadId"`
				Turn     struct {
					ID string `json:"id"`
				} `json:"turn"`
			}
			if json.Unmarshal(params, &p) != nil {
				return nil
			}
			nt := strings.TrimSpace(p.ThreadID)
			if nt != "" && nt != threadID {
				return nil
			}
			nu := strings.TrimSpace(p.Turn.ID)
			if turnID != "" && nu != "" && nu != turnID {
				return nil
			}
			if turnID == "" && nu != "" {
				turnID = nu
			}
			turnActive = true
			if !turnStartedEmitted {
				turnStartedEmitted = true
				if err := emitEvent(struct {
					Type string `json:"type"`
				}{Type: "turn.started"}); err != nil {
					return err
				}
			}
		case "item/started", "item/completed":
			var p struct {
				ThreadID string          `json:"threadId"`
				TurnID   string          `json:"turnId"`
				Item     json.RawMessage `json:"item"`
			}
			if json.Unmarshal(params, &p) != nil || !acceptTurnNotification(p.ThreadID, p.TurnID) {
				return nil
			}
			norm, keep := normalizeCodexThreadItem(p.Item)
			if !keep {
				return nil
			}
			evType := "item.completed"
			if method == "item/started" {
				evType = "item.started"
			}
			if err := emitEvent(struct {
				Type string              `json:"type"`
				Item codexNormalizedItem `json:"item"`
			}{
				Type: evType,
				Item: norm,
			}); err != nil {
				return err
			}
			if method == "item/completed" {
				maybeTriggerEarlySettle()
			}
		case "thread/tokenUsage/updated":
			var p struct {
				ThreadID   string `json:"threadId"`
				TurnID     string `json:"turnId"`
				TokenUsage *struct {
					Last               *codexRPCTokenBreakdown `json:"last"`
					Total              *codexRPCTokenBreakdown `json:"total"`
					ModelContextWindow *int64                  `json:"modelContextWindow"`
				} `json:"tokenUsage"`
			}
			if json.Unmarshal(params, &p) != nil || !acceptTurnNotification(p.ThreadID, p.TurnID) ||
				p.TokenUsage == nil || p.TokenUsage.Last == nil || p.TokenUsage.Total == nil {
				return nil
			}
			last := p.TokenUsage.Last.toStreamUsage()
			tot := p.TokenUsage.Total.toStreamUsage()
			if hasLatestTotal && tot == latestTotal {
				return nil
			}
			latestTotal = tot
			hasLatestTotal = true
			if err := emitEvent(struct {
				Type               string                 `json:"type"`
				Last               codexRolloutTokenUsage `json:"last"`
				Total              codexRolloutTokenUsage `json:"total"`
				ModelContextWindow *int64                 `json:"model_context_window,omitempty"`
			}{
				Type:               "token_usage",
				Last:               last,
				Total:              tot,
				ModelContextWindow: p.TokenUsage.ModelContextWindow,
			}); err != nil {
				return err
			}
		case "error":
			var p struct {
				ThreadID  string `json:"threadId"`
				TurnID    string `json:"turnId"`
				WillRetry bool   `json:"willRetry"`
				Error     struct {
					Message        string          `json:"message"`
					CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
				} `json:"error"`
			}
			if json.Unmarshal(params, &p) != nil || !acceptTurnNotification(p.ThreadID, p.TurnID) {
				return nil
			}
			code := normalizeCodexErrorInfo(p.Error.CodexErrorInfo)
			if p.WillRetry {
				logf("codex app-server transient error (willRetry=true, code=%s): %s\n", code, p.Error.Message)
				return nil
			}
			lastFatalErrMsg = p.Error.Message
			lastFatalErrCode = code
			emitErrorEvent(p.Error.Message, code)
		case "turn/completed":
			var p struct {
				ThreadID string `json:"threadId"`
				TurnID   string `json:"turnId"`
				Turn     struct {
					ID     string `json:"id"`
					Status string `json:"status"`
					Error  *struct {
						Message        string          `json:"message"`
						CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
					} `json:"error"`
				} `json:"turn"`
			}
			if json.Unmarshal(params, &p) != nil || !acceptTurnNotification(p.ThreadID, cmp.Or(p.Turn.ID, p.TurnID)) {
				return nil
			}
			turnCompleted = true
			terminalEmitted = true
			if p.Turn.Status == "completed" || (intentionalSettle && p.Turn.Status == "interrupted") {
				turnCompletedErr = nil
				return emitCleanTurnCompleted()
			}
			var msg, code string
			if p.Turn.Error != nil {
				msg = p.Turn.Error.Message
				code = normalizeCodexErrorInfo(p.Turn.Error.CodexErrorInfo)
			}
			msg = cmp.Or(strings.TrimSpace(msg), strings.TrimSpace(lastFatalErrMsg), "codex turn "+cmp.Or(p.Turn.Status, "failed"))
			code = cmp.Or(code, lastFatalErrCode)
			turnCompletedErr = fmt.Errorf("codex turn %s: %s", cmp.Or(p.Turn.Status, "failed"), msg)
			type failedErrBody struct {
				Message string `json:"message"`
				Code    string `json:"code,omitempty"`
			}
			return emitEvent(struct {
				Type  string        `json:"type"`
				Error failedErrBody `json:"error"`
			}{
				Type:  "turn.failed",
				Error: failedErrBody{Message: msg, Code: code},
			})
		}
		return nil
	}

	pendingResponses := map[int64]codexRPCIncoming{}

	processFrame := func(line []byte) error {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil
		}
		var msg codexRPCIncoming
		if json.Unmarshal(trimmed, &msg) != nil {
			return nil
		}
		switch {
		case hasRPCID(msg.ID) && msg.Method != "":
			rejectServerRequest(msg.ID, msg.Method)
		case hasRPCID(msg.ID):
			if id, ok := parseRPCIntID(msg.ID); ok {
				pendingResponses[id] = msg
			}
		case msg.Method != "":
			return handleNotification(msg.Method, msg.Params)
		}
		return nil
	}

	sendInterruptOnCancel := func() {
		if threadID != "" && turnID != "" && !turnCompleted {
			_, _ = sendRequest("turn/interrupt", struct {
				ThreadID string `json:"threadId"`
				TurnID   string `json:"turnId"`
			}{ThreadID: threadID, TurnID: turnID})
		}
		closeStdin()
	}

	callRPC := func(method string, params any, deadline time.Time, respectCtx bool) (codexRPCIncoming, error) {
		id, err := sendRequest(method, params)
		if err != nil {
			return codexRPCIncoming{}, fmt.Errorf("write %s request: %w", method, err)
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return codexRPCIncoming{}, fmt.Errorf("%s timed out", method)
		}
		timer := time.NewTimer(rem)
		defer timer.Stop()

		var doneCh <-chan struct{}
		if respectCtx {
			doneCh = ctx.Done()
		}
		for {
			if resp, ok := pendingResponses[id]; ok {
				delete(pendingResponses, id)
				return resp, nil
			}
			select {
			case <-doneCh:
				sendInterruptOnCancel()
				return codexRPCIncoming{}, ctx.Err()
			case <-timer.C:
				return codexRPCIncoming{}, fmt.Errorf("%s timed out", method)
			case item, ok := <-readCh:
				if !ok {
					return codexRPCIncoming{}, fmt.Errorf("codex app-server closed stdout while awaiting %s", method)
				}
				if item.err != nil {
					return codexRPCIncoming{}, item.err
				}
				if err := processFrame(item.line); err != nil {
					return codexRPCIncoming{}, err
				}
			}
		}
	}

	bestEffortUnsubscribe := func(timeout time.Duration) {
		if threadID == "" {
			return
		}
		_, _ = callRPC("thread/unsubscribe", struct {
			ThreadID string `json:"threadId"`
		}{ThreadID: threadID}, time.Now().Add(timeout), false)
	}

	listAllMCPServers := func(tid string, deadline time.Time) ([]codexRPCMCPServerStatus, error) {
		var all []codexRPCMCPServerStatus
		cursor := ""
		for range codexMCPMaxPages {
			params := struct {
				ThreadID string `json:"threadId,omitempty"`
				Cursor   string `json:"cursor,omitempty"`
			}{
				ThreadID: tid,
				Cursor:   cursor,
			}
			resp, err := callRPC("mcpServerStatus/list", params, deadline, true)
			if err != nil {
				return nil, err
			}
			if resp.Error != nil {
				return nil, fmt.Errorf("mcpServerStatus/list error (%d): %s", resp.Error.Code, resp.Error.Message)
			}
			var body struct {
				Data       []codexRPCMCPServerStatus `json:"data"`
				NextCursor string                    `json:"nextCursor"`
			}
			if err := json.Unmarshal(resp.Result, &body); err != nil {
				return nil, fmt.Errorf("decode mcpServerStatus/list: %w", err)
			}
			all = append(all, body.Data...)
			if strings.TrimSpace(body.NextCursor) == "" {
				break
			}
			cursor = strings.TrimSpace(body.NextCursor)
		}
		return all, nil
	}

	// 1. Initialize handshake.
	type initClientInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	type initCaps struct {
		ExperimentalAPI bool `json:"experimentalApi"`
	}
	initResp, err := callRPC("initialize", struct {
		ClientInfo   initClientInfo `json:"clientInfo"`
		Capabilities initCaps       `json:"capabilities"`
	}{
		ClientInfo:   initClientInfo{Name: "super-workflow", Version: "1.0.0"},
		Capabilities: initCaps{ExperimentalAPI: false},
	}, time.Now().Add(codexRPCInitTimeout), true)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			emitErrorEvent("codex app-server initialize failed: "+err.Error(), "")
		}
		return err
	}
	if initResp.Error != nil {
		msg := fmt.Sprintf("codex app-server initialize error (%d): %s", initResp.Error.Code, initResp.Error.Message)
		emitErrorEvent(msg, "")
		return errors.New(msg)
	}
	if err := sendNotification("initialized", nil); err != nil {
		emitErrorEvent("codex app-server initialized notification failed: "+err.Error(), "")
		return err
	}

	// 2. Open thread (thread/start | thread/fork | thread/resume).
	var openMethod string
	var openParams any
	switch cfg.Mode {
	case "fork":
		openMethod = "thread/fork"
		openParams = struct {
			ThreadID       string `json:"threadId"`
			Ephemeral      bool   `json:"ephemeral,omitempty"`
			ExcludeTurns   bool   `json:"excludeTurns"`
			Cwd            string `json:"cwd,omitempty"`
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        string `json:"sandbox,omitempty"`
			Model          string `json:"model,omitempty"`
		}{
			ThreadID:       cfg.ThreadID,
			Ephemeral:      cfg.Ephemeral,
			ExcludeTurns:   true,
			Cwd:            cfg.Cwd,
			ApprovalPolicy: "never",
			Sandbox:        cfg.SandboxMode,
			Model:          cfg.Model,
		}
	case "resume":
		openMethod = "thread/resume"
		openParams = struct {
			ThreadID       string `json:"threadId"`
			ExcludeTurns   bool   `json:"excludeTurns"`
			Cwd            string `json:"cwd,omitempty"`
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        string `json:"sandbox,omitempty"`
			Model          string `json:"model,omitempty"`
		}{
			ThreadID:       cfg.ThreadID,
			ExcludeTurns:   true,
			Cwd:            cfg.Cwd,
			ApprovalPolicy: "never",
			Sandbox:        cfg.SandboxMode,
			Model:          cfg.Model,
		}
	default:
		openMethod = "thread/start"
		openParams = struct {
			Ephemeral      bool   `json:"ephemeral,omitempty"`
			Cwd            string `json:"cwd,omitempty"`
			ApprovalPolicy string `json:"approvalPolicy"`
			Sandbox        string `json:"sandbox,omitempty"`
			Model          string `json:"model,omitempty"`
		}{
			Ephemeral:      cfg.Ephemeral,
			Cwd:            cfg.Cwd,
			ApprovalPolicy: "never",
			Sandbox:        cfg.SandboxMode,
			Model:          cfg.Model,
		}
	}

	openResp, err := callRPC(openMethod, openParams, time.Now().Add(codexRPCThreadTimeout), true)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			emitErrorEvent(fmt.Sprintf("codex app-server %s failed: %v", openMethod, err), "")
		}
		return err
	}
	if openResp.Error != nil {
		// If a required=true MCP server failed handshake inside thread/start|fork|resume,
		// query mcpServerStatus/list (without threadId) so byte-0 thread.init + OnInit
		// still surfaces structured MCPFailed / MCPToolViolations before aborting.
		fallbackStates := startupStatesForThread(strings.TrimSpace(cfg.ThreadID))
		if servers, listErr := listAllMCPServers("", time.Now().Add(2*time.Second)); listErr == nil && (len(servers) > 0 || len(fallbackStates) > 0) {
			initReading := buildCodexHeadlessInit(servers, fallbackStates)
			initEmitted = true
			mcpOut := initReading.MCPServers
			if mcpOut == nil {
				mcpOut = []HeadlessMCPServer{}
			}
			toolsOut := initReading.Tools
			if toolsOut == nil {
				toolsOut = []string{}
			}
			_ = emitEvent(struct {
				Type       string              `json:"type"`
				MCPServers []HeadlessMCPServer `json:"mcp_servers"`
				Tools      []string            `json:"tools"`
			}{
				Type:       "thread.init",
				MCPServers: mcpOut,
				Tools:      toolsOut,
			})
			if dio.OnInit != nil {
				if initErr := dio.OnInit(initReading); initErr != nil {
					return initErr
				}
			}
		}
		msg := fmt.Sprintf("codex app-server %s error (%d): %s", openMethod, openResp.Error.Code, openResp.Error.Message)
		emitErrorEvent(msg, "")
		return errors.New(msg)
	}

	var opened struct {
		Model  string `json:"model"`
		Thread struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(openResp.Result, &opened); err != nil || strings.TrimSpace(opened.Thread.ID) == "" {
		msg := fmt.Sprintf("codex app-server %s returned invalid thread payload", openMethod)
		emitErrorEvent(msg, "")
		return errors.New(msg)
	}
	threadID = strings.TrimSpace(opened.Thread.ID)
	threadModel := cmp.Or(strings.TrimSpace(opened.Model), strings.TrimSpace(opened.Thread.Model), cfg.Model)
	if err := emitEvent(struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Model    string `json:"model,omitempty"`
	}{
		Type:     "thread.started",
		ThreadID: threadID,
		Model:    threadModel,
	}); err != nil {
		return err
	}

	// 3. MCP startup settlement & inventory before turn/start.
	settleTimeout := cfg.MCPStartupTimeout
	if settleTimeout <= 0 {
		settleTimeout = codexMCPSettleDefault
	}
	settleDeadline := time.Now().Add(settleTimeout)
	var settledServers []codexRPCMCPServerStatus
	for {
		servers, err := listAllMCPServers(threadID, settleDeadline)
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				emitErrorEvent("codex app-server mcpServerStatus/list failed: "+err.Error(), "")
			}
			return err
		}
		settledServers = servers
		curStates := startupStatesForThread(threadID)
		anyPending := false
		seenNames := make(map[string]bool, len(servers))
		for _, s := range servers {
			name := strings.TrimSpace(s.Name)
			if name == "" {
				continue
			}
			seenNames[name] = true
			rt := strings.TrimSpace(s.RuntimeStatus)
			st := curStates[name]
			if rt == "starting" || ((rt == "" || rt == "notStarted") && st == "starting") {
				anyPending = true
				break
			}
		}
		if !anyPending {
			for name, st := range curStates {
				if !seenNames[name] && st == "starting" {
					anyPending = true
					break
				}
			}
		}
		if !anyPending || !time.Now().Before(settleDeadline) {
			break
		}
		waitDur := min(codexMCPSettlePoll, time.Until(settleDeadline))
		if waitDur <= 0 {
			break
		}
		waitTimer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			waitTimer.Stop()
			sendInterruptOnCancel()
			return ctx.Err()
		case <-waitTimer.C:
		case item, ok := <-readCh:
			waitTimer.Stop()
			if !ok {
				msg := "codex app-server exited during MCP startup settlement"
				emitErrorEvent(msg, "")
				return errors.New(msg)
			}
			if item.err != nil {
				emitErrorEvent("codex app-server stdout read error: "+item.err.Error(), "")
				return item.err
			}
			if err := processFrame(item.line); err != nil {
				return err
			}
		}
	}

	initReading := buildCodexHeadlessInit(settledServers, startupStatesForThread(threadID))
	initEmitted = true
	mcpOut := initReading.MCPServers
	if mcpOut == nil {
		mcpOut = []HeadlessMCPServer{}
	}
	toolsOut := initReading.Tools
	if toolsOut == nil {
		toolsOut = []string{}
	}
	if err := emitEvent(struct {
		Type       string              `json:"type"`
		ThreadID   string              `json:"thread_id"`
		Model      string              `json:"model,omitempty"`
		MCPServers []HeadlessMCPServer `json:"mcp_servers"`
		Tools      []string            `json:"tools"`
	}{
		Type:       "thread.init",
		ThreadID:   threadID,
		Model:      threadModel,
		MCPServers: mcpOut,
		Tools:      toolsOut,
	}); err != nil {
		return err
	}

	// Synchronous byte-0 init policy gate: zero LLM tokens spent on fault!
	if dio.OnInit != nil {
		if err := dio.OnInit(initReading); err != nil {
			bestEffortUnsubscribe(500 * time.Millisecond)
			closeStdin()
			return err
		}
	}

	// 4. Start model turn (turn/start).
	turnStartSent = true
	type turnUserInput struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	turnResp, err := callRPC("turn/start", struct {
		ThreadID       string              `json:"threadId"`
		Input          []turnUserInput     `json:"input"`
		Cwd            string              `json:"cwd,omitempty"`
		ApprovalPolicy string              `json:"approvalPolicy"`
		SandboxPolicy  *codexSandboxPolicy `json:"sandboxPolicy,omitempty"`
		Model          string              `json:"model,omitempty"`
		Effort         string              `json:"effort,omitempty"`
	}{
		ThreadID:       threadID,
		Input:          []turnUserInput{{Type: "text", Text: string(briefBytes)}},
		Cwd:            cfg.Cwd,
		ApprovalPolicy: "never",
		SandboxPolicy:  cfg.SandboxPolicy,
		Model:          cfg.Model,
		Effort:         cfg.Effort,
	}, time.Now().Add(codexRPCThreadTimeout), true)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			emitErrorEvent("codex app-server turn/start failed: "+err.Error(), "")
		}
		return err
	}
	if turnResp.Error != nil {
		msg := fmt.Sprintf("codex app-server turn/start error (%d): %s", turnResp.Error.Code, turnResp.Error.Message)
		emitErrorEvent(msg, "")
		bestEffortUnsubscribe(codexRPCUnsubTimeout)
		return errors.New(msg)
	}
	var startedTurn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(turnResp.Result, &startedTurn) == nil && strings.TrimSpace(startedTurn.Turn.ID) != "" {
		turnID = strings.TrimSpace(startedTurn.Turn.ID)
	}
	turnActive = true
	if !turnStartedEmitted {
		turnStartedEmitted = true
		if err := emitEvent(struct {
			Type string `json:"type"`
		}{Type: "turn.started"}); err != nil {
			return err
		}
	}

	// 5. Stream turn notifications until turn/completed.
	if cfg.EarlySettle && dio.SettledPath != "" {
		settleTicker = time.NewTicker(codexEarlySettlePoll)
		settleTickCh = settleTicker.C
		maybeTriggerEarlySettle()
	}
	for !turnCompleted {
		select {
		case <-ctx.Done():
			sendInterruptOnCancel()
			return ctx.Err()
		case <-settleTickCh:
			maybeTriggerEarlySettle()
		case <-settleDeadlineCh:
			settleDeadlineCh = nil
			logf("codex app-server early settle interrupt timed out after %s; closing cleanly\n", codexEarlySettleTimeout)
			turnCompleted = true
			if !terminalEmitted {
				terminalEmitted = true
				if err := emitCleanTurnCompleted(); err != nil {
					return err
				}
			}
		case item, ok := <-readCh:
			if !ok {
				if intentionalSettle {
					turnCompleted = true
					if !terminalEmitted {
						terminalEmitted = true
						if err := emitCleanTurnCompleted(); err != nil {
							return err
						}
					}
					break
				}
				if !terminalEmitted {
					emitErrorEvent("codex app-server exited before turn/completed", lastFatalErrCode)
				}
				return errors.New("codex app-server exited before turn/completed")
			}
			if item.err != nil {
				if !terminalEmitted {
					emitErrorEvent("codex app-server stdout read error: "+item.err.Error(), "")
				}
				return item.err
			}
			if err := processFrame(item.line); err != nil {
				return err
			}
		}
	}

	// 6. Clean teardown: flush persisted rollout synchronously via thread/unsubscribe.
	if !(intentionalSettle && cfg.Ephemeral) {
		bestEffortUnsubscribe(codexRPCUnsubTimeout)
	}
	closeStdin()
	return turnCompletedErr
}
