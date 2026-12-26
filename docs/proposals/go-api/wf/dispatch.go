package wf

import (
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// GitAuthority is the git authority a run grants an agent state's units: the
// refs they may touch, the operations allowed and forbidden on them, and the
// name of the AGENTS.md section that states the same grant.
//
// Owns: carrying the run's git authority on an instruction (Instruction.GitAuthority),
// so the agent and an approvals reviewer read the same statement.
// Does not: compute, validate or enforce it (the client declares it per state
// with Agent.GitAuthority; the Engine only copies it), or know what any ref or
// operation means.
// Extend by: a new part of the statement is one field here; how a client builds
// or enforces it lives in the client.
// Role: data carried on an instruction.
type GitAuthority struct {
	Refs      []string `json:"refs,omitempty"`
	Allowed   []string `json:"allowed,omitempty"`
	Forbidden []string `json:"forbidden,omitempty"`
	// Section names the AGENTS.md section that states this authority.
	Section string `json:"section,omitempty"`
}

// ToolPolicy declares per-state, per-node, or per-role MCP and tool-permission
// overrides for headless child launches.
type ToolPolicy struct {
	// NoMCP disables login-home MCP servers (and clears any inherited
	// lower-layer MCPConfig unless MCPConfig is also set on this policy).
	NoMCP bool `json:"noMCP,omitempty"`
	// MCPConfig is a path to an MCP configuration file. In workflow
	// definitions (wf.MCPConfig / NodeSpec.Tools), it may be absolute or a
	// clean workspace-relative path; in HeadlessConfig.RoleTools it must be
	// absolute.
	MCPConfig string `json:"mcpConfig,omitempty"`
	// AllowedTools are additional tool permission rules merged additively onto
	// lower layers and the harness's built-in allow list.
	AllowedTools []string `json:"allowedTools,omitempty"`
	// DisallowedTools are tool permission rules explicitly denied, merged
	// additively onto lower layers (kept on Seed launches for cache parity).
	DisallowedTools []string `json:"disallowedTools,omitempty"`
	// MinMCPTools maps an MCP server name to the minimum number of tools that
	// server must expose in the child's initialization event (where supported).
	MinMCPTools map[string]int `json:"minMCPTools,omitempty"`
	// BuiltinTools restricts the built-in tool set on harnesses that support
	// it (e.g. Claude `--tools`). Bare tool names only; the sentinels
	// "default" (restores harness default on merge) and "none" (disables all
	// built-in tools) are valid only as a sole element.
	BuiltinTools []string `json:"builtinTools,omitempty"`
	// NoSkills disables all slash commands / skills on harnesses that support
	// a blanket disable flag (e.g. Claude and agy `--disable-slash-commands`),
	// and clears any inherited lower-layer DisabledSkillPaths.
	NoSkills bool `json:"noSkills,omitempty"`
	// DisabledSkillPaths lists SKILL.md paths to disable on harnesses that
	// support per-path skill isolation (e.g. Codex `-c skills.config=...`).
	// In workflow definitions (wf.DisableSkills / NodeSpec.Tools), paths may
	// be absolute or clean workspace-relative; in HeadlessConfig / RoleTools
	// they must be absolute.
	DisabledSkillPaths []string `json:"disabledSkillPaths,omitempty"`
}

// IsZero reports whether p declares no MCP, tool, or skill overrides.
func (p ToolPolicy) IsZero() bool {
	return !p.NoMCP && p.MCPConfig == "" && len(p.AllowedTools) == 0 && len(p.DisallowedTools) == 0 &&
		len(p.MinMCPTools) == 0 && len(p.BuiltinTools) == 0 && !p.NoSkills && len(p.DisabledSkillPaths) == 0
}

func (p ToolPolicy) clone() ToolPolicy {
	var minMCP map[string]int
	if len(p.MinMCPTools) > 0 {
		minMCP = maps.Clone(p.MinMCPTools)
	}
	return ToolPolicy{
		NoMCP:              p.NoMCP,
		MCPConfig:          p.MCPConfig,
		AllowedTools:       slices.Clone(p.AllowedTools),
		DisallowedTools:    slices.Clone(p.DisallowedTools),
		MinMCPTools:        minMCP,
		BuiltinTools:       slices.Clone(p.BuiltinTools),
		NoSkills:           p.NoSkills,
		DisabledSkillPaths: slices.Clone(p.DisabledSkillPaths),
	}
}

func canonicalToolList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	var filtered []string
	for _, r := range in {
		if r != "" {
			filtered = append(filtered, r)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	slices.Sort(filtered)
	return slices.Clip(slices.Compact(filtered))
}

func canonicalMinMCPTools(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		if k != "" && v > 0 {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (p ToolPolicy) canonical() ToolPolicy {
	return ToolPolicy{
		NoMCP:              p.NoMCP,
		MCPConfig:          p.MCPConfig,
		AllowedTools:       canonicalToolList(p.AllowedTools),
		DisallowedTools:    canonicalToolList(p.DisallowedTools),
		MinMCPTools:        canonicalMinMCPTools(p.MinMCPTools),
		BuiltinTools:       canonicalToolList(p.BuiltinTools),
		NoSkills:           p.NoSkills,
		DisabledSkillPaths: canonicalToolList(p.DisabledSkillPaths),
	}
}

// String is the canonical rendering of p for StateView.Dispatch, Render, and
// Def.Hash(): fixed field order, empty fields omitted, paths and rules quoted.
func (p ToolPolicy) String() string {
	c := p.canonical()
	if c.IsZero() {
		return ""
	}
	var b strings.Builder
	if c.NoMCP {
		b.WriteString("no-mcp")
	}
	if c.MCPConfig != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("mcp-config=")
		b.WriteString(strconv.Quote(c.MCPConfig))
	}
	writeQuotedSlice := func(key string, items []string) {
		if len(items) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(key)
		b.WriteString("=[")
		for i, r := range items {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(r))
		}
		b.WriteByte(']')
	}
	writeQuotedSlice("allowed-tools", c.AllowedTools)
	writeQuotedSlice("disallowed-tools", c.DisallowedTools)
	if len(c.MinMCPTools) > 0 {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("min-mcp-tools=[")
		for i, srv := range slices.Sorted(maps.Keys(c.MinMCPTools)) {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(srv))
			b.WriteByte('=')
			b.WriteString(strconv.Itoa(c.MinMCPTools[srv]))
		}
		b.WriteByte(']')
	}
	writeQuotedSlice("builtin-tools", c.BuiltinTools)
	if c.NoSkills {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("no-skills")
	}
	writeQuotedSlice("disable-skills", c.DisabledSkillPaths)
	return b.String()
}

func (p ToolPolicy) toHeadless() harness.HeadlessToolPolicy {
	return harness.HeadlessToolPolicy{
		NoMCP:              p.NoMCP,
		MCPConfig:          p.MCPConfig,
		AllowedTools:       p.AllowedTools,
		DisallowedTools:    p.DisallowedTools,
		BuiltinTools:       p.BuiltinTools,
		NoSkills:           p.NoSkills,
		DisabledSkillPaths: p.DisabledSkillPaths,
	}
}

func (p ToolPolicy) prefixKeyFor(hl harness.Headless) string {
	if hl == nil {
		return p.prefixKey()
	}
	return hl.ToolPrefixKey(p.toHeadless())
}

// prefixKey returns a canonical signature of the fields of p that alter a
// headless child's prompt tool-definition prefix when no harness adapter is
// available, or "" when all are unset.
func (p ToolPolicy) prefixKey() string {
	disallowed := canonicalToolList(p.DisallowedTools)
	builtin := canonicalToolList(p.BuiltinTools)
	if len(builtin) == 1 && builtin[0] == form.BuiltinToolsDefault {
		builtin = nil
	}
	disabledSkills := canonicalToolList(p.DisabledSkillPaths)
	if !p.NoMCP && p.MCPConfig == "" && len(disallowed) == 0 && len(builtin) == 0 && !p.NoSkills && len(disabledSkills) == 0 {
		return ""
	}
	var b strings.Builder
	if p.NoMCP {
		b.WriteString("no-mcp")
	}
	if p.MCPConfig != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("mcp-config=")
		b.WriteString(strconv.Quote(p.MCPConfig))
	}
	writeQuotedSlice := func(key string, items []string) {
		if len(items) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(key)
		b.WriteString("=[")
		for i, r := range items {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(r))
		}
		b.WriteByte(']')
	}
	writeQuotedSlice("disallowed-tools", disallowed)
	writeQuotedSlice("builtin-tools", builtin)
	if p.NoSkills {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("no-skills")
	}
	writeQuotedSlice("disable-skills", disabledSkills)
	return b.String()
}

func appendUniqueTools(dst, src []string) []string {
	for _, r := range src {
		if r == "" || slices.Contains(dst, r) {
			continue
		}
		dst = append(dst, r)
	}
	return dst
}

// mergeToolPolicy overlays overlay onto base:
//   - overlay.NoMCP with empty MCPConfig sets NoMCP=true and clears inherited MCPConfig.
//   - overlay.NoMCP with non-empty MCPConfig sets NoMCP=true and MCPConfig=overlay.MCPConfig.
//   - !overlay.NoMCP with non-empty MCPConfig sets MCPConfig=overlay.MCPConfig (inheriting base.NoMCP).
//   - AllowedTools and DisallowedTools merge additively, preserving first-seen order.
//   - BuiltinTools replaces inherited BuiltinTools when non-empty; sole ["default"] clears it to nil.
//   - overlay.NoSkills with empty DisabledSkillPaths sets NoSkills=true and clears inherited DisabledSkillPaths;
//     overlay.DisabledSkillPaths appends uniquely.
func mergeToolPolicy(base, overlay ToolPolicy) ToolPolicy {
	out := base.clone()
	switch {
	case overlay.NoMCP && overlay.MCPConfig == "":
		out.NoMCP = true
		out.MCPConfig = ""
		out.MinMCPTools = nil
	case overlay.NoMCP && overlay.MCPConfig != "":
		out.NoMCP = true
		out.MCPConfig = overlay.MCPConfig
	case !overlay.NoMCP && overlay.MCPConfig != "":
		out.MCPConfig = overlay.MCPConfig
	}
	out.AllowedTools = appendUniqueTools(out.AllowedTools, overlay.AllowedTools)
	out.DisallowedTools = appendUniqueTools(out.DisallowedTools, overlay.DisallowedTools)
	for _, srv := range slices.Sorted(maps.Keys(overlay.MinMCPTools)) {
		if n := overlay.MinMCPTools[srv]; n > 0 {
			if out.MinMCPTools == nil {
				out.MinMCPTools = map[string]int{}
			}
			out.MinMCPTools[srv] = n
		}
	}
	if len(out.MinMCPTools) == 0 {
		out.MinMCPTools = nil
	}
	if len(overlay.BuiltinTools) > 0 {
		if len(overlay.BuiltinTools) == 1 && overlay.BuiltinTools[0] == form.BuiltinToolsDefault {
			out.BuiltinTools = nil
		} else {
			out.BuiltinTools = appendUniqueTools(nil, overlay.BuiltinTools)
		}
	}
	switch {
	case overlay.NoSkills && len(overlay.DisabledSkillPaths) == 0:
		out.NoSkills = true
		out.DisabledSkillPaths = nil
	case overlay.NoSkills && len(overlay.DisabledSkillPaths) > 0:
		out.NoSkills = true
		out.DisabledSkillPaths = appendUniqueTools(out.DisabledSkillPaths, overlay.DisabledSkillPaths)
	case !overlay.NoSkills && len(overlay.DisabledSkillPaths) > 0:
		out.DisabledSkillPaths = appendUniqueTools(out.DisabledSkillPaths, overlay.DisabledSkillPaths)
	}
	return out
}

func validatePolicyPath(kind, p string, allowRelative bool) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "empty " + kind + " path"
	}
	if trimmed != p {
		return fmt.Sprintf("%s %q must not have leading or trailing whitespace", kind, p)
	}
	if trimmed[0] == '-' {
		return fmt.Sprintf("%s %q must not start with '-'", kind, p)
	}
	if !utf8.ValidString(p) || hasControlByte(p) {
		return fmt.Sprintf("%s %q contains invalid UTF-8 or control characters", kind, p)
	}
	if filepath.IsAbs(p) {
		return ""
	}
	if !allowRelative {
		return fmt.Sprintf("%s %q must be an absolute path", kind, p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' {
			return fmt.Sprintf("%s %q must use clean forward-slash workspace-relative paths", kind, p)
		}
	}
	if p == "." || !fs.ValidPath(p) {
		return fmt.Sprintf("%s %q is not a clean workspace-relative path", kind, p)
	}
	return ""
}

func validateMCPConfigPath(p string, allowRelative bool) string {
	return validatePolicyPath("mcp-config", p, allowRelative)
}

func validateSkillPath(p string, allowRelative bool) string {
	return validatePolicyPath("skill path", p, allowRelative)
}

func validateToolRule(rule string) string {
	trimmed := strings.TrimSpace(rule)
	if trimmed == "" {
		return "tool rule must not be empty"
	}
	if trimmed[0] == '-' {
		return fmt.Sprintf("tool rule %q must not start with '-'", rule)
	}
	if !utf8.ValidString(rule) || hasControlByte(rule) {
		return fmt.Sprintf("tool rule %q contains invalid UTF-8 or control characters", rule)
	}
	return ""
}

func validateModelName(m string) string {
	trimmed := strings.TrimSpace(m)
	if trimmed == "" {
		return "empty model hint"
	}
	if trimmed[0] == '-' {
		return fmt.Sprintf("model %q must not start with '-'", m)
	}
	if trimmed != m || !utf8.ValidString(m) || hasControlByte(m) {
		return fmt.Sprintf("model %q contains whitespace or invalid characters", m)
	}
	for _, r := range m {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Sprintf("model %q contains whitespace or control characters", m)
		}
	}
	return ""
}

func validateToolPolicy(p ToolPolicy, allowRelative bool) string {
	if p.MCPConfig != "" {
		if why := validateMCPConfigPath(p.MCPConfig, allowRelative); why != "" {
			return why
		}
	}
	for _, r := range p.AllowedTools {
		if why := validateToolRule(r); why != "" {
			return "allowedTools: " + why
		}
	}
	for _, r := range p.DisallowedTools {
		if why := validateToolRule(r); why != "" {
			return "disallowedTools: " + why
		}
	}
	for _, r := range p.AllowedTools {
		if slices.Contains(p.DisallowedTools, r) {
			return fmt.Sprintf("tool rule %q cannot appear in both allowedTools and disallowedTools", r)
		}
	}
	for _, srv := range slices.Sorted(maps.Keys(p.MinMCPTools)) {
		if err := form.CheckMCPServerName(srv); err != nil {
			return fmt.Sprintf("minMCPTools: %v", err)
		}
		if p.MinMCPTools[srv] <= 0 {
			return fmt.Sprintf("minMCPTools[%q]: count must be positive (got %d)", srv, p.MinMCPTools[srv])
		}
	}
	if p.NoMCP && p.MCPConfig == "" && len(p.MinMCPTools) > 0 {
		return "minMCPTools cannot be combined with noMCP without mcpConfig"
	}
	if len(p.BuiltinTools) > 0 {
		if err := form.CheckBuiltinTools(p.BuiltinTools); err != nil {
			return fmt.Sprintf("builtinTools: %v", err)
		}
	}
	for _, sp := range p.DisabledSkillPaths {
		if why := validateSkillPath(sp, allowRelative); why != "" {
			return "disabledSkillPaths: " + why
		}
	}
	if p.NoSkills && len(p.DisabledSkillPaths) > 0 {
		return "disabledSkillPaths cannot be combined with noSkills"
	}
	return ""
}

func validRoleSelector(role string) bool {
	if role == "" || !utf8.ValidString(role) {
		return false
	}
	for i := 0; i < len(role); i++ {
		b := role[i]
		if b <= ' ' || b == 0x7f || b == '=' {
			return false
		}
	}
	return true
}

// DispatchHints are the per-agent hints of an agent state: the model, effort
// and agent type the coordinator should spawn its subagent with, and how long
// the subagent's transcript may stay quiet before it is reported stalled.
//
// Owns: the hints as definition data, the tier included. They feed render (the dispatch: line),
// the hash and RuleDispatchHint, and are copied into Instruction.Dispatch. The
// stall threshold is the one hint the Engine reads itself: it overrides the
// class default (3x the duration EWMA, else StallDefault).
// Does not: choose how a state runs (every agent instruction is "spawn a
// subagent"; Map.Parallel is a semantic limit only, the definition's own
// constraint, and throughput is the n the coordinator passes to wf next), or
// change at run time (the model map is applied by the Engine at issue time).
// Extend by: a new hint is one field here, one sealed DispatchOption and its
// lint check.
type DispatchHints struct {
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	AgentType string `json:"agentType,omitempty"`
	// Tier is the abstract model tier; the host resolves it to a model.
	Tier Tier `json:"tier,omitempty"`
	// StallAfter, when non-zero, is the state's stall threshold.
	StallAfter time.Duration `json:"stallAfter,omitempty"`
	// Family is the harness the state's units run on: empty for the
	// coordinator's own, FamilyOther, or a named harness. On an instruction
	// it is the resolved harness, set only when it is not the coordinator's.
	Family Family `json:"family,omitempty"`
	// Writable says the state's units change the workspace. A unit started
	// as a headless child gets its harness's writable launch
	// (harness.HeadlessSpawn.Writable) in place of the read-mostly one.
	Writable bool `json:"writable,omitempty"`
	// Network says the state's units need network access (for example web
	// research, remote APIs, or package downloads).
	Network bool `json:"network,omitempty"`
	// Shell says the state's units need shell/command execution (for example
	// running builds, linters, or tests).
	Shell bool `json:"shell,omitempty"`
	// Browser says the state's units need interactive browser access.
	Browser bool `json:"browser,omitempty"`
	// ForkFrom names the upstream agent state whose session trajectory this
	// state's units fork when run as single-shot headless children.
	ForkFrom string `json:"forkFrom,omitempty"`
}

// String is the canonical form that render and the hash read: fixed field
// order, empty fields omitted.
func (h DispatchHints) String() string {
	var parts []string
	if h.Model != "" {
		parts = append(parts, "model="+h.Model)
	}
	if h.Effort != "" {
		parts = append(parts, "effort="+h.Effort)
	}
	if h.AgentType != "" {
		parts = append(parts, "agent-type="+h.AgentType)
	}
	if h.Tier != "" {
		parts = append(parts, "tier="+string(h.Tier))
	}
	if h.StallAfter != 0 {
		parts = append(parts, "stall-after="+h.StallAfter.String())
	}
	if h.Family != "" {
		parts = append(parts, "family="+string(h.Family))
	}
	if h.Writable {
		parts = append(parts, "writable")
	}
	if h.Network {
		parts = append(parts, "network")
	}
	if h.Shell {
		parts = append(parts, "shell")
	}
	if h.Browser {
		parts = append(parts, "browser")
	}
	if h.ForkFrom != "" {
		parts = append(parts, "fork-from="+h.ForkFrom)
	}
	return strings.Join(parts, " ")
}

type dispatchField int

const (
	dispatchModel dispatchField = iota + 1
	dispatchEffort
	dispatchAgentType
	dispatchStallAfter
	dispatchTier
	dispatchFamily
	dispatchWritable
	dispatchNetwork
	dispatchShell
	dispatchBrowser
	dispatchForkFrom
	dispatchNoMCP
	dispatchMCPConfig
	dispatchAllowedTools
	dispatchDisallowedTools
	dispatchMinMCPTools
	dispatchBuiltinTools
	dispatchNoSkills
	dispatchDisableSkills
	dispatchNotesFile
)

// Tier is an abstract model tier.
type Tier string

const (
	TierLight    Tier = "light"
	TierStandard Tier = "standard"
	TierStrong   Tier = "strong"
	TierTop      Tier = "top"
)

var dispatchTiers = []Tier{TierLight, TierStandard, TierStrong, TierTop}

// DispatchOption sets one hint on an agent, Map, or SpawnGraph state. It is
// sealed: build one with Model, Effort, AgentType, ModelTier, StallAfter,
// OnFamily, Writable, Network, Shell, Browser, or ForkFrom. See DispatchHints
// for what the hints own.
type DispatchOption struct {
	field    dispatchField
	value    string
	list     []string
	count    int
	dur      time.Duration
	forkFrom *node
}

// Model hints the model of the agent's subagent.
func Model(name string) DispatchOption { return DispatchOption{field: dispatchModel, value: name} }

// Effort hints the effort level: low, medium, high, xhigh or max.
func Effort(level string) DispatchOption { return DispatchOption{field: dispatchEffort, value: level} }

// AgentType hints the agent type of the agent's subagent.
func AgentType(name string) DispatchOption {
	return DispatchOption{field: dispatchAgentType, value: name}
}

// StallAfter sets the state's stall threshold and lease: a running subagent
// whose transcript has not changed for d, or that fetched its prompt and has
// shown no sign of life for d (no validate, heartbeat or re-fetch), is
// reported stalled, a question for its coordinator (never reissued). It
// overrides the class default (3x the duration EWMA, else StallDefault) and,
// for the lease, FetchedLease.
func StallAfter(d time.Duration) DispatchOption {
	return DispatchOption{field: dispatchStallAfter, dur: d}
}

// ModelTier hints the abstract model tier of the agent's subagent. (The spec's
// name Tier is taken by the Tier type.)
func ModelTier(t Tier) DispatchOption { return DispatchOption{field: dispatchTier, value: string(t)} }

// Family is the harness an agent state's units run on: a named harness
// (FamilyNamed), or FamilyOther, the run's other family for the
// coordinator's harness. A unit of another harness than the coordinator's is
// started by the engine's spawn verb as a headless process of that harness's
// CLI (harness.Headless), never on the coordinator's harness: when that
// harness is unavailable the unit settles with class Unavailable.
type Family string

// FamilyOther is the run's other family: claude for a codex coordinator and
// codex for a claude one by default (run flag --family other=H for others).
const FamilyOther Family = "other"

// FamilyNamed is the family of one named harness, in its canonical name.
func FamilyNamed(h string) Family { return Family(harness.Canonical(h)) }

// OnFamily hints the harness the agent's units run on (Family). The default,
// no hint, is the coordinator's own harness.
func OnFamily(f Family) DispatchOption {
	return DispatchOption{field: dispatchFamily, value: string(f)}
}

// Writable declares that the agent state's units change the workspace (an
// implementer, not a scout or a judge). It is the definition's own fact
// about the step: a headless child of the state is started writable, under
// its CLI's automatic permission mode, where every other child may write
// only under the run's state dir.
func Writable() DispatchOption { return DispatchOption{field: dispatchWritable} }

// Network declares that the agent state's units need network access (such as
// web research, remote APIs, or fetching dependencies).
func Network() DispatchOption { return DispatchOption{field: dispatchNetwork} }

// Shell declares that the agent state's units need shell/command execution
// (such as running builds, tests, or linters).
func Shell() DispatchOption { return DispatchOption{field: dispatchShell} }

// Browser declares that the agent state's units need browser automation or
// web UI inspection.
func Browser() DispatchOption { return DispatchOption{field: dispatchBrowser} }

// ForkFrom declares that this state's single-shot headless units fork the
// session trajectory of upstream (an upstream Agent state in the same or an
// enclosing definition). Usable on Agent.Dispatch, Map.Dispatch, and
// SpawnGraph.Dispatch; when upstream has no compatible exited headless session,
// children fall back cleanly to a fresh session.
func ForkFrom(upstream State) DispatchOption {
	var n *node
	if upstream != nil {
		n = upstream.node()
	}
	return DispatchOption{field: dispatchForkFrom, forkFrom: n}
}

// NoMCP declares that this agent state requires no MCP servers. On headless
// launches it disables login-home MCP servers and ignores any run-wide default
// MCPConfig unless this state (or a per-role HeadlessConfig override) also
// sets MCPConfig.
func NoMCP() DispatchOption { return DispatchOption{field: dispatchNoMCP} }

// MCPConfig declares an MCP configuration file for this agent state's headless
// children (absolute path, or a clean workspace-relative path resolved against
// the run workspace at spawn time). Combined with NoMCP(), only the servers in
// this file are loaded.
func MCPConfig(path string) DispatchOption {
	return DispatchOption{field: dispatchMCPConfig, value: path}
}

// AllowedTools declares additional tool permission rules appended to this
// agent state's headless allow list (where the harness supports it).
func AllowedTools(rules ...string) DispatchOption {
	return DispatchOption{field: dispatchAllowedTools, list: slices.Clone(rules)}
}

// DisallowedTools declares tool permission rules explicitly denied on this
// agent state's headless launch (where the harness supports it).
func DisallowedTools(rules ...string) DispatchOption {
	return DispatchOption{field: dispatchDisallowedTools, list: slices.Clone(rules)}
}

// RequireMCPTools asserts that server is connected and exposes at least
// minCount tools in this agent state's headless initialization event. May be
// repeated for distinct servers on one Agent.Dispatch call. On harnesses
// without initialization tool-inventory visibility, the engine logs a
// DegradedHarnessCapability warning (and passes native server-required flags
// where supported) rather than failing the workflow.
func RequireMCPTools(server string, minCount int) DispatchOption {
	return DispatchOption{field: dispatchMinMCPTools, value: server, count: minCount}
}

// BuiltinTools restricts the built-in tool set on harnesses that support it
// (e.g. Claude `--tools`). Pass bare tool names (such as "Bash", "Read",
// "Grep"), or sole "default" (restores the harness default on merge) or sole
// "none" (disables all built-in tools).
func BuiltinTools(names ...string) DispatchOption {
	return DispatchOption{field: dispatchBuiltinTools, list: slices.Clone(names)}
}

// NoSkills disables all slash commands / skills on harnesses that support a
// blanket disable flag (e.g. Claude and agy `--disable-slash-commands`), and
// clears any inherited lower-layer DisableSkills paths.
func NoSkills() DispatchOption { return DispatchOption{field: dispatchNoSkills} }

// DisableSkills declares SKILL.md paths to disable on harnesses that support
// per-path skill isolation (e.g. Codex `-c skills.config=...`). Paths may be
// absolute or clean workspace-relative paths resolved against the run
// workspace at spawn time.
func DisableSkills(paths ...string) DispatchOption {
	return DispatchOption{field: dispatchDisableSkills, list: slices.Clone(paths)}
}

// NotesFile declares an opt-in visit-scoped scratch notes file for this agent
// state, allocated under the run's state directory (<RunDir>/scratch/notes/...).
// The path persists across retries of the same state visit, stays distinct
// across states and revisits/SendBack rounds, is writable even in read-only
// sandboxes, and is never recorded in SubmittedData.Artifacts or required on
// done.
func NotesFile(name string) DispatchOption {
	return DispatchOption{field: dispatchNotesFile, value: name}
}

// hintsOf folds the options; a repeated option is a lint problem, so which of
// its values wins does not matter.
func hintsOf(opts []DispatchOption) DispatchHints {
	var h DispatchHints
	for _, o := range opts {
		switch o.field {
		case dispatchModel:
			h.Model = o.value
		case dispatchEffort:
			h.Effort = o.value
		case dispatchAgentType:
			h.AgentType = o.value
		case dispatchStallAfter:
			h.StallAfter = o.dur
		case dispatchTier:
			h.Tier = Tier(o.value)
		case dispatchFamily:
			h.Family = Family(o.value)
		case dispatchWritable:
			h.Writable = true
		case dispatchNetwork:
			h.Network = true
		case dispatchShell:
			h.Shell = true
		case dispatchBrowser:
			h.Browser = true
		case dispatchForkFrom:
			if o.forkFrom != nil {
				h.ForkFrom = o.forkFrom.name
			}
		}
	}
	return h
}

// toolPolicyOf extracts the canonicalized ToolPolicy declared in opts.
func toolPolicyOf(opts []DispatchOption) ToolPolicy {
	var p ToolPolicy
	for _, o := range opts {
		switch o.field {
		case dispatchNoMCP:
			p.NoMCP = true
		case dispatchMCPConfig:
			p.MCPConfig = o.value
		case dispatchAllowedTools:
			p.AllowedTools = append(p.AllowedTools, o.list...)
		case dispatchDisallowedTools:
			p.DisallowedTools = append(p.DisallowedTools, o.list...)
		case dispatchMinMCPTools:
			if o.value != "" && o.count > 0 {
				if p.MinMCPTools == nil {
					p.MinMCPTools = map[string]int{}
				}
				p.MinMCPTools[o.value] = o.count
			}
		case dispatchBuiltinTools:
			p.BuiltinTools = append(p.BuiltinTools, o.list...)
		case dispatchNoSkills:
			p.NoSkills = true
		case dispatchDisableSkills:
			p.DisabledSkillPaths = append(p.DisabledSkillPaths, o.list...)
		}
	}
	return p.canonical()
}

// notesFileOption returns the declared NotesFile relative name in opts, or "".
func notesFileOption(opts []DispatchOption) string {
	var name string
	for _, o := range opts {
		if o.field == dispatchNotesFile {
			name = o.value
		}
	}
	return name
}

func notesFileOf(n *node) string {
	if n == nil {
		return ""
	}
	return notesFileOption(n.kind.dispatchOptions())
}

func validateNotesFileName(name string) string {
	if name == "" {
		return "empty notes-file name"
	}
	if strings.TrimSpace(name) != name {
		return fmt.Sprintf("notes-file %q must not have leading or trailing whitespace", name)
	}
	if !utf8.ValidString(name) || hasControlByte(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Sprintf("notes-file %q contains invalid UTF-8 or control characters", name)
	}
	if filepath.IsAbs(name) || name == "." || name == ".." {
		return fmt.Sprintf("notes-file %q must be a clean relative file name", name)
	}
	for i := 0; i < len(name); i++ {
		if name[i] == '\\' {
			return fmt.Sprintf("notes-file %q must not contain backslashes", name)
		}
	}
	if !fs.ValidPath(name) {
		return fmt.Sprintf("notes-file %q is not a clean relative path", name)
	}
	return ""
}

// dispatchViewString renders opts for StateView.Dispatch, Render, and
// Def.Hash(), returning hintsOf(opts).String() unchanged when no ToolPolicy
// or NotesFile option is set.
func dispatchViewString(opts []DispatchOption) string {
	hs := hintsOf(opts).String()
	ts := toolPolicyOf(opts).String()
	ns := ""
	if nf := notesFileOption(opts); nf != "" {
		ns = "notes-file=" + strconv.Quote(nf)
	}
	var b strings.Builder
	for _, part := range []string{hs, ts, ns} {
		if part == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(part)
	}
	return b.String()
}

func dispatchOptionText(o DispatchOption) string {
	if s := dispatchViewString([]DispatchOption{o}); s != "" {
		return s
	}
	switch o.field {
	case dispatchModel:
		return "model"
	case dispatchEffort:
		return "effort"
	case dispatchAgentType:
		return "agent-type"
	case dispatchStallAfter:
		return "stall-after"
	case dispatchTier:
		return "tier"
	case dispatchFamily:
		return "family"
	case dispatchForkFrom:
		return "fork-from"
	case dispatchMCPConfig:
		return "mcp-config"
	case dispatchAllowedTools:
		return "allowed-tools"
	case dispatchDisallowedTools:
		return "disallowed-tools"
	case dispatchMinMCPTools:
		return "min-mcp-tools"
	case dispatchBuiltinTools:
		return "builtin-tools"
	case dispatchNoSkills:
		return "no-skills"
	case dispatchDisableSkills:
		return "disable-skills"
	case dispatchNotesFile:
		return "notes-file"
	default:
		return "zero"
	}
}

var dispatchEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// lintDispatch is RuleDispatchHint: an empty model or agent type, an effort
// outside the closed set, a non-positive stall threshold, invalid MCP/tool
// policy rules, a repeated option or a zero DispatchOption.
func lintDispatch(n *node, opts []DispatchOption) []Problem {
	var out []Problem
	seen := map[dispatchField]bool{}
	seenMinServers := map[string]bool{}
	var allowed, disallowed []string
	for _, o := range opts {
		if o.field != dispatchMinMCPTools && seen[o.field] {
			out = append(out, n.problem(RuleDispatchHint, "dispatch option repeated: %s", dispatchOptionText(o)))
		}
		seen[o.field] = true
		switch o.field {
		case dispatchModel:
			if o.value == "" {
				out = append(out, n.problem(RuleDispatchHint, "empty model hint"))
			} else if why := validateModelName(o.value); why != "" {
				out = append(out, n.problem(RuleDispatchHint, "invalid model %q: %s", o.value, why))
			}
		case dispatchAgentType:
			if o.value == "" {
				out = append(out, n.problem(RuleDispatchHint, "empty agent type hint"))
			}
		case dispatchEffort:
			if !slices.Contains(dispatchEfforts, o.value) {
				out = append(out, n.problem(RuleDispatchHint, "effort %q is not one of %s", o.value, strings.Join(dispatchEfforts, ", ")))
			}
		case dispatchTier:
			if !slices.Contains(dispatchTiers, Tier(o.value)) {
				out = append(out, n.problem(RuleDispatchHint, "tier %q is not one of light, standard, strong, top", o.value))
			}
		case dispatchFamily:
			if why := familyProblem(Family(o.value)); why != "" {
				out = append(out, n.problem(RuleDispatchHint, "%s", why))
			}
		case dispatchStallAfter:
			if o.dur <= 0 {
				out = append(out, n.problem(RuleDispatchHint, "stall-after must be positive"))
			}
		case dispatchWritable, dispatchNetwork, dispatchShell, dispatchBrowser, dispatchNoMCP:
		case dispatchMCPConfig:
			if why := validateMCPConfigPath(o.value, true); why != "" {
				out = append(out, n.problem(RuleDispatchHint, "%s", why))
			}
		case dispatchAllowedTools:
			if len(o.list) == 0 {
				out = append(out, n.problem(RuleDispatchHint, "AllowedTools requires at least one rule"))
			}
			for _, r := range o.list {
				if why := validateToolRule(r); why != "" {
					out = append(out, n.problem(RuleDispatchHint, "AllowedTools: %s", why))
					continue
				}
				allowed = append(allowed, r)
			}
		case dispatchDisallowedTools:
			if len(o.list) == 0 {
				out = append(out, n.problem(RuleDispatchHint, "DisallowedTools requires at least one rule"))
			}
			for _, r := range o.list {
				if why := validateToolRule(r); why != "" {
					out = append(out, n.problem(RuleDispatchHint, "DisallowedTools: %s", why))
					continue
				}
				disallowed = append(disallowed, r)
			}
		case dispatchMinMCPTools:
			if err := form.CheckMCPServerName(o.value); err != nil {
				out = append(out, n.problem(RuleDispatchHint, "RequireMCPTools: %v", err))
			} else if seenMinServers[o.value] {
				out = append(out, n.problem(RuleDispatchHint, "RequireMCPTools server repeated: %q", o.value))
			} else {
				seenMinServers[o.value] = true
			}
			if o.count <= 0 {
				out = append(out, n.problem(RuleDispatchHint, "RequireMCPTools(%q): minCount must be positive (got %d)", o.value, o.count))
			}
		case dispatchBuiltinTools:
			if len(o.list) == 0 {
				out = append(out, n.problem(RuleDispatchHint, "BuiltinTools requires at least one tool name"))
			} else if err := form.CheckBuiltinTools(o.list); err != nil {
				out = append(out, n.problem(RuleDispatchHint, "BuiltinTools: %v", err))
			}
		case dispatchNoSkills:
		case dispatchDisableSkills:
			if len(o.list) == 0 {
				out = append(out, n.problem(RuleDispatchHint, "DisableSkills requires at least one path"))
			}
			for _, sp := range o.list {
				if why := validateSkillPath(sp, true); why != "" {
					out = append(out, n.problem(RuleDispatchHint, "DisableSkills: %s", why))
				}
			}
		case dispatchForkFrom:
			if o.forkFrom == nil {
				out = append(out, n.problem(RuleDispatchHint, "nil ForkFrom upstream state"))
			}
		case dispatchNotesFile:
			if why := validateNotesFileName(o.value); why != "" {
				out = append(out, n.problem(RuleDispatchHint, "%s", why))
			}
		default:
			out = append(out, n.problem(RuleDispatchHint, "zero DispatchOption"))
		}
	}
	for _, r := range canonicalToolList(allowed) {
		if slices.Contains(disallowed, r) {
			out = append(out, n.problem(RuleDispatchHint, "tool rule %q cannot appear in both AllowedTools and DisallowedTools", r))
		}
	}
	if seen[dispatchNoMCP] && !seen[dispatchMCPConfig] && seen[dispatchMinMCPTools] {
		out = append(out, n.problem(RuleDispatchHint, "RequireMCPTools cannot be combined with NoMCP without MCPConfig"))
	}
	if seen[dispatchNoSkills] && seen[dispatchDisableSkills] {
		out = append(out, n.problem(RuleDispatchHint, "DisableSkills cannot be combined with NoSkills"))
	}
	if fam := hintsOf(opts).Family; fam != "" && fam != FamilyOther {
		if hl := harness.HeadlessFor(string(fam)); hl != nil {
			for _, r := range canonicalToolList(allowed) {
				if err := hl.ValidateToolRule(r); err != nil {
					out = append(out, n.problem(RuleDispatchHint, "AllowedTools for %s: %v", fam, err))
				}
			}
			for _, r := range canonicalToolList(disallowed) {
				if err := hl.ValidateToolRule(r); err != nil {
					out = append(out, n.problem(RuleDispatchHint, "DisallowedTools for %s: %v", fam, err))
				}
			}
		}
	}
	return out
}

// lintCompositeDispatch checks DispatchOptions declared on a Map or SpawnGraph
// state, where only ForkFrom is permitted.
func lintCompositeDispatch(n *node, opts []DispatchOption) []Problem {
	out := lintDispatch(n, opts)
	for _, o := range opts {
		if o.field != 0 && o.field != dispatchForkFrom {
			out = append(out, n.problem(RuleDispatchHint, "%s state Dispatch only accepts ForkFrom, got %s", n.kind.kindName(), dispatchOptionText(o)))
		}
	}
	return out
}

// familyProblem is why f is not a family a state can run on: empty, or a
// named harness with no headless launch (harness.Headless). FamilyOther is
// resolved per run and always lints.
func familyProblem(f Family) string {
	switch {
	case f == "":
		return "empty family hint"
	case f == FamilyOther:
		return ""
	case string(f) != harness.Canonical(string(f)):
		return fmt.Sprintf("family %q is not a canonical harness name (want %q)", f, harness.Canonical(string(f)))
	case harness.HeadlessFor(string(f)) == nil:
		return fmt.Sprintf("family %q: harness %s has no headless launch (have: %s)", f, f, strings.Join(headlessNames(), ", "))
	}
	return ""
}

// headlessNames are the harnesses with a headless launch.
func headlessNames() []string {
	var out []string
	for _, n := range harness.Names() {
		if harness.HeadlessFor(n) != nil {
			out = append(out, n)
		}
	}
	return out
}
