package wf

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type (
	ilFan       struct{}
	ilDone      struct{}
	ilPart      struct{}
	ilChildWork struct{}
	ilChildDone struct{}
	ilCmd       struct{}
	ilCmdDone   struct{}
)

type ilOut struct{ OK bool }

// ilRuntime coordinates deterministic blocking inside ApplyAt while probing
// whether the per-run flock is held.
type ilRuntime struct {
	stateDir string

	mu        sync.Mutex
	entered   map[string]chan struct{}
	release   map[string]chan struct{}
	applied   map[string]int
	checked   map[string]int
	lockHeld  map[string]bool
	checkDone map[string]bool
}

func newILRuntime(stateDir string) *ilRuntime {
	return &ilRuntime{
		stateDir:  stateDir,
		entered:   map[string]chan struct{}{},
		release:   map[string]chan struct{}{},
		applied:   map[string]int{},
		checked:   map[string]int{},
		lockHeld:  map[string]bool{},
		checkDone: map[string]bool{},
	}
}

func (r *ilRuntime) blockKey(key string) (entered <-chan struct{}, release chan<- struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	en := make(chan struct{})
	rel := make(chan struct{})
	r.entered[key] = en
	r.release[key] = rel
	return en, rel
}

func (r *ilRuntime) Ops() []string { return []string{"il.op", "shell.run"} }

func (r *ilRuntime) Read(string, ObservationDesc) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (r *ilRuntime) Apply(ws string, e ExternalEffect) (json.RawMessage, error) {
	return r.ApplyAt(ws, EffectContext{}, e)
}

func (r *ilRuntime) ApplyAt(_ string, at EffectContext, e ExternalEffect) (json.RawMessage, error) {
	key := ""
	if e.Key != nil {
		key = e.Key.key()
	}
	held := at.Run != "" && ilRunLockHeld(r.stateDir, at.Run)
	r.mu.Lock()
	r.applied[key]++
	if held {
		r.lockHeld[key] = true
	}
	en := r.entered[key]
	rel := r.release[key]
	r.mu.Unlock()

	if en != nil {
		select {
		case <-en:
		default:
			close(en)
		}
	}
	if rel != nil {
		<-rel
	}
	if e.Adapter == "shell" && e.Op == "run" {
		return json.Marshal(RunResult{Exit: 0, Stdout: "ok\n"})
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (r *ilRuntime) Check(_ string, e ExternalEffect) (EffectStatus, error) {
	key := ""
	if e.Key != nil {
		key = e.Key.key()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checked[key]++
	if r.checkDone[key] {
		return EffectDone, nil
	}
	return EffectNotDone, nil
}

func ilRunLockHeld(stateDir string, run RunID) bool {
	f, err := os.OpenFile(filepath.Join(stateDir, "runs", string(run), "lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK)
}

func ilChildDef(twoEffects bool) *Def {
	d := New("il-child")
	work := NewAgent[ilChildWork, ilOut](d)
	done := NewTerminal[ilChildDone](d, Success)
	d.OnFailure(Blocked, done)
	work.Spec(PromptText("work"), Retry[ilChildWork](Const(1), work.To(done, "gave up")))
	effs := []Effect{
		ExternalEffect{Adapter: "il", Op: "op", Args: map[string]any{"id": "{ID}", "step": "1"}, Key: KeyOf("il", "{ID}", "1")},
	}
	if twoEffects {
		effs = append(effs, ExternalEffect{Adapter: "il", Op: "op", Args: map[string]any{"id": "{ID}", "step": "2"}, Key: KeyOf("il", "{ID}", "2")})
	}
	toDone := work.To(done, "done").With(effs...)
	work.Route(func(ilOut, Ctx) Edge[ilChildWork] { return toDone }, toDone)
	Yield(done, func(Ctx) string { return "ok" })
	return d
}

type ilItem struct{ ID string }

func ilMapDef(quorum int, twoEffects bool) *Def {
	d := New("il-root")
	items := []ilItem{{ID: "a"}, {ID: "b"}}
	fan := NewMap[ilFan, ilItem, string, string](d, FromValues(items...), func(it ilItem) string { return it.ID }, Typed[ilItem, string](ilChildDef(twoEffects)))
	done := NewTerminal[ilDone](d, Success)
	part := NewTerminal[ilPart](d, Stopped)
	d.OnFailure(Blocked, part)
	jp := AllSettled()
	if quorum > 0 {
		jp = Quorum(quorum)
	}
	fan.Parallel(2).Join(jp, fan.To(done, "met"), fan.To(part, "partial"))
	return d
}

type ilDetachNoneRunner struct{}

func (ilDetachNoneRunner) DetachMode() DetachFact {
	return DetachFact{Mode: DetachNone, Pid1: "sandbox-init"}
}
func (ilDetachNoneRunner) Start(DetachedRequest) (DetachedProcess, error) {
	return DetachedProcess{}, ErrNotLaunched
}
func (ilDetachNoneRunner) Status(DetachedProcess, DetachedRequest) (DetachedReport, error) {
	return DetachedReport{Status: DetachedDead}, nil
}
func (ilDetachNoneRunner) Launched(DetachedRequest) (DetachedProcess, bool, error) {
	return DetachedProcess{}, false, nil
}
func (ilDetachNoneRunner) Terminate(DetachedProcess, DetachedRequest) error { return nil }
func (ilDetachNoneRunner) GroupEmpty(DetachedProcess, DetachedRequest) (bool, error) {
	return true, nil
}

func newILEngine(stateDir, ws string, d *Def, rt *ilRuntime, snapshots bool, runner EffectRunner) *Engine {
	reg := NewAdapters()
	if err := reg.Register(rt); err != nil {
		panic(err)
	}
	if snapshots {
		if err := reg.Register(ilSnapshotRuntime{}); err != nil {
			panic(err)
		}
	}
	return NewEngine(FileJournal(stateDir), reg, EngineOptions{
		Defs:         []*Def{d},
		Workspace:    ws,
		StateRoot:    stateDir,
		Snapshots:    snapshots,
		EffectRunner: runner,
		RunDir:       func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
	}).(*Engine)
}

type ilSnapshotRuntime struct{}

func (ilSnapshotRuntime) Ops() []string                                         { return []string{"snap.noop"} }
func (ilSnapshotRuntime) Read(string, ObservationDesc) (json.RawMessage, error) { return nil, nil }
func (ilSnapshotRuntime) Apply(string, ExternalEffect) (json.RawMessage, error) { return nil, nil }
func (ilSnapshotRuntime) Check(string, ExternalEffect) (EffectStatus, error) {
	return EffectNotDone, nil
}
func (ilSnapshotRuntime) Snapshot(string, SnapshotRequest) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}
func (ilSnapshotRuntime) Restore(string, string, json.RawMessage) error { return nil }

func TestEdgeEffectRunsOutsideRunLock(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	rt := newILRuntime(stateDir)
	d := ilMapDef(0, true)

	e1 := newILEngine(stateDir, ws, d, rt, false, nil)
	run, err := e1.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e1.Next(run, "")
	if err != nil || len(ins) != 2 {
		t.Fatalf("Next = %+v, %v; want 2 child instructions", ins, err)
	}
	var tokA, tokB string
	for _, in := range ins {
		if strings.Contains(in.Child, "[a]") {
			tokA = in.Token
		} else {
			tokB = in.Token
		}
	}
	if tokA == "" || tokB == "" {
		t.Fatalf("missing child tokens: %+v", ins)
	}

	entered, release := rt.blockKey("il/a/1")
	out, _ := json.Marshal(ilOut{OK: true})

	// Submit child A in a goroutine; it will block inside ApplyAt for il/a/1.
	doneCh := make(chan error, 1)
	go func() {
		_, err := e1.Submit(run, Submission{Token: tokA, Output: out})
		doneCh <- err
	}()
	<-entered

	// Verify the run lock is FREE while ApplyAt is blocked.
	if ilRunLockHeld(stateDir, run) {
		t.Fatal("run lock is held while ApplyAt is running")
	}

	// Find the open intent seq from the committed journal.
	recs, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	var openSeq int64
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Kind == JournalEffectIntent {
			openSeq = recs[i].Seq
			break
		}
	}
	if openSeq == 0 {
		t.Fatal("no open effect_intent found while ApplyAt is blocked")
	}

	// Second engine (simulating another CLI process):
	e2 := newILEngine(stateDir, ws, d, rt, false, nil)

	// 1. Settle is refused while the effect is actively running.
	if err := e2.Settle(run, openSeq, true); !errors.Is(err, ErrRejected) {
		t.Errorf("Settle while in flight = %v; want ErrRejected", err)
	}

	// 2. Concurrent Next sees InstructionWait for child A (never ManualVerification,
	// never recovers or double-applies il/a/1).
	ins2, err := e2.Next(run, "")
	if err != nil {
		t.Fatalf("concurrent Next: %v", err)
	}
	sawWait := false
	for _, in := range ins2 {
		if in.Kind == InstructionManualVerification {
			t.Errorf("concurrent Next returned ManualVerification while effect %d is live in flight: %+v", openSeq, in)
		}
		if in.Kind == InstructionWait && strings.Contains(in.Prompt, fmt.Sprintf("effect %d", openSeq)) {
			sawWait = true
		}
	}
	if !sawWait {
		t.Errorf("concurrent Next = %+v; want InstructionWait naming effect %d", ins2, openSeq)
	}

	// 3. Child B submits and completes immediately while child A is still blocked!
	if _, err := e2.Submit(run, Submission{Token: tokB, Output: out}); err != nil {
		t.Fatalf("concurrent Submit child B while A blocked: %v", err)
	}

	// 4. Now with only child A's in-flight effect remaining, lock-free Status
	// reports it as running (not uncertain / waiting for manual settle).
	st, err := e2.Status(run)
	if err != nil {
		t.Fatalf("Status while effect in flight: %v", err)
	}
	wantReason := fmt.Sprintf("effect %d is running, wait", openSeq)
	if st.NothingReadyReason != wantReason {
		t.Errorf("Status NothingReadyReason = %q; want %q", st.NothingReadyReason, wantReason)
	}

	// Release child A's first effect; A should reload, commit effect_result, run
	// its second effect unlocked, and finish the run.
	close(release)
	if err := <-doneCh; err != nil {
		t.Fatalf("child A Submit: %v", err)
	}

	// Verify run reached terminal and every effect ran exactly once, unlocked.
	st, err = e2.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != RunEnded || st.Outcome != Success {
		t.Fatalf("final status = %s/%s; want ended/success", st.Phase, st.Outcome)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, k := range []string{"il/a/1", "il/a/2", "il/b/1", "il/b/2"} {
		if rt.applied[k] != 1 {
			t.Errorf("effect %s applied %d times; want 1", k, rt.applied[k])
		}
		if rt.checked[k] != 0 {
			t.Errorf("effect %s checked %d times; want 0", k, rt.checked[k])
		}
		if rt.lockHeld[k] {
			t.Errorf("effect %s ran while run lock was held", k)
		}
	}
	if _, err := os.Stat(intentLockPath(filepath.Join(stateDir, "runs", string(run)), openSeq)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("intent lock file for seq %d was not cleaned up: %v", openSeq, err)
	}
}

func TestDetachNoneCommandRunsOutsideRunLock(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	rt := newILRuntime(stateDir)

	d := New("il-cmd-root")
	cmd := NewCommand[ilCmd](d, "true").Key("il-build").Idempotent().Detached(time.Minute)
	done := NewTerminal[ilCmdDone](d, Success)
	d.OnFailure(Blocked, done)
	toDone := cmd.To(done, "ok")
	cmd.Route(func(RunResult, Ctx) Edge[ilCmd] { return toDone }, toDone)

	e1 := newILEngine(stateDir, ws, d, rt, false, ilDetachNoneRunner{})
	run, err := e1.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	entered, release := rt.blockKey("il-build")
	nextDone := make(chan error, 1)
	go func() {
		_, err := e1.Next(run, "")
		nextDone <- err
	}()
	<-entered

	if ilRunLockHeld(stateDir, run) {
		t.Fatal("run lock is held while DetachNone inline Command is running")
	}

	e2 := newILEngine(stateDir, ws, d, rt, false, ilDetachNoneRunner{})
	ins, err := e2.Next(run, "")
	if err != nil {
		t.Fatalf("concurrent Next during DetachNone command: %v", err)
	}
	if len(ins) != 1 || ins[0].Kind != InstructionWait {
		t.Fatalf("concurrent Next = %+v; want single InstructionWait", ins)
	}

	close(release)
	if err := <-nextDone; err != nil {
		t.Fatalf("e1.Next: %v", err)
	}

	st, err := e2.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != RunEnded || st.Outcome != Success {
		t.Fatalf("final status = %s/%s; want ended/success", st.Phase, st.Outcome)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.applied["il-build"] != 1 || rt.lockHeld["il-build"] {
		t.Errorf("il-build applied=%d lockHeld=%v; want 1, false", rt.applied["il-build"], rt.lockHeld["il-build"])
	}
}

func TestIntentLockCrashRecoveryAfterOwnerDies(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	rt := newILRuntime(stateDir)
	d := ilMapDef(0, false)

	e := newILEngine(stateDir, ws, d, rt, false, nil)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e.Next(run, "")
	if err != nil || len(ins) != 2 {
		t.Fatalf("Next = %+v, %v", ins, err)
	}
	out, _ := json.Marshal(ilOut{OK: true})

	// Simulate a crash mid-ApplyAt for child A: submit with a runtime that exits
	// by returning after writing effect_intent, leaving an unlocked stale lock
	// file behind as the kernel does on SIGKILL.
	var aTok, bTok string
	for _, in := range ins {
		if strings.Contains(in.Child, "[a]") {
			aTok = in.Token
		} else {
			bTok = in.Token
		}
	}
	if _, err := e.Submit(run, Submission{Token: bTok, Output: out}); err != nil {
		t.Fatal(err)
	}

	// Manually append accepted + open effect_intent for child A, plus an unlocked
	// stale <run dir>/effects/<seq>.lock file.
	j := FileJournal(stateDir)
	unlock, err := j.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := j.Records(run)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	// Find child A's instance id and plan via dry Submit, or simply use
	// blockKey + a second process after simulating unlock: easier and truer is
	// taking the intent lock, releasing it (simulating SIGKILL), while leaving
	// the intent open via a failing resume lock!
	unlock()
	_ = aTok
	_ = recs

	// Cleanly simulate SIGKILL by injecting a lock-resume failure via a custom
	// journal wrapper that fails resume() once after ApplyAt completes.
	entered, release := rt.blockKey("il/a/1")
	rt.mu.Lock()
	rt.checkDone["il/a/1"] = true
	rt.mu.Unlock()

	var failOnce atomic.Bool
	failOnce.Store(true)
	fj := FileJournal(stateDir).(*fileJournal)
	crashJ := &failResumeJournal{fileJournal: fj, failOnce: &failOnce}
	reg := NewAdapters()
	_ = reg.Register(rt)
	crashEng := NewEngine(crashJ, reg, EngineOptions{
		Defs:      []*Def{d},
		Workspace: ws,
		StateRoot: stateDir,
		RunDir:    func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
	}).(*Engine)

	go func() {
		<-entered
		close(release)
	}()
	// Submit records acceptance, runs ApplyAt unlocked, then fails to re-lock
	// (simulating crash after ApplyAt before effect_result).
	if _, err := crashEng.Submit(run, Submission{Token: aTok, Output: out}); err != nil {
		t.Fatalf("crashEng.Submit: %v", err)
	}

	// Find the open intent seq and verify its stale lock file exists but is unlocked.
	recs, err = ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	var openSeq int64
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Kind == JournalEffectIntent {
			openSeq = recs[i].Seq
			break
		}
	}
	runDir := filepath.Join(stateDir, "runs", string(run))
	if intentLockHeld(runDir, openSeq) {
		t.Fatalf("intent %d lock still held after owner failed to re-lock", openSeq)
	}

	// Next process sees unlocked intent -> runs Check (EffectDone) -> settles as
	// "done" without re-applying, cleans up stale lock file, and ends the run!
	e2 := newILEngine(stateDir, ws, d, rt, false, nil)
	if _, err := e2.Next(run, ""); err != nil {
		t.Fatalf("recovery Next: %v", err)
	}
	st, err := e2.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != RunEnded || st.Outcome != Success {
		t.Fatalf("after crash recovery status = %s/%s; want ended/success", st.Phase, st.Outcome)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.applied["il/a/1"] != 1 || rt.checked["il/a/1"] != 1 {
		t.Errorf("il/a/1 applied=%d checked=%d; want 1, 1", rt.applied["il/a/1"], rt.checked["il/a/1"])
	}
	if _, err := os.Stat(intentLockPath(runDir, openSeq)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale intent lock file for seq %d not removed on recovery: %v", openSeq, err)
	}
}

type failResumeJournal struct {
	*fileJournal
	failOnce *atomic.Bool
}

func (f *failResumeJournal) suspendLock(run RunID) (func() error, error) {
	resume, err := f.fileJournal.suspendLock(run)
	if err != nil || resume == nil {
		return resume, err
	}
	return func() error {
		if f.failOnce.CompareAndSwap(true, false) {
			return fmt.Errorf("%w: simulated lost lock after ApplyAt", ErrRunLocked)
		}
		return resume()
	}, nil
}

func TestConcurrentCancelDuringInFlightEdgeEffect(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	rt := newILRuntime(stateDir)
	d := ilMapDef(1, false) // Quorum(1): when B finishes, A is cancelled

	e1 := newILEngine(stateDir, ws, d, rt, false, nil)
	run, err := e1.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e1.Next(run, "")
	if err != nil || len(ins) != 2 {
		t.Fatalf("Next = %+v, %v", ins, err)
	}
	var tokA, tokB string
	for _, in := range ins {
		if strings.Contains(in.Child, "[a]") {
			tokA = in.Token
		} else {
			tokB = in.Token
		}
	}

	entered, release := rt.blockKey("il/a/1")
	out, _ := json.Marshal(ilOut{OK: true})

	doneA := make(chan error, 1)
	go func() {
		_, err := e1.Submit(run, Submission{Token: tokA, Output: out})
		doneA <- err
	}()
	<-entered

	// Child B finishes and meets Quorum(1), cancelling child A while A's effect
	// is live in flight.
	e2 := newILEngine(stateDir, ws, d, rt, false, nil)
	if _, err := e2.Submit(run, Submission{Token: tokB, Output: out}); err != nil {
		t.Fatalf("child B Submit: %v", err)
	}

	// checkOpen must NOT have called Check on A's live in-flight effect.
	rt.mu.Lock()
	checkedA := rt.checked["il/a/1"]
	rt.mu.Unlock()
	if checkedA != 0 {
		t.Errorf("cancelTree called Check on live in-flight il/a/1 %d times; want 0", checkedA)
	}

	// Release A's ApplyAt; A re-locks, sees itself settled, skips emitting a
	// stale effect_result, and exits cleanly.
	close(release)
	if err := <-doneA; err != nil {
		t.Fatalf("child A Submit after cancel: %v", err)
	}

	st, err := e2.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != RunEnded || st.Outcome != Success {
		t.Fatalf("final status = %s/%s; want ended/success", st.Phase, st.Outcome)
	}
}

func TestSnapshotUnavailableWhileEdgeEffectInFlight(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	rt := newILRuntime(stateDir)
	d := ilMapDef(0, false)

	e1 := newILEngine(stateDir, ws, d, rt, true, nil)
	run, err := e1.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e1.Next(run, "")
	if err != nil || len(ins) != 2 {
		t.Fatalf("Next = %+v, %v", ins, err)
	}
	var tokA, tokB string
	for _, in := range ins {
		if strings.Contains(in.Child, "[a]") {
			tokA = in.Token
		} else {
			tokB = in.Token
		}
	}

	entered, release := rt.blockKey("il/a/1")
	out, _ := json.Marshal(ilOut{OK: true})
	doneA := make(chan error, 1)
	go func() {
		_, err := e1.Submit(run, Submission{Token: tokA, Output: out})
		doneA <- err
	}()
	<-entered

	// Child B finishes while child A's edge effect is in flight; B's transition
	// checkpoint must record Unavailable: "world has an effect in flight".
	e2 := newILEngine(stateDir, ws, d, rt, true, nil)
	if _, err := e2.Submit(run, Submission{Token: tokB, Output: out}); err != nil {
		t.Fatalf("child B Submit: %v", err)
	}
	close(release)
	if err := <-doneA; err != nil {
		t.Fatalf("child A Submit: %v", err)
	}

	recs, err := ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	sawUnavailable := false
	for _, r := range recs {
		if r.Kind != JournalWorldSnapshot {
			continue
		}
		var snap WorldSnapshotData
		if json.Unmarshal(r.Data, &snap) == nil && snap.Unavailable == "world has an effect in flight" {
			sawUnavailable = true
		}
	}
	if !sawUnavailable {
		t.Fatal("expected a WorldSnapshotData with Unavailable=\"world has an effect in flight\" during concurrent effect")
	}
}

func TestNextWaitWakesAfterUnlockedEffectFinishes(t *testing.T) {
	oldPoll := fileWatchPoll
	fileWatchPoll = 20 * time.Millisecond
	t.Cleanup(func() { fileWatchPoll = oldPoll })

	stateDir := filepath.Join(t.TempDir(), "state")
	ws := t.TempDir()
	rt := newILRuntime(stateDir)
	d := ilMapDef(0, false)

	e1 := newILEngine(stateDir, ws, d, rt, false, nil)
	run, err := e1.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e1.Next(run, "")
	if err != nil || len(ins) != 2 {
		t.Fatalf("Next = %+v, %v", ins, err)
	}
	var tokA, tokB string
	for _, in := range ins {
		if strings.Contains(in.Child, "[a]") {
			tokA = in.Token
		} else {
			tokB = in.Token
		}
	}
	out, _ := json.Marshal(ilOut{OK: true})
	if _, err := e1.Submit(run, Submission{Token: tokB, Output: out}); err != nil {
		t.Fatal(err)
	}

	entered, release := rt.blockKey("il/a/1")
	doneA := make(chan error, 1)
	go func() {
		_, err := e1.Submit(run, Submission{Token: tokA, Output: out})
		doneA <- err
	}()
	<-entered

	e2 := newILEngine(stateDir, ws, d, rt, false, nil)
	waitRes := make(chan NextResult, 1)
	waitErr := make(chan error, 1)
	go func() {
		res, err := e2.NextWait(run, 1, Coordinator{Session: "coord-1"}, 5*time.Second)
		if err != nil {
			waitErr <- err
			return
		}
		waitRes <- res
	}()

	// NextWait must stay waiting while il/a/1 is in flight.
	select {
	case res := <-waitRes:
		t.Fatalf("NextWait returned early while effect was in flight: %+v", res)
	case err := <-waitErr:
		t.Fatalf("NextWait errored while effect was in flight: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	close(release)
	if err := <-doneA; err != nil {
		t.Fatalf("child A Submit: %v", err)
	}

	select {
	case err := <-waitErr:
		t.Fatalf("NextWait error after release: %v", err)
	case res := <-waitRes:
		if len(res.Instructions) != 1 || res.Instructions[0].Kind != InstructionEnded {
			t.Fatalf("NextWait after unlocked effect = %+v; want InstructionEnded", res.Instructions)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("NextWait did not wake after unlocked effect committed its result")
	}
}
