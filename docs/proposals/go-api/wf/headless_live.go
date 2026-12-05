package wf

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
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
		if in == nil || in.Settled || c.st.ended || !c.untilUnitAllows(in) {
			continue
		}
		u := in.Unit
		hs := headlessOf(u)
		if hs != nil && c.pastFetchBound(u) {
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
		state := p.State(*hs)
		if state == HeadlessPending || state == HeadlessDraining {
			// A single-shot launch whose recovery would start another
			// child. Pending: its spawn ended after the claim with no
			// supervisor holding the launch; it is given up, so a
			// supervisor that was only slow starts no child later (if one
			// took it meanwhile, the stop reaches its child). Draining:
			// its child exited and left processes of its group running;
			// the stop has the supervisor end them, so the wait for the
			// launch's exit makes progress.
			_ = p.Stop(*hs)
			state = p.State(*hs)
		}
		if state != HeadlessExited {
			continue // running, draining, or unknown: the lease decides, not a guess
		}
		cause := fmt.Sprintf("the headless %s child of %s (pid %d) exited with no done or failed%s", hs.Harness, u.Name, hs.Pid, errTailText(hs.ErrLog))
		if hs.Pid == 0 {
			// A single-shot spawn's launch record with no process: the
			// spawn ended after the claim and before it recorded a child.
			cause = fmt.Sprintf("the spawn of the headless %s child of %s claimed the unit and recorded no started process%s", hs.Harness, u.Name, errTailText(hs.ErrLog))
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

// killAllHeadless stops every headless child still running: the run ended.
func (c *cycle) killAllHeadless() {
	for _, in := range c.st.insts {
		if in != nil {
			c.killHeadless(in.Unit)
		}
	}
}

// harvestHeadlessUsage attaches token usage read from the public stdout stream
// of each ended headless unit whose child process has exited, when no usage
// has been recorded for that unit yet.
func (c *cycle) harvestHeadlessUsage() error {
	if c.headlessInert() || len(c.st.endedUnits) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.st.endedUnits))
	for name := range c.st.endedUnits {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if c.st.unitTokens[name] != 0 {
			continue
		}
		end := c.st.endedUnits[name]
		hs := end.Headless
		if hs == nil || hs.Out == "" || c.headless().customCmd(hs.Harness) != nil {
			continue
		}
		in := c.st.insts[c.st.names[name].Instance]
		if in == nil || !c.untilUnitAllows(in) {
			continue
		}
		if c.e.headlessProcess().State(*hs) != HeadlessExited {
			continue
		}
		r := harness.HeadlessProfileFor(hs.Harness).ReadStream(hs.Out)
		if r.Tokens <= 0 {
			continue
		}
		d := lateAttach(name, end.State, unitClaim{})
		d.Tokens = r.Tokens
		if err := c.emit(in, JournalMetadataAttached, 0, d); err != nil {
			return err
		}
	}
	return nil
}
