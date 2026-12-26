package wf

import (
	"bytes"
	"fmt"
	"reflect"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/internal/foldcheck"
)

// unlockedReader is a journal that reads a run's committed records without
// its lock, for a fold made before the lock is taken (preFold). A journal
// without it is folded under the lock only.
type unlockedReader interface {
	ReadUnlocked(run RunID) ([]JournalRecord, error)
}

// prefolded is a run folded from the records read with no lock: what an
// acquisition of the lock builds on (foldUnder), so that the fold of the
// whole journal, the largest part of a lock acquisition on a long run, runs
// outside the lock. On SQLite-backed runs, preFold loads the disposable
// materialized state cache plus only tail events beyond cached_seq.
type prefolded struct {
	recs      []JournalRecord
	def       *Def
	st        *runState
	fromCache bool
	first     JournalRecord
	lastSeq   int64
	defHash   string
	dirtyIDs  map[string]bool
	allDirty  bool
}

// preFold folds run from its committed records read with no lock; nil when
// the journal cannot read so, or the read or the fold fails (the fold under
// the lock then reports it).
func (e *Engine) preFold(run RunID) *prefolded {
	if s, ok := e.j.(stateStore); ok && s.isSQLiteRun(run) {
		if p := e.preFoldSQLite(s, run); p != nil {
			return p
		}
	}
	ur, ok := e.j.(unlockedReader)
	if !ok {
		return nil
	}
	recs, err := ur.ReadUnlocked(run)
	if err != nil || len(recs) == 0 {
		return nil
	}
	if foldcheck.On() && len(recs) > 1 {
		// Checked folds build on a shorter prefix, so that every
		// acquisition folds a delta, and the check compares it with the
		// full fold, even where nothing appends before the lock.
		recs = recs[:1+(37*len(recs))%(len(recs)-1)]
	}
	def, err := e.defFor(recs[0])
	if err != nil {
		return nil
	}
	st, err := foldRun(recs, def)
	if err != nil {
		return nil
	}
	return &prefolded{recs: recs, def: def, st: st}
}

func (e *Engine) preFoldSQLite(s stateStore, run RunID) *prefolded {
	first, err := s.firstEvent(run, false)
	if err != nil {
		return nil
	}
	def, err := e.defFor(first)
	if err != nil {
		return nil
	}
	roots, err := e.storePinnedAssetRoots(s, run, first, false, def)
	if err != nil {
		return nil
	}
	defHash, err := definitionHashAssetsChecked(def, roots)
	if err != nil {
		return nil
	}
	st, cachedFirst, cachedSeq, tail, hit, err := s.loadCachedState(run, def, defHash, first, PathRoots{}, false)
	if err != nil || !hit {
		return nil
	}
	var dirtyIDs map[string]bool
	allDirty := false
	hasMigrated := false
	if h := foldHistoryHook; h != nil && len(tail) > 0 {
		h(len(tail))
	}
	for _, r := range tail {
		if r.Kind == JournalMigrated {
			hasMigrated = true
		}
		if err := st.apply(r); err != nil {
			return nil
		}
		ids, all := dirtyInstancesForRecord(st, r)
		if all {
			allDirty = true
		} else {
			for _, id := range ids {
				if dirtyIDs == nil {
					dirtyIDs = map[string]bool{}
				}
				dirtyIDs[id] = true
			}
		}
	}
	if hasMigrated {
		defHash = foldedDefHash(def, st)
	}
	lastSeq := cachedSeq
	if len(tail) > 0 {
		lastSeq = tail[len(tail)-1].Seq
	}
	return &prefolded{
		def:       def,
		st:        st,
		fromCache: true,
		first:     cachedFirst,
		lastSeq:   lastSeq,
		defHash:   defHash,
		dirtyIDs:  dirtyIDs,
		allDirty:  allDirty,
	}
}

// verifyCachedFold compares a cache-derived runState against a fresh full fold
// of all committed events when foldcheck is enabled.
func verifyCachedFold(recs []JournalRecord, def *Def, st *runState, label string) {
	if !foldcheck.On() {
		return
	}
	full, err := foldRunRaw(recs, def)
	if err != nil {
		panic(fmt.Sprintf("wf: fold check: %s cache fold succeeded on %d records, full fold failed: %v", label, len(recs), err))
	}
	if !reflect.DeepEqual(st, full) {
		var detail string
		if !reflect.DeepEqual(st.started, full.started) {
			detail += fmt.Sprintf("\nstarted: cache=%+v full=%+v", st.started, full.started)
		}
		if !reflect.DeepEqual(st.untilUnit, full.untilUnit) {
			detail += fmt.Sprintf("\nuntilUnit: cache=%+v full=%+v", st.untilUnit, full.untilUnit)
		}
		if !reflect.DeepEqual(st.segments, full.segments) {
			detail += fmt.Sprintf("\nsegments: cache=%+v full=%+v", st.segments, full.segments)
		}
		for _, id := range full.order {
			if !reflect.DeepEqual(st.insts[id], full.insts[id]) {
				detail += fmt.Sprintf("\ninst[%q]:\n  cache=%#v\n  full =%#v", id, st.insts[id], full.insts[id])
				if st.insts[id] != nil && full.insts[id] != nil && !reflect.DeepEqual(st.insts[id].Unit, full.insts[id].Unit) {
					detail += fmt.Sprintf("\n  unit cache=%#v\n  unit full =%#v", st.insts[id].Unit, full.insts[id].Unit)
				}
			}
		}
		panic(fmt.Sprintf("wf: fold check: %s cache fold of %d records differs from full fold:%s\ncache %s\nfull  %s", label, len(recs), detail, st.digest(), full.digest()))
	}
}

// foldUnder is foldRun(recs, def) for recs read under the run's lock. When
// p's records are an unchanged prefix of recs under the same definition, it
// folds only the records appended since onto p's state, which it takes over;
// otherwise (no p, a rewritten or shortened journal, another definition) it
// folds recs whole. The state is the same either way: the fold applies the
// records in order and reads nothing else. p holds nothing afterwards.
func foldUnder(p *prefolded, recs []JournalRecord, def *Def) (*runState, error) {
	st, _, err := foldOnto(p, recs, def)
	return st, err
}

// foldOnto is foldUnder, reporting whether it folded onto p.
func foldOnto(p *prefolded, recs []JournalRecord, def *Def) (_ *runState, onto bool, _ error) {
	if p != nil {
		// What p holds is let go as soon as this fold no longer needs it,
		// not when the verb returns.
		defer func() { p.recs, p.st = nil, nil }()
	}
	if p == nil || p.def != def || len(p.recs) == 0 || len(p.recs) > len(recs) || !sameRecords(p.recs, recs[:len(p.recs)]) {
		st, err := foldRun(recs, def)
		return st, false, err
	}
	st := p.st
	delta := recs[len(p.recs):]
	if h := foldHistoryHook; h != nil && len(delta) > 0 {
		h(len(delta))
	}
	for _, r := range delta {
		if err := st.apply(r); err != nil {
			return nil, true, err
		}
	}
	if foldcheck.On() {
		full, err := foldRunRaw(recs, def)
		if err != nil {
			panic(fmt.Sprintf("wf: fold check: the delta fold of %d+%d records succeeded, the full fold failed: %v", len(p.recs), len(recs)-len(p.recs), err))
		}
		if !reflect.DeepEqual(st, full) {
			panic(fmt.Sprintf("wf: fold check: the delta fold of %d+%d records differs from the full fold:\ndelta %s\nfull  %s", len(p.recs), len(recs)-len(p.recs), st.digest(), full.digest()))
		}
	}
	return st, true, nil
}

// sameRecords reports whether a and b hold the same records: every field
// the fold reads.
func sameRecords(a, b []JournalRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := &a[i], &b[i]
		if x.Seq != y.Seq || x.Kind != y.Kind || x.Run != y.Run || x.Instance != y.Instance || x.State != y.State ||
			x.Attempt != y.Attempt || x.Class != y.Class || x.DefHash != y.DefHash || x.RelativePaths != y.RelativePaths ||
			!x.At.Equal(y.At) || !sameZone(x.At, y.At) || !bytes.Equal(x.Data, y.Data) {
			return false
		}
		if (x.Roots == nil) != (y.Roots == nil) || x.Roots != nil && *x.Roots != *y.Roots {
			return false
		}
	}
	return true
}

func sameZone(a, b time.Time) bool {
	_, x := a.Zone()
	_, y := b.Zone()
	return x == y
}
