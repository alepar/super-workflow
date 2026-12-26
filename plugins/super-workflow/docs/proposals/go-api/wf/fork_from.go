package wf

import (
	"cmp"
	"os"
	"slices"
	"sync"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func forkFromOption(opts []DispatchOption) *node {
	var target *node
	for _, o := range opts {
		if o.field == dispatchForkFrom {
			target = o.forkFrom
		}
	}
	return target
}

// ruleForkFrom checks every state declaring wf.ForkFrom: the upstream state
// must be a distinct Agent state in the same definition (reaching n) or in an
// ancestor definition (reaching every spawner node along the ancestor chain
// into c.d).
func ruleForkFrom(c *lintCtx) []Problem {
	var out []Problem
	for _, n := range c.d.nodes {
		for _, o := range n.kind.dispatchOptions() {
			if o.field != dispatchForkFrom || o.forkFrom == nil {
				continue
			}
			up := o.forkFrom
			switch {
			case up == n:
				out = append(out, n.problem(RuleDispatchHint, "ForkFrom(%s) cannot target the state itself", up.name))
			case up.kind.kindName() != "agent":
				out = append(out, n.problem(RuleDispatchHint, "ForkFrom(%s) targets a %s state; upstream must be an agent state", up.name, up.kind.kindName()))
			case up.def == c.d:
				if !reach(up)[n] {
					out = append(out, n.problem(RuleDispatchHint, "ForkFrom(%s) is not upstream of %s", up.name, n.name))
				}
			default:
				idx := slices.Index(c.ancestors, up.def)
				if idx < 0 {
					defName := "?"
					if up.def != nil {
						defName = up.def.name
					}
					out = append(out, n.problem(RuleDispatchHint, "ForkFrom(%s/%s) belongs to another definition", defName, up.name))
					continue
				}
				nextDef := c.d
				if idx+1 < len(c.ancestors) {
					nextDef = c.ancestors[idx+1]
				}
				reached := reach(up)
				spawners := 0
				allUpstream := true
				for _, spawner := range up.def.nodes {
					if slices.Contains(spawner.kind.childDefs(), nextDef) {
						spawners++
						if !reached[spawner] {
							allUpstream = false
							break
						}
					}
				}
				if spawners == 0 || !allUpstream {
					out = append(out, n.problem(RuleDispatchHint, "ForkFrom(%s) in ancestor %s is not upstream of %s", up.name, up.def.name, c.d.name))
				}
			}
		}
	}
	return out
}

// defsHaveForkFrom reports whether any state in defs or their child definitions
// declares wf.ForkFrom.
func defsHaveForkFrom(defs []*Def) bool {
	seen := map[*Def]bool{}
	var walk func(d *Def) bool
	walk = func(d *Def) bool {
		if d == nil || seen[d] {
			return false
		}
		seen[d] = true
		for _, n := range d.nodes {
			if forkFromOption(n.kind.dispatchOptions()) != nil {
				return true
			}
			for _, ch := range n.kind.childDefs() {
				if walk(ch) {
					return true
				}
			}
		}
		return false
	}
	for _, d := range defs {
		if walk(d) {
			return true
		}
	}
	return false
}

// isForkTarget reports whether any state in root or its child definitions
// declares wf.ForkFrom(target).
func isForkTarget(root *Def, target *node) bool {
	if root == nil || target == nil {
		return false
	}
	seen := map[*Def]bool{}
	var walk func(d *Def) bool
	walk = func(d *Def) bool {
		if d == nil || seen[d] {
			return false
		}
		seen[d] = true
		for _, n := range d.nodes {
			for _, o := range n.kind.dispatchOptions() {
				if o.field == dispatchForkFrom && o.forkFrom == target {
					return true
				}
			}
			for _, ch := range n.kind.childDefs() {
				if walk(ch) {
					return true
				}
			}
		}
		return false
	}
	return walk(root)
}

// isReturnTarget reports whether target is an agent state that a downstream
// state in target.def may return work to via an explicit SendBack edge or an
// automatic wf.Reject return (when Def.Returns is not statically zero and a
// downstream Compute or checked Agent is reachable from target).
func isReturnTarget(target *node) bool {
	if target == nil || target.def == nil {
		return false
	}
	if _, isAgent := target.kind.(*agentKind); !isAgent {
		return false
	}
	for _, n := range target.def.nodes {
		for _, e := range n.edges {
			if e.sendBack != nil && e.to == target {
				return true
			}
		}
	}
	b := target.def.returnsBudget()
	returnsOff := constPart(b) <= 0 && len(b.Counters()) == 0
	if returnsOff {
		return false
	}
	reached := reach(target)
	for _, n := range target.def.nodes {
		if n == target || !reached[n] {
			continue
		}
		if _, isCompute := n.kind.(*computeKind); isCompute {
			return true
		}
		if ak, isAgent := n.kind.(*agentKind); isAgent && len(ak.checkNames) > 0 {
			return true
		}
	}
	return false
}

// effectiveForkFromNode returns the upstream target node declared on in's own
// state or inherited from the nearest enclosing Map or SpawnGraph spawner.
func effectiveForkFromNode(st *runState, in *instance) *node {
	if in == nil || in.def == nil {
		return nil
	}
	if n := in.node(); n != nil {
		if up := forkFromOption(n.kind.dispatchOptions()); up != nil {
			return up
		}
	}
	if st == nil {
		return nil
	}
	for cur := in; cur != nil && cur.ID != ""; cur = st.insts[cur.Parent] {
		parent := st.insts[cur.Parent]
		if parent == nil || parent.def == nil || cur.Spawner == "" {
			continue
		}
		if spawner := parent.def.find(cur.Spawner); spawner != nil {
			if up := forkFromOption(spawner.kind.dispatchOptions()); up != nil {
				return up
			}
		}
	}
	return nil
}

func forkUpstreamUnitName(st *runState, in *instance) (string, bool) {
	targetNode := effectiveForkFromNode(st, in)
	if targetNode == nil || targetNode.def == nil || st == nil {
		return "", false
	}
	var upInst *instance
	for cur := in; cur != nil; {
		if cur.def == targetNode.def {
			upInst = cur
			break
		}
		if cur.ID == "" {
			break
		}
		cur = st.insts[cur.Parent]
	}
	if upInst == nil {
		return "", false
	}
	unitName := upInst.AcceptedUnits[targetNode.name]
	return unitName, unitName != ""
}

type forkUpstream struct {
	Unit            string
	Session         string
	Harness         string
	Model           string
	Effort          string
	Workspace       string
	Program         string
	Home            string
	ToolSig         string
	CumulativeUsage *harness.Usage
	Init            harness.InitSnapshot
}

func (u forkUpstream) matchesContext(targetHarness, workspace, program, home string) bool {
	return u.Harness == normalizeHarness(targetHarness) &&
		u.Workspace == workspace &&
		u.Program == program &&
		u.Home == home
}

// pendingRetiredHeadlessUnit returns unitName when it names a retired headless
// child whose process has not yet reached HeadlessExited; "" otherwise.
func (c *cycle) pendingRetiredHeadlessUnit(unitName string) string {
	if c == nil || c.e == nil || c.e.recordedReplay || unitName == "" {
		return ""
	}
	p := c.e.headlessProcess()
	if hs, ok := c.st.retiredHeadless[unitName]; ok {
		if p.State(hs) != HeadlessExited {
			return unitName
		}
	}
	if end, ok := c.st.endedUnits[unitName]; ok && end.Headless != nil {
		if p.State(*end.Headless) != HeadlessExited {
			return unitName
		}
	}
	return ""
}

// pendingForkUpstreamUnit returns the retired headless upstream unit name for
// in when in declares ForkFrom and that upstream unit's headless child has not
// yet reached HeadlessExited; "" otherwise.
func (c *cycle) pendingForkUpstreamUnit(in *instance) string {
	if c == nil || c.e == nil || c.e.recordedReplay {
		return ""
	}
	unitName, ok := forkUpstreamUnitName(c.st, in)
	if !ok {
		return ""
	}
	return c.pendingRetiredHeadlessUnit(unitName)
}

// isUnpersistedEphemeralUnit reports whether unitName was launched as an
// ephemeral headless session on a harness whose ephemeral mode persists no
// session rollout on disk (e.g. Codex, where EphemeralLeafForks /
// EphemeralUnresumable is true; historical pre-v0.30 Claude records with
// Ephemeral=true remain persisted on disk and return false).
func (st *runState) isUnpersistedEphemeralUnit(unitName string) bool {
	if st == nil || unitName == "" {
		return false
	}
	var hs HeadlessStartedData
	switch {
	case st.endedUnits[unitName].Headless != nil:
		hs = *st.endedUnits[unitName].Headless
	default:
		var ok bool
		if hs, ok = st.retiredHeadless[unitName]; !ok {
			return false
		}
	}
	if !hs.Ephemeral {
		return false
	}
	hl := harness.HeadlessFor(normalizeHarness(hs.Harness))
	if hl == nil {
		return false
	}
	if fk := hl.Fork(); fk != nil && fk.Meta().EphemeralLeafForks {
		return true
	}
	if res := hl.Resume(); res != nil && res.Meta().EphemeralUnresumable {
		return true
	}
	return false
}

type forkPlanKind uint8

const (
	forkPlanNone forkPlanKind = iota
	forkPlanPriorAttempt
	forkPlanUpstream
)

type forkPlan struct {
	kind      forkPlanKind
	priorUnit string
}

// resolveForkPlan decides whether the live hand-out offer claim of unit u in
// instance in is eligible to fork a prior attempt or an upstream ForkFrom
// session. Retries after LostCauseForkMCPMismatch launch fresh until the
// instance leaves the current state visit.
func (c *cycle) resolveForkPlan(in *instance, u *unit, claim string) forkPlan {
	if c == nil || c.st == nil || in == nil || u == nil || claim == "" {
		return forkPlan{}
	}
	if in.Settled || u.State != UnitHanded || len(u.Offered) == 0 || u.Offered[len(u.Offered)-1] != claim || in.ForkParityFailed {
		return forkPlan{}
	}
	if retryCand := c.retryForkCandidateUnit(in); retryCand != "" {
		if !c.st.isUnpersistedEphemeralUnit(retryCand) {
			return forkPlan{kind: forkPlanPriorAttempt, priorUnit: retryCand}
		}
		if effectiveForkFromNode(c.st, in) != nil {
			return forkPlan{kind: forkPlanUpstream}
		}
		return forkPlan{}
	}
	if effectiveForkFromNode(c.st, in) != nil {
		return forkPlan{kind: forkPlanUpstream}
	}
	return forkPlan{}
}

// collectPendingForkSourceUnits records any retired headless unit names that
// SpawnWith or previewWarmKeys should drain before resolving fork sources for
// unit u of in.
func (c *cycle) collectPendingForkSourceUnits(in *instance, u *unit, claim string, dst *map[string]bool) {
	if c == nil || c.e == nil || c.e.recordedReplay || in == nil || u == nil {
		return
	}
	add := func(name string) {
		if name == "" {
			return
		}
		if *dst == nil {
			*dst = map[string]bool{}
		}
		(*dst)[name] = true
	}
	plan := c.resolveForkPlan(in, u, claim)
	switch plan.kind {
	case forkPlanPriorAttempt:
		add(c.pendingRetiredHeadlessUnit(plan.priorUnit))
	case forkPlanUpstream:
		add(c.pendingForkUpstreamUnit(in))
	}
}

// resolveForkUpstream resolves in's effective ForkFrom upstream session and
// raw cumulative usage baseline once the upstream headless child has exited.
func (c *cycle) resolveForkUpstream(in *instance) (forkUpstream, bool) {
	if c == nil || c.headlessInert() {
		return forkUpstream{}, false
	}
	return c.resolveForkUpstreamWith(in, true)
}

// resolveForkUpstreamPreview resolves in's effective ForkFrom upstream session
// inside a read-only preview cycle without signalling any process.
func (c *cycle) resolveForkUpstreamPreview(in *instance) (forkUpstream, bool) {
	if c == nil || c.e == nil || c.e.recordedReplay {
		return forkUpstream{}, false
	}
	return c.resolveForkUpstreamWith(in, false)
}

func (c *cycle) resolveForkUpstreamWith(in *instance, allowStop bool) (forkUpstream, bool) {
	unitName, ok := forkUpstreamUnitName(c.st, in)
	if !ok {
		return forkUpstream{}, false
	}
	return c.resolveForkUnitWith(unitName, allowStop)
}

// resolveForkUnit resolves the named retired unit's headless session and raw
// cumulative usage baseline once its headless child has exited.
func (c *cycle) resolveForkUnit(unitName string) (forkUpstream, bool) {
	if c == nil || c.headlessInert() || unitName == "" {
		return forkUpstream{}, false
	}
	return c.resolveForkUnitWith(unitName, true)
}

// resolveForkUnitPreview resolves the named retired unit's headless session
// inside a read-only preview cycle without signalling any process.
func (c *cycle) resolveForkUnitPreview(unitName string) (forkUpstream, bool) {
	if c == nil || c.e == nil || c.e.recordedReplay || unitName == "" {
		return forkUpstream{}, false
	}
	return c.resolveForkUnitWith(unitName, false)
}

func (c *cycle) resolveForkUnitWith(unitName string, allowStop bool) (forkUpstream, bool) {
	end, ok := c.st.endedUnits[unitName]
	if !ok || end.Headless == nil {
		return forkUpstream{}, false
	}
	hs := *end.Headless
	var state HeadlessState
	if allowStop {
		state = pollRetiredHeadlessState(c.e.headlessProcess(), hs)
	} else {
		state = c.e.headlessProcess().State(hs)
	}
	if state != HeadlessExited {
		return forkUpstream{}, false
	}
	var reading harness.HeadlessReading
	var readOnce bool
	readStream := func() harness.HeadlessReading {
		if !readOnce && !c.e.recordedReplay && c.st.hasReadableHeadlessStream(hs) {
			reading = c.readEnrichedHeadlessStream(hs, end.Claim.Agent)
			readOnce = true
		}
		return reading
	}
	session := cmp.Or(hs.Session, end.Claim.Agent)
	if session == "" {
		session = readStream().Session
	}
	if session == "" {
		return forkUpstream{}, false
	}
	var baseline *harness.Usage
	fu, hasFU := c.st.usageUnits[unitName]
	switch {
	case hasFU && fu.HeadlessFinal && fu.CumulativeUsage != nil:
		u := *fu.CumulativeUsage
		baseline = &u
	case hasFU && fu.HeadlessFinal && fu.HasUsage && hs.ForkOf == "" && hs.ResumeOf == "":
		u := fu.Usage
		baseline = &u
	case !c.e.recordedReplay && c.st.hasReadableHeadlessStream(hs):
		r := readStream()
		if _, raw, ok := normalizeHeadlessLaunchUsage(r, hs, hs.Harness, hs.Model); ok {
			rawCopy := raw
			baseline = &rawCopy
		}
	case hasFU && fu.CumulativeUsage != nil:
		u := *fu.CumulativeUsage
		baseline = &u
	case hasFU && fu.HasUsage && hs.ForkOf == "" && hs.ResumeOf == "":
		u := fu.Usage
		baseline = &u
	}
	var initSnap harness.InitSnapshot
	if !c.e.recordedReplay && c.st.hasReadableHeadlessStream(hs) {
		if hl := harness.HeadlessFor(normalizeHarness(hs.Harness)); hl != nil && hl.Capabilities().InitMCPStatus.Supported() {
			initSnap = hl.ReadInit(hs.Out).Snapshot()
		}
	}
	if !initSnap.Observed && hasFU && fu.Init != nil && fu.Init.Observed {
		initSnap = *fu.Init
	}
	return forkUpstream{
		Unit:            unitName,
		Session:         session,
		Harness:         normalizeHarness(hs.Harness),
		Model:           hs.Model,
		Effort:          hs.Effort,
		Workspace:       hs.Workspace,
		Program:         hs.Program,
		Home:            hs.Home,
		ToolSig:         hs.ToolSig,
		CumulativeUsage: baseline,
		Init:            initSnap,
	}, true
}

func (c *cycle) resolveHeadlessProgram(target string, hl harness.Headless, env []string, verified string) string {
	if verified != "" {
		return verified
	}
	prog := cmp.Or(c.headless().bin(target), hl.EnvSpec().DefaultBin)
	return executableOn(envValue(env, "PATH"), prog)
}

type forkProbeCacheKey struct {
	target      string
	program     string
	modUnixNano int64
	size        int64
}

var forkProbeCache sync.Map // forkProbeCacheKey -> bool

// forkCheck runs a fork capability probe (a var: a test seam).
var forkCheck = runCheckCombinedIn

// forkSupportedForProgram reports whether target's fork capability is
// supported by the resolved CLI executable program (running fork.ProbeArgs
// once per binary version when ProbeArgs is non-empty).
func (c *cycle) forkSupportedForProgram(target string, fork harness.Forker, program string, env []string, dir string) bool {
	if fork == nil {
		return false
	}
	probeArgs := fork.Meta().ProbeArgs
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
		if v, ok := forkProbeCache.Load(key); ok {
			return v.(bool)
		}
	}
	argv := make([]string, 1+len(probeArgs))
	argv[0] = program
	copy(argv[1:], probeArgs)
	_, code := forkCheck(argv, env, dir)
	supported := code == 0
	if cacheable {
		forkProbeCache.Store(key, supported)
	}
	return supported
}

// forkSessionExists reports whether sessionID exists on disk in the child
// CLI's session store.
func (c *cycle) forkSessionExists(fork harness.Forker, env []string, workspace, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	if fork == nil {
		return true
	}
	if c != nil && c.e != nil && c.e.skipForkSessionVerify {
		return true
	}
	envFn := func(k string) string { return envValue(env, k) }
	return fork.SessionExists(envFn, workspace, sessionID)
}

const forkParityMinParentContext int64 = 4096

// ForkCacheStatus classifies a same-model forked headless launch's turn-1
// prompt-cache hit parity against its parent session's final context size.
type ForkCacheStatus string

const (
	ForkCacheUnchecked ForkCacheStatus = ""
	ForkCacheHit       ForkCacheStatus = "hit"
	ForkCacheMiss      ForkCacheStatus = "miss"
)

// ForkCacheWarning records a same-model forked launch whose turn-1 prompt-cache
// read fell below half its parent session's final context. It is diagnostic
// telemetry only and does not disable subsequent forking in the run.
type ForkCacheWarning struct {
	Unit               string `json:"unit,omitempty"`
	Harness            string `json:"harness"`
	Model              string `json:"model,omitempty"`
	FirstTurnCacheRead int64  `json:"firstTurnCacheRead"`
	ParentContext      int64  `json:"parentContext"`
}

func evalForkCacheParity(forkOf string, crossModel bool, baseline *harness.Usage, delta harness.Usage) (ForkCacheStatus, int64) {
	if forkOf == "" || crossModel || baseline == nil {
		return ForkCacheUnchecked, 0
	}
	if baseline.LastTurnAggregated {
		return ForkCacheUnchecked, 0
	}
	parentCtx := baseline.LastTurnContextTokens
	if parentCtx < forkParityMinParentContext {
		return ForkCacheUnchecked, 0
	}
	if delta.Model != "" && baseline.Model != "" && delta.Model != baseline.Model {
		return ForkCacheUnchecked, 0
	}
	if delta.FirstTurnInputTokens == 0 && delta.FirstTurnCacheReadTokens == 0 && delta.FirstTurnCacheWriteTokens == 0 {
		return ForkCacheUnchecked, 0
	}
	if delta.FirstTurnCacheReadTokens*2 < parentCtx {
		return ForkCacheMiss, parentCtx
	}
	if delta.FirstTurnAggregated {
		return ForkCacheUnchecked, 0
	}
	return ForkCacheHit, parentCtx
}

func (st *runState) forkCacheWarnings() []ForkCacheWarning {
	if st == nil || len(st.usageOrder) == 0 {
		return nil
	}
	var out []ForkCacheWarning
	for _, name := range st.usageOrder {
		u, ok := st.usageUnits[name]
		if !ok || u.ForkCacheStatus != ForkCacheMiss {
			continue
		}
		out = append(out, ForkCacheWarning{
			Unit:               u.Unit,
			Harness:            normalizeHarness(u.Usage.Harness),
			Model:              u.Usage.Model,
			FirstTurnCacheRead: u.Usage.FirstTurnCacheReadTokens,
			ParentContext:      u.ForkParentContext,
		})
	}
	return out
}

func forkCacheWarningsFromUnits(units []UnitUsageRow) []ForkCacheWarning {
	var out []ForkCacheWarning
	for _, u := range units {
		if u.ForkCacheStatus != ForkCacheMiss {
			continue
		}
		out = append(out, ForkCacheWarning{
			Unit:               u.UnitName,
			Harness:            normalizeHarness(u.Harness),
			Model:              u.Model,
			FirstTurnCacheRead: u.FirstTurnCacheReadTokens,
			ParentContext:      u.ForkParentContext,
		})
	}
	return out
}
