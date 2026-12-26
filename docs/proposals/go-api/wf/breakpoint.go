package wf

import (
	"fmt"
	"slices"
	"strings"
)

// childNameCounts counts how many states in def can spawn a child definition
// with each Def.name. When a child definition name is spawned from more than
// one state in def, breakpoint paths include the spawning state name so each
// spawn site stays distinct and addressable.
func childNameCounts(def *Def) map[string]int {
	counts := map[string]int{}
	for _, n := range def.nodes {
		seen := map[string]bool{}
		for _, ch := range n.kind.childDefs() {
			if !seen[ch.name] {
				seen[ch.name] = true
				counts[ch.name]++
			}
		}
	}
	return counts
}

// breakpointPaths indexes each declaration under its full definition path.
// A nil node marks a path shared by distinct declarations.
func breakpointPaths(d *Def) map[string]*node {
	states := map[string]*node{}
	ancestors := map[*Def]bool{}
	var walk func(*Def, string)
	walk = func(def *Def, path string) {
		if ancestors[def] {
			return
		}
		ancestors[def] = true
		defer delete(ancestors, def)
		for _, n := range def.nodes {
			key := path + "/" + n.name
			if old, exists := states[key]; exists && old != n {
				states[key] = nil
			} else {
				states[key] = n
			}
		}
		counts := childNameCounts(def)
		for _, n := range def.nodes {
			for _, child := range n.kind.childDefs() {
				childPath := path + "/" + child.name
				if counts[child.name] > 1 {
					childPath = path + "/" + n.name + "/" + child.name
				}
				walk(child, childPath)
			}
		}
	}
	walk(d, d.name)
	return states
}

// resolveBreakpoints accepts bare names and the paths printed by next, with
// an optional leading slash to identify a full path explicitly.
func resolveBreakpoints(d *Def, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	states := breakpointPaths(d)
	var out []string
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		var matches []string
		for state := range states {
			switch {
			case strings.HasPrefix(name, "/"):
				if name == "/"+state {
					matches = append(matches, state)
				}
			case strings.Contains(name, "/"):
				if name == state || name == strings.TrimPrefix(state, d.name+"/") {
					matches = append(matches, state)
				}
			case lastSegment(state) == name:
				matches = append(matches, state)
			}
		}
		switch len(matches) {
		case 0:
			return nil, fmt.Errorf("%w: --halt-before: unknown state %q", ErrRejected, name)
		case 1:
			if states[matches[0]] == nil {
				return nil, fmt.Errorf("%w: --halt-before: path /%s identifies multiple state declarations", ErrRejected, matches[0])
			}
			out = append(out, matches[0])
		default:
			slices.Sort(matches)
			return nil, fmt.Errorf("%w: --halt-before: ambiguous state %q, choose /%s", ErrRejected, name, strings.Join(matches, ", /"))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (e *Engine) matchRunBreakpoints(d *Def, started *RunStartedData, run RunID) error {
	if len(e.opts.HaltBefore) == 0 && !e.opts.HaltBeforeLaunch {
		return nil
	}
	if len(e.opts.HaltBefore) > 0 {
		targets, err := resolveBreakpoints(d, e.opts.HaltBefore)
		if err != nil {
			return err
		}
		if !slices.Equal(targets, started.HaltBefore) {
			return fmt.Errorf("%w: --halt-before is set at creation and differs from run %s's recorded setting", ErrRejected, run)
		}
	}
	if e.opts.HaltBeforeLaunch && !started.HaltBeforeLaunch {
		return fmt.Errorf("%w: --halt-before-launch is set at creation and differs from run %s's recorded setting", ErrRejected, run)
	}
	return nil
}

// haltAtBreakpoint checks arrivals under the run lock, before any ready
// state runs. The halt doubles as the record that this arrival has been
// checked, so a resume or retry can proceed and a later visit can halt.
func (c *cycle) haltAtBreakpoint(ids ...string) error {
	if c.st.started == nil || (len(c.st.started.HaltBefore) == 0 && !c.st.started.HaltBeforeLaunch) || c.st.paused || c.st.ended {
		return nil
	}
	for _, id := range ids {
		in := c.st.insts[id]
		if !c.untilUnitAllows(in) {
			continue
		}
		reason := c.st.breakpointReason(in)
		if reason == "" {
			continue
		}
		return c.emit(in, JournalBreakpointHalted, 0, BreakpointHaltedData{
			State: c.st.breakpointState(in), ArrivalSeq: in.arrivalSeq, Visit: in.Visits[in.Cur],
			Reason: reason,
		})
	}
	return nil
}

// breakpointState is in's state path for breakpoint matching and reporting:
// like st.qualified(in), except each child whose Def.name is spawned from more
// than one state in its parent is prefixed with its spawning state name.
func (st *runState) breakpointState(in *instance) string {
	var parts []string
	for i := in; i != nil && i.ID != ""; i = st.insts[i.Parent] {
		seg := i.DefName
		if p := st.insts[i.Parent]; p != nil && i.Spawner != "" && childNameCounts(p.def)[i.DefName] > 1 {
			seg = i.Spawner + "/" + i.DefName
		}
		parts = append(parts, seg)
	}
	var b strings.Builder
	for i := len(parts) - 1; i >= 0; i-- {
		b.WriteString(parts[i])
		b.WriteByte('/')
	}
	b.WriteString(in.Cur)
	return b.String()
}

// breakpointPath is in's canonical path in RunStartedData.HaltBefore.
func (st *runState) breakpointPath(in *instance) string {
	return st.started.Def + "/" + st.breakpointState(in)
}

// breakpointReason returns why in's current arrival matches a configured
// breakpoint, or "" when no breakpoint applies.
func (st *runState) breakpointReason(in *instance) string {
	if st.started == nil || in.Settled || in.Phase != phaseReady || in.Attempt != 1 || in.breakpointArrival == in.arrivalSeq {
		return ""
	}
	if len(st.started.HaltBefore) > 0 && slices.Contains(st.started.HaltBefore, st.breakpointPath(in)) {
		return "matched the run's --halt-before setting"
	}
	if st.started.HaltBeforeLaunch {
		if n := in.node(); n != nil {
			if _, agent := n.kind.(*agentKind); agent {
				return "matched the run's --halt-before-launch setting"
			}
		}
	}
	return ""
}

// breakpointArmed holds before a matching arrival is journaled as halted.
func (st *runState) breakpointArmed(in *instance) bool {
	return st.breakpointReason(in) != ""
}

// breakpointBlocks protects paths that can act on a ready state outside drive.
func (st *runState) breakpointBlocks(in *instance) bool {
	b := st.breakpoint
	return (b != nil && b.Instance == in.ID && b.ArrivalSeq == in.arrivalSeq) || st.breakpointArmed(in)
}

// renameBreakpoint follows a recorded state rename within the same
// definition path, just as the instance's state fold does.
func renameBreakpoint(path string, states map[string]string) string {
	to, ok := states[path]
	if !ok {
		return path
	}
	return path[:strings.LastIndex(path, "/")+1] + lastSegment(to)
}

func (d *RunStartedData) renameBreakpoints(states map[string]string) {
	for i, path := range d.HaltBefore {
		relative := strings.TrimPrefix(path, d.Def+"/")
		d.HaltBefore[i] = d.Def + "/" + renameBreakpoint(relative, states)
	}
	slices.Sort(d.HaltBefore)
	d.HaltBefore = slices.Compact(d.HaltBefore)
}

// appendMigration keeps a changed definition from silently removing a
// configured stop from a live run. A declared state rename can carry it over.
func (c *cycle) appendMigration(def *Def, data MigratedData) error {
	if len(c.st.started.HaltBefore) > 0 {
		started := RunStartedData{Def: c.st.started.Def, HaltBefore: slices.Clone(c.st.started.HaltBefore)}
		started.renameBreakpoints(data.States)
		states := breakpointPaths(def)
		for _, path := range started.HaltBefore {
			if states[path] == nil {
				return fmt.Errorf("%w: run %s's breakpoint /%s needs a unique state in the changed definition; preserve it or declare its state rename", ErrDefChanged, c.run, path)
			}
		}
	}
	if data.StateIDs == nil {
		roots := data.AssetRoots
		if roots == nil {
			roots = c.selectedAssetRoots(def)
		}
		data.StateIDs = stateIDs(def, roots)
	}
	if err := c.emitAs("", "", 0, JournalMigrated, 0, data); err != nil {
		return err
	}
	c.defHash = c.st.hash
	return nil
}

// admitBreakpointCoordinator is the bare next path. A running workflow is
// never driven here, even if an operator resumed it after the status read.
func (e *Engine) admitBreakpointCoordinator(run RunID, co Coordinator) (*BreakpointStatus, error) {
	var b *BreakpointStatus
	err := e.withRun(run, func(c *cycle) error {
		if c.st.ended || c.st.breakpoint == nil {
			return nil
		}
		if c.st.childSessions[co.Session] || c.st.refusedChildSessions[co.Session] {
			return fmt.Errorf("%w: next: this session was identified as a child of this run; report to its coordinator and end the child task", ErrRejected)
		}
		b = c.st.breakpoint
		return c.recordCoordinator(co)
	})
	return b, err
}

func (b BreakpointStatus) summary() string {
	if b.Instance != "" {
		return fmt.Sprintf("breakpoint before %s (instance %s, journal seq %d): %s", b.State, b.Instance, b.Seq, b.Reason)
	}
	return fmt.Sprintf("breakpoint before %s (journal seq %d): %s", b.State, b.Seq, b.Reason)
}
