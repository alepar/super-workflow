package harness_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func env(m map[string]string) harness.Env { return func(k string) string { return m[k] } }

// A headless codex exec shell (captured on codex-cli 0.172.0) has its own
// thread as its session: without the spawn verb's parent entry it reads as
// a coordinator; with it, as that coordinator's child.
func TestCodexHeadlessChildIsAChildOnlyWithItsParent(t *testing.T) {
	shell := map[string]string{"CODEX_THREAD_ID": "01a2192b", "CODEX_SESSION_ID": "01a2192b", "CODEX_CI": "1", "HOME": "/h"}
	if c := harness.For("codex").Caller(env(shell)); c.Is != harness.IsSelf {
		t.Fatalf("bare headless shell: got %v, want IsSelf (the case the parent entry exists for)", c.Is)
	}
	shell[harness.ParentVar] = "claude:301a48c6"
	c := harness.For("codex").Caller(env(shell))
	if c.Is != harness.IsChild || c.Session != "301a48c6" || c.Agent != "01a2192b" || c.Harness != "codex" {
		t.Fatalf("headless child: %+v", c)
	}
	// A parent entry naming the caller itself, or with no session, changes nothing.
	for _, v := range []string{"codex:01a2192b", "claude", "claude:"} {
		shell[harness.ParentVar] = v
		if c := harness.For("codex").Caller(env(shell)); c.Is != harness.IsSelf {
			t.Errorf("%s=%q: got %v, want IsSelf", harness.ParentVar, v, c.Is)
		}
	}
}

func TestClaudeHeadlessChildIsAChildOnlyWithItsParent(t *testing.T) {
	shell := map[string]string{"CLAUDECODE": "1", "CLAUDE_CODE_SESSION_ID": "4ba3398e", "CLAUDE_CONFIG_DIR": "/p/claude-1"}
	if c := harness.For("claude").Caller(env(shell)); c.Is != harness.IsUnknown || c.Session != "4ba3398e" {
		t.Fatalf("plain claude shell: %+v", c)
	}
	shell[harness.ParentVar] = "codex:01a21939"
	c := harness.For("claude").Caller(env(shell))
	if c.Is != harness.IsChild || c.Session != "01a21939" || c.Agent != "4ba3398e" || c.Root != "/p/claude-1" {
		t.Fatalf("headless child: %+v", c)
	}
}

func TestAgyHeadlessChildIsAChildOnlyWithItsParent(t *testing.T) {
	shell := map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "7b2a91e0-1111-4222-8333-444444444444", "ANTIGRAVITY_APP_DATA_DIR": "/p/agy-data"}
	if c := harness.For("agy").Caller(env(shell)); c.Is != harness.IsUnknown || c.Root != "" {
		t.Fatalf("plain agy shell without transcript: %+v", c)
	}
	shell[harness.ParentVar] = "claude:301a48c6"
	c := harness.For("agy").Caller(env(shell))
	if c.Is != harness.IsChild || c.Session != "301a48c6" || c.Agent != "7b2a91e0-1111-4222-8333-444444444444" || c.Root != "/p/agy-data" || c.Harness != "agy" || !c.FromEnv {
		t.Fatalf("headless agy child: %+v", c)
	}
	// Falls back to HOME/.gemini/antigravity-cli when ANTIGRAVITY_APP_DATA_DIR is unset.
	homeShell := map[string]string{
		"ANTIGRAVITY_CONVERSATION_ID": "7b2a91e0-1111-4222-8333-444444444444",
		"HOME":                        "/h",
		harness.ParentVar:             "codex:01a21939",
	}
	if hc := harness.For("agy").Caller(env(homeShell)); hc.Is != harness.IsChild || hc.Root != "/h/.gemini/antigravity-cli" {
		t.Fatalf("headless agy child with HOME root: %+v", hc)
	}
	// A parent entry naming the caller itself, or malformed, falls back to non-headless classification.
	for _, v := range []string{"agy:7b2a91e0-1111-4222-8333-444444444444", "claude", "claude:"} {
		shell[harness.ParentVar] = v
		if c := harness.For("agy").Caller(env(shell)); c.Is != harness.IsUnknown || c.Root != "" {
			t.Errorf("%s=%q: got %+v, want IsUnknown with empty Root", harness.ParentVar, v, c)
		}
	}
}

func buildArgv(t *testing.T, hl harness.Headless, s harness.HeadlessSpawn) []string {
	t.Helper()
	plan, err := hl.BuildLaunch(harness.LaunchContext{}, s)
	if err != nil {
		t.Fatalf("BuildLaunch(%+v): %v", s, err)
	}
	return plan.Argv
}

func TestHeadlessArgvDefaultUnsandboxedAndConfinedModes(t *testing.T) {
	s := harness.HeadlessSpawn{Model: "gpt-6.2-astra", Effort: "high", Workspace: "/w", StateDir: "/s", WF: "/bin/workflow"}
	got := strings.Join(buildArgv(t, harness.HeadlessFor("codex"), s), " ")
	want := `codex exec --skip-git-repo-check -s danger-full-access -c approval_policy="never" -C /s -m gpt-6.2-astra -c model_reasoning_effort=high --json -`
	if got != want {
		t.Errorf("codex default argv\n got %s\nwant %s", got, want)
	}
	s.Model, s.Effort, s.Session = "fable", "high", "u-1"
	got = strings.Join(buildArgv(t, harness.HeadlessFor("claude"), s), " ")
	want = `claude -p --model fable --effort high --session-id u-1 --dangerously-skip-permissions --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**)`
	if got != want {
		t.Errorf("claude default argv\n got %s\nwant %s", got, want)
	}
	agyRead := s
	agyRead.Model = "gemini-4-neon-medium"
	got = strings.Join(buildArgv(t, harness.HeadlessFor("agy"), agyRead), " ")
	want = `agy --no-server --new-project --model gemini-4-neon-medium --effort high --mode auto --dangerously-skip-permissions --add-dir /s --output-format stream-json`
	if got != want {
		t.Errorf("agy default argv\n got %s\nwant %s", got, want)
	}
	w := s
	w.Writable = true
	got = strings.Join(buildArgv(t, harness.HeadlessFor("codex"), w), " ")
	want = `codex exec --skip-git-repo-check -s danger-full-access -c approval_policy="never" -C /w --add-dir /s -m fable -c model_reasoning_effort=high --json -`
	if got != want {
		t.Errorf("writable codex default argv\n got %s\nwant %s", got, want)
	}
	got = strings.Join(buildArgv(t, harness.HeadlessFor("claude"), w), " ")
	want = `claude -p --model fable --effort high --session-id u-1 --dangerously-skip-permissions --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**)`
	if got != want {
		t.Errorf("writable claude default argv\n got %s\nwant %s", got, want)
	}
	agyWrite := agyRead
	agyWrite.Writable = true
	got = strings.Join(buildArgv(t, harness.HeadlessFor("agy"), agyWrite), " ")
	want = `agy --no-server --new-project --model gemini-4-neon-medium --effort high --mode auto --dangerously-skip-permissions --add-dir /s --output-format stream-json`
	if got != want {
		t.Errorf("writable agy default argv\n got %s\nwant %s", got, want)
	}

	// Explicit SandboxWorkspaceWrite preserves confined native protections.
	sConf := s
	sConf.Sandbox = harness.SandboxWorkspaceWrite
	wConf := w
	wConf.Sandbox = harness.SandboxWorkspaceWrite
	agyReadConf := agyRead
	agyReadConf.Sandbox = harness.SandboxWorkspaceWrite
	agyWriteConf := agyWrite
	agyWriteConf.Sandbox = harness.SandboxWorkspaceWrite
	if got, want := strings.Join(buildArgv(t, harness.HeadlessFor("claude"), sConf), " "),
		`claude -p --model fable --effort high --session-id u-1 --permission-mode dontAsk --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**)`; got != want {
		t.Errorf("claude workspace-write argv\n got %s\nwant %s", got, want)
	}
	if got, want := strings.Join(buildArgv(t, harness.HeadlessFor("claude"), wConf), " "),
		`claude -p --model fable --effort high --session-id u-1 --permission-mode auto --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**)`; got != want {
		t.Errorf("writable claude workspace-write argv\n got %s\nwant %s", got, want)
	}
	for _, bad := range []string{"bypass", "dangerously", "--full-auto", "--bare", "danger-full-access"} {
		for _, h := range []string{"claude", "codex", "agy"} {
			for _, spawn := range []harness.HeadlessSpawn{sConf, wConf, agyReadConf, agyWriteConf} {
				if a := strings.Join(buildArgv(t, harness.HeadlessFor(h), spawn), " "); strings.Contains(a, bad) {
					t.Errorf("confined %s argv holds %q: %s", h, bad, a)
				}
			}
		}
	}
}

func TestHeadlessSessionAndAdapters(t *testing.T) {
	if s := harness.HeadlessFor("codex").SessionID("k"); s != "" {
		t.Errorf("codex picks its own thread id, got %q", s)
	}
	if s := harness.HeadlessFor("agy").SessionID("k"); s != "" {
		t.Errorf("agy picks its own conversation id, got %q", s)
	}
	u := harness.HeadlessFor("claude").SessionID("k")
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(u) {
		t.Errorf("claude session id %q is not a v4 UUID", u)
	}
	for _, h := range []string{"pi", "opencode", "hermes", "generic"} {
		if harness.HeadlessFor(h) != nil {
			t.Errorf("%s has no headless launch yet", h)
		}
	}
	if harness.HeadlessFor("Claude-Code") == nil {
		t.Error("an alias resolves to its adapter")
	}
}

func TestHeadlessLoginChecks(t *testing.T) {
	clSpec := harness.HeadlessFor("claude").LoginCheck("")
	argv, ok, sub := clSpec.Argv, clSpec.LoggedIn, clSpec.SubscriptionOK
	if strings.Join(argv, " ") != "claude auth status" {
		t.Errorf("claude login argv %v", argv)
	}
	if !ok([]byte(`{"loggedIn": true, "authMethod": "claude.ai"}`+"\n"), 0) || ok([]byte(`{"loggedIn": false}`), 0) || ok([]byte(`{"loggedIn": true}`), 1) || ok([]byte("not json"), 0) {
		t.Error("claude login parse")
	}
	if !ok([]byte(`{"loggedIn": true, "authMethod": "api_key"}`), 0) {
		t.Error("the plain claude check takes any login")
	}
	if !sub([]byte(`{"loggedIn": true, "authMethod": "claude.ai"}`), 0) || sub([]byte(`{"loggedIn": true, "authMethod": "api_key"}`), 0) || sub([]byte(`{"loggedIn": true}`), 0) || sub([]byte(`{"loggedIn": false, "authMethod": "claude.ai"}`), 0) {
		t.Error("the subscription-only claude check wants a logged-in claude.ai login")
	}
	cxSpec := harness.HeadlessFor("codex").LoginCheck("")
	argv, ok, codexSub := cxSpec.Argv, cxSpec.LoggedIn, cxSpec.SubscriptionOK
	if strings.Join(argv, " ") != "codex login status" || !ok(nil, 0) || ok(nil, 1) {
		t.Errorf("codex login check %v", argv)
	}
	// Harnesses with no Headless implementation return nil from HeadlessFor.
	for _, h := range []string{"pi", "no-such-harness"} {
		if harness.HeadlessFor(h) != nil {
			t.Errorf("%s claims a Headless implementation", h)
		}
	}
	if codexSub == nil {
		t.Fatal("codex has no SubscriptionOK")
	}
	if !codexSub([]byte("Logged in using ChatGPT\n"), 0) || codexSub([]byte("Logged in using API key\n"), 0) || codexSub([]byte("Logged in using ChatGPT\n"), 1) {
		t.Error("the subscription-only codex check wants a zero-exit ChatGPT login")
	}
	agSpec := harness.HeadlessFor("agy").LoginCheck("")
	argv, ok, agySub := agSpec.Argv, agSpec.LoggedIn, agSpec.SubscriptionOK
	if strings.Join(argv, " ") != "agy login --status" || !ok(nil, 0) || ok(nil, 1) {
		t.Errorf("agy login check %v", argv)
	}
	if agySub == nil {
		t.Fatal("agy has no SubscriptionOK")
	}
	if !agySub([]byte("Signed in as dev@example.com (Google OAuth).\n"), 0) || agySub([]byte("Signed in as dev@example.com (ADC).\n"), 0) || agySub([]byte("Signed in as dev@example.com (Google OAuth).\n"), 1) {
		t.Error("the subscription-only agy check wants a zero-exit Google OAuth login")
	}
}

func TestClaudeAuthStatusJSONTolerance(t *testing.T) {
	spec := harness.HeadlessFor("claude").LoginCheck("")
	login := spec.LoggedIn
	sub := spec.SubscriptionOK
	cases := []struct {
		name      string
		out       string
		exit      int
		wantLogin bool
		wantSub   bool
	}{
		{"clean subscription", `{"loggedIn": true, "authMethod": "claude.ai"}` + "\n", 0, true, true},
		{"clean api key", `{"loggedIn": true, "authMethod": "api_key"}` + "\n", 0, true, false},
		{"clean logged out", `{"loggedIn": false, "authMethod": "claude.ai"}` + "\n", 0, false, false},
		{"leading warnings", "Warning: experimental feature\nNote: {unclosed\n" + `{"loggedIn": true, "authMethod": "claude.ai"}` + "\n", 0, true, true},
		{"leading warnings api key", "Warning: config\n" + `{"loggedIn": true, "authMethod": "api_key"}` + "\n", 0, true, false},
		{"leading warnings logged out", "Warning: config\n" + `{"loggedIn": false, "authMethod": "claude.ai"}` + "\n", 0, false, false},
		{"trailing noise", `{"loggedIn": true, "authMethod": "claude.ai"}` + "\nUpdate available: 2.0\n", 0, true, true},
		{"leading and trailing noise", "Warning: startup\n" + `{"loggedIn": true, "authMethod": "claude.ai"}` + "\nDone.\n", 0, true, true},
		{"nonzero exit with valid json", "Warning: x\n" + `{"loggedIn": true, "authMethod": "claude.ai"}` + "\n", 1, false, false},
		{"empty output", "", 0, false, false},
		{"plain text", "not json\n", 0, false, false},
		{"malformed json", "{not json", 0, false, false},
		{"warning with broken braces", "Warning: {broken}\nStill not json\n", 0, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := login([]byte(tc.out), tc.exit); got != tc.wantLogin {
				t.Errorf("HeadlessLogin(%q, %d) = %v, want %v", tc.out, tc.exit, got, tc.wantLogin)
			}
			if got := sub([]byte(tc.out), tc.exit); got != tc.wantSub {
				t.Errorf("SubscriptionLogin(%q, %d) = %v, want %v", tc.out, tc.exit, got, tc.wantSub)
			}
		})
	}
}

func TestCodexSubscriptionLogin(t *testing.T) {
	spec := harness.HeadlessFor("codex").LoginCheck("")
	login := spec.LoggedIn
	sub := spec.SubscriptionOK
	cases := []struct {
		name      string
		out       string
		exit      int
		wantLogin bool
		wantSub   bool
	}{
		{"clean chatgpt", "Logged in using ChatGPT\n", 0, true, true},
		{"clean chatgpt crlf", "Logged in using ChatGPT\r\n", 0, true, true},
		{"leading warning", "WARNING: proceeding, even though we could not create PATH aliases\nLogged in using ChatGPT\n", 0, true, true},
		{"leading and trailing noise", "WARNING: startup\n  Logged in using ChatGPT  \nDone.\n", 0, true, true},
		{"api key", "Logged in using API key\n", 0, true, false},
		{"api key with suffix", "Logged in using an API key - sk-proj-xxx\n", 0, true, false},
		{"extra text on status line", "Logged in using ChatGPT (override)\n", 0, true, false},
		{"empty output", "", 0, true, false},
		{"unknown text", "Logged in\n", 0, true, false},
		{"nonzero exit with chatgpt line", "Logged in using ChatGPT\n", 1, false, false},
		{"not logged in", "Not logged in\n", 1, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := login([]byte(tc.out), tc.exit); got != tc.wantLogin {
				t.Errorf("HeadlessLogin(%q, %d) = %v, want %v", tc.out, tc.exit, got, tc.wantLogin)
			}
			if got := sub([]byte(tc.out), tc.exit); got != tc.wantSub {
				t.Errorf("SubscriptionLogin(%q, %d) = %v, want %v", tc.out, tc.exit, got, tc.wantSub)
			}
		})
	}
}

// The billing overrides of every headless harness, scrubbed together under
// subscription-only; the login homes and the subscription token stay.
func TestHeadlessBillingScrub(t *testing.T) {
	in := []string{"ANTHROPIC_API_KEY=a", "ANTHROPIC_AUTH_TOKEN=t", "ANTHROPIC_PROFILE=p", "CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1",
		"CODEX_API_KEY=c", "OPENAI_API_KEY=o", "GEMINI_API_KEY=g", "GOOGLE_API_KEY=gk", "AGY_ADC_AUTH=1",
		"CLAUDE_CODE_OAUTH_TOKEN=sub", "CLAUDE_CONFIG_DIR=/p", "CODEX_HOME=/c", "GOOGLE_CLOUD_PROJECT=proj", "PATH=/bin"}
	got := harness.ScrubbedEnv(in, harness.HeadlessBilling())
	want := []string{"CLAUDE_CODE_OAUTH_TOKEN=sub", "CLAUDE_CONFIG_DIR=/p", "CODEX_HOME=/c", "GOOGLE_CLOUD_PROJECT=proj", "PATH=/bin"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
	if slices.Contains(harness.HeadlessReserved(), "") {
		t.Errorf("HeadlessReserved contains empty string: %v", harness.HeadlessReserved())
	}
}

// The scrub drops every headless harness's identity, the coordinator's
// tokens and sockets included (the probe's codex child inherited
// CLAUDE_CODE_MESSAGING_TOKEN), and keeps the login homes.
func TestScrubbedEnv(t *testing.T) {
	in := []string{"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=s", "CLAUDE_CODE_MESSAGING_TOKEN=t", "CLAUDE_CONFIG_DIR=/p", "CLAUDE_PID=9", "CLAUDE_CODE_OAUTH_TOKEN=o",
		"CODEX_THREAD_ID=x", "CODEX_SESSION_ID=x", "CODEX_SANDBOX_NETWORK_DISABLED=1", "CODEX_HOME=/c",
		"ANTIGRAVITY_CONVERSATION_ID=a", "ANTIGRAVITY_APP_DATA_DIR=/d", "ANTIGRAVITY_SIDECAR_UI_TOKEN=u",
		"HERDR_PANE_ID=p", "PI_SESSION_ID=pi", "HERMES_SESSION_ID=h", "PATH=/bin"}
	got := harness.ScrubbedEnv(in, append(harness.HeadlessScrub(), "HERDR_*"))
	want := []string{"CLAUDE_CONFIG_DIR=/p", "CLAUDE_CODE_OAUTH_TOKEN=o", "CODEX_HOME=/c", "PATH=/bin"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A headless claude child's transcript is its own top-level session file,
// found by the agent id (its session) its environment gave.
func TestClaudeResolvesAHeadlessChildBySession(t *testing.T) {
	root := t.TempDir()
	f := root + "/projects/-w/4ba3398e.jsonl"
	if err := os.MkdirAll(root+"/projects/-w", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := harness.Want{Token: "t", Agent: "4ba3398e"}
	got := harness.For("claude").Transcripts().Resolve(root, "", []harness.Want{w})
	if got[w].Transcript != f || got[w].Agent != "4ba3398e" {
		t.Fatalf("got %+v", got)
	}
	if got := harness.For("claude").Transcripts().Resolve(root, "coord", []harness.Want{{Token: "t", Agent: "missing"}}); len(got) != 0 {
		t.Errorf("an unknown session resolved: %+v", got)
	}
}

func TestHeadlessAdditiveLaunchControls(t *testing.T) {
	t.Run("binary pin in BuildLaunch and HeadlessLoginArgv", func(t *testing.T) {
		cl := harness.HeadlessFor("claude")
		cx := harness.HeadlessFor("codex")
		if got := buildArgv(t, cl, harness.HeadlessSpawn{Bin: "/opt/bin/claude", StateDir: "/s"}); got[0] != "/opt/bin/claude" {
			t.Errorf("claude argv[0] = %q, want /opt/bin/claude", got[0])
		}
		if got := buildArgv(t, cx, harness.HeadlessSpawn{Bin: "/opt/bin/codex", StateDir: "/s"}); got[0] != "/opt/bin/codex" {
			t.Errorf("codex argv[0] = %q, want /opt/bin/codex", got[0])
		}
		login, ok := harness.HeadlessLoginArgv(cl, "/opt/bin/claude")
		if !slices.Equal(login, []string{"/opt/bin/claude", "auth", "status"}) || !ok([]byte(`{"loggedIn":true}`), 0) {
			t.Errorf("claude HeadlessLoginArgv = %v", login)
		}
		// Original LoginCheck slice is unchanged when bin is empty.
		orig, _ := harness.HeadlessLoginArgv(cl, "")
		if !slices.Equal(orig, []string{"claude", "auth", "status"}) {
			t.Errorf("claude default HeadlessLoginArgv = %v", orig)
		}
		cxLogin, cxOK := harness.HeadlessLoginArgv(cx, "/opt/bin/codex")
		if !slices.Equal(cxLogin, []string{"/opt/bin/codex", "login", "status"}) || !cxOK(nil, 0) {
			t.Errorf("codex HeadlessLoginArgv = %v", cxLogin)
		}
		ag := harness.HeadlessFor("agy")
		if got := buildArgv(t, ag, harness.HeadlessSpawn{Bin: "/opt/bin/agy", StateDir: "/s"}); got[0] != "/opt/bin/agy" {
			t.Errorf("agy argv[0] = %q, want /opt/bin/agy", got[0])
		}
		agLogin, agOK := harness.HeadlessLoginArgv(ag, "/opt/bin/agy")
		if !slices.Equal(agLogin, []string{"/opt/bin/agy", "login", "--status"}) || !agOK(nil, 0) {
			t.Errorf("agy HeadlessLoginArgv = %v", agLogin)
		}
	})

	t.Run("MCP policy for claude and codex", func(t *testing.T) {
		cl := harness.HeadlessFor("claude")
		cx := harness.HeadlessFor("codex")

		// Claude: NoMCP alone passes --strict-mcp-config.
		got := buildArgv(t, cl, harness.HeadlessSpawn{StateDir: "/s", NoMCP: true})
		if !slices.Contains(got, "--strict-mcp-config") || slices.Contains(got, "--mcp-config") {
			t.Errorf("claude NoMCP argv = %v", got)
		}
		// Claude: MCPConfig alone passes --mcp-config <file>.
		got = buildArgv(t, cl, harness.HeadlessSpawn{StateDir: "/s", MCPConfig: "/etc/mcp.json"})
		if slices.Contains(got, "--strict-mcp-config") || !strings.Contains(strings.Join(got, " "), "--mcp-config /etc/mcp.json") {
			t.Errorf("claude MCPConfig argv = %v", got)
		}
		// Claude: both NoMCP and MCPConfig pass both flags before --dangerously-skip-permissions.
		got = buildArgv(t, cl, harness.HeadlessSpawn{StateDir: "/s", NoMCP: true, MCPConfig: "/etc/mcp.json"})
		joined := strings.Join(got, " ")
		if !strings.Contains(joined, "--strict-mcp-config --mcp-config /etc/mcp.json --dangerously-skip-permissions") {
			t.Errorf("claude NoMCP+MCPConfig argv = %s", joined)
		}
		// Codex offline fallback (RunCheck == nil): NoMCP passes -c mcp_servers={}.
		got = buildArgv(t, cx, harness.HeadlessSpawn{StateDir: "/s", NoMCP: true})
		if !strings.Contains(strings.Join(got, " "), "-c mcp_servers={}") {
			t.Errorf("codex NoMCP offline fallback argv = %v", got)
		}
	})

	t.Run("additive tool options for claude and seed isolation", func(t *testing.T) {
		cl := harness.HeadlessFor("claude")
		s := harness.HeadlessSpawn{
			Bin:               "/opt/bin/claude",
			StateDir:          "/s",
			Workspace:         "/w",
			WF:                "/bin/wf",
			NoMCP:             true,
			MCPConfig:         "/etc/mcp.json",
			ExtraAllowedTools: []string{"Bash(git *)", "WebSearch"},
			DisallowedTools:   []string{"WebFetch", "NotebookEdit"},
		}
		got := strings.Join(buildArgv(t, cl, s), " ")
		for _, want := range []string{
			"/opt/bin/claude -p",
			"--strict-mcp-config --mcp-config /etc/mcp.json",
			"--disallowedTools WebFetch NotebookEdit --dangerously-skip-permissions",
			"--output-format stream-json --verbose --include-partial-messages --allowedTools",
			"Edit(//s/**) Bash(git *) WebSearch",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("claude additive argv lacks %q:\n%s", want, got)
			}
		}
		// Seed launch keeps Bin, MCP policy, and DisallowedTools for cache prefix
		// parity, but never grants ExtraAllowedTools or partial-message streaming.
		seed := s
		seed.Seed = true
		gotSeed := strings.Join(buildArgv(t, cl, seed), " ")
		for _, want := range []string{
			"/opt/bin/claude -p",
			"--strict-mcp-config --mcp-config /etc/mcp.json",
			"--disallowedTools WebFetch NotebookEdit --settings",
		} {
			if !strings.Contains(gotSeed, want) {
				t.Errorf("claude seed argv lacks %q:\n%s", want, gotSeed)
			}
		}
		for _, forbid := range []string{"Bash(git *)", "WebSearch", "--include-partial-messages", "--dangerously-skip-permissions"} {
			if strings.Contains(gotSeed, forbid) {
				t.Errorf("claude seed argv must not include %q:\n%s", forbid, gotSeed)
			}
		}
	})

	t.Run("codex sandbox modes and profile", func(t *testing.T) {
		cx := harness.HeadlessFor("codex")

		// ParseHeadlessSandbox accepts valid modes and rejects unknown ones.
		for _, valid := range []harness.HeadlessSandbox{
			harness.SandboxOff,
			harness.SandboxReadOnly,
			harness.SandboxWorkspaceWrite,
			harness.SandboxDangerFullAccess,
			harness.SandboxInherit,
		} {
			got, err := harness.ParseHeadlessSandbox(string(valid))
			if err != nil || got != valid {
				t.Errorf("ParseHeadlessSandbox(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
			}
		}
		for _, bad := range []string{"", "profile", "full-auto", "none"} {
			if got, err := harness.ParseHeadlessSandbox(bad); err == nil {
				t.Errorf("ParseHeadlessSandbox(%q) = %q, want error", bad, got)
			}
		}

		cases := []struct {
			name string
			in   harness.HeadlessSpawn
			want string
		}{
			{
				name: "default sandbox is danger-full-access",
				in:   harness.HeadlessSpawn{StateDir: "/s"},
				want: `codex exec --skip-git-repo-check -s danger-full-access -c approval_policy="never" -C /s --json -`,
			},
			{
				name: "off sandbox maps to danger-full-access",
				in:   harness.HeadlessSpawn{StateDir: "/s", Sandbox: harness.SandboxOff},
				want: `codex exec --skip-git-repo-check -s danger-full-access -c approval_policy="never" -C /s --json -`,
			},
			{
				name: "workspace-write sandbox",
				in:   harness.HeadlessSpawn{StateDir: "/s", Sandbox: harness.SandboxWorkspaceWrite},
				want: `codex exec --skip-git-repo-check -s workspace-write -c approval_policy="never" -C /s --json -`,
			},
			{
				name: "read-only sandbox",
				in:   harness.HeadlessSpawn{StateDir: "/s", Sandbox: harness.SandboxReadOnly},
				want: `codex exec --skip-git-repo-check -s read-only -c approval_policy="never" -C /s --json -`,
			},
			{
				name: "danger-full-access writable",
				in:   harness.HeadlessSpawn{StateDir: "/s", Workspace: "/w", Writable: true, Sandbox: harness.SandboxDangerFullAccess},
				want: `codex exec --skip-git-repo-check -s danger-full-access -c approval_policy="never" -C /w --add-dir /s --json -`,
			},
			{
				name: "inherit omits -s",
				in:   harness.HeadlessSpawn{StateDir: "/s", Workspace: "/w", Writable: true, Sandbox: harness.SandboxInherit},
				want: `codex exec --skip-git-repo-check -c approval_policy="never" -C /w --add-dir /s --json -`,
			},
			{
				name: "profile with default sandbox",
				in:   harness.HeadlessSpawn{StateDir: "/s", Profile: "review"},
				want: `codex exec --skip-git-repo-check -s danger-full-access -p review -c approval_policy="never" -C /s --json -`,
			},
			{
				name: "profile with inherit omits -s",
				in:   harness.HeadlessSpawn{StateDir: "/s", Workspace: "/w", Writable: true, Sandbox: harness.SandboxInherit, Profile: "full-dev"},
				want: `codex exec --skip-git-repo-check -p full-dev -c approval_policy="never" -C /w --add-dir /s --json -`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := strings.Join(buildArgv(t, cx, tc.in), " ")
				if got != tc.want {
					t.Errorf("got  %s\nwant %s", got, tc.want)
				}
			})
		}
	})

	t.Run("claude writable workspace allowlist", func(t *testing.T) {
		cl := harness.HeadlessFor("claude")

		// Writable with workspace appends Write(//<ws>/**) and Edit(//<ws>/**) before ExtraAllowedTools.
		w := harness.HeadlessSpawn{
			StateDir:          "/s",
			Workspace:         "/w",
			Writable:          true,
			ExtraAllowedTools: []string{"Bash(git *)"},
		}
		gotW := strings.Join(buildArgv(t, cl, w), " ")
		wantSub := "Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**) Bash(git *)"
		if !strings.Contains(gotW, wantSub) {
			t.Errorf("writable claude argv lacks %q:\n%s", wantSub, gotW)
		}

		// Non-writable does not allow workspace writes or edits.
		ro := w
		ro.Writable = false
		gotRO := strings.Join(buildArgv(t, cl, ro), " ")
		for _, forbid := range []string{"Write(//w/**)", "Edit(//w/**)"} {
			if strings.Contains(gotRO, forbid) {
				t.Errorf("non-writable claude argv must not include %q:\n%s", forbid, gotRO)
			}
		}

		// Seed launch never allows workspace writes or edits even if Writable is set.
		seed := w
		seed.Seed = true
		gotSeed := strings.Join(buildArgv(t, cl, seed), " ")
		for _, forbid := range []string{"Write(//w/**)", "Edit(//w/**)"} {
			if strings.Contains(gotSeed, forbid) {
				t.Errorf("seed claude argv must not include %q:\n%s", forbid, gotSeed)
			}
		}

		// SandboxReadOnly omits workspace writes and uses --permission-mode dontAsk even if Writable is true.
		roSandbox := w
		roSandbox.Sandbox = harness.SandboxReadOnly
		planRO, err := cl.BuildLaunch(harness.LaunchContext{}, roSandbox)
		if err != nil {
			t.Fatalf("claude SandboxReadOnly BuildLaunch: %v", err)
		}
		if len(planRO.Unsupported) != 0 {
			t.Errorf("claude SandboxReadOnly reported Unsupported = %+v", planRO.Unsupported)
		}
		gotROSandbox := strings.Join(planRO.Argv, " ")
		if !strings.Contains(gotROSandbox, "--permission-mode dontAsk") {
			t.Errorf("claude SandboxReadOnly lacks --permission-mode dontAsk:\n%s", gotROSandbox)
		}
		for _, forbid := range []string{"Write(//w/**)", "Edit(//w/**)", "--dangerously-skip-permissions"} {
			if strings.Contains(gotROSandbox, forbid) {
				t.Errorf("claude SandboxReadOnly must not include %q:\n%s", forbid, gotROSandbox)
			}
		}

		// SandboxInherit uses --permission-mode without --dangerously-skip-permissions.
		inhSandbox := w
		inhSandbox.Sandbox = harness.SandboxInherit
		gotInh := strings.Join(buildArgv(t, cl, inhSandbox), " ")
		if !strings.Contains(gotInh, "--permission-mode auto") || strings.Contains(gotInh, "--dangerously-skip-permissions") {
			t.Errorf("claude SandboxInherit argv = %s", gotInh)
		}

		// Writable without workspace does not emit malformed empty-path rules.
		noWS := w
		noWS.Workspace = ""
		gotNoWS := strings.Join(buildArgv(t, cl, noWS), " ")
		if strings.Contains(gotNoWS, "Write(//**)") || strings.Contains(gotNoWS, "Edit(//**)") {
			t.Errorf("writable claude argv with empty workspace emitted malformed rule:\n%s", gotNoWS)
		}
	})

	t.Run("codex and claude fork and bridge argv", func(t *testing.T) {
		cx := harness.HeadlessFor("codex")
		cl := harness.HeadlessFor("claude")

		codexCases := []struct {
			name string
			in   harness.HeadlessSpawn
			want string
		}{
			{
				name: "fresh launch with Ephemeral true never passes ephemeral",
				in: harness.HeadlessSpawn{
					Ephemeral: true,
					Workspace: "/w",
					StateDir:  "/s",
					Model:     "gpt-6.2-astra",
					Effort:    "high",
				},
				want: `codex exec --skip-git-repo-check -s danger-full-access -c approval_policy="never" -C /s -m gpt-6.2-astra -c model_reasoning_effort=high --json -`,
			},
			{
				name: "fresh shared seed forces read-only and never passes ephemeral",
				in: harness.HeadlessSpawn{
					Seed:      true,
					Writable:  true,
					Ephemeral: true,
					Sandbox:   harness.SandboxDangerFullAccess,
					Profile:   "review",
					NoMCP:     true,
					Workspace: "/w",
					StateDir:  "/s",
					Model:     "gpt-6.2-astra",
					Effort:    "high",
				},
				want: `codex exec --skip-git-repo-check -s read-only -p review -c approval_policy="never" -c mcp_servers={} -C /s -m gpt-6.2-astra -c model_reasoning_effort=high --json -`,
			},
			{
				name: "bridge fork forces read-only sandbox_mode and omits ephemeral",
				in: harness.HeadlessSpawn{
					Seed:      true,
					ForkOf:    "thread-parent",
					Writable:  true,
					Ephemeral: true,
					Profile:   "review",
					NoMCP:     true,
					Workspace: "/w",
					StateDir:  "/s",
					Model:     "gpt-6.2-mini",
					Effort:    "low",
				},
				want: `codex exec -p review -C /s fork --skip-git-repo-check -c sandbox_mode="read-only" -c approval_policy="never" -c mcp_servers={} -m gpt-6.2-mini -c model_reasoning_effort=low --json thread-parent -`,
			},
			{
				name: "forked leaf child default sandbox with ephemeral",
				in: harness.HeadlessSpawn{
					ForkOf:    "thread-parent",
					Ephemeral: true,
					Workspace: "/w",
					StateDir:  "/s",
					Model:     "gpt-6.2-astra",
					Effort:    "high",
				},
				want: `codex exec -C /s fork --skip-git-repo-check -c sandbox_mode="danger-full-access" -c approval_policy="never" -m gpt-6.2-astra -c model_reasoning_effort=high --ephemeral --json thread-parent -`,
			},
			{
				name: "forked non-leaf child omits ephemeral and honors explicit sandbox",
				in: harness.HeadlessSpawn{
					ForkOf:    "thread-parent",
					Ephemeral: false,
					Sandbox:   harness.SandboxReadOnly,
					Profile:   "review",
					NoMCP:     true,
					StateDir:  "/s",
				},
				want: `codex exec -p review -C /s fork --skip-git-repo-check -c sandbox_mode="read-only" -c approval_policy="never" -c mcp_servers={} --json thread-parent -`,
			},
			{
				name: "forked writable child with inherit sandbox omits sandbox_mode and passes ephemeral",
				in: harness.HeadlessSpawn{
					ForkOf:    "thread-parent",
					Writable:  true,
					Ephemeral: true,
					Sandbox:   harness.SandboxInherit,
					Workspace: "/w",
					StateDir:  "/s",
				},
				want: `codex exec -C /w --add-dir /s fork --skip-git-repo-check -c approval_policy="never" --ephemeral --json thread-parent -`,
			},
		}
		for _, tc := range codexCases {
			t.Run(tc.name, func(t *testing.T) {
				got := strings.Join(buildArgv(t, cx, tc.in), " ")
				if got != tc.want {
					t.Errorf("got  %s\nwant %s", got, tc.want)
				}
			})
		}

		// Claude 1-turn cross-model bridge fork retains --resume, --fork-session,
		// --exclude-dynamic-system-prompt-sections, --settings guard hook, and dontAsk.
		bridgeArgv := strings.Join(buildArgv(t, cl, harness.HeadlessSpawn{
			Seed:      true,
			ForkOf:    "parent-uuid",
			Session:   "bridge-uuid",
			Model:     "claude-haiku-4-5",
			Effort:    "low",
			StateDir:  "/s",
			Workspace: "/w",
			Writable:  true,
		}), " ")
		for _, want := range []string{
			"--model claude-haiku-4-5 --effort low",
			"--resume parent-uuid --fork-session --session-id bridge-uuid",
			"--exclude-dynamic-system-prompt-sections",
			"--settings",
			"--permission-mode dontAsk",
			"Grep(//wf-seed-none/**) Glob(//wf-seed-none/**)",
		} {
			if !strings.Contains(bridgeArgv, want) {
				t.Errorf("claude bridge argv lacks %q:\n%s", want, bridgeArgv)
			}
		}
		if strings.Contains(bridgeArgv, "--append-system-prompt-file") {
			t.Errorf("claude bridge argv must not pass --append-system-prompt-file:\n%s", bridgeArgv)
		}
		claudeLeafArgv := buildArgv(t, cl, harness.HeadlessSpawn{
			ForkOf:    "parent-uuid",
			Session:   "child-uuid",
			Ephemeral: true,
			StateDir:  "/s",
			Workspace: "/w",
		})
		if slices.Contains(claudeLeafArgv, "--ephemeral") {
			t.Errorf("claude forked leaf argv must never emit --ephemeral: %v", claudeLeafArgv)
		}
		claudeFork := cl.Fork()
		if claudeFork == nil || len(claudeFork.Meta().ProbeArgs) != 0 || claudeFork.Meta().EphemeralLeafForks {
			t.Errorf("claude Fork = %+v, want empty ProbeArgs and EphemeralLeafForks=false", claudeFork)
		}
		codexFork := cx.Fork()
		if codexFork == nil || !slices.Equal(codexFork.Meta().ProbeArgs, []string{"exec", "fork", "--help"}) || !codexFork.Meta().EphemeralLeafForks {
			t.Errorf("codex Fork = %+v, want [exec fork --help] and EphemeralLeafForks=true", codexFork)
		}
	})
}

func TestEffortLadder(t *testing.T) {
	cases := []struct {
		name     string
		headless bool
		want     []string
	}{
		{"claude", false, []string{"low", "medium", "high"}},
		{"claude", true, []string{"low", "medium", "high"}},
		{"claude-code", true, []string{"low", "medium", "high"}},
		{"codex", false, []string{"low", "medium", "high", "xhigh"}},
		{"codex", true, []string{"low", "medium", "high", "xhigh"}},
		{"codex-cli", true, []string{"low", "medium", "high", "xhigh"}},
		{"pi", false, []string{"low", "high"}},
		{"pi", true, []string{"low", "high"}},
		{"agy", false, nil},
		{"agy", true, []string{"low", "medium", "high", "xhigh"}},
		{" AGY ", true, []string{"low", "medium", "high", "xhigh"}},
		{"generic", false, nil},
		{"generic", true, nil},
		{"opencode", false, nil},
		{"hermes", false, nil},
		{"unknown-harness", false, nil},
	}
	for _, tc := range cases {
		got := harness.EffortLadder(tc.name, tc.headless)
		if !slices.Equal(got, tc.want) {
			t.Errorf("EffortLadder(%q, headless=%v) = %v, want %v", tc.name, tc.headless, got, tc.want)
		}
	}

	// Returned slice must be an independent copy so callers cannot mutate profile state.
	agyLadder := harness.EffortLadder("agy", true)
	agyLadder[0] = "mutated"
	if got := harness.EffortLadder("agy", true); got[0] != "low" {
		t.Fatalf("EffortLadder returned aliased profile slice: %v", got)
	}
}

func TestHeadlessPromptDeliveryNoReadOnlyHeredoc(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"claude", true},
		{"claude-code", true},
		{"codex", false},
		{"codex-cli", false},
		{"agy", false},
		{"pi", false},
		{"generic", false},
		{"unknown-harness", false},
	}
	for _, tc := range cases {
		var got bool
		if hl := harness.HeadlessFor(tc.name); hl != nil {
			got = hl.PromptDelivery().NoReadOnlyHeredoc
		}
		if got != tc.want {
			t.Errorf("HeadlessFor(%q).PromptDelivery().NoReadOnlyHeredoc = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHeadlessForkSessionExists(t *testing.T) {
	claudeFork := harness.HeadlessFor("claude").Fork()
	if claudeFork == nil {
		t.Fatal("claude Fork() is nil")
	}
	codexFork := harness.HeadlessFor("codex").Fork()
	if codexFork == nil {
		t.Fatal("codex Fork() is nil")
	}

	envOf := func(kv map[string]string) harness.Env {
		return func(k string) string { return kv[k] }
	}

	t.Run("claude", func(t *testing.T) {
		cfgDir := t.TempDir()
		homeDir := t.TempDir()
		projCfg := filepath.Join(cfgDir, "projects", "-tmp-ws")
		projHome := filepath.Join(homeDir, ".claude", "projects", "-tmp-ws")
		if err := os.MkdirAll(projCfg, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(projHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projCfg, "sess-cfg.jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projHome, "sess-home.jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projCfg, "sess-empty.jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(projCfg, "sess-dir.jsonl"), 0o755); err != nil {
			t.Fatal(err)
		}

		envCfg := envOf(map[string]string{"CLAUDE_CONFIG_DIR": cfgDir, "HOME": homeDir})
		envHome := envOf(map[string]string{"HOME": homeDir})

		if !claudeFork.SessionExists(envCfg, "/tmp/ws", "sess-cfg") {
			t.Error("expected true for non-empty session under CLAUDE_CONFIG_DIR")
		}
		if !claudeFork.SessionExists(envHome, "/tmp/ws", "sess-home") {
			t.Error("expected true for non-empty session under HOME/.claude when CLAUDE_CONFIG_DIR unset")
		}
		for _, bad := range []string{"missing", "sess-empty", "sess-dir", "", ".", "..", "../sess-cfg", "a/b", `a\b`, "*", "sess-*", "sess-cf?", "[s]ess-cfg"} {
			if claudeFork.SessionExists(envCfg, "/tmp/ws", bad) {
				t.Errorf("SessionExists(%q) = true, want false", bad)
			}
		}
	})

	t.Run("codex", func(t *testing.T) {
		codexDir := t.TempDir()
		homeDir := t.TempDir()
		dayCodex := filepath.Join(codexDir, "sessions", "2026", "12", "19")
		dayHome := filepath.Join(homeDir, ".codex", "sessions", "2026", "12", "19")
		if err := os.MkdirAll(dayCodex, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dayHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dayCodex, "rollout-2026-12-19T10-00-00-thread-cfg.jsonl"), []byte(`{"type":"session_meta"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dayHome, "rollout-2026-12-19T10-00-00-thread-home.jsonl"), []byte(`{"type":"session_meta"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dayCodex, "rollout-2026-12-19T10-00-00-thread-empty.jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dayCodex, "rollout-2026-12-19T10-00-00-thread-dir.jsonl"), 0o755); err != nil {
			t.Fatal(err)
		}

		envCfg := envOf(map[string]string{"CODEX_HOME": codexDir, "HOME": homeDir})
		envHome := envOf(map[string]string{"HOME": homeDir})

		if !codexFork.SessionExists(envCfg, "/tmp/ws", "thread-cfg") {
			t.Error("expected true for non-empty rollout under CODEX_HOME")
		}
		if !codexFork.SessionExists(envHome, "/tmp/ws", "thread-home") {
			t.Error("expected true for non-empty rollout under HOME/.codex when CODEX_HOME unset")
		}
		for _, bad := range []string{"missing", "thread-empty", "thread-dir", "", ".", "..", "../thread-cfg", "a/b", `a\b`, "*", "thread-*", "thread-cf?", "[t]hread-cfg"} {
			if codexFork.SessionExists(envCfg, "/tmp/ws", bad) {
				t.Errorf("SessionExists(%q) = true, want false", bad)
			}
		}
	})
}

func TestHeadlessResumeArgvAndProfiles(t *testing.T) {
	cl := harness.HeadlessFor("claude")
	cx := harness.HeadlessFor("codex")
	ag := harness.HeadlessFor("agy")

	t.Run("claude resume argv omits fork-session, session-id, and exclude-dynamic-system-prompt-sections", func(t *testing.T) {
		got := strings.Join(buildArgv(t, cl, harness.HeadlessSpawn{
			ResumeOf:          "sess-claude-1",
			Session:           "ignored-session-id",
			Model:             "claude-opus-4-6",
			Effort:            "high",
			Workspace:         "/w",
			StateDir:          "/s",
			WF:                "/bin/workflow",
			Writable:          true,
			NoMCP:             true,
			MCPConfig:         "/etc/mcp.json",
			DisallowedTools:   []string{"WebFetch"},
			ExtraAllowedTools: []string{"WebSearch"},
		}), " ")
		want := `claude -p --model claude-opus-4-6 --effort high --resume sess-claude-1 --strict-mcp-config --mcp-config /etc/mcp.json --disallowedTools WebFetch --dangerously-skip-permissions --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**) WebSearch`
		if got != want {
			t.Errorf("claude resume argv\n got %s\nwant %s", got, want)
		}
		for _, bad := range []string{"--fork-session", "--session-id", "--exclude-dynamic-system-prompt-sections"} {
			if strings.Contains(got, bad) {
				t.Errorf("claude resume argv must not contain %s: %s", bad, got)
			}
		}
	})

	t.Run("codex resume argv uses exec resume and omits --ephemeral", func(t *testing.T) {
		readOnly := strings.Join(buildArgv(t, cx, harness.HeadlessSpawn{
			ResumeOf:  "thread-cx-1",
			Ephemeral: true,
			Profile:   "dev",
			NoMCP:     true,
			Sandbox:   harness.SandboxReadOnly,
			Model:     "gpt-6.2-astra",
			Effort:    "xhigh",
			Workspace: "/w",
			StateDir:  "/s",
		}), " ")
		wantRO := `codex exec -p dev -C /s resume --skip-git-repo-check -c sandbox_mode="read-only" -c approval_policy="never" -c mcp_servers={} -m gpt-6.2-astra -c model_reasoning_effort=xhigh --json thread-cx-1 -`
		if readOnly != wantRO {
			t.Errorf("codex read-only resume argv\n got %s\nwant %s", readOnly, wantRO)
		}
		if strings.Contains(readOnly, "--ephemeral") {
			t.Errorf("codex resume argv must never pass --ephemeral: %s", readOnly)
		}

		writable := strings.Join(buildArgv(t, cx, harness.HeadlessSpawn{
			ResumeOf:  "thread-cx-2",
			Writable:  true,
			Ephemeral: true,
			Workspace: "/w",
			StateDir:  "/s",
		}), " ")
		wantWR := `codex exec -C /w --add-dir /s resume --skip-git-repo-check -c sandbox_mode="danger-full-access" -c approval_policy="never" --json thread-cx-2 -`
		if writable != wantWR {
			t.Errorf("codex writable resume argv\n got %s\nwant %s", writable, wantWR)
		}
	})

	t.Run("agy resume argv omits --new-project and passes --resume", func(t *testing.T) {
		readOnly := strings.Join(buildArgv(t, ag, harness.HeadlessSpawn{
			ResumeOf:  "conv-agy-1",
			Model:     "gemini-4-neon-medium",
			Effort:    "high",
			Sandbox:   harness.SandboxReadOnly,
			Workspace: "/w",
			StateDir:  "/s",
			WF:        "/bin/workflow",
		}), " ")
		wantRO := `agy --no-server --resume conv-agy-1 --model gemini-4-neon-medium --effort high --sandbox --add-dir /s --settings {"agentMode":"","permissions":{"allow":["command(/bin/workflow)","read_file(/w/**)","read_file(/s/**)","write_file(/s/**)","edit_file(/s/**)"],"deny":["write_file(/w/**)","write_file(/w)","edit_file(/w/**)","edit_file(/w)"]}} --output-format stream-json`
		if readOnly != wantRO {
			t.Errorf("agy read-only resume argv\n got %s\nwant %s", readOnly, wantRO)
		}
		if strings.Contains(readOnly, "--new-project") {
			t.Errorf("agy resume argv must not pass --new-project: %s", readOnly)
		}

		writable := strings.Join(buildArgv(t, ag, harness.HeadlessSpawn{
			ResumeOf:  "conv-agy-2",
			Model:     "gemini-4-neon-medium",
			Effort:    "medium",
			Writable:  true,
			Workspace: "/w",
			StateDir:  "/s",
		}), " ")
		wantWR := `agy --no-server --resume conv-agy-2 --model gemini-4-neon-medium --effort medium --mode auto --dangerously-skip-permissions --add-dir /s --output-format stream-json`
		if writable != wantWR {
			t.Errorf("agy writable resume argv\n got %s\nwant %s", writable, wantWR)
		}
	})

	t.Run("Resumer metadata", func(t *testing.T) {
		clRes := cl.Resume()
		if clRes == nil || len(clRes.Meta().ProbeArgs) != 0 || clRes.Meta().CumulativeTokens || !clRes.Meta().CumulativeCost || clRes.Meta().EphemeralUnresumable {
			t.Errorf("claude Resume() = %+v", clRes)
		}
		// EphemeralUnresumable governs both current ephemeral Codex leaf forks and
		// historical journals whose HeadlessStartedData.Ephemeral is true.
		cxRes := cx.Resume()
		if cxRes == nil || !slices.Equal(cxRes.Meta().ProbeArgs, []string{"exec", "resume", "--help"}) || !cxRes.Meta().CumulativeTokens || cxRes.Meta().CumulativeCost || !cxRes.Meta().EphemeralUnresumable {
			t.Errorf("codex Resume() = %+v", cxRes)
		}
		agRes := ag.Resume()
		if agRes == nil || len(agRes.Meta().ProbeArgs) != 0 || agRes.Meta().CumulativeTokens || agRes.Meta().CumulativeCost || agRes.Meta().EphemeralUnresumable {
			t.Errorf("agy Resume() = %+v", agRes)
		}
		for _, h := range []string{"generic", "pi", "opencode", "unknown"} {
			if got := harness.HeadlessFor(h); got != nil {
				t.Errorf("HeadlessFor(%q) = %+v, want nil", h, got)
			}
		}
	})
}

func TestClaudeBuiltinToolsNoSkillsAndSkillIsolation(t *testing.T) {
	cl := harness.HeadlessFor("claude")

	t.Run("non-seed passes --tools verbatim without injecting Bash and --disable-slash-commands for NoSkills", func(t *testing.T) {
		plan, err := cl.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
			Workspace:    "/w",
			StateDir:     "/s",
			WF:           "/bin/wf",
			BuiltinTools: []string{"Read", "Grep", "Read"},
			NoSkills:     true,
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		if len(plan.Unsupported) != 0 {
			t.Fatalf("unexpected Unsupported: %+v", plan.Unsupported)
		}
		idx := slices.Index(plan.Argv, "--tools")
		if idx < 0 || idx+1 >= len(plan.Argv) || plan.Argv[idx+1] != "Grep,Read" {
			t.Fatalf("expected --tools Grep,Read verbatim (no Bash), got %v", plan.Argv)
		}
		if !slices.Contains(plan.Argv, "--disable-slash-commands") {
			t.Fatalf("expected --disable-slash-commands on NoSkills, got %v", plan.Argv)
		}
		if permIdx := slices.Index(plan.Argv, "--dangerously-skip-permissions"); idx >= permIdx {
			t.Errorf("--tools (idx %d) should precede permission flags (idx %d): %v", idx, permIdx, plan.Argv)
		}
	})

	t.Run("none emits empty --tools arg and default emits default on both normal and seed", func(t *testing.T) {
		for _, seed := range []bool{false, true} {
			nonePlan, err := cl.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
				StateDir:     "/s",
				Seed:         seed,
				ForkOf:       "parent-1",
				BuiltinTools: []string{"none"},
				NoSkills:     true,
			})
			if err != nil {
				t.Fatalf("BuildLaunch(seed=%v, none): %v", seed, err)
			}
			idx := slices.Index(nonePlan.Argv, "--tools")
			if idx < 0 || idx+1 >= len(nonePlan.Argv) || nonePlan.Argv[idx+1] != "" {
				t.Fatalf("seed=%v none: expected --tools \"\", got %v", seed, nonePlan.Argv)
			}
			if !slices.Contains(nonePlan.Argv, "--disable-slash-commands") {
				t.Fatalf("seed=%v: expected --disable-slash-commands, got %v", seed, nonePlan.Argv)
			}
			if seed {
				if settingsIdx := slices.Index(nonePlan.Argv, "--settings"); idx >= settingsIdx {
					t.Errorf("seed --tools (idx %d) must precede --settings (idx %d): %v", idx, settingsIdx, nonePlan.Argv)
				}
			}

			defPlan, err := cl.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
				StateDir:     "/s",
				Seed:         seed,
				BuiltinTools: []string{"default"},
			})
			if err != nil {
				t.Fatalf("BuildLaunch(seed=%v, default): %v", seed, err)
			}
			dIdx := slices.Index(defPlan.Argv, "--tools")
			if dIdx < 0 || dIdx+1 >= len(defPlan.Argv) || defPlan.Argv[dIdx+1] != "default" {
				t.Fatalf("seed=%v default: expected --tools default, got %v", seed, defPlan.Argv)
			}
		}
	})

	t.Run("DisabledSkillPaths reports skill-isolation unsupported without passing --disable-slash-commands", func(t *testing.T) {
		plan, err := cl.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
			StateDir:           "/s",
			DisabledSkillPaths: []string{"/skills/foo/SKILL.md"},
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		if slices.Contains(plan.Argv, "--disable-slash-commands") {
			t.Fatalf("Claude must not silently map DisabledSkillPaths to --disable-slash-commands: %v", plan.Argv)
		}
		if len(plan.Unsupported) != 1 || plan.Unsupported[0].Feature != "skill-isolation" {
			t.Fatalf("expected skill-isolation UnsupportedOption, got %+v", plan.Unsupported)
		}
	})

	t.Run("ToolPrefixKey includes BuiltinTools and NoSkills and ignores default and DisabledSkillPaths", func(t *testing.T) {
		if got := cl.ToolPrefixKey(harness.HeadlessToolPolicy{BuiltinTools: []string{"default"}}); got != "" {
			t.Errorf("ToolPrefixKey(default) = %q, want empty", got)
		}
		if got := cl.ToolPrefixKey(harness.HeadlessToolPolicy{DisabledSkillPaths: []string{"/a/SKILL.md"}}); got != "" {
			t.Errorf("ToolPrefixKey(DisabledSkillPaths) = %q, want empty", got)
		}
		k1 := cl.ToolPrefixKey(harness.HeadlessToolPolicy{BuiltinTools: []string{"Read", "Grep"}, NoSkills: true})
		k2 := cl.ToolPrefixKey(harness.HeadlessToolPolicy{BuiltinTools: []string{"Grep", "Read"}, NoSkills: true})
		if k1 == "" || k1 != k2 || !strings.Contains(k1, `builtin-tools=["Grep","Read"]`) || !strings.Contains(k1, "no-skills") {
			t.Errorf("unexpected Claude ToolPrefixKey: k1=%q k2=%q", k1, k2)
		}
		kNone := cl.ToolPrefixKey(harness.HeadlessToolPolicy{BuiltinTools: []string{"none"}})
		if kNone == "" || kNone == k1 {
			t.Errorf("none ToolPrefixKey = %q, want distinct non-empty", kNone)
		}
	})
}

func TestCodexSeedSandboxInherit(t *testing.T) {
	cx := harness.HeadlessFor("codex")

	t.Run("exec fork seed omits sandbox_mode on SandboxInherit and retains read-only otherwise", func(t *testing.T) {
		inheritArgv := strings.Join(buildArgv(t, cx, harness.HeadlessSpawn{
			Seed:     true,
			ForkOf:   "thread-1",
			StateDir: "/s",
			Sandbox:  harness.SandboxInherit,
		}), " ")
		if strings.Contains(inheritArgv, "sandbox_mode") || strings.Contains(inheritArgv, "read-only") {
			t.Fatalf("fork seed with SandboxInherit must omit sandbox_mode=read-only:\n%s", inheritArgv)
		}
		for _, sb := range []harness.HeadlessSandbox{harness.SandboxDefault, harness.SandboxOff, harness.SandboxReadOnly, harness.SandboxWorkspaceWrite, harness.SandboxDangerFullAccess} {
			argv := strings.Join(buildArgv(t, cx, harness.HeadlessSpawn{
				Seed:     true,
				ForkOf:   "thread-1",
				StateDir: "/s",
				Sandbox:  sb,
			}), " ")
			if !strings.Contains(argv, `sandbox_mode="read-only"`) {
				t.Errorf("fork seed with Sandbox=%q must retain sandbox_mode=\"read-only\":\n%s", sb, argv)
			}
		}
	})

	t.Run("exec fresh seed omits -s read-only on SandboxInherit and retains read-only otherwise", func(t *testing.T) {
		inheritArgv := buildArgv(t, cx, harness.HeadlessSpawn{
			Seed:     true,
			StateDir: "/s",
			Sandbox:  harness.SandboxInherit,
		})
		if slices.Contains(inheritArgv, "-s") || slices.Contains(inheritArgv, "read-only") {
			t.Fatalf("fresh seed with SandboxInherit must omit -s read-only: %v", inheritArgv)
		}
		defArgv := strings.Join(buildArgv(t, cx, harness.HeadlessSpawn{
			Seed:     true,
			StateDir: "/s",
			Sandbox:  harness.SandboxDefault,
		}), " ")
		if !strings.Contains(defArgv, "-s read-only") {
			t.Fatalf("fresh seed with SandboxDefault must retain -s read-only:\n%s", defArgv)
		}
	})

	t.Run("app-server seed omits sandboxMode and sandboxPolicy on SandboxInherit while keeping Cwd=StateDir", func(t *testing.T) {
		ctx := harness.LaunchContext{
			Dir: t.TempDir(),
			Env: []string{harness.CodexTransportVar + "=app-server", "CODEX_HOME=" + t.TempDir()},
		}
		inheritPlan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{
			Seed:      true,
			ForkOf:    "thread-1",
			Workspace: "/w",
			StateDir:  "/s",
			Sandbox:   harness.SandboxInherit,
		})
		if err != nil || inheritPlan.Driver == nil {
			t.Fatalf("app-server inherit seed BuildLaunch: %+v, %v", inheritPlan, err)
		}
		rawInherit := string(inheritPlan.Driver.Config)
		if !strings.Contains(rawInherit, `"cwd":"/s"`) {
			t.Errorf("app-server inherit seed config missing cwd=/s: %s", rawInherit)
		}
		if strings.Contains(rawInherit, `"sandboxMode"`) || strings.Contains(rawInherit, `"sandboxPolicy"`) {
			t.Errorf("app-server inherit seed config must omit sandboxMode/sandboxPolicy: %s", rawInherit)
		}

		roPlan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{
			Seed:      true,
			ForkOf:    "thread-1",
			Workspace: "/w",
			StateDir:  "/s",
			Sandbox:   harness.SandboxWorkspaceWrite,
		})
		if err != nil || roPlan.Driver == nil {
			t.Fatalf("app-server non-inherit seed BuildLaunch: %+v, %v", roPlan, err)
		}
		rawRO := string(roPlan.Driver.Config)
		if !strings.Contains(rawRO, `"cwd":"/s"`) || !strings.Contains(rawRO, `"sandboxMode":"read-only"`) || !strings.Contains(rawRO, `"type":"readOnly"`) {
			t.Errorf("app-server non-inherit seed config must retain readOnly sandbox: %s", rawRO)
		}
	})
}
