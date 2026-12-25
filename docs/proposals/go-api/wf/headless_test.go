package wf_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// clFamilyDef is clAgentDef's one agent on another harness than the
// coordinator's (OnFamily) at a tier: the cross-harness primitive.
func clFamilyDef(name string, f wf.Family, tier wf.Tier, more ...wf.DispatchOption) *wf.Def {
	d := wf.New(name)
	a := wf.NewAgent[clAsk, clAnswer](d)
	done := wf.NewTerminal[clDone](d, wf.Success)
	gaveUp := wf.NewTerminal[clGaveUp](d, wf.Stopped)
	d.OnFailure(wf.Blocked, gaveUp)
	d.OnFailure(wf.Unavailable, gaveUp)
	a.Spec(wf.PromptText("Say hello."), wf.Retry[clAsk](wf.Const(1), a.To(gaveUp, "gave up")))
	next := a.To(done, "ok")
	a.Route(func(clAnswer, wf.Ctx) wf.Edge[clAsk] { return next }, next)
	opts := []wf.DispatchOption{wf.ModelTier(tier)}
	if f != noFamily {
		opts = append(opts, wf.OnFamily(f))
	}
	a.Dispatch(append(opts, more...)...)
	return d
}

// noFamily makes clFamilyDef's state hint no family at all.
const noFamily = wf.Family("\x00none")

type (
	drGate struct{}
	drYes  struct{}
	drNo   struct{}
)

// drGateDef is one gate a run's starter may delegate.
func drGateDef() *wf.Def {
	d := wf.New("gate-answerable")
	ans := wf.NewEnum(d, "dr-ans", "yes", "no")
	g := wf.NewGate[drGate](d, "Proceed?", ans, wf.PolicyAnswerable)
	yes := wf.NewTerminal[drYes](d, wf.Success)
	no := wf.NewTerminal[drNo](d, wf.Stopped)
	g.Answers(wf.On("yes", g.To(yes, "yes")), wf.On("no", g.To(no, "no")))
	return d
}

// familyDefs are the cross-harness fixtures: a named codex unit, a named
// claude unit (each at the top tier, as in "a fable class subagent on
// codex"), and one on the other family.
func familyDefs() []wf.Registration {
	return []wf.Registration{
		{Def: clFamilyDef("family-codex", wf.FamilyNamed("codex"), wf.TierTop)},
		{Def: clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop)},
		{Def: clFamilyDef("family-other", wf.FamilyOther, wf.TierStrong)},
		{Def: clFamilyDef("family-none", noFamily, wf.TierTop)},
		{Def: drGateDef()},
		{Def: clFamilyDef("family-codex-writable", wf.FamilyNamed("codex"), wf.TierTop, wf.Writable())},
		{Def: clFamilyDef("family-claude-writable", wf.FamilyNamed("claude"), wf.TierTop, wf.Writable())},
		{Def: clFamilyDef("family-agy", wf.FamilyNamed("agy"), wf.TierTop)},
		{Def: clFamilyDef("family-agy-writable", wf.FamilyNamed("agy"), wf.TierTop, wf.Writable())},
	}
}

func familyConfig() wf.MainConfig {
	cfg := clConfig()
	cfg.Defs = append(cfg.Defs, familyDefs()...)
	return cfg
}

// fakeHeadlessMain is the test binary as a fake codex or claude CLI
// (WF_TEST_FAKE_NAME), started through the fake's script on PATH. It
// answers the preflight's --version, login and execpolicy checks, and as a
// headless child records its argv and environment, takes the identity its
// CLI gives a fresh session, and runs the brief on stdin: prompt, result,
// done (WF_TEST_FAKE_MODE=exit stops after prompt; hang waits to be killed).
func fakeHeadlessMain() int {
	name, args, dir := os.Getenv("WF_TEST_FAKE_NAME"), os.Args[1:], os.Getenv("WF_TEST_FAKE_DIR")
	switch strings.Join(args, " ") {
	case "--version":
		if v := os.Getenv("WF_TEST_FAKE_VERSION"); v != "" {
			if v == "fail" {
				return 1
			}
			fmt.Println(v)
			return 0
		}
		fmt.Println(name + " 9.9.9 (fake)")
		return 0
	case "exec fork --help":
		if name != "codex" || os.Getenv("WF_TEST_FAKE_NO_FORK") == "1" {
			fmt.Fprintln(os.Stderr, "error: unrecognized subcommand 'fork'")
			return 2
		}
		fmt.Println("Usage: codex exec fork [OPTIONS] [SESSION_ID] [PROMPT]")
		return 0
	case "exec resume --help":
		if name != "codex" || os.Getenv("WF_TEST_FAKE_NO_RESUME") == "1" {
			fmt.Fprintln(os.Stderr, "error: unrecognized subcommand 'resume'")
			return 2
		}
		fmt.Println("Usage: codex exec resume [OPTIONS] [SESSION_ID] [PROMPT]")
		return 0
	case "login status":
		if os.Getenv("WF_TEST_FAKE_LOGIN") == "no" {
			fmt.Fprintln(os.Stderr, "Not logged in")
			return 1
		}
		line := "Logged in using ChatGPT"
		if os.Getenv("WF_TEST_FAKE_LOGIN") == "api-key" {
			line = "Logged in using API key"
		}
		if d := os.Getenv("WF_TEST_FAKE_LOGIN_DIR"); d != "" && must2(os.Getwd()) == d && os.Getenv("PWD") == d {
			line = "Logged in using API key"
		}
		fmt.Fprintln(os.Stderr, line)
		return 0
	case "auth status":
		method := "claude.ai"
		if os.Getenv("WF_TEST_FAKE_LOGIN") == "api-key" {
			method = "api_key"
		}
		// WF_TEST_FAKE_LOGIN_DIR: a directory whose own settings log the
		// CLI in another way, as a project's settings file can.
		if d := os.Getenv("WF_TEST_FAKE_LOGIN_DIR"); d != "" && must2(os.Getwd()) == d && os.Getenv("PWD") == d {
			method = "api_key"
		}
		fmt.Printf("{\"loggedIn\": %v, \"authMethod\": %q}\n", os.Getenv("WF_TEST_FAKE_LOGIN") != "no", method)
		return 0
	case "login --status":
		if dir != "" {
			_ = os.WriteFile(filepath.Join(dir, "agy-login-checked"), []byte("1"), 0o600)
		}
		if os.Getenv("WF_TEST_FAKE_LOGIN") == "no" {
			fmt.Fprintln(os.Stderr, "Not signed in.")
			return 1
		}
		line := "Signed in as test@example.com (Google OAuth)."
		if os.Getenv("WF_TEST_FAKE_LOGIN") == "api-key" {
			line = "Signed in as test@example.com (ADC)."
		}
		if d := os.Getenv("WF_TEST_FAKE_LOGIN_DIR"); d != "" && must2(os.Getwd()) == d && os.Getenv("PWD") == d {
			line = "Signed in as test@example.com (ADC)."
		}
		fmt.Println(line)
		return 0
	}
	if len(args) > 2 && args[0] == "execpolicy" && args[1] == "check" {
		return fakeExecpolicyCheck(args[2:], dir)
	}
	rec, _ := json.Marshal(map[string]any{"argv": args, "env": os.Environ(), "cwd": must2(os.Getwd())})
	_ = os.WriteFile(filepath.Join(dir, name+".json"), rec, 0o600)
	isResumed := false
	switch name {
	case "codex":
		id := fmt.Sprintf("thread-%d", os.Getpid())
		if slices.Contains(args, "resume") && len(args) >= 2 && args[len(args)-1] == "-" {
			id = args[len(args)-2]
			isResumed = true
		}
		os.Setenv("CODEX_THREAD_ID", id)
		os.Setenv("CODEX_SESSION_ID", id)
	case "claude":
		os.Setenv("CLAUDECODE", "1")
		if i := slices.Index(args, "--session-id"); i >= 0 && i+1 < len(args) {
			os.Setenv("CLAUDE_CODE_SESSION_ID", args[i+1])
		} else if i := slices.Index(args, "--resume"); i >= 0 && i+1 < len(args) && !slices.Contains(args, "--fork-session") {
			os.Setenv("CLAUDE_CODE_SESSION_ID", args[i+1])
			isResumed = true
		}
	case "agy":
		id := fmt.Sprintf("agy-%d", os.Getpid())
		if i := slices.Index(args, "--resume"); i >= 0 && i+1 < len(args) {
			id = args[i+1]
			isResumed = true
		}
		os.Setenv("ANTIGRAVITY_CONVERSATION_ID", id)
		os.Setenv("ANTIGRAVITY_APP_DATA_DIR", filepath.Join(dir, "agy-data"))
	}
	if os.Getenv("WF_TEST_FAKE_MODE") == "exit-before" {
		fmt.Print(os.Getenv("WF_TEST_FAKE_STREAM"))
		fmt.Fprintln(os.Stderr, "fake: leaving before the prompt")
		return 0
	}
	if os.Getenv("WF_TEST_FAKE_MODE") == "hang" {
		time.Sleep(time.Minute)
		return 0
	}
	if isResumed {
		if os.Getenv("WF_TEST_FAKE_MODE") == "exit" {
			b, _ := io.ReadAll(os.Stdin)
			_ = os.WriteFile(filepath.Join(dir, name+".stdin"), b, 0o600)
			fmt.Print(os.Getenv("WF_TEST_FAKE_STREAM"))
			fmt.Fprintln(os.Stderr, "fake: leaving without done")
			return 0
		}
		return fakeSingleShot(name, dir)
	}
	if os.Getenv("WF_TEST_FAKE_MODE") == "single" {
		return fakeSingleShot(name, dir)
	}
	brief, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	_, cmdline, hasChain := strings.Cut(strings.TrimSpace(brief), "&& ")
	if !hasChain {
		cmdline = strings.TrimPrefix(strings.TrimSpace(brief), "run: ")
	}
	words := strings.Fields(cmdline) // the brief's words carry no quoting in these fixtures
	if len(words) < 2 {
		fmt.Fprintln(os.Stderr, "fake: no command in the brief:", brief)
		return 2
	}
	cli := func(a ...string) (string, error) {
		cmd := exec.Command(words[0], a...)
		cmd.Env = append(os.Environ(), "WF_TEST_CLI=1", "WF_TEST_FAMILY=1", "WF_TEST_FAKE_HEADLESS=0")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	text, err := cli(words[1:]...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake: prompt:", err, text)
		return 3
	}
	if p := regexp.MustCompile(`\S+/prompt\.md`).FindString(text); p != "" {
		if b, err := os.ReadFile(strings.Trim(p, "`'\".,")); err == nil {
			text += string(b)
		}
	}
	if os.Getenv("WF_TEST_FAKE_MODE") == "exit" {
		// WF_TEST_FAKE_STREAM is what its CLI's event stream says on stdout.
		fmt.Print(os.Getenv("WF_TEST_FAKE_STREAM"))
		fmt.Fprintln(os.Stderr, "fake: leaving without done")
		return 0
	}
	out := strings.Trim(regexp.MustCompile(`\S+/out/\S+`).FindString(text), "`'\".,")
	if out == "" {
		fmt.Fprintln(os.Stderr, "fake: no result path in the prompt:", text)
		return 4
	}
	if err := os.WriteFile(out, []byte(`{"OK":true}`), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fake:", err)
		return 5
	}
	claim := words[slices.Index(words, "--claim")+1]
	doneArgs := []string{"done", words[2], "--claim", claim}
	if i := slices.Index(words, "--state-dir"); i >= 0 {
		doneArgs = append(doneArgs, "--state-dir", words[i+1])
	}
	if o, err := cli(doneArgs...); err != nil {
		fmt.Fprintln(os.Stderr, "fake: done:", err, o)
		return 6
	}
	return 0
}

func must2(s string, _ error) string { return s }

// fakeSingleShot is the fake child of a single-shot spawn: its stdin is the
// whole prompt, kept in <name>.stdin. It fetches nothing: it runs the done
// command the prompt prints (piping JSON to --stdin when the prompt emits the
// single-turn heredoc, else writing the allocated output file first).
func fakeSingleShot(name, dir string) int {
	b, _ := io.ReadAll(os.Stdin)
	text := string(b)
	_ = os.WriteFile(filepath.Join(dir, name+".stdin"), b, 0o600)
	if s := os.Getenv("WF_TEST_FAKE_STREAM"); s != "" {
		fmt.Print(s)
	}
	if m := regexp.MustCompile(`(?m)(\S+) (done r1 --claim [0-9a-f]+ --stdin --state-dir \S+) <<'EOF'`).FindStringSubmatch(text); m != nil {
		cmd := exec.Command(m[1], strings.Fields(strings.Trim(m[2], "`'\".,"))...)
		cmd.Stdin = strings.NewReader(`{"OK":true}`)
		cmd.Env = append(os.Environ(), "WF_TEST_CLI=1", "WF_TEST_FAMILY=1", "WF_TEST_FAKE_HEADLESS=0")
		if o, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintln(os.Stderr, "fake: done --stdin:", err, string(o))
			return 6
		}
		return 0
	}
	out := strings.Trim(regexp.MustCompile(`\S+/out/\S+`).FindString(text), "`'\".,")
	m := regexp.MustCompile(`(?m)(\S+) (done r1 --claim [0-9a-f]+ --state-dir \S+)`).FindStringSubmatch(text)
	if out == "" || m == nil {
		fmt.Fprintln(os.Stderr, "fake: no result path or done command in the prompt:", text)
		return 4
	}
	if err := os.WriteFile(out, []byte(`{"OK":true}`), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "fake:", err)
		return 5
	}
	cmd := exec.Command(m[1], strings.Fields(strings.Trim(m[2], "`'\".,"))...)
	cmd.Env = append(os.Environ(), "WF_TEST_CLI=1", "WF_TEST_FAMILY=1", "WF_TEST_FAKE_HEADLESS=0")
	if o, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintln(os.Stderr, "fake: done:", err, string(o))
		return 6
	}
	return 0
}

// fakeExecpolicyCheck is `codex execpolicy check --rules F... CMD...` as
// Codex decides it for one command: allow when a prefix_rule pattern of
// plain words in one of the files is a prefix of CMD. It records CMD, the
// argv the check was asked about, in execpolicy.json.
func fakeExecpolicyCheck(args []string, dir string) int {
	var patterns [][]string
	for len(args) > 1 && args[0] == "--rules" {
		b, _ := os.ReadFile(args[1])
		for _, m := range regexp.MustCompile(`prefix_rule\(pattern = (\[[^\]]*\])`).FindAllStringSubmatch(string(b), -1) {
			var p []string
			if json.Unmarshal([]byte(m[1]), &p) == nil {
				patterns = append(patterns, p)
			}
		}
		args = args[2:]
	}
	rec, _ := json.Marshal(args)
	_ = os.WriteFile(filepath.Join(dir, "execpolicy.json"), rec, 0o600)
	for _, p := range patterns {
		if len(p) <= len(args) && slices.Equal(p, args[:len(p)]) {
			fmt.Println(`{"decision":"allow"}`)
			return 0
		}
	}
	fmt.Println(`{"matchedRules":[]}`)
	return 0
}

// headlessE2E drives the CLI as a coordinator of one harness whose unit runs
// on the other, through fake codex and claude CLIs on PATH.
type headlessE2E struct {
	t                      *testing.T
	cfg                    wf.MainConfig
	root, state, ws, fakes string
	coord                  map[string]string
}

func newHeadlessE2E(t *testing.T, coordinator string) *headlessE2E {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the fake CLIs are shell scripts and the liveness reads /proc")
	}
	root := t.TempDir()
	e := &headlessE2E{t: t, cfg: familyConfig(), root: root, state: filepath.Join(root, "state"), ws: filepath.Join(root, "ws"), fakes: filepath.Join(root, "bin")}
	for _, d := range []string{e.ws, e.fakes} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"codex", "claude", "agy"} {
		script := fmt.Sprintf("#!/bin/sh\nWF_TEST_FAKE_HEADLESS=1 WF_TEST_FAKE_NAME=%s exec %q \"$@\"\n", name, bin)
		if err := os.WriteFile(filepath.Join(e.fakes, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", e.fakes+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WF_TEST_FAKE_DIR", e.fakes)
	// The coordinator's own identity, also in the process environment the
	// spawn verb hands on, so the scrub has something to remove.
	switch coordinator {
	case "claude":
		e.coord = map[string]string{"CLAUDECODE": "1", "CLAUDE_CODE_SESSION_ID": "coord-c", "CLAUDE_CODE_MESSAGING_TOKEN": "secret", "CLAUDE_CONFIG_DIR": filepath.Join(root, "claude"), "HOME": root}
	case "codex":
		e.coord = map[string]string{"CODEX_THREAD_ID": "coord-x", "CODEX_SESSION_ID": "coord-x", "CODEX_HOME": filepath.Join(root, "codex"), "HOME": root}
	}
	for k, v := range e.coord {
		t.Setenv(k, v)
	}
	return e
}

func (e *headlessE2E) call(args ...string) (int, string, string) {
	e.t.Helper()
	var out, errb bytes.Buffer
	code := wf.CLIWithEnv(e.cfg, append(args, "--state-dir", e.state), &out, &errb, func(k string) string { return e.coord[k] })
	return code, out.String(), errb.String()
}

// mustRaw runs the CLI with args exactly as given, adding no --state-dir.
func (e *headlessE2E) mustRaw(args ...string) string {
	e.t.Helper()
	var out, errb bytes.Buffer
	if code := wf.CLIWithEnv(e.cfg, args, &out, &errb, func(k string) string { return e.coord[k] }); code != 0 {
		e.t.Fatalf("%v exited %d:\n%s%s", args, code, out.String(), errb.String())
	}
	return out.String()
}

// setupCodexRule writes the Codex rule into the coordinator's Codex home
// with the product's own setup-codex-rules --write.
func (e *headlessE2E) setupCodexRule() {
	e.t.Helper()
	if out := e.mustRaw("setup-codex-rules", "--write"); !strings.Contains(out, "wrote the rule to "+filepath.Join(e.coord["CODEX_HOME"], "rules", "super-workflow.rules")) {
		e.t.Fatalf("setup-codex-rules: %s", out)
	}
}

func (e *headlessE2E) must(args ...string) string {
	e.t.Helper()
	code, out, errs := e.call(args...)
	if code != 0 {
		e.t.Fatalf("%v exited %d:\n%s%s", args, code, out, errs)
	}
	return out
}

func (e *headlessE2E) journal() string {
	e.t.Helper()
	return e.must("journal", "r1")
}

// waitJournal polls the journal until it holds want or the deadline passes.
func (e *headlessE2E) waitJournal(want string) string {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		j := e.journal()
		if strings.Contains(j, want) || time.Now().After(deadline) {
			return j
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// handedModels are the codex models the run's hand-outs spawned with, in
// order, space-separated.
func (e *headlessE2E) handedModels() string {
	e.t.Helper()
	var out []string
	for _, line := range strings.Split(e.journal(), "\n") {
		var r struct {
			KindName string
			Data     struct {
				Spawn *struct{ Model, Harness string }
			}
		}
		if json.Unmarshal([]byte(line), &r) == nil && r.KindName == "handed_out" && r.Data.Spawn != nil && r.Data.Spawn.Harness == "codex" {
			out = append(out, r.Data.Spawn.Model)
		}
	}
	return strings.Join(out, " ")
}

// fake is what the fake CLI named name recorded as a headless child.
func (e *headlessE2E) fake(name string) (argv, env []string) {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.fakes, name+".json"))
	if err != nil {
		e.t.Fatalf("the fake %s was never started as a child: %v", name, err)
	}
	var rec struct{ Argv, Env []string }
	if err := json.Unmarshal(b, &rec); err != nil {
		e.t.Fatal(err)
	}
	return rec.Argv, rec.Env
}

// fakeCwd is the directory the fake CLI named name started in as a child.
func (e *headlessE2E) fakeCwd(name string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.fakes, name+".json"))
	if err != nil {
		e.t.Fatalf("the fake %s was never started as a child: %v", name, err)
	}
	var rec struct{ Cwd string }
	if err := json.Unmarshal(b, &rec); err != nil {
		e.t.Fatal(err)
	}
	return rec.Cwd
}

// headlessSpawnLine is the spawn offer: one bare command, with no
// `cd <ws> &&` before it.
var headlessSpawnLine = regexp.MustCompile(`(?m)^(\S+ spawn r1 --claim ([0-9a-f]+) --state-dir \S+)$`)

// offer runs next and returns the spawn command's claim.
func (e *headlessE2E) offer(child string) (string, string) {
	e.t.Helper()
	out := e.must("next", "r1", "--timeout", "2s")
	if !strings.Contains(out, "start a "+child+" child for clAsk#1 by running this command") {
		e.t.Fatalf("next did not offer a %s child:\n%s", child, out)
	}
	if strings.Contains(out, "Agent(") || strings.Contains(out, "spawn_agent(") {
		e.t.Fatalf("a cross-harness unit was offered as the coordinator's own subagent:\n%s", out)
	}
	m := headlessSpawnLine.FindStringSubmatch(out)
	if m == nil {
		e.t.Fatalf("no spawn command alone on its line:\n%s", out)
	}
	return m[2], m[1]
}

// killStarted kills the process group of every headless child a journal
// recorded, so no fake outlives its test.
func killStarted(journal string) {
	for _, m := range regexp.MustCompile(`"Pid":(\d+)`).FindAllStringSubmatch(journal, -1) {
		var pid int
		fmt.Sscan(m[1], &pid)
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}
}

func hasEnv(env []string, kv string) bool { return slices.Contains(env, kv) }

func envNamed(env []string, name string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
}

// The primitive, Claude to Codex: a unit named for codex at the top tier
// runs as a headless codex child at codex's top model, with codex's native
// protections, no Claude identity, and the coordinator as its parent; it
// is no caller mismatch, and the run ends.
func TestHeadlessPrimitiveClaudeToCodex(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
	claim, _ := e.offer("codex")
	out := e.must("spawn", "r1", "--claim", claim)
	if !strings.Contains(out, "started clAsk#1 on codex: pid ") {
		t.Fatalf("spawn: %s", out)
	}
	j := e.waitJournal(`"run_ended"`)
	if !strings.Contains(j, `"Outcome":"success"`) {
		t.Fatalf("the run did not end in success:\n%s", j)
	}
	argv, env := e.fake("codex")
	got := strings.Join(argv, " ")
	for _, want := range []string{"exec", "-s danger-full-access", `approval_policy="never"`, "-C " + e.state, "-m gpt-6.2-astra", "model_reasoning_effort=xhigh", "--json -"} {
		if !strings.Contains(got, want) {
			t.Errorf("codex argv lacks %q: %s", want, got)
		}
	}
	if !hasEnv(env, "SUPER_WF_PARENT=claude:coord-c") || !hasEnv(env, "SUPER_WF_CLAIM="+claim) {
		t.Errorf("the child lacks its parent and claim entries")
	}
	for _, gone := range []string{"CLAUDECODE", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_MESSAGING_TOKEN"} {
		if envNamed(env, gone) {
			t.Errorf("the codex child inherited the coordinator's %s", gone)
		}
	}
	if !hasEnv(env, "CLAUDE_CONFIG_DIR="+e.coord["CLAUDE_CONFIG_DIR"]) {
		t.Errorf("the scrub removed a login home it must keep")
	}
	for _, want := range []string{`"headless_started"`, `"harness_checked"`, `"Available":true`, `"Version":"codex 9.9.9 (fake)"`, `"Harness":"codex"`} {
		if !strings.Contains(j, want) {
			t.Errorf("journal lacks %s", want)
		}
	}
	if strings.Contains(j, "child caller mismatch") {
		t.Errorf("a correct headless child was noted as a caller mismatch:\n%s", j)
	}
}

// A state the definition declares writable starts its child with the
// harness's writable launch: the workspace is the child's writable root,
// and the state dir stays writable beside it. Every other state keeps the
// read-mostly launch (the two primitives above).
func TestHeadlessWritableStateStartsAWritableChild(t *testing.T) {
	t.Run("codex", func(t *testing.T) {
		e := newHeadlessE2E(t, "claude")
		e.must("run", "family-codex-writable", "--run-id", "r1", "--workspace", e.ws)
		claim, _ := e.offer("codex")
		e.must("spawn", "r1", "--claim", claim)
		if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
			t.Fatalf("the run did not end in success:\n%s", j)
		}
		argv, _ := e.fake("codex")
		if got := strings.Join(argv, " "); !strings.Contains(got, "-s danger-full-access") || !strings.Contains(got, "-C "+e.ws+" --add-dir "+e.state) {
			t.Errorf("the codex child's launch is not rooted at the workspace with the state dir added: %s", got)
		}
	})
	t.Run("claude", func(t *testing.T) {
		e := newHeadlessE2E(t, "codex")
		e.setupCodexRule()
		e.must("run", "family-claude-writable", "--run-id", "r1", "--workspace", e.ws)
		claim, _ := e.offer("claude")
		e.must("spawn", "r1", "--claim", claim)
		if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
			t.Fatalf("the run did not end in success:\n%s", j)
		}
		argv, _ := e.fake("claude")
		got := strings.Join(argv, " ")
		if !strings.Contains(got, "--dangerously-skip-permissions") || strings.Contains(got, "dontAsk") {
			t.Errorf("the claude child is not in the default unsandboxed permission mode: %s", got)
		}
		for _, want := range []string{"Write(/" + e.ws + "/**)", "Edit(/" + e.ws + "/**)"} {
			if !strings.Contains(got, want) {
				t.Errorf("the writable claude child's --allowedTools lacks %q: %s", want, got)
			}
		}
	})
}

// run --subscription-only: the variables that switch a child's CLI to a
// metered API account are scrubbed from the child, every harness's, not its
// own alone; without the flag they are handed on as before.
func TestHeadlessSubscriptionOnlyScrubsBillingOverrides(t *testing.T) {
	billing := []string{"OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}
	for _, only := range []bool{true, false} {
		t.Run(fmt.Sprintf("subscription-only %v", only), func(t *testing.T) {
			e := newHeadlessE2E(t, "codex")
			e.setupCodexRule()
			for _, k := range billing {
				t.Setenv(k, "metered")
			}
			args := []string{"run", "family-claude", "--run-id", "r1", "--workspace", e.ws}
			if only {
				args = append(args, "--subscription-only")
			}
			e.must(args...)
			claim, _ := e.offer("claude")
			e.must("spawn", "r1", "--claim", claim)
			if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
				t.Fatalf("the run did not end in success:\n%s", j)
			}
			_, env := e.fake("claude")
			for _, k := range billing {
				if envNamed(env, k) == only {
					t.Errorf("%s in the child's environment: %v, with --subscription-only %v", k, !only, only)
				}
			}
			if !hasEnv(env, "CODEX_HOME="+e.coord["CODEX_HOME"]) {
				t.Errorf("the scrub removed a login home it must keep")
			}
		})
	}
}

// subscriptionOnlyRefusal starts a run of def under --subscription-only
// (plus more) for a coordinator and returns its journal after one next,
// which must offer no spawn.
func subscriptionOnlyRefusal(t *testing.T, coordinator, def string, more ...string) string {
	t.Helper()
	e := newHeadlessE2E(t, coordinator)
	if coordinator == "codex" {
		e.setupCodexRule()
	}
	e.must(append([]string{"run", def, "--run-id", "r1", "--workspace", e.ws, "--subscription-only"}, more...)...)
	if out := e.must("next", "r1", "--timeout", "2s"); strings.Contains(out, "spawn r1") {
		t.Fatalf("a %s unit was offered under --subscription-only:\n%s", def, out)
	}
	j := e.journal()
	if !strings.Contains(j, `"Available":false`) || !strings.Contains(j, `"ClassName":"unavailable"`) {
		t.Errorf("the child harness was not recorded unavailable:\n%s", j)
	}
	return j
}

// run --subscription-only fails closed. The preflight, which runs only the
// fake CLIs' login commands (nothing reaches a network), refuses: a claude
// login its status reports as another kind; a codex login, whose status
// proves no kind; and a launch of the user's own, whose login nothing here
// can check. Without the flag each of the three is offered as before.
func TestHeadlessSubscriptionOnlyFailsClosed(t *testing.T) {
	t.Run("claude on another login", func(t *testing.T) {
		t.Setenv("WF_TEST_FAKE_LOGIN", "api-key")
		j := subscriptionOnlyRefusal(t, "codex", "family-claude")
		for _, want := range []string{"claude is logged in, but not with a subscription", "with --subscription-only=false"} {
			if !strings.Contains(j, want) {
				t.Errorf("journal lacks %q:\n%s", want, j)
			}
		}
		e := newHeadlessE2E(t, "codex")
		e.setupCodexRule()
		e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws)
		e.offer("claude")
	})
	t.Run("codex on another login", func(t *testing.T) {
		t.Setenv("WF_TEST_FAKE_LOGIN", "api-key")
		j := subscriptionOnlyRefusal(t, "claude", "family-codex")
		for _, want := range []string{"codex is logged in, but not with a subscription", "with --subscription-only=false"} {
			if !strings.Contains(j, want) {
				t.Errorf("journal lacks %q:\n%s", want, j)
			}
		}
		e := newHeadlessE2E(t, "claude")
		e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
		e.offer("codex")
	})
	t.Run("codex on ChatGPT subscription passes", func(t *testing.T) {
		e := newHeadlessE2E(t, "claude")
		e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws, "--subscription-only")
		claim, _ := e.offer("codex")
		e.must("spawn", "r1", "--claim", claim)
		if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
			t.Fatalf("the run did not end in success:\n%s", j)
		}
	})
	t.Run("custom launch", func(t *testing.T) {
		custom := `claude=["claude","-p"]`
		j := subscriptionOnlyRefusal(t, "codex", "family-claude", "--headless-cmd", custom)
		if !strings.Contains(j, "a launch of your own (--headless-cmd), whose login nothing here can check") {
			t.Errorf("journal does not refuse the custom launch:\n%s", j)
		}
		e := newHeadlessE2E(t, "codex")
		e.setupCodexRule()
		e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws, "--headless-cmd", custom)
		e.offer("claude")
	})
}

// The login context changes after the preflight: the hand-out saw a
// subscription login and offered the unit, and by the spawn the child's
// CLI reports another kind. The spawn proves the login again, as the child
// would run it, and refuses before it claims or starts anything.
func TestHeadlessSubscriptionOnlySpawnRechecksTheLogin(t *testing.T) {
	e := newHeadlessE2E(t, "codex")
	e.setupCodexRule()
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws, "--subscription-only")
	claim, _ := e.offer("claude")
	t.Setenv("WF_TEST_FAKE_LOGIN", "api-key")
	code, _, errs := e.call("spawn", "r1", "--claim", claim, "--single-shot")
	if code == 0 || !strings.Contains(errs, "does not report a subscription login") {
		t.Fatalf("the spawn was not refused (%d): %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(e.fakes, "claude.json")); err == nil {
		t.Error("a child was started on a login that is not a subscription")
	}
	if j := e.journal(); strings.Contains(j, `"headless_started"`) || strings.Contains(j, `"attempt_started"`) {
		t.Errorf("the refused spawn claimed or recorded a launch:\n%s", j)
	}
	// The login is a subscription again: the same command starts the child.
	t.Setenv("WF_TEST_FAKE_LOGIN", "")
	t.Setenv("WF_TEST_FAKE_MODE", "single")
	e.must("spawn", "r1", "--claim", claim, "--single-shot")
	if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
		t.Fatalf("the run did not end in success:\n%s", j)
	}
}

// The proof is made where the child starts, not where the engine was
// called: a CLI's settings can be scoped to a directory. Here the login is
// a subscription in the caller's directory, which the preflight sees, and
// another kind in the run's workspace, where the child would start. The
// spawn refuses.
func TestHeadlessSubscriptionOnlyProvesTheLoginInTheLaunchDirectory(t *testing.T) {
	e := newHeadlessE2E(t, "codex")
	e.setupCodexRule()
	ws, err := filepath.EvalSymlinks(e.ws)
	if err != nil {
		t.Fatal(err)
	}
	e.ws = ws
	t.Setenv("WF_TEST_FAKE_LOGIN_DIR", e.ws)
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws, "--subscription-only")
	claim, _ := e.offer("claude") // the caller's directory: a subscription
	code, _, errs := e.call("spawn", "r1", "--claim", claim)
	if code == 0 || !strings.Contains(errs, "in "+e.ws+") does not report a subscription login") {
		t.Fatalf("the spawn was not refused for the login of its launch directory (%d): %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(e.fakes, "claude.json")); err == nil {
		t.Error("a child was started in a directory whose login is not a subscription")
	}
	if j := e.journal(); strings.Contains(j, `"headless_started"`) || strings.Contains(j, `"attempt_started"`) {
		t.Errorf("the refused spawn claimed or recorded a launch:\n%s", j)
	}
}

// The primitive, Codex to Claude: the same through a codex coordinator,
// whose launch needs the Codex rule (the fake execpolicy allows it here).
func TestHeadlessPrimitiveCodexToClaude(t *testing.T) {
	e := newHeadlessE2E(t, "codex")
	e.setupCodexRule()
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws)
	claim, line := e.offer("claude")
	// The preflight asked Codex about the command exactly as next printed
	// it, with a stand-in claim: a form the rule does not match would have
	// failed it.
	var checked []string
	if b, err := os.ReadFile(filepath.Join(e.fakes, "execpolicy.json")); err != nil || json.Unmarshal(b, &checked) != nil {
		t.Fatalf("the preflight never ran codex execpolicy check: %v", err)
	}
	if want := strings.Fields(strings.Replace(line, claim, strings.Repeat("0", 16), 1)); !slices.Equal(checked, want) {
		t.Errorf("the preflight checked %q, not the printed command %q", checked, want)
	}
	// Run as printed from another directory: the child still starts in the
	// run's recorded workspace.
	words := strings.Fields(line)
	t.Chdir(t.TempDir())
	e.mustRaw(words[1:]...)
	j := e.waitJournal(`"run_ended"`)
	if !strings.Contains(j, `"Outcome":"success"`) {
		t.Fatalf("the run did not end in success:\n%s", j)
	}
	argv, env := e.fake("claude")
	if cwd := e.fakeCwd("claude"); cwd != e.ws {
		t.Errorf("the child started in %s, not the run's workspace %s", cwd, e.ws)
	}
	got := strings.Join(argv, " ")
	// The child may run the workflow binary: the rule names the binary the
	// engine runs as (EngineOptions.Binary), never one read off the brief.
	if self, err := os.Executable(); err != nil || !slices.Contains(argv, "Bash("+self+" *)") {
		t.Errorf("claude argv does not allow the workflow binary %s (%v): %s", self, err, got)
	}
	for _, want := range []string{"-p", "--model fable", "--effort high", "--session-id ", "--dangerously-skip-permissions", "--add-dir " + e.state, "Write(/" + e.state + "/**)"} {
		if !strings.Contains(got, want) {
			t.Errorf("claude argv lacks %q: %s", want, got)
		}
	}
	if !hasEnv(env, "SUPER_WF_PARENT=codex:coord-x") {
		t.Errorf("the child lacks its parent entry")
	}
	for _, gone := range []string{"CODEX_THREAD_ID", "CODEX_SESSION_ID"} {
		if envNamed(env, gone) {
			t.Errorf("the claude child inherited the coordinator's %s", gone)
		}
	}
	if strings.Contains(j, "child caller mismatch") {
		t.Errorf("a correct headless child was noted as a caller mismatch:\n%s", j)
	}
}

// Single-shot delivery: the spawn claims the unit and gives the child its
// whole prompt on stdin, so the child fetches nothing and the run ends.
func TestHeadlessSingleShot(t *testing.T) {
	for name, paged := range map[string]bool{"unpaged": false, "paged": true} {
		t.Run(name, func(t *testing.T) {
			e := newHeadlessE2E(t, "codex")
			e.setupCodexRule()
			t.Setenv("WF_TEST_FAKE_MODE", "single")
			e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws, fmt.Sprintf("--paged-prompts=%v", paged))
			claim, _ := e.offer("claude")
			out := e.must("spawn", "r1", "--claim", claim, "--single-shot")
			if !strings.Contains(out, "started clAsk#1 on claude: pid ") {
				t.Fatalf("spawn: %s", out)
			}
			j := e.waitJournal(`"run_ended"`)
			if !strings.Contains(j, `"Outcome":"success"`) {
				t.Fatalf("the run did not end in success:\n%s", j)
			}
			stdin, err := os.ReadFile(filepath.Join(e.fakes, "claude.stdin"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(stdin), "Say hello.") || strings.Contains(string(stdin), "You are a child agent for one unit of work. Run the command above") {
				t.Errorf("the child's stdin is not its whole prompt:\n%s", stdin)
			}
			if n := strings.Count(j, `"prompt_fetched"`); n != 1 {
				t.Errorf("want the spawn's one prompt_fetched, got %d:\n%s", n, j)
			}
			argv, _ := e.fake("claude")
			if got := strings.Join(argv, " "); !strings.Contains(got, "--output-format stream-json --verbose") {
				t.Errorf("claude argv does not stream its events: %s", got)
			}
			session := argv[slices.Index(argv, "--session-id")+1]
			if !strings.Contains(j, `"Harness":"claude","Session":"coord-x","Agent":"`+session+`"},"KindName":"attempt_started"`) {
				t.Errorf("the spawn did not claim the unit for its child (session %s):\n%s", session, j)
			}
			if strings.Contains(j, "child caller mismatch") {
				t.Errorf("the child was noted as a caller mismatch:\n%s", j)
			}
		})
	}
}

// A single-shot spawn whose child cannot start has claimed the unit: the
// attempt is offered for recovery, not left claimed with no child.
func TestHeadlessSingleShotStartFailure(t *testing.T) {
	e := newHeadlessE2E(t, "codex")
	e.setupCodexRule()
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws)
	claim, _ := e.offer("claude")
	// The CLI is gone by the spawn, and no other claude on PATH stands in.
	if err := os.Remove(filepath.Join(e.fakes, "claude")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", e.fakes)
	if code, out, _ := e.call("spawn", "r1", "--claim", claim, "--single-shot"); code == 0 {
		t.Fatalf("spawn of a missing CLI succeeded: %s", out)
	}
	if j := e.journal(); !strings.Contains(j, "its headless child could not be started") {
		t.Errorf("the claimed unit was not offered for recovery:\n%s", j)
	}
}

// No silent fallback: the target harness is not logged in, so the unit is
// never offered to the coordinator's own harness; its attempt fails with
// class Unavailable naming the fix (and backs off, as that class does).
func TestHeadlessUnavailableNeverFallsBack(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	t.Setenv("WF_TEST_FAKE_LOGIN", "no")
	e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
	out := e.must("next", "r1", "--timeout", "2s")
	if strings.Contains(out, "Agent(") || strings.Contains(out, "spawn r1") {
		t.Fatalf("an unavailable codex unit was offered:\n%s", out)
	}
	j := e.journal()
	for _, want := range []string{`"Available":false`, "codex is not logged in", `"ClassName":"unavailable"`, "harness codex is unavailable", "fix: log in to codex"} {
		if !strings.Contains(j, want) {
			t.Errorf("journal lacks %s:\n%s", want, j)
		}
	}
}

// A Codex coordinator without the rule: the codex execpolicy check says no,
// so the claude target is unavailable, with the setup command as its fix.
func TestHeadlessCodexCoordinatorNeedsTheRule(t *testing.T) {
	e := newHeadlessE2E(t, "codex")
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws)
	e.must("next", "r1", "--timeout", "2s")
	j := e.journal()
	for _, want := range []string{`"Available":false`, "no Codex rule lets the spawn verb run outside", "setup-codex-rules"} {
		if !strings.Contains(j, want) {
			t.Errorf("journal lacks %q", want)
		}
	}
}

// A headless child that exits after claiming, with no done: the recovery
// offer comes at once, quotes its stderr, and offers headless in-place
// session resume when the CLI supports it (falling back to restart/give-up
// only when the CLI lacks resume support).
func TestHeadlessChildExitWithoutDoneOffersRecovery(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	t.Setenv("WF_TEST_FAKE_MODE", "exit")
	e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
	claim, _ := e.offer("codex")
	e.must("spawn", "r1", "--claim", claim)
	deadline := time.Now().Add(60 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		out = e.must("next", "r1", "--timeout", "1s")
		if strings.Contains(out, "exited with no done or failed") {
			break
		}
	}
	if !strings.Contains(out, "the headless codex child of clAsk#1") || !strings.Contains(out, "fake: leaving without done") {
		t.Fatalf("no recovery offer quoting the child's stderr:\n%s", out)
	}
	if !strings.Contains(out, "To resume this headless session in place (session thread-") || strings.Contains(out, "make this harness call first") {
		t.Errorf("want headless in-place resume instruction with no native harness call:\n%s", out)
	}
	j := e.journal()
	if !strings.Contains(j, `"recovery_offered"`) || !strings.Contains(j, `"Resume":"resume headless codex session thread-`) || !strings.Contains(j, `"ResumeSession":"thread-`) {
		t.Errorf("want a recovery offer with headless resume session:\n%s", j)
	}

	// When the installed CLI lacks `codex exec resume`, the offer omits Resume cleanly.
	eNo := newHeadlessE2E(t, "claude")
	t.Setenv("WF_TEST_FAKE_NO_RESUME", "1")
	eNo.must("run", "family-codex", "--run-id", "r1", "--workspace", eNo.ws)
	claimNo, _ := eNo.offer("codex")
	eNo.must("spawn", "r1", "--claim", claimNo)
	var outNo string
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); {
		outNo = eNo.must("next", "r1", "--timeout", "1s")
		if strings.Contains(outNo, "exited with no done or failed") {
			break
		}
	}
	if strings.Contains(outNo, "To resume") || strings.Contains(eNo.journal(), `"Resume":"`) {
		t.Errorf("unsupported CLI offered resume:\nout=%s\njournal=%s", outNo, eNo.journal())
	}
}

// A headless child's recovery offer carries what the child's own CLI said
// on its event stream: how the turn ended, when a refusing limit resets,
// and where the child stopped, with the stream's path to read more and the
// in-place headless resume command (never the coordinator harness's native
// subagent resume note).
func TestHeadlessRecoveryOfferCarriesTheChildsReportedEnd(t *testing.T) {
	e := newHeadlessE2E(t, "codex")
	e.setupCodexRule()
	t.Setenv("WF_TEST_FAKE_MODE", "exit")
	t.Setenv("WF_TEST_FAKE_STREAM", strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"make"}},{"type":"text","text":"Building."}]}}`,
		`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796731200}}`,
		`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error"}`,
	}, "\n")+"\n")
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws)
	claim, _ := e.offer("claude")
	e.must("spawn", "r1", "--claim", claim)
	deadline := time.Now().Add(60 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		out = e.must("next", "r1", "--timeout", "1s")
		if strings.Contains(out, "exited with no done or failed") {
			break
		}
	}
	for _, want := range []string{"Its output stream: ", ".stdout.", "Its CLI reported that its account's usage limit refused the turn (success api_error); the limit resets at 2026-12-08T12:00:00Z. A restart before the limit resets ends the same way.",
		`Its last tool call: Bash {"command":"make"}`, "Its last message: Building.", "resume when the child was close to done", "To resume this headless session in place (session "} {
		if !strings.Contains(out, want) {
			t.Errorf("the recovery instruction lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"make this harness call first", "collaboration.followup_task"} {
		if strings.Contains(out, bad) {
			t.Errorf("headless child recovery instruction leaked native resume prose %q:\n%s", bad, out)
		}
	}
	j := e.journal()
	for _, want := range []string{`"Ended":"limit"`, `"EndDetail":"success api_error"`, `"LimitResets":"2026-12-08T12:00:00Z"`, `"Stream":"`, `"ResumeSession":"`} {
		if !strings.Contains(j, want) {
			t.Errorf("the journal lacks %s", want)
		}
	}
}

// spawn refuses a second start while the child runs, a caller that is
// itself a headless child, and a unit of the coordinator's own harness.
func TestSpawnRefusals(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	t.Setenv("WF_TEST_FAKE_MODE", "hang")
	e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
	claim, _ := e.offer("codex")
	e.must("spawn", "r1", "--claim", claim)
	t.Cleanup(func() { killStarted(e.journal()) })
	if code, _, errs := e.call("spawn", "r1", "--claim", claim); code == 0 || !strings.Contains(errs, "already running") {
		t.Errorf("a second spawn was not refused (%d): %s", code, errs)
	}
	e.coord["SUPER_WF_PARENT"] = "claude:elsewhere"
	if code, _, errs := e.call("spawn", "r1", "--claim", claim); code == 0 || !strings.Contains(errs, "child") {
		t.Errorf("a headless child's spawn was not refused (%d): %s", code, errs)
	}
	delete(e.coord, "SUPER_WF_PARENT")
	// Losing the unit kills its child.
	e.must("stop", "r1", "--reason", "test over")
}

// status shows a unit's child harness, its pid, and why a child that never
// fetched its prompt did not start; and each child harness's preflight.
func TestHeadlessStatusShowsChildHarness(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	t.Setenv("WF_TEST_FAKE_MODE", "exit-before")
	e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
	claim, _ := e.offer("codex")
	e.must("spawn", "r1", "--claim", claim)
	deadline := time.Now().Add(30 * time.Second)
	var st string
	for time.Now().Before(deadline) {
		st = e.must("status", "r1", "--full")
		if strings.Contains(st, "did not start: ") {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, want := range []string{"on codex (pid ", "did not start: fake: leaving before the prompt", "children on codex: available (codex 9.9.9 (fake))"} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	var rs wf.RunStatus
	if err := json.Unmarshal([]byte(e.must("status", "r1", "--json")), &rs); err != nil {
		t.Fatal(err)
	}
	if len(rs.Children) != 1 || rs.Children[0].Harness != "codex" || len(rs.Units) == 0 || rs.Units[0].Harness != "codex" || rs.Units[0].Pid == 0 {
		t.Errorf("status --json: children %+v, units %+v", rs.Children, rs.Units)
	}
}

// The child harness's tier table is journaled with each segment and holds
// across a stop and an operator's resume: a resume's --model-map key
// qualified with the child harness changes it, and a resume without one
// carries it on.
func TestChildTablesSurviveResume(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws, "--model-map", "codex.top=gpt-x,codex.top.effort=high")
	e.must("next", "r1", "--timeout", "1s")
	operator := func(args ...string) {
		t.Helper()
		var out, errb bytes.Buffer
		if code := wf.CLIWithEnv(e.cfg, append(args, "--state-dir", e.state), &out, &errb, func(string) string { return "" }); code != 0 {
			t.Fatalf("%v exited %d: %s%s", args, code, out.String(), errb.String())
		}
	}
	tables := func() []string {
		var out []string
		for _, line := range strings.Split(e.journal(), "\n") {
			var r struct {
				KindName string
				Data     struct {
					Models *struct {
						Children map[string]struct{ Models, Efforts map[string]string }
					}
				}
			}
			if json.Unmarshal([]byte(line), &r) == nil && r.KindName == "coordinator" && r.Data.Models != nil {
				c := r.Data.Models.Children["codex"]
				out = append(out, c.Models["top"]+"/"+c.Efforts["top"])
			}
		}
		return out
	}
	operator("stop", "r1", "--reason", "switch models")
	operator("resume", "r1", "--operator", "op", "--reason", "new model", "--model-map", "codex.top=gpt-y")
	e.must("next", "r1", "--timeout", "1s")
	operator("stop", "r1", "--reason", "again")
	operator("resume", "r1", "--operator", "op", "--reason", "carry")
	e.must("next", "r1", "--timeout", "1s")
	if got := strings.Join(tables(), " "); got != "gpt-x/high gpt-y/xhigh gpt-y/xhigh" {
		t.Errorf("child tables per segment: %s, want gpt-x/high gpt-y/xhigh gpt-y/xhigh", got)
	}
	if got := e.handedModels(); !strings.HasPrefix(got, "gpt-x") || !strings.HasSuffix(got, "gpt-y") {
		t.Errorf("hand-outs spawned with %s: want gpt-x first, gpt-y after the resume", got)
	}
}

// FamilyOther is a convenience on the primitive: claude's other family is
// codex by default, run --family changes it, and a coordinator with no other
// family fails the unit as unavailable rather than running it at home.
func TestFamilyOtherResolves(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	e.must("run", "family-other", "--run-id", "r1", "--workspace", e.ws)
	_, out := e.offer("codex")
	if !strings.Contains(out, "spawn r1") {
		t.Fatalf("no spawn offer:\n%s", out)
	}
	if got := e.handedModels(); got != "gpt-6.2-astra" {
		t.Errorf("the other family's strong tier spawned with %q, want codex's gpt-6.2-astra", got)
	}
	e2 := newHeadlessE2E(t, "claude")
	e2.must("run", "family-other", "--run-id", "r1", "--workspace", e2.ws, "--family", "claude=claude")
	out = e2.must("next", "r1", "--timeout", "1s")
	if strings.Contains(out, "Agent(") || strings.Contains(out, "spawn r1") {
		t.Fatalf("a unit with no other family was offered:\n%s", out)
	}
	if j := e2.journal(); !strings.Contains(j, "coordinator harness claude has none") || !strings.Contains(j, `"ClassName":"unavailable"`) {
		t.Errorf("want an unavailable failure naming the missing family:\n%s", j)
	}
}

// setup-codex-rules prints the one rule for the spawn verb's command, and
// with --write appends it to the Codex home's rules file once.
func TestSetupCodexRules(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"CODEX_HOME": home, "HOME": t.TempDir()}
	run := func(args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		if code := wf.CLIWithEnv(familyConfig(), args, &out, &errb, func(k string) string { return env[k] }); code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, errb.String())
		}
		return out.String()
	}
	bin, _ := os.Executable()
	rule := fmt.Sprintf(`prefix_rule(pattern = [%q,"spawn"], decision = "allow"`, bin)
	file := filepath.Join(home, "rules", "super-workflow.rules")
	if out := run("setup-codex-rules"); !strings.Contains(out, rule) || !strings.Contains(out, file) {
		t.Errorf("print: %s", out)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("printing wrote the file")
	}
	run("setup-codex-rules", "--write")
	run("setup-codex-rules", "--write")
	b, err := os.ReadFile(file)
	if err != nil || strings.Count(string(b), rule) != 1 {
		t.Errorf("the rules file holds the rule %d times:\n%s", strings.Count(string(b), rule), b)
	}
}

// Lint: a named family must be a canonical harness with a headless launch.
func TestFamilyLint(t *testing.T) {
	for _, c := range []struct {
		f    wf.Family
		want string
	}{
		{wf.FamilyNamed("pi"), "has no headless launch"},
		{wf.Family("Codex"), "not a canonical harness name"},
		{wf.Family(""), "empty family hint"},
	} {
		d := clFamilyDef("lint", c.f, wf.TierTop)
		var got []string
		for _, p := range d.Lint() {
			got = append(got, p.String())
		}
		if !strings.Contains(strings.Join(got, "\n"), c.want) {
			t.Errorf("%q: lint %v, want %q", c.f, got, c.want)
		}
	}
	if ps := clFamilyDef("ok", wf.FamilyNamed("Claude-Code"), wf.TierTop).Lint(); len(ps) != 0 {
		t.Errorf("an alias names its canonical harness: %v", ps)
	}
	if ps := clFamilyDef("ok-agy", wf.FamilyNamed("agy"), wf.TierTop).Lint(); len(ps) != 0 {
		t.Errorf("FamilyNamed(agy) should pass Lint: %v", ps)
	}
}

// A family naming the coordinator's own harness is an ordinary subagent at
// that harness's model for the tier.
func TestFamilyNamingTheCoordinatorKeepsItsTier(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws)
	out := e.must("next", "r1", "--timeout", "1s")
	if !strings.Contains(out, "Agent(") || !strings.Contains(out, `model="fable"`) || strings.Contains(out, "spawn r1") {
		t.Fatalf("want an ordinary subagent on fable:\n%s", out)
	}
}

// fakeProc is a HeadlessProcess whose child runs until the test says it
// exited, and which records stop requests.
type fakeProc struct {
	live    bool
	kills   int
	sandbox string // Sandboxed's answer: pid 1's name inside a per-command sandbox
}

func (p *fakeProc) Start(_, _ []string, _, _, _, _, _ string) (int, uint64, error) {
	p.live = true
	return 4242, 1, nil
}
func (p *fakeProc) State(wf.HeadlessStartedData) wf.HeadlessState {
	if p.live {
		return wf.HeadlessRunning
	}
	return wf.HeadlessExited
}
func (p *fakeProc) Stop(wf.HeadlessStartedData) error {
	p.kills++
	return nil
}
func (p *fakeProc) Sandboxed() string { return p.sandbox }

// A spawn that finds itself inside Codex's sandbox: when the segment's
// preflight found a rule for the printed command, the refusal says the
// command was most likely run chained or altered, not to install the rule
// again; with no rule checked (no preflight) it says to install it.
func TestHeadlessSpawnSandboxedRefusal(t *testing.T) {
	for _, tc := range []struct {
		ruled      bool
		want, lack string
	}{
		{false, "install the Codex rule", "chained"},
		{true, "most likely run chained or altered", "install the Codex rule"},
	} {
		p := &fakeProc{sandbox: "codex"}
		d := clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop)
		opts := wf.EngineOptions{Defs: []*wf.Def{d}, RunID: "r1", StateRoot: t.TempDir(), HeadlessProcess: p, Harness: "codex"}
		if tc.ruled {
			opts.HeadlessCheck = func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			}
		}
		e := wf.NewEngine(wf.MemJournal(), wf.NewAdapters(), opts).(*wf.Engine)
		id, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "s1"}
		ins, err := e.HandOutAs(id, 1, co)
		if err != nil || len(ins) != 1 || ins[0].Spawn == "" {
			t.Fatalf("ruled=%v: hand-out: %v %+v", tc.ruled, err, ins)
		}
		claim := strings.Fields(ins[0].Spawn[strings.Index(ins[0].Spawn, "--claim ")+8:])[0]
		_, err = e.Spawn(id, claim, co, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.lack) {
			t.Errorf("ruled=%v: refusal %v, want %q and not %q", tc.ruled, err, tc.want, tc.lack)
		}
		if p.live {
			t.Errorf("ruled=%v: a sandboxed spawn started a child", tc.ruled)
		}
	}
}

// A headless child that is still starting is not passed over, however long
// the unstarted grace; one that runs past the fetch bound without fetching
// is stopped, and its unit is offered again once it is gone.
func TestHeadlessFetchBoundAndNoReofferWhileStarting(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	p := &fakeProc{}
	d := clFamilyDef("family-codex", wf.FamilyNamed("codex"), wf.TierTop)
	e := wf.NewEngine(wf.MemJournal(), wf.NewAdapters(), wf.EngineOptions{
		Defs: []*wf.Def{d}, RunID: "r1", Clock: func() time.Time { return now }, StateRoot: t.TempDir(),
		HeadlessProcess: p, Harness: "claude",
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, spawn string) wf.HarnessCheckedData {
			if !strings.Contains(spawn, " spawn ") || !strings.Contains(spawn, "--claim 0000000000000000") || strings.Contains(spawn, "&&") {
				t.Errorf("the preflight was not given the spawn command as next prints it: %q", spawn)
			}
			return wf.HarnessCheckedData{Available: true}
		},
	}).(*wf.Engine)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "s1"}
	ins, err := e.HandOutAs(id, 1, co)
	if err != nil || len(ins) != 1 || ins[0].Spawn == "" {
		t.Fatalf("hand-out: %v %+v", err, ins)
	}
	tok := ins[0].Spawn[strings.Index(ins[0].Spawn, "--claim ")+8:]
	tok = strings.Fields(tok)[0]
	if _, err := e.Spawn(id, tok, co, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(110 * time.Second)
	if again, _ := e.HandOutAs(id, 1, co); len(again) != 0 || p.kills != 0 {
		t.Fatalf("within the bound: offers %d, kills %d", len(again), p.kills)
	}
	now = now.Add(15 * time.Second) // past the fetch bound
	if _, err := e.HandOutAs(id, 1, co); err != nil {
		t.Fatal(err)
	}
	if p.kills == 0 {
		t.Fatal("a child past the fetch bound was not stopped")
	}
	now = now.Add(10 * time.Minute) // past the unstarted grace, still running
	if again, _ := e.HandOutAs(id, 1, co); len(again) != 0 {
		t.Fatalf("a unit was re-offered while its child still ran: %+v", again)
	}
	p.live = false
	again, err := e.HandOutAs(id, 1, co)
	if err != nil || len(again) != 1 || again[0].Spawn == "" || !again[0].NotStarted {
		t.Fatalf("once the child is gone, want the unit offered again as not started: %v %+v", err, again)
	}
}

func TestHeadlessAgyEndToEndAndControls(t *testing.T) {
	t.Run("family-home agy rejected at CLI and Engine.Run and never emits empty env key", func(t *testing.T) {
		e := newHeadlessE2E(t, "claude")
		code, _, er := e.call("run", "family-agy", "--run-id", "r-home", "--workspace", e.ws, "--family-home", "agy="+t.TempDir())
		if code == 0 || !strings.Contains(er, "--family-home is not supported") {
			t.Fatalf("want --family-home agy=... rejected, got code=%d stderr=%q", code, er)
		}

		d := clFamilyDef("agy-home-cfg", wf.FamilyNamed("agy"), wf.TierTop)
		eng := wf.NewEngine(wf.MemJournal(), wf.NewAdapters(), wf.EngineOptions{
			Defs:      []*wf.Def{d},
			RunID:     "r1",
			StateRoot: t.TempDir(),
			Harness:   "claude",
			Headless:  &wf.HeadlessConfig{Homes: map[string]string{"agy": t.TempDir()}},
		}).(*wf.Engine)
		if _, err := eng.Run(d, nil, nil); err == nil || !strings.Contains(err.Error(), "--family-home is not supported") {
			t.Fatalf("Engine.Run with HeadlessConfig.Homes[agy] = %v, want rejection", err)
		}
	})

	t.Run("model-map agy accepts canonical ids and rejects subagent aliases while interactive stays intact", func(t *testing.T) {
		e := newHeadlessE2E(t, "claude")
		code, _, er := e.call("run", "family-agy", "--run-id", "r-bad-alias", "--workspace", e.ws, "--model-map", "agy.top=flash_lite")
		if code == 0 || !strings.Contains(er, "bad --model-map") || !strings.Contains(er, "flash_lite") {
			t.Fatalf("want agy.top=flash_lite rejected, got code=%d stderr=%q", code, er)
		}

		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "coord-leak-id")
		t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "/leak/dir")
		t.Setenv("GEMINI_API_KEY", "metered-key")
		t.Setenv("GOOGLE_API_KEY", "metered-google-key")
		t.Setenv("AGY_ADC_AUTH", "1")
		// Reset CLAUDE markers to remain coordinator after setting ANTIGRAVITY_* (agy precedes claude in Detect).
		e2 := newHeadlessE2E(t, "claude")
		t.Setenv("GEMINI_API_KEY", "metered-key")
		t.Setenv("GOOGLE_API_KEY", "metered-google-key")
		t.Setenv("AGY_ADC_AUTH", "1")

		e2.must("run", "family-other", "--run-id", "r1", "--workspace", e2.ws,
			"--family", "claude=agy",
			"--model-map", "agy.strong=gemini-4-carbon-high,agy.strong.effort=high",
			"--subscription-only")
		claim, _ := e2.offer("agy")
		e2.must("spawn", "r1", "--claim", claim)
		if j := e2.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
			t.Fatalf("agy cross-harness run did not succeed:\n%s", j)
		}
		argv, env := e2.fake("agy")
		gotArgv := strings.Join(argv, " ")
		for _, want := range []string{"--no-server --new-project", "--model gemini-4-carbon-high --effort high", "--mode auto --dangerously-skip-permissions", "--output-format stream-json"} {
			if !strings.Contains(gotArgv, want) {
				t.Errorf("agy argv lacks %q:\n%s", want, gotArgv)
			}
		}
		if strings.Contains(gotArgv, "--sandbox") {
			t.Errorf("agy default argv unexpectedly includes --sandbox:\n%s", gotArgv)
		}
		for _, scrubbed := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_ADC_AUTH", "CLAUDECODE", "CLAUDE_CODE_SESSION_ID"} {
			if envNamed(env, scrubbed) {
				t.Errorf("agy child env leaked %s: %v", scrubbed, env)
			}
		}
		for _, kv := range env {
			if strings.HasPrefix(kv, "=") {
				t.Errorf("agy child env contains malformed empty-key entry %q", kv)
			}
		}
	})

	t.Run("version below 1.6.0 or unparseable is refused before login and launch", func(t *testing.T) {
		for _, badVer := range []string{"1.5.31", "unparseable-dev"} {
			e := newHeadlessE2E(t, "claude")
			t.Setenv("WF_TEST_FAKE_VERSION", badVer)
			e.must("run", "family-agy", "--run-id", "r1", "--workspace", e.ws)
			if out := e.must("next", "r1", "--timeout", "2s"); strings.Contains(out, "spawn r1") {
				t.Fatalf("agy %q should not be offered:\n%s", badVer, out)
			}
			if _, err := os.Stat(filepath.Join(e.fakes, "agy-login-checked")); err == nil {
				t.Errorf("agy %q ran login --status despite failing CheckVersion", badVer)
			}
			j := e.journal()
			if !strings.Contains(j, "agy 1.6.0 or newer is required") || !strings.Contains(j, `"Available":false`) {
				t.Errorf("agy %q preflight journal lacks version refusal:\n%s", badVer, j)
			}
		}

		// Spawn-time binding check: if preflight passed on 1.6.0 but PATH
		// resolves to 1.5.31 at spawn time, spawn refuses before login/launch.
		eSpawn := newHeadlessE2E(t, "claude")
		t.Setenv("WF_TEST_FAKE_VERSION", "1.6.0")
		eSpawn.must("run", "family-agy", "--run-id", "r1", "--workspace", eSpawn.ws, "--subscription-only")
		claim, _ := eSpawn.offer("agy")
		_ = os.Remove(filepath.Join(eSpawn.fakes, "agy-login-checked"))
		t.Setenv("WF_TEST_FAKE_VERSION", "1.5.31")
		code, _, er := eSpawn.call("spawn", "r1", "--claim", claim)
		if code == 0 || !strings.Contains(er, "agy 1.6.0 or newer is required") {
			t.Fatalf("spawn on downgraded agy 1.5.31: code=%d stderr=%q", code, er)
		}
		if _, err := os.Stat(filepath.Join(eSpawn.fakes, "agy-login-checked")); err == nil {
			t.Errorf("spawn on downgraded agy 1.5.31 ran login --status despite failing CheckVersion")
		}
	})

	t.Run("subscription-only refuses non-OAuth agy login", func(t *testing.T) {
		t.Setenv("WF_TEST_FAKE_LOGIN", "api-key")
		j := subscriptionOnlyRefusal(t, "claude", "family-agy")
		if !strings.Contains(j, "not with a subscription") || strings.Contains(j, "--family-home agy=") {
			t.Errorf("unexpected agy subscription refusal journal:\n%s", j)
		}
	})

	t.Run("headless agy drive harvests stream usage and does not restart denied_actions", func(t *testing.T) {
		e := newHeadlessE2E(t, "")
		t.Setenv("WF_TEST_FAKE_MODE", "single")
		t.Setenv("WF_TEST_FAKE_STREAM",
			`{"event":"init","init":{"model":"gemini-4-neon-medium","permission_mode":"request-review"}}`+"\n"+
				`{"event":"result","result":{"status":"SUCCESS","response":"Done.","num_turns":2,"usage":{"input_tokens":400,"output_tokens":120,"thinking_tokens":30,"cache_read_tokens":1000,"total_tokens":520}}}`+"\n")
		e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "agy", "--model-map", "agy.top=gemini-4-neon-medium")
		e.must("drive", "r1", "--poll", "20ms")
		stdinBytes, err := os.ReadFile(filepath.Join(e.fakes, "agy.stdin"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(stdinBytes), "cd "+e.ws+" && ") {
			t.Errorf("agy single-shot prompt must use unchained workflow commands, got:\n%s", stdinBytes)
		}
		usageJSON := e.must("usage", "r1", "--json")
		var rep wf.UsageReport
		if err := json.Unmarshal([]byte(usageJSON), &rep); err != nil {
			t.Fatalf("unmarshal wf usage --json: %v\n%s", err, usageJSON)
		}
		if rep.Total.InputTokens != 400 || rep.Total.OutputTokens != 120 || rep.Total.CacheReadTokens != 1000 || rep.Total.ReasoningTokens != 30 || rep.Total.TotalTokens != 520 || rep.Total.CostReported {
			t.Errorf("wf usage total = %+v", rep.Total)
		}
		if len(rep.Units) != 1 || rep.Units[0].Harness != "agy" || rep.Units[0].Model != "gemini-4-neon-medium" {
			t.Errorf("wf usage units = %+v", rep.Units)
		}

		// A turn ending with status SUCCESS + denied_actions maps to
		// HeadlessEndError, so `wf drive` stops for a person (exit 10) instead
		// of auto-restarting into a permission-denial loop.
		eDenied := newHeadlessE2E(t, "")
		t.Setenv("WF_TEST_FAKE_MODE", "exit-before")
		t.Setenv("WF_TEST_FAKE_STREAM",
			`{"event":"init","init":{"model":"gemini-4-neon-medium"}}`+"\n"+
				`{"event":"result","result":{"status":"SUCCESS","denied_actions":[{"action":"write_file","display_name":"write_file(/w/x.go)"}]}}`+"\n")
		eDenied.must("run", "family-none", "--run-id", "r1", "--workspace", eDenied.ws, "--headless", "agy")
		code, out, er := eDenied.call("drive", "r1", "--poll", "20ms")
		if code != 10 {
			t.Fatalf("drive on denied_actions exited %d (want 10 waiting on recovery):\nout=%s\nerr=%s", code, out, er)
		}
		if !strings.Contains(out+er, "denied: write_file(/w/x.go)") {
			t.Errorf("drive output lacks denied_actions detail:\nout=%s\nerr=%s", out, er)
		}
	})

	t.Run("CLI --headless agy accepts bare --model-map canonical id from agy coordinator and rejects bare subagent alias", func(t *testing.T) {
		e := newHeadlessE2E(t, "")
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "coord-agy-1")
		t.Setenv("WF_TEST_FAKE_MODE", "single")
		t.Setenv("WF_TEST_FAKE_STREAM",
			`{"event":"init","init":{"model":"gemini-4-neon-medium","permission_mode":"request-review"}}`+"\n"+
				`{"event":"result","result":{"status":"SUCCESS","response":"Done.","num_turns":1}}`+"\n")

		if code, _, er := e.call("run", "family-none", "--run-id", "r-bad-bare", "--workspace", e.ws, "--headless", "agy", "--model-map", "top=flash_lite"); code == 0 || !strings.Contains(er, "flash_lite") {
			t.Fatalf("want bare top=flash_lite rejected under --headless agy, got code=%d stderr=%q", code, er)
		}

		e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "agy", "--model-map", "top=gemini-4-neon-medium")
		e.must("drive", "r1", "--poll", "20ms")
		argv, _ := e.fake("agy")
		if gotArgv := strings.Join(argv, " "); !strings.Contains(gotArgv, "--model gemini-4-neon-medium") {
			t.Fatalf("agy headless argv missing bare --model-map model:\n%s", gotArgv)
		}
	})
}
