package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/internal/foldcheck"
)

type (
	wbFan       struct{}
	wbBuild     struct{}
	wbDone      struct{}
	wbChildWork struct{}
	wbChildDone struct{}
)

type wbItem struct {
	ID    string
	Brief string
}

type wbOut struct {
	Summary string
	OK      bool
}

type wbChildRes struct {
	ID string
}

type wbObs struct {
	ID      string
	Context string
}

// wbRuntime serves the budget fixture's observations, multi-effect edge ops, and
// inline shell commands while probing the kernel flock on <run dir>/lock to
// observe directly whether ApplyAt ran while the run lock was held.
type wbRuntime struct {
	stateDir string

	mu                sync.Mutex
	lockEpoch         int
	effectsApplied    int
	effectsUnderLock  int
	effectsPerEpoch   map[int]int
	commandsApplied   int
	commandsUnderLock int
}

func newWBRuntime(stateDir string) *wbRuntime {
	return &wbRuntime{
		stateDir:        stateDir,
		effectsPerEpoch: map[int]int{},
	}
}

func (r *wbRuntime) Ops() []string { return []string{"budget.obs", "budget.op", "shell.run"} }

func (r *wbRuntime) Read(_ string, d ObservationDesc) (json.RawMessage, error) {
	id, _ := d.Args["id"].(string)
	// ~6 KiB observation (under ObservedInline 64 KiB, matching real superauto runs).
	return json.Marshal(wbObs{
		ID:      id,
		Context: strings.Repeat("obs-"+id+"-", 600),
	})
}

func (r *wbRuntime) Apply(workspace string, e ExternalEffect) (json.RawMessage, error) {
	return r.ApplyAt(workspace, EffectContext{}, e)
}

func (r *wbRuntime) ApplyAt(_ string, at EffectContext, e ExternalEffect) (json.RawMessage, error) {
	held := at.Run != "" && isRunLockHeld(r.stateDir, at.Run)
	r.mu.Lock()
	switch e.Adapter + "." + e.Op {
	case "budget.op":
		r.effectsApplied++
		if held {
			r.effectsUnderLock++
			r.effectsPerEpoch[r.lockEpoch]++
		}
	case "shell.run":
		r.commandsApplied++
		if held {
			r.commandsUnderLock++
		}
	}
	r.mu.Unlock()
	if e.Adapter == "shell" && e.Op == "run" {
		return json.Marshal(RunResult{Exit: 0, Stdout: "ok\n"})
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (r *wbRuntime) Check(_ string, _ ExternalEffect) (EffectStatus, error) {
	return EffectNotDone, nil
}

func (r *wbRuntime) resetMetrics() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.effectsApplied = 0
	r.effectsUnderLock = 0
	r.effectsPerEpoch = map[int]int{}
	r.commandsApplied = 0
	r.commandsUnderLock = 0
}

func (r *wbRuntime) maxEffectsInOneHold() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	best := 0
	for _, n := range r.effectsPerEpoch {
		if n > best {
			best = n
		}
	}
	return best
}

// isRunLockHeld opens a fresh descriptor on <run dir>/lock and probes it with
// LOCK_EX|LOCK_NB. Because flock is per open file description on Linux and
// macOS, EWOULDBLOCK proves another open descriptor (the engine's run lock)
// currently holds the exclusive lock.
func isRunLockHeld(stateDir string, run RunID) bool {
	f, err := os.OpenFile(filepath.Join(stateDir, "runs", string(run), "lock"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// wbDetachNoneRunner simulates a per-command PID namespace (such as a Codex
// sandbox) where .Detached() commands step down to DetachNone and run inline.
type wbDetachNoneRunner struct{}

func (wbDetachNoneRunner) DetachMode() DetachFact {
	return DetachFact{Mode: DetachNone, Pid1: "sandbox-init"}
}
func (wbDetachNoneRunner) Start(DetachedRequest) (DetachedProcess, error) {
	return DetachedProcess{}, ErrNotLaunched
}
func (wbDetachNoneRunner) Status(DetachedProcess, DetachedRequest) (DetachedReport, error) {
	return DetachedReport{Status: DetachedDead}, nil
}
func (wbDetachNoneRunner) Launched(DetachedRequest) (DetachedProcess, bool, error) {
	return DetachedProcess{}, false, nil
}
func (wbDetachNoneRunner) Terminate(DetachedProcess, DetachedRequest) error { return nil }
func (wbDetachNoneRunner) GroupEmpty(DetachedProcess, DetachedRequest) (bool, error) {
	return true, nil
}

func budgetChildDef() *Def {
	d := New("wb-child")
	obs := Observe[wbObs]("budget", "obs", map[string]any{"id": "{ID}"})
	work := NewAgent[wbChildWork, wbOut](d)
	done := NewTerminal[wbChildDone](d, Success)
	d.OnFailure(Blocked, done)

	// ~20 KiB prompt template matching real superauto instruction sizes.
	promptBody := "Task {{ID}}\n" + strings.Repeat("Guidance and workspace context line for realistic prompt size.\n", 260)
	work.Spec(
		PromptText(promptBody),
		Retry[wbChildWork](Const(1), work.To(done, "gave up")),
	)
	work.Observes(obs)
	toDone := work.To(done, "work done").With(
		ExternalEffect{Adapter: "budget", Op: "op", Args: map[string]any{"id": "{ID}", "step": "0"}, Key: KeyOf("wb", "{ID}", "0")},
		ExternalEffect{Adapter: "budget", Op: "op", Args: map[string]any{"id": "{ID}", "step": "1"}, Key: KeyOf("wb", "{ID}", "1")},
		ExternalEffect{Adapter: "budget", Op: "op", Args: map[string]any{"id": "{ID}", "step": "2"}, Key: KeyOf("wb", "{ID}", "2")},
		ExternalEffect{Adapter: "budget", Op: "op", Args: map[string]any{"id": "{ID}", "step": "3"}, Key: KeyOf("wb", "{ID}", "3")},
	)
	work.Route(func(wbOut, Ctx) Edge[wbChildWork] { return toDone }, toDone)
	Yield(done, func(Ctx) wbChildRes { return wbChildRes{ID: "ok"} })
	return d
}

func budgetDef(nItems int) *Def {
	items := make([]wbItem, nItems)
	// ~10 KiB brief per Map item (matching real superauto ChildSpawned payloads).
	briefPad := strings.Repeat("spec-section-detail-", 500)
	for i := range items {
		items[i] = wbItem{ID: fmt.Sprintf("task-%02d", i+1), Brief: fmt.Sprintf("brief-%02d:%s", i+1, briefPad)}
	}
	d := New("wb-root")
	fan := NewMap[wbFan, wbItem, string, wbChildRes](d, FromValues(items...), func(it wbItem) string { return it.ID }, Typed[wbItem, wbChildRes](budgetChildDef()))
	build := NewCommand[wbBuild](d, "true").Key("wb-build").Idempotent().Detached(time.Minute)
	done := NewTerminal[wbDone](d, Success)
	d.OnFailure(Blocked, done)

	fan.Parallel(4).Join(AllSettled(), fan.To(build, "all children done"), fan.To(done, "partial"))
	toDone := build.To(done, "build ok")
	build.Route(func(RunResult, Ctx) Edge[wbBuild] { return toDone }, toDone)
	return d
}

// wbProbe captures deterministic per-verb work counters across cold CLI calls.
type wbProbe struct {
	rt *wbRuntime

	mu                     sync.Mutex
	lockDepth              int
	lockAcqs               int
	recordsFoldedTotal     int
	recordsFoldedUnderLock int
	bytesParsedTotal       int
	bytesParsedUnderLock   int
}

func installWBProbe(t *testing.T, rt *wbRuntime) *wbProbe {
	t.Helper()
	p := &wbProbe{rt: rt}
	lockAcquireHook = func(RunID) {
		p.mu.Lock()
		p.lockDepth++
		p.lockAcqs++
		p.mu.Unlock()
		rt.mu.Lock()
		rt.lockEpoch++
		rt.mu.Unlock()
	}
	lockReleaseHook = func(RunID) {
		p.mu.Lock()
		if p.lockDepth > 0 {
			p.lockDepth--
		}
		p.mu.Unlock()
	}
	parseCommittedHook = func(bytesParsed, _ int) {
		p.mu.Lock()
		p.bytesParsedTotal += bytesParsed
		if p.lockDepth > 0 {
			p.bytesParsedUnderLock += bytesParsed
		}
		p.mu.Unlock()
	}
	foldHistoryHook = func(recs int) {
		p.mu.Lock()
		p.recordsFoldedTotal += recs
		if p.lockDepth > 0 {
			p.recordsFoldedUnderLock += recs
		}
		p.mu.Unlock()
	}
	t.Cleanup(func() {
		lockAcquireHook = nil
		lockReleaseHook = nil
		parseCommittedHook = nil
		foldHistoryHook = nil
	})
	return p
}

func (p *wbProbe) resetCold() {
	// Clear the process-wide read cache so each CLI(...) invocation measures
	// a cold CLI process, matching real workflow execution.
	readCaches.Lock()
	clear(readCaches.m)
	readCaches.Unlock()

	p.mu.Lock()
	p.lockDepth = 0
	p.lockAcqs = 0
	p.recordsFoldedTotal = 0
	p.recordsFoldedUnderLock = 0
	p.bytesParsedTotal = 0
	p.bytesParsedUnderLock = 0
	p.mu.Unlock()
	p.rt.resetMetrics()
}

type wbSnapshot struct {
	lockAcqs               int
	recordsFoldedTotal     int
	recordsFoldedUnderLock int
	bytesParsedTotal       int
	bytesParsedUnderLock   int
	effectsApplied         int
	effectsUnderLock       int
	maxEffectsPerHold      int
	commandsApplied        int
	commandsUnderLock      int
}

func (p *wbProbe) snapshot() wbSnapshot {
	p.mu.Lock()
	s := wbSnapshot{
		lockAcqs:               p.lockAcqs,
		recordsFoldedTotal:     p.recordsFoldedTotal,
		recordsFoldedUnderLock: p.recordsFoldedUnderLock,
		bytesParsedTotal:       p.bytesParsedTotal,
		bytesParsedUnderLock:   p.bytesParsedUnderLock,
	}
	p.mu.Unlock()
	p.rt.mu.Lock()
	s.effectsApplied = p.rt.effectsApplied
	s.effectsUnderLock = p.rt.effectsUnderLock
	s.commandsApplied = p.rt.commandsApplied
	s.commandsUnderLock = p.rt.commandsUnderLock
	p.rt.mu.Unlock()
	s.maxEffectsPerHold = p.rt.maxEffectsInOneHold()
	return s
}

func mustCLI(t *testing.T, cfg MainConfig, args []string) string {
	t.Helper()
	var o, e bytes.Buffer
	code := CLI(cfg, args, &o, &e)
	if code != exitOK && code != exitEnded {
		t.Fatalf("CLI %v exited %d:\nstdout:\n%s\nstderr:\n%s", args, code, o.String(), e.String())
	}
	return o.String()
}

// TestWorkBudget pins deterministic work and lock-hold budgets on a realistic
// multi-child journal shaped like real superauto runs (medium 6-24 KiB records
// across Map children, a 4-effect edge, and a DetachNone inline command).
//
// Asserting counts rather than wall clock keeps the test fast and flake-free in
// CI while catching regressions in:
//   - lock-free read verbs (status),
//   - fold-before-lock (0 records and 0 bytes parsed under an uncontested lock),
//   - per-verb lock acquisition counts (including sw-w8gh on done),
//   - external effects and DetachNone commands executed under the run lock
//     (baseline now; tightened to 0 by sw-sojf),
//   - cold records/bytes folded per verb (baseline O(N) now; tightened to O(Δ)
//     by sw-pmvy's run.db store).
func TestWorkBudget(t *testing.T) {
	noHarnessEnv(t)
	// TestMain enables foldcheck, which truncates preFold's prefix to force a
	// delta fold on every acquisition. Pause it here so the test measures the
	// real production fold-before-lock budget.
	t.Cleanup(foldcheck.Pause())

	// 17 children with Parallel(4): 4 waves of 4 complete cleanly during setup,
	// leaving child 17 un-handed-out for the measured CLI verbs.
	const totalChildren = 17
	ws := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	rt := newWBRuntime(stateDir)
	reg := NewAdapters()
	if err := reg.Register(rt); err != nil {
		t.Fatal(err)
	}
	def := budgetDef(totalChildren)
	cfg := MainConfig{
		Defs:         []Registration{{Def: def}},
		Adapters:     reg,
		EffectRunner: wbDetachNoneRunner{},
	}

	const runID = RunID("wb-run")
	mustCLI(t, cfg, []string{"run", "wb-root", "--state-dir", stateDir, "--workspace", ws, "--run-id", string(runID)})

	// Drive the first totalChildren-1 children to completion so the journal grows
	// to realistic size (~300+ records, ~1.5 MB) with medium payloads.
	outPayload, err := json.Marshal(wbOut{
		Summary: strings.Repeat("accepted-output-body-", 500), // ~10 KiB
		OK:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(FileJournal(stateDir), reg, EngineOptions{
		Defs:         []*Def{def},
		Workspace:    ws,
		StateRoot:    stateDir,
		EffectRunner: wbDetachNoneRunner{},
		RunDir:       func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
	}).(*Engine)
	completed := 0
	for completed < totalChildren-1 {
		ins, err := eng.Next(runID, "")
		if err != nil {
			t.Fatalf("setup Next: %v", err)
		}
		submitted := 0
		for _, in := range ins {
			if in.Kind != InstructionAgent {
				continue
			}
			if completed >= totalChildren-1 {
				break
			}
			res, err := eng.Submit(runID, Submission{Token: in.Token, Output: outPayload})
			if err != nil {
				t.Fatalf("setup Submit %s: %v", in.Child, err)
			}
			if res.Class != Accepted {
				t.Fatalf("setup Submit %s rejected/refused: %+v", in.Child, res)
			}
			completed++
			submitted++
		}
		if submitted == 0 {
			t.Fatalf("setup stuck at %d/%d completed; Next returned %+v", completed, totalChildren-1, ins)
		}
	}

	// Verify the fixture actually produced a substantial, medium-record journal.
	jPath := filepath.Join(stateDir, "runs", string(runID), journalFile)
	fi, err := os.Stat(jPath)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := ReadJournal(stateDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) < 200 || fi.Size() < 1<<20 {
		t.Fatalf("fixture journal too small: %d records, %d bytes; want >=200 records and >=1 MiB", len(recs), fi.Size())
	}
	t.Logf("fixture journal before measured verbs: %d records, %.2f MiB", len(recs), float64(fi.Size())/(1<<20))

	probe := installWBProbe(t, rt)
	measure := func(label string, args []string) (string, wbSnapshot) {
		t.Helper()
		probe.resetCold()
		out := mustCLI(t, cfg, args)
		snap := probe.snapshot()
		t.Logf("%-10s lockAcqs=%d folded(total=%d,locked=%d) parsedBytes(total=%d,locked=%d) effects(total=%d,locked=%d,maxHold=%d) cmds(total=%d,locked=%d)",
			label, snap.lockAcqs, snap.recordsFoldedTotal, snap.recordsFoldedUnderLock,
			snap.bytesParsedTotal, snap.bytesParsedUnderLock,
			snap.effectsApplied, snap.effectsUnderLock, snap.maxEffectsPerHold,
			snap.commandsApplied, snap.commandsUnderLock)
		return out, snap
	}

	// 1. status: read-only, must take zero run locks.
	_, stSnap := measure("status", []string{"status", string(runID), "--state-dir", stateDir, "--workspace", ws, "--json"})
	if stSnap.lockAcqs != 0 {
		t.Errorf("status acquired run lock %d times; want 0 (lock-free read)", stSnap.lockAcqs)
	}
	if stSnap.recordsFoldedUnderLock != 0 || stSnap.bytesParsedUnderLock != 0 {
		t.Errorf("status folded %d records / parsed %d bytes under lock; want 0", stSnap.recordsFoldedUnderLock, stSnap.bytesParsedUnderLock)
	}

	// 2. next: hands out the final child unit (paged mode with explicit count 1).
	nextOut, nextSnap := measure("next", []string{"next", string(runID), "1", "--state-dir", stateDir, "--workspace", ws, "--json"})
	var handed []Instruction
	if err := json.Unmarshal([]byte(nextOut), &handed); err != nil {
		t.Fatalf("unmarshal next output: %v\n%s", err, nextOut)
	}
	if len(handed) != 1 || handed[0].Kind != InstructionAgent || handed[0].Claim == "" {
		t.Fatalf("next handed %+v; want 1 agent instruction with a claim token", handed)
	}
	claim := handed[0].Claim
	if nextSnap.lockAcqs > 2 {
		t.Errorf("next acquired run lock %d times; want <= 2", nextSnap.lockAcqs)
	}
	if nextSnap.recordsFoldedUnderLock != 0 || nextSnap.bytesParsedUnderLock != 0 {
		t.Errorf("next folded %d records / parsed %d bytes under lock; want 0 (preFold)", nextSnap.recordsFoldedUnderLock, nextSnap.bytesParsedUnderLock)
	}

	// 3. prompt: child fetches its instructions by --claim.
	_, promptSnap := measure("prompt", []string{"prompt", string(runID), "--claim", claim, "--state-dir", stateDir, "--workspace", ws, "--json"})
	if promptSnap.lockAcqs > 6 {
		t.Errorf("prompt acquired run lock %d times; want <= 6", promptSnap.lockAcqs)
	}
	if promptSnap.recordsFoldedUnderLock != 0 || promptSnap.bytesParsedUnderLock != 0 {
		t.Errorf("prompt folded %d records / parsed %d bytes under lock; want 0 (preFold)", promptSnap.recordsFoldedUnderLock, promptSnap.bytesParsedUnderLock)
	}

	// 4. heartbeat: coordinator reports child liveness.
	_, hbSnap := measure("heartbeat", []string{"heartbeat", string(runID), "active", handed[0].Name, "--state-dir", stateDir, "--workspace", ws, "--note", "working"})
	if hbSnap.lockAcqs > 2 {
		t.Errorf("heartbeat acquired run lock %d times; want <= 2", hbSnap.lockAcqs)
	}
	if hbSnap.recordsFoldedUnderLock != 0 || hbSnap.bytesParsedUnderLock != 0 {
		t.Errorf("heartbeat folded %d records / parsed %d bytes under lock; want 0 (preFold)", hbSnap.recordsFoldedUnderLock, hbSnap.bytesParsedUnderLock)
	}

	// Write the child's allocated output file before validate & done.
	allocPath, err := eng.allocatedOutput(runID, handed[0].Name)
	if err != nil || allocPath == "" {
		t.Fatalf("allocatedOutput(%q) = %q, %v", handed[0].Name, allocPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(allocPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allocPath, outPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	// 5. validate: dry validation of the allocated output.
	_, valSnap := measure("validate", []string{"validate", string(runID), "--claim", claim, "--state-dir", stateDir, "--workspace", ws})
	if valSnap.lockAcqs > 6 {
		t.Errorf("validate acquired run lock %d times; want <= 6", valSnap.lockAcqs)
	}
	if valSnap.recordsFoldedUnderLock != 0 || valSnap.bytesParsedUnderLock != 0 {
		t.Errorf("validate folded %d records / parsed %d bytes under lock; want 0 (preFold)", valSnap.recordsFoldedUnderLock, valSnap.bytesParsedUnderLock)
	}

	// 6. done: accepts the final child, runs its 4 external edge effects, joins
	// the Map, and runs the DetachNone inline Command to reach the terminal.
	_, doneSnap := measure("done", []string{"done", string(runID), "--claim", claim, "--state-dir", stateDir, "--workspace", ws})
	// Budget for done's lock acquisitions: 8 baseline (sw-w8gh tracks trimming
	// the dry preflight acquisitions) + 5 re-acquisitions after releasing the
	// run lock around the 4 external edge effects and 1 DetachNone command.
	if doneSnap.lockAcqs > 13 {
		t.Errorf("done acquired run lock %d times; want <= 13", doneSnap.lockAcqs)
	}
	if doneSnap.recordsFoldedUnderLock != 0 || doneSnap.bytesParsedUnderLock != 0 {
		t.Errorf("done folded %d records / parsed %d bytes under lock; want 0 (preFold)", doneSnap.recordsFoldedUnderLock, doneSnap.bytesParsedUnderLock)
	}
	// Baseline cold fold bound before sw-pmvy (run.db): at most one full fold
	// per lock acquisition, never more; sw-pmvy tightens this to O(delta).
	if maxCold := doneSnap.lockAcqs * (len(recs) + 32); doneSnap.recordsFoldedTotal > maxCold {
		t.Errorf("done cold-folded %d records across %d locks; want <= %d", doneSnap.recordsFoldedTotal, doneSnap.lockAcqs, maxCold)
	}
	if doneSnap.effectsApplied != 4 {
		t.Errorf("done applied %d external edge effects; want 4", doneSnap.effectsApplied)
	}
	if doneSnap.commandsApplied != 1 {
		t.Errorf("done ran %d DetachNone inline command; want 1", doneSnap.commandsApplied)
	}
	// sw-sojf: edge effects and DetachNone inline commands run outside the run
	// lock, guarded by a per-intent flock on <run dir>/effects/<seq>.lock.
	if doneSnap.effectsUnderLock != 0 || doneSnap.maxEffectsPerHold != 0 {
		t.Errorf("done ran %d effects under lock (max %d in one hold); want 0", doneSnap.effectsUnderLock, doneSnap.maxEffectsPerHold)
	}
	if doneSnap.commandsUnderLock != 0 {
		t.Errorf("done ran %d commands under lock; want 0", doneSnap.commandsUnderLock)
	}
}
