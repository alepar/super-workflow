package wf

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
)

// PerCommandSandboxInit are the pid 1 programs of a sandbox that gives each
// command its own PID namespace: Codex's sandbox shows pid 1 "codex". A
// process started inside one dies with the command, and a headless child
// started inside one has no network (a sandboxed claude -p hangs). The
// detach probe and the spawn verb share the list.
var PerCommandSandboxInit = []string{"bwrap", "codex-linux-sandbox", "codex"}

// SpawnResult is what the spawn verb started.
type SpawnResult struct {
	Unit       string
	Harness    string
	Pid        int
	Start      uint64 // HeadlessStartedData.Start
	Session    string // the session id the launch named, "" when the CLI picks its own
	ErrLog     string
	Stream     string // HeadlessStartedData.Out
	Status     string // HeadlessStartedData.Status
	SingleShot bool   // HeadlessStartedData.SingleShot
	Model      string // HeadlessStartedData.Model
	Effort     string // HeadlessStartedData.Effort
	Writable   bool   // dispatch Writable flag
	Seed       string // HeadlessStartedData.Seed
	ForkOf     string // HeadlessStartedData.ForkOf
	ToolSig    string // HeadlessStartedData.ToolSig
	MCPCheck   bool   // HeadlessStartedData.MCPCheck
	ResumeOf   string // HeadlessStartedData.ResumeOf
}

// HeadlessProcess starts and checks the processes of headless children.
//
// Owns: how a child process is started (its own session and process group,
// detached from the caller, watched by a supervisor outside any sandbox)
// and how its liveness and end are read and its stop is asked for.
// Does not: choose what runs (the spawn verb builds argv and env) or judge
// the child's work.
//
// The verbs that read a child's state or stop it may run in another PID
// namespace than the child (a Codex coordinator's sandbox), so State and
// Stop work through files under the run's state directory, never through
// the caller's view of pids.
type HeadlessProcess interface {
	// Start runs argv in dir with env, stdin from the file stdin and stdout
	// and stderr appended to their files, in a new session under a
	// supervisor that keeps the status file status; it returns the child's
	// pid and the kernel's start time of it (0 where unknown).
	Start(argv, env []string, dir, stdin, stdout, stderr, status string) (pid int, start uint64, err error)
	// State is the recorded child's state now.
	State(h HeadlessStartedData) HeadlessState
	// Stop asks for the child's process group to be stopped and returns:
	// TERM, then KILL after killGrace if any of it remains. A launch no
	// supervisor holds yet is given up: no child is started for it later.
	// The child may still run when Stop returns: State says when it exited.
	Stop(h HeadlessStartedData) error
	// Sandboxed is the per-command sandbox this process runs inside, "" for
	// none: a child started from it would be confined by it.
	Sandboxed() string
}

// HeadlessState is what a headless child's supervisor last said of it.
type HeadlessState int

const (
	// HeadlessRunning: the child runs, by a fresh supervisor heartbeat.
	HeadlessRunning HeadlessState = iota
	// HeadlessExited: the child exited (or its status file is gone). For a
	// single-shot launch (HeadlessStartedData.SingleShot) it says more:
	// nothing of the launch runs or can start any more.
	HeadlessExited
	// HeadlessUnknown: the heartbeat is stale and no exit was recorded (a
	// suspended host, a killed supervisor). It counts as still running: the
	// unit's lease, not a guess, decides what happens to it.
	HeadlessUnknown
	// HeadlessPending: a launch was recorded with no process (a single-shot
	// spawn's first record) and no supervisor holds it yet. A supervisor may
	// still take it and start the child, so it is not exited: Stop gives
	// such a launch up, and only then does it read as exited.
	HeadlessPending
	// HeadlessDraining: the child of a single-shot launch exited and
	// processes of its group still run, by its supervisor's word. Its work
	// is over and it is not yet safe to start another child for the unit:
	// Stop has the supervisor end the group, and the launch reads as exited
	// once the group is gone. Only a record marked SingleShot reads so; any
	// other record is exited when its child is, as before.
	HeadlessDraining
)

// osProcess is the HeadlessProcess of the host: the spawn verb starts this
// binary as the supervisor (HeadlessSupervisorVerb), which owns the child.
type osProcess struct {
	mcpHarness     string
	initPolicyPath string
	driverPath     string
}

func (p osProcess) Start(argv, env []string, dir, stdin, stdout, stderr, status string) (int, uint64, error) {
	return startSupervisedWithLaunch(argv, env, dir, stdin, stdout, stderr, status, p.mcpHarness, p.initPolicyPath, p.driverPath)
}

// State reads the supervisor's files. A record from before the supervisor
// (no Status) is judged by its pid, as it was then.
func (osProcess) State(h HeadlessStartedData) HeadlessState {
	if h.Status == "" {
		if procLive(h.Pid, h.Start) {
			return HeadlessRunning
		}
		return HeadlessExited
	}
	if h.Pid == 0 {
		// A launch recorded before its process: until a supervisor or a
		// Stop creates the status file, either may still take it.
		if _, err := os.Stat(h.Status); errors.Is(err, os.ErrNotExist) {
			return HeadlessPending
		}
	}
	state := supervisedState(h.Status)
	if h.SingleShot && state == HeadlessExited && !supervisedQuiet(h.Status) {
		// The child exited and its supervisor has not said the group is
		// gone: draining while that supervisor lives, unknown when it
		// does not (the lease decides, not a guess).
		if supervisorBeats(h.Status) {
			return HeadlessDraining
		}
		return HeadlessUnknown
	}
	return state
}

// Stop writes the stop request the supervisor watches. A record from before
// the supervisor is signalled by its pid, as it was then.
func (osProcess) Stop(h HeadlessStartedData) error {
	if h.Status == "" {
		return killGroup(h.Pid, h.Start)
	}
	if err := os.WriteFile(headlessStopPath(h.Status), []byte("stop\n"), 0o600); err != nil {
		return err
	}
	return abandonHeadlessLaunch(h.Status)
}

// killGroup sends the process group of pid SIGTERM, then SIGKILL after
// killGrace if any of it remains. The group is signalled while its leader
// runs, or, once the leader is gone, while members of the group remain: a
// pid in use as a group id is not reused, so those members are the child's
// own tool processes, never an unrelated group. Only a process in the
// child's PID namespace can do this: the supervisor, or a caller of a
// record from before it.
func killGroup(pid int, start uint64) error {
	if pid <= 0 {
		return nil
	}
	alive := func() bool { return procLive(pid, start) || groupMembers(pid) }
	if !alive() {
		return nil
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for deadline := time.Now().Add(killGrace); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !alive() {
			return nil
		}
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// killGrace is how long a child's group has to exit on SIGTERM.
const killGrace = 3 * time.Second

func (osProcess) Sandboxed() string {
	return sandboxedOS()
}

// headlessProcess is the engine's HeadlessProcess: the option's, else the
// host's.
func (e *Engine) headlessProcess() HeadlessProcess {
	return e.headlessProcessForPolicy("", "")
}

func (e *Engine) headlessProcessFor(mcpHarness string) HeadlessProcess {
	return e.headlessProcessForPolicy(mcpHarness, "")
}

func (e *Engine) headlessProcessForPolicy(mcpHarness, initPolicyPath string) HeadlessProcess {
	return e.headlessProcessForLaunch(mcpHarness, initPolicyPath, "")
}

func (e *Engine) headlessProcessForLaunch(mcpHarness, initPolicyPath, driverPath string) HeadlessProcess {
	if e.opts.HeadlessProcess != nil {
		return e.opts.HeadlessProcess
	}
	return osProcess{mcpHarness: mcpHarness, initPolicyPath: initPolicyPath, driverPath: driverPath}
}

func buildInitPolicy(cfg *HeadlessConfig, target string, hl harness.Headless, eff ToolPolicy, expected *harness.InitSnapshot, expectKind string, crossModel bool) supervisorInitPolicy {
	if hl == nil || !hl.Capabilities().InitMCPStatus.Supported() {
		return supervisorInitPolicy{}
	}
	if cfg != nil && (cfg.SkipMCPCheck || cfg.customCmd(target) != nil) {
		return supervisorInitPolicy{}
	}
	pol := supervisorInitPolicy{
		Harness:     normalizeHarness(target),
		CheckFailed: !(eff.NoMCP && eff.MCPConfig == ""),
		CrossModel:  crossModel,
	}
	if len(eff.MinMCPTools) > 0 && hl.Capabilities().InitToolList.Supported() {
		pol.MinMCPTools = maps.Clone(eff.MinMCPTools)
	}
	if expected != nil && expected.Observed {
		snap := *expected
		pol.ExpectedInit = &snap
		pol.ExpectKind = expectKind
	}
	if !pol.active() {
		return supervisorInitPolicy{}
	}
	return pol
}

func mcpCheckEnabled(cfg *HeadlessConfig, target string, eff ToolPolicy) bool {
	return buildInitPolicy(cfg, target, harness.HeadlessFor(normalizeHarness(target)), eff, nil, "", false).active()
}

func makeLaunchContext(cfg *HeadlessConfig, target string, hl harness.Headless, bin string, env []string, dir string, customProc bool) harness.LaunchContext {
	var runner func(argv, env []string, dir string) ([]byte, int)
	if bin != "" {
		allowProbe := !customProc || (cfg != nil && (cfg.Bins[target] != "" || cfg.Homes[target] != ""))
		if !allowProbe && hl != nil {
			homeVar := hl.EnvSpec().LoginHomeVar
			if (homeVar != "" && envValue(env, homeVar) != "") || envValue(env, "PATH") != os.Getenv("PATH") {
				allowProbe = true
			}
		}
		if allowProbe {
			runner = runCheckCombinedIn
		}
	}
	return harness.LaunchContext{
		Bin:      bin,
		Env:      env,
		Dir:      dir,
		NoDriver: customProc,
		RunCheck: runner,
	}
}

func (c *cycle) emitUnsupportedCapabilities(in *instance, unitName, target string, unsup []harness.UnsupportedOption) error {
	for _, opt := range unsup {
		cause := fmt.Sprintf("harness %s (%s): %s", normalizeHarness(target), opt.Feature, opt.Reason)
		already := false
		for _, prev := range c.st.degraded {
			if prev.Kind == DegradedHarnessCapability && prev.Cause == cause {
				already = true
				break
			}
		}
		if already {
			continue
		}
		rec := DegradedData{
			Unit:   unitName,
			Kind:   DegradedHarnessCapability,
			Cause:  cause,
			Action: "continued with supported launch subset",
		}
		if in != nil {
			if err := c.emit(in, JournalDegraded, 0, rec); err != nil {
				return err
			}
		} else if err := c.emitAs("", "", 0, JournalDegraded, 0, rec); err != nil {
			return err
		}
	}
	return nil
}

// spawnSandboxFix is what a coordinator inside a per-command sandbox does
// for the spawn verb to start a child outside it. ruled: this segment's
// preflight found a rule that lets the printed command run outside the
// sandbox, so the command was most likely not run as printed.
func spawnSandboxFix(coord string, ruled bool) string {
	if fn := harness.For(normalizeHarness(coord)).Coordinator().SpawnSandboxFix; fn != nil {
		if fix := fn(ruled); fix != "" {
			return fix
		}
	}
	return "allow the spawn verb to run outside your harness's sandbox in its own settings, then run the printed spawn command again as printed"
}

// Spawn starts the headless child of the unit handed out with claim, a unit
// of another harness than the coordinator's (HandOutSpawn.Harness): the
// child harness's CLI, with the unit's brief on stdin, its own native
// protections (harness.Headless) or the run's configured launch, and an
// environment with every harness's session identity and the run's EnvDrop
// names scrubbed. The child's process is its own session; it outlives this
// call, which returns at once. A caller that is itself a headless child is
// refused (children do not fan out), and so is a call from inside a
// per-command sandbox, where the child would be confined and hang.
func (e *Engine) Spawn(run RunID, claim string, co Coordinator, environ []string) (SpawnResult, error) {
	return e.SpawnWith(run, claim, co, environ, SpawnOptions{})
}

// SpawnOptions are the choices of one spawn.
type SpawnOptions struct {
	// SingleShot gives the child its whole prompt on stdin in place of the
	// brief that tells it to fetch one: the spawn renders the prompt, claims
	// the unit for the child it starts and journals the fetch, so the child
	// spends no turn reading its prompt. The child finishes with the same
	// done and failed commands, which the prompt prints.
	SingleShot bool
	// Seeds, when non-empty, restricts bridge seed reuse to the named
	// HeadlessSeedData.Session ids. When empty (and NoBridgeSeeds is false),
	// any matching OK bridge seed in the run's journal whose session still
	// exists on disk may be copied (allowing a restarted driver to reuse
	// bridges created by an earlier drive).
	Seeds []string
	// NoBridgeSeeds disables copying bridge seed sessions from the run's
	// journal (for example when drive is invoked with --seed-fork=false).
	NoBridgeSeeds bool
	// NoUserTurn starts a single-shot child only when it forks an upstream or
	// bridge session. Any other child gets the brief that tells it to fetch
	// its prompt, as without SingleShot.
	NoUserTurn bool
}

func bridgeSeedAllowed(o SpawnOptions, session string) bool {
	if o.NoBridgeSeeds || session == "" {
		return false
	}
	return len(o.Seeds) == 0 || slices.Contains(o.Seeds, session)
}

// SpawnWith is Spawn with options.
func (e *Engine) SpawnWith(run RunID, claim string, co Coordinator, environ []string, o SpawnOptions) (SpawnResult, error) {
	if o.SingleShot && claim != "" {
		var pendingSrc map[string]bool
		_ = e.withReadOnly(run, func(c *cycle) error {
			if c.st.ended || c.st.paused {
				return nil
			}
			in, u, ok := c.st.unitByName(c.unitByClaim(claim))
			if !ok || u.ChildHarness == "" {
				return nil
			}
			c.collectPendingForkSourceUnits(in, u, claim, &pendingSrc)
			return nil
		})
		if len(pendingSrc) > 0 {
			e.drainHeadlessUnits(run, pendingSrc, headlessExitDrainBound, false)
		}
	}
	var res SpawnResult
	err := e.withRun(run, func(c *cycle) error {
		if claim == "" {
			return fmt.Errorf("%w: spawn: --claim is required", ErrRejected)
		}
		// Under the run's lock: a stop or an end committed since the unit
		// was handed out leaves its claim in place, and starts no child.
		switch {
		case c.st.ended:
			return fmt.Errorf("%w: spawn: the run has ended; no child is started", ErrRejected)
		case c.st.paused:
			return fmt.Errorf("%w: spawn: the run is stopped; no child is started until a person resumes it", ErrRejected)
		}
		if o.SingleShot && !headlessGroupVerified && c.e.opts.HeadlessProcess == nil {
			// Refused before anything is claimed: the unit stays offered,
			// and the same command without the flag starts its child.
			return fmt.Errorf("%w: spawn: --single-shot is not supported on %s: the child's supervisor cannot list a process group here, so it could not say when a child's tool processes are gone before the unit is restarted; run the spawn command without --single-shot", ErrRejected, runtime.GOOS)
		}
		if parent := envValue(environ, harness.ParentVar); parent != "" {
			return fmt.Errorf("%w: spawn: this is a headless child of %s; a child does not start children", ErrRejected, parent)
		}
		name := c.unitByClaim(claim)
		in, u, ok := c.st.unitByName(name)
		resuming := ok && u.PendingResume != nil && u.State.claimed() && u.ResumeClaim == claim
		switch {
		case !ok || in.Settled:
			return fmt.Errorf("%w: spawn: no live unit of run %s was handed out with claim %s", ErrRejected, c.run, claim)
		case u.ChildHarness == "":
			return fmt.Errorf("%w: spawn: unit %s runs on the coordinator's own harness: start it with the call next printed", ErrRejected, u.Name)
		case u.State != UnitHanded && !resuming:
			return fmt.Errorf("%w: spawn: unit %s is %s: its child already claimed it", ErrRejected, u.Name, u.State)
		case len(u.Offered) == 0 || u.Offered[len(u.Offered)-1] != claim:
			return fmt.Errorf("%w: spawn: claim %s is not unit %s's latest offer: run next and use the command it prints", ErrRejected, claim, u.Name)
		}
		p := e.headlessProcess()
		if hs := u.Headless; hs != nil && hs.Claim == claim && c.headlessLive(u) {
			return fmt.Errorf("%w: spawn: unit %s's child is already running (pid %d): keep running next", ErrRejected, u.Name, hs.Pid)
		}
		coord := c.segmentHarness(len(c.st.segments) - 1)
		if sb := p.Sandboxed(); sb != "" {
			return fmt.Errorf("%w: spawn: this command runs inside a per-command sandbox (pid 1 %s), where a %s child would be confined and hang; %s", ErrRejected, sb, u.ChildHarness, spawnSandboxFix(coord, c.st.harnessChecks[u.ChildHarness].Available))
		}
		target := u.ChildHarness
		hl := harness.HeadlessFor(target)
		if hl == nil {
			return fmt.Errorf("%w: spawn: harness %s has no headless launch", ErrRejected, target)
		}
		// The environment the child starts with. A subscription-only run
		// proves the login against it now, before anything is claimed or
		// started, whatever an earlier preflight saw.
		if err := c.headless().problem(); err != nil {
			return fmt.Errorf("spawn: %w", err)
		}
		session := hl.SessionID(claim)
		parent := u.HandSession
		if parent == "" {
			parent = "wf-" + claim // a sessionless coordinator: still never the child's own
		}
		handle := ""
		if cfg := c.headless(); cfg != nil && cfg.HandleEnv != "" {
			handle = newHandle()
		}
		childClaim := claim
		if resuming {
			childClaim = cmp.Or(unitFinishClaim(u), claim)
		}
		// Everything the child will have, its bindings and handle included:
		// the checks below see what the child gets, and only TMPDIR is set
		// after them once the child's state directories are created.
		env := append(childEnv(environ, c.headless(), target, hl, handle), harness.ParentVar+"="+normalizeHarness(co.Harness)+":"+parent, harness.ClaimVar+"="+childClaim)
		dir := c.workspace()
		if dir == "" {
			dir = c.e.opts.StateRoot
		}
		d := c.dispatchForOffer(in, u, claim)
		if d.Model != "" {
			if why := validateModelName(d.Model); why != "" {
				return fmt.Errorf("%w: spawn: invalid model %q: %s", ErrRejected, d.Model, why)
			}
		}
		if d.Effort != "" && !slices.Contains(dispatchEfforts, d.Effort) {
			return fmt.Errorf("%w: spawn: invalid effort %q", ErrRejected, d.Effort)
		}
		eff, err := c.effectiveToolPolicy(in, true)
		if err != nil {
			return fmt.Errorf("spawn: %w", err)
		}
		verifiedVer, err := versionLaunch(c.headless(), target, hl, env, dir, c.e.opts.HeadlessProcess != nil)
		if err != nil {
			return fmt.Errorf("%w: spawn: %v", ErrRejected, err)
		}
		verified, err := subscriptionLaunch(c.headless(), target, hl, env, dir)
		if err != nil {
			return fmt.Errorf("%w: spawn: %v", ErrRejected, err)
		}
		if verified == "" {
			verified = verifiedVer
		}
		toolSig := eff.prefixKeyFor(hl)
		errLog := u.errLogOf(claim)
		if errLog == "" {
			errLog = c.childErrLog(claim)
		}
		if errLog == "" {
			return fmt.Errorf("%w: spawn: the run has no state dir for the child's logs", ErrRejected)
		}
		base := strings.TrimSuffix(errLog, ".stderr")
		briefFile, outFile, statusFile := base+".brief", base+".stdout", base+".status"
		if err := makeChildLogDir(c.e.opts.StateRoot, filepath.Dir(errLog)); err != nil {
			return fmt.Errorf("spawn: create the child log directory: %w", err)
		}
		tmpDir, err := makeChildTmpDir(c.e.opts.StateRoot)
		if err != nil {
			return fmt.Errorf("spawn: create the child temp directory: %w", err)
		}
		env = append(harness.ScrubbedEnv(env, []string{"TMPDIR"}), "TMPDIR="+tmpDir)
		program := c.resolveHeadlessProgram(target, hl, env, verified)
		var fplan forkPlan
		if !resuming {
			fplan = c.resolveForkPlan(in, u, claim)
		}
		var fork harness.Forker
		if !resuming && o.SingleShot && fplan.kind != forkPlanNone {
			if fk := c.forks(target); fk != nil && c.forkSupportedForProgram(target, fk, program, env, dir) {
				fork = fk
			}
		}
		home := envValue(env, hl.EnvSpec().LoginHomeVar)
		earlySettle := c.allowEarlySettle(in, target)
		started := HeadlessStartedData{
			Handle:      handle,
			Name:        u.Name,
			Claim:       claim,
			Harness:     target,
			Session:     session,
			ErrLog:      errLog,
			Out:         outFile,
			Status:      statusFile,
			Model:       d.Model,
			Effort:      d.Effort,
			Workspace:   c.workspace(),
			Program:     program,
			Home:        home,
			ToolSig:     toolSig,
			EarlySettle: earlySettle,
		}
		c.commandHarness = target
		defer func() { c.commandHarness = "" }()
		brief := c.brief(claim)
		forkOf := ""
		var forkBaseline *harness.Usage
		forkMode := forkNone
		ephemeral := false
		var expectedInit *harness.InitSnapshot
		expectKind := ""
		expectCrossModel := false
		var initPol supervisorInitPolicy
		if resuming {
			pendingResume := *u.PendingResume
			session = pendingResume.Session
			resumeBaseline, resumeAccum := c.computeResumeUsage(pendingResume.Prior, session)
			started.Session = session
			started.ResumeOf = session
			started.ResumeBaseline = resumeBaseline
			started.ResumeAccumulated = resumeAccum
			started.SingleShot = o.SingleShot
			if lease := c.mapLeaseOf(in); lease > 0 {
				started.LeaseExpires = c.now().Add(lease)
			}
			var priorSnap harness.InitSnapshot
			if !c.e.recordedReplay && c.st.hasReadableHeadlessStream(pendingResume.Prior) && hl.Capabilities().InitMCPStatus.Supported() {
				priorSnap = hl.ReadInit(pendingResume.Prior.Out).Snapshot()
			}
			if !priorSnap.Observed {
				if fu, hasFU := c.st.usageUnits[u.Name]; hasFU && fu.Init != nil && fu.Init.Observed {
					priorSnap = *fu.Init
				}
			}
			if priorSnap.Observed {
				expectedInit = &priorSnap
				expectKind = "resume"
				expectCrossModel = d.Model != pendingResume.Prior.Model
			}
			initPol = buildInitPolicy(c.headless(), target, hl, eff, expectedInit, expectKind, expectCrossModel)
			started.MCPCheck = initPol.active()
			var compatErr error
			resumer := hl.Resume()
			switch {
			case resumer == nil:
				compatErr = fmt.Errorf("%w: spawn: harness %s does not support headless session resume", ErrRejected, target)
			case c.headless().customCmd(target) != nil:
				compatErr = fmt.Errorf("%w: spawn: harness %s uses a custom --headless-cmd launch and cannot be resumed in place", ErrRejected, target)
			case pendingResume.Prior.Workspace != c.workspace():
				compatErr = fmt.Errorf("%w: spawn: workspace changed from %s to %s; session %s cannot be resumed in place", ErrRejected, pendingResume.Prior.Workspace, c.workspace(), session)
			case pendingResume.Prior.Home != home:
				compatErr = fmt.Errorf("%w: spawn: %s login home changed; session %s cannot be resumed in place", ErrRejected, target, session)
			case !c.resumeSupportedForProgram(target, resumer, program, env, dir):
				compatErr = fmt.Errorf("%w: spawn: %s (%s) does not support headless session resume", ErrRejected, target, program)
			}
			if err := c.emit(in, JournalHeadlessStarted, 0, started); err != nil {
				return err
			}
			if compatErr != nil {
				return c.spawnFailed(in, o, started, compatErr)
			}
			brief = c.headlessResumePrompt(in, u, pendingResume.ResumeText)
		} else {
			var forkMeta harness.ForkMeta
			if fork != nil {
				forkMeta = fork.Meta()
			}
			if o.SingleShot {
				normTarget := normalizeHarness(target)
				canForkTarget := fork != nil && (!d.Writable || forkMeta.WritableFork)
				checkRetry := fplan.kind == forkPlanPriorAttempt
				checkUpstream := fplan.kind == forkPlanUpstream

				if checkRetry {
					if prev, ok := c.resolveForkUnit(fplan.priorUnit); ok {
						switch {
						case prev.Harness != normTarget:
							if err := c.emit(in, JournalDegraded, 0, DegradedData{
								Unit:   u.Name,
								Kind:   DegradedForkSkipped,
								Cause:  fmt.Sprintf("retry parent %s ran on %s, child targets %s", prev.Unit, prev.Harness, normTarget),
								Action: "launched fresh (FORKED=false)",
							}); err != nil {
								return err
							}
						case canForkTarget && prev.matchesContext(target, c.workspace(), program, home):
							if (d.Model == prev.Model && d.Effort == prev.Effort && toolSig == prev.ToolSig) || forkMeta.CrossModel {
								if c.forkSessionExists(fork, env, c.workspace(), prev.Session) {
									forkOf = prev.Session
									forkBaseline = prev.CumulativeUsage
									started.ForkCrossModel = d.Model != prev.Model || d.Effort != prev.Effort || toolSig != prev.ToolSig
									forkMode = forkPriorAttempt
									if toolSig == prev.ToolSig && prev.Init.Observed {
										snap := prev.Init
										expectedInit = &snap
										expectKind = "fork"
										expectCrossModel = d.Model != prev.Model || d.Effort != prev.Effort
									}
								} else if err := c.emit(in, JournalDegraded, 0, DegradedData{
									Unit:   u.Name,
									Kind:   DegradedForkSessionMissing,
									Cause:  fmt.Sprintf("retry parent %s session %s not found on disk", target, prev.Session),
									Action: "launched fresh (FORKED=false)",
								}); err != nil {
									return err
								}
							} else if err := c.emit(in, JournalDegraded, 0, DegradedData{
								Unit:   u.Name,
								Kind:   DegradedForkSkipped,
								Cause:  fmt.Sprintf("retry parent %s used model=%s effort=%s, child targets model=%s effort=%s on %s without cross-model fork support", prev.Unit, prev.Model, prev.Effort, d.Model, d.Effort, normTarget),
								Action: "launched fresh (FORKED=false)",
							}); err != nil {
								return err
							}
						}
					}
				}
				if checkUpstream {
					if up, ok := c.resolveForkUpstream(in); ok {
						switch {
						case up.Harness != normTarget:
							if err := c.emit(in, JournalDegraded, 0, DegradedData{
								Unit:   u.Name,
								Kind:   DegradedForkSkipped,
								Cause:  fmt.Sprintf("upstream %s ran on %s, child targets %s", up.Unit, up.Harness, normTarget),
								Action: "launched fresh (FORKED=false)",
							}); err != nil {
								return err
							}
						case canForkTarget && up.matchesContext(target, c.workspace(), program, home):
							switch {
							case d.Model == up.Model && d.Effort == up.Effort && toolSig == up.ToolSig:
								if c.forkSessionExists(fork, env, c.workspace(), up.Session) {
									forkOf = up.Session
									forkBaseline = up.CumulativeUsage
									forkMode = forkUpstreamSession
									if up.Init.Observed {
										snap := up.Init
										expectedInit = &snap
										expectKind = "fork"
									}
								} else if err := c.emit(in, JournalDegraded, 0, DegradedData{
									Unit:   u.Name,
									Kind:   DegradedForkSessionMissing,
									Cause:  fmt.Sprintf("upstream %s session %s not found on disk", target, up.Session),
									Action: "launched fresh (FORKED=false)",
								}); err != nil {
									return err
								}
							case forkMeta.CrossModel:
								seedSandbox := harness.SandboxDefault
								if c.effectiveSandbox(in) == harness.SandboxInherit {
									seedSandbox = harness.SandboxInherit
								}
								wantBridge := HeadlessSeedData{
									ForkOf:          up.Session,
									Harness:         target,
									Model:           d.Model,
									Effort:          d.Effort,
									Workspace:       c.workspace(),
									Program:         program,
									Home:            home,
									NoMCP:           eff.NoMCP,
									MCPConfig:       eff.MCPConfig,
									DisallowedTools: canonicalToolList(eff.DisallowedTools),
									ToolSig:         toolSig,
									Sandbox:         seedSandbox,
								}
								if bridge, ok := c.st.seedOf(wantBridge); ok && bridge.OK && bridgeSeedAllowed(o, bridge.Session) {
									if c.forkSessionExists(fork, env, c.workspace(), bridge.Session) {
										forkOf = bridge.Session
										started.Seed = bridge.Session
										forkBaseline = bridge.CumulativeUsage
										forkMode = forkUpstreamSession
										if bridge.Init != nil && bridge.Init.Observed {
											snap := *bridge.Init
											expectedInit = &snap
											expectKind = "fork"
										}
									} else if c.forkSessionExists(fork, env, c.workspace(), up.Session) {
										if err := c.emit(in, JournalDegraded, 0, DegradedData{
											Unit:   u.Name,
											Kind:   DegradedForkSessionMissing,
											Cause:  fmt.Sprintf("bridge %s session %s not found on disk", target, bridge.Session),
											Action: "fell back to direct fork of upstream session",
										}); err != nil {
											return err
										}
										forkOf = up.Session
										forkBaseline = up.CumulativeUsage
										started.ForkCrossModel = true
										forkMode = forkUpstreamSession
										if toolSig == up.ToolSig && up.Init.Observed {
											snap := up.Init
											expectedInit = &snap
											expectKind = "fork"
											expectCrossModel = true
										}
									} else if err := c.emit(in, JournalDegraded, 0, DegradedData{
										Unit:   u.Name,
										Kind:   DegradedForkSessionMissing,
										Cause:  fmt.Sprintf("bridge %s session %s and upstream session %s not found on disk", target, bridge.Session, up.Session),
										Action: "launched fresh (FORKED=false)",
									}); err != nil {
										return err
									}
								} else if c.forkSessionExists(fork, env, c.workspace(), up.Session) {
									forkOf = up.Session
									forkBaseline = up.CumulativeUsage
									started.ForkCrossModel = true
									forkMode = forkUpstreamSession
									if toolSig == up.ToolSig && up.Init.Observed {
										snap := up.Init
										expectedInit = &snap
										expectKind = "fork"
										expectCrossModel = true
									}
								} else if err := c.emit(in, JournalDegraded, 0, DegradedData{
									Unit:   u.Name,
									Kind:   DegradedForkSessionMissing,
									Cause:  fmt.Sprintf("upstream %s session %s not found on disk", target, up.Session),
									Action: "launched fresh (FORKED=false)",
								}); err != nil {
									return err
								}
							default:
								if err := c.emit(in, JournalDegraded, 0, DegradedData{
									Unit:   u.Name,
									Kind:   DegradedForkSkipped,
									Cause:  fmt.Sprintf("upstream %s used model=%s effort=%s, child targets model=%s effort=%s on %s without cross-model fork support", up.Unit, up.Model, up.Effort, d.Model, d.Effort, normTarget),
									Action: "launched fresh (FORKED=false)",
								}); err != nil {
									return err
								}
							}
						}
					}
				}
			}
			if o.NoUserTurn && forkOf == "" {
				o.SingleShot, forkMode = false, forkNone
			}
			ephemeral = forkOf != "" &&
				fork != nil &&
				forkMeta.EphemeralLeafForks &&
				!c.headless().persistLeafForks() &&
				!isForkTarget(c.st.def, in.node())
			initPol = buildInitPolicy(c.headless(), target, hl, eff, expectedInit, expectKind, expectCrossModel)
			started.MCPCheck = initPol.active()
			started.SingleShot = o.SingleShot
			started.ForkOf = forkOf
			started.ForkBaseline = forkBaseline
			started.Ephemeral = ephemeral
			if o.SingleShot {
				// The launch is recorded before the claim, with no process yet:
				// its status file does not exist, which reads as an exited
				// child. So a spawn that ends anywhere between the claim and
				// the record of the started process (a failed write, a killed
				// verb) leaves a claimed unit whose child is gone, and the next
				// cycle gives the launch up and offers its recovery
				// (loseGoneHeadless) instead of waiting out its lease. A verb
				// killed after the child started leaves the same record, and it
				// names the status file the child's supervisor keeps: the child
				// is read as running, and stopped, through it, though its pid
				// was never journaled. A failure this call still sees is
				// offered at once (spawnFailed). The seed is recorded with the
				// started process, while ForkOf and ForkBaseline stay on the
				// pre-launch record so an interrupted launch still subtracts
				// inherited fork usage.
				pending := started
				pending.Seed = ""
				if err := c.emit(in, JournalHeadlessStarted, 0, pending); err != nil {
					return err
				}
				var err error
				if brief, err = c.singleShotPrompt(u.Name, claim, harness.Caller{Harness: target, Session: parent, Agent: session, Is: harness.IsChild}, forkMode); err != nil {
					return c.spawnFailed(in, o, started, err)
				}
			}
		}
		if err := os.WriteFile(briefFile, []byte(brief), 0o600); err != nil {
			return c.spawnFailed(in, o, started, fmt.Errorf("spawn: write the brief: %w", err))
		}
		hsSpawn := harness.HeadlessSpawn{
			Model:     d.Model,
			Effort:    d.Effort,
			Session:   session,
			Workspace: c.workspace(),
			StateDir:  c.e.opts.StateRoot,
			WF:        c.e.opts.Binary,
			Writable:  d.Writable,
			Network:   d.Network,
			Shell:     d.Shell,
			Browser:   d.Browser,
			ForkOf:    forkOf,
			Ephemeral: ephemeral,
		}
		if earlySettle {
			settledFile := headlessSettledPath(statusFile)
			_ = os.Remove(settledFile)
			hsSpawn.SettledPath = settledFile
		}
		if resuming {
			hsSpawn.ResumeOf = session
			hsSpawn.Session = ""
			hsSpawn.ForkOf = ""
			hsSpawn.Ephemeral = false
		}
		hs := c.headless().applySpawnWithPolicy(target, eff, hsSpawn)
		hs.Sandbox = c.effectiveSandbox(in)
		launchCtx := makeLaunchContext(c.headless(), target, hl, cmp.Or(verified, program), env, dir, c.e.opts.HeadlessProcess != nil)
		plan, err := headlessLaunch(c.headless(), target, hl, launchCtx, hs, c.run, u.Name)
		if err != nil {
			return c.spawnFailed(in, o, started, err)
		}
		if plan.NoInitEvent {
			initPol = supervisorInitPolicy{}
			started.MCPCheck = false
		}
		argv := plan.Argv
		if verified != "" {
			// The program whose login was proven is the one started.
			argv[0] = verified
		}
		policyPath := ""
		if initPol.active() {
			if err := writeInitPolicy(statusFile, initPol); err != nil {
				return c.spawnFailed(in, o, started, fmt.Errorf("spawn: write init policy: %w", err))
			}
			policyPath = headlessInitPolicyPath(statusFile)
		} else {
			_ = os.Remove(headlessInitPolicyPath(statusFile))
		}
		driverPath := ""
		if plan.Driver != nil {
			if err := writeLaunchDriver(statusFile, *plan.Driver); err != nil {
				return c.spawnFailed(in, o, started, fmt.Errorf("spawn: write launch driver: %w", err))
			}
			driverPath = headlessDriverPath(statusFile)
		} else {
			_ = os.Remove(headlessDriverPath(statusFile))
		}
		p = e.headlessProcessForLaunch(initPol.Harness, policyPath, driverPath)
		launchEnv := mergeLaunchEnv(env, plan.Env)
		pid, start, err := p.Start(argv, launchEnv, dir, briefFile, outFile, errLog, statusFile)
		if err != nil {
			return c.spawnFailed(in, o, started, fmt.Errorf("%w: spawn: start %s: %v", ErrRejected, argv[0], err))
		}
		if len(plan.Unsupported) > 0 {
			if err := c.emitUnsupportedCapabilities(in, u.Name, target, plan.Unsupported); err != nil {
				if !o.SingleShot && !resuming {
					_ = p.Stop(started)
				}
				return c.spawnFailed(in, o, started, err)
			}
		}
		started.Pid, started.Start = pid, start
		started.Argv = boundHeadlessArgv(argv)
		if err := c.emit(in, JournalHeadlessStarted, 0, started); err != nil {
			if !o.SingleShot && !resuming {
				_ = p.Stop(started) // unrecorded, it would run unwatched
			}
			return c.spawnFailed(in, o, started, err)
		}
		res = SpawnResult{
			Unit:       u.Name,
			Harness:    target,
			Pid:        pid,
			Start:      start,
			Session:    session,
			ErrLog:     errLog,
			Stream:     outFile,
			Status:     statusFile,
			SingleShot: started.SingleShot,
			Model:      started.Model,
			Effort:     started.Effort,
			Writable:   d.Writable,
			Seed:       started.Seed,
			ForkOf:     started.ForkOf,
			ToolSig:    started.ToolSig,
			MCPCheck:   started.MCPCheck,
			ResumeOf:   started.ResumeOf,
		}
		return nil
	})
	return res, err
}

// previewWarmKeys resolves the cacheable warmKey (if any) that SpawnWith would
// produce for each handed-out claim in claims under options o, without writing
// files or mutating the run. Seeded or bridged launches (where SpawnWith sets
// SpawnResult.Seed != "") and non-SingleShot brief fetches have no warmKey and
// are omitted from the returned map.
func (e *Engine) previewWarmKeys(run RunID, claims []string, co Coordinator, environ []string, o SpawnOptions) map[string]warmKey {
	if !o.SingleShot || len(claims) == 0 {
		return nil
	}
	var pendingSrc map[string]bool
	_ = e.withReadOnly(run, func(c *cycle) error {
		if c.st.ended || c.st.paused || c.st.started.PagedPrompts {
			return nil
		}
		for _, claim := range claims {
			if claim == "" {
				continue
			}
			in, u, ok := c.st.unitByName(c.unitByClaim(claim))
			if !ok || u.ChildHarness == "" {
				continue
			}
			c.collectPendingForkSourceUnits(in, u, claim, &pendingSrc)
		}
		return nil
	})
	if len(pendingSrc) > 0 {
		e.drainHeadlessUnits(run, pendingSrc, headlessExitDrainBound, false)
	}

	type targetCtx struct {
		ok      bool
		program string
		home    string
		env     []string
		fork    harness.Forker
	}
	var out map[string]warmKey
	_ = e.withReadOnly(run, func(c *cycle) error {
		if c.st.ended || c.st.paused || c.st.started.PagedPrompts {
			return nil
		}
		if c.headless().problem() != nil {
			return nil
		}
		dir := c.workspace()
		if dir == "" {
			dir = c.e.opts.StateRoot
		}
		byTarget := map[string]*targetCtx{}
		resolveTarget := func(target string, hl harness.Headless, parent, claim string) *targetCtx {
			if tc, ok := byTarget[target]; ok {
				return tc
			}
			tc := &targetCtx{}
			byTarget[target] = tc
			env := append(childEnv(environ, c.headless(), target, hl, ""), harness.ParentVar+"="+normalizeHarness(co.Harness)+":"+parent, harness.ClaimVar+"="+claim)
			verifiedVer, err := versionLaunch(c.headless(), target, hl, env, dir, c.e.opts.HeadlessProcess != nil)
			if err != nil {
				return tc
			}
			verified, err := subscriptionLaunch(c.headless(), target, hl, env, dir)
			if err != nil {
				return tc
			}
			if verified == "" {
				verified = verifiedVer
			}
			tc.program = c.resolveHeadlessProgram(target, hl, env, verified)
			tc.home = envValue(env, hl.EnvSpec().LoginHomeVar)
			tc.env = env
			if fk := c.forks(target); fk != nil && c.forkSupportedForProgram(target, fk, tc.program, env, dir) {
				tc.fork = fk
			}
			tc.ok = true
			return tc
		}

		defer func() { c.commandHarness = "" }()
		for _, claim := range claims {
			if claim == "" {
				continue
			}
			in, u, ok := c.st.unitByName(c.unitByClaim(claim))
			if !ok || in.Settled || u.ChildHarness == "" || u.State != UnitHanded || len(u.Offered) == 0 || u.Offered[len(u.Offered)-1] != claim {
				continue
			}
			target := u.ChildHarness
			hl := harness.HeadlessFor(target)
			if hl == nil {
				continue
			}
			d := c.dispatchForOffer(in, u, claim)
			eff, err := c.effectiveToolPolicy(in, true)
			if err != nil {
				continue
			}
			toolSig := eff.prefixKeyFor(hl)
			parent := u.HandSession
			if parent == "" {
				parent = "wf-" + claim
			}
			plan := c.resolveForkPlan(in, u, claim)
			var fork harness.Forker
			var program, home string
			var env []string
			if plan.kind != forkPlanNone {
				tc := resolveTarget(target, hl, parent, claim)
				if !tc.ok {
					continue
				}
				fork, program, home, env = tc.fork, tc.program, tc.home, tc.env
			}

			c.commandHarness = target
			forkOf, seeded := "", false
			var forkMeta harness.ForkMeta
			if fork != nil {
				forkMeta = fork.Meta()
			}
			if fork != nil && (!d.Writable || forkMeta.WritableFork) {
				switch plan.kind {
				case forkPlanPriorAttempt:
					if prev, ok := c.resolveForkUnitPreview(plan.priorUnit); ok &&
						prev.matchesContext(target, c.workspace(), program, home) &&
						((d.Model == prev.Model && d.Effort == prev.Effort && toolSig == prev.ToolSig) || forkMeta.CrossModel) &&
						c.forkSessionExists(fork, env, c.workspace(), prev.Session) {
						forkOf = prev.Session
					}
				case forkPlanUpstream:
					if up, ok := c.resolveForkUpstreamPreview(in); ok && up.matchesContext(target, c.workspace(), program, home) {
						switch {
						case d.Model == up.Model && d.Effort == up.Effort && toolSig == up.ToolSig:
							if c.forkSessionExists(fork, env, c.workspace(), up.Session) {
								forkOf = up.Session
							}
						case forkMeta.CrossModel:
							seedSandbox := harness.SandboxDefault
							if c.effectiveSandbox(in) == harness.SandboxInherit {
								seedSandbox = harness.SandboxInherit
							}
							wantBridge := HeadlessSeedData{
								ForkOf:          up.Session,
								Harness:         target,
								Model:           d.Model,
								Effort:          d.Effort,
								Workspace:       c.workspace(),
								Program:         program,
								Home:            home,
								NoMCP:           eff.NoMCP,
								MCPConfig:       eff.MCPConfig,
								DisallowedTools: canonicalToolList(eff.DisallowedTools),
								ToolSig:         toolSig,
								Sandbox:         seedSandbox,
							}
							if bridge, ok := c.st.seedOf(wantBridge); ok && bridge.OK && bridgeSeedAllowed(o, bridge.Session) && c.forkSessionExists(fork, env, c.workspace(), bridge.Session) {
								forkOf = bridge.Session
								seeded = true
							} else if c.forkSessionExists(fork, env, c.workspace(), up.Session) {
								forkOf = up.Session
							}
						}
					}
				}
			}
			if seeded {
				continue
			}
			if forkOf != "" {
				if out == nil {
					out = make(map[string]warmKey, len(claims))
				}
				out[claim] = warmKey{
					Harness:  normalizeHarness(target),
					Model:    d.Model,
					Effort:   d.Effort,
					Writable: d.Writable,
					ToolSig:  toolSig,
					Kind:     warmFork,
					ID:       forkOf,
				}
			}
		}
		return nil
	})
	return out
}

// singleShotPrompt is the whole prompt of the unit handed out with claim, as
// its child who gets it on stdin: the fetch the child would have made, made
// for it. A paged run serves its feed as one page in an envelope nothing
// overflows, so the text is the same feed a fetching child reads.
func (c *cycle) singleShotPrompt(name, claim string, who harness.Caller, fork forkDelivery) (string, error) {
	head := toolWorkdirAdvice(c.workspace())
	if c.st.started.PagedPrompts {
		page, err := c.fetchPage(name, claim, who, PromptPageRequest{Envelope: wholePromptEnvelope}, nil)
		return head + page.Delivered, err
	}
	f, err := c.fetchPrompt(name, claim, who, true, fork)
	return head + f.Prompt, err
}

// wholePromptEnvelope is the envelope of a prompt read from a file or a
// pipe: no tool output cap cuts it, so every prompt is one page.
var wholePromptEnvelope = harness.PromptEnvelope{Bytes: 1 << 30, Lines: 1 << 30, Columns: 1 << 20}

// spawnFailed is err from a spawn that recorded no running child. A
// single-shot spawn recorded its launch, and may have claimed the unit, by
// then. The launch is stopped: given up if no supervisor holds it, so none
// starts a child for it later, else its child is asked to stop. Once the
// launch reads as exited (for a single-shot launch: the child and every
// process of its group gone, by its supervisor's word), a claimed unit's
// attempt is offered for recovery at once. While it does not (a tool
// process still being stopped, a supervisor that cannot be read), or when
// the offer cannot be written, nothing is offered here: the launch record
// has a later cycle offer it then.
func (c *cycle) spawnFailed(in *instance, o SpawnOptions, launch HeadlessStartedData, err error) error {
	if !o.SingleShot && launch.ResumeOf == "" {
		return err
	}
	p := c.e.headlessProcess()
	_ = p.Stop(launch)
	gone := false
	for deadline := time.Now().Add(spawnStopWait); ; time.Sleep(headlessPoll / 4) {
		if gone = p.State(launch) == HeadlessExited; gone || !time.Now().Before(deadline) {
			break
		}
	}
	u := in.Unit
	if !gone || in.Settled || u == nil || !u.State.claimed() || u.Claim == nil || u.Recovery != nil {
		return err
	}
	if e := c.offerEnded(in, "its headless child could not be started: "+err.Error()); e != nil {
		return errors.Join(err, e)
	}
	return err
}

var resumeProbeCache sync.Map // forkProbeCacheKey -> bool

// resumeCheck runs a headless resume capability probe (a var: a test seam).
var resumeCheck = runCheckCombinedIn

// resumeSupportedForProgram reports whether target's headless session resume
// capability is supported by the resolved CLI executable program (running
// resume.ProbeArgs once per binary version when ProbeArgs is non-empty).
func (c *cycle) resumeSupportedForProgram(target string, resume harness.Resumer, program string, env []string, dir string) bool {
	if resume == nil {
		return false
	}
	probeArgs := resume.Meta().ProbeArgs
	if len(probeArgs) == 0 {
		return true
	}
	if program == "" {
		return false
	}
	var key forkProbeCacheKey
	var cacheable bool
	if st, err := os.Stat(program); err == nil {
		key = forkProbeCacheKey{
			target:      normalizeHarness(target),
			program:     program,
			modUnixNano: st.ModTime().UnixNano(),
			size:        st.Size(),
		}
		cacheable = true
		if v, ok := resumeProbeCache.Load(key); ok {
			return v.(bool)
		}
	}
	argv := make([]string, 1+len(probeArgs))
	argv[0] = program
	copy(argv[1:], probeArgs)
	_, code := resumeCheck(argv, env, dir)
	supported := code == 0
	if cacheable {
		resumeProbeCache.Store(key, supported)
	}
	return supported
}

// computeResumeUsage extracts the prior launch's raw cumulative session
// lineage baseline and the unit's accumulated delta usage up through prior.
func (c *cycle) computeResumeUsage(prior HeadlessStartedData, pendingSession string) (baseline, accum *harness.Usage) {
	if c != nil && !c.e.recordedReplay && c.st.hasReadableHeadlessStream(prior) {
		r := c.readEnrichedHeadlessStream(prior, pendingSession)
		if delta, raw, ok := normalizeHeadlessLaunchUsage(r, prior, prior.Harness, prior.Model); ok {
			dCopy, rCopy := delta, raw
			return &rCopy, &dCopy
		}
	}
	if prior.ResumeAccumulated != nil {
		aCopy := *prior.ResumeAccumulated
		accum = &aCopy
	}
	if prior.ResumeBaseline != nil {
		bCopy := *prior.ResumeBaseline
		baseline = &bCopy
	} else if accum != nil {
		bCopy := *accum
		baseline = &bCopy
	}
	return baseline, accum
}

// spawnStopWait is how long a failed single-shot spawn waits for the child
// it stopped to exit before it leaves the recovery offer to a later cycle
// (a var: a test seam).
var spawnStopWait = 2*killGrace + 2*time.Second

// subscriptionLaunch enforces a run's SubscriptionOnly at the spawn itself:
// it returns the absolute path of the program to start, whose login it has
// just proven a subscription as the child would run it: in dir, the
// directory the child starts in (a CLI's settings can be scoped to a
// directory and supply credentials), with env, the child's own
// environment, normalized as its supervisor normalizes it. "" with
// no error is a run that did not ask. It refuses what it cannot prove: a
// launch of the user's own, a harness whose login check proves no login
// kind, a program not on env's PATH, a login that is not a subscription.
// A preflight proves the same earlier, for the hand-out; this is the one
// that binds, since PATH or the login home may differ by now, and an
// Engine with no HeadlessCheck has no preflight at all.
func subscriptionLaunch(cfg *HeadlessConfig, target string, hl harness.Headless, env []string, dir string) (string, error) {
	if cfg == nil || !cfg.SubscriptionOnly {
		return "", nil
	}
	const asked = "the run asked for --subscription-only"
	if cfg.customCmd(target) != nil {
		return "", fmt.Errorf("%s, and %s children start with a launch of the run's own (--headless-cmd), whose login nothing here can check", asked, target)
	}
	defaultBin := hl.EnvSpec().DefaultBin
	defaultLogin := hl.LoginCheck(defaultBin)
	if !hl.Capabilities().SubscriptionProof.Supported() || defaultLogin.SubscriptionOK == nil || len(defaultLogin.Argv) == 0 || defaultBin == "" || defaultLogin.Argv[0] != defaultBin {
		return "", fmt.Errorf("%s, and %s's login check does not prove which kind of login its children run on", asked, target)
	}
	prog := cmp.Or(cfg.bin(target), defaultBin)
	bin := executableOn(envValue(env, "PATH"), prog)
	if bin == "" {
		if filepath.IsAbs(prog) {
			return "", fmt.Errorf("%s, and %s is not an executable file, so its login cannot be checked", asked, prog)
		}
		return "", fmt.Errorf("%s, and %s is not on the child's PATH, so its login cannot be checked", asked, prog)
	}
	loginSpec := hl.LoginCheck(bin)
	if out, code := loginCheck(loginSpec.Argv, env, dir); loginSpec.SubscriptionOK == nil || !loginSpec.SubscriptionOK(out, code) {
		return "", fmt.Errorf("%s, and %s (run as the child would run it, in %s) does not report a subscription login (exit %d): log in to %s with your subscription, or start a run with --subscription-only=false", asked, bin, dir, code, target)
	}
	return bin, nil
}

// loginCheck runs a login check (a var: a test seam).
var loginCheck = runCheckCombinedIn

// versionCheck runs `<bin> --version` capturing stdout (a var: a test seam).
var versionCheck = runCheckIn

// versionLaunch enforces Headless.CheckVersion at spawn time before
// login checks or process start, returning the resolved executable path whose
// version passed so argv[0] is pinned to that binary. Custom --headless-cmd
// launches take no harness --version check; in-memory HeadlessProcess test
// doubles with no binary on PATH skip only when --subscription-only is false.
func versionLaunch(cfg *HeadlessConfig, target string, hl harness.Headless, env []string, dir string, customProc bool) (string, error) {
	if cfg.customCmd(target) != nil {
		return "", nil
	}
	if hl.EnvSpec().MinVersion == "" {
		return "", nil
	}
	prog := cmp.Or(cfg.bin(target), hl.EnvSpec().DefaultBin)
	if prog == "" {
		return "", nil
	}
	bin := executableOn(envValue(env, "PATH"), prog)
	if bin == "" {
		if customProc && (cfg == nil || !cfg.SubscriptionOnly) {
			return "", nil
		}
		if filepath.IsAbs(prog) {
			return "", fmt.Errorf("%s is not an executable file, so its version cannot be checked", prog)
		}
		return "", fmt.Errorf("%s is not on the child's PATH, so its version cannot be checked", prog)
	}
	out, code := versionCheck([]string{bin, "--version"}, env, dir)
	if err := hl.CheckVersion(out, code); err != nil {
		return "", err
	}
	return bin, nil
}

// executableOn is the absolute path of name when name is an absolute path to
// an executable file, or of the first executable file named name in the
// absolute directories of the PATH value path when name is a bare name; ""
// when there is none (including relative paths containing a separator).
func executableOn(path, name string) string {
	if name == "" {
		return ""
	}
	if filepath.IsAbs(name) {
		p := filepath.Clean(name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return p
		}
		return ""
	}
	if filepath.Base(name) != name {
		return ""
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue // a relative entry would resolve against whoever runs it
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// childEnv is the environment a child of harness target starts with, and
// the one its preflight checks: environ with every harness's identity and
// the run's EnvDrop names scrubbed, and its configured login home set.
func childEnv(environ []string, cfg *HeadlessConfig, target string, hl harness.Headless, handle string) []string {
	drop := harness.HeadlessScrub()
	if cfg != nil {
		drop = append(drop, cfg.EnvDrop...)
		if cfg.HandleEnv != "" {
			drop = append(drop, cfg.HandleEnv) // the coordinator's own, if any: the child gets its own
		}
		if cfg.SubscriptionOnly {
			drop = append(drop, harness.HeadlessBilling()...)
		}
	}
	env := harness.ScrubbedEnv(environ, drop)
	if cfg != nil && cfg.Homes[target] != "" {
		if home := hl.EnvSpec().LoginHomeVar; home != "" {
			env = append(harness.ScrubbedEnv(env, []string{home}), home+"="+cfg.Homes[target])
		}
	}
	if cfg != nil && cfg.HandleEnv != "" && handle != "" {
		env = append(env, cfg.HandleEnv+"="+handle)
	}
	return env
}

// headlessArgv is the launch argv of a child of harness target without runtime
// CLI probing (used by template-expansion unit tests).
func headlessArgv(cfg *HeadlessConfig, target string, hl harness.Headless, s harness.HeadlessSpawn, run RunID, unit string) ([]string, error) {
	plan, err := headlessLaunch(cfg, target, hl, harness.LaunchContext{}, s, run, unit)
	return plan.Argv, err
}

// headlessLaunch is the launch plan of a child of harness target: the run's
// configured template for it, its placeholders replaced, else the adapter's
// BuildLaunch plan. Optional placeholders ({model}, {effort}, {session}) that
// expand to empty drop their token (and a preceding standalone flag token, or a
// combined --flag={placeholder} token). A template referencing the removed
// {system} placeholder is rejected with an error.
func headlessLaunch(cfg *HeadlessConfig, target string, hl harness.Headless, ctx harness.LaunchContext, s harness.HeadlessSpawn, run RunID, unit string) (harness.LaunchPlan, error) {
	tmpl := []string(nil)
	if cfg != nil {
		tmpl = cfg.Cmd[target]
	}
	if len(tmpl) == 0 {
		plan, err := hl.BuildLaunch(ctx, s)
		if err != nil {
			return harness.LaunchPlan{}, err
		}
		if s.Bin != "" && len(plan.Argv) > 0 {
			plan.Argv[0] = s.Bin
		}
		return plan, nil
	}
	for _, a := range tmpl {
		if strings.Contains(a, "{system}") {
			return harness.LaunchPlan{}, fmt.Errorf("headless launch template for %s uses removed placeholder {system}; remove it from --headless-cmd", target)
		}
	}
	var emptyOptional []string
	for _, kv := range [][2]string{
		{"{model}", s.Model},
		{"{effort}", s.Effort},
		{"{session}", s.Session},
	} {
		if kv[1] == "" {
			emptyOptional = append(emptyOptional, kv[0])
		}
	}
	r := strings.NewReplacer("{workspace}", s.Workspace, "{state}", s.StateDir, "{run}", string(run), "{unit}", unit,
		"{model}", s.Model, "{effort}", s.Effort, "{session}", s.Session, "{wf}", s.WF)
	out := make([]string, 0, len(tmpl))
	prevWasFlag := false
	for i, a := range tmpl {
		if i > 0 && len(emptyOptional) > 0 {
			if slices.Contains(emptyOptional, a) {
				if prevWasFlag {
					out = out[:len(out)-1]
				}
				prevWasFlag = false
				continue
			}
			if isFlagWithEmptyOptional(a, emptyOptional) {
				prevWasFlag = false
				continue
			}
		}
		out = append(out, r.Replace(a))
		prevWasFlag = i > 0 && isStandaloneFlag(a)
	}
	return harness.LaunchPlan{Argv: out}, nil
}

// isStandaloneFlag reports whether tok is a flag token without an inline value
// (e.g. "-m" or "--model", not "-" or "--model=x").
func isStandaloneFlag(tok string) bool {
	return len(tok) > 1 && tok[0] == '-' && !strings.Contains(tok, "=")
}

// isFlagWithEmptyOptional reports whether tok has the form "--flag={placeholder}"
// (or "-f={placeholder}") where {placeholder} is one of emptyOptional.
func isFlagWithEmptyOptional(tok string, emptyOptional []string) bool {
	if len(tok) < 3 || tok[0] != '-' {
		return false
	}
	for _, ph := range emptyOptional {
		n := len(ph) + 1 // "=" + ph
		if len(tok) > n && tok[len(tok)-n] == '=' && tok[len(tok)-len(ph):] == ph {
			return true
		}
	}
	return false
}

// ParseHeadlessCmd parses a --headless-cmd value, harness=JSON-argv.
func ParseHeadlessCmd(v string) (string, []string, error) {
	h, raw, ok := strings.Cut(v, "=")
	h = normalizeHarness(h)
	if !ok || h == "" {
		return "", nil, fmt.Errorf("want harness=JSON-argv, got %q", v)
	}
	if harness.HeadlessFor(h) == nil {
		return "", nil, fmt.Errorf("harness %s has no headless launch", h)
	}
	var argv []string
	if err := json.Unmarshal([]byte(raw), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
		return "", nil, fmt.Errorf("%s: want a nonempty JSON argv array; placeholders: %s", h, strings.Join(headlessPlaceholders, ", "))
	}
	for _, a := range argv {
		if strings.Contains(a, "{system}") {
			return "", nil, fmt.Errorf("%s: placeholder {system} was removed", h)
		}
	}
	return h, argv, nil
}

// envValue is the value of name in environ, "" when unset.
func envValue(environ []string, name string) string {
	if name == "" {
		return ""
	}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v
		}
	}
	return ""
}

const (
	maxJournalArgvArgs       = 256
	maxJournalArgvElemBytes  = 4096
	maxJournalArgvTotalBytes = 16384
)

func truncateHeadlessArg(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for range utf8.UTFMax - 1 {
		if cut == 0 || utf8.RuneStart(s[cut]) {
			break
		}
		cut--
	}
	for cut > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:cut])
		if r != utf8.RuneError || size != 1 {
			break
		}
		if fullR, fullSize := utf8.DecodeRuneInString(s[cut-1:]); fullR == utf8.RuneError && fullSize == 1 {
			break
		}
		cut--
	}
	return s[:cut] + ellipsis
}

// mergeLaunchEnv overlays extra KEY=VALUE bindings from LaunchPlan.Env onto base,
// replacing any prior binding for the same key so child processes see a single
// authoritative value per key.
func mergeLaunchEnv(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	names := make([]string, 0, len(extra))
	for _, kv := range extra {
		if k, _, ok := form.ParseParamKV(kv); ok {
			names = append(names, k)
		}
	}
	return append(harness.ScrubbedEnv(base, names), extra...)
}

// boundHeadlessArgv returns a defensive bounded copy of argv suitable for
// journaling on HeadlessStartedData and HeadlessSeedData (with inline MCP
// server transport/credential overrides redacted), or nil when argv is empty so
// json:"argv,omitempty" round-trips identically under foldcheck.
func boundHeadlessArgv(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(argv), maxJournalArgvArgs+1))
	totalBytes := 0
	for i, arg := range argv {
		if i >= maxJournalArgvArgs {
			out = append(out, fmt.Sprintf("...(+%d args)", len(argv)-i))
			return out
		}
		elem := truncateHeadlessArg(sink.RedactTOMLMCPServerOverride(arg), maxJournalArgvElemBytes)
		if totalBytes+len(elem) > maxJournalArgvTotalBytes {
			remBudget := maxJournalArgvTotalBytes - totalBytes
			if remBudget > 3 && len(out) == 0 {
				out = append(out, truncateHeadlessArg(elem, remBudget))
				if len(argv) > 1 {
					out = append(out, fmt.Sprintf("...(+%d args)", len(argv)-1))
				}
				return out
			}
			out = append(out, fmt.Sprintf("...(+%d args)", len(argv)-i))
			return out
		}
		out = append(out, elem)
		totalBytes += len(elem)
	}
	return out
}
