package wf

type failureEdge struct {
	edge *edgeData
	role string
}

// reachableTerminals returns the names of delivered (Success/Partial) and
// non-delivered (Stopped/Stalled) terminals in d reachable from d's entry state
// over eligible non-unreachable edges.
func reachableTerminals(d *Def, seen map[*Def]bool) (delivered, stopped map[string]bool) {
	if d == nil || seen[d] {
		return nil, nil
	}
	d.seal()
	if len(d.nodes) == 0 {
		return nil, nil
	}
	seen[d] = true
	defer delete(seen, d)

	start := d.nodes[0]
	visited := map[*node]bool{start: true}
	queue := []*node{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if t, ok := cur.kind.(*terminalKind); ok {
			if t.outcome.Delivered() {
				if delivered == nil {
					delivered = map[string]bool{}
				}
				delivered[cur.name] = true
			} else {
				if stopped == nil {
					stopped = map[string]bool{}
				}
				stopped[cur.name] = true
			}
			continue
		}
		for _, e := range cur.kind.continuationEdges(cur, seen) {
			if e == nil || e.to == nil || e.to.def != d || e.unreachable || visited[e.to] {
				continue
			}
			visited[e.to] = true
			queue = append(queue, e.to)
		}
	}
	return delivered, stopped
}

func childCanReachDelivered(d *Def) bool {
	delivered, _ := reachableTerminals(d, map[*Def]bool{})
	return len(delivered) > 0
}

// canDeliverStates returns the set of nodes in d that have at least one path
// (over eligible non-unreachable edges) to a delivered terminal
// (Success/Partial) or a child stop that every hosting parent node handles
// without dooming the run.
func canDeliverStates(d *Def, ancestors []*Def) map[*node]bool {
	if d == nil {
		return nil
	}
	d.seal()

	var parent *Def
	var parentOK map[*node]bool
	if len(ancestors) > 0 {
		parent = ancestors[len(ancestors)-1]
		parent.seal()
		parentOK = canDeliverStates(parent, ancestors[:len(ancestors)-1])
	}

	canDeliver := make(map[*node]bool, len(d.nodes))
	preds := make(map[*node][]*node, len(d.nodes))
	seen := make(map[*Def]bool, len(ancestors)+1)
	seen[d] = true
	for _, anc := range ancestors {
		if anc != nil {
			seen[anc] = true
		}
	}
	for _, n := range d.nodes {
		for _, e := range n.kind.continuationEdges(n, seen) {
			if e == nil || e.to == nil || e.to.def != d || e.unreachable {
				continue
			}
			preds[e.to] = append(preds[e.to], n)
		}
	}

	var queue []*node
	seed := func(n *node) {
		if !canDeliver[n] {
			canDeliver[n] = true
			queue = append(queue, n)
		}
	}

	for _, n := range d.nodes {
		t, ok := n.kind.(*terminalKind)
		if !ok {
			continue
		}
		if t.outcome.Delivered() {
			seed(n)
			continue
		}
		if parent != nil && parentHandlesChildStop(parent, parentOK, d, n.name) {
			seed(n)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, p := range preds[cur] {
			seed(p)
		}
	}

	return canDeliver
}

func parentHandlesChildStop(parent *Def, parentOK map[*node]bool, child *Def, termName string) bool {
	anyHost := false
	for _, pn := range parent.nodes {
		edges, hosted, unmapped := pn.kind.childFailureEdges(child, termName)
		if !hosted {
			continue
		}
		anyHost = true
		if unmapped || len(edges) == 0 {
			return false
		}
		for _, pe := range edges {
			if pe == nil || pe.to == nil || pe.to.def != parent || pe.unreachable || !parentOK[pe.to] {
				return false
			}
		}
	}
	return anyHost
}

func agentFailureEdges(n *node, r *retryData) []failureEdge {
	var out []failureEdge
	seen := map[*edgeData]bool{}
	add := func(e *edgeData, role string) {
		if e == nil || seen[e] {
			return
		}
		seen[e] = true
		out = append(out, failureEdge{edge: e, role: role})
	}
	for _, u := range r.exhaustedUses() {
		add(u.e, "exhausted")
	}
	if r.stalled != nil {
		add(r.stalled.e, "stalled")
	}
	for _, class := range sortedClasses(r.byClass) {
		add(r.byClass[class].e, "on "+class.String())
	}
	for _, class := range sortedClasses(n.defaults) {
		add(n.defaults[class].e, "default "+class.String()+" route")
	}
	return out
}

// ruleAgentRecovery is RuleAgentRecovery: an agent state that opts out of
// coordinator recovery via GraphRecovery() (or deprecated NoRecovery()) must
// route every reachable failure edge to a dedicated non-terminal recovery or
// fallback state that can still deliver (Success/Partial), or to a
// parent-handled child stop.
func ruleAgentRecovery(c *lintCtx) []Problem {
	hasGraphRecovery := false
	for _, n := range c.d.nodes {
		if _, ok := n.kind.(*agentKind); !ok {
			continue
		}
		if r := retryOf(n); r != nil && r.graphRecovery {
			hasGraphRecovery = true
			break
		}
	}
	if !hasGraphRecovery {
		return nil
	}

	canDeliver := canDeliverStates(c.d, c.ancestors)
	var out []Problem
	for _, n := range c.d.nodes {
		if _, ok := n.kind.(*agentKind); !ok {
			continue
		}
		r := retryOf(n)
		if r == nil || !r.graphRecovery {
			continue
		}
		for _, fe := range agentFailureEdges(n, r) {
			e := fe.edge
			if e == nil || e.to == nil || e.to.def != c.d || e.unreachable {
				continue
			}
			t, isTerm := e.to.kind.(*terminalKind)
			switch {
			case e.to == n:
				out = append(out, n.problem(RuleAgentRecovery,
					"failure edge %q (%s) targets %s itself with GraphRecovery(); route to a dedicated recovery state or remove GraphRecovery() to keep coordinator recovery",
					e.label, fe.role, n.name))
			case isTerm && t.outcome.Delivered():
				out = append(out, n.problem(RuleAgentRecovery,
					"failure edge %q (%s) -> %s jumps directly to %s terminal without a recovery step (GraphRecovery() disables coordinator recovery); route through a non-terminal recovery/fallback state, or remove GraphRecovery() to keep coordinator recovery",
					e.label, fe.role, e.to.name, t.outcome))
			case !canDeliver[e.to]:
				out = append(out, n.problem(RuleAgentRecovery,
					"failure edge %q (%s) -> %s ends at a stop without recovery (GraphRecovery() disables coordinator recovery); route to a non-terminal recovery/fallback state, handle the child stop in a parent Sub/Map/SpawnGraph, or remove GraphRecovery() to keep coordinator recovery",
					e.label, fe.role, e.to.name))
			}
		}
	}
	return out
}
