package wf

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// DefaultRepoProfilePath is the default workspace-relative fallback path for
// profiles.toml when MainConfig.RepoProfilePath is unset.
const DefaultRepoProfilePath = ".super-workflow/profiles.toml"

// ProfileFile is the top-level TOML schema for profiles.toml.
type ProfileFile struct {
	Default  string             `toml:"default"`
	Profiles map[string]Profile `toml:"profiles"`
}

// Profile configures model routing, run parameters, typed options, and
// headless child defaults under [profiles.<name>], with optional per-definition
// overrides under [profiles.<name>.workflows.<def>].
type Profile struct {
	Description string                     `toml:"description"`
	ModelMap    []string                   `toml:"model_map"`
	Params      map[string]string          `toml:"params"`
	Options     map[string]any             `toml:"options"`
	Headless    *ProfileHeadless           `toml:"headless"`
	Workflows   map[string]ProfileWorkflow `toml:"workflows"`
}

// ProfileWorkflow holds definition-scoped overrides under
// [profiles.<name>.workflows.<def>].
type ProfileWorkflow struct {
	ModelMap []string          `toml:"model_map"`
	Params   map[string]string `toml:"params"`
	Options  map[string]any    `toml:"options"`
	Headless *ProfileHeadless  `toml:"headless"`
}

// ProfileHeadless configures headless child launch defaults under
// [profiles.<name>.headless] or [profiles.<name>.workflows.<def>.headless].
type ProfileHeadless struct {
	Harness           string                    `toml:"harness"`
	Sandbox           string                    `toml:"sandbox"`
	Profile           string                    `toml:"profile"`
	SubscriptionOnly  *bool                     `toml:"subscription_only"`
	NoMCP             *bool                     `toml:"no_mcp"`
	MCPConfig         string                    `toml:"mcp_config"`
	SkipMCPCheck      *bool                     `toml:"skip_mcp_check"`
	PersistLeafForks  *bool                     `toml:"persist_leaf_forks"`
	HandleEnv         string                    `toml:"handle_env"`
	EnvDrop           []string                  `toml:"env_drop"`
	Family            map[string]string         `toml:"family"`
	FamilyHomes       map[string]string         `toml:"family_homes"`
	FamilyBins        map[string]string         `toml:"family_bins"`
	AllowTool         []string                  `toml:"allow_tool"`
	DisallowTool      []string                  `toml:"disallow_tool"`
	MinMCPTools       map[string]int            `toml:"min_mcp_tools"`
	BuiltinTools      []string                  `toml:"builtin_tools"`
	NoSkills          *bool                     `toml:"no_skills"`
	DisableSkills     []string                  `toml:"disable_skills"`
	RoleNoMCP         []string                  `toml:"role_no_mcp"`
	RoleMCPConfig     map[string]string         `toml:"role_mcp_config"`
	RoleSandbox       map[string]string         `toml:"role_sandbox"`
	RoleAllowTool     map[string][]string       `toml:"role_allow_tool"`
	RoleDisallowTool  map[string][]string       `toml:"role_disallow_tool"`
	RoleMinMCPTools   map[string]map[string]int `toml:"role_min_mcp_tools"`
	RoleBuiltinTools  map[string][]string       `toml:"role_builtin_tools"`
	RoleNoSkills      []string                  `toml:"role_no_skills"`
	RoleDisableSkills map[string][]string       `toml:"role_disable_skills"`
}

// ProfileLookupOptions configures where LoadProfileCatalog and ResolveProfile
// search for profiles.toml.
type ProfileLookupOptions struct {
	ProfileFile     string      // explicit --profile-file (if non-empty, only this file is loaded)
	Workspace       string      // absolute workspace root for repo-local fallback
	RepoProfilePath string      // workspace-relative fallback (default DefaultRepoProfilePath)
	Env             harness.Env // environment reader for XDG_CONFIG_HOME / HOME (nil -> os.Getenv)
}

// ProfileSource describes one candidate profiles.toml location searched during
// profile discovery.
type ProfileSource struct {
	Kind   string `json:"kind"` // "flag", "user", "repo"
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
}

// ProfileSummary describes one named profile in a ProfileCatalog.
type ProfileSummary struct {
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	Source          string   `json:"source"` // "flag", "user", "repo"
	File            string   `json:"file"`
	ActiveDefault   bool     `json:"activeDefault,omitempty"`
	Shadows         string   `json:"shadows,omitempty"`
	HeadlessHarness string   `json:"headlessHarness,omitempty"`
	HeadlessSandbox string   `json:"headlessSandbox,omitempty"`
	Workflows       []string `json:"workflows,omitempty"`
	ModelMapCount   int      `json:"modelMapCount,omitempty"`
	ParamCount      int      `json:"paramCount,omitempty"`
}

// ProfileCatalog summarizes the searched profile files, active default, and
// resolved profile inventory.
type ProfileCatalog struct {
	Default         string           `json:"default,omitempty"`
	DefaultSource   string           `json:"defaultSource,omitempty"`
	DefaultDisabled bool             `json:"defaultDisabled,omitempty"`
	Searched        []ProfileSource  `json:"searched"`
	Profiles        []ProfileSummary `json:"profiles"`
}

// ResolvedProfile is the validated, merged configuration of one named profile
// (including any [profiles.<name>.workflows.<defName>] overrides).
type ResolvedProfile struct {
	Name            string            `json:"name"`
	Description     string            `json:"description,omitempty"`
	Source          string            `json:"source"` // "flag", "user", "repo"
	File            string            `json:"file"`
	ModelMap        map[string]string `json:"modelMap,omitempty"`
	LabelRules      []LabelRule       `json:"labelRules,omitempty"`
	Params          map[string]string `json:"params,omitempty"`
	BaseOptions     json.RawMessage   `json:"baseOptions,omitempty"`
	WorkflowOptions json.RawMessage   `json:"workflowOptions,omitempty"`
	Headless        *HeadlessConfig   `json:"headless,omitempty"`

	baseParams     map[string]string
	workflowParams map[string]string
}

func (rp *ResolvedProfile) paramsFor(d *Def) map[string]string {
	if rp == nil {
		return nil
	}
	base := d.normalizeAliases(rp.baseParams)
	wfLayer := d.normalizeAliases(rp.workflowParams)
	if len(base) == 0 && len(wfLayer) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(wfLayer))
	maps.Copy(out, base)
	maps.Copy(out, wfLayer)
	return out
}

type loadedProfileSource struct {
	source ProfileSource
	file   ProfileFile
}

func noLoginHomeMessage(norm string) string {
	return fmt.Sprintf("harness %s has no login home environment variable (--family-home is not supported); isolate %s accounts with --family-bin %s=<wrapper> (or family_bins.%s in profiles.toml)", norm, norm, norm, norm)
}

func validEnvDropPattern(v string) bool {
	if v == "" || !utf8.ValidString(v) {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if b <= ' ' || b == 0x7f || b == '=' {
			return false
		}
	}
	return true
}

func cloneHeadlessConfig(in HeadlessConfig) HeadlessConfig {
	out := HeadlessConfig{
		Other:              maps.Clone(in.Other),
		Homes:              maps.Clone(in.Homes),
		Bins:               maps.Clone(in.Bins),
		EnvDrop:            slices.Clone(in.EnvDrop),
		NoMCP:              in.NoMCP,
		MCPConfig:          in.MCPConfig,
		ExtraAllowedTools:  slices.Clone(in.ExtraAllowedTools),
		DisallowedTools:    slices.Clone(in.DisallowedTools),
		MinMCPTools:        maps.Clone(in.MinMCPTools),
		BuiltinTools:       slices.Clone(in.BuiltinTools),
		NoSkills:           in.NoSkills,
		DisabledSkillPaths: slices.Clone(in.DisabledSkillPaths),
		Sandbox:            in.Sandbox,
		RoleSandbox:        maps.Clone(in.RoleSandbox),
		Profile:            in.Profile,
		SubscriptionOnly:   in.SubscriptionOnly,
		All:                in.All,
		HandleEnv:          in.HandleEnv,
		SkipMCPCheck:       in.SkipMCPCheck,
		PersistLeafForks:   in.PersistLeafForks,
	}
	if len(in.Cmd) > 0 {
		out.Cmd = make(map[string][]string, len(in.Cmd))
		for k, v := range in.Cmd {
			out.Cmd[k] = slices.Clone(v)
		}
	}
	if len(in.RoleTools) > 0 {
		out.RoleTools = make(map[string]ToolPolicy, len(in.RoleTools))
		for k, v := range in.RoleTools {
			out.RoleTools[k] = v.clone()
		}
	}
	return out
}

func validateAndBuildProfileHeadless(base *HeadlessConfig, ph *ProfileHeadless) (*HeadlessConfig, error) {
	var out HeadlessConfig
	if base != nil {
		out = cloneHeadlessConfig(*base)
	}
	if ph == nil {
		return out.orNil(), nil
	}
	if ph.Harness != "" {
		h := normalizeHarness(ph.Harness)
		if harness.HeadlessFor(h) == nil {
			return nil, fmt.Errorf("harness %q has no headless launch (have: %s)", ph.Harness, joinComma(headlessNames()))
		}
		out.All = h
	}
	if ph.Sandbox != "" {
		sb, err := harness.ParseHeadlessSandbox(ph.Sandbox)
		if err != nil {
			return nil, err
		}
		out.Sandbox = sb
	}
	if ph.Profile != "" {
		out.Profile = ph.Profile
	}
	if ph.SubscriptionOnly != nil {
		out.SubscriptionOnly = *ph.SubscriptionOnly
	}
	if ph.NoMCP != nil {
		out.NoMCP = *ph.NoMCP
		if out.NoMCP && ph.MCPConfig == "" {
			out.MCPConfig = ""
			out.MinMCPTools = nil
		}
	}
	if ph.MCPConfig != "" {
		if why := validateMCPConfigPath(ph.MCPConfig, false); why != "" {
			return nil, errors.New(why)
		}
		out.MCPConfig = ph.MCPConfig
	}
	if ph.SkipMCPCheck != nil {
		out.SkipMCPCheck = *ph.SkipMCPCheck
	}
	if ph.PersistLeafForks != nil {
		out.PersistLeafForks = *ph.PersistLeafForks
	}
	if ph.HandleEnv != "" {
		if err := (&HeadlessConfig{HandleEnv: ph.HandleEnv}).problem(); err != nil {
			return nil, err
		}
		out.HandleEnv = ph.HandleEnv
	}
	for _, v := range ph.EnvDrop {
		if !validEnvDropPattern(v) {
			return nil, fmt.Errorf("env_drop: want a variable name or a prefix ending in *, got %q", v)
		}
		if !slices.Contains(out.EnvDrop, v) {
			out.EnvDrop = append(out.EnvDrop, v)
		}
	}
	for _, rawK := range slices.Sorted(maps.Keys(ph.Family)) {
		rawH := ph.Family[rawK]
		k, h := normalizeHarness(rawK), normalizeHarness(rawH)
		if k == "" || h == "" {
			return nil, fmt.Errorf("family: want coord=harness, got %q=%q", rawK, rawH)
		}
		if harness.HeadlessFor(h) == nil {
			return nil, fmt.Errorf("family.%s: harness %s has no headless launch (have: %s)", rawK, h, joinComma(headlessNames()))
		}
		if out.Other == nil {
			out.Other = map[string]string{}
		}
		out.Other[k] = h
	}
	for _, rawH := range slices.Sorted(maps.Keys(ph.FamilyHomes)) {
		dir := ph.FamilyHomes[rawH]
		h := normalizeHarness(rawH)
		hl := harness.HeadlessFor(h)
		if hl == nil || !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("family_homes.%s: want absolute directory for a harness with a headless launch, got %q", rawH, dir)
		}
		if hl.EnvSpec().LoginHomeVar == "" {
			return nil, errors.New(noLoginHomeMessage(h))
		}
		if out.Homes == nil {
			out.Homes = map[string]string{}
		}
		out.Homes[h] = dir
	}
	for _, rawH := range slices.Sorted(maps.Keys(ph.FamilyBins)) {
		bin := ph.FamilyBins[rawH]
		h := normalizeHarness(rawH)
		if harness.HeadlessFor(h) == nil || bin == "" || (!filepath.IsAbs(bin) && filepath.Base(bin) != bin) {
			return nil, fmt.Errorf("family_bins.%s: want executable name or absolute path for a harness with a headless launch, got %q", rawH, bin)
		}
		if out.Bins == nil {
			out.Bins = map[string]string{}
		}
		out.Bins[h] = bin
	}
	for _, r := range ph.AllowTool {
		if why := validateToolRule(r); why != "" {
			return nil, fmt.Errorf("allow_tool: %s", why)
		}
		out.ExtraAllowedTools = appendUniqueTools(out.ExtraAllowedTools, []string{r})
	}
	for _, r := range ph.DisallowTool {
		if why := validateToolRule(r); why != "" {
			return nil, fmt.Errorf("disallow_tool: %s", why)
		}
		out.DisallowedTools = appendUniqueTools(out.DisallowedTools, []string{r})
	}
	for _, r := range out.ExtraAllowedTools {
		if slices.Contains(out.DisallowedTools, r) {
			return nil, fmt.Errorf("tool rule %q cannot appear in both allow_tool and disallow_tool", r)
		}
	}
	for _, srv := range slices.Sorted(maps.Keys(ph.MinMCPTools)) {
		n := ph.MinMCPTools[srv]
		if err := form.CheckMCPServerName(srv); err != nil {
			return nil, fmt.Errorf("min_mcp_tools: %w", err)
		}
		if n <= 0 {
			return nil, fmt.Errorf("min_mcp_tools.%s: minimum tool count must be positive (got %d)", srv, n)
		}
		if out.MinMCPTools == nil {
			out.MinMCPTools = map[string]int{}
		}
		out.MinMCPTools[srv] = n
	}
	if len(ph.BuiltinTools) > 0 {
		if err := form.CheckBuiltinTools(ph.BuiltinTools); err != nil {
			return nil, fmt.Errorf("builtin_tools: %w", err)
		}
		if len(ph.BuiltinTools) == 1 && ph.BuiltinTools[0] == form.BuiltinToolsDefault {
			out.BuiltinTools = nil
		} else {
			out.BuiltinTools = appendUniqueTools(nil, ph.BuiltinTools)
		}
	}
	if ph.NoSkills != nil {
		out.NoSkills = *ph.NoSkills
		if out.NoSkills && len(ph.DisableSkills) == 0 {
			out.DisabledSkillPaths = nil
		}
	}
	for _, sp := range ph.DisableSkills {
		if why := validateSkillPath(sp, false); why != "" {
			return nil, fmt.Errorf("disable_skills: %s", why)
		}
		out.DisabledSkillPaths = appendUniqueTools(out.DisabledSkillPaths, []string{sp})
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleSandbox)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_sandbox: invalid role selector %q", role)
		}
		sb, err := harness.ParseHeadlessSandbox(ph.RoleSandbox[role])
		if err != nil {
			return nil, fmt.Errorf("role_sandbox[%q]: %w", role, err)
		}
		if out.RoleSandbox == nil {
			out.RoleSandbox = map[string]harness.HeadlessSandbox{}
		}
		out.RoleSandbox[role] = sb
	}

	layerRoles := map[string]ToolPolicy{}
	for _, role := range ph.RoleNoMCP {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_no_mcp: invalid role selector %q", role)
		}
		tp := layerRoles[role]
		tp.NoMCP = true
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleMCPConfig)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_mcp_config: invalid role selector %q", role)
		}
		file := ph.RoleMCPConfig[role]
		if why := validateMCPConfigPath(file, false); why != "" {
			return nil, fmt.Errorf("role_mcp_config[%q]: %s", role, why)
		}
		tp := layerRoles[role]
		tp.MCPConfig = file
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleAllowTool)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_allow_tool: invalid role selector %q", role)
		}
		tp := layerRoles[role]
		for _, rule := range ph.RoleAllowTool[role] {
			if why := validateToolRule(rule); why != "" {
				return nil, fmt.Errorf("role_allow_tool[%q]: %s", role, why)
			}
			tp.AllowedTools = appendUniqueTools(tp.AllowedTools, []string{rule})
		}
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleDisallowTool)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_disallow_tool: invalid role selector %q", role)
		}
		tp := layerRoles[role]
		for _, rule := range ph.RoleDisallowTool[role] {
			if why := validateToolRule(rule); why != "" {
				return nil, fmt.Errorf("role_disallow_tool[%q]: %s", role, why)
			}
			tp.DisallowedTools = appendUniqueTools(tp.DisallowedTools, []string{rule})
		}
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleMinMCPTools)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_min_mcp_tools: invalid role selector %q", role)
		}
		tp := layerRoles[role]
		for _, srv := range slices.Sorted(maps.Keys(ph.RoleMinMCPTools[role])) {
			n := ph.RoleMinMCPTools[role][srv]
			if err := form.CheckMCPServerName(srv); err != nil {
				return nil, fmt.Errorf("role_min_mcp_tools[%q]: %w", role, err)
			}
			if n <= 0 {
				return nil, fmt.Errorf("role_min_mcp_tools[%q][%q]: minimum tool count must be positive (got %d)", role, srv, n)
			}
			if tp.MinMCPTools == nil {
				tp.MinMCPTools = map[string]int{}
			}
			tp.MinMCPTools[srv] = n
		}
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleBuiltinTools)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_builtin_tools: invalid role selector %q", role)
		}
		names := ph.RoleBuiltinTools[role]
		if len(names) == 0 {
			return nil, fmt.Errorf("role_builtin_tools[%q]: requires at least one tool name", role)
		}
		if err := form.CheckBuiltinTools(names); err != nil {
			return nil, fmt.Errorf("role_builtin_tools[%q]: %w", role, err)
		}
		tp := layerRoles[role]
		tp.BuiltinTools = appendUniqueTools(nil, names)
		layerRoles[role] = tp
	}
	for _, role := range ph.RoleNoSkills {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_no_skills: invalid role selector %q", role)
		}
		tp := layerRoles[role]
		tp.NoSkills = true
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(ph.RoleDisableSkills)) {
		if !validRoleSelector(role) {
			return nil, fmt.Errorf("role_disable_skills: invalid role selector %q", role)
		}
		paths := ph.RoleDisableSkills[role]
		if len(paths) == 0 {
			return nil, fmt.Errorf("role_disable_skills[%q]: requires at least one skill path", role)
		}
		tp := layerRoles[role]
		for _, sp := range paths {
			if why := validateSkillPath(sp, false); why != "" {
				return nil, fmt.Errorf("role_disable_skills[%q]: %s", role, why)
			}
			tp.DisabledSkillPaths = appendUniqueTools(tp.DisabledSkillPaths, []string{sp})
		}
		layerRoles[role] = tp
	}
	for _, role := range slices.Sorted(maps.Keys(layerRoles)) {
		tp := layerRoles[role]
		if why := validateToolPolicy(tp, false); why != "" {
			return nil, fmt.Errorf("role %q: %s", role, why)
		}
		if out.RoleTools == nil {
			out.RoleTools = map[string]ToolPolicy{}
		}
		merged := mergeToolPolicy(out.RoleTools[role], tp)
		if why := validateToolPolicy(merged, false); why != "" {
			return nil, fmt.Errorf("role %q: %s", role, why)
		}
		out.RoleTools[role] = merged
	}
	if err := out.problem(); err != nil {
		return nil, err
	}
	return out.orNil(), nil
}

var headlessFlagNames = []string{
	"family",
	"family-home",
	"family-bin",
	"child-env-drop",
	"child-handle-env",
	"headless",
	"subscription-only",
	"headless-no-mcp",
	"headless-mcp-config",
	"headless-allow-tool",
	"headless-disallow-tool",
	"headless-min-mcp-tools",
	"headless-builtin-tools",
	"headless-no-skills",
	"headless-disable-skill",
	"headless-role-no-mcp",
	"headless-role-mcp-config",
	"headless-role-allow-tool",
	"headless-role-disallow-tool",
	"headless-role-min-mcp-tools",
	"headless-role-builtin-tools",
	"headless-role-no-skills",
	"headless-role-disable-skill",
	"headless-skip-mcp-check",
	"headless-sandbox",
	"headless-role-sandbox",
	"headless-profile",
	"headless-persist-leaf-forks",
	"headless-cmd",
}

func anyHeadlessFlagSet(set map[string]bool) bool {
	if len(set) == 0 {
		return false
	}
	for _, name := range headlessFlagNames {
		if set[name] {
			return true
		}
	}
	return false
}

// overlayCLIHeadless overlays explicit CLI headless flags onto a profile's
// resolved HeadlessConfig.
func overlayCLIHeadless(profileCfg *HeadlessConfig, cliCfg HeadlessConfig, set map[string]bool) (*HeadlessConfig, error) {
	if profileCfg == nil {
		return cliCfg.orNil(), nil
	}
	out := cloneHeadlessConfig(*profileCfg)
	if cliCfg.All != "" || set["headless"] {
		out.All = cliCfg.All
	}
	if cliCfg.Sandbox != "" || set["headless-sandbox"] {
		out.Sandbox = cliCfg.Sandbox
	}
	if cliCfg.Profile != "" || set["headless-profile"] {
		out.Profile = cliCfg.Profile
	}
	if set["subscription-only"] {
		out.SubscriptionOnly = cliCfg.SubscriptionOnly
	}
	if set["headless-no-mcp"] {
		out.NoMCP = cliCfg.NoMCP
		if out.NoMCP && cliCfg.MCPConfig == "" && !set["headless-mcp-config"] {
			out.MCPConfig = ""
			out.MinMCPTools = nil
		}
	}
	if cliCfg.MCPConfig != "" || set["headless-mcp-config"] {
		out.MCPConfig = cliCfg.MCPConfig
	}
	if set["headless-skip-mcp-check"] {
		out.SkipMCPCheck = cliCfg.SkipMCPCheck
	}
	if set["headless-persist-leaf-forks"] {
		out.PersistLeafForks = cliCfg.PersistLeafForks
	}
	if cliCfg.HandleEnv != "" || set["child-handle-env"] {
		out.HandleEnv = cliCfg.HandleEnv
	}
	for _, v := range cliCfg.EnvDrop {
		if !slices.Contains(out.EnvDrop, v) {
			out.EnvDrop = append(out.EnvDrop, v)
		}
	}
	out.ExtraAllowedTools = appendUniqueTools(out.ExtraAllowedTools, cliCfg.ExtraAllowedTools)
	out.DisallowedTools = appendUniqueTools(out.DisallowedTools, cliCfg.DisallowedTools)
	for _, r := range out.ExtraAllowedTools {
		if slices.Contains(out.DisallowedTools, r) {
			return nil, fmt.Errorf("tool rule %q cannot appear in both allowed and disallowed tools", r)
		}
	}
	if len(cliCfg.BuiltinTools) > 0 {
		if len(cliCfg.BuiltinTools) == 1 && cliCfg.BuiltinTools[0] == form.BuiltinToolsDefault {
			out.BuiltinTools = nil
		} else {
			out.BuiltinTools = appendUniqueTools(nil, cliCfg.BuiltinTools)
		}
	}
	if set["headless-no-skills"] {
		out.NoSkills = cliCfg.NoSkills
		if out.NoSkills && len(cliCfg.DisabledSkillPaths) == 0 && !set["headless-disable-skill"] {
			out.DisabledSkillPaths = nil
		}
	}
	out.DisabledSkillPaths = appendUniqueTools(out.DisabledSkillPaths, cliCfg.DisabledSkillPaths)
	for k, v := range cliCfg.Other {
		if out.Other == nil {
			out.Other = map[string]string{}
		}
		out.Other[k] = v
	}
	for k, v := range cliCfg.Homes {
		if out.Homes == nil {
			out.Homes = map[string]string{}
		}
		out.Homes[k] = v
	}
	for k, v := range cliCfg.Bins {
		if out.Bins == nil {
			out.Bins = map[string]string{}
		}
		out.Bins[k] = v
	}
	for k, v := range cliCfg.MinMCPTools {
		if out.MinMCPTools == nil {
			out.MinMCPTools = map[string]int{}
		}
		out.MinMCPTools[k] = v
	}
	for k, v := range cliCfg.RoleSandbox {
		if out.RoleSandbox == nil {
			out.RoleSandbox = map[string]harness.HeadlessSandbox{}
		}
		out.RoleSandbox[k] = v
	}
	for k, v := range cliCfg.Cmd {
		if out.Cmd == nil {
			out.Cmd = map[string][]string{}
		}
		out.Cmd[k] = slices.Clone(v)
	}
	for _, role := range slices.Sorted(maps.Keys(cliCfg.RoleTools)) {
		if out.RoleTools == nil {
			out.RoleTools = map[string]ToolPolicy{}
		}
		merged := mergeToolPolicy(out.RoleTools[role], cliCfg.RoleTools[role])
		if why := validateToolPolicy(merged, false); why != "" {
			return nil, fmt.Errorf("headless role %q: %s", role, why)
		}
		out.RoleTools[role] = merged
	}
	if err := out.problem(); err != nil {
		return nil, err
	}
	return out.orNil(), nil
}

// mergeModelMapLayers merges two parsed model-map layers without re-parsing
// concatenated strings: higher overwrites matching unordered map keys in lower,
// and higher's ordered @label rules precede lower's with duplicate (Label, Attr)
// pairs deduplicated in favor of higher.
func mergeModelMapLayers(higherMap map[string]string, higherRules []LabelRule, lowerMap map[string]string, lowerRules []LabelRule) (map[string]string, []LabelRule) {
	var outMap map[string]string
	if len(lowerMap) > 0 || len(higherMap) > 0 {
		outMap = make(map[string]string, len(lowerMap)+len(higherMap))
		for k, v := range lowerMap {
			outMap[k] = v
		}
		for k, v := range higherMap {
			outMap[k] = v
		}
	}

	type labelAttrKey struct {
		label string
		attr  LabelRuleAttr
	}
	var outRules []LabelRule
	if len(higherRules) > 0 || len(lowerRules) > 0 {
		seen := make(map[labelAttrKey]bool, len(higherRules)+len(lowerRules))
		outRules = make([]LabelRule, 0, len(higherRules)+len(lowerRules))
		for _, r := range higherRules {
			k := labelAttrKey{label: r.Label, attr: r.Attr}
			if !seen[k] {
				seen[k] = true
				outRules = append(outRules, r)
			}
		}
		for _, r := range lowerRules {
			k := labelAttrKey{label: r.Label, attr: r.Attr}
			if !seen[k] {
				seen[k] = true
				outRules = append(outRules, r)
			}
		}
	}
	return outMap, outRules
}

func decodeAndValidateProfileFile(path string, raw []byte) (ProfileFile, error) {
	var pf ProfileFile
	md, err := toml.Decode(string(raw), &pf)
	if err != nil {
		return ProfileFile{}, fmt.Errorf("profile file %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		sort.Strings(keys)
		return ProfileFile{}, fmt.Errorf("profile file %s: unrecognized key(s): %s", path, joinComma(keys))
	}
	if pf.Default != "" && pf.Default != form.ProfileNone {
		if err := form.CheckProfileName(pf.Default); err != nil {
			return ProfileFile{}, fmt.Errorf("profile file %s: invalid default %q: %w", path, pf.Default, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(pf.Profiles)) {
		if err := form.CheckProfileName(name); err != nil {
			return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s]: %w", path, name, err)
		}
		p := pf.Profiles[name]
		if _, _, err := ParseModelMapSpec(p.ModelMap...); err != nil {
			return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s].model_map: %w", path, name, err)
		}
		for k := range p.Params {
			if k == "" {
				return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.params]: empty parameter name", path, name)
			}
		}
		if len(p.Options) > 0 {
			if _, err := json.Marshal(p.Options); err != nil {
				return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.options]: %w", path, name, err)
			}
		}
		baseHC, err := validateAndBuildProfileHeadless(nil, p.Headless)
		if err != nil {
			return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.headless]: %w", path, name, err)
		}
		for _, wfName := range slices.Sorted(maps.Keys(p.Workflows)) {
			if wfName == "" {
				return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.workflows]: empty workflow name", path, name)
			}
			pw := p.Workflows[wfName]
			if _, _, err := ParseModelMapSpec(pw.ModelMap...); err != nil {
				return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.workflows.%s].model_map: %w", path, name, wfName, err)
			}
			for k := range pw.Params {
				if k == "" {
					return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.workflows.%s.params]: empty parameter name", path, name, wfName)
				}
			}
			if len(pw.Options) > 0 {
				if _, err := json.Marshal(pw.Options); err != nil {
					return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.workflows.%s.options]: %w", path, name, wfName, err)
				}
			}
			if pw.Headless != nil {
				if _, err := validateAndBuildProfileHeadless(baseHC, pw.Headless); err != nil {
					return ProfileFile{}, fmt.Errorf("profile file %s: [profiles.%s.workflows.%s.headless]: %w", path, name, wfName, err)
				}
			}
		}
	}
	return pf, nil
}

func userProfilePath(env harness.Env) string {
	if env == nil {
		env = os.Getenv
	}
	if xdg := env("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "super-workflow", "profiles.toml")
	}
	if home := env("HOME"); home != "" {
		return filepath.Join(home, ".config", "super-workflow", "profiles.toml")
	}
	return ""
}

func repoProfilePath(opts ProfileLookupOptions) string {
	if opts.Workspace == "" {
		return ""
	}
	repoRel := cmp.Or(opts.RepoProfilePath, DefaultRepoProfilePath)
	return filepath.Join(opts.Workspace, filepath.FromSlash(repoRel))
}

func loadOptionalProfileSource(kind, path string) (loadedProfileSource, error) {
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return loadedProfileSource{
			source: ProfileSource{Kind: kind, Path: path, Exists: false},
		}, nil
	case err != nil:
		return loadedProfileSource{}, fmt.Errorf("profile file %s: %w", path, err)
	default:
		pf, derr := decodeAndValidateProfileFile(path, raw)
		if derr != nil {
			return loadedProfileSource{}, derr
		}
		return loadedProfileSource{
			source: ProfileSource{Kind: kind, Path: path, Exists: true},
			file:   pf,
		}, nil
	}
}

func loadFlagProfileSource(profileFile string) (loadedProfileSource, error) {
	abs, err := filepath.Abs(profileFile)
	if err != nil {
		return loadedProfileSource{}, fmt.Errorf("--profile-file %s: %w", profileFile, err)
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return loadedProfileSource{}, fmt.Errorf("--profile-file %s: %w", abs, err)
	}
	pf, err := decodeAndValidateProfileFile(abs, raw)
	if err != nil {
		return loadedProfileSource{}, err
	}
	return loadedProfileSource{
		source: ProfileSource{Kind: "flag", Path: abs, Exists: true},
		file:   pf,
	}, nil
}

func loadProfileSources(opts ProfileLookupOptions) ([]loadedProfileSource, error) {
	if opts.ProfileFile != "" {
		s, err := loadFlagProfileSource(opts.ProfileFile)
		if err != nil {
			return nil, err
		}
		return []loadedProfileSource{s}, nil
	}

	var out []loadedProfileSource
	if userPath := userProfilePath(opts.Env); userPath != "" {
		s, err := loadOptionalProfileSource("user", userPath)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	if repoPath := repoProfilePath(opts); repoPath != "" {
		s, err := loadOptionalProfileSource("repo", repoPath)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// LoadProfileCatalog loads and validates candidate profiles.toml files in
// user-first lookup order and summarizes the resulting profile catalog.
func LoadProfileCatalog(opts ProfileLookupOptions) (ProfileCatalog, error) {
	sources, err := loadProfileSources(opts)
	if err != nil {
		return ProfileCatalog{}, err
	}
	cat := ProfileCatalog{
		Searched: make([]ProfileSource, len(sources)),
		Profiles: []ProfileSummary{},
	}
	for i, s := range sources {
		cat.Searched[i] = s.source
		if cat.DefaultSource == "" && s.source.Exists && s.file.Default != "" {
			cat.DefaultSource = s.source.Kind
			if s.file.Default == form.ProfileNone {
				cat.DefaultDisabled = true
			} else {
				cat.Default = s.file.Default
			}
		}
	}

	allNames := map[string]bool{}
	for _, s := range sources {
		if !s.source.Exists {
			continue
		}
		for name := range s.file.Profiles {
			allNames[name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(allNames)) {
		var winner *loadedProfileSource
		var shadowedPath string
		for i := range sources {
			s := &sources[i]
			if !s.source.Exists {
				continue
			}
			if _, ok := s.file.Profiles[name]; !ok {
				continue
			}
			if winner == nil {
				winner = s
			} else if shadowedPath == "" {
				shadowedPath = s.source.Path
			}
		}
		if winner == nil {
			continue
		}
		p := winner.file.Profiles[name]
		mm, rules, _ := ParseModelMapSpec(p.ModelMap...)
		var wfs []string
		if len(p.Workflows) > 0 {
			wfs = slices.Sorted(maps.Keys(p.Workflows))
		}
		var hlHarness, hlSandbox string
		if p.Headless != nil {
			if p.Headless.Harness != "" {
				hlHarness = normalizeHarness(p.Headless.Harness)
			}
			hlSandbox = p.Headless.Sandbox
		}
		cat.Profiles = append(cat.Profiles, ProfileSummary{
			Name:            name,
			Description:     p.Description,
			Source:          winner.source.Kind,
			File:            winner.source.Path,
			ActiveDefault:   !cat.DefaultDisabled && cat.Default != "" && cat.Default == name,
			Shadows:         shadowedPath,
			HeadlessHarness: hlHarness,
			HeadlessSandbox: hlSandbox,
			Workflows:       wfs,
			ModelMapCount:   len(mm) + len(rules),
			ParamCount:      len(p.Params),
		})
	}
	return cat, nil
}

func unknownProfileError(target string, sources []loadedProfileSource) error {
	availableSet := map[string]bool{}
	searchedPaths := make([]string, 0, len(sources))
	for i := range sources {
		s := &sources[i]
		searchedPaths = append(searchedPaths, fmt.Sprintf("%s (%s)", s.source.Path, s.source.Kind))
		if !s.source.Exists {
			continue
		}
		for k := range s.file.Profiles {
			availableSet[k] = true
		}
	}
	avail := "(none)"
	if len(availableSet) > 0 {
		avail = joinComma(slices.Sorted(maps.Keys(availableSet)))
	}
	searched := "(none)"
	if len(searchedPaths) > 0 {
		searched = joinComma(searchedPaths)
	}
	return fmt.Errorf("unknown profile %q (searched: %s; available: %s)", target, searched, avail)
}

func buildResolvedProfile(target, defName string, winner *loadedProfileSource) (*ResolvedProfile, error) {
	p := winner.file.Profiles[target]
	baseMap, baseRules, err := ParseModelMapSpec(p.ModelMap...)
	if err != nil {
		return nil, fmt.Errorf("profile %q (%s): model_map: %w", target, winner.source.Path, err)
	}
	outMap, outRules := baseMap, baseRules

	var baseParams, wfParams, outParams map[string]string
	if len(p.Params) > 0 {
		baseParams = maps.Clone(p.Params)
		outParams = maps.Clone(p.Params)
	}
	var baseOpts json.RawMessage
	if len(p.Options) > 0 {
		b, merr := json.Marshal(p.Options)
		if merr != nil {
			return nil, fmt.Errorf("profile %q (%s): options: %w", target, winner.source.Path, merr)
		}
		baseOpts = b
	}
	hc, err := validateAndBuildProfileHeadless(nil, p.Headless)
	if err != nil {
		return nil, fmt.Errorf("profile %q (%s): headless: %w", target, winner.source.Path, err)
	}

	var wfOpts json.RawMessage
	if defName != "" {
		if pw, ok := p.Workflows[defName]; ok {
			if len(pw.ModelMap) > 0 {
				wfMap, wfRules, werr := ParseModelMapSpec(pw.ModelMap...)
				if werr != nil {
					return nil, fmt.Errorf("profile %q (%s) workflow %s: model_map: %w", target, winner.source.Path, defName, werr)
				}
				outMap, outRules = mergeModelMapLayers(wfMap, wfRules, outMap, outRules)
			}
			if len(pw.Params) > 0 {
				wfParams = maps.Clone(pw.Params)
				if outParams == nil {
					outParams = make(map[string]string, len(pw.Params))
				}
				for k, v := range pw.Params {
					outParams[k] = v
				}
			}
			if len(pw.Options) > 0 {
				b, merr := json.Marshal(pw.Options)
				if merr != nil {
					return nil, fmt.Errorf("profile %q (%s) workflow %s: options: %w", target, winner.source.Path, defName, merr)
				}
				wfOpts = b
			}
			if pw.Headless != nil {
				hc, err = validateAndBuildProfileHeadless(hc, pw.Headless)
				if err != nil {
					return nil, fmt.Errorf("profile %q (%s) workflow %s: headless: %w", target, winner.source.Path, defName, err)
				}
			}
		}
	}

	return &ResolvedProfile{
		Name:            target,
		Description:     p.Description,
		Source:          winner.source.Kind,
		File:            winner.source.Path,
		ModelMap:        outMap,
		LabelRules:      outRules,
		Params:          outParams,
		BaseOptions:     baseOpts,
		WorkflowOptions: wfOpts,
		Headless:        hc,
		baseParams:      baseParams,
		workflowParams:  wfParams,
	}, nil
}

// ResolveProfile resolves the named profile (or the active default when name is
// empty) for workflow definition defName across candidate profiles.toml files.
// Candidate files are consulted lazily in user-first order so a satisfied user
// profile or user default = "none" never reads the workspace fallback file.
// It returns (nil, nil) when no profile applies (no default configured,
// name == "none", or default == "none").
func ResolveProfile(name, defName string, opts ProfileLookupOptions) (*ResolvedProfile, error) {
	if name == form.ProfileNone {
		return nil, nil
	}
	if name != "" {
		if err := form.CheckProfileName(name); err != nil {
			return nil, err
		}
	}
	if opts.ProfileFile != "" {
		s, err := loadFlagProfileSource(opts.ProfileFile)
		if err != nil {
			return nil, err
		}
		target := name
		if target == "" {
			if s.file.Default == "" {
				return nil, fmt.Errorf("--profile-file %s sets no default profile; pass --profile <name>", s.source.Path)
			}
			if s.file.Default == form.ProfileNone {
				return nil, nil
			}
			target = s.file.Default
		}
		if _, ok := s.file.Profiles[target]; !ok {
			return nil, unknownProfileError(target, []loadedProfileSource{s})
		}
		return buildResolvedProfile(target, defName, &s)
	}

	var sources []loadedProfileSource
	if userPath := userProfilePath(opts.Env); userPath != "" {
		uSrc, err := loadOptionalProfileSource("user", userPath)
		if err != nil {
			return nil, err
		}
		sources = append(sources, uSrc)
		if uSrc.source.Exists {
			if name != "" {
				if _, ok := uSrc.file.Profiles[name]; ok {
					return buildResolvedProfile(name, defName, &sources[0])
				}
			} else if uSrc.file.Default != "" {
				if uSrc.file.Default == form.ProfileNone {
					return nil, nil
				}
				if _, ok := uSrc.file.Profiles[uSrc.file.Default]; ok {
					return buildResolvedProfile(uSrc.file.Default, defName, &sources[0])
				}
			}
		}
	}

	if repoPath := repoProfilePath(opts); repoPath != "" {
		rSrc, err := loadOptionalProfileSource("repo", repoPath)
		if err != nil {
			return nil, err
		}
		sources = append(sources, rSrc)
	}

	target := name
	if target == "" {
		for _, s := range sources {
			if !s.source.Exists || s.file.Default == "" {
				continue
			}
			if s.file.Default == form.ProfileNone {
				return nil, nil
			}
			target = s.file.Default
			break
		}
		if target == "" {
			return nil, nil
		}
	}

	for i := range sources {
		s := &sources[i]
		if !s.source.Exists {
			continue
		}
		if _, ok := s.file.Profiles[target]; ok {
			return buildResolvedProfile(target, defName, s)
		}
	}
	return nil, unknownProfileError(target, sources)
}

// RenderProfilesCatalog formats a ProfileCatalog for human CLI output.
func RenderProfilesCatalog(cat ProfileCatalog) string {
	var b strings.Builder
	b.WriteString("profile sources (first match wins):\n")
	if len(cat.Searched) == 0 {
		b.WriteString("  (none)\n")
	} else {
		for _, src := range cat.Searched {
			state := "not found"
			if src.Exists {
				state = "loaded"
			}
			fmt.Fprintf(&b, "  %-5s %s (%s)\n", src.Kind+":", src.Path, state)
		}
	}

	switch {
	case cat.DefaultDisabled:
		fmt.Fprintf(&b, "\ndefault profile: none (disabled by %s)\n", cat.DefaultSource)
	case cat.Default != "":
		found := false
		for _, p := range cat.Profiles {
			if p.Name == cat.Default {
				found = true
				break
			}
		}
		if found {
			fmt.Fprintf(&b, "\ndefault profile: %s (%s)\n", cat.Default, cat.DefaultSource)
		} else {
			fmt.Fprintf(&b, "\ndefault profile: %s (%s, missing)\n", cat.Default, cat.DefaultSource)
		}
	default:
		b.WriteString("\ndefault profile: (none)\n")
	}

	b.WriteString("\nprofiles:\n")
	if len(cat.Profiles) == 0 {
		b.WriteString("  (none)\n")
		return b.String()
	}
	nameW := 8
	for _, p := range cat.Profiles {
		if len(p.Name) > nameW {
			nameW = len(p.Name)
		}
	}
	for _, p := range cat.Profiles {
		mark := " "
		if p.ActiveDefault {
			mark = "*"
		}
		fmt.Fprintf(&b, " %s %-*s [%s]", mark, nameW, p.Name, p.Source)
		if p.HeadlessHarness != "" || p.HeadlessSandbox != "" {
			b.WriteString(" headless=")
			if p.HeadlessHarness != "" {
				b.WriteString(p.HeadlessHarness)
			} else {
				b.WriteString("-")
			}
			if p.HeadlessSandbox != "" {
				b.WriteString("(sandbox=")
				b.WriteString(p.HeadlessSandbox)
				b.WriteString(")")
			}
		}
		if p.ModelMapCount > 0 {
			fmt.Fprintf(&b, " models=%d", p.ModelMapCount)
		}
		if p.ParamCount > 0 {
			fmt.Fprintf(&b, " params=%d", p.ParamCount)
		}
		if len(p.Workflows) > 0 {
			fmt.Fprintf(&b, " workflows=[%s]", joinComma(p.Workflows))
		}
		if p.Shadows != "" {
			fmt.Fprintf(&b, " (shadows %s)", p.Shadows)
		}
		if p.Description != "" {
			fmt.Fprintf(&b, " — %s", p.Description)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func init() {
	Subcommands = append(Subcommands, Subcommand{
		Name:    "profiles",
		Flags:   []string{"--profile-file file", "--workspace dir", "--json"},
		Summary: "list available run profiles from user and workspace profiles.toml files (--json: ProfileCatalog)",
		handle:  profilesCommand,
	})
}

func profilesCommand(c *cli, row Subcommand, args []string) int {
	fs := flag.NewFlagSet(row.Name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	profileFile := fs.String("profile-file", "", "load only this profiles.toml file")
	workspace := fs.String("workspace", c.workspace, "workspace directory for repo-local profiles.toml fallback")
	asJSON := fs.Bool("json", false, "print ProfileCatalog as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() != 0 {
		return c.failf(exitUsage, "profiles: usage: profiles [--profile-file file] [--workspace dir] [--json]")
	}
	ws := cmp.Or(*workspace, ".")
	absWS, err := realPath(ws)
	if err != nil {
		return c.failf(exitUsage, "profiles: --workspace %s: %v", ws, err)
	}
	cat, err := LoadProfileCatalog(ProfileLookupOptions{
		ProfileFile:     *profileFile,
		Workspace:       absWS,
		RepoProfilePath: c.cfg.RepoProfilePath,
		Env:             c.env,
	})
	if err != nil {
		return c.failf(exitUsage, "profiles: %v", err)
	}
	if *asJSON {
		return c.printJSON(cat)
	}
	fmt.Fprint(c.stdout, RenderProfilesCatalog(cat))
	return exitOK
}

func validateRunProfileFlags(f *flags) error {
	if f.noProfile && f.profile != "" && f.profile != form.ProfileNone {
		return fmt.Errorf("--no-profile and --profile %s are exclusive", f.profile)
	}
	if (f.noProfile || f.profile == form.ProfileNone) && f.profileFile != "" {
		return errors.New("--profile-file cannot be combined with --no-profile or --profile none")
	}
	if f.profile != "" && f.profile != form.ProfileNone {
		if err := form.CheckProfileName(f.profile); err != nil {
			return fmt.Errorf("--profile: %w", err)
		}
	}
	return nil
}

func validateResolvedProfileOptions(d *Def, rp *ResolvedProfile) error {
	if rp == nil {
		return nil
	}
	if len(rp.BaseOptions) > 0 {
		if _, err := decodeOptions(d, nil, rp.BaseOptions); err != nil {
			return fmt.Errorf("profile %q (%s) options: %w", rp.Name, rp.File, err)
		}
	}
	if len(rp.WorkflowOptions) > 0 {
		if _, err := decodeOptions(d, nil, rp.WorkflowOptions); err != nil {
			return fmt.Errorf("profile %q (%s) workflow %s options: %w", rp.Name, rp.File, d.name, err)
		}
	}
	return nil
}

func (c *cli) takeResumeBoundaryModelMap(verb, stateDir string, run RunID, f *flags) int {
	if f.profile == "" && f.profileFile == "" {
		return c.takeBoundaryModelMap(verb, f)
	}
	if f.profile == "" && f.profileFile != "" {
		return c.failf(exitUsage, "%s: --profile-file requires --profile <name>", verb)
	}
	if f.profile == form.ProfileNone {
		return c.failf(exitUsage, "%s: --profile none is not valid on %s; omit --profile to keep the run's current model map", verb, verb)
	}
	if err := form.CheckProfileName(f.profile); err != nil {
		return c.failf(exitUsage, "%s: --profile: %v", verb, err)
	}
	j := c.budgeted(rootedFileJournal(stateDir, ""))
	unlock, err := j.Lock(run)
	if err != nil {
		return c.fromError(verb, err)
	}
	recs, err := j.Records(run)
	unlock()
	if err != nil {
		return c.fromError(verb, err)
	}
	var defName, startedWS string
	if len(recs) > 0 {
		data, derr := decodeData(recs[0])
		if derr != nil {
			return c.fromError(verb, derr)
		}
		if started, ok := data.(*RunStartedData); ok && started != nil {
			defName = started.Def
			startedWS = started.Workspace
		}
	}
	ws := cmp.Or(f.workspace, startedWS, ".")
	absWS, err := realPath(ws)
	if err != nil {
		return c.failf(exitInfra, "%s: %v", verb, err)
	}
	resolved, err := ResolveProfile(f.profile, defName, ProfileLookupOptions{
		ProfileFile:     f.profileFile,
		Workspace:       absWS,
		RepoProfilePath: c.cfg.RepoProfilePath,
		Env:             c.env,
	})
	if err != nil {
		return c.failf(exitUsage, "%s: %v", verb, err)
	}
	cliMap, cliRules, err := ParseModelMapSpec(f.modelMap...)
	if err != nil {
		return c.failf(exitUsage, "%s: %v", verb, err)
	}
	if resolved != nil {
		c.boundaryModelMap, c.boundaryLabelRules = mergeModelMapLayers(cliMap, cliRules, resolved.ModelMap, resolved.LabelRules)
	} else {
		c.boundaryModelMap, c.boundaryLabelRules = cliMap, cliRules
	}
	return exitOK
}
