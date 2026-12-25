package wftest_test

// Owns: the wftest test binary's process-wide environment: a run of these
// tests is never an ambient harness's (an agy shell's conversation marker and
// records root included), whatever shell hosts it.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/internal/foldcheck"
	"github.com/alepar/super-workflow/docs/proposals/go-api/internal/testgit"
)

// harnessEnvVars are the variables a harness's shell sets that the engine
// reads to detect or classify a caller, or to size a call: every registered
// adapter's markers, every ANTIGRAVITY_* variable in the environment, and the
// non-marker ones the engine reads beside them. Derived from the registry.
// A copy of package wf's test helper: a separate test binary cannot see it.
func harnessEnvVars() []string {
	vars := []string{"CODEX_SESSION_ID", "BASH_DEFAULT_TIMEOUT_MS", "TERMINAL_TIMEOUT", "HERMES_DELEGATED_CHILD_CONTEXT", "HERMES_KANBAN_TASK", "OPENCODE_PARENT_SESSION_ID", "OPENCODE_EXPERIMENTAL_BASH_DEFAULT_TIMEOUT_MS"}
	for _, n := range harness.Names() {
		vars = append(vars, harness.For(n).Identity().Markers...)
	}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "ANTIGRAVITY_") {
			vars = append(vars, k)
		}
	}
	return vars
}

func TestMain(m *testing.M) {
	testgit.Isolate()
	foldcheck.Enable() // every fold of a delta under the lock is checked against the full fold
	for _, k := range harnessEnvVars() {
		os.Unsetenv(k)
	}
	for _, k := range []string{"OPENROUTER_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		os.Unsetenv(k)
	}
	var tempDirs []string
	for _, k := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "HERMES_HOME", "PI_CODING_AGENT_DIR", "XDG_CONFIG_HOME"} {
		dir, err := os.MkdirTemp("", "wftest-"+strings.ToLower(k))
		if err != nil {
			panic(err)
		}
		tempDirs = append(tempDirs, dir)
		os.Setenv(k, dir)
	}
	stubBins, err := os.MkdirTemp("", "wftest-stub-bins")
	if err != nil {
		panic(err)
	}
	tempDirs = append(tempDirs, stubBins)
	for _, bin := range []string{"agy", "pi"} {
		if err := os.WriteFile(filepath.Join(stubBins, bin), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			panic(err)
		}
	}
	os.Setenv("PATH", stubBins+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := m.Run()
	for _, d := range tempDirs {
		os.RemoveAll(d)
	}
	os.Exit(code)
}

// TestAmbientHarnessEnvIsCleared: re-executed under an agy shell's variables,
// TestMain leaves none of them set.
func TestAmbientHarnessEnvIsCleared(t *testing.T) {
	if os.Getenv("WF_TEST_ENV_PROBE") == "1" {
		for _, k := range []string{"ANTIGRAVITY_APP_DATA_DIR", "ANTIGRAVITY_CONVERSATION_ID"} {
			if v := os.Getenv(k); v != "" {
				t.Errorf("%s = %q survived TestMain", k, v)
			}
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAmbientHarnessEnvIsCleared$", "-test.count=1")
	cmd.Env = append(os.Environ(), "ANTIGRAVITY_CONVERSATION_ID=c", "ANTIGRAVITY_APP_DATA_DIR="+t.TempDir(), "WF_TEST_ENV_PROBE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("probe under an agy shell failed: %v\n%s", err, out)
	}
}
