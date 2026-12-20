package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func runCLIWithStdin(t *testing.T, cfg wf.MainConfig, args []string, stdin string) (int, string, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(stdin); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	orig := os.Stdin
	os.Stdin = r
	defer func() {
		os.Stdin = orig
		_ = r.Close()
	}()
	var out, errOut bytes.Buffer
	code := wf.CLI(cfg, args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestDoneStdinWriteValidateAndSettleInOneCommand(t *testing.T) {
	type dsAsk struct{}
	type dsOut struct {
		Summary string `json:"summary"`
	}
	type dsDone struct{}
	type dsStop struct{}

	d := wf.New("done-stdin")
	a := wf.NewAgent[dsAsk, dsOut](d)
	done := wf.NewTerminal[dsDone](d, wf.Success)
	stop := wf.NewTerminal[dsStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(
		wf.PromptText("Produce a non-empty summary."),
		wf.Retry[dsAsk](wf.Const(2), a.To(stop, "exhausted")),
		wf.Checkf("summary", func(o dsOut, _ wf.Ctx) error {
			if strings.TrimSpace(o.Summary) == "" {
				return errors.New("summary required")
			}
			return nil
		}),
	)
	a.Then(a.To(done, "ok"))

	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{
		Defs: []wf.Registration{{Def: d}},
	}
	var out, errOut bytes.Buffer
	if code := wf.CLI(cfg, []string{"run", "done-stdin", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-stdin"}, &out, &errOut); code != 0 {
		t.Fatalf("run failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"next", "r-stdin", "1", "--json", "--state-dir", stateDir}, &out, &errOut); code != 0 {
		t.Fatalf("next failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	var ins []wf.Instruction
	if err := json.Unmarshal(out.Bytes(), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next parse (%v): %s", err, out.String())
	}
	u := ins[0]

	// Verify the prompt advertises single-turn done --stdin.
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"prompt", "r-stdin", "--state-dir", stateDir, "--claim", u.Claim}, &out, &errOut); code != 0 {
		t.Fatalf("prompt failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "--stdin") {
		t.Fatalf("prompt output missing --stdin:\n%s", out.String())
	}

	// 1. --stdin and --output together are rejected (usage error).
	code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-stdin", "--state-dir", stateDir, "--claim", u.Claim, "--stdin", "--output", u.Output}, `{"summary":"ok"}`)
	if code != 2 || !strings.Contains(stderr, "cannot be combined") {
		t.Fatalf("--stdin + --output = (%d, %q), want exit 2", code, stderr)
	}

	// Remove the allocated output dir to verify done --stdin creates missing parent dirs.
	_ = os.RemoveAll(filepath.Dir(u.Output))

	// 2. Invalid/refused payload via --stdin exits 5, writes the file, and leaves attempt 1 open (0 attempts spent).
	code, _, stderr = runCLIWithStdin(t, cfg, []string{"done", "r-stdin", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":""}`)
	if code != 5 || !strings.Contains(stderr, "attempt is still open") || !strings.Contains(stderr, "summary required") {
		t.Fatalf("refused done --stdin = (%d, %q), want exit 5 with open attempt", code, stderr)
	}
	if raw, err := os.ReadFile(u.Output); err != nil || strings.TrimSpace(string(raw)) != `{"summary":""}` {
		t.Fatalf("allocated output after refused --stdin = (%q, %v)", string(raw), err)
	}

	// Confirm attempt is still 1 (no retry was consumed by the refused --stdin).
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"status", "r-stdin", "--state-dir", stateDir, "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("status failed (%d): %s", code, errOut.String())
	}
	var st wf.RunStatus
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Units) != 1 || st.Units[0].Attempt != 1 {
		t.Fatalf("status after refused --stdin: units=%+v, want 1 unit still on attempt 1", st.Units)
	}

	// 3. Valid payload via --stdin writes, validates, and settles attempt 1 in one command.
	code, stdout, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-stdin", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":"all good"}`)
	if code != 0 {
		t.Fatalf("valid done --stdin failed (%d):\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if raw, err := os.ReadFile(u.Output); err != nil || strings.TrimSpace(string(raw)) != `{"summary":"all good"}` {
		t.Fatalf("allocated output after accepted --stdin = (%q, %v)", string(raw), err)
	}

	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"status", "r-stdin", "--state-dir", stateDir, "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("final status failed (%d): %s", code, errOut.String())
	}
	var finalSt wf.RunStatus
	if err := json.Unmarshal(out.Bytes(), &finalSt); err != nil {
		t.Fatal(err)
	}
	if finalSt.Phase != wf.RunEnded || finalSt.Outcome != wf.Success {
		t.Fatalf("final status = (phase=%v, outcome=%v), want ended Success", finalSt.Phase, finalSt.Outcome)
	}
}

func TestDoneStdinValidationChangeKeepsAttemptOpenAndRunsCheckOnce(t *testing.T) {
	type dsAsk struct{}
	type dsOut struct {
		Summary string `json:"summary"`
	}
	type dsDone struct{}
	type dsStop struct{}

	rejectAfterHook := false
	checkCalls := 0
	d := wf.New("done-stdin-race")
	a := wf.NewAgent[dsAsk, dsOut](d)
	done := wf.NewTerminal[dsDone](d, wf.Success)
	stop := wf.NewTerminal[dsStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(
		wf.PromptText("Produce a non-empty summary."),
		wf.Retry[dsAsk](wf.Const(2), a.To(stop, "exhausted")),
		wf.Checkf("summary", func(o dsOut, _ wf.Ctx) error {
			checkCalls++
			if rejectAfterHook {
				return errors.New("verification environment changed")
			}
			if strings.TrimSpace(o.Summary) == "" {
				return errors.New("summary required")
			}
			return nil
		}),
	)
	a.Then(a.To(done, "ok"))

	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	var out, errOut bytes.Buffer
	if code := wf.CLI(cfg, []string{"run", "done-stdin-race", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-race"}, &out, &errOut); code != 0 {
		t.Fatalf("run failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"next", "r-race", "1", "--json", "--state-dir", stateDir}, &out, &errOut); code != 0 {
		t.Fatalf("next failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	var ins []wf.Instruction
	if err := json.Unmarshal(out.Bytes(), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next parse (%v): %s", err, out.String())
	}
	u := ins[0]
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"prompt", "r-race", "--state-dir", stateDir, "--claim", u.Claim}, &out, &errOut); code != 0 {
		t.Fatalf("prompt failed (%d): %s\n%s", code, out.String(), errOut.String())
	}

	// Flip verifier result in betweenLocksHook: refusal must stay fixable with
	// attempt 1 still open and only 1 check invocation (no double validation).
	restore := wf.SetBetweenLocksHook(func(cmd string, _ wf.RunID) {
		if cmd == "done" {
			rejectAfterHook = true
		}
	})
	defer restore()

	checkCalls = 0
	code, stdout, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-race", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":"all good"}`)
	if code != 5 || !strings.Contains(stderr, "attempt is still open") || !strings.Contains(stderr, "verification environment changed") {
		t.Fatalf("validation changed before lock: exit=%d stdout=%q stderr=%q, want exit 5 with open attempt", code, stdout, stderr)
	}
	if checkCalls != 1 {
		t.Fatalf("checkCalls on refused done --stdin = %d, want 1", checkCalls)
	}

	// Now allow verification to pass and submit cleanly; check runs once more.
	restore()
	rejectAfterHook = false
	checkCalls = 0
	code, stdout, stderr = runCLIWithStdin(t, cfg, []string{"done", "r-race", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":"final"}`)
	if code != 0 {
		t.Fatalf("accepted done --stdin failed (%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	if checkCalls != 1 {
		t.Fatalf("checkCalls on accepted done --stdin = %d, want 1 (no double validation)", checkCalls)
	}

	// A re-submission on a settled unit (idempotent alreadyAccepted) or a stale
	// claim must not overwrite the settled output file on disk.
	_, _, _ = runCLIWithStdin(t, cfg, []string{"done", "r-race", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":"clobber"}`)
	if raw, err := os.ReadFile(u.Output); err != nil || strings.TrimSpace(string(raw)) != `{"summary":"final"}` {
		t.Fatalf("settled output file was modified by re-submitted done --stdin: (%q, %v)", string(raw), err)
	}
	code, _, _ = runCLIWithStdin(t, cfg, []string{"done", "r-race", "--state-dir", stateDir, "--claim", "stale-claim", "--stdin"}, `{"summary":"clobber2"}`)
	if code == 0 {
		t.Fatalf("stale claim done --stdin succeeded unexpectedly")
	}
	if raw, err := os.ReadFile(u.Output); err != nil || strings.TrimSpace(string(raw)) != `{"summary":"final"}` {
		t.Fatalf("settled output file was modified by stale-claim done --stdin: (%q, %v)", string(raw), err)
	}
}

func TestDoneStdinRecordsLateQuorumVote(t *testing.T) {
	d := fanDef("stdin-quorum", chItems(1, 2), 2, wf.Quorum(1))
	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	call := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := wf.CLI(cfg, args, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	if c, o, e := call("run", "stdin-quorum", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-late"); c != 0 {
		t.Fatalf("run %d %s %s", c, o, e)
	}
	c, o, e := call("next", "r-late", "2", "--json", "--state-dir", stateDir)
	if c != 0 {
		t.Fatalf("next %d %s %s", c, o, e)
	}
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(o), &ins); err != nil || len(ins) != 2 {
		t.Fatalf("next: %v %s", err, o)
	}
	for _, u := range ins {
		if c, o, e := call("prompt", "r-late", "--state-dir", stateDir, "--claim", u.Claim); c != 0 {
			t.Fatalf("prompt %d %s %s", c, o, e)
		}
	}
	if c, o, e := runCLIWithStdin(t, cfg, []string{"done", "r-late", "--state-dir", stateDir, "--claim", ins[0].Claim, "--stdin"}, `{"OK":true}`); c != 0 {
		t.Fatalf("winner done %d %s %s", c, o, e)
	}
	if c, o, e := call("next", "r-late", "1", "--json", "--state-dir", stateDir); c != 0 && c != 7 {
		t.Fatalf("join next %d %s %s", c, o, e)
	}
	if c, o, e := runCLIWithStdin(t, cfg, []string{"done", "r-late", "--state-dir", stateDir, "--claim", ins[1].Claim, "--stdin", "--usage", "tokens=42"}, `{"OK":true}`); c != 0 {
		t.Fatalf("late done %d %s %s", c, o, e)
	}
	recs, err := wf.ReadJournal(stateDir, "r-late")
	if err != nil {
		t.Fatal(err)
	}
	votes := 0
	var lateTokens int
	for _, r := range recs {
		if r.Kind == wf.JournalLateVote {
			votes++
			var lv wf.LateVoteData
			if err := json.Unmarshal(r.Data, &lv); err != nil {
				t.Fatal(err)
			}
			lateTokens = lv.Tokens
		}
	}
	if votes != 1 || lateTokens != 42 {
		t.Fatalf("late votes=%d tokens=%d, want 1 and 42", votes, lateTokens)
	}
}

func TestDoneStdinObservationJournalAndReplay(t *testing.T) {
	type dsAsk struct{}
	type dsOut struct {
		Summary string `json:"summary"`
	}
	type dsDone struct{}
	type dsStop struct{}

	d := wf.New("done-stdin-obs")
	a := wf.NewAgent[dsAsk, dsOut](d)
	done := wf.NewTerminal[dsDone](d, wf.Success)
	stop := wf.NewTerminal[dsStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(
		wf.PromptText("Produce a non-empty summary."),
		wf.Retry[dsAsk](wf.Const(2), a.To(stop, "exhausted")),
		wf.Checkf("summary", func(o dsOut, _ wf.Ctx) error {
			if strings.TrimSpace(o.Summary) == "" {
				return errors.New("summary required")
			}
			return nil
		}),
	)
	a.Then(a.To(done, "ok"))
	a.Observes(wf.Observe[bool]("x", "y", nil))

	rt := newFakeRuntime()
	rt.set("x", "y", nil, true)
	reg := wf.NewAdapters()
	if err := reg.Register(rt); err != nil {
		t.Fatal(err)
	}

	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{
		Adapters: reg,
		Defs:     []wf.Registration{{Def: d}},
	}
	var out, errOut bytes.Buffer
	if code := wf.CLI(cfg, []string{"run", "done-stdin-obs", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-obs"}, &out, &errOut); code != 0 {
		t.Fatalf("run failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"next", "r-obs", "1", "--json", "--state-dir", stateDir}, &out, &errOut); code != 0 {
		t.Fatalf("next failed (%d): %s\n%s", code, out.String(), errOut.String())
	}
	var ins []wf.Instruction
	if err := json.Unmarshal(out.Bytes(), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next parse (%v): %s", err, out.String())
	}
	u := ins[0]
	out.Reset()
	errOut.Reset()
	if code := wf.CLI(cfg, []string{"prompt", "r-obs", "--state-dir", stateDir, "--claim", u.Claim}, &out, &errOut); code != 0 {
		t.Fatalf("prompt failed (%d): %s\n%s", code, out.String(), errOut.String())
	}

	// Fixable refusal with Agent.Observes and --escalated emits only
	// JournalSubmissionRefused (zero JournalSubmitted, JournalObserved, or
	// JournalDegraded).
	before, err := wf.ReadJournal(stateDir, "r-obs")
	if err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-obs", "--state-dir", stateDir, "--claim", u.Claim, "--stdin", "--escalated", "git status: sandbox: ran"}, `{"summary":""}`)
	if code != 5 || !strings.Contains(stderr, "attempt is still open") {
		t.Fatalf("refused done --stdin = (%d, %q), want exit 5 with open attempt", code, stderr)
	}
	after, err := wf.ReadJournal(stateDir, "r-obs")
	if err != nil {
		t.Fatal(err)
	}
	delta := after[len(before):]
	if len(delta) != 1 || delta[0].Kind != wf.JournalSubmissionRefused {
		var kinds []wf.JournalKind
		for _, r := range delta {
			kinds = append(kinds, r.Kind)
		}
		t.Fatalf("fixable refusal wrote %v, want [submission_refused]", kinds)
	}
	var sr wf.SubmissionRefusedData
	if err := json.Unmarshal(delta[0].Data, &sr); err != nil {
		t.Fatal(err)
	}
	if len(sr.Reasons) == 0 || !strings.Contains(strings.Join(sr.Reasons, "; "), "summary required") || sr.Fingerprint == "" {
		t.Fatalf("submission_refused payload = %+v, want reason containing 'summary required' and non-empty fingerprint", sr)
	}

	// Valid submission records --escalated (JournalDegraded) before JournalSubmitted,
	// commits observations cleanly, ends the run, and replays with zero differences.
	code, stdout, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-obs", "--state-dir", stateDir, "--claim", u.Claim, "--stdin", "--escalated", "git status: sandbox: ran"}, `{"summary":"all good"}`)
	if code != 0 {
		t.Fatalf("valid done --stdin failed (%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	recs, err := wf.ReadJournal(stateDir, "r-obs")
	if err != nil {
		t.Fatal(err)
	}
	degradedIdx, submittedIdx, acceptedIdx := -1, -1, -1
	for i, r := range recs {
		switch r.Kind {
		case wf.JournalDegraded:
			if degradedIdx == -1 {
				degradedIdx = i
			}
		case wf.JournalSubmitted:
			submittedIdx = i
		case wf.JournalAccepted:
			acceptedIdx = i
		}
	}
	if degradedIdx == -1 || submittedIdx == -1 || acceptedIdx == -1 || !(degradedIdx < submittedIdx && submittedIdx < acceptedIdx) {
		t.Fatalf("unexpected commit order: degraded=%d submitted=%d accepted=%d", degradedIdx, submittedIdx, acceptedIdx)
	}
	rep, err := wf.Replay(recs, d, filepath.Join(stateDir, "runs", "r-obs"))
	if err != nil || rep.Stop.Kind != "ended" || len(rep.Differences) != 0 || len(rep.Stale) != 0 {
		t.Fatalf("replay = %+v err = %v", rep, err)
	}
}

func TestDoneStdinUnfixedRefusalLostSpendsRetryAndCarriesPreviousRefusal(t *testing.T) {
	type dsAsk struct{}
	type dsOut struct {
		Summary string `json:"summary"`
	}
	type dsDone struct{}
	type dsStop struct{}

	d := wf.New("done-stdin-lost")
	a := wf.NewAgent[dsAsk, dsOut](d)
	done := wf.NewTerminal[dsDone](d, wf.Success)
	stop := wf.NewTerminal[dsStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(
		wf.PromptText("Produce a non-empty summary."),
		wf.Retry[dsAsk](wf.Const(2), a.To(stop, "exhausted")),
		wf.Checkf("summary", func(o dsOut, _ wf.Ctx) error {
			if strings.TrimSpace(o.Summary) == "" {
				return errors.New("summary required")
			}
			return nil
		}),
	)
	a.Then(a.To(done, "ok"))

	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	call := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := wf.CLI(cfg, args, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	if c, o, e := call("run", "done-stdin-lost", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-lost"); c != 0 {
		t.Fatalf("run failed (%d): %s\n%s", c, o, e)
	}
	c, o, e := call("next", "r-lost", "1", "--json", "--state-dir", stateDir)
	if c != 0 {
		t.Fatalf("next 1 failed (%d): %s\n%s", c, o, e)
	}
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(o), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next 1 parse (%v): %s", err, o)
	}
	u1 := ins[0]
	if c, o, e := call("prompt", "r-lost", "--state-dir", stateDir, "--claim", u1.Claim); c != 0 {
		t.Fatalf("prompt 1 failed (%d): %s\n%s", c, o, e)
	}

	// Attempt 1 submits invalid output via done --stdin -> exit 5, attempt stays open.
	code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-lost", "--state-dir", stateDir, "--claim", u1.Claim, "--stdin"}, `{"summary":""}`)
	if code != 5 || !strings.Contains(stderr, "attempt is still open") || !strings.Contains(stderr, "summary required") {
		t.Fatalf("refused done --stdin = (%d, %q), want exit 5 with open attempt", code, stderr)
	}

	// Child dies without fixing its output -> open refusal fails attempt 1 as Refused, spending a retry (not lost for free).
	eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
		Defs:      []*wf.Def{d},
		StateRoot: stateDir,
		Workspace: ws,
		RunDir:    func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
	}).(*wf.Engine)
	if err := eng.Heartbeat("r-lost", wf.HeartbeatTarget{Name: u1.Name}, false); err != nil {
		t.Fatalf("Heartbeat(died) failed: %v", err)
	}

	recsAfterLoss, err := wf.ReadJournal(stateDir, "r-lost")
	if err != nil {
		t.Fatal(err)
	}
	var lostCount int
	var lostDegraded *wf.DegradedData
	var refusedRec *wf.JournalRecord
	var refusedData wf.RefusedData
	for i := range recsAfterLoss {
		r := &recsAfterLoss[i]
		switch r.Kind {
		case wf.JournalAttemptLost:
			lostCount++
		case wf.JournalDegraded:
			var dg wf.DegradedData
			if err := json.Unmarshal(r.Data, &dg); err == nil && dg.Kind == wf.DegradedLost {
				lostDegraded = &dg
			}
		case wf.JournalRefused:
			refusedRec = r
			if err := json.Unmarshal(r.Data, &refusedData); err != nil {
				t.Fatal(err)
			}
		}
	}
	if lostCount != 0 {
		t.Fatalf("JournalAttemptLost count = %d, want 0", lostCount)
	}
	if lostDegraded == nil || lostDegraded.Action != "failed as its open refusal" {
		t.Fatalf("DegradedLost = %+v, want Action == 'failed as its open refusal'", lostDegraded)
	}
	if refusedRec == nil || refusedRec.Class != wf.Refused || !refusedData.Submitted || !refusedData.Spent || refusedData.Fingerprint == "" || !strings.Contains(strings.Join(refusedData.Reasons, "; "), "summary required") {
		t.Fatalf("JournalRefused = (rec=%+v, data=%+v), want Class=Refused Submitted=true Spent=true with summary required", refusedRec, refusedData)
	}

	// Next instruction is Attempt 2 carrying PreviousRefusal and rendering it in the prompt.
	c, o, e = call("next", "r-lost", "1", "--json", "--state-dir", stateDir)
	if c != 0 {
		t.Fatalf("next 2 failed (%d): %s\n%s", c, o, e)
	}
	if err := json.Unmarshal([]byte(o), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next 2 parse (%v): %s", err, o)
	}
	u2 := ins[0]
	if u2.Attempt != 2 || len(u2.PreviousRefusal) == 0 || !strings.Contains(strings.Join(u2.PreviousRefusal, "; "), "summary required") {
		t.Fatalf("Attempt 2 instruction = %+v, want Attempt=2 with PreviousRefusal", u2)
	}
	if c, o, e := call("prompt", "r-lost", "--state-dir", stateDir, "--claim", u2.Claim); c != 0 {
		t.Fatalf("prompt 2 failed (%d): %s\n%s", c, o, e)
	}
	fetched2, err := eng.PromptFetch("r-lost", u2.Name, u2.Claim)
	if err != nil {
		t.Fatalf("PromptFetch 2 failed: %v", err)
	}
	if !strings.Contains(fetched2.Prompt, "Your predecessor's output was refused:") || !strings.Contains(fetched2.Prompt, "summary required") {
		t.Fatalf("Attempt 2 prompt missing predecessor refusal:\n%s", fetched2.Prompt)
	}

	// Attempt 2 succeeds -> run ends Success and wf.Replay passes with 0 Differences and 0 Stale.
	code, stdout, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-lost", "--state-dir", stateDir, "--claim", u2.Claim, "--stdin"}, `{"summary":"fixed on attempt 2"}`)
	if code != 0 {
		t.Fatalf("Attempt 2 done --stdin failed (%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	st, err := eng.Status("r-lost")
	if err != nil || st.Phase != wf.RunEnded || st.Outcome != wf.Success {
		t.Fatalf("final status = (%+v, %v), want ended Success", st, err)
	}
	finalRecs, err := wf.ReadJournal(stateDir, "r-lost")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := wf.Replay(finalRecs, d, filepath.Join(stateDir, "runs", "r-lost"))
	if err != nil || rep.Stop.Kind != "ended" || len(rep.Differences) != 0 || len(rep.Stale) != 0 {
		t.Fatalf("replay = %+v (stale=%+v) err = %v", rep, rep.Stale, err)
	}
}

func TestDoneStdinFixableRefusalDoesNotSettleUntilUnit(t *testing.T) {
	type dsAsk struct{}
	type dsOut struct {
		Summary string `json:"summary"`
	}
	type dsDone struct{}
	type dsStop struct{}

	d := wf.New("done-stdin-until")
	a := wf.NewAgent[dsAsk, dsOut](d)
	done := wf.NewTerminal[dsDone](d, wf.Success)
	stop := wf.NewTerminal[dsStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(
		wf.PromptText("Produce a non-empty summary."),
		wf.Retry[dsAsk](wf.Const(2), a.To(stop, "exhausted")),
		wf.Checkf("summary", func(o dsOut, _ wf.Ctx) error {
			if strings.TrimSpace(o.Summary) == "" {
				return errors.New("summary required")
			}
			return nil
		}),
	)
	a.Then(a.To(done, "ok"))

	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	call := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := wf.CLI(cfg, args, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	if c, o, e := call("run", "done-stdin-until", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-until"); c != 0 {
		t.Fatalf("run failed (%d): %s\n%s", c, o, e)
	}
	c, o, e := call("next", "r-until", "1", "--until-unit", "dsAsk#1", "--json", "--state-dir", stateDir)
	if c != 0 {
		t.Fatalf("next --until-unit failed (%d): %s\n%s", c, o, e)
	}
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(o), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next parse (%v): %s", err, o)
	}
	u := ins[0]
	if c, o, e := call("prompt", "r-until", "--state-dir", stateDir, "--claim", u.Claim); c != 0 {
		t.Fatalf("prompt failed (%d): %s\n%s", c, o, e)
	}

	eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
		Defs:      []*wf.Def{d},
		StateRoot: stateDir,
		Workspace: ws,
		RunDir:    func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
	}).(*wf.Engine)

	// Fixable done --stdin refusal leaves the bound unit open (Settled == false).
	code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-until", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":""}`)
	if code != 5 || !strings.Contains(stderr, "attempt is still open") {
		t.Fatalf("refused done --stdin = (%d, %q), want exit 5 with open attempt", code, stderr)
	}
	uu, err := eng.UntilUnitStatus("r-until")
	if err != nil || !uu.Bound || uu.Settled {
		t.Fatalf("UntilUnitStatus after fixable refusal = (%+v, %v), want Bound=true Settled=false", uu, err)
	}

	// Corrected done --stdin settles the bound unit with Class == Accepted.
	code, stdout, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-until", "--state-dir", stateDir, "--claim", u.Claim, "--stdin"}, `{"summary":"fixed"}`)
	if code != 0 {
		t.Fatalf("valid done --stdin failed (%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	uu, err = eng.UntilUnitStatus("r-until")
	if err != nil || !uu.Bound || !uu.Settled || uu.Class != wf.Accepted {
		t.Fatalf("UntilUnitStatus after accepted submission = (%+v, %v), want Bound=true Settled=true Class=Accepted", uu, err)
	}
}

func TestDoneStdinAttemptTwoOpenRefusalRefetchStopResumeAndReplay(t *testing.T) {
	type dsAsk struct{}
	type dsOut struct {
		Summary string `json:"summary"`
	}
	type dsDone struct{}
	type dsStop struct{}

	d := wf.New("done-stdin-refetch")
	a := wf.NewAgent[dsAsk, dsOut](d)
	done := wf.NewTerminal[dsDone](d, wf.Success)
	stop := wf.NewTerminal[dsStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	a.Spec(
		wf.PromptText("Produce a non-empty summary."),
		wf.Retry[dsAsk](wf.Const(2), a.To(stop, "exhausted")),
		wf.Checkf("summary", func(o dsOut, _ wf.Ctx) error {
			switch strings.TrimSpace(o.Summary) {
			case "":
				return errors.New("summary required")
			case "still bad":
				return errors.New("still bad on attempt 1")
			case "bad second":
				return errors.New("second failure")
			}
			return nil
		}),
	)
	a.Then(a.To(done, "ok"))

	stateDir, ws := t.TempDir(), t.TempDir()
	cfg := wf.MainConfig{Defs: []wf.Registration{{Def: d}}}
	call := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := wf.CLI(cfg, args, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	mkEng := func() *wf.Engine {
		return wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:      []*wf.Def{d},
			StateRoot: stateDir,
			Workspace: ws,
			RunDir:    func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*wf.Engine)
	}

	if c, o, e := call("run", "done-stdin-refetch", "--state-dir", stateDir, "--workspace", ws, "--run-id", "r-refetch"); c != 0 {
		t.Fatalf("run failed (%d): %s\n%s", c, o, e)
	}
	c, o, e := call("next", "r-refetch", "1", "--json", "--state-dir", stateDir)
	if c != 0 {
		t.Fatalf("next 1 failed (%d): %s\n%s", c, o, e)
	}
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(o), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next 1 parse (%v): %s", err, o)
	}
	u1 := ins[0]
	if c, o, e := call("prompt", "r-refetch", "--state-dir", stateDir, "--claim", u1.Claim); c != 0 {
		t.Fatalf("prompt 1 failed (%d): %s\n%s", c, o, e)
	}

	// Multiple open refusals on Attempt 1: latest open refusal wins if Attempt 1 is later lost,
	// and refetching Attempt 1's prompt never shows a predecessor-refusal banner.
	if code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-refetch", "--state-dir", stateDir, "--claim", u1.Claim, "--stdin"}, `{"summary":""}`); code != 5 || !strings.Contains(stderr, "summary required") {
		t.Fatalf("attempt 1 refusal 1 = (%d, %q)", code, stderr)
	}
	if code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-refetch", "--state-dir", stateDir, "--claim", u1.Claim, "--stdin"}, `{"summary":"still bad"}`); code != 5 || !strings.Contains(stderr, "still bad on attempt 1") {
		t.Fatalf("attempt 1 refusal 2 = (%d, %q)", code, stderr)
	}
	fetched1AfterOpen, err := mkEng().PromptFetch("r-refetch", u1.Name, u1.Claim)
	if err != nil {
		t.Fatalf("PromptFetch 1 after open refusal: %v", err)
	}
	if strings.Contains(fetched1AfterOpen.Prompt, "Your predecessor's output was refused:") {
		t.Fatalf("Attempt 1 prompt unexpectedly rendered predecessor refusal:\n%s", fetched1AfterOpen.Prompt)
	}

	// Lose Attempt 1 -> fails as its latest open refusal ("still bad on attempt 1").
	if err := mkEng().Heartbeat("r-refetch", wf.HeartbeatTarget{Name: u1.Name}, false); err != nil {
		t.Fatalf("Heartbeat(died) failed: %v", err)
	}

	// Attempt 2 starts with PreviousRefusal == ["summary: still bad on attempt 1"].
	c, o, e = call("next", "r-refetch", "1", "--json", "--state-dir", stateDir)
	if c != 0 {
		t.Fatalf("next 2 failed (%d): %s\n%s", c, o, e)
	}
	if err := json.Unmarshal([]byte(o), &ins); err != nil || len(ins) != 1 {
		t.Fatalf("next 2 parse (%v): %s", err, o)
	}
	u2 := ins[0]
	if u2.Attempt != 2 || !strings.Contains(strings.Join(u2.PreviousRefusal, "; "), "still bad on attempt 1") {
		t.Fatalf("Attempt 2 instruction = %+v, want Attempt=2 with latest Attempt 1 refusal", u2)
	}
	if c, o, e := call("prompt", "r-refetch", "--state-dir", stateDir, "--claim", u2.Claim); c != 0 {
		t.Fatalf("prompt 2 failed (%d): %s\n%s", c, o, e)
	}
	fetched2Initial, err := mkEng().PromptFetch("r-refetch", u2.Name, u2.Claim)
	if err != nil {
		t.Fatalf("PromptFetch 2 initial: %v", err)
	}
	if !strings.Contains(fetched2Initial.Prompt, "still bad on attempt 1") {
		t.Fatalf("Attempt 2 initial prompt missing predecessor refusal:\n%s", fetched2Initial.Prompt)
	}

	// Open refusal on Attempt 2 ("second failure"), followed by Stop + Resume across a fresh SQLite FileJournal
	// (exercising state_cache encode/decode under foldcheck), then CLI prompt refetch:
	// predecessor refusal ("still bad on attempt 1") and PromptHash must remain unchanged!
	if code, _, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-refetch", "--state-dir", stateDir, "--claim", u2.Claim, "--stdin"}, `{"summary":"bad second"}`); code != 5 || !strings.Contains(stderr, "second failure") {
		t.Fatalf("attempt 2 open refusal = (%d, %q)", code, stderr)
	}
	if err := mkEng().Stop("r-refetch", "operator check"); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := mkEng().Resume("r-refetch"); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if c, o, e := call("prompt", "r-refetch", "--state-dir", stateDir, "--claim", u2.Claim); c != 0 {
		t.Fatalf("prompt 2 refetch failed (%d): %s\n%s", c, o, e)
	}
	fetched2After, err := mkEng().PromptFetch("r-refetch", u2.Name, u2.Claim)
	if err != nil {
		t.Fatalf("PromptFetch 2 after open refusal: %v", err)
	}
	if strings.Contains(fetched2After.Prompt, "second failure") || !strings.Contains(fetched2After.Prompt, "still bad on attempt 1") {
		t.Fatalf("Attempt 2 open refusal overwrote predecessor refusal on refetch:\n%s", fetched2After.Prompt)
	}
	if fetched2After.PromptHash != fetched2Initial.PromptHash || fetched2After.PromptShapeHash != fetched2Initial.PromptShapeHash {
		t.Fatalf("Attempt 2 prompt hash mutated after open refusal: initial=(%s, %s) after=(%s, %s)",
			fetched2Initial.PromptHash, fetched2Initial.PromptShapeHash, fetched2After.PromptHash, fetched2After.PromptShapeHash)
	}

	// Attempt 2 fixes output -> run ends Success and wf.Replay passes with 0 Differences and 0 Stale.
	code, stdout, stderr := runCLIWithStdin(t, cfg, []string{"done", "r-refetch", "--state-dir", stateDir, "--claim", u2.Claim, "--stdin"}, `{"summary":"fixed on attempt 2"}`)
	if code != 0 {
		t.Fatalf("Attempt 2 done --stdin failed (%d): stdout=%q stderr=%q", code, stdout, stderr)
	}
	st, err := mkEng().Status("r-refetch")
	if err != nil || st.Phase != wf.RunEnded || st.Outcome != wf.Success {
		t.Fatalf("final status = (%+v, %v), want ended Success", st, err)
	}
	finalRecs, err := wf.ReadJournal(stateDir, "r-refetch")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := wf.Replay(finalRecs, d, filepath.Join(stateDir, "runs", "r-refetch"))
	if err != nil || rep.Stop.Kind != "ended" || len(rep.Differences) != 0 || len(rep.Stale) != 0 {
		t.Fatalf("replay = %+v (stale=%+v) err = %v", rep, rep.Stale, err)
	}
}
