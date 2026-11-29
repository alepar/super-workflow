package wf_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// readJournalJSONL returns the run's decoded journal records rendered as JSON
// Lines, supporting both SQLite run.db and legacy journal.jsonl runs.
func readJournalJSONL(t *testing.T, state string, run wf.RunID) []byte {
	t.Helper()
	recs, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// readRawJournalRecords reads on-disk records through FileJournal (preserving
// RelativePaths and path tokens) without mutating the run.
func readRawJournalRecords(t *testing.T, state string, run wf.RunID) []wf.JournalRecord {
	t.Helper()
	j := wf.FileJournal(state)
	unlock, err := j.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	recs, err := j.Records(run)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func sqliteTestDef(name string) *wf.Def {
	type sWork struct{}
	type sDone struct{}
	d := wf.New(name)
	w := wf.NewAgent[sWork, string](d)
	done := wf.NewTerminal[sDone](d, wf.Success)
	w.Spec(wf.PromptText("Say ok."), wf.Retry[sWork](wf.Const(2), w.To(done, "exhausted")))
	w.Then(w.To(done, "accepted"))
	return d
}

func TestSQLiteStoreCreatesRunDBAndCachesState(t *testing.T) {
	state := t.TempDir()
	ws := t.TempDir()
	d := sqliteTestDef("sqlite-basic")
	j := wf.FileJournal(state)
	e := wf.NewEngine(j, nil, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunID:     "sq1",
	})
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(state, "runs", string(run))
	if _, err := os.Stat(filepath.Join(runDir, "run.db")); err != nil {
		t.Fatalf("expected run.db to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "journal.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expected no journal.jsonl for new SQLite run, err=%v", err)
	}
	ins, err := e.Next(run, "")
	if err != nil || len(ins) != 1 {
		t.Fatalf("Next = %v, %v; want 1 instruction", ins, err)
	}
	if _, err := e.Status(run); err != nil {
		t.Fatalf("Status: %v", err)
	}
	if _, err := e.Submit(run, wf.Submission{Token: ins[0].Token, Output: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	st, err := e.Status(run)
	if err != nil {
		t.Fatalf("Status after Submit: %v", err)
	}
	if st.Phase != wf.RunEnded {
		t.Fatalf("Phase = %s, want ended", st.Phase)
	}
	recs, err := wf.ReadJournal(state, run)
	if err != nil || len(recs) < 4 {
		t.Fatalf("ReadJournal = %d recs, %v", len(recs), err)
	}
	// Verify store_meta cache is populated up to the final seq.
	db, err := sql.Open("sqlite", filepath.Join(runDir, "run.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var fmtVer, cacheVer int
	var cachedSeq, maxSeq int64
	if err := db.QueryRow(`SELECT format_version, cache_schema_version, cached_seq FROM store_meta WHERE id = 1`).Scan(&fmtVer, &cacheVer, &cachedSeq); err != nil {
		t.Fatalf("store_meta query: %v", err)
	}
	if err := db.QueryRow(`SELECT MAX(seq) FROM events`).Scan(&maxSeq); err != nil {
		t.Fatalf("events MAX(seq): %v", err)
	}
	if fmtVer != 1 || cacheVer != 1 || cachedSeq != maxSeq {
		t.Fatalf("store_meta = (fmt=%d, cache=%d, cachedSeq=%d), events maxSeq=%d", fmtVer, cacheVer, cachedSeq, maxSeq)
	}
}

func TestSQLiteStoreCacheSchemaVersionRebuilds(t *testing.T) {
	state := t.TempDir()
	ws := t.TempDir()
	d := sqliteTestDef("sqlite-cache-rebuild")
	e := wf.NewEngine(wf.FileJournal(state), nil, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunID:     "sq-rebuild",
	})
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e.Next(run, "")
	if err != nil || len(ins) != 1 {
		t.Fatalf("Next = %v, %v", ins, err)
	}
	dbPath := filepath.Join(state, "runs", string(run), "run.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = 999 WHERE id = 1`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	// Read-only Status still succeeds by falling back to events.
	st, err := e.Status(run)
	if err != nil {
		t.Fatalf("Status with bumped cache_schema_version: %v", err)
	}
	if st.Phase == wf.RunEnded {
		t.Fatalf("unexpected ended phase before submit")
	}
	// Next write rebuilds cache back to schema version 1.
	if _, err := e.Submit(run, wf.Submission{Token: ins[0].Token, Output: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("Submit after cache mismatch: %v", err)
	}
	db, err = sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cacheVer int
	if err := db.QueryRow(`SELECT cache_schema_version FROM store_meta WHERE id = 1`).Scan(&cacheVer); err != nil {
		t.Fatal(err)
	}
	if cacheVer != 1 {
		t.Fatalf("cache_schema_version after rebuild = %d, want 1", cacheVer)
	}
}

func TestSQLiteStoreNewerFormatRefusesLoudly(t *testing.T) {
	state := t.TempDir()
	ws := t.TempDir()
	d := sqliteTestDef("sqlite-newer-fmt")
	e := wf.NewEngine(wf.FileJournal(state), nil, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunID:     "sq-newer",
	})
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(state, "runs", string(run), "run.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE store_meta SET format_version = 99 WHERE id = 1`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	_, err = e.Status(run)
	if !errors.Is(err, wf.ErrUnavailable) || !strings.Contains(err.Error(), "format 99") {
		t.Fatalf("Status on newer format_version = %v; want ErrUnavailable naming format 99", err)
	}
	_, err = wf.ReadJournal(state, run)
	if !errors.Is(err, wf.ErrUnavailable) || !strings.Contains(err.Error(), "format 99") {
		t.Fatalf("ReadJournal on newer format_version = %v; want ErrUnavailable naming format 99", err)
	}
}

func TestSQLiteStoreLegacyJSONLCompatibility(t *testing.T) {
	state := t.TempDir()
	ws := t.TempDir()
	d := sqliteTestDef("sqlite-legacy")

	// Start the run with legacy JSONL storage.
	legacyEng := wf.NewEngine(wf.LegacyJSONLJournal(state), nil, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunID:     "leg1",
	})
	run, err := legacyEng.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(state, "runs", string(run))
	if _, err := os.Stat(filepath.Join(runDir, "journal.jsonl")); err != nil {
		t.Fatalf("expected legacy journal.jsonl: %v", err)
	}

	// Open with default FileJournal: must keep reading and appending journal.jsonl.
	eng := wf.NewEngine(wf.FileJournal(state), nil, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
	})
	runs, err := wf.FileJournal(state).Runs()
	if err != nil || len(runs) != 1 || runs[0] != run {
		t.Fatalf("Runs() = %v, %v; want [%s]", runs, err, run)
	}
	ins, err := eng.Next(run, "")
	if err != nil || len(ins) != 1 {
		t.Fatalf("Next on legacy run = %v, %v", ins, err)
	}
	if _, err := eng.Submit(run, wf.Submission{Token: ins[0].Token, Output: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("Submit on legacy run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runDir, "run.db")); !os.IsNotExist(err) {
		t.Fatalf("legacy JSONL run should not create run.db, err=%v", err)
	}
	st, err := eng.Status(run)
	if err != nil || st.Phase != wf.RunEnded {
		t.Fatalf("Status on legacy run = %+v, %v", st, err)
	}
}

func TestSQLiteStoreCorruptDBReportsErrCorruptJournal(t *testing.T) {
	state := t.TempDir()
	runDir := filepath.Join(state, "runs", "corrupt1")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.db"), []byte("not a sqlite database at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := wf.ReadJournal(state, "corrupt1")
	if !errors.Is(err, wf.ErrCorruptJournal) {
		t.Fatalf("ReadJournal on corrupt run.db = %v; want ErrCorruptJournal", err)
	}
}

func TestSQLiteStoreRewindForkIndependent(t *testing.T) {
	state := t.TempDir()
	ws := t.TempDir()
	type rWork struct{}
	type rFail struct{}
	d := wf.New("sqlite-fork")
	w := wf.NewAgent[rWork, string](d)
	fail := wf.NewTerminal[rFail](d, wf.Stopped)
	d.OnFailure(wf.Blocked, fail)
	w.Spec(wf.PromptText("Say ok."), wf.Retry[rWork](wf.Const(1), w.To(fail, "exhausted")))
	w.Then(w.To(fail, "stopped"))

	e := wf.NewEngine(wf.FileJournal(state), nil, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunID:     "src1",
	})
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e.Next(run, "")
	if err != nil || len(ins) != 1 {
		t.Fatalf("Next = %v, %v", ins, err)
	}
	if _, err := e.Submit(run, wf.Submission{Token: ins[0].Token, Output: json.RawMessage(`"ok"`)}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	beforeSrc, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := e.(*wf.Engine).Rewind(run, "died")
	if err != nil {
		t.Fatalf("Rewind: %v", err)
	}
	forkID := rep.Run
	if _, err := os.Stat(filepath.Join(state, "runs", string(forkID), "run.db")); err != nil {
		t.Fatalf("expected fork run.db: %v", err)
	}
	forkIns, err := e.Next(forkID, "")
	if err != nil || len(forkIns) != 1 {
		t.Fatalf("fork Next = %v, %v", forkIns, err)
	}
	afterSrc, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeSrc, afterSrc) {
		t.Fatalf("source run changed after fork: %d -> %d recs", len(beforeSrc), len(afterSrc))
	}
}
