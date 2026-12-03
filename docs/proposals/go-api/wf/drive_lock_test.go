package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// drJournal reports the run's lock held, as the file backend does once its
// bounded wait ran out, on the Lock calls whose number (counted from the
// last arm) is in held.
type drJournal struct {
	wf.Journal
	calls int
	held  map[int]bool
}

func (j *drJournal) arm(held ...int) {
	j.calls, j.held = 0, map[int]bool{}
	for _, n := range held {
		j.held[n] = true
	}
}

func (j *drJournal) Lock(run wf.RunID) (func(), error) {
	j.calls++
	if j.held[j.calls] {
		return nil, fmt.Errorf("%w: held by pid 1", wf.ErrRunLocked)
	}
	return j.Journal.Lock(run)
}

// drProc is a HeadlessProcess whose child writes stream to its stdout and
// is gone at once, without reporting.
type drProc struct {
	stream string
	starts int
	argv   []string   // the last start's launch line
	env    []string   // and its environment
	stdin  string     // and what its stdin file held
	argvs  [][]string // every start's launch line
	stdins []string   // and stdin
	// onStart, when set, runs at the nth start, before it returns.
	onStart func(n int)
	// state, when set, is what State says.
	state func() wf.HeadlessState
	stops int // Stop calls
}

func (p *drProc) Start(argv, env []string, _, stdin, stdout, _, _ string) (int, uint64, error) {
	p.starts++
	p.argv, p.env = argv, env
	if b, err := os.ReadFile(stdin); err == nil {
		p.stdin = string(b)
	}
	p.argvs, p.stdins = append(p.argvs, argv), append(p.stdins, p.stdin)
	if p.onStart != nil {
		p.onStart(p.starts)
	}
	return 4000 + p.starts, 1, os.WriteFile(stdout, []byte(p.stream), 0o600)
}

// journalOf is the payloads of r's journal records of kind k.
func journalOf(t *testing.T, r *drRig, k wf.JournalKind) []wf.HeadlessStartedData {
	t.Helper()
	unlock, err := r.j.Journal.Lock(r.d.Run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	recs, err := r.j.Records(r.d.Run)
	if err != nil {
		t.Fatal(err)
	}
	var out []wf.HeadlessStartedData
	for _, rec := range recs {
		if rec.Kind != k {
			continue
		}
		var d wf.HeadlessStartedData
		if err := json.Unmarshal(rec.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}
func (p *drProc) State(wf.HeadlessStartedData) wf.HeadlessState {
	if p.state != nil {
		return p.state()
	}
	return wf.HeadlessExited
}
func (p *drProc) Stop(wf.HeadlessStartedData) error { p.stops++; return nil }
func (p *drProc) Sandboxed() string                 { return "" }

const (
	drTurnEnded = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed"}` + "\n"
	drCodexFail = `{"type":"turn.failed","error":{"message":"You have hit your usage limit."}}` + "\n"
)

// drRig is a run of one unit of child harness family, driven as coord.
type drRig struct {
	t   *testing.T
	j   *drJournal
	p   *drProc
	e   *wf.Engine
	d   *wf.RunDriver
	out *bytes.Buffer

	def    *wf.Def // set by spRig
	runDir string
}

func newDrRig(t *testing.T, def *wf.Def, coord, stream string, opts wf.EngineOptions) *drRig {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	r := &drRig{t: t, j: &drJournal{Journal: wf.MemJournal()}, p: &drProc{stream: stream}, out: &bytes.Buffer{}}
	opts.Defs, opts.RunID, opts.StateRoot, opts.HeadlessProcess, opts.Harness = []*wf.Def{def}, "r1", t.TempDir(), r.p, coord
	r.e = wf.NewEngine(r.j, wf.NewAdapters(), opts).(*wf.Engine)
	id, err := r.e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.d = &wf.RunDriver{Run: id, Coordinator: wf.Coordinator{Harness: coord, Session: "s1"}, SingleShot: true, Out: r.out}
	return r
}

// step is one Step with the run's lock held on the given Lock calls of it;
// it returns what the step printed.
func (r *drRig) step(want wf.DriveState, held ...int) string {
	r.t.Helper()
	r.j.arm(held...)
	r.out.Reset()
	got, err := r.d.Step(r.e)
	if err != nil || got != want {
		r.t.Fatalf("Step = %v, %v; want %v\n%s", got, err, want, r.out)
	}
	return r.out.String()
}

// lockOf finds which Lock call of a step is the action's: the first whose
// being held keeps the line the action prints out of the step's output.
// The probe runs on a rig of its own, built the same way.
func lockOf(t *testing.T, mk func() *drRig, line string) int {
	t.Helper()
	for n := 2; n <= 6; n++ {
		r := mk()
		r.j.arm(n)
		if _, err := r.d.Step(r.e); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.out.String(), line) && r.j.calls >= n {
			t.Logf("%q is guarded by Lock call %d of %d", line, n, r.j.calls)
			return n
		}
	}
	t.Fatalf("no Lock call of the step guards %q", line)
	return 0
}

// A spawn that finds the run locked starts nothing and is not a pause: the
// next step starts the child with the claim the unit was handed out with,
// once, and the unit is not handed out a second time.
func TestDriveRetriesASpawnThatFoundTheRunLocked(t *testing.T) {
	mk := func() *drRig {
		return newDrRig(t, clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop), "codex", drTurnEnded, wf.EngineOptions{})
	}
	n := lockOf(t, mk, "started clAsk#1")
	r := mk()
	if out := r.step(wf.DriveGoing, n); strings.Contains(out, "started") || strings.Contains(out, "paused") || r.p.starts != 0 {
		t.Fatalf("a locked spawn: %d starts\n%s", r.p.starts, out)
	}
	if rs, err := r.e.Status(r.d.Run); err != nil || len(rs.Units) != 1 || rs.Units[0].Name != "clAsk#1" || rs.Units[0].State != "handed" {
		t.Fatalf("after the locked spawn the unit is not the one handed out: %+v %v", rs.Units, err)
	}
	// The child it starts is the first hand-out's: no second hand-out came
	// between (a second would be clAsk#2, after the hand-out window).
	if out := r.step(wf.DriveGoing); strings.Count(out, "started clAsk#") != 1 || !strings.Contains(out, "started clAsk#1 on claude") || r.p.starts != 1 {
		t.Fatalf("the retried spawn: %d starts\n%s", r.p.starts, out)
	}
}

// A restart that finds the run locked answers nothing and is not a pause:
// the next step finds the same offer and answers it once.
func TestDriveRetriesARecoveryThatFoundTheRunLocked(t *testing.T) {
	mk := func() *drRig {
		r := newDrRig(t, clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop), "codex", drTurnEnded, wf.EngineOptions{})
		r.step(wf.DriveGoing) // starts the child, which ends without reporting
		return r
	}
	n := lockOf(t, mk, "restart clAsk#1")
	r := mk()
	if out := r.step(wf.DriveGoing, n); strings.Contains(out, "restart") || strings.Contains(out, "paused") {
		t.Fatalf("a locked recovery:\n%s", out)
	}
	if out := r.step(wf.DriveGoing); strings.Count(out, "restart clAsk#1: ") != 1 {
		t.Fatalf("the retried recovery:\n%s", out)
	}
	if out := r.step(wf.DriveGoing); !strings.Contains(out, "started clAsk#2 on claude") || r.p.starts != 2 {
		t.Fatalf("after the restart: %d starts\n%s", r.p.starts, out)
	}
}

// A delegated answer that finds the run locked is not given and the gate
// is not skipped or left to a person: the next step gives it, once.
func TestDriveRetriesADelegatedAnswerThatFoundTheRunLocked(t *testing.T) {
	mk := func() *drRig {
		return newDrRig(t, drGateDef(), "codex", "", wf.EngineOptions{Delegations: map[string]string{"drGate": "yes"}})
	}
	n := lockOf(t, mk, "answered drGate")
	r := mk()
	if out := r.step(wf.DriveGoing, n); strings.Contains(out, "answered") || strings.Contains(out, "paused") || strings.Contains(out, "ended") {
		t.Fatalf("a locked answer:\n%s", out)
	}
	if out := r.step(wf.DriveGoing); strings.Count(out, "answered drGate: yes (delegated)") != 1 {
		t.Fatalf("the retried answer:\n%s", out)
	}
	if out := r.step(wf.DriveSucceeded); !strings.Contains(out, "ended: success at drYes") {
		t.Fatalf("after the answer:\n%s", out)
	}
}

// Lock contention is bounded: after DriveLockRetries steps in a row that
// found the run locked, the next returns the lock's error, typed. A step
// that got through starts the count again.
func TestDriveGivesUpOnALockThatStaysHeld(t *testing.T) {
	r := newDrRig(t, drGateDef(), "codex", "", wf.EngineOptions{})
	all := []int{1, 2, 3, 4, 5, 6, 7, 8}
	for i := 0; i < wf.DriveLockRetries; i++ {
		r.step(wf.DriveGoing, all...)
	}
	r.j.arm(all...)
	if _, err := r.d.Step(r.e); !errors.Is(err, wf.ErrRunLocked) {
		t.Fatalf("after %d locked steps: %v, want the lock's error", wf.DriveLockRetries+1, err)
	}
	r2 := newDrRig(t, clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop), "codex", drTurnEnded, wf.EngineOptions{})
	for i := 0; i < wf.DriveLockRetries; i++ {
		r2.step(wf.DriveGoing, 1)
	}
	r2.step(wf.DriveGoing) // through: the count starts again
	for i := 0; i < wf.DriveLockRetries; i++ {
		r2.step(wf.DriveGoing, all...)
	}
}

// drive restarts a child only when the engine parsed, from the child's own
// stream, the final event by which its CLI says the turn ended normally.
// A failed codex turn (whatever its error's words), and a claude stream
// that exists but is empty, is cut short inside its final event, or holds
// only an error, rule no usage limit out: each offer is left to a person,
// and driving again does not answer it.
func TestDriveRestartsOnlyOnAParsedNormalEnd(t *testing.T) {
	claude := func(stream string) *drRig {
		return newDrRig(t, clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop), "codex", stream, wf.EngineOptions{})
	}
	said := `{"type":"assistant","message":{"content":[{"type":"text","text":"Working."}]}}` + "\n"
	for name, c := range map[string]struct {
		r    *drRig
		want string
	}{
		"a failed codex turn": {newDrRig(t, clFamilyDef("family-codex", wf.FamilyNamed("codex"), wf.TierTop), "claude", drCodexFail, wf.EngineOptions{}),
			"its CLI reported a failed turn, which may be a usage limit it did not name."},
		"an empty claude stream":              {claude(""), "its event stream holds no end of the turn, so nothing says why it stopped."},
		"a claude stream with no final event": {claude(said), "its event stream holds no end of the turn"},
		"a claude stream cut in its result":   {claude(said + drTurnEnded[:len(drTurnEnded)-20]), "its event stream holds no end of the turn"},
		"a claude turn that failed":           {claude(`{"type":"result","subtype":"error_during_execution","is_error":true}` + "\n"), "its CLI reported a failed turn"},
	} {
		c.r.step(wf.DriveGoing)
		if out := c.r.step(wf.DrivePaused); !strings.Contains(out, "paused at the recovery of clAsk#1: "+c.want) {
			t.Errorf("%s:\n%s", name, out)
		}
		if out := c.r.step(wf.DrivePaused); strings.Contains(out, "restart clAsk#1: ") || c.r.p.starts != 1 {
			t.Errorf("%s: driven again, the offer was answered (%d starts):\n%s", name, c.r.p.starts, out)
		}
	}
	ended := claude(said + drTurnEnded)
	ended.step(wf.DriveGoing)
	if out := ended.step(wf.DriveGoing); !strings.Contains(out, "restart clAsk#1: ") {
		t.Errorf("a claude child whose CLI said the turn ended normally was not restarted:\n%s", out)
	}
}

// A stop committed between a spawn that found the run locked and its retry
// starts no child: the retry is refused under the run's lock, and the
// drive stops for a person. The same holds for the spawn verb's own call.
func TestDriveStartsNoChildAfterAStop(t *testing.T) {
	mk := func() *drRig {
		return newDrRig(t, clFamilyDef("family-claude", wf.FamilyNamed("claude"), wf.TierTop), "codex", drTurnEnded, wf.EngineOptions{})
	}
	r := mk()
	r.step(wf.DriveGoing, lockOf(t, mk, "started clAsk#1")) // handed out, its spawn put off
	if err := r.e.Stop(r.d.Run, "a person stopped it"); err != nil {
		t.Fatal(err)
	}
	out := r.step(wf.DrivePaused)
	if r.p.starts != 0 || strings.Contains(out, "started clAsk#") || !strings.Contains(out, "the run is stopped; no child is started until a person resumes it") {
		t.Fatalf("after a stop: %d starts\n%s", r.p.starts, out)
	}
	if r.step(wf.DrivePaused); r.p.starts != 0 {
		t.Fatalf("driven again while stopped: %d starts", r.p.starts)
	}
}
