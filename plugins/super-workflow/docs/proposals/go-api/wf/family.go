package wf

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/childenv"
	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// HeadlessConfig is a run's configuration of its cross-harness children
// (units whose state hints a Family): journaled at the run's start, so a
// resume spawns them the same way. Every field is the user's: a definition
// names only a family, never an argv, a home or an environment.
//
// Owns: how a family resolves to a harness (Other), which login a child
// harness uses (Homes), what is scrubbed from a child's environment beyond
// the harnesses' own identities (EnvDrop), and a launch that replaces an
// adapter's default argv (Cmd).
// Does not: decide which units run where (the definition's OnFamily does) or
// confine a child (its own CLI's native protections do).
type HeadlessConfig struct {
	// Other maps a coordinator harness, or "other" for every coordinator, to
	// the harness FamilyOther means for it. The defaults are
	// claude -> codex and codex -> claude; a coordinator with neither has
	// no other family.
	Other map[string]string `json:",omitempty"`
	// Homes maps a child harness to its login home (its HeadlessHome
	// variable); unset, the child inherits the coordinator's environment.
	Homes map[string]string `json:",omitempty"`
	// Bins maps a child harness to its CLI executable (a bare name on PATH
	// or an absolute path) in place of the adapter's default, staying on
	// the built-in launch path (stream reading, seed/fork and subscription
	// proof remain active).
	Bins map[string]string `json:",omitempty"`
	// EnvDrop are more environment names (a trailing * matches a prefix)
	// scrubbed from every child, for tools the engine does not know by name.
	EnvDrop []string `json:",omitempty"`
	// NoMCP disables login-home MCP servers on headless children where the
	// harness supports it.
	NoMCP bool `json:",omitempty"`
	// MCPConfig, when set, is an absolute path to an MCP configuration file
	// passed to headless children where the harness supports it.
	MCPConfig string `json:",omitempty"`
	// ExtraAllowedTools are additional tool permission rules appended to
	// the built-in launch's allow list where the harness supports it.
	ExtraAllowedTools []string `json:",omitempty"`
	// DisallowedTools are tool permission rules explicitly denied on the
	// built-in launch where the harness supports it.
	DisallowedTools []string `json:",omitempty"`
	// MinMCPTools maps an MCP server name to the minimum number of tools that
	// server must expose in the headless child's initialization event.
	MinMCPTools map[string]int `json:",omitempty"`
	// BuiltinTools restricts the built-in tool set on headless children where
	// the harness supports it (e.g. Claude `--tools`). Bare tool names, or
	// sole "default" / "none".
	BuiltinTools []string `json:",omitempty"`
	// NoSkills disables all slash commands / skills on headless children where
	// the harness supports a blanket disable flag.
	NoSkills bool `json:",omitempty"`
	// DisabledSkillPaths are absolute SKILL.md paths to disable on headless
	// children where the harness supports per-path skill isolation.
	DisabledSkillPaths []string `json:",omitempty"`
	// Sandbox overrides the headless child's sandbox policy where the
	// harness supports it (off, read-only, workspace-write,
	// danger-full-access, inherit; default: off).
	Sandbox harness.HeadlessSandbox `json:",omitempty"`
	// RoleSandbox maps a role/state selector to a per-role headless sandbox
	// policy override (off, read-only, workspace-write, danger-full-access,
	// inherit). Keys match state labels or qualified state names, with exact
	// qualified state names taking precedence over labels.
	RoleSandbox map[string]harness.HeadlessSandbox `json:",omitempty"`
	// Profile selects a named CLI configuration profile for headless
	// children where the harness supports it.
	Profile string `json:",omitempty"`
	// Cmd maps a child harness to a JSON-argv launch template that replaces
	// the adapter's default; placeholders as headlessPlaceholders lists.
	Cmd map[string][]string `json:",omitempty"`
	// SubscriptionOnly keeps every child on its harness's subscription
	// login: the names that switch a CLI to a metered API account or
	// another provider (harness.HeadlessBilling) are scrubbed from its
	// environment, and the preflight offers a harness only when its login
	// check proves a subscription (HeadlessProfile.SubscriptionLogin); a
	// harness that cannot prove one, or a launch of the user's own (Cmd),
	// is unavailable.
	SubscriptionOnly bool `json:",omitempty"`
	// All, when set, makes every agent unit of the run a headless child,
	// for a coordinator with no subagents of its own (a driver program):
	// a state that names no family runs on harness All, a named family
	// runs headless even when it is the coordinator's own harness, and
	// FamilyOther is All's other family, not the coordinator's.
	All string `json:",omitempty"`
	// HandleEnv, when set, is an environment variable every headless child
	// is started with, holding a name the engine mints for that child
	// (HeadlessStartedData.Handle): an identity of its own for a tool
	// that seats or addresses processes by a name in their environment.
	// The engine gives the name no meaning.
	HandleEnv string `json:",omitempty"`
	// RoleTools maps a role/state selector to per-role MCP and tool-permission
	// overrides merged on top of run-wide HeadlessConfig defaults, static
	// Agent.Dispatch options, and SpawnGraph NodeSpec.Tools. Keys match state
	// labels (Agent.Labels / Def.Labels / Map.Labels / SpawnGraph.Labels) or
	// qualified state names ("child/State" or "State"). Qualified state names
	// take precedence over label matches.
	RoleTools map[string]ToolPolicy `json:",omitempty"`
	// SkipMCPCheck disables the automatic init-event MCP server connection
	// health check for headless children of this run.
	SkipMCPCheck bool `json:",omitempty"`
	// PersistLeafForks disables automatic ephemeral mode on leaf forked launches
	// for harnesses whose HeadlessFork.EphemeralLeafForks is true (Codex),
	// persisting leaf rollouts for post-run debugging, per-call rollout telemetry,
	// and in-place resume at the cost of Call-1 prompt_cache_key preservation.
	PersistLeafForks bool `json:",omitempty"`
}

// problem is what makes cfg unusable, nil when nothing does. A nil cfg has
// none. The handle variable must be a variable name that the launch does
// not own (harness.HeadlessReserved): under one of those the handle would
// replace the child's binding to its unit, its harness identity or login
// home, or put back a billing variable a subscription-only run removed.
// Nor may it be one the child's supervisor sets or drops at launch (PWD,
// what childenv drops for a command), where the handle would not arrive,
// or PATH or HOME, by which the program and its login are found.
func (cfg *HeadlessConfig) problem() error {
	if cfg == nil {
		return nil
	}
	if cfg.Sandbox != "" {
		if _, err := harness.ParseHeadlessSandbox(string(cfg.Sandbox)); err != nil {
			return fmt.Errorf("%w: %v", ErrRejected, err)
		}
	}
	if cfg.MCPConfig != "" {
		if why := validateMCPConfigPath(cfg.MCPConfig, false); why != "" {
			return fmt.Errorf("%w: %s", ErrRejected, why)
		}
	}
	for _, r := range cfg.ExtraAllowedTools {
		if why := validateToolRule(r); why != "" {
			return fmt.Errorf("%w: --headless-allow-tool: %s", ErrRejected, why)
		}
	}
	for _, r := range cfg.DisallowedTools {
		if why := validateToolRule(r); why != "" {
			return fmt.Errorf("%w: --headless-disallow-tool: %s", ErrRejected, why)
		}
	}
	for _, srv := range slices.Sorted(maps.Keys(cfg.MinMCPTools)) {
		if err := form.CheckMCPServerName(srv); err != nil {
			return fmt.Errorf("%w: --headless-min-mcp-tools: %v", ErrRejected, err)
		}
		if cfg.MinMCPTools[srv] <= 0 {
			return fmt.Errorf("%w: --headless-min-mcp-tools: server %q count must be positive (got %d)", ErrRejected, srv, cfg.MinMCPTools[srv])
		}
	}
	if cfg.NoMCP && cfg.MCPConfig == "" && len(cfg.MinMCPTools) > 0 {
		return fmt.Errorf("%w: --headless-min-mcp-tools cannot be combined with --headless-no-mcp without --headless-mcp-config", ErrRejected)
	}
	if len(cfg.BuiltinTools) > 0 {
		if err := form.CheckBuiltinTools(cfg.BuiltinTools); err != nil {
			return fmt.Errorf("%w: --headless-builtin-tools: %v", ErrRejected, err)
		}
	}
	for _, sp := range cfg.DisabledSkillPaths {
		if why := validateSkillPath(sp, false); why != "" {
			return fmt.Errorf("%w: --headless-disable-skill: %s", ErrRejected, why)
		}
	}
	if cfg.NoSkills && len(cfg.DisabledSkillPaths) > 0 {
		return fmt.Errorf("%w: --headless-disable-skill cannot be combined with --headless-no-skills", ErrRejected)
	}
	for _, role := range slices.Sorted(maps.Keys(cfg.RoleTools)) {
		if !validRoleSelector(role) {
			return fmt.Errorf("%w: invalid headless role selector %q", ErrRejected, role)
		}
		if why := validateToolPolicy(cfg.RoleTools[role], false); why != "" {
			return fmt.Errorf("%w: headless role %q: %s", ErrRejected, role, why)
		}
	}
	for _, role := range slices.Sorted(maps.Keys(cfg.RoleSandbox)) {
		if !validRoleSelector(role) {
			return fmt.Errorf("%w: invalid headless role selector %q", ErrRejected, role)
		}
		if _, err := harness.ParseHeadlessSandbox(string(cfg.RoleSandbox[role])); err != nil {
			return fmt.Errorf("%w: headless role %q: %v", ErrRejected, role, err)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(cfg.Homes)) {
		if cfg.Homes[h] == "" {
			continue
		}
		norm := normalizeHarness(h)
		if hl := harness.HeadlessFor(norm); hl != nil && hl.EnvSpec().LoginHomeVar == "" {
			return fmt.Errorf("%w: %s", ErrRejected, noLoginHomeMessage(norm))
		}
	}
	if cfg.HandleEnv == "" {
		return nil
	}
	if !validEnvName(cfg.HandleEnv) {
		return fmt.Errorf("%w: the child handle variable %q is not an environment variable name", ErrRejected, cfg.HandleEnv)
	}
	if slices.Contains(handleEnvLaunchNames, cfg.HandleEnv) || childenv.Drops(childenv.Command, cfg.HandleEnv) {
		return fmt.Errorf("%w: the child handle variable %s is one the start of a child sets, drops or resolves the program by: name another", ErrRejected, cfg.HandleEnv)
	}
	if len(harness.ScrubbedEnv([]string{cfg.HandleEnv + "=x"}, harness.HeadlessReserved())) == 0 {
		return fmt.Errorf("%w: the child handle variable %s is one the launch of a headless child owns (its unit binding, harness identity, login home or billing): name another", ErrRejected, cfg.HandleEnv)
	}
	return nil
}

// handleEnvLaunchNames are the names the start of a child sets (PWD, by
// childenv.InDir) or finds the program and its login home by.
var handleEnvLaunchNames = []string{"PWD", "PATH", "HOME"}

// validEnvName reports whether s can name an environment variable: ASCII
// letters, digits and underscores, not starting with a digit.
func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// customCmd is the run's own launch of harness h's children, nil when it
// has none (cfg may be nil).
func (cfg *HeadlessConfig) customCmd(h string) []string {
	if cfg == nil {
		return nil
	}
	return cfg.Cmd[h]
}

// bin is the run's configured CLI executable for harness h, "" when it uses
// the adapter's default (cfg may be nil).
func (cfg *HeadlessConfig) bin(h string) string {
	if cfg == nil {
		return ""
	}
	return cfg.Bins[h]
}

func (cfg *HeadlessConfig) persistLeafForks() bool {
	return cfg != nil && cfg.PersistLeafForks
}

// baseToolPolicy extracts the run-wide default ToolPolicy from cfg.
func (cfg *HeadlessConfig) baseToolPolicy() ToolPolicy {
	if cfg == nil {
		return ToolPolicy{}
	}
	return ToolPolicy{
		NoMCP:              cfg.NoMCP,
		MCPConfig:          cfg.MCPConfig,
		AllowedTools:       cfg.ExtraAllowedTools,
		DisallowedTools:    cfg.DisallowedTools,
		MinMCPTools:        cfg.MinMCPTools,
		BuiltinTools:       cfg.BuiltinTools,
		NoSkills:           cfg.NoSkills,
		DisabledSkillPaths: cfg.DisabledSkillPaths,
	}
}

// applySpawn fills base with the run's additive launch controls for harness h
// (binary pin, MCP policy, and extra allowed or disallowed tools).
func (cfg *HeadlessConfig) applySpawn(h string, base harness.HeadlessSpawn) harness.HeadlessSpawn {
	if cfg == nil {
		return base
	}
	base.Bin = cfg.Bins[h]
	base.NoMCP = cfg.NoMCP
	base.MCPConfig = cfg.MCPConfig
	base.ExtraAllowedTools = cfg.ExtraAllowedTools
	base.DisallowedTools = cfg.DisallowedTools
	base.BuiltinTools = cfg.BuiltinTools
	base.NoSkills = cfg.NoSkills
	base.DisabledSkillPaths = cfg.DisabledSkillPaths
	if len(cfg.MinMCPTools) > 0 {
		base.MinMCPTools = maps.Clone(cfg.MinMCPTools)
	}
	base.Sandbox = cfg.Sandbox
	base.Profile = cfg.Profile
	return base
}

// applySpawnWithPolicy fills base with the run's launch controls for harness h
// using the resolved per-unit ToolPolicy eff.
func (cfg *HeadlessConfig) applySpawnWithPolicy(h string, eff ToolPolicy, base harness.HeadlessSpawn) harness.HeadlessSpawn {
	if cfg != nil {
		base.Bin = cfg.Bins[h]
		base.Sandbox = cfg.Sandbox
		base.Profile = cfg.Profile
	}
	base.NoMCP = eff.NoMCP
	base.MCPConfig = eff.MCPConfig
	base.ExtraAllowedTools = eff.AllowedTools
	base.DisallowedTools = eff.DisallowedTools
	base.BuiltinTools = eff.BuiltinTools
	base.NoSkills = eff.NoSkills
	base.DisabledSkillPaths = eff.DisabledSkillPaths
	if len(eff.MinMCPTools) > 0 {
		base.MinMCPTools = maps.Clone(eff.MinMCPTools)
	}
	return base
}

// headlessPlaceholders are the words a Cmd template may hold; spawn
// replaces each with its value for the unit.
var headlessPlaceholders = []string{"{workspace}", "{state}", "{run}", "{unit}", "{model}", "{effort}", "{session}", "{wf}"}

// resolveFamily is the harness f names for a coordinator of harness coord:
// "" for the coordinator's own (no hint, or a named harness equal to it),
// the named harness, or FamilyOther's mapping. Under HeadlessConfig.All it
// is never "": see there. ok is false when f is
// FamilyOther and coord has no other family.
func resolveFamily(f Family, coord string, cfg *HeadlessConfig) (target string, ok bool) {
	coord = normalizeHarness(coord)
	all := ""
	if cfg != nil {
		all = normalizeHarness(cfg.All)
	}
	if all != "" {
		// Every unit is a headless child (HeadlessConfig.All): the
		// harness "own" and "other" are relative to is All, and no
		// resolution is the coordinator's own subagent.
		coord = all
	}
	switch f {
	case "":
		return all, true
	case FamilyOther:
		other := harness.For(coord).Coordinator().DefaultPeerHarness
		if cfg != nil {
			if o, set := cfg.Other["other"]; set {
				other = o
			}
			if o, set := cfg.Other[coord]; set {
				other = o
			}
		}
		other = normalizeHarness(other)
		if other == "" || other == coord {
			return "", false
		}
		return other, true
	}
	if t := normalizeHarness(string(f)); t != coord || all != "" {
		return t, true
	}
	return "", true
}

// familyStates are the families hinted by def's agent states and the
// states of its children, each with the tiers its states use; "" is the
// states that hint none.
func familyStates(def *Def) map[Family][]Tier {
	out := map[Family]map[Tier]bool{}
	seen := map[*Def]bool{}
	var walk func(d *Def)
	walk = func(d *Def) {
		if d == nil || seen[d] {
			return
		}
		seen[d] = true
		for _, n := range d.nodes {
			k, ok := n.kind.(*agentKind)
			if !ok {
				continue
			}
			h := hintsOf(k.dispatch)
			if out[h.Family] == nil {
				out[h.Family] = map[Tier]bool{}
			}
			if h.Tier != "" {
				out[h.Family][h.Tier] = true
			}
			if k.retry != nil {
				for _, step := range k.retry.escalate {
					if step.Tier != "" {
						out[h.Family][step.Tier] = true
					}
				}
			}
		}
		for _, ch := range d.childDefs() {
			walk(ch)
		}
	}
	walk(def)
	res := map[Family][]Tier{}
	for f, ts := range out {
		res[f] = []Tier{}
		for _, t := range dispatchTiers {
			if ts[t] {
				res[f] = append(res[f], t)
			}
		}
	}
	return res
}

func resolvedStateTargets(def *Def, coord string, cfg *HeadlessConfig, rules []LabelRule) (children map[string][]Tier, own []Tier) {
	children = map[string][]Tier{}
	ownUsed := map[Tier]bool{}
	walkDefAgentStates(def, func(_ string, _ *node, k *agentKind, effLabels []string) {
		h := hintsOf(k.dispatch)
		m := matchLabelRules(effLabels, rules)
		fam := h.Family
		if m.harnessSet {
			fam = Family(m.harness)
		}
		t, ok := resolveFamily(fam, coord, cfg)
		if !ok {
			return
		}
		var stateTiers []Tier
		if h.Tier != "" {
			stateTiers = append(stateTiers, h.Tier)
		}
		if k.retry != nil {
			for _, step := range k.retry.escalate {
				if step.Tier != "" {
					stateTiers = append(stateTiers, step.Tier)
				}
			}
		}
		if t == "" {
			for _, tier := range stateTiers {
				ownUsed[tier] = true
			}
			return
		}
		if children[t] == nil {
			children[t] = []Tier{}
		}
		for _, tier := range stateTiers {
			if !slices.Contains(children[t], tier) {
				children[t] = append(children[t], tier)
			}
		}
	})
	for t := range children {
		slices.SortFunc(children[t], func(a, b Tier) int {
			return slices.Index(dispatchTiers, a) - slices.Index(dispatchTiers, b)
		})
	}
	for _, t := range dispatchTiers {
		if ownUsed[t] {
			own = append(own, t)
		}
	}
	return children, own
}

// childTargets are the harnesses def's family hints and @<label>.harness rules
// resolve to for a coordinator of harness coord, each with the tiers its states
// use, the coordinator's own harness left out.
func childTargets(def *Def, coord string, cfg *HeadlessConfig, labelRules ...[]LabelRule) map[string][]Tier {
	children, _ := resolvedStateTargets(def, coord, cfg, flattenLabelRules(labelRules...))
	return children
}

// coordinatorTiers are the tiers used by def's coordinator-owned agent states
// (those whose family and @<label>.harness rules resolve to the coordinator
// itself, not to a headless child harness), in dispatchTiers order. Under
// HeadlessConfig.All there are none.
func coordinatorTiers(def *Def, coord string, cfg *HeadlessConfig, labelRules ...[]LabelRule) []Tier {
	_, own := resolvedStateTargets(def, coord, cfg, flattenLabelRules(labelRules...))
	return own
}

// qualifiedHarness is the harness a --model-map key is qualified with
// ("codex.strong" -> codex, "strong"), or "" for an unqualified key. Only a
// registered harness name qualifies: a model with a dot stays a model.
func qualifiedHarness(key string) (h, rest string) {
	return form.ParseQualifiedHarnessKey(key, func(pre string) bool {
		return harness.Known(pre) && harness.Canonical(pre) == pre
	})
}

// ownKeys is modelMap without its harness-qualified keys: the map the
// coordinator's own harness resolves with.
func ownKeys(modelMap map[string]string) map[string]string {
	if modelMap == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range modelMap {
		if h, _ := qualifiedHarness(k); h == "" {
			out[k] = v
		}
	}
	return out
}

// headlessAll returns the normalized HeadlessConfig.All target harness, or "".
func headlessAll(cfg *HeadlessConfig) string {
	if cfg == nil {
		return ""
	}
	return normalizeHarness(cfg.All)
}

func isBareTierKey(k string) bool {
	for _, t := range dispatchTiers {
		if k == string(t) {
			return true
		}
	}
	return false
}

func isBareTierEffortKey(k string) bool {
	for _, t := range dispatchTiers {
		if k == string(t)+effortKeySuffix {
			return true
		}
	}
	return false
}

// keysFor is modelMap's keys qualified with harness h, unqualified: the map
// a child harness resolves with ("codex.strong=x" is "strong=x" for codex).
func keysFor(modelMap map[string]string, h string) map[string]string {
	out := map[string]string{}
	for k, v := range modelMap {
		if q, rest := qualifiedHarness(k); q == h {
			out[rest] = v
		}
	}
	return out
}

// keysForTarget returns the unqualified --model-map entries that apply to
// headless child harness target. Normally only keys qualified with target
// ("codex.strong=...") apply; under HeadlessConfig.All, bare keys apply as
// fallback to the run's default headless harness All, with target-qualified
// keys (including <target>.all and <target>.all.effort) taking precedence.
func keysForTarget(modelMap map[string]string, target string, cfg *HeadlessConfig) map[string]string {
	target = normalizeHarness(target)
	qual := keysFor(modelMap, target)
	all := headlessAll(cfg)
	if all == "" || target != all {
		return qual
	}
	bare := ownKeys(modelMap)
	if len(bare) == 0 {
		return qual
	}
	_, qualHasAll := qual[allTiersKey]
	_, qualHasAllEffort := qual[allTiersKey+effortKeySuffix]
	out := map[string]string{}
	for k, v := range bare {
		if qualHasAll && isBareTierKey(k) {
			continue
		}
		if qualHasAllEffort && isBareTierEffortKey(k) {
			continue
		}
		out[k] = v
	}
	for k, v := range qual {
		out[k] = v
	}
	return out
}

// childTables resolves, for a coordinator of harness coord, every child
// harness def's family hints reach: its tier table under the map's keys
// for that target (keysForTarget). A value the child harness refuses is
// errBadModelMap.
func childTables(def *Def, coord string, modelMap map[string]string, cfg *HeadlessConfig, labelRules ...[]LabelRule) (map[string]SegmentModels, error) {
	return childTablesWith(def, coord, modelMap, cfg, modelCheckOpts{cfg: cfg}, labelRules...)
}

func childTablesWith(def *Def, coord string, modelMap map[string]string, cfg *HeadlessConfig, opts modelCheckOpts, labelRules ...[]LabelRule) (map[string]SegmentModels, error) {
	opts.cfg = cfg
	rules := flattenLabelRules(labelRules...)
	targets := childTargets(def, coord, cfg, rules)
	if len(targets) == 0 {
		return nil, nil
	}
	out := map[string]SegmentModels{}
	for t, tiers := range targets {
		own := keysForTarget(modelMap, t, cfg)
		resolved, _, err := resolveTiersWith(t, tiers, own, true, opts)
		if err != nil {
			return nil, fmt.Errorf("%s children: %w", t, err)
		}
		sm := SegmentModels{Harness: t, From: ModelsFromDefaults}
		if len(own) > 0 {
			sm.ModelMap, sm.From = maps.Clone(own), ModelsFromMap
		}
		for tier, tm := range resolved {
			if sm.Models == nil {
				sm.Models, sm.Efforts = map[string]string{}, map[string]string{}
			}
			sm.Models[tier], sm.Efforts[tier] = tm.Model, tm.Effort
			if tm.Effort == "" {
				sm.Efforts[tier] = EffortHarnessDefault
			}
		}
		out[t] = sm
	}
	return out, nil
}

// childModels is the table a unit for child harness target spawns with in
// a segment whose models are sm: the journaled one, else (a segment bound
// before the run had child tables) a fresh resolution under sm's map.
func (c *cycle) childModels(sm SegmentModels, coord, target string) SegmentModels {
	if cm, ok := sm.Children[target]; ok {
		return cm
	}
	tables, err := childTables(c.st.def, coord, sm.ModelMap, c.headless(), sm.LabelRules)
	if err == nil {
		if cm, ok := tables[target]; ok {
			return cm
		}
	}
	return SegmentModels{Harness: target, ModelMap: nilIfEmpty(keysForTarget(sm.ModelMap, target, c.headless()))}
}

// headless is the run's journaled HeadlessConfig; nil when it set none.
func (c *cycle) headless() *HeadlessConfig {
	if c.st.started == nil {
		return nil
	}
	return c.st.started.Headless
}

// errNoFamily is a FamilyOther unit whose coordinator has no other family.
func errNoFamily(coord string) error {
	return fmt.Errorf("%w: this state runs on the other family, and coordinator harness %s has none (set one with run --family %s=<harness>)", ErrUnavailable, coord, coord)
}

// familyUnavailable is why child harness target cannot run units now, from
// the current segment's preflight (harness_checked); "" when it passed or
// was not checked (a library engine without EngineOptions.HeadlessCheck).
func (c *cycle) familyUnavailable(target string) string {
	chk, ok := c.st.harnessChecks[target]
	if !ok || chk.Available {
		return ""
	}
	why := fmt.Sprintf("harness %s is unavailable for %s children: %s", target, chk.Coordinator, chk.Why)
	if chk.Fix != "" {
		why += "; fix: " + chk.Fix
	}
	return why
}

// checkChildHarnesses journals the preflight of every child harness def's
// family hints reach from coordinator harness coord: once per segment, at
// its binding. Without EngineOptions.HeadlessCheck nothing is checked.
func (c *cycle) checkChildHarnesses(coord string) error {
	check := c.e.opts.HeadlessCheck
	if check == nil {
		return nil
	}
	var rules []LabelRule
	if sm, err := c.currentModels(coord); err == nil {
		rules = sm.LabelRules
	}
	targets := childTargets(c.st.def, coord, c.headless(), rules)
	names := slices.Sorted(maps.Keys(targets))
	for _, t := range names {
		// A literal stand-in claim, as the hand-out sizes its offers: the
		// check reads the line's words, and a Codex rule matches its prefix.
		d := check(t, coord, c.headless(), c.spawnLine(strings.Repeat("0", 16)))
		d.Harness, d.Coordinator = t, coord
		if err := c.emitAs("", "", 0, JournalHarnessChecked, 0, d); err != nil {
			return err
		}
	}
	return nil
}
