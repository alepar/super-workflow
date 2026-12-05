package wf_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// TestHeadlessRecoveryOfferCarriesTypedPauseReport verifies G8:
// RecoveryOfferedData and RecoveryView carry typed ExitCode, ErrLog, and
// bounded StreamTail, and `wf drive --json` emits a structured DrivePause
// containing that RecoveryView while human output surfaces the details.
func TestHeadlessRecoveryOfferCarriesTypedPauseReport(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	t.Setenv("WF_TEST_FAKE_MODE", "exit-before")
	t.Setenv("WF_TEST_FAKE_STREAM", strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"step 1"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"step 2"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"step 3"}]}}`,
		`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796731200}}`,
		`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error"}`,
	}, "\n")+"\n")
	e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "claude")

	// Drive with --json: pauses with exit 10 and emits a valid DrivePause JSON object.
	code, out, errs := e.call("drive", "r1", "--poll", "100ms", "--json")
	if code != 10 {
		t.Fatalf("drive --json exited %d, want 10:\n%s\n%s", code, out, errs)
	}
	var dp wf.DrivePause
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &dp); err != nil {
		t.Fatalf("drive --json output is not valid DrivePause JSON: %v\n%s", err, out)
	}
	if dp.Recovery == nil {
		t.Fatalf("DrivePause.Recovery is nil: %+v", dp)
	}
	rv := dp.Recovery
	if rv.ExitCode == nil {
		t.Fatalf("RecoveryView.ExitCode is nil, want non-nil exit code")
	}
	if rv.ErrLog == "" || !strings.HasSuffix(rv.ErrLog, ".stderr") {
		t.Errorf("RecoveryView.ErrLog = %q, want .stderr path", rv.ErrLog)
	}
	if len(rv.StreamTail) == 0 || len(rv.StreamTail) > 3 {
		t.Errorf("RecoveryView.StreamTail len = %d, want 1..3: %q", len(rv.StreamTail), rv.StreamTail)
	}
	if rv.Ended != "limit" {
		t.Errorf("RecoveryView.Ended = %q, want limit", rv.Ended)
	}

	// Human-readable recovery instruction also surfaces exit code, stderr log, and stream tail.
	if !strings.Contains(dp.Prompt, "Its exit code:") || !strings.Contains(dp.Prompt, "Its stderr log:") || !strings.Contains(dp.Prompt, "Its stream tail:") {
		t.Errorf("recovery prompt missing typed pause details:\n%s", dp.Prompt)
	}

	// Verify the journaled recovery_offered record carries the typed fields.
	j := e.journal()
	for _, want := range []string{`"ExitCode":`, `"ErrLog":"`, `"StreamTail":[`} {
		if !strings.Contains(j, want) {
			t.Errorf("journal recovery_offered lacks %s", want)
		}
	}
}

// appendRecoveryOffer appends a recovery_offered record under the run's lock.
func appendRecoveryOffer(t *testing.T, h *harness, run wf.RunID, state string, data wf.RecoveryOfferedData) {
	t.Helper()
	unlock := lock(t, h.j, run)
	defer unlock()
	recs, err := h.j.Records(run)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.j.Append(wf.JournalRecord{
		Run:     run,
		DefHash: recs[0].DefHash,
		State:   state,
		Attempt: 1,
		Kind:    wf.JournalRecoveryOffered,
		Data:    raw,
		At:      h.now,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestGiveUpOnHeadlessLimitDefaultsToUnavailableAndClassOverride verifies B10
// and G8 `--class` override:
//   - give-up on HeadlessEndLimit defaults to Unavailable (not Blocked)
//   - give-up on HeadlessEndError defaults to Blocked
//   - explicit --class overrides both defaults
//   - invalid --class or --class with restart is rejected
func TestGiveUpOnHeadlessLimitDefaultsToUnavailableAndClassOverride(t *testing.T) {
	type unavailTerm struct{}
	type blockedTerm struct{}

	buildDef := func() *wf.Def {
		d := wf.New("limit-giveup")
		a := wf.NewAgent[clAsk, clAnswer](d)
		done := wf.NewTerminal[clDone](d, wf.Success)
		unavail := wf.NewTerminal[unavailTerm](d, wf.Stopped)
		blocked := wf.NewTerminal[blockedTerm](d, wf.Stopped)
		gaveUp := wf.NewTerminal[clGaveUp](d, wf.Stopped)
		a.Spec(wf.PromptText("do work"),
			wf.Retry[clAsk](wf.Const(2), a.To(gaveUp, "exhausted")).
				OnClass(wf.Unavailable, a.To(unavail, "unavailable")).
				OnClass(wf.Blocked, a.To(blocked, "blocked")),
		)
		next := a.To(done, "ok")
		a.Route(func(clAnswer, wf.Ctx) wf.Edge[clAsk] { return next }, next)
		return d
	}

	runCase := func(t *testing.T, ended, classOverride, wantTerminal string) {
		t.Helper()
		d := buildDef()
		h := newHarness(t, d, nil)
		eng := h.e.(*wf.Engine)
		run, err := h.e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ins, err := h.e.HandOut(run, 1)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOut = %v, %v", ins, err)
		}
		unit := ins[0].Name
		if err := h.e.Started(run, unit, wf.Claim{Harness: "claude", Session: "s1", Agent: "a1"}); err != nil {
			t.Fatal(err)
		}
		appendRecoveryOffer(t, h, run, "clAsk", wf.RecoveryOfferedData{
			Unit:     unit,
			Cause:    "headless child exited",
			Headless: "claude",
			Ended:    ended,
		})

		if err := eng.RecoverWith(run, unit, wf.RecoveryGiveUp, wf.RecoverOptions{Class: classOverride}); err != nil {
			t.Fatalf("RecoverWith(give-up, class=%q): %v", classOverride, err)
		}
		st, err := h.e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		if st.Terminal != wantTerminal {
			t.Errorf("ended=%q class=%q -> terminal = %q, want %q", ended, classOverride, st.Terminal, wantTerminal)
		}
	}

	t.Run("limit defaults to Unavailable", func(t *testing.T) {
		runCase(t, "limit", "", "unavailTerm")
	})
	t.Run("error defaults to Blocked", func(t *testing.T) {
		runCase(t, "error", "", "blockedTerm")
	})
	t.Run("limit with --class blocked overrides to Blocked", func(t *testing.T) {
		runCase(t, "limit", "blocked", "blockedTerm")
	})
	t.Run("error with --class unavailable overrides to Unavailable", func(t *testing.T) {
		runCase(t, "error", "unavailable", "unavailTerm")
	})
	t.Run("invalid class and wrong choice rejected", func(t *testing.T) {
		d := buildDef()
		h := newHarness(t, d, nil)
		eng := h.e.(*wf.Engine)
		run, err := h.e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ins, _ := h.e.HandOut(run, 1)
		unit := ins[0].Name
		_ = h.e.Started(run, unit, wf.Claim{Harness: "claude", Session: "s1", Agent: "a1"})
		appendRecoveryOffer(t, h, run, "clAsk", wf.RecoveryOfferedData{Unit: unit, Cause: "ended", Resume: "resume-call"})

		if err := eng.RecoverWith(run, unit, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "bogus"}); !errors.Is(err, wf.ErrRejected) {
			t.Errorf("bogus class: got %v, want ErrRejected", err)
		}
		if err := eng.RecoverWith(run, unit, wf.RecoveryGiveUp, wf.RecoverOptions{Class: "accepted"}); !errors.Is(err, wf.ErrRejected) {
			t.Errorf("accepted class: got %v, want ErrRejected", err)
		}
		if err := eng.RecoverWith(run, unit, wf.RecoveryRestart, wf.RecoverOptions{Class: "blocked"}); !errors.Is(err, wf.ErrRejected) {
			t.Errorf("--class on restart: got %v, want ErrRejected", err)
		}
		if err := eng.RecoverWith(run, unit, wf.RecoveryGiveUp, wf.RecoverOptions{PromptNote: "hi"}); !errors.Is(err, wf.ErrRejected) {
			t.Errorf("--note on give-up: got %v, want ErrRejected", err)
		}
		if err := eng.RecoverWith(run, unit, wf.RecoveryRestart, wf.RecoverOptions{ResumeText: "hi"}); !errors.Is(err, wf.ErrRejected) {
			t.Errorf("--resume-text on restart: got %v, want ErrRejected", err)
		}
	})
}

// TestRecoverRestartPromptNoteSurfacedInRestartedPrompt verifies that a
// journaled PromptNote on restart appears in the restarted unit's prompt.
func TestRecoverRestartPromptNoteSurfacedInRestartedPrompt(t *testing.T) {
	d := blockedDef("restart-note", true)

	h := newHarness(t, d, nil)
	eng := h.e.(*wf.Engine)
	run, err := h.e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := h.e.HandOut(run, 1)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOut = %v, %v", ins, err)
	}
	u1 := ins[0].Name
	if err := h.e.Started(run, u1, wf.Claim{Harness: "claude", Session: "s1", Agent: "a1"}); err != nil {
		t.Fatal(err)
	}
	appendRecoveryOffer(t, h, run, "clAsk", wf.RecoveryOfferedData{Unit: u1, Cause: "ended without done"})

	const note = "skip step 2 and write output.json directly"
	if err := eng.RecoverWith(run, u1, wf.RecoveryRestart, wf.RecoverOptions{PromptNote: note}); err != nil {
		t.Fatalf("RecoverWith(restart, note): %v", err)
	}

	// Verify PromptNote was journaled in recovery_answered.
	foundNote := false
	for _, r := range h.kind(run, wf.JournalRecoveryAnswered) {
		var ans wf.RecoveryAnsweredData
		if json.Unmarshal(r.Data, &ans) == nil && ans.PromptNote == note {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("recovery_answered record did not journal PromptNote %q", note)
	}

	// Hand out the restarted attempt and fetch its prompt.
	ins2, err := h.e.HandOut(run, 1)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("second HandOut = %v, %v", ins2, err)
	}
	prompt, err := h.e.Prompt(run, ins2[0].Name)
	if err != nil {
		t.Fatalf("Prompt(restarted): %v", err)
	}
	if !strings.Contains(prompt, "Operator recovery note for this restart") || !strings.Contains(prompt, note) {
		t.Errorf("restarted prompt missing operator note:\n%s", prompt)
	}
}

// TestRecoverResumeWithResumeText verifies that ResumeText on resume is
// journaled and surfaced when the resumed child re-fetches its prompt.
func TestRecoverResumeWithResumeText(t *testing.T) {
	d := blockedDef("resume-text", true)

	h := newHarness(t, d, nil)
	eng := h.e.(*wf.Engine)
	dir := t.TempDir()
	transcript := filepath.Join(dir, "t.jsonl")
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := h.e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := h.e.HandOut(run, 1)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOut = %v, %v", ins, err)
	}
	u1 := ins[0].Name
	if err := h.e.Started(run, u1, wf.Claim{Harness: "claude", Session: "s1", Agent: "a1", Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	appendRecoveryOffer(t, h, run, "clAsk", wf.RecoveryOfferedData{Unit: u1, Cause: "ended without done", Transcript: transcript, Resume: "SendMessage(to=\"a1\", message=\"continue\")"})

	const extra = "remember to run wf done after writing the file"
	if err := eng.RecoverWith(run, u1, wf.RecoveryResume, wf.RecoverOptions{ResumeText: extra}); err != nil {
		t.Fatalf("RecoverWith(resume, extra): %v", err)
	}

	// Verify ResumeText was journaled in recovery_answered.
	foundText := false
	for _, r := range h.kind(run, wf.JournalRecoveryAnswered) {
		var ans wf.RecoveryAnsweredData
		if json.Unmarshal(r.Data, &ans) == nil && ans.ResumeText == extra {
			foundText = true
		}
	}
	if !foundText {
		t.Fatalf("recovery_answered record did not journal ResumeText %q", extra)
	}

	// Resumed child re-fetches prompt and sees the operator resume note.
	prompt, err := h.e.Prompt(run, u1)
	if err != nil {
		t.Fatalf("Prompt(resumed): %v", err)
	}
	if !strings.Contains(prompt, "Operator resume note") || !strings.Contains(prompt, extra) {
		t.Errorf("resumed prompt missing operator resume note:\n%s", prompt)
	}
}

// TestRecoverCLIFlags exercises --class, --note, and --resume-text through the
// `wf recover` CLI subcommand.
func TestRecoverCLIFlags(t *testing.T) {
	t.Run("restart --note via CLI", func(t *testing.T) {
		w := newWiEnv(t)
		wiScenarios["recovery"](w)
		name := w.vars["{name}"]
		code, _, er := w.verb("recover", "w1", name, "restart", "--note", "use cached fixtures")
		if code != 0 {
			t.Fatalf("recover restart --note exited %d: %s", code, er)
		}
		_, journal, _ := w.verb("journal", "w1")
		if !strings.Contains(journal, `"PromptNote":"use cached fixtures"`) {
			t.Errorf("journal lacks PromptNote:\n%s", journal)
		}
	})

	t.Run("resume --resume-text via CLI", func(t *testing.T) {
		w := newWiEnv(t)
		wiScenarios["recovery"](w)
		name := w.vars["{name}"]
		code, _, er := w.verb("recover", "w1", name, "resume", "--resume-text", "finish submitting")
		if code != 0 {
			t.Fatalf("recover resume --resume-text exited %d: %s", code, er)
		}
		_, journal, _ := w.verb("journal", "w1")
		if !strings.Contains(journal, `"ResumeText":"finish submitting"`) {
			t.Errorf("journal lacks ResumeText:\n%s", journal)
		}
	})

	t.Run("give-up --class via CLI", func(t *testing.T) {
		w := newWiEnv(t)
		wiScenarios["recovery"](w)
		name := w.vars["{name}"]
		code, _, er := w.verb("recover", "w1", name, "give-up", "--class", "unavailable")
		if code != 0 {
			t.Fatalf("recover give-up --class exited %d: %s", code, er)
		}
		_, journal, _ := w.verb("journal", "w1")
		if !strings.Contains(journal, `"Class":"unavailable"`) {
			t.Errorf("journal lacks Class override:\n%s", journal)
		}
	})

	t.Run("give-up --class invalid rejected via CLI", func(t *testing.T) {
		w := newWiEnv(t)
		wiScenarios["recovery"](w)
		name := w.vars["{name}"]
		code, _, er := w.verb("recover", "w1", name, "give-up", "--class", "not-a-class")
		if code == 0 || !strings.Contains(er, "unknown recovery failure class") {
			t.Errorf("invalid --class: exit=%d stderr=%s", code, er)
		}
	})
}
