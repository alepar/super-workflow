package wf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/alepar/super-workflow/docs/proposals/go-api/childenv"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
		if hl.HeadlessHome() == "" {
			return fmt.Errorf("harness %s has no login home environment variable (--family-home is not supported)", h)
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
		if slices.Contains(tp.DisallowedTools, rule) {
			return fmt.Errorf("tool rule %q cannot appear in both allowed and disallowed tools for role %q", rule, role)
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
		if slices.Contains(tp.AllowedTools, rule) {
			return fmt.Errorf("tool rule %q cannot appear in both allowed and disallowed tools for role %q", rule, role)
		}
		tp.DisallowedTools = append(tp.DisallowedTools, rule)
		f.headless.RoleTools[role] = tp
		return nil
	})
	fs.BoolVar(&f.headless.SkipMCPCheck, "headless-skip-mcp-check", false, "disable the automatic init-event MCP server connection health check for headless children")
	fs.Func("headless-sandbox", "mode: sandbox policy for headless children where the harness supports it (read-only, workspace-write, danger-full-access, inherit)", func(v string) error {
		sb, err := harness.ParseHeadlessSandbox(v)
		if err != nil {
			return err
		}
		f.headless.Sandbox = sb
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
		len(cfg.RoleTools) == 0 && !cfg.SkipMCPCheck && !cfg.PersistLeafForks &&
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
	argv := hl.HeadlessArgv(cfg.applySpawn(child, harness.HeadlessSpawn{}))
	if b := cfg.bin(child); b != "" && len(argv) > 0 {
		argv[0] = b
	}
	custom := cfg != nil && len(cfg.Cmd[child]) > 0
	if custom {
		argv = cfg.Cmd[child]
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		if filepath.IsAbs(argv[0]) {
			d.Why, d.Fix = fmt.Sprintf("%s is not an executable file", argv[0]), fmt.Sprintf("check the path passed to --family-bin %s=..., or install the %s CLI", child, child)
		} else {
			d.Why, d.Fix = fmt.Sprintf("%s is not on PATH", argv[0]), fmt.Sprintf("install the %s CLI, or pass run --family-bin %s=<path>", child, child)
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
		if why, fix := c.codexRuleIfCoordinator(coord, spawn); why != "" {
			d.Why, d.Fix = why, fix
			return d
		}
		d.Available, d.Version = true, "custom launch "+argv[0]
		return d
	}
	verOut, verCode := runCheck([]string{bin, "--version"}, env)
	if verCode == 0 {
		d.Version, _, _ = strings.Cut(strings.TrimSpace(string(verOut)), "\n")
	}
	if checkVer := harness.HeadlessProfileFor(child).CheckVersion; checkVer != nil {
		if err := checkVer(verOut, verCode); err != nil {
			d.Why = err.Error()
			d.Fix = fmt.Sprintf("upgrade the %s CLI, or pass run --family-bin %s=<path> to a supported binary", child, child)
			return d
		}
	}
	login, ok := harness.HeadlessLoginArgv(hl, bin)
	ran := strings.Join(login, " ")
	out, code := runCheckCombinedIn(login, env, "")
	if !ok(out, code) {
		d.Why = fmt.Sprintf("%s is not logged in (%s exited %d)", child, ran, code)
		if hl.HeadlessHome() != "" {
			d.Fix = fmt.Sprintf("log in to %s yourself (its own login command), or pass run --family-home %s=<its login home>", child, child)
		} else {
			d.Fix = fmt.Sprintf("log in to %s yourself (its own login command)", child)
		}
		return d
	}
	if subscriptionOnly {
		// Strict mode fails closed: a login whose kind the CLI's public
		// check does not prove is refused, never assumed a subscription.
		switch proves := harness.HeadlessProfileFor(child).SubscriptionLogin; {
		case proves == nil:
			d.Why = fmt.Sprintf("the run asked for --subscription-only, and %s's login check (%s) does not say which kind of login it found", child, ran)
			d.Fix = fmt.Sprintf("start the run with --subscription-only=false to run %s children on the login it has", child)
			return d
		case !proves(out, code):
			d.Why = fmt.Sprintf("%s is logged in, but not with a subscription (%s), and the run asked for --subscription-only", child, ran)
			if hl.HeadlessHome() != "" {
				d.Fix = fmt.Sprintf("log in to %s with your subscription, pass run --family-home %s=<a login home that is>, or start the run with --subscription-only=false", child, child)
			} else {
				d.Fix = fmt.Sprintf("log in to %s with your subscription, or start the run with --subscription-only=false", child)
			}
			return d
		}
	}
	if why, fix := c.codexRuleIfCoordinator(coord, spawn); why != "" {
		d.Why, d.Fix = why, fix
		return d
	}
	d.Available = true
	return d
}

// codexRuleIfCoordinator is codexRuleCheck for a Codex coordinator, whose
// sandbox would confine the launch; "" for any other.
func (c *cli) codexRuleIfCoordinator(coord, spawn string) (why, fix string) {
	if normalizeHarness(coord) != "codex" {
		return "", ""
	}
	return c.codexRuleCheck(spawn)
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

// codexRulesName is the rules file the engine writes, in the Codex home's
// rules directory and in a project's .codex/rules.
const codexRulesName = "super-workflow.rules"

// codexHome is the Codex home: CODEX_HOME, else ~/.codex.
func codexHome(env harness.Env) string {
	if home := env("CODEX_HOME"); home != "" {
		return home
	}
	return filepath.Join(env("HOME"), ".codex")
}

// codexRulesFile is where setup-codex-rules writes the rule: the Codex
// home's rules directory, as herdr-threads keeps its own.
func codexRulesFile(env harness.Env) string {
	return filepath.Join(codexHome(env), "rules", codexRulesName)
}

// codexRule is the execpolicy rule that lets Codex run prefix outside its
// sandbox without asking.
func codexRule(prefix []string) string {
	b, _ := json.Marshal(prefix)
	return "# super-workflow: the spawn verb starts a headless child of another harness outside Codex's sandbox\n" +
		"prefix_rule(pattern = " + string(b) + ", decision = \"allow\", justification = \"workflow engine child dispatch\")\n"
}

// codexRuleCheck asks Codex whether spawn, the spawn verb's command as next
// prints it, is allowed outside its sandbox by the rules Codex loads: those
// in its home and the project rules of a session in this process's working
// directory (codexProjectLayers). Codex matches its rules against the argv
// of each command a shell line runs, so the check takes the printed line's
// words as they are, and a line that ran another command first would fail
// it. why and fix are empty when it is allowed.
func (c *cli) codexRuleCheck(spawn string) (why, fix string) {
	prefix := c.spawnPrefix()
	if len(prefix) == 0 {
		return "", ""
	}
	env := c.env
	if env == nil {
		env = os.Getenv
	}
	dirs := []string{filepath.Dir(codexRulesFile(env))}
	var skipped []string // project rules Codex skips: it does not trust root
	cwd, _ := os.Getwd()
	layers, root, trusted := codexProjectLayers(env, cwd)
	if trusted {
		dirs = append(dirs, layers...)
	} else {
		skipped = rulesFiles(layers)
	}
	files := rulesFiles(dirs)
	fix = fmt.Sprintf("run %s and confirm it: it writes %s with the one rule %s",
		strings.Join([]string{prefix[0], "setup-codex-rules"}, " "), codexRulesFile(env), strings.TrimSpace(strings.SplitN(codexRule(prefix), "\n", 2)[1]))
	untrusted := func() (string, string) {
		return fmt.Sprintf("Codex does not trust the project %s, so it skips its rules (%s): no rule it loads lets the spawn verb run outside its sandbox", root, strings.Join(skipped, ", ")),
			fmt.Sprintf("trust %s in Codex (it asks when a session starts there), or %s", root, fix)
	}
	if len(files) == 0 {
		if len(skipped) > 0 {
			return untrusted()
		}
		return "no Codex rule lets the spawn verb run outside Codex's sandbox (no rules files)", fix
	}
	argv := []string{"codex", "execpolicy", "check"}
	for _, f := range files {
		argv = append(argv, "--rules", f)
	}
	cmds, err := sink.SplitCommands(spawn)
	if err != nil {
		return fmt.Sprintf("the spawn line is not literal shell words (%v), so Codex's rules cannot be checked against it", err), fix
	}
	for i, words := range cmds {
		if i > 0 {
			argv = append(argv, "&&") // a line that runs another command first fails the check
		}
		argv = append(argv, words...)
	}
	out, code := runCheck(argv, os.Environ())
	var res struct {
		Decision string `json:"decision"`
	}
	if code != 0 || json.Unmarshal(out, &res) != nil {
		return fmt.Sprintf("codex execpolicy check did not answer (exit %d)", code), fix
	}
	if res.Decision != "allow" {
		if len(skipped) > 0 {
			return untrusted()
		}
		return "no Codex rule lets the spawn verb run outside Codex's sandbox: a sandboxed child has no network and hangs", fix
	}
	return "", ""
}

// rulesFiles are the *.rules files in dirs, in order.
func rulesFiles(dirs []string) []string {
	var files []string
	for _, d := range dirs {
		m, _ := filepath.Glob(filepath.Join(d, "*.rules"))
		files = append(files, m...)
	}
	return files
}

// setupCodexRules prints, or with write writes, the Codex rule for the
// spawn verb into the Codex home's rules directory.
func (c *cli) setupCodexRules(write bool) int {
	prefix := c.spawnPrefix()
	if len(prefix) == 0 {
		return c.failf(exitInfra, "setup-codex-rules: cannot tell the spawn verb's command")
	}
	env := c.env
	if env == nil {
		env = os.Getenv
	}
	file, rule := codexRulesFile(env), codexRule(prefix)
	if !write {
		fmt.Fprintf(c.stdout, "%s would hold:\n%s\nrun again with --write to write it (a person's confirmation: it lets Codex run this command outside its sandbox).\n", file, rule)
		return exitOK
	}
	if b, err := os.ReadFile(file); err == nil && slices.Contains(strings.Split(string(b), "\n"), strings.TrimSpace(strings.SplitN(rule, "\n", 2)[1])) {
		fmt.Fprintf(c.stdout, "%s already holds the rule.\n", file)
		return exitOK
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return c.failf(exitInfra, "setup-codex-rules: %v", err)
	}
	fh, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return c.failf(exitInfra, "setup-codex-rules: %v", err)
	}
	defer fh.Close()
	if _, err := fh.WriteString(rule); err != nil {
		return c.failf(exitInfra, "setup-codex-rules: %v", err)
	}
	fmt.Fprintf(c.stdout, "wrote the rule to %s\n", file)
	return exitOK
}
