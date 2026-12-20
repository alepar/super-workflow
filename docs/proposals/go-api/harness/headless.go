package harness

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
)

// ParentVar is the environment entry the engine's spawn verb gives a headless
// child: "<coordinator harness>:<coordinator session>". A child's own CLI
// starts a fresh top-level session whose environment cannot tell it from a
// coordinator (a headless codex exec shell has CODEX_THREAD_ID equal to
// CODEX_SESSION_ID), so an adapter that reads this entry calls the caller
// that coordinator's child. pi's SUPER_PI_PARENT is the same idea, kept for
// its own spawn line.
const ParentVar = "SUPER_WF_PARENT"

// ClaimVar names the claim token a headless child was started for.
const ClaimVar = "SUPER_WF_CLAIM"

// parentSession is the coordinator session a ParentVar value names: the text
// after the first colon; "" when the value has none.
func parentSession(v string) string {
	_, s, ok := strings.Cut(v, ":")
	if !ok {
		return ""
	}
	return s
}

// headlessChild is the Caller of a headless child: own is its own session
// (its agent id), parent the coordinator's. ok is false when env carries no
// usable ParentVar or the parent is the caller itself.
func headlessChild(c Caller, own string, env Env) (Caller, bool) {
	parent := parentSession(env(ParentVar))
	if own == "" || parent == "" || parent == own {
		return c, false
	}
	c.Session, c.Agent, c.Is = parent, own, IsChild
	return c, true
}

// HeadlessSandbox selects the sandbox policy a headless CLI runs under where
// supported (Codex's -s / --sandbox). The zero value uses the adapter's
// built-in default (workspace-write for Codex).
type HeadlessSandbox string

const (
	// SandboxDefault uses the adapter's built-in sandbox default.
	SandboxDefault HeadlessSandbox = ""
	// SandboxReadOnly confines the child to read-only access.
	SandboxReadOnly HeadlessSandbox = "read-only"
	// SandboxWorkspaceWrite confines writes to the child's workspace roots.
	SandboxWorkspaceWrite HeadlessSandbox = "workspace-write"
	// SandboxDangerFullAccess disables sandbox write/network confinement.
	SandboxDangerFullAccess HeadlessSandbox = "danger-full-access"
	// SandboxInherit omits the CLI's sandbox flag so the child inherits the
	// sandbox policy from its login home or named Profile.
	SandboxInherit HeadlessSandbox = "inherit"
)

// ParseHeadlessSandbox parses a sandbox mode value.
func ParseHeadlessSandbox(s string) (HeadlessSandbox, error) {
	switch HeadlessSandbox(s) {
	case SandboxReadOnly, SandboxWorkspaceWrite, SandboxDangerFullAccess, SandboxInherit:
		return HeadlessSandbox(s), nil
	default:
		return "", fmt.Errorf("unknown headless sandbox %q (want: read-only, workspace-write, danger-full-access, inherit)", s)
	}
}

// HeadlessSpawn is what a headless launch needs beyond the brief, which goes
// on the child's stdin.
type HeadlessSpawn struct {
	// Bin, when set, overrides the CLI executable name (argv[0]) in place
	// of the adapter's default (a bare name on PATH or an absolute path).
	Bin       string
	Model     string
	Effort    string
	Session   string // the session id the launch names; "" when the CLI picks its own
	Workspace string // the run's workspace: the child reads it
	StateDir  string // the run's state dir: the child writes its result under it
	WF        string // the workflow binary the brief's commands run
	// Writable asks for a child that changes the workspace (an implementer):
	// it writes there and runs commands under its CLI's own automatic
	// permission mode. False is the read-mostly child, which writes only
	// under the state dir.
	Writable bool
	// Network, Shell, and Browser forward the state's capability dispatch
	// hints (wf.Network, wf.Shell, wf.Browser) to adapters that map them.
	Network bool
	Shell   bool
	Browser bool
	// Seed marks the launch of a bridge session: a 1-turn fork that replays
	// an upstream session under a different model or reasoning effort
	// (HeadlessProfile.Fork). Its stdin is HeadlessFork.BridgePrompt, and
	// Session names it. The launch must leave the session unable to run any
	// tool, Writable or not.
	Seed bool
	// ForkOf, when set, is the upstream or bridge session to fork: the launch
	// starts the child as a copy of that session, with Session as the copy's
	// own id, and the prompt on stdin as its next turn. Only set for a harness
	// whose HeadlessProfile.Fork is set.
	ForkOf string
	// ResumeOf, when set, is the existing session ID to resume in place: the
	// launch continues that session directly (never forking a new session ID)
	// with the continuation prompt on stdin. Mutually exclusive with Seed and
	// ForkOf. Only set for a harness whose HeadlessProfile.Resume is set.
	ResumeOf string
	// NoMCP disables login-home MCP servers on the headless child where
	// the CLI supports it (Claude's --strict-mcp-config, Codex's
	// -c mcp_servers={}).
	NoMCP bool
	// MCPConfig, when set, is an absolute path to an MCP config file
	// passed to the child CLI where supported (Claude's --mcp-config).
	// Combined with NoMCP, only the servers in MCPConfig are loaded.
	MCPConfig string
	// ExtraAllowedTools are additional tool permission rules appended to
	// the adapter's default allow list where supported (Claude's
	// --allowedTools). Ignored on Seed launches.
	ExtraAllowedTools []string
	// DisallowedTools are tool permission rules explicitly denied on the
	// headless child where supported (Claude's --disallowedTools).
	DisallowedTools []string
	// Sandbox overrides the CLI's sandbox policy where supported (Codex's
	// -s). SandboxDefault uses the adapter's default; SandboxInherit omits
	// -s so the child inherits its login home or Profile policy.
	Sandbox HeadlessSandbox
	// Profile selects a named CLI configuration profile where supported
	// (Codex's -p / --profile).
	Profile string
	// Ephemeral, when set on a non-seed, non-resumed forked launch whose own
	// session will not be forked downstream, tells CLIs that need it (Codex's
	// --ephemeral) not to persist a rollout file so they preserve the parent
	// session's prompt_cache_key. Ignored on fresh, Seed, and ResumeOf launches.
	Ephemeral bool
}

// HeadlessFork is how a CLI starts sibling children as copies of one seed,
// bridge, or upstream session, so that each reads from cache what the parent
// already sent. HeadlessArgv launches seeds/bridges (HeadlessSpawn.Seed) and
// forked children (HeadlessSpawn.ForkOf).
type HeadlessFork struct {
	// ProbeArgs, when non-empty, are arguments passed to the resolved CLI
	// executable (for example []string{"exec", "fork", "--help"}) to verify
	// that the installed CLI version supports session forking before starting
	// a bridge or forked child. Exit status 0 confirms support; any other exit
	// falls back cleanly to non-forked launches.
	ProbeArgs []string
	// BridgePrompt, when non-nil, is the stdin of a 1-turn cross-model
	// bridge launch (HeadlessSpawn.Seed && HeadlessSpawn.ForkOf != "").
	BridgePrompt func() string
	// BridgeOK reads the whole stdout stream a 1-turn bridge launch wrote,
	// at path stdout: whether it ended cleanly after one turn and called no
	// tool.
	BridgeOK func(stdout string) bool
	// CrossModel reports whether the CLI can fork an existing session under
	// a different model or reasoning effort.
	CrossModel bool
	// WritableFork reports whether the CLI safely supports Writable forked
	// children without weakening read-mostly workspace isolation.
	WritableFork bool
	// CumulativeForkTokens reports whether a forked session's stdout token
	// counters include tokens accumulated by its parent lineage.
	CumulativeForkTokens bool
	// CumulativeForkCost reports whether a forked session's cumulative
	// reported CostUSD (when HeadlessReading.CumulativeCost is true)
	// includes cost accumulated by its parent lineage.
	CumulativeForkCost bool
	// SessionExists, when non-nil, reports whether sessionID exists on disk in
	// the CLI's session store for the child environment env and workspace.
	// Checked before launching a forked child or cross-model bridge so a missing
	// parent session falls back to a fresh launch (FORKED=false).
	SessionExists func(env Env, workspace, sessionID string) bool
	// EphemeralLeafForks reports whether the engine should mark leaf forked
	// launches (forked children that are neither downstream ForkFrom targets
	// nor retry-forkable) with HeadlessSpawn.Ephemeral by default so the CLI
	// preserves the parent's prompt-cache routing key (Codex's --ephemeral).
	// Harnesses whose persisted forks already preserve the parent's prompt
	// cache (Claude) leave this false so leaf forks remain resumable.
	EphemeralLeafForks bool
}

// HeadlessResume describes how a headless CLI resumes an existing session
// in place after its prior process exited without calling done or failed.
type HeadlessResume struct {
	// ProbeArgs, when non-empty, are arguments passed to the resolved CLI
	// executable (for example []string{"exec", "resume", "--help"}) to verify
	// that the installed CLI version supports headless session resume.
	// Exit status 0 confirms support; any other exit disables resume cleanly.
	ProbeArgs []string
	// CumulativeResumeTokens reports whether a resumed invocation's stdout
	// token counters include tokens accumulated by earlier invocations of
	// the same session (subtracting ResumeBaseline yields this launch's delta).
	CumulativeResumeTokens bool
	// CumulativeResumeCost reports whether a resumed invocation's cumulative
	// reported CostUSD (when HeadlessReading.CumulativeCost is true) includes
	// cost accumulated by earlier invocations of the same session.
	CumulativeResumeCost bool
	// EphemeralUnresumable reports whether a launch started with
	// HeadlessSpawn.Ephemeral (including current ephemeral leaf forks via
	// HeadlessFork.EphemeralLeafForks and historical journals where
	// HeadlessStartedData.Ephemeral is true) persisted no session state on
	// disk and therefore cannot be resumed in place (Codex's --ephemeral).
	// Harnesses that ignore Ephemeral (Claude) leave this false.
	EphemeralUnresumable bool
}

// Headless is an adapter whose CLI can run one unit as a separate headless
// process, started by the engine's spawn verb for a coordinator of another
// harness. The child is confined by its own CLI's native protections only:
// the argv asks for them, and the engine adds no containment of its own.
type Headless interface {
	// HeadlessArgv is the default launch of a child that never prompts: a
	// read-mostly one, which reads anything and writes only under the
	// state dir, or with s.Writable one that also changes the workspace.
	HeadlessArgv(s HeadlessSpawn) []string
	// HeadlessSession is the session id a launch for claim names, or "" when
	// the CLI chooses its own (the child then reports it at its first fetch).
	HeadlessSession(claim string) string
	// HeadlessIdentity are the environment names (a trailing * matches a
	// prefix) that carry this harness's session identity: scrubbed from every
	// headless child, so no child inherits a coordinator's identity.
	HeadlessIdentity() []string
	// HeadlessHome is the variable naming the CLI's login home
	// (CODEX_HOME, CLAUDE_CONFIG_DIR).
	HeadlessHome() string
	// HeadlessLogin is the CLI's public login check: the argv to run and
	// whether its combined output and exit status say logged in.
	HeadlessLogin() (argv []string, ok func(out []byte, exit int) bool)
}

// HeadlessProfile is what a headless harness adds to its Headless launch,
// registered by name (RegisterHeadlessProfile) so the Headless method set
// stays as adapters already implement it. Every field is optional: the
// zero profile scrubs nothing, proves no subscription and reads no stream.
type HeadlessProfile struct {
	// Billing are the environment names (a trailing * matches a prefix)
	// that make the CLI bill a metered API account or another provider
	// instead of the user's subscription login. A subscription-only run
	// scrubs them from every child.
	Billing []string
	// SubscriptionLogin says whether the combined output and exit status of
	// the HeadlessLogin command prove a subscription login. nil: the CLI's
	// public login check does not say which kind of login it found, and a
	// subscription-only run refuses the harness.
	SubscriptionLogin func(out []byte, exit int) bool
	// Read reads the stdout stream HeadlessArgv's launch writes, at path
	// stdout, from byte 0: how the child's turn ended, where it stopped,
	// and its accumulated token/cost usage. nil reads nothing.
	Read func(stdout string) HeadlessReading
	// ReadTail, when set, reads only the 256 KiB tail window of stdout for
	// status and tail views (End, Detail, ResetsAt, LastTool, LastMessage),
	// skipping byte-0 usage aggregation. ReadTailStream falls back to Read
	// when ReadTail is nil.
	ReadTail func(stdout string) HeadlessReading
	// ReadInit, when set, reads the CLI's initialization event from the head
	// of stdout (an O(1) bounded head scan stopping once init or the first
	// turn/result event appears). nil means this harness does not emit an
	// inspectable init/MCP status event.
	ReadInit func(stdout string) HeadlessInit
	// EnrichUsage, when set, enriches a HeadlessReading's per-call turn cache
	// telemetry (FirstTurn*, LastTurnContextTokens, CacheDrop*, Model) from the
	// CLI's persisted session store (for example Codex's rollout JSONL
	// info.last_token_usage). Implementations must leave *r untouched when the
	// session store is absent or holds no per-call records, and set
	// r.PerCallTurnUsage = true when per-call telemetry is applied.
	EnrichUsage func(env Env, sessionID string, r *HeadlessReading)
	// Fork is set when HeadlessArgv can start children as copies of an
	// upstream or bridge session. nil: every child of this harness starts a
	// session of its own.
	Fork *HeadlessFork
	// Resume is set when HeadlessArgv can resume an existing session of this
	// harness in place (HeadlessSpawn.ResumeOf). nil: ended headless children
	// of this harness can only be restarted or given up.
	Resume *HeadlessResume
	// CheckModel, when set, checks a --model-map value for headless children
	// of this harness in place of ModelChecker (used when headless CLI model
	// names differ from interactive subagent tier aliases).
	CheckModel func(model string) error
	// CheckVersion, when set, validates `<bin> --version` stdout and exit
	// status before login checks or headless child launches.
	CheckVersion func(out []byte, exit int) error
	// EffortLadder, when non-nil, overrides the ordered reasoning-effort
	// levels supported by HeadlessArgv when they differ from Adapter.Tiers().
	EffortLadder []string
	// NoReadOnlyHeredoc reports whether non-writable headless children of this
	// harness cannot run multiline stdin heredocs (<<'EOF') under their
	// read-only permission rules (for example Claude Code's --permission-mode
	// dontAsk with single-line Bash(<wf> *) allow rules). When true, the
	// engine instructs non-writable headless children to write JSON to the
	// allocated output file and submit via plain single-line validate/done
	// commands instead of `done --stdin <<'EOF'`.
	NoReadOnlyHeredoc bool
}

// headlessProfiles are the registered profiles by canonical harness name.
var headlessProfiles = map[string]HeadlessProfile{
	"agy": {
		Billing:           []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_ADC_AUTH"},
		SubscriptionLogin: agySubscriptionLogin,
		Read:              agyHeadlessRead,
		ReadTail:          agyHeadlessReadTail,
		Resume:            &HeadlessResume{},
		CheckModel:        agyHeadlessCheckModel,
		CheckVersion:      agyCheckVersion,
		EffortLadder:      []string{"low", "medium", "high", "xhigh"},
	},
	"claude": {
		Billing: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX"},
		SubscriptionLogin: func(out []byte, exit int) bool {
			s, ok := claudeAuthStatus(out, exit)
			return ok && s.AuthMethod == claudeSubscription
		},
		Read:     claudeHeadlessRead,
		ReadTail: claudeHeadlessReadTail,
		ReadInit: claudeHeadlessReadInit,
		Fork: &HeadlessFork{
			BridgePrompt:         claudeBridgePrompt,
			BridgeOK:             claudeBridgeOK,
			CrossModel:           true,
			WritableFork:         true,
			CumulativeForkTokens: false,
			CumulativeForkCost:   true,
			SessionExists:        claudeSessionExists,
		},
		Resume: &HeadlessResume{
			CumulativeResumeTokens: false,
			CumulativeResumeCost:   true,
		},
		NoReadOnlyHeredoc: true,
	},
	// codex: adapter-scoped exception (G9) — `codex login status` has no --json
	// flag and writes its status line to stderr, so codexSubscriptionLogin
	// checks for the exact ChatGPT subscription status line.
	"codex": {
		Billing:           []string{"CODEX_API_KEY", "OPENAI_API_KEY"},
		SubscriptionLogin: codexSubscriptionLogin,
		Read:              codexHeadlessRead,
		ReadTail:          codexHeadlessReadTail,
		EnrichUsage:       codexEnrichUsage,
		Fork: &HeadlessFork{
			ProbeArgs:            []string{"exec", "fork", "--help"},
			BridgePrompt:         codexBridgePrompt,
			BridgeOK:             codexBridgeOK,
			CrossModel:           true,
			WritableFork:         true,
			CumulativeForkTokens: true,
			CumulativeForkCost:   false,
			SessionExists:        codexSessionExists,
			EphemeralLeafForks:   true,
		},
		Resume: &HeadlessResume{
			ProbeArgs:              []string{"exec", "resume", "--help"},
			CumulativeResumeTokens: true,
			EphemeralUnresumable:   true,
		},
	},
}

// RegisterHeadlessProfile sets the profile of the registered Headless
// adapter named name, for a binary that supplies its own adapter. Like
// Register it is for package initialization only: it refuses a name with
// no Headless adapter, one that already has a profile (a built-in's is
// never replaced), and any call after the registry was first read.
func RegisterHeadlessProfile(name string, p HeadlessProfile) error {
	if registryRead.Load() {
		return fmt.Errorf("harness: RegisterHeadlessProfile(%q) after the registry was read; register from an init function", name)
	}
	if name != Canonical(name) {
		return fmt.Errorf("harness: RegisterHeadlessProfile(%q): the name is not canonical", name)
	}
	if _, taken := headlessProfiles[name]; taken {
		return fmt.Errorf("harness: RegisterHeadlessProfile(%q): it already has a profile", name)
	}
	for _, a := range registry {
		if _, ok := a.(Headless); ok && a.Name() == name {
			headlessProfiles[name] = p
			return nil
		}
	}
	return fmt.Errorf("harness: RegisterHeadlessProfile(%q): no registered adapter of that name has a headless launch", name)
}

// HeadlessProfileFor is the named harness's profile; the zero profile when
// it has none.
func HeadlessProfileFor(name string) HeadlessProfile {
	registryRead.Store(true)
	return headlessProfiles[Canonical(name)]
}

var canonicalEfforts = [...]string{"low", "medium", "high", "xhigh", "max"}

// EffortLadder returns the ordered reasoning-effort levels supported by the
// named harness (for headless launches when headless is true, otherwise for
// native subagent launches), or nil when the harness declares none.
func EffortLadder(name string, headless bool) []string {
	canon := Canonical(name)
	if headless {
		if p := HeadlessProfileFor(canon); p.EffortLadder != nil {
			if len(p.EffortLadder) == 0 {
				return nil
			}
			out := make([]string, len(p.EffortLadder))
			copy(out, p.EffortLadder)
			return out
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

// ReadStream is p.Read(stdout), the zero reading when the profile reads none.
func (p HeadlessProfile) ReadStream(stdout string) HeadlessReading {
	if p.Read == nil {
		return HeadlessReading{}
	}
	return p.Read(stdout)
}

// ReadTailStream reads the 256 KiB tail window of stdout via p.ReadTail
// (falling back to p.ReadStream when p.ReadTail is nil), returning the zero
// reading when the profile reads none.
func (p HeadlessProfile) ReadTailStream(stdout string) HeadlessReading {
	if p.ReadTail != nil {
		return p.ReadTail(stdout)
	}
	return p.ReadStream(stdout)
}

// ReadInitStream reads the head initialization event of stdout via p.ReadInit,
// returning the zero HeadlessInit when p.ReadInit is nil.
func (p HeadlessProfile) ReadInitStream(stdout string) HeadlessInit {
	if p.ReadInit == nil {
		return HeadlessInit{}
	}
	return p.ReadInit(stdout)
}

// EnrichReading invokes p.EnrichUsage when set and sessionID is non-empty.
func (p HeadlessProfile) EnrichReading(env Env, sessionID string, r *HeadlessReading) {
	if p.EnrichUsage == nil || r == nil || sessionID == "" {
		return
	}
	p.EnrichUsage(env, sessionID, r)
}

// HeadlessFor is the named harness's Headless, or nil when it has none.
func HeadlessFor(name string) Headless {
	h, _ := For(Canonical(name)).(Headless)
	return h
}

// HeadlessLoginArgv is hl.HeadlessLogin() with argv[0] replaced by bin when
// bin is non-empty, leaving the adapter's default executable otherwise.
func HeadlessLoginArgv(hl Headless, bin string) ([]string, func([]byte, int) bool) {
	argv, ok := hl.HeadlessLogin()
	if bin != "" && len(argv) > 0 {
		out := make([]string, len(argv))
		copy(out, argv)
		out[0] = bin
		argv = out
	}
	return argv, ok
}

// HeadlessScrub is what the spawn verb removes from the environment it
// starts a child with: every registered harness's markers (MarkerNames),
// so no other harness's detection claims the child, and every Headless
// adapter's session identity, so no child inherits its coordinator's.
func HeadlessScrub() []string {
	registryRead.Store(true)
	out := append(MarkerNames(), ParentVar, ClaimVar)
	for _, a := range registry {
		if h, ok := a.(Headless); ok {
			out = append(out, h.HeadlessIdentity()...)
		}
	}
	return out
}

// HeadlessBilling is every headless harness's Billing, in registry order:
// what a subscription-only run scrubs from each child beside
// HeadlessScrub, so no child of any harness is billed to a metered account
// its coordinator's environment names.
func HeadlessBilling() []string {
	registryRead.Store(true)
	var out []string
	for _, a := range registry {
		if _, ok := a.(Headless); ok {
			out = append(out, headlessProfiles[a.Name()].Billing...)
		}
	}
	return out
}

// HeadlessReserved is every environment name a child's launch owns: what
// HeadlessScrub and HeadlessBilling list, and each headless harness's
// login home. A run may not put a value of its own under one of them.
func HeadlessReserved() []string {
	out := append(HeadlessScrub(), HeadlessBilling()...)
	for _, a := range registry {
		if h, ok := a.(Headless); ok {
			if home := h.HeadlessHome(); home != "" {
				out = append(out, home)
			}
		}
	}
	return out
}

// newUUID is a random version 4 UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// codex: `codex exec` in its own workspace-write sandbox by default (or the
// configured s.Sandbox; SandboxInherit omits -s so Codex inherits its login
// home or s.Profile policy), rooted at the state dir (the workspace stays
// readable, not writable), approvals never, so no command can escalate. A
// writable child's sandbox is rooted at the workspace instead, with the state
// dir added as a second writable root. The rollout id is the child's own
// thread, which Codex chooses.
func (codex) HeadlessArgv(s HeadlessSpawn) []string {
	bin := s.Bin
	if bin == "" {
		bin = "codex"
	}
	if s.ResumeOf != "" {
		argv := []string{bin, "exec"}
		if s.Profile != "" {
			argv = append(argv, "-p", s.Profile)
		}
		if s.Writable && s.Workspace != "" {
			argv = append(argv, "-C", s.Workspace, "--add-dir", s.StateDir)
		} else {
			argv = append(argv, "-C", s.StateDir)
		}
		argv = append(argv, "resume", "--skip-git-repo-check")
		switch s.Sandbox {
		case SandboxInherit:
		case SandboxReadOnly, SandboxWorkspaceWrite, SandboxDangerFullAccess:
			argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(s.Sandbox)))
		default:
			argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(SandboxWorkspaceWrite)))
		}
		argv = append(argv, "-c", `approval_policy="never"`)
		if s.NoMCP {
			argv = append(argv, "-c", "mcp_servers={}")
		}
		if s.Model != "" {
			argv = append(argv, "-m", s.Model)
		}
		if s.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+s.Effort)
		}
		return append(argv, "--json", s.ResumeOf, "-")
	}
	if s.ForkOf != "" {
		argv := []string{bin, "exec"}
		if s.Profile != "" {
			argv = append(argv, "-p", s.Profile)
		}
		if !s.Seed && s.Writable && s.Workspace != "" {
			argv = append(argv, "-C", s.Workspace, "--add-dir", s.StateDir)
		} else {
			argv = append(argv, "-C", s.StateDir)
		}
		argv = append(argv, "fork", "--skip-git-repo-check")
		if s.Seed {
			argv = append(argv, "-c", `sandbox_mode="read-only"`)
		} else {
			switch s.Sandbox {
			case SandboxInherit:
			case SandboxReadOnly, SandboxWorkspaceWrite, SandboxDangerFullAccess:
				argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(s.Sandbox)))
			default:
				argv = append(argv, "-c", fmt.Sprintf("sandbox_mode=%q", string(SandboxWorkspaceWrite)))
			}
		}
		argv = append(argv, "-c", `approval_policy="never"`)
		if s.NoMCP {
			argv = append(argv, "-c", "mcp_servers={}")
		}
		if s.Model != "" {
			argv = append(argv, "-m", s.Model)
		}
		if s.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+s.Effort)
		}
		if !s.Seed && s.Ephemeral {
			argv = append(argv, "--ephemeral")
		}
		return append(argv, "--json", s.ForkOf, "-")
	}
	if s.Seed {
		argv := []string{bin, "exec", "--skip-git-repo-check", "-s", string(SandboxReadOnly)}
		if s.Profile != "" {
			argv = append(argv, "-p", s.Profile)
		}
		argv = append(argv, "-c", `approval_policy="never"`)
		if s.NoMCP {
			argv = append(argv, "-c", "mcp_servers={}")
		}
		argv = append(argv, "-C", s.StateDir)
		if s.Model != "" {
			argv = append(argv, "-m", s.Model)
		}
		if s.Effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+s.Effort)
		}
		return append(argv, "--json", "-")
	}
	argv := []string{bin, "exec", "--skip-git-repo-check"}
	switch s.Sandbox {
	case SandboxInherit:
	case SandboxReadOnly, SandboxWorkspaceWrite, SandboxDangerFullAccess:
		argv = append(argv, "-s", string(s.Sandbox))
	default:
		argv = append(argv, "-s", string(SandboxWorkspaceWrite))
	}
	if s.Profile != "" {
		argv = append(argv, "-p", s.Profile)
	}
	argv = append(argv, "-c", `approval_policy="never"`)
	if s.NoMCP {
		argv = append(argv, "-c", "mcp_servers={}")
	}
	if s.Writable && s.Workspace != "" {
		argv = append(argv, "-C", s.Workspace, "--add-dir", s.StateDir)
	} else {
		argv = append(argv, "-C", s.StateDir)
	}
	if s.Model != "" {
		argv = append(argv, "-m", s.Model)
	}
	if s.Effort != "" {
		argv = append(argv, "-c", "model_reasoning_effort="+s.Effort)
	}
	return append(argv, "--json", "-")
}

func (codex) HeadlessSession(string) string { return "" }

func (codex) HeadlessIdentity() []string {
	return []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID", "CODEX_TOOL_CALL_ID", "CODEX_CI", "CODEX_SANDBOX*"}
}

func (codex) HeadlessHome() string { return "CODEX_HOME" }

// codexSubscription is the exact status line `codex login status` writes for a
// ChatGPT subscription login.
var codexSubscription = []byte("Logged in using ChatGPT")

// codexSubscriptionLogin reports whether `codex login status` exited 0 and
// emitted the exact ChatGPT subscription status line (rejecting API-key logins
// and unknown output while tolerating leading/trailing CLI warnings).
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

func (codex) HeadlessLogin() ([]string, func([]byte, int) bool) {
	return []string{"codex", "login", "status"}, func(_ []byte, exit int) bool { return exit == 0 }
}

// claude: `claude -p` under its own permission engine: dontAsk denies, without
// prompting, every tool call the allow list does not name. The allow list is
// the workflow binary, reads, and writes under the state dir. The user's own
// settings still apply (their allow rules add to it). The brief goes on
// stdin: --allowedTools is variadic and would swallow a trailing prompt. A
// writable child runs in the auto permission mode instead and adds workspace
// Write/Edit rules to --allowedTools so workspace edits do not stall on
// permission checks; Claude's own classifier decides other tool calls, still
// without prompting.
// Its stdout is the stream of its events, one JSON object a line, as it
// works (print mode streams only with --verbose), so the log the spawn
// verb keeps shows a running child.
func (claude) HeadlessArgv(s HeadlessSpawn) []string {
	bin := s.Bin
	if bin == "" {
		bin = "claude"
	}
	argv := []string{bin, "-p"}
	if s.Model != "" {
		argv = append(argv, "--model", s.Model)
	}
	if s.Effort != "" {
		argv = append(argv, "--effort", s.Effort)
	}
	switch {
	case s.ResumeOf != "":
		argv = append(argv, "--resume", s.ResumeOf)
	case s.ForkOf != "":
		argv = append(argv, "--resume", s.ForkOf, "--fork-session")
		if s.Session != "" {
			argv = append(argv, "--session-id", s.Session)
		}
	default:
		if s.Session != "" {
			argv = append(argv, "--session-id", s.Session)
		}
	}
	if s.Seed || s.ForkOf != "" {
		// The bridge and its copies must send the same prefix: without the
		// per-machine sections, which a copy could render differently.
		argv = append(argv, "--exclude-dynamic-system-prompt-sections")
	}
	if s.NoMCP {
		argv = append(argv, "--strict-mcp-config")
	}
	if s.MCPConfig != "" {
		argv = append(argv, "--mcp-config", s.MCPConfig)
	}
	if len(s.DisallowedTools) > 0 {
		argv = append(argv, "--disallowedTools")
		argv = append(argv, s.DisallowedTools...)
	}
	mode := "dontAsk"
	if s.Writable {
		mode = "auto"
	}
	if s.Seed {
		// A seed is sent the tools its copies are, or the copies could
		// not read its turns from cache: the tools lead what is cached,
		// and naming Grep and Glob in the allow list below adds them. So
		// the seed names them too, for a path that does not exist: its
		// launch allows it nothing. The user's own settings may still
		// allow tools, so a hook of its own refuses every tool call
		// before it runs. Its stream reports its hooks and its tool
		// calls, so claudeSeedOK can see that this session ran the hook
		// and called no tool: an installation that runs only its
		// organization's hooks yields a seed nothing copies.
		// Its stdin is its two turns (claudeSeedPrompt).
		return append(argv, "--settings", claudeSeedSettings, "--include-hook-events", "--input-format", "stream-json",
			"--permission-mode", "dontAsk", "--add-dir", s.StateDir, "--output-format", "stream-json", "--verbose",
			"--allowedTools", "Grep("+claudeSeedNowhere+")", "Glob("+claudeSeedNowhere+")")
	}
	argv = append(argv, "--permission-mode", mode, "--add-dir", s.StateDir, "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--allowedTools")
	if s.WF != "" {
		argv = append(argv, "Bash("+s.WF+" *)")
	}
	if s.Workspace != "" {
		argv = append(argv, "Bash(cd "+s.Workspace+" *)")
	}
	// Claude's permission rules read /path as relative to the project and
	// //path as absolute.
	abs := "/" + s.StateDir
	argv = append(argv, "Read", "Grep", "Glob", "Write("+abs+"/**)", "Edit("+abs+"/**)")
	if s.Writable && s.Workspace != "" {
		wsAbs := "/" + s.Workspace
		argv = append(argv, "Write("+wsAbs+"/**)", "Edit("+wsAbs+"/**)")
	}
	return append(argv, s.ExtraAllowedTools...)
}

// HeadlessSession: Claude takes a session id of the caller's choosing.
func (claude) HeadlessSession(string) string { return newUUID() }

// HeadlessIdentity: the session's own variables only. Login and provider
// settings (CLAUDE_CODE_OAUTH_TOKEN, CLAUDE_CODE_USE_BEDROCK, ...) and
// CLAUDE_CONFIG_DIR stay: the child logs in as its coordinator's user does.
func (claude) HeadlessIdentity() []string {
	return []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_*", "CLAUDE_CODE_MESSAGING_*", "CLAUDE_CODE_CHILD_*",
		"CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_PLUGIN_DIRS", "CLAUDE_PID", "CLAUDE_EFFORT"}
}

func (claude) HeadlessHome() string { return "CLAUDE_CONFIG_DIR" }

// claudeSubscription is the authMethod `claude auth status` reports for a
// claude.ai subscription login.
const claudeSubscription = "claude.ai"

// claudeAuth is what `claude auth status` prints, the fields read.
type claudeAuth struct {
	LoggedIn   bool   `json:"loggedIn"`
	AuthMethod string `json:"authMethod"`
}

// claudeAuthStatus parses `claude auth status`; ok is a logged-in status.
func claudeAuthStatus(out []byte, exit int) (claudeAuth, bool) {
	if exit != 0 {
		return claudeAuth{}, false
	}
	s, ok := parseClaudeAuth(out)
	return s, ok && s.LoggedIn
}

// parseClaudeAuth decodes the JSON object from `claude auth status` stdout,
// tolerating leading warnings or trailing non-JSON noise.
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

func (claude) HeadlessLogin() ([]string, func([]byte, int) bool) {
	return []string{"claude", "auth", "status"}, func(out []byte, exit int) bool {
		_, ok := claudeAuthStatus(out, exit)
		return ok
	}
}

var _ = []Headless{claude{}, codex{}, agy{}}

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
