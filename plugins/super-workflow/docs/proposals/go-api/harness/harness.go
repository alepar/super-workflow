// Package harness holds what the engine knows about each coordinator harness:
// who a caller is, where a child's transcript is, how a unit is spawned, and
// the model, effort and agent-type tables.
//
// Owns: one Adapter per known harness (claude, codex, hermes, pi, agy,
// opencode, and any a linking binary registers) and the generic one for every other; the environment variables each harness sets; the transcript
// layout each one writes; the literal spawn parameters of each one's tool.
// Hides: every path, variable and tool name. The engine asks an Adapter and
// never reads a harness environment variable itself.
// Does not: journal, decide liveness or read a run. The engine records what an
// Adapter returns and decides what it means.
// Extend by: a new harness is one Adapter value in registry, or one a binary
// passes to Register from an init function (new names and markers only); an unknown name resolves to Generic, which identifies
// nothing and resolves nothing.
package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Env reads one environment variable; os.Getenv in production.
type Env func(string) string

// Verdict is whether the environment can tell that a caller is the
// coordinator itself rather than one of its children.
type Verdict int

// Verdicts.
const (
	IsUnknown Verdict = iota // the environment cannot tell
	IsChild                  // the caller is a child of Session
	IsSelf                   // the caller is the coordinator of Session
)

// Caller is who ran a wf command, as its environment says.
type Caller struct {
	// Executable is the CLI binary whose prompt command is being checked.
	Executable string
	// PromptClaim parses a recorded invocation using the owning CLI flag set.
	PromptClaim func(args []string, named bool) (string, bool)

	Harness string // the adapter's name
	Session string // the coordinator's session (a child shares its coordinator's)
	Agent   string // the caller's own agent id, when the environment gives it
	Root    string // where the harness writes transcripts
	Is      Verdict
	// FromEnv marks a caller read from a process environment, as every
	// adapter's Caller does; the zero Caller is a library call that read none.
	FromEnv bool
}

// Want is one child the engine looks for: by its claim token, or by an agent
// id the environment already gave.
type Want struct {
	Token  string
	Agent  string
	After  time.Time // the child's transcript is written after this (its hand-out): older files are not read
	ErrLog string    // the claim's recorded stderr path; a launch whose 2> word differs is not this child. Empty: none recorded, no filter
}

// Child is what a search found for one Want.
type Child struct {
	Agent      string
	Transcript string
}

// Tier is one tier's model and effort; an empty Effort means the harness's own
// default.
type Tier struct {
	Model  string
	Effort string
}

// Spawn is everything a coordinator needs to start one unit.
type Spawn struct {
	Brief     string // the one line the child is given
	Claim     string // the claim token the brief carries, for a harness whose spawn line names it
	Model     string
	Effort    string
	AgentType string
	ErrLog    string // the absolute path the child's stderr is written to, chosen by the engine; only an adapter with StartLog uses it
}

// EndVerdict is an adapter's reading of whether a child's transcript has
// ended, including harnesses that can still write after a turn that looks final.
type EndVerdict int

// End verdicts.
const (
	EndNo        EndVerdict = iota // not ended, or the transcript cannot tell
	EndYes                         // ended: nothing more will be written
	EndIfSettled                   // ended once nothing more is written and no process of the child is live
)

// IdentitySpec describes a harness's environment markers, child-session
// matching, and environment diagnostic hints.
type IdentitySpec struct {
	Markers                   []string
	WeakMarkers               []string
	ChildReportsParentSession bool
	LegacyAgentWasResolved    bool
	SameChild                 func(owner, caller Caller) bool // nil => DefaultSameChild
	WeakHint                  func(env Env) string
	SessionHint               func(env Env) string
}

// ModelSpec describes a harness's model classification, alias catalog,
// structured target lookup, live catalog discovery, and interactive --model-map
// validator.
type ModelSpec struct {
	Classify      func(model string) string                                                       // required; non-nil validated at Register and completeness tests
	Aliases       map[string]ModelTarget                                                          // exact harness-scoped alias -> target map
	Lookup        func(model string) ModelTarget                                                  // optional fallback target lookup (e.g. display names)
	Check         func(model string) error                                                        // nil means any model is accepted
	DiscoveryHint string                                                                          // exact command or source to list supported models
	ListModels    func(ctx context.Context, env Env, bin string, headless bool) ([]string, error) // optional live supported-model discovery
}

// Limits describes tool-output, tool-timeout, and subagent concurrency caps.
type Limits struct {
	OutputBytes       int
	OutputLines       int
	ToolTimeout       time.Duration
	Concurrency       int
	ConcurrencySource string
}

// StopHookSpec describes how a native coordinator Stop hook is installed and parsed.
type StopHookSpec struct {
	ConfigDir       string
	ConfigFile      string
	ConflictFile    string
	HasNativeTurnID bool
	EscapeArg       func(string) string
}

// SpawnPreflightContext supplies the environment, directory, printed spawn
// command, and subprocess check runner for CoordinatorSpec.SpawnPreflight.
type SpawnPreflightContext struct {
	Env         Env
	Cwd         string
	SpawnLine   string
	SpawnPrefix []string
	RunCheck    func(argv, env []string) ([]byte, int)
}

// CoordinatorSpec describes interactive coordinator dispatch, preflight,
// sandbox guidance, and Stop-hook capabilities.
type CoordinatorSpec struct {
	ChildrenDieWithCoordinator bool
	UnchainedCommands          bool
	NoModelReason              string
	BootstrapAdvice            string
	SpawnNote                  string
	ResumeNote                 string
	GitWritableRemedy          string
	DefaultPeerHarness         string
	SpawnSandboxFix            func(ruled bool) string
	SpawnSession               func(claim string) string
	StartLog                   func(errLog string) string
	CheckBrief                 func(brief string) error
	StopHook                   *StopHookSpec
	SpawnPreflight             func(ctx SpawnPreflightContext) (why, fix string)
}

// TranscriptReader resolves children and inspects session transcripts.
type TranscriptReader interface {
	Resolve(root, session string, wants []Want) map[Want]Child
	EndVerdict(transcript string) EndVerdict
	ChildLive(child string) (bool, error)
	ReadAny(transcript string, paths []string) (read, known bool)
	Telemetry() Telemetry // nil when the harness reads transcripts without token/tail telemetry (hermes)
}

// Telemetry is an adapter's structured reading of its own transcripts.
// No run transition or budget depends on it (rule 5).
type Telemetry interface {
	Usage(transcript string) (tokens int, ok bool)
	UsageDetail(transcript string) (Usage, bool)
	Tail(transcript string) (lastTool, lastMessage string)
	CoordinatorTranscript(root, session string) string
	InspectCoordinator(transcript string, executables []string) CoordinatorEvidence
}

// Adapter is the complete contract for one harness. Built-in harnesses
// implement every method directly without embedding Generic, so adding a new
// method is a compile-time error across all built-in harnesses.
type Adapter interface {
	Name() string
	Identity() IdentitySpec
	Caller(env Env) Caller
	Coordinator() CoordinatorSpec
	Tiers() map[string]Tier
	AgentType() string
	Models() ModelSpec
	SpawnLine(s Spawn) string
	ResumeLine(agent, message string) string
	Limits(env Env, dir string) Limits
	Transcripts() TranscriptReader // nil when the harness reads no transcripts (opencode, Generic)
	Headless() Headless            // nil for interactive-only harnesses (hermes, pi, opencode, Generic)
}

var _ = []Telemetry{claude{}, codex{}, pi{}, agy{}}

// WeakHints are every registered adapter's Identity().WeakHint for env, in
// detection order, empty ones left out.
func WeakHints(env Env) []string {
	registryRead.Store(true)
	var out []string
	for _, a := range registry {
		if fn := a.Identity().WeakHint; fn != nil {
			if s := fn(env); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// DefaultSameChild matches caller against owner by session, and by agent when
// owner recorded one.
func DefaultSameChild(owner, caller Caller) bool {
	return owner.Session == caller.Session && (owner.Agent == "" || owner.Agent == caller.Agent)
}

// registry is every known adapter in detection order: Hermes, pi, agy,
// opencode, Codex, and Claude. Built-in adapters never embed Generic.
var registry = []Adapter{hermes{}, pi{}, agy{}, opencode{}, codex{}, claude{}}

// registryRead is set by the first lookup (For, Known, Names, Detect,
// Markers): Register is for package initialization only, and the registry
// is read without a lock once the engine runs.
var registryRead atomic.Bool

// reservedNames are harness names no adapter may take: the generic
// fallback and the scripted manufacture driver.
var reservedNames = map[string]bool{"generic": true, "scripted": true}

// Canonical is a harness label's canonical name: trimmed, lower case, with
// the aliases a person may type (claude-code, codex-cli) mapped to the
// adapter's name. The engine compares harness names only in this form.
func Canonical(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "claude-code", "claude_code", "claudecode":
		return "claude"
	case "codex-cli", "codex_cli":
		return "codex"
	}
	return name
}

func validateAdapter(a Adapter) error {
	name := a.Name()
	id := a.Identity()
	for _, wm := range id.WeakMarkers {
		if !slices.Contains(id.Markers, wm) {
			return fmt.Errorf("harness: %q WeakMarker %q is not in Identity().Markers", name, wm)
		}
	}
	if a.Models().Classify == nil {
		return fmt.Errorf("harness: %q Models().Classify is nil", name)
	}
	if hl := a.Headless(); hl != nil {
		if err := validateHeadless(name, hl); err != nil {
			return err
		}
	}
	return nil
}

// Register adds a new adapter, detected before the built-in ones, so a
// binary that links the engine can supply one the engine module does not
// carry. Call it from an init function.
func Register(a Adapter) error {
	if registryRead.Load() {
		return fmt.Errorf("harness: Register(%q) after the registry was read; register from an init function", a.Name())
	}
	name := a.Name()
	if name == "" || Canonical(name) != name {
		return fmt.Errorf("harness: the name %q is not canonical (want %q)", name, Canonical(name))
	}
	if reservedNames[name] {
		return fmt.Errorf("harness: the name %q is reserved", name)
	}
	if err := validateAdapter(a); err != nil {
		return err
	}
	own := a.Identity().Markers
	for _, b := range registry {
		if b.Name() == name {
			return fmt.Errorf("harness: an adapter named %q is already registered", name)
		}
		for _, m := range b.Identity().Markers {
			if slices.Contains(own, m) {
				return fmt.Errorf("harness: %q's marker %s is %q's", name, m, b.Name())
			}
		}
	}
	registry = append([]Adapter{a}, registry...)
	return nil
}

// For is the adapter of the named harness; Generic for any other name.
func For(name string) Adapter {
	registryRead.Store(true)
	for _, a := range registry {
		if a.Name() == name {
			return a
		}
	}
	return Generic{name: name}
}

// SpawnSession returns the child session named by the launch protocol, where
// the adapter assigns one in advance. It uses no harness records.
func SpawnSession(name, claim string) string {
	if claim != "" {
		if fn := For(name).Coordinator().SpawnSession; fn != nil {
			return fn(claim)
		}
	}
	return ""
}

// Known reports whether name is a registered adapter's, not Generic.
func Known(name string) bool {
	registryRead.Store(true)
	for _, a := range registry {
		if a.Name() == name {
			return true
		}
	}
	return false
}

// Names are the registered adapters' names, in detection order.
func Names() []string {
	registryRead.Store(true)
	out := make([]string, 0, len(registry))
	for _, a := range registry {
		out = append(out, a.Name())
	}
	return out
}

// Detect names the harness whose environment env is: the first registered
// adapter, in detection order, with a marker set that is not weak; else the
// first with a weak marker set; otherwise generic.
func Detect(env Env) string {
	registryRead.Store(true)
	for _, weak := range []bool{false, true} {
		for _, a := range registry {
			id := a.Identity()
			if len(id.Markers) == 0 {
				continue
			}
			for _, v := range id.Markers {
				if slices.Contains(id.WeakMarkers, v) == weak && env(v) != "" {
					return a.Name()
				}
			}
		}
	}
	return "generic"
}

// Markers are the variables Detect found set in env, in its order: what
// makes env an agent's shell.
func Markers(env Env) []string { return markersExcept(env, "") }

// MarkerNames are every registered harness's marker variables, set or not:
// the names a client scrubs from an environment so a process it starts does
// not inherit the identity of the session that launched it.
func MarkerNames() []string {
	registryRead.Store(true)
	var out []string
	for _, a := range registry {
		out = append(out, a.Identity().Markers...)
	}
	return out
}

// markersExcept is Markers without the named harness's own variables.
func markersExcept(env Env, skip string) []string {
	registryRead.Store(true)
	var out []string
	for _, a := range registry {
		if a.Name() == skip {
			continue
		}
		for _, v := range a.Identity().Markers {
			if env(v) != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// SameChild reports whether caller is the child recorded as owner: never
// across harnesses or transcript roots; then by the owner's harness adapter
// Identity().SameChild, else DefaultSameChild.
func SameChild(owner, caller Caller) bool {
	if owner.Harness != caller.Harness || owner.Root != caller.Root {
		return false
	}
	if fn := For(owner.Harness).Identity().SameChild; fn != nil {
		return fn(owner, caller)
	}
	return DefaultSameChild(owner, caller)
}

// Contradicts is why a --harness value is refused: the environment shows
// another harness. generic always fits, and so does any label in an
// environment that shows none (a test, a CI job). "" when it fits.
func Contradicts(named string, env Env) string {
	got := Detect(env)
	if named == got || named == "generic" || got == "generic" {
		return ""
	}
	return fmt.Sprintf("--harness %s does not match this environment, which is %s; run without --harness, or with --harness generic", named, got)
}

func home(env Env, v, dir string) string {
	if p := env(v); p != "" {
		return p
	}
	h := env("HOME")
	if h == "" {
		h, _ = os.UserHomeDir()
	}
	if h == "" {
		return ""
	}
	return filepath.Join(h, dir)
}

// spawnArgs renders key=value pairs of a tool call, skipping empty values.
// Each value is a JSON string, written by the encoder: Go's %q escapes (\x00,
// \a) are not JSON and cannot be copied into a tool call.
func spawnArgs(kv ...string) string {
	var parts []string
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			parts = append(parts, kv[i]+"="+jsonText(kv[i+1]))
		}
	}
	return strings.Join(parts, ", ")
}

// jsonText is s as a JSON string, < > & kept as they are (they are not
// HTML here). Invalid UTF-8 becomes U+FFFD: JSON cannot carry it.
func jsonText(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}

// claude is Claude Code. A subagent's shell carries its parent's
// CLAUDE_CODE_SESSION_ID and no id of its own (probe 2026-11-14), so a caller
// is never known to be a child from its environment. Its transcript is the one
// file under <config>/projects/*/<session>/subagents/ that holds its claim
// token: the coordinator's own transcript, which also holds the token, is not
// under subagents/.
type claude struct{}

func (claude) Name() string { return "claude" }

func (claude) Identity() IdentitySpec {
	return IdentitySpec{
		Markers:                []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID"},
		LegacyAgentWasResolved: true,
	}
}

func escapeClaudeHookArg(arg string) string {
	// Claude expands its path placeholders before the shell sees quotes.
	// Keep literal placeholder text across itself in quotes.
	return strings.ReplaceAll(arg, "${CLAUDE_", "$''{CLAUDE_")
}

func (claude) Coordinator() CoordinatorSpec {
	return CoordinatorSpec{
		ChildrenDieWithCoordinator: true,
		DefaultPeerHarness:         "codex",
		StopHook: &StopHookSpec{
			ConfigDir:    ".claude",
			ConfigFile:   "settings.local.json",
			ConflictFile: "settings.json",
			EscapeArg:    escapeClaudeHookArg,
		},
	}
}

const (
	claudeModelDiscoveryHint = "aliases (opus, sonnet, haiku, opusplan, default) or full claude-* model IDs"
	codexModelDiscoveryHint  = `jq -r '.models[].slug' "${CODEX_HOME:-$HOME/.codex}/models_cache.json"`
)

func validateSlugModel(harnessName, model string) error {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return fmt.Errorf("%s model must not be empty", harnessName)
	}
	if trimmed[0] == '-' {
		return fmt.Errorf("%s model %q must not start with '-'", harnessName, model)
	}
	if trimmed != model || !utf8.ValidString(model) {
		return fmt.Errorf("%s model %q contains whitespace or invalid UTF-8", harnessName, model)
	}
	for i := 0; i < len(model); i++ {
		if b := model[i]; b <= ' ' || b == 0x7f {
			return fmt.Errorf("%s model %q contains whitespace or control characters", harnessName, model)
		}
	}
	return nil
}

func (c claude) Models() ModelSpec {
	return ModelSpec{
		Classify:      c.modelClass,
		Aliases:       claudeModelAliases,
		Check:         func(model string) error { return validateSlugModel("claude", model) },
		DiscoveryHint: claudeModelDiscoveryHint,
	}
}

// Caller: a Claude Code shell's session. A headless claude -p child started
// by the spawn verb also carries ParentVar: it is that coordinator's child,
// its own session its agent id.
func (claude) Caller(env Env) Caller {
	own := env("CLAUDE_CODE_SESSION_ID")
	c := Caller{Harness: "claude", Session: own, Root: home(env, "CLAUDE_CONFIG_DIR", ".claude"), FromEnv: true}
	if kid, ok := headlessChild(c, own, env); ok {
		return kid
	}
	return c
}

// outputLimit: Claude Code shows a Bash command's output inline up to its
// bashOutputMaxChars setting, 30000 characters by default, clamped to
// 4000..128000; longer output goes to a file and the model sees a preview.
func (claude) outputLimit(env Env) (int, int) {
	n := 30000
	if b, err := os.ReadFile(filepath.Join(home(env, "CLAUDE_CONFIG_DIR", ".claude"), "settings.json")); err == nil {
		var s struct{ BashOutputMaxChars *int }
		if json.Unmarshal(b, &s) == nil && s.BashOutputMaxChars != nil {
			n = min(max(*s.BashOutputMaxChars, 4000), 128000)
		}
	}
	return n, 0
}

func (c claude) Limits(env Env, _ string) Limits {
	bytesLimit, linesLimit := c.outputLimit(env)
	return Limits{
		OutputBytes: bytesLimit,
		OutputLines: linesLimit,
		ToolTimeout: c.toolLimit(env),
	}
}

func (c claude) Transcripts() TranscriptReader { return c }
func (c claude) Telemetry() Telemetry          { return c }
func (claude) Headless() Headless              { return claudeHeadless{} }

func (c claude) EndVerdict(transcript string) EndVerdict {
	if c.Ended(transcript) {
		return EndYes
	}
	return EndNo
}

func (claude) ChildLive(string) (bool, error) { return false, nil }

func (claude) Resolve(root, session string, wants []Want) map[Want]Child {
	if root == "" || len(wants) == 0 {
		return nil
	}
	// A headless claude -p child (the spawn verb's) is its own top-level
	// session, named by the agent id its environment gave: its transcript is
	// <root>/projects/<cwd slug>/<session id>.jsonl, not a subagent file.
	var out map[Want]Child
	var rest []Want
	for _, w := range wants {
		if w.Agent == "" {
			rest = append(rest, w)
			continue
		}
		files, _ := filepath.Glob(filepath.Join(root, "projects", "*", w.Agent+".jsonl"))
		if len(files) == 1 {
			if out == nil {
				out = map[Want]Child{}
			}
			out[w] = Child{Agent: w.Agent, Transcript: files[0]}
		}
	}
	if session == "" || len(rest) == 0 {
		return out
	}
	wants = rest
	all, _ := filepath.Glob(filepath.Join(root, "projects", "*", session, "subagents", "agent-*.jsonl"))
	sort.Strings(all)
	// A child's transcript is written after its hand-out: a file last
	// written before the earliest wanted hand-out is not read.
	var since time.Time
	for i, w := range wants {
		if i == 0 || w.After.Before(since) {
			since = w.After
		}
	}
	var files []string
	for _, f := range all {
		if fi, err := os.Stat(f); err == nil && !fi.ModTime().Before(since) {
			files = append(files, f)
		}
	}
	found := byToken(files, wants, func(f string) string {
		return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "agent-"), ".jsonl")
	})
	for w, c := range out {
		if found == nil {
			found = map[Want]Child{}
		}
		found[w] = c
	}
	return found
}

func (claude) Tiers() map[string]Tier {
	return map[string]Tier{
		"light":    {"haiku", "low"},
		"standard": {"sonnet", "medium"},
		"strong":   {"opus", "high"},
		"top":      {"fable", "high"},
	}
}

func (claude) AgentType() string { return "general-purpose" }

func (claude) SpawnLine(s Spawn) string {
	return "Agent(" + spawnArgs("subagent_type", s.AgentType, "model", s.Model, "effort", s.Effort, "prompt", s.Brief) + ")"
}

// codex is the Codex CLI. A child's shell has its own CODEX_THREAD_ID (its
// rollout id) and its coordinator's CODEX_SESSION_ID; the coordinator's own
// shell has CODEX_THREAD_ID equal to its session. The transcript is the
// rollout file named by the thread id: no search by token is needed.
type codex struct{}

func (codex) Name() string { return "codex" }

// SameChild: a Codex child is its own thread under the same session.
func (codex) SameChild(owner, caller Caller) bool {
	return owner.Agent == caller.Agent && owner.Session == caller.Session
}

func (c codex) Identity() IdentitySpec {
	return IdentitySpec{
		Markers:                   []string{"CODEX_THREAD_ID"},
		ChildReportsParentSession: true,
		SameChild:                 c.SameChild,
	}
}

const codexBootstrapAdvice = "codex: next blocks up to 100 s. If exec_command returns while next runs, wait on that same session with write_stdin (empty input, your longest yield_time_ms); never start a second next."

const codexGitWritableRemedy = "under Codex sandbox_mode = \"workspace-write\" the agent sandbox keeps .git read-only; " +
	"make the repo's git dir writable by adding it as an extra writable root in the run repo's " +
	".codex/config.toml: [sandbox_workspace_write] writable_roots = [\"<repo>/.git\"]. " +
	"For a linked worktree add the common git dir instead (`git rev-parse --git-common-dir`). " +
	"Caveat: a writable git dir also lets the sandboxed agent write .git/hooks and .git/config, " +
	"which run outside the sandbox on the host's next git command"

func codexSpawnSandboxFix(ruled bool) string {
	if ruled {
		return "a Codex rule lets the spawn command run outside the sandbox only as next printed it (the run's preflight checked that form), so this one was most likely run chained or altered (a cd or another command before it, a pipe, changed arguments): run the printed spawn command again exactly as printed, alone"
	}
	return "install the Codex rule that lets the spawn verb run outside the sandbox (run the setup-codex-rules verb and follow it), then run the printed spawn command again as printed"
}

func (c codex) Coordinator() CoordinatorSpec {
	return CoordinatorSpec{
		ChildrenDieWithCoordinator: true,
		BootstrapAdvice:            codexBootstrapAdvice,
		SpawnNote:                  c.SpawnNote(),
		ResumeNote:                 c.ResumeNote(),
		GitWritableRemedy:          codexGitWritableRemedy,
		DefaultPeerHarness:         "claude",
		SpawnSandboxFix:            codexSpawnSandboxFix,
		StopHook: &StopHookSpec{
			ConfigDir:       ".codex",
			ConfigFile:      "hooks.json",
			ConflictFile:    "config.toml",
			HasNativeTurnID: true,
		},
		SpawnPreflight: codexSpawnPreflight,
	}
}

func codexListModels(_ context.Context, env Env, _ string, _ bool) ([]string, error) {
	if env == nil {
		env = os.Getenv
	}
	codexDir := home(env, "CODEX_HOME", ".codex")
	if codexDir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(codexDir, "models_cache.json"))
	if err != nil {
		return nil, nil
	}
	var doc struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range doc.Models {
		slug := strings.TrimSpace(m.Slug)
		if slug != "" && !seen[slug] {
			seen[slug] = true
			out = append(out, slug)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func (c codex) Models() ModelSpec {
	return ModelSpec{
		Classify:      c.modelClass,
		Check:         func(model string) error { return validateSlugModel("codex", model) },
		DiscoveryHint: codexModelDiscoveryHint,
		ListModels:    codexListModels,
	}
}

func (codex) Caller(env Env) Caller {
	thread := env("CODEX_THREAD_ID")
	session := env("CODEX_SESSION_ID")
	c := Caller{Harness: "codex", Session: session, Root: home(env, "CODEX_HOME", ".codex"), FromEnv: true}
	// A headless codex exec child has its own thread as its session; only
	// the spawn verb's ParentVar tells it from a coordinator.
	if kid, ok := headlessChild(c, thread, env); ok {
		return kid
	}
	switch {
	case thread == "":
	case session == "":
		// Without CODEX_SESSION_ID the environment cannot tell a child from
		// its coordinator: the thread is the session (a coordinator's own
		// next), and the verdict stays unknown, so no child is refused on a
		// guess.
		c.Session = thread
	case thread == session:
		c.Is = IsSelf
	default:
		c.Agent, c.Is = thread, IsChild
	}
	return c
}

func (codex) Resolve(root, _ string, wants []Want) map[Want]Child {
	if root == "" {
		return nil
	}
	out := map[Want]Child{}
	for _, w := range wants {
		if w.Agent == "" {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(root, "sessions", "*", "*", "*", "rollout-*-"+w.Agent+".jsonl"))
		if len(files) == 1 {
			out[w] = Child{Agent: w.Agent, Transcript: files[0]}
		}
	}
	return out
}

// Limits: Codex's exec output cap, about 10 KiB or 256 lines (head and tail),
// and [agents] max_threads from the nearest .codex/config.toml.
func (c codex) Limits(env Env, dir string) Limits {
	conc, src := c.limit(env, dir)
	return Limits{
		OutputBytes:       10 << 10,
		OutputLines:       256,
		Concurrency:       conc,
		ConcurrencySource: src,
	}
}

func (c codex) Transcripts() TranscriptReader { return c }
func (c codex) Telemetry() Telemetry          { return c }
func (codex) Headless() Headless              { return codexHeadless{} }

func (c codex) EndVerdict(transcript string) EndVerdict {
	if c.Ended(transcript) {
		return EndYes
	}
	return EndNo
}

func (codex) ChildLive(string) (bool, error) { return false, nil }

func (codex) Tiers() map[string]Tier {
	return map[string]Tier{
		"light":    {"gpt-6-luna", "low"},
		"standard": {"gpt-6.2-sol", "medium"},
		"strong":   {"gpt-6.2-astra", "high"},
		"top":      {"gpt-6.2-astra", "xhigh"},
	}
}

func (codex) AgentType() string { return "" }

func (codex) SpawnLine(s Spawn) string {
	return "spawn_agent(" + spawnArgs("message", s.Brief, "model", s.Model, "reasoning_effort", s.Effort) + `, fork_turns="none")`
}

// SpawnNote: Codex refuses a spawn with "agent thread limit reached" only
// while its running children fill the session's cap; it evicts finished
// ones by itself, and it has no tool to close one. A child's Codex turn can
// run on after its done frees the unit's place in the engine, so the
// engine can offer before Codex has room. The unit comes back unclaimed.
func (codex) SpawnNote() string {
	return `If spawn_agent answers "agent thread limit reached", Codex still counts one of your children as running, often one ending its turn after its done: do not end your turn on it. Run next again; each unit you could not start comes back, marked not started yet.`
}

// Generic is any harness without an adapter: it identifies nothing and
// resolves nothing, and its children run on the session's model.
type Generic struct{ name string }

// Name is the label the run was given, or generic.
func (g Generic) Name() string {
	if g.name == "" {
		return "generic"
	}
	return g.name
}

func (Generic) Identity() IdentitySpec { return IdentitySpec{} }

// Caller is empty: nothing in the environment is known, not even a harness
// to put on a claim, so a manual started may still name one (A4).
func (g Generic) Caller(Env) Caller { return Caller{FromEnv: true} }

func (Generic) Coordinator() CoordinatorSpec { return CoordinatorSpec{} }

// Tiers is none.
func (Generic) Tiers() map[string]Tier { return nil }

// AgentType is none.
func (Generic) AgentType() string { return "" }

func (Generic) Models() ModelSpec { return ModelSpec{Classify: genericModelClass} }

// SpawnLine describes the spawn in words: the harness's own tool is unknown.
func (Generic) SpawnLine(s Spawn) string {
	extra := ""
	if s.Model != "" {
		extra = " on model " + s.Model
		if s.Effort != "" {
			extra += " at effort " + s.Effort
		}
	}
	return fmt.Sprintf("spawn a subagent with fresh context%s, its whole prompt being: %s", extra, s.Brief)
}

func (Generic) Limits(Env, string) Limits     { return Limits{} }
func (Generic) Transcripts() TranscriptReader { return nil }
func (Generic) Headless() Headless            { return nil }

// byToken reads each file once and maps every Want whose token is in exactly
// one file to that file, the agent id named by agent.
func byToken(files []string, wants []Want, agent func(string) string) map[Want]Child {
	hits := map[Want][]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, w := range wants {
			if w.Token != "" && bytes.Contains(b, []byte(w.Token)) {
				hits[w] = append(hits[w], f)
			}
		}
	}
	out := map[Want]Child{}
	for w, fs := range hits {
		if len(fs) == 1 {
			p := fs[0]
			if r, err := filepath.EvalSymlinks(p); err == nil {
				p = r
			}
			out[w] = Child{Agent: agent(fs[0]), Transcript: p}
		}
	}
	return out
}

// eachLine calls f with each line of the file at path; false when it cannot
// be opened.
func eachLine(path string, f func([]byte)) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	r := bufio.NewReader(file)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			f(line)
		}
		if err != nil {
			return true
		}
	}
}

type claudeCacheCreation struct {
	Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
}

type claudeAssistantUsage struct {
	Input         int64                `json:"input_tokens"`
	CacheWrite    int64                `json:"cache_creation_input_tokens"`
	CacheRead     int64                `json:"cache_read_input_tokens"`
	Output        int64                `json:"output_tokens"`
	CacheCreation *claudeCacheCreation `json:"cache_creation"`
}

func (u claudeAssistantUsage) cacheWriteSplit() (w5m, w1h int64) {
	if u.CacheCreation == nil || u.CacheWrite <= 0 {
		return 0, 0
	}
	if u.CacheCreation.Ephemeral5m < 0 || u.CacheCreation.Ephemeral1h < 0 {
		return 0, 0
	}
	w5m, w1h = u.CacheCreation.Ephemeral5m, u.CacheCreation.Ephemeral1h
	if w5m > u.CacheWrite || w1h > u.CacheWrite-w5m {
		return 0, 0
	}
	return w5m, w1h
}

func isRealClaudeModel(m string) bool {
	return m != "" && m != "<synthetic>"
}

// UsageDetail extracts structured token and legacy reported USD cost metrics
// from a Claude JSONL transcript, deduplicating streamed assistant records by
// message.id (last wins) and ignoring client-estimated Claude 2.x cost-state
// entries.
func (claude) UsageDetail(transcript string) (Usage, bool) {
	type msgEntry struct {
		usage   claudeAssistantUsage
		costUSD *float64
		model   string
	}
	byID := map[string]msgEntry{}
	var order []string
	if !eachLine(transcript, func(line []byte) {
		var e struct {
			Type    string   `json:"type"`
			CostUSD *float64 `json:"costUSD"`
			Message struct {
				ID       string                `json:"id"`
				RawModel json.RawMessage       `json:"model"`
				Usage    *claudeAssistantUsage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message.ID == "" || e.Message.Usage == nil {
			return
		}
		prev, seen := byID[e.Message.ID]
		if !seen {
			order = append(order, e.Message.ID)
		}
		m := decodeModelName(e.Message.RawModel)
		if !isRealClaudeModel(m) && isRealClaudeModel(prev.model) {
			m = prev.model
		}
		byID[e.Message.ID] = msgEntry{
			usage:   *e.Message.Usage,
			costUSD: e.CostUSD,
			model:   m,
		}
	}) || len(order) == 0 {
		return Usage{}, false
	}
	var out Usage
	for _, id := range order {
		m := byID[id]
		w5m, w1h := m.usage.cacheWriteSplit()
		out.InputTokens += m.usage.Input
		out.CacheWriteTokens += m.usage.CacheWrite
		out.CacheWrite5mTokens += w5m
		out.CacheWrite1hTokens += w1h
		out.CacheReadTokens += m.usage.CacheRead
		out.OutputTokens += m.usage.Output
		if isRealClaudeModel(m.model) {
			out.Model = m.model
		}
		hasTokens := m.usage.Input != 0 || m.usage.CacheWrite != 0 || w5m != 0 || w1h != 0 || m.usage.CacheRead != 0 || m.usage.Output != 0
		if usd, priced := entryCost(m.costUSD, hasTokens); priced {
			out.CostUSD += usd
		} else {
			out.UnpricedTurns++
		}
	}
	out.TotalTokens = out.InputTokens + out.CacheWriteTokens + out.OutputTokens
	out.CostReported = out.UnpricedTurns == 0
	out.Harness = "claude"
	return out, true
}

// Usage sums each assistant message of a Claude transcript once. A streamed
// message is written as several lines with one id; the last one holds its
// final output count.
func (c claude) Usage(transcript string) (int, bool) {
	u, ok := c.UsageDetail(transcript)
	return int(u.TotalTokens), ok
}

// UsageDetail reads the last cumulative token_count total_token_usage and the
// last turn_context model from a Codex rollout JSONL transcript. Codex rollouts
// emit no monetary cost fields, so CostReported is always false.
func (codex) UsageDetail(transcript string) (Usage, bool) {
	var last Usage
	var model string
	var unpricedTurns int64
	found := false
	if !eachLine(transcript, func(line []byte) {
		var e struct {
			Type    string `json:"type"`
			Payload struct {
				Type     string          `json:"type"`
				RawModel json.RawMessage `json:"model"`
				Info     *struct {
					Total *struct {
						Input     int64 `json:"input_tokens"`
						Cached    int64 `json:"cached_input_tokens"`
						Output    int64 `json:"output_tokens"`
						Reasoning int64 `json:"reasoning_output_tokens"`
					} `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		if e.Type == "turn_context" {
			if m := decodeModelName(e.Payload.RawModel); m != "" {
				model = m
			}
			return
		}
		if e.Payload.Type != "token_count" || e.Payload.Info == nil || e.Payload.Info.Total == nil {
			return
		}
		t := e.Payload.Info.Total
		in := max(int64(0), t.Input-t.Cached)
		last = Usage{
			InputTokens:     in,
			OutputTokens:    t.Output,
			CacheReadTokens: t.Cached,
			ReasoningTokens: t.Reasoning,
			TotalTokens:     in + t.Output,
		}
		found = true
		if in != 0 || t.Cached != 0 || t.Output != 0 || t.Reasoning != 0 {
			unpricedTurns++
		}
	}) || !found {
		return Usage{}, false
	}
	last.UnpricedTurns = unpricedTurns
	last.CostReported = false
	last.CostUSD = 0
	last.Model = model
	last.Harness = "codex"
	return last, true
}

// Usage is the last cumulative token_count of a Codex rollout. Its
// input_tokens include the cached ones. The total is the thread's: a rollout
// forked with its parent's turns counts those turns too (a unit spawns with
// fork_turns "none", so it has none).
func (c codex) Usage(transcript string) (int, bool) {
	u, ok := c.UsageDetail(transcript)
	return int(u.TotalTokens), ok
}

// tailWindow is how much of a transcript's end Ended reads: its last records
// are all it looks at.
const tailWindow = 256 << 10

// tailLinesWindow calls f with each whole line of the last tailWindow bytes of
// the file at path, in order. ok is false when the file cannot be read;
// truncated is true when the file is larger than tailWindow.
func tailLinesWindow(path string, f func([]byte)) (ok, truncated bool) {
	file, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, false
	}
	if off := info.Size() - tailWindow; off > 0 {
		truncated = true
		if _, err := file.Seek(off, io.SeekStart); err != nil {
			return false, false
		}
	}
	r := bufio.NewReader(file)
	if truncated {
		// The window cut the first line: discard the partial prefix.
		if _, err := r.ReadBytes('\n'); err != nil {
			return true, true
		}
	}
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			f(line)
		}
		if err != nil {
			return true, truncated
		}
	}
}

// tailLines calls f with each whole line of the last tailWindow bytes of the
// file at path, in order; false when it cannot be read.
func tailLines(path string, f func([]byte)) bool {
	ok, _ := tailLinesWindow(path, f)
	return ok
}

// Ended: the transcript's last record is the tool result marked
// toolEndsTurn, the subagent's hand-back. Nothing else is an end: an
// end_turn message may be a child waiting on a background command that
// re-invokes it, or one a hook sends on; any record after the hand-back (a
// hook's attachment, a new request, a resume) starts a new turn. A half
// written last line is skipped.
func (claude) Ended(transcript string) bool {
	ended := false
	return tailLines(transcript, func(line []byte) {
		var e struct {
			Type         string `json:"type"`
			ToolEndsTurn bool   `json:"toolEndsTurn"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type == "" {
			return
		}
		ended = e.Type == "user" && e.ToolEndsTurn
	}) && ended
}

// Ended: the last task event is task_complete; a later task_started is a new
// turn.
func (codex) Ended(transcript string) bool {
	ended := false
	return tailLines(transcript, func(line []byte) {
		var e struct {
			Type    string `json:"type"`
			Payload struct {
				Type string `json:"type"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "event_msg" {
			return
		}
		switch e.Payload.Type {
		case "task_complete":
			ended = true
		case "task_started":
			ended = false
		}
	}) && ended
}

// tailCut is how much of a last tool call or message Tail keeps.
const tailCut = 240

// oneLineCut is s on one line, cut to tailCut runes.
func oneLineCut(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > tailCut {
		s = string(r[:tailCut]) + "…"
	}
	return s
}

// Tail: the last assistant message's tool_use (name and input) and text.
func (claude) Tail(transcript string) (string, string) {
	var tool, msg string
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
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" {
			return
		}
		for _, c := range e.Message.Content {
			switch c.Type {
			case "tool_use":
				tool = oneLineCut(c.Name + " " + string(c.Input))
			case "text":
				if strings.TrimSpace(c.Text) != "" {
					msg = oneLineCut(c.Text)
				}
			}
		}
	}
	if ok, truncated := tailLinesWindow(transcript, parse); ok && truncated && (tool == "" || msg == "") {
		tool, msg = "", ""
		eachLine(transcript, parse)
	}
	return tool, msg
}

// Tail: the last function_call (name and arguments) and assistant message.
func (codex) Tail(transcript string) (string, string) {
	var tool, msg string
	parse := func(line []byte) {
		var e struct {
			Type    string `json:"type"`
			Payload struct {
				Type      string `json:"type"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
				Role      string `json:"role"`
				Content   []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "response_item" {
			return
		}
		switch {
		case e.Payload.Type == "function_call":
			tool = oneLineCut(e.Payload.Name + " " + e.Payload.Arguments)
		case e.Payload.Type == "message" && e.Payload.Role == "assistant":
			var t []string
			for _, c := range e.Payload.Content {
				t = append(t, c.Text)
			}
			if s := strings.TrimSpace(strings.Join(t, " ")); s != "" {
				msg = oneLineCut(s)
			}
		}
	}
	if ok, truncated := tailLinesWindow(transcript, parse); ok && truncated && (tool == "" || msg == "") {
		tool, msg = "", ""
		eachLine(transcript, parse)
	}
	return tool, msg
}

// Tail: a generic transcript has no known layout.

// ResumeLine: a Claude Code coordinator continues a finished subagent by
// sending it a message (SendMessage to its agent id).
func (claude) ResumeLine(agent, message string) string {
	if agent == "" {
		return ""
	}
	return "SendMessage(" + spawnArgs("to", agent, "message", message) + ")"
}

// ResumeLine uses Codex multi-agent v2's follow-up tool. The claim already
// holds the child's thread ID from its prompt fetch.
func (codex) ResumeLine(agent, message string) string {
	if agent == "" {
		return ""
	}
	args, _ := json.Marshal(struct {
		Target  string `json:"target"`
		Message string `json:"message"`
	}{Target: agent, Message: message})
	return "collaboration.followup_task(" + string(args) + ")"
}

// ResumeNote distinguishes dispatch from a child's continued activity.
func (codex) ResumeNote() string {
	return "If the call is refused, use the restart line below while this offer is open. " +
		"After successful dispatch, record the resume and keep running next. " +
		"If the child stays silent, follow next's stall question. " +
		"If you confirm in Codex that the child exited without done or failed, use the stall question's heartbeat died command to get a fresh attempt."
}

// ResumeLine: a generic harness resumes nothing.
func (Generic) ResumeLine(string, string) string { return "" }

// limit: Codex's [agents] max_threads, from the nearest .codex/config.toml at
// or above dir (a project's own), else $CODEX_HOME/config.toml (~/.codex when
// unset). A config that sets none leaves the limit unknown.
func (codex) limit(env Env, dir string) (int, string) {
	homeInfo, _ := os.Stat(env("HOME"))
	for d := dir; d != ""; {
		// HOME/.codex is the global fallback, never a project override.
		// Searching past it would shadow an explicit run-specific CODEX_HOME.
		if info, err := os.Stat(d); err == nil && homeInfo != nil && os.SameFile(info, homeInfo) {
			break
		}
		p := filepath.Join(d, ".codex", "config.toml")
		if n, ok := tomlMaxThreads(p); ok {
			return n, "max_threads in " + p
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	home := env("CODEX_HOME")
	if home == "" {
		if h := env("HOME"); h != "" {
			home = filepath.Join(h, ".codex")
		}
	}
	if home != "" {
		p := filepath.Join(home, "config.toml")
		if n, ok := tomlMaxThreads(p); ok {
			return n, "max_threads in " + p
		}
	}
	return 0, ""
}

// tomlMaxThreads reads max_threads under [agents] (or agents.max_threads at
// the top level) from the TOML file at path: the one key, by line.
func tomlMaxThreads(path string) (int, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	table := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			table = strings.TrimSpace(strings.Trim(line, "[]"))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if table != "" {
			key = table + "." + key
		}
		if key != "agents.max_threads" {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

// newest is the most recently modified of paths; "" for none.
func newest(paths []string) string {
	best, at := "", time.Time{}
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil && (best == "" || fi.ModTime().After(at)) {
			best, at = p, fi.ModTime()
		}
	}
	return best
}

// CoordinatorTranscript: a Claude Code session's own transcript is
// <root>/projects/<project>/<session>.jsonl, beside its subagents' directory.
func (claude) CoordinatorTranscript(root, session string) string {
	if root == "" || session == "" {
		return ""
	}
	all, _ := filepath.Glob(filepath.Join(root, "projects", "*", session+".jsonl"))
	return newest(all)
}

// CoordinatorTranscript: a Codex coordinator's own rollout is named by its
// thread id, which its children see as CODEX_SESSION_ID.
func (codex) CoordinatorTranscript(root, session string) string {
	if root == "" || session == "" {
		return ""
	}
	all, _ := filepath.Glob(filepath.Join(root, "sessions", "*", "*", "*", "rollout-*-"+session+".jsonl"))
	return newest(all)
}

// validSessionID rejects empty strings, path separators, dot segments, and
// glob metacharacters before passing a session ID to filepath.Glob.
func validSessionID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\*?[]`)
}

func nonEmptyFile(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}

func claudeSessionExists(env Env, _ string, sessionID string) bool {
	if !validSessionID(sessionID) {
		return false
	}
	root := home(env, "CLAUDE_CONFIG_DIR", ".claude")
	return nonEmptyFile((claude{}).CoordinatorTranscript(root, sessionID))
}

func codexSessionExists(env Env, _ string, sessionID string) bool {
	if !validSessionID(sessionID) {
		return false
	}
	root := home(env, "CODEX_HOME", ".codex")
	return nonEmptyFile((codex{}).CoordinatorTranscript(root, sessionID))
}

// namesIn reports whether s, a command run in directory dir, names one of
// paths: namesAny, or a path relative to dir that resolves to one (cat
// prompt.md run from the body's directory, sed -n 1,200p prompt/<h>/prompt.md
// from the run's).
func namesIn(s, dir string, paths []string) bool {
	if namesAny(s, paths) {
		return true
	}
	// The directories the command reads from: the one it ran in, and each it
	// changes into (cd or pushd, absolute or relative, quoted or not).
	dirs := []string{}
	if filepath.IsAbs(dir) {
		dirs = append(dirs, dir)
	}
	for _, m := range cdTarget.FindAllStringSubmatch(s, -1) {
		t := m[2]
		switch {
		case filepath.IsAbs(t):
			dirs = append(dirs, filepath.Clean(t))
		case filepath.IsAbs(dir):
			dirs = append(dirs, filepath.Join(dir, t))
		}
	}
	for _, d := range dirs {
		for _, p := range paths {
			if rel, err := filepath.Rel(d, p); err == nil && !strings.HasPrefix(rel, "..") && containsPath(s, rel) {
				return true
			}
		}
	}
	return false
}

// cdTarget is a cd or pushd and its directory, quoted or not.
var cdTarget = regexp.MustCompile(`(?:^|[\s;&|(])(?:cd|pushd)\s+(\\?["']?)([^"'\\\s;&|)]+)`)

// containsPath reports whether s holds rel as a whole path word: not part of
// a longer name (prompt.md inside other-prompt.md).
func containsPath(s, rel string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], rel)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(rel)
		lead := s[:start]
		before := start == 0 || strings.ContainsRune(" \t\n'\"=<(:;|&\\", rune(s[start-1])) ||
			strings.HasSuffix(lead, "./") && !strings.HasSuffix(lead, "../")
		after := end == len(s) || strings.ContainsRune(" \t\n'\");|&>\\", rune(s[end]))
		if before && after {
			return true
		}
		i = start + 1
	}
}

// codexWorkdir is the workdir an exec call names: workdir:"<dir>" in a
// custom tool's input, "workdir":"<dir>" in a function call's arguments.
var codexWorkdir = regexp.MustCompile(`workdir\\?"?\s*:\s*\\?"([^"\\]+)`)

// namesAny reports whether s names one of paths whole, or after a cd into
// the body's own directory (cd <dir> && cat prompt.md).
func namesAny(s string, paths []string) bool {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if strings.Contains(s, p) {
			return true
		}
		if dir := filepath.Dir(p); containsPath(s, dir) && strings.Contains(s, "cd ") && containsPath(s, filepath.Base(p)) {
			return true
		}
	}
	return false
}

// ReadAny: an assistant tool_use of Read whose file_path is one of paths, or
// of any other tool (Bash cat, sed, head) whose input names one.
func (claude) ReadAny(transcript string, paths []string) (bool, bool) {
	read, calls := false, 0
	ok := eachLine(transcript, func(line []byte) {
		if read || !bytes.Contains(line, []byte(`"tool_use"`)) {
			return
		}
		var e struct {
			Type    string `json:"type"`
			Cwd     string `json:"cwd"`
			Message struct {
				Content []struct {
					Type  string          `json:"type"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" {
			return
		}
		for _, c := range e.Message.Content {
			if c.Type != "tool_use" {
				continue
			}
			var in map[string]any
			if json.Unmarshal(c.Input, &in) != nil {
				continue
			}
			calls++
			if c.Name == "Read" {
				if fp, _ := in["file_path"].(string); slices.Contains(paths, fp) || namesIn(fp, e.Cwd, paths) {
					read = true
				}
				continue
			}
			for _, v := range in {
				if s, ok := v.(string); ok && namesIn(s, e.Cwd, paths) {
					read = true
				}
			}
		}
	})
	// A transcript in which no tool call is recognised has a format this
	// adapter does not know (the child ran wf prompt through some tool).
	return read, ok && (read || calls > 0)
}

// ReadAny: a tool call (exec's input, a function call's arguments) that names
// one of paths: Codex reads files through its shell.
func (codex) ReadAny(transcript string, paths []string) (bool, bool) {
	read, calls, cwd := false, 0, ""
	ok := eachLine(transcript, func(line []byte) {
		if read {
			return
		}
		var e struct {
			Type    string `json:"type"`
			Payload struct {
				Type      string `json:"type"`
				Input     string `json:"input"`
				Arguments string `json:"arguments"`
				Cwd       string `json:"cwd"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &e) != nil {
			return
		}
		if e.Type == "turn_context" && e.Payload.Cwd != "" {
			cwd = e.Payload.Cwd // the directory an exec with no workdir runs in
			return
		}
		if e.Type != "response_item" {
			return
		}
		switch e.Payload.Type {
		case "custom_tool_call", "function_call":
			calls++
			s := e.Payload.Input + e.Payload.Arguments
			dir := cwd
			if m := codexWorkdir.FindStringSubmatch(s); m != nil {
				dir = m[1]
				if !filepath.IsAbs(dir) && filepath.IsAbs(cwd) {
					dir = filepath.Join(cwd, dir) // a relative workdir runs under the turn's cwd
				}
			}
			read = namesIn(s, dir, paths)
		}
	})
	return read, ok && (read || calls > 0)
}

// hermes is Hermes Agent: its children are delegate_task subagents, each
// with a live transcript log under <root>/cache/delegation/live/<delegation>/
// task-<n>.log whose goal line carries the brief (and so the claim token).
// The adapter reads only those logs: no usage (Hermes keeps it in its own
// database, which the engine does not read), and no claim that children die
// with their coordinator until that is shown.
type hermes struct{}

func (hermes) Name() string { return "hermes" }

const hermesBootstrapAdvice = "hermes: smart approvals may deny a delegated child without prompting. Have it report the exact action with failed --class approval --reason. Use the normal prompt or leave it parked."

func (h hermes) Identity() IdentitySpec {
	return IdentitySpec{
		Markers:   []string{"HERMES_SESSION_ID"},
		SameChild: h.SameChild,
	}
}

func (hermes) Coordinator() CoordinatorSpec {
	return CoordinatorSpec{
		BootstrapAdvice: hermesBootstrapAdvice,
	}
}

func (hermes) Tiers() map[string]Tier           { return nil }
func (hermes) AgentType() string                { return "" }
func (hermes) Models() ModelSpec                { return ModelSpec{Classify: genericModelClass} }
func (hermes) SpawnLine(s Spawn) string         { return (Generic{}).SpawnLine(s) }
func (hermes) ResumeLine(string, string) string { return "" }

func (h hermes) Limits(env Env, _ string) Limits {
	return Limits{
		OutputBytes: 50000,
		ToolTimeout: h.toolLimit(env),
	}
}

func (h hermes) Transcripts() TranscriptReader { return h }
func (hermes) Telemetry() Telemetry            { return nil }
func (hermes) Headless() Headless              { return nil }

func (h hermes) EndVerdict(transcript string) EndVerdict {
	if h.Ended(transcript) {
		return EndYes
	}
	return EndNo
}

func (hermes) ChildLive(string) (bool, error) { return false, nil }

// Caller: a Hermes process's session and its home (HERMES_HOME, else
// ~/.hermes). Hermes stamps HERMES_DELEGATED_CHILD_CONTEXT into every
// subprocess of a delegate_task child (agent/delegation_context.py,
// tools/environments/local.py), and a child has its own HERMES_SESSION_ID:
// with the marker the caller is a child, without it the session's own agent,
// the coordinator (a child that ran next was taken for a newer
// coordinator; a coordinator's own prompt fetch went unrefused).
func (hermes) Caller(env Env) Caller {
	c := Caller{Harness: "hermes", Session: env("HERMES_SESSION_ID"), Root: home(env, "HERMES_HOME", ".hermes"), FromEnv: true}
	switch {
	case c.Session == "":
	case env("HERMES_KANBAN_TASK") != "":
		// A kanban worker's terminal carries the marker too
		// (delegated_child_subprocess_env), and a top-level worker may
		// coordinate: the environment cannot tell. Its delegate_task
		// children have the kanban keys scrubbed, so they are children.
	case env("HERMES_DELEGATED_CHILD_CONTEXT") != "":
		c.Is = IsChild // positive evidence, whatever else the environment holds
	case otherAgent(env):
		// Another harness runs inside a Hermes terminal: HERMES_SESSION_ID
		// is the outer session's, shared by that harness and its children.
	default:
		c.Is = IsSelf
	}
	return c
}

// SameChild: a Hermes child has its own session, the one it fetched with.
func (hermes) SameChild(owner, caller Caller) bool { return owner.Session == caller.Session }

// hermesLogs are the delegation logs under root.
func hermesLogs(root string) []string {
	logs, _ := filepath.Glob(filepath.Join(root, "cache", "delegation", "live", "*", "task-*.log"))
	return logs
}

// hermesHead is the start of a delegation log, where its goal line is.
const hermesHead = 16 << 10

// Only the initial goal and kickoff context are evidence. Their text can
// span lines; subsequent tool output and user turns cannot establish a claim.
var hermesEvent = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}\s+\w+\s*\|`)
var hermesKickoff = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}\s+user\s+\|\s+kickoff: `)

// hermesClaims finds every claim a brief names, in the syntax the CLI parses:
// --claim, then exactly one '=' or a run of spaces and tabs, then the value
// up to the next whitespace. The value is compared exactly: Go's flag
// parsing keeps everything after the first '=', so --claim==T is "=T".
var hermesClaims = regexp.MustCompile(`--claim(?:=|[ \t]+)(\S+)`)

// hermesNamesClaim reports whether the log head's goal or kickoff text names
// token as its first claim (firstClaimIs). Only the brief is evidence. Hermes logs a goal and
// kickoff cut at about 500 characters and records neither the child's
// session nor its parent's, so nothing past the cut, and nothing the child
// did later, can bind the log to a caller. A coordinator
// passes the brief verbatim, its command first.
func hermesNamesClaim(head []byte, token string) bool {
	var brief []byte
	goal, kickoff, events := false, false, false
	for _, line := range bytes.Split(head, []byte("\n")) {
		if hermesEvent.Match(line) {
			if events || !hermesKickoff.Match(line) {
				break // only the goal and the first event, the kickoff, are the brief
			}
			events, goal, kickoff = true, false, true
		} else if !events {
			if bytes.HasPrefix(line, []byte("goal: ")) {
				goal = true
			}
			if bytes.HasPrefix(line, []byte("started: ")) {
				goal = false
			}
		}
		if goal || kickoff {
			brief = append(append(brief, line...), '\n')
		}
	}
	return firstClaimIs(brief, token)
}

// firstClaimIs reports whether the first claim brief names is token. A brief
// starts with its command, which the child runs first; a claim the work text
// after it mentions (a task about stale claims) is not the brief's.
func firstClaimIs(brief []byte, token string) bool {
	m := hermesClaims.FindSubmatch(brief)
	return m != nil && string(m[1]) == token
}

// Resolve: the one delegation log, written no earlier than the hand-out,
// whose goal or kickoff line names the claim token; its agent id is
// <delegation>/task-<n>.
func (hermes) Resolve(root, _ string, wants []Want) map[Want]Child {
	logs := hermesLogs(root)
	out := map[Want]Child{}
	for _, w := range wants {
		if w.Token == "" {
			continue
		}
		var found []string
		for _, p := range logs {
			fi, err := os.Stat(p)
			if err != nil || (!w.After.IsZero() && fi.ModTime().Before(w.After)) {
				continue
			}
			f, err := os.Open(p)
			if err != nil {
				continue
			}
			buf := make([]byte, hermesHead)
			n, _ := f.Read(buf)
			f.Close()
			if hermesNamesClaim(buf[:n], w.Token) {
				found = append(found, p)
			}
		}
		if len(found) == 1 {
			p := found[0]
			agent := filepath.Base(filepath.Dir(p)) + "/" + strings.TrimSuffix(filepath.Base(p), ".log")
			if w.Agent == "" || w.Agent == agent {
				out[w] = Child{Agent: agent, Transcript: p}
			}
		}
	}
	return out
}

// Ended: the log's last line is its final end line ("final | end status=").
// A child turn that failed ends the same way, "final | end status=failed
// exit_reason=... error: ..." (finalize in tools/delegation_live_log.py);
// Hermes's failed-turn notice ("This turn did not complete. ...") goes to the
// session database only.
func (hermes) Ended(transcript string) bool {
	last := ""
	return tailLines(transcript, func(line []byte) { last = string(line) }) && hermesEnd.MatchString(last)
}

var hermesEnd = regexp.MustCompile(`^\S+\s+final\s+\|\s+end status=`)

// hermesTool is one tool call line of a delegation log: "-> name(args".
var hermesTool = regexp.MustCompile(`^\S+\s+tool\s+\|\s+->\s+([a-z_]+)\((.*)$`)

// hermesLines is the line range Hermes appends to a read_file preview
// ("prompt.md L1-200").
var hermesLines = regexp.MustCompile(`\s+L\d+(?:-\d+)?$`)

// ReadAny: a tool call naming the body's full path is a read. Hermes shows a
// read_file by its file's base name alone (agent/display.py
// _preview_read_file), so a read_file of prompt.md cannot tell this unit's
// body from any other. Its result line can (G5): Hermes logs the tool's JSON
// result, whitespace collapsed and cut at 400 characters
// (tools/delegation_live_log.py), so a read_file result whose content
// preview is the start of this body, at least hermesPreviewMin characters of
// it, is a read. A base-name read with no such result is unknown (context
// unverified), never passed.
func (hermes) ReadAny(transcript string, paths []string) (bool, bool) {
	read, baseOnly, calls := false, false, 0
	var bodies []string // each body as Hermes numbers it, whitespace collapsed
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			bodies = append(bodies, collapseSpace(numberLines(string(b))))
		}
	}
	ok := eachLine(transcript, func(line []byte) {
		line = bytes.TrimRight(line, "\n")
		if read {
			return
		}
		if r := hermesReadResult.FindSubmatch(line); r != nil {
			if p := collapseSpace(hermesPreview(string(r[1]))); len(p) >= hermesPreviewMin {
				for _, b := range bodies {
					if strings.HasPrefix(b, p) {
						read = true
					}
				}
			}
			return
		}
		m := hermesTool.FindSubmatch(line)
		if m == nil {
			return
		}
		calls++
		name, args := string(m[1]), strings.TrimSuffix(string(m[2]), ")")
		if name == "read_file" {
			args = hermesLines.ReplaceAllString(args, "")
			for _, p := range paths {
				switch args {
				case p:
					read = true
				case filepath.Base(p):
					baseOnly = true
				}
			}
			return
		}
		read = namesAny(args, paths)
	})
	switch {
	case !ok:
		return false, false
	case read:
		return true, true
	case baseOnly:
		return false, false
	}
	return false, calls > 0
}

// hermesReadResult is a successful read_file result line of a delegation
// log, its JSON result in group 1.
var hermesReadResult = regexp.MustCompile(`^\S+\s+result\s+\|\s+read_file ok[^:]*: (\{.*)$`)

// hermesPreviewMin is the shortest content preview that counts as a read of
// a body: shorter, it could be any file's start.
const hermesPreviewMin = 200

// hermesPreview is the content a read_file result line shows: the JSON
// "content" string as far as the 400-character cut kept it, decoded.
func hermesPreview(result string) string {
	const key = `{"content": "`
	if !strings.HasPrefix(result, key) {
		return ""
	}
	s := result[len(key):]
	if i := strings.LastIndex(s, " …(+"); i >= 0 && strings.HasSuffix(s, " chars)") {
		s = s[:i]
	}
	// The string ends at its first unescaped quote, or where the cut fell.
	for i, esc := 0, false; i < len(s); i++ {
		switch {
		case esc:
			esc = false
		case s[i] == '\\':
			esc = true
		case s[i] == '"':
			s = s[:i]
			i = len(s)
		}
	}
	// A cut inside an escape leaves it unfinished: drop up to its length.
	for cut := 0; cut <= 6 && cut <= len(s); cut++ {
		var out string
		if json.Unmarshal([]byte(`"`+s[:len(s)-cut]+`"`), &out) == nil {
			return out
		}
	}
	return ""
}

// numberLines is text as Hermes's read_file shows it: "1|first\n2|second".
func numberLines(text string) string {
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strconv.Itoa(i+1) + "|" + l
	}
	return strings.Join(lines, "\n")
}

// collapseSpace joins s's words with single spaces, as Hermes's log lines do.
func collapseSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// toolLimit: Claude Code's Bash tool stops a command after 120 s unless the
// call asks for more (BASH_DEFAULT_TIMEOUT_MS sets that default).
func (claude) toolLimit(env Env) time.Duration {
	if ms, err := strconv.Atoi(env("BASH_DEFAULT_TIMEOUT_MS")); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return 120 * time.Second
}

// toolLimit: Hermes's terminal tool times a command out after the timeout
// the model passes on that call, TERMINAL_TIMEOUT seconds (180 when unset)
// only when it passes none (tools/terminal_tool.py).
func (hermes) toolLimit(env Env) time.Duration {
	if s, err := strconv.Atoi(env("TERMINAL_TIMEOUT")); err == nil && s > 0 {
		return min(time.Duration(s)*time.Second, hermesCallLimit)
	}
	return hermesCallLimit
}

// hermesCallLimit is the shortest per-call terminal timeout Hermes models
// were seen to pass to a workflow command.
const hermesCallLimit = 30 * time.Second

// otherAgent reports whether env shows an agent harness other than Hermes.
func otherAgent(env Env) bool {
	for _, m := range markersExcept(env, "hermes") {
		if !weakMarker(m) {
			return true
		}
	}
	return false
}

// weakMarker reports whether m is a registered adapter's weak marker:
// one a process inherits whatever harness it is.
func weakMarker(m string) bool {
	for _, a := range registry {
		if slices.Contains(a.Identity().WeakMarkers, m) {
			return true
		}
	}
	return false
}
