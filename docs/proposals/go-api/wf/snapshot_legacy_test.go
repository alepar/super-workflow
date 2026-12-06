package wf_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	bdadapter "github.com/alepar/super-workflow/docs/proposals/go-api/bd"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func TestSnapshotForkRefusesUntypedSourcePathsBeforeWriting(t *testing.T) {
	for _, root := range []string{"state", "workspace", "state-embedded", "workspace-embedded", "state-dot", "workspace-dot", "state-parent", "workspace-parent", "state-double", "workspace-double", "state-dot-embedded", "state-root", "workspace-root"} {
		t.Run(root, func(t *testing.T) {
			embedded := strings.HasSuffix(root, "-embedded")
			root = strings.TrimSuffix(root, "-embedded")
			variant := ""
			if i := strings.IndexByte(root, '-'); i >= 0 {
				variant, root = root[i+1:], root[:i]
			}
			workspace, state := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "data"), []byte("source"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(state, "worktrees", "legacy")
			if root == "workspace" {
				path = filepath.Join(workspace, "worktrees", "legacy")
			}
			switch variant {
			case "root":
				path = strings.Replace(filepath.Dir(filepath.Dir(path)), "/", "/./", 1)
			case "dot":
				path = strings.Replace(path, "/", "/./", 1)
			case "parent":
				path = strings.Replace(path, "/", "/unused/../", 1)
			case "double":
				path = strings.ReplaceAll(path, "/", "//")
			}
			if embedded {
				path = "cat \"" + path + "\" | head"
			}
			d := wf.New("legacy-snapshot")
			a := wf.NewAgent[snapshotStart, string](d)
			done := wf.NewTerminal[snapshotDone](d, wf.Success)
			a.Spec(wf.PromptText("work"), wf.Retry[snapshotStart](wf.Const(1), a.To(done, "stop")))
			finish := a.To(done, "finished")
			a.Route(func(string, wf.Ctx) wf.Edge[snapshotStart] { return finish }, finish)
			reg := wf.NewAdapters()
			_ = reg.Register(&snapshotRuntime{})
			e := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
				Defs: []*wf.Def{d}, Workspace: workspace, StateRoot: state, Snapshots: true,
				RunDir: func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) },
			}).(*wf.Engine)
			// The run's options are engine-owned operational state a fork
			// carries as recorded: an untyped source path there refuses it.
			run, err := e.Run(d, nil, map[string]string{"tool": path})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = e.Next(run, ""); err != nil {
				t.Fatal(err)
			}
			records, err := wf.ReadJournal(state, run)
			if err != nil {
				t.Fatal(err)
			}
			var seq int64
			for _, rec := range records {
				if rec.Kind == wf.JournalWorldSnapshot {
					seq = rec.Seq
				}
			}
			out := filepath.Join(t.TempDir(), "fork")
			_, err = e.ForkSnapshot(run, seq, out)
			if err == nil || !strings.Contains(err.Error(), "untyped paths under the source "+root+" root") {
				t.Fatalf("legacy fork: %v", err)
			}
			if _, err = os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("refusal wrote destination: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(workspace, "data")); err != nil || string(got) != "source" {
				t.Fatalf("source changed: %q, %v", got, err)
			}
		})
	}
}

// unrelocatableOutput is a command runtime whose result names path as its
// full output: an engine-owned path the fork would read, outside the
// engine's own effects directory, so the fork-time check refuses it (a
// plan's effect args stop being read once the transition consumed it).
type unrelocatableOutput struct{ path string }

func (*unrelocatableOutput) Ops() []string { return []string{"shell.run"} }
func (*unrelocatableOutput) Read(string, wf.ObservationDesc) (json.RawMessage, error) {
	return nil, nil
}
func (u *unrelocatableOutput) Apply(string, wf.ExternalEffect) (json.RawMessage, error) {
	return json.Marshal(wf.RunResult{Output: u.path})
}
func (*unrelocatableOutput) Check(string, wf.ExternalEffect) (wf.EffectStatus, error) {
	return wf.EffectNotDone, nil
}

type legacyBdSnapshotRuntime struct{}

func (*legacyBdSnapshotRuntime) Ops() []string { return []string{"bd.show"} }
func (*legacyBdSnapshotRuntime) Read(string, wf.ObservationDesc) (json.RawMessage, error) {
	return nil, nil
}
func (*legacyBdSnapshotRuntime) Apply(string, wf.ExternalEffect) (json.RawMessage, error) {
	return nil, nil
}
func (*legacyBdSnapshotRuntime) Check(string, wf.ExternalEffect) (wf.EffectStatus, error) {
	return wf.EffectDone, nil
}
func (*legacyBdSnapshotRuntime) SnapshotPreflight(wf.SnapshotRequest) error { return nil }
func (*legacyBdSnapshotRuntime) Snapshot(wf.SnapshotRequest) (json.RawMessage, error) {
	return json.RawMessage(`{"version":1,"tracker":"embedded"}`), nil
}
func (*legacyBdSnapshotRuntime) Restore(wf.RestoreRequest, json.RawMessage) error { return nil }

// A checkpoint recorded by an earlier engine version with a "bd" adapter
// snapshot is refused cleanly on fork and rewind once bd no longer implements
// WorldSnapshotter.
func TestRewindRefusesLegacyBdAdapterSnapshot(t *testing.T) {
	workspace, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "data"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := twoAttemptDef()
	legacyReg := wf.NewAdapters()
	for _, rt := range []wf.AdapterRuntime{&snapshotRuntime{}, &legacyBdSnapshotRuntime{}} {
		if err := legacyReg.Register(rt); err != nil {
			t.Fatal(err)
		}
	}
	opts := wf.EngineOptions{
		Defs: []*wf.Def{d}, Workspace: workspace, StateRoot: state, Snapshots: true,
		RunDir: func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) },
	}
	legacyEngine := wf.NewEngine(wf.FileJournal(state), legacyReg, opts).(*wf.Engine)
	run, err := legacyEngine.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := legacyEngine.Next(run, "")
	if err != nil || len(ins) != 1 {
		t.Fatalf("next: %+v %v", ins, err)
	}
	if _, err := legacyEngine.FailedAs(run, ins[0].Name, "stop for rewind", wf.FailBlocked); err != nil {
		t.Fatal(err)
	}
	if err := legacyEngine.Recover(run, ins[0].Name, wf.RecoveryGiveUp); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyEngine.Next(run, ""); err != nil {
		t.Fatal(err)
	}
	recs, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	var bdSeq int64
	for _, r := range recs {
		if r.Kind == wf.JournalWorldSnapshot {
			bdSeq = r.Seq
			break
		}
	}
	if bdSeq == 0 {
		t.Fatal("missing world snapshot")
	}

	upgradedReg := wf.NewAdapters()
	for _, rt := range []wf.AdapterRuntime{&snapshotRuntime{}, bdadapter.Runtime(bdadapter.Config{})} {
		if err := upgradedReg.Register(rt); err != nil {
			t.Fatal(err)
		}
	}
	e := wf.NewEngine(wf.FileJournal(state), upgradedReg, opts).(*wf.Engine)

	for name, call := range map[string]func(string) (wf.SnapshotFork, error){
		"rewind-died": func(out string) (wf.SnapshotFork, error) { return e.RewindInto(run, "died", out) },
		"rewind-seq": func(out string) (wf.SnapshotFork, error) {
			return e.RewindInto(run, strconv.FormatInt(bdSeq, 10), out)
		},
		"fork-snapshot": func(out string) (wf.SnapshotFork, error) { return e.ForkSnapshot(run, bdSeq, out) },
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "fork")
			_, err := call(out)
			if !errors.Is(err, wf.ErrUnavailable) || !strings.Contains(err.Error(), `snapshot adapter "bd" unavailable`) {
				t.Fatalf("%s = %v, want ErrUnavailable naming snapshot adapter \"bd\"", name, err)
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Fatalf("%s created destination directory: %v", name, statErr)
			}
		})
	}
}
