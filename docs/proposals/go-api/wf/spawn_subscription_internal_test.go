package wf

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// subscriptionRun is a run of a library Engine with no HeadlessCheck (so
// no preflight ever ran) whose claude unit is offered, under
// SubscriptionOnly plus cfg's own settings. bin is a directory holding an
// executable named claude; login is what its login check prints.
func subscriptionRun(t *testing.T, login string, cfg HeadlessConfig) (r *ssRun, bin string) {
	t.Helper()
	bin = t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	check := loginCheck
	var root string
	loginCheck = func(argv, env []string, dir string) ([]byte, int) {
		if !slices.Equal(argv, []string{filepath.Join(bin, "claude"), "auth", "status"}) {
			t.Errorf("the login check ran %v, want the claude on the child's PATH", argv)
		}
		if dir != root {
			t.Errorf("the login check ran in %q, want the directory the child starts in, %q", dir, root)
		}
		return []byte(login), 0
	}
	t.Cleanup(func() { loginCheck = check })
	cfg.SubscriptionOnly = true
	return newSSRun(t, func(o *EngineOptions) { o.Headless, root = &cfg, o.StateRoot }), bin
}

const (
	loginSubscription = `{"loggedIn": true, "authMethod": "claude.ai"}`
	loginAPIKey       = `{"loggedIn": true, "authMethod": "api_key"}`
)

// The spawn itself enforces a subscription-only run, on an Engine that has
// no preflight: it proves the login in the child's own environment and
// starts the very program it proved. Whatever it cannot prove it refuses
// before anything is claimed, journaled or started.
func TestSubscriptionOnlySpawnProvesTheLoginItStarts(t *testing.T) {
	t.Run("a proven subscription starts the proven program", func(t *testing.T) {
		r, bin := subscriptionRun(t, loginSubscription, HeadlessConfig{})
		if _, err := r.e.SpawnWith(r.id, r.claim, r.co, []string{"PATH=" + bin, "ANTHROPIC_API_KEY=metered"}, SpawnOptions{}); err != nil {
			t.Fatal(err)
		}
		if r.p.started != 1 || len(r.p.argv) == 0 || r.p.argv[0] != filepath.Join(bin, "claude") {
			t.Errorf("started %d with argv %v, want the absolute path of the claude whose login was proven", r.p.started, r.p.argv)
		}
	})
	refused := func(t *testing.T, r *ssRun, environ []string, want string) {
		t.Helper()
		before := r.kinds(t)
		_, err := r.e.SpawnWith(r.id, r.claim, r.co, environ, SpawnOptions{SingleShot: true})
		if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), want) {
			t.Fatalf("spawn: %v, want a refusal holding %q", err, want)
		}
		if after := r.kinds(t); !slices.Equal(before, after) || r.p.started != 0 {
			t.Errorf("the refused spawn started %d children and wrote records: %v, was %v", r.p.started, after, before)
		}
	}
	t.Run("another kind of login", func(t *testing.T) {
		r, bin := subscriptionRun(t, loginAPIKey, HeadlessConfig{})
		refused(t, r, []string{"PATH=" + bin}, "does not report a subscription login")
	})
	t.Run("the program is not on the child's PATH", func(t *testing.T) {
		r, _ := subscriptionRun(t, loginSubscription, HeadlessConfig{})
		refused(t, r, []string{"PATH=" + t.TempDir()}, "is not on the child's PATH")
	})
	t.Run("a launch of the run's own", func(t *testing.T) {
		r, bin := subscriptionRun(t, loginSubscription, HeadlessConfig{Cmd: map[string][]string{"claude": {"wrapper", "claude"}}})
		refused(t, r, []string{"PATH=" + bin}, "a launch of the run's own")
	})
}

// unprovenHeadless is a Headless adapter with no SubscriptionProof capability.
type unprovenHeadless struct{}

func (unprovenHeadless) EnvSpec() harness.HeadlessEnvSpec {
	return harness.HeadlessEnvSpec{DefaultBin: "unproven", LoginHomeVar: "UNPROVEN_HOME"}
}
func (unprovenHeadless) Capabilities() harness.HeadlessCapabilities {
	caps := harness.HeadlessFor("claude").Capabilities()
	caps.SubscriptionProof = harness.Unsupported("unproven login check")
	return caps
}
func (unprovenHeadless) CheckVersion([]byte, int) error { return nil }
func (unprovenHeadless) LoginCheck(bin string) harness.HeadlessLoginSpec {
	if bin == "" {
		bin = "unproven"
	}
	return harness.HeadlessLoginSpec{
		Argv:     []string{bin, "login"},
		LoggedIn: func([]byte, int) bool { return true },
	}
}
func (unprovenHeadless) ValidateModel(string) error    { return nil }
func (unprovenHeadless) ValidateToolRule(string) error { return nil }
func (unprovenHeadless) EffortLadder() []string        { return nil }
func (unprovenHeadless) PromptDelivery() harness.PromptDeliverySpec {
	return harness.PromptDeliverySpec{}
}
func (unprovenHeadless) SessionID(string) string                         { return "" }
func (unprovenHeadless) ToolPrefixKey(harness.HeadlessToolPolicy) string { return "" }
func (unprovenHeadless) BuildLaunch(harness.LaunchContext, harness.HeadlessSpawn) (harness.LaunchPlan, error) {
	return harness.LaunchPlan{Argv: []string{"unproven"}}, nil
}
func (unprovenHeadless) DriveLaunch(context.Context, harness.HeadlessDriveIO) error {
	return errors.New("unproven does not use a protocol driver")
}
func (unprovenHeadless) ReadStream(string) harness.HeadlessReading                 { return harness.HeadlessReading{} }
func (unprovenHeadless) ReadTail(string) harness.HeadlessReading                   { return harness.HeadlessReading{} }
func (unprovenHeadless) ReadInit(string) harness.HeadlessInit                      { return harness.HeadlessInit{} }
func (unprovenHeadless) EnrichUsage(harness.Env, string, *harness.HeadlessReading) {}
func (unprovenHeadless) Fork() harness.Forker                                      { return nil }
func (unprovenHeadless) Resume() harness.Resumer                                   { return nil }

// A harness whose login check proves no login kind is refused; a run that
// did not ask is not checked at all.
func TestSubscriptionLaunchRefusesAnUnprovenHarness(t *testing.T) {
	check := loginCheck
	loginCheck = func(argv, _ []string, _ string) ([]byte, int) {
		t.Errorf("a login check ran: %v", argv)
		return nil, 0
	}
	t.Cleanup(func() { loginCheck = check })
	if _, err := subscriptionLaunch(&HeadlessConfig{SubscriptionOnly: true}, "unproven", unprovenHeadless{}, []string{"PATH=/usr/bin"}, "/w"); err == nil || !strings.Contains(err.Error(), "does not prove which kind of login") {
		t.Errorf("unproven harness under subscription-only: %v", err)
	}
	codex := harness.HeadlessFor("codex")
	for _, cfg := range []*HeadlessConfig{nil, {}, {Cmd: map[string][]string{"codex": {"x"}}}} {
		if bin, err := subscriptionLaunch(cfg, "codex", codex, nil, "/w"); bin != "" || err != nil {
			t.Errorf("a run that did not ask was checked: %q %v", bin, err)
		}
	}
}

func TestSubscriptionLaunchCodex(t *testing.T) {
	bin := t.TempDir()
	codexBin := filepath.Join(bin, "codex")
	if err := os.WriteFile(codexBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	codex := harness.HeadlessFor("codex")
	orig := loginCheck
	t.Cleanup(func() { loginCheck = orig })

	loginCheck = func(argv, _ []string, _ string) ([]byte, int) {
		if !slices.Equal(argv, []string{codexBin, "login", "status"}) {
			t.Errorf("login argv = %v", argv)
		}
		return []byte("WARNING: path aliases\nLogged in using ChatGPT\n"), 0
	}
	got, err := subscriptionLaunch(&HeadlessConfig{SubscriptionOnly: true}, "codex", codex, []string{"PATH=" + bin}, "/w")
	if err != nil || got != codexBin {
		t.Fatalf("ChatGPT login: got (%q, %v), want (%q, nil)", got, err, codexBin)
	}

	loginCheck = func(_, _ []string, _ string) ([]byte, int) {
		return []byte("Logged in using API key\n"), 0
	}
	if _, err := subscriptionLaunch(&HeadlessConfig{SubscriptionOnly: true}, "codex", codex, []string{"PATH=" + bin}, "/w"); err == nil || !strings.Contains(err.Error(), "does not report a subscription login") {
		t.Fatalf("API key login: err = %v, want subscription refusal", err)
	}
}
