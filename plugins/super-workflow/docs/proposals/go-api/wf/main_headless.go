package wf

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/childenv"
	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// defineHeadlessFlags are run's flags for its cross-harness children,
// journaled in run_started as its HeadlessConfig.
func defineHeadlessFlags(fs *flag.FlagSet, f *flags) {
	cutKV := func(v string) (string, string, bool) { return strings.Cut(v, "=") }
	fs.Func("family", "coord=harness: the harness FamilyOther means for coordinator harness coord (other=harness: for every coordinator); repeatable", func(v string) error {
		k, h, ok := cutKV(v)
		k, h = normalizeHarness(k), normalizeHarness(h)
		if !ok || k == "" || h == "" {
			return fmt.Errorf("want coord=harness, got %q", v)
		}
		if harness.HeadlessFor(h) == nil {
			return fmt.Errorf("harness %s has no headless launch (have: %s)", h, strings.Join(headlessNames(), ", "))
		}
		if f.headless.Other == nil {
			f.headless.Other = map[string]string{}
		}
		f.headless.Other[k] = h
		return nil
	})
	fs.Func("family-home", "harness=dir: the login home a child harness runs with (CODEX_HOME, CLAUDE_CONFIG_DIR); unset, it inherits yours; repeatable", func(v string) error {
		h, dir, ok := cutKV(v)
		h = normalizeHarness(h)
		hl := harness.HeadlessFor(h)
		if !ok || hl == nil || !filepath.IsAbs(dir) {
			return fmt.Errorf("want harness=absolute-dir for a harness with a headless launch, got %q", v)
		}
		if hl.EnvSpec().LoginHomeVar == "" {
			return errors.New(noLoginHomeMessage(h))
		}
		if f.headless.Homes == nil {
			f.headless.Homes = map[string]string{}
		}
		f.headless.Homes[h] = dir
		return nil
	})
	fs.Func("family-bin", "harness=path: the CLI executable (bare name on PATH or absolute path) a child harness runs with in place of its default, keeping built-in stream reading, seed/fork and subscription proof; repeatable", func(v string) error {
		h, bin, ok := cutKV(v)
		h = normalizeHarness(h)
		if !ok || harness.HeadlessFor(h) == nil || bin == "" || (!filepath.IsAbs(bin) && filepath.Base(bin) != bin) {
			return fmt.Errorf("want harness=name-or-absolute-path for a harness with a headless launch, got %q", v)
		}
		if f.headless.Bins == nil {
			f.headless.Bins = map[string]string{}
		}
		f.headless.Bins[h] = bin
		return nil
	})
	fs.Func("child-env-drop", "NAME or PREFIX*: an environment variable scrubbed from every headless child, beyond the harnesses' own session identities; repeatable", func(v string) error {
		if v == "" || strings.ContainsAny(v, "= ") {
			return fmt.Errorf("want a variable name or a prefix ending in *, got %q", v)
		}
		f.headless.EnvDrop = append(f.headless.EnvDrop, v)
		return nil
	})
	fs.Func("child-handle-env", "NAME: start every headless child with this environment variable set to a name of its own, minted by the engine and shown in status, for a tool that seats or addresses processes by such a name", func(v string) error {
		if err := (&HeadlessConfig{HandleEnv: v}).problem(); err != nil {
			return err
		}
		f.headless.HandleEnv = v
		return nil
	})
	fs.Func("headless", "harness: run every agent unit as a headless child, for a coordinator that is a program (drive): a state that names no family runs on this harness, and a named family runs headless even when it is yours", func(v string) error {
		h := normalizeHarness(v)
		if harness.HeadlessFor(h) == nil {
			return fmt.Errorf("harness %q has no headless launch", v)
		}
		f.headless.All = h
		return nil
	})
	fs.BoolVar(&f.headless.SubscriptionOnly, "subscription-only", false, "keep headless children on their harness's subscription login: scrub the API-key and provider variables that switch a CLI to metered billing, and refuse every child harness whose own login check does not prove a subscription login (any --headless-cmd launch among them)")
	fs.BoolVar(&f.headless.NoMCP, "headless-no-mcp", false, "disable login-home MCP servers on headless children where the harness supports it")
	fs.Func("headless-mcp-config", "file: absolute path to an MCP configuration file passed to headless children where the harness supports it", func(v string) error {
		if why := validateMCPConfigPath(v, false); why != "" {
			return errors.New(why)
		}
		f.headless.MCPConfig = v
		return nil
	})
	fs.Func("headless-allow-tool", "rule: additional tool permission rule appended to a headless child's built-in allow list; repeatable", func(v string) error {
		if why := validateToolRule(v); why != "" {
			return errors.New(why)
		}
		f.headless.ExtraAllowedTools = append(f.headless.ExtraAllowedTools, v)
		return nil
	})
	fs.Func("headless-disallow-tool", "rule: tool permission rule explicitly denied on a headless child's built-in launch; repeatable", func(v string) error {
		if why := validateToolRule(v); why != "" {
			return errors.New(why)
		}
		f.headless.DisallowedTools = append(f.headless.DisallowedTools, v)
		return nil
	})
	fs.Func("headless-min-mcp-tools", "server=N: require MCP server to connect and expose at least N tools on headless children where supported; repeatable", func(v string) error {
		srv, n, err := form.ParseMinMCPToolFlag(v)
		if err != nil {
			return err
		}
		if f.headless.MinMCPTools == nil {
			f.headless.MinMCPTools = map[string]int{}
		}
		f.headless.MinMCPTools[srv] = n
		return nil
	})
	fs.Func("headless-builtin-tools", "tools: comma-separated built-in tool names (or \"default\" or \"none\") for headless children where supported; repeatable", func(v string) error {
		names, err := form.ParseBuiltinToolsFlag(v)
		if err != nil {
			return err
		}
		next := append(slices.Clone(f.headless.BuiltinTools), names...)
		if err := form.CheckBuiltinTools(next); err != nil {
			return err
		}
		f.headless.BuiltinTools = next
		return nil
	})
	fs.BoolVar(&f.headless.NoSkills, "headless-no-skills", false, "disable slash commands and skills on headless children where supported")
	fs.Func("headless-disable-skill", "file: absolute SKILL.md path to disable on headless children where supported; repeatable", func(v string) error {
		if why := validateSkillPath(v, false); why != "" {
			return errors.New(why)
		}
		f.headless.DisabledSkillPaths = appendUniqueTools(f.headless.DisabledSkillPaths, []string{v})
		return nil
	})
	ensureRole := func(role string) (ToolPolicy, error) {
		if !validRoleSelector(role) {
			return ToolPolicy{}, fmt.Errorf("invalid role selector %q", role)
		}
		if f.headless.RoleTools == nil {
			f.headless.RoleTools = map[string]ToolPolicy{}
		}
		return f.headless.RoleTools[role], nil
	}
	fs.Func("headless-role-no-mcp", "role: disable login-home MCP servers (and any inherited run-wide MCP config) for states matching label or qualified state name role; repeatable", func(v string) error {
		tp, err := ensureRole(v)
		if err != nil {
			return err
		}
		tp.NoMCP = true
		f.headless.RoleTools[v] = tp
		return nil
	})
	fs.Func("headless-role-mcp-config", "role=file: absolute path to an MCP configuration file for states matching label or qualified state name role; repeatable", func(v string) error {
		role, file, ok := cutKV(v)
		if !ok {
			return fmt.Errorf("want role=absolute-path, got %q", v)
		}
		tp, err := ensureRole(role)
		if err != nil {
			return err
		}
		if why := validateMCPConfigPath(file, false); why != "" {
			return errors.New(why)
		}
		tp.MCPConfig = file
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.Func("headless-role-allow-tool", "role=rule: additional tool permission rule appended for states matching label or qualified state name role; repeatable", func(v string) error {
		role, rule, ok := cutKV(v)
		if !ok {
			return fmt.Errorf("want role=rule, got %q", v)
		}
		tp, err := ensureRole(role)
		if err != nil {
			return err
		}
		if why := validateToolRule(rule); why != "" {
			return errors.New(why)
		}
		for _, existing := range tp.DisallowedTools {
			if existing == rule {
				return fmt.Errorf("tool rule %q cannot appear in both allowed and disallowed tools for role %q", rule, role)
			}
		}
		tp.AllowedTools = append(tp.AllowedTools, rule)
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.Func("headless-role-disallow-tool", "role=rule: tool permission rule explicitly denied for states matching label or qualified state name role; repeatable", func(v string) error {
		role, rule, ok := cutKV(v)
		if !ok {
			return fmt.Errorf("want role=rule, got %q", v)
		}
		tp, err := ensureRole(role)
		if err != nil {
			return err
		}
		if why := validateToolRule(rule); why != "" {
			return errors.New(why)
		}
		for _, existing := range tp.AllowedTools {
			if existing == rule {
				return fmt.Errorf("tool rule %q cannot appear in both allowed and disallowed tools for role %q", rule, role)
			}
		}
		tp.DisallowedTools = append(tp.DisallowedTools, rule)
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.Func("headless-role-min-mcp-tools", "role=server=N: require MCP server to connect and expose at least N tools for states matching label or qualified state name role; repeatable", func(v string) error {
		role, srv, n, err := form.ParseRoleMinMCPToolFlag(v)
		if err != nil {
			return err
		}
		tp, err := ensureRole(role)
		if err != nil {
			return err
		}
		if tp.MinMCPTools == nil {
			tp.MinMCPTools = map[string]int{}
		}
		tp.MinMCPTools[srv] = n
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.Func("headless-role-builtin-tools", "role=tools: comma-separated built-in tool names (or \"default\" or \"none\") for states matching label or qualified state name role; repeatable", func(v string) error {
		role, names, err := form.ParseRoleBuiltinToolsFlag(v)
		if err != nil {
			return err
		}
		tp, err := ensureRole(role)
		if err != nil {
			return err
		}
		next := append(slices.Clone(tp.BuiltinTools), names...)
		if err := form.CheckBuiltinTools(next); err != nil {
			return err
		}
		tp.BuiltinTools = next
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.Func("headless-role-no-skills", "role: disable slash commands and skills (and any inherited disabled skill paths) for states matching label or qualified state name role; repeatable", func(v string) error {
		tp, err := ensureRole(v)
		if err != nil {
			return err
		}
		if len(tp.DisabledSkillPaths) > 0 {
			return fmt.Errorf("cannot combine --headless-role-no-skills with --headless-role-disable-skill for role %q", v)
		}
		tp.NoSkills = true
		f.headless.RoleTools[v] = tp
		return nil
	})
	fs.Func("headless-role-disable-skill", "role=file: absolute SKILL.md path to disable for states matching label or qualified state name role; repeatable", func(v string) error {
		role, sp, err := form.ParseRoleSkillPathFlag(v)
		if err != nil {
			return err
		}
		tp, err := ensureRole(role)
		if err != nil {
			return err
		}
		if why := validateSkillPath(sp, false); why != "" {
			return errors.New(why)
		}
		if tp.NoSkills {
			return fmt.Errorf("cannot combine --headless-role-disable-skill with --headless-role-no-skills for role %q", role)
		}
		tp.DisabledSkillPaths = appendUniqueTools(tp.DisabledSkillPaths, []string{sp})
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.BoolVar(&f.headless.SkipMCPCheck, "headless-skip-mcp-check", false, "disable the automatic init-event MCP server connection health check for headless children")
	fs.Func("headless-sandbox", "mode: sandbox policy for headless children where the harness supports it (off, read-only, workspace-write, danger-full-access, inherit; default: off)", func(v string) error {
		sb, err := harness.ParseHeadlessSandbox(v)
		if err != nil {
			return err
		}
		f.headless.Sandbox = sb
		return nil
	})
	fs.Func("headless-role-sandbox", "role=mode: sandbox policy override for states matching label or qualified state name role (off, read-only, workspace-write, danger-full-access, inherit); repeatable", func(v string) error {
		role, mode, err := form.ParseRoleSandboxFlag(v)
		if err != nil {
			return err
		}
		if !validRoleSelector(role) {
			return fmt.Errorf("invalid role selector %q", role)
		}
		sb, err := harness.ParseHeadlessSandbox(mode)
		if err != nil {
			return err
		}
		if f.headless.RoleSandbox == nil {
			f.headless.RoleSandbox = map[string]harness.HeadlessSandbox{}
		}
		f.headless.RoleSandbox[role] = sb
		return nil
	})
	fs.Func("headless-profile", "name: configuration profile passed to headless children where the harness supports it", func(v string) error {
		if v == "" {
			return fmt.Errorf("profile name must not be empty")
		}
		f.headless.Profile = v
		return nil
	})
	fs.BoolVar(&f.headless.PersistLeafForks, "headless-persist-leaf-forks", false, "persist session files for leaf forked headless children where the harness defaults to ephemeral leaf forks (e.g. Codex), trading Call-1 cache-key preservation for rollout debugging and resume")
	fs.Func("headless-cmd", "harness=JSON-argv: the launch of that harness's headless children in place of its default; placeholders "+strings.Join(headlessPlaceholders, " "), func(v string) error {
		h, argv, err := ParseHeadlessCmd(v)
		if err != nil {
			return err
		}
		if f.headless.Cmd == nil {
			f.headless.Cmd = map[string][]string{}
		}
		f.headless.Cmd[h] = argv
		return nil
	})
}

// orNil is cfg, or nil when it sets nothing.
func (cfg HeadlessConfig) orNil() *HeadlessConfig {
	if len(cfg.Other) == 0 && len(cfg.Homes) == 0 && len(cfg.Bins) == 0 && len(cfg.EnvDrop) == 0 && len(cfg.Cmd) == 0 &&
		!cfg.SubscriptionOnly && cfg.All == "" && cfg.HandleEnv == "" &&
		!cfg.NoMCP && cfg.MCPConfig == "" && len(cfg.ExtraAllowedTools) == 0 && len(cfg.DisallowedTools) == 0 &&
		len(cfg.MinMCPTools) == 0 && len(cfg.BuiltinTools) == 0 && !cfg.NoSkills && len(cfg.DisabledSkillPaths) == 0 &&
		len(cfg.RoleTools) == 0 && len(cfg.RoleSandbox) == 0 && !cfg.SkipMCPCheck && !cfg.PersistLeafForks &&
		cfg.Sandbox == "" && cfg.Profile == "" {
		return nil
	}
	return &cfg
}

// headlessCheckTimeout bounds each program the preflight runs.
const headlessCheckTimeout = 20 * time.Second

// runCheck runs argv with childenv.Command's part of env and returns its stdout and exit status (-1
// when it did not run to an exit).
func runCheck(argv, env []string) ([]byte, int) { return runCheckIn(argv, env, "") }

// runCheckIn is runCheck in directory dir with the environment a headless
// child started there gets (the supervisor's own normalization): what the
// program answers as that child would run it. "" is the caller's directory.
func runCheckIn(argv, env []string, dir string) ([]byte, int) {
	return runCheckWith(argv, env, dir, false)
}

// runCheckCombinedIn is runCheckIn capturing combined stdout and stderr, for
// login checks such as `codex login status` that write their status to stderr.
func runCheckCombinedIn(argv, env []string, dir string) ([]byte, int) {
	return runCheckWith(argv, env, dir, true)
}

func runCheckWith(argv, env []string, dir string, combined bool) ([]byte, int) {
	ctx, cancel := context.WithTimeout(context.Background(), headlessCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = childenv.For(childenv.Command, env)
	if dir != "" {
		cmd.Dir, cmd.Env = dir, childenv.InDir(cmd.Env, dir)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if combined {
		cmd.Stderr = &out
	}
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return out.Bytes(), 0
	case errors.As(err, &ee):
		return out.Bytes(), ee.ExitCode()
	}
	return out.Bytes(), -1
}

// headlessCheck is the CLI's preflight of child harness child for a
// coordinator of harness coord (EngineOptions.HeadlessCheck), through each
// CLI's public surface only: its binary on PATH, its --version, its login
// status, and, for a Codex coordinator, `codex execpolicy check` that the
// spawn verb's command, spawn as next prints it, runs outside Codex's
// sandbox.
func (c *cli) headlessCheck(child, coord string, cfg *HeadlessConfig, spawn string) HarnessCheckedData {
	d := HarnessCheckedData{Harness: child, Coordinator: coord}
	hl := harness.HeadlessFor(child)
	if hl == nil {
		d.Why = "it has no headless launch"
		return d
	}
	prog := cmp.Or(cfg.bin(child), hl.EnvSpec().DefaultBin)
	custom := cfg != nil && len(cfg.Cmd[child]) > 0
	if custom {
		prog = cfg.Cmd[child][0]
	}
	bin, err := exec.LookPath(prog)
	if err != nil {
		if filepath.IsAbs(prog) {
			d.Why, d.Fix = fmt.Sprintf("%s is not an executable file", prog), fmt.Sprintf("check the path passed to --family-bin %s=..., or install the %s CLI", child, child)
		} else {
			d.Why, d.Fix = fmt.Sprintf("%s is not on PATH", prog), fmt.Sprintf("install the %s CLI, or pass run --family-bin %s=<path>", child, child)
		}
		return d
	}
	env := childEnv(os.Environ(), cfg, child, hl, newHandle()) // what the child itself gets, a handle like its own included
	subscriptionOnly := cfg != nil && cfg.SubscriptionOnly
	if custom && subscriptionOnly {
		// Nothing here can say which account a launch of the user's own
		// bills: refused, not assumed.
		d.Why = fmt.Sprintf("the run asked for --subscription-only, and %s children start with a launch of your own (--headless-cmd), whose login nothing here can check", child)
		d.Fix = fmt.Sprintf("start the run without --headless-cmd %s=..., or with --subscription-only=false", child)
		return d
	}
	if custom {
		// A launch of the user's own (a wrapper, a container) takes no
		// --version or login check of the harness's: its program exists.
		if why, fix := c.coordinatorSpawnPreflight(coord, spawn); why != "" {
			d.Why, d.Fix = why, fix
			return d
		}
		d.Available, d.Version = true, "custom launch "+prog
		return d
	}
	verOut, verCode := runCheck([]string{bin, "--version"}, env)
	if verCode == 0 {
		d.Version, _, _ = strings.Cut(strings.TrimSpace(string(verOut)), "\n")
	}
	if err := hl.CheckVersion(verOut, verCode); err != nil {
		d.Why = err.Error()
		d.Fix = fmt.Sprintf("upgrade the %s CLI, or pass run --family-bin %s=<path> to a supported binary", child, child)
		return d
	}
	loginSpec := hl.LoginCheck(bin)
	ran := strings.Join(loginSpec.Argv, " ")
	out, code := runCheckCombinedIn(loginSpec.Argv, env, "")
	if loginSpec.LoggedIn == nil || !loginSpec.LoggedIn(out, code) {
		d.Why = fmt.Sprintf("%s is not logged in (%s exited %d)", child, ran, code)
		if hl.EnvSpec().LoginHomeVar != "" {
			d.Fix = fmt.Sprintf("log in to %s yourself (its own login command), or pass run --family-home %s=<its login home>", child, child)
		} else {
			d.Fix = fmt.Sprintf("log in to %s yourself (its own login command)", child)
		}
		return d
	}
	if subscriptionOnly {
		// Strict mode fails closed: a login whose kind the CLI's public
		// check does not prove is refused, never assumed a subscription.
		switch proves := loginSpec.SubscriptionOK; {
		case !hl.Capabilities().SubscriptionProof.Supported() || proves == nil:
			d.Why = fmt.Sprintf("the run asked for --subscription-only, and %s's login check (%s) does not say which kind of login it found", child, ran)
			d.Fix = fmt.Sprintf("start the run with --subscription-only=false to run %s children on the login it has", child)
			return d
		case !proves(out, code):
			d.Why = fmt.Sprintf("%s is logged in, but not with a subscription (%s), and the run asked for --subscription-only", child, ran)
			if hl.EnvSpec().LoginHomeVar != "" {
				d.Fix = fmt.Sprintf("log in to %s with your subscription, pass run --family-home %s=<a login home that is>, or start the run with --subscription-only=false", child, child)
			} else {
				d.Fix = fmt.Sprintf("log in to %s with your subscription, or start the run with --subscription-only=false", child)
			}
			return d
		}
	}
	if why, fix := c.coordinatorSpawnPreflight(coord, spawn); why != "" {
		d.Why, d.Fix = why, fix
		return d
	}
	d.Available = true
	return d
}

// coordinatorSpawnPreflight runs CoordinatorSpec.SpawnPreflight when the
// coordinator harness requires sandbox or rule verification for spawn.
func (c *cli) coordinatorSpawnPreflight(coord, spawn string) (why, fix string) {
	fn := harness.For(normalizeHarness(coord)).Coordinator().SpawnPreflight
	if fn == nil {
		return "", ""
	}
	cwd, _ := os.Getwd()
	return fn(harness.SpawnPreflightContext{
		Env:         c.env,
		Cwd:         cwd,
		SpawnLine:   spawn,
		SpawnPrefix: c.spawnPrefix(),
		RunCheck:    runCheck,
	})
}

// spawnPrefix is the spawn verb's command as next prints it, up to and
// including the verb: the argv prefix a harness rule allows.
func (c *cli) spawnPrefix() []string {
	bin, err := os.Executable()
	if err != nil {
		return nil
	}
	return spawnPrefixFor(c.cfg, bin)
}

// spawnPrefixFor is spawnPrefix for the binary at bin wired by cfg: the
// words multiVerbLine, or wfLine for a named binary, starts the line with.
func spawnPrefixFor(cfg MainConfig, bin string) []string {
	if cfg.named() {
		return []string{bin, "wf", "spawn"}
	}
	return []string{bin, "spawn"}
}

// setupCodexRulesRow prints, or with --write writes, the Codex rule that
// lets the spawn verb run outside Codex's sandbox.
func setupCodexRulesRow() Subcommand {
	return Subcommand{Name: "setup-codex-rules", Summary: "print, or with --write write, the Codex execpolicy rule that lets the spawn verb start headless children outside Codex's sandbox (a person's one confirmation)",
		Flags: []string{"--write"}, handle: func(c *cli, row Subcommand, args []string) int {
			fs := flag.NewFlagSet(row.Name, flag.ContinueOnError)
			fs.SetOutput(c.stderr)
			write := fs.Bool("write", false, "write the rule (else print it)")
			if err := fs.Parse(args); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return exitOK
				}
				return exitUsage
			}
			if fs.NArg() != 0 {
				return c.failf(exitUsage, "%s: takes no arguments", row.Name)
			}
			return c.setupCodexRules(*write)
		}}
}

// CodexProjectRule is the Codex execpolicy rule for the binary a client
// installs into repo at InstalledBinary: file is where Codex loads it as
// repo's project rules (repo/.codex/rules), and rule lets that binary's spawn
// verb run outside Codex's sandbox. ok is false when cfg names no
// InstalledBinary.
func (cfg MainConfig) CodexProjectRule(repo string) (file, rule string, ok bool, err error) {
	if cfg.InstalledBinary == "" {
		return "", "", false, nil
	}
	repo, err = filepath.Abs(repo)
	if err != nil {
		return "", "", false, err
	}
	bin := filepath.Join(repo, filepath.FromSlash(cfg.InstalledBinary))
	file, rule, err = harness.CodexProjectRule(repo, spawnPrefixFor(cfg, bin))
	if err != nil {
		return "", "", false, err
	}
	return file, rule, true, nil
}

// setupCodexRules prints, or with write writes, the Codex rule for the
// spawn verb into the Codex home's rules directory.
func (c *cli) setupCodexRules(write bool) int {
	prefix := c.spawnPrefix()
	if len(prefix) == 0 {
		return c.failf(exitInfra, "setup-codex-rules: cannot tell the spawn verb's command")
	}
	if err := harness.CodexSetupRules(c.env, prefix, write, c.stdout); err != nil {
		return c.failf(exitInfra, "setup-codex-rules: %v", err)
	}
	return exitOK
}
