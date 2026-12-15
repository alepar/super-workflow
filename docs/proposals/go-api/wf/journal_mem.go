package wf

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

type memStateCache struct {
	defHash   string
	roots     PathRoots
	lastSeq   int64
	firstRec  JournalRecord
	metaRaw   []byte
	order     []string
	instBlobs map[string][]byte
}

type memRun struct {
	lock  sync.Mutex // the run's cycle lock
	held  bool       // guarded by memJournal.mu
	recs  []JournalRecord
	cache *memStateCache // guarded by memJournal.mu
}

type memJournal struct {
	mu   sync.Mutex // guards runs, held, recs and cache
	runs map[RunID]*memRun
	subs map[RunID][]chan struct{} // Watch subscribers, guarded by mu
}

var _ stateStore = (*memJournal)(nil)

// MemJournal is an in-process Journal for tests; its lock is a per-run mutex.
func MemJournal() Journal {
	return &memJournal{runs: map[RunID]*memRun{}, subs: map[RunID][]chan struct{}{}}
}

func (j *memJournal) Lock(run RunID) (func(), error) {
	if err := validRunID(run); err != nil {
		return nil, err
	}
	j.mu.Lock()
	r, ok := j.runs[run]
	if !ok {
		r = &memRun{}
		j.runs[run] = r
	}
	j.mu.Unlock()
	r.lock.Lock()
	j.mu.Lock()
	r.held = true
	j.mu.Unlock()
	return func() {
		j.mu.Lock()
		r.held = false
		j.mu.Unlock()
		r.lock.Unlock()
	}, nil
}

// heldRun returns the locked run; the caller holds j.mu.
func (j *memJournal) heldRun(run RunID) (*memRun, error) {
	r, ok := j.runs[run]
	if !ok || !r.held {
		return nil, fmt.Errorf("%w: %s", ErrJournalNotLocked, run)
	}
	return r, nil
}

// runFor returns the run for a locked or unlocked stateStore read; the caller holds j.mu.
func (j *memJournal) runFor(run RunID, locked bool) (*memRun, error) {
	if locked {
		r, err := j.heldRun(run)
		if err != nil {
			return nil, err
		}
		if len(r.recs) == 0 {
			return nil, fmt.Errorf("%w: %s", ErrUnknownRun, run)
		}
		return r, nil
	}
	r, ok := j.runs[run]
	if !ok || len(r.recs) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrUnknownRun, run)
	}
	return r, nil
}

func cloneMemRecord(r JournalRecord) JournalRecord {
	r.Data = slices.Clone(r.Data)
	if r.Roots != nil {
		cp := *r.Roots
		r.Roots = &cp
	}
	return r
}

func cloneMemRecords(src []JournalRecord) []JournalRecord {
	if len(src) == 0 {
		return nil
	}
	out := make([]JournalRecord, len(src))
	for i := range src {
		out[i] = cloneMemRecord(src[i])
	}
	return out
}

func (j *memJournal) Append(rec JournalRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.heldRun(rec.Run)
	if err != nil {
		return err
	}
	rec.Seq = int64(len(r.recs) + 1)
	if !rec.At.IsZero() {
		rec.At = rec.At.Round(0)
	}
	rec = cloneMemRecord(rec)
	r.recs = append(r.recs, rec)
	for _, ch := range j.subs[rec.Run] {
		select {
		case ch <- struct{}{}:
		default: // a signal is already pending
		}
	}
	return nil
}

func (j *memJournal) Watch(run RunID, stop <-chan struct{}) <-chan struct{} {
	ch := make(chan struct{}, 1)
	j.mu.Lock()
	j.subs[run] = append(j.subs[run], ch)
	j.mu.Unlock()
	go func() {
		<-stop
		j.mu.Lock()
		j.subs[run] = slices.DeleteFunc(j.subs[run], func(c chan struct{}) bool { return c == ch })
		j.mu.Unlock()
	}()
	return ch
}

func (j *memJournal) Records(run RunID) ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.heldRun(run)
	if err != nil {
		return nil, err
	}
	if len(r.recs) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrUnknownRun, run)
	}
	return cloneMemRecords(r.recs), nil
}

// ReadUnlocked is Records with no lock held: the read a fold before the
// lock builds on (preFold).
func (j *memJournal) ReadUnlocked(run RunID) ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, ok := j.runs[run]
	if !ok || len(r.recs) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrUnknownRun, run)
	}
	return cloneMemRecords(r.recs), nil
}

func (j *memJournal) Runs() ([]RunID, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []RunID
	for id, r := range j.runs {
		if len(r.recs) > 0 {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// stateStore implementation: incremental (defHash, lastSeq, *runState) fold
// cache and indexed event reads over r.recs.

func (j *memJournal) isSQLiteRun(run RunID) bool {
	if validRunID(run) != nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, ok := j.runs[run]
	return ok && len(r.recs) > 0
}

func (j *memJournal) firstEvent(run RunID, locked bool) (JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return JournalRecord{}, err
	}
	return cloneMemRecord(r.recs[0]), nil
}

func (j *memJournal) maxEventSeq(run RunID, locked bool) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return 0, err
	}
	return r.recs[len(r.recs)-1].Seq, nil
}

func (j *memJournal) eventBySeq(run RunID, seq int64, _ JournalRecord, locked bool) (JournalRecord, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return JournalRecord{}, false, err
	}
	if seq >= 1 && seq <= int64(len(r.recs)) && r.recs[seq-1].Seq == seq {
		return cloneMemRecord(r.recs[seq-1]), true, nil
	}
	for i := range r.recs {
		if r.recs[i].Seq == seq {
			return cloneMemRecord(r.recs[i]), true, nil
		}
	}
	return JournalRecord{}, false, nil
}

func (j *memJournal) readEventsAfter(run RunID, afterSeq int64, _ JournalRecord, locked bool) ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	if afterSeq <= 0 {
		return cloneMemRecords(r.recs), nil
	}
	if afterSeq >= int64(len(r.recs)) && r.recs[len(r.recs)-1].Seq <= afterSeq {
		return nil, nil
	}
	if afterSeq < int64(len(r.recs)) && r.recs[afterSeq-1].Seq == afterSeq {
		return cloneMemRecords(r.recs[afterSeq:]), nil
	}
	var out []JournalRecord
	for i := range r.recs {
		if r.recs[i].Seq > afterSeq {
			out = append(out, cloneMemRecord(r.recs[i]))
		}
	}
	return out, nil
}

func (j *memJournal) loadCachedState(run RunID, def *Def, defHash string, _ JournalRecord, wantRoots PathRoots, locked bool) (st *runState, cachedFirst JournalRecord, cachedSeq int64, tail []JournalRecord, ok bool, err error) {
	j.mu.Lock()
	r, err := j.runFor(run, locked)
	if err != nil {
		j.mu.Unlock()
		return nil, JournalRecord{}, 0, nil, false, err
	}
	c := r.cache
	if c == nil || c.defHash != defHash || c.roots != wantRoots || c.lastSeq <= 0 || c.lastSeq > int64(len(r.recs)) || !sameRecords(r.recs[:1], []JournalRecord{c.firstRec}) {
		j.mu.Unlock()
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	metaRaw := c.metaRaw
	order := slices.Clone(c.order)
	instBlobs := maps.Clone(c.instBlobs)
	cachedFirst = cloneMemRecord(c.firstRec)
	cachedSeq = c.lastSeq
	tail = cloneMemRecords(r.recs[c.lastSeq:])
	j.mu.Unlock()

	st, err = decodeRunMeta(metaRaw, def)
	if err != nil {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	for _, id := range order {
		blob, has := instBlobs[id]
		if !has {
			return nil, JournalRecord{}, 0, nil, false, nil
		}
		in, derr := decodeInstance(blob)
		if derr != nil {
			return nil, JournalRecord{}, 0, nil, false, nil
		}
		st.insts[id] = in
		st.order = append(st.order, id)
	}
	if err := linkInstanceDefs(st); err != nil {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	return st, cachedFirst, cachedSeq, tail, true, nil
}

func (j *memJournal) saveCachedState(run RunID, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool, _ usageCacheDelta) error {
	metaRaw, err := encodeRunMeta(st)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.heldRun(run)
	if err != nil {
		return err
	}
	if len(r.recs) == 0 || lastSeq <= 0 || lastSeq > int64(len(r.recs)) {
		r.cache = nil
		return nil
	}
	full := allDirty || r.cache == nil || r.cache.defHash != defHash || r.cache.roots != roots || !sameRecords(r.recs[:1], []JournalRecord{first})
	var instBlobs map[string][]byte
	if full {
		instBlobs = make(map[string][]byte, len(st.order))
		for _, id := range st.order {
			in := st.insts[id]
			if in == nil {
				continue
			}
			blob, err := encodeInstance(in)
			if err != nil {
				return err
			}
			instBlobs[id] = blob
		}
	} else {
		instBlobs = maps.Clone(r.cache.instBlobs)
		if instBlobs == nil {
			instBlobs = make(map[string][]byte, len(st.order))
		}
		for _, id := range st.order {
			if !dirtyIDs[id] {
				if _, ok := instBlobs[id]; ok {
					continue
				}
			}
			in := st.insts[id]
			if in == nil {
				continue
			}
			blob, err := encodeInstance(in)
			if err != nil {
				return err
			}
			instBlobs[id] = blob
		}
	}
	r.cache = &memStateCache{
		defHash:   defHash,
		roots:     roots,
		lastSeq:   lastSeq,
		firstRec:  cloneMemRecord(first),
		metaRaw:   metaRaw,
		order:     slices.Clone(st.order),
		instBlobs: instBlobs,
	}
	return nil
}

func (j *memJournal) lastKeyedEffectOutcome(run RunID, adapter, op string, keys []string, locked bool) (string, error) {
	if len(keys) == 0 {
		return "", nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return "", err
	}
	keySet := make(map[string]bool, len(keys))
	for _, k := range keys {
		keySet[k] = true
	}
	var intents map[int64]bool
	for i := range r.recs {
		rec := r.recs[i]
		if rec.Kind != JournalEffectIntent {
			continue
		}
		var id EffectIntentData
		if json.Unmarshal(rec.Data, &id) != nil {
			continue
		}
		if id.Effect.Adapter == adapter && id.Effect.Op == op && !id.Effect.NonIdempotent && (keySet[id.Effect.Key] || keySet[id.Effect.LegacyKey]) {
			if intents == nil {
				intents = map[int64]bool{}
			}
			intents[rec.Seq] = true
		}
	}
	if len(intents) == 0 {
		return "", nil
	}
	for i := len(r.recs) - 1; i >= 0; i-- {
		rec := r.recs[i]
		if rec.Kind != JournalEffectResult {
			continue
		}
		var rd EffectResultData
		if json.Unmarshal(rec.Data, &rd) != nil {
			continue
		}
		if intents[rd.Intent] {
			return rd.Outcome, nil
		}
	}
	return "", nil
}

func (j *memJournal) statsEvents(run RunID, locked bool) ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	var out []JournalRecord
	for i := range r.recs {
		rec := r.recs[i]
		switch rec.Kind {
		case JournalAttemptStarted:
			out = append(out, JournalRecord{Seq: rec.Seq, Kind: rec.Kind, Instance: rec.Instance, At: rec.At, Data: slices.Clone(rec.Data)})
		case JournalAccepted, JournalRefused, JournalRouteOffCandidates, JournalLateVote, JournalAttemptLost, JournalWithdrawn:
			out = append(out, JournalRecord{Seq: rec.Seq, Kind: rec.Kind, Instance: rec.Instance, At: rec.At})
		}
	}
	return out, nil
}

func (j *memJournal) instanceLastAt(run RunID, maxSeq int64, locked bool) (map[string]time.Time, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for i := range r.recs {
		rec := r.recs[i]
		if maxSeq > 0 && rec.Seq > maxSeq {
			break
		}
		if !rec.At.IsZero() {
			out[rec.Instance] = rec.At
		}
	}
	return out, nil
}

func (j *memJournal) unitHistoryEvents(run RunID, locked bool) ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	var out []JournalRecord
	for i := range r.recs {
		rec := r.recs[i]
		switch rec.Kind {
		case JournalHandedOut, JournalAttemptStarted, JournalMetadataAttached, JournalAttemptLost, JournalWithdrawn, JournalLateVote, JournalHeadlessStarted, JournalChildSettled:
			out = append(out, JournalRecord{Seq: rec.Seq, Kind: rec.Kind, Instance: rec.Instance, State: rec.State, Attempt: rec.Attempt, At: rec.At, Data: slices.Clone(rec.Data)})
		case JournalAccepted, JournalRefused, JournalRouteOffCandidates, JournalPromptOffCandidates, JournalBackoffScheduled:
			out = append(out, JournalRecord{Seq: rec.Seq, Kind: rec.Kind, Instance: rec.Instance, State: rec.State, Attempt: rec.Attempt, At: rec.At})
		}
	}
	return out, nil
}

func (j *memJournal) lastPromptFetchRecord(run RunID, inst, state string, attempt int, _ JournalRecord, locked bool) (JournalRecord, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return JournalRecord{}, false, err
	}
	for i := len(r.recs) - 1; i >= 0; i-- {
		rec := r.recs[i]
		if rec.Instance == inst && rec.Kind == JournalPromptFetched && rec.State == state && rec.Attempt == attempt {
			return cloneMemRecord(rec), true, nil
		}
	}
	return JournalRecord{}, false, nil
}

func (j *memJournal) lastHandOutSeq(run RunID, locked bool) (int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return 0, err
	}
	for i := len(r.recs) - 1; i >= 0; i-- {
		if r.recs[i].Kind == JournalHandedOut {
			return r.recs[i].Seq, nil
		}
	}
	return 0, nil
}

func (j *memJournal) eventsByKinds(run RunID, _ JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	var out []JournalRecord
	for i := range r.recs {
		if slices.Contains(kinds, r.recs[i].Kind) {
			out = append(out, cloneMemRecord(r.recs[i]))
		}
	}
	return out, nil
}

func (j *memJournal) instanceKindEvents(run RunID, inst string, _ JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	var out []JournalRecord
	for i := range r.recs {
		if r.recs[i].Instance == inst && slices.Contains(kinds, r.recs[i].Kind) {
			out = append(out, cloneMemRecord(r.recs[i]))
		}
	}
	return out, nil
}

func (j *memJournal) artifactEvents(run RunID, _ JournalRecord, locked bool) ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return nil, err
	}
	var out []JournalRecord
	for i := range r.recs {
		rec := r.recs[i]
		switch rec.Kind {
		case JournalSubmitted:
			out = append(out, cloneMemRecord(rec))
		case JournalAccepted:
			cp := cloneMemRecord(rec)
			cp.Data = nil
			out = append(out, cp)
		}
	}
	return out, nil
}

func (j *memJournal) usageMaterializedState(run RunID, locked bool) (int64, bool, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	r, err := j.runFor(run, locked)
	if err != nil {
		return 0, false, false, err
	}
	return r.recs[len(r.recs)-1].Seq, true, true, nil
}

func (j *memJournal) usageUnitsMatch(_ RunID, _ []UnitUsageRow, _ bool) (bool, error) {
	return true, nil
}

func (j *memJournal) saveUsageTables(_ RunID, _ UsageReport, _ int64, _ bool) error {
	return nil
}
