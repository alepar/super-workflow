package wf

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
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

// allowEarlySettle reports whether a headless launch of in on target should
// arm clean early-settle (<status>.settled). Fork targets and SendBack/Reject
// return targets keep full untrimmed sessions so downstream forks and retry
// forks inherit a complete parent turn.
func (c *cycle) allowEarlySettle(in *instance, target string) bool {
	if c == nil || c.headlessInert() || in == nil || c.st == nil {
		return false
	}
	hl := harness.HeadlessFor(target)
	if hl == nil || !hl.Capabilities().EarlySettle.Supported() {
		return false
	}
	if c.headless().customCmd(target) != nil {
		return false
	}
	n := in.node()
	if isForkTarget(c.st.def, n) || isReturnTarget(n) {
		return false
	}
	return true
}

// signalHeadlessSettled queues <hs.Status>.settled to be written atomically
// after the cycle commits its journal and cache writes, never failing an
// already-committed journal write.
func (c *cycle) signalHeadlessSettled(u *unit) {
	if c == nil || c.headlessInert() || u == nil {
		return
	}
	hs := headlessOf(u)
	if hs == nil || !hs.EarlySettle || hs.Status == "" {
		return
	}
	p := headlessSettledPath(hs.Status)
	if !slices.Contains(c.pendingSettled, p) {
		c.pendingSettled = append(c.pendingSettled, p)
	}
}

func (c *cycle) flushHeadlessSettled() {
	if c == nil || len(c.pendingSettled) == 0 {
		return
	}
	paths := c.pendingSettled
	c.pendingSettled = nil
	for _, p := range paths {
		writeHeadlessSettled(p)
	}
}

func writeHeadlessSettled(path string) {
	if path == "" {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return
	}
	_, werr := tmp.Write([]byte("settled\n"))
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
	}
}

// headlessOf is u's headless child started for its latest offer, nil when
// none was started for it.
func headlessOf(u *unit) *HeadlessStartedData {
	if u == nil || u.Headless == nil || len(u.Offered) == 0 || u.Headless.Claim != u.Offered[len(u.Offered)-1] {
		return nil
	}
	return u.Headless
}

// effectiveHeadlessOf returns u's active headless launch (headlessOf), or the
// prior exited launch preserved on u.PendingResume while an in-place headless
// resume is queued or handed out and not yet spawned.
func effectiveHeadlessOf(u *unit) *HeadlessStartedData {
	if hs := headlessOf(u); hs != nil {
		return hs
	}
	if u != nil && u.PendingResume != nil {
		return &u.PendingResume.Prior
	}
	return nil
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

func formatFailedMCP(failed []harness.HeadlessMCPServer) string {
	var b strings.Builder
	for i, s := range failed {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(escapeControl(s.Name))
		status := escapeControl(strings.TrimSpace(s.Status))
		if status == "" {
			status = "unknown"
		}
		b.WriteString(" (")
		b.WriteString(status)
		b.WriteByte(')')
	}
	return b.String()
}

func readLaunchInitEval(harnessName, outPath, statusPath string) initEvalResult {
	var res initEvalResult
	if statusPath != "" {
		if st, err := readHeadlessStatus(statusPath); err == nil {
			res.Failed = st.MCPFailed
			res.ToolViolations = st.MCPToolViolations
			res.ParityMismatch = st.MCPParityMismatch
			if res.hasFault() {
				return res
			}
		}
	}
	if outPath == "" {
		return res
	}
	hl := harness.HeadlessFor(normalizeHarness(harnessName))
	if hl == nil {
		return res
	}
	init := hl.ReadInit(outPath)
	if !init.Observed {
		return res
	}
	var pol supervisorInitPolicy
	if statusPath != "" {
		if loaded, err := readInitPolicy(headlessInitPolicyPath(statusPath)); err == nil && loaded.Harness != "" {
			pol = loaded
		}
	}
	if pol.Harness == "" {
		pol = supervisorInitPolicy{Harness: harnessName, CheckFailed: true}
	}
	return evalInitPolicy(pol, init)
}

func seedFailedMCP(harnessName, outPath, statusPath string) []harness.HeadlessMCPServer {
	return readLaunchInitEval(harnessName, outPath, statusPath).Failed
}

func (c *cycle) initHealthEval(hs HeadlessStartedData) initEvalResult {
	if !hs.MCPCheck || c.headless().customCmd(hs.Harness) != nil {
		return initEvalResult{}
	}
	return readLaunchInitEval(hs.Harness, hs.Out, hs.Status)
}

func (c *cycle) failedMCPServers(hs HeadlessStartedData) []harness.HeadlessMCPServer {
	return c.initHealthEval(hs).Failed
}

func mcpFailedCause(hs HeadlessStartedData, unitName string, failed []harness.HeadlessMCPServer) string {
	if hs.Pid > 0 {
		return fmt.Sprintf("the headless %s child of %s (pid %d) failed to connect MCP server(s): %s", hs.Harness, unitName, hs.Pid, formatFailedMCP(failed))
	}
	return fmt.Sprintf("the headless %s child of %s failed to connect MCP server(s): %s", hs.Harness, unitName, formatFailedMCP(failed))
}

func initEvalCause(hs HeadlessStartedData, unitName string, eval initEvalResult) string {
	if len(eval.Failed) > 0 && len(eval.ToolViolations) == 0 && (hs.ResumeOf == "" || eval.ParityMismatch == nil) {
		return mcpFailedCause(hs, unitName, eval.Failed)
	}
	expectKind := "fork"
	baselineDesc := "parent session"
	if hs.ResumeOf != "" {
		expectKind = "resume"
		baselineDesc = "prior session"
	}
	if len(eval.Failed) == 0 && len(eval.ToolViolations) == 0 && eval.ParityMismatch != nil {
		detail := formatParityDiff(expectKind, eval.ParityMismatch)
		if hs.Pid > 0 {
			return fmt.Sprintf("the headless %s child of %s (pid %d) diverged from %s MCP/tool inventory: %s", hs.Harness, unitName, hs.Pid, baselineDesc, detail)
		}
		return fmt.Sprintf("the headless %s child of %s diverged from %s MCP/tool inventory: %s", hs.Harness, unitName, baselineDesc, detail)
	}
	detail := formatInitEvalFault(expectKind, eval)
	if hs.Pid > 0 {
		return fmt.Sprintf("the headless %s child of %s (pid %d) failed MCP initialization policy: %s", hs.Harness, unitName, hs.Pid, detail)
	}
	return fmt.Sprintf("the headless %s child of %s failed MCP initialization policy: %s", hs.Harness, unitName, detail)
}

func (c *cycle) hasPendingHeadlessMCPCheck() bool {
	if c == nil || c.headlessInert() || c.st == nil || c.st.ended || c.st.paused {
		return false
	}
	for _, id := range c.st.order {
		in := c.st.insts[id]
		if in == nil || in.Settled || !c.untilUnitAllows(in) {
			continue
		}
		u := in.Unit
		if u == nil || !u.State.live() || u.Recovery != nil || u.PendingResume != nil || u.waveClaim() {
			continue
		}
		hs := headlessOf(u)
		if hs == nil || !hs.MCPCheck || c.headless().customCmd(hs.Harness) != nil {
			continue
		}
		if c.initHealthEval(*hs).hasFault() {
			return true
		}
		if c.headlessLive(u) {
			if hl := harness.HeadlessFor(normalizeHarness(hs.Harness)); hl != nil && !hl.ReadInit(hs.Out).Observed {
				return true
			}
		}
	}
	return false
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
		if !in.Settled && hs != nil && u.State.live() && u.Recovery == nil && u.PendingResume == nil && !u.waveClaim() {
			if eval := c.initHealthEval(*hs); eval.hasFault() {
				p := c.e.headlessProcess()
				state := pollRetiredHeadlessState(p, *hs)
				if state != HeadlessExited {
					_ = p.Stop(*hs)
					state = pollRetiredHeadlessState(p, *hs)
				}
				if state != HeadlessExited {
					continue // process group still draining; retry on next poll so no two children overlap
				}
				cause := initEvalCause(*hs, u.Name, eval)
				if hs.ResumeOf != "" && u.State.claimed() && u.Claim != nil {
					if err := c.offerEnded(in, cause); err != nil {
						return err
					}
					continue
				}
				if len(eval.Failed) > 0 || len(eval.ToolViolations) > 0 {
					if err := c.loseNoted(in, DegradedMCPFailed, cause, LostCauseMCPFailed); err != nil {
						return err
					}
					continue
				}
				if err := c.loseNoted(in, DegradedForkMCPMismatch, cause, LostCauseForkMCPMismatch); err != nil {
					return err
				}
				continue
			}
		}
		if !in.Settled && hs != nil && c.pastFetchBound(u) {
			// Running and never fetched within the bound: a hung launch.
			// Stopped, its unit is re-offered (unstartedCause) quoting its
			// stderr.
			c.killHeadless(u)
			continue
		}
		if hs == nil || !u.State.claimed() || u.Claim == nil || u.Recovery != nil || u.PendingResume != nil || u.waveClaim() {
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

// killHeadless asks for u's headless child to be stopped when u has not yet
// settled: its attempt is over (lost, given up, stopped, or the run ended). Its
// supervisor does the stopping, of the child or of tool processes it left
// behind; this verb may not see the child's pids. It returns true iff a live or
// unknown child CLI (HeadlessRunning or HeadlessUnknown) was force-stopped.
func (c *cycle) killHeadless(u *unit) bool {
	if c.headlessInert() || u == nil || u.State.terminal() {
		return false
	}
	hs := headlessOf(u)
	if hs == nil {
		return false
	}
	p := c.e.headlessProcess()
	st := p.State(*hs)
	if st == HeadlessExited {
		return false
	}
	_ = p.Stop(*hs)
	// HeadlessDraining means the child CLI already exited cleanly and only
	// lingering process-group members remain; HeadlessPending means no
	// supervisor started the child yet. Neither is a mid-turn force-stop.
	return st == HeadlessRunning || st == HeadlessUnknown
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
		if u == nil || !u.State.claimed() || effectiveHeadlessOf(u) == nil {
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
		if in == nil || in.Unit == nil || in.Unit.State.terminal() {
			continue
		}
		c.killHeadless(in.Unit)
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

// headlessStopDrainBound bounds how long Engine.Stop waits outside the run lock
// for stopped headless child CLIs to exit and commit their partial usage.
const headlessStopDrainBound = 2 * time.Second

// stopLiveHeadlessOnStop terminates live headless children of unsettled and
// early-settled instances when the run stops, journaling LostCauseStopped (or
// Withdrawn for early-settled losers) with Partial=killed and returning the
// retired unit names and unclaimed launches that should be drained post-lock.
func (c *cycle) stopLiveHeadlessOnStop(reason string) (map[string]bool, []HeadlessStartedData, error) {
	if c.headlessInert() {
		return nil, nil, nil
	}
	stopReason := cmp.Or(reason, LostCauseStopped)
	var stoppedUnits map[string]bool
	var stoppedLaunches []HeadlessStartedData
	noteStopped := func(name string) {
		if name == "" {
			return
		}
		if stoppedUnits == nil {
			stoppedUnits = map[string]bool{}
		}
		stoppedUnits[name] = true
	}
	for _, id := range slices.Clone(c.st.order) {
		in := c.st.insts[id]
		if in == nil || in.Unit == nil || !c.untilUnitAllows(in) {
			continue
		}
		u := in.Unit
		hsPtr := headlessOf(u)
		if hsPtr == nil {
			continue
		}
		switch {
		case u.State.terminal():
			// Already settled: leave it to drain naturally.
		case u.State == UnitHanded:
			hs := *hsPtr
			hs.SingleShot = true
			if c.killHeadless(u) && c.e.headlessProcess().State(hs) != HeadlessExited {
				stoppedLaunches = append(stoppedLaunches, hs)
			}
		case u.State == UnitHeld:
			if c.st.isHeadlessFinal(u.Name) && c.st.hasReadableHeadlessStream(*hsPtr) {
				continue
			}
			killed := c.killHeadless(u)
			if killed && u.Claim != nil && !u.waveClaim() {
				if snap := c.captureUnitUsageWithPartial(in, u, 0, captureHeld, true); snap != nil {
					existing, hasExisting := c.st.usageUnits[u.Name]
					_, hasRetired := c.st.retiredHeadless[u.Name]
					if !hasExisting ||
						existing.Partial != snap.Partial ||
						existing.HasUsage != snap.HasUsage ||
						existing.Usage != snap.Usage ||
						existing.SessionID != snap.SessionID ||
						existing.HeadlessFinal != snap.HeadlessFinal ||
						(!snap.HeadlessFinal && !hasRetired) {
						d := lateAttach(u.Name, UnitHeld.String(), unitClaim{})
						d.Resolved = true
						d.UnitUsage = snap
						if err := c.emit(in, JournalMetadataAttached, 0, d); err != nil {
							return nil, nil, err
						}
					}
				}
			}
			if !c.st.isHeadlessFinal(u.Name) {
				if _, hasRetired := c.st.retiredHeadless[u.Name]; hasRetired {
					noteStopped(u.Name)
				}
			}
			hs := *hsPtr
			hs.SingleShot = true
			if killed && c.e.headlessProcess().State(hs) != HeadlessExited {
				stoppedLaunches = append(stoppedLaunches, hs)
			}
		case u.State.claimed() && in.Settled:
			name := u.Name
			if !c.killHeadless(u) {
				hs := *hsPtr
				hs.SingleShot = true
				if c.e.headlessProcess().State(hs) != HeadlessExited {
					stoppedLaunches = append(stoppedLaunches, hs)
				}
				continue
			}
			if err := c.emit(in, JournalWithdrawn, 0, WithdrawnData{
				Name:      name,
				Reason:    LostCauseStopped,
				UnitUsage: c.captureUnitUsageWithPartial(in, u, 0, captureRetired, true),
			}); err != nil {
				return nil, nil, err
			}
			noteStopped(name)
		case u.State.claimed() && !in.Settled:
			if u.Recovery != nil {
				continue
			}
			name := u.Name
			if !c.killHeadless(u) {
				hs := *hsPtr
				hs.SingleShot = true
				if c.e.headlessProcess().State(hs) != HeadlessExited {
					stoppedLaunches = append(stoppedLaunches, hs)
				}
				continue
			}
			if err := c.emit(in, JournalAttemptLost, 0, AttemptLostData{
				Name:      name,
				Cause:     LostCauseStopped,
				Reason:    stopReason,
				UnitUsage: c.captureUnitUsageWithPartial(in, u, 0, captureRetired, true),
			}); err != nil {
				return nil, nil, err
			}
			noteStopped(name)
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
	return stoppedUnits, stoppedLaunches, nil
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
		curHash = foldedDefHash(c.st.def, c.st)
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
// (or was force-stopped on drain timeout) and has not yet been finalized.
func (c *cycle) harvestHeadlessUsage(forceStopped map[string]bool) error {
	if c.headlessInert() || !c.canHarvestHeadlessState() || len(c.st.retiredHeadless) == 0 {
		return nil
	}
	p := c.e.headlessProcess()
	var harvestErr error
	c.st.eachUnfinalizedHeadless(func(name string, hs HeadlessStartedData) bool {
		in, ok := c.harvestableHeadlessInst(name)
		if !ok {
			return true
		}
		forced := forceStopped[name]
		exited := pollRetiredHeadlessState(p, hs) == HeadlessExited
		if !exited && !forced {
			return true
		}
		existing, hasExisting := c.st.usageUnits[name]
		end, inEnded := c.st.endedUnits[name]
		endedState := end.State
		claimAgent := ""
		if inEnded {
			claimAgent = end.Claim.Agent
		}
		hasClaimAgent := claimAgent != ""
		if !inEnded {
			if _, uLive, ok := c.st.unitByName(name); ok && uLive.State == UnitHeld {
				endedState = UnitHeld.String()
				if uLive.Claim != nil {
					claimAgent = uLive.Claim.Agent
				}
				hasClaimAgent = claimAgent != ""
			} else {
				endedState = "retired"
				hasClaimAgent = hasExisting && existing.SessionID != ""
			}
		}
		var existingSession string
		if hasExisting {
			existingSession = existing.SessionID
		}
		r := c.readEnrichedHeadlessStream(hs, cmp.Or(existingSession, claimAgent))
		if !forced && r.Usage.IsZero() && r.Tokens <= 0 && r.Session == "" && !headlessStreamPresent(hs) {
			return true
		}
		d := lateAttach(name, endedState, unitClaim{})
		session := cmp.Or(r.Session, hs.Session)
		if session != "" && !hasClaimAgent {
			d.Agent = session
			d.Resolved = true
		}
		snap := c.buildFinalHeadlessSnapshot(name, hs, r, exited, forced)
		if inEnded && c.st.unitTokens[name] == 0 && snap.HasUsage && snap.Usage.TotalTokens > 0 {
			d.Tokens = int(snap.Usage.TotalTokens)
		}
		if forced && !exited {
			if hasExisting &&
				existing.Partial &&
				existing.HasUsage == snap.HasUsage &&
				existing.Usage == snap.Usage &&
				existing.SessionID == snap.SessionID &&
				d.Agent == "" &&
				d.Tokens == 0 {
				return true
			}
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

type pendingHeadless struct {
	name string
	hs   HeadlessStartedData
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
	var pending []pendingHeadless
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
				pending = append(pending, pendingHeadless{name: name, hs: hs})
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
	var forceStopped map[string]bool
	stepPending := func(forceStop bool) bool {
		allExited := true
		for i, item := range pending {
			st := p.State(item.hs)
			if !stopped[i] && (st == HeadlessPending || st == HeadlessDraining || (forceStop && st != HeadlessExited)) {
				if forceStop && st != HeadlessExited && st != HeadlessPending && st != HeadlessDraining {
					if forceStopped == nil {
						forceStopped = map[string]bool{}
					}
					forceStopped[item.name] = true
				}
				_ = p.Stop(item.hs)
				stopped[i] = true
				st = p.State(item.hs)
			}
			if st == HeadlessExited || forceStopped[item.name] {
				readyToHarvest = true
			}
			if st != HeadlessExited {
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
		return c.harvestHeadlessUsage(forceStopped)
	})
}

// waitHeadlessLaunchesExited polls launches outside the run lock up to maxWait
// (clamped by any journal lock deadline) until every launch reaches HeadlessExited.
func (e *Engine) waitHeadlessLaunchesExited(launches []HeadlessStartedData, maxWait time.Duration) {
	if e == nil || e.recordedReplay || len(launches) == 0 || maxWait <= 0 {
		return
	}
	by := time.Now().Add(maxWait)
	if ld := lockDeadline(e.j); !ld.IsZero() && ld.Before(by) {
		by = ld
	}
	p := e.headlessProcess()
	for {
		allExited := true
		for _, hs := range launches {
			if p.State(hs) != HeadlessExited {
				allExited = false
				break
			}
		}
		if allExited {
			return
		}
		rem := time.Until(by)
		if rem <= 0 {
			return
		}
		time.Sleep(min(50*time.Millisecond, rem))
	}
}

func drainPollDeadline(from, by time.Time) time.Time {
	window := by.Sub(from)
	if window <= 0 {
		return by
	}
	reserve := min(max(window/8, min(25*time.Millisecond, window/4)), 100*time.Millisecond)
	return by.Add(-reserve)
}
