package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

type agySettings struct {
	AgentMode   *string         `json:"agentMode,omitempty"`
	Permissions *agyPermissions `json:"permissions,omitempty"`
}

type agyPermissions struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// agyPathWithin reports whether child is equal to or nested under parent.
// In agy, permissions.deny always overrides permissions.allow (Deny > Ask >
// Allow), so workspace-wide write_file/edit_file deny rules are omitted when
// StateDir sits inside Workspace, leaving request-review mode and the explicit
// StateDir allow rules to confine writes to StateDir.
func agyPathWithin(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	c, p := filepath.Clean(child), filepath.Clean(parent)
	if c == p {
		return true
	}
	if p == string(filepath.Separator) {
		return len(c) > 0 && c[0] == filepath.Separator
	}
	return len(c) > len(p) && c[:len(p)] == p && c[len(p)] == filepath.Separator
}

type agyHeadless struct{}

type agyResumer struct{}

func (agyResumer) Meta() ResumeMeta { return ResumeMeta{} }

func (agyHeadless) EnvSpec() HeadlessEnvSpec {
	return HeadlessEnvSpec{
		DefaultBin:   "agy",
		MinVersion:   "1.6.0",
		IdentityVars: []string{"ANTIGRAVITY_*"},
		BillingVars:  []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_ADC_AUTH"},
		LoginHomeVar: "",
	}
}

func (agyHeadless) Capabilities() HeadlessCapabilities {
	return HeadlessCapabilities{
		NoMCP:              Unsupported("agy CLI has no flag to disable configured MCP servers"),
		MCPConfig:          Unsupported("agy CLI has no --mcp-config flag"),
		AllowedTools:       Native("passes permissions.allow in --settings JSON"),
		DisallowedTools:    Native("passes permissions.deny in --settings JSON"),
		BuiltinTools:       Unsupported("agy CLI has no built-in tool allowlist flag"),
		RequiredMCP:        Unsupported("agy CLI has no required-MCP startup gate or init tool inventory"),
		NoSkills:           Native("passes --disable-slash-commands"),
		SkillIsolation:     Unsupported("agy CLI has no per-path skill disable flag; use NoSkills for --disable-slash-commands"),
		Sandbox:            Partial("omits --sandbox with --mode auto --dangerously-skip-permissions for off/danger-full-access (default); enables --sandbox with agentMode confinement for workspace-write and read-only"),
		Profile:            Unsupported("agy CLI has no configuration profile flag"),
		CapabilityHints:    Unsupported("agy CLI does not map wf.Network, wf.Shell, or wf.Browser hints to CLI flags"),
		InitMCPStatus:      Unsupported("agy stream-json init omits MCP server connection status"),
		InitToolList:       Unsupported("agy stream-json init omits observed tool inventory"),
		SessionFork:        Unsupported("agy CLI does not support session forking"),
		CrossModelFork:     Unsupported("agy CLI does not support session forking"),
		EphemeralLeafForks: Unsupported("agy CLI does not support session forking"),
		SessionResume:      Native("passes --resume <conversation_id>"),
		EarlySettle:        Unsupported("agy CLI has no protocol driver or pre-next-turn stop hook"),
		LoginHomeEnv:       Unsupported("ANTIGRAVITY_APP_DATA_DIR is output-only; only HOME isolates login state"),
		SubscriptionProof:  Native("verifies Google OAuth login via agy login --status"),
	}
}

func (agyHeadless) CheckVersion(out []byte, exit int) error { return agyCheckVersion(out, exit) }

func (agyHeadless) LoginCheck(bin string) HeadlessLoginSpec {
	exe := cmp.Or(bin, "agy")
	return HeadlessLoginSpec{
		Argv:           []string{exe, "login", "--status"},
		LoggedIn:       func(_ []byte, exit int) bool { return exit == 0 },
		SubscriptionOK: agySubscriptionLogin,
	}
}

func (agyHeadless) ValidateModel(model string) error   { return agyHeadlessCheckModel(model) }
func (agyHeadless) ValidateToolRule(rule string) error { return validateBasicToolRule(rule) }
func (agyHeadless) EffortLadder() []string             { return []string{"low", "medium", "high", "xhigh"} }
func (agyHeadless) PromptDelivery() PromptDeliverySpec { return PromptDeliverySpec{} }

// SessionID: agy chooses its own conversation UUID, reported in
// ANTIGRAVITY_CONVERSATION_ID and init.conversation_id.
func (agyHeadless) SessionID(string) string { return "" }

func agyToolPrefixKey(p HeadlessToolPolicy) string {
	disallowed := canonicalSortedNonEmpty(p.DisallowedTools)
	if len(disallowed) == 0 && !p.NoSkills {
		return ""
	}
	var b strings.Builder
	if len(disallowed) > 0 {
		b.WriteString("disallowed-tools=[")
		for i, r := range disallowed {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(r))
		}
		b.WriteByte(']')
	}
	if p.NoSkills {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("no-skills")
	}
	return b.String()
}

func (agyHeadless) ToolPrefixKey(p HeadlessToolPolicy) string { return agyToolPrefixKey(p) }

// agy: `agy --no-server --new-project` in print mode (stdin piped without -p)
// streaming NDJSON events (`--output-format stream-json`), requiring agy 1.6.0
// or newer. By default (SandboxDefault / SandboxOff / SandboxDangerFullAccess),
// launches run unsandboxed (`--mode auto --dangerously-skip-permissions`
// without `--sandbox`). Under confined sandbox modes (`SandboxWorkspaceWrite`,
// `SandboxReadOnly`, `SandboxInherit`), a read-mostly child omits `--mode` and
// sets `"agentMode":""` in `--settings` so it runs in Default (`request-review`)
// mode, allowing the workflow binary, workspace/state reads, and state writes
// while denying workspace writes when StateDir is outside Workspace.
func (h agyHeadless) BuildLaunch(ctx LaunchContext, s HeadlessSpawn) (LaunchPlan, error) {
	if s.ForkOf != "" || s.Seed {
		return LaunchPlan{}, errors.New("agy headless does not support session forking or seed launches")
	}
	caps := h.Capabilities()
	var unsup []UnsupportedOption
	if s.NoMCP {
		unsup = append(unsup, UnsupportedOption{Feature: "no-mcp", Reason: caps.NoMCP.Reason})
	}
	if s.MCPConfig != "" {
		unsup = append(unsup, UnsupportedOption{Feature: "mcp-config", Reason: caps.MCPConfig.Reason})
	}
	if len(s.MinMCPTools) > 0 {
		var reqServers []string
		for srv, minCount := range s.MinMCPTools {
			if minCount > 0 {
				reqServers = append(reqServers, srv)
			}
		}
		slices.Sort(reqServers)
		for _, srv := range reqServers {
			unsup = append(unsup, UnsupportedOption{
				Feature: "min-mcp-tools",
				Reason:  fmt.Sprintf("agy stream-json init does not expose MCP status or tool counts to verify %q (>= %d tools)", srv, s.MinMCPTools[srv]),
			})
		}
	}
	if s.Profile != "" {
		unsup = append(unsup, UnsupportedOption{Feature: "profile", Reason: caps.Profile.Reason})
	}
	if s.Network || s.Shell || s.Browser {
		unsup = append(unsup, UnsupportedOption{Feature: "capability-hints", Reason: caps.CapabilityHints.Reason})
	}
	if s.Ephemeral {
		unsup = append(unsup, UnsupportedOption{Feature: "ephemeral", Reason: caps.EphemeralLeafForks.Reason})
	}
	if builtin := canonicalSortedNonEmpty(s.BuiltinTools); len(builtin) > 0 && !(len(builtin) == 1 && builtin[0] == form.BuiltinToolsDefault) {
		unsup = append(unsup, UnsupportedOption{Feature: "builtin-tools", Reason: caps.BuiltinTools.Reason})
	}
	if len(s.DisabledSkillPaths) > 0 {
		unsup = append(unsup, UnsupportedOption{Feature: "skill-isolation", Reason: caps.SkillIsolation.Reason})
	}

	bin := cmp.Or(s.Bin, "agy")
	argv := []string{bin, "--no-server"}
	if s.ResumeOf != "" {
		argv = append(argv, "--resume", s.ResumeOf)
	} else {
		argv = append(argv, "--new-project")
	}
	if s.Model != "" && s.Model != agyInherit {
		argv = append(argv, "--model", s.Model)
	}
	if s.Effort != "" {
		argv = append(argv, "--effort", s.Effort)
	}
	unsandboxed := s.Sandbox == SandboxDefault || s.Sandbox == SandboxOff || s.Sandbox == SandboxDangerFullAccess
	confinedReadOnly := !unsandboxed && (s.Sandbox == SandboxReadOnly || !s.Writable)
	addSandboxFlag := s.Sandbox == SandboxWorkspaceWrite || s.Sandbox == SandboxReadOnly
	if unsandboxed {
		argv = append(argv, "--mode", "auto", "--dangerously-skip-permissions")
	} else if !confinedReadOnly {
		argv = append(argv, "--mode", "auto")
	}
	if addSandboxFlag {
		argv = append(argv, "--sandbox")
	}
	if s.NoSkills {
		argv = append(argv, "--disable-slash-commands")
	}
	if s.StateDir != "" {
		argv = append(argv, "--add-dir", s.StateDir)
	}
	var settings agySettings
	var perms agyPermissions
	if !confinedReadOnly {
		perms.Allow = s.ExtraAllowedTools
		perms.Deny = s.DisallowedTools
	} else {
		defaultMode := ""
		settings.AgentMode = &defaultMode
		if s.WF != "" {
			perms.Allow = append(perms.Allow, "command("+s.WF+")")
		}
		if s.Workspace != "" {
			perms.Allow = append(perms.Allow, "read_file("+s.Workspace+"/**)")
		}
		if s.StateDir != "" {
			perms.Allow = append(perms.Allow,
				"read_file("+s.StateDir+"/**)",
				"write_file("+s.StateDir+"/**)",
				"edit_file("+s.StateDir+"/**)",
			)
		}
		perms.Allow = append(perms.Allow, s.ExtraAllowedTools...)
		if s.Workspace != "" && !agyPathWithin(s.StateDir, s.Workspace) {
			perms.Deny = append(perms.Deny,
				"write_file("+s.Workspace+"/**)",
				"write_file("+s.Workspace+")",
				"edit_file("+s.Workspace+"/**)",
				"edit_file("+s.Workspace+")",
			)
		}
		perms.Deny = append(perms.Deny, s.DisallowedTools...)
	}
	if len(perms.Allow) > 0 || len(perms.Deny) > 0 {
		settings.Permissions = &perms
	}
	if settings.AgentMode != nil || settings.Permissions != nil {
		argv = append(argv, "--settings", agyJSON(settings))
	}
	return LaunchPlan{
		Argv:        append(argv, "--output-format", "stream-json"),
		Unsupported: unsup,
	}, nil
}

func (agyHeadless) DriveLaunch(context.Context, HeadlessDriveIO) error {
	return errors.New("agy headless does not use a supervisor protocol driver")
}
func (agyHeadless) ReadStream(stdout string) HeadlessReading  { return agyHeadlessRead(stdout) }
func (agyHeadless) ReadTail(stdout string) HeadlessReading    { return agyHeadlessReadTail(stdout) }
func (agyHeadless) ReadInit(string) HeadlessInit              { return HeadlessInit{} }
func (agyHeadless) EnrichUsage(Env, string, *HeadlessReading) {}
func (agyHeadless) Fork() Forker                              { return nil }
func (agyHeadless) Resume() Resumer                           { return agyResumer{} }

const (
	agyMinMajor = 1
	agyMinMinor = 6
	agyMinPatch = 0
)

// agyCheckVersion requires `agy --version` to exit 0 and report version 1.6.0
// or newer (earlier releases could auto-resume unrelated interrupted sessions
// under concurrent `--new-project` launches).
func agyCheckVersion(out []byte, exit int) error {
	if exit != 0 {
		return fmt.Errorf("agy %d.%d.%d or newer is required (agy --version exited %d)", agyMinMajor, agyMinMinor, agyMinPatch, exit)
	}
	maj, min, pat, pre, tok, ok := parseAgyVersion(out)
	if !ok {
		if tok != "" {
			return fmt.Errorf("agy %d.%d.%d or newer is required (unparseable agy --version %q)", agyMinMajor, agyMinMinor, agyMinPatch, tok)
		}
		return fmt.Errorf("agy %d.%d.%d or newer is required (empty agy --version output)", agyMinMajor, agyMinMinor, agyMinPatch)
	}
	if maj != agyMinMajor {
		if maj > agyMinMajor {
			return nil
		}
		return fmt.Errorf("agy %d.%d.%d or newer is required (found %s)", agyMinMajor, agyMinMinor, agyMinPatch, tok)
	}
	if min != agyMinMinor {
		if min > agyMinMinor {
			return nil
		}
		return fmt.Errorf("agy %d.%d.%d or newer is required (found %s)", agyMinMajor, agyMinMinor, agyMinPatch, tok)
	}
	if pat > agyMinPatch || (pat == agyMinPatch && !pre) {
		return nil
	}
	return fmt.Errorf("agy %d.%d.%d or newer is required (found %s)", agyMinMajor, agyMinMinor, agyMinPatch, tok)
}

func parseAgyVersion(out []byte) (major, minor, patch int, pre bool, token string, ok bool) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		tokIdx := 0
		for i := 0; i < len(line); {
			for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
				i++
			}
			start := i
			for i < len(line) && line[i] != ' ' && line[i] != '\t' {
				i++
			}
			if start == i {
				break
			}
			tok := line[start:i]
			if tokIdx == 0 && bytes.Equal(tok, []byte("agy")) {
				tokIdx++
				continue
			}
			if tokIdx == 1 && bytes.Equal(tok, []byte("version")) {
				tokIdx++
				continue
			}
			maj, min, pat, isPre, valid := parseAgySemverToken(tok)
			if !valid {
				return 0, 0, 0, false, string(tok), false
			}
			return maj, min, pat, isPre, string(tok), true
		}
		return 0, 0, 0, false, "", false
	}
	return 0, 0, 0, false, "", false
}

func parseAgySemverToken(tok []byte) (major, minor, patch int, pre, ok bool) {
	s := tok
	if len(s) > 0 && s[0] == 'v' {
		s = s[1:]
	}
	readInt := func(b []byte) (val, consumed int, valid bool) {
		for consumed < len(b) && b[consumed] >= '0' && b[consumed] <= '9' {
			d := int(b[consumed] - '0')
			if val > (1<<30-d)/10 {
				return 0, 0, false
			}
			val = val*10 + d
			consumed++
		}
		if consumed == 0 || (consumed > 1 && b[0] == '0') {
			return 0, 0, false
		}
		return val, consumed, true
	}
	maj, n, valid := readInt(s)
	if !valid || n >= len(s) || s[n] != '.' {
		return 0, 0, 0, false, false
	}
	s = s[n+1:]
	min, n, valid := readInt(s)
	if !valid || n >= len(s) || s[n] != '.' {
		return 0, 0, 0, false, false
	}
	s = s[n+1:]
	pat, n, valid := readInt(s)
	if !valid {
		return 0, 0, 0, false, false
	}
	rest := s[n:]
	if len(rest) == 0 {
		return maj, min, pat, false, true
	}
	switch rest[0] {
	case '-':
		if len(rest) == 1 {
			return 0, 0, 0, false, false
		}
		return maj, min, pat, true, true
	case '+':
		if len(rest) == 1 {
			return 0, 0, 0, false, false
		}
		return maj, min, pat, false, true
	default:
		return 0, 0, 0, false, false
	}
}

var (
	agyOAuthPrefix = []byte("Signed in as ")
	agyOAuthSuffix = []byte(" (Google OAuth).")
)

// agySubscriptionLogin reports whether `agy login --status` exited 0 and
// printed `Signed in as <account> (Google OAuth).` with a non-empty account,
// tolerating leading or trailing CLI warnings and CRLF.
func agySubscriptionLogin(out []byte, exit int) bool {
	if exit != 0 {
		return false
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) > len(agyOAuthPrefix)+len(agyOAuthSuffix) &&
			bytes.Equal(line[:len(agyOAuthPrefix)], agyOAuthPrefix) &&
			bytes.Equal(line[len(line)-len(agyOAuthSuffix):], agyOAuthSuffix) {
			if len(bytes.TrimSpace(line[len(agyOAuthPrefix):len(line)-len(agyOAuthSuffix)])) > 0 {
				return true
			}
		}
	}
	return false
}

// agyHeadlessCheckModel validates a --model-map value for headless agy
// launches. Unlike interactive invoke_subagent (which accepts only agyTiers),
// headless print mode accepts canonical model IDs from `agy models` (plus
// "inherit", which omits --model) and rejects interactive-only subagent
// aliases ("flash_lite", "flash", "pro") and malformed whitespace/control IDs.
func agyHeadlessCheckModel(model string) error {
	if model == "" {
		return fmt.Errorf("agy headless model must not be empty")
	}
	for i := 0; i < len(model); i++ {
		if b := model[i]; b <= ' ' || b == 0x7f {
			return fmt.Errorf("agy headless model %q contains whitespace or control characters", model)
		}
	}
	switch model {
	case "flash_lite", "flash", "pro":
		return fmt.Errorf("agy headless mode does not accept subagent alias %q; use a canonical model id from 'agy models' (e.g. gemini-4-hydrogen-low) or inherit", model)
	}
	return nil
}

type agyStreamUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

func (u agyStreamUsage) hasTokens() bool {
	return u.InputTokens != 0 || u.OutputTokens != 0 || u.ThinkingTokens != 0 || u.CacheReadTokens != 0 || u.TotalTokens != 0
}

type agyStreamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Init           *struct {
		ConversationID string          `json:"conversation_id"`
		Model          json.RawMessage `json:"model"`
		PermissionMode string          `json:"permission_mode"`
	} `json:"init"`
	StepUpdate *struct {
		StepIndex *int   `json:"step_index"`
		State     string `json:"state"`
		StepType  string `json:"step_type"`
		TextDelta string `json:"text_delta"`
		ToolName  string `json:"tool_name"`
		ToolInfo  *struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
			Error      *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		} `json:"tool_info"`
		Usage *agyStreamUsage `json:"usage"`
	} `json:"step_update"`
	Result *struct {
		Status        string          `json:"status"`
		Response      string          `json:"response"`
		Error         string          `json:"error"`
		NumTurns      int             `json:"num_turns"`
		Usage         *agyStreamUsage `json:"usage"`
		DeniedActions []struct {
			Action      string `json:"action"`
			DisplayName string `json:"display_name"`
		} `json:"denied_actions"`
		FinishedReason string `json:"finished_reason"`
	} `json:"result"`
}

type agyTailState struct {
	lastToolStep int
	hasToolStep  bool
	curMsgStep   int
	hasMsgStep   bool
	msgBuf       strings.Builder
}

func applyAgyHeadlessTail(r *HeadlessReading, st *agyTailState, e *agyStreamEvent) {
	switch e.Event {
	case "step_update":
		su := e.StepUpdate
		if su == nil {
			return
		}
		switch su.StepType {
		case "agent_response", "tool", "thinking", "thought":
			r.ResponseStarted = true
		default:
			if su.TextDelta != "" || su.Usage != nil {
				r.ResponseStarted = true
			}
		}
		switch su.StepType {
		case "tool":
			var infoName string
			var rawParams json.RawMessage
			if su.ToolInfo != nil {
				infoName = strings.TrimSpace(su.ToolInfo.Name)
				rawParams = su.ToolInfo.Parameters
			}
			name := cmp.Or(infoName, strings.TrimSpace(su.ToolName))
			if name == "" {
				return
			}
			params := bytes.TrimSpace(rawParams)
			var compactBuf bytes.Buffer
			if len(params) > 0 && !bytes.Equal(params, []byte("null")) {
				if json.Compact(&compactBuf, params) == nil {
					params = compactBuf.Bytes()
				}
				r.LastTool = oneLineCut(name + " " + string(params))
			} else if su.StepIndex == nil || !st.hasToolStep || *su.StepIndex != st.lastToolStep {
				r.LastTool = oneLineCut(name)
			}
			if su.StepIndex != nil {
				st.lastToolStep, st.hasToolStep = *su.StepIndex, true
			} else {
				st.hasToolStep = false
			}
		case "agent_response":
			if su.StepIndex != nil {
				if !st.hasMsgStep || *su.StepIndex != st.curMsgStep {
					st.msgBuf.Reset()
					st.curMsgStep, st.hasMsgStep = *su.StepIndex, true
				}
			}
			if su.TextDelta != "" {
				st.msgBuf.WriteString(su.TextDelta)
				if strings.TrimSpace(st.msgBuf.String()) != "" {
					r.LastMessage = oneLineCut(st.msgBuf.String())
				}
			}
		}
	case "result":
		res := e.Result
		if res == nil {
			return
		}
		r.ResponseStarted = true
		if strings.TrimSpace(res.Response) != "" {
			r.LastMessage = oneLineCut(res.Response)
		}
		switch res.Status {
		case "ERROR":
			r.End = HeadlessEndError
			r.Detail = oneLineCut(cmp.Or(strings.TrimSpace(res.Error), strings.TrimSpace(res.FinishedReason), "ERROR"))
		case "SUCCESS":
			if len(res.DeniedActions) > 0 {
				r.End = HeadlessEndError
				var b strings.Builder
				b.WriteString("denied: ")
				first := cmp.Or(strings.TrimSpace(res.DeniedActions[0].DisplayName), strings.TrimSpace(res.DeniedActions[0].Action), "tool action")
				b.WriteString(first)
				if more := len(res.DeniedActions) - 1; more > 0 {
					b.WriteString(" (+")
					b.WriteString(strconv.Itoa(more))
					b.WriteString(" more)")
				}
				r.Detail = oneLineCut(b.String())
			} else {
				r.End = HeadlessEndTurn
				r.Detail = oneLineCut(strings.TrimSpace(res.FinishedReason))
			}
		default:
			r.End = HeadlessEndError
			r.Detail = oneLineCut(cmp.Or(strings.TrimSpace(res.Error), strings.TrimSpace(res.Status), "ERROR"))
		}
	}
}

// agyHeadlessReadTail reads the last tailWindow bytes of agy's stream-json
// stdout for status and tail views (End, Detail, LastTool, LastMessage),
// falling back to a full tail-only scan when a truncated window leaves
// LastTool empty, and leaving Tokens and Usage zero.
func agyHeadlessReadTail(stdout string) HeadlessReading {
	var r HeadlessReading
	var st agyTailState
	parse := func(line []byte) {
		var e agyStreamEvent
		if json.Unmarshal(line, &e) != nil {
			return
		}
		applyAgyHeadlessTail(&r, &st, &e)
	}
	ok, truncated := tailLinesWindow(stdout, parse)
	if !ok {
		return HeadlessReading{}
	}
	if truncated && r.LastTool == "" {
		r, st = HeadlessReading{}, agyTailState{}
		if !eachLine(stdout, parse) {
			return HeadlessReading{}
		}
	}
	return r
}

// agyHeadlessRead reads agy's stream-json NDJSON stdout from byte 0,
// extracting session id, turn end status, last tool/message, and per-invocation
// token usage (preferring deduplicated step_update usage when present so
// `--resume` streams do not double-count historical conversation totals from
// result.usage, and falling back to result.usage when step_update carries none).
func agyHeadlessRead(stdout string) HeadlessReading {
	var r HeadlessReading
	var st agyTailState
	var streamModel string

	type resultEntry struct {
		usage agyStreamUsage
		turns int
	}
	var results []resultEntry
	var stepSlots []agyStreamUsage
	stepIdxByIndex := map[int]int{}

	parse := func(line []byte) {
		var e agyStreamEvent
		if json.Unmarshal(line, &e) != nil {
			return
		}
		switch e.Event {
		case "init":
			var initCID string
			if e.Init != nil {
				initCID = e.Init.ConversationID
				if m := decodeModelName(e.Init.Model); m != "" {
					streamModel = m
				}
			}
			if cid := cmp.Or(e.ConversationID, initCID); cid != "" {
				r.Session = cid
			}
		case "step_update":
			if su := e.StepUpdate; su != nil && su.Usage != nil {
				if su.StepIndex != nil {
					idx := *su.StepIndex
					if pos, seen := stepIdxByIndex[idx]; seen {
						stepSlots[pos] = *su.Usage
					} else {
						stepIdxByIndex[idx] = len(stepSlots)
						stepSlots = append(stepSlots, *su.Usage)
					}
				} else {
					stepSlots = append(stepSlots, *su.Usage)
				}
			}
		case "result":
			if res := e.Result; res != nil && res.Usage != nil {
				results = append(results, resultEntry{usage: *res.Usage, turns: res.NumTurns})
			}
		}
		applyAgyHeadlessTail(&r, &st, &e)
	}
	if !eachLine(stdout, parse) {
		return HeadlessReading{}
	}

	anyResultTokens := false
	for _, res := range results {
		if res.usage.hasTokens() {
			anyResultTokens = true
			break
		}
	}
	anyStepTokens := false
	for _, su := range stepSlots {
		if su.hasTokens() {
			anyStepTokens = true
			break
		}
	}

	buildStepSamples := func() []turnCacheSample {
		if len(stepSlots) == 0 {
			if len(results) == 1 && results[0].turns <= 1 && results[0].usage.hasTokens() {
				return []turnCacheSample{{
					input:     results[0].usage.InputTokens,
					cacheRead: results[0].usage.CacheReadTokens,
				}}
			}
			return nil
		}
		samples := make([]turnCacheSample, len(stepSlots))
		for i, su := range stepSlots {
			samples[i] = turnCacheSample{
				input:     su.InputTokens,
				cacheRead: su.CacheReadTokens,
			}
		}
		return samples
	}

	switch {
	case anyStepTokens:
		var u Usage
		for _, su := range stepSlots {
			u.InputTokens += su.InputTokens
			u.OutputTokens += su.OutputTokens
			u.ReasoningTokens += su.ThinkingTokens
			u.CacheReadTokens += su.CacheReadTokens
			if su.hasTokens() {
				u.UnpricedTurns++
			}
		}
		applyTurnCacheTelemetry(&u, buildStepSamples())
		u.TotalTokens = u.InputTokens + u.OutputTokens
		u.Model = streamModel
		u.Harness = "agy"
		r.Usage = u
		if u.TotalTokens > 0 {
			r.Tokens = int(u.TotalTokens)
		}
	case anyResultTokens:
		var u Usage
		for _, res := range results {
			u.InputTokens += res.usage.InputTokens
			u.OutputTokens += res.usage.OutputTokens
			u.ReasoningTokens += res.usage.ThinkingTokens
			u.CacheReadTokens += res.usage.CacheReadTokens
			if res.usage.hasTokens() {
				u.UnpricedTurns += int64(max(1, res.turns))
			}
		}
		applyTurnCacheTelemetry(&u, buildStepSamples())
		u.TotalTokens = u.InputTokens + u.OutputTokens
		u.Model = streamModel
		u.Harness = "agy"
		r.Usage = u
		if u.TotalTokens > 0 {
			r.Tokens = int(u.TotalTokens)
		}
	}
	return r
}
