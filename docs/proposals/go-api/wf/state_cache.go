package wf

import (
	"encoding/json"
	"fmt"
	"time"
)

// Disposable per-run materialized state cache (sw-pmvy).
//
// Owns: encoding and decoding runState into two pieces for run.db: a small
// run-level metadata blob (run_meta) and one row per instance (instances).
// The cache is strictly derived from the events table: bumping
// sqliteCacheVersion or changing the definition/roots discards it and rebuilds
// from events via foldRun. When foldcheck.On() is true, cached loads are
// verified with reflect.DeepEqual against a full fold of events.
// Does not: duplicate fold semantics (runState.apply remains the single fold).
// Extend by: mirroring any new field added to runState or instance here and
// bumping sqliteCacheVersion.

const (
	// sqliteFormatVersion is the on-disk schema version of run.db. An engine
	// opening a DB with a higher version refuses loudly via NewerFormat.
	sqliteFormatVersion = 1

	// sqliteCacheVersion versions the JSON layout of run_meta and instances
	// rows. A mismatch is never an error: the cache is rebuilt from events.
	sqliteCacheVersion = 12
)

type cachedSegment struct {
	Start         int64
	Cause         string
	Harness       string
	Root          string
	Session       string
	Units         map[string]bool
	DegradedStart int
	MapGiven      map[string]string
	RulesGiven    []LabelRule
	Models        *SegmentModels
}

type cachedHandoff struct {
	Data         CoordinatorHandoffData
	Seq          int64
	Acknowledged bool
}

type cachedTurnState struct {
	Attachment coordinatorAttachment
	Generation int64
	Progress   int64
	Count      int
	Streak     int
	Last       int64
	Stall      int64
	Handoff    cachedHandoff
	Events     map[string]CoordinatorContinuationData
}

type cachedRunMeta struct {
	HarnessChecks        map[string]HarnessCheckedData
	Seeds                []HeadlessSeedData `json:",omitempty"`
	CheckedSegment       int64
	Forked               bool
	Cleanups             map[int64]queuedCleanup
	UntilUnit            *UntilUnitBoundData
	UntilUnitSeq         int64
	Hash                 string
	Started              *RunStartedData
	Ended                bool
	Outcome              Outcome
	Term                 string
	Paused               bool
	Breakpoint           *BreakpointStatus
	Turn                 *cachedTurnState
	Turns                int
	Tokens               int
	StartedAt            time.Time
	Budget               RunBudget
	BudgetStop           string
	Names                map[string]unitRef
	Retired              map[string]bool
	EndedUnits           map[string]endedUnit
	AcceptedClaims       map[string]acceptedClaim
	FailedClaims         map[string]failedClaim
	UnitTokens           map[string]int
	Degraded             []DegradedData
	NameToken            map[string]string
	Coordinators         map[string]string
	CoordOrder           map[string]int
	LastCoordinator      string
	LastCoordProgram     bool
	ChildSessions        map[string]bool
	RefusedChildSessions map[string]bool
	ForkOrphans          map[string]bool
	Segments             []cachedSegment
	IssuedAt             map[string]int
	Shape                map[string]string
	CoordLastAt          map[string]time.Time
	PausedAt             time.Time
	FetchedCall          map[string]int64
	Detach               string
	UsageUnits           map[string]foldedUnitUsage
	UsageOrder           []string
	RetiredHeadless      map[string]HeadlessStartedData
	CoordSpans           []coordUsageSpan
	ActiveCoordSpan      int
	EndedAt              time.Time
}

type cachedInstance struct {
	Inst              instance
	IssuedSegment     int64
	Arrived           time.Time
	ArrivalSeq        int64
	BreakpointArrival int64
	Gen               int
	UnitApprovalHold  int64
	NextLaunchCause   LaunchCause `json:",omitempty"`
	UnitLaunchCause   LaunchCause `json:",omitempty"`
	NilChildren       []string    `json:",omitempty"`
}

func encodeRunMeta(st *runState) ([]byte, error) {
	m := cachedRunMeta{
		HarnessChecks:        st.harnessChecks,
		Seeds:                st.seeds,
		CheckedSegment:       st.checkedSegment,
		Forked:               st.forked,
		Cleanups:             st.cleanups,
		UntilUnit:            st.untilUnit,
		UntilUnitSeq:         st.untilUnitSeq,
		Hash:                 st.hash,
		Started:              st.started,
		Ended:                st.ended,
		Outcome:              st.outcome,
		Term:                 st.term,
		Paused:               st.paused,
		Breakpoint:           st.breakpoint,
		Turns:                st.turns,
		Tokens:               st.tokens,
		StartedAt:            st.startedAt,
		Budget:               st.budget,
		BudgetStop:           st.budgetStop,
		Names:                st.names,
		Retired:              st.retired,
		EndedUnits:           st.endedUnits,
		AcceptedClaims:       st.acceptedClaims,
		FailedClaims:         st.failedClaims,
		UnitTokens:           st.unitTokens,
		Degraded:             st.degraded,
		NameToken:            st.nameToken,
		Coordinators:         st.coordinators,
		CoordOrder:           st.coordOrder,
		LastCoordinator:      st.lastCoordinator,
		LastCoordProgram:     st.lastCoordProgram,
		ChildSessions:        st.childSessions,
		RefusedChildSessions: st.refusedChildSessions,
		ForkOrphans:          st.forkOrphans,
		IssuedAt:             st.issuedAt,
		Shape:                st.shape,
		CoordLastAt:          st.coordLastAt,
		PausedAt:             st.pausedAt,
		FetchedCall:          st.fetchedCall,
		Detach:               st.detach,
		UsageUnits:           st.usageUnits,
		UsageOrder:           st.usageOrder,
		RetiredHeadless:      st.retiredHeadless,
		CoordSpans:           st.coordSpans,
		ActiveCoordSpan:      st.activeCoordSpan,
		EndedAt:              st.endedAt,
	}
	if st.turn != nil {
		m.Turn = &cachedTurnState{
			Attachment: st.turn.attachment,
			Generation: st.turn.generation,
			Progress:   st.turn.progress,
			Count:      st.turn.count,
			Streak:     st.turn.streak,
			Last:       st.turn.last,
			Stall:      st.turn.stall,
			Handoff: cachedHandoff{
				Data:         st.turn.handoff.data,
				Seq:          st.turn.handoff.seq,
				Acknowledged: st.turn.handoff.acknowledged,
			},
			Events: st.turn.events,
		}
	}
	if st.segments != nil {
		m.Segments = make([]cachedSegment, len(st.segments))
		for i, seg := range st.segments {
			m.Segments[i] = cachedSegment{
				Start:         seg.Start,
				Cause:         seg.Cause,
				Harness:       seg.Harness,
				Root:          seg.Root,
				Session:       seg.Session,
				Units:         seg.units,
				DegradedStart: seg.degradedStart,
				MapGiven:      seg.mapGiven,
				RulesGiven:    seg.rulesGiven,
				Models:        seg.models,
			}
		}
	}
	return json.Marshal(m)
}

func decodeRunMeta(raw []byte, def *Def) (*runState, error) {
	var m cachedRunMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	st := &runState{
		def:                  def,
		insts:                map[string]*instance{},
		harnessChecks:        m.HarnessChecks,
		seeds:                m.Seeds,
		checkedSegment:       m.CheckedSegment,
		forked:               m.Forked,
		cleanups:             m.Cleanups,
		untilUnit:            m.UntilUnit,
		untilUnitSeq:         m.UntilUnitSeq,
		hash:                 m.Hash,
		started:              m.Started,
		ended:                m.Ended,
		outcome:              m.Outcome,
		term:                 m.Term,
		paused:               m.Paused,
		breakpoint:           m.Breakpoint,
		turns:                m.Turns,
		tokens:               m.Tokens,
		startedAt:            m.StartedAt,
		budget:               m.Budget,
		budgetStop:           m.BudgetStop,
		names:                m.Names,
		retired:              m.Retired,
		endedUnits:           m.EndedUnits,
		acceptedClaims:       m.AcceptedClaims,
		failedClaims:         m.FailedClaims,
		unitTokens:           m.UnitTokens,
		degraded:             m.Degraded,
		nameToken:            m.NameToken,
		coordinators:         m.Coordinators,
		coordOrder:           m.CoordOrder,
		lastCoordinator:      m.LastCoordinator,
		lastCoordProgram:     m.LastCoordProgram,
		childSessions:        m.ChildSessions,
		refusedChildSessions: m.RefusedChildSessions,
		forkOrphans:          m.ForkOrphans,
		issuedAt:             m.IssuedAt,
		shape:                m.Shape,
		coordLastAt:          m.CoordLastAt,
		pausedAt:             m.PausedAt,
		fetchedCall:          m.FetchedCall,
		detach:               m.Detach,
		usageUnits:           m.UsageUnits,
		usageOrder:           m.UsageOrder,
		retiredHeadless:      m.RetiredHeadless,
		coordSpans:           m.CoordSpans,
		activeCoordSpan:      m.ActiveCoordSpan,
		endedAt:              m.EndedAt,
	}
	st.initIndex()
	if m.Turn != nil {
		st.turn = &coordinatorTurnState{
			attachment: m.Turn.Attachment,
			generation: m.Turn.Generation,
			progress:   m.Turn.Progress,
			count:      m.Turn.Count,
			streak:     m.Turn.Streak,
			last:       m.Turn.Last,
			stall:      m.Turn.Stall,
			handoff: coordinatorHandoff{
				data:         m.Turn.Handoff.Data,
				seq:          m.Turn.Handoff.Seq,
				acknowledged: m.Turn.Handoff.Acknowledged,
			},
			events: m.Turn.Events,
		}
	}
	if m.Segments != nil {
		st.segments = make([]harnessSegment, len(m.Segments))
		for i, seg := range m.Segments {
			st.segments[i] = harnessSegment{
				Start:         seg.Start,
				Cause:         seg.Cause,
				Harness:       seg.Harness,
				Root:          seg.Root,
				Session:       seg.Session,
				units:         seg.Units,
				degradedStart: seg.DegradedStart,
				mapGiven:      seg.MapGiven,
				rulesGiven:    seg.RulesGiven,
				models:        seg.Models,
			}
		}
	}
	return st, nil
}

func encodeInstance(in *instance) ([]byte, error) {
	var approvalHold int64
	var unitLaunchCause LaunchCause
	if in.Unit != nil {
		unitLaunchCause = in.Unit.launchCause
		if in.Unit.Held != nil {
			approvalHold = in.Unit.Held.approvalHold
		}
	}
	var nilChildren []string
	for k, v := range in.Children {
		if v == nil {
			nilChildren = append(nilChildren, k)
		}
	}
	return json.Marshal(cachedInstance{
		Inst:              *in,
		IssuedSegment:     in.issuedSegment,
		Arrived:           in.arrived,
		ArrivalSeq:        in.arrivalSeq,
		BreakpointArrival: in.breakpointArrival,
		Gen:               in.gen,
		UnitApprovalHold:  approvalHold,
		NextLaunchCause:   in.nextLaunchCause,
		UnitLaunchCause:   unitLaunchCause,
		NilChildren:       nilChildren,
	})
}

func decodeInstance(raw []byte) (*instance, error) {
	var ci cachedInstance
	if err := json.Unmarshal(raw, &ci); err != nil {
		return nil, err
	}
	in := &ci.Inst
	in.issuedSegment = ci.IssuedSegment
	in.arrived = ci.Arrived
	in.arrivalSeq = ci.ArrivalSeq
	in.breakpointArrival = ci.BreakpointArrival
	in.gen = ci.Gen
	in.nextLaunchCause = ci.NextLaunchCause
	if in.Unit != nil {
		in.Unit.launchCause = ci.UnitLaunchCause
		if in.Unit.Held != nil {
			in.Unit.Held.approvalHold = ci.UnitApprovalHold
		}
	}
	// Restore the initialized empty maps newInstance creates so reflect.DeepEqual
	// matches a fresh foldRun exactly.
	if in.Tokens == nil {
		in.Tokens = map[string]tokenInfo{}
	}
	if in.Counters == nil {
		in.Counters = map[string]int{}
	}
	if in.Visits == nil {
		in.Visits = map[string]int{}
	}
	if in.Outputs == nil {
		in.Outputs = map[string]json.RawMessage{}
	}
	if in.Computed == nil {
		in.Computed = map[string]json.RawMessage{}
	}
	if in.Observed == nil {
		in.Observed = map[string]ObservedData{}
	}
	if in.Artifacts == nil {
		in.Artifacts = map[string]ArtifactRef{}
	}
	if in.Children == nil {
		in.Children = map[string]json.RawMessage{}
	}
	for _, k := range ci.NilChildren {
		in.Children[k] = nil
	}
	if in.Answers == nil {
		in.Answers = map[string]string{}
	}
	return in, nil
}

// linkInstanceDefs re-attaches each instance's *Def pointer in spawn order
// (parent always precedes its children in st.order).
func linkInstanceDefs(st *runState) error {
	for _, id := range st.order {
		in := st.insts[id]
		if in == nil {
			return fmt.Errorf("cached state missing instance %q", id)
		}
		if id == "" {
			in.def = st.def
			continue
		}
		parent := st.insts[in.Parent]
		if parent == nil || parent.def == nil {
			return fmt.Errorf("cached instance %q missing parent %q", id, in.Parent)
		}
		ch := parent.def.spawnedChild(in.Spawner, in.DefName)
		if ch == nil {
			return fmt.Errorf("cached instance %q: unknown child definition %q under %q", id, in.DefName, in.Spawner)
		}
		in.def = ch
	}
	return nil
}

// dirtyInstancesForRecord returns which instance IDs r may mutate in
// runState.apply, or all=true for run-wide records that can touch multiple
// instances (migrations, rewinds, resumes, budget stops).
func dirtyInstancesForRecord(st *runState, r JournalRecord) (ids []string, all bool) {
	switch r.Kind {
	case JournalRunStarted, JournalMigrated, JournalRewound, JournalResumed, JournalBudgetStopped:
		return nil, true
	case JournalChildSpawned:
		var d ChildSpawnedData
		if json.Unmarshal(r.Data, &d) == nil && d.ID != "" {
			return []string{r.Instance, d.ID}, false
		}
		return nil, true
	case JournalChildSettled:
		var d ChildSettledData
		if json.Unmarshal(r.Data, &d) == nil && d.ID != "" {
			return []string{r.Instance, d.ID}, false
		}
		return nil, true
	case JournalHeadlessStarted, JournalAttemptStarted, JournalPromptFetched,
		JournalHeartbeat, JournalAttemptLost, JournalWithdrawn,
		JournalLateVote, JournalMetadataAttached:
		if r.Instance != "" {
			return []string{r.Instance}, false
		}
		var named struct{ Name string }
		if st != nil && json.Unmarshal(r.Data, &named) == nil && named.Name != "" {
			if ref, ok := st.names[named.Name]; ok {
				return []string{ref.Instance}, false
			}
		}
		return nil, true
	default:
		return []string{r.Instance}, false
	}
}
