package wf

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// headlessInert: this cycle must neither read nor signal headless child
// processes: a dry cycle or a replay, whose recorded pids are another
// run's. A fork drops the source's records at its rewound record and
// watches only the children it spawns itself.
func (c *cycle) headlessInert() bool { return c.dry || c.e.recordedReplay }

// headlessOf is u's headless child started for its latest offer, nil when
// none was started for it.
func headlessOf(u *unit) *HeadlessStartedData {
	if u == nil || u.Headless == nil || len(u.Offered) == 0 || u.Headless.Claim != u.Offered[len(u.Offered)-1] {
		return nil
	}
	return u.Headless
}

// headlessLive reports whether u's headless child for its latest offer may
// still be running: running, or unknown (a stale supervisor heartbeat with
// no exit), which is left to the unit's lease rather than taken for dead.
// A handed unit has no lease before its claim, so for it the first-fetch
// bound decides: past it with no fetch, an unknown launch is dead (its
// supervisor was killed, the host went down) and its unit is offered again.
func (c *cycle) headlessLive(u *unit) bool {
	if c.headlessInert() {
		return false
	}
	hs := headlessOf(u)
	if hs == nil {
		return false
	}
	switch c.e.headlessProcess().State(*hs) {
	case HeadlessExited:
		return false
	case HeadlessUnknown, HeadlessPending:
		return !c.pastFetchBound(u)
	}
	return true
}

// pastFetchBound: u is handed, its headless child started, and the
// first-fetch bound since that start has passed with no prompt fetch.
func (c *cycle) pastFetchBound(u *unit) bool {
	return u.State == UnitHanded && !u.HeadlessAt.IsZero() && !c.now().Before(u.HeadlessAt.Add(headlessFetchBound))
}

// errTailText is the last lines of a child's stderr as one quoted line, ""
// when it holds none.
func errTailText(path string) string {
	lines := errLogExcerpt(path)
	if len(lines) == 0 {
		return ""
	}
	return "; its stderr ends: " + strings.Join(lines, " | ")
}

// loseGoneHeadless raises the recovery offer of each claimed unit whose
// headless child's process is gone with no done or failed: at once, since
// a headless child's exit is its end (no transcript needs to settle). A
// headless child cannot be resumed by its coordinator, so the offer names
// only restart and give-up. A unit whose child exited before claiming it is
// left to the never-started re-offer, which quotes the same stderr.
func (c *cycle) loseGoneHeadless() error {
	if c.headlessInert() {
		return nil
	}
	for _, id := range slices.Clone(c.st.order) {
		in := c.st.insts[id]
		if in == nil || c.st.ended || !c.untilUnitAllows(in) {
			continue
		}
		u := in.Unit
		hs := headlessOf(u)
		if !in.Settled && hs != nil && c.pastFetchBound(u) {
			// Running and never fetched within the bound: a hung launch.
			// Stopped, its unit is re-offered (unstartedCause) quoting its
			// stderr.
			c.killHeadless(u)
			continue
		}
		if hs == nil || !u.State.claimed() || u.Claim == nil || u.Recovery != nil || u.waveClaim() {
			continue
		}
		p := c.e.headlessProcess()
		state := pollRetiredHeadlessState(p, *hs)
		if state != HeadlessExited {
			continue // running, draining, or unknown: the lease decides, not a guess
		}
		cause := fmt.Sprintf("the headless %s child of %s (pid %d) exited with no done or failed%s", hs.Harness, u.Name, hs.Pid, errTailText(hs.ErrLog))
		if hs.Pid == 0 {
			// A single-shot spawn's launch record with no process: the
			// spawn ended after the claim and before it recorded a child.
			cause = fmt.Sprintf("the spawn of the headless %s child of %s claimed the unit and recorded no started process%s", hs.Harness, u.Name, errTailText(hs.ErrLog))
		}
		if in.Settled {
			if err := c.withdrawSettledUnit(in, cause); err != nil {
				return err
			}
			continue
		}
		if err := c.offerEnded(in, cause); err != nil {
			return err
		}
	}
	return nil
}

// headlessFetchBound is how long a headless child may run without fetching
// its prompt before the engine stops it as hung.
const headlessFetchBound = 120 * time.Second

// killHeadless asks for u's headless child to be stopped: its attempt is
// over (lost, given up, or the run ended). Its supervisor does the
// stopping, of the child or of tool processes it left behind; this verb may
// not see the child's pids.
func (c *cycle) killHeadless(u *unit) {
	if c.headlessInert() {
		return
	}
	if hs := headlessOf(u); hs != nil {
		_ = c.e.headlessProcess().Stop(*hs)
	}
}

// pollRetiredHeadlessState queries hs's supervisor state and sends Stop when a
// single-shot launch is in HeadlessPending (no supervisor claimed it) or
// HeadlessDraining (child CLI exited, lingering process-group members remain).
func pollRetiredHeadlessState(p HeadlessProcess, hs HeadlessStartedData) HeadlessState {
	state := p.State(hs)
	if state == HeadlessPending || state == HeadlessDraining {
		_ = p.Stop(hs)
		state = p.State(hs)
	}
	return state
}

// retireRunningHeadless stops and withdraws every early-settled headless unit
// still claimed when the run ends: killAllHeadless is about to stop its
// process, so it can no longer submit a late vote or failure.
func (c *cycle) retireRunningHeadless() error {
	for _, id := range slices.Clone(c.st.order) {
		in := c.st.insts[id]
		if in == nil || !in.Settled || !c.untilUnitAllows(in) {
			continue
		}
		u := in.Unit
		if u == nil || !u.State.claimed() || headlessOf(u) == nil {
			continue
		}
		if err := c.withdrawSettledUnit(in, "run ended"); err != nil {
			return err
		}
	}
	return nil
}

// killAllHeadless stops every headless child still running: the run ended.
func (c *cycle) killAllHeadless() {
	if c.headlessInert() {
		return
	}
	for _, in := range c.st.insts {
		if in != nil {
			c.killHeadless(in.Unit)
		}
	}
	p := c.e.headlessProcess()
	for name, hs := range c.st.retiredHeadless {
		if c.st.isHeadlessFinal(name) {
			continue
		}
		if st := p.State(hs); st == HeadlessPending || st == HeadlessDraining {
			_ = p.Stop(hs)
		}
	}
}

// headlessExitDrainBound bounds how long a terminal caller waits for a retired
// headless child CLI to flush its closing stream events and exit.
const headlessExitDrainBound = 5 * time.Second

// canHarvestHeadlessState reports whether c's run state permits appending
// post-exit headless usage metadata (never on an ended run whose definition
// hash changed in a rebuilt binary).
func (c *cycle) canHarvestHeadlessState() bool {
	if c == nil || c.st == nil {
		return false
	}
	curHash := c.defHash
	if curHash == "" && c.st.def != nil {
		curHash = c.st.def.Hash()
	}
	if c.st.ended && curHash != "" && c.st.hash != "" && curHash != c.st.hash {
		return false
	}
	return true
}

// harvestableHeadlessInst returns name's owning instance when until-unit rules
// allow attaching post-exit headless metadata to it.
func (c *cycle) harvestableHeadlessInst(name string) (*instance, bool) {
	ref, ok := c.st.names[name]
	if !ok {
		return nil, false
	}
	in := c.st.insts[ref.Instance]
	if in == nil || !c.untilUnitAllows(in) {
		return nil, false
	}
	return in, true
}

// harvestHeadlessUsage attaches stream usage read from the public stdout stream
// of each retired headless unit whose child process has reached HeadlessExited
// and has not yet been finalized.
func (c *cycle) harvestHeadlessUsage() error {
	if c.headlessInert() || !c.canHarvestHeadlessState() || len(c.st.retiredHeadless) == 0 {
		return nil
	}
	p := c.e.headlessProcess()
	var harvestErr error
	c.st.eachUnfinalizedHeadless(func(name string, hs HeadlessStartedData) bool {
		in, ok := c.harvestableHeadlessInst(name)
		if !ok || pollRetiredHeadlessState(p, hs) != HeadlessExited {
			return true
		}
		r := readHeadlessStream(hs.Harness, hs.Out)
		if r.Usage.IsZero() && r.Tokens <= 0 && r.Session == "" && !headlessStreamPresent(hs) {
			return true
		}
		end, inEnded := c.st.endedUnits[name]
		endedState := end.State
		if !inEnded {
			endedState = "retired"
		}
		d := lateAttach(name, endedState, unitClaim{})
		if inEnded && end.Claim.Agent == "" && r.Session != "" {
			d.Agent = r.Session
			d.Resolved = true
		}
		snap := c.buildFinalHeadlessSnapshot(name, hs, r)
		if inEnded && c.st.unitTokens[name] == 0 && snap.HasUsage && snap.Usage.TotalTokens > 0 {
			d.Tokens = int(snap.Usage.TotalTokens)
		}
		d.UnitUsage = &snap
		if err := c.emit(in, JournalMetadataAttached, 0, d); err != nil {
			harvestErr = err
			return false
		}
		return true
	})
	return harvestErr
}

// DrainEndedHeadless waits up to maxWait outside the run lock for any
// unfinalized retired headless child processes of run to reach HeadlessExited,
// then runs one locked harvestHeadlessUsage pass to commit final stream usage.
func (e *Engine) DrainEndedHeadless(run RunID, maxWait time.Duration) {
	e.drainHeadlessUnits(run, nil, maxWait, true)
}

// drainHeadlessUnits waits up to maxWait outside the run lock for unfinalized
// retired headless child processes (restricted to filter when filter != nil) to
// reach HeadlessExited, then runs one locked harvestHeadlessUsage pass. When
// forceStopOnTimeout is false (draining an upstream ForkFrom unit during a live
// run), normal running children are never killed on timeout.
func (e *Engine) drainHeadlessUnits(run RunID, filter map[string]bool, maxWait time.Duration, forceStopOnTimeout bool) {
	if e == nil || e.recordedReplay {
		return
	}
	from := time.Now()
	var pending []HeadlessStartedData
	readyToHarvest := false
	err := e.withReadOnly(run, func(c *cycle) error {
		if !c.canHarvestHeadlessState() {
			return nil
		}
		p := c.e.headlessProcess()
		c.st.eachUnfinalizedHeadless(func(name string, hs HeadlessStartedData) bool {
			if filter != nil && !filter[name] {
				return true
			}
			if _, ok := c.harvestableHeadlessInst(name); !ok {
				return true
			}
			if p.State(hs) != HeadlessExited {
				pending = append(pending, hs)
			} else {
				readyToHarvest = true
			}
			return true
		})
		return nil
	})
	if err != nil || (len(pending) == 0 && !readyToHarvest) {
		return
	}
	by := from
	if maxWait > 0 {
		by = from.Add(maxWait)
	}
	if ld := lockDeadline(e.j); !ld.IsZero() && ld.Before(by) {
		by = ld
	}
	pollDeadline := drainPollDeadline(from, by)
	p := e.headlessProcess()
	stopped := make([]bool, len(pending))
	stepPending := func(forceStop bool) bool {
		allExited := true
		for i, hs := range pending {
			st := p.State(hs)
			if !stopped[i] && (st == HeadlessPending || st == HeadlessDraining || (forceStop && st != HeadlessExited)) {
				_ = p.Stop(hs)
				stopped[i] = true
				st = p.State(hs)
			}
			if st == HeadlessExited {
				readyToHarvest = true
			} else {
				allExited = false
			}
		}
		return allExited
	}
	canPoll := maxWait > 0 && time.Now().Before(pollDeadline)
	if len(pending) > 0 && !stepPending(!canPoll && forceStopOnTimeout) && canPoll {
		allExited := false
		for {
			rem := time.Until(pollDeadline)
			if rem <= 0 {
				break
			}
			time.Sleep(min(50*time.Millisecond, rem))
			if stepPending(false) {
				allExited = true
				break
			}
		}
		if !allExited && forceStopOnTimeout {
			stepPending(true)
		}
	}
	if !readyToHarvest {
		return
	}
	_ = e.withRunBy(run, by, func(c *cycle) error {
		return c.harvestHeadlessUsage()
	})
}

func drainPollDeadline(from, by time.Time) time.Time {
	window := by.Sub(from)
	if window <= 0 {
		return by
	}
	reserve := min(max(window/8, min(25*time.Millisecond, window/4)), 100*time.Millisecond)
	return by.Add(-reserve)
}
