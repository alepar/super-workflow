package wf_test

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func TestWorkspaceDefaultVisibilityAndPreflight(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(ws)

	var seen []wf.PreflightContext
	cfg := wf.MainConfig{
		Binary: "wf",
		Defs: []wf.Registration{{
			Def: clAgentDef("ws-vis"),
			Preflight: []wf.PreflightCheck{{
				Name: "record-workspace",
				Run: func(c wf.PreflightContext) *wf.Refusal {
					seen = append(seen, c)
					return nil
				},
			}},
		}},
		Adapters: wf.NewAdapters(),
	}

	// Omitting --workspace prints a stderr note and marks WorkspaceImplicit in preflight.
	var out1, err1 bytes.Buffer
	state1 := t.TempDir()
	if code := wf.CLI(cfg, []string{"run", "ws-vis", "--run-id", "r1", "--state-dir", state1}, &out1, &err1); code != 0 {
		t.Fatalf("implicit run exited %d: %s", code, err1.String())
	}
	if !strings.Contains(err1.String(), "note: --workspace omitted; using current directory "+realWS) {
		t.Errorf("stderr lacks implicit workspace note:\n%s", err1.String())
	}
	if len(seen) != 1 || !seen[0].WorkspaceImplicit || seen[0].Workspace != realWS {
		t.Fatalf("preflight implicit = %+v, want WorkspaceImplicit=true Workspace=%q", seen, realWS)
	}

	// Human status view shows the effective workspace.
	var stOut, stErr bytes.Buffer
	if code := wf.CLI(cfg, []string{"wf", "status", "--run-id", "r1", "--state-dir", state1, "--full"}, &stOut, &stErr); code != 0 {
		t.Fatalf("status exited %d: %s", code, stErr.String())
	}
	if !strings.Contains(stOut.String(), "workspace: "+realWS+"\n") {
		t.Errorf("status output lacks workspace line:\n%s", stOut.String())
	}

	// Passing --workspace suppresses the implicit note and sets WorkspaceImplicit=false.
	var out2, err2 bytes.Buffer
	state2 := t.TempDir()
	if code := wf.CLI(cfg, []string{"run", "ws-vis", "--run-id", "r2", "--state-dir", state2, "--workspace", ws}, &out2, &err2); code != 0 {
		t.Fatalf("explicit run exited %d: %s", code, err2.String())
	}
	if strings.Contains(err2.String(), "--workspace omitted") {
		t.Errorf("explicit --workspace still printed omitted note:\n%s", err2.String())
	}
	if len(seen) != 2 || seen[1].WorkspaceImplicit || seen[1].Workspace != realWS {
		t.Fatalf("preflight explicit = %+v, want WorkspaceImplicit=false Workspace=%q", seen[1], realWS)
	}
}
