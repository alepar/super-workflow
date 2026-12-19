package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// PathRoots records origin anchors once, for callers that resume in place.
// A relocated caller supplies Workspace and StateRoot; explicitly owned path
// fields use those roots. Domain data and pinned harness evidence stay unchanged.
type PathRoots struct{ Workspace, State string }

const workspacePathToken = "\x00wf-workspace\x00"
const statePathToken = "\x00wf-state\x00"
const literalNullToken = "\x00wf-literal-null\x00"

// rootedJournal keeps path transport outside the fold, checks and adapters.
// The per-run cache lives only while that journal's lock is held.
type rootedJournal struct {
	Journal
	workspace, state string
	mu               sync.Mutex
	active           map[RunID]PathRoots
	// locks counts each run's held leases: a run's roots are dropped when
	// the last one is let go, not by one call while another holds the run
	//.
	locks map[RunID]int
	// mapped memoizes rooted's conversion of each record's Data, by run and
	// seq, for the life of the journal value: a verb reads its run under the
	// lock several times, and the conversion is a function of the bytes,
	// the kind and the two sets of roots alone. Entries share Data slices
	// with what Records returns: record Data is never written in place.
	mapped map[RunID]map[int64]rootedEntry
}

// rootedEntry is one record's conversion: in under origin to out under to.
type rootedEntry struct {
	kind       JournalKind
	relative   bool
	origin, to PathRoots
	in, out    json.RawMessage
}

func (j *rootedJournal) Lock(run RunID) (func(), error) {
	return j.lockBy(run, time.Time{})
}

func (j *rootedJournal) lockBy(run RunID, by time.Time) (func(), error) {
	unlock, err := lockUntil(j.Journal, run, by)
	if err != nil {
		return nil, err
	}
	j.mu.Lock()
	if j.locks == nil {
		j.locks = map[RunID]int{}
	}
	j.locks[run]++
	j.mu.Unlock()
	return func() {
		j.mu.Lock()
		if j.locks[run]--; j.locks[run] <= 0 {
			delete(j.locks, run)
			delete(j.active, run)
		}
		j.mu.Unlock()
		unlock()
	}, nil
}

// othersWaiting and yieldLock pass through to a journal that can yield its
// lock; the run's roots stay as they are, since the run stays this call's.
func (j *rootedJournal) othersWaiting(run RunID) bool {
	y, ok := j.Journal.(lockYielder)
	return ok && y.othersWaiting(run)
}

func (j *rootedJournal) yieldLock(run RunID) error {
	y, ok := j.Journal.(lockYielder)
	if !ok {
		return nil
	}
	return y.yieldLock(run)
}

func (j *rootedJournal) suspendLock(run RunID) (func() error, error) {
	s, ok := j.Journal.(lockSuspender)
	if !ok {
		return nil, nil
	}
	return s.suspendLock(run)
}

func (j *rootedJournal) set(run RunID, roots PathRoots) {
	j.mu.Lock()
	j.active[run] = roots
	j.mu.Unlock()
}

func (j *rootedJournal) Records(run RunID) ([]JournalRecord, error) {
	recs, err := j.Journal.Records(run)
	roots := PathRoots{Workspace: j.workspace, State: j.state}
	if err != nil {
		j.set(run, roots)
		return nil, err
	}
	out, roots, err := j.rooted(recs)
	j.set(run, roots)
	return out, err
}

// ReadCommitted is Records with no lock, for a journal that can read so; a
// journal that cannot is errNoLockFreeRead, and is read under its lock. The
// read's roots stay its own: it holds nothing, so it records none.
func (j *rootedJournal) ReadCommitted(run RunID) ([]JournalRecord, error) {
	cr, ok := j.Journal.(committedReader)
	if !ok {
		return nil, errNoLockFreeRead
	}
	recs, err := cr.ReadCommitted(run)
	if err != nil {
		return nil, err
	}
	out, _, err := j.rooted(recs)
	return out, err
}

// ReadUnlocked is Records with no lock, for a fold before the lock
// (preFold), from a journal that can read so.
func (j *rootedJournal) ReadUnlocked(run RunID) ([]JournalRecord, error) {
	ur, ok := j.Journal.(unlockedReader)
	if !ok {
		return nil, errNoLockFreeRead
	}
	recs, err := ur.ReadUnlocked(run)
	if err != nil {
		return nil, err
	}
	out, _, err := j.rooted(recs)
	return out, err
}

// errNoLockFreeRead is a journal that reads a run only under its lock.
var errNoLockFreeRead = errors.New("journal reads no run without its lock")

// rooted carries recs' paths from the roots they were recorded under to
// this journal's, and returns those roots.
func (j *rootedJournal) rooted(recs []JournalRecord) (_ []JournalRecord, roots PathRoots, err error) {
	roots = PathRoots{Workspace: j.workspace, State: j.state}
	var origin PathRoots
	if len(recs) > 0 {
		if recs[0].Roots != nil {
			origin = *recs[0].Roots
		} else {
			var started RunStartedData
			_ = json.Unmarshal(recs[0].Data, &started)
			origin.Workspace = started.Workspace
			if dir := recordedRunDir(recs, ""); dir != "" {
				origin.State = filepath.Dir(filepath.Dir(dir))
			}
		}
	}
	if roots.Workspace == "" {
		roots.Workspace = origin.Workspace
	}
	out := append([]JournalRecord(nil), recs...)
	if len(out) > 0 && out[0].Roots == nil {
		out[0].Roots = &origin
	}
	out, err = j.rootRecords(origin, roots, out)
	return out, roots, err
}

func (j *rootedJournal) rootsFromFirst(first JournalRecord) (origin, roots PathRoots) {
	roots = PathRoots{Workspace: j.workspace, State: j.state}
	if first.Roots != nil {
		origin = *first.Roots
	} else {
		var started RunStartedData
		_ = json.Unmarshal(first.Data, &started)
		origin.Workspace = started.Workspace
	}
	if roots.Workspace == "" {
		roots.Workspace = origin.Workspace
	}
	return origin, roots
}

func (j *rootedJournal) rootRecords(origin, roots PathRoots, recs []JournalRecord) ([]JournalRecord, error) {
	if len(recs) == 0 {
		return recs, nil
	}
	out := append([]JournalRecord(nil), recs...)
	var err error
	for i := range out {
		// Every token holds a NUL, which JSON can only spell as an escape:
		// a relative record with no \u0000 has nothing to convert back.
		if out[i].RelativePaths && !bytes.Contains(out[i].Data, []byte(`\u0000`)) {
			continue
		}
		convert := func(s string) string {
			if out[i].RelativePaths {
				return strings.NewReplacer(workspacePathToken, roots.Workspace, statePathToken, roots.State, literalNullToken, "\x00").Replace(s)
			}
			// Older journals can also move when both original roots are known.
			return relocateString(s, origin, roots)
		}
		if e, ok := j.memo(out[i].Run, out[i].Seq); ok && e.kind == out[i].Kind && e.relative == out[i].RelativePaths && e.origin == origin && e.to == roots && bytes.Equal(e.in, out[i].Data) {
			out[i].Data = e.out
			continue
		}
		in := out[i].Data
		out[i].Data, err = mapJournalPaths(out[i].Kind, in, convert)
		if err != nil {
			return nil, err
		}
		j.remember(out[i].Run, out[i].Seq, rootedEntry{out[i].Kind, out[i].RelativePaths, origin, roots, in, out[i].Data})
	}
	return out, nil
}

func (j *rootedJournal) memo(run RunID, seq int64) (rootedEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, ok := j.mapped[run][seq]
	return e, ok
}

func (j *rootedJournal) remember(run RunID, seq int64, e rootedEntry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.mapped == nil {
		j.mapped = map[RunID]map[int64]rootedEntry{}
	}
	if j.mapped[run] == nil {
		j.mapped[run] = map[int64]rootedEntry{}
	}
	j.mapped[run][seq] = e
}

func (j *rootedJournal) Append(rec JournalRecord) error {
	j.mu.Lock()
	roots := j.active[rec.Run]
	j.mu.Unlock()
	if rec.Kind == JournalRunStarted {
		var started RunStartedData
		if err := json.Unmarshal(rec.Data, &started); err != nil {
			return err
		}
		if roots.Workspace == "" {
			roots.Workspace = started.Workspace
		}
		if roots.State == "" {
			roots.State = j.state
		}
		rec.Roots = &PathRoots{Workspace: roots.Workspace, State: roots.State}
		j.set(rec.Run, roots)
	}
	convert := func(s string) string {
		s = strings.ReplaceAll(s, "\x00", literalNullToken)
		// State directories often live inside the workspace; encode them first.
		if len(roots.State) >= len(roots.Workspace) {
			return replaceRoot(replaceRoot(s, roots.State, statePathToken), roots.Workspace, workspacePathToken)
		}
		return replaceRoot(replaceRoot(s, roots.Workspace, workspacePathToken), roots.State, statePathToken)
	}
	var err error
	rec.Data, err = mapJournalPaths(rec.Kind, rec.Data, convert)
	if err != nil {
		return err
	}
	rec.RelativePaths = true
	return j.Journal.Append(rec)
}

// replaceRoot replaces a path prefix, never text containing a path.
func replaceRoot(path, root, replacement string) string {
	if root == "" || root == replacement {
		return path
	}
	if path == root {
		return replacement
	}
	if strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/") {
		return replacement + strings.TrimPrefix(path, strings.TrimSuffix(root, "/"))
	}
	return path
}

// mapJournalPaths is the complete relocation schema. Everything not listed is
// opaque history, including params, outputs, prompts, adapter arguments/results,
// and harness roots/transcripts. These strings have no path type and must never
// be inferred to be paths from their contents. New owned path fields must be
// explicitly added here with a regression test.
func mapJournalPaths(kind JournalKind, raw json.RawMessage, convert func(string) string) (json.RawMessage, error) {
	var paths [][]string
	switch kind {
	case JournalRunStarted:
		paths = [][]string{{"Workspace"}, {"Assets"}, {"AssetRoots", "*"}, {"Worktrees", "*"}}
	case JournalMigrated:
		paths = [][]string{{"Assets"}, {"AssetRoots", "*"}}
	case JournalInstructionIssued:
		paths = [][]string{{"Workspace"}}
	case JournalSubmitted:
		paths = [][]string{{"Artifacts", "*", "Path"}}
	case JournalEffectIntent:
		var intent struct{ Command bool }
		if err := json.Unmarshal(raw, &intent); err != nil {
			return nil, err
		}
		if !intent.Command {
			return raw, nil
		}
		paths = [][]string{{"Effect", "Args", "dir"}}
	case JournalPromptFetched:
		paths = [][]string{{"PromptDir"}}
	default:
		return raw, nil
	}
	for _, path := range paths {
		var err error
		raw, err = mapPathField(raw, path, convert)
		if err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func mapPathField(raw json.RawMessage, path []string, convert func(string) string) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return raw, nil
	}
	if len(path) == 0 {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		next := convert(value)
		if next == value {
			return raw, nil
		}
		return json.Marshal(next)
	}
	if path[0] == "*" && strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		changed := false
		for i, item := range items {
			next, err := mapPathField(item, path[1:], convert)
			if err != nil {
				return nil, err
			}
			if string(next) != string(item) {
				items[i], changed = next, true
			}
		}
		if !changed {
			return raw, nil
		}
		return json.Marshal(items)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	changed := false
	for key, value := range fields {
		if path[0] != "*" && key != path[0] {
			continue
		}
		next, err := mapPathField(value, path[1:], convert)
		if err != nil {
			return nil, err
		}
		if string(next) != string(value) {
			fields[key] = next
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	return json.Marshal(fields)
}

func (j *rootedJournal) lastHolder(run RunID) (LockHolder, bool) {
	if h, ok := j.Journal.(interface {
		lastHolder(RunID) (LockHolder, bool)
	}); ok {
		return h.lastHolder(run)
	}
	return LockHolder{}, false
}

func rootedFileJournal(state, workspace string) Journal {
	state, _ = filepath.Abs(state)
	if workspace != "" {
		workspace, _ = filepath.Abs(workspace)
	}
	return &rootedJournal{Journal: FileJournal(state), workspace: workspace, state: state, active: map[RunID]PathRoots{}}
}

// Encode before decoding so new roots cannot be mistaken for old roots.
func relocateString(s string, from, to PathRoots) string {
	s = strings.ReplaceAll(s, "\x00", literalNullToken)
	if len(from.State) >= len(from.Workspace) {
		s = replaceRoot(replaceRoot(s, from.State, statePathToken), from.Workspace, workspacePathToken)
	} else {
		s = replaceRoot(replaceRoot(s, from.Workspace, workspacePathToken), from.State, statePathToken)
	}
	return strings.NewReplacer(workspacePathToken, to.Workspace, statePathToken, to.State, literalNullToken, "\x00").Replace(s)
}

// ReadJournal reads a consistent, decoded snapshot of a stored run. stateDir
// locates its state files; the recorded workspace root is used. On-disk path
// tokens are an internal representation: consumers should use this reader
// rather than FileJournal.Records or unmarshalling journal.jsonl themselves.
func ReadJournal(stateDir string, run RunID) ([]JournalRecord, error) {
	return ReadJournalWithRoots(stateDir, run, PathRoots{})
}

// ReadJournalWithRoots reads a moved run using explicit current path roots.
// Empty Workspace keeps the recorded workspace; empty State uses stateDir.
// It preserves historical data and pinned harness evidence exactly as the
// engine does. Reading does not run adapters or repair worktree links.
func ReadJournalWithRoots(stateDir string, run RunID, roots PathRoots) ([]JournalRecord, error) {
	if roots.State == "" {
		roots.State = stateDir
	}
	state, err := filepath.Abs(roots.State)
	if err != nil {
		return nil, err
	}
	workspace := roots.Workspace
	if workspace != "" {
		workspace, err = filepath.Abs(workspace)
		if err != nil {
			return nil, err
		}
	}
	j := &rootedJournal{Journal: FileJournal(stateDir), workspace: workspace, state: state, active: map[RunID]PathRoots{}}
	unlock, err := j.Lock(run)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return j.Records(run)
}

func (j *rootedJournal) recordedHolder(run RunID) (LockHolder, bool) {
	if h, ok := j.Journal.(interface {
		recordedHolder(RunID) (LockHolder, bool)
	}); ok {
		return h.recordedHolder(run)
	}
	return LockHolder{}, false
}

func (j *rootedJournal) lockState(run RunID) LockState {
	if h, ok := j.Journal.(interface{ lockState(RunID) LockState }); ok {
		return h.lockState(run)
	}
	return LockState{}
}

func (j *rootedJournal) heldNow(run RunID) (held, known bool) {
	h, ok := j.Journal.(interface{ heldNow(RunID) (bool, bool) })
	if !ok {
		return false, true
	}
	return h.heldNow(run)
}

func (j *rootedJournal) store() stateStore {
	s, _ := j.Journal.(stateStore)
	return s
}

func (j *rootedJournal) isSQLiteRun(run RunID) bool {
	s := j.store()
	return s != nil && s.isSQLiteRun(run)
}

func (j *rootedJournal) firstEvent(run RunID, locked bool) (JournalRecord, error) {
	s := j.store()
	if s == nil {
		return JournalRecord{}, errNoLockFreeRead
	}
	rec, err := s.firstEvent(run, locked)
	if err != nil {
		return JournalRecord{}, err
	}
	origin, roots := j.rootsFromFirst(rec)
	if rec.Roots == nil {
		rec.Roots = &origin
	}
	out, err := j.rootRecords(origin, roots, []JournalRecord{rec})
	if err != nil {
		return JournalRecord{}, err
	}
	if locked {
		j.set(run, roots)
	}
	return out[0], nil
}

func (j *rootedJournal) maxEventSeq(run RunID, locked bool) (int64, error) {
	s := j.store()
	if s == nil {
		return 0, errNoLockFreeRead
	}
	return s.maxEventSeq(run, locked)
}

func (j *rootedJournal) eventBySeq(run RunID, seq int64, first JournalRecord, locked bool) (JournalRecord, bool, error) {
	s := j.store()
	if s == nil {
		return JournalRecord{}, false, errNoLockFreeRead
	}
	rec, ok, err := s.eventBySeq(run, seq, first, locked)
	if err != nil || !ok {
		return rec, ok, err
	}
	origin, roots := j.rootsFromFirst(first)
	out, err := j.rootRecords(origin, roots, []JournalRecord{rec})
	if err != nil {
		return JournalRecord{}, false, err
	}
	return out[0], true, nil
}

func (j *rootedJournal) readEventsAfter(run RunID, afterSeq int64, first JournalRecord, locked bool) ([]JournalRecord, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	recs, err := s.readEventsAfter(run, afterSeq, first, locked)
	if err != nil {
		return nil, err
	}
	origin, roots := j.rootsFromFirst(first)
	return j.rootRecords(origin, roots, recs)
}

func (j *rootedJournal) loadCachedState(run RunID, def *Def, defHash string, first JournalRecord, _ PathRoots, locked bool) (st *runState, cachedFirst JournalRecord, cachedSeq int64, tail []JournalRecord, ok bool, err error) {
	s := j.store()
	if s == nil {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	origin, roots := j.rootsFromFirst(first)
	st, cachedFirst, cachedSeq, tail, ok, err = s.loadCachedState(run, def, defHash, first, roots, locked)
	if err != nil || !ok {
		return st, cachedFirst, cachedSeq, tail, ok, err
	}
	if locked {
		j.set(run, roots)
	}
	tail, err = j.rootRecords(origin, roots, tail)
	if err != nil {
		return nil, JournalRecord{}, 0, nil, false, err
	}
	return st, cachedFirst, cachedSeq, tail, true, nil
}

func (j *rootedJournal) saveCachedState(run RunID, st *runState, first JournalRecord, lastSeq int64, defHash string, _ PathRoots, dirtyIDs map[string]bool, allDirty bool, usage usageCacheDelta) error {
	s := j.store()
	if s == nil {
		return nil
	}
	j.mu.Lock()
	roots, ok := j.active[run]
	j.mu.Unlock()
	if !ok {
		_, roots = j.rootsFromFirst(first)
	}
	if first.Roots == nil {
		r := roots
		first.Roots = &r
	}
	return s.saveCachedState(run, st, first, lastSeq, defHash, roots, dirtyIDs, allDirty, usage)
}

func (j *rootedJournal) lastKeyedEffectOutcome(run RunID, adapter, op string, keys []string, locked bool) (string, error) {
	s := j.store()
	if s == nil {
		return "", errNoLockFreeRead
	}
	return s.lastKeyedEffectOutcome(run, adapter, op, keys, locked)
}

func (j *rootedJournal) statsEvents(run RunID, locked bool) ([]JournalRecord, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	return s.statsEvents(run, locked)
}

func (j *rootedJournal) instanceLastAt(run RunID, maxSeq int64, locked bool) (map[string]time.Time, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	return s.instanceLastAt(run, maxSeq, locked)
}

func (j *rootedJournal) unitHistoryEvents(run RunID, locked bool) ([]JournalRecord, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	return s.unitHistoryEvents(run, locked)
}

func (j *rootedJournal) lastPromptFetchRecord(run RunID, inst, state string, attempt int, first JournalRecord, locked bool) (JournalRecord, bool, error) {
	s := j.store()
	if s == nil {
		return JournalRecord{}, false, errNoLockFreeRead
	}
	rec, ok, err := s.lastPromptFetchRecord(run, inst, state, attempt, first, locked)
	if err != nil || !ok {
		return rec, ok, err
	}
	origin, roots := j.rootsFromFirst(first)
	out, err := j.rootRecords(origin, roots, []JournalRecord{rec})
	if err != nil {
		return JournalRecord{}, false, err
	}
	return out[0], true, nil
}

func (j *rootedJournal) lastHandOutSeq(run RunID, locked bool) (int64, error) {
	s := j.store()
	if s == nil {
		return 0, errNoLockFreeRead
	}
	return s.lastHandOutSeq(run, locked)
}

func (j *rootedJournal) eventsByKinds(run RunID, first JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	recs, err := s.eventsByKinds(run, first, locked, kinds...)
	if err != nil {
		return nil, err
	}
	origin, roots := j.rootsFromFirst(first)
	return j.rootRecords(origin, roots, recs)
}

func (j *rootedJournal) instanceKindEvents(run RunID, inst string, first JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	recs, err := s.instanceKindEvents(run, inst, first, locked, kinds...)
	if err != nil {
		return nil, err
	}
	origin, roots := j.rootsFromFirst(first)
	return j.rootRecords(origin, roots, recs)
}

func (j *rootedJournal) artifactEvents(run RunID, first JournalRecord, locked bool) ([]JournalRecord, error) {
	s := j.store()
	if s == nil {
		return nil, errNoLockFreeRead
	}
	recs, err := s.artifactEvents(run, first, locked)
	if err != nil {
		return nil, err
	}
	origin, roots := j.rootsFromFirst(first)
	return j.rootRecords(origin, roots, recs)
}

func (j *rootedJournal) usageMaterializedState(run RunID, locked bool) (int64, bool, bool, error) {
	s := j.store()
	if s == nil {
		return 0, false, false, errNoLockFreeRead
	}
	return s.usageMaterializedState(run, locked)
}

func (j *rootedJournal) usageUnitsMatch(run RunID, units []UnitUsageRow, locked bool) (bool, error) {
	s := j.store()
	if s == nil {
		return false, errNoLockFreeRead
	}
	return s.usageUnitsMatch(run, units, locked)
}

func (j *rootedJournal) saveUsageTables(run RunID, rep UsageReport, lastSeq int64, complete bool) error {
	s := j.store()
	if s == nil {
		return nil
	}
	return s.saveUsageTables(run, rep, lastSeq, complete)
}
