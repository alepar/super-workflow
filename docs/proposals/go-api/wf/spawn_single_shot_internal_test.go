package wf

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

type (
	ssAsk    struct{}
	ssDone   struct{}
	ssGaveUp struct{}
	ssAnswer struct{ OK bool }
)

// ssJournal fails appends: the first of kind once (and, with thenDown, every
// one after it), or every one while down.
type ssJournal struct {
	Journal
	kind     JournalKind
	skip     int // appends of kind let through first
	thenDown bool
	fired    bool
	down     bool
}

var errSSAppend = errors.New("append failed")

func (j *ssJournal) Append(r JournalRecord) error {
	if j.down {
		return errSSAppend
	}
	if r.Kind == j.kind && !j.fired {
		if j.skip > 0 {
			j.skip--
		} else {
			j.fired, j.down = true, j.thenDown
			return errSSAppend
		}
	}
	return j.Journal.Append(r)
}

// ssProcess is a HeadlessProcess with no processes, with the host's launch
// states. A launch is pending until a start takes it or a stop gives it up,
// whichever comes first. A started child runs until it exits by itself
// (leaderExited) or is stopped. Its launch then drains while tool processes
// of its group remain: they go only once a stop was asked for, tools reads
// of the state later.
type ssProcess struct {
	started, stopped int
	argv             []string // of the last start
	givenUp          bool
	leaderExited     bool
	tools            int
	onStart          func()
}

func (p *ssProcess) Start(argv, env []string, dir, stdin, stdout, stderr, status string) (int, uint64, error) {
	if p.givenUp {
		return 0, 0, errors.New(headlessAbandoned)
	}
	p.started++
	p.argv = argv
	if p.onStart != nil {
		p.onStart()
	}
	return 4242, 1, nil
}

func (p *ssProcess) State(h HeadlessStartedData) HeadlessState {
	switch {
	case p.givenUp:
		return HeadlessExited
	case p.started == 0:
		return HeadlessPending
	case !p.leaderExited && p.stopped == 0:
		return HeadlessRunning
	case p.tools > 0 && h.SingleShot:
		if p.stopped > 0 {
			p.tools--
		}
		return HeadlessDraining
	}
	return HeadlessExited
}

func (p *ssProcess) Stop(HeadlessStartedData) error {
	if p.started == 0 {
		p.givenUp = true
	}
	p.stopped++
	return nil
}
func (*ssProcess) Sandboxed() string { return "" }

type ssRun struct {
	e     *Engine
	j     *ssJournal
	p     *ssProcess
	id    RunID
	co    Coordinator
	claim string
}

func newSSRun(t *testing.T, more ...func(*EngineOptions)) *ssRun {
	t.Helper()
	d := New("single-shot")
	a := NewAgent[ssAsk, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	gaveUp := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, gaveUp)
	d.OnFailure(Unavailable, gaveUp)
	a.Spec(PromptText("Say hello."), Retry[ssAsk](Const(1), a.To(gaveUp, "gave up")))
	next := a.To(done, "ok")
	a.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return next }, next)
	a.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierLight))

	r := &ssRun{j: &ssJournal{Journal: MemJournal()}, p: &ssProcess{}, co: Coordinator{Harness: "codex", Session: "s1"}}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	opts := EngineOptions{
		Defs: []*Def{d}, RunID: "r1", Clock: func() time.Time { return now }, StateRoot: t.TempDir(), Harness: "codex",
		HeadlessProcess: r.p,
	}
	for _, f := range more {
		f(&opts)
	}
	r.e = NewEngine(r.j, NewAdapters(), opts).(*Engine)
	id, err := r.e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := r.e.HandOutAs(id, 1, r.co)
	if err != nil || len(ins) != 1 || ins[0].Claim == "" {
		t.Fatalf("want one offer with a claim: %v %+v", err, ins)
	}
	r.id, r.claim = id, ins[0].Claim
	return r
}

// kinds are the kinds of the run's records, in order.
func (r *ssRun) kinds(t *testing.T) []JournalKind {
	t.Helper()
	var out []JournalKind
	if err := r.e.withRecords(r.id, func(recs []JournalRecord) {
		for _, rec := range recs {
			out = append(out, rec.Kind)
		}
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *ssRun) spawn() error {
	_, err := r.e.SpawnWith(r.id, r.claim, r.co, os.Environ(), SpawnOptions{SingleShot: true})
	return err
}

// A single-shot spawn claims the unit before its child runs. Whichever write
// fails after that claim, the attempt's recovery is offered in the same
// call, and no child is left running unrecorded.
func TestSingleShotSpawnJournalFailureOffersRecovery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind          JournalKind
		skip          int
		started, stop int
	}{
		// attempt_started is written, the fetch record is not: the launch
		// is given up, so no supervisor starts a child for it later.
		{"the fetch record", JournalPromptFetched, 0, 0, 1},
		// The child runs; the record of its process is not written.
		{"the started process record", JournalHeadlessStarted, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSSRun(t)
			r.j.kind, r.j.skip = tc.kind, tc.skip
			if err := r.spawn(); !errors.Is(err, errSSAppend) {
				t.Fatalf("spawn: %v, want the append failure", err)
			}
			if r.p.started != tc.started || r.p.stopped != tc.stop {
				t.Errorf("started %d stopped %d, want %d and %d", r.p.started, r.p.stopped, tc.started, tc.stop)
			}
			kinds := r.kinds(t)
			if !slices.Contains(kinds, JournalAttemptStarted) || !slices.Contains(kinds, JournalRecoveryOffered) {
				t.Errorf("want the unit claimed and its recovery offered, got %v", kinds)
			}
		})
	}
}

// A single-shot spawn that ends after its claim with nothing more written
// (the journal went away, the verb was killed) leaves the launch record it
// wrote first: the next cycle reads a claimed unit whose child is gone and
// offers its recovery, with no wait for the lease.
func TestSingleShotSpawnInterruptedAfterTheClaimIsRecovered(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(r *ssRun)
	}{
		{"before the child starts", func(r *ssRun) { r.j.kind, r.j.thenDown = JournalPromptFetched, true }},
		{"after the child starts", func(r *ssRun) { r.p.onStart = func() { r.j.down = true } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSSRun(t)
			tc.arm(r)
			if err := r.spawn(); !errors.Is(err, errSSAppend) {
				t.Fatalf("spawn: %v, want the append failure", err)
			}
			if kinds := r.kinds(t); slices.Contains(kinds, JournalRecoveryOffered) || !slices.Contains(kinds, JournalAttemptStarted) {
				t.Fatalf("want a claimed unit with no recovery recorded yet, got %v", kinds)
			}
			r.j.down = false
			if _, err := r.e.HandOutAs(r.id, 1, r.co); err != nil {
				t.Fatal(err)
			}
			if kinds := r.kinds(t); !slices.Contains(kinds, JournalRecoveryOffered) {
				t.Errorf("the next cycle did not offer the unit's recovery: %v", kinds)
			}
		})
	}
}

// A child stopped after its process record could not be written has exited
// while a tool process of its group still runs. No recovery is offered
// until the launch is quiet: a later cycle offers it then.
func TestSingleShotSpawnWaitsForTheStoppedChild(t *testing.T) {
	wait := spawnStopWait
	spawnStopWait = 0
	t.Cleanup(func() { spawnStopWait = wait })
	r := newSSRun(t)
	r.j.kind, r.j.skip = JournalHeadlessStarted, 1
	r.p.tools = 2 // the child exited; its group is not gone at the spawn's own read
	if err := r.spawn(); !errors.Is(err, errSSAppend) {
		t.Fatalf("spawn: %v, want the append failure", err)
	}
	if kinds := r.kinds(t); slices.Contains(kinds, JournalRecoveryOffered) {
		t.Fatalf("recovery was offered while the launch was not quiet: %v", kinds)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.e.HandOutAs(r.id, 1, r.co); err != nil {
			t.Fatal(err)
		}
	}
	if kinds := r.kinds(t); !slices.Contains(kinds, JournalRecoveryOffered) {
		t.Errorf("no recovery once the launch was quiet: %v", kinds)
	}
}

// ssSupervise runs the real supervisor, in this process, for the launch of
// status: a child that writes marker and then waits to be stopped.
func ssSupervise(t *testing.T, status, marker string) chan int {
	t.Helper()
	dir := filepath.Dir(status)
	done := make(chan int, 1)
	go func() {
		done <- runHeadlessSupervisor([]string{"--status", status, "--dir", dir, "--stdin", os.DevNull,
			"--stdout", filepath.Join(dir, "out"), "--stderr", filepath.Join(dir, "err"), "--beat", "20ms",
			"--", "sh", "-c", "echo started > " + marker + "; exec sleep 60"}, io.Discard)
	}()
	return done
}

// The launch fence on the host, with the real supervisor. A single-shot
// spawn records its launch before any process: until a supervisor or a stop
// creates the status file, the launch is pending, not exited. A stop that
// comes first gives it up, and a supervisor that arrives later, as one
// would after its spawn verb was killed, starts no child.
func TestHeadlessLaunchGivenUpBeforeItsSupervisorStartsNothing(t *testing.T) {
	dir := t.TempDir()
	h := HeadlessStartedData{Status: filepath.Join(dir, "c.status"), SingleShot: true}
	marker := filepath.Join(dir, "marker")
	p := osProcess{}
	if got := p.State(h); got != HeadlessPending {
		t.Fatalf("a recorded launch no supervisor holds is state %d, want pending", got)
	}
	if err := p.Stop(h); err != nil {
		t.Fatal(err)
	}
	if got := p.State(h); got != HeadlessExited {
		t.Fatalf("a given-up launch is state %d, want exited", got)
	}
	select {
	case code := <-ssSupervise(t, h.Status, marker):
		if code != 0 {
			t.Errorf("the late supervisor exited %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late supervisor of a given-up launch is still running")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the late supervisor started the child of a given-up launch")
	}
	if got := p.State(h); got != HeadlessExited {
		t.Errorf("after the late supervisor the launch is state %d, want exited", got)
	}
}

// The other order: the supervisor took the launch first. The stop cannot
// give it up; it reaches the child instead, and the launch reads as running
// until that child has exited.
func TestHeadlessLaunchHeldByItsSupervisorIsStoppedNotGivenUp(t *testing.T) {
	dir := t.TempDir()
	h := HeadlessStartedData{Status: filepath.Join(dir, "c.status"), SingleShot: true}
	marker := filepath.Join(dir, "marker")
	p := osProcess{}
	done := ssSupervise(t, h.Status, marker)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the supervisor never started its child")
		}
	}
	if got := p.State(h); got != HeadlessRunning {
		t.Fatalf("a launch its supervisor holds is state %d, want running", got)
	}
	if err := p.Stop(h); err != nil {
		t.Fatal(err)
	}
	if st, err := readHeadlessStatus(h.Status); err != nil || st.Err != "" {
		t.Fatalf("the stop replaced a held launch's status: %+v %v", st, err)
	}
	select {
	case <-done:
	case <-time.After(killGrace + 10*time.Second):
		t.Fatal("the stopped child's supervisor is still running")
	}
	if got := p.State(h); got != HeadlessExited {
		t.Errorf("after the stop the launch is state %d, want exited", got)
	}
}

// Two supervisors of one launch: only the one that creates the status file
// starts a child.
func TestHeadlessLaunchHasOneSupervisor(t *testing.T) {
	dir := t.TempDir()
	status := filepath.Join(dir, "c.status")
	if mine, err := claimHeadlessLaunch(status, headlessStatus{Starting: true}); err != nil || !mine {
		t.Fatalf("first claim: %v %v", mine, err)
	}
	if mine, err := claimHeadlessLaunch(status, headlessStatus{Starting: true}); err != nil || mine {
		t.Fatalf("second claim: %v %v, want refused", mine, err)
	}
}

// A registered single-shot child that exits with no done or failed while a
// tool process of its group runs on is not offered for recovery yet: its
// restart would run beside that process. The cycle asks for the stop, so the
// supervisor ends the group, and offers once the launch reads as exited. The
// record of the started process carries the single-shot mark, in the journal
// too, so a later binary or a replay reads the same.
func TestSingleShotRegisteredChildExitWaitsForItsGroup(t *testing.T) {
	r := newSSRun(t)
	if err := r.spawn(); err != nil {
		t.Fatal(err)
	}
	var last HeadlessStartedData
	if err := r.e.withRecords(r.id, func(recs []JournalRecord) {
		for _, rec := range recs {
			if rec.Kind == JournalHeadlessStarted {
				last = HeadlessStartedData{}
				if err := json.Unmarshal(rec.Data, &last); err != nil {
					t.Fatal(err)
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if last.Pid == 0 || !last.SingleShot {
		t.Fatalf("the started-process record does not keep the single-shot mark: %+v", last)
	}
	if _, err := r.e.HandOutAs(r.id, 1, r.co); err != nil {
		t.Fatal(err)
	}
	if kinds := r.kinds(t); slices.Contains(kinds, JournalRecoveryOffered) || r.p.stopped != 0 {
		t.Fatalf("a running child was stopped or offered for recovery: stops %d, %v", r.p.stopped, kinds)
	}
	r.p.leaderExited, r.p.tools = true, 2 // exits with no done; a tool process stays
	if _, err := r.e.HandOutAs(r.id, 1, r.co); err != nil {
		t.Fatal(err)
	}
	if kinds := r.kinds(t); slices.Contains(kinds, JournalRecoveryOffered) {
		t.Fatalf("recovery was offered while the child's group still ran: %v", kinds)
	}
	if r.p.stopped == 0 {
		t.Fatal("the draining launch was not asked to stop: its tool process would run on and the unit wait for its lease")
	}
	for i := 0; i < 3; i++ {
		if _, err := r.e.HandOutAs(r.id, 1, r.co); err != nil {
			t.Fatal(err)
		}
	}
	if kinds := r.kinds(t); !slices.Contains(kinds, JournalRecoveryOffered) {
		t.Errorf("no recovery once the group was gone: %v", kinds)
	}
}

// On the host, with the real supervisor: a child that exits on TERM while
// one of its tool processes ignores it. The supervisor is the one authority
// on the launch. For a single-shot record it reads draining from the
// child's exit until the supervisor has killed that process and recorded
// the group gone, then exited. A record that is not single-shot reads the
// same files as exited from the child's exit on, as it always did.
func TestHeadlessSingleShotLaunchDrainsUntilItsGroupIsGone(t *testing.T) {
	if !headlessGroupVerified {
		t.Skipf("the supervisor cannot list a process group on %s", runtime.GOOS)
	}
	dir := t.TempDir()
	h := HeadlessStartedData{Status: filepath.Join(dir, "c.status"), SingleShot: true}
	marker := filepath.Join(dir, "marker")
	done := make(chan int, 1)
	go func() {
		// The leader dies on TERM; its descendant ignores TERM.
		done <- runHeadlessSupervisor([]string{"--status", h.Status, "--dir", dir, "--stdin", os.DevNull,
			"--stdout", filepath.Join(dir, "out"), "--stderr", filepath.Join(dir, "err"), "--beat", "20ms",
			"--", "sh", "-c", "(trap '' TERM; echo up > " + marker + "; exec sleep 60) & wait"}, io.Discard)
	}()
	p := osProcess{}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child's tool process never started")
		}
	}
	if got := p.State(h); got != HeadlessRunning {
		t.Fatalf("a running launch is state %d", got)
	}
	if err := p.Stop(h); err != nil {
		t.Fatal(err)
	}
	var st headlessStatus
	for deadline := time.Now().Add(killGrace); ; time.Sleep(10 * time.Millisecond) {
		var err error
		if st, err = readHeadlessStatus(h.Status); err == nil && st.Exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child did not exit on TERM")
		}
	}
	// The child exited; its tool process is still there, inside killGrace.
	if !groupMembers(st.Pid) {
		t.Fatal("the fixture's tool process is already gone: it does not test the interval")
	}
	if got := p.State(h); st.Quiet || got != HeadlessDraining {
		t.Fatalf("the child exited with a tool process left: status %+v, state %d; want not quiet and draining", st, got)
	}
	plain := h
	plain.SingleShot, plain.Pid = false, st.Pid
	if got := p.State(plain); got != HeadlessExited {
		t.Errorf("a record that is not single-shot reads state %d at its child's exit, want exited as before", got)
	}
	select {
	case <-done:
	case <-time.After(killGrace + 10*time.Second):
		t.Fatal("the supervisor is still running")
	}
	if got := p.State(h); groupMembers(st.Pid) || got != HeadlessExited {
		t.Errorf("after the supervisor ended: group members %v, state %d; want none and exited", groupMembers(st.Pid), got)
	}
}

// A single-shot child whose supervisor died after the child's exit, before
// it recorded the group gone: nobody can say the launch is quiet, so it is
// unknown and its lease decides, never exited.
func TestHeadlessSingleShotExitWithNoSupervisorIsUnknown(t *testing.T) {
	status := filepath.Join(t.TempDir(), "c.status")
	if err := writeHeadlessStatus(status, headlessStatus{Pid: 4242, Exited: true, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p := osProcess{}
	if got := p.State(HeadlessStartedData{Pid: 4242, Status: status, SingleShot: true}); got != HeadlessUnknown {
		t.Errorf("state %d, want unknown", got)
	}
	if got := p.State(HeadlessStartedData{Pid: 4242, Status: status}); got != HeadlessExited {
		t.Errorf("a record that is not single-shot reads state %d, want exited as before", got)
	}
}

// groupMembers is what the supervisor's word on a launch rests on: true
// while a process other than the leader is in the group, false once only
// the leader, or nothing, is left. It runs on every OS that claims to
// verify a group (Linux through /proc, macOS through sysctl).
func TestGroupMembersSeesADescendantOfTheLeader(t *testing.T) {
	if !headlessGroupVerified {
		t.Skipf("the supervisor cannot list a process group on %s", runtime.GOOS)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	cmd := exec.Command("sh", "-c", "(trap '' TERM; echo up > "+marker+"; exec sleep 60) & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the descendant never started")
		}
	}
	if !groupMembers(pgid) {
		t.Fatal("no members with the leader and its descendant running")
	}
	// The leader dies on TERM and is reaped; its descendant ignores TERM.
	if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if !groupMembers(pgid) {
		t.Fatal("no members with the leader gone and its descendant running")
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); groupMembers(pgid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("members remain after the group was killed")
		}
	}
}

// Where the supervisor cannot list a process group, the single-shot spawn
// is refused before it claims anything: the unit stays offered for the
// same command without the flag.
func TestSingleShotSpawnRefusedWhereTheGroupCannotBeVerified(t *testing.T) {
	verified := headlessGroupVerified
	headlessGroupVerified = false
	t.Cleanup(func() { headlessGroupVerified = verified })
	r := newSSRun(t)
	r.e.opts.HeadlessProcess = nil // the host's own supervisor
	before := r.kinds(t)
	err := r.spawn()
	if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "--single-shot is not supported on") {
		t.Fatalf("spawn: %v, want the refusal", err)
	}
	if after := r.kinds(t); !slices.Equal(before, after) {
		t.Errorf("the refused spawn wrote records: %v, was %v", after, before)
	}
}

// A group that exists and cannot be listed is not an empty group. With the
// list failing, a live descendant keeps the group "may have members": the
// supervisor does not record the launch quiet, so a single-shot record
// reads draining, never exited, and nothing restarts beside it. Absence
// becomes sure again only by the kernel's own word that no such group
// exists, once the descendant is gone.
func TestFailedGroupListingIsNotAnEmptyGroup(t *testing.T) {
	if !headlessGroupVerified {
		t.Skipf("the supervisor cannot list a process group on %s", runtime.GOOS)
	}
	list := listGroup
	listGroup = func(int) (bool, bool) { return false, false } // every listing fails
	t.Cleanup(func() { listGroup = list })

	dir := t.TempDir()
	h := HeadlessStartedData{Status: filepath.Join(dir, "c.status"), SingleShot: true}
	marker := filepath.Join(dir, "marker")
	done := make(chan int, 1)
	go func() {
		// The leader dies on TERM; its descendant ignores TERM.
		done <- runHeadlessSupervisor([]string{"--status", h.Status, "--dir", dir, "--stdin", os.DevNull,
			"--stdout", filepath.Join(dir, "out"), "--stderr", filepath.Join(dir, "err"), "--beat", "20ms",
			"--", "sh", "-c", "(trap '' TERM; echo up > " + marker + "; exec sleep 60) & wait"}, io.Discard)
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the child's tool process never started")
		}
	}
	st, err := readHeadlessStatus(h.Status)
	if err != nil || st.Pid == 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	pgid := st.Pid
	// End the leader alone: the descendant lives on in its group.
	if err := syscall.Kill(pgid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if st, err = readHeadlessStatus(h.Status); err == nil && st.Exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the supervisor never recorded the child's exit")
		}
	}
	if members, sure := observeGroup(pgid); members || sure {
		t.Fatalf("observeGroup = %v, %v with a live descendant and a failing list; want not sure", members, sure)
	}
	if !groupMembers(pgid) {
		t.Fatal("a group that could not be listed reads as empty")
	}
	// Well past the supervisor's poll: it must still be there, not quiet.
	time.Sleep(5 * headlessPoll)
	select {
	case <-done:
		t.Fatal("the supervisor ended while its child's group could not be observed")
	default:
	}
	p := osProcess{}
	if st, err = readHeadlessStatus(h.Status); err != nil || st.Quiet || p.State(h) != HeadlessDraining {
		t.Fatalf("status %+v %v, state %d; want not quiet and draining", st, err, p.State(h))
	}
	// The descendant goes: now the kernel itself says there is no such
	// group, which needs no list.
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the supervisor is still running after the group was killed")
	}
	if st, err = readHeadlessStatus(h.Status); err != nil || !st.Quiet || p.State(h) != HeadlessExited {
		t.Errorf("status %+v %v, state %d; want quiet and exited", st, err, p.State(h))
	}
}
