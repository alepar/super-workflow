package wf_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

type dwScout struct{}
type dwMap struct{}
type dwLane struct{}
type dwDone struct{}
type dwStop struct{}
type dwOut struct {
	Summary string `json:"summary"`
}

type dwWaveProc struct {
	mu      sync.Mutex
	starts  int
	streams []string
	states  map[int]wf.HeadlessState
	onStart func(idx, pid int, argv []string, stdout string)
}

func newDWWaveProc() *dwWaveProc {
	return &dwWaveProc{states: map[int]wf.HeadlessState{}}
}

func (p *dwWaveProc) Start(argv, _ []string, _, _, stdout, _, _ string) (int, uint64, error) {
	if err := os.MkdirAll(filepath.Dir(stdout), 0o755); err != nil {
		return 0, 0, err
	}
	p.mu.Lock()
	p.starts++
	idx := p.starts
	pid := 9000 + idx
	p.streams = append(p.streams, stdout)
	p.states[pid] = wf.HeadlessRunning
	hook := p.onStart
	p.mu.Unlock()
	if hook != nil {
		hook(idx, pid, argv, stdout)
	}
	return pid, uint64(pid), nil
}

func (p *dwWaveProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st, ok := p.states[h.Pid]; ok {
		return st
	}
	return wf.HeadlessExited
}

func (p *dwWaveProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.states[h.Pid] = wf.HeadlessExited
	return nil
}

func (p *dwWaveProc) Sandboxed() string { return "" }

func dwSharedWaveDef(t *testing.T, name, family string, lanes ...string) *wf.Def {
	t.Helper()
	assets := t.TempDir()
	const tmpl = "{{#shared}}\n# Shared Role\n\nReview lane carefully.\n\n{{@contract form=types}}\n{{/shared}}\nLane: {{lane}}.\n"
	if err := os.WriteFile(filepath.Join(assets, "lane.tmpl.md"), []byte(tmpl), 0o600); err != nil {
		t.Fatal(err)
	}
	cd := wf.New("dw-item")
	rev := wf.NewAgent[dwLane, dwOut](cd)
	cok := wf.NewTerminal[dwDone](cd, wf.Success)
	cstop := wf.NewTerminal[dwStop](cd, wf.Stopped)
	cd.OnFailure(wf.Blocked, cstop)
	cd.OnFailure(wf.Unavailable, cstop)
	rev.Spec(
		wf.PromptTemplate("{assets}/lane.tmpl.md", wf.Label("lane", wf.ChildInput())),
		wf.Retry[dwLane](wf.Const(1), rev.To(cstop, "x")),
	)
	rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(family)))
	rev.Then(rev.To(cok, "ok"))
	wf.Yield(cok, func(wf.Ctx) dwOut { return dwOut{Summary: "ok"} })
	wf.Yield(cstop, func(wf.Ctx) dwOut { return dwOut{} })
	cd.Assets(assets)

	def := wf.New(name)
	fan := wf.NewMap[dwMap](def, wf.FromValues(lanes...), func(s string) string { return s }, wf.Typed[string, dwOut](cd))
	done := wf.NewTerminal[dwDone](def, wf.Success)
	stop := wf.NewTerminal[dwStop](def, wf.Stopped)
	def.OnFailure(wf.Blocked, stop)
	def.OnFailure(wf.Unavailable, stop)
	fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
	def.Assets(assets)
	if ps := def.Lint(); len(ps) != 0 {
		t.Fatalf("Lint(%s): %v", name, ps)
	}
	return def
}

func dwStubBins(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\necho 1.6.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestDriveWaveWarmUpHoldOnFirstResponseEvent(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	bin := dwStubBins(t)

	t.Run("claude shared wave holds across init and releases siblings on first assistant event", func(t *testing.T) {
		stateDir, ws := t.TempDir(), t.TempDir()
		def := dwSharedWaveDef(t, "dw-claude-shared", "claude", "a", "b", "c")
		proc := newDWWaveProc()
		var events []string
		proc.onStart = func(idx, _ int, _ []string, _ string) {
			events = append(events, "start")
			_ = idx
		}
		eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-cl-wave",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := eng.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var sleeps int
		var drvOut bytes.Buffer
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "c1"},
			Environ:     []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/cl"},
			SingleShot:  true,
			ForkMin:     0, // --seed-fork=false
			Stagger:     wf.DefaultDriveStagger,
			Out:         &drvOut,
			Sleep: func(w time.Duration) {
				sleeps++
				events = append(events, "sleep")
				if proc.starts != 1 {
					t.Errorf("sleep %d happened with %d starts, want only child 1 running", sleeps, proc.starts)
				}
				switch sleeps {
				case 1:
					// Poll 1: init event only — siblings must remain held!
					_ = os.WriteFile(proc.streams[0], []byte(`{"type":"system","subtype":"init","session_id":"s1"}`+"\n"), 0o600)
				case 2:
					// Poll 2: first assistant event — siblings 2 and 3 must launch immediately!
					_ = os.WriteFile(proc.streams[0], []byte(
						`{"type":"system","subtype":"init","session_id":"s1"}`+"\n"+
							`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"ok"}]}}`+"\n",
					), 0o600)
				}
				_ = w
			},
		}
		if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
			t.Fatalf("Step = (%v, %v)", st, err)
		}
		if proc.starts != 3 || sleeps != 2 {
			t.Fatalf("starts=%d sleeps=%d, want 3 starts and 2 poll sleeps (events=%v)", proc.starts, sleeps, events)
		}
		wantOrder := "start,sleep,sleep,start,start"
		if got := strings.Join(events, ","); got != wantOrder {
			t.Fatalf("event order = %q, want %q", got, wantOrder)
		}
	})

	t.Run("codex and agy inline shared waves hold via SharedPrefix while keeping journal Shared empty", func(t *testing.T) {
		for _, tc := range []struct {
			harness   string
			coord     string
			modelMap  map[string]string
			initLine  string
			readyLine string
		}{
			{
				harness:   "codex",
				coord:     "claude",
				initLine:  `{"type":"thread.started","thread_id":"t1"}` + "\n" + `{"type":"turn.started"}` + "\n",
				readyLine: `{"type":"item.started","item":{"id":"i0","type":"reasoning","text":""}}` + "\n",
			},
			{
				harness:   "agy",
				coord:     "claude",
				modelMap:  map[string]string{"agy.top": "gemini-4-carbon-high"},
				initLine:  `{"event":"init","init":{"model":"gemini-4-carbon-high"}}` + "\n",
				readyLine: `{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"thinking"}}` + "\n",
			},
		} {
			t.Run(tc.harness, func(t *testing.T) {
				stateDir, ws := t.TempDir(), t.TempDir()
				def := dwSharedWaveDef(t, "dw-inline-"+tc.harness, tc.harness, "x", "y", "z")
				proc := newDWWaveProc()
				var events []string
				proc.onStart = func(int, int, []string, string) {
					events = append(events, "start")
				}
				eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{def},
					RunID:           wf.RunID("r-in-" + tc.harness),
					StateRoot:       stateDir,
					Workspace:       ws,
					Harness:         tc.coord,
					ModelMap:        tc.modelMap,
					HeadlessProcess: proc,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
				}).(*wf.Engine)
				run, err := eng.Run(def, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				var sleeps int
				drv := &wf.RunDriver{
					Run:         run,
					Coordinator: wf.Coordinator{Harness: tc.coord, Session: "c-in"},
					Environ:     []string{"PATH=" + bin},
					SingleShot:  true,
					ForkMin:     0,
					Stagger:     wf.DefaultDriveStagger,
					Out:         &bytes.Buffer{},
					Sleep: func(time.Duration) {
						sleeps++
						events = append(events, "sleep")
						if sleeps == 1 {
							_ = os.WriteFile(proc.streams[0], []byte(tc.initLine), 0o600)
						} else if sleeps == 2 {
							_ = os.WriteFile(proc.streams[0], []byte(tc.initLine+tc.readyLine), 0o600)
						}
					},
				}
				if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
					t.Fatalf("Step = (%v, %v)", st, err)
				}
				if got := strings.Join(events, ","); got != "start,sleep,sleep,start,start" {
					t.Fatalf("event order = %q, want start,sleep,sleep,start,start", got)
				}
				// Verify HeadlessStartedData.Shared stays empty for inline launches.
				recs, err := wf.ReadJournal(stateDir, run)
				if err != nil {
					t.Fatal(err)
				}
				for _, rec := range recs {
					if rec.Kind != wf.JournalHeadlessStarted {
						continue
					}
					var hs wf.HeadlessStartedData
					if err := json.Unmarshal(rec.Data, &hs); err != nil {
						t.Fatal(err)
					}
					if hs.Shared != "" {
						t.Fatalf("inline %s HeadlessStartedData.Shared = %q, want empty", tc.harness, hs.Shared)
					}
				}
			})
		}
	})

	t.Run("direct ForkFrom cross-model wave without bridge warms child 1 before child 2", func(t *testing.T) {
		stateDir, ws := t.TempDir(), t.TempDir()
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "scout.tmpl.md"), []byte("Scout.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}Delta {{item}}{{else}}Full {{item}}{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New("dw-fork-item")
		rev := wf.NewAgent[dwLane, dwOut](cd)
		cok := wf.NewTerminal[dwDone](cd, wf.Success)
		cstop := wf.NewTerminal[dwStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(
			wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked(), wf.Label("item", wf.ChildInput())),
			wf.Retry[dwLane](wf.Const(1), rev.To(cstop, "x")),
		)
		// Cross-model relative to TierTop scout: N=2 < DefaultForkMin (3), so no bridge is seeded!
		rev.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("claude")))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) dwOut { return dwOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) dwOut { return dwOut{} })
		cd.Assets(assets)

		def := wf.New("dw-fork-direct")
		scout := wf.NewAgent[dwScout, dwOut](def)
		fan := wf.NewMap[dwMap](def, wf.FromValues("l1", "l2"), func(s string) string { return s }, wf.Typed[string, dwOut](cd))
		done := wf.NewTerminal[dwDone](def, wf.Success)
		stop := wf.NewTerminal[dwStop](def, wf.Stopped)
		def.OnFailure(wf.Blocked, stop)
		def.OnFailure(wf.Unavailable, stop)
		scout.Spec(wf.PromptTemplate("{assets}/scout.tmpl.md"), wf.Retry[dwScout](wf.Const(1), scout.To(stop, "x")))
		scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		scout.Then(scout.To(fan, "to-fan"))
		fan.Dispatch(wf.ForkFrom(scout))
		fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
		def.Assets(assets)
		if ps := def.Lint(); len(ps) != 0 {
			t.Fatalf("Lint: %v", ps)
		}

		proc := newDWWaveProc()
		var events []string
		proc.onStart = func(idx, pid int, _ []string, stdout string) {
			events = append(events, "start")
			if idx == 1 {
				// Scout completes immediately.
				_ = os.WriteFile(stdout, []byte(`{"type":"system","subtype":"init","session_id":"scout-s"}`+"\n"+`{"type":"result","subtype":"success","is_error":false}`+"\n"), 0o600)
				proc.mu.Lock()
				proc.states[pid] = wf.HeadlessExited
				proc.mu.Unlock()
			}
		}

		eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-fork-wave",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := eng.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var sleeps int
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "c-fk"},
			Environ:     []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/cl"},
			SingleShot:  true,
			ForkMin:     wf.DefaultForkMin, // 3 > 2, so direct cross-model fork without bridge
			Stagger:     wf.DefaultDriveStagger,
			Out:         &bytes.Buffer{},
			Sleep: func(time.Duration) {
				sleeps++
				events = append(events, "sleep")
				if sleeps == 1 {
					_ = os.WriteFile(proc.streams[1], []byte(`{"type":"system","subtype":"init"}`+"\n"), 0o600)
				} else if sleeps == 2 {
					_ = os.WriteFile(proc.streams[1], []byte(
						`{"type":"system","subtype":"init"}`+"\n"+
							`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"Working."}]}}`+"\n",
					), 0o600)
				}
			},
		}

		// Step 1: singleton scout — zero sleeps.
		if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
			t.Fatalf("scout Step = (%v, %v)", st, err)
		}
		if sleeps != 0 {
			t.Fatalf("singleton scout slept %d times, want 0", sleeps)
		}
		if _, err := eng.Done(run, "dwScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"scout"}`)}); err != nil {
			t.Fatal(err)
		}

		// Step 2: 2 direct ForkFrom children — child 1 holds until assistant event, then child 2 starts.
		events = nil
		if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
			t.Fatalf("fan Step = (%v, %v)", st, err)
		}
		if got := strings.Join(events, ","); got != "start,sleep,sleep,start" {
			t.Fatalf("direct ForkFrom wave events = %q, want start,sleep,sleep,start", got)
		}
	})

	t.Run("completed SeedShared wave launches all siblings with zero hold sleeps", func(t *testing.T) {
		stateDir, ws := t.TempDir(), t.TempDir()
		def := dwSharedWaveDef(t, "dw-seeded", "claude", "a", "b", "c")
		proc := newDWWaveProc()
		proc.onStart = func(idx, pid int, _ []string, stdout string) {
			if idx == 1 {
				// Seed launch completes cleanly in 2 guarded turns.
				_ = os.WriteFile(stdout, []byte(sdSeedReady), 0o600)
				proc.mu.Lock()
				proc.states[pid] = wf.HeadlessExited
				proc.mu.Unlock()
			}
		}
		eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-seeded-wave",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := eng.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var sleeps int
		var drvOut bytes.Buffer
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "c-sd"},
			Environ:     []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/cl"},
			SingleShot:  true,
			ForkMin:     3,
			Stagger:     wf.DefaultDriveStagger,
			Out:         &drvOut,
			Sleep:       func(time.Duration) { sleeps++ },
		}
		if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
			t.Fatalf("Step = (%v, %v)", st, err)
		}
		// 1 seed + 3 forked children = 4 starts, 0 hold sleeps!
		if proc.starts != 4 || sleeps != 0 || !strings.Contains(drvOut.String(), "seeded 1 shared prompt part(s)") {
			t.Fatalf("starts=%d sleeps=%d, want 4 starts and 0 sleeps:\n%s", proc.starts, sleeps, drvOut.String())
		}
	})

	t.Run("Ctx cancellation mid-hold stops Step and preserves unspawned siblings for resume", func(t *testing.T) {
		stateDir, ws := t.TempDir(), t.TempDir()
		def := dwSharedWaveDef(t, "dw-ctx-cancel", "claude", "a", "b", "c")
		proc := newDWWaveProc()
		eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-ctx-wave",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := eng.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var sleeps int
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "c-ctx"},
			Environ:     []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/cl"},
			SingleShot:  true,
			ForkMin:     0,
			Stagger:     wf.DefaultDriveStagger,
			Ctx:         ctx,
			Out:         &bytes.Buffer{},
			Sleep: func(time.Duration) {
				sleeps++
				cancel()
			},
		}
		if _, err := drv.Step(eng); err == nil {
			t.Fatal("Step with cancelled Ctx returned nil error")
		}
		if proc.starts != 1 || sleeps != 1 {
			t.Fatalf("after cancel: starts=%d sleeps=%d, want 1 start and 1 sleep", proc.starts, sleeps)
		}
		// Child 1 emits its first response while driver was paused/cancelled;
		// resuming with nil Ctx launches the 2 pending siblings with 0 sleeps.
		_ = os.WriteFile(proc.streams[0], []byte(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"ready"}]}}`+"\n"), 0o600)
		drv.Ctx = nil
		sleeps = 0
		if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
			t.Fatalf("resumed Step = (%v, %v)", st, err)
		}
		if proc.starts != 3 || sleeps != 0 {
			t.Fatalf("after resume: starts=%d sleeps=%d, want 3 total starts and 0 sleeps", proc.starts, sleeps)
		}
	})

	t.Run("resumed Step after Ctx cancellation awaits still-cold child 1 before spawning child 2", func(t *testing.T) {
		stateDir, ws := t.TempDir(), t.TempDir()
		def := dwSharedWaveDef(t, "dw-ctx-cold-resume", "claude", "a", "b", "c")
		proc := newDWWaveProc()
		var events []string
		proc.onStart = func(int, int, []string, string) {
			events = append(events, "start")
		}
		eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-ctx-cold",
			StateRoot:       stateDir,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := eng.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var step1Sleeps int
		drv := &wf.RunDriver{
			Run:         run,
			Coordinator: wf.Coordinator{Harness: "codex", Session: "c-ctx-cold"},
			Environ:     []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/cl"},
			SingleShot:  true,
			ForkMin:     0,
			Stagger:     wf.DefaultDriveStagger,
			Ctx:         ctx,
			Out:         &bytes.Buffer{},
			Sleep: func(time.Duration) {
				step1Sleeps++
				events = append(events, "sleep")
				cancel()
			},
		}
		if _, err := drv.Step(eng); err == nil {
			t.Fatal("Step 1 with cancelled Ctx returned nil error")
		}
		if proc.starts != 1 || step1Sleeps != 1 {
			t.Fatalf("after Step 1 cancel: starts=%d sleeps=%d, want 1 start and 1 sleep", proc.starts, step1Sleeps)
		}

		// Resume Step 2 while child 1 is STILL cold: child 2 must NOT start
		// until child 1 emits its first stream_event response!
		events = nil
		var step2Sleeps int
		drv.Ctx = nil
		drv.Sleep = func(time.Duration) {
			step2Sleeps++
			events = append(events, "sleep")
			if proc.starts != 1 {
				t.Errorf("Step 2 sleep %d ran with proc.starts=%d; child 2 started before child 1 warmed", step2Sleeps, proc.starts)
			}
			switch step2Sleeps {
			case 1:
				// Poll 1: init only — child 2 must remain unspawned.
				_ = os.WriteFile(proc.streams[0], []byte(`{"type":"system","subtype":"init","session_id":"s-c1"}`+"\n"), 0o600)
			case 2:
				// Poll 2: first partial stream_event — child 2 and child 3 now launch!
				_ = os.WriteFile(proc.streams[0], []byte(
					`{"type":"system","subtype":"init","session_id":"s-c1"}`+"\n"+
						`{"type":"stream_event","event":{"type":"message_start"}}`+"\n",
				), 0o600)
			}
		}
		if st, err := drv.Step(eng); err != nil || st != wf.DriveGoing {
			t.Fatalf("resumed Step 2 = (%v, %v)", st, err)
		}
		if proc.starts != 3 || step2Sleeps != 2 {
			t.Fatalf("after Step 2: starts=%d sleeps=%d, want 3 starts and 2 sleeps (events=%v)", proc.starts, step2Sleeps, events)
		}
		if got := strings.Join(events, ","); got != "sleep,sleep,start,start" {
			t.Fatalf("Step 2 event order = %q, want sleep,sleep,start,start (await child 1 before spawning child 2)", got)
		}
	})
}

func dwDistinctWaveDef(t *testing.T, name, family string, lanes ...string) *wf.Def {
	t.Helper()
	assets := t.TempDir()
	def := wf.New(name)
	var nodes []wf.NodeSpec
	fan := wf.NewSpawnGraph[dwMap](def, func(wf.Ctx) (wf.GraphSpec, error) {
		return wf.GraphSpec{Nodes: nodes}, nil
	})
	for _, lane := range lanes {
		tmpl := "{{#shared}}\n# Shared Role\n\nReview lane " + lane + " carefully.\n\n{{@contract form=types}}\n{{/shared}}\nLane: {{lane}}.\n"
		asset := lane + ".tmpl.md"
		if err := os.WriteFile(filepath.Join(assets, asset), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		cd := wf.New("dw-item-" + lane)
		rev := wf.NewAgent[dwLane, dwOut](cd)
		cok := wf.NewTerminal[dwDone](cd, wf.Success)
		cstop := wf.NewTerminal[dwStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		rev.Spec(
			wf.PromptTemplate("{assets}/"+asset, wf.Label("lane", wf.ChildInput())),
			wf.Retry[dwLane](wf.Const(1), rev.To(cstop, "x")),
		)
		rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(family)))
		rev.Then(rev.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) dwOut { return dwOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) dwOut { return dwOut{} })
		cd.Assets(assets)
		fan.Template(lane, wf.Typed[string, dwOut](cd).Def())
		nodes = append(nodes, wf.NodeSpec{ID: lane, Template: lane, Input: lane})
	}
	fan.Bounds(wf.GraphBounds{MaxNodes: 8, MaxDepth: 2})
	done := wf.NewTerminal[dwDone](def, wf.Success)
	stop := wf.NewTerminal[dwStop](def, wf.Stopped)
	def.OnFailure(wf.Blocked, stop)
	def.OnFailure(wf.Unavailable, stop)
	fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
	def.Assets(assets)
	if ps := def.Lint(); len(ps) != 0 {
		t.Fatalf("Lint(%s): %v", name, ps)
	}
	return def
}

func TestCoordinatorDistinctWaveDoesNotHold(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	bin := dwStubBins(t)
	stateDir, ws := t.TempDir(), t.TempDir()
	def := dwDistinctWaveDef(t, "review-distinct", "claude", "a", "b", "c")
	proc := newDWWaveProc()
	eng := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{def},
		RunID:           "review-distinct",
		StateRoot:       stateDir,
		Workspace:       ws,
		Harness:         "codex",
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := eng.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sleeps := 0
	drv := &wf.RunDriver{
		Run:         run,
		Coordinator: wf.Coordinator{Harness: "codex", Session: "review"},
		Environ:     []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/cl"},
		SingleShot:  true,
		ForkMin:     0,
		Stagger:     wf.DefaultDriveStagger,
		Out:         &bytes.Buffer{},
		Sleep:       func(time.Duration) { sleeps++ },
	}
	if _, err := drv.Step(eng); err != nil {
		t.Fatal(err)
	}
	recs, err := wf.ReadJournal(stateDir, run)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, rec := range recs {
		if rec.Kind == wf.JournalHeadlessStarted {
			var hs wf.HeadlessStartedData
			if err := json.Unmarshal(rec.Data, &hs); err != nil {
				t.Fatal(err)
			}
			if hs.Pid != 0 {
				seen[hs.Shared] = true
			}
		}
	}
	if len(seen) != 3 || seen[""] {
		t.Fatalf("expected 3 distinct shared digests, got %v", seen)
	}
	if sleeps != 0 {
		t.Fatalf("distinct shared digests %v nevertheless waited %d poll intervals", seen, sleeps)
	}
}
