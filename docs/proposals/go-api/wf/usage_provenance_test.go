package wf

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

type kvVersionRuntime struct {
	version *int
}

func (r kvVersionRuntime) Ops() []string { return []string{"kv.ver"} }
func (r kvVersionRuntime) Read(string, ObservationDesc) (json.RawMessage, error) {
	return json.Marshal(*r.version)
}
func (r kvVersionRuntime) Apply(string, ExternalEffect) (json.RawMessage, error) {
	return nil, errors.New("read-only")
}
func (r kvVersionRuntime) Check(string, ExternalEffect) (EffectStatus, error) {
	return 0, nil
}

func findUsageRow(t *testing.T, rep UsageReport, name string) UnitUsageRow {
	t.Helper()
	for _, u := range rep.Units {
		if u.UnitName == name {
			return u
		}
	}
	t.Fatalf("usage row %q not found in %+v", name, rep.Units)
	return UnitUsageRow{}
}

func TestUsageProvenanceRefusalsAndUnclaimedSpawnLoss(t *testing.T) {
	type outT struct {
		OK bool `json:"ok"`
	}
	type provWork struct{}
	type provDone struct{}
	type provFail struct{}

	makeDef := func(name string, attempts int) *Def {
		d := New(name)
		w := NewAgent[provWork, outT](d)
		done := NewTerminal[provDone](d, Success)
		fail := NewTerminal[provFail](d, Stopped)
		w.Spec(
			PromptText("Work"),
			Retry[provWork](Const(attempts), w.To(fail, "exhausted")),
			Checkf("ok-only", func(o outT, _ Ctx) error {
				if !o.OK {
					return errors.New("must be ok")
				}
				return nil
			}),
		)
		w.Then(w.To(done, "ok"))
		return d
	}

	t.Run("file_refusal_then_unclaimed_spawn_loss_preserves_refusal_launch_cause", func(t *testing.T) {
		d := makeDef("prov-file-refusal", 4)
		now := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
		root := t.TempDir()
		e := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "r-file-ref",
			Workspace: t.TempDir(),
			StateRoot: root,
			RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Clock:     func() time.Time { return now },
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coord := Coordinator{Harness: "claude", Session: "coord-1"}

		// Attempt 1: initial launch, file-mode refusal.
		ins1, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins1) != 1 {
			t.Fatalf("HandOut #1: %v, %v", ins1, err)
		}
		if _, err := e.PromptFetchAs(run, ins1[0].Name, ins1[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a1", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		res1, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"ok":false}`), Tokens: 100})
		if err != nil || res1.Class != Refused || res1.AttemptOpen {
			t.Fatalf("Done #1 = %+v, %v", res1, err)
		}

		// Record seq right after Attempt 1 refusal to verify UsageSince too!
		recsAfterRefusal, err := e.readRecords(run)
		if err != nil {
			t.Fatal(err)
		}
		cutSeq := recsAfterRefusal[len(recsAfterRefusal)-1].Seq

		// Attempt 2: handed out, then lost UNCLAIMED (LostCauseSpawn) — must NOT mask LaunchCauseRefusal!
		ins2, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins2) != 1 {
			t.Fatalf("HandOut #2: %v, %v", ins2, err)
		}
		if err := e.withRun(run, func(c *cycle) error {
			return c.emit(c.st.insts[""], JournalAttemptLost, 0, AttemptLostData{
				Name:  ins2[0].Name,
				Cause: LostCauseSpawn,
			})
		}); err != nil {
			t.Fatalf("emit unclaimed LostCauseSpawn: %v", err)
		}

		// Attempt 3: handed out after unclaimed spawn loss, claimed and accepted.
		ins3, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins3) != 1 {
			t.Fatalf("HandOut #3: %v, %v", ins3, err)
		}
		if _, err := e.PromptFetchAs(run, ins3[0].Name, ins3[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a3", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		if res3, err := e.Done(run, ins3[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 200}); err != nil || res3.Class != Accepted {
			t.Fatalf("Done #3 = %+v, %v", res3, err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r1 := findUsageRow(t, rep, ins1[0].Name)
		if r1.Outcome != UnitOutcomeRefused || r1.SubmissionRefusals != 0 || r1.LaunchCause != LaunchCauseInitial {
			t.Fatalf("Attempt 1 = (outcome=%q, subRefusals=%d, launchCause=%q), want (refused, 0, initial)", r1.Outcome, r1.SubmissionRefusals, r1.LaunchCause)
		}
		r3 := findUsageRow(t, rep, ins3[0].Name)
		if r3.Outcome != UnitOutcomeAccepted || r3.SubmissionRefusals != 0 || r3.LaunchCause != LaunchCauseRefusal {
			t.Fatalf("Attempt 3 = (outcome=%q, subRefusals=%d, launchCause=%q), want (accepted, 0, refusal)", r3.Outcome, r3.SubmissionRefusals, r3.LaunchCause)
		}

		// UsageSince after cutSeq excludes Attempt 1 while preserving LaunchCauseRefusal on Attempt 3!
		sinceRep, err := e.UsageSince(run, cutSeq)
		if err != nil {
			t.Fatal(err)
		}
		if len(sinceRep.Units) != 1 || sinceRep.Units[0].UnitName != ins3[0].Name {
			t.Fatalf("UsageSince units = %+v, want only %s", sinceRep.Units, ins3[0].Name)
		}
		if sinceRep.Units[0].LaunchCause != LaunchCauseRefusal || sinceRep.Units[0].Outcome != UnitOutcomeAccepted {
			t.Fatalf("UsageSince Attempt 3 = (outcome=%q, launchCause=%q), want (accepted, refusal)", sinceRep.Units[0].Outcome, sinceRep.Units[0].LaunchCause)
		}

		// Retroactive SQLite upgrade from v11 run.db -> v12!
		dbPath := filepath.Join(root, "runs", string(run), "run.db")
		downgradeRunDBToV11(t, dbPath)

		eReload := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "r-file-ref",
			Workspace: e.opts.Workspace,
			StateRoot: root,
			RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Clock:     func() time.Time { return now },
			Harness:   "claude",
		}).(*Engine)
		upRep, err := eReload.Usage(run)
		if err != nil {
			t.Fatalf("Usage after v11 downgrade: %v", err)
		}
		ur1 := findUsageRow(t, upRep, ins1[0].Name)
		ur3 := findUsageRow(t, upRep, ins3[0].Name)
		if ur1.Outcome != UnitOutcomeRefused || ur1.LaunchCause != LaunchCauseInitial {
			t.Fatalf("upgraded r1 = %+v", ur1)
		}
		if ur3.Outcome != UnitOutcomeAccepted || ur3.LaunchCause != LaunchCauseRefusal {
			t.Fatalf("upgraded r3 = %+v", ur3)
		}
		// Verify usage_units table in run.db now has the v12 columns populated and matches.
		if err := withSQLiteReadOnly(dbPath, func(db *sql.DB) error {
			okCols, err := sqliteUsageTablesHaveCurrentCols(db)
			if err != nil || !okCols {
				t.Fatalf("sqliteUsageTablesHaveCurrentCols = (%v, %v), want (true, nil)", okCols, err)
			}
			okMatch, err := sqliteUsageUnitsMatch(db, run, upRep.Units)
			if err != nil || !okMatch {
				t.Fatalf("sqliteUsageUnitsMatch = (%v, %v), want (true, nil)", okMatch, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Subsequent write rebuilds cache_schema_version to 13 under foldcheck.
		if err := eReload.withRun(run, func(c *cycle) error {
			return c.emitAs("", "", 0, JournalNote, 0, NoteData{Text: "v12-rebuild"})
		}); err != nil {
			t.Fatal(err)
		}
		if err := withSQLiteReadOnly(dbPath, func(db *sql.DB) error {
			var ver int
			if err := db.QueryRow(`SELECT cache_schema_version FROM store_meta WHERE id = 1`).Scan(&ver); err != nil {
				return err
			}
			if ver != 13 {
				t.Fatalf("cache_schema_version = %d, want 13", ver)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("stdin_refusal_fixed_in_place_and_metadata_attached_preservation", func(t *testing.T) {
		d := makeDef("prov-stdin-fixed", 2)
		root := t.TempDir()
		e := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "r-stdin-fix",
			Workspace: t.TempDir(),
			StateRoot: root,
			RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coord := Coordinator{Harness: "claude", Session: "coord-1"}
		ins, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins) != 1 {
			t.Fatal(err)
		}
		if _, err := e.PromptFetchAs(run, ins[0].Name, ins[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a1", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		// Two open refusals via done --stdin, then fixed in place.
		for range 2 {
			res, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"ok":false}`), keepAttemptOpen: true})
			if err != nil || res.Class != Refused || !res.AttemptOpen {
				t.Fatalf("open refusal = %+v, %v", res, err)
			}
		}
		if res, err := e.Done(run, ins[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`), keepAttemptOpen: true}); err != nil || res.Class != Accepted {
			t.Fatalf("fixed done = %+v, %v", res, err)
		}
		// Post-retirement MetadataAttached (AttachUsage) must preserve Outcome, SubmissionRefusals, LaunchCause!
		if err := e.AttachUsage(run, ins[0].Name, 450); err != nil {
			t.Fatalf("AttachUsage: %v", err)
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r := findUsageRow(t, rep, ins[0].Name)
		if r.Outcome != UnitOutcomeAccepted || r.SubmissionRefusals != 2 || r.LaunchCause != LaunchCauseInitial || r.TotalTokens != 450 {
			t.Fatalf("row = (outcome=%q, subRefusals=%d, launchCause=%q, total=%d), want (accepted, 2, initial, 450)",
				r.Outcome, r.SubmissionRefusals, r.LaunchCause, r.TotalTokens)
		}
	})

	t.Run("stdin_refusal_unfixed_carried_through_loss", func(t *testing.T) {
		d := makeDef("prov-stdin-unfixed", 3)
		root := t.TempDir()
		e := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "r-stdin-loss",
			Workspace: t.TempDir(),
			StateRoot: root,
			RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coord := Coordinator{Harness: "claude", Session: "coord-1"}
		ins1, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins1) != 1 {
			t.Fatal(err)
		}
		if _, err := e.PromptFetchAs(run, ins1[0].Name, ins1[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a1", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		// Open refusal, then child dies (Heartbeat dead -> failSubmitted!).
		if res, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"ok":false}`), keepAttemptOpen: true}); err != nil || !res.AttemptOpen {
			t.Fatalf("open refusal = %+v, %v", res, err)
		}
		if err := e.Heartbeat(run, HeartbeatTarget{Name: ins1[0].Name}, false); err != nil {
			t.Fatalf("Heartbeat(dead): %v", err)
		}
		// Attempt 2 launched after unfixed open refusal -> LaunchCauseRefusal.
		ins2, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins2) != 1 {
			t.Fatal(err)
		}
		if _, err := e.PromptFetchAs(run, ins2[0].Name, ins2[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a2", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		if res, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 300}); err != nil || res.Class != Accepted {
			t.Fatalf("Done #2 = %+v, %v", res, err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r1 := findUsageRow(t, rep, ins1[0].Name)
		if r1.Outcome != UnitOutcomeRefused || r1.SubmissionRefusals != 1 || r1.LaunchCause != LaunchCauseInitial {
			t.Fatalf("Attempt 1 = (outcome=%q, subRefusals=%d, launchCause=%q), want (refused, 1, initial)", r1.Outcome, r1.SubmissionRefusals, r1.LaunchCause)
		}
		r2 := findUsageRow(t, rep, ins2[0].Name)
		if r2.Outcome != UnitOutcomeAccepted || r2.SubmissionRefusals != 0 || r2.LaunchCause != LaunchCauseRefusal {
			t.Fatalf("Attempt 2 = (outcome=%q, subRefusals=%d, launchCause=%q), want (accepted, 0, refusal)", r2.Outcome, r2.SubmissionRefusals, r2.LaunchCause)
		}
	})
}

func TestUsageProvenanceSendBackLostStaleBackoffHeldRetryAndSynthetic(t *testing.T) {
	type outT struct {
		OK bool `json:"ok"`
	}
	type provDraft struct{}
	type provReview struct{}
	type provDone struct{}
	type provFail struct{}

	t.Run("send_back_and_lost_and_held_and_backoff", func(t *testing.T) {
		d := New("prov-causes")
		draft := NewAgent[provDraft, outT](d)
		review := NewAgent[provReview, outT](d)
		done := NewTerminal[provDone](d, Success)
		fail := NewTerminal[provFail](d, Stopped)

		draft.Spec(PromptText("Draft"),
			Retry[provDraft](Const(5), draft.To(fail, "exhausted")).
				OnClassBackoff(Aborted, draft.To(fail, "aborted"), time.Second))
		draft.Then(draft.To(review, "review"))
		sb := review.SendBack(draft, "revise", func(outT) []string { return []string{"revise"} }, Const(2), review.To(fail, "sb-spent"))
		okEdge := review.To(done, "ok")
		review.Spec(PromptText("Review"), Retry[provReview](Const(2), review.To(fail, "exhausted")))
		review.Route(func(o outT, _ Ctx) Edge[provReview] {
			if o.OK {
				return okEdge
			}
			return sb
		}, okEdge, sb)

		now := time.Date(2026, 12, 26, 5, 0, 0, 0, time.UTC)
		root := t.TempDir()
		e := NewEngine(FileJournal(root), NewAdapters(), EngineOptions{
			Defs:      []*Def{d},
			RunID:     "r-causes",
			Workspace: t.TempDir(),
			StateRoot: root,
			RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Clock:     func() time.Time { return now },
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coord := Coordinator{Harness: "claude", Session: "coord-1"}
		claimUnit := func(agent string) Instruction {
			t.Helper()
			ins, err := e.HandOutAs(run, 1, coord)
			if err != nil || len(ins) != 1 || ins[0].Kind != InstructionAgent {
				t.Fatalf("HandOut(%s) = %+v, %v", agent, ins, err)
			}
			if _, err := e.PromptFetchAs(run, ins[0].Name, ins[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: agent, Is: harness.IsChild, FromEnv: true}); err != nil {
				t.Fatalf("PromptFetch(%s): %v", agent, err)
			}
			return ins[0]
		}

		// 1. Draft#1 (initial) -> claimed lost -> Lost.
		u1 := claimUnit("a1")
		if err := e.Heartbeat(run, HeartbeatTarget{Name: u1.Name}, false); err != nil {
			t.Fatal(err)
		}
		// 2. Draft#2 (lost) -> FailApproval (UnitHeld) -> Retry (held -> failed override, next = held).
		u2 := claimUnit("a2")
		if _, err := e.FailedAs(run, u2.Name, "git push", FailApproval); err != nil {
			t.Fatal(err)
		}
		// Check held row BEFORE release.
		repHeld, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r2Held := findUsageRow(t, repHeld, u2.Name)
		if r2Held.Outcome != UnitOutcomeHeld || r2Held.LaunchCause != LaunchCauseLost {
			t.Fatalf("Draft#2 while held = (outcome=%q, launchCause=%q), want (held, lost)", r2Held.Outcome, r2Held.LaunchCause)
		}
		stHeld, err := e.Status(run)
		if err != nil || len(stHeld.Held) != 1 {
			t.Fatalf("Status held = %+v, %v", stHeld.Held, err)
		}
		if err := e.ReleaseApproval(run, "", stHeld.Held[0].ApprovalHold); err != nil {
			t.Fatal(err)
		}
		// 3. Draft#3 (held) -> FailTransient -> BackoffScheduled (outcome=backoff, next=backoff).
		u3 := claimUnit("a3")
		if _, err := e.FailedAs(run, u3.Name, "transient glitch", FailTransient); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Second)
		// 4. Draft#4 (backoff) -> Accepted.
		u4 := claimUnit("a4")
		if _, err := e.Done(run, u4.Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 100}); err != nil {
			t.Fatal(err)
		}
		// 5. Review#1 (initial) -> SendBack to Draft.
		u5 := claimUnit("a5")
		if _, err := e.Done(run, u5.Name, Submission{Output: json.RawMessage(`{"ok":false}`), Tokens: 100}); err != nil {
			t.Fatal(err)
		}
		// 6. Draft#5 (send_back) -> Accepted.
		u6 := claimUnit("a6")
		if _, err := e.Done(run, u6.Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 100}); err != nil {
			t.Fatal(err)
		}
		// 7. Review#2 (initial) -> Accepted -> Done!
		u7 := claimUnit("a7")
		if _, err := e.Done(run, u7.Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 100}); err != nil {
			t.Fatal(err)
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		checks := []struct {
			name        string
			wantOutcome UnitOutcome
			wantCause   LaunchCause
		}{
			{u1.Name, UnitOutcomeLost, LaunchCauseInitial},
			{u2.Name, UnitOutcomeFailed, LaunchCauseLost}, // overridden from held -> failed on release
			{u3.Name, UnitOutcomeBackoff, LaunchCauseHeld},
			{u4.Name, UnitOutcomeAccepted, LaunchCauseBackoff},
			{u5.Name, UnitOutcomeAccepted, LaunchCauseInitial},
			{u6.Name, UnitOutcomeAccepted, LaunchCauseSendBack},
			{u7.Name, UnitOutcomeAccepted, LaunchCauseInitial},
		}
		for _, tc := range checks {
			row := findUsageRow(t, rep, tc.name)
			if row.Outcome != tc.wantOutcome || row.LaunchCause != tc.wantCause {
				t.Errorf("%s = (outcome=%q, launchCause=%q), want (%q, %q)", tc.name, row.Outcome, row.LaunchCause, tc.wantOutcome, tc.wantCause)
			}
		}
	})

	t.Run("stale_and_halted_retry_and_refusal_exhaustion_retry", func(t *testing.T) {
		version := 1
		ad := NewAdapters()
		if err := ad.Register(kvVersionRuntime{version: &version}); err != nil {
			t.Fatal(err)
		}
		dStale := New("prov-stale")
		w := NewAgent[provDraft, outT](dStale)
		done := NewTerminal[provDone](dStale, Success)
		fail := NewTerminal[provFail](dStale, Stopped)
		w.Observes(Observe[int]("kv", "ver", nil))
		w.Spec(PromptText("Work"), Retry[provDraft](Const(2), w.To(fail, "exhausted")))
		w.Then(w.To(done, "ok"))

		root := t.TempDir()
		e := NewEngine(FileJournal(root), ad, EngineOptions{
			Defs:      []*Def{dStale},
			RunID:     "r-stale",
			Workspace: t.TempDir(),
			StateRoot: root,
			RunDir:    func(id RunID) string { return filepath.Join(root, "runs", string(id)) },
			Harness:   "claude",
		}).(*Engine)
		run, err := e.Run(dStale, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		coord := Coordinator{Harness: "claude", Session: "coord-1"}
		ins1, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins1) != 1 {
			t.Fatal(err)
		}
		if _, err := e.PromptFetchAs(run, ins1[0].Name, ins1[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a1", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		version = 2 // mutate observed input so submission classes Stale!
		if res, err := e.Done(run, ins1[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 50}); err != nil || res.Class != Stale {
			t.Fatalf("Done #1 = %+v, %v, want Stale", res, err)
		}
		ins2, err := e.HandOutAs(run, 1, coord)
		if err != nil || len(ins2) != 1 {
			t.Fatal(err)
		}
		if _, err := e.PromptFetchAs(run, ins2[0].Name, ins2[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a2", Is: harness.IsChild, FromEnv: true}); err != nil {
			t.Fatal(err)
		}
		if res, err := e.Done(run, ins2[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 60}); err != nil || res.Class != Accepted {
			t.Fatalf("Done #2 = %+v, %v", res, err)
		}
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		r1 := findUsageRow(t, rep, ins1[0].Name)
		r2 := findUsageRow(t, rep, ins2[0].Name)
		if r1.Outcome != UnitOutcomeFailed || r1.LaunchCause != LaunchCauseInitial {
			t.Fatalf("stale attempt 1 = %+v", r1)
		}
		if r2.Outcome != UnitOutcomeAccepted || r2.LaunchCause != LaunchCauseStale {
			t.Fatalf("post-stale attempt 2 = %+v", r2)
		}

		// Halted retry: refusal-exhaustion halt preserves LaunchCauseRefusal, while non-refusal halt sets LaunchCauseRetry.
		for _, tc := range []struct {
			name      string
			refusal   bool
			wantCause LaunchCause
		}{
			{"refusal_exhaustion_halt_retry_preserves_refusal", true, LaunchCauseRefusal},
			{"failed_exhaustion_halt_retry_sets_retry", false, LaunchCauseRetry},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dHalt := New("prov-halt-" + tc.name)
				wh := NewAgent[provDraft, outT](dHalt)
				dh := NewTerminal[provDone](dHalt, Success)
				wh.Spec(
					PromptText("Work"),
					Retry[provDraft](Const(1), Edge[provDraft]{}),
					Checkf("ok-only", func(o outT, _ Ctx) error {
						if !o.OK {
							return errors.New("bad")
						}
						return nil
					}),
				)
				wh.Then(wh.To(dh, "ok"))

				rdir := t.TempDir()
				eh := NewEngine(FileJournal(rdir), NewAdapters(), EngineOptions{
					Defs:      []*Def{dHalt},
					RunID:     "r-halt",
					Workspace: t.TempDir(),
					StateRoot: rdir,
					RunDir:    func(id RunID) string { return filepath.Join(rdir, "runs", string(id)) },
					Harness:   "claude",
				}).(*Engine)
				rh, err := eh.Run(dHalt, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				ih1, err := eh.HandOutAs(rh, 1, coord)
				if err != nil || len(ih1) != 1 {
					t.Fatal(err)
				}
				if _, err := eh.PromptFetchAs(rh, ih1[0].Name, ih1[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a1", Is: harness.IsChild, FromEnv: true}); err != nil {
					t.Fatal(err)
				}
				if tc.refusal {
					if _, err := eh.Done(rh, ih1[0].Name, Submission{Output: json.RawMessage(`{"ok":false}`), Tokens: 50}); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := eh.FailedAs(rh, ih1[0].Name, "oops", FailTransient); err != nil {
						t.Fatal(err)
					}
				}
				if err := eh.Retry(rh, "", false); err != nil {
					t.Fatalf("Retry halted: %v", err)
				}
				ih2, err := eh.HandOutAs(rh, 1, coord)
				if err != nil || len(ih2) != 1 {
					t.Fatal(err)
				}
				if _, err := eh.PromptFetchAs(rh, ih2[0].Name, ih2[0].Claim, harness.Caller{Harness: "claude", Session: "coord-1", Agent: "a2", Is: harness.IsChild, FromEnv: true}); err != nil {
					t.Fatal(err)
				}
				if _, err := eh.Done(rh, ih2[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`), Tokens: 60}); err != nil {
					t.Fatal(err)
				}
				hrep, err := eh.Usage(rh)
				if err != nil {
					t.Fatal(err)
				}
				hr2 := findUsageRow(t, hrep, ih2[0].Name)
				if hr2.LaunchCause != tc.wantCause {
					t.Fatalf("Attempt 2 LaunchCause = %q, want %q", hr2.LaunchCause, tc.wantCause)
				}
			})
		}
	})

	t.Run("synthetic_seed_and_coordinator_rows", func(t *testing.T) {
		st := &runState{def: New("syn"), insts: map[string]*instance{}}
		st.initIndex()
		now := time.Date(2026, 12, 26, 6, 0, 0, 0, time.UTC)
		st.foldHeadlessSeedUsage(HeadlessSeedData{
			Harness: "claude",
			Model:   "claude-sonnet-4-6",
			Session: "seed-s1",
			OK:      true,
			Usage:   &harness.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120},
		}, now)
		st.coordSpans = []coordUsageSpan{{
			Session:       "coord-s1",
			Harness:       "claude",
			Baseline:      harness.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15, Harness: "claude"},
			BaselineKnown: true,
			Final:         harness.Usage{InputTokens: 110, OutputTokens: 55, TotalTokens: 165, Harness: "claude"},
			FinalKnown:    true,
			UpdatedAt:     now,
		}}
		rep := st.usageReport("r-syn", RunEnded, nil, nil)
		seedRow := findUsageRow(t, rep, "seed:seed-s1")
		if seedRow.Outcome != UnitOutcomeSeed || seedRow.LaunchCause != "" {
			t.Fatalf("seed row = (outcome=%q, launchCause=%q), want (seed, \"\")", seedRow.Outcome, seedRow.LaunchCause)
		}
		coordRow := findUsageRow(t, rep, "coordinator")
		if coordRow.Outcome != UnitOutcomeCoordinator || coordRow.LaunchCause != "" {
			t.Fatalf("coordinator row = (outcome=%q, launchCause=%q), want (coordinator, \"\")", coordRow.Outcome, coordRow.LaunchCause)
		}
	})
}

func downgradeRunDBToV11(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		DROP TABLE IF EXISTS usage_units;
		CREATE TABLE usage_units (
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
		UPDATE store_meta SET cache_schema_version = 11, usage_seq = cached_seq, usage_complete = 1 WHERE id = 1;
		PRAGMA wal_checkpoint(TRUNCATE);
	`); err != nil {
		t.Fatal(err)
	}
}
