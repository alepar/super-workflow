package wf_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// drive coordinates a run as a program, from a terminal with no harness of
// its own: under run --headless every agent unit is a headless child, the
// state that names no family on the harness the flag names. It starts the
// child with its whole prompt, follows the run to its end and exits 0.
func TestDriveRunsAHeadlessRunToItsEnd(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	t.Setenv("WF_TEST_FAKE_MODE", "single")
	e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "claude")
	out := e.must("drive", "r1", "--poll", "100ms")
	for _, want := range []string{"started clAsk#1 on claude: pid ", "  clAsk#1  running  on claude (pid ", "units: 1 done", "ended: success at "} {
		if !strings.Contains(out, want) {
			t.Errorf("drive's output lacks %q:\n%s", want, out)
		}
	}
	argv, _ := e.fake("claude")
	if got := strings.Join(argv, " "); !strings.Contains(got, "-p") || !strings.Contains(got, "--permission-mode dontAsk") {
		t.Errorf("the child was not the claude headless launch: %s", got)
	}
	if j := e.journal(); !strings.Contains(j, `"SingleShot":true`) || !strings.Contains(j, `"Outcome":"success"`) {
		t.Error("the journal lacks the single-shot launch or the success")
	}
	// Driven again, an ended run says so and changes nothing.
	if out := e.must("drive", "r1", "--poll", "100ms"); !strings.Contains(out, "ended: success at ") {
		t.Errorf("a second drive of the ended run: %s", out)
	}
}

// A child that ends without reporting is restarted. The engine bounds the
// restarts (a unit lost too often fails), and that failure's offer is a
// judgment: drive stops with exit 10 and leaves it, intact, for a person.
// tail reads where a child was from its own stream.
func TestDriveRestartsAnEndedChildThenLeavesItToAPerson(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	t.Setenv("WF_TEST_FAKE_MODE", "exit-before")
	t.Setenv("WF_TEST_FAKE_STREAM", `{"type":"assistant","message":{"content":[{"type":"text","text":"Looking around."}]}}`+"\n"+
		`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed"}`+"\n")
	e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "claude")
	code, out, errs := e.call("drive", "r1", "--poll", "100ms", "--once")
	if code != 0 || !strings.Contains(out, "started clAsk#1 on claude") {
		t.Fatalf("drive --once exited %d:\n%.2000s%.2000s", code, out, errs)
	}
	// The child is gone at once: its stream is there for tail.
	var tail string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if tail = e.must("tail", "r1", "clAsk#1"); strings.Contains(tail, "turn-ended") {
			break
		}
	}
	for _, want := range []string{"clAsk#1: ", " on claude (pid ", "stream: ", "last message: Looking around.", "its CLI reported the turn's end: turn-ended (success completed)"} {
		if !strings.Contains(tail, want) {
			t.Errorf("tail lacks %q:\n%s", want, tail)
		}
	}
	var ut wf.UnitTail
	if err := json.Unmarshal([]byte(e.must("tail", "r1", "clAsk#1", "--json")), &ut); err != nil || ut.Unit != "clAsk#1" || ut.Ended != "turn-ended" || ut.LastMessage != "Looking around." || ut.Stream == "" {
		t.Errorf("tail --json: %+v %v", ut, err)
	}
	if code, _, errs := e.call("tail", "r1", "nope"); code == 0 || !strings.Contains(errs, "has no unit nope") {
		t.Errorf("tail of an unknown unit (%d): %.500s", code, errs)
	}
	code, out, errs = e.call("drive", "r1", "--poll", "100ms")
	if code != 10 {
		t.Fatalf("drive exited %d, want 10 (paused):\n%.3000s%.2000s", code, out, errs)
	}
	if n := strings.Count(out, "restart clAsk#"); n < 2 {
		t.Errorf("drive restarted the unit %d times, want several:\n%.3000s", n, out)
	}
	for _, want := range []string{"paused at the recovery of clAsk", ": its recovery is a judgment on the failure's cause. Answer it, then run this command again.", "To give up, run:"} {
		if !strings.Contains(out, want) {
			t.Errorf("drive's output lacks %q:\n%.3000s", want, out)
		}
	}
	if j := e.journal(); strings.Contains(j, `"run_ended"`) {
		t.Error("the run ended; its offer was to be left open")
	}
}

// A child whose own CLI says a usage limit refused its turn is not
// restarted: drive stops at once and says when the limit resets.
func TestDriveDoesNotRestartIntoAUsageLimit(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	t.Setenv("WF_TEST_FAKE_MODE", "exit-before")
	t.Setenv("WF_TEST_FAKE_STREAM", `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796731200}}`+"\n"+
		`{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error"}`+"\n")
	e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "claude")
	code, out, errs := e.call("drive", "r1", "--poll", "100ms")
	if code != 10 || strings.Contains(out, "restart clAsk#1") {
		t.Fatalf("drive exited %d, want 10 with no restart:\n%.2000s%.2000s", code, out, errs)
	}
	if want := "paused at the recovery of clAsk#1: its harness's usage limit refused the turn; the limit resets at 2026-12-08T12:00:00Z."; !strings.Contains(out, want) {
		t.Errorf("drive's output lacks %q:\n%s", want, out)
	}
}

// A run that was not started with --headless offers its units as the
// coordinator's own subagents. A driver has none: it says so and stops,
// starting nothing.
func TestDriveStopsAtAUnitThatIsNotHeadless(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws)
	code, out, errs := e.call("drive", "r1", "--poll", "100ms")
	if code != 10 || !strings.Contains(out, "start the run with --headless <harness>") {
		t.Fatalf("drive exited %d:\n%.2000s%.2000s", code, out, errs)
	}
	if j := e.journal(); strings.Contains(j, `"headless_started"`) {
		t.Error("drive started a child for a unit that is not headless")
	}
}

// Under run --headless a family that is the coordinator's own harness is
// still a headless child, and "other" is the other family of the harness
// the flag names, whoever coordinates.
func TestRunHeadlessMakesEveryUnitAHeadlessChild(t *testing.T) {
	e := newHeadlessE2E(t, "claude")
	t.Setenv("WF_TEST_FAKE_MODE", "single")
	e.must("run", "family-claude", "--run-id", "r1", "--workspace", e.ws, "--headless", "claude")
	claim, _ := e.offer("claude") // a claude coordinator, a claude child: not its own subagent
	e.must("spawn", "r1", "--claim", claim, "--single-shot")
	if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
		t.Fatal("the run did not end in success")
	}
	e2 := newHeadlessE2E(t, "generic")
	e2.must("run", "family-other", "--run-id", "r1", "--workspace", e2.ws, "--headless", "claude")
	e2.offer("codex") // claude's other family
}

func TestRenderDriveStatus(t *testing.T) {
	rs := wf.RunStatus{Units: []wf.UnitStatus{
		{Name: "scout#1", State: "running", Harness: "claude", Pid: 7, Stream: "/s/1.stdout"},
		{Name: "scout#2", State: "running", Attempt: 2, Harness: "codex", Pid: 8, Stream: "/s/2.stdout"},
		{Name: "scout#3", State: "handed", Harness: "claude"},
		{Name: "judge#1", State: "done"},
		{Name: "later", State: "future"},
	}}
	got := wf.RenderDriveStatus(rs, func(u wf.UnitStatus) hn.HeadlessReading {
		if u.Name == "scout#1" {
			return hn.HeadlessReading{LastTool: "Bash go test", LastMessage: "Testing."}
		}
		return hn.HeadlessReading{LastMessage: "Reading\x1b[31m."}
	})
	want := "  scout#1  running  on claude (pid 7)  tool: Bash go test\n" +
		"  scout#2  running  attempt 2  on codex (pid 8)  said: Reading\\x1b[31m.\n" +
		"  scout#3  handed  on claude\n" +
		"units: 2 running, 1 handed, 1 done\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// A gate the run's starter delegated is answered by drive with that
// answer. A gate nobody delegated, and a gate the definition reserves for a
// person whatever was delegated, stop it with exit 10 and the question.
func TestDriveAnswersOnlyADelegatedGate(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	e.must("run", "gate-answerable", "--run-id", "r1", "--workspace", e.ws, "--delegate", "drGate=yes")
	out := e.must("drive", "r1", "--poll", "100ms")
	if !strings.Contains(out, "answered drGate: yes (delegated)") || !strings.Contains(out, "ended: success at drYes") {
		t.Fatalf("drive did not answer the delegated gate:\n%.2000s", out)
	}
	for def, args := range map[string][]string{"gate-answerable": nil, "gate-cli": {"--delegate", "clGate=no"}} {
		e := newHeadlessE2E(t, "generic")
		e.must(append([]string{"run", def, "--run-id", "r1", "--workspace", e.ws}, args...)...)
		code, out, errs := e.call("drive", "r1", "--poll", "100ms")
		if code != 10 || !strings.Contains(out, "paused at ") || !strings.Contains(out, "Proceed?") || strings.Contains(out, "answered ") {
			t.Errorf("%s: drive exited %d, want 10 with the question and no answer:\n%.2000s%.1000s", def, code, out, errs)
		}
		if j := e.journal(); strings.Contains(j, `"run_ended"`) {
			t.Errorf("%s: the run ended", def)
		}
	}
}

func TestDriveStatusAndTailUseTailWindowWhileUsageReadsFullStream(t *testing.T) {
	stateDir := t.TempDir()
	ws := t.TempDir()
	j := wf.FileJournal(stateDir)
	d := singleStepHeadlessDef("drive-tail-window", "claude").Labels("worker")
	p := newStreamProc()
	opts := wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-tail",
		StateRoot:       stateDir,
		Workspace:       ws,
		Harness:         "codex",
		HeadlessProcess: p,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
	}
	eng := wf.NewEngine(j, wf.NewAdapters(), opts).(*wf.Engine)
	run, err := eng.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var driveOut bytes.Buffer
	drv := &wf.RunDriver{
		Run:         run,
		Coordinator: wf.Coordinator{Harness: "codex", Session: "coord-tail"},
		SingleShot:  true,
		Out:         &driveOut,
	}
	state, err := drv.Step(eng)
	if err != nil || state != wf.DriveGoing {
		t.Fatalf("first Step = (%v, %v), want DriveGoing", state, err)
	}

	rs, err := eng.Status(run)
	if err != nil || len(rs.Units) != 1 || rs.Units[0].Stream == "" {
		t.Fatalf("Status = %+v, %v", rs, err)
	}
	unit := rs.Units[0]

	// Write a >300 KiB multi-turn stream with an early byte-0 init model,
	// early text message and turn-1 result usage/cost, >300 KiB of user
	// tool_result padding, and a recent tool-only assistant event in the last
	// 256 KiB tail window.
	padLine := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + strings.Repeat("z", 4096) + `"}]}}`
	var lines []string
	lines = append(lines,
		`{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Early byte-0 message."}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":400,"cache_creation_input_tokens":100,"cache_read_input_tokens":2000,"output_tokens":50},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.09}}}`,
	)
	for range 85 {
		lines = append(lines, padLine)
	}
	lines = append(lines, `{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`)
	if err := os.WriteFile(unit.Stream, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Step polls active status via ReadTailStream and renders the tail tool call.
	driveOut.Reset()
	state, err = drv.Step(eng)
	if err != nil || state != wf.DriveGoing {
		t.Fatalf("poll Step = (%v, %v), want DriveGoing", state, err)
	}
	if got := driveOut.String(); !strings.Contains(got, `tool: Bash {"command":"go test ./..."}`) {
		t.Fatalf("RunDriver status missing tail tool call:\n%s", got)
	}

	// wf tail --json also uses ReadTailStream (256 KiB tail window: LastTool from tail,
	// LastMessage empty because the only assistant text was >300 KiB earlier).
	cfg := clConfig()
	cfg.Defs = append(cfg.Defs, wf.Registration{Def: d})
	var tailOut, tailErr bytes.Buffer
	if code := wf.CLIWithEnv(cfg, []string{"tail", string(run), unit.Name, "--json", "--state-dir", stateDir}, &tailOut, &tailErr, func(string) string { return "" }); code != 0 {
		t.Fatalf("wf tail exited %d: %s%s", code, tailOut.String(), tailErr.String())
	}
	var ut wf.UnitTail
	if err := json.Unmarshal(tailOut.Bytes(), &ut); err != nil {
		t.Fatal(err)
	}
	if ut.LastTool != `Bash {"command":"go test ./..."}` || ut.LastMessage != "" {
		t.Fatalf("UnitTail from >300KiB stream = %+v, want tail LastTool and empty LastMessage", ut)
	}

	// Appending a >256 KiB tool_result line pushes the recent tool_use outside
	// the 256 KiB tail window; ReadTailStream must fall back so neither
	// RunDriver.status nor wf tail --json erases LastTool or LastMessage.
	fHuge, err := os.OpenFile(unit.Stream, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fHuge.WriteString(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` + strings.Repeat("x", 300<<10) + `"}]}}` + "\n"); err != nil {
		fHuge.Close()
		t.Fatal(err)
	}
	fHuge.Close()

	driveOut.Reset()
	state, err = drv.Step(eng)
	if err != nil || state != wf.DriveGoing {
		t.Fatalf("poll Step after huge tool_result = (%v, %v), want DriveGoing", state, err)
	}
	if got := driveOut.String(); got != "" {
		t.Fatalf("RunDriver status changed (erased LastTool) after >256KiB tool_result:\n%s", got)
	}

	tailOut.Reset()
	tailErr.Reset()
	if code := wf.CLIWithEnv(cfg, []string{"tail", string(run), unit.Name, "--json", "--state-dir", stateDir}, &tailOut, &tailErr, func(string) string { return "" }); code != 0 {
		t.Fatalf("wf tail after huge tool_result exited %d: %s%s", code, tailOut.String(), tailErr.String())
	}
	var utHuge wf.UnitTail
	if err := json.Unmarshal(tailOut.Bytes(), &utHuge); err != nil {
		t.Fatal(err)
	}
	if utHuge.LastTool != `Bash {"command":"go test ./..."}` || utHuge.LastMessage != "Early byte-0 message." {
		t.Fatalf("UnitTail after >256KiB tool_result = %+v, want preserved LastTool and LastMessage", utHuge)
	}

	// Append turn-2 completion, finish the unit, and verify Engine.Usage still
	// reads from byte 0 (preserving byte-0 model and turn-1 + turn-2 tokens/cost).
	f, err := os.OpenFile(unit.Stream, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","usage":{"input_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":2500,"output_tokens":30},"model_usage_since_last_result":{"claude-sonnet-4-6":{"costUSD":0.03}}}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	recs, err := wf.ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	var claim string
	for _, r := range recs {
		if r.Kind != wf.JournalHandedOut {
			continue
		}
		var hd wf.HandedOutData
		if err := json.Unmarshal(r.Data, &hd); err != nil {
			t.Fatal(err)
		}
		claim = hd.Token
	}
	if unit.State == "handed" {
		if _, err := eng.PromptClaim(run, unit.Name, claim); err != nil {
			t.Fatal(err)
		}
	}
	p.live[unit.Pid] = false
	if _, err := eng.Done(run, unit.Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}

	rep, err := eng.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total.TotalTokens != 680 || !rep.Total.CostReported || len(rep.Units) != 1 || rep.Units[0].Model != "claude-sonnet-4-6" {
		t.Fatalf("Engine.Usage lost byte-0 stream telemetry: %+v", rep)
	}
	if diff := rep.Total.CostUSD - 0.12; diff < -1e-9 || diff > 1e-9 {
		t.Fatalf("Total.CostUSD = %v, want 0.12", rep.Total.CostUSD)
	}
}
