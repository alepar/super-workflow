package wf

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Per-run SQLite store (sw-pmvy).
//
// Owns: storing a run's append-only events table, indexed lookup columns, and
// disposable materialized state cache (store_meta + instances) in
// <dir>/runs/<run-id>/run.db. Writer serialization stays on the per-run flock
// and turnstile (journal_file.go); SQLite WAL gives lock-free snapshot reads
// and atomic multi-record group commits.
// Does not: replace legacy journal.jsonl reading (existing JSONL runs remain
// readable and writable through fileJournal's legacy path).
// Extend by: bumping sqliteFormatVersion for incompatible schema changes, or
// sqliteCacheVersion for disposable cache layout changes.

const sqliteFile = "run.db"

func sqliteURI(path string, readOnly, immutable bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		q.Set("mode", "ro")
		if immutable {
			q.Set("immutable", "1")
		}
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(FULL)")
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: q.Encode()}
	return u.String()
}

const (
	sqliteErrCorrupt = 11
	sqliteErrNotADB  = 26
)

func sqliteWrapErr(err error) error {
	if err == nil {
		return nil
	}
	var se interface{ Code() int }
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqliteErrCorrupt, sqliteErrNotADB:
			return fmt.Errorf("%w: %v", ErrCorruptJournal, err)
		}
	}
	return err
}

func isNewerFormatErr(err error) bool {
	return errors.Is(err, ErrNewerFormat)
}

func openSQLiteRun(path string, readOnly bool) (*sql.DB, error) {
	return openSQLiteRunMode(path, readOnly, false)
}

func openSQLiteRunMode(path string, readOnly, immutable bool) (*sql.DB, error) {
	if readOnly {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", sqliteURI(path, readOnly, immutable))
	if err != nil {
		return nil, sqliteWrapErr(err)
	}
	db.SetMaxOpenConns(1)
	if !readOnly {
		if err := sqliteInitSchema(db); err != nil {
			db.Close()
			return nil, sqliteWrapErr(err)
		}
	}
	if err := sqliteCheckFormat(db); err != nil {
		db.Close()
		return nil, sqliteWrapErr(err)
	}
	return db, nil
}

func sqliteFileHeader(path string) ([100]byte, bool) {
	var hdr [100]byte
	f, err := os.Open(path)
	if err != nil {
		return hdr, false
	}
	defer f.Close()
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return hdr, false
	}
	return hdr, true
}

// withSQLiteReadOnly runs fn against a read-only connection to path. When no
// active WAL sidecar exists, it first opens with immutable=1 so read-only calls
// never create -wal/-shm files or alter the run directory's mtime; if a writer
// touches the database concurrently (detected via -wal appearance, size/mtime,
// or SQLite's 100-byte header change counter), it retries with a WAL-aware
// read-only open.
func withSQLiteReadOnly(path string, fn func(*sql.DB) error) error {
	fi1, err := os.Stat(path)
	if err != nil {
		return err
	}
	if _, walErr := os.Stat(path + "-wal"); errors.Is(walErr, fs.ErrNotExist) {
		hdr1, hasHdr1 := sqliteFileHeader(path)
		db, oerr := openSQLiteRunMode(path, true, true)
		if oerr == nil {
			qerr := sqliteWrapErr(fn(db))
			_ = db.Close()
			if qerr == nil {
				if _, walErr2 := os.Stat(path + "-wal"); errors.Is(walErr2, fs.ErrNotExist) {
					hdr2, hasHdr2 := sqliteFileHeader(path)
					if fi2, statErr := os.Stat(path); statErr == nil && fi2.Size() == fi1.Size() && fi2.ModTime().Equal(fi1.ModTime()) && hasHdr1 && hasHdr2 && hdr1 == hdr2 {
						return nil
					}
				}
			} else if errors.Is(qerr, ErrUnknownRun) || isNewerFormatErr(qerr) {
				return qerr
			}
		} else if isNewerFormatErr(oerr) {
			return oerr
		}
	}
	db, err := openSQLiteRunMode(path, true, false)
	if err != nil {
		return err
	}
	defer db.Close()
	return sqliteWrapErr(fn(db))
}

const sqliteSchemaDDL = `
CREATE TABLE IF NOT EXISTS store_meta (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	format_version INTEGER NOT NULL,
	cache_schema_version INTEGER NOT NULL DEFAULT 0,
	def_hash TEXT NOT NULL DEFAULT '',
	roots_workspace TEXT NOT NULL DEFAULT '',
	roots_state TEXT NOT NULL DEFAULT '',
	cached_seq INTEGER NOT NULL DEFAULT 0,
	usage_seq INTEGER NOT NULL DEFAULT 0,
	usage_complete INTEGER NOT NULL DEFAULT 0,
	first_rec BLOB,
	run_meta BLOB
);
CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY,
	kind INTEGER NOT NULL,
	run_id TEXT NOT NULL,
	instance_id TEXT NOT NULL,
	state TEXT NOT NULL,
	attempt INTEGER NOT NULL,
	class INTEGER NOT NULL,
	def_hash TEXT NOT NULL,
	at TEXT NOT NULL,
	relative_paths INTEGER NOT NULL,
	roots_workspace TEXT NOT NULL DEFAULT '',
	roots_state TEXT NOT NULL DEFAULT '',
	data BLOB NOT NULL,
	effect_key TEXT NOT NULL DEFAULT '',
	effect_legacy_key TEXT NOT NULL DEFAULT '',
	effect_intent INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_events_kind_seq ON events(kind, seq);
CREATE INDEX IF NOT EXISTS idx_events_instance_seq ON events(instance_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_effect_key ON events(effect_key, seq) WHERE effect_key != '';
CREATE INDEX IF NOT EXISTS idx_events_effect_intent ON events(effect_intent, seq) WHERE effect_intent != 0;
CREATE TABLE IF NOT EXISTS instances (
	id TEXT PRIMARY KEY,
	ord INTEGER NOT NULL,
	settled INTEGER NOT NULL,
	phase TEXT NOT NULL,
	blob BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_units (
	run_id TEXT NOT NULL,
	unit_name TEXT NOT NULL,
	ord INTEGER NOT NULL,
	instance_id TEXT NOT NULL,
	state TEXT NOT NULL,
	harness TEXT NOT NULL,
	model TEXT NOT NULL,
	effort TEXT NOT NULL DEFAULT '',
	attempt INTEGER NOT NULL DEFAULT 0,
	session_id TEXT NOT NULL DEFAULT '',
	outcome TEXT NOT NULL DEFAULT '',
	submission_refusals INTEGER NOT NULL DEFAULT 0,
	launch_cause TEXT NOT NULL DEFAULT '',
	labels_json TEXT NOT NULL,
	input_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	cache_read_tokens INTEGER NOT NULL,
	cache_write_tokens INTEGER NOT NULL,
	cache_write_5m_tokens INTEGER NOT NULL DEFAULT 0,
	cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL,
	total_tokens INTEGER NOT NULL,
	first_turn_input_tokens INTEGER NOT NULL DEFAULT 0,
	first_turn_cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	first_turn_cache_write_tokens INTEGER NOT NULL DEFAULT 0,
	cache_drop_count INTEGER NOT NULL DEFAULT 0,
	cache_drop_lost_tokens INTEGER NOT NULL DEFAULT 0,
	fork_cache_status TEXT NOT NULL DEFAULT '',
	fork_parent_context INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL,
	cost_reported INTEGER NOT NULL,
	partial INTEGER NOT NULL DEFAULT 0,
	usage_unavailable INTEGER NOT NULL DEFAULT 0,
	ended_at TEXT NOT NULL,
	PRIMARY KEY (run_id, unit_name)
);
CREATE TABLE IF NOT EXISTS usage_by_label (
	run_id TEXT NOT NULL,
	label TEXT NOT NULL,
	is_total INTEGER NOT NULL DEFAULT 0,
	ord INTEGER NOT NULL,
	unit_count INTEGER NOT NULL,
	unreported_cost_units INTEGER NOT NULL,
	unknown_usage_units INTEGER NOT NULL DEFAULT 0,
	partial_units INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL,
	cache_read_tokens INTEGER NOT NULL,
	cache_write_tokens INTEGER NOT NULL,
	cache_write_5m_tokens INTEGER NOT NULL DEFAULT 0,
	cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0,
	reasoning_tokens INTEGER NOT NULL,
	total_tokens INTEGER NOT NULL,
	cache_drop_count INTEGER NOT NULL DEFAULT 0,
	cache_drop_lost_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL,
	cost_reported INTEGER NOT NULL,
	PRIMARY KEY (run_id, label)
);
`

func sqliteStoreMetaUsageCols(q sqlQuerier) (hasSeq, hasComplete bool, err error) {
	rows, err := q.Query(`PRAGMA table_info(store_meta)`)
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, false, err
		}
		switch name {
		case "usage_seq":
			hasSeq = true
		case "usage_complete":
			hasComplete = true
		}
	}
	return hasSeq, hasComplete, rows.Err()
}

func sqliteTableHasCols(q sqlQuerier, table string, wantCols []string) (bool, error) {
	rows, err := q.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	seen := make(map[string]bool, len(wantCols))
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		seen[name] = true
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, col := range wantCols {
		if !seen[col] {
			return false, nil
		}
	}
	return true, nil
}

func sqliteUsageTablesHaveCurrentCols(q sqlQuerier) (bool, error) {
	okUnits, err := sqliteTableHasCols(q, "usage_units", []string{
		"effort",
		"attempt",
		"session_id",
		"outcome",
		"submission_refusals",
		"launch_cause",
		"cache_write_5m_tokens",
		"cache_write_1h_tokens",
		"first_turn_input_tokens",
		"first_turn_cache_read_tokens",
		"first_turn_cache_write_tokens",
		"cache_drop_count",
		"cache_drop_lost_tokens",
		"fork_cache_status",
		"fork_parent_context",
		"usage_unavailable",
	})
	if err != nil || !okUnits {
		return false, err
	}
	return sqliteTableHasCols(q, "usage_by_label", []string{
		"cache_write_5m_tokens",
		"cache_write_1h_tokens",
		"cache_drop_count",
		"cache_drop_lost_tokens",
		"unknown_usage_units",
		"partial_units",
	})
}

func sqliteInitSchema(db *sql.DB) error {
	if _, err := db.Exec(sqliteSchemaDDL); err != nil {
		return err
	}
	hasSeq, hasComplete, err := sqliteStoreMetaUsageCols(db)
	if err != nil {
		return err
	}
	if !hasSeq {
		if _, err := db.Exec(`ALTER TABLE store_meta ADD COLUMN usage_seq INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !hasComplete {
		if _, err := db.Exec(`ALTER TABLE store_meta ADD COLUMN usage_complete INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO store_meta (id, format_version) VALUES (1, ?)`, sqliteFormatVersion); err != nil {
		return err
	}
	colsOK, err := sqliteUsageTablesHaveCurrentCols(db)
	if err != nil {
		return err
	}
	if !colsOK {
		if _, err := db.Exec(`DROP TABLE IF EXISTS usage_units; DROP TABLE IF EXISTS usage_by_label`); err != nil {
			return err
		}
		if _, err := db.Exec(sqliteSchemaDDL); err != nil {
			return err
		}
		if _, err := db.Exec(`UPDATE store_meta SET usage_seq = 0, usage_complete = 0 WHERE id = 1`); err != nil {
			return err
		}
	}
	return nil
}

func sqliteCheckFormat(db *sql.DB) error {
	var ver int
	err := db.QueryRow(`SELECT format_version FROM store_meta WHERE id = 1`).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if ver > sqliteFormatVersion {
		return fmt.Errorf("%w: %w", ErrUnavailable, NewerFormat("run store", ver, sqliteFormatVersion))
	}
	if ver < 1 {
		return fmt.Errorf("%w: unsupported run store format version %d", ErrCorruptJournal, ver)
	}
	return nil
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func sqliteInsertEvent(ex sqlExecer, r JournalRecord) error {
	var effKey, effLegacy string
	var effIntent int64
	switch r.Kind {
	case JournalEffectIntent:
		var d EffectIntentData
		if json.Unmarshal(r.Data, &d) == nil {
			effKey, effLegacy = d.Effect.Key, d.Effect.LegacyKey
		}
	case JournalEffectResult:
		var d EffectResultData
		if json.Unmarshal(r.Data, &d) == nil {
			effIntent = d.Intent
		}
	}
	var rw, rs string
	if r.Roots != nil {
		rw, rs = r.Roots.Workspace, r.Roots.State
	}
	rel := 0
	if r.RelativePaths {
		rel = 1
	}
	at := ""
	if !r.At.IsZero() {
		at = r.At.Format(time.RFC3339Nano)
	}
	data := []byte(r.Data)
	if data == nil {
		data = []byte{}
	}
	_, err := ex.Exec(`INSERT INTO events (
		seq, kind, run_id, instance_id, state, attempt, class, def_hash, at,
		relative_paths, roots_workspace, roots_state, data,
		effect_key, effect_legacy_key, effect_intent
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Seq, int(r.Kind), string(r.Run), r.Instance, r.State, r.Attempt, int(r.Class), r.DefHash, at,
		rel, rw, rs, data,
		effKey, effLegacy, effIntent,
	)
	return err
}

func scanEventRow(rows *sql.Rows) (JournalRecord, error) {
	var (
		r      JournalRecord
		kind   int
		runID  string
		class  int
		atStr  string
		rel    int
		rw, rs string
		data   []byte
	)
	if err := rows.Scan(&r.Seq, &kind, &runID, &r.Instance, &r.State, &r.Attempt, &class, &r.DefHash, &atStr, &rel, &rw, &rs, &data); err != nil {
		return JournalRecord{}, err
	}
	r.Kind = JournalKind(kind)
	parsedRun, err := ParseRunID(runID)
	if err != nil {
		return JournalRecord{}, fmt.Errorf("%w: seq %d invalid run id %q: %v", ErrCorruptJournal, r.Seq, runID, err)
	}
	r.Run = parsedRun
	r.Class = OutcomeClass(class)
	r.RelativePaths = rel != 0
	if rw != "" || rs != "" {
		r.Roots = &PathRoots{Workspace: rw, State: rs}
	}
	if atStr != "" {
		t, err := time.Parse(time.RFC3339Nano, atStr)
		if err != nil {
			return JournalRecord{}, fmt.Errorf("%w: seq %d bad timestamp: %v", ErrCorruptJournal, r.Seq, err)
		}
		r.At = t
	}
	if len(data) > 0 {
		r.Data = json.RawMessage(append([]byte(nil), data...))
	}
	return r, nil
}

const eventSelectCols = `seq, kind, run_id, instance_id, state, attempt, class, def_hash, at, relative_paths, roots_workspace, roots_state, data`

type sqlQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func sqliteReadAfter(q sqlQuerier, afterSeq int64) ([]JournalRecord, error) {
	rows, err := q.Query(`SELECT `+eventSelectCols+` FROM events WHERE seq > ? ORDER BY seq ASC`, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JournalRecord
	var totalBytes int
	want := afterSeq + 1
	for rows.Next() {
		r, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		if r.Seq != want {
			return nil, fmt.Errorf("%w: seq %d after %d", ErrCorruptJournal, r.Seq, want-1)
		}
		want++
		totalBytes += len(r.Data)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if h := parseCommittedHook; h != nil && len(out) > 0 {
		h(totalBytes, len(out))
	}
	return out, nil
}

func sqliteMaxSeq(q sqlQuerier) (int64, error) {
	var n sql.NullInt64
	if err := q.QueryRow(`SELECT MAX(seq) FROM events`).Scan(&n); err != nil {
		return 0, err
	}
	if !n.Valid {
		return 0, nil
	}
	return n.Int64, nil
}

func sqliteHasCommittedEvent(path string) bool {
	var has bool
	err := withSQLiteReadOnly(path, func(db *sql.DB) error {
		var one int
		if err := db.QueryRow(`SELECT 1 FROM events WHERE seq = 1 LIMIT 1`).Scan(&one); err == nil {
			has = true
		}
		return nil
	})
	if isNotExist(err) {
		return false
	}
	if err != nil {
		// A corrupt or newer-format run.db is listed so Records reports the error.
		return true
	}
	return has
}

// sqliteLoadCacheAfterMetaHook is a test-only hook invoked inside
// sqliteLoadCache right after reading store_meta and before reading instances
// and events, to test WAL snapshot isolation deterministically.
var sqliteLoadCacheAfterMetaHook func()

// sqliteLoadCache loads the disposable materialized runState cache plus any
// uncommitted-to-cache tail events (seq > cached_seq). Callers must pass a
// read transaction (*sql.Tx) so store_meta, instances, and events are read
// from one atomic WAL snapshot. ok is false when the cache is absent, from
// another cache schema version, another definition hash, or different path
// roots: the caller then falls back to folding events.
func sqliteLoadCache(q sqlQuerier, def *Def, defHash string, wantRoots PathRoots) (st *runState, first JournalRecord, cachedSeq int64, tail []JournalRecord, ok bool, err error) {
	var (
		fmtVer, cacheVer int
		gotHash          string
		rw, rs           string
		firstRaw         []byte
		metaRaw          []byte
	)
	err = q.QueryRow(`SELECT format_version, cache_schema_version, def_hash, roots_workspace, roots_state, cached_seq, first_rec, run_meta FROM store_meta WHERE id = 1`).
		Scan(&fmtVer, &cacheVer, &gotHash, &rw, &rs, &cachedSeq, &firstRaw, &metaRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	if err != nil {
		return nil, JournalRecord{}, 0, nil, false, err
	}
	if h := sqliteLoadCacheAfterMetaHook; h != nil {
		h()
	}
	if fmtVer > sqliteFormatVersion {
		return nil, JournalRecord{}, 0, nil, false, fmt.Errorf("%w: %w", ErrUnavailable, NewerFormat("run store", fmtVer, sqliteFormatVersion))
	}
	if cacheVer != sqliteCacheVersion || gotHash != defHash || cachedSeq <= 0 || len(firstRaw) == 0 || len(metaRaw) == 0 {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	if rw != wantRoots.Workspace || rs != wantRoots.State {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	if err := json.Unmarshal(firstRaw, &first); err != nil {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	st, err = decodeRunMeta(metaRaw, def)
	if err != nil {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	rows, err := q.Query(`SELECT id, blob FROM instances ORDER BY ord ASC`)
	if err != nil {
		return nil, JournalRecord{}, 0, nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, JournalRecord{}, 0, nil, false, err
		}
		in, err := decodeInstance(blob)
		if err != nil {
			return nil, JournalRecord{}, 0, nil, false, nil
		}
		st.insts[id] = in
		st.order = append(st.order, id)
	}
	if err := rows.Err(); err != nil {
		return nil, JournalRecord{}, 0, nil, false, err
	}
	if err := linkInstanceDefs(st); err != nil {
		return nil, JournalRecord{}, 0, nil, false, nil
	}
	tail, err = sqliteReadAfter(q, cachedSeq)
	if err != nil {
		return nil, JournalRecord{}, 0, nil, false, err
	}
	return st, first, cachedSeq, tail, true, nil
}

// sqliteSaveCache persists run_meta and either all instances (allDirty) or
// only the dirty instances in dirtyIDs inside tx, recomputing and writing
// materialized usage tables only when usage state was dirtied or out of sync.
func sqliteSaveCache(tx *sql.Tx, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool, usage usageCacheDelta) error {
	var (
		prevCacheVer                              int
		prevDefHash, prevRW, prevRS               string
		prevCachedSeq, prevUsageSeq, prevComplete int64
	)
	if !allDirty {
		_ = tx.QueryRow(`SELECT
			cache_schema_version, def_hash, roots_workspace, roots_state, cached_seq,
			CASE WHEN typeof(usage_seq) = 'integer' THEN usage_seq ELSE 0 END,
			CASE WHEN typeof(usage_complete) = 'integer' THEN usage_complete ELSE 0 END
			FROM store_meta WHERE id = 1`).
			Scan(&prevCacheVer, &prevDefHash, &prevRW, &prevRS, &prevCachedSeq, &prevUsageSeq, &prevComplete)
	}
	prevUsageSynchronized := !allDirty &&
		prevCacheVer == sqliteCacheVersion &&
		prevDefHash == defHash &&
		prevRW == roots.Workspace &&
		prevRS == roots.State &&
		usage.cleanFrom > 0 &&
		prevCachedSeq == usage.cleanFrom &&
		prevUsageSeq == prevCachedSeq &&
		prevComplete != 0

	metaRaw, err := encodeRunMeta(st)
	if err != nil {
		return err
	}
	firstRaw, err := json.Marshal(first)
	if err != nil {
		return err
	}
	if prevUsageSynchronized && !usage.dirty {
		if _, err := tx.Exec(`UPDATE store_meta SET
			cache_schema_version = ?, def_hash = ?, roots_workspace = ?, roots_state = ?,
			cached_seq = ?, usage_seq = ?, usage_complete = 1, first_rec = ?, run_meta = ?
			WHERE id = 1`,
			sqliteCacheVersion, defHash, roots.Workspace, roots.State, lastSeq, lastSeq, firstRaw, metaRaw,
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`UPDATE store_meta SET
			cache_schema_version = ?, def_hash = ?, roots_workspace = ?, roots_state = ?,
			cached_seq = ?, first_rec = ?, run_meta = ?
			WHERE id = 1`,
			sqliteCacheVersion, defHash, roots.Workspace, roots.State, lastSeq, firstRaw, metaRaw,
		); err != nil {
			return err
		}
	}
	if allDirty {
		if _, err := tx.Exec(`DELETE FROM instances`); err != nil {
			return err
		}
	}
	stmt, err := tx.Prepare(`INSERT INTO instances (id, ord, settled, phase, blob)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			ord = excluded.ord,
			settled = excluded.settled,
			phase = excluded.phase,
			blob = excluded.blob`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for ord, id := range st.order {
		if !allDirty && !dirtyIDs[id] {
			continue
		}
		in := st.insts[id]
		if in == nil {
			continue
		}
		blob, err := encodeInstance(in)
		if err != nil {
			return err
		}
		settled := 0
		if in.Settled {
			settled = 1
		}
		if _, err := stmt.Exec(id, ord, settled, in.Phase, blob); err != nil {
			return err
		}
	}
	if prevUsageSynchronized && !usage.dirty {
		return nil
	}
	phase := RunRunning
	if st.ended {
		phase = RunEnded
	}
	rep := st.usageReport(first.Run, phase, nil, nil)
	full := !prevUsageSynchronized || usage.full || st.ended
	return sqliteWriteUsageTables(tx, first.Run, rep, lastSeq, st.endedUsageComplete(nil, nil), full, usage.units)
}

func sqliteBoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sqliteWriteUsageTables materializes usage_units and usage_by_label and
// updates store_meta.usage_seq and store_meta.usage_complete inside tx without
// touching events. When full is false, only rows in dirtyUnits (plus any
// coordinator row) are upserted into usage_units, and any stale coordinator row
// absent from rep.Units is deleted.
func sqliteWriteUsageTables(tx *sql.Tx, run RunID, rep UsageReport, lastSeq int64, complete, full bool, dirtyUnits map[string]bool) error {
	if full {
		if _, err := tx.Exec(`DELETE FROM usage_units`); err != nil {
			return err
		}
	}
	var unitStmt *sql.Stmt
	defer func() {
		if unitStmt != nil {
			_ = unitStmt.Close()
		}
	}()
	hasCoord := false
	for ord, row := range rep.Units {
		if row.UnitName == "coordinator" {
			hasCoord = true
		}
		if !full && !dirtyUnits[row.UnitName] && row.UnitName != "coordinator" {
			continue
		}
		if unitStmt == nil {
			var err error
			unitStmt, err = tx.Prepare(`INSERT INTO usage_units (
				run_id, unit_name, ord, instance_id, state, harness, model, effort, attempt, session_id, outcome, submission_refusals, launch_cause, labels_json,
				input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_5m_tokens, cache_write_1h_tokens,
				reasoning_tokens, total_tokens,
				first_turn_input_tokens, first_turn_cache_read_tokens, first_turn_cache_write_tokens,
				cache_drop_count, cache_drop_lost_tokens, fork_cache_status, fork_parent_context,
				cost_usd, cost_reported, partial, usage_unavailable, ended_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(run_id, unit_name) DO UPDATE SET
				ord = excluded.ord,
				instance_id = excluded.instance_id,
				state = excluded.state,
				harness = excluded.harness,
				model = excluded.model,
				effort = excluded.effort,
				attempt = excluded.attempt,
				session_id = excluded.session_id,
				outcome = excluded.outcome,
				submission_refusals = excluded.submission_refusals,
				launch_cause = excluded.launch_cause,
				labels_json = excluded.labels_json,
				input_tokens = excluded.input_tokens,
				output_tokens = excluded.output_tokens,
				cache_read_tokens = excluded.cache_read_tokens,
				cache_write_tokens = excluded.cache_write_tokens,
				cache_write_5m_tokens = excluded.cache_write_5m_tokens,
				cache_write_1h_tokens = excluded.cache_write_1h_tokens,
				reasoning_tokens = excluded.reasoning_tokens,
				total_tokens = excluded.total_tokens,
				first_turn_input_tokens = excluded.first_turn_input_tokens,
				first_turn_cache_read_tokens = excluded.first_turn_cache_read_tokens,
				first_turn_cache_write_tokens = excluded.first_turn_cache_write_tokens,
				cache_drop_count = excluded.cache_drop_count,
				cache_drop_lost_tokens = excluded.cache_drop_lost_tokens,
				fork_cache_status = excluded.fork_cache_status,
				fork_parent_context = excluded.fork_parent_context,
				cost_usd = excluded.cost_usd,
				cost_reported = excluded.cost_reported,
				partial = excluded.partial,
				usage_unavailable = excluded.usage_unavailable,
				ended_at = excluded.ended_at`)
			if err != nil {
				return err
			}
		}
		labels := row.Labels
		if labels == nil {
			labels = []string{}
		}
		labelsRaw, err := json.Marshal(labels)
		if err != nil {
			return err
		}
		if _, err := unitStmt.Exec(
			string(run), row.UnitName, ord, row.InstanceID, row.State, row.Harness, row.Model, row.Effort, row.Attempt, row.SessionID, string(row.Outcome), row.SubmissionRefusals, string(row.LaunchCause), string(labelsRaw),
			row.InputTokens, row.OutputTokens, row.CacheReadTokens, row.CacheWriteTokens, row.CacheWrite5mTokens, row.CacheWrite1hTokens,
			row.ReasoningTokens, row.TotalTokens,
			row.FirstTurnInputTokens, row.FirstTurnCacheReadTokens, row.FirstTurnCacheWriteTokens,
			row.CacheDropCount, row.CacheDropLostTokens, string(row.ForkCacheStatus), row.ForkParentContext,
			row.CostUSD,
			sqliteBoolInt(row.CostReported), sqliteBoolInt(row.Partial), sqliteBoolInt(row.UsageUnavailable), row.EndedAt,
		); err != nil {
			return err
		}
	}
	if !full && !hasCoord {
		if _, err := tx.Exec(`DELETE FROM usage_units WHERE run_id = ? AND unit_name = 'coordinator'`, string(run)); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`DELETE FROM usage_by_label`); err != nil {
		return err
	}
	labelStmt, err := tx.Prepare(`INSERT INTO usage_by_label (
		run_id, label, is_total, ord, unit_count, unreported_cost_units,
		unknown_usage_units, partial_units,
		input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_5m_tokens, cache_write_1h_tokens,
		reasoning_tokens, total_tokens, cache_drop_count, cache_drop_lost_tokens,
		cost_usd, cost_reported
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer labelStmt.Close()
	for ord, lu := range rep.ByLabel {
		if _, err := labelStmt.Exec(
			string(run), lu.Label, 0, ord, lu.UnitCount, lu.UnreportedCostUnits,
			lu.UnknownUsageUnits, lu.PartialUnits,
			lu.InputTokens, lu.OutputTokens, lu.CacheReadTokens, lu.CacheWriteTokens, lu.CacheWrite5mTokens, lu.CacheWrite1hTokens,
			lu.ReasoningTokens, lu.TotalTokens, lu.CacheDropCount, lu.CacheDropLostTokens,
			lu.CostUSD, sqliteBoolInt(lu.CostReported),
		); err != nil {
			return err
		}
	}
	if len(rep.Units) > 0 || rep.Phase == RunEnded {
		tot := rep.Total
		if _, err := labelStmt.Exec(
			string(run), "TOTAL", 1, len(rep.ByLabel), tot.UnitCount, tot.UnreportedCostUnits,
			tot.UnknownUsageUnits, tot.PartialUnits,
			tot.InputTokens, tot.OutputTokens, tot.CacheReadTokens, tot.CacheWriteTokens, tot.CacheWrite5mTokens, tot.CacheWrite1hTokens,
			tot.ReasoningTokens, tot.TotalTokens, tot.CacheDropCount, tot.CacheDropLostTokens,
			tot.CostUSD, sqliteBoolInt(tot.CostReported),
		); err != nil {
			return err
		}
	}

	_, err = tx.Exec(`UPDATE store_meta SET usage_seq = ?, usage_complete = ? WHERE id = 1`, lastSeq, sqliteBoolInt(complete))
	return err
}

// sqliteQueryKinds reads all events whose kind is in kinds, in seq order,
// using idx_events_kind_seq.
func sqliteQueryKinds(q sqlQuerier, kinds ...JournalKind) ([]JournalRecord, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	args := make([]any, len(kinds))
	var b strings.Builder
	b.WriteString(`SELECT ` + eventSelectCols + ` FROM events WHERE kind IN (`)
	for i, k := range kinds {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args[i] = int(k)
	}
	b.WriteString(`) ORDER BY seq ASC`)
	rows, err := q.Query(b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JournalRecord
	for rows.Next() {
		r, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sqliteLastKeyedOutcome finds the latest effect_result outcome matching
// (adapter, op, key/legacyKey) using idx_events_effect_key and
// idx_events_effect_intent, without scanning the full event log.
func sqliteLastKeyedOutcome(q sqlQuerier, adapter, op string, keys []string) (string, error) {
	if len(keys) == 0 {
		return "", nil
	}
	// Find matching intent seqs newest-first via effect_key / effect_legacy_key.
	args := make([]any, 0, len(keys)*2+1)
	args = append(args, int(JournalEffectIntent))
	var placeholders strings.Builder
	for i, k := range keys {
		if i > 0 {
			placeholders.WriteByte(',')
		}
		placeholders.WriteByte('?')
		args = append(args, k)
	}
	ph := placeholders.String()
	for _, k := range keys {
		args = append(args, k)
	}
	query := `SELECT ` + eventSelectCols + ` FROM events
		WHERE kind = ? AND (effect_key IN (` + ph + `) OR effect_legacy_key IN (` + ph + `))
		ORDER BY seq DESC`
	rows, err := q.Query(query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var intentSeqs []int64
	for rows.Next() {
		r, err := scanEventRow(rows)
		if err != nil {
			return "", err
		}
		var id EffectIntentData
		if json.Unmarshal(r.Data, &id) != nil {
			continue
		}
		if id.Effect.Adapter == adapter && id.Effect.Op == op && !id.Effect.NonIdempotent {
			intentSeqs = append(intentSeqs, r.Seq)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(intentSeqs) == 0 {
		return "", nil
	}
	// Find the latest effect_result referencing any of those intent seqs.
	resArgs := make([]any, 0, len(intentSeqs)+1)
	resArgs = append(resArgs, int(JournalEffectResult))
	var rph strings.Builder
	for i, s := range intentSeqs {
		if i > 0 {
			rph.WriteByte(',')
		}
		rph.WriteByte('?')
		resArgs = append(resArgs, s)
	}
	var data []byte
	err = q.QueryRow(`SELECT data FROM events WHERE kind = ? AND effect_intent IN (`+rph.String()+`) ORDER BY seq DESC LIMIT 1`, resArgs...).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var rd EffectResultData
	if json.Unmarshal(data, &rd) != nil {
		return "", nil
	}
	return rd.Outcome, nil
}

// sqliteFirstRecord reads only seq=1 from run.db (used by defFor/peek).
func sqliteFirstRecord(q sqlQuerier) (JournalRecord, error) {
	rows, err := q.Query(`SELECT ` + eventSelectCols + ` FROM events WHERE seq = 1 LIMIT 1`)
	if err != nil {
		return JournalRecord{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return JournalRecord{}, err
		}
		return JournalRecord{}, ErrUnknownRun
	}
	return scanEventRow(rows)
}

// sqliteQueryStatsEvents reads only the lightweight records foldStats needs:
// AttemptStarted (with its small data) and completion/loss headers (without
// reading large Accepted/Refused JSON payloads).
func sqliteQueryStatsEvents(q sqlQuerier) ([]JournalRecord, error) {
	rows, err := q.Query(`SELECT seq, kind, instance_id, at,
		CASE WHEN kind = ? THEN data ELSE X'' END
		FROM events
		WHERE kind IN (?, ?, ?, ?, ?, ?, ?)
		ORDER BY seq ASC`,
		int(JournalAttemptStarted),
		int(JournalAttemptStarted),
		int(JournalAccepted),
		int(JournalRefused),
		int(JournalRouteOffCandidates),
		int(JournalLateVote),
		int(JournalAttemptLost),
		int(JournalWithdrawn),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JournalRecord
	for rows.Next() {
		var r JournalRecord
		var kind int
		var atStr string
		var data []byte
		if err := rows.Scan(&r.Seq, &kind, &r.Instance, &atStr, &data); err != nil {
			return nil, err
		}
		r.Kind = JournalKind(kind)
		if atStr != "" {
			if t, err := time.Parse(time.RFC3339Nano, atStr); err == nil {
				r.At = t
			}
		}
		if len(data) > 0 {
			r.Data = json.RawMessage(append([]byte(nil), data...))
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sqliteInstanceLastAt returns each instance's latest event timestamp up to
// maxSeq (0 = no cap) via idx_events_instance_seq without scanning payloads.
func sqliteInstanceLastAt(q sqlQuerier, maxSeq int64) (map[string]time.Time, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if maxSeq > 0 {
		rows, err = q.Query(`SELECT e.instance_id, e.at
			FROM events e
			INNER JOIN (SELECT instance_id, MAX(seq) AS max_seq FROM events WHERE seq <= ? GROUP BY instance_id) m
			ON e.seq = m.max_seq`, maxSeq)
	} else {
		rows, err = q.Query(`SELECT e.instance_id, e.at
			FROM events e
			INNER JOIN (SELECT instance_id, MAX(seq) AS max_seq FROM events GROUP BY instance_id) m
			ON e.seq = m.max_seq`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var inst, atStr string
		if err := rows.Scan(&inst, &atStr); err != nil {
			return nil, err
		}
		if atStr != "" {
			if t, err := time.Parse(time.RFC3339Nano, atStr); err == nil {
				out[inst] = t
			}
		}
	}
	return out, rows.Err()
}

// sqliteQueryUnitHistoryEvents reads only the records statusUnits's retired-unit
// history walk inspects, skipping data for large Accepted/Refused payloads
// (it reads only their kind/instance/at).
func sqliteQueryUnitHistoryEvents(q sqlQuerier) ([]JournalRecord, error) {
	rows, err := q.Query(`SELECT seq, kind, instance_id, state, attempt, at,
		CASE WHEN kind IN (?, ?, ?, ?, ?, ?, ?, ?) THEN data ELSE X'' END
		FROM events
		WHERE kind IN (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ORDER BY seq ASC`,
		int(JournalHandedOut), int(JournalAttemptStarted), int(JournalMetadataAttached),
		int(JournalAttemptLost), int(JournalWithdrawn), int(JournalLateVote),
		int(JournalHeadlessStarted), int(JournalChildSettled),
		int(JournalHandedOut), int(JournalAttemptStarted), int(JournalMetadataAttached),
		int(JournalAttemptLost), int(JournalWithdrawn), int(JournalLateVote),
		int(JournalHeadlessStarted), int(JournalChildSettled),
		int(JournalAccepted), int(JournalRefused), int(JournalRouteOffCandidates),
		int(JournalPromptOffCandidates), int(JournalBackoffScheduled),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JournalRecord
	for rows.Next() {
		var r JournalRecord
		var kind int
		var atStr string
		var data []byte
		if err := rows.Scan(&r.Seq, &kind, &r.Instance, &r.State, &r.Attempt, &atStr, &data); err != nil {
			return nil, err
		}
		r.Kind = JournalKind(kind)
		if atStr != "" {
			if t, err := time.Parse(time.RFC3339Nano, atStr); err == nil {
				r.At = t
			}
		}
		if len(data) > 0 {
			r.Data = json.RawMessage(append([]byte(nil), data...))
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sqliteLastPromptFetch finds the latest prompt_fetched record for
// (instance, state, attempt) via idx_events_instance_seq.
func sqliteLastPromptFetch(q sqlQuerier, inst, state string, attempt int) (JournalRecord, bool, error) {
	rows, err := q.Query(`SELECT `+eventSelectCols+` FROM events
		WHERE instance_id = ? AND kind = ? AND state = ? AND attempt = ?
		ORDER BY seq DESC LIMIT 1`,
		inst, int(JournalPromptFetched), state, attempt,
	)
	if err != nil {
		return JournalRecord{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return JournalRecord{}, false, rows.Err()
	}
	r, err := scanEventRow(rows)
	if err != nil {
		return JournalRecord{}, false, err
	}
	return r, true, nil
}

// sqliteEventBySeq reads a single event by primary key seq.
func sqliteEventBySeq(q sqlQuerier, seq int64) (JournalRecord, bool, error) {
	rows, err := q.Query(`SELECT `+eventSelectCols+` FROM events WHERE seq = ? LIMIT 1`, seq)
	if err != nil {
		return JournalRecord{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return JournalRecord{}, false, rows.Err()
	}
	r, err := scanEventRow(rows)
	if err != nil {
		return JournalRecord{}, false, err
	}
	return r, true, nil
}

// sqliteQueryInstanceKinds reads all events for inst whose kind is in kinds,
// in seq order, using idx_events_instance_seq.
func sqliteQueryInstanceKinds(q sqlQuerier, inst string, kinds ...JournalKind) ([]JournalRecord, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(kinds)+1)
	args = append(args, inst)
	var b strings.Builder
	b.WriteString(`SELECT ` + eventSelectCols + ` FROM events WHERE instance_id = ? AND kind IN (`)
	for i, k := range kinds {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args = append(args, int(k))
	}
	b.WriteString(`) ORDER BY seq ASC`)
	rows, err := q.Query(b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JournalRecord
	for rows.Next() {
		r, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sqliteQueryArtifactEvents reads submitted records (with data) and accepted
// headers (without large output payloads) for recordedArtifacts.
func sqliteQueryArtifactEvents(q sqlQuerier) ([]JournalRecord, error) {
	rows, err := q.Query(`SELECT seq, kind, run_id, instance_id, state, attempt, class, def_hash, at,
		relative_paths, roots_workspace, roots_state,
		CASE WHEN kind = ? THEN data ELSE X'' END
		FROM events
		WHERE kind IN (?, ?)
		ORDER BY seq ASC`,
		int(JournalSubmitted), int(JournalSubmitted), int(JournalAccepted),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JournalRecord
	for rows.Next() {
		r, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sqliteLastHandOutSeq returns the seq of the latest handed_out event, or 0.
func sqliteLastHandOutSeq(q sqlQuerier) (int64, error) {
	var seq sql.NullInt64
	err := q.QueryRow(`SELECT MAX(seq) FROM events WHERE kind = ?`, int(JournalHandedOut)).Scan(&seq)
	if err != nil || !seq.Valid {
		return 0, err
	}
	return seq.Int64, nil
}

// stateStore is an optional interface implemented by SQLite-backed journals
// (and forwarded by rootedJournal) to load/save disposable materialized fold
// caches and run indexed event lookups without scanning the full log.
type stateStore interface {
	isSQLiteRun(run RunID) bool
	firstEvent(run RunID, locked bool) (JournalRecord, error)
	maxEventSeq(run RunID, locked bool) (int64, error)
	eventBySeq(run RunID, seq int64, first JournalRecord, locked bool) (JournalRecord, bool, error)
	readEventsAfter(run RunID, afterSeq int64, first JournalRecord, locked bool) ([]JournalRecord, error)
	loadCachedState(run RunID, def *Def, defHash string, first JournalRecord, wantRoots PathRoots, locked bool) (st *runState, cachedFirst JournalRecord, cachedSeq int64, tail []JournalRecord, ok bool, err error)
	saveCachedState(run RunID, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool, usage usageCacheDelta) error
	lastKeyedEffectOutcome(run RunID, adapter, op string, keys []string, locked bool) (string, error)
	statsEvents(run RunID, locked bool) ([]JournalRecord, error)
	instanceLastAt(run RunID, maxSeq int64, locked bool) (map[string]time.Time, error)
	unitHistoryEvents(run RunID, locked bool) ([]JournalRecord, error)
	lastPromptFetchRecord(run RunID, inst, state string, attempt int, first JournalRecord, locked bool) (JournalRecord, bool, error)
	lastHandOutSeq(run RunID, locked bool) (int64, error)
	eventsByKinds(run RunID, first JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error)
	instanceKindEvents(run RunID, inst string, first JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error)
	artifactEvents(run RunID, first JournalRecord, locked bool) ([]JournalRecord, error)
	usageMaterializedState(run RunID, locked bool) (seq int64, complete, hasTables bool, err error)
	usageUnitsMatch(run RunID, units []UnitUsageRow, locked bool) (bool, error)
	saveUsageTables(run RunID, rep UsageReport, lastSeq int64, complete bool) error
}

func (j *fileJournal) isSQLiteRun(run RunID) bool {
	if validRunID(run) != nil {
		return false
	}
	return runHasSQLite(j.runDir(run))
}

func (j *fileJournal) withSQLiteDB(run RunID, locked bool, fn func(db *sql.DB) error) error {
	if err := validRunID(run); err != nil {
		return err
	}
	if locked {
		l, err := j.lockOf(run)
		if err != nil {
			return err
		}
		if !runHasSQLite(j.runDir(run)) {
			return fmt.Errorf("%w: %s", ErrUnknownRun, run)
		}
		db, err := j.openLockedReadDB(run, l)
		if err != nil {
			return err
		}
		return sqliteWrapErr(fn(db))
	}
	p := filepath.Join(j.runDir(run), sqliteFile)
	err := withSQLiteReadOnly(p, fn)
	if isNotExist(err) {
		return fmt.Errorf("%w: %s", ErrUnknownRun, run)
	}
	return err
}

func (j *fileJournal) withSQLiteWriteDB(run RunID, fn func(db *sql.DB) error) error {
	if err := validRunID(run); err != nil {
		return err
	}
	l, err := j.lockOf(run)
	if err != nil {
		return err
	}
	if !runHasSQLite(j.runDir(run)) {
		return fmt.Errorf("%w: %s", ErrUnknownRun, run)
	}
	db, err := j.openLockedDB(run, l)
	if err != nil {
		return err
	}
	return sqliteWrapErr(fn(db))
}

func (j *fileJournal) firstEvent(run RunID, locked bool) (JournalRecord, error) {
	var rec JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		rec, err = sqliteFirstRecord(db)
		if errors.Is(err, ErrUnknownRun) {
			return fmt.Errorf("%w: %s", ErrUnknownRun, run)
		}
		return err
	})
	return rec, err
}

func (j *fileJournal) maxEventSeq(run RunID, locked bool) (int64, error) {
	var seq int64
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		seq, err = sqliteMaxSeq(db)
		return err
	})
	return seq, err
}

func (j *fileJournal) eventBySeq(run RunID, seq int64, _ JournalRecord, locked bool) (JournalRecord, bool, error) {
	var rec JournalRecord
	var ok bool
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		rec, ok, err = sqliteEventBySeq(db, seq)
		return err
	})
	return rec, ok, err
}

func (j *fileJournal) readEventsAfter(run RunID, afterSeq int64, _ JournalRecord, locked bool) ([]JournalRecord, error) {
	var out []JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteReadAfter(db, afterSeq)
		return err
	})
	return out, err
}

func (j *fileJournal) loadCachedState(run RunID, def *Def, defHash string, _ JournalRecord, wantRoots PathRoots, locked bool) (st *runState, cachedFirst JournalRecord, cachedSeq int64, tail []JournalRecord, ok bool, err error) {
	err = j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		st, cachedFirst, cachedSeq, tail, ok = nil, JournalRecord{}, 0, nil, false
		tx, terr := db.Begin()
		if terr != nil {
			return terr
		}
		defer func() { _ = tx.Rollback() }()
		var lerr error
		st, cachedFirst, cachedSeq, tail, ok, lerr = sqliteLoadCache(tx, def, defHash, wantRoots)
		return lerr
	})
	return st, cachedFirst, cachedSeq, tail, ok, err
}

func (j *fileJournal) saveCachedState(run RunID, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool, usage usageCacheDelta) error {
	return j.withSQLiteWriteDB(run, func(db *sql.DB) error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err := sqliteSaveCache(tx, st, first, lastSeq, defHash, roots, dirtyIDs, allDirty, usage); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	})
}

func (j *fileJournal) lastKeyedEffectOutcome(run RunID, adapter, op string, keys []string, locked bool) (string, error) {
	var outcome string
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		outcome = ""
		tx, terr := db.Begin()
		if terr != nil {
			return terr
		}
		defer func() { _ = tx.Rollback() }()
		var err error
		outcome, err = sqliteLastKeyedOutcome(tx, adapter, op, keys)
		return err
	})
	return outcome, err
}

func (j *fileJournal) statsEvents(run RunID, locked bool) ([]JournalRecord, error) {
	var out []JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteQueryStatsEvents(db)
		return err
	})
	return out, err
}

func (j *fileJournal) instanceLastAt(run RunID, maxSeq int64, locked bool) (map[string]time.Time, error) {
	var out map[string]time.Time
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteInstanceLastAt(db, maxSeq)
		return err
	})
	return out, err
}

func (j *fileJournal) unitHistoryEvents(run RunID, locked bool) ([]JournalRecord, error) {
	var out []JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteQueryUnitHistoryEvents(db)
		return err
	})
	return out, err
}

func (j *fileJournal) lastPromptFetchRecord(run RunID, inst, state string, attempt int, _ JournalRecord, locked bool) (JournalRecord, bool, error) {
	var rec JournalRecord
	var ok bool
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		rec, ok, err = sqliteLastPromptFetch(db, inst, state, attempt)
		return err
	})
	return rec, ok, err
}

func (j *fileJournal) lastHandOutSeq(run RunID, locked bool) (int64, error) {
	var seq int64
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		seq, err = sqliteLastHandOutSeq(db)
		return err
	})
	return seq, err
}

func (j *fileJournal) eventsByKinds(run RunID, _ JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error) {
	var out []JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteQueryKinds(db, kinds...)
		return err
	})
	return out, err
}

func (j *fileJournal) instanceKindEvents(run RunID, inst string, _ JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error) {
	var out []JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteQueryInstanceKinds(db, inst, kinds...)
		return err
	})
	return out, err
}

func (j *fileJournal) artifactEvents(run RunID, _ JournalRecord, locked bool) ([]JournalRecord, error) {
	var out []JournalRecord
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		out, err = sqliteQueryArtifactEvents(db)
		return err
	})
	return out, err
}

func sqliteUsageMaterializedState(q sqlQuerier) (seq int64, complete, hasTables bool, err error) {
	var tableCount int
	if err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('usage_units', 'usage_by_label')`).Scan(&tableCount); err != nil {
		return 0, false, false, err
	}
	if tableCount < 2 {
		return 0, false, false, nil
	}
	hasSeq, hasComplete, err := sqliteStoreMetaUsageCols(q)
	if err != nil || !hasSeq || !hasComplete {
		return 0, false, false, err
	}
	colsOK, err := sqliteUsageTablesHaveCurrentCols(q)
	if err != nil || !colsOK {
		return 0, false, false, err
	}
	var compInt int64
	err = q.QueryRow(`SELECT
		CASE WHEN typeof(usage_seq) = 'integer' THEN usage_seq ELSE 0 END,
		CASE WHEN typeof(usage_complete) = 'integer' THEN usage_complete ELSE 0 END
		FROM store_meta WHERE id = 1`).Scan(&seq, &compInt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, err
	}
	return seq, compInt != 0, true, nil
}

func sqliteUsageUnitsMatch(q sqlQuerier, run RunID, want []UnitUsageRow) (bool, error) {
	rows, err := q.Query(`SELECT
		unit_name, instance_id, state, harness, model, effort, attempt, session_id, outcome, submission_refusals, launch_cause, labels_json,
		input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, cache_write_5m_tokens, cache_write_1h_tokens,
		reasoning_tokens, total_tokens,
		first_turn_input_tokens, first_turn_cache_read_tokens, first_turn_cache_write_tokens,
		cache_drop_count, cache_drop_lost_tokens, fork_cache_status, fork_parent_context,
		cost_usd, cost_reported, partial, usage_unavailable, ended_at
		FROM usage_units WHERE run_id = ? ORDER BY ord ASC`, string(run))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		if i >= len(want) {
			return false, nil
		}
		w := want[i]
		var (
			unitName, instID, state, h, model, effort, sessionID, outcome, launchCause, labelsJSON, forkStatus, endedAt string
			inTok, outTok, crTok, cwTok, cw5mTok, cw1hTok, rTok, totTok                                                 int64
			ftIn, ftCR, ftCW, dropLost, forkParentCtx                                                                   int64
			attempt, subRefusals, dropCount                                                                             int
			costUSD                                                                                                     float64
			costRep, partial, usageUnavail                                                                              int
		)
		if err := rows.Scan(
			&unitName, &instID, &state, &h, &model, &effort, &attempt, &sessionID, &outcome, &subRefusals, &launchCause, &labelsJSON,
			&inTok, &outTok, &crTok, &cwTok, &cw5mTok, &cw1hTok,
			&rTok, &totTok,
			&ftIn, &ftCR, &ftCW,
			&dropCount, &dropLost, &forkStatus, &forkParentCtx,
			&costUSD, &costRep, &partial, &usageUnavail, &endedAt,
		); err != nil {
			return false, err
		}
		wantLabels := w.Labels
		if wantLabels == nil {
			wantLabels = []string{}
		}
		wantLabelsRaw, err := json.Marshal(wantLabels)
		if err != nil {
			return false, err
		}
		if unitName != w.UnitName || instID != w.InstanceID || state != w.State ||
			h != w.Harness || model != w.Model || effort != w.Effort ||
			attempt != w.Attempt || sessionID != w.SessionID ||
			outcome != string(w.Outcome) || subRefusals != w.SubmissionRefusals || launchCause != string(w.LaunchCause) ||
			labelsJSON != string(wantLabelsRaw) ||
			inTok != w.InputTokens || outTok != w.OutputTokens ||
			crTok != w.CacheReadTokens || cwTok != w.CacheWriteTokens ||
			cw5mTok != w.CacheWrite5mTokens || cw1hTok != w.CacheWrite1hTokens ||
			rTok != w.ReasoningTokens || totTok != w.TotalTokens ||
			ftIn != w.FirstTurnInputTokens || ftCR != w.FirstTurnCacheReadTokens || ftCW != w.FirstTurnCacheWriteTokens ||
			dropCount != w.CacheDropCount || dropLost != w.CacheDropLostTokens ||
			forkStatus != string(w.ForkCacheStatus) || forkParentCtx != w.ForkParentContext ||
			costUSD != w.CostUSD || costRep != sqliteBoolInt(w.CostReported) ||
			partial != sqliteBoolInt(w.Partial) || usageUnavail != sqliteBoolInt(w.UsageUnavailable) ||
			endedAt != w.EndedAt {
			return false, nil
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return i == len(want), nil
}

func (j *fileJournal) usageMaterializedState(run RunID, locked bool) (int64, bool, bool, error) {
	var (
		seq       int64
		complete  bool
		hasTables bool
	)
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		seq, complete, hasTables, err = sqliteUsageMaterializedState(db)
		return err
	})
	return seq, complete, hasTables, err
}

func (j *fileJournal) usageUnitsMatch(run RunID, units []UnitUsageRow, locked bool) (bool, error) {
	var match bool
	err := j.withSQLiteDB(run, locked, func(db *sql.DB) error {
		var err error
		match, err = sqliteUsageUnitsMatch(db, run, units)
		return err
	})
	return match, err
}

func (j *fileJournal) saveUsageTables(run RunID, rep UsageReport, lastSeq int64, complete bool) error {
	return j.withSQLiteWriteDB(run, func(db *sql.DB) error {
		if err := sqliteInitSchema(db); err != nil {
			return err
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err := sqliteWriteUsageTables(tx, run, rep, lastSeq, complete, true, nil); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	})
}

// ensureSQLiteUsageMaterialized checks read-only whether a SQLite-backed run's
// materialized usage tables already match lastSeq (fast path: zero locks, zero
// writes, immutable=1 preserved), and otherwise best-effort acquires a
// per-call bounded run lock via lockUntil to materialize usage_units and
// usage_by_label without modifying events or mutating fileJournal.until.
func (e *Engine) ensureSQLiteUsageMaterialized(run RunID, rep UsageReport, lastSeq int64, ended, complete, resolvedAnyLive bool) {
	e.ensureSQLiteUsageMaterializedWith(run, rep, lastSeq, ended, complete, resolvedAnyLive, false)
}

func (e *Engine) ensureSQLiteUsageMaterializedWith(run RunID, rep UsageReport, lastSeq int64, ended, complete, resolvedAnyLive, resolvedNewNative bool) {
	if e == nil || e.recordedReplay || lastSeq <= 0 {
		return
	}
	s, ok := e.j.(stateStore)
	if !ok || !s.isSQLiteRun(run) {
		return
	}
	gotSeq, gotComplete, hasTables, err := s.usageMaterializedState(run, false)
	if err == nil && hasTables && gotSeq == lastSeq {
		if (gotComplete && !resolvedNewNative) || !resolvedAnyLive {
			return
		}
		if !complete || (gotComplete && resolvedNewNative) {
			if match, merr := s.usageUnitsMatch(run, rep.Units, false); merr == nil && match {
				return
			}
		}
	}
	by := time.Now()
	if ended {
		by = by.Add(200 * time.Millisecond)
	}
	unlock, err := lockUntil(e.j, run, by)
	if err != nil {
		return
	}
	defer unlock()
	curMax, err := s.maxEventSeq(run, true)
	if err != nil || curMax != lastSeq {
		return
	}
	curSeq, curComplete, curHasTables, err := s.usageMaterializedState(run, true)
	if err == nil && curHasTables && curSeq == lastSeq {
		if (curComplete && !resolvedNewNative) || !resolvedAnyLive {
			return
		}
		if !complete || (curComplete && resolvedNewNative) {
			if match, merr := s.usageUnitsMatch(run, rep.Units, true); merr == nil && match {
				return
			}
		}
	}
	_ = s.saveUsageTables(run, rep, lastSeq, complete)
}

// sqliteStamp returns a change stamp over run.db and its WAL file for Watch.
func sqliteStamp(runDir string) string {
	var parts [2]string
	for i, name := range []string{sqliteFile, sqliteFile + "-wal"} {
		fi, err := os.Stat(filepath.Join(runDir, name))
		if err != nil {
			parts[i] = "-"
		} else {
			parts[i] = strconv.FormatInt(fi.Size(), 10) + ":" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
		}
	}
	return parts[0] + "|" + parts[1]
}

// runHasLegacyJSONL reports whether runDir holds a legacy journal.jsonl and no
// run.db, so existing JSONL runs keep using the JSONL path.
func runHasLegacyJSONL(runDir string) bool {
	if _, err := os.Stat(filepath.Join(runDir, sqliteFile)); err == nil {
		return false
	}
	_, err := os.Stat(filepath.Join(runDir, journalFile))
	return err == nil
}

// runHasSQLite reports whether runDir holds a run.db file.
func runHasSQLite(runDir string) bool {
	_, err := os.Stat(filepath.Join(runDir, sqliteFile))
	return err == nil
}

// isNotExist reports whether err is a missing run store error.
func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

func clipToSeq(recs []JournalRecord, maxSeq int64) []JournalRecord {
	if maxSeq <= 0 || len(recs) == 0 || recs[len(recs)-1].Seq <= maxSeq {
		return recs
	}
	for len(recs) > 0 && recs[len(recs)-1].Seq > maxSeq {
		recs = recs[:len(recs)-1]
	}
	return recs
}

func hasKind(kind JournalKind, kinds []JournalKind) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func (c *cycle) queryEventsByKinds(kinds ...JournalKind) []JournalRecord {
	if !c.sqliteActive() {
		return c.allRecords()
	}
	recs, err := c.store().eventsByKinds(c.run, c.firstRec, !c.lockFree, kinds...)
	if err != nil {
		return c.allRecords()
	}
	if c.lockFree {
		recs = clipToSeq(recs, c.committedBaseSeq())
	}
	for _, r := range c.dryRecs {
		if hasKind(r.Kind, kinds) {
			recs = append(recs, r)
		}
	}
	return recs
}

func (c *cycle) queryInstanceKinds(inst string, kinds ...JournalKind) []JournalRecord {
	if !c.sqliteActive() {
		return c.allRecords()
	}
	recs, err := c.store().instanceKindEvents(c.run, inst, c.firstRec, !c.lockFree, kinds...)
	if err != nil {
		return c.allRecords()
	}
	if c.lockFree {
		recs = clipToSeq(recs, c.committedBaseSeq())
	}
	for _, r := range c.dryRecs {
		if r.Instance == inst && hasKind(r.Kind, kinds) {
			recs = append(recs, r)
		}
	}
	return recs
}

func (c *cycle) queryEventBySeq(seq int64) (JournalRecord, bool) {
	if seq <= 0 || seq > c.lastSeq {
		return JournalRecord{}, false
	}
	if c.loadedRecs != nil {
		if seq <= int64(len(c.loadedRecs)) {
			return c.loadedRecs[seq-1], true
		}
		return JournalRecord{}, false
	}
	base := c.committedBaseSeq()
	if seq > base {
		idx := int(seq - base - 1)
		if idx >= 0 && idx < len(c.dryRecs) {
			return c.dryRecs[idx], true
		}
		return JournalRecord{}, false
	}
	if s := c.store(); s != nil && s.isSQLiteRun(c.run) {
		rec, ok, err := s.eventBySeq(c.run, seq, c.firstRec, !c.lockFree)
		if err == nil {
			return rec, ok
		}
	}
	recs := c.allRecords()
	if seq <= int64(len(recs)) {
		return recs[seq-1], true
	}
	return JournalRecord{}, false
}

func (c *cycle) queryArtifactEvents() []JournalRecord {
	if !c.sqliteActive() {
		return c.allRecords()
	}
	recs, err := c.store().artifactEvents(c.run, c.firstRec, !c.lockFree)
	if err != nil {
		return c.allRecords()
	}
	if c.lockFree {
		recs = clipToSeq(recs, c.committedBaseSeq())
	}
	for _, r := range c.dryRecs {
		if r.Kind == JournalSubmitted || r.Kind == JournalAccepted {
			recs = append(recs, r)
		}
	}
	return recs
}

func (c *cycle) queryStatsEvents() []JournalRecord {
	if !c.sqliteActive() {
		return c.allRecords()
	}
	recs, err := c.store().statsEvents(c.run, !c.lockFree)
	if err != nil {
		return c.allRecords()
	}
	if c.lockFree {
		recs = clipToSeq(recs, c.committedBaseSeq())
	}
	recs = append(recs, c.dryRecs...)
	return recs
}

func (c *cycle) queryInstanceLastAt() map[string]time.Time {
	if !c.sqliteActive() {
		lastAt := map[string]time.Time{}
		for _, r := range c.allRecords() {
			lastAt[r.Instance] = r.At
		}
		return lastAt
	}
	var maxSeq int64
	if c.lockFree {
		maxSeq = c.committedBaseSeq()
	}
	lastAt, err := c.store().instanceLastAt(c.run, maxSeq, !c.lockFree)
	if err != nil {
		lastAt = map[string]time.Time{}
		for _, r := range c.allRecords() {
			lastAt[r.Instance] = r.At
		}
		return lastAt
	}
	for _, r := range c.dryRecs {
		lastAt[r.Instance] = r.At
	}
	return lastAt
}

func (c *cycle) queryUnitHistoryEvents() []JournalRecord {
	if !c.sqliteActive() {
		return c.allRecords()
	}
	recs, err := c.store().unitHistoryEvents(c.run, !c.lockFree)
	if err != nil {
		return c.allRecords()
	}
	if c.lockFree {
		recs = clipToSeq(recs, c.committedBaseSeq())
	}
	recs = append(recs, c.dryRecs...)
	return recs
}
