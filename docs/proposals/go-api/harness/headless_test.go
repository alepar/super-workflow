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

func TestHeadlessArgvAsksForNativeProtections(t *testing.T) {
	s := harness.HeadlessSpawn{Model: "gpt-6.2-astra", Effort: "high", Workspace: "/w", StateDir: "/s", WF: "/bin/workflow"}
	got := strings.Join(harness.HeadlessFor("codex").HeadlessArgv(s), " ")
	want := `codex exec --skip-git-repo-check -s workspace-write -c approval_policy="never" -C /s -m gpt-6.2-astra -c model_reasoning_effort=high --json -`
	if got != want {
		t.Errorf("codex argv\n got %s\nwant %s", got, want)
	}
	s.Model, s.Effort, s.Session = "fable", "high", "u-1"
	got = strings.Join(harness.HeadlessFor("claude").HeadlessArgv(s), " ")
	want = `claude -p --model fable --effort high --session-id u-1 --permission-mode dontAsk --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**)`
	if got != want {
		t.Errorf("claude argv\n got %s\nwant %s", got, want)
	}
	agyRead := s
	agyRead.Model = "gemini-4-neon-medium"
	got = strings.Join(harness.HeadlessFor("agy").HeadlessArgv(agyRead), " ")
	want = `agy --no-server --new-project --model gemini-4-neon-medium --effort high --sandbox --add-dir /s --settings {"agentMode":"","permissions":{"allow":["command(/bin/workflow)","read_file(/w/**)","read_file(/s/**)","write_file(/s/**)","edit_file(/s/**)"],"deny":["write_file(/w/**)","write_file(/w)","edit_file(/w/**)","edit_file(/w)"]}} --output-format stream-json`
	if got != want {
		t.Errorf("agy argv\n got %s\nwant %s", got, want)
	}
	// A writable child: the workspace is writable too, still with no prompt
	// and none of the switches that turn the CLI's own protections off.
	w := s
	w.Writable = true
	got = strings.Join(harness.HeadlessFor("codex").HeadlessArgv(w), " ")
	want = `codex exec --skip-git-repo-check -s workspace-write -c approval_policy="never" -C /w --add-dir /s -m fable -c model_reasoning_effort=high --json -`
	if got != want {
		t.Errorf("writable codex argv\n got %s\nwant %s", got, want)
	}
	got = strings.Join(harness.HeadlessFor("claude").HeadlessArgv(w), " ")
	want = `claude -p --model fable --effort high --session-id u-1 --permission-mode auto --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**)`
	if got != want {
		t.Errorf("writable claude argv\n got %s\nwant %s", got, want)
	}
	agyWrite := agyRead
	agyWrite.Writable = true
	got = strings.Join(harness.HeadlessFor("agy").HeadlessArgv(agyWrite), " ")
	want = `agy --no-server --new-project --model gemini-4-neon-medium --effort high --mode auto --sandbox --add-dir /s --output-format stream-json`
	if got != want {
		t.Errorf("writable agy argv\n got %s\nwant %s", got, want)
	}
	for _, bad := range []string{"bypass", "dangerously", "--full-auto", "--bare", "danger-full-access"} {
		for _, h := range []string{"claude", "codex", "agy"} {
			for _, spawn := range []harness.HeadlessSpawn{s, w, agyRead, agyWrite} {
				if a := strings.Join(harness.HeadlessFor(h).HeadlessArgv(spawn), " "); strings.Contains(a, bad) {
					t.Errorf("%s argv holds %q: %s", h, bad, a)
				}
			}
		}
	}
}

func TestHeadlessSessionAndAdapters(t *testing.T) {
	if s := harness.HeadlessFor("codex").HeadlessSession("k"); s != "" {
		t.Errorf("codex picks its own thread id, got %q", s)
	}
	if s := harness.HeadlessFor("agy").HeadlessSession("k"); s != "" {
		t.Errorf("agy picks its own conversation id, got %q", s)
	}
	u := harness.HeadlessFor("claude").HeadlessSession("k")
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
	argv, ok := harness.HeadlessFor("claude").HeadlessLogin()
	if strings.Join(argv, " ") != "claude auth status" {
		t.Errorf("claude login argv %v", argv)
	}
	if !ok([]byte(`{"loggedIn": true, "authMethod": "claude.ai"}`+"\n"), 0) || ok([]byte(`{"loggedIn": false}`), 0) || ok([]byte(`{"loggedIn": true}`), 1) || ok([]byte("not json"), 0) {
		t.Error("claude login parse")
	}
	if !ok([]byte(`{"loggedIn": true, "authMethod": "api_key"}`), 0) {
		t.Error("the plain claude check takes any login")
	}
	sub := harness.HeadlessProfileFor("claude").SubscriptionLogin
	if !sub([]byte(`{"loggedIn": true, "authMethod": "claude.ai"}`), 0) || sub([]byte(`{"loggedIn": true, "authMethod": "api_key"}`), 0) || sub([]byte(`{"loggedIn": true}`), 0) || sub([]byte(`{"loggedIn": false, "authMethod": "claude.ai"}`), 0) {
		t.Error("the subscription-only claude check wants a logged-in claude.ai login")
	}
	argv, ok = harness.HeadlessFor("codex").HeadlessLogin()
	if strings.Join(argv, " ") != "codex login status" || !ok(nil, 0) || ok(nil, 1) {
		t.Errorf("codex login check %v", argv)
	}
	// Harnesses with no SubscriptionLogin profile fail closed under --subscription-only.
	for _, h := range []string{"pi", "no-such-harness"} {
		if harness.HeadlessProfileFor(h).SubscriptionLogin != nil {
			t.Errorf("%s claims to prove a subscription login", h)
		}
	}
	codexSub := harness.HeadlessProfileFor("codex").SubscriptionLogin
	if codexSub == nil {
		t.Fatal("codex has no SubscriptionLogin")
	}
	if !codexSub([]byte("Logged in using ChatGPT\n"), 0) || codexSub([]byte("Logged in using API key\n"), 0) || codexSub([]byte("Logged in using ChatGPT\n"), 1) {
		t.Error("the subscription-only codex check wants a zero-exit ChatGPT login")
	}
	argv, ok = harness.HeadlessFor("agy").HeadlessLogin()
	if strings.Join(argv, " ") != "agy login --status" || !ok(nil, 0) || ok(nil, 1) {
		t.Errorf("agy login check %v", argv)
	}
	agySub := harness.HeadlessProfileFor("agy").SubscriptionLogin
	if agySub == nil {
		t.Fatal("agy has no SubscriptionLogin")
	}
	if !agySub([]byte("Signed in as dev@example.com (Google OAuth).\n"), 0) || agySub([]byte("Signed in as dev@example.com (ADC).\n"), 0) || agySub([]byte("Signed in as dev@example.com (Google OAuth).\n"), 1) {
		t.Error("the subscription-only agy check wants a zero-exit Google OAuth login")
	}
	if got := harness.HeadlessProfileFor("no-such-harness").ReadStream("/nonexistent"); got != (harness.HeadlessReading{}) {
		t.Errorf("a harness with no profile reads %+v", got)
	}
}

func TestClaudeAuthStatusJSONTolerance(t *testing.T) {
	_, login := harness.HeadlessFor("claude").HeadlessLogin()
	sub := harness.HeadlessProfileFor("claude").SubscriptionLogin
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
	_, login := harness.HeadlessFor("codex").HeadlessLogin()
	sub := harness.HeadlessProfileFor("codex").SubscriptionLogin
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

// legacyHeadless has the Headless method set as it was before profiles: an
// adapter a binary registered against it still is a Headless.
type legacyHeadless struct{ harness.Generic }

func (legacyHeadless) HeadlessArgv(harness.HeadlessSpawn) []string { return []string{"x"} }
func (legacyHeadless) HeadlessSession(string) string               { return "" }
func (legacyHeadless) HeadlessIdentity() []string                  { return nil }
func (legacyHeadless) HeadlessHome() string                        { return "X_HOME" }
func (legacyHeadless) HeadlessLogin() ([]string, func([]byte, int) bool) {
	return []string{"x", "login"}, func([]byte, int) bool { return true }
}

var _ harness.Headless = legacyHeadless{}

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
	got := harness.For("claude").Resolve(root, "", []harness.Want{w})
	if got[w].Transcript != f || got[w].Agent != "4ba3398e" {
		t.Fatalf("got %+v", got)
	}
	if got := harness.For("claude").Resolve(root, "coord", []harness.Want{{Token: "t", Agent: "missing"}}); len(got) != 0 {
		t.Errorf("an unknown session resolved: %+v", got)
	}
}

func TestHeadlessAdditiveLaunchControls(t *testing.T) {
	t.Run("binary pin in HeadlessArgv and HeadlessLoginArgv", func(t *testing.T) {
		cl := harness.HeadlessFor("claude")
		cx := harness.HeadlessFor("codex")
		if got := cl.HeadlessArgv(harness.HeadlessSpawn{Bin: "/opt/bin/claude", StateDir: "/s"}); got[0] != "/opt/bin/claude" {
			t.Errorf("claude argv[0] = %q, want /opt/bin/claude", got[0])
		}
		if got := cx.HeadlessArgv(harness.HeadlessSpawn{Bin: "/opt/bin/codex", StateDir: "/s"}); got[0] != "/opt/bin/codex" {
			t.Errorf("codex argv[0] = %q, want /opt/bin/codex", got[0])
		}
		login, ok := harness.HeadlessLoginArgv(cl, "/opt/bin/claude")
		if !slices.Equal(login, []string{"/opt/bin/claude", "auth", "status"}) || !ok([]byte(`{"loggedIn":true}`), 0) {
			t.Errorf("claude HeadlessLoginArgv = %v", login)
		}
		// Original HeadlessLogin slice is unchanged when bin is empty.
		orig, _ := harness.HeadlessLoginArgv(cl, "")
		if !slices.Equal(orig, []string{"claude", "auth", "status"}) {
			t.Errorf("claude default HeadlessLoginArgv = %v", orig)
		}
		cxLogin, cxOK := harness.HeadlessLoginArgv(cx, "/opt/bin/codex")
		if !slices.Equal(cxLogin, []string{"/opt/bin/codex", "login", "status"}) || !cxOK(nil, 0) {
			t.Errorf("codex HeadlessLoginArgv = %v", cxLogin)
		}
		ag := harness.HeadlessFor("agy")
		if got := ag.HeadlessArgv(harness.HeadlessSpawn{Bin: "/opt/bin/agy", StateDir: "/s"}); got[0] != "/opt/bin/agy" {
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
		got := cl.HeadlessArgv(harness.HeadlessSpawn{StateDir: "/s", NoMCP: true})
		if !slices.Contains(got, "--strict-mcp-config") || slices.Contains(got, "--mcp-config") {
			t.Errorf("claude NoMCP argv = %v", got)
		}
		// Claude: MCPConfig alone passes --mcp-config <file>.
		got = cl.HeadlessArgv(harness.HeadlessSpawn{StateDir: "/s", MCPConfig: "/etc/mcp.json"})
		if slices.Contains(got, "--strict-mcp-config") || !strings.Contains(strings.Join(got, " "), "--mcp-config /etc/mcp.json") {
			t.Errorf("claude MCPConfig argv = %v", got)
		}
		// Claude: both NoMCP and MCPConfig pass both flags before --permission-mode.
		got = cl.HeadlessArgv(harness.HeadlessSpawn{StateDir: "/s", NoMCP: true, MCPConfig: "/etc/mcp.json"})
		joined := strings.Join(got, " ")
		if !strings.Contains(joined, "--strict-mcp-config --mcp-config /etc/mcp.json --permission-mode") {
			t.Errorf("claude NoMCP+MCPConfig argv = %s", joined)
		}
		// Codex: NoMCP passes -c mcp_servers={}.
		got = cx.HeadlessArgv(harness.HeadlessSpawn{StateDir: "/s", NoMCP: true, MCPConfig: "/etc/mcp.json"})
		if !strings.Contains(strings.Join(got, " "), "-c mcp_servers={}") {
			t.Errorf("codex NoMCP argv = %v", got)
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
		got := strings.Join(cl.HeadlessArgv(s), " ")
		for _, want := range []string{
			"/opt/bin/claude -p",
			"--strict-mcp-config --mcp-config /etc/mcp.json",
			"--disallowedTools WebFetch NotebookEdit --permission-mode dontAsk",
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
		gotSeed := strings.Join(cl.HeadlessArgv(seed), " ")
		for _, want := range []string{
			"/opt/bin/claude -p",
			"--strict-mcp-config --mcp-config /etc/mcp.json",
			"--disallowedTools WebFetch NotebookEdit --settings",
		} {
			if !strings.Contains(gotSeed, want) {
				t.Errorf("claude seed argv lacks %q:\n%s", want, gotSeed)
			}
		}
		for _, forbid := range []string{"Bash(git *)", "WebSearch", "--include-partial-messages"} {
			if strings.Contains(gotSeed, forbid) {
				t.Errorf("claude seed argv must not include ExtraAllowedTools %q:\n%s", forbid, gotSeed)
			}
		}
	})

	t.Run("codex sandbox modes and profile", func(t *testing.T) {
		cx := harness.HeadlessFor("codex")

		// ParseHeadlessSandbox accepts valid modes and rejects unknown ones.
		for _, valid := range []harness.HeadlessSandbox{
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
				name: "default sandbox",
				in:   harness.HeadlessSpawn{StateDir: "/s"},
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
				want: `codex exec --skip-git-repo-check -s workspace-write -p review -c approval_policy="never" -C /s --json -`,
			},
			{
				name: "profile with inherit omits -s",
				in:   harness.HeadlessSpawn{StateDir: "/s", Workspace: "/w", Writable: true, Sandbox: harness.SandboxInherit, Profile: "full-dev"},
				want: `codex exec --skip-git-repo-check -p full-dev -c approval_policy="never" -C /w --add-dir /s --json -`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := strings.Join(cx.HeadlessArgv(tc.in), " ")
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
		gotW := strings.Join(cl.HeadlessArgv(w), " ")
		wantSub := "Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**) Bash(git *)"
		if !strings.Contains(gotW, wantSub) {
			t.Errorf("writable claude argv lacks %q:\n%s", wantSub, gotW)
		}

		// Non-writable does not allow workspace writes or edits.
		ro := w
		ro.Writable = false
		gotRO := strings.Join(cl.HeadlessArgv(ro), " ")
		for _, forbid := range []string{"Write(//w/**)", "Edit(//w/**)"} {
			if strings.Contains(gotRO, forbid) {
				t.Errorf("non-writable claude argv must not include %q:\n%s", forbid, gotRO)
			}
		}

		// Seed launch never allows workspace writes or edits even if Writable is set.
		seed := w
		seed.Seed = true
		gotSeed := strings.Join(cl.HeadlessArgv(seed), " ")
		for _, forbid := range []string{"Write(//w/**)", "Edit(//w/**)"} {
			if strings.Contains(gotSeed, forbid) {
				t.Errorf("seed claude argv must not include %q:\n%s", forbid, gotSeed)
			}
		}

		// Writable without workspace does not emit malformed empty-path rules.
		noWS := w
		noWS.Workspace = ""
		gotNoWS := strings.Join(cl.HeadlessArgv(noWS), " ")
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
				want: `codex exec --skip-git-repo-check -s workspace-write -c approval_policy="never" -C /s -m gpt-6.2-astra -c model_reasoning_effort=high --json -`,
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
				want: `codex exec -C /s fork --skip-git-repo-check -c sandbox_mode="workspace-write" -c approval_policy="never" -m gpt-6.2-astra -c model_reasoning_effort=high --ephemeral --json thread-parent -`,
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
				got := strings.Join(cx.HeadlessArgv(tc.in), " ")
				if got != tc.want {
					t.Errorf("got  %s\nwant %s", got, tc.want)
				}
			})
		}

		// Claude 1-turn cross-model bridge fork retains --resume, --fork-session,
		// --exclude-dynamic-system-prompt-sections, --settings guard hook, and dontAsk.
		bridgeArgv := strings.Join(cl.HeadlessArgv(harness.HeadlessSpawn{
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
		claudeLeafArgv := cl.HeadlessArgv(harness.HeadlessSpawn{
			ForkOf:    "parent-uuid",
			Session:   "child-uuid",
			Ephemeral: true,
			StateDir:  "/s",
			Workspace: "/w",
		})
		if slices.Contains(claudeLeafArgv, "--ephemeral") {
			t.Errorf("claude forked leaf argv must never emit --ephemeral: %v", claudeLeafArgv)
		}
		claudeFork := harness.HeadlessProfileFor("claude").Fork
		if claudeFork == nil || len(claudeFork.ProbeArgs) != 0 || claudeFork.EphemeralLeafForks {
			t.Errorf("claude Fork = %+v, want empty ProbeArgs and EphemeralLeafForks=false", claudeFork)
		}
		codexFork := harness.HeadlessProfileFor("codex").Fork
		if codexFork == nil || len(codexFork.ProbeArgs) != 3 || codexFork.ProbeArgs[0] != "exec" || codexFork.ProbeArgs[1] != "fork" || codexFork.ProbeArgs[2] != "--help" || !codexFork.EphemeralLeafForks {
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

func TestHeadlessProfileNoReadOnlyHeredoc(t *testing.T) {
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
		if got := harness.HeadlessProfileFor(tc.name).NoReadOnlyHeredoc; got != tc.want {
			t.Errorf("HeadlessProfileFor(%q).NoReadOnlyHeredoc = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHeadlessForkSessionExists(t *testing.T) {
	claudeFork := harness.HeadlessProfileFor("claude").Fork
	if claudeFork == nil || claudeFork.SessionExists == nil {
		t.Fatal("claude Fork.SessionExists is nil")
	}
	codexFork := harness.HeadlessProfileFor("codex").Fork
	if codexFork == nil || codexFork.SessionExists == nil {
		t.Fatal("codex Fork.SessionExists is nil")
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
		got := strings.Join(cl.HeadlessArgv(harness.HeadlessSpawn{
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
		want := `claude -p --model claude-opus-4-6 --effort high --resume sess-claude-1 --strict-mcp-config --mcp-config /etc/mcp.json --disallowedTools WebFetch --permission-mode auto --add-dir /s --output-format stream-json --verbose --include-partial-messages --allowedTools Bash(/bin/workflow *) Bash(cd /w *) Read Grep Glob Write(//s/**) Edit(//s/**) Write(//w/**) Edit(//w/**) WebSearch`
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
		readOnly := strings.Join(cx.HeadlessArgv(harness.HeadlessSpawn{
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

		writable := strings.Join(cx.HeadlessArgv(harness.HeadlessSpawn{
			ResumeOf:  "thread-cx-2",
			Writable:  true,
			Ephemeral: true,
			Workspace: "/w",
			StateDir:  "/s",
		}), " ")
		wantWR := `codex exec -C /w --add-dir /s resume --skip-git-repo-check -c sandbox_mode="workspace-write" -c approval_policy="never" --json thread-cx-2 -`
		if writable != wantWR {
			t.Errorf("codex writable resume argv\n got %s\nwant %s", writable, wantWR)
		}
	})

	t.Run("agy resume argv omits --new-project and passes --resume", func(t *testing.T) {
		readOnly := strings.Join(ag.HeadlessArgv(harness.HeadlessSpawn{
			ResumeOf:  "conv-agy-1",
			Model:     "gemini-4-neon-medium",
			Effort:    "high",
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

		writable := strings.Join(ag.HeadlessArgv(harness.HeadlessSpawn{
			ResumeOf:  "conv-agy-2",
			Model:     "gemini-4-neon-medium",
			Effort:    "medium",
			Writable:  true,
			Workspace: "/w",
			StateDir:  "/s",
		}), " ")
		wantWR := `agy --no-server --resume conv-agy-2 --model gemini-4-neon-medium --effort medium --mode auto --sandbox --add-dir /s --output-format stream-json`
		if writable != wantWR {
			t.Errorf("agy writable resume argv\n got %s\nwant %s", writable, wantWR)
		}
	})

	t.Run("profile Resume metadata", func(t *testing.T) {
		clRes := harness.HeadlessProfileFor("claude").Resume
		if clRes == nil || len(clRes.ProbeArgs) != 0 || clRes.CumulativeResumeTokens || !clRes.CumulativeResumeCost || clRes.EphemeralUnresumable {
			t.Errorf("claude HeadlessProfile.Resume = %+v", clRes)
		}
		// EphemeralUnresumable governs both current ephemeral Codex leaf forks and
		// historical journals whose HeadlessStartedData.Ephemeral is true.
		cxRes := harness.HeadlessProfileFor("codex").Resume
		if cxRes == nil || !slices.Equal(cxRes.ProbeArgs, []string{"exec", "resume", "--help"}) || !cxRes.CumulativeResumeTokens || cxRes.CumulativeResumeCost || !cxRes.EphemeralUnresumable {
			t.Errorf("codex HeadlessProfile.Resume = %+v", cxRes)
		}
		agRes := harness.HeadlessProfileFor("agy").Resume
		if agRes == nil || len(agRes.ProbeArgs) != 0 || agRes.CumulativeResumeTokens || agRes.CumulativeResumeCost || agRes.EphemeralUnresumable {
			t.Errorf("agy HeadlessProfile.Resume = %+v", agRes)
		}
		for _, h := range []string{"generic", "pi", "opencode", "unknown"} {
			if got := harness.HeadlessProfileFor(h).Resume; got != nil {
				t.Errorf("HeadlessProfileFor(%q).Resume = %+v, want nil", h, got)
			}
		}
	})
}
