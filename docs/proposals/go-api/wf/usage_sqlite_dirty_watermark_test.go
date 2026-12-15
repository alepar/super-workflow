package wf

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

type noopEffectRuntime struct{}

func (noopEffectRuntime) Ops() []string { return []string{"testfx.touch"} }
func (noopEffectRuntime) Read(string, ObservationDesc) (json.RawMessage, error) {
	return json.RawMessage(`true`), nil
}
func (noopEffectRuntime) Apply(string, ExternalEffect) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}
func (noopEffectRuntime) Check(string, ExternalEffect) (EffectStatus, error) {
	return EffectNotDone, nil
}

func installUsageRowOpCounters(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const ddl = `
CREATE TABLE IF NOT EXISTS _test_usage_ops (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	tbl TEXT NOT NULL,
	op TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS _trg_uu_ins AFTER INSERT ON usage_units BEGIN
	INSERT INTO _test_usage_ops (tbl, op) VALUES ('usage_units', 'insert');
END;
CREATE TRIGGER IF NOT EXISTS _trg_uu_upd AFTER UPDATE ON usage_units BEGIN
	INSERT INTO _test_usage_ops (tbl, op) VALUES ('usage_units', 'update');
END;
CREATE TRIGGER IF NOT EXISTS _trg_uu_del AFTER DELETE ON usage_units BEGIN
	INSERT INTO _test_usage_ops (tbl, op) VALUES ('usage_units', 'delete');
END;
CREATE TRIGGER IF NOT EXISTS _trg_ul_ins AFTER INSERT ON usage_by_label BEGIN
	INSERT INTO _test_usage_ops (tbl, op) VALUES ('usage_by_label', 'insert');
END;
CREATE TRIGGER IF NOT EXISTS _trg_ul_upd AFTER UPDATE ON usage_by_label BEGIN
	INSERT INTO _test_usage_ops (tbl, op) VALUES ('usage_by_label', 'update');
END;
CREATE TRIGGER IF NOT EXISTS _trg_ul_del AFTER DELETE ON usage_by_label BEGIN
	INSERT INTO _test_usage_ops (tbl, op) VALUES ('usage_by_label', 'delete');
END;
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
}

func countUsageRowOps(t *testing.T, dbPath string) (unitOps, labelOps int) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM _test_usage_ops WHERE tbl = 'usage_units'`).Scan(&unitOps); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM _test_usage_ops WHERE tbl = 'usage_by_label'`).Scan(&labelOps); err != nil {
		t.Fatal(err)
	}
	return unitOps, labelOps
}

func readStoreMetaWatermarks(t *testing.T, dbPath string) (cachedSeq, usageSeq, usageComplete int64, seqType, compType string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT cached_seq, usage_seq, usage_complete, typeof(usage_seq), typeof(usage_complete) FROM store_meta WHERE id = 1`).
		Scan(&cachedSeq, &usageSeq, &usageComplete, &seqType, &compType); err != nil {
		t.Fatal(err)
	}
	return cachedSeq, usageSeq, usageComplete, seqType, compType
}

func TestSQLiteStoreMetaIntegerWatermarkUpgradeAndTOCTOUGuard(t *testing.T) {
	type (
		workStep    struct{}
		doneStep    struct{}
		stoppedStep struct{}
		ans         struct{ OK bool }
	)
	d := New("int-watermark-def").Labels("suite")
	w := NewAgent[workStep, ans](d).Labels("worker")
	done := NewTerminal[doneStep](d, Success)
	stopped := NewTerminal[stoppedStep](d, Stopped)
	d.OnFailure(Blocked, stopped)
	w.Spec(PromptText("work"), Retry[workStep](Const(4), w.To(stopped, "exhausted")).NoRecovery())
	toDone := w.To(done, "ok")
	w.Route(func(ans, Ctx) Edge[workStep] { return toDone }, toDone)

	// 1. Verify memJournal stateStore.usageMaterializedState returns int64 + complete bool.
	{
		mj := MemJournal()
		me := NewEngine(mj, nil, EngineOptions{
			Defs:    []*Def{d},
			Harness: "claude",
			RunID:   "mem-wm",
		}).(*Engine)
		mRun, err := me.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ms := me.j.(stateStore)
		gotSeq, gotComp, ok, err := ms.usageMaterializedState(mRun, false)
		if err != nil || !ok || !gotComp || gotSeq < 1 {
			t.Fatalf("memJournal.usageMaterializedState = (seq=%d, complete=%v, ok=%v, err=%v)", gotSeq, gotComp, ok, err)
		}
	}

	// 2. Drive a SQLite run past seq >= 19 (via retries + submissions) so SQLite
	// numeric comparison usage_seq > 9 distinguishes INTEGER (true for 19) from
	// lexicographic TEXT ("19" > "9" == false). Also test coordinator Root != ""
	// with BaselineKnown == false (transcript absent at initial HandOutAs AND at
	// sandboxed child Done, then appearing afterward).
	stateDir := t.TempDir()
	ws := t.TempDir()
	coordRoot := t.TempDir()
	coordPath := claudeCoordTranscriptPath(coordRoot, "coord-int")

	e := NewEngine(FileJournal(stateDir), nil, EngineOptions{
		Defs:      []*Def{d},
		StateRoot: stateDir,
		Workspace: ws,
		Harness:   "claude",
		RunID:     "sq-int-wm",
	}).(*Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Note: coordPath does NOT exist yet at HandOutAs, so BaselineKnown == false
	// while cu.Root != "" on Telemetry harness "claude".
	co := Coordinator{Harness: "claude", Session: "coord-int", Root: coordRoot}
	for attempt := range 3 {
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs attempt %d = %v, %v", attempt, ins, err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		tr := writeClaudeTranscriptFile(t, filepath.Join(t.TempDir(), "att-"+strconv.Itoa(attempt)+".jsonl"), struct {
			id              string
			model           string
			in, cw, cr, out int
		}{in: 20 * (attempt + 1), out: 5})
		if err := e.Started(run, ins[0].Name, Claim{Harness: "claude", Session: "coord-int", Agent: "ag-" + strconv.Itoa(attempt), Transcript: tr}); err != nil {
			t.Fatal(err)
		}
		if err := e.Heartbeat(run, HeartbeatTarget{Name: ins[0].Name}, true); err != nil {
			t.Fatal(err)
		}
		if attempt < 2 {
			if _, err := e.Failed(run, ins[0].Name, "retry me"); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}
		}
	}

	dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
	cachedSeq, usageSeq, usageComp, seqType, compType := readStoreMetaWatermarks(t, dbPath)
	if cachedSeq < 15 {
		t.Fatalf("expected cached_seq >= 15 to test two-digit integer comparisons, got %d", cachedSeq)
	}
	if seqType != "integer" || compType != "integer" {
		t.Fatalf("typeof(usage_seq, usage_complete) = (%q, %q), want (integer, integer)", seqType, compType)
	}
	if usageSeq != cachedSeq {
		t.Fatalf("usage_seq = %d, want cached_seq %d", usageSeq, cachedSeq)
	}
	// Because Root != "" on Telemetry harness "claude" and FinalKnown is false
	// (even though BaselineKnown was false!), committed tables must record
	// usage_complete = 0 at RunEnded.
	if usageComp != 0 {
		t.Fatalf("usage_complete at unresolved Telemetry Root!=empty RunEnded = %d, want 0", usageComp)
	}

	// Verify numeric SQL comparison on store_meta.usage_seq (would be 0 if TEXT "19" > 9).
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var gtNine int
		if err := db.QueryRow(`SELECT CASE WHEN usage_seq > 9 THEN 1 ELSE 0 END FROM store_meta WHERE id = 1`).Scan(&gtNine); err != nil {
			db.Close()
			t.Fatal(err)
		}
		_, _ = db.Exec(`PRAGMA journal_mode = DELETE;`)
		db.Close()
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
		if gtNine != 1 {
			t.Fatalf("SQL numeric comparison usage_seq (%d) > 9 returned %d, want 1", usageSeq, gtNine)
		}
	}

	// 3. While coordinator transcript is STILL absent (resolvedAnyLive == false),
	// Engine.Usage must take the lock-free fast path without touching run.db or
	// creating a -wal sidecar even when the run lock is held concurrently.
	hdrBefore, okHdr := sqliteFileHeader(dbPath)
	if !okHdr {
		t.Fatal("sqliteFileHeader failed")
	}
	unlock, err := e.j.Lock(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Usage(run); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	hdrAfter, okHdr2 := sqliteFileHeader(dbPath)
	if !okHdr2 || hdrBefore != hdrAfter {
		t.Fatalf("unresolved Usage with resolvedAnyLive=false mutated run.db header")
	}
	if _, walErr := os.Stat(dbPath + "-wal"); !os.IsNotExist(walErr) {
		t.Fatalf("unresolved Usage with resolvedAnyLive=false created -wal: %v", walErr)
	}

	// 4. Now coordinator transcript becomes readable outside the child sandbox
	// (even with BaselineKnown == false!): Engine.Usage must self-heal run.db
	// and upgrade usage_complete from 0 to 1.
	writeClaudeTranscriptFile(t, coordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "c-late", in: 90, out: 30})

	healedRep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if !healedRep.CoordinatorPartial {
		t.Fatalf("healed report with unknown baseline should set CoordinatorPartial=true: %+v", healedRep)
	}
	if cRow, ok := findUnitRow(healedRep, "coordinator"); ok {
		t.Fatalf("healed report with unknown baseline unexpectedly attributed coordinator row: %+v", cRow)
	}
	_, usageSeq2, usageComp2, _, _ := readStoreMetaWatermarks(t, dbPath)
	if usageSeq2 != cachedSeq || usageComp2 != 1 {
		t.Fatalf("after heal: (usage_seq=%d, usage_complete=%d), want (%d, 1)", usageSeq2, usageComp2, cachedSeq)
	}

	// 5. TOCTOU non-downgrade guard: hide coordinator transcript again and call
	// ensureSQLiteUsageMaterialized directly with an incomplete report
	// (complete=false, resolvedAnyLive=false AND resolvedAnyLive=true); neither
	// may overwrite a completed table at lastSeq.
	if err := os.Remove(coordPath); err != nil {
		t.Fatal(err)
	}
	incompleteRep := UsageReport{
		Run:   run,
		Phase: RunEnded,
		Total: LabelUsage{Label: "TOTAL", IsTotal: true},
	}
	e.ensureSQLiteUsageMaterialized(run, incompleteRep, cachedSeq, true, false, true)
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var unitRows, coordRows int
		var compNow int64
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units`).Scan(&unitRows); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE unit_name = 'coordinator'`).Scan(&coordRows); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT usage_complete FROM store_meta WHERE id = 1`).Scan(&compNow); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
		if unitRows != 3 || coordRows != 0 || compNow != 1 {
			t.Fatalf("TOCTOU guard failed: completed table was downgraded (unitRows=%d, coordRows=%d, usage_complete=%d)", unitRows, coordRows, compNow)
		}
	}

	// 6. True pre-feature v1 store_meta upgrade test: rebuild store_meta with
	// ONLY pre-feature columns (no usage_seq, no usage_complete) and drop
	// usage_units + usage_by_label, then verify Engine.Usage upgrades via
	// ALTER TABLE and restores integer watermarks.
	writeClaudeTranscriptFile(t, coordPath, struct {
		id              string
		model           string
		in, cw, cr, out int
	}{id: "c-late", in: 90, out: 30})
	{
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		const downgradeV1 = `
DROP TABLE IF EXISTS usage_units;
DROP TABLE IF EXISTS usage_by_label;
CREATE TABLE store_meta_v1 (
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
INSERT INTO store_meta_v1 (id, format_version, cache_schema_version, def_hash, roots_workspace, roots_state, cached_seq, first_rec, run_meta)
	SELECT id, format_version, 1, def_hash, roots_workspace, roots_state, cached_seq, first_rec, run_meta FROM store_meta;
DROP TABLE store_meta;
ALTER TABLE store_meta_v1 RENAME TO store_meta;
PRAGMA wal_checkpoint(TRUNCATE);
`
		if _, err := db.Exec(downgradeV1); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
	}

	sStore := e.j.(stateStore)
	if seqV1, compV1, hasV1, err := sStore.usageMaterializedState(run, false); err != nil || hasV1 || seqV1 != 0 || compV1 {
		t.Fatalf("v1 usageMaterializedState before upgrade = (seq=%d, comp=%v, ok=%v, err=%v), want (0, false, false, nil)", seqV1, compV1, hasV1, err)
	}
	upgradedRep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if upgradedRep.Total.UnitCount != 3 || !upgradedRep.CoordinatorPartial {
		t.Fatalf("upgraded v1 Total.UnitCount = %d (CoordinatorPartial=%v), want 3 attempts with CoordinatorPartial=true (excluding unknown-baseline coordinator)", upgradedRep.Total.UnitCount, upgradedRep.CoordinatorPartial)
	}
	_, uSeqV1, uCompV1, uSeqTypeV1, uCompTypeV1 := readStoreMetaWatermarks(t, dbPath)
	if uSeqV1 != cachedSeq || uCompV1 != 1 || uSeqTypeV1 != "integer" || uCompTypeV1 != "integer" {
		t.Fatalf("upgraded v1 store_meta = (seq=%d [%s], comp=%d [%s]), want (%d [integer], 1 [integer])", uSeqV1, uSeqTypeV1, uCompV1, uCompTypeV1, cachedSeq)
	}
}

func TestSQLiteUsageSaveCacheDirtyGatingAndLinearScaling(t *testing.T) {
	type (
		item        struct{ Key string }
		seatStep    struct{}
		seatOK      struct{}
		seatStopped struct{}
		mapStep     struct{}
		rootOK      struct{}
		rootStopped struct{}
		ans         struct{ OK bool }
	)

	mkMapFourEffectDef := func(name string, n int) *Def {
		child := New("seat-fx")
		a := NewAgent[seatStep, ans](child).Labels("worker")
		okTerm := NewTerminal[seatOK](child, Success)
		Yield(okTerm, func(Ctx) ans { return ans{OK: true} })
		failTerm := NewTerminal[seatStopped](child, Stopped)
		a.Spec(PromptText("seat work"), Retry[seatStep](Const(1), a.To(failTerm, "failed")).NoRecovery())
		toOK := a.To(okTerm, "ok").With(
			ExternalEffect{Adapter: "testfx", Op: "touch", Args: map[string]any{"n": 1}, Key: NonIdempotent("fx1")},
			ExternalEffect{Adapter: "testfx", Op: "touch", Args: map[string]any{"n": 2}, Key: NonIdempotent("fx2")},
			ExternalEffect{Adapter: "testfx", Op: "touch", Args: map[string]any{"n": 3}, Key: NonIdempotent("fx3")},
			ExternalEffect{Adapter: "testfx", Op: "touch", Args: map[string]any{"n": 4}, Key: NonIdempotent("fx4")},
		)
		a.Route(func(ans, Ctx) Edge[seatStep] { return toOK }, toOK)

		items := make([]item, n)
		for i := range n {
			items[i] = item{Key: "k" + strconv.Itoa(i+1)}
		}
		root := New(name).Labels("batch")
		m := NewMap[mapStep, item, string, ans](root, FromValues(items...), func(it item) string { return it.Key }, Typed[item, ans](child)).Labels("fan")
		done := NewTerminal[rootOK](root, Success)
		stopped := NewTerminal[rootStopped](root, Stopped)
		root.OnFailure(Blocked, stopped)
		m.Join(AllOK(), m.To(done, "done"), m.To(stopped, "partial"))
		return root
	}

	runBenchmarkedUnits := func(t *testing.T, totalUnits int, checkPerVerbZeroWrites bool) (totalUnitOps, totalLabelOps int) {
		t.Helper()
		def := mkMapFourEffectDef("scale-"+strconv.Itoa(totalUnits), totalUnits)
		stateDir := t.TempDir()
		ws := t.TempDir()
		trDir := t.TempDir()
		reg := NewAdapters()
		reg.Register(noopEffectRuntime{})
		e := NewEngine(FileJournal(stateDir), reg, EngineOptions{
			Defs:      []*Def{def},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     RunID("scale-" + strconv.Itoa(totalUnits)),
			RunDir:    func(r RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*Engine)

		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		installUsageRowOpCounters(t, dbPath)

		co := Coordinator{Harness: "claude", Session: "coord-scale", Program: true}
		for i := range totalUnits {
			beforeHandU, beforeHandL := countUsageRowOps(t, dbPath)
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("unit %d HandOutAs = %v, %v", i, ins, err)
			}
			afterHandU, afterHandL := countUsageRowOps(t, dbPath)
			// i == 0 emits the initial JournalCoordinator record; every subsequent
			// HandOutAs with the same coordinator is pure non-usage state.
			if checkPerVerbZeroWrites && i >= 5 {
				if afterHandU != beforeHandU || afterHandL != beforeHandL {
					t.Fatalf("unit %d HandOutAs wrote usage rows: units %d->%d, labels %d->%d", i, beforeHandU, afterHandU, beforeHandL, afterHandL)
				}
			}

			beforeClaimU, beforeClaimL := countUsageRowOps(t, dbPath)
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}
			afterClaimU, afterClaimL := countUsageRowOps(t, dbPath)
			if checkPerVerbZeroWrites && (afterClaimU != beforeClaimU || afterClaimL != beforeClaimL) {
				t.Fatalf("unit %d PromptClaim wrote usage rows: units %d->%d, labels %d->%d", i, beforeClaimU, afterClaimU, beforeClaimL, afterClaimL)
			}

			tr := writeClaudeTranscriptFile(t, filepath.Join(trDir, "u"+strconv.Itoa(i)+".jsonl"), struct {
				id              string
				model           string
				in, cw, cr, out int
			}{in: 10 + i, out: 5})
			beforeStartU, beforeStartL := countUsageRowOps(t, dbPath)
			if err := e.Started(run, ins[0].Name, Claim{Harness: "claude", Session: "coord-scale", Agent: "ag-" + strconv.Itoa(i), Transcript: tr}); err != nil {
				t.Fatal(err)
			}
			afterStartU, afterStartL := countUsageRowOps(t, dbPath)
			if checkPerVerbZeroWrites && (afterStartU != beforeStartU || afterStartL != beforeStartL) {
				t.Fatalf("unit %d Started wrote usage rows: units %d->%d, labels %d->%d", i, beforeStartU, afterStartU, beforeStartL, afterStartL)
			}

			beforeBeatU, beforeBeatL := countUsageRowOps(t, dbPath)
			if err := e.Heartbeat(run, HeartbeatTarget{Name: ins[0].Name}, true); err != nil {
				t.Fatal(err)
			}
			afterBeatU, afterBeatL := countUsageRowOps(t, dbPath)
			if checkPerVerbZeroWrites && (afterBeatU != beforeBeatU || afterBeatL != beforeBeatL) {
				t.Fatalf("unit %d Heartbeat wrote usage rows: units %d->%d, labels %d->%d", i, beforeBeatU, afterBeatU, beforeBeatL, afterBeatL)
			}
			if checkPerVerbZeroWrites {
				cSeq, uSeq, uComp, _, _ := readStoreMetaWatermarks(t, dbPath)
				if cSeq <= 0 || uSeq != cSeq || uComp != 1 {
					t.Fatalf("unit %d store_meta after Heartbeat = (cached=%d, usage=%d, complete=%d)", i, cSeq, uSeq, uComp)
				}
			}

			beforeDoneU, _ := countUsageRowOps(t, dbPath)
			if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}
			afterDoneU, _ := countUsageRowOps(t, dbPath)
			if checkPerVerbZeroWrites && i < totalUnits-1 {
				// Done flushes 5 times across the 4 external effects, yet must
				// write only the 1 newly settled unit row in usage_units!
				if delta := afterDoneU - beforeDoneU; delta != 1 {
					t.Fatalf("unit %d Done (5 cache flushes after %d settled units) performed %d usage_units row ops, want 1", i, i, delta)
				}
			}
		}

		// Trigger Map join + terminal transition.
		if _, err := e.HandOutAs(run, 0, co); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Units) != totalUnits || rep.Total.UnitCount != totalUnits {
			t.Fatalf("Usage units = %d (total=%d), want %d", len(rep.Units), rep.Total.UnitCount, totalUnits)
		}

		// Verify SQLite usage_units and usage_by_label match rep identically.
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var sqlUnits int
		var sqlTotalTokens int64
		if err := db.QueryRow(`SELECT unit_count, total_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&sqlUnits, &sqlTotalTokens); err != nil {
			t.Fatal(err)
		}
		if sqlUnits != rep.Total.UnitCount || sqlTotalTokens != rep.Total.TotalTokens {
			t.Fatalf("SQL TOTAL = (units=%d, tokens=%d), want (%d, %d)", sqlUnits, sqlTotalTokens, rep.Total.UnitCount, rep.Total.TotalTokens)
		}
		var rowsInUsageUnits int
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_units WHERE run_id = ?`, string(run)).Scan(&rowsInUsageUnits); err != nil {
			t.Fatal(err)
		}
		if rowsInUsageUnits != totalUnits {
			t.Fatalf("usage_units count = %d, want %d", rowsInUsageUnits, totalUnits)
		}

		return countUsageRowOps(t, dbPath)
	}

	ops10, _ := runBenchmarkedUnits(t, 10, true)
	ops40, _ := runBenchmarkedUnits(t, 40, false)
	if ops10 <= 0 {
		t.Fatalf("expected positive usage_units ops for U=10, got %d", ops10)
	}
	ratio := float64(ops40) / float64(ops10)
	// Linear 4x scaling is ~4.0x (10 -> 40 inserts); quadratic O(U^2) scaling is 16.0x.
	if ratio > 5.0 {
		t.Fatalf("usage_units row writes scaled super-linearly: U=10 -> %d ops, U=40 -> %d ops (ratio %.2fx, want ~4.0x linear)", ops10, ops40, ratio)
	}

	// Verify crash-between-append-and-flush self-healing on a subsequent non-usage
	// verb: if an earlier writer appended a usage-bearing record without running
	// flushCache (cached_seq < pre.lastSeq), a later Heartbeat's flushCache must
	// detect prevCachedSeq != usage.cleanFrom and materialize usage_units.
	t.Run("uncached_tail_before_non_usage_verb_heals_usage_tables", func(t *testing.T) {
		def := mkMapFourEffectDef("crash-tail", 2)
		stateDir := t.TempDir()
		ws := t.TempDir()
		reg := NewAdapters()
		reg.Register(noopEffectRuntime{})
		e := NewEngine(FileJournal(stateDir), reg, EngineOptions{
			Defs:      []*Def{def},
			StateRoot: stateDir,
			Workspace: ws,
			Harness:   "claude",
			RunID:     "crash-tail-1",
		}).(*Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-crash", Program: true}
		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs 2 = %v, %v", ins, err)
		}
		for idx := range 2 {
			if _, err := e.PromptClaim(run, ins[idx].Name, ins[idx].Claim); err != nil {
				t.Fatal(err)
			}
		}
		// Snapshot the materialized cache tables before Done, run Done (appending
		// to events), then restore store_meta + instances + usage_units/usage_by_label
		// to their pre-Done snapshot so events has a genuine uncached tail.
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			const backupSQL = `
CREATE TABLE _bak_meta AS SELECT * FROM store_meta;
CREATE TABLE _bak_inst AS SELECT * FROM instances;
CREATE TABLE _bak_uu AS SELECT * FROM usage_units;
CREATE TABLE _bak_ul AS SELECT * FROM usage_by_label;
`
			if _, err := db.Exec(backupSQL); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
		}
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 75}); err != nil {
			t.Fatal(err)
		}
		{
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			const restorePreFlushSQL = `
DELETE FROM store_meta; INSERT INTO store_meta SELECT * FROM _bak_meta;
DELETE FROM instances; INSERT INTO instances SELECT * FROM _bak_inst;
DELETE FROM usage_units; INSERT INTO usage_units SELECT * FROM _bak_uu;
DELETE FROM usage_by_label; INSERT INTO usage_by_label SELECT * FROM _bak_ul;
`
			if _, err := db.Exec(restorePreFlushSQL); err != nil {
				db.Close()
				t.Fatal(err)
			}
			db.Close()
		}
		// Now run a pure non-usage verb (Heartbeat on seat 1): preFoldSQLite folds
		// the uncached tail, and sqliteSaveCache must notice prevCachedSeq < cleanFrom
		// and restore seat 0 into usage_units!
		if err := e.Heartbeat(run, HeartbeatTarget{Name: ins[1].Name}, true); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var tok int64
		var labelsJSON string
		if err := db.QueryRow(`SELECT total_tokens, labels_json FROM usage_units WHERE unit_name = ?`, ins[0].Name).Scan(&tok, &labelsJSON); err != nil {
			t.Fatalf("healed seat 0 row missing after Heartbeat flushCache: %v", err)
		}
		var labels []string
		_ = json.Unmarshal([]byte(labelsJSON), &labels)
		if tok != 75 || !slices.Equal(labels, []string{"batch", "fan", "worker"}) {
			t.Fatalf("healed seat 0 row = (tokens=%d, labels=%v)", tok, labels)
		}
	})
}

func TestSQLitePostEndedFlushClearsStaleLiveCoordinatorRow(t *testing.T) {
	type seatOut struct{ OK bool }

	verifyUsageTablesConsistent := func(t *testing.T, dbPath string, run RunID, wantUnits int, wantCoord bool, wantComplete int) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		rows, err := db.Query(`SELECT unit_name, ord, total_tokens FROM usage_units WHERE run_id = ? ORDER BY ord ASC, unit_name ASC`, string(run))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var (
			gotUnits  int
			gotTokens int64
			hasCoord  bool
			seenOrds  = map[int]string{}
		)
		for rows.Next() {
			var name string
			var ord int
			var tok int64
			if err := rows.Scan(&name, &ord, &tok); err != nil {
				t.Fatal(err)
			}
			if prev, dup := seenOrds[ord]; dup {
				t.Fatalf("duplicate ord %d in usage_units: %q and %q", ord, prev, name)
			}
			seenOrds[ord] = name
			gotUnits++
			gotTokens += tok
			if name == "coordinator" {
				hasCoord = true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if gotUnits != wantUnits || hasCoord != wantCoord {
			t.Fatalf("usage_units count=%d hasCoord=%v, want count=%d hasCoord=%v", gotUnits, hasCoord, wantUnits, wantCoord)
		}

		var totalUnits int
		var totalTokens int64
		if err := db.QueryRow(`SELECT unit_count, total_tokens FROM usage_by_label WHERE run_id = ? AND is_total = 1`, string(run)).Scan(&totalUnits, &totalTokens); err != nil {
			t.Fatal(err)
		}
		if totalUnits != gotUnits || totalTokens != gotTokens {
			t.Fatalf("usage_by_label TOTAL=(units=%d, tokens=%d) != usage_units=(units=%d, tokens=%d)", totalUnits, totalTokens, gotUnits, gotTokens)
		}

		var coordLabelCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM usage_by_label WHERE run_id = ? AND is_total = 0 AND label = 'coordinator'`, string(run)).Scan(&coordLabelCount); err != nil {
			t.Fatal(err)
		}
		if (coordLabelCount > 0) != wantCoord {
			t.Fatalf("usage_by_label coordinator label count=%d, wantCoord=%v", coordLabelCount, wantCoord)
		}

		var gotComplete int
		if err := db.QueryRow(`SELECT usage_complete FROM store_meta WHERE id = 1`).Scan(&gotComplete); err != nil {
			t.Fatal(err)
		}
		if gotComplete != wantComplete {
			t.Fatalf("store_meta.usage_complete = %d, want %d", gotComplete, wantComplete)
		}
	}

	t.Run("attach_usage_after_live_coordinator_materialization", func(t *testing.T) {
		type rWork struct{}
		type rDone struct{}
		type rFail struct{}
		def := New("post-end-attach-coord")
		work := NewAgent[rWork, seatOut](def).Labels("worker")
		done := NewTerminal[rDone](def, Success)
		fail := NewTerminal[rFail](def, Stopped)
		def.OnFailure(Blocked, fail)
		work.Spec(PromptText("do work"), Retry[rWork](Const(1), work.To(fail, "failed")).NoRecovery())
		work.Then(work.To(done, "done"))

		stateDir := t.TempDir()
		claudeRoot := t.TempDir()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:      []*Def{def},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
			RunID:     "attach-coord-1",
		}).(*Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Confirmed fresh 0-byte coordinator transcript at bind (BaselineKnown=true, zero),
		// then hidden before Done so FinalKnown=false at RunEnded.
		coordPath := filepath.Join(claudeRoot, "projects", "proj", "coord-attach.jsonl")
		if err := os.MkdirAll(filepath.Dir(coordPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(coordPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-attach", Root: claudeRoot}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}

		// Write coordinator transcript after RunEnded and materialize via Engine.Usage.
		writeClaudeTranscriptFile(t, coordPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "m1", in: 200, out: 50})

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 250 {
			t.Fatalf("Usage before AttachUsage = %+v, want 2 units / 250 tokens", rep.Total)
		}
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		verifyUsageTablesConsistent(t, dbPath, run, 2, true, 1)

		// Post-RunEnded AttachUsage flushes sqliteSaveCache without liveCoord (coordinator resets to 0 tokens, usage_complete=0).
		if err := e.AttachUsage(run, ins[0].Name, 42); err != nil {
			t.Fatal(err)
		}
		verifyUsageTablesConsistent(t, dbPath, run, 2, true, 0)

		// Subsequent Engine.Usage cleanly re-materializes the live coordinator.
		rep2, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep2.Total.UnitCount != 2 || rep2.Total.TotalTokens != 292 {
			t.Fatalf("Usage after AttachUsage = %+v, want 2 units / 292 tokens", rep2.Total)
		}
		verifyUsageTablesConsistent(t, dbPath, run, 2, true, 1)
	})

	t.Run("late_vote_after_live_coordinator_materialization", func(t *testing.T) {
		type seatItem struct{ Key string }
		type rFan struct{}
		type rDone struct{}
		type rFail struct{}
		type rSeat struct{}
		type rSeatDone struct{}
		type rSeatFail struct{}
		child := New("post-end-late-vote-child")
		seat := NewAgent[rSeat, seatOut](child).Labels("seat")
		seatDone := NewTerminal[rSeatDone](child, Success)
		Yield(seatDone, func(Ctx) seatOut { return seatOut{OK: true} })
		seatFail := NewTerminal[rSeatFail](child, Stopped)
		child.OnFailure(Blocked, seatFail)
		seat.Spec(PromptText("seat"), Retry[rSeat](Const(1), seat.To(seatFail, "failed")).NoRecovery())
		seat.Then(seat.To(seatDone, "done"))

		def := New("post-end-late-vote")
		fan := NewMap[rFan, seatItem, string, seatOut](def, FromValues(seatItem{Key: "k1"}, seatItem{Key: "k2"}), func(it seatItem) string { return it.Key }, Typed[seatItem, seatOut](child))
		done := NewTerminal[rDone](def, Success)
		fail := NewTerminal[rFail](def, Stopped)
		def.OnFailure(Blocked, fail)
		fan.Parallel(2).Join(Quorum(1), fan.To(done, "met"), fan.To(fail, "partial"))

		stateDir := t.TempDir()
		claudeRoot := t.TempDir()
		e := NewEngine(FileJournal(stateDir), NewAdapters(), EngineOptions{
			Defs:      []*Def{def},
			StateRoot: stateDir,
			Workspace: t.TempDir(),
			Harness:   "claude",
			RunID:     "late-vote-coord-1",
		}).(*Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coordPath := filepath.Join(claudeRoot, "projects", "proj", "coord-late.jsonl")
		if err := os.MkdirAll(filepath.Dir(coordPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(coordPath, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		co := Coordinator{Harness: "claude", Session: "coord-late", Root: claudeRoot}
		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs(2) = %v, %v", ins, err)
		}
		for _, in := range ins {
			if _, err := e.PromptClaim(run, in.Name, in.Claim); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(coordPath); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 100}); err != nil {
			t.Fatal(err)
		}

		// Write coordinator transcript after RunEnded and materialize via Engine.Usage.
		writeClaudeTranscriptFile(t, coordPath, struct {
			id              string
			model           string
			in, cw, cr, out int
		}{id: "m1", in: 300, out: 50})

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 450 {
			t.Fatalf("Usage before LateVote = %+v, want 2 units / 450 tokens", rep.Total)
		}
		dbPath := filepath.Join(stateDir, "runs", string(run), "run.db")
		verifyUsageTablesConsistent(t, dbPath, run, 2, true, 1)

		// Seat 1 submits a post-RunEnded LateVote, appending a new unit at ord=1 (coordinator at ord=2 resets to 0).
		if _, err := e.Done(run, ins[1].Name, Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 80}); err != nil {
			t.Fatal(err)
		}
		verifyUsageTablesConsistent(t, dbPath, run, 3, true, 0)

		// Subsequent Engine.Usage cleanly re-materializes the live coordinator at ord=2.
		rep2, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep2.Total.UnitCount != 3 || rep2.Total.TotalTokens != 530 {
			t.Fatalf("Usage after LateVote = %+v, want 3 units / 530 tokens", rep2.Total)
		}
		verifyUsageTablesConsistent(t, dbPath, run, 3, true, 1)
	})
}
