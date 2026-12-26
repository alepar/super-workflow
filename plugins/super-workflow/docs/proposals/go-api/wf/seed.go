package wf

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// DefaultForkMin is drive's --fork-min when the flag is not given: three
// units, where a seed starts to pay (below it the seed's own turns cost
// more than its copies save). A seed is sent with the same tool definitions
// as its copies, because those lead the prefix the copies read from cache,
// so nothing can take its tools away before its model calls: it is kept
// from using them by its permission mode and its own hook, and whether
// that held is known only from its stream afterwards. drive's
// --seed-fork=false is for where that is not acceptable.
const DefaultForkMin = 3

// seedWait is how long SeedShared may take in all: its wait for the run's
// lock, its seeds' turns and the record of their ends. It is capped at
// half the hand-out window, so the units the seeds were started for are
// still theirs to spawn afterwards.
var seedWait = 40 * time.Second

// seedAfterStart, when set, runs after each seed's start, under the lock,
// and fails the cycle with what it returns (a test seam).
var seedAfterStart func() error

// effectiveToolSig returns s's harness-aware prompt-prefix signature: ToolSig
// when recorded, or the prefix key computed from legacy NoMCP/MCPConfig/
// DisallowedTools fields for historical journals.
func (s HeadlessSeedData) effectiveToolSig() string {
	if s.ToolSig != "" {
		return s.ToolSig
	}
	legacy := ToolPolicy{
		NoMCP:           s.NoMCP,
		MCPConfig:       s.MCPConfig,
		DisallowedTools: s.DisallowedTools,
	}
	return legacy.prefixKeyFor(harness.HeadlessFor(s.Harness))
}

// sameLaunch reports whether a child launched as d describes can be a copy
// of seed s: every field that shapes the prefix the two send, the sandbox
// mode of the bridge seed, and where the CLI keeps the session.
func (s HeadlessSeedData) sameLaunch(d HeadlessSeedData) bool {
	return s.Shared == d.Shared && s.ForkOf == d.ForkOf && s.Harness == d.Harness && s.Model == d.Model && s.Effort == d.Effort &&
		s.Workspace == d.Workspace && s.Program == d.Program && s.Home == d.Home &&
		s.effectiveToolSig() == d.effectiveToolSig() && s.Sandbox == d.Sandbox
}

// seedOf is the run's seed for a launch like want, and whether one was
// reserved at all; its latest record wins.
func (st *runState) seedOf(want HeadlessSeedData) (HeadlessSeedData, bool) {
	for i := len(st.seeds) - 1; i >= 0; i-- {
		if st.seeds[i].sameLaunch(want) {
			return st.seeds[i], true
		}
	}
	return HeadlessSeedData{}, false
}

var testForkOverrides map[string]harness.Forker

// forks reports whether a child of harness target can be started as a copy
// of a seed session: the adapter's own launch, where its Forker says so.
// A launch of the user's own, and a paged run, never fork.
func (c *cycle) forks(target string) harness.Forker {
	if c.st.started.PagedPrompts || c.headless().customCmd(target) != nil {
		return nil
	}
	norm := normalizeHarness(target)
	if fk, ok := testForkOverrides[norm]; ok {
		return fk
	}
	if hl := harness.HeadlessFor(norm); hl != nil {
		return hl.Fork()
	}
	return nil
}

// seedLaunch is a reserved seed session, started under the lock that
// reserved it.
type seedLaunch struct {
	data         HeadlessSeedData
	fork         harness.Forker
	env          []string
	dir          string
	expectedInit *harness.InitSnapshot
	crossModel   bool
	mcpCheck     bool
	proc         HeadlessStartedData // "" Status: its start failed, and data.Detail says how
}

// withRunBy is withRun whose wait for the run's lock ends at by, where the
// journal's lock waits at all; a wait the engine was already given a
// shorter limit for keeps it.
func (e *Engine) withRunBy(run RunID, by time.Time, f func(c *cycle) error) error {
	return e.withRunModeBy(run, by, false, nil, nil, f)
}

// SeedShared starts a 1-turn cross-model/cross-effort bridge seed session for
// every ForkFrom upstream group that at least min of the units handed out with
// claims share and the run has reserved no seed for, waits for them to end,
// and records each. It returns the sessions of those that ended ready to be
// copied: SpawnOptions.Seeds.
//
// A unit counts once, by its current claim, when its fork plan targets an
// upstream ForkFrom session; it counts with the units whose children would be
// launched alike (HeadlessSeedData). Units whose harness cannot fork, that
// have no compatible ForkFrom upstream session, or whose model and effort
// already match the upstream session count for nothing.
//
// Each bridge seed is reserved in the journal and started under one hold of
// the run's lock, as a unit's child is: a stop or an end committed before it
// starts no seed, and no other caller starts one for the same launch. A seed
// whose end is never recorded (a crash, a lock held too long) stays reserved:
// its units fall back to direct or fresh launches, and no second bridge seed
// is paid for.
//
// The whole call ends within seedWait, lock waits included: a seed still
// running then is stopped, and an end the lock did not let it record by
// then is left unrecorded. An error is the engine's own, a held run lock
// among them; the units are then started without bridge seeds.
func (e *Engine) SeedShared(run RunID, claims []string, min int, co Coordinator, environ []string) ([]string, error) {
	if min <= 0 || len(claims) < min {
		return nil, nil
	}
	wait := seedWait
	if w := e.opts.HandOutWindow / 2; w > 0 && w < wait {
		wait = w
	}
	from := time.Now()
	// No seed is reserved or started after startBy: one started later
	// would have no time for its turn.
	by, turnBy, startBy := from.Add(wait), from.Add(wait*3/4), from.Add(wait/4)
	if !time.Now().Before(startBy) {
		return nil, nil
	}
	var pendingUp map[string]bool
	if defsHaveForkFrom(e.opts.Defs) {
		_ = e.withReadOnly(run, func(c *cycle) error {
			if c.st.ended || c.st.paused {
				return nil
			}
			for _, claim := range claims {
				in, u, ok := c.st.unitByName(c.unitByClaim(claim))
				if !ok || u.ChildHarness == "" || c.resolveForkPlan(in, u, claim).kind != forkPlanUpstream {
					continue
				}
				if upUnit := c.pendingForkUpstreamUnit(in); upUnit != "" {
					if pendingUp == nil {
						pendingUp = map[string]bool{}
					}
					pendingUp[upUnit] = true
				}
			}
			return nil
		})
	}
	if len(pendingUp) > 0 {
		drainWait := wait / 8
		if drainWait > headlessExitDrainBound {
			drainWait = headlessExitDrainBound
		}
		e.drainHeadlessUnits(run, pendingUp, drainWait, false)
	}
	var launches []*seedLaunch
	p := e.headlessProcess()
	err := e.withRunBy(run, by, func(c *cycle) error {
		runDir := c.e.opts.RunDir
		if c.st.ended || c.st.paused || runDir == nil || runDir(c.run) == "" || p.Sandboxed() != "" || c.headless().problem() != nil {
			return nil
		}
		type group struct {
			n      int
			first  seedLaunch
			labels []string
		}
		addGroup := func(groups []*group, data HeadlessSeedData, fork harness.Forker, env []string, dir string, expectedInit *harness.InitSnapshot, crossModel bool, unitLabels []string) []*group {
			if _, reserved := c.st.seedOf(data); reserved {
				return groups
			}
			i := 0
			for ; i < len(groups) && !groups[i].first.data.sameLaunch(data); i++ {
			}
			if i < len(groups) {
				groups[i].n++
				groups[i].labels = intersectSortedLabels(groups[i].labels, unitLabels)
				return groups
			}
			return append(groups, &group{
				n:      1,
				first:  seedLaunch{data: data, fork: fork, env: env, dir: dir, expectedInit: expectedInit, crossModel: crossModel},
				labels: unitLabels,
			})
		}
		var groups []*group
		seen := map[string]bool{}
		for _, claim := range claims {
			if !time.Now().Before(startBy) {
				return nil // each unit's login check and render take time
			}
			in, u, ok := c.st.unitByName(c.unitByClaim(claim))
			if !ok || u.ChildHarness == "" || seen[u.Name] || c.resolveForkPlan(in, u, claim).kind != forkPlanUpstream {
				continue
			}
			seen[u.Name] = true
			target := u.ChildHarness
			fork, hl := c.forks(target), harness.HeadlessFor(target)
			d := c.dispatchForOffer(in, u, claim)
			if fork == nil || hl == nil {
				continue
			}
			if d.Model != "" && validateModelName(d.Model) != "" {
				continue
			}
			if d.Effort != "" && !slices.Contains(dispatchEfforts, d.Effort) {
				continue
			}
			forkMeta := fork.Meta()
			hasForkFrom := effectiveForkFromNode(c.st, in) != nil && (!d.Writable || forkMeta.WritableFork)
			if !hasForkFrom {
				continue
			}
			eff, err := c.effectiveToolPolicy(in, true)
			if err != nil {
				continue
			}
			toolSig := eff.prefixKeyFor(hl)
			dir := c.workspace()
			if dir == "" {
				dir = c.e.opts.StateRoot
			}
			parent := u.HandSession
			if parent == "" {
				parent = "wf-" + claim
			}
			env := append(childEnv(environ, c.headless(), target, hl, ""), harness.ParentVar+"="+normalizeHarness(co.Harness)+":"+parent)
			verifiedVer, err := versionLaunch(c.headless(), target, hl, env, dir, c.e.opts.HeadlessProcess != nil)
			if err != nil {
				continue // the unit's own spawn reports the version problem
			}
			verified, err := subscriptionLaunch(c.headless(), target, hl, env, dir)
			if err != nil {
				continue // the unit's own spawn reports the login
			}
			if verified == "" {
				verified = verifiedVer
			}
			program := c.resolveHeadlessProgram(target, hl, env, verified)
			if program == "" || !c.forkSupportedForProgram(target, fork, program, env, dir) {
				continue
			}
			home := envValue(env, hl.EnvSpec().LoginHomeVar)
			_, _, unitLabels := c.st.pinnedUnitIdentity(in, u.Name, in.Cur)
			if up, upOK := c.resolveForkUpstream(in); upOK && up.matchesContext(target, c.workspace(), program, home) {
				if d.Model == up.Model && d.Effort == up.Effort && toolSig == up.ToolSig {
					continue // same model, effort, and tool prefix: SpawnWith forks upstream directly
				}
				if forkMeta.CrossModel && fork.Bridge() != nil && c.forkSessionExists(fork, env, c.workspace(), up.Session) {
					var expInit *harness.InitSnapshot
					if toolSig == up.ToolSig && up.Init.Observed {
						snap := up.Init
						expInit = &snap
					}
					seedSandbox := harness.SandboxDefault
					if c.effectiveSandbox(in) == harness.SandboxInherit {
						seedSandbox = harness.SandboxInherit
					}
					data := HeadlessSeedData{
						ForkOf:          up.Session,
						ForkBaseline:    up.CumulativeUsage,
						Harness:         target,
						Model:           d.Model,
						Effort:          d.Effort,
						Workspace:       c.workspace(),
						Program:         program,
						Home:            home,
						NoMCP:           eff.NoMCP,
						MCPConfig:       eff.MCPConfig,
						DisallowedTools: canonicalToolList(eff.DisallowedTools),
						MinMCPTools:     canonicalMinMCPTools(eff.MinMCPTools),
						ToolSig:         toolSig,
						Tools:           cloneToolPolicyPtr(&eff),
						Sandbox:         seedSandbox,
					}
					groups = addGroup(groups, data, fork, env, dir, expInit, d.Model != up.Model || d.Effort != up.Effort, unitLabels)
				}
			}
		}
		for _, g := range groups {
			if g.n < min {
				continue
			}
			if !time.Now().Before(startBy) {
				break
			}
			l := g.first
			l.data.Labels = g.labels
			hl := harness.HeadlessFor(l.data.Harness)
			l.data.Session = hl.SessionID("")
			stem := l.data.Session
			if stem == "" {
				stem = newHandle()
			}
			var seedPolicy ToolPolicy
			if l.data.Tools != nil {
				seedPolicy = l.data.Tools.clone()
			} else {
				seedPolicy = ToolPolicy{
					NoMCP:           l.data.NoMCP,
					MCPConfig:       l.data.MCPConfig,
					DisallowedTools: l.data.DisallowedTools,
					MinMCPTools:     l.data.MinMCPTools,
				}
			}
			initPol := buildInitPolicy(c.headless(), l.data.Harness, hl, seedPolicy, l.expectedInit, "fork", l.crossModel)
			l.mcpCheck = initPol.active()
			launchCtx := makeLaunchContext(c.headless(), l.data.Harness, hl, l.data.Program, l.env, l.dir, c.e.opts.HeadlessProcess != nil)
			spawnReq := c.headless().applySpawnWithPolicy(l.data.Harness, seedPolicy, harness.HeadlessSpawn{
				Model:     l.data.Model,
				Effort:    l.data.Effort,
				Session:   l.data.Session,
				Workspace: c.workspace(),
				StateDir:  c.e.opts.StateRoot,
				WF:        c.e.opts.Binary,
				Seed:      true,
				ForkOf:    l.data.ForkOf,
			})
			spawnReq.Sandbox = l.data.Sandbox
			plan, err := headlessLaunch(c.headless(), l.data.Harness, hl, launchCtx, spawnReq, c.run, "")
			if err != nil {
				continue
			}
			if plan.NoInitEvent {
				initPol = supervisorInitPolicy{}
				l.mcpCheck = false
			}
			argv := plan.Argv
			argv[0] = l.data.Program
			l.data.Argv = boundHeadlessArgv(argv)
			sharedDir := filepath.Join(runDir(c.run), "prompt", "shared")
			base := filepath.Join(sharedDir, "seed-"+stem)
			l.data.Out, l.data.ErrLog = base+".stdout", base+".stderr"
			l.data.Reserved = true
			if err := c.emitAs("", "", 0, JournalHeadlessSeeded, 0, l.data); err != nil {
				return err
			}
			// Started under the lock that reserved it: nothing stops the
			// run between the two.
			launches = append(launches, &l)
			err = makeChildLogDir(runDir(c.run), sharedDir)
			var stdin string
			if err == nil {
				stdin = l.fork.Bridge().Prompt()
			}
			if err == nil {
				err = os.WriteFile(base+".brief", []byte(stdin), 0o600)
			}
			policyPath := ""
			if err == nil && initPol.active() {
				if werr := writeInitPolicy(base+".status", initPol); werr != nil {
					err = werr
				} else {
					policyPath = headlessInitPolicyPath(base + ".status")
				}
			} else if err == nil {
				_ = os.Remove(headlessInitPolicyPath(base + ".status"))
			}
			driverPath := ""
			if err == nil && plan.Driver != nil {
				if werr := writeLaunchDriver(base+".status", *plan.Driver); werr != nil {
					err = werr
				} else {
					driverPath = headlessDriverPath(base + ".status")
				}
			} else if err == nil {
				_ = os.Remove(headlessDriverPath(base + ".status"))
			}
			if err != nil {
				l.data.Detail = err.Error()
				continue
			}
			seedProc := e.headlessProcessForLaunch(initPol.Harness, policyPath, driverPath)
			launchEnv := mergeLaunchEnv(l.env, plan.Env)
			pid, start, err := seedProc.Start(argv, launchEnv, l.dir, base+".brief", l.data.Out, l.data.ErrLog, base+".status")
			if err != nil {
				l.data.Detail = fmt.Sprintf("start %s: %v", argv[0], err)
				continue
			}
			if len(plan.Unsupported) > 0 {
				if err := c.emitUnsupportedCapabilities(nil, "", l.data.Harness, plan.Unsupported); err != nil {
					return err
				}
			}
			l.proc = HeadlessStartedData{Harness: l.data.Harness, Pid: pid, Start: start, Session: l.data.Session, ErrLog: l.data.ErrLog, Out: l.data.Out, Status: base + ".status", SingleShot: true, MCPCheck: l.mcpCheck}
			if seedAfterStart != nil {
				if err := seedAfterStart(); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		// A later reservation or the cycle's own end failed: every seed
		// already started is stopped. Its reservation, if it was written,
		// stands, so it is never copied and never started again.
		for _, l := range launches {
			if l.proc.Status != "" {
				_ = p.Stop(l.proc)
			}
		}
		return nil, err
	}
	if len(launches) == 0 {
		return nil, nil
	}
	reserve := wait / 8
	if reserve < 100*time.Millisecond {
		reserve = 100 * time.Millisecond
	}
	if quarter := wait / 4; reserve > quarter {
		reserve = quarter
	}
	drainLimit := by.Add(-reserve)
	turnLimit := turnBy
	if drainLimit.Before(turnLimit) {
		turnLimit = drainLimit
	}
	sleepUntil := func(deadline time.Time) {
		d := headlessPoll / 4
		if rem := time.Until(deadline); rem < d {
			d = rem
		}
		if d > 0 {
			time.Sleep(d)
		}
	}
	stopped := make([]bool, len(launches))
	anyTimedOut := false
	for {
		running := false
		for i, l := range launches {
			if l.proc.Status == "" {
				continue
			}
			state := p.State(l.proc)
			if l.mcpCheck && state != HeadlessExited && !stopped[i] {
				if readLaunchInitEval(l.data.Harness, l.data.Out, l.proc.Status).hasFault() {
					_ = p.Stop(l.proc)
					stopped[i] = true
					state = p.State(l.proc)
				}
			}
			if state == HeadlessDraining && !stopped[i] {
				_ = p.Stop(l.proc)
				stopped[i] = true
				state = p.State(l.proc)
			}
			if state != HeadlessExited {
				running = true
			}
		}
		if !running {
			break
		}
		if !time.Now().Before(turnLimit) {
			for i, l := range launches {
				if l.proc.Status != "" && p.State(l.proc) != HeadlessExited {
					if !stopped[i] {
						_ = p.Stop(l.proc)
						stopped[i] = true
					}
					l.data.Detail = "the seed did not end its turn in time"
					anyTimedOut = true
				}
			}
			break
		}
		sleepUntil(turnLimit)
	}
	if anyTimedOut {
		stopWait := wait / 8
		if stopWait > headlessExitDrainBound {
			stopWait = headlessExitDrainBound
		}
		stopBy := time.Now().Add(stopWait)
		if drainLimit.Before(stopBy) {
			stopBy = drainLimit
		}
		for {
			draining := false
			for _, l := range launches {
				if l.proc.Status != "" && p.State(l.proc) != HeadlessExited {
					draining = true
					break
				}
			}
			if !draining || !time.Now().Before(stopBy) {
				break
			}
			sleepUntil(stopBy)
		}
	}
	for _, l := range launches {
		l.data.Reserved = false
		if l.proc.Status == "" {
			continue
		}
		timedOut := l.data.Detail != ""
		if p.State(l.proc) == HeadlessExited {
			reading := readHeadlessStream(l.data.Harness, l.data.Out)
			if l.data.Session == "" {
				l.data.Session = reading.Session
			}
			e.enrichHeadlessReading(l.data.Harness, l.data.Home, l.data.Session, l.env, &reading)
			if delta, raw, ok := normalizeForkedHeadlessUsage(reading, l.data.Harness, l.data.Model, l.data.ForkOf, l.data.ForkBaseline); ok {
				l.data.Usage = &delta
				l.data.CumulativeUsage = &raw
			}
			if hl := harness.HeadlessFor(normalizeHarness(l.data.Harness)); hl != nil && hl.Capabilities().InitMCPStatus.Supported() {
				if snap := hl.ReadInit(l.data.Out).Snapshot(); snap.Observed {
					l.data.Init = &snap
				}
			}
			var initEval initEvalResult
			if l.mcpCheck {
				initEval = readLaunchInitEval(l.data.Harness, l.data.Out, l.proc.Status)
			}
			switch {
			case initEval.hasFault():
				l.data.OK = false
				l.data.Detail = "mcp init failed: " + formatInitEvalFault("fork", initEval)
			case !timedOut:
				l.data.Detail = reading.Detail
				bridgeDrv := l.fork.Bridge()
				okStream := bridgeDrv != nil && bridgeDrv.VerifyStream(l.data.Out)
				l.data.OK = l.data.Session != "" && okStream
				if !l.data.OK && (l.data.Detail == "" || reading.End == harness.HeadlessEndTurn) {
					exitCode, exitedNonZero := 0, false
					if st, err := readHeadlessStatus(l.proc.Status); err == nil && st.Exited && st.Code != 0 {
						exitCode, exitedNonZero = st.Code, true
					}
					switch {
					case l.data.Session == "":
						if exitedNonZero {
							l.data.Detail = fmt.Sprintf("bridge exited with status %d without reporting a session id", exitCode)
						} else {
							l.data.Detail = "bridge stream reported no session id"
						}
					case bridgeDrv == nil:
						l.data.Detail = "harness has no bridge verifier"
					case !okStream:
						if exitedNonZero {
							l.data.Detail = fmt.Sprintf("bridge exited with status %d and failed stream verification", exitCode)
						} else {
							l.data.Detail = "bridge stream failed verification"
						}
					}
				}
			}
		}
	}
	var ready []string
	err = ErrRunLocked
	for errors.Is(err, ErrRunLocked) {
		// One hold records every end. Under a lock that does not wait, it
		// is asked for again until the call's time is up.
		err = e.withRunBy(run, by, func(c *cycle) error {
			for _, l := range launches {
				if err := c.emitAs("", "", 0, JournalHeadlessSeeded, 0, l.data); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil && !time.Now().Before(by) {
			break
		}
		if err != nil {
			sleepUntil(by)
		}
	}
	if err != nil {
		return nil, err // the seeds stay reserved: never copied, never started again
	}
	for _, l := range launches {
		if l.data.OK {
			ready = append(ready, l.data.Session)
		}
	}
	return ready, nil
}

func intersectSortedLabels(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	var out []string
	for _, s := range a {
		if slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}
