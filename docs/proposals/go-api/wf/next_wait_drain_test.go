package wf_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type controlledDrainProc struct {
	mu      sync.Mutex
	nextPid int
	live    map[int]bool
	outs    map[int]string
}

func newControlledDrainProc() *controlledDrainProc {
	return &controlledDrainProc{
		nextPid: 4000,
		live:    map[int]bool{},
		outs:    map[int]string{},
	}
}

func (p *controlledDrainProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextPid++
	pid := p.nextPid
	p.live[pid] = true
	p.outs[pid] = outFile
	return pid, uint64(pid), nil
}

func (p *controlledDrainProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live[h.Pid] {
		return wf.HeadlessRunning
	}
	return wf.HeadlessExited
}

func (p *controlledDrainProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	p.live[h.Pid] = false
	p.mu.Unlock()
	return nil
}

func (p *controlledDrainProc) Sandboxed() string { return "" }

func (p *controlledDrainProc) finish(pid int, stream string) {
	p.mu.Lock()
	out := p.outs[pid]
	p.mu.Unlock()
	if stream != "" {
		_ = os.WriteFile(out, []byte(stream), 0o600)
	}
	p.mu.Lock()
	p.live[pid] = false
	p.mu.Unlock()
}

func stopHeadlessSupervisors(e *headlessE2E) {
	killStarted(e.journal())
	statuses, _ := filepath.Glob(filepath.Join(e.state, "child-logs", "*", "*.status"))
	for _, st := range statuses {
		_ = os.WriteFile(st+".stop", nil, 0o600)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allQuiet := true
		for _, st := range statuses {
			raw, err := os.ReadFile(st)
			if err == nil && !strings.Contains(string(raw), `"Quiet":true`) {
				allQuiet = false
				break
			}
		}
		if allQuiet {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestNextWaitCLITerminalDrainRespectsToolLimitAndTimeout(t *testing.T) {
	installSlowExitCodex := func(t *testing.T, e *headlessE2E, preDoneSleep, postDoneSleep string) {
		t.Helper()
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		pre := ""
		if preDoneSleep != "" {
			pre = "if [ \"$1\" = \"exec\" ]; then sleep " + preDoneSleep + "; fi\n"
		}
		script := fmt.Sprintf("#!/bin/sh\n%sWF_TEST_FAKE_HEADLESS=1 WF_TEST_FAKE_NAME=codex %q \"$@\"\nrc=$?\nif [ \"$1\" = \"exec\" ]; then\n  printf '%%s\\n' '{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":500,\"cached_input_tokens\":100,\"output_tokens\":80}}'\n  sleep %s\nfi\nexit $rc\n", pre, bin, postDoneSleep)
		if err := os.WriteFile(filepath.Join(e.fakes, "codex"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("claude short BASH_DEFAULT_TIMEOUT_MS returns before harness cutoff", func(t *testing.T) {
		t.Setenv(wf.NextWaitCapEnv, "")
		e := newHeadlessE2E(t, "claude")
		t.Cleanup(func() { stopHeadlessSupervisors(e) })
		// ToolLimit = 4.0s -> cli.budget sets lockBy = 2.0s.
		e.coord["BASH_DEFAULT_TIMEOUT_MS"] = "4000"
		t.Setenv("BASH_DEFAULT_TIMEOUT_MS", "4000")
		installSlowExitCodex(t, e, "0.1", "6")

		e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
		claim, _ := e.offer("codex")
		e.must("spawn", "r1", "--claim", claim)

		start := time.Now()
		code, out, er := e.call("next", "r1")
		elapsed := time.Since(start)
		if code != 7 {
			t.Fatalf("next exited %d (want 7) after %s:\nout:\n%s\nerr:\n%s", code, elapsed, out, er)
		}
		if !strings.Contains(out, "ended: clDone, outcome success") {
			t.Fatalf("terminal output missing ended line:\n%s", out)
		}
		if elapsed >= 3500*time.Millisecond {
			t.Fatalf("terminal wf next blocked for %s under 4s ToolLimit (2s lockBy); risked harness cutoff", elapsed)
		}
	})

	t.Run("explicit --timeout 2s waking at 200ms returns within timeout", func(t *testing.T) {
		t.Setenv(wf.NextWaitCapEnv, "")
		e := newHeadlessE2E(t, "claude")
		t.Cleanup(func() { stopHeadlessSupervisors(e) })
		installSlowExitCodex(t, e, "0.2", "6")

		e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
		claim, _ := e.offer("codex")
		e.must("spawn", "r1", "--claim", claim)

		start := time.Now()
		code, out, er := e.call("next", "r1", "--timeout", "2000ms")
		elapsed := time.Since(start)
		if code != 7 {
			t.Fatalf("next --timeout 2000ms exited %d (want 7) after %s:\nout:\n%s\nerr:\n%s", code, elapsed, out, er)
		}
		if !strings.Contains(out, "ended: clDone, outcome success") {
			t.Fatalf("terminal output missing ended line:\n%s", out)
		}
		if elapsed >= 3500*time.Millisecond {
			t.Fatalf("wf next --timeout 2000ms blocked for %s, want clamped to remaining 2s budget", elapsed)
		}
	})
}

func TestNextWaitAndDrainEndedHeadlessClampToRemainingBudget(t *testing.T) {
	setupHeadlessRun := func(t *testing.T) (*wf.Engine, string, wf.RunID, wf.Coordinator, wf.Instruction, wf.SpawnResult, *controlledDrainProc) {
		t.Helper()
		stateDir := t.TempDir()
		d := labeledHeadlessDef("hl-clamp", "claude")
		proc := newControlledDrainProc()
		e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-clamp",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "coord-clamp", Program: true}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs = %v, %v", ins, err)
		}
		sp, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		return e, stateDir, run, co, ins[0], sp, proc
	}

	t.Run("NextWait clamps post-end drain to remaining timeout after wake", func(t *testing.T) {
		e, _, run, co, unit, _, _ := setupHeadlessRun(t)

		go func() {
			time.Sleep(150 * time.Millisecond)
			_, _ = e.Done(run, unit.Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)})
		}()

		start := time.Now()
		res, err := e.NextWait(run, 1, co, 1500*time.Millisecond)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Instructions) != 1 || res.Instructions[0].Kind != wf.InstructionEnded {
			t.Fatalf("NextWait result = %+v, want InstructionEnded", res)
		}
		if elapsed >= 3000*time.Millisecond {
			t.Fatalf("NextWait with 1.5s timeout took %s while draining unexited headless child", elapsed)
		}
	})

	t.Run("DrainEndedHeadless follow-up lock wait respects maxWait under contention", func(t *testing.T) {
		e, stateDir, run, _, unit, sp, proc := setupHeadlessRun(t)
		if _, err := e.Done(run, unit.Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
			t.Fatal(err)
		}
		stream := `{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":120,"output_tokens":30}}` + "\n"
		proc.finish(sp.Pid, stream)

		// Hold the run lock from another FileJournal so DrainEndedHeadless's
		// harvestHeadlessUsage lock wait is contended.
		unlock, err := wf.FileJournal(stateDir).Lock(run)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()

		start := time.Now()
		e.DrainEndedHeadless(run, 150*time.Millisecond)
		if elapsed := time.Since(start); elapsed >= 850*time.Millisecond {
			t.Fatalf("DrainEndedHeadless(150ms) under held lock took %s, want well below 1s floor", elapsed)
		}
	})
}
