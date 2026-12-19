package wf_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/childenv"
	harnesspkg "github.com/alepar/super-workflow/docs/proposals/go-api/harness"

	wf "github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func hhDef(t *testing.T, name, family string) *wf.Def {
	t.Helper()
	type hhStep struct{}
	type hhOut struct{ OK bool }
	type hhDone struct{}
	type hhStop struct{}
	d := wf.New(name)
	a := wf.NewAgent[hhStep, hhOut](d)
	done := wf.NewTerminal[hhDone](d, wf.Success)
	stop := wf.NewTerminal[hhStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(wf.PromptText("Do the task."), wf.Retry[hhStep](wf.Const(2), a.To(stop, "exhausted")))
	a.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed(family)))
	a.Then(a.To(done, "ok"))
	return d
}

func hhRig(t *testing.T, family, coord string, opts wf.EngineOptions) *drRig {
	t.Helper()
	r := newDrRig(t, hhDef(t, "hh-"+family, family), coord, drTurnEnded, opts)
	r.step(wf.DriveGoing)
	return r
}

// A run that names a child-handle variable starts every headless child with
// it set to a handle the engine minted for that start: the first child and
// the one restarted after it get different handles, and each one's is the
// same in its environment, its launch record and status. The coordinator's
// own copy of the variable, and the identities the run drops (here a pane
// and a terminal id, as a workflow seating children in herdr-threads
// does), do not reach the child.
func TestHeadlessChildCarriesAMintedHandle(t *testing.T) {
	cfg := &wf.HeadlessConfig{HandleEnv: "HERDR_THREADS_SEAT_NAME", EnvDrop: []string{"HERDR_PANE_ID", "HC_TERMINAL_ID"}}
	r := newDrRig(t, hhDef(t, "handle", "claude"), "codex", drTurnEnded, wf.EngineOptions{Headless: cfg})
	r.d.Environ = []string{"KEEP=1", "HERDR_THREADS_SEAT_NAME=the-coordinators-own", "HERDR_PANE_ID=p1", "HC_TERMINAL_ID=t1"}
	seen := map[string]bool{}
	for start := 1; start <= 2; start++ {
		// The first step starts a child; after it ends its turn without
		// reporting, the next two offer and take the restart.
		for r.p.starts < start {
			r.step(wf.DriveGoing)
		}
		recs := journalOf(t, r, wf.JournalHeadlessStarted)
		handle := recs[len(recs)-1].Handle
		if handle == "" || handle == "the-coordinators-own" || seen[handle] {
			t.Fatalf("start %d: the launch record's handle is %q, want a newly minted one", start, handle)
		}
		seen[handle] = true
		var named []string
		for _, kv := range r.p.env {
			if kv != "KEEP=1" && len(harnesspkg.ScrubbedEnv([]string{kv}, []string{"HERDR_*", "HC_*"})) == 0 {
				named = append(named, kv)
			}
		}
		// What the supervisor then starts the child with: its own
		// normalization of that environment, in the child's directory.
		if launch := childenv.InDir(childenv.For(childenv.Command, r.p.env), t.TempDir()); !slices.Contains(launch, "HERDR_THREADS_SEAT_NAME="+handle) {
			t.Errorf("start %d: the handle %s does not survive the supervisor's launch environment: %q", start, handle, launch)
		}
		if !slices.Equal(named, []string{"HERDR_THREADS_SEAT_NAME=" + handle}) || !slices.Contains(r.p.env, "KEEP=1") {
			t.Errorf("start %d: of the seat identities the child got %q, want only its handle %s", start, named, handle)
		}
		st, err := r.e.Status(r.d.Run)
		if err != nil {
			t.Fatal(err)
		}
		wantUnit := recs[len(recs)-1].Name
		foundUnit := false
		var shown []string
		for _, u := range st.Units {
			if u.Handle != "" {
				shown = append(shown, u.Handle)
			}
			if u.Name == wantUnit && u.Handle == handle {
				foundUnit = true
			}
		}
		if !foundUnit || len(shown) != start {
			t.Errorf("start %d: status shows handles %q (found %s=%s: %v), want %d handles including %s", start, shown, wantUnit, handle, foundUnit, start, handle)
		}
	}
}

// Without the option no child is named and nothing is recorded.
func TestHeadlessChildHasNoHandleByDefault(t *testing.T) {
	r := hhRig(t, "claude", "codex", wf.EngineOptions{})
	if recs := journalOf(t, r, wf.JournalHeadlessStarted); recs[len(recs)-1].Handle != "" {
		t.Errorf("a child was named unasked: %+v", recs)
	}
}

// The handle variable cannot be one the launch of a child owns: the unit
// binding, a harness's identity or login home, or a billing variable. A
// run naming one is refused on the library path before anything is
// journaled, and the flag refuses it on the command line.
func TestHandleVariableCannotBeOneTheLaunchOwns(t *testing.T) {
	def := hhDef(t, "handle-reserved", "claude")
	for _, name := range []string{harnesspkg.ParentVar, harnesspkg.ClaimVar, "ANTHROPIC_API_KEY", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "CLAUDE_CODE_SESSION_ID", "PWD", "PATH", "HOME", "GIT_DIR", "GIT_NAMESPACE", "1BAD", "A=B", "a b"} {
		j := wf.MemJournal()
		e := wf.NewEngine(j, wf.NewAdapters(), wf.EngineOptions{Defs: []*wf.Def{def}, RunID: "r1", StateRoot: t.TempDir(), Harness: "codex", Headless: &wf.HeadlessConfig{HandleEnv: name}}).(*wf.Engine)
		if _, err := e.Run(def, nil, nil); !errors.Is(err, wf.ErrRejected) {
			t.Errorf("a run with the handle variable %q: %v, want it refused", name, err)
		}
		if recs, _ := j.Records("r1"); len(recs) != 0 {
			t.Errorf("the refused run with %q journaled %d records", name, len(recs))
		}
		var out, errOut bytes.Buffer
		if code := wf.CLI(wf.MainConfig{}, []string{"run", "x", "--child-handle-env", name}, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "child-handle-env") {
			t.Errorf("run --child-handle-env %q was not refused by the flag (exit %d):\n%s", name, code, errOut.String())
		}
	}
}

// The child's bindings to its unit are in its environment once each, with
// the handle beside them: the handle replaced neither.
func TestHandleLeavesTheUnitBindingsAlone(t *testing.T) {
	r := hhRig(t, "claude", "codex", wf.EngineOptions{Headless: &wf.HeadlessConfig{HandleEnv: "SEAT_NAME"}})
	recs := journalOf(t, r, wf.JournalHeadlessStarted)
	rec := recs[len(recs)-1]
	if !slices.Contains(r.p.env, harnesspkg.ClaimVar+"="+rec.Claim) || !slices.Contains(r.p.env, "SEAT_NAME="+rec.Handle) {
		t.Errorf("the child's environment lacks its claim or its handle: %+v", rec)
	}
}
