package wf_test

import (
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
	"testing"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	profCompState struct{}
	profAskState  struct{}
	profDoneState struct{}
	profStopState struct{}
)

type profDepth string
type profRetries int

type profOptions struct {
	Depth   profDepth   `json:"depth,omitempty"`
	Fast    bool        `json:"fast,omitempty"`
	Retries profRetries `json:"retries,omitempty"`
}

type profComputed struct {
	Line string `json:"line"`
}

type profOutput struct {
	Summary string `json:"summary"`
}

func buildProfileConfigDef(name string) *wf.Def {
	d := wf.New(name)
	wf.NewEnum(d, "prof-depth", profDepth(""), profDepth("reg-depth"), profDepth("base-depth"), profDepth("cli-depth"))
	wf.NewEnum(d, "prof-retries", profRetries(0), profRetries(1), profRetries(3))
	optsRef := wf.Options[profOptions](d)
	modeParam := d.Param("roast-mode").Alias("old-roast-mode")
	keyParam := d.Param("key")
	d.RunKey(keyParam)

	comp := wf.NewCompute[profCompState, profComputed](d, func(c wf.Ctx) (profComputed, error) {
		opts := wf.OptionsOf(c, optsRef)
		return profComputed{
			Line: fmt.Sprintf("mode=%s depth=%s fast=%v retries=%d",
				c.Param(modeParam), opts.Depth, opts.Fast, opts.Retries),
		}, nil
	})
	ask := wf.NewAgent[profAskState, profOutput](d)
	ask.Labels("design")
	done := wf.NewTerminal[profDoneState](d, wf.Success)
	stop := wf.NewTerminal[profStopState](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)

	comp.Then(comp.To(ask, "computed"))
	ask.Spec(
		wf.PromptText("config: {cfg.line}", wf.As("cfg", wf.Out(comp))),
		wf.Retry[profAskState](wf.Const(1), ask.To(stop, "stopped")),
	)
	ask.Dispatch(wf.ModelTier(wf.TierStrong))
	next := ask.To(done, "ok")
	ask.Route(func(profOutput, wf.Ctx) wf.Edge[profAskState] { return next }, next)
	return d
}

func writeProfileTOML(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runProfileCLI(cfg wf.MainConfig, env map[string]string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	envFn := func(k string) string { return env[k] }
	code := wf.CLIWithEnv(cfg, args, &out, &errb, envFn)
	return code, out.String(), errb.String()
}

func TestProfileXDGConfigIsolation(t *testing.T) {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		t.Fatal("TestMain did not set XDG_CONFIG_HOME")
	}
	if home := os.Getenv("HOME"); home != "" && strings.HasPrefix(xdg, filepath.Join(home, ".config")) {
		t.Fatalf("XDG_CONFIG_HOME = %q points inside real HOME %q", xdg, home)
	}

	// Even if HOME/.config/super-workflow/profiles.toml contains invalid TOML,
	// an isolated XDG_CONFIG_HOME in CLIWithEnv prevents reading HOME/.config.
	fakeHome := t.TempDir()
	isolatedXDG := t.TempDir()
	writeProfileTOML(t, filepath.Join(fakeHome, ".config", "super-workflow", "profiles.toml"), "not valid toml ===\n")

	def := buildProfileConfigDef("iso-wf")
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: def}}}
	ws, state := t.TempDir(), t.TempDir()
	code, _, errOut := runProfileCLI(cfg, map[string]string{
		"HOME":            fakeHome,
		"XDG_CONFIG_HOME": isolatedXDG,
		"CLAUDECODE":      "1",
	}, "run", "iso-wf", "--workspace", ws, "--state-dir", state, "--param", "key=k1", "--param", "roast-mode=quick")
	if code != 0 {
		t.Fatalf("isolated XDG_CONFIG_HOME run failed (%d): %s", code, errOut)
	}

	// When XDG_CONFIG_HOME is unset, HOME/.config/super-workflow/profiles.toml IS consulted and fails fast on invalid TOML.
	code2, _, errOut2 := runProfileCLI(cfg, map[string]string{
		"HOME":       fakeHome,
		"CLAUDECODE": "1",
	}, "run", "iso-wf", "--workspace", ws, "--state-dir", state, "--param", "key=k2", "--param", "roast-mode=quick")
	if code2 != 2 || !strings.Contains(errOut2, filepath.Join(fakeHome, ".config", "super-workflow", "profiles.toml")) {
		t.Fatalf("expected invalid HOME profiles.toml refusal (exit 2), got %d: %s", code2, errOut2)
	}
}

func TestProfileLookupOrderShadowsAndSubcommand(t *testing.T) {
	ws := t.TempDir()
	xdg := t.TempDir()
	userFile := filepath.Join(xdg, "super-workflow", "profiles.toml")
	repoFile := filepath.Join(ws, ".superpowers", "profiles.toml")

	writeProfileTOML(t, userFile, `
default = "shared"

[profiles.shared]
description = "user version"
model_map = ["strong=opus"]
params = { roast-mode = "user-deep" }

[profiles.user-only]
description = "only in user config"
model_map = ["strong=sonnet"]
`)
	writeProfileTOML(t, repoFile, `
default = "repo-only"

[profiles.shared]
description = "repo version"
model_map = ["strong=haiku"]
params = { roast-mode = "repo-quick", extra-repo-param = "must-not-bleed" }

[profiles.repo-only]
description = "only in repo config"
model_map = ["strong=haiku"]
params = { roast-mode = "repo-only-mode" }
`)

	def := buildProfileConfigDef("feat")
	cfg := wf.MainConfig{
		Binary:          "super",
		RepoProfilePath: ".superpowers/profiles.toml",
		Defs:            []wf.Registration{{Def: def}},
	}
	env := map[string]string{"XDG_CONFIG_HOME": xdg, "CLAUDECODE": "1"}

	// 1. User profile overrides same-named repo profile completely (no cross-file bleed).
	resolved, err := wf.ResolveProfile("", "feat", wf.ProfileLookupOptions{
		Workspace:       ws,
		RepoProfilePath: cfg.RepoProfilePath,
		Env:             func(k string) string { return env[k] },
	})
	if err != nil || resolved == nil {
		t.Fatalf("ResolveProfile default: (%+v, %v)", resolved, err)
	}
	if resolved.Name != "shared" || resolved.Source != "user" || resolved.ModelMap["strong"] != "opus" {
		t.Fatalf("resolved = %+v, want user 'shared' with strong=opus", resolved)
	}
	if _, bled := resolved.Params["extra-repo-param"]; bled {
		t.Fatalf("repo params bled into shadowed user profile: %+v", resolved.Params)
	}

	// 2. Repo fallback works when named profile is absent from user file.
	repoResolved, err := wf.ResolveProfile("repo-only", "feat", wf.ProfileLookupOptions{
		Workspace:       ws,
		RepoProfilePath: cfg.RepoProfilePath,
		Env:             func(k string) string { return env[k] },
	})
	if err != nil || repoResolved == nil || repoResolved.Source != "repo" || repoResolved.ModelMap["strong"] != "haiku" {
		t.Fatalf("ResolveProfile(repo-only) = (%+v, %v)", repoResolved, err)
	}

	// 3. Built-in `profiles` subcommand works across all 3 spellings:
	// `workflow profiles`, `super profiles`, and `super wf profiles`.
	multiCfg := cfg
	multiCfg.Binary = ""
	for _, tc := range []struct {
		name string
		cfg  wf.MainConfig
		args []string
	}{
		{"workflow profiles", multiCfg, []string{"profiles", "--workspace", ws}},
		{"super profiles", cfg, []string{"profiles", "--workspace", ws}},
		{"super wf profiles", cfg, []string{"wf", "profiles", "--workspace", ws}},
	} {
		code, out, errOut := runProfileCLI(tc.cfg, env, tc.args...)
		if code != 0 {
			t.Fatalf("%s exited %d: %s", tc.name, code, errOut)
		}
		for _, want := range []string{
			"user: " + userFile + " (loaded)",
			"repo: " + repoFile + " (loaded)",
			"default profile: shared (user)",
			"* shared",
			"(shadows " + repoFile + ")",
			"repo-only",
			"user-only",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%s output missing %q:\n%s", tc.name, want, out)
			}
		}

		jArgs := append(slices.Clone(tc.args), "--json")
		jCode, jOut, jErr := runProfileCLI(tc.cfg, env, jArgs...)
		if jCode != 0 {
			t.Fatalf("%s --json exited %d: %s", tc.name, jCode, jErr)
		}
		var cat wf.ProfileCatalog
		if err := json.Unmarshal([]byte(jOut), &cat); err != nil {
			t.Fatalf("%s --json decode: %v\n%s", tc.name, err, jOut)
		}
		if cat.Default != "shared" || cat.DefaultSource != "user" || len(cat.Profiles) != 3 {
			t.Fatalf("%s catalog = %+v", tc.name, cat)
		}
		var sawShadow bool
		for _, p := range cat.Profiles {
			if p.Name == "shared" && p.Shadows == repoFile && p.ActiveDefault {
				sawShadow = true
			}
		}
		if !sawShadow {
			t.Errorf("%s catalog did not report shadow on 'shared': %+v", tc.name, cat.Profiles)
		}
	}

	// 4. Explicit --profile-file loads ONLY that file and errors if missing.
	explicitFile := filepath.Join(t.TempDir(), "custom.toml")
	writeProfileTOML(t, explicitFile, `
default = "custom"
[profiles.custom]
model_map = ["strong=sonnet"]
`)
	code, jOut, errOut := runProfileCLI(multiCfg, env, "profiles", "--profile-file", explicitFile, "--workspace", ws, "--json")
	if code != 0 {
		t.Fatalf("profiles --profile-file exited %d: %s", code, errOut)
	}
	var flagCat wf.ProfileCatalog
	if err := json.Unmarshal([]byte(jOut), &flagCat); err != nil {
		t.Fatal(err)
	}
	if len(flagCat.Searched) != 1 || flagCat.Searched[0].Kind != "flag" || len(flagCat.Profiles) != 1 || flagCat.Profiles[0].Name != "custom" {
		t.Fatalf("--profile-file leaked user/repo sources: %+v", flagCat)
	}

	missingCode, _, missingErr := runProfileCLI(multiCfg, env, "profiles", "--profile-file", filepath.Join(t.TempDir(), "missing.toml"))
	if missingCode != 2 || !strings.Contains(missingErr, "missing.toml") {
		t.Fatalf("missing --profile-file expected exit 2, got %d: %s", missingCode, missingErr)
	}
}

func TestProfileDefaultOptOutsAndFlagExclusions(t *testing.T) {
	ws := t.TempDir()
	xdg := t.TempDir()
	userFile := filepath.Join(xdg, "super-workflow", "profiles.toml")
	repoFile := filepath.Join(ws, ".super-workflow", "profiles.toml")

	// User sets default = "none", suppressing repo default = "repo-prof".
	writeProfileTOML(t, userFile, `default = "none"`+"\n")
	writeProfileTOML(t, repoFile, `
default = "repo-prof"
[profiles.repo-prof]
model_map = ["strong=haiku"]
params = { roast-mode = "from-repo" }
`)

	def := buildProfileConfigDef("optout-wf")
	cfg := wf.MainConfig{Defs: []wf.Registration{{
		Def: def,
		Params: []wf.ParamSpec{
			{Name: "key", Required: true, Value: "<id>"},
			{Name: "roast-mode", Value: "reg-default"},
		},
	}}}
	env := map[string]string{"XDG_CONFIG_HOME": xdg, "CLAUDECODE": "1"}

	catCode, catText, _ := runProfileCLI(cfg, env, "profiles", "--workspace", ws)
	if catCode != 0 || !strings.Contains(catText, "default profile: none (disabled by user)") {
		t.Fatalf("profiles output did not show disabled default:\n%s", catText)
	}

	state := t.TempDir()
	code, out, errOut := runProfileCLI(cfg, env, "run", "optout-wf", "--workspace", ws, "--state-dir", state, "--param", "key=r1")
	if code != 0 {
		t.Fatalf("run with user default=none failed (%d): %s", code, errOut)
	}
	if strings.Contains(errOut, "using profile") {
		t.Errorf("expected no profile applied when user default=\"none\", stderr:\n%s", errOut)
	}
	runID := strings.TrimSpace(out)
	_, statusJSON, _ := runProfileCLI(cfg, env, "status", runID, "--state-dir", state, "--json")
	var st wf.RunStatus
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatal(err)
	}
	if st.Profile != "" || st.Models.Models["strong"] != "opus" {
		t.Fatalf("user default=\"none\" did not suppress repo default: Profile=%q Models=%+v", st.Profile, st.Models)
	}

	// Explicit --profile repo-prof still works even when user default = "none".
	code2, out2, errOut2 := runProfileCLI(cfg, env, "run", "optout-wf", "--workspace", ws, "--state-dir", state, "--param", "key=r2", "--profile", "repo-prof")
	if code2 != 0 || !strings.Contains(errOut2, `note: using profile "repo-prof" (repo: `+repoFile+`)`) {
		t.Fatalf("explicit --profile repo-prof failed (%d): %s", code2, errOut2)
	}
	_, statusJSON2, _ := runProfileCLI(cfg, env, "status", strings.TrimSpace(out2), "--state-dir", state, "--json")
	var st2 wf.RunStatus
	if err := json.Unmarshal([]byte(statusJSON2), &st2); err != nil {
		t.Fatal(err)
	}
	if st2.Profile != "repo-prof" || st2.Models.Models["strong"] != "haiku" {
		t.Fatalf("explicit --profile repo-prof status: Profile=%q Models=%+v", st2.Profile, st2.Models)
	}

	// --no-profile and --profile none bypass repo default when user file is removed.
	if err := os.Remove(userFile); err != nil {
		t.Fatal(err)
	}
	for i, optOutArgs := range [][]string{{"--no-profile"}, {"--profile", "none"}} {
		args := append([]string{"run", "optout-wf", "--workspace", ws, "--state-dir", state, "--param", fmt.Sprintf("key=opt-%d", i)}, optOutArgs...)
		c, o, e := runProfileCLI(cfg, env, args...)
		if c != 0 || strings.Contains(e, "using profile") {
			t.Fatalf("opt-out %v failed (%d): %s", optOutArgs, c, e)
		}
		_, sj, _ := runProfileCLI(cfg, env, "status", strings.TrimSpace(o), "--state-dir", state, "--json")
		var s wf.RunStatus
		if err := json.Unmarshal([]byte(sj), &s); err != nil {
			t.Fatal(err)
		}
		if s.Profile != "" || s.Models.Models["strong"] != "opus" {
			t.Errorf("opt-out %v applied repo profile: Profile=%q Models=%+v", optOutArgs, s.Profile, s.Models)
		}
	}

	// Mutual-exclusion & missing-default refusals (all exit 2).
	noDefaultFile := filepath.Join(t.TempDir(), "nodef.toml")
	writeProfileTOML(t, noDefaultFile, "[profiles.p]\nmodel_map = [\"strong=sonnet\"]\n")
	badFlagCases := []struct {
		name string
		args []string
		want string
	}{
		{"no-profile + profile", []string{"--no-profile", "--profile", "repo-prof"}, "exclusive"},
		{"no-profile + profile-file", []string{"--no-profile", "--profile-file", noDefaultFile}, "cannot be combined"},
		{"profile none + profile-file", []string{"--profile", "none", "--profile-file", noDefaultFile}, "cannot be combined"},
		{"profile-file without default or profile", []string{"--profile-file", noDefaultFile}, "sets no default profile"},
		{"unknown profile lists available", []string{"--profile", "does-not-exist"}, "available: repo-prof"},
	}
	for i, tc := range badFlagCases {
		args := append([]string{"run", "optout-wf", "--workspace", ws, "--state-dir", state, "--param", fmt.Sprintf("key=bad-%d", i)}, tc.args...)
		c, _, e := runProfileCLI(cfg, env, args...)
		if c != 2 || !strings.Contains(e, tc.want) {
			t.Errorf("%s: got exit %d stderr %q, want exit 2 containing %q", tc.name, c, e, tc.want)
		}
	}
}

func TestProfileStrictTOMLValidation(t *testing.T) {
	def := buildProfileConfigDef("strict-wf")
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: def}}}
	ws, state := t.TempDir(), t.TempDir()
	env := map[string]string{"XDG_CONFIG_HOME": t.TempDir(), "CLAUDECODE": "1"}

	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown top-level key",
			toml: `bogus_top = 1`,
			want: "unrecognized key(s): bogus_top",
		},
		{
			name: "unknown profile key",
			toml: "[profiles.p]\nunknown_field = true\n",
			want: "profiles.p.unknown_field",
		},
		{
			name: "unknown headless key",
			toml: "[profiles.p.headless]\nmade_up_knob = \"x\"\n",
			want: "profiles.p.headless.made_up_knob",
		},
		{
			name: "unknown workflow key",
			toml: "[profiles.p.workflows.strict-wf]\nextra_key = 42\n",
			want: "profiles.p.workflows.strict-wf.extra_key",
		},
		{
			name: "reserved profile name none",
			toml: "[profiles.none]\ndescription = \"bad\"\n",
			want: "reserved for profile opt-out",
		},
		{
			name: "invalid profile name",
			toml: "[profiles.\"-bad\"]\ndescription = \"bad\"\n",
			want: "invalid profile name",
		},
		{
			name: "invalid sandbox mode",
			toml: "default = \"p\"\n[profiles.p.headless]\nsandbox = \"yolo\"\n",
			want: "unknown headless sandbox",
		},
		{
			name: "invalid role_sandbox mode",
			toml: "default = \"p\"\n[profiles.p.headless]\nrole_sandbox = { critique = \"yolo\" }\n",
			want: "role_sandbox[\"critique\"]",
		},
		{
			name: "agy family_homes refused with family_bins hint",
			toml: "default = \"p\"\n[profiles.p.headless]\nfamily_homes = { agy = \"/abs/agy-home\" }\n",
			want: "isolate agy accounts with --family-bin agy=<wrapper> (or family_bins.agy in profiles.toml)",
		},
		{
			name: "relative mcp_config refused",
			toml: "default = \"p\"\n[profiles.p.headless]\nmcp_config = \"rel/mcp.json\"\n",
			want: "must be an absolute path",
		},
		{
			name: "duplicate keys inside one model_map slice",
			toml: "default = \"p\"\n[profiles.p]\nmodel_map = [\"@design=opus\", \"@design=sonnet\"]\n",
			want: "maps \"@design\" twice",
		},
		{
			name: "unknown field in typed options",
			toml: "default = \"p\"\n[profiles.p]\nmodel_map = [\"strong=sonnet\"]\n[profiles.p.options]\nno_such_option = true\n",
			want: "unknown field \"no_such_option\"",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pf := filepath.Join(t.TempDir(), "bad.toml")
			writeProfileTOML(t, pf, tc.toml)
			code, _, errOut := runProfileCLI(cfg, env,
				"run", "strict-wf",
				"--workspace", ws,
				"--state-dir", state,
				"--profile-file", pf,
				"--profile", "p",
				"--param", fmt.Sprintf("key=k-%d", i),
			)
			if code != 2 || !strings.Contains(errOut, tc.want) || !strings.Contains(errOut, pf) {
				t.Fatalf("got exit %d stderr:\n%s\nwant exit 2 naming %q and %q", code, errOut, pf, tc.want)
			}
		})
	}
}

func TestProfileWorkflowScopedOverridesParamsOptionsAndCLILayering(t *testing.T) {
	defA := buildProfileConfigDef("wf-alpha")
	defB := buildProfileConfigDef("wf-beta")
	cfg := wf.MainConfig{
		Defs: []wf.Registration{
			{
				Def:            defA,
				DefaultOptions: profOptions{Depth: "reg-depth", Fast: false, Retries: 1},
				Params: []wf.ParamSpec{
					{Name: "key", Required: true, Value: "<id>"},
					{Name: "roast-mode", Value: "reg-mode"},
				},
			},
			{
				Def:            defB,
				DefaultOptions: profOptions{Depth: "reg-depth", Fast: false, Retries: 1},
				Params: []wf.ParamSpec{
					{Name: "key", Required: true, Value: "<id>"},
					{Name: "roast-mode", Value: "reg-mode"},
				},
			},
		},
	}

	ws, state, xdg := t.TempDir(), t.TempDir(), t.TempDir()
	userFile := filepath.Join(xdg, "super-workflow", "profiles.toml")
	writeProfileTOML(t, userFile, `
default = "team"

[profiles.team]
model_map = ["@design=sonnet", "strong=opus"]
params = { roast-mode = "base-mode" }

[profiles.team.options]
depth = "base-depth"
retries = 3

[profiles.team.headless]
subscription_only = true
no_mcp = true
sandbox = "workspace-write"
role_sandbox = { design = "read-only" }

[profiles.team.workflows.wf-alpha]
model_map = ["@design=haiku"]
params = { roast-mode = "alpha-mode" }

[profiles.team.workflows.wf-alpha.options]
fast = true

[profiles.team.workflows.wf-alpha.headless]
sandbox = "off"
`)

	env := map[string]string{"XDG_CONFIG_HOME": xdg, "CLAUDECODE": "1"}

	// 1. wf-alpha gets base + workflows.wf-alpha overrides merged cleanly.
	code, out, errOut := runProfileCLI(cfg, env, "run", "wf-alpha", "--workspace", ws, "--state-dir", state, "--param", "key=a1")
	if code != 0 {
		t.Fatalf("run wf-alpha failed (%d): %s", code, errOut)
	}
	runA1 := strings.TrimSpace(out)
	_, nextJSON, _ := runProfileCLI(cfg, env, "next", runA1, "1", "--state-dir", state, "--json")
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(nextJSON), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next wf-alpha: %v %s", err, nextJSON)
	}
	if ins[0].Dispatch.Model != "haiku" {
		t.Errorf("wf-alpha @design model = %q, want haiku", ins[0].Dispatch.Model)
	}
	_, promptOut, promptErr := runProfileCLI(cfg, map[string]string{
		"XDG_CONFIG_HOME":        xdg,
		"CLAUDECODE":             "1",
		"CLAUDE_CODE_SESSION_ID": "child-a1",
	}, "prompt", runA1, "--claim", ins[0].Claim, "--state-dir", state, "--json")
	if !strings.Contains(promptOut, "mode=alpha-mode depth=base-depth fast=true retries=3") {
		t.Fatalf("wf-alpha prompt did not reflect merged profile params/options:\n%s\nerr:%s", promptOut, promptErr)
	}

	// 2. wf-beta gets base profile without wf-alpha's scoped overrides.
	codeB, outB, errB := runProfileCLI(cfg, env, "run", "wf-beta", "--workspace", ws, "--state-dir", state, "--param", "key=b1")
	if codeB != 0 {
		t.Fatalf("run wf-beta failed (%d): %s", codeB, errB)
	}
	runB1 := strings.TrimSpace(outB)
	_, nextB, _ := runProfileCLI(cfg, env, "next", runB1, "1", "--state-dir", state, "--json")
	var insB []wf.Instruction
	if err := json.Unmarshal([]byte(nextB), &insB); err != nil || len(insB) != 1 {
		t.Fatalf("next wf-beta: %v %s", err, nextB)
	}
	if insB[0].Dispatch.Model != "sonnet" {
		t.Errorf("wf-beta @design model = %q, want sonnet", insB[0].Dispatch.Model)
	}
	_, promptB, _ := runProfileCLI(cfg, map[string]string{
		"XDG_CONFIG_HOME":        xdg,
		"CLAUDECODE":             "1",
		"CLAUDE_CODE_SESSION_ID": "child-b1",
	}, "prompt", runB1, "--claim", insB[0].Claim, "--state-dir", state, "--json")
	if !strings.Contains(promptB, "mode=base-mode depth=base-depth fast=false retries=3") {
		t.Fatalf("wf-beta prompt did not reflect base profile params/options:\n%s", promptB)
	}

	// 3. CLI flags override every layer: --param, --options, --model-map (dedup!),
	// --subscription-only=false, --headless-no-mcp=false, --headless-role-sandbox.
	cliOptsFile := filepath.Join(t.TempDir(), "opts.json")
	if err := os.WriteFile(cliOptsFile, []byte(`{"depth":"cli-depth"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	codeC, outC, errC := runProfileCLI(cfg, env,
		"run", "wf-alpha",
		"--workspace", ws,
		"--state-dir", state,
		"--param", "key=a2",
		"--param", "roast-mode=cli-mode",
		"--options", cliOptsFile,
		"--model-map", "@design=opus,strong=sonnet",
		"--subscription-only=false",
		"--headless-no-mcp=false",
		"--headless-role-sandbox", "design=inherit",
	)
	if codeC != 0 {
		t.Fatalf("run wf-alpha with CLI overrides failed (%d): %s", codeC, errC)
	}
	runA2 := strings.TrimSpace(outC)
	_, jText, _ := runProfileCLI(cfg, env, "journal", runA2, "--state-dir", state)
	var firstRec struct {
		Data wf.RunStartedData `json:"Data"`
	}
	firstLine, _, _ := strings.Cut(jText, "\n")
	if err := json.Unmarshal([]byte(firstLine), &firstRec); err != nil {
		t.Fatal(err)
	}
	if firstRec.Data.Profile != "team" {
		t.Errorf("RunStartedData.Profile = %q, want team", firstRec.Data.Profile)
	}
	if firstRec.Data.ModelMap["strong"] != "sonnet" {
		t.Errorf("CLI --model-map strong = %q, want sonnet", firstRec.Data.ModelMap["strong"])
	}
	if len(firstRec.Data.LabelRules) != 1 || firstRec.Data.LabelRules[0].Value != "opus" {
		t.Errorf("deduped LabelRules = %+v, want single @design=opus", firstRec.Data.LabelRules)
	}
	if firstRec.Data.Headless == nil || firstRec.Data.Headless.SubscriptionOnly || firstRec.Data.Headless.NoMCP {
		t.Errorf("fs.Visit boolean overrides failed: Headless = %+v", firstRec.Data.Headless)
	}
	if firstRec.Data.Headless.RoleSandbox["design"] != hn.SandboxInherit {
		t.Errorf("CLI --headless-role-sandbox override = %q, want inherit", firstRec.Data.Headless.RoleSandbox["design"])
	}

	_, nextC, _ := runProfileCLI(cfg, env, "next", runA2, "1", "--state-dir", state, "--json")
	var insC []wf.Instruction
	if err := json.Unmarshal([]byte(nextC), &insC); err != nil || len(insC) != 1 {
		t.Fatal(err)
	}
	_, promptC, _ := runProfileCLI(cfg, map[string]string{
		"XDG_CONFIG_HOME":        xdg,
		"CLAUDECODE":             "1",
		"CLAUDE_CODE_SESSION_ID": "child-a2",
	}, "prompt", runA2, "--claim", insC[0].Claim, "--state-dir", state, "--json")
	if !strings.Contains(promptC, "mode=cli-mode depth=cli-depth fast=true retries=3") {
		t.Fatalf("CLI override prompt mismatch:\n%s", promptC)
	}
}

func TestProfileCrossHarnessBarrierLiveAttachAndResumeSafety(t *testing.T) {
	type (
		roastState struct{}
		endState   struct{}
		haltState  struct{}
	)
	d := wf.New("roast-wf")
	key := d.Param("key")
	d.RunKey(key)
	a := wf.NewAgent[roastState, clAnswer](d)
	a.Labels("roast", "roast-design")
	done := wf.NewTerminal[endState](d, wf.Success)
	stop := wf.NewTerminal[haltState](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	a.Spec(wf.PromptText("Review design."), wf.Retry[roastState](wf.Const(1), a.To(stop, "stop")))
	a.Dispatch(wf.ModelTier(wf.TierStrong))
	next := a.To(done, "ok")
	a.Route(func(clAnswer, wf.Ctx) wf.Edge[roastState] { return next }, next)

	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	ws, state, xdg := t.TempDir(), t.TempDir(), t.TempDir()

	// Seed CODEX_HOME models_cache.json with gpt-5.4 so live model discovery is exercised!
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-5.4"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)
	hn.ResetModelDiscoveryCache()

	userFile := filepath.Join(xdg, "super-workflow", "profiles.toml")
	writeProfileTOML(t, userFile, `
default = "codex-roast"

[profiles.codex-roast]
model_map = ["@roast.harness=codex", "@roast=gpt-5.4"]

[profiles.claude-switch]
[profiles.claude-switch.workflows.roast-wf]
model_map = ["@roast-design.harness=claude", "@roast-design=sonnet"]

[profiles.bad-codex-model]
model_map = ["@roast.harness=codex", "@roast=gpt-nonexistent-99"]
`)
	env := map[string]string{"XDG_CONFIG_HOME": xdg, "CODEX_HOME": codexHome, "CLAUDECODE": "1"}

	// 1. Early live model discovery rejects bad-codex-model at `run` (exit 2).
	badCode, _, badErr := runProfileCLI(cfg, env, "run", "roast-wf", "--workspace", ws, "--state-dir", state, "--param", "key=bad", "--profile", "bad-codex-model")
	if badCode != 2 || !strings.Contains(badErr, "gpt-nonexistent-99") {
		t.Fatalf("expected live model discovery failure at run (exit 2), got %d: %s", badCode, badErr)
	}

	// 2. CLI overrides @roast-design.harness=claude WITHOUT specifying a model while
	// profile sets @roast.harness=codex,@roast=gpt-5.4 -> cross-harness barrier prevents
	// @roast=gpt-5.4 from bleeding onto claude, so claude uses its own TierStrong (opus)!
	code, out, errOut := runProfileCLI(cfg, env,
		"run", "roast-wf",
		"--workspace", ws,
		"--state-dir", state,
		"--param", "key=r1",
		"--model-map", "@roast-design.harness=claude",
	)
	if code != 0 {
		t.Fatalf("cross-harness CLI override failed (%d): %s", code, errOut)
	}
	runID := strings.TrimSpace(out)

	// 3. Re-attaching to live run `r1` WITHOUT explicit --profile or --model-map
	// succeeds even though implicit default profile ("codex-roast") has a different map!
	reCode, reOut, reErr := runProfileCLI(cfg, env, "run", "roast-wf", "--workspace", ws, "--state-dir", state, "--param", "key=r1")
	if reCode != 0 || strings.TrimSpace(reOut) != runID {
		t.Fatalf("implicit default broke live re-attach (%d): out=%q err=%s", reCode, reOut, reErr)
	}
	// Passing an explicit conflicting --profile on live re-attach DOES fail fast (exit 2).
	mismatchCode, _, mismatchErr := runProfileCLI(cfg, env, "run", "roast-wf", "--workspace", ws, "--state-dir", state, "--param", "key=r1", "--profile", "codex-roast")
	if mismatchCode != 2 || !strings.Contains(mismatchErr, "already running with --model-map") {
		t.Fatalf("explicit conflicting --profile on live attach expected exit 2, got %d: %s", mismatchCode, mismatchErr)
	}

	// 4. Stop run and verify `resume` without --profile does NOT auto-apply default ("codex-roast")!
	if c, _, e := runProfileCLI(cfg, env, "stop", runID, "--state-dir", state, "--reason", "pause"); c != 0 {
		t.Fatalf("stop: %d %s", c, e)
	}
	opEnv := map[string]string{"XDG_CONFIG_HOME": xdg, "CODEX_HOME": codexHome} // operator plain shell
	if c, _, e := runProfileCLI(cfg, opEnv, "resume", runID, "--state-dir", state, "--operator", "op", "--reason", "keep"); c != 0 {
		t.Fatalf("resume without --profile failed (%d): %s", c, e)
	}
	_, next1, _ := runProfileCLI(cfg, env, "next", runID, "1", "--state-dir", state, "--json")
	var ins1 []wf.Instruction
	if err := json.Unmarshal([]byte(next1), &ins1); err != nil || len(ins1) != 1 {
		t.Fatalf("next after plain resume: %v %s", err, next1)
	}
	if ins1[0].Dispatch.Model != "opus" || ins1[0].Dispatch.Family != "" {
		t.Fatalf("resume without --profile clobbered existing model map: %+v", ins1[0].Dispatch)
	}

	// 5. Stop again; verify `resume --profile bad-codex-model` fails live model check (exit 2),
	// `resume --profile none` fails (exit 2), and `resume --profile claude-switch` applies workflow-scoped rules!
	if c, _, e := runProfileCLI(cfg, env, "stop", runID, "--state-dir", state, "--reason", "pause2"); c != 0 {
		t.Fatalf("stop2: %d %s", c, e)
	}
	if c, _, _ := runProfileCLI(cfg, opEnv, "resume", runID, "--state-dir", state, "--operator", "op", "--reason", "bad", "--profile", "none"); c != 2 {
		t.Fatalf("resume --profile none exited %d, want 2", c)
	}
	if c, _, e := runProfileCLI(cfg, opEnv, "resume", runID, "--state-dir", state, "--operator", "op", "--reason", "bad", "--profile", "bad-codex-model"); c != 2 || !strings.Contains(e, "gpt-nonexistent-99") {
		t.Fatalf("resume --profile bad-codex-model expected exit 2, got %d: %s", c, e)
	}
	if c, _, e := runProfileCLI(cfg, opEnv, "resume", runID, "--state-dir", state, "--operator", "op", "--reason", "switch", "--profile", "claude-switch"); c != 0 {
		t.Fatalf("resume --profile claude-switch failed (%d): %s", c, e)
	}
	_, stJSON, _ := runProfileCLI(cfg, env, "status", runID, "--state-dir", state, "--json")
	var st wf.RunStatus
	if err := json.Unmarshal([]byte(stJSON), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Models.LabelRules) != 2 || st.Models.LabelRules[1].Value != "sonnet" {
		t.Fatalf("resume --profile claude-switch did not apply workflow-scoped label rules: %+v", st.Models.LabelRules)
	}
}

// --- 3-Harness Headless End-to-End Integration Test (agy + claude + codex) ---

type (
	triDesignState      struct{}
	triCodeState        struct{}
	triRoastDesignState struct{}
	triRoastCodeState   struct{}
	triCritiqueState    struct{}
	triDoneState        struct{}
	triStopState        struct{}
)

func buildTriHarnessDef() *wf.Def {
	d := wf.New("tri-feature")
	goal := d.Param("goal")
	d.RunKey(goal)

	design := wf.NewAgent[triDesignState, clAnswer](d)
	design.Labels("design")

	code := wf.NewAgent[triCodeState, clAnswer](d)
	code.Labels("code")

	roastDesign := wf.NewAgent[triRoastDesignState, clAnswer](d)
	roastDesign.Labels("roast", "roast-design")

	roastCode := wf.NewAgent[triRoastCodeState, clAnswer](d)
	roastCode.Labels("roast", "roast-code")

	critique := wf.NewAgent[triCritiqueState, clAnswer](d)
	critique.Labels("critique")

	done := wf.NewTerminal[triDoneState](d, wf.Success)
	stop := wf.NewTerminal[triStopState](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	design.Spec(wf.PromptText("Design {goal}."), wf.Retry[triDesignState](wf.Const(1), design.To(stop, "stop")))
	design.Dispatch(wf.ModelTier(wf.TierStrong))
	e1 := design.To(code, "designed")
	design.Route(func(clAnswer, wf.Ctx) wf.Edge[triDesignState] { return e1 }, e1)

	code.Spec(wf.PromptText("Implement {goal}."), wf.Retry[triCodeState](wf.Const(1), code.To(stop, "stop")))
	code.Dispatch(wf.ModelTier(wf.TierStrong), wf.Writable())
	e2 := code.To(roastDesign, "coded")
	code.Route(func(clAnswer, wf.Ctx) wf.Edge[triCodeState] { return e2 }, e2)

	roastDesign.Spec(wf.PromptText("Roast design."), wf.Retry[triRoastDesignState](wf.Const(1), roastDesign.To(stop, "stop")))
	roastDesign.Dispatch(wf.ModelTier(wf.TierStrong))
	e3 := roastDesign.To(roastCode, "roasted-design")
	roastDesign.Route(func(clAnswer, wf.Ctx) wf.Edge[triRoastDesignState] { return e3 }, e3)

	roastCode.Spec(wf.PromptText("Roast code."), wf.Retry[triRoastCodeState](wf.Const(1), roastCode.To(stop, "stop")))
	roastCode.Dispatch(wf.ModelTier(wf.TierStrong))
	e4 := roastCode.To(critique, "roasted-code")
	roastCode.Route(func(clAnswer, wf.Ctx) wf.Edge[triRoastCodeState] { return e4 }, e4)

	critique.Spec(wf.PromptText("Final critique."), wf.Retry[triCritiqueState](wf.Const(1), critique.To(stop, "stop")))
	critique.Dispatch(wf.ModelTier(wf.TierStrong))
	e5 := critique.To(done, "approved")
	critique.Route(func(clAnswer, wf.Ctx) wf.Edge[triCritiqueState] { return e5 }, e5)

	return d
}

func triHarnessMainConfig() wf.MainConfig {
	return wf.MainConfig{
		Defs: []wf.Registration{{Def: buildTriHarnessDef()}},
	}
}

type triChildLaunchRecord struct {
	Harness string   `json:"harness"`
	Argv    []string `json:"argv"`
	Env     []string `json:"env"`
	Cwd     string   `json:"cwd"`
}

func triHarnessTestMain() int {
	mode := os.Getenv("WF_TEST_TRI_HARNESS")
	if mode == "cli" {
		wf.TrustSessionlessCallers = true
		return fixtureCLI(triHarnessMainConfig(), os.Args[1:], os.Stdout, os.Stderr)
	}
	name := mode
	args := os.Args[1:]
	recDir := os.Getenv("WF_TEST_TRI_REC_DIR")
	joined := strings.Join(args, " ")

	switch {
	case joined == "--version":
		switch name {
		case "agy":
			fmt.Println("agy version 1.6.4")
		case "claude":
			fmt.Println("claude 2.1.0")
		case "codex":
			fmt.Println("codex 0.179.0")
		}
		return 0
	case name == "agy" && joined == "login --status":
		fmt.Println("Signed in as tri@example.com (Google OAuth).")
		return 0
	case name == "agy" && joined == "models":
		fmt.Printf("Fetching available models...\ngemini-4-neon-high\tGemini Neon (High)\ngemini-4-carbon-high\tGemini Carbon (High)\n")
		return 0
	case name == "claude" && joined == "auth status":
		fmt.Println(`{"loggedIn":true,"authMethod":"claude.ai"}`)
		return 0
	case name == "codex" && joined == "login status":
		fmt.Fprintln(os.Stderr, "Logged in using ChatGPT")
		return 0
	case name == "codex" && (joined == "exec fork --help" || joined == "exec resume --help"):
		fmt.Println("Usage: codex exec [fork|resume]")
		return 0
	case name == "codex" && joined == "app-server --help":
		// Use direct `codex exec --json` transport so `-s <sandbox>` and `-c mcp_servers.*` are directly observable in argv.
		return 1
	case name == "codex" && joined == "mcp list --json":
		fmt.Println(`[{"name":"ambient","enabled":true}]`)
		return 0
	}

	pid := os.Getpid()
	cwd, _ := os.Getwd()
	recBytes, _ := json.Marshal(triChildLaunchRecord{
		Harness: name,
		Argv:    args,
		Env:     os.Environ(),
		Cwd:     cwd,
	})
	if recDir != "" {
		_ = os.WriteFile(filepath.Join(recDir, fmt.Sprintf("launch-%d-%s.json", pid, name)), recBytes, 0o600)
	}

	switch name {
	case "agy":
		cid := fmt.Sprintf("agy-conv-%d", pid)
		os.Setenv("ANTIGRAVITY_CONVERSATION_ID", cid)
		os.Setenv("ANTIGRAVITY_APP_DATA_DIR", filepath.Join(recDir, "agy-data"))
		fmt.Printf("{\"event\":\"init\",\"conversation_id\":%q,\"init\":{\"conversation_id\":%q,\"model\":\"gemini-4-neon-high\"}}\n", cid, cid)
		fmt.Printf("{\"event\":\"step_update\",\"step_update\":{\"step_index\":0,\"state\":\"COMPLETE\",\"step_type\":\"agent_response\",\"text_delta\":\"ok\",\"usage\":{\"input_tokens\":120,\"output_tokens\":30,\"total_tokens\":150}}}\n")
		fmt.Printf("{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"ok\",\"num_turns\":1,\"usage\":{\"input_tokens\":120,\"output_tokens\":30,\"total_tokens\":150}}}\n")
	case "claude":
		os.Setenv("CLAUDECODE", "1")
		sid := fmt.Sprintf("claude-sess-%d", pid)
		if i := slices.Index(args, "--session-id"); i >= 0 && i+1 < len(args) {
			sid = args[i+1]
		}
		os.Setenv("CLAUDE_CODE_SESSION_ID", sid)
		fmt.Printf("{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":%q,\"mcp_servers\":[],\"tools\":[\"Bash\",\"Read\"]}\n", sid)
		fmt.Printf("{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":%q,\"total_cost_usd\":0.05,\"usage\":{\"input_tokens\":200,\"output_tokens\":50}}\n", sid)
	case "codex":
		tid := fmt.Sprintf("codex-thread-%d", pid)
		os.Setenv("CODEX_THREAD_ID", tid)
		os.Setenv("CODEX_SESSION_ID", tid)
		fmt.Printf("{\"type\":\"thread.started\",\"thread_id\":%q}\n", tid)
		fmt.Printf("{\"type\":\"item.completed\",\"item\":{\"id\":\"m1\",\"type\":\"agent_message\",\"text\":\"ok\"}}\n")
		fmt.Printf("{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":300,\"cached_input_tokens\":100,\"output_tokens\":60}}\n")
	}

	promptBytes, _ := io.ReadAll(os.Stdin)
	promptText := string(promptBytes)

	runChildCLI := func(cliArgs []string, stdin io.Reader) error {
		bin, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(bin, cliArgs...)
		cmd.Stdin = stdin
		cmd.Env = append(os.Environ(), "WF_TEST_TRI_HARNESS=cli")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		return nil
	}

	if m := regexp.MustCompile(`(?m)(\S+) (done \S+ --claim [0-9a-f]+ --stdin --state-dir \S+) <<'EOF'`).FindStringSubmatch(promptText); m != nil {
		if err := runChildCLI(strings.Fields(strings.Trim(m[2], "`'\".,")), strings.NewReader(`{"OK":true}`)); err != nil {
			fmt.Fprintln(os.Stderr, "tri fake done --stdin:", err)
			return 6
		}
		return 0
	}
	outPath := strings.Trim(regexp.MustCompile(`\S+/out/\S+`).FindString(promptText), "`'\".,")
	m := regexp.MustCompile(`(?m)(\S+) (done \S+ --claim [0-9a-f]+ --state-dir \S+)`).FindStringSubmatch(promptText)
	if outPath == "" || m == nil {
		fmt.Fprintln(os.Stderr, "tri fake could not locate output path or done command in prompt:\n", promptText)
		return 4
	}
	if err := os.WriteFile(outPath, []byte(`{"OK":true}`), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "tri fake write output:", err)
		return 5
	}
	if err := runChildCLI(strings.Fields(strings.Trim(m[2], "`'\".,")), nil); err != nil {
		fmt.Fprintln(os.Stderr, "tri fake done:", err)
		return 6
	}
	return 0
}

func TestTriHarnessProfileDrivenHeadlessRun(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("headless supervisor liveness reads /proc on linux")
	}

	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	state := filepath.Join(root, "state")
	binDir := filepath.Join(root, "bin")
	recDir := filepath.Join(root, "records")
	xdgDir := filepath.Join(root, "xdg")
	codexHome := filepath.Join(root, "codex-home")
	claudeHome := filepath.Join(root, "claude-home")
	for _, dir := range []string{ws, state, binDir, recDir, xdgDir, codexHome, claudeHome} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Write Codex models_cache.json so early live model discovery validates gpt-5.4.
	if err := os.WriteFile(filepath.Join(codexHome, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-5.4"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write scoped MCP config for @critique.
	critiqueMCP := filepath.Join(root, "critique-mcp.json")
	if err := os.WriteFile(critiqueMCP, []byte(`{"mcpServers":{"gamma":{"command":"echo","args":["hi"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	selfBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"agy", "claude", "codex"} {
		script := fmt.Sprintf("#!/bin/sh\nWF_TEST_TRI_HARNESS=%s WF_TEST_TRI_REC_DIR=%q exec %q \"$@\"\n", h, recDir, selfBin)
		if err := os.WriteFile(filepath.Join(binDir, h), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeHome)
	hn.ResetModelDiscoveryCache()
	hn.ResetCodexMCPListCache()
	hn.ResetCodexAppServerProbeCache()

	// Write user profiles.toml configuring the 3-harness run.
	writeProfileTOML(t, filepath.Join(xdgDir, "super-workflow", "profiles.toml"), fmt.Sprintf(`
default = "tri-harness"

[profiles.tri-harness]
description = "agy for design/code, claude for roast-design, codex for roast-code/critique"
model_map = [
  "@design.harness=agy",
  "@design=gemini-4-neon-high",
  "@code.harness=agy",
  "@code=gemini-4-neon-high",
  "@roast-design.harness=claude",
  "@roast-design=opus",
  "@roast-code.harness=codex",
  "@roast-code=gpt-5.4",
  "@critique.harness=codex",
  "@critique=gpt-5.4",
]
params = { goal = "ship-profiles" }

[profiles.tri-harness.headless]
harness = "codex"
sandbox = "off"
subscription_only = true
family_homes = { claude = %q, codex = %q }
role_no_mcp = ["code", "roast-code"]
role_mcp_config = { critique = %q }
role_sandbox = { critique = "read-only" }
`, claudeHome, codexHome, critiqueMCP))

	cfg := triHarnessMainConfig()
	env := map[string]string{
		"PATH":              os.Getenv("PATH"),
		"XDG_CONFIG_HOME":   xdgDir,
		"CODEX_HOME":        codexHome,
		"CLAUDE_CONFIG_DIR": claudeHome,
		"HOME":              root,
	}

	// 1. Start the run with zero --model-map, --param, or --headless CLI flags — all come from profiles.toml!
	runCode, runOut, runErr := runProfileCLI(cfg, env, "run", "tri-feature", "--workspace", ws, "--state-dir", state)
	if runCode != 0 {
		t.Fatalf("run tri-feature failed (%d):\n%s", runCode, runErr)
	}
	if !strings.Contains(runErr, `note: using profile "tri-harness" (user: `) {
		t.Errorf("expected profile note on stderr, got:\n%s", runErr)
	}
	runID := strings.TrimSpace(runOut)

	// 2. Drive the 5-stage 3-harness run to completion via `drive`.
	driveCode, driveOut, driveErr := runProfileCLI(cfg, env, "drive", runID, "--workspace", ws, "--state-dir", state, "--poll", "50ms")
	if driveCode != 0 {
		t.Fatalf("drive tri-feature failed (%d):\nout:\n%s\nerr:\n%s", driveCode, driveOut, driveErr)
	}
	if !strings.Contains(driveOut, "ended: success at ") {
		t.Fatalf("drive did not end in success:\n%s", driveOut)
	}

	// 3. Inspect journal records: HarnessChecked for all 3 harnesses, per-unit HeadlessStarted argvs, and Degraded records.
	_, jText, _ := runProfileCLI(cfg, env, "journal", runID, "--state-dir", state)
	checkedHarnesses := map[string]bool{}
	type unitLaunch struct {
		state   string
		harness string
		model   string
		argv    string
	}
	var launches []unitLaunch
	var degraded []wf.DegradedData

	for _, line := range strings.Split(strings.TrimSpace(jText), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			KindName string          `json:"KindName"`
			State    string          `json:"State"`
			Data     json.RawMessage `json:"Data"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal journal line: %v", err)
		}
		switch rec.KindName {
		case "harness_checked":
			var hc wf.HarnessCheckedData
			if err := json.Unmarshal(rec.Data, &hc); err != nil {
				t.Fatal(err)
			}
			if !hc.Available {
				t.Errorf("harness %s unavailable: %+v", hc.Harness, hc)
			}
			checkedHarnesses[hc.Harness] = true
		case "headless_started":
			var hs wf.HeadlessStartedData
			if err := json.Unmarshal(rec.Data, &hs); err != nil {
				t.Fatal(err)
			}
			if hs.Pid == 0 {
				continue // skip pre-launch single-shot reservation record
			}
			launches = append(launches, unitLaunch{
				state:   rec.State,
				harness: hs.Harness,
				model:   hs.Model,
				argv:    strings.Join(hs.Argv, " "),
			})
		case "degraded":
			var dg wf.DegradedData
			if err := json.Unmarshal(rec.Data, &dg); err != nil {
				t.Fatal(err)
			}
			degraded = append(degraded, dg)
		}
	}

	for _, wantH := range []string{"agy", "claude", "codex"} {
		if !checkedHarnesses[wantH] {
			t.Errorf("checkChildHarnesses did not preflight %s (checked: %v)", wantH, checkedHarnesses)
		}
	}
	if len(launches) != 5 {
		t.Fatalf("recorded %d started child processes, want 5: %+v", len(launches), launches)
	}

	byState := map[string]unitLaunch{}
	for _, l := range launches {
		byState[l.state] = l
	}

	// @design -> agy unsandboxed
	if l := byState["triDesignState"]; l.harness != "agy" || l.model != "gemini-4-neon-high" ||
		!strings.Contains(l.argv, "--mode auto --dangerously-skip-permissions") || strings.Contains(l.argv, "--sandbox") {
		t.Errorf("@design launch = %+v", l)
	}
	// @code -> agy unsandboxed (with role_no_mcp degraded cleanly)
	if l := byState["triCodeState"]; l.harness != "agy" || l.model != "gemini-4-neon-high" ||
		!strings.Contains(l.argv, "--mode auto --dangerously-skip-permissions") || strings.Contains(l.argv, "--sandbox") {
		t.Errorf("@code launch = %+v", l)
	}
	// @roast-design -> claude unsandboxed (--dangerously-skip-permissions, zero degraded sandbox warnings)
	if l := byState["triRoastDesignState"]; l.harness != "claude" || l.model != "opus" ||
		!strings.Contains(l.argv, "--dangerously-skip-permissions") || strings.Contains(l.argv, "--permission-mode") {
		t.Errorf("@roast-design launch = %+v", l)
	}
	// @roast-code -> codex unsandboxed (-s danger-full-access) + role_no_mcp
	if l := byState["triRoastCodeState"]; l.harness != "codex" || l.model != "gpt-5.4" ||
		!strings.Contains(l.argv, "-s danger-full-access") || !strings.Contains(l.argv, "mcp_servers.ambient.enabled=false") {
		t.Errorf("@roast-code launch = %+v", l)
	}
	// @critique -> codex with role_sandbox = "read-only" (-s read-only) + role_mcp_config (gamma)
	if l := byState["triCritiqueState"]; l.harness != "codex" || l.model != "gpt-5.4" ||
		!strings.Contains(l.argv, "-s read-only") || !strings.Contains(l.argv, "mcp_servers.gamma") {
		t.Errorf("@critique launch = %+v", l)
	}

	// Verify zero degraded sandbox warnings (especially on Claude!), and clean no-mcp degradation on agy @code.
	var sawAgyNoMCP bool
	for _, dg := range degraded {
		if dg.Kind == wf.DegradedHarnessCapability && strings.Contains(dg.Cause, "sandbox") {
			t.Errorf("unexpected sandbox DegradedHarnessCapability warning: %+v", dg)
		}
		if dg.Kind == wf.DegradedHarnessCapability && strings.Contains(dg.Cause, "no-mcp") {
			sawAgyNoMCP = true
		}
	}
	if !sawAgyNoMCP {
		t.Errorf("expected agy no-mcp DegradedHarnessCapability on @code, got: %+v", degraded)
	}

	// 4. Verify `usage --json` aggregates tokens across all 3 harnesses.
	uCode, uOut, uErr := runProfileCLI(cfg, env, "usage", runID, "--state-dir", state, "--json")
	if uCode != 0 {
		t.Fatalf("usage --json failed (%d): %s", uCode, uErr)
	}
	for _, want := range []string{`"agy"`, `"claude"`, `"codex"`} {
		if !strings.Contains(uOut, want) {
			t.Errorf("usage --json missing harness %s:\n%s", want, uOut)
		}
	}
}

type triCaptureProc struct {
	onStart func(argv []string)
	nextPid int
}

func (p *triCaptureProc) Start(argv, _ []string, _, _, _, _, _ string) (int, uint64, error) {
	if p.onStart != nil {
		p.onStart(argv)
	}
	p.nextPid++
	return 1000 + p.nextPid, 1, nil
}

func (p *triCaptureProc) State(wf.HeadlessStartedData) wf.HeadlessState { return wf.HeadlessRunning }
func (p *triCaptureProc) Stop(wf.HeadlessStartedData) error             { return nil }
func (p *triCaptureProc) Sandboxed() string                             { return "" }

func TestRoleSandboxQualifiedStatePrecedenceOverLabel(t *testing.T) {
	type (
		subState  struct{}
		leafState struct{}
		subDone   struct{}
		subStop   struct{}
		rootDone  struct{}
		rootStop  struct{}
	)
	sub := wf.New("review-sub")
	sub.Labels("critique")
	subTyped := wf.Typed[struct{}, struct{}](sub)
	leaf := wf.NewAgent[leafState, clAnswer](sub)
	sDone := wf.NewTerminal[subDone](sub, wf.Success)
	sStop := wf.NewTerminal[subStop](sub, wf.Stopped)
	sub.OnFailure(wf.Blocked, sStop)
	leaf.Spec(wf.PromptText("Inspect."), wf.Retry[leafState](wf.Const(1), leaf.To(sStop, "stop")))
	leaf.Dispatch(wf.ModelTier(wf.TierStrong), wf.OnFamily(wf.FamilyNamed("codex")))
	se := leaf.To(sDone, "ok")
	leaf.Route(func(clAnswer, wf.Ctx) wf.Edge[leafState] { return se }, se)

	root := wf.New("qual-sandbox-wf")
	st := wf.NewSub[subState](root, subTyped, func(wf.Ctx) struct{} { return struct{}{} })
	rDone := wf.NewTerminal[rootDone](root, wf.Success)
	rStop := wf.NewTerminal[rootStop](root, wf.Stopped)
	root.OnFailure(wf.Blocked, rStop)
	st.Exits(
		wf.OnExit[subDone](st.To(rDone, "done")),
		wf.OnExit[subStop](st.To(rStop, "stopped")),
	)

	var argvs [][]string
	proc := &triCaptureProc{
		onStart: func(argv []string) {
			argvs = append(argvs, slices.Clone(argv))
		},
	}

	stateRoot := t.TempDir()
	e := wf.NewEngine(wf.MemJournal(), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{root},
		RunID:           "r-qual-sb",
		Workspace:       t.TempDir(),
		StateRoot:       stateRoot,
		RunDir:          func(id wf.RunID) string { return filepath.Join(stateRoot, "runs", string(id)) },
		Harness:         "claude",
		HeadlessProcess: proc,
		Headless: &wf.HeadlessConfig{
			Sandbox: hn.SandboxOff,
			RoleSandbox: map[string]hn.HeadlessSandbox{
				"critique":             hn.SandboxWorkspaceWrite,
				"review-sub/leafState": hn.SandboxReadOnly,
			},
		},
	}).(*wf.Engine)

	id, err := e.Run(root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "coord-1"}
	ins, err := e.HandOutAs(id, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs: %v %+v", err, ins)
	}
	if _, err := e.SpawnWith(id, ins[0].Claim, co, nil, wf.SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	if len(argvs) != 1 {
		t.Fatalf("started %d processes, want 1", len(argvs))
	}
	got := strings.Join(argvs[0], " ")
	if !strings.Contains(got, "-s read-only") {
		t.Fatalf("qualified state RoleSandbox did not override label RoleSandbox:\n%s", got)
	}
}

func TestCoordinatorProfileSourceAndParamPrecedence(t *testing.T) {
	t.Run("valid user default ignores invalid workspace fallback", func(t *testing.T) {
		ws, xdg, state := t.TempDir(), t.TempDir(), t.TempDir()
		writeProfileTOML(t, filepath.Join(xdg, "super-workflow", "profiles.toml"),
			"default = \"personal\"\n[profiles.personal]\nmodel_map = [\"strong=sonnet\"]\n")
		badRepo := filepath.Join(ws, ".super-workflow", "profiles.toml")
		writeProfileTOML(t, badRepo, "invalid = [\n")

		opts := wf.ProfileLookupOptions{
			Workspace: ws,
			Env: func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return xdg
				}
				return ""
			},
		}
		rp, err := wf.ResolveProfile("", "feat", opts)
		if err != nil || rp == nil || rp.Name != "personal" || rp.Source != "user" {
			t.Fatalf("valid user default depends on workspace fallback: profile=%+v err=%v", rp, err)
		}

		// Named user profile also ignores invalid workspace fallback.
		rpNamed, err := wf.ResolveProfile("personal", "feat", opts)
		if err != nil || rpNamed == nil || rpNamed.Name != "personal" || rpNamed.Source != "user" {
			t.Fatalf("named user profile depends on workspace fallback: profile=%+v err=%v", rpNamed, err)
		}

		// CLI run succeeds under user default without reading invalid workspace fallback.
		cfg := wf.MainConfig{Defs: []wf.Registration{{Def: buildProfileConfigDef("feat")}}}
		env := map[string]string{"XDG_CONFIG_HOME": xdg, "CLAUDECODE": "1"}
		code, _, errOut := runProfileCLI(cfg, env, "run", "feat", "--workspace", ws, "--state-dir", state, "--param", "key=lazy-default")
		if code != 0 {
			t.Fatalf("CLI run failed (%d) when workspace fallback was malformed: %s", code, errOut)
		}

		// Requesting a profile not in user file consults workspace fallback and fails strictly.
		if _, err := wf.ResolveProfile("repo-only", "feat", opts); err == nil || !strings.Contains(err.Error(), badRepo) {
			t.Fatalf("expected malformed workspace fallback error when repo-only profile requested, got: %v", err)
		}

		// Exhaustive catalog inspection (LoadProfileCatalog / workflow profiles) still validates workspace file.
		if _, err := wf.LoadProfileCatalog(opts); err == nil || !strings.Contains(err.Error(), badRepo) {
			t.Fatalf("expected LoadProfileCatalog to validate workspace fallback, got: %v", err)
		}
		pCode, _, pErr := runProfileCLI(cfg, env, "profiles", "--workspace", ws)
		if pCode != 2 || !strings.Contains(pErr, badRepo) {
			t.Fatalf("workflow profiles exit=%d stderr=%q, want exit 2 naming %s", pCode, pErr, badRepo)
		}
	})

	t.Run("user default none ignores invalid workspace fallback while missing user default consults it", func(t *testing.T) {
		ws, xdg := t.TempDir(), t.TempDir()
		userFile := filepath.Join(xdg, "super-workflow", "profiles.toml")
		badRepo := filepath.Join(ws, ".super-workflow", "profiles.toml")
		writeProfileTOML(t, userFile, "default = \"none\"\n[profiles.personal]\nmodel_map = [\"strong=sonnet\"]\n")
		writeProfileTOML(t, badRepo, "invalid = [\n")

		opts := wf.ProfileLookupOptions{
			Workspace: ws,
			Env: func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return xdg
				}
				return ""
			},
		}
		if rp, err := wf.ResolveProfile("", "feat", opts); err != nil || rp != nil {
			t.Fatalf("user default = \"none\" should return (nil, nil) without reading workspace fallback, got rp=%+v err=%v", rp, err)
		}

		// When user file sets no default, ResolveProfile consults workspace fallback and fails strictly.
		writeProfileTOML(t, userFile, "[profiles.personal]\nmodel_map = [\"strong=sonnet\"]\n")
		if _, err := wf.ResolveProfile("", "feat", opts); err == nil || !strings.Contains(err.Error(), badRepo) {
			t.Fatalf("expected malformed workspace fallback error when user sets no default, got: %v", err)
		}
	})

	t.Run("explicit CLI alias overrides canonical profile param and per-layer alias normalization", func(t *testing.T) {
		ws, xdg, state := t.TempDir(), t.TempDir(), t.TempDir()
		modeFile := filepath.Join(ws, "mode.txt")
		if err := os.WriteFile(modeFile, []byte("file-alias-value"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := wf.MainConfig{
			Defs: []wf.Registration{{
				Def: buildProfileConfigDef("feat"),
				Params: []wf.ParamSpec{
					{Name: "key", Required: true, Value: "<id>"},
					{Name: "roast-mode", Value: "reg-default", File: true},
				},
			}},
		}
		env := map[string]string{"XDG_CONFIG_HOME": xdg, "CLAUDECODE": "1"}

		readMode := func(runOut string) string {
			t.Helper()
			recs, err := wf.ReadJournal(state, wf.RunID(strings.TrimSpace(runOut)))
			if err != nil {
				t.Fatal(err)
			}
			var start wf.RunStartedData
			if err := json.Unmarshal(recs[0].Data, &start); err != nil {
				t.Fatal(err)
			}
			return start.Params["roast-mode"]
		}

		// 1. CLI alias overrides canonical profile param.
		writeProfileTOML(t, filepath.Join(xdg, "super-workflow", "profiles.toml"), `
default = "personal"
[profiles.personal]
params = { roast-mode = "profile-value" }
`)
		code, out, errOut := runProfileCLI(cfg, env, "run", "feat", "--workspace", ws, "--state-dir", state, "--param", "key=p1", "--param", "old-roast-mode=cli-value")
		if code != 0 {
			t.Fatalf("run exit %d: %s", code, errOut)
		}
		if got := readMode(out); got != "cli-value" {
			t.Fatalf("canonical roast-mode = %q, want explicit CLI alias value \"cli-value\"", got)
		}

		// 2. CLI file param via alias (@file) overrides canonical profile param and expands file.
		codeF, outF, errF := runProfileCLI(cfg, env, "run", "feat", "--workspace", ws, "--state-dir", state, "--param", "key=p2", "--param", "old-roast-mode=@mode.txt")
		if codeF != 0 {
			t.Fatalf("run file alias exit %d: %s", codeF, errF)
		}
		if got := readMode(outF); got != "file-alias-value" {
			t.Fatalf("file alias roast-mode = %q, want \"file-alias-value\"", got)
		}

		// 3. Workflow-scoped alias overrides base profile canonical param.
		writeProfileTOML(t, filepath.Join(xdg, "super-workflow", "profiles.toml"), `
default = "personal"
[profiles.personal]
params = { roast-mode = "base-canon" }
[profiles.personal.workflows.feat]
params = { old-roast-mode = "wf-alias" }
`)
		codeW, outW, errW := runProfileCLI(cfg, env, "run", "feat", "--workspace", ws, "--state-dir", state, "--param", "key=p3")
		if codeW != 0 {
			t.Fatalf("run wf alias exit %d: %s", codeW, errW)
		}
		if got := readMode(outW); got != "wf-alias" {
			t.Fatalf("workflow-scoped alias roast-mode = %q, want \"wf-alias\"", got)
		}

		// 4. Within a single layer (base, workflow, or CLI in either flag order), canonical beats alias.
		writeProfileTOML(t, filepath.Join(xdg, "super-workflow", "profiles.toml"), `
default = "personal"
[profiles.personal]
params = { roast-mode = "base-canon", old-roast-mode = "base-alias" }
`)
		codeB, outB, errB := runProfileCLI(cfg, env, "run", "feat", "--workspace", ws, "--state-dir", state, "--param", "key=p4")
		if codeB != 0 {
			t.Fatalf("run same-layer base exit %d: %s", codeB, errB)
		}
		if got := readMode(outB); got != "base-canon" {
			t.Fatalf("same-layer base roast-mode = %q, want \"base-canon\"", got)
		}

		codeC1, outC1, errC1 := runProfileCLI(cfg, env, "run", "feat", "--workspace", ws, "--state-dir", state,
			"--param", "key=p5", "--param", "roast-mode=cli-canon", "--param", "old-roast-mode=cli-alias")
		if codeC1 != 0 {
			t.Fatalf("run same-layer CLI exit %d: %s", codeC1, errC1)
		}
		if got := readMode(outC1); got != "cli-canon" {
			t.Fatalf("same-layer CLI roast-mode = %q, want \"cli-canon\"", got)
		}
	})
}
