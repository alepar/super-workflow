package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

type decodedAgySettings struct {
	AgentMode   *string `json:"agentMode"`
	Permissions *struct {
		Allow []string `json:"allow"`
		Deny  []string `json:"deny"`
	} `json:"permissions"`
}

func decodeSettingsArg(t *testing.T, argv []string) (decodedAgySettings, bool) {
	t.Helper()
	i := slices.Index(argv, "--settings")
	if i < 0 {
		return decodedAgySettings{}, false
	}
	if i+1 >= len(argv) {
		t.Fatalf("--settings at end of argv: %v", argv)
	}
	var s decodedAgySettings
	if err := json.Unmarshal([]byte(argv[i+1]), &s); err != nil {
		t.Fatalf("unmarshal --settings %q: %v", argv[i+1], err)
	}
	return s, true
}

func agyBuildArgv(t *testing.T, ag harness.Headless, s harness.HeadlessSpawn) []string {
	t.Helper()
	plan, err := ag.BuildLaunch(harness.LaunchContext{}, s)
	if err != nil {
		t.Fatalf("BuildLaunch(%+v): %v", s, err)
	}
	return plan.Argv
}

func TestAgyHeadlessArgv(t *testing.T) {
	ag := harness.HeadlessFor("agy")
	if ag == nil {
		t.Fatal("agy has no Headless implementation")
	}
	if got := ag.EnvSpec().LoginHomeVar; got != "" {
		t.Errorf("agy.EnvSpec().LoginHomeVar = %q, want empty", got)
	}

	t.Run("empty HeadlessSpawn defaults to unsandboxed auto mode and emits no malformed rules or -p", func(t *testing.T) {
		argv := agyBuildArgv(t, ag, harness.HeadlessSpawn{})
		want := []string{"agy", "--no-server", "--new-project", "--mode", "auto", "--dangerously-skip-permissions", "--output-format", "stream-json"}
		if !slices.Equal(argv, want) {
			t.Fatalf("got  %v\nwant %v", argv, want)
		}
		if _, ok := decodeSettingsArg(t, argv); ok {
			t.Fatalf("empty HeadlessSpawn unexpectedly emitted --settings: %v", argv)
		}
	})

	t.Run("model inherit omitted, canonical and effort emitted, unsupported flags reported and fork refused", func(t *testing.T) {
		if _, err := ag.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{ForkOf: "parent-id"}); err == nil {
			t.Fatal("BuildLaunch with ForkOf must fail on agy")
		}
		if _, err := ag.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{Seed: true}); err == nil {
			t.Fatal("BuildLaunch with Seed must fail on agy")
		}
		plan, err := ag.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
			Model:     "inherit",
			Effort:    "high",
			Session:   "ignored-session",
			NoMCP:     true,
			MCPConfig: "/etc/mcp.json",
			Profile:   "ignored-profile",
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		inheritArgv := plan.Argv
		if slices.Contains(inheritArgv, "--model") || slices.Contains(inheritArgv, "-p") || slices.Contains(inheritArgv, "--print") {
			t.Fatalf("inherit argv leaked unexpected flags: %v", inheritArgv)
		}
		if !strings.Contains(strings.Join(inheritArgv, " "), "--effort high") {
			t.Fatalf("inherit argv missing --effort high: %v", inheritArgv)
		}
		if len(plan.Unsupported) != 3 {
			t.Fatalf("plan.Unsupported = %+v, want 3 unsupported options (no-mcp, mcp-config, profile)", plan.Unsupported)
		}

		noEffortArgv := agyBuildArgv(t, ag, harness.HeadlessSpawn{Model: "gemini-4-carbon-high"})
		if !strings.Contains(strings.Join(noEffortArgv, " "), "--model gemini-4-carbon-high") || slices.Contains(noEffortArgv, "--effort") {
			t.Fatalf("canonical model without effort argv: %v", noEffortArgv)
		}

		canonArgv := agyBuildArgv(t, ag, harness.HeadlessSpawn{Model: "gemini-4-carbon-high", Effort: "xhigh"})
		if !strings.Contains(strings.Join(canonArgv, " "), "--model gemini-4-carbon-high --effort xhigh") {
			t.Fatalf("canonical model + effort argv: %v", canonArgv)
		}
	})

	t.Run("read-mostly disjoint vs nested StateDir permissions and explicit agentMode under confined sandbox", func(t *testing.T) {
		// Disjoint Workspace and StateDir under SandboxWorkspaceWrite: sets "agentMode":"" and denies workspace write_file/edit_file explicitly.
		disjoint := agyBuildArgv(t, ag, harness.HeadlessSpawn{
			Workspace:         "/repo",
			StateDir:          "/state",
			WF:                "/bin/wf",
			Sandbox:           harness.SandboxWorkspaceWrite,
			ExtraAllowedTools: []string{"command(git status)"},
			DisallowedTools:   []string{"mcp(ext/*)"},
		})
		if slices.Contains(disjoint, "--mode") || slices.Contains(disjoint, "-p") {
			t.Fatalf("read-mostly argv must omit --mode and -p: %v", disjoint)
		}
		ds, ok := decodeSettingsArg(t, disjoint)
		if !ok || ds.Permissions == nil {
			t.Fatalf("missing --settings permissions in %v", disjoint)
		}
		if ds.AgentMode == nil || *ds.AgentMode != "" {
			t.Errorf("disjoint read-mostly must set agentMode=\"\", got %v", ds.AgentMode)
		}
		wantAllow := []string{
			"command(/bin/wf)",
			"read_file(/repo/**)",
			"read_file(/state/**)",
			"write_file(/state/**)",
			"edit_file(/state/**)",
			"command(git status)",
		}
		wantDeny := []string{
			"write_file(/repo/**)",
			"write_file(/repo)",
			"edit_file(/repo/**)",
			"edit_file(/repo)",
			"mcp(ext/*)",
		}
		if !slices.Equal(ds.Permissions.Allow, wantAllow) {
			t.Errorf("disjoint allow\n got %v\nwant %v", ds.Permissions.Allow, wantAllow)
		}
		if !slices.Equal(ds.Permissions.Deny, wantDeny) {
			t.Errorf("disjoint deny\n got %v\nwant %v", ds.Permissions.Deny, wantDeny)
		}

		// Nested StateDir inside Workspace (/repo/.wf inside /repo): omits
		// workspace-wide write_file/edit_file deny so Deny > Allow does not
		// block StateDir writes, and explicitly sets "agentMode":"" so agy
		// runs in Default (request-review) mode rather than Auto.
		for _, nestedState := range []string{"/repo/.wf", "/repo"} {
			nested := agyBuildArgv(t, ag, harness.HeadlessSpawn{
				Workspace:       "/repo",
				StateDir:        nestedState,
				WF:              "/bin/wf",
				Sandbox:         harness.SandboxWorkspaceWrite,
				DisallowedTools: []string{"mcp(ext/*)"},
			})
			ns, ok := decodeSettingsArg(t, nested)
			if !ok || ns.Permissions == nil {
				t.Fatalf("nested (%s): missing --settings permissions", nestedState)
			}
			if ns.AgentMode == nil || *ns.AgentMode != "" {
				t.Errorf("nested (%s) must explicitly set agentMode=\"\", got %v", nestedState, ns.AgentMode)
			}
			if !slices.Equal(ns.Permissions.Deny, []string{"mcp(ext/*)"}) {
				t.Errorf("nested (%s) deny = %v, want only explicit DisallowedTools", nestedState, ns.Permissions.Deny)
			}
		}

		// Sibling prefix (/repo/.wf vs /repo-other) is NOT nested and still denies /repo-other.
		sibling := agyBuildArgv(t, ag, harness.HeadlessSpawn{
			Workspace: "/repo-other",
			StateDir:  "/repo/.wf",
			Sandbox:   harness.SandboxWorkspaceWrite,
		})
		ss, ok := decodeSettingsArg(t, sibling)
		if !ok || ss.Permissions == nil || ss.AgentMode == nil || *ss.AgentMode != "" || !slices.Contains(ss.Permissions.Deny, "write_file(/repo-other/**)") {
			t.Errorf("sibling prefix should set agentMode=\"\" and deny /repo-other: %+v", ss)
		}
	})

	t.Run("writable and sandbox modes", func(t *testing.T) {
		// Writable default (unsandboxed) omits --sandbox and --settings when no extra allow/deny rules are given.
		w := agyBuildArgv(t, ag, harness.HeadlessSpawn{
			Workspace: "/w",
			StateDir:  "/s",
			WF:        "/bin/wf",
			Writable:  true,
		})
		if _, hasSettings := decodeSettingsArg(t, w); hasSettings {
			t.Errorf("writable without extra tools should omit --settings: %v", w)
		}
		if !strings.Contains(strings.Join(w, " "), "--mode auto --dangerously-skip-permissions --add-dir /s") || slices.Contains(w, "--sandbox") {
			t.Errorf("writable default argv = %v", w)
		}

		// Non-writable default (unsandboxed) also runs with --mode auto --dangerously-skip-permissions and preserves ExtraAllowedTools/DisallowedTools.
		roDefault := agyBuildArgv(t, ag, harness.HeadlessSpawn{
			Workspace:         "/w",
			StateDir:          "/s",
			ExtraAllowedTools: []string{"command(make)"},
			DisallowedTools:   []string{"command(rm)"},
		})
		if !strings.Contains(strings.Join(roDefault, " "), "--mode auto --dangerously-skip-permissions --add-dir /s") || slices.Contains(roDefault, "--sandbox") {
			t.Errorf("non-writable default argv = %v", roDefault)
		}
		rods, ok := decodeSettingsArg(t, roDefault)
		if !ok || rods.AgentMode != nil || rods.Permissions == nil || !slices.Equal(rods.Permissions.Allow, []string{"command(make)"}) || !slices.Equal(rods.Permissions.Deny, []string{"command(rm)"}) {
			t.Errorf("non-writable default --settings = %+v (ok=%v)", rods, ok)
		}

		// Writable with ExtraAllowedTools and DisallowedTools passes both in --settings with nil AgentMode.
		wTools := agyBuildArgv(t, ag, harness.HeadlessSpawn{
			Workspace:         "/w",
			StateDir:          "/s",
			Writable:          true,
			ExtraAllowedTools: []string{"command(make)"},
			DisallowedTools:   []string{"command(rm)"},
		})
		ws, ok := decodeSettingsArg(t, wTools)
		if !ok || ws.AgentMode != nil || ws.Permissions == nil || !slices.Equal(ws.Permissions.Allow, []string{"command(make)"}) || !slices.Equal(ws.Permissions.Deny, []string{"command(rm)"}) {
			t.Errorf("writable --settings = %+v (ok=%v)", ws, ok)
		}

		// SandboxWorkspaceWrite passes --sandbox and omits --dangerously-skip-permissions.
		wWS := agyBuildArgv(t, ag, harness.HeadlessSpawn{Writable: true, Sandbox: harness.SandboxWorkspaceWrite})
		if !slices.Contains(wWS, "--sandbox") || slices.Contains(wWS, "--dangerously-skip-permissions") {
			t.Errorf("SandboxWorkspaceWrite should include --sandbox and omit --dangerously-skip-permissions: %v", wWS)
		}

		// SandboxReadOnly forces read-mostly confinement (including agentMode="") even when Writable is true.
		ro := agyBuildArgv(t, ag, harness.HeadlessSpawn{
			Workspace: "/w",
			StateDir:  "/s",
			WF:        "/bin/wf",
			Writable:  true,
			Sandbox:   harness.SandboxReadOnly,
		})
		if slices.Contains(ro, "--mode") || !slices.Contains(ro, "--sandbox") || slices.Contains(ro, "--dangerously-skip-permissions") {
			t.Errorf("SandboxReadOnly must omit --mode auto/--dangerously-skip-permissions and keep --sandbox: %v", ro)
		}
		ros, ok := decodeSettingsArg(t, ro)
		if !ok || ros.AgentMode == nil || *ros.AgentMode != "" || ros.Permissions == nil || !slices.Contains(ros.Permissions.Deny, "write_file(/w/**)") {
			t.Errorf("SandboxReadOnly must enforce agentMode=\"\" and read-mostly deny rules: %+v", ros)
		}

		// SandboxInherit omits both --sandbox and --dangerously-skip-permissions.
		inhW := agyBuildArgv(t, ag, harness.HeadlessSpawn{Writable: true, Sandbox: harness.SandboxInherit})
		if slices.Contains(inhW, "--sandbox") || slices.Contains(inhW, "--dangerously-skip-permissions") || !slices.Contains(inhW, "--mode") {
			t.Errorf("SandboxInherit writable argv = %v", inhW)
		}
		inhRO := agyBuildArgv(t, ag, harness.HeadlessSpawn{Workspace: "/w", StateDir: "/s", Sandbox: harness.SandboxInherit})
		if slices.Contains(inhRO, "--sandbox") || slices.Contains(inhRO, "--dangerously-skip-permissions") || slices.Contains(inhRO, "--mode") {
			t.Errorf("SandboxInherit read-only argv = %v", inhRO)
		}

		// SandboxOff and SandboxDangerFullAccess emit --mode auto --dangerously-skip-permissions, omit --sandbox, and never emit literal mode names.
		for _, mode := range []harness.HeadlessSandbox{harness.SandboxOff, harness.SandboxDangerFullAccess} {
			got := agyBuildArgv(t, ag, harness.HeadlessSpawn{Writable: true, Sandbox: mode})
			if slices.Contains(got, "--sandbox") || !slices.Contains(got, "--dangerously-skip-permissions") || strings.Contains(strings.Join(got, " "), "danger-full-access") {
				t.Errorf("sandbox mode %q argv = %v", mode, got)
			}
		}
	})
}

func TestAgySubscriptionLogin(t *testing.T) {
	loginSpec := harness.HeadlessFor("agy").LoginCheck("")
	login := loginSpec.LoggedIn
	sub := loginSpec.SubscriptionOK
	if sub == nil {
		t.Fatal("agy SubscriptionOK is nil")
	}
	cases := []struct {
		name      string
		out       string
		exit      int
		wantLogin bool
		wantSub   bool
	}{
		{"clean google oauth", "Signed in as alice@example.com (Google OAuth).\n", 0, true, true},
		{"crlf", "Signed in as alice@example.com (Google OAuth).\r\n", 0, true, true},
		{"leading and trailing warnings", "WARN: keyring fallback\n  Signed in as alice@example.com (Google OAuth).  \nDone.\n", 0, true, true},
		{"non-oauth method", "Signed in as alice@example.com (ADC).\n", 0, true, false},
		{"no auth method suffix", "Signed in as alice@example.com.\n", 0, true, false},
		{"empty account", "Signed in as  (Google OAuth).\n", 0, true, false},
		{"whitespace-only account", "Signed in as    (Google OAuth).\n", 0, true, false},
		{"extra trailing text", "Signed in as alice@example.com (Google OAuth). override\n", 0, true, false},
		{"empty output zero exit", "", 0, true, false},
		{"nonzero exit with oauth line", "Signed in as alice@example.com (Google OAuth).\n", 1, false, false},
		{"signed out", "Not signed in.\n", 1, false, false},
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

func TestAgyCheckVersion(t *testing.T) {
	check := harness.HeadlessFor("agy").CheckVersion
	for _, valid := range []string{
		"1.6.0\n",
		"1.6.0\r\n",
		"1.6.1\n",
		"1.7.0\n",
		"2.0.0\n",
		"v1.6.0\n",
		"1.6.0+20261218\n",
		"1.6.1-rc.1\n",
		"agy 1.6.0\n",
		"agy version 1.6.2 (linux/amd64)\n",
		"\n  1.6.0  \n",
	} {
		if err := check([]byte(valid), 0); err != nil {
			t.Errorf("CheckVersion(%q, 0) = %v, want nil", valid, err)
		}
	}

	for _, bad := range []struct {
		name string
		out  string
		exit int
	}{
		{"1.5.22", "1.5.22\n", 0},
		{"1.5.31", "1.5.31\n", 0},
		{"1.6.0 prerelease", "1.6.0-rc.1\n", 0},
		{"0.9.9", "0.9.9\n", 0},
		{"agy 1.5.31", "agy 1.5.31\n", 0},
		{"nonzero exit on 1.6.0", "1.6.0\n", 1},
		{"empty output", "", 0},
		{"whitespace only", "   \n", 0},
		{"unparseable word", "unknown\n", 0},
		{"agy dev", "agy dev\n", 0},
		{"two components only", "1.6\n", 0},
		{"four components", "1.6.0.1\n", 0},
		{"leading zero", "01.6.0\n", 0},
		{"non-digit patch", "1.6.x\n", 0},
		{"dangling hyphen", "1.6.0-\n", 0},
		{"dangling plus", "1.6.0+\n", 0},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if err := check([]byte(bad.out), bad.exit); err == nil || !strings.Contains(err.Error(), "1.6.0 or newer is required") {
				t.Errorf("CheckVersion(%q, %d) = %v, want 1.6.0 refusal", bad.out, bad.exit, err)
			}
		})
	}
}

func TestAgyHeadlessCheckModel(t *testing.T) {
	check := harness.HeadlessFor("agy").ValidateModel
	for _, ok := range []string{"inherit", "gemini-4-hydrogen-low", "gemini-4-neon-medium", "gemini-4-carbon-high"} {
		if err := check(ok); err != nil {
			t.Errorf("ValidateModel(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", " ", "gemini-4 high", "gemini\t4", "gemini\n4", "gemini\x7f4", "flash_lite", "flash", "pro"} {
		if err := check(bad); err == nil {
			t.Errorf("ValidateModel(%q) = nil, want error", bad)
		}
	}
	// Interactive agy.Models().Check remains untouched for invoke_subagent mode.
	mc := harness.For("agy").Models().Check
	for _, tier := range []string{"inherit", "flash_lite", "flash", "pro"} {
		if err := mc(tier); err != nil {
			t.Errorf("interactive agy.CheckModel(%q) = %v, want nil", tier, err)
		}
	}
	if err := mc("gemini-4-neon-medium"); err == nil || !strings.Contains(err.Error(), "inherit, flash_lite, flash, pro") {
		t.Errorf("interactive agy.CheckModel(canonical) = %v, want tier-only refusal", err)
	}
}

func TestAgyHeadlessReadAndReadTail(t *testing.T) {
	hl := harness.HeadlessFor("agy")
	read := hl.ReadStream
	readTail := hl.ReadTail

	const (
		agyInit          = `{"event":"init","init":{"conversation_id":"c1","model":"gemini-4-neon-medium","permission_mode":"request-review"}}`
		agyInitObjModel  = `{"event":"init","init":{"model":{"id":"gemini-4-carbon-high","name":"Gemini 4 Carbon"}}}`
		agyTool0Active   = `{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"go test ./..."}}}}`
		agyTool0DoneNull = `{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":null},"usage":{"input_tokens":100,"output_tokens":30,"thinking_tokens":10,"cache_read_tokens":400,"total_tokens":130}}}`
		agyMsg1DeltaA    = `{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Tests "}}`
		agyMsg1DeltaB    = `{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"passed.\nAll green.","usage":{"input_tokens":50,"output_tokens":20,"thinking_tokens":5,"cache_read_tokens":500,"total_tokens":70}}}`
		agySuccess       = `{"event":"result","result":{"status":"SUCCESS","response":"Final authoritative response.\nDone.","num_turns":2,"usage":{"input_tokens":150,"output_tokens":50,"thinking_tokens":15,"cache_read_tokens":900,"total_tokens":200}}}`
		agyDeniedOne     = `{"event":"result","result":{"status":"SUCCESS","response":"I could not write.","num_turns":1,"denied_actions":[{"action":"write_file","display_name":"write_file(/w/main.go)"}],"usage":{"input_tokens":80,"output_tokens":25,"thinking_tokens":5,"cache_read_tokens":0,"total_tokens":105}}}`
		agyDeniedMany    = `{"event":"result","result":{"status":"SUCCESS","denied_actions":[{"action":"run_command"},{"action":"write_file","display_name":"write_file(/w/a)"},{"action":"edit_file","display_name":"edit_file(/w/b)"}]}}`
		agyErrMsg        = `{"event":"result","result":{"status":"ERROR","error":"rate limit exceeded\ntry later","finished_reason":"error"}}`
		agyErrReasonOnly = `{"event":"result","result":{"status":"ERROR","finished_reason":"print_timeout"}}`
		agyUnknownStatus = `{"event":"result","result":{"status":"ABORTED"}}`
	)

	cases := map[string]struct {
		lines []string
		want  harness.HeadlessReading
	}{
		"normal SUCCESS turn with step 0 tool, deltas, result override and usage": {
			lines: []string{agyInit, agyTool0Active, agyTool0DoneNull, agyMsg1DeltaA, agyMsg1DeltaB, agySuccess},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndTurn,
				LastTool:        `run_command {"CommandLine":"go test ./..."}`,
				LastMessage:     "Final authoritative response. Done.",
				Tokens:          200,
				Session:         "c1",
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:              150,
					OutputTokens:             50,
					CacheReadTokens:          900,
					ReasoningTokens:          15,
					TotalTokens:              200,
					FirstTurnInputTokens:     100,
					FirstTurnCacheReadTokens: 400,
					LastTurnContextTokens:    550,
					UnpricedTurns:            2,
					Model:                    "gemini-4-neon-medium",
					Harness:                  "agy",
				},
			},
		},
		"SUCCESS with single denied_actions entry maps to HeadlessEndError": {
			lines: []string{agyInitObjModel, agyTool0Active, agyDeniedOne},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndError,
				Detail:          "denied: write_file(/w/main.go)",
				LastTool:        `run_command {"CommandLine":"go test ./..."}`,
				LastMessage:     "I could not write.",
				Tokens:          105,
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:           80,
					OutputTokens:          25,
					ReasoningTokens:       5,
					TotalTokens:           105,
					FirstTurnInputTokens:  80,
					LastTurnContextTokens: 80,
					UnpricedTurns:         1,
					Model:                 "gemini-4-carbon-high",
					Harness:               "agy",
				},
			},
		},
		"SUCCESS with multiple denied_actions formats count without strings.Join": {
			lines: []string{agyInit, agyDeniedMany},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndError,
				Detail:          "denied: run_command (+2 more)",
				Session:         "c1",
				ResponseStarted: true,
			},
		},
		"ERROR result uses error text and preserves step usage": {
			lines: []string{agyInit, agyMsg1DeltaA, agyMsg1DeltaB, agyErrMsg},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndError,
				Detail:          "rate limit exceeded try later",
				LastMessage:     "Tests passed. All green.",
				Tokens:          70,
				Session:         "c1",
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:              50,
					OutputTokens:             20,
					CacheReadTokens:          500,
					ReasoningTokens:          5,
					TotalTokens:              70,
					FirstTurnInputTokens:     50,
					FirstTurnCacheReadTokens: 500,
					LastTurnContextTokens:    550,
					UnpricedTurns:            1,
					Model:                    "gemini-4-neon-medium",
					Harness:                  "agy",
				},
			},
		},
		"ERROR result falls back to finished_reason": {
			lines: []string{agyInit, agyErrReasonOnly},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndError,
				Detail:          "print_timeout",
				Session:         "c1",
				ResponseStarted: true,
			},
		},
		"unknown result status fails closed": {
			lines: []string{agyInit, agyUnknownStatus},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndError,
				Detail:          "ABORTED",
				Session:         "c1",
				ResponseStarted: true,
			},
		},
		"mid-turn crash deduplicates step_index usage across ACTIVE and DONE": {
			lines: []string{
				agyInit,
				`{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","usage":{"input_tokens":999,"output_tokens":999}}}`,
				agyTool0DoneNull,
				agyMsg1DeltaA,
				agyMsg1DeltaB,
				"non-json noise",
				`{"event":"step_update"`,
			},
			want: harness.HeadlessReading{
				End:             harness.HeadlessEndNone,
				LastTool:        "run_command",
				LastMessage:     "Tests passed. All green.",
				Tokens:          200,
				Session:         "c1",
				ResponseStarted: true,
				Usage: harness.Usage{
					InputTokens:              150,
					OutputTokens:             50,
					CacheReadTokens:          900,
					ReasoningTokens:          15,
					TotalTokens:              200,
					FirstTurnInputTokens:     100,
					FirstTurnCacheReadTokens: 400,
					LastTurnContextTokens:    550,
					UnpricedTurns:            2,
					Model:                    "gemini-4-neon-medium",
					Harness:                  "agy",
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := stream(t, tc.lines...)
			if got := read(p); got != tc.want {
				t.Errorf("ReadStream:\n got %+v\nwant %+v", got, tc.want)
			}
			wantTail := harness.HeadlessReading{
				End:             tc.want.End,
				Detail:          tc.want.Detail,
				ResetsAt:        tc.want.ResetsAt,
				LastTool:        tc.want.LastTool,
				LastMessage:     tc.want.LastMessage,
				ResponseStarted: tc.want.ResponseStarted,
			}
			if gotTail := readTail(p); gotTail != wantTail {
				t.Errorf("ReadTailStream:\n got %+v\nwant %+v", gotTail, wantTail)
			}
		})
	}

	absent := filepath.Join(t.TempDir(), "absent.stdout")
	if got := read(absent); got != (harness.HeadlessReading{}) {
		t.Errorf("missing ReadStream = %+v", got)
	}
	if got := readTail(absent); got != (harness.HeadlessReading{}) {
		t.Errorf("missing ReadTailStream = %+v", got)
	}

	t.Run(">256KiB tail fallback rescans when LastTool fell outside window, and O(1) allocs when inside", func(t *testing.T) {
		huge := strings.Repeat("x", 300<<10)
		pRescan := stream(t,
			agyInit,
			agyTool0Active,
			`{"event":"result","result":{"status":"SUCCESS","response":"`+huge+`"}}`,
		)
		gotRescan := readTail(pRescan)
		if gotRescan.End != harness.HeadlessEndTurn || gotRescan.LastTool != `run_command {"CommandLine":"go test ./..."}` || gotRescan.Tokens != 0 || !gotRescan.Usage.IsZero() {
			t.Fatalf(">256KiB rescan ReadTailStream = %+v", gotRescan)
		}

		// Bounded O(1) allocs when LastTool is inside the 256 KiB tail window.
		padChunk := strings.Repeat("p", 4096)
		padLine := `{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"thinking","text_delta":"` + padChunk + `"}}`
		build := func(n int) string {
			lines := make([]string, 0, n+3)
			lines = append(lines, agyInit, agyMsg1DeltaB)
			for range n {
				lines = append(lines, padLine)
			}
			lines = append(lines, agyTool0Active)
			return stream(t, lines...)
		}
		p512K := build(120)
		p4M := build(960)
		wantTail := harness.HeadlessReading{LastTool: `run_command {"CommandLine":"go test ./..."}`, ResponseStarted: true}
		if got := readTail(p4M); got != wantTail {
			t.Fatalf("4MiB ReadTailStream = %+v, want %+v", got, wantTail)
		}
		a512 := testing.AllocsPerRun(5, func() {
			if r := readTail(p512K); r != wantTail {
				t.Fatal(r)
			}
		})
		a4M := testing.AllocsPerRun(5, func() {
			if r := readTail(p4M); r != wantTail {
				t.Fatal(r)
			}
		})
		if a4M > a512*1.25+16 {
			t.Fatalf("agy ReadTailStream allocs scaled with file size: 512KiB=%.1f vs 4MiB=%.1f", a512, a4M)
		}
		// Ensure unused os import is kept clean if needed
		if _, err := os.Stat(p4M); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ResponseStarted and HasResponse", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
			want bool
		}{
			{"empty", "", false},
			{"init only", agyInit + "\n", false},
			{"step_update nil payload", agyInit + "\n" + `{"event":"step_update"}` + "\n", false},
			{"partial truncated step_update", agyInit + "\n" + `{"event":"step_update","step_update":{"step_type":"thinking"`, false},
			{"step_update tool", agyInit + "\n" + agyTool0Active + "\n", true},
			{"step_update tool empty name", agyInit + "\n" + `{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"tool"}}` + "\n", true},
			{"step_update agent_response", agyInit + "\n" + agyMsg1DeltaA + "\n", true},
			{"step_update thinking", agyInit + "\n" + `{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"thinking"}}` + "\n", true},
			{"step_update thought", agyInit + "\n" + `{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"thought"}}` + "\n", true},
			{"step_update unknown with text_delta", agyInit + "\n" + `{"event":"step_update","step_update":{"step_type":"other","text_delta":"hi"}}` + "\n", true},
			{"step_update unknown with usage", agyInit + "\n" + `{"event":"step_update","step_update":{"step_type":"other","usage":{"input_tokens":10}}}` + "\n", true},
			{"result nil payload", agyInit + "\n" + `{"event":"result"}` + "\n", false},
			{"result event", agyInit + "\n" + agySuccess + "\n", true},
		} {
			p := filepath.Join(t.TempDir(), "agy.stdout")
			if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			full := read(p)
			tail := readTail(p)
			if full.ResponseStarted != tc.want || full.HasResponse() != tc.want {
				t.Errorf("%s (ReadStream): ResponseStarted=%v HasResponse=%v, want %v", tc.name, full.ResponseStarted, full.HasResponse(), tc.want)
			}
			if tail.ResponseStarted != tc.want || tail.HasResponse() != tc.want {
				t.Errorf("%s (ReadTailStream): ResponseStarted=%v HasResponse=%v, want %v", tc.name, tail.ResponseStarted, tail.HasResponse(), tc.want)
			}
		}
	})

	t.Run("mid-session cache drop flagging and multi-turn result-only guard", func(t *testing.T) {
		pDrop := stream(t,
			agyInit,
			`{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"tool","tool_name":"run_command","usage":{"input_tokens":200,"output_tokens":20,"cache_read_tokens":10000,"total_tokens":220}}}`,
			`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"run_command","usage":{"input_tokens":6200,"output_tokens":30,"cache_read_tokens":3000,"total_tokens":6230}}}`,
			`{"event":"step_update","step_update":{"state":"DONE","step_type":"agent_response","text_delta":"done","usage":{"input_tokens":6500,"output_tokens":40,"cache_read_tokens":3100,"total_tokens":6540}}}`,
			`{"event":"result","result":{"status":"SUCCESS","response":"done","num_turns":3,"usage":{"input_tokens":12900,"output_tokens":90,"cache_read_tokens":16100,"total_tokens":12990}}}`,
		)
		got := read(pDrop)
		if got.Usage.FirstTurnInputTokens != 200 || got.Usage.FirstTurnCacheReadTokens != 10000 ||
			got.Usage.LastTurnContextTokens != 9600 || got.Usage.CacheDropCount != 1 || got.Usage.CacheDropLostTokens != 7000 {
			t.Fatalf("agy drop telemetry = %+v", got.Usage)
		}

		pMultiResOnly := stream(t,
			agyInit,
			`{"event":"result","result":{"status":"SUCCESS","response":"ok","num_turns":3,"usage":{"input_tokens":900,"output_tokens":60,"cache_read_tokens":5000,"total_tokens":960}}}`,
		)
		gotMulti := read(pMultiResOnly)
		if gotMulti.Usage.FirstTurnInputTokens != 0 || gotMulti.Usage.FirstTurnCacheReadTokens != 0 || gotMulti.Usage.LastTurnContextTokens != 0 {
			t.Fatalf("agy multi-turn result-only must leave per-turn fields zero: %+v", gotMulti.Usage)
		}

		// Real agy 1.6.1 `--resume` emits top-level conversation_id on init,
		// per-invocation step_update events for the resumed steps only, and a
		// conversation-cumulative result.usage across prior + resumed turns.
		pResumed := stream(t,
			`{"event":"init","conversation_id":"conv-real-1","init":{"model":"gemini-4-hydrogen-low","permission_mode":"request-review"}}`,
			`{"event":"step_update","step_update":{"conversation_id":"conv-real-1","step_index":7,"state":"DONE","step_type":"agent_response","text_delta":"DONE\n","usage":{"input_tokens":3409,"output_tokens":34,"thinking_tokens":29,"cache_read_tokens":18295,"total_tokens":3443}}}`,
			`{"event":"result","result":{"conversation_id":"conv-real-1","status":"SUCCESS","response":"DONE\n","num_turns":2,"usage":{"input_tokens":23884,"output_tokens":62,"thinking_tokens":55,"cache_read_tokens":18295,"total_tokens":23946}}}`,
		)
		gotResumed := read(pResumed)
		if gotResumed.Session != "conv-real-1" || gotResumed.Usage.InputTokens != 3409 || gotResumed.Usage.OutputTokens != 34 ||
			gotResumed.Usage.ReasoningTokens != 29 || gotResumed.Usage.CacheReadTokens != 18295 || gotResumed.Usage.TotalTokens != 3443 ||
			gotResumed.Usage.UnpricedTurns != 1 {
			t.Fatalf("resumed agy ReadStream = %+v", gotResumed)
		}
	})
}

func TestAgyNoSkillsBuiltinToolsAndSkillIsolation(t *testing.T) {
	ag := harness.HeadlessFor("agy")

	// NoSkills emits --disable-slash-commands cleanly.
	plan, err := ag.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{NoSkills: true})
	if err != nil {
		t.Fatalf("BuildLaunch(NoSkills): %v", err)
	}
	if !slices.Contains(plan.Argv, "--disable-slash-commands") || len(plan.Unsupported) != 0 {
		t.Fatalf("NoSkills launch = %+v", plan)
	}

	// DisabledSkillPaths and BuiltinTools emit UnsupportedOption and do NOT emit --disable-slash-commands.
	plan2, err := ag.BuildLaunch(harness.LaunchContext{}, harness.HeadlessSpawn{
		BuiltinTools:       []string{"Read"},
		DisabledSkillPaths: []string{"/skills/a/SKILL.md"},
	})
	if err != nil {
		t.Fatalf("BuildLaunch(BuiltinTools+DisabledSkillPaths): %v", err)
	}
	if slices.Contains(plan2.Argv, "--disable-slash-commands") {
		t.Fatalf("DisabledSkillPaths must not pass --disable-slash-commands on agy: %v", plan2.Argv)
	}
	feats := map[string]bool{}
	for _, u := range plan2.Unsupported {
		feats[u.Feature] = true
	}
	if !feats["builtin-tools"] || !feats["skill-isolation"] {
		t.Fatalf("expected builtin-tools and skill-isolation UnsupportedOption, got %+v", plan2.Unsupported)
	}

	// agyToolPrefixKey includes NoSkills and ignores BuiltinTools / DisabledSkillPaths.
	if got := ag.ToolPrefixKey(harness.HeadlessToolPolicy{BuiltinTools: []string{"Read"}, DisabledSkillPaths: []string{"/a/SKILL.md"}}); got != "" {
		t.Errorf("agy ToolPrefixKey(BuiltinTools+DisabledSkillPaths) = %q, want empty", got)
	}
	if got := ag.ToolPrefixKey(harness.HeadlessToolPolicy{NoSkills: true}); got != "no-skills" {
		t.Errorf("agy ToolPrefixKey(NoSkills) = %q, want %q", got, "no-skills")
	}
}
