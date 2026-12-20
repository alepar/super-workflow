package wf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// The drive verb is a coordinator that is a program: it runs the loop a
// coordinating agent runs (next, spawn, recover, next again) for a run
// whose every agent unit is a headless child (run --headless), and stops
// where a coordinator's judgment or a person is needed. It holds no state
// of the run: the journal and each child's supervisor do, so a driver that
// was interrupted is started again with the same command.

// exitPaused: drive stopped at something only a person, or a coordinator
// with judgment, answers. The run is intact: answer it, then drive again.
const exitPaused = 10

// DefaultDrivePoll is how often drive asks the run for what is next.
const DefaultDrivePoll = 2 * time.Second

// DefaultDriveStagger is the maximum time drive holds sibling children behind
// the first cold child of a shared cacheable prefix or direct fork while
// waiting for its first streamed response event (or exit); 0 disables the hold.
const DefaultDriveStagger = 5 * time.Second

// driveWarmPoll is how often the warm-up hold polls the warm-up child's
// process state and stdout stream.
const driveWarmPoll = 50 * time.Millisecond

// driveSharedWarm is how long after a prefix is warmed drive takes it to be
// cached still, and starts its siblings without holding.
const driveSharedWarm = 4 * time.Minute

// DriveLockRetries is how many steps in a row may find the run's lock held
// by another verb before a drive gives up with that error. Each of them
// already waited the journal's own bounded time for the lock.
const DriveLockRetries = 5

// driveChoice is what drive does with a recovery offer: the choice it
// answers with, or why it pauses instead. It restarts on one thing only:
// the offer is of a headless child the engine started (Headless), and the
// engine parsed from that child's own event stream the final event by
// which its CLI says the turn ended normally. That child stopped by its
// own choice without reporting, and no usage limit refused it. Nothing
// else is evidence of that: a failed turn may be a limit the CLI did not
// name, and a stream that is missing, empty, cut short or unreadable says
// nothing at all. Those, and every other offer (a native child, a failure
// with no route, a spent retry budget), are left to a person. The engine
// bounds the restarts: a unit lost too often fails, and that failure's
// offer is one of those.
func driveChoice(v RecoveryView) (choice, pause string) {
	if v.Headless == "" {
		return "", "its recovery is a judgment on the failure's cause"
	}
	switch harness.HeadlessEnd(v.Ended) {
	case harness.HeadlessEndTurn:
		return RecoveryRestart, ""
	case harness.HeadlessEndLimit:
		pause = "its harness's usage limit refused the turn"
		if !v.LimitResets.IsZero() {
			pause += "; the limit resets at " + v.LimitResets.Format(time.RFC3339)
		}
		return "", pause
	case harness.HeadlessEndError:
		return "", "its CLI reported a failed turn, which may be a usage limit it did not name"
	case harness.HeadlessEndNone:
		return "", "its event stream holds no end of the turn, so nothing says why it stopped"
	}
	return "", "its event stream ended in a way this engine does not know"
}

// DriveState is where a drive stands after a step.
type DriveState int

const (
	// DriveGoing: nothing ends the drive; step again after a pause.
	DriveGoing DriveState = iota
	// DriveSucceeded and DriveEnded: the run ended, in success or not.
	DriveSucceeded
	DriveEnded
	// DrivePaused: something only a person, or a coordinator with
	// judgment, answers. The run is intact.
	DrivePaused
)

// DrivePause is the structured report emitted when RunDriver pauses on an
// instruction that needs a person or coordinator judgment.
type DrivePause struct {
	Subject  string        `json:"subject"`
	Reason   string        `json:"reason"`
	Kind     string        `json:"kind"`
	Unit     string        `json:"unit,omitempty"`
	State    string        `json:"state,omitempty"`
	Prompt   string        `json:"prompt,omitempty"`
	Recovery *RecoveryView `json:"recovery,omitempty"`
}

// DriveEndedReport is the structured report emitted when RunDriver reaches
// a terminal state with JSON enabled.
type DriveEndedReport struct {
	Ended    bool    `json:"ended"`
	Outcome  Outcome `json:"outcome"`
	Terminal string  `json:"terminal"`
}

// RunDriver is a coordinator that is a program: each Step asks the run what
// is next and acts on it. It holds no state of the run, only what it last
// printed and the spawns a held lock made it put off.
//
// Owns: starting each ready unit's child, restarting an ended child on
// typed evidence (driveChoice), giving delegated gate answers.
// Does not: answer a gate nobody delegated, judge a failure, or wait
// between steps (its caller does).
type RunDriver struct {
	Run         RunID
	Coordinator Coordinator
	Environ     []string  // the children's environment
	SingleShot  bool      // start children with their whole prompt
	Out         io.Writer // progress and pauses, for people
	// JSON emits structured JSON reports (DrivePause / DriveEndedReport) to
	// Out and suppresses human-readable progress lines.
	JSON bool
	// Paused holds the structured pause reports collected during the latest Step.
	Paused []DrivePause
	// Ctx, when non-nil, bounds any warm-up hold in Step so cancellation
	// wakes a hold immediately without waiting out Stagger.
	Ctx context.Context
	// Stagger is the maximum time Step holds sibling children behind the
	// first cold child of a shared cacheable prefix or direct fork while
	// waiting for its first streamed response event or exit; 0 starts them
	// together. Sleep does the waiting: nil is time.Sleep.
	Stagger time.Duration
	Sleep   func(time.Duration)
	// ForkMin is how many units of one hand-out must share a prompt part
	// for a seed session to be started for them first (Engine.SeedShared);
	// 0 starts none.
	ForkMin int
	// NoUserTurn leaves a child without a fork to fetch its prompt via wf
	// prompt instead of receiving it on stdin.
	NoUserTurn bool

	seeds []string // the seed sessions this driver started

	warm map[warmKey]warmEntry // warm-up state by cacheable prefix / fork group

	shown   string        // the status view last printed
	locked  int           // steps in a row that found the run locked
	pending []Instruction // units handed to this driver whose spawn found the run locked
}

// Step is one round. A held run lock, on the hand-out or on any action,
// changes nothing and is tried again by the next Step: a spawn with the
// claim it was handed (the unit is not offered twice), an answer by asking
// the run again. After DriveLockRetries such steps in a row the lock's
// error is returned. Any other error is the engine's.
func (d *RunDriver) Step(e *Engine) (DriveState, error) {
	if d.Ctx != nil {
		if err := d.Ctx.Err(); err != nil {
			return DriveGoing, err
		}
	}
	out := d.Out
	co := d.Coordinator
	co.Program = true
	d.Paused = nil
	locked := false
	paused := false
	pause := func(in Instruction, why string) {
		paused = true
		p := DrivePause{
			Subject:  instructionSubject(in),
			Reason:   why,
			Kind:     string(in.Kind),
			Unit:     in.Name,
			State:    in.State,
			Prompt:   in.Prompt,
			Recovery: in.Recovery,
		}
		if p.Unit == "" && in.Recovery != nil {
			p.Unit = in.Recovery.Unit
		}
		d.Paused = append(d.Paused, p)
		if d.JSON {
			_ = json.NewEncoder(out).Encode(p)
			return
		}
		fmt.Fprintf(out, "paused at %s: %s. Answer it, then run this command again.\n%s\n", p.Subject, why, in.Prompt)
	}
	// act runs one action; false means the run was locked and nothing was
	// done, or the action was refused (and the pause is printed).
	act := func(in Instruction, refused string, f func() error) bool {
		err := f()
		switch {
		case err == nil:
			return true
		case errors.Is(err, ErrRunLocked):
			locked = true
		default:
			pause(in, refused+": "+err.Error())
		}
		return false
	}
	proc := e.headlessProcess()
	spawnOpts := func() SpawnOptions {
		return SpawnOptions{
			SingleShot: d.SingleShot,
			Seeds:      d.seeds,
			NoUserTurn: d.NoUserTurn,
		}
	}
	warmKeysFor := func(list []Instruction) map[string]warmKey {
		if d.Stagger <= 0 {
			return nil
		}
		var claims []string
		for _, in := range list {
			if in.Kind == InstructionAgent && in.Spawn != "" {
				claims = append(claims, in.Claim)
			}
		}
		if len(claims) == 0 || (len(claims) == 1 && len(d.warm) == 0) {
			return nil
		}
		return e.previewWarmKeys(d.Run, claims, co, d.Environ, spawnOpts())
	}
	spawn := func(in Instruction, remaining []Instruction, keys map[string]warmKey) {
		var res SpawnResult
		ok := act(in, "its child could not be started", func() (err error) {
			res, err = e.SpawnWith(d.Run, in.Claim, co, d.Environ, spawnOpts())
			return err
		})
		switch {
		case ok:
			if !d.JSON {
				if res.ResumeOf != "" {
					fmt.Fprintf(out, "resumed %s on %s: pid %d session %s\n", res.Unit, res.Harness, res.Pid, res.ResumeOf)
				} else {
					fmt.Fprintf(out, "started %s on %s: pid %d\n", res.Unit, res.Harness, res.Pid)
				}
			}
			d.warmUp(proc, res, hasWarmSibling(remaining, keys, res))
		case locked:
			d.pending = append(d.pending, in) // handed to this driver: not offered again
		}
	}
	waiting := d.pending
	d.pending = nil
	if len(waiting) > 0 {
		waitKeys := warmKeysFor(waiting)
		for i, in := range waiting {
			if d.Ctx != nil && d.Ctx.Err() != nil {
				d.pending = append(d.pending, waiting[i:]...)
				return DriveGoing, d.Ctx.Err()
			}
			if key, ok := waitKeys[in.Claim]; ok {
				if !d.awaitWarm(proc, key) {
					d.pending = append(d.pending, waiting[i:]...)
					return DriveGoing, d.Ctx.Err()
				}
			}
			spawn(in, waiting[i+1:], waitKeys)
		}
	}
	if d.Ctx != nil {
		if err := d.Ctx.Err(); err != nil {
			return DriveGoing, err
		}
	}
	ins, err := e.HandOutAs(d.Run, NextAuto, co)
	switch {
	case errors.Is(err, ErrRunLocked):
		locked, ins = true, nil
	case err != nil:
		return DriveGoing, err
	}
	var claims []string
	for _, in := range ins {
		if in.Kind == InstructionAgent && in.Spawn != "" {
			claims = append(claims, in.Claim)
		}
	}
	if d.SingleShot && d.ForkMin > 0 {
		// A seed that cannot be started or recorded costs its units nothing:
		// each still gets its whole prompt.
		seeds, err := e.SeedShared(d.Run, claims, d.ForkMin, co, d.Environ)
		d.seeds = append(d.seeds, seeds...)
		switch {
		case errors.Is(err, ErrRunLocked):
			locked = true
		case err != nil:
			return DriveGoing, err
		case len(seeds) > 0:
			if !d.JSON {
				fmt.Fprintf(out, "seeded %d bridge session(s)\n", len(seeds))
			}
		}
	}
	insKeys := warmKeysFor(ins)
	savePending := func(rest []Instruction) {
		for _, rem := range rest {
			if rem.Kind == InstructionAgent && rem.Spawn != "" {
				d.pending = append(d.pending, rem)
			}
		}
	}
	for i, in := range ins {
		if d.Ctx != nil && d.Ctx.Err() != nil {
			savePending(ins[i:])
			return DriveGoing, d.Ctx.Err()
		}
		switch in.Kind {
		case InstructionAgent:
			if in.Spawn == "" {
				pause(in, "the unit is a subagent of the coordinator's own harness, which a driver does not have; start the run with --headless <harness>")
				continue
			}
			if key, ok := insKeys[in.Claim]; ok {
				if !d.awaitWarm(proc, key) {
					savePending(ins[i:])
					return DriveGoing, d.Ctx.Err()
				}
			}
			spawn(in, ins[i+1:], insKeys)
		case InstructionRecovery:
			v := *in.Recovery
			choice, why := driveChoice(v)
			if choice == "" {
				pause(in, why)
				continue
			}
			if act(in, "its recovery was refused", func() error { return e.Recover(d.Run, v.Unit, choice) }) {
				if !d.JSON {
					fmt.Fprintf(out, "%s %s: %s\n", choice, v.Unit, v.Cause)
				}
			}
		case InstructionHumanGate:
			if !in.Delegated {
				pause(in, "a person answers this gate")
				continue
			}
			answer := GateAnswer{Gate: in.State, Child: in.Child, Visit: in.Visit, Value: in.DelegatedAnswer}
			if act(in, "its delegated answer was refused", func() error { return e.AnswerVisit(d.Run, answer) }) {
				if !d.JSON {
					fmt.Fprintf(out, "answered %s: %s (delegated)\n", in.State, in.DelegatedAnswer)
				}
			}
		case InstructionWait:
			// A timer or a backoff: a later step finds it due.
		case InstructionEnded:
			e.DrainEndedHeadless(d.Run, headlessExitDrainBound)
			rep, uerr := e.Usage(d.Run)
			if d.JSON {
				_ = json.NewEncoder(out).Encode(DriveEndedReport{Ended: true, Outcome: in.Outcome, Terminal: in.Terminal})
			} else {
				d.status(e)
				fmt.Fprintf(out, "ended: %s at %s\n", in.Outcome, in.Terminal)
				if uerr == nil && (rep.Total.UnitCount > 0 || rep.CoordinatorPartial) {
					fmt.Fprintf(out, "Usage by label:\n%s", RenderUsage(rep))
				}
			}
			if in.Outcome == Success {
				return DriveSucceeded, nil
			}
			return DriveEnded, nil
		default:
			// Stopped, waiting on a hold, a manual verification: a person's.
			if in.Breakpoint != nil {
				pause(in, in.Breakpoint.summary())
			} else {
				pause(in, "it needs a person")
			}
		}
	}
	if !d.JSON {
		d.status(e)
	}
	switch {
	case paused:
		return DrivePaused, nil
	case !locked:
		d.locked = 0
	default:
		if d.locked++; d.locked > DriveLockRetries {
			return DriveGoing, fmt.Errorf("%w: %d steps in a row found it held", ErrRunLocked, d.locked)
		}
	}
	return DriveGoing, nil
}

type warmKind uint8

const (
	warmNone warmKind = iota
	warmFork          // direct ForkFrom upstream session without a completed bridge
)

type warmKey struct {
	Harness  string
	Model    string
	Effort   string
	Writable bool
	ToolSig  string
	Kind     warmKind
	ID       string // "sha256:..." digest or ForkOf parent session ID
}

type warmEntry struct {
	harness  string
	stream   string
	mcpCheck bool
	proc     HeadlessStartedData
	at       time.Time
	ready    bool
}

func warmKeyOf(res SpawnResult) (warmKey, bool) {
	if res.Seed != "" {
		return warmKey{}, false
	}
	var kind warmKind
	var id string
	switch {
	case res.ForkOf != "":
		kind, id = warmFork, res.ForkOf
	default:
		return warmKey{}, false
	}
	return warmKey{
		Harness:  normalizeHarness(res.Harness),
		Model:    res.Model,
		Effort:   res.Effort,
		Writable: res.Writable,
		ToolSig:  res.ToolSig,
		Kind:     kind,
		ID:       id,
	}, true
}

func hasWarmSibling(remaining []Instruction, keys map[string]warmKey, res SpawnResult) bool {
	if len(remaining) == 0 || len(keys) == 0 {
		return false
	}
	want, ok := warmKeyOf(res)
	if !ok {
		return false
	}
	for _, in := range remaining {
		if in.Kind != InstructionAgent || in.Spawn == "" {
			continue
		}
		if k, has := keys[in.Claim]; has && k == want {
			return true
		}
	}
	return false
}

// awaitWarm waits for an already-started unready warm child of key (from an
// earlier cancelled Step or earlier singleton Step) before starting another
// sibling of key. It returns false only when d.Ctx is cancelled while waiting.
func (d *RunDriver) awaitWarm(p HeadlessProcess, key warmKey) bool {
	if d.Ctx != nil && d.Ctx.Err() != nil {
		return false
	}
	if d.Stagger <= 0 {
		return true
	}
	prev, hasPrev := d.warm[key]
	if !hasPrev || prev.ready || time.Since(prev.at) >= driveSharedWarm {
		return true
	}
	responded, exited, ok := d.pollWarmEntry(p, prev)
	if !ok {
		return false
	}
	if exited && !responded {
		// The prior warm-up child exited without emitting a response event,
		// so it wrote nothing to cache; let the next sibling warm the group.
		delete(d.warm, key)
		return true
	}
	prev.ready = true
	prev.at = time.Now()
	d.warm[key] = prev
	return true
}

func (d *RunDriver) pollWarmEntry(p HeadlessProcess, entry warmEntry) (responded, exited, ok bool) {
	start := time.Now()
	var waited time.Duration
	for {
		if d.Ctx != nil && d.Ctx.Err() != nil {
			return false, false, false
		}
		if entry.mcpCheck && entry.stream != "" {
			if readLaunchInitEval(entry.harness, entry.stream, entry.proc.Status).hasFault() {
				return false, true, true
			}
		}
		if entry.stream != "" {
			if hl := harness.HeadlessFor(normalizeHarness(entry.harness)); hl != nil && hl.ReadTail(entry.stream).HasResponse() {
				return true, false, true
			}
		}
		if p != nil && entry.proc.Status != "" {
			if st := p.State(entry.proc); st == HeadlessExited || st == HeadlessDraining {
				return false, true, true
			}
		}
		elapsed := waited
		if d.Sleep == nil {
			if wall := time.Since(start); wall > elapsed {
				elapsed = wall
			}
		}
		rem := d.Stagger - elapsed
		if rem <= 0 {
			return false, false, true
		}
		step := min(driveWarmPoll, rem)
		if !d.sleepStep(step) {
			return false, false, false
		}
		waited += step
	}
}

// warmUp holds sibling launches behind the first cold child of a shared
// cacheable prefix or direct fork until that child emits its first streamed
// response event or exits, bounded by d.Stagger. A prefix warmed within
// driveSharedWarm is taken to be cached still.
func (d *RunDriver) warmUp(p HeadlessProcess, res SpawnResult, hasSibling bool) {
	if d.Stagger <= 0 {
		return
	}
	key, ok := warmKeyOf(res)
	if !ok {
		return
	}
	if prev, hasPrev := d.warm[key]; hasPrev && prev.ready && time.Since(prev.at) < driveSharedWarm {
		return
	}
	if d.warm == nil {
		d.warm = map[warmKey]warmEntry{}
	}
	if !d.awaitWarm(p, key) {
		return
	}
	if prev, hasPrev := d.warm[key]; hasPrev && prev.ready && time.Since(prev.at) < driveSharedWarm {
		return
	}
	cur := warmEntry{
		harness:  res.Harness,
		stream:   res.Stream,
		mcpCheck: res.MCPCheck,
		proc: HeadlessStartedData{
			Harness:    res.Harness,
			Pid:        res.Pid,
			Start:      res.Start,
			Status:     res.Status,
			Out:        res.Stream,
			SingleShot: res.SingleShot,
			MCPCheck:   res.MCPCheck,
		},
		at: time.Now(),
	}
	if !hasSibling {
		d.warm[key] = cur
		return
	}
	if _, _, ok := d.pollWarmEntry(p, cur); !ok {
		d.warm[key] = cur
		return
	}
	cur.ready = true
	cur.at = time.Now()
	d.warm[key] = cur
}

func (d *RunDriver) sleepStep(step time.Duration) bool {
	if d.Sleep != nil {
		d.Sleep(step)
		return d.Ctx == nil || d.Ctx.Err() == nil
	}
	if d.Ctx != nil {
		t := time.NewTimer(step)
		defer t.Stop()
		select {
		case <-t.C:
			return d.Ctx.Err() == nil
		case <-d.Ctx.Done():
			return false
		}
	}
	time.Sleep(step)
	return true
}

// driveRun is the drive verb: a RunDriver stepped every --poll until the
// drive is over, with a fresh engine (and its own lock budget) per step.
func (c *cli) driveRun(row Subcommand, stateDir string, run RunID, f *flags) int {
	if f.children < 0 || f.poll < 0 || f.stagger < 0 || f.forkMin < 0 {
		return c.failf(exitUsage, "%s: --children, --poll, --stagger and --fork-min must be 0 or more", row.Name)
	}
	d := &RunDriver{Run: run, Coordinator: envCoordinator(c.env), Environ: os.Environ(), SingleShot: headlessGroupVerified, Out: c.stdout, JSON: f.json, Stagger: f.stagger, ForkMin: f.forkMin, NoUserTurn: !f.driveSingleShot}
	if !f.seedFork {
		d.ForkMin = 0
	}
	d.Coordinator.Children = f.children
	d.Coordinator.Program = true
	d.Coordinator.OutBytes, d.Coordinator.OutLines = 0, 0 // a program's hand-out: no tool output limit
	poll := f.poll
	if poll == 0 {
		poll = DefaultDrivePoll
	}
	for {
		c.budgetFrom, c.lockBy = time.Time{}, time.Time{}
		x, err := c.engine(stateDir, EngineOptions{})
		if err != nil {
			return c.failf(exitInfra, "%s: %v", row.Name, err)
		}
		state, err := d.Step(x.(*Engine))
		switch {
		case err != nil:
			return c.fromError(row.Name, err)
		case state == DriveSucceeded:
			return exitOK
		case state == DriveEnded:
			return exitEnded
		case state == DrivePaused:
			return exitPaused
		case f.once:
			return exitOK
		}
		time.Sleep(poll)
	}
}

// instructionSubject names what an instruction is about, for a pause line.
func instructionSubject(in Instruction) string {
	switch {
	case in.Kind == InstructionRecovery && in.Recovery != nil:
		return "the recovery of " + in.Recovery.Unit
	case in.Name != "":
		return in.Name
	case in.State != "":
		return in.State
	}
	return string(in.Kind)
}

// status prints the drive's view of the run when it changed since the last
// one printed.
func (d *RunDriver) status(e *Engine) {
	rs, err := e.Status(d.Run)
	if err != nil {
		return
	}
	view := RenderDriveStatus(rs, func(u UnitStatus) harness.HeadlessReading {
		if hl := harness.HeadlessFor(normalizeHarness(u.Harness)); hl != nil {
			return hl.ReadTail(u.Stream)
		}
		return harness.HeadlessReading{}
	})
	if view == d.shown {
		return
	}
	d.shown = view
	fmt.Fprint(d.Out, view)
}

// RenderDriveStatus is the driver's status block: one line per unit that
// was handed out and has not settled, with where its child is by its own
// event stream (read), and a line of counts. It holds no clock reading, so
// it changes only when the run or a child's last step does. It is for
// people: programs read status --json.
func RenderDriveStatus(rs RunStatus, read func(UnitStatus) harness.HeadlessReading) string {
	var b strings.Builder
	for _, u := range rs.Units {
		switch u.State {
		case UnitHanded.String(), UnitStarted.String(), UnitRunning.String(), UnitStalled.String():
		default:
			continue
		}
		line := fmt.Sprintf("  %s  %s", u.Name, u.State)
		if u.Attempt > 1 {
			line += fmt.Sprintf("  attempt %d", u.Attempt)
		}
		if u.Harness != "" {
			line += "  on " + u.Harness
			if u.Pid != 0 {
				line += fmt.Sprintf(" (pid %d)", u.Pid)
			}
		}
		if u.Stream != "" {
			r := read(u)
			switch {
			case r.LastTool != "":
				line += "  tool: " + escapeControl(r.LastTool)
			case r.LastMessage != "":
				line += "  said: " + escapeControl(r.LastMessage)
			}
		}
		b.WriteString(line + "\n")
	}
	counts := map[string]int{}
	for _, u := range rs.Units {
		counts[u.State]++
	}
	b.WriteString("units:")
	sep := " "
	for _, s := range statusOrder {
		if n := counts[s.String()]; n > 0 {
			fmt.Fprintf(&b, "%s%d %s", sep, n, s)
			sep = ", "
		}
	}
	if sep == " " {
		b.WriteString(" none handed out yet")
	}
	b.WriteString("\n")
	return b.String()
}

// tailRun prints where unit's headless child is by its own event stream.
func (c *cli) tailRun(row Subcommand, stateDir string, run RunID, f *flags) int {
	return c.withEngine(row, stateDir, func(x Executor) int {
		rs, err := x.Status(run)
		if err != nil {
			return c.fromError(row.Name, err)
		}
		for _, u := range rs.Units {
			if u.Name != f.args[0] {
				continue
			}
			if u.Stream == "" {
				return c.failf(exitRejected, "%s: unit %s has no headless child that was started: there is no stream to read", row.Name, u.Name)
			}
			t := UnitTail{Unit: u.Name, State: u.State, Harness: u.Harness, Pid: u.Pid, Stream: u.Stream}
			if hl := harness.HeadlessFor(normalizeHarness(u.Harness)); hl != nil {
				r := hl.ReadTail(u.Stream)
				t.Ended, t.EndDetail, t.LimitResets, t.LastTool, t.LastMessage = string(r.End), r.Detail, r.ResetsAt, r.LastTool, r.LastMessage
				t.MCPFailed = hl.ReadInit(u.Stream).FailedMCP()
			}
			if f.json {
				return c.printJSON(t)
			}
			fmt.Fprint(c.stdout, RenderUnitTail(t))
			return exitOK
		}
		return c.failf(exitUnknown, "%s: run %s has no unit %s", row.Name, run, f.args[0])
	})
}

// UnitTail is tail's answer: a unit's headless child and what its own
// CLI's event stream says of it (harness.HeadlessReading).
type UnitTail struct {
	Unit        string                      `json:"unit"`
	State       string                      `json:"state"`
	Harness     string                      `json:"harness"`
	Pid         int                         `json:"pid,omitempty"`
	Stream      string                      `json:"stream"`
	MCPFailed   []harness.HeadlessMCPServer `json:"mcpFailed,omitempty"`
	LastTool    string                      `json:"lastTool,omitempty"`
	LastMessage string                      `json:"lastMessage,omitempty"`
	Ended       string                      `json:"ended,omitempty"`
	EndDetail   string                      `json:"endDetail,omitempty"`
	LimitResets time.Time                   `json:"limitResets,omitzero"`
}

// RenderUnitTail is tail's answer for people.
func RenderUnitTail(t UnitTail) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s on %s", t.Unit, t.State, t.Harness)
	if t.Pid != 0 {
		fmt.Fprintf(&b, " (pid %d)", t.Pid)
	}
	b.WriteString("\nstream: " + t.Stream + "\n")
	if len(t.MCPFailed) > 0 {
		b.WriteString("failed mcp servers: " + formatFailedMCP(t.MCPFailed) + "\n")
	}
	if t.LastTool != "" {
		b.WriteString("last tool call: " + escapeControl(t.LastTool) + "\n")
	}
	if t.LastMessage != "" {
		b.WriteString("last message: " + escapeControl(t.LastMessage) + "\n")
	}
	switch {
	case t.Ended == "" && t.LastTool == "" && t.LastMessage == "" && len(t.MCPFailed) == 0:
		b.WriteString("its stream holds nothing this reader knows yet\n")
	case t.Ended == "":
		b.WriteString("its CLI has reported no end of the turn\n")
	default:
		b.WriteString("its CLI reported the turn's end: " + t.Ended)
		if t.EndDetail != "" {
			b.WriteString(" (" + escapeControl(t.EndDetail) + ")")
		}
		if !t.LimitResets.IsZero() {
			b.WriteString("; the limit resets at " + t.LimitResets.Format(time.RFC3339))
		}
		b.WriteString("\n")
	}
	return b.String()
}
