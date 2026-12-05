package wf

import (
	"fmt"
	"strings"
)

// ruleLateRefusal is RuleLateRefusal, a note: a command or compute state
// that judges after an agent's turn has ended, and whose refusal can only end
// the run.
//
// It fires on a state J when all of these hold:
//   - J is a command, or a compute in a definition whose automatic returns
//     are off (Returns(Const(0))). A compute elsewhere may raise wf.Reject,
//     which lint cannot see, so it is left alone;
//   - an agent state of the same definition is upstream of J;
//   - one of J's own results takes an edge that leads, directly or through
//     states that only pass the run on, into a Stopped or Stalled terminal:
//     a route or case candidate when J has more than one next state, or a
//     compute's exhausted or stalled edge. Edges marked Unreachable and class
//     routes (Blocked, Unavailable, Uncertain: the step could not run) do
//     not count;
//   - no path from J leads back to an agent it is downstream of: no SendBack
//     edge and no ordinary loop through a producer or a repairing agent.
//
// Does not: read a closure, or judge whether the stop is right. A stop the
// author keeps is documented with Ends and still noted.
func ruleLateRefusal(c *lintCtx) []Problem {
	var agents []*node
	for _, n := range c.d.nodes {
		if _, ok := n.kind.(*agentKind); ok {
			agents = append(agents, n)
		}
	}
	if len(agents) == 0 {
		return nil
	}
	b := c.d.returnsBudget()
	returnsOff := constPart(b) <= 0 && len(b.Counters()) == 0
	var out []Problem
	for _, n := range c.d.nodes {
		_, compute := n.kind.(*computeKind)
		_, command := n.kind.(*commandKind)
		if !command && !(compute && returnsOff) {
			continue
		}
		stops := refusalStops(n)
		if len(stops) == 0 {
			continue
		}
		after := reach(n)
		upstream, loops := false, false
		for _, a := range agents {
			if reach(a)[n] {
				upstream = true
				loops = loops || after[a]
			}
		}
		if !upstream || loops {
			continue
		}
		producers := nearestAgents(n)
		fix := fmt.Sprintf("declare a %s.SendBack to the agent whose work it judges, or move the judgement to a wf.Check on that agent's submission", n.name)
		if compute {
			fix = "set d.Returns above 0 and return wf.Reject from the body, or " + fix
		}
		p := n.problem(RuleLateRefusal, "%s can refuse work after the turn of %s has ended, and its refusal only ends the run (%s): %s",
			n.kind.kindName(), strings.Join(producers, ", "), strings.Join(stops, "; "), fix)
		p.Severity = SeverityNote
		out = append(out, p)
	}
	return out
}

// refusalStops lists the edges of n that one of its own results takes into a
// Stopped or Stalled terminal, as `"label" -> Terminal`.
func refusalStops(n *node) []string {
	var uses []edgeUse
	if cs := n.cases; cs != nil {
		for _, c := range cs.cases {
			if c.hasRoute {
				uses = append(uses, c.cands...)
			} else {
				uses = append(uses, c.e)
			}
		}
		if cs.otherwise != nil {
			uses = append(uses, *cs.otherwise)
		}
	}
	if r := n.route; r != nil {
		uses = append(uses, r.cands...)
	}
	// A state with one next state decides nothing: it passes the run on.
	targets := map[*node]bool{}
	for _, u := range uses {
		if u.e != nil {
			targets[u.e.to] = true
		}
	}
	if len(targets) < 2 {
		uses = nil
	}
	if _, compute := n.kind.(*computeKind); compute {
		if r := retryOf(n); r != nil {
			uses = append(uses, r.exhaustedUses()...)
			if r.stalled != nil {
				uses = append(uses, *r.stalled)
			}
		}
	}
	var out []string
	seen := map[*edgeData]bool{}
	for _, u := range uses {
		e := u.e
		if e == nil || e.to == nil || e.unreachable || e.sendBack != nil || seen[e] {
			continue
		}
		seen[e] = true
		if t := stopBehind(e.to); t != nil {
			out = append(out, fmt.Sprintf("%q -> %s", e.label, t.name))
		}
	}
	return out
}

// stopBehind is the Stopped or Stalled terminal n is, or reaches through
// states whose every result that is not a failure goes to one next state;
// nil otherwise.
func stopBehind(n *node) *node {
	seen := map[*node]bool{}
	for n != nil && !n.kind.terminal() && !seen[n] {
		seen[n] = true
		var to *node
		for _, t := range triggersOf(n) {
			if t.failure {
				continue
			}
			if t.u.e.to == nil || (to != nil && t.u.e.to != to) {
				return nil
			}
			to = t.u.e.to
		}
		n = to
	}
	if n == nil {
		return nil
	}
	if k, ok := n.kind.(*terminalKind); ok && (k.outcome == Stopped || k.outcome == Stalled) {
		return n
	}
	return nil
}

// nearestAgents names the agent states with a path to n that passes through
// no other agent, in declaration order: the turns that ended last before n.
func nearestAgents(n *node) []string {
	preds := map[*node][]*node{}
	for _, x := range n.def.nodes {
		for _, y := range succs(x) {
			preds[y] = append(preds[y], x)
		}
	}
	found := map[*node]bool{}
	seen := map[*node]bool{n: true}
	todo := []*node{n}
	for len(todo) > 0 {
		x := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, p := range preds[x] {
			if seen[p] {
				continue
			}
			seen[p] = true
			if _, agent := p.kind.(*agentKind); agent {
				found[p] = true
				continue
			}
			todo = append(todo, p)
		}
	}
	var out []string
	for _, x := range n.def.nodes {
		if found[x] {
			out = append(out, x.name)
		}
	}
	return out
}
