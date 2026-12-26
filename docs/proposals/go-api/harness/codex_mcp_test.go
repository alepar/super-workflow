package harness_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func TestCodexMCPDiscoveryCachingAndLaunchTranslation(t *testing.T) {
	harness.ResetCodexMCPListCache()
	t.Cleanup(harness.ResetCodexMCPListCache)

	cx := harness.HeadlessFor("codex")
	if cx == nil {
		t.Fatal("codex Headless is nil")
	}

	t.Run("cached mcp list --json with profile flag ordering and config mtime invalidation", func(t *testing.T) {
		harness.ResetCodexMCPListCache()
		codexHome := t.TempDir()
		workDir := t.TempDir()
		cfgToml := filepath.Join(codexHome, "config.toml")
		if err := os.WriteFile(cfgToml, []byte("# initial\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		var lastArgv []string
		serverJSON := "WARNING: proceeding without PATH alias\n" +
			`[{"name":"herdr","enabled":true},{"name":"github","enabled":true},{"name":"off_srv","enabled":false},{"name":"dotted.srv","enabled":true}]`

		ctx := harness.LaunchContext{
			Bin: "/opt/bin/codex",
			Dir: workDir,
			Env: []string{"CODEX_HOME=" + codexHome},
			RunCheck: func(argv, _ []string, _ string) ([]byte, int) {
				calls.Add(1)
				lastArgv = slices.Clone(argv)
				return []byte(serverJSON), 0
			},
		}

		req := harness.HeadlessSpawn{
			Bin:      "/opt/bin/codex",
			Profile:  "review",
			NoMCP:    true,
			StateDir: "/s",
		}
		plan1, err := cx.BuildLaunch(ctx, req)
		if err != nil {
			t.Fatalf("BuildLaunch 1: %v", err)
		}
		// -p <profile> MUST precede mcp list --json so profile-layered MCP servers are included.
		wantProbe := []string{"/opt/bin/codex", "-p", "review", "mcp", "list", "--json"}
		if !slices.Equal(lastArgv, wantProbe) {
			t.Fatalf("probe argv = %v, want %v", lastArgv, wantProbe)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		if len(plan1.Unsupported) != 0 {
			t.Fatalf("unexpected Unsupported: %+v", plan1.Unsupported)
		}
		joined := strings.Join(plan1.Argv, " ")
		// Enabled servers disabled in sorted order; already-disabled server omitted; dotted name TOML-quoted.
		for _, want := range []string{
			`-c mcp_servers."dotted.srv".enabled=false`,
			`-c mcp_servers.github.enabled=false`,
			`-c mcp_servers.herdr.enabled=false`,
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("NoMCP argv missing %s:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "off_srv") || strings.Contains(joined, "mcp_servers={}") {
			t.Errorf("NoMCP argv should omit already-disabled server and fallback: %s", joined)
		}

		// Second call with identical (bin, codexHome, dir, profile) hits the cache.
		plan2, err := cx.BuildLaunch(ctx, req)
		if err != nil || !slices.Equal(plan1.Argv, plan2.Argv) {
			t.Fatalf("cached BuildLaunch mismatch: %v vs %v (err=%v)", plan2.Argv, plan1.Argv, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected cache hit (1 call), got %d calls", calls.Load())
		}

		// Updating config.toml mtime invalidates the cache immediately.
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(cfgToml, future, future); err != nil {
			t.Fatal(err)
		}
		serverJSON = `[{"name":"fresh_srv","enabled":true}]`
		plan3, err := cx.BuildLaunch(ctx, req)
		if err != nil {
			t.Fatalf("BuildLaunch after mtime bump: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected cache invalidation on config.toml mtime change (2 calls), got %d", calls.Load())
		}
		if !strings.Contains(strings.Join(plan3.Argv, " "), "-c mcp_servers.fresh_srv.enabled=false") {
			t.Fatalf("updated NoMCP argv = %v", plan3.Argv)
		}
	})

	t.Run("MCPConfig stdio and HTTP TOML translation combined with NoMCP and env indirection", func(t *testing.T) {
		harness.ResetCodexMCPListCache()
		mcpPath := filepath.Join(t.TempDir(), "mcp.json")
		const (
			envSentinel    = "test_sentinel_gamma_env_value"
			headerSentinel = "test_sentinel_remote_header_value"
		)
		raw := `{
			"mcpServers": {
				"gamma": {
					"command": "/usr/local/bin/gamma-mcp",
					"args": ["--port", "8080"],
					"env": {"API_TOKEN": "` + envSentinel + `"},
					"cwd": "/srv/gamma"
				},
				"remote_api": {
					"url": "https://mcp.example.com/v1",
					"headers": {"Authorization": "Bearer ` + headerSentinel + `"}
				},
				"legacy_sse": {
					"type": "sse"
				}
			}
		}`
		if err := os.WriteFile(mcpPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx := harness.LaunchContext{
			Dir: t.TempDir(),
			Env: []string{"CODEX_HOME=" + t.TempDir()},
			RunCheck: func(_ []string, _ []string, _ string) ([]byte, int) {
				// config.toml has "herdr" and "gamma"; NoMCP must disable "herdr" while keeping "gamma" from MCPConfig!
				return []byte(`[{"name":"herdr","enabled":true},{"name":"gamma","enabled":true}]`), 0
			},
		}

		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{
			StateDir:  "/s",
			NoMCP:     true,
			MCPConfig: mcpPath,
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		joined := strings.Join(plan.Argv, " ")
		for _, want := range []string{
			`-c mcp_servers.herdr.enabled=false`,
			`-c mcp_servers.gamma={enabled = true, command = "/usr/local/bin/gamma-mcp", args = ["--port", "8080"], env_vars = ["API_TOKEN"], cwd = "/srv/gamma"}`,
			`-c mcp_servers.remote_api={enabled = true, url = "https://mcp.example.com/v1", env_http_headers = {Authorization = "WF_MCP_HDR_REMOTE_API_0"}}`,
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("argv missing %s:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, envSentinel) || strings.Contains(joined, headerSentinel) {
			t.Fatalf("launch argv leaked credential sentinels:\n%s", joined)
		}
		for _, wantEnv := range []string{
			"API_TOKEN=" + envSentinel,
			"WF_MCP_HDR_REMOTE_API_0=Bearer " + headerSentinel,
		} {
			if !slices.Contains(plan.Env, wantEnv) {
				t.Errorf("plan.Env = %v, missing %q", plan.Env, wantEnv)
			}
		}
		if strings.Contains(joined, "mcp_servers.gamma.enabled=false") {
			t.Errorf("MCPConfig server gamma must not be disabled by NoMCP: %s", joined)
		}
		// legacy_sse without url reports UnsupportedOption{Feature: "mcp-config"}.
		if len(plan.Unsupported) != 1 || plan.Unsupported[0].Feature != "mcp-config" || !strings.Contains(plan.Unsupported[0].Reason, "legacy_sse") {
			t.Fatalf("Unsupported = %+v, want legacy_sse mcp-config warning", plan.Unsupported)
		}
	})

	t.Run("MCPConfig disabled servers across NoMCP false, NoMCP true, and discovery unavailable", func(t *testing.T) {
		harness.ResetCodexMCPListCache()
		mcpPath := filepath.Join(t.TempDir(), "mcp-disabled.json")
		raw := `{
			"mcpServers": {
				"existing": {"disabled": true},
				"unconfigured": {"disabled": true},
				"injected": {"command": "/usr/bin/injected-mcp"}
			}
		}`
		if err := os.WriteFile(mcpPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctxOK := harness.LaunchContext{
			Dir: t.TempDir(),
			Env: []string{"CODEX_HOME=" + t.TempDir()},
			RunCheck: func(_ []string, _ []string, _ string) ([]byte, int) {
				return []byte(`[{"name":"existing","enabled":true},{"name":"keep_me","enabled":true}]`), 0
			},
		}

		// 1. NoMCP: false — "existing" disabled via -c, "unconfigured" omitted so Codex does not fail bootstrap, "keep_me" untouched.
		planFalse, err := cx.BuildLaunch(ctxOK, harness.HeadlessSpawn{
			StateDir:  "/s",
			NoMCP:     false,
			MCPConfig: mcpPath,
		})
		if err != nil {
			t.Fatalf("BuildLaunch(NoMCP=false): %v", err)
		}
		joinedFalse := strings.Join(planFalse.Argv, " ")
		if !strings.Contains(joinedFalse, "-c mcp_servers.existing.enabled=false") {
			t.Fatalf("NoMCP=false argv did not disable configured server 'existing':\n%s", joinedFalse)
		}
		if strings.Contains(joinedFalse, "mcp_servers.unconfigured.enabled=false") {
			t.Fatalf("NoMCP=false argv emitted enabled=false for unconfigured server (crashes codex bootstrap):\n%s", joinedFalse)
		}
		if strings.Contains(joinedFalse, "mcp_servers.keep_me.enabled=false") {
			t.Fatalf("NoMCP=false argv unexpectedly disabled keep_me:\n%s", joinedFalse)
		}
		if !strings.Contains(joinedFalse, `-c mcp_servers.injected={enabled = true, command = "/usr/bin/injected-mcp"}`) {
			t.Fatalf("NoMCP=false argv missing injected server:\n%s", joinedFalse)
		}
		if len(planFalse.Unsupported) != 0 {
			t.Fatalf("NoMCP=false unexpected Unsupported: %+v", planFalse.Unsupported)
		}

		// 2. NoMCP: true — both "existing" and "keep_me" disabled; "injected" kept active.
		planTrue, err := cx.BuildLaunch(ctxOK, harness.HeadlessSpawn{
			StateDir:  "/s",
			NoMCP:     true,
			MCPConfig: mcpPath,
		})
		if err != nil {
			t.Fatalf("BuildLaunch(NoMCP=true): %v", err)
		}
		joinedTrue := strings.Join(planTrue.Argv, " ")
		for _, want := range []string{
			"-c mcp_servers.existing.enabled=false",
			"-c mcp_servers.keep_me.enabled=false",
			`-c mcp_servers.injected={enabled = true, command = "/usr/bin/injected-mcp"}`,
		} {
			if !strings.Contains(joinedTrue, want) {
				t.Errorf("NoMCP=true argv missing %s:\n%s", want, joinedTrue)
			}
		}
		if len(planTrue.Unsupported) != 0 {
			t.Fatalf("NoMCP=true unexpected Unsupported: %+v", planTrue.Unsupported)
		}

		// 3. Discovery unavailable — degrades loudly with Feature: "mcp-config" for both NoMCP=false and NoMCP=true.
		ctxNoProbe := harness.LaunchContext{
			Dir: t.TempDir(),
			Env: []string{"CODEX_HOME=" + t.TempDir()},
		}
		for _, noMCP := range []bool{false, true} {
			planDeg, err := cx.BuildLaunch(ctxNoProbe, harness.HeadlessSpawn{
				StateDir:  "/s",
				NoMCP:     noMCP,
				MCPConfig: mcpPath,
			})
			if err != nil {
				t.Fatalf("BuildLaunch(noProbe, NoMCP=%v): %v", noMCP, err)
			}
			mcpCfgWarns := 0
			for _, u := range planDeg.Unsupported {
				if u.Feature == "mcp-config" {
					mcpCfgWarns++
				}
			}
			if mcpCfgWarns < 2 {
				t.Fatalf("NoMCP=%v without discovery must report mcp-config warnings for disabled entries, got %+v", noMCP, planDeg.Unsupported)
			}
		}
	})

	t.Run("MCPConfig credential hygiene on env collisions and protected launch vars", func(t *testing.T) {
		harness.ResetCodexMCPListCache()
		mcpPath := filepath.Join(t.TempDir(), "mcp-hygiene.json")
		const (
			sentA         = "test_sentinel_conflict_alpha"
			sentB         = "test_sentinel_conflict_beta"
			sentProtected = "test_sentinel_protected_openai_key"
		)
		raw := `{
			"mcpServers": {
				"srv_a": {
					"command": "mcp-a",
					"env": {"SHARED_TOKEN": "` + sentA + `"}
				},
				"srv_b": {
					"command": "mcp-b",
					"env": {"SHARED_TOKEN": "` + sentB + `"}
				},
				"srv_hijack": {
					"command": "mcp-c",
					"env": {"OPENAI_API_KEY": "` + sentProtected + `"}
				}
			}
		}`
		if err := os.WriteFile(mcpPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx := harness.LaunchContext{
			Dir: t.TempDir(),
			Env: []string{"CODEX_HOME=" + t.TempDir()},
			RunCheck: func(_ []string, _ []string, _ string) ([]byte, int) {
				return []byte(`[]`), 0
			},
		}
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{
			StateDir:  "/s",
			MCPConfig: mcpPath,
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		joinedArgv := strings.Join(plan.Argv, " ")
		joinedEnv := strings.Join(plan.Env, " ")
		var reasons strings.Builder
		for _, u := range plan.Unsupported {
			reasons.WriteString(u.Reason)
			reasons.WriteByte('\n')
		}
		for _, s := range []string{sentA, sentB, sentProtected} {
			if strings.Contains(joinedArgv, s) {
				t.Errorf("argv leaked sentinel %q: %s", s, joinedArgv)
			}
			if strings.Contains(reasons.String(), s) {
				t.Errorf("Unsupported diagnostic leaked sentinel %q: %s", s, reasons.String())
			}
		}
		if !slices.Contains(plan.Env, "SHARED_TOKEN="+sentA) {
			t.Errorf("plan.Env missing first server's SHARED_TOKEN: %v", plan.Env)
		}
		if strings.Contains(joinedEnv, sentB) || strings.Contains(joinedEnv, sentProtected) {
			t.Errorf("plan.Env must not include conflicting or protected values: %v", plan.Env)
		}
		if len(plan.Unsupported) != 2 {
			t.Fatalf("expected 2 mcp-config warnings (conflicting srv_b + protected srv_hijack), got %+v", plan.Unsupported)
		}
	})

	t.Run("MCP-scoped tool rules vs built-in rules, MinMCPTools required=true gating, and skills.config", func(t *testing.T) {
		harness.ResetCodexMCPListCache()
		ctx := harness.LaunchContext{
			Dir: t.TempDir(),
			Env: []string{"CODEX_HOME=" + t.TempDir()},
			RunCheck: func(_ []string, _ []string, _ string) ([]byte, int) {
				return []byte(`[{"name":"github","enabled":true},{"name":"srv__v2","enabled":true},{"name":"kill_me","enabled":true}]`), 0
			},
		}

		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{
			StateDir: "/s",
			ExtraAllowedTools: []string{
				"mcp__github__get_issue",
				"mcp__srv__v2__query",
				"Bash(git status)", // built-in -> Unsupported
			},
			DisallowedTools: []string{
				"mcp__github__delete_repo",
				"mcp__kill_me__*", // whole-server wildcard -> enabled=false
				"WebFetch",        // built-in -> Unsupported
			},
			MinMCPTools: map[string]int{
				"github":      2, // active -> emits required=true + min-mcp-tools warning
				"missing_srv": 1, // unconfigured -> MUST NOT emit required=true; emits min-mcp-tools warning
				"kill_me":     1, // disabled by mcp__kill_me__* -> MUST NOT emit required=true; emits warning
			},
			DisabledSkillPaths: []string{"/workspace/skills/heavy/SKILL.md"},
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		joined := strings.Join(plan.Argv, " ")
		for _, want := range []string{
			`-c mcp_servers.kill_me.enabled=false`,
			`-c mcp_servers.github.enabled_tools=["get_issue"]`,
			`-c mcp_servers.srv__v2.enabled_tools=["query"]`,
			`-c mcp_servers.github.disabled_tools=["delete_repo"]`,
			`-c mcp_servers.github.required=true`,
			`-c skills.config=[{path = "/workspace/skills/heavy/SKILL.md", enabled = false}]`,
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("argv missing %s:\n%s", want, joined)
			}
		}
		for _, forbid := range []string{
			"mcp_servers.missing_srv.required=true",
			"mcp_servers.kill_me.required=true",
		} {
			if strings.Contains(joined, forbid) {
				t.Errorf("argv must not emit %s (would crash codex bootstrap): %s", forbid, joined)
			}
		}

		// Verify Unsupported contains: 1 allowed-tools (Bash), 1 disallowed-tools (WebFetch), and 3 min-mcp-tools warnings.
		counts := map[string]int{}
		for _, u := range plan.Unsupported {
			counts[u.Feature]++
		}
		if counts["allowed-tools"] != 1 || counts["disallowed-tools"] != 1 || counts["min-mcp-tools"] != 3 {
			t.Fatalf("Unsupported feature counts = %v (full: %+v)", counts, plan.Unsupported)
		}
	})

	t.Run("ToolPrefixKey hashes only prompt-prefix-affecting knobs per harness", func(t *testing.T) {
		cl := harness.HeadlessFor("claude")
		ag := harness.HeadlessFor("agy")

		// Built-in AllowedTools do not alter prompt tool prefix on Claude, Codex, or agy.
		builtinOnly := harness.HeadlessToolPolicy{AllowedTools: []string{"Bash(git *)"}}
		for _, h := range []harness.Headless{cl, cx, ag} {
			if got := h.ToolPrefixKey(builtinOnly); got != "" {
				t.Errorf("ToolPrefixKey(builtin AllowedTools) = %q, want empty", got)
			}
		}

		// Built-in DisallowedTools alter Claude and agy, but NOT Codex (Codex ignores built-in tool rules).
		builtinDeny := harness.HeadlessToolPolicy{DisallowedTools: []string{"WebFetch"}}
		if cl.ToolPrefixKey(builtinDeny) == "" || ag.ToolPrefixKey(builtinDeny) == "" {
			t.Error("Claude and agy must include DisallowedTools in ToolPrefixKey")
		}
		if got := cx.ToolPrefixKey(builtinDeny); got != "" {
			t.Errorf("Codex ToolPrefixKey must ignore unsupported built-in DisallowedTools, got %q", got)
		}

		// MCP-scoped AllowedTools and DisallowedTools alter Codex's prompt tool prefix.
		mcpRules := harness.HeadlessToolPolicy{
			NoMCP:           true,
			MCPConfig:       "/etc/mcp.json",
			AllowedTools:    []string{"mcp__github__get_issue"},
			DisallowedTools: []string{"mcp__herdr__*"},
		}
		cxKey := cx.ToolPrefixKey(mcpRules)
		if !strings.Contains(cxKey, "no-mcp") || !strings.Contains(cxKey, "mcp-config=") ||
			!strings.Contains(cxKey, "allowed-tools=") || !strings.Contains(cxKey, "disallowed-tools=") {
			t.Fatalf("Codex ToolPrefixKey(mcpRules) = %q", cxKey)
		}
		// agy ignores NoMCP and MCPConfig in ToolPrefixKey because agy CLI has neither flag.
		if got := ag.ToolPrefixKey(harness.HeadlessToolPolicy{NoMCP: true, MCPConfig: "/etc/mcp.json"}); got != "" {
			t.Errorf("agy ToolPrefixKey(NoMCP+MCPConfig) = %q, want empty", got)
		}

		// Codex includes DisabledSkillPaths in ToolPrefixKey and ignores BuiltinTools / NoSkills.
		if got := cx.ToolPrefixKey(harness.HeadlessToolPolicy{BuiltinTools: []string{"Read"}, NoSkills: true}); got != "" {
			t.Errorf("Codex ToolPrefixKey(BuiltinTools+NoSkills) = %q, want empty", got)
		}
		cxSkillKey := cx.ToolPrefixKey(harness.HeadlessToolPolicy{DisabledSkillPaths: []string{"/ws/b/SKILL.md", "/ws/a/SKILL.md"}})
		if !strings.Contains(cxSkillKey, `disable-skills=["/ws/a/SKILL.md","/ws/b/SKILL.md"]`) {
			t.Errorf("Codex ToolPrefixKey(DisabledSkillPaths) = %q", cxSkillKey)
		}
	})

	t.Run("Codex BuiltinTools and NoSkills report UnsupportedOption", func(t *testing.T) {
		plan, err := cx.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
			StateDir:     "/s",
			BuiltinTools: []string{"Read", "Grep"},
			NoSkills:     true,
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		seen := map[string]bool{}
		for _, u := range plan.Unsupported {
			seen[u.Feature] = true
		}
		if !seen["builtin-tools"] || !seen["no-skills"] {
			t.Fatalf("expected builtin-tools and no-skills UnsupportedOption, got %+v", plan.Unsupported)
		}
	})
}
