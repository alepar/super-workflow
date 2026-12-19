package wf

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// PerCommandSandboxInit are the pid 1 programs of a sandbox that gives each
// command its own PID namespace: Codex's sandbox shows pid 1 "codex". A
// process started inside one dies with the command, and a headless child
// started inside one has no network (a sandboxed claude -p hangs). The
// detach probe and the spawn verb share the list.
var PerCommandSandboxInit = []string{"bwrap", "codex-linux-sandbox", "codex"}

// SpawnResult is what the spawn verb started.
type SpawnResult struct {
	Unit         string
	Harness      string
	Pid          int
	Start        uint64 // HeadlessStartedData.Start
	Session      string // the session id the launch named, "" when the CLI picks its own
	ErrLog       string
	Stream       string // HeadlessStartedData.Out
	Status       string // HeadlessStartedData.Status
	SingleShot   bool   // HeadlessStartedData.SingleShot
	Model        string // HeadlessStartedData.Model
	Effort       string // HeadlessStartedData.Effort
	Writable     bool   // dispatch Writable flag
	Shared       string // HeadlessStartedData.Shared
	SharedPrefix string // #shared content digest for any SingleShot non-forked launch
	Seed         string // HeadlessStartedData.Seed
	ForkOf       string // HeadlessStartedData.ForkOf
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
type osProcess struct{}

func (osProcess) Start(argv, env []string, dir, stdin, stdout, stderr, status string) (int, uint64, error) {
	return startSupervised(argv, env, dir, stdin, stdout, stderr, status)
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
	if e.opts.HeadlessProcess != nil {
		return e.opts.HeadlessProcess
	}
	return osProcess{}
}

// spawnSandboxFix is what a coordinator inside a per-command sandbox does
// for the spawn verb to start a child outside it. ruled: this segment's
// preflight found a rule that lets the printed command run outside the
// sandbox, so the command was most likely not run as printed.
func spawnSandboxFix(coord string, ruled bool) string {
	if normalizeHarness(coord) == "codex" && ruled {
		return "a Codex rule lets the spawn command run outside the sandbox only as next printed it (the run's preflight checked that form), so this one was most likely run chained or altered (a cd or another command before it, a pipe, changed arguments): run the printed spawn command again exactly as printed, alone"
	}
	if normalizeHarness(coord) == "codex" {
		return "install the Codex rule that lets the spawn verb run outside the sandbox (run the setup-codex-rules verb and follow it), then run the printed spawn command again as printed"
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
	// Seeds are the seed sessions (HeadlessSeedData.Session) the caller
	// started itself and so knows to exist still: a single-shot child whose
	// shared prompt part one of them holds is started as its copy. A seed
	// the run journaled but the caller does not name is never copied.
	Seeds []string
	// NoSystemFile keeps the shared part of a single-shot child's prompt in
	// the prompt, where its launch would have taken it in a file apart.
	NoSystemFile bool
	// NoUserTurn starts a single-shot child only where its shared prompt
	// part reaches it by a seed session or a file apart from its prompt.
	// Any other child gets the brief that tells it to fetch its prompt, as
	// without SingleShot.
	NoUserTurn bool
}

// SpawnWith is Spawn with options.
func (e *Engine) SpawnWith(run RunID, claim string, co Coordinator, environ []string, o SpawnOptions) (SpawnResult, error) {
	if o.SingleShot && claim != "" {
		var srcUnit string
		_ = e.withReadOnly(run, func(c *cycle) error {
			if c.st.ended || c.st.paused {
				return nil
			}
			in, u, ok := c.st.unitByName(c.unitByClaim(claim))
			if !ok || in.Settled || u.ChildHarness == "" || u.State != UnitHanded || !u.firstOfferOfAttempt(claim) {
				return nil
			}
			srcUnit = c.pendingForkSourceUnit(in, u, claim)
			return nil
		})
		if srcUnit != "" {
			e.drainHeadlessUnits(run, map[string]bool{srcUnit: true}, headlessExitDrainBound, false)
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
		switch {
		case !ok || in.Settled:
			return fmt.Errorf("%w: spawn: no live unit of run %s was handed out with claim %s", ErrRejected, c.run, claim)
		case u.ChildHarness == "":
			return fmt.Errorf("%w: spawn: unit %s runs on the coordinator's own harness: start it with the call next printed", ErrRejected, u.Name)
		case u.State != UnitHanded:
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
		session := hl.HeadlessSession(claim)
		parent := u.HandSession
		if parent == "" {
			parent = "wf-" + claim // a sessionless coordinator: still never the child's own
		}
		handle := ""
		if cfg := c.headless(); cfg != nil && cfg.HandleEnv != "" {
			handle = newHandle()
		}
		// Everything the child will have, its bindings and handle included:
		// the check below sees what the child gets, and nothing is added
		// after it.
		env := append(childEnv(environ, c.headless(), target, hl, handle), harness.ParentVar+"="+normalizeHarness(co.Harness)+":"+parent, harness.ClaimVar+"="+claim)
		dir := c.workspace()
		if dir == "" {
			dir = c.e.opts.StateRoot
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
		d := c.dispatchForOffer(in, u, claim)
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
		program := c.resolveHeadlessProgram(target, hl, env, verified)
		retryCand := c.retryForkCandidateUnit(in)
		var fork *harness.HeadlessFork
		if o.SingleShot {
			if fk := c.forks(target); fk != nil && (retryCand != "" || effectiveForkFromNode(c.st, in) != nil || len(o.Seeds) > 0) && !c.st.isForkDisabled(target, program, d.Model) && c.forkSupportedForProgram(target, fk, program, env, dir) {
				fork = fk
			}
		}
		home := envValue(env, hl.HeadlessHome())
		started := HeadlessStartedData{
			Handle:    handle,
			Name:      u.Name,
			Claim:     claim,
			Harness:   target,
			Session:   session,
			ErrLog:    errLog,
			Out:       outFile,
			Status:    statusFile,
			Model:     d.Model,
			Effort:    d.Effort,
			Workspace: c.workspace(),
			Program:   program,
			Home:      home,
		}
		c.commandHarness = target
		defer func() { c.commandHarness = "" }()
		brief := c.brief(claim)
		systemFile, forkOf := "", ""
		var forkBaseline *harness.Usage
		forkedSession := false
		if o.SingleShot && fork != nil && (!d.Writable || fork.WritableFork) {
			switch {
			case retryCand != "":
				if u.firstOfferOfAttempt(claim) {
					if prev, ok := c.resolveForkUnit(retryCand); ok && prev.matchesContext(target, c.workspace(), program, home) {
						if (d.Model == prev.Model && d.Effort == prev.Effort) || fork.CrossModel {
							forkOf = prev.Session
							forkBaseline = prev.CumulativeUsage
							started.ForkCrossModel = d.Model != prev.Model || d.Effort != prev.Effort
							forkedSession = true
						}
					}
				}
			case u.firstChild(claim):
				if up, ok := c.resolveForkUpstream(in); ok && up.matchesContext(target, c.workspace(), program, home) {
					switch {
					case d.Model == up.Model && d.Effort == up.Effort:
						forkOf = up.Session
						forkBaseline = up.CumulativeUsage
						forkedSession = true
					case fork.CrossModel:
						wantBridge := HeadlessSeedData{
							ForkOf:    up.Session,
							Harness:   target,
							Model:     d.Model,
							Effort:    d.Effort,
							Workspace: c.workspace(),
							Program:   program,
							Home:      home,
						}
						if bridge, ok := c.st.seedOf(wantBridge); ok && bridge.OK && bridge.Session != "" && slices.Contains(o.Seeds, bridge.Session) {
							forkOf = bridge.Session
							started.Seed = bridge.Session
							forkBaseline = bridge.CumulativeUsage
							forkedSession = true
						} else {
							forkOf = up.Session
							forkBaseline = up.CumulativeUsage
							started.ForkCrossModel = true
							forkedSession = true
						}
					}
				}
			}
		}
		// The part of the prompt the definition declared common to the
		// unit's siblings goes to a single-shot child apart from the rest,
		// where its launch has a place for it: only when a file or a seed
		// of this caller's may carry it, since rendering it writes files.
		// Nothing is claimed or recorded yet. A part that cannot be
		// rendered or written is left in the prompt, whose own rendering
		// reports what is wrong with the template.
		split := false
		sharedPrefix := ""
		var sharedData []sharedDataFile
		canSplit := (!o.NoSystemFile && c.splitsPrompt(target)) || (fork != nil && len(o.Seeds) > 0)
		if runDir := c.e.opts.RunDir; forkOf == "" && o.SingleShot && canSplit && runDir != nil && runDir(c.run) != "" {
			var err error
			systemFile, started.Shared, sharedData, split, err = c.sharedPrompt(in, in.node(), fetchTemplateTarget(in, u, claim), c.fetchModelClass(in, u, claim), runDir(c.run), filepath.Join(runDir(c.run), "prompt", "shared"))
			if err != nil {
				systemFile, started.Shared, sharedData, split = "", "", nil, false
			}
			if split {
				sharedPrefix = started.Shared
			}
			// A seed session that holds the part: the child is started
			// as a copy of it, and is given the part by neither file
			// nor prompt.
			// Only a unit's first child is one: a child started again
			// may be so because the copy could not find its seed.
			if split && fork != nil && !d.Writable && retryCand == "" && u.firstChild(claim) {
				want := HeadlessSeedData{Shared: started.Shared, Harness: target, Model: d.Model, Effort: d.Effort, Workspace: c.workspace(), Program: program, Home: home}
				if seed, _ := c.st.seedOf(want); seed.OK && seed.Session != "" && slices.Contains(o.Seeds, seed.Session) {
					systemFile, forkOf, started.Seed, forkBaseline = "", seed.Session, seed.Session, seed.CumulativeUsage
					sharedPrefix = ""
				}
			}
			if forkOf == "" && (o.NoSystemFile || !c.splitsPrompt(target)) {
				systemFile, started.Shared, sharedData, split = "", "", nil, false
			}
		}
		if o.NoUserTurn && systemFile == "" && forkOf == "" {
			o.SingleShot, started.Shared, sharedPrefix, sharedData, forkedSession = false, "", "", nil, false
		}
		if o.SingleShot && forkOf == "" && sharedPrefix == "" && !c.st.started.PagedPrompts {
			sharedPrefix, _ = c.sharedPromptDigest(in, in.node(), fetchTemplateTarget(in, u, claim), c.fetchModelClass(in, u, claim))
		}
		started.SingleShot = o.SingleShot
		started.ForkOf = forkOf
		started.ForkBaseline = forkBaseline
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
			// offered at once (spawnFailed). The part and the seed are
			// recorded with the started process, as they always were, while
			// ForkOf and ForkBaseline stay on the pre-launch record so an
			// interrupted launch still subtracts inherited fork usage.
			pending := started
			pending.Shared, pending.Seed = "", ""
			if err := c.emit(in, JournalHeadlessStarted, 0, pending); err != nil {
				return err
			}
			var err error
			if brief, err = c.singleShotPrompt(u.Name, claim, harness.Caller{Harness: target, Session: parent, Agent: session, Is: harness.IsChild}, split, forkedSession); err != nil {
				return c.spawnFailed(in, o, started, err)
			}
			if block := sharedDataBlock(sharedData); block != "" {
				if brief != "" && brief[len(brief)-1] != '\n' {
					brief += "\n\n" + block
				} else if brief != "" {
					brief += "\n" + block
				} else {
					brief = block
				}
			}
		}
		if err := os.WriteFile(briefFile, []byte(brief), 0o600); err != nil {
			return c.spawnFailed(in, o, started, fmt.Errorf("spawn: write the brief: %w", err))
		}
		ephemeral := forkOf != "" && !isForkTarget(c.st.def, in.node()) && !canBeForkedOnRetry(c.st, in, in.node(), d, fork)
		hs := c.headless().applySpawn(target, harness.HeadlessSpawn{
			Model:      d.Model,
			Effort:     d.Effort,
			Session:    session,
			Workspace:  c.workspace(),
			StateDir:   c.e.opts.StateRoot,
			WF:         c.e.opts.Binary,
			Writable:   d.Writable,
			SystemFile: systemFile,
			ForkOf:     forkOf,
			Ephemeral:  ephemeral,
		})
		argv, err := headlessArgv(c.headless(), target, hl, hs, c.run, u.Name)
		if err != nil {
			return c.spawnFailed(in, o, started, err)
		}
		if verified != "" {
			// The program whose login was proven is the one started.
			argv[0] = verified
		}
		pid, start, err := p.Start(argv, env, dir, briefFile, outFile, errLog, statusFile)
		if err != nil {
			return c.spawnFailed(in, o, started, fmt.Errorf("%w: spawn: start %s: %v", ErrRejected, argv[0], err))
		}
		started.Pid, started.Start = pid, start
		if err := c.emit(in, JournalHeadlessStarted, 0, started); err != nil {
			if !o.SingleShot {
				_ = p.Stop(started) // unrecorded, it would run unwatched
			}
			return c.spawnFailed(in, o, started, err)
		}
		res = SpawnResult{
			Unit:         u.Name,
			Harness:      target,
			Pid:          pid,
			Start:        start,
			Session:      session,
			ErrLog:       errLog,
			Stream:       outFile,
			Status:       statusFile,
			SingleShot:   started.SingleShot,
			Model:        started.Model,
			Effort:       started.Effort,
			Writable:     d.Writable,
			Shared:       started.Shared,
			SharedPrefix: sharedPrefix,
			Seed:         started.Seed,
			ForkOf:       started.ForkOf,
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
			if !ok || in.Settled || u.ChildHarness == "" || u.State != UnitHanded || !u.firstOfferOfAttempt(claim) {
				continue
			}
			if srcUnit := c.pendingForkSourceUnit(in, u, claim); srcUnit != "" {
				if pendingSrc == nil {
					pendingSrc = map[string]bool{}
				}
				pendingSrc[srcUnit] = true
			}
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
		fork    *harness.HeadlessFork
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
		runDirPath := ""
		if c.e.opts.RunDir != nil {
			runDirPath = c.e.opts.RunDir(c.run)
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
			tc.home = envValue(env, hl.HeadlessHome())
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
			parent := u.HandSession
			if parent == "" {
				parent = "wf-" + claim
			}
			retryCand := c.retryForkCandidateUnit(in)
			needForkCtx := retryCand != "" || effectiveForkFromNode(c.st, in) != nil || len(o.Seeds) > 0
			var fork *harness.HeadlessFork
			var program, home string
			if needForkCtx {
				tc := resolveTarget(target, hl, parent, claim)
				if !tc.ok {
					continue
				}
				fork, program, home = tc.fork, tc.program, tc.home
				if c.st.isForkDisabled(target, program, d.Model) {
					fork = nil
				}
			}

			c.commandHarness = target
			forkOf, seeded := "", false
			if fork != nil && (!d.Writable || fork.WritableFork) {
				switch {
				case retryCand != "":
					if u.firstOfferOfAttempt(claim) {
						if prev, ok := c.resolveForkUnitPreview(retryCand); ok && prev.matchesContext(target, c.workspace(), program, home) {
							if (d.Model == prev.Model && d.Effort == prev.Effort) || fork.CrossModel {
								forkOf = prev.Session
							}
						}
					}
				case u.firstChild(claim):
					if up, ok := c.resolveForkUpstreamPreview(in); ok && up.matchesContext(target, c.workspace(), program, home) {
						switch {
						case d.Model == up.Model && d.Effort == up.Effort:
							forkOf = up.Session
						case fork.CrossModel:
							wantBridge := HeadlessSeedData{
								ForkOf:    up.Session,
								Harness:   target,
								Model:     d.Model,
								Effort:    d.Effort,
								Workspace: c.workspace(),
								Program:   program,
								Home:      home,
							}
							if bridge, ok := c.st.seedOf(wantBridge); ok && bridge.OK && bridge.Session != "" && slices.Contains(o.Seeds, bridge.Session) {
								forkOf = bridge.Session
								seeded = true
							} else {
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
					Kind:     warmFork,
					ID:       forkOf,
				}
				continue
			}

			digest, hasShared := c.sharedPromptDigest(in, in.node(), fetchTemplateTarget(in, u, claim), c.fetchModelClass(in, u, claim))
			if !hasShared || digest == "" {
				continue
			}
			if runDirPath != "" && fork != nil && !d.Writable && retryCand == "" && u.firstChild(claim) && len(o.Seeds) > 0 {
				want := HeadlessSeedData{Shared: digest, Harness: target, Model: d.Model, Effort: d.Effort, Workspace: c.workspace(), Program: program, Home: home}
				if seed, _ := c.st.seedOf(want); seed.OK && seed.Session != "" && slices.Contains(o.Seeds, seed.Session) {
					continue
				}
			}
			canSystemFile := !o.NoSystemFile && c.splitsPrompt(target) && runDirPath != ""
			if o.NoUserTurn && !canSystemFile {
				continue
			}
			if out == nil {
				out = make(map[string]warmKey, len(claims))
			}
			out[claim] = warmKey{
				Harness:  normalizeHarness(target),
				Model:    d.Model,
				Effort:   d.Effort,
				Writable: d.Writable,
				Kind:     warmShared,
				ID:       digest,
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
func (c *cycle) singleShotPrompt(name, claim string, who harness.Caller, omitShared, forked bool) (string, error) {
	head := toolWorkdirAdvice(c.workspace())
	if c.st.started.PagedPrompts {
		page, err := c.fetchPage(name, claim, who, PromptPageRequest{Envelope: wholePromptEnvelope}, nil)
		return head + page.Delivered, err
	}
	f, err := c.fetchPrompt(name, claim, who, true, omitShared, forked)
	return head + f.Prompt, err
}

// splitsPrompt reports whether the launch of a child of harness target
// takes a prompt's #shared part apart from the prompt: the adapter's own
// launch where its profile says so, a launch of the user's where it names
// the placeholder. A paged run delivers every prompt whole, in pages.
func (c *cycle) splitsPrompt(target string) bool {
	if c.st.started.PagedPrompts {
		return false
	}
	if cmd := c.headless().customCmd(target); cmd != nil {
		for _, word := range cmd {
			if strings.Contains(word, systemPlaceholder) {
				return true
			}
		}
		return false
	}
	return harness.HeadlessProfileFor(target).SystemFile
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
	if !o.SingleShot {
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
	proves := harness.HeadlessProfileFor(target).SubscriptionLogin
	login, _ := hl.HeadlessLogin()
	defaultLaunch := hl.HeadlessArgv(harness.HeadlessSpawn{})
	if proves == nil || len(login) == 0 || len(defaultLaunch) == 0 || login[0] != defaultLaunch[0] {
		return "", fmt.Errorf("%s, and %s's login check does not prove which kind of login its children run on", asked, target)
	}
	launch := hl.HeadlessArgv(cfg.applySpawn(target, harness.HeadlessSpawn{}))
	prog := launch[0]
	if b := cfg.bin(target); b != "" {
		prog = b
	}
	bin := executableOn(envValue(env, "PATH"), prog)
	if bin == "" {
		if filepath.IsAbs(prog) {
			return "", fmt.Errorf("%s, and %s is not an executable file, so its login cannot be checked", asked, prog)
		}
		return "", fmt.Errorf("%s, and %s is not on the child's PATH, so its login cannot be checked", asked, prog)
	}
	login, _ = harness.HeadlessLoginArgv(hl, bin)
	if out, code := loginCheck(login, env, dir); !proves(out, code) {
		return "", fmt.Errorf("%s, and %s (run as the child would run it, in %s) does not report a subscription login (exit %d): log in to %s with your subscription, or start a run with --subscription-only=false", asked, bin, dir, code, target)
	}
	return bin, nil
}

// loginCheck runs a login check (a var: a test seam).
var loginCheck = runCheckCombinedIn

// versionCheck runs `<bin> --version` capturing stdout (a var: a test seam).
var versionCheck = runCheckIn

// versionLaunch enforces HeadlessProfile.CheckVersion at spawn time before
// login checks or process start, returning the resolved executable path whose
// version passed so argv[0] is pinned to that binary. Custom --headless-cmd
// launches take no harness --version check; in-memory HeadlessProcess test
// doubles with no binary on PATH skip only when --subscription-only is false.
func versionLaunch(cfg *HeadlessConfig, target string, hl harness.Headless, env []string, dir string, customProc bool) (string, error) {
	if cfg.customCmd(target) != nil {
		return "", nil
	}
	checkVer := harness.HeadlessProfileFor(target).CheckVersion
	if checkVer == nil {
		return "", nil
	}
	launch := hl.HeadlessArgv(cfg.applySpawn(target, harness.HeadlessSpawn{}))
	if len(launch) == 0 {
		return "", nil
	}
	prog := launch[0]
	if b := cfg.bin(target); b != "" {
		prog = b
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
	if err := checkVer(out, code); err != nil {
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
		if home := hl.HeadlessHome(); home != "" {
			env = append(harness.ScrubbedEnv(env, []string{home}), home+"="+cfg.Homes[target])
		}
	}
	if cfg != nil && cfg.HandleEnv != "" && handle != "" {
		env = append(env, cfg.HandleEnv+"="+handle)
	}
	return env
}

// headlessArgv is the launch of a child of harness target: the run's
// configured template for it, its placeholders replaced, else the adapter's
// default. Optional placeholders ({model}, {effort}, {session}, {system}) that
// expand to empty drop their token (and a preceding standalone flag token, or
// a combined --flag={placeholder} token).
func headlessArgv(cfg *HeadlessConfig, target string, hl harness.Headless, s harness.HeadlessSpawn, run RunID, unit string) ([]string, error) {
	tmpl := []string(nil)
	if cfg != nil {
		tmpl = cfg.Cmd[target]
	}
	if len(tmpl) == 0 {
		argv := hl.HeadlessArgv(s)
		if s.Bin != "" && len(argv) > 0 {
			argv[0] = s.Bin
		}
		return argv, nil
	}
	var emptyOptional []string
	for _, kv := range [][2]string{
		{"{model}", s.Model},
		{"{effort}", s.Effort},
		{"{session}", s.Session},
		{systemPlaceholder, s.SystemFile},
	} {
		if kv[1] == "" {
			emptyOptional = append(emptyOptional, kv[0])
		}
	}
	r := strings.NewReplacer("{workspace}", s.Workspace, "{state}", s.StateDir, "{run}", string(run), "{unit}", unit,
		"{model}", s.Model, "{effort}", s.Effort, "{session}", s.Session, "{wf}", s.WF, systemPlaceholder, s.SystemFile)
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
	return out, nil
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
