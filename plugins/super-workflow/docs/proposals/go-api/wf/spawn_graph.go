package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------- types

// GraphSpec is the initial bounded DAG returned by a SpawnGraph builder.
type GraphSpec struct {
	Nodes    []NodeSpec
	Edges    []EdgeSpec
	Meta     json.RawMessage `json:",omitempty"`
	Parallel int             `json:",omitempty"`
}

// GraphDelta is an incremental bounded DAG expansion returned by OnNodeSettled.
type GraphDelta struct {
	Nodes []NodeSpec
	Edges []EdgeSpec
}

// NodeSpec declares one node in a SpawnGraph DAG.
type NodeSpec struct {
	ID       string
	Template string
	Input    any         `json:",omitempty"`
	Tier     Tier        `json:",omitempty"`
	Family   Family      `json:",omitempty"`
	Model    string      `json:",omitempty"`
	Effort   string      `json:",omitempty"`
	Tools    *ToolPolicy `json:",omitempty"`
	Writes   []string    `json:",omitempty"`
}

// EdgeSpec declares a directed dependency edge: Node runs only after After
// succeeds.
type EdgeSpec struct {
	After string
	Node  string
}

// GraphBounds caps the total size, chain depth, and per-lineage dynamic
// expansion rounds of a SpawnGraph visit.
type GraphBounds struct {
	MaxNodes        int
	MaxDepth        int
	MaxExpandRounds int
}

// GraphNodeStatus is the closed set of node statuses exposed on GraphSnapshot.
type GraphNodeStatus string

// Node statuses on GraphSnapshot.
const (
	GraphNodePending   GraphNodeStatus = "pending"
	GraphNodeActive    GraphNodeStatus = "active"
	GraphNodeCompleted GraphNodeStatus = "completed"
	GraphNodeFailed    GraphNodeStatus = "failed"
	GraphNodeDropped   GraphNodeStatus = "dropped"
	GraphNodeCancelled GraphNodeStatus = "cancelled"
)

// GraphNodeView is the read-only view of one node in GraphSnapshot.
type GraphNodeView struct {
	ID          string
	Template    string
	Status      GraphNodeStatus
	ExpandRound int
	Tier        Tier            `json:",omitempty"`
	Family      Family          `json:",omitempty"`
	Model       string          `json:",omitempty"`
	Effort      string          `json:",omitempty"`
	Result      json.RawMessage `json:",omitempty"`
	Class       OutcomeClass    `json:",omitempty"`
	Terminal    string          `json:",omitempty"`
}

// GraphSnapshot is the pure graph-only state passed to OnNodeSettled.
type GraphSnapshot struct {
	Nodes               map[string]GraphNodeView
	Edges               []EdgeSpec
	Meta                json.RawMessage `json:",omitempty"`
	RemainingNodeBudget int
}

// SettledNode is the outcome and raw JSON result of a settled SpawnGraph node.
type SettledNode struct {
	ID                 string
	Template           string
	Result             json.RawMessage `json:",omitempty"`
	Class              OutcomeClass
	Terminal           string `json:",omitempty"`
	ExpandRound        int
	BudgetStopped      bool `json:",omitempty"`
	BudgetStoppedBelow bool `json:",omitempty"`
}

// DroppedNode is a pending node that never spawned because an upstream
// dependency failed/dropped/cancelled or sibling failure cancelled the graph.
type DroppedNode struct {
	ID          string
	Template    string
	Reason      string
	BlockedBy   string `json:",omitempty"`
	ExpandRound int
}

// GraphResult is the joined outcome of a SpawnGraph visit, read via GraphJoined.
type GraphResult struct {
	Completed   []SettledNode
	Failed      []SettledNode
	Dropped     []DroppedNode
	SourceError string `json:",omitempty"`
}

// ByID looks up a settled node (completed or failed) by node ID.
func (r GraphResult) ByID(id string) (SettledNode, bool) {
	for _, n := range r.Completed {
		if n.ID == id {
			return n, true
		}
	}
	for _, n := range r.Failed {
		if n.ID == id {
			return n, true
		}
	}
	return SettledNode{}, false
}

// DecodeNodeResult decodes a settled node's JSON result into R.
func DecodeNodeResult[R any](n SettledNode) (R, error) {
	var out R
	if len(n.Result) == 0 {
		return out, nil
	}
	err := json.Unmarshal(n.Result, &out)
	return out, err
}

// ---------------------------------------------------------------- kind & builder

type spawnGraphKind struct {
	base
	fn            any // func(Ctx) (GraphSpec, error)
	templates     map[string]*Def
	registered    []*Def // templates currently appended into owning Def.children
	bounds        GraphBounds
	parallel      int
	lease         time.Duration
	sibling       SiblingPolicy
	observes      []ObservationDesc
	onNodeSettled func(snap GraphSnapshot, settled SettledNode) (GraphDelta, error)
	join          *JoinPolicy
	met           *edgeUse
	partial       *edgeUse
	byClass       map[OutcomeClass]edgeUse
	retry         *retryData
	dispatch      []DispatchOption
	ops           kindOps
}

// SpawnGraph is a bounded runtime dynamic sub-DAG over allowlisted typed child
// templates with pure incremental expansion and a join.
type SpawnGraph[S any] struct {
	n *node
	k *spawnGraphKind
}

// NewSpawnGraph declares a bounded dynamic sub-DAG state.
func NewSpawnGraph[S any](d *Def, fn func(c Ctx) (GraphSpec, error)) *SpawnGraph[S] {
	var fnVal any
	if fn != nil {
		fnVal = fn
	}
	k := &spawnGraphKind{
		base:      base{"spawn_graph"},
		fn:        fnVal,
		templates: map[string]*Def{},
	}
	g := &SpawnGraph[S]{n: addMarker[S](d, k), k: k}
	k.ops = spawnGraphOps[S]{g}
	return g
}

func (g *SpawnGraph[S]) node() *node      { return g.n }
func (g *SpawnGraph[S]) children() []*Def { return g.k.childDefs() }

// GraphJoined reads a SpawnGraph's joined GraphResult in a downstream Compute or Route.
func GraphJoined[S any](c Ctx, g *SpawnGraph[S]) GraphResult {
	return read[GraphResult](c, "joined", g.n)
}

// To declares an edge from this state.
func (g *SpawnGraph[S]) To(target State, label string) Edge[S] {
	return edgeTo[S](g.n, target, label)
}

// Template registers an allowlisted child definition under name.
func (g *SpawnGraph[S]) Template(name string, child *Def) *SpawnGraph[S] {
	switch {
	case g.n.def.sealed:
		g.n.def.misuse(fmt.Sprintf("%s.Template(%q) after the definition was used", g.n.name, name))
		return g
	case !validGraphIdent(name):
		g.n.def.misuse(fmt.Sprintf("%s.Template(%q): invalid template name", g.n.name, name))
		return g
	case child == nil:
		g.n.def.misuse(fmt.Sprintf("%s.Template(%q): nil child definition", g.n.name, name))
		return g
	case g.k.templates[name] != nil:
		g.n.def.misuse(fmt.Sprintf("%s.Template(%q): duplicate template name", g.n.name, name))
		return g
	}
	g.k.templates[name] = child
	g.k.syncChildren(g.n.def)
	return g
}

// Templates registers multiple allowlisted child definitions in deterministic
// sorted template-name order.
func (g *SpawnGraph[S]) Templates(ts map[string]*Def) *SpawnGraph[S] {
	for _, name := range slices.Sorted(maps.Keys(ts)) {
		g.Template(name, ts[name])
	}
	return g
}

// Bounds sets the required graph size, chain depth, and per-lineage expansion bounds.
func (g *SpawnGraph[S]) Bounds(b GraphBounds) *SpawnGraph[S] {
	g.k.bounds = b
	return g
}

// Parallel sets the maximum number of concurrently active child nodes.
func (g *SpawnGraph[S]) Parallel(n int) *SpawnGraph[S] {
	g.k.parallel = n
	return g
}

// Lease sets the child instance lease time-to-live.
func (g *SpawnGraph[S]) Lease(ttl time.Duration) *SpawnGraph[S] {
	g.k.lease = ttl
	return g
}

// OnSiblingFailure sets the sibling-failure policy.
func (g *SpawnGraph[S]) OnSiblingFailure(p SiblingPolicy) *SpawnGraph[S] {
	g.k.sibling = p
	return g
}

// Observes declares the Observations read by the initial GraphSpec builder closure.
func (g *SpawnGraph[S]) Observes(os ...Reader) *SpawnGraph[S] {
	for _, o := range os {
		g.k.observes = append(g.k.observes, o.Desc())
	}
	return g
}

// OnNodeSettled registers a pure graph-only hook invoked once per settled
// non-cancelled node before newly unblocked pending nodes are spawned.
func (g *SpawnGraph[S]) OnNodeSettled(fn func(snap GraphSnapshot, settled SettledNode) (GraphDelta, error)) *SpawnGraph[S] {
	g.k.onNodeSettled = fn
	return g
}

// OnClass declares a failure-class route for initial GraphSpec builder failures.
func (g *SpawnGraph[S]) OnClass(class OutcomeClass, e Edge[S]) *SpawnGraph[S] {
	var problem string
	switch {
	case g.n.def.sealed:
		problem = "after the definition was used"
	case class == Accepted:
		problem = "accepted is not a failure"
	case class < Rejected || class > Blocked:
		problem = "unknown failure class"
	case e.e == nil:
		problem = "zero Edge"
	case e.e.from != g.n:
		problem = "edge belongs to another state"
	case e.e.to == nil || e.e.to.def != g.n.def:
		problem = "edge target must belong to the same definition"
	}
	if problem != "" {
		g.n.def.misuse(fmt.Sprintf("%s.OnClass(%s): %s", g.n.name, class, problem))
		return g
	}
	if g.k.byClass == nil {
		g.k.byClass = map[OutcomeClass]edgeUse{}
	}
	g.k.byClass[class] = e.use()
	e.e.class = class
	return g
}

// Retry sets an optional retry policy for initial GraphSpec builder failures.
func (g *SpawnGraph[S]) Retry(p RetryPolicy[S]) *SpawnGraph[S] {
	g.k.retry = p.d
	return g
}

// Join sets the join policy (AllSettled or AllOK), the met edge, and the
// partial-failure edge.
func (g *SpawnGraph[S]) Join(p JoinPolicy, met, partial Edge[S]) *SpawnGraph[S] {
	mu, pu := met.use(), partial.use()
	g.k.join, g.k.met, g.k.partial = &p, &mu, &pu
	g.n.routed = true
	return g
}

// Labels attaches composable usage labels to this SpawnGraph state, inherited
// by all states in its spawned template child instances.
func (g *SpawnGraph[S]) Labels(labels ...string) *SpawnGraph[S] {
	g.n.labels = append(g.n.labels, labels...)
	return g
}

// Dispatch sets composite dispatch hints on this SpawnGraph state (such as
// wf.ForkFrom(upstream)), inherited by agent states in its spawned template
// child instances unless overridden on the child agent itself.
func (g *SpawnGraph[S]) Dispatch(opts ...DispatchOption) *SpawnGraph[S] {
	g.k.dispatch = append(g.k.dispatch, opts...)
	return g
}

// ---------------------------------------------------------------- stepKind methods

func (k *spawnGraphKind) syncChildren(d *Def) {
	if len(k.registered) > 0 {
		rem := map[*Def]int{}
		for _, ch := range k.registered {
			rem[ch]++
		}
		kept := make([]*Def, 0, len(d.children))
		for _, ch := range d.children {
			if rem[ch] > 0 {
				rem[ch]--
				continue
			}
			kept = append(kept, ch)
		}
		d.children = kept
	}
	sorted := k.childDefs()
	d.children = append(d.children, sorted...)
	k.registered = sorted
}

func (k *spawnGraphKind) childDefs() []*Def {
	if len(k.templates) == 0 {
		return nil
	}
	names := slices.Sorted(maps.Keys(k.templates))
	out := make([]*Def, 0, len(names))
	for _, name := range names {
		if ch := k.templates[name]; ch != nil {
			out = append(out, ch)
		}
	}
	return out
}

func (k *spawnGraphKind) childFailureEdges(ch *Def, _ string) ([]*edgeData, bool, bool) {
	if !slices.Contains(k.childDefs(), ch) {
		return nil, false, false
	}
	if k.join == nil || k.met == nil || k.met.e == nil || k.partial == nil || k.partial.e == nil {
		return nil, true, true
	}
	switch k.join.kind {
	case "all_settled":
		if k.sibling == CancelSiblings {
			return []*edgeData{k.partial.e}, true, false
		}
		return []*edgeData{k.met.e}, true, false
	case "all_ok":
		return []*edgeData{k.partial.e}, true, false
	default:
		return nil, true, true
	}
}

func (k *spawnGraphKind) observations() []ObservationDesc       { return k.observes }
func (k *spawnGraphKind) outputType() reflect.Type              { return reflect.TypeFor[GraphResult]() }
func (k *spawnGraphKind) retryPolicy() *retryData               { return k.retry }
func (k *spawnGraphKind) classRoutes() map[OutcomeClass]edgeUse { return k.byClass }
func (k *spawnGraphKind) dispatchOptions() []DispatchOption     { return k.dispatch }

func (k *spawnGraphKind) view(n *node, v *StateView) {
	if len(k.dispatch) > 0 {
		v.Dispatch = hintsOf(k.dispatch).String()
	}
	v.retry(n, k.retry)
	for _, class := range sortedClasses(k.byClass) {
		v.useAs(k.byClass[class], failedUse)
	}
	for _, o := range k.observes {
		v.Observes = append(v.Observes, obsString(o))
	}
	if len(k.templates) > 0 {
		v.Templates = make(map[string]string, len(k.templates))
		for name, ch := range k.templates {
			if ch != nil {
				v.Templates[name] = ch.name
			}
		}
	}
	if k.bounds != (GraphBounds{}) {
		b := k.bounds
		v.Bounds = &b
	}
	v.ExpandHook = k.onNodeSettled != nil
	v.Parallel = k.parallel
	v.Lease = k.lease
	switch k.sibling {
	case ContinueSiblings:
		v.Sibling = "continue"
	case CancelSiblings:
		v.Sibling = "cancel"
	}
	if k.join != nil {
		v.Join = k.join.String()
	}
	if k.met != nil {
		v.use(*k.met)
	}
	if k.partial != nil {
		v.use(*k.partial)
	}
}

func (k *spawnGraphKind) triggers(n *node) []trigger {
	var out []trigger
	if k.met != nil && k.join != nil {
		out = append(out, trigger{u: *k.met, what: "join met (" + k.join.String() + ")", single: "no", why: "the join over the graph"})
	}
	if k.partial != nil && k.join != nil {
		single, why := "yes", "a node or source failure takes it"
		templates := k.childDefs()
		nodeCauses := func(w *deadEndWalk, parent DefView) []DeadEnd {
			var ds []DeadEnd
			for _, child := range templates {
				ds = append(ds, w.routesInto(childView(parent, child), func(t *node) bool { return t.kind.(*terminalKind).outcome != Success })...)
			}
			return ds
		}
		var causes func(*deadEndWalk, DefView) []DeadEnd
		switch {
		case k.join.kind == "all_settled" && k.sibling == CancelSiblings:
			single, why = "yes", "a source failure or one node failure (CancelSiblings) takes it"
			causes = nodeCauses
		case k.join.kind == "all_settled":
			single, why = "no", "only a source failure takes it under ContinueSiblings"
		default:
			causes = nodeCauses
		}
		out = append(out, trigger{u: *k.partial, what: "join partial (" + k.join.String() + ")", single: single, why: why, causes: causes})
	}
	for _, class := range sortedClasses(k.byClass) {
		out = append(out, trigger{u: k.byClass[class], what: "class " + class.String(), single: "no", why: "the SpawnGraph's own " + class.String() + " result", failure: true})
	}
	if r := k.retry; r != nil {
		for _, u := range r.exhaustedUses() {
			out = append(out, trigger{u: u, what: fmt.Sprintf("retries exhausted (%s)", r.max), single: "no", why: "every retry spent", failure: true})
		}
		if r.stalled != nil {
			out = append(out, trigger{u: *r.stalled, what: fmt.Sprintf("no progress after %d", r.noProgress), single: "no", why: "repeated identical failures", failure: true})
		}
		for _, class := range sortedClasses(r.byClass) {
			out = append(out, classTrigger(n, r.byClass[class], class, len(r.backoff[class]), ""))
		}
	}
	return out
}

func (k *spawnGraphKind) lint(n *node) []Problem {
	var out []Problem
	if k.fn == nil {
		out = append(out, n.problem(RuleBuild, "spawn graph has no builder function"))
	}
	if len(k.templates) == 0 {
		out = append(out, n.problem(RuleBuild, "spawn graph has no templates (call Template or Templates)"))
	}
	for _, name := range slices.Sorted(maps.Keys(k.templates)) {
		if !validGraphIdent(name) {
			out = append(out, n.problem(RuleBuild, "spawn graph template name %q is invalid or not lossless UTF-8", name))
		}
		ch := k.templates[name]
		if ch != nil && (ch.input == nil || ch.result == nil) {
			out = append(out, n.problem(RuleSubResultType, "spawn graph template %q (%s) does not declare its input and result types (wf.Typed)", name, ch.name))
		}
	}
	if k.bounds.MaxNodes <= 0 || k.bounds.MaxDepth <= 0 {
		out = append(out, n.problem(RuleBuild, "spawn graph needs positive Bounds (MaxNodes > 0 and MaxDepth > 0)"))
	}
	if k.bounds.MaxExpandRounds < 0 {
		out = append(out, n.problem(RuleBuild, "spawn graph MaxExpandRounds cannot be negative"))
	}
	switch {
	case k.join == nil:
		out = append(out, n.problem(RuleMapJoin, "spawn graph has no join policy (call Join)"))
	case k.join.kind != "all_settled" && k.join.kind != "all_ok":
		out = append(out, n.problem(RuleMapJoin, "spawn graph Join only supports AllSettled or AllOK, got %s", k.join))
	case k.met == nil || k.met.e == nil || k.partial == nil || k.partial.e == nil || k.partial.e == k.met.e:
		out = append(out, n.problem(RuleMapPartialFailure, "spawn graph needs distinct met and partial join edges"))
	}
	out = append(out, lintCompositeDispatch(n, k.dispatch)...)
	return out
}

func (k *spawnGraphKind) execute(c *cycle, in *instance, n *node) error {
	return execOps(k.ops, k.base, c, in, n)
}

// ---------------------------------------------------------------- runtime ops

type spawnGraphOps[S any] struct{ g *SpawnGraph[S] }

func (o spawnGraphOps[S]) execute(c *cycle, in *instance, n *node) error {
	k := o.g.k
	delete(c.turnWaitingMaps, in.ID)
	if k.met == nil || k.partial == nil || k.join == nil {
		return c.fail(in, n, Blocked, []string{"spawn graph has no join"}, "")
	}

	// 1. Handle halted/budget-stopped active children (mirror mapOps.execute).
	kids := c.entryKids(in, n)
	for _, ch := range kids {
		switch {
		case ch.Phase == phaseHalted && !ch.Settled && !ch.exhaustionHalt() && !ch.offerOpen():
			return c.settleChild(in, ch, Blocked)
		case ch.BudgetStopped && !ch.Settled:
			return c.settleChild(in, ch, Unavailable)
		}
	}

	// 2. Initial admission if no Round 0 GraphExpanded exists yet for this entry.
	entry := in.Visits[n.name]
	g := in.Graphs[n.name]
	if g == nil || g.Entry != entry || !g.Admitted {
		done, err := o.admitInitial(c, in, n, entry)
		if err != nil || done {
			return err
		}
		g = in.Graphs[n.name]
	}

	// 3. Run OnNodeSettled BEFORE spawning newly unblocked pending nodes.
	if k.onNodeSettled != nil && g != nil {
		kids = c.entryKids(in, n)
		byChild := childrenByKey(kids)
		for _, id := range slices.Clone(g.Order) {
			ch := byChild[id]
			if ch == nil || !ch.Settled || ch.Cancelled || g.Handled[id] {
				continue
			}
			settled := o.settledNode(c, g, ch)
			snap := o.snapshot(c, in, g, byChild)
			delta, err := k.onNodeSettled(snap, settled)
			if err != nil {
				class := Refused
				if errors.Is(err, ErrUnavailable) {
					class = Unavailable
				}
				return o.failParent(c, in, n, class, []string{"onNodeSettled " + id + ": " + err.Error()})
			}
			records, err := o.validateBatch(c, in, g, byChild, delta.Nodes, delta.Edges, settled.ExpandRound+1, true)
			if err != nil {
				return o.failParent(c, in, n, Refused, []string{err.Error()})
			}
			if err := c.emit(in, JournalGraphExpanded, 0, GraphExpandedData{
				State:   n.name,
				Entry:   entry,
				Round:   settled.ExpandRound + 1,
				Trigger: settled.ID,
				Nodes:   records,
				Edges:   delta.Edges,
			}); err != nil {
				return err
			}
			g = in.Graphs[n.name]
			kids = c.entryKids(in, n)
			byChild = childrenByKey(kids)
		}
	}

	// 4. Propagate JournalGraphNodeDropped for blocked pending nodes and handle CancelSiblings.
	kids = c.entryKids(in, n)
	byChild := childrenByKey(kids)
	status := nodeStatuses(g, byChild)
	for changed := true; changed; {
		changed = false
		for _, id := range g.Order {
			if status[id] != GraphNodePending {
				continue
			}
			blocker := failingUpstream(g, status, id)
			if blocker == "" {
				continue
			}
			ns := g.Nodes[id]
			reason := fmt.Sprintf("upstream node %s did not succeed (%s)", blocker, status[blocker])
			if err := c.emit(in, JournalGraphNodeDropped, 0, GraphNodeDroppedData{
				State:       n.name,
				Entry:       entry,
				NodeID:      id,
				Template:    ns.Template,
				Reason:      reason,
				BlockedBy:   blocker,
				ExpandRound: ns.ExpandRound,
			}); err != nil {
				return err
			}
			status[id] = GraphNodeDropped
			changed = true
		}
	}

	active, failedCount, droppedCount, cancelledCount := countGraphNodes(g, byChild, status)
	stop := k.sibling == CancelSiblings && failedCount > 0
	if stop {
		cancelledAny := false
		for _, ch := range active {
			if err := c.cancelTree(in, ch); err != nil {
				return err
			}
			status[ch.Key] = GraphNodeCancelled
			cancelledAny = true
		}
		for _, id := range g.Order {
			if status[id] != GraphNodePending {
				continue
			}
			ns := g.Nodes[id]
			if err := c.emit(in, JournalGraphNodeDropped, 0, GraphNodeDroppedData{
				State:       n.name,
				Entry:       entry,
				NodeID:      id,
				Template:    ns.Template,
				Reason:      "sibling failure policy CancelSiblings",
				ExpandRound: ns.ExpandRound,
			}); err != nil {
				return err
			}
			status[id] = GraphNodeDropped
		}
		if cancelledAny {
			return nil
		}
		kids = c.entryKids(in, n)
		byChild = childrenByKey(kids)
		active, failedCount, droppedCount, cancelledCount = countGraphNodes(g, byChild, status)
	}

	// 5. Evaluate Join (AllSettled / AllOK).
	pendingCount := 0
	succCount := 0
	for _, id := range g.Order {
		switch status[id] {
		case GraphNodePending:
			pendingCount++
		case GraphNodeCompleted:
			succCount++
		}
	}
	settledAll := len(active) == 0 && pendingCount == 0

	var take *edgeUse
	switch k.join.kind {
	case "all_settled":
		switch {
		case stop && settledAll:
			take = k.partial
		case settledAll:
			take = k.met
			if failedCount > 0 || droppedCount > 0 || cancelledCount > 0 {
				var missing []string
				for _, id := range g.Order {
					switch status[id] {
					case GraphNodeFailed:
						ch := byChild[id]
						missing = append(missing, id+" ("+ch.Class.String()+")")
					case GraphNodeDropped:
						missing = append(missing, id+" (dropped)")
					case GraphNodeCancelled:
						missing = append(missing, id+" (cancelled)")
					}
				}
				d := DegradedData{
					Unit:   c.st.qualified(in),
					Kind:   DegradedJoin,
					Cause:  fmt.Sprintf("%d of %d nodes; missing %s", succCount, len(g.Order), joinComma(missing)),
					Action: "joined: " + k.met.e.label,
				}
				if err := c.emit(in, JournalDegraded, 0, d); err != nil {
					return err
				}
			}
		}
	case "all_ok":
		switch {
		case (failedCount > 0 || droppedCount > 0 || cancelledCount > 0) && (stop || settledAll):
			take = k.partial
		case settledAll:
			take = k.met
		}
	default:
		return o.failParent(c, in, n, Blocked, []string{fmt.Sprintf("unknown join policy %q", k.join.kind)})
	}

	if take != nil {
		res := buildGraphResult(g, byChild, status)
		raw, err := json.Marshal(res)
		if err != nil {
			return o.failParent(c, in, n, Refused, []string{"graph join result is not JSON: " + err.Error()})
		}
		plan, err := c.planOf(in, *take, raw)
		if err != nil {
			return o.haltParent(c, in, err.Error())
		}
		return c.emit(in, JournalAccepted, Accepted, AcceptedData{Output: raw, Computed: true, Plan: plan})
	}

	// 6. Spawn ready pending nodes respecting Parallel, Writes, and entryLocked.
	held := make([][]string, 0, len(active))
	for _, ch := range active {
		if ns := g.Nodes[ch.Key]; ns != nil && len(ns.Writes) > 0 {
			held = append(held, ns.Writes)
		}
	}
	parallel := k.parallel
	if g != nil && g.Parallel > 0 {
		parallel = g.Parallel
	}
	spawnedAny := false
	for _, id := range g.Order {
		if parallel > 0 && len(active) >= parallel {
			break
		}
		if status[id] != GraphNodePending || !allUpstreamsCompleted(g, status, id) {
			continue
		}
		ns := g.Nodes[id]
		tmpl := k.templates[ns.Template]
		if tmpl == nil {
			return o.failParent(c, in, n, Blocked, []string{fmt.Sprintf("unknown template %q for node %q", ns.Template, id)})
		}
		if overlapsAny(ns.Writes, held) || c.entryLocked(tmpl) {
			continue
		}
		childID := mapChildID(in, n, id, 1)
		if err := c.emit(in, JournalChildSpawned, 0, ChildSpawnedData{
			ID:     childID,
			Def:    tmpl.name,
			State:  n.name,
			Key:    id,
			Input:  ns.Input,
			Tier:   ns.Tier,
			Family: ns.Family,
			Model:  ns.Model,
			Effort: ns.Effort,
			Tools:  cloneToolPolicyPtr(ns.Tools),
		}); err != nil {
			return err
		}
		active = append(active, c.st.insts[childID])
		if len(ns.Writes) > 0 {
			held = append(held, ns.Writes)
		}
		spawnedAny = true
	}
	if c.st.turn != nil && !spawnedAny && len(active) > 0 {
		if c.turnWaitingMaps == nil {
			c.turnWaitingMaps = map[string]int64{}
		}
		c.turnWaitingMaps[in.ID] = in.arrivalSeq
	}
	return nil
}

func (o spawnGraphOps[S]) admitInitial(c *cycle, in *instance, n *node, entry int) (done bool, err error) {
	k := o.g.k
	descs, err := c.bindDescs(in, k.observes)
	if err != nil {
		return true, o.handleInitFailure(c, in, n, Blocked, err.Error())
	}
	for _, d := range descs {
		od, err := c.readObs(in, d, "spawn_graph", true)
		if err != nil {
			return true, err
		}
		switch {
		case od.Unavailable:
			return true, o.handleInitFailure(c, in, n, Unavailable, od.Error)
		case od.Error != "":
			return true, o.handleInitFailure(c, in, n, Refused, od.Error)
		}
	}
	ctx, err := c.ctx(in, k.observes...)
	if err != nil {
		return true, o.handleInitFailure(c, in, n, Blocked, err.Error())
	}
	fn, _ := k.fn.(func(Ctx) (GraphSpec, error))
	if fn == nil {
		return true, c.fail(in, n, Blocked, []string{"spawn graph has no builder function"}, "")
	}
	spec, ferr := fn(ctx)
	switch {
	case ctx.blocked:
		berr := ctx.blockedErr()
		class := Blocked
		if errors.Is(berr, ErrUnavailable) {
			class = Unavailable
		}
		return true, o.handleInitFailure(c, in, n, class, berr.Error())
	case ferr != nil:
		class := Refused
		if errors.Is(ferr, ErrUnavailable) {
			class = Unavailable
		}
		return true, o.handleInitFailure(c, in, n, class, ferr.Error())
	}
	if len(spec.Meta) > 0 && !json.Valid(spec.Meta) {
		return true, c.fail(in, n, Refused, []string{"spawn graph Meta is not valid JSON"}, "invalid meta")
	}
	records, err := o.validateBatch(c, in, nil, nil, spec.Nodes, spec.Edges, 0, false)
	if err != nil {
		return true, c.fail(in, n, Refused, []string{err.Error()}, err.Error())
	}
	parallel := 0
	if spec.Parallel > 0 {
		parallel = spec.Parallel
	}
	if err := c.emit(in, JournalGraphExpanded, 0, GraphExpandedData{
		State:    n.name,
		Entry:    entry,
		Round:    0,
		Meta:     spec.Meta,
		Parallel: parallel,
		Nodes:    records,
		Edges:    spec.Edges,
	}); err != nil {
		return true, err
	}
	return false, nil
}

func (o spawnGraphOps[S]) handleInitFailure(c *cycle, in *instance, n *node, class OutcomeClass, msg string) error {
	k := o.g.k
	if _, hasOwn := ownClassRoute(n, class); hasOwn || (k.retry != nil && class != Blocked) {
		return c.fail(in, n, class, []string{msg}, msg)
	}
	if k.partial == nil {
		return c.fail(in, n, class, []string{msg}, msg)
	}
	raw, err := json.Marshal(GraphResult{SourceError: msg})
	if err != nil {
		return c.fail(in, n, Refused, []string{"graph source error is not JSON: " + err.Error()}, "")
	}
	plan, err := c.planOf(in, *k.partial, raw)
	if err != nil {
		return c.halt(in, err.Error())
	}
	return c.emit(in, JournalAccepted, Accepted, AcceptedData{Output: raw, Computed: true, Plan: plan})
}

func (o spawnGraphOps[S]) validateBatch(
	c *cycle,
	in *instance,
	existing *graphState,
	byChild map[string]*instance,
	nodes []NodeSpec,
	edges []EdgeSpec,
	expandRound int,
	isDelta bool,
) ([]GraphNodeRecord, error) {
	k := o.g.k
	if k.bounds.MaxNodes <= 0 || k.bounds.MaxDepth <= 0 || k.bounds.MaxExpandRounds < 0 {
		return nil, fmt.Errorf("spawn graph has invalid bounds %+v", k.bounds)
	}
	if isDelta && (len(nodes) > 0 || len(edges) > 0) && expandRound > k.bounds.MaxExpandRounds {
		return nil, fmt.Errorf("spawn graph expand round %d exceeds MaxExpandRounds (%d)", expandRound, k.bounds.MaxExpandRounds)
	}
	existingCount := 0
	if existing != nil {
		existingCount = len(existing.Nodes)
	}
	if existingCount+len(nodes) > k.bounds.MaxNodes {
		return nil, fmt.Errorf("spawn graph node count %d exceeds MaxNodes (%d)", existingCount+len(nodes), k.bounds.MaxNodes)
	}

	allNodes := map[string]bool{}
	if existing != nil {
		for id := range existing.Nodes {
			allNodes[id] = true
		}
	}
	newNodes := map[string]bool{}
	records := make([]GraphNodeRecord, 0, len(nodes))
	for _, ns := range nodes {
		if !validGraphIdent(ns.ID) {
			return nil, fmt.Errorf("spawn graph node has invalid id %q", ns.ID)
		}
		if allNodes[ns.ID] {
			return nil, fmt.Errorf("spawn graph duplicate node id %q", ns.ID)
		}
		allNodes[ns.ID] = true
		newNodes[ns.ID] = true

		if !validGraphIdent(ns.Template) {
			return nil, fmt.Errorf("spawn graph node %q has invalid template name %q", ns.ID, ns.Template)
		}
		tmpl := k.templates[ns.Template]
		if tmpl == nil {
			return nil, fmt.Errorf("spawn graph node %q references unknown template %q", ns.ID, ns.Template)
		}
		if ns.Tier != "" && !slices.Contains(dispatchTiers, ns.Tier) {
			return nil, fmt.Errorf("spawn graph node %q has invalid tier %q", ns.ID, ns.Tier)
		}
		if ns.Family != "" {
			if why := familyProblem(ns.Family); why != "" {
				return nil, fmt.Errorf("spawn graph node %q: %s", ns.ID, why)
			}
		}
		if ns.Model != "" {
			if why := validateModelName(ns.Model); why != "" {
				return nil, fmt.Errorf("spawn graph node %q has invalid model %q: %s", ns.ID, ns.Model, why)
			}
		}
		if ns.Effort != "" && !slices.Contains(dispatchEfforts, ns.Effort) {
			return nil, fmt.Errorf("spawn graph node %q has invalid effort %q (want one of low, medium, high, xhigh, max)", ns.ID, ns.Effort)
		}
		var nodeTools *ToolPolicy
		if ns.Tools != nil {
			if why := validateToolPolicy(*ns.Tools, true); why != "" {
				return nil, fmt.Errorf("spawn graph node %q tools: %s", ns.ID, why)
			}
			if !ns.Tools.IsZero() {
				tp := ns.Tools.clone()
				nodeTools = &tp
			}
		}
		portableInput, err := validateNodeInput(c, in, ns, tmpl)
		if err != nil {
			return nil, err
		}
		records = append(records, GraphNodeRecord{
			ID:          ns.ID,
			Template:    ns.Template,
			Input:       portableInput,
			Tier:        ns.Tier,
			Family:      ns.Family,
			Model:       ns.Model,
			Effort:      ns.Effort,
			Tools:       nodeTools,
			Writes:      slices.Clone(ns.Writes),
			ExpandRound: expandRound,
		})
	}

	seenEdges := make(map[EdgeSpec]bool)
	if existing != nil {
		for _, e := range existing.Edges {
			seenEdges[e] = true
		}
	}
	for _, e := range edges {
		if !validGraphIdent(e.After) || !validGraphIdent(e.Node) {
			return nil, fmt.Errorf("spawn graph edge %+v has invalid endpoint", e)
		}
		if !allNodes[e.After] {
			return nil, fmt.Errorf("spawn graph edge After %q does not exist", e.After)
		}
		if !allNodes[e.Node] {
			return nil, fmt.Errorf("spawn graph edge Node %q does not exist", e.Node)
		}
		if e.After == e.Node {
			return nil, fmt.Errorf("spawn graph edge %q -> %q forms a self-cycle", e.After, e.Node)
		}
		if seenEdges[e] {
			return nil, fmt.Errorf("spawn graph duplicate edge %q -> %q", e.After, e.Node)
		}
		seenEdges[e] = true
		if isDelta && !newNodes[e.Node] {
			ns := existing.Nodes[e.Node]
			if ns == nil || ns.Dropped || byChild[e.Node] != nil {
				return nil, fmt.Errorf("spawn graph edge targets non-pending node %q", e.Node)
			}
		}
	}

	// Verify acyclicity and MaxDepth across the full graph (existing + delta).
	adj := map[string][]string{}
	inDeg := map[string]int{}
	for id := range allNodes {
		inDeg[id] = 0
	}
	addEdge := func(e EdgeSpec) {
		adj[e.After] = append(adj[e.After], e.Node)
		inDeg[e.Node]++
	}
	if existing != nil {
		for _, e := range existing.Edges {
			addEdge(e)
		}
	}
	for _, e := range edges {
		addEdge(e)
	}

	depth := map[string]int{}
	var queue []string
	for id := range allNodes {
		if inDeg[id] == 0 {
			depth[id] = 1
			queue = append(queue, id)
		}
	}
	slices.Sort(queue)
	visited := 0
	maxDepth := 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		visited++
		if depth[u] > maxDepth {
			maxDepth = depth[u]
		}
		for _, v := range adj[u] {
			if depth[u]+1 > depth[v] {
				depth[v] = depth[u] + 1
			}
			inDeg[v]--
			if inDeg[v] == 0 {
				queue = append(queue, v)
			}
		}
	}
	if visited != len(allNodes) {
		return nil, errors.New("spawn graph contains a dependency cycle")
	}
	if maxDepth > k.bounds.MaxDepth {
		return nil, fmt.Errorf("spawn graph chain depth %d exceeds MaxDepth (%d)", maxDepth, k.bounds.MaxDepth)
	}
	return records, nil
}

func validateNodeInput(c *cycle, in *instance, ns NodeSpec, tmpl *Def) (json.RawMessage, error) {
	inType := tmpl.input
	enums := append(slices.Clone(tmpl.enums), in.def.enums...)
	var portable json.RawMessage
	switch v := ns.Input.(type) {
	case nil:
		zeroVal := reflect.Zero(inType).Interface()
		var err error
		portable, err = c.marshalPathValue(in, zeroVal)
		if err != nil {
			return nil, fmt.Errorf("spawn graph node %q input is not JSON: %w", ns.ID, err)
		}
	case json.RawMessage:
		if !json.Valid(v) {
			return nil, fmt.Errorf("spawn graph node %q input is not valid JSON", ns.ID)
		}
		resolved, err := c.decodeOwnedPathValues(v)
		if err != nil {
			return nil, fmt.Errorf("spawn graph node %q input: %w", ns.ID, err)
		}
		dst := reflect.New(inType)
		dec := json.NewDecoder(bytes.NewReader(resolved))
		if inType.Kind() == reflect.Struct {
			dec.DisallowUnknownFields()
		}
		if err := dec.Decode(dst.Interface()); err != nil {
			return nil, fmt.Errorf("spawn graph node %q input does not match template %q (%s): %w", ns.ID, ns.Template, inType, err)
		}
		if err := validateEnums(dst.Elem(), enums, "input", resolved); err != nil {
			return nil, fmt.Errorf("spawn graph node %q input: %w", ns.ID, err)
		}
		if err := validatePatterns(dst.Elem(), "input"); err != nil {
			return nil, fmt.Errorf("spawn graph node %q input: %w", ns.ID, err)
		}
		portable, err = c.marshalPathValue(in, dst.Elem().Interface())
		if err != nil {
			return nil, fmt.Errorf("spawn graph node %q input is not JSON: %w", ns.ID, err)
		}
		return portable, nil
	default:
		rt := reflect.TypeOf(v)
		if !rt.AssignableTo(inType) {
			return nil, fmt.Errorf("spawn graph node %q input type %s does not match template %q input %s", ns.ID, rt, ns.Template, inType)
		}
		var err error
		portable, err = c.marshalPathValue(in, v)
		if err != nil {
			return nil, fmt.Errorf("spawn graph node %q input is not JSON: %w", ns.ID, err)
		}
	}

	resolved, err := c.decodeOwnedPathValues(portable)
	if err != nil {
		return nil, fmt.Errorf("spawn graph node %q input: %w", ns.ID, err)
	}
	dst := reflect.New(inType)
	if err := json.Unmarshal(resolved, dst.Interface()); err != nil {
		return nil, fmt.Errorf("spawn graph node %q input does not match template %q (%s): %w", ns.ID, ns.Template, inType, err)
	}
	if err := validateEnums(dst.Elem(), enums, "input", resolved); err != nil {
		return nil, fmt.Errorf("spawn graph node %q input: %w", ns.ID, err)
	}
	if err := validatePatterns(dst.Elem(), "input"); err != nil {
		return nil, fmt.Errorf("spawn graph node %q input: %w", ns.ID, err)
	}
	return portable, nil
}

func (o spawnGraphOps[S]) settledNode(c *cycle, g *graphState, ch *instance) SettledNode {
	res := ch.Result
	if len(res) > 0 {
		if decoded, err := c.decodeOwnedPathValues(res); err == nil {
			res = decoded
		}
	}
	ns := g.Nodes[ch.Key]
	var tmpl string
	var round int
	if ns != nil {
		tmpl = ns.Template
		round = ns.ExpandRound
	}
	return SettledNode{
		ID:                 ch.Key,
		Template:           tmpl,
		Result:             res,
		Class:              ch.Class,
		Terminal:           ch.Terminal,
		ExpandRound:        round,
		BudgetStopped:      ch.BudgetStopped,
		BudgetStoppedBelow: ch.BudgetStoppedBelow,
	}
}

func (o spawnGraphOps[S]) snapshot(c *cycle, in *instance, g *graphState, byChild map[string]*instance) GraphSnapshot {
	status := nodeStatuses(g, byChild)
	nodes := make(map[string]GraphNodeView, len(g.Nodes))
	for id, ns := range g.Nodes {
		view := GraphNodeView{
			ID:          id,
			Template:    ns.Template,
			Status:      status[id],
			ExpandRound: ns.ExpandRound,
			Tier:        ns.Tier,
			Family:      ns.Family,
			Model:       ns.Model,
			Effort:      ns.Effort,
		}
		if ch := byChild[id]; ch != nil && ch.Settled {
			res := ch.Result
			if len(res) > 0 {
				if decoded, err := c.decodeOwnedPathValues(res); err == nil {
					res = decoded
				}
			}
			view.Result = res
			view.Class = ch.Class
			view.Terminal = ch.Terminal
		}
		nodes[id] = view
	}
	remaining := o.g.k.bounds.MaxNodes - len(g.Nodes)
	if remaining < 0 {
		remaining = 0
	}
	return GraphSnapshot{
		Nodes:               nodes,
		Edges:               slices.Clone(g.Edges),
		Meta:                slices.Clone(g.Meta),
		RemainingNodeBudget: remaining,
	}
}

func (o spawnGraphOps[S]) failParent(c *cycle, in *instance, n *node, class OutcomeClass, reasons []string) error {
	for _, ch := range c.entryKids(in, n) {
		if !ch.Settled {
			if err := c.cancelTree(in, ch); err != nil {
				return err
			}
		}
	}
	return c.fail(in, n, class, reasons, "")
}

func (o spawnGraphOps[S]) haltParent(c *cycle, in *instance, why string) error {
	if n := in.node(); n != nil {
		for _, ch := range c.entryKids(in, n) {
			if !ch.Settled {
				if err := c.cancelTree(in, ch); err != nil {
					return err
				}
			}
		}
	}
	return c.halt(in, why)
}

func childrenByKey(kids []*instance) map[string]*instance {
	out := make(map[string]*instance, len(kids))
	for _, ch := range kids {
		out[ch.Key] = ch
	}
	return out
}

func nodeStatuses(g *graphState, byChild map[string]*instance) map[string]GraphNodeStatus {
	out := make(map[string]GraphNodeStatus, len(g.Nodes))
	for id, ns := range g.Nodes {
		ch := byChild[id]
		switch {
		case ns.Dropped:
			out[id] = GraphNodeDropped
		case ch == nil:
			out[id] = GraphNodePending
		case !ch.Settled:
			out[id] = GraphNodeActive
		case ch.Cancelled:
			out[id] = GraphNodeCancelled
		case successful(ch):
			out[id] = GraphNodeCompleted
		default:
			out[id] = GraphNodeFailed
		}
	}
	return out
}

func failingUpstream(g *graphState, status map[string]GraphNodeStatus, id string) string {
	for _, e := range g.Edges {
		if e.Node != id {
			continue
		}
		switch status[e.After] {
		case GraphNodeFailed, GraphNodeDropped, GraphNodeCancelled:
			return e.After
		}
	}
	return ""
}

func allUpstreamsCompleted(g *graphState, status map[string]GraphNodeStatus, id string) bool {
	for _, e := range g.Edges {
		if e.Node == id && status[e.After] != GraphNodeCompleted {
			return false
		}
	}
	return true
}

func countGraphNodes(g *graphState, byChild map[string]*instance, status map[string]GraphNodeStatus) (active []*instance, failed, dropped, cancelled int) {
	for _, id := range g.Order {
		switch status[id] {
		case GraphNodeActive:
			active = append(active, byChild[id])
		case GraphNodeFailed:
			failed++
		case GraphNodeDropped:
			dropped++
		case GraphNodeCancelled:
			cancelled++
		}
	}
	return active, failed, dropped, cancelled
}

func buildGraphResult(g *graphState, byChild map[string]*instance, status map[string]GraphNodeStatus) GraphResult {
	var res GraphResult
	for _, id := range g.Order {
		ns := g.Nodes[id]
		ch := byChild[id]
		switch status[id] {
		case GraphNodeCompleted:
			res.Completed = append(res.Completed, SettledNode{
				ID:                 id,
				Template:           ns.Template,
				Result:             ch.Result,
				Class:              ch.Class,
				Terminal:           ch.Terminal,
				ExpandRound:        ns.ExpandRound,
				BudgetStopped:      ch.BudgetStopped,
				BudgetStoppedBelow: ch.BudgetStoppedBelow,
			})
		case GraphNodeFailed:
			res.Failed = append(res.Failed, SettledNode{
				ID:                 id,
				Template:           ns.Template,
				Result:             ch.Result,
				Class:              ch.Class,
				Terminal:           ch.Terminal,
				ExpandRound:        ns.ExpandRound,
				BudgetStopped:      ch.BudgetStopped,
				BudgetStoppedBelow: ch.BudgetStoppedBelow,
			})
		case GraphNodeDropped:
			res.Dropped = append(res.Dropped, DroppedNode{
				ID:          id,
				Template:    ns.Template,
				Reason:      ns.DropReason,
				BlockedBy:   ns.BlockedBy,
				ExpandRound: ns.ExpandRound,
			})
		case GraphNodeCancelled:
			res.Dropped = append(res.Dropped, DroppedNode{
				ID:          id,
				Template:    ns.Template,
				Reason:      "cancelled by sibling failure policy",
				ExpandRound: ns.ExpandRound,
			})
		}
	}
	return res
}

func joinComma(xs []string) string {
	var b strings.Builder
	for i, x := range xs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(x)
	}
	return b.String()
}

func validGraphIdent(s string) bool {
	return !(s == "" || s == "." || s == ".." || hasControlByte(s) || !utf8.ValidString(s) || strings.TrimSpace(s) == "")
}
