package harness

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

// ParentVar is the environment entry the engine's spawn verb gives a headless
// child: "<coordinator harness>:<coordinator session>".
const ParentVar = "SUPER_WF_PARENT"

// ClaimVar names the claim token a headless child was started for.
const ClaimVar = "SUPER_WF_CLAIM"

// SettleFileVar names the settled marker file path watched by early-settle
// hooks (e.g. Claude PostToolUse) once wf done or terminal wf failed commits.
const SettleFileVar = "SUPER_WF_SETTLE_FILE"

func parentSession(v string) string {
	_, s, ok := strings.Cut(v, ":")
	if !ok {
		return ""
	}
	return s
}

func headlessChild(c Caller, own string, env Env) (Caller, bool) {
	parent := parentSession(env(ParentVar))
	if own == "" || parent == "" || parent == own {
		return c, false
	}
	c.Session, c.Agent, c.Is = parent, own, IsChild
	return c, true
}

// SupportLevel classifies how a headless CLI supports one launch or observation capability.
type SupportLevel uint8

const (
	// SupportUndeclared is the invalid zero value; rejected by validateHeadless.
	SupportUndeclared SupportLevel = iota
	// SupportNative means the CLI natively supports the capability in full.
	SupportNative
	// SupportPartial means the CLI supports a constrained subset (Reason required).
	SupportPartial
	// SupportUnsupported means the CLI has no support for the capability (Reason required).
	SupportUnsupported
)

// Capability pairs a SupportLevel with a human-readable explanation (required when non-native).
type Capability struct {
	Level  SupportLevel
	Reason string
}

// Native declares full native CLI support (with optional detail text).
func Native(detail ...string) Capability {
	var r string
	if len(detail) > 0 {
		r = detail[0]
	}
	return Capability{Level: SupportNative, Reason: r}
}

// Partial declares constrained native CLI support; reason must be non-empty.
func Partial(reason string) Capability {
	return Capability{Level: SupportPartial, Reason: reason}
}

// Unsupported declares that the CLI does not support this capability; reason must be non-empty.
func Unsupported(reason string) Capability {
	return Capability{Level: SupportUnsupported, Reason: reason}
}

// Supported reports whether Level is SupportNative or SupportPartial.
func (c Capability) Supported() bool {
	return c.Level == SupportNative || c.Level == SupportPartial
}

// HeadlessCapabilities is the explicit, exhaustive support matrix for a headless CLI.
// Every field MUST be non-zero (SupportUndeclared fails Register and completeness tests).
type HeadlessCapabilities struct {
	// MCP & tool/skill policy enforcement
	NoMCP           Capability
	MCPConfig       Capability
	AllowedTools    Capability
	DisallowedTools Capability
	BuiltinTools    Capability
	RequiredMCP     Capability
	NoSkills        Capability
	SkillIsolation  Capability

	// Confinement & profiles
	Sandbox         Capability
	Profile         Capability
	CapabilityHints Capability

	// Init health & tool inventory observation
	InitMCPStatus Capability
	InitToolList  Capability

	// Session lifecycle & auth
	SessionFork        Capability
	CrossModelFork     Capability
	EphemeralLeafForks Capability
	SessionResume      Capability
	EarlySettle        Capability
	LoginHomeEnv       Capability
	SubscriptionProof  Capability
}

// HeadlessEnvSpec describes a headless CLI's default binary and environment ownership.
type HeadlessEnvSpec struct {
	DefaultBin   string
	MinVersion   string
	IdentityVars []string
	BillingVars  []string
	LoginHomeVar string
}

// HeadlessLoginSpec describes a headless CLI's public login and subscription proof checks.
type HeadlessLoginSpec struct {
	Argv           []string
	LoggedIn       func(out []byte, exit int) bool
	SubscriptionOK func(out []byte, exit int) bool // nil iff Capabilities().SubscriptionProof is Unsupported
}

// PromptDeliverySpec describes headless prompt/submission transport constraints.
type PromptDeliverySpec struct {
	NoReadOnlyHeredoc bool
}

// UnsupportedOption describes one requested launch option that a headless CLI
// could not enforce (or could only partially enforce), surfaced by wf as
// DegradedHarnessCapability.
type UnsupportedOption struct {
	Feature string
	Reason  string
}

// LaunchDriver carries adapter-owned, non-secret driver configuration attached
// to a LaunchPlan when the headless child requires a bidirectional protocol
// session driven by the supervisor. Credentials MUST NEVER appear in Config;
// pass secrets via LaunchPlan.Env.
type LaunchDriver struct {
	Harness string          `json:"harness"`
	Kind    string          `json:"kind"`
	Config  json.RawMessage `json:"config,omitempty"`
}

// LaunchPlan is the command vector, extra environment bindings, optional
// protocol driver, and capability diagnostics built by Headless.BuildLaunch.
type LaunchPlan struct {
	Argv        []string
	Env         []string
	Driver      *LaunchDriver
	NoInitEvent bool // true when a fallback transport will not emit a byte-0 init event
	Unsupported []UnsupportedOption
}

// HeadlessDriveIO is the I/O bundle passed by the supervisor to
// Headless.DriveLaunch when LaunchPlan.Driver is non-nil.
type HeadlessDriveIO struct {
	Kind        string
	Config      json.RawMessage
	Brief       io.Reader      // prompt/brief file (.brief)
	ChildStdin  io.WriteCloser // pipe to child's stdin
	ChildStdout io.Reader      // pipe from child's stdout
	StreamOut   io.Writer      // normalized JSONL output (.stdout)
	Log         io.Writer      // diagnostic log (.stderr)
	SettledPath string         // early-settle marker path (<status>.settled), empty when disabled
	// OnInit, when non-nil, is called synchronously by the driver after
	// emitting the byte-0 init event to StreamOut and before starting the
	// model turn, passing the observed HeadlessInit reading directly.
	// Returning a non-nil error aborts before turn/start.
	OnInit func(HeadlessInit) error
}

// LaunchContext gives Headless.BuildLaunch access to the resolved executable,
// child environment, working directory, and read-only CLI probe runner.
// When RunCheck is nil, adapters build argv offline without spawning subprocesses.
type LaunchContext struct {
	Bin      string
	Env      []string
	Dir      string
	NoDriver bool // true when a custom HeadlessProcess cannot run LaunchPlan.Driver
	RunCheck func(argv, env []string, dir string) ([]byte, int)
}

// HeadlessSandbox selects the sandbox policy a headless CLI runs under where supported.
type HeadlessSandbox string

const (
	SandboxDefault          HeadlessSandbox = ""
	SandboxOff              HeadlessSandbox = "off"
	SandboxReadOnly         HeadlessSandbox = "read-only"
	SandboxWorkspaceWrite   HeadlessSandbox = "workspace-write"
	SandboxDangerFullAccess HeadlessSandbox = "danger-full-access"
	SandboxInherit          HeadlessSandbox = "inherit"
)

// ParseHeadlessSandbox parses a sandbox mode value.
func ParseHeadlessSandbox(s string) (HeadlessSandbox, error) {
	switch HeadlessSandbox(s) {
	case SandboxOff, SandboxReadOnly, SandboxWorkspaceWrite, SandboxDangerFullAccess, SandboxInherit:
		return HeadlessSandbox(s), nil
	default:
		return "", fmt.Errorf("unknown headless sandbox %q (want: off, read-only, workspace-write, danger-full-access, inherit)", s)
	}
}

// HeadlessSpawn is what a headless launch needs beyond the brief on stdin.
type HeadlessSpawn struct {
	Bin                string
	Model              string
	Effort             string
	Session            string
	Workspace          string
	StateDir           string
	WF                 string
	Writable           bool
	Network            bool
	Shell              bool
	Browser            bool
	Seed               bool
	ForkOf             string
	ResumeOf           string
	Ephemeral          bool
	NoMCP              bool
	MCPConfig          string
	ExtraAllowedTools  []string
	DisallowedTools    []string
	BuiltinTools       []string
	MinMCPTools        map[string]int
	NoSkills           bool
	DisabledSkillPaths []string
	Sandbox            HeadlessSandbox
	Profile            string
	SettledPath        string
}

// HeadlessToolPolicy is the subset of wf.ToolPolicy passed into Headless.ToolPrefixKey
// so each harness hashes only the knobs that alter its prompt tool-definition prefix.
type HeadlessToolPolicy struct {
	NoMCP              bool
	MCPConfig          string
	AllowedTools       []string
	DisallowedTools    []string
	BuiltinTools       []string
	NoSkills           bool
	DisabledSkillPaths []string
}

// ForkMeta describes static properties of a headless CLI's session fork capability.
type ForkMeta struct {
	ProbeArgs          []string
	CrossModel         bool
	WritableFork       bool
	EphemeralLeafForks bool
	CumulativeTokens   bool
	CumulativeCost     bool
}

// Forker implements headless session forking and optional cross-model bridge driving.
type Forker interface {
	Meta() ForkMeta
	SessionExists(env Env, workspace, sessionID string) bool
	Bridge() BridgeDriver // nil iff !Meta().CrossModel
}

// BridgeDriver supplies the 1-turn bridge stdin and stream verifier for cross-model forks.
type BridgeDriver interface {
	Prompt() string
	VerifyStream(stdout string) bool
}

// ResumeMeta describes static properties of a headless CLI's in-place session resume.
type ResumeMeta struct {
	ProbeArgs            []string
	CumulativeTokens     bool
	CumulativeCost       bool
	EphemeralUnresumable bool
}

// Resumer implements headless in-place session resume metadata.
type Resumer interface {
	Meta() ResumeMeta
}

// Headless is the complete, unified contract for an adapter whose CLI can run a
// workflow unit as a supervised headless child process.
type Headless interface {
	EnvSpec() HeadlessEnvSpec
	Capabilities() HeadlessCapabilities
	CheckVersion(out []byte, exit int) error
	LoginCheck(bin string) HeadlessLoginSpec
	ValidateModel(model string) error
	ValidateToolRule(rule string) error
	EffortLadder() []string
	PromptDelivery() PromptDeliverySpec

	SessionID(claim string) string
	ToolPrefixKey(p HeadlessToolPolicy) string
	BuildLaunch(ctx LaunchContext, req HeadlessSpawn) (LaunchPlan, error)
	DriveLaunch(ctx context.Context, io HeadlessDriveIO) error

	ReadStream(stdout string) HeadlessReading
	ReadTail(stdout string) HeadlessReading
	ReadInit(stdout string) HeadlessInit
	EnrichUsage(env Env, sessionID string, r *HeadlessReading)

	Fork() Forker    // nil iff Capabilities().SessionFork is Unsupported
	Resume() Resumer // nil iff Capabilities().SessionResume is Unsupported
}

func validateCapability(harnessName, field string, c Capability) error {
	switch c.Level {
	case SupportUndeclared:
		return fmt.Errorf("harness %q HeadlessCapabilities.%s is SupportUndeclared (0)", harnessName, field)
	case SupportNative:
		return nil
	case SupportPartial, SupportUnsupported:
		if strings.TrimSpace(c.Reason) == "" {
			return fmt.Errorf("harness %q HeadlessCapabilities.%s (%d) requires a non-empty Reason", harnessName, field, c.Level)
		}
		return nil
	default:
		return fmt.Errorf("harness %q HeadlessCapabilities.%s has unknown SupportLevel %d", harnessName, field, c.Level)
	}
}

func validateHeadless(name string, hl Headless) error {
	envSpec := hl.EnvSpec()
	if strings.TrimSpace(envSpec.DefaultBin) == "" {
		return fmt.Errorf("harness %q Headless.EnvSpec().DefaultBin is empty", name)
	}
	caps := hl.Capabilities()
	checks := []struct {
		field string
		cap   Capability
	}{
		{"NoMCP", caps.NoMCP},
		{"MCPConfig", caps.MCPConfig},
		{"AllowedTools", caps.AllowedTools},
		{"DisallowedTools", caps.DisallowedTools},
		{"BuiltinTools", caps.BuiltinTools},
		{"RequiredMCP", caps.RequiredMCP},
		{"NoSkills", caps.NoSkills},
		{"SkillIsolation", caps.SkillIsolation},
		{"Sandbox", caps.Sandbox},
		{"Profile", caps.Profile},
		{"CapabilityHints", caps.CapabilityHints},
		{"InitMCPStatus", caps.InitMCPStatus},
		{"InitToolList", caps.InitToolList},
		{"SessionFork", caps.SessionFork},
		{"CrossModelFork", caps.CrossModelFork},
		{"EphemeralLeafForks", caps.EphemeralLeafForks},
		{"SessionResume", caps.SessionResume},
		{"EarlySettle", caps.EarlySettle},
		{"LoginHomeEnv", caps.LoginHomeEnv},
		{"SubscriptionProof", caps.SubscriptionProof},
	}
	for _, chk := range checks {
		if err := validateCapability(name, chk.field, chk.cap); err != nil {
			return err
		}
	}
	if caps.InitToolList.Supported() && !caps.InitMCPStatus.Supported() {
		return fmt.Errorf("harness %q declares InitToolList supported without InitMCPStatus", name)
	}
	if (envSpec.LoginHomeVar != "") != caps.LoginHomeEnv.Supported() {
		return fmt.Errorf("harness %q LoginHomeVar (%q) contradicts Capabilities().LoginHomeEnv (%v)", name, envSpec.LoginHomeVar, caps.LoginHomeEnv.Supported())
	}
	login := hl.LoginCheck("")
	if len(login.Argv) == 0 || login.LoggedIn == nil {
		return fmt.Errorf("harness %q LoginCheck must return non-empty Argv and non-nil LoggedIn", name)
	}
	if (login.SubscriptionOK != nil) != caps.SubscriptionProof.Supported() {
		return fmt.Errorf("harness %q LoginCheck.SubscriptionOK (%v) contradicts Capabilities().SubscriptionProof (%v)", name, login.SubscriptionOK != nil, caps.SubscriptionProof.Supported())
	}
	fk := hl.Fork()
	if (fk != nil) != caps.SessionFork.Supported() {
		return fmt.Errorf("harness %q Fork() (%v) contradicts Capabilities().SessionFork (%v)", name, fk != nil, caps.SessionFork.Supported())
	}
	if fk == nil {
		if caps.CrossModelFork.Supported() {
			return fmt.Errorf("harness %q declares CrossModelFork supported with nil Fork()", name)
		}
		if caps.EphemeralLeafForks.Supported() {
			return fmt.Errorf("harness %q declares EphemeralLeafForks supported with nil Fork()", name)
		}
	} else {
		fm := fk.Meta()
		if fm.CrossModel != caps.CrossModelFork.Supported() {
			return fmt.Errorf("harness %q Fork().Meta().CrossModel (%v) contradicts Capabilities().CrossModelFork (%v)", name, fm.CrossModel, caps.CrossModelFork.Supported())
		}
		if (fk.Bridge() != nil) != fm.CrossModel {
			return fmt.Errorf("harness %q Fork().Bridge() (%v) contradicts Fork().Meta().CrossModel (%v)", name, fk.Bridge() != nil, fm.CrossModel)
		}
		if fm.EphemeralLeafForks != caps.EphemeralLeafForks.Supported() {
			return fmt.Errorf("harness %q Fork().Meta().EphemeralLeafForks (%v) contradicts Capabilities().EphemeralLeafForks (%v)", name, fm.EphemeralLeafForks, caps.EphemeralLeafForks.Supported())
		}
	}
	res := hl.Resume()
	if (res != nil) != caps.SessionResume.Supported() {
		return fmt.Errorf("harness %q Resume() (%v) contradicts Capabilities().SessionResume (%v)", name, res != nil, caps.SessionResume.Supported())
	}
	return nil
}

// HeadlessFor returns the named harness's Headless implementation, or nil when it has none.
func HeadlessFor(name string) Headless {
	a := For(Canonical(name))
	for range maxUnwrapDepth {
		if a == nil {
			return nil
		}
		if hl := a.Headless(); hl != nil {
			return hl
		}
		u, ok := a.(adapterUnwrapper)
		if !ok {
			return nil
		}
		a = u.Unwrap()
	}
	return nil
}

var canonicalEfforts = [...]string{"low", "medium", "high", "xhigh", "max"}

// EffortLadder returns the ordered reasoning-effort levels supported by the
// named harness (for headless launches when headless is true, otherwise for
// native subagent launches), or nil when the harness declares none.
func EffortLadder(name string, headless bool) []string {
	canon := Canonical(name)
	if headless {
		if hl := HeadlessFor(canon); hl != nil {
			if ladder := hl.EffortLadder(); ladder != nil {
				if len(ladder) == 0 {
					return nil
				}
				out := make([]string, len(ladder))
				copy(out, ladder)
				return out
			}
		}
	}
	tiers := For(canon).Tiers()
	if len(tiers) == 0 {
		return nil
	}
	var out []string
	for _, e := range canonicalEfforts {
		for _, tm := range tiers {
			if tm.Effort == e {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

// HeadlessLoginArgv returns hl's login check argv (with argv[0] replaced by bin
// when bin is non-empty) and its login predicate.
func HeadlessLoginArgv(hl Headless, bin string) ([]string, func([]byte, int) bool) {
	spec := hl.LoginCheck(bin)
	return spec.Argv, spec.LoggedIn
}

// HeadlessScrub returns every environment variable pattern scrubbed from
// headless children (every registered harness's markers, ParentVar, ClaimVar,
// SettleFileVar, and every headless harness's IdentityVars).
func HeadlessScrub() []string {
	registryRead.Store(true)
	out := append(MarkerNames(), ParentVar, ClaimVar, SettleFileVar)
	for _, a := range registry {
		if hl := a.Headless(); hl != nil {
			out = append(out, hl.EnvSpec().IdentityVars...)
		}
	}
	return out
}

// HeadlessBilling returns every headless harness's BillingVars in registry order.
func HeadlessBilling() []string {
	registryRead.Store(true)
	var out []string
	for _, a := range registry {
		if hl := a.Headless(); hl != nil {
			out = append(out, hl.EnvSpec().BillingVars...)
		}
	}
	return out
}

// HeadlessReserved returns every environment name a headless child's launch owns:
// HeadlessScrub, HeadlessBilling, and each headless harness's LoginHomeVar.
func HeadlessReserved() []string {
	out := append(HeadlessScrub(), HeadlessBilling()...)
	for _, a := range registry {
		if hl := a.Headless(); hl != nil {
			if homeVar := hl.EnvSpec().LoginHomeVar; homeVar != "" {
				out = append(out, homeVar)
			}
		}
	}
	return out
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func validateBasicHeadlessModel(model string) error {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return errors.New("headless model must not be empty")
	}
	if trimmed[0] == '-' {
		return fmt.Errorf("headless model %q must not start with '-'", model)
	}
	if trimmed != model || !utf8.ValidString(model) {
		return fmt.Errorf("headless model %q contains whitespace or invalid UTF-8", model)
	}
	for i := 0; i < len(model); i++ {
		if b := model[i]; b <= ' ' || b == 0x7f {
			return fmt.Errorf("headless model %q contains whitespace or control characters", model)
		}
	}
	return nil
}

func validateBasicToolRule(rule string) error {
	trimmed := strings.TrimSpace(rule)
	if trimmed == "" {
		return errors.New("tool rule must not be empty")
	}
	if trimmed[0] == '-' {
		return fmt.Errorf("tool rule %q must not start with '-'", rule)
	}
	if !utf8.ValidString(rule) {
		return fmt.Errorf("tool rule %q contains invalid UTF-8", rule)
	}
	for i := 0; i < len(rule); i++ {
		if b := rule[i]; b < 0x20 || b == 0x7f {
			return fmt.Errorf("tool rule %q contains control characters", rule)
		}
	}
	return nil
}

// --- Codex Headless implementation ---

type codexHeadless struct{}

type codexForker struct{}

type codexBridge struct{}

type codexResumer struct{}

func (codexBridge) Prompt() string                  { return codexBridgePrompt() }
func (codexBridge) VerifyStream(stdout string) bool { return codexBridgeOK(stdout) }

func (codexForker) Meta() ForkMeta {
	return ForkMeta{
		ProbeArgs:          []string{"exec", "fork", "--help"},
		CrossModel:         true,
		WritableFork:       true,
		EphemeralLeafForks: true,
		CumulativeTokens:   true,
		CumulativeCost:     false,
	}
}

func (codexForker) SessionExists(env Env, workspace, sessionID string) bool {
	return codexSessionExists(env, workspace, sessionID)
}

func (codexForker) Bridge() BridgeDriver { return codexBridge{} }

func (codexResumer) Meta() ResumeMeta {
	return ResumeMeta{
		ProbeArgs:            []string{"exec", "resume", "--help"},
		CumulativeTokens:     true,
		CumulativeCost:       false,
		EphemeralUnresumable: true,
	}
}

func (codexHeadless) EnvSpec() HeadlessEnvSpec {
	return HeadlessEnvSpec{
		DefaultBin:   "codex",
		IdentityVars: []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CODEX_TOOL_CALL_ID", "CODEX_CI", "CODEX_SANDBOX*"},
		BillingVars:  []string{"CODEX_API_KEY", "OPENAI_API_KEY"},
		LoginHomeVar: "CODEX_HOME",
	}
}

func (codexHeadless) Capabilities() HeadlessCapabilities {
	return HeadlessCapabilities{
		NoMCP:              Native("disables each configured server from codex mcp list --json via -c mcp_servers.<name>.enabled=false"),
		MCPConfig:          Partial("translates stdio and streamable-HTTP servers from MCP JSON into -c mcp_servers.<name>={...} TOML overrides"),
		AllowedTools:       Partial("supports MCP rules (mcp__<server>__<tool>) via -c mcp_servers.<server>.enabled_tools; built-in tool rules are unsupported"),
		DisallowedTools:    Partial("supports MCP rules (mcp__<server>__<tool> / mcp__<server>__*) via -c mcp_servers.<server>.disabled_tools/enabled=false; built-in tool rules are unsupported"),
		BuiltinTools:       Unsupported("codex CLI has no built-in tool allowlist flag"),
		RequiredMCP:        Native("passes -c mcp_servers.<name>.required=true and verifies per-server tool counts via app-server byte-0 init (codex exec fallback enforces startup only)"),
		NoSkills:           Unsupported("codex CLI has no stable blanket skill-disable flag; use DisableSkills for per-path skills.config"),
		SkillIsolation:     Native("disables named SKILL.md paths via -c skills.config=[{path=...,enabled=false}]"),
		Sandbox:            Native("passes -s or -c sandbox_mode=... (and SandboxPolicy on app-server); defaults to danger-full-access"),
		Profile:            Native("passes -p <profile> via codex exec --json fallback (codex app-server rejects --profile)"),
		CapabilityHints:    Unsupported("codex headless does not map wf.Network, wf.Shell, or wf.Browser hints to CLI flags"),
		InitMCPStatus:      Native("codex app-server --stdio emits normalized byte-0 init from mcpServerStatus/list (older binaries or --headless-profile fall back to codex exec --json without init visibility)"),
		InitToolList:       Native("codex app-server --stdio emits observed MCP tools and per-server tool counts from mcpServerStatus/list (codex exec fallback omits tool inventory)"),
		SessionFork:        Native("passes codex exec fork <id>"),
		CrossModelFork:     Native("supports cross-model and cross-effort forks with 1-turn bridge"),
		EphemeralLeafForks: Native("passes --ephemeral on leaf forks to preserve parent prompt_cache_key"),
		SessionResume:      Native("passes codex exec resume <id>"),
		EarlySettle:        Native("app-server driver interrupts the turn cleanly when the settled marker is present; codex exec falls back to natural turn end"),
		LoginHomeEnv:       Native("isolated via CODEX_HOME"),
		SubscriptionProof:  Native("verifies ChatGPT subscription login via codex login status"),
	}
}

func (codexHeadless) CheckVersion([]byte, int) error { return nil }

var codexSubscription = []byte("Logged in using ChatGPT")

func codexSubscriptionLogin(out []byte, exit int) bool {
	if exit != 0 {
		return false
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if bytes.Equal(bytes.TrimSpace(sc.Bytes()), codexSubscription) {
			return true
		}
	}
	return false
}

func (codexHeadless) LoginCheck(bin string) HeadlessLoginSpec {
	exe := cmp.Or(bin, "codex")
	return HeadlessLoginSpec{
		Argv:           []string{exe, "login", "status"},
		LoggedIn:       func(_ []byte, exit int) bool { return exit == 0 },
		SubscriptionOK: codexSubscriptionLogin,
	}
}

func (codexHeadless) ValidateModel(model string) error   { return validateBasicHeadlessModel(model) }
func (codexHeadless) ValidateToolRule(rule string) error { return validateBasicToolRule(rule) }
func (codexHeadless) EffortLadder() []string             { return nil }
func (codexHeadless) PromptDelivery() PromptDeliverySpec { return PromptDeliverySpec{} }
func (codexHeadless) SessionID(string) string            { return "" }
func (codexHeadless) ToolPrefixKey(p HeadlessToolPolicy) string {
	return codexToolPrefixKey(p)
}

func (h codexHeadless) BuildLaunch(ctx LaunchContext, req HeadlessSpawn) (LaunchPlan, error) {
	bin := cmp.Or(req.Bin, "codex")
	useAppServer, err := selectCodexTransport(ctx, req, bin)
	if err != nil {
		return LaunchPlan{}, err
	}
	mcpArgs, mcpEnv, unsup := buildCodexMCPAndSkillArgs(ctx, req, bin, useAppServer)
	caps := h.Capabilities()
	if req.Network || req.Shell || req.Browser {
		unsup = append(unsup, UnsupportedOption{Feature: "capability-hints", Reason: caps.CapabilityHints.Reason})
	}
	if useAppServer {
		return buildCodexAppServerLaunchPlan(bin, req, mcpArgs, mcpEnv, unsup)
	}

	if req.ResumeOf != "" {
		argv := []string{bin, "exec"}
		if req.Profile != "" {
			argv = append(argv, "-p", req.Profile)
		}
		if req.Writable && req.Workspace != "" {
			argv = append(argv, "-C", req.Workspace, "--add-dir", req.StateDir)
		} else {
			argv = append(argv, "-C", req.StateDir)
		}
		argv = append(argv, "resume", "--skip-git-repo-check")
		switch req.Sandbox {
		case SandboxInherit:
		case SandboxReadOnly, SandboxWorkspaceWrite:
			argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(req.Sandbox)))
		default:
			argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(SandboxDangerFullAccess)))
		}
		argv = append(argv, "-c", `approval_policy="never"`)
		argv = append(argv, mcpArgs...)
		if req.Model != "" {
			argv = append(argv, "-m", req.Model)
		}
		if req.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+req.Effort)
		}
		return LaunchPlan{Argv: append(argv, "--json", req.ResumeOf, "-"), Env: mcpEnv, NoInitEvent: true, Unsupported: unsup}, nil
	}
	if req.ForkOf != "" {
		argv := []string{bin, "exec"}
		if req.Profile != "" {
			argv = append(argv, "-p", req.Profile)
		}
		if !req.Seed && req.Writable && req.Workspace != "" {
			argv = append(argv, "-C", req.Workspace, "--add-dir", req.StateDir)
		} else {
			argv = append(argv, "-C", req.StateDir)
		}
		argv = append(argv, "fork", "--skip-git-repo-check")
		if req.Seed {
			if req.Sandbox != SandboxInherit {
				argv = append(argv, "-c", `sandbox_mode="read-only"`)
			}
		} else {
			switch req.Sandbox {
			case SandboxInherit:
			case SandboxReadOnly, SandboxWorkspaceWrite:
				argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(req.Sandbox)))
			default:
				argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(SandboxDangerFullAccess)))
			}
		}
		argv = append(argv, "-c", `approval_policy="never"`)
		argv = append(argv, mcpArgs...)
		if req.Model != "" {
			argv = append(argv, "-m", req.Model)
		}
		if req.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+req.Effort)
		}
		if !req.Seed && req.Ephemeral {
			argv = append(argv, "--ephemeral")
		}
		return LaunchPlan{Argv: append(argv, "--json", req.ForkOf, "-"), Env: mcpEnv, NoInitEvent: true, Unsupported: unsup}, nil
	}
	if req.Seed {
		argv := []string{bin, "exec", "--skip-git-repo-check"}
		if req.Sandbox != SandboxInherit {
			argv = append(argv, "-s", string(SandboxReadOnly))
		}
		if req.Profile != "" {
			argv = append(argv, "-p", req.Profile)
		}
		argv = append(argv, "-c", `approval_policy="never"`)
		argv = append(argv, mcpArgs...)
		argv = append(argv, "-C", req.StateDir)
		if req.Model != "" {
			argv = append(argv, "-m", req.Model)
		}
		if req.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+req.Effort)
		}
		return LaunchPlan{Argv: append(argv, "--json", "-"), Env: mcpEnv, NoInitEvent: true, Unsupported: unsup}, nil
	}
	argv := []string{bin, "exec", "--skip-git-repo-check"}
	switch req.Sandbox {
	case SandboxInherit:
	case SandboxReadOnly, SandboxWorkspaceWrite:
		argv = append(argv, "-s", string(req.Sandbox))
	default:
		argv = append(argv, "-s", string(SandboxDangerFullAccess))
	}
	if req.Profile != "" {
		argv = append(argv, "-p", req.Profile)
	}
	argv = append(argv, "-c", `approval_policy="never"`)
	argv = append(argv, mcpArgs...)
	if req.Writable && req.Workspace != "" {
		argv = append(argv, "-C", req.Workspace, "--add-dir", req.StateDir)
	} else {
		argv = append(argv, "-C", req.StateDir)
	}
	if req.Model != "" {
		argv = append(argv, "-m", req.Model)
	}
	if req.Effort != "" {
		argv = append(argv, "-c", "model_reasoning_effort="+req.Effort)
	}
	return LaunchPlan{Argv: append(argv, "--json", "-"), Env: mcpEnv, NoInitEvent: true, Unsupported: unsup}, nil
}

func (codexHeadless) DriveLaunch(ctx context.Context, dio HeadlessDriveIO) error {
	return driveCodexLaunch(ctx, dio)
}

func (codexHeadless) ReadStream(stdout string) HeadlessReading { return codexHeadlessRead(stdout) }
func (codexHeadless) ReadTail(stdout string) HeadlessReading   { return codexHeadlessReadTail(stdout) }
func (codexHeadless) ReadInit(stdout string) HeadlessInit      { return codexHeadlessReadInit(stdout) }
func (codexHeadless) EnrichUsage(env Env, sessionID string, r *HeadlessReading) {
	if r == nil || sessionID == "" {
		return
	}
	codexEnrichUsage(env, sessionID, r)
}
func (codexHeadless) Fork() Forker    { return codexForker{} }
func (codexHeadless) Resume() Resumer { return codexResumer{} }

// --- Claude Headless implementation ---

type claudeHeadless struct{}

type claudeForker struct{}

type claudeBridge struct{}

type claudeResumer struct{}

func (claudeBridge) Prompt() string                  { return claudeBridgePrompt() }
func (claudeBridge) VerifyStream(stdout string) bool { return claudeBridgeOK(stdout) }

func (claudeForker) Meta() ForkMeta {
	return ForkMeta{
		CrossModel:         true,
		WritableFork:       true,
		EphemeralLeafForks: false,
		CumulativeTokens:   false,
		CumulativeCost:     true,
	}
}

func (claudeForker) SessionExists(env Env, workspace, sessionID string) bool {
	return claudeSessionExists(env, workspace, sessionID)
}

func (claudeForker) Bridge() BridgeDriver { return claudeBridge{} }

func (claudeResumer) Meta() ResumeMeta {
	return ResumeMeta{
		CumulativeTokens:     false,
		CumulativeCost:       true,
		EphemeralUnresumable: false,
	}
}

func (claudeHeadless) EnvSpec() HeadlessEnvSpec {
	return HeadlessEnvSpec{
		DefaultBin: "claude",
		IdentityVars: []string{
			"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_*",
			"CLAUDE_CODE_MESSAGING_*", "CLAUDE_CODE_CHILD_*",
			"CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_PLUGIN_DIRS", "CLAUDE_PID", "CLAUDE_EFFORT",
		},
		BillingVars:  []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX"},
		LoginHomeVar: "CLAUDE_CONFIG_DIR",
	}
}

func (claudeHeadless) Capabilities() HeadlessCapabilities {
	return HeadlessCapabilities{
		NoMCP:              Native("passes --strict-mcp-config"),
		MCPConfig:          Native("passes --mcp-config <file>"),
		AllowedTools:       Native("appends rules to --allowedTools"),
		DisallowedTools:    Native("passes --disallowedTools"),
		BuiltinTools:       Native(`passes --tools <csv> (or --tools "" for none)`),
		RequiredMCP:        Native("verifies connected MCP servers and per-server minimum tool counts from system/init"),
		NoSkills:           Native("passes --disable-slash-commands"),
		SkillIsolation:     Unsupported("claude -p has no per-path skill disable flag; use NoSkills for --disable-slash-commands"),
		Sandbox:            Partial("maps off/danger-full-access (default) to --dangerously-skip-permissions, workspace-write to --permission-mode auto/dontAsk with scoped --allowedTools, and read-only to --permission-mode dontAsk without workspace writes; claude -p has no OS sandbox flag"),
		Profile:            Unsupported("claude -p has no configuration profile flag"),
		CapabilityHints:    Unsupported("claude -p does not map wf.Network, wf.Shell, or wf.Browser hints to CLI flags"),
		InitMCPStatus:      Native("byte-0 system/init reports per-server mcp_servers connection status"),
		InitToolList:       Native("byte-0 system/init reports full observed tools array and per-server tool counts"),
		SessionFork:        Native("passes --resume <id> --fork-session"),
		CrossModelFork:     Native("supports cross-model and cross-effort forks with 1-turn guarded bridge"),
		EphemeralLeafForks: Unsupported("claude -p forks preserve prompt cache without an ephemeral mode flag"),
		SessionResume:      Native("passes --resume <id>"),
		EarlySettle:        Native("PostToolUse Bash hook stops before the next model turn when the settled marker is present"),
		LoginHomeEnv:       Native("isolated via CLAUDE_CONFIG_DIR"),
		SubscriptionProof:  Native("verifies claude.ai subscription login via claude auth status"),
	}
}

func (claudeHeadless) CheckVersion([]byte, int) error { return nil }

const claudeSubscription = "claude.ai"

type claudeAuth struct {
	LoggedIn   bool   `json:"loggedIn"`
	AuthMethod string `json:"authMethod"`
}

func claudeAuthStatus(out []byte, exit int) (claudeAuth, bool) {
	if exit != 0 {
		return claudeAuth{}, false
	}
	s, ok := parseClaudeAuth(out)
	return s, ok && s.LoggedIn
}

func parseClaudeAuth(out []byte) (claudeAuth, bool) {
	var s claudeAuth
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return s, false
	}
	if json.Unmarshal(trimmed, &s) == nil {
		return s, true
	}
	for i := range trimmed {
		if trimmed[i] != '{' {
			continue
		}
		var cand claudeAuth
		if json.NewDecoder(bytes.NewReader(trimmed[i:])).Decode(&cand) == nil {
			return cand, true
		}
	}
	return s, false
}

func (claudeHeadless) LoginCheck(bin string) HeadlessLoginSpec {
	exe := cmp.Or(bin, "claude")
	return HeadlessLoginSpec{
		Argv: []string{exe, "auth", "status"},
		LoggedIn: func(out []byte, exit int) bool {
			_, ok := claudeAuthStatus(out, exit)
			return ok
		},
		SubscriptionOK: func(out []byte, exit int) bool {
			s, ok := claudeAuthStatus(out, exit)
			return ok && s.AuthMethod == claudeSubscription
		},
	}
}

func (claudeHeadless) ValidateModel(model string) error   { return validateBasicHeadlessModel(model) }
func (claudeHeadless) ValidateToolRule(rule string) error { return validateBasicToolRule(rule) }
func (claudeHeadless) EffortLadder() []string             { return nil }
func (claudeHeadless) PromptDelivery() PromptDeliverySpec {
	return PromptDeliverySpec{NoReadOnlyHeredoc: true}
}
func (claudeHeadless) SessionID(string) string { return newUUID() }

func claudeToolPrefixKey(p HeadlessToolPolicy) string {
	disallowed := canonicalSortedNonEmpty(p.DisallowedTools)
	builtin := canonicalSortedNonEmpty(p.BuiltinTools)
	if len(builtin) == 1 && builtin[0] == form.BuiltinToolsDefault {
		builtin = nil
	}
	if !p.NoMCP && p.MCPConfig == "" && len(disallowed) == 0 && len(builtin) == 0 && !p.NoSkills {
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
	writeList := func(label string, items []string) {
		if len(items) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(label)
		b.WriteString("=[")
		for i, r := range items {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(r))
		}
		b.WriteByte(']')
	}
	writeList("disallowed-tools", disallowed)
	writeList("builtin-tools", builtin)
	if p.NoSkills {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("no-skills")
	}
	return b.String()
}

func (claudeHeadless) ToolPrefixKey(p HeadlessToolPolicy) string { return claudeToolPrefixKey(p) }

func (h claudeHeadless) BuildLaunch(_ LaunchContext, req HeadlessSpawn) (LaunchPlan, error) {
	bin := cmp.Or(req.Bin, "claude")
	caps := h.Capabilities()
	var unsup []UnsupportedOption
	if req.Profile != "" {
		unsup = append(unsup, UnsupportedOption{Feature: "profile", Reason: caps.Profile.Reason})
	}
	if req.Network || req.Shell || req.Browser {
		unsup = append(unsup, UnsupportedOption{Feature: "capability-hints", Reason: caps.CapabilityHints.Reason})
	}
	if req.Ephemeral {
		unsup = append(unsup, UnsupportedOption{Feature: "ephemeral", Reason: caps.EphemeralLeafForks.Reason})
	}
	if len(req.DisabledSkillPaths) > 0 {
		unsup = append(unsup, UnsupportedOption{Feature: "skill-isolation", Reason: caps.SkillIsolation.Reason})
	}

	argv := []string{bin, "-p"}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	if req.Effort != "" {
		argv = append(argv, "--effort", req.Effort)
	}
	switch {
	case req.ResumeOf != "":
		argv = append(argv, "--resume", req.ResumeOf)
	case req.ForkOf != "":
		argv = append(argv, "--resume", req.ForkOf, "--fork-session")
		if req.Session != "" {
			argv = append(argv, "--session-id", req.Session)
		}
	default:
		if req.Session != "" {
			argv = append(argv, "--session-id", req.Session)
		}
	}
	if req.Seed || req.ForkOf != "" {
		argv = append(argv, "--exclude-dynamic-system-prompt-sections")
	}
	if req.NoMCP {
		argv = append(argv, "--strict-mcp-config")
	}
	if req.MCPConfig != "" {
		argv = append(argv, "--mcp-config", req.MCPConfig)
	}
	if builtin := canonicalSortedNonEmpty(req.BuiltinTools); len(builtin) > 0 {
		var arg string
		switch {
		case len(builtin) == 1 && builtin[0] == form.BuiltinToolsNone:
			arg = ""
		case len(builtin) == 1 && builtin[0] == form.BuiltinToolsDefault:
			arg = form.BuiltinToolsDefault
		default:
			arg = form.FormatBuiltinToolsFlag(builtin)
		}
		argv = append(argv, "--tools", arg)
	}
	if req.NoSkills {
		argv = append(argv, "--disable-slash-commands")
	}
	if len(req.DisallowedTools) > 0 {
		argv = append(argv, "--disallowedTools")
		argv = append(argv, req.DisallowedTools...)
	}
	if req.Seed {
		return LaunchPlan{
			Argv: append(argv, "--settings", claudeSeedSettings, "--include-hook-events", "--input-format", "stream-json",
				"--permission-mode", "dontAsk", "--add-dir", req.StateDir, "--output-format", "stream-json", "--verbose",
				"--allowedTools", "Grep("+claudeSeedNowhere+")", "Glob("+claudeSeedNowhere+")"),
			Unsupported: unsup,
		}, nil
	}
	allowWorkspaceWrites := req.Writable && req.Sandbox != SandboxReadOnly
	switch req.Sandbox {
	case SandboxWorkspaceWrite, SandboxInherit:
		mode := "dontAsk"
		if req.Writable {
			mode = "auto"
		}
		argv = append(argv, "--permission-mode", mode)
	case SandboxReadOnly:
		argv = append(argv, "--permission-mode", "dontAsk")
	default:
		argv = append(argv, "--dangerously-skip-permissions")
	}
	var launchEnv []string
	if req.SettledPath != "" {
		argv = append(argv, "--settings", claudeSettleSettings)
		launchEnv = append(launchEnv, SettleFileVar+"="+req.SettledPath)
	}
	argv = append(argv, "--add-dir", req.StateDir, "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--allowedTools")
	if req.WF != "" {
		argv = append(argv, "Bash("+req.WF+" *)")
	}
	if req.Workspace != "" {
		argv = append(argv, "Bash(cd "+req.Workspace+" *)")
	}
	abs := "/" + req.StateDir
	argv = append(argv, "Read", "Grep", "Glob", "Write("+abs+"/**)", "Edit("+abs+"/**)")
	if allowWorkspaceWrites && req.Workspace != "" {
		wsAbs := "/" + req.Workspace
		argv = append(argv, "Write("+wsAbs+"/**)", "Edit("+wsAbs+"/**)")
	}
	return LaunchPlan{
		Argv:        append(argv, req.ExtraAllowedTools...),
		Env:         launchEnv,
		Unsupported: unsup,
	}, nil
}

func (claudeHeadless) DriveLaunch(context.Context, HeadlessDriveIO) error {
	return errors.New("claude headless does not use a supervisor protocol driver")
}
func (claudeHeadless) ReadStream(stdout string) HeadlessReading { return claudeHeadlessRead(stdout) }
func (claudeHeadless) ReadTail(stdout string) HeadlessReading   { return claudeHeadlessReadTail(stdout) }
func (claudeHeadless) ReadInit(stdout string) HeadlessInit      { return claudeHeadlessReadInit(stdout) }
func (claudeHeadless) EnrichUsage(Env, string, *HeadlessReading) {
}
func (claudeHeadless) Fork() Forker    { return claudeForker{} }
func (claudeHeadless) Resume() Resumer { return claudeResumer{} }

var _ = []Headless{claudeHeadless{}, codexHeadless{}, agyHeadless{}}

// ScrubbedEnv is environ without the entries whose name matches one of
// names (a trailing * matches a prefix).
func ScrubbedEnv(environ []string, names []string) []string {
	var out []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, n := range names {
			if p, ok := strings.CutSuffix(n, "*"); ok && strings.HasPrefix(k, p) || k == n {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}
