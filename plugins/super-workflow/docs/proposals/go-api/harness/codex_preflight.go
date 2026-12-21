package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

// CodexRulesName is the rules file name the engine writes in $CODEX_HOME/rules
// and in a project's .codex/rules.
const CodexRulesName = "super-workflow.rules"

// codexHomeDir returns CODEX_HOME when set, else $HOME/.codex.
func codexHomeDir(env Env) string {
	if h := env("CODEX_HOME"); h != "" {
		return h
	}
	return filepath.Join(env("HOME"), ".codex")
}

// CodexRulesFile returns the user-level Codex execpolicy rules path ($CODEX_HOME/rules/super-workflow.rules).
func CodexRulesFile(env Env) string {
	return filepath.Join(codexHomeDir(env), "rules", CodexRulesName)
}

func codexRuleLine(prefix []string) string {
	b, _ := json.Marshal(prefix)
	return "prefix_rule(pattern = " + string(b) + ", decision = \"allow\", justification = \"workflow engine child dispatch\")"
}

// CodexRule returns the commented execpolicy rule file contents allowing prefix
// to run outside Codex's sandbox.
func CodexRule(prefix []string) string {
	return "# super-workflow: the spawn verb starts a headless child of another harness outside Codex's sandbox\n" +
		codexRuleLine(prefix) + "\n"
}

// CodexProjectRule returns the project-scoped rules file path and rule contents
// for an installed workflow binary with spawnPrefix inside repo.
func CodexProjectRule(repo string, spawnPrefix []string) (file, rule string, err error) {
	absRepo, err := filepath.Abs(repo)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(absRepo, ".codex", "rules", CodexRulesName), CodexRule(spawnPrefix), nil
}

// CodexSetupRules prints (or with write=true appends) the Codex execpolicy rule
// for spawnPrefix in $CODEX_HOME/rules/super-workflow.rules.
func CodexSetupRules(env Env, spawnPrefix []string, write bool, stdout io.Writer) error {
	if env == nil {
		env = os.Getenv
	}
	file := CodexRulesFile(env)
	rule := CodexRule(spawnPrefix)
	ruleExpr := codexRuleLine(spawnPrefix)
	if !write {
		fmt.Fprintf(stdout, "%s would hold:\n%s\nrun again with --write to write it (a person's confirmation: it lets Codex run this command outside its sandbox).\n", file, rule)
		return nil
	}
	if b, err := os.ReadFile(file); err == nil && fileContainsTrimmedLine(b, ruleExpr) {
		fmt.Fprintf(stdout, "%s already holds the rule.\n", file)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	fh, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer fh.Close()
	if _, err := fh.WriteString(rule); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote the rule to %s\n", file)
	return nil
}

func fileContainsTrimmedLine(raw []byte, want string) bool {
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == want {
			return true
		}
	}
	return false
}

func joinCommaList(items []string) string {
	var b strings.Builder
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(item)
	}
	return b.String()
}

// codexSpawnPreflight checks via `codex execpolicy check` whether ctx.SpawnLine
// is allowed outside Codex's sandbox by the loaded user and trusted project rules.
func codexSpawnPreflight(ctx SpawnPreflightContext) (why, fix string) {
	if len(ctx.SpawnPrefix) == 0 || ctx.RunCheck == nil {
		return "", ""
	}
	env := ctx.Env
	if env == nil {
		env = os.Getenv
	}
	cwd := ctx.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	rulesPath := CodexRulesFile(env)
	dirs := []string{filepath.Dir(rulesPath)}
	var skipped []string
	layers, root, trusted := CodexProjectLayers(env, cwd)
	if trusted {
		dirs = append(dirs, layers...)
	} else {
		skipped = codexRulesFiles(layers)
	}
	files := codexRulesFiles(dirs)
	setupCmd := ctx.SpawnPrefix[0] + " setup-codex-rules"
	fix = fmt.Sprintf("run %s and confirm it: it writes %s with the one rule %s",
		setupCmd, rulesPath, codexRuleLine(ctx.SpawnPrefix))
	untrusted := func() (string, string) {
		return fmt.Sprintf("Codex does not trust the project %s, so it skips its rules (%s): no rule it loads lets the spawn verb run outside its sandbox", root, joinCommaList(skipped)),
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
	cmds, err := sink.SplitCommands(ctx.SpawnLine)
	if err != nil {
		return fmt.Sprintf("the spawn line is not literal shell words (%v), so Codex's rules cannot be checked against it", err), fix
	}
	for i, words := range cmds {
		if i > 0 {
			argv = append(argv, "&&")
		}
		argv = append(argv, words...)
	}
	out, code := ctx.RunCheck(argv, os.Environ())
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

func codexRulesFiles(dirs []string) []string {
	var files []string
	for _, d := range dirs {
		m, _ := filepath.Glob(filepath.Join(d, "*.rules"))
		files = append(files, m...)
	}
	return files
}

// CodexProjectLayers returns the project rules directories Codex loads for a
// session in cwd (from cwd's nearest .git ancestor down to cwd), the project
// root, and whether Codex's config.toml marks that root trusted.
func CodexProjectLayers(env Env, cwd string) (dirs []string, root string, trusted bool) {
	if cwd == "" {
		return nil, "", false
	}
	root = cwd
	for d := cwd; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			root = d
			break
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	for d := cwd; ; d = filepath.Dir(d) {
		dirs = append([]string{filepath.Join(d, ".codex", "rules")}, dirs...)
		if d == root || filepath.Dir(d) == d {
			break
		}
	}
	return dirs, root, codexTrusts(env, root)
}

func codexTrusts(env Env, root string) bool {
	raw, err := os.ReadFile(filepath.Join(codexHomeDir(env), "config.toml"))
	if err != nil {
		return false
	}
	trusted := map[string]bool{}
	for _, p := range CodexTrustedProjects(string(raw)) {
		trusted[canonicalPath(p)] = true
	}
	for _, cand := range []string{root, mainCheckout(root)} {
		if cand != "" && trusted[canonicalPath(cand)] {
			return true
		}
	}
	return false
}

var (
	projectsHeader = regexp.MustCompile(`^\[\s*projects\s*\.\s*("(?:[^"\\]|\\.)*"|'[^']*')\s*\]\s*(?:#.*)?$`)
	trustedLine    = regexp.MustCompile(`^trust_level\s*=\s*("trusted"|'trusted')\s*(?:#.*)?$`)
)

// CodexTrustedProjects returns the project paths marked trust_level = "trusted"
// in a Codex config.toml file.
func CodexTrustedProjects(config string) []string {
	var out []string
	cur := ""
	for _, l := range strings.Split(config, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			cur = ""
			if m := projectsHeader.FindStringSubmatch(l); m != nil {
				cur = unquoteTOMLKey(m[1])
			}
			continue
		}
		if cur != "" && trustedLine.MatchString(l) {
			out = append(out, cur)
		}
	}
	return out
}

func unquoteTOMLKey(k string) string {
	if strings.HasPrefix(k, "'") {
		return strings.Trim(k, "'")
	}
	if s, err := strconv.Unquote(k); err == nil {
		return s
	}
	return ""
}

func mainCheckout(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return ""
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	if !ok {
		return ""
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(root, gitdir)
	}
	common, err := os.ReadFile(filepath.Join(gitdir, "commondir"))
	if err != nil {
		return ""
	}
	dir := strings.TrimSpace(string(common))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(gitdir, dir)
	}
	if dir = filepath.Clean(dir); filepath.Base(dir) != ".git" {
		return ""
	}
	return filepath.Dir(dir)
}

func canonicalPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
