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
`

func sqliteInitSchema(db *sql.DB) error {
	if _, err := db.Exec(sqliteSchemaDDL); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT OR IGNORE INTO store_meta (id, format_version) VALUES (1, ?)`, sqliteFormatVersion)
	return err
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
// only the dirty instances in dirtyIDs inside tx.
func sqliteSaveCache(tx *sql.Tx, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool) error {
	metaRaw, err := encodeRunMeta(st)
	if err != nil {
		return err
	}
	firstRaw, err := json.Marshal(first)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE store_meta SET
		cache_schema_version = ?, def_hash = ?, roots_workspace = ?, roots_state = ?,
		cached_seq = ?, first_rec = ?, run_meta = ?
		WHERE id = 1`,
		sqliteCacheVersion, defHash, roots.Workspace, roots.State, lastSeq, firstRaw, metaRaw,
	); err != nil {
		return err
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
	return nil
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
// history walk inspects, skipping data for large Accepted/Refused/ChildSettled
// payloads (it reads only their kind/instance/at).
func sqliteQueryUnitHistoryEvents(q sqlQuerier) ([]JournalRecord, error) {
	rows, err := q.Query(`SELECT seq, kind, instance_id, state, attempt, at,
		CASE WHEN kind IN (?, ?, ?, ?, ?, ?, ?) THEN data ELSE X'' END
		FROM events
		WHERE kind IN (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ORDER BY seq ASC`,
		int(JournalHandedOut), int(JournalAttemptStarted), int(JournalMetadataAttached),
		int(JournalAttemptLost), int(JournalWithdrawn), int(JournalLateVote),
		int(JournalHeadlessStarted),
		int(JournalHandedOut), int(JournalAttemptStarted), int(JournalMetadataAttached),
		int(JournalAttemptLost), int(JournalWithdrawn), int(JournalLateVote),
		int(JournalHeadlessStarted),
		int(JournalAccepted), int(JournalRefused), int(JournalRouteOffCandidates),
		int(JournalPromptOffCandidates), int(JournalBackoffScheduled), int(JournalChildSettled),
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
	saveCachedState(run RunID, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool) error
	lastKeyedEffectOutcome(run RunID, adapter, op string, keys []string, locked bool) (string, error)
	statsEvents(run RunID, locked bool) ([]JournalRecord, error)
	instanceLastAt(run RunID, maxSeq int64, locked bool) (map[string]time.Time, error)
	unitHistoryEvents(run RunID, locked bool) ([]JournalRecord, error)
	lastPromptFetchRecord(run RunID, inst, state string, attempt int, first JournalRecord, locked bool) (JournalRecord, bool, error)
	lastHandOutSeq(run RunID, locked bool) (int64, error)
	eventsByKinds(run RunID, first JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error)
	instanceKindEvents(run RunID, inst string, first JournalRecord, locked bool, kinds ...JournalKind) ([]JournalRecord, error)
	artifactEvents(run RunID, first JournalRecord, locked bool) ([]JournalRecord, error)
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

func (j *fileJournal) saveCachedState(run RunID, st *runState, first JournalRecord, lastSeq int64, defHash string, roots PathRoots, dirtyIDs map[string]bool, allDirty bool) error {
	return j.withSQLiteWriteDB(run, func(db *sql.DB) error {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err := sqliteSaveCache(tx, st, first, lastSeq, defHash, roots, dirtyIDs, allDirty); err != nil {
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
