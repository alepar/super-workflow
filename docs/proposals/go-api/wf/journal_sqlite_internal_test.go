package wf

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// TestSQLiteLoadCacheSnapshotIsolation deterministically reproduces the race
// where an unlocked preFold reads store_meta at cached_seq=K, then a writer
// appends a transition + commits saveCachedState at cached_seq=N before the
// reader reads instances and tail events. Without a single read transaction
// spanning all three queries, the reader sees instances at N plus tail events
// K+1..N and double-applies the transition (e.g. Visits["Done"]==2 vs 1).
func TestSQLiteLoadCacheSnapshotIsolation(t *testing.T) {
	type stepWork struct{}
	type stepDone struct{}
	mkDef := func() *Def {
		d := New("sqlite-snapshot-iso")
		w := NewAgent[stepWork, string](d)
		done := NewTerminal[stepDone](d, Success)
		w.Spec(PromptText("Say ok."), Retry[stepWork](Const(2), w.To(done, "exhausted")))
		w.Then(w.To(done, "accepted"))
		return d
	}

	for _, tc := range []struct {
		name      string
		activeWAL bool
	}{
		{name: "active-wal", activeWAL: true},
		{name: "idle-immutable-fallback", activeWAL: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			ws := t.TempDir()
			d := mkDef()
			e1 := NewEngine(FileJournal(state), nil, EngineOptions{
				Defs: []*Def{d}, Workspace: ws, StateRoot: state, RunID: "iso1",
			}).(*Engine)
			e2 := NewEngine(FileJournal(state), nil, EngineOptions{
				Defs: []*Def{d}, Workspace: ws, StateRoot: state, RunID: "iso1",
			}).(*Engine)

			run, err := e1.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			ins, err := e1.Next(run, "")
			if err != nil || len(ins) != 1 {
				t.Fatalf("Next = %v, %v", ins, err)
			}

			// In active-wal mode, keep a writer connection open so run.db-wal
			// exists before the reader starts (matching a busy run where done
			// holds the run lock while prompt pre-folds).
			if tc.activeWAL {
				walDB, err := openSQLiteRun(filepath.Join(state, "runs", string(run), sqliteFile), false)
				if err != nil {
					t.Fatal(err)
				}
				defer walDB.Close()
			}

			// Inject a full writer Submit (appending Submitted + Accepted +
			// Transition to stepDone + RunEnded + saveCachedState) right after
			// the unlocked reader reads store_meta and before it reads instances
			// and tail events.
			var writeErr error
			sqliteLoadCacheAfterMetaHook = func() {
				sqliteLoadCacheAfterMetaHook = nil
				_, writeErr = e2.Submit(run, Submission{Token: ins[0].Token, Output: json.RawMessage(`"ok"`)})
			}
			t.Cleanup(func() { sqliteLoadCacheAfterMetaHook = nil })

			pre := e1.preFold(run)
			sqliteLoadCacheAfterMetaHook = nil
			if writeErr != nil {
				t.Fatalf("concurrent Submit: %v", writeErr)
			}
			if pre == nil || !pre.fromCache {
				t.Fatalf("expected preFold from SQLite cache, got %+v", pre)
			}

			// Acquiring the run lock and loading from pre must fold only the
			// unapplied delta and match a fresh full fold (verifyCachedFold).
			unlock, err := e1.j.Lock(run)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			c, _, err := e1.loadLockedCycle(run, true, nil, nil, pre)
			if err != nil {
				t.Fatalf("loadLockedCycle: %v", err)
			}
			if got := c.st.insts[""].Visits["stepDone"]; got != 1 {
				t.Fatalf("Visits[stepDone] = %d, want 1", got)
			}
		})
	}
}

func TestMemJournalUnitHistoryPreservesChildSettledData(t *testing.T) {
	j := MemJournal().(*memJournal)
	run := RunID("mem-hist-1")
	unlock, err := j.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	payload, err := json.Marshal(ChildSettledData{ID: "child-2", Cancelled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Append(JournalRecord{Run: run, Kind: JournalChildSettled, Data: payload}); err != nil {
		t.Fatal(err)
	}
	recs, err := j.unitHistoryEvents(run, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || string(recs[0].Data) != string(payload) {
		t.Fatalf("memJournal.unitHistoryEvents = %+v, want preserved ChildSettledData %s", recs, payload)
	}
}
