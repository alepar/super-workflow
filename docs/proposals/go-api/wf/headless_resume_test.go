package wf_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	wfharness "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	hrScout struct{}
	hrWork  struct{}
	hrFinal struct{}
	hrMap   struct{}
	hrDone  struct{}
	hrStop  struct{}
	hrOut   struct {
		Summary string `json:"summary"`
	}
)

// hrScriptedProc is a thread-safe HeadlessProcess test double recording argv,
// env, stdin, and file paths per launch.
type hrScriptedProc struct {
	mu       sync.Mutex
	starts   int
	argvs    [][]string
	envs     [][]string
	stdins   []string
	outs     []string
	errs     []string
	statuses []string
	states   map[int]wf.HeadlessState
	stops    map[int]int
	onStart  func(idx, pid int, argv, env []string, stdin, stdout, stderr, status string) error
}

func newHRProc() *hrScriptedProc {
	return &hrScriptedProc{
		states: map[int]wf.HeadlessState{},
		stops:  map[int]int{},
	}
}

func (p *hrScriptedProc) Start(argv, env []string, _, stdin, stdout, stderr, status string) (int, uint64, error) {
	inBytes, _ := os.ReadFile(stdin)
	if err := os.MkdirAll(filepath.Dir(stdout), 0o755); err != nil {
		return 0, 0, err
	}
	p.mu.Lock()
	p.starts++
	idx := p.starts
	pid := 9000 + idx
	p.argvs = append(p.argvs, slices.Clone(argv))
	p.envs = append(p.envs, slices.Clone(env))
	p.stdins = append(p.stdins, string(inBytes))
	p.outs = append(p.outs, stdout)
	p.errs = append(p.errs, stderr)
	p.statuses = append(p.statuses, status)
	p.states[pid] = wf.HeadlessExited
	hook := p.onStart
	p.mu.Unlock()

	if hook != nil {
		if err := hook(idx, pid, argv, env, string(inBytes), stdout, stderr, status); err != nil {
			p.mu.Lock()
			delete(p.states, pid)
			p.mu.Unlock()
			return 0, 0, err
		}
	}
	return pid, uint64(pid), nil
}

func (p *hrScriptedProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h.Pid == 0 {
		if h.Status != "" {
			if _, err := os.Stat(h.Status); errors.Is(err, os.ErrNotExist) {
				return wf.HeadlessPending
			}
		}
		return wf.HeadlessExited
	}
	if st, ok := p.states[h.Pid]; ok {
		return st
	}
	return wf.HeadlessExited
}

func (p *hrScriptedProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops[h.Pid]++
	if h.Pid != 0 {
		p.states[h.Pid] = wf.HeadlessExited
	}
	if h.Status != "" {
		_ = os.MkdirAll(filepath.Dir(h.Status), 0o755)
		_ = os.WriteFile(h.Status, []byte(`{"exited":true,"code":1}`+"\n"), 0o600)
	}
	return nil
}

func (p *hrScriptedProc) Sandboxed() string { return "" }

func (p *hrScriptedProc) setRunning(pid int, running bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if running {
		p.states[pid] = wf.HeadlessRunning
	} else {
		p.states[pid] = wf.HeadlessExited
	}
}

func makeHRStubBins(t *testing.T, codexResumeOK bool) string {
	t.Helper()
	bin := t.TempDir()
	codexScript := "#!/bin/sh\nexit 0\n"
	if !codexResumeOK {
		codexScript = "#!/bin/sh\nif [ \"$1\" = \"exec\" ] && [ \"$2\" = \"resume\" ]; then exit 2; fi\nexit 0\n"
	}
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(codexScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	agyScript := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"1.6.1\"; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func hrSingleAgentDef(name, family string, writable bool) *wf.Def {
	d := wf.New(name)
	w := wf.NewAgent[hrWork, hrOut](d)
	done := wf.NewTerminal[hrDone](d, wf.Success)
	stop := wf.NewTerminal[hrStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	w.Spec(wf.PromptText("Implement the change and write summary."), wf.Retry[hrWork](wf.Const(1), w.To(stop, "exhausted")))
	opts := []wf.DispatchOption{wf.ModelTier(wf.TierTop)}
	if family != "" {
		opts = append(opts, wf.OnFamily(wf.FamilyNamed(family)))
	}
	if writable {
		opts = append(opts, wf.Writable())
	}
	w.Dispatch(opts...)
	w.Then(w.To(done, "done"))
	return d
}

func claudeTotalCostStream(sessionID, model string, input, cacheWrite, cacheRead, output int64, totalCostUSD float64, isErr bool, limit bool) string {
	lines := []string{
		fmt.Sprintf(`{"type":"system","subtype":"init","session_id":%q,"model":%q,"permissionMode":"dontAsk"}`, sessionID, model),
		fmt.Sprintf(`{"type":"assistant","message":{"id":"m-%s","model":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d},"content":[{"type":"text","text":"working"}]}}`, sessionID, model, input, cacheWrite, cacheRead, output),
	}
	if limit {
		lines = append(lines, `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1796731200}}`)
	}
	subtype := "success"
	if isErr && !limit {
		subtype = "error_during_execution"
	}
	lines = append(lines, fmt.Sprintf(`{"type":"result","subtype":%q,"is_error":%v,"num_turns":1,"session_id":%q,"total_cost_usd":%.6f,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}`,
		subtype, isErr || limit, sessionID, totalCostUSD, input, cacheWrite, cacheRead, output))
	return strings.Join(lines, "\n") + "\n"
}

func claudeSinceLastCostStream(sessionID, model string, input, cacheWrite, cacheRead, output int64, totalCostUSD, sinceLastUSD float64, isErr bool) string {
	lines := []string{
		fmt.Sprintf(`{"type":"system","subtype":"init","session_id":%q,"model":%q,"permissionMode":"dontAsk"}`, sessionID, model),
		fmt.Sprintf(`{"type":"assistant","message":{"id":"m-%s","model":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d},"content":[{"type":"text","text":"working"}]}}`, sessionID, model, input, cacheWrite, cacheRead, output),
		fmt.Sprintf(`{"type":"result","subtype":"success","is_error":%v,"num_turns":1,"session_id":%q,"total_cost_usd":%.6f,"model_usage_since_last_result":{%q:{"costUSD":%.6f}},"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}`,
			isErr, sessionID, totalCostUSD, model, sinceLastUSD, input, cacheWrite, cacheRead, output),
	}
	return strings.Join(lines, "\n") + "\n"
}

func agyStepAndResultStream(convID, model string, stepIdx int, stepIn, stepOut, stepCache int64, cumIn, cumOut, cumCache int64, numTurns int, status string) string {
	lines := []string{
		fmt.Sprintf(`{"event":"init","conversation_id":%q,"init":{"model":%q,"permission_mode":"request-review"}}`, convID, model),
		fmt.Sprintf(`{"event":"step_update","step_update":{"conversation_id":%q,"step_index":%d,"state":"DONE","step_type":"agent_response","text_delta":"working","usage":{"input_tokens":%d,"output_tokens":%d,"thinking_tokens":0,"cache_read_tokens":%d,"total_tokens":%d}}}`,
			convID, stepIdx, stepIn, stepOut, stepCache, stepIn+stepOut),
		fmt.Sprintf(`{"event":"result","result":{"conversation_id":%q,"status":%q,"response":"working","num_turns":%d,"usage":{"input_tokens":%d,"output_tokens":%d,"thinking_tokens":0,"cache_read_tokens":%d,"total_tokens":%d}}}`,
			convID, status, numTurns, cumIn, cumOut, cumCache, cumIn+cumOut),
	}
	return strings.Join(lines, "\n") + "\n"
}

type hrSnapshotWorld struct{}

func (hrSnapshotWorld) Ops() []string                                            { return []string{"world.read"} }
func (hrSnapshotWorld) Read(string, wf.ObservationDesc) (json.RawMessage, error) { return nil, nil }
func (hrSnapshotWorld) Apply(string, wf.ExternalEffect) (json.RawMessage, error) { return nil, nil }
func (hrSnapshotWorld) Check(string, wf.ExternalEffect) (wf.EffectStatus, error) {
	return wf.EffectDone, nil
}
func (hrSnapshotWorld) SnapshotPreflight(wf.SnapshotRequest) error       { return nil }
func (hrSnapshotWorld) SnapshotStamp(wf.SnapshotRequest) (string, error) { return "stable", nil }
func (hrSnapshotWorld) Snapshot(wf.SnapshotRequest) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (hrSnapshotWorld) Restore(q wf.RestoreRequest, _ json.RawMessage) error {
	return os.MkdirAll(q.Workspace, 0o700)
}

func approxUSD(a, b float64) bool {
	return math.Abs(a-b) < 1e-6
}

func TestHeadlessResumeEndToEnd(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	for _, tc := range []struct {
		name        string
		coord       string
		child       string
		resumeText  string
		wantArgFrag string
		forbidFrags []string
	}{
		{
			name:        "claude with operator resume-text from codex coordinator",
			coord:       "codex",
			child:       "claude",
			resumeText:  "finish writing output JSON and call done",
			wantArgFrag: "--resume ",
			forbidFrags: []string{"--fork-session", "--session-id", "--exclude-dynamic-system-prompt-sections"},
		},
		{
			name:        "codex with default continuation prompt",
			coord:       "claude",
			child:       "codex",
			resumeText:  "",
			wantArgFrag: " resume --skip-git-repo-check ",
			forbidFrags: []string{"--ephemeral", " fork "},
		},
		{
			name:        "agy with operator resume-text",
			coord:       "claude",
			child:       "agy",
			resumeText:  "pick up step 2 and submit",
			wantArgFrag: "--no-server --resume ",
			forbidFrags: []string{"--new-project"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := hrSingleAgentDef("hr-e2e-"+tc.child, tc.child, true)
			state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
			proc := newHRProc()
			var streamSession string
			proc.onStart = func(idx, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
				switch tc.child {
				case "claude":
					if streamSession == "" {
						streamSession = "claude-sid-1"
					}
					_ = os.WriteFile(stdout, []byte(claudeTotalCostStream(streamSession, "claude-opus-4-6", int64(500*idx), 0, 0, int64(50*idx), 0.10*float64(idx), idx == 1, idx == 1)), 0o600)
				case "codex":
					streamSession = "thread-codex-1"
					_ = os.WriteFile(stdout, []byte(codexTurnStream(streamSession, int64(600*idx), 0, int64(60*idx))), 0o600)
				case "agy":
					streamSession = "conv-agy-1"
					_ = os.WriteFile(stdout, []byte(agyStepAndResultStream(streamSession, "gemini-4-neon-medium", idx, 400, 40, 0, int64(400*idx), int64(40*idx), 0, idx, "ERROR")), 0o600)
				}
				return nil
			}
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{def},
				RunID:           "r-e2e",
				StateRoot:       state,
				Workspace:       ws,
				Harness:         tc.coord,
				RunBudget:       wf.RunBudget{Turns: 1}, // resume must NOT spend a second turn!
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
				VerbLine: func(r wf.RunID, verb string, args ...string) string {
					return "wf " + verb + " " + string(r) + " " + strings.Join(args, " ")
				},
			}).(*wf.Engine)
			run, err := e.Run(def, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := wf.Coordinator{Harness: tc.coord, Session: "coord-1"}
			env := []string{"PATH=" + bin}

			// 1. Cold hand-out + spawn Launch 1.
			ins1, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins1) != 1 || ins1[0].Kind != wf.InstructionAgent {
				t.Fatalf("HandOutAs 1 = %+v, %v", ins1, err)
			}
			claim1 := ins1[0].Claim
			outPath1 := ins1[0].Output
			if ins1[0].ResumeSession != "" {
				t.Fatalf("cold hand-out unexpectedly carried ResumeSession=%q", ins1[0].ResumeSession)
			}
			sp1, err := e.SpawnWith(run, claim1, co, env, wf.SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatalf("SpawnWith 1: %v", err)
			}
			wantSID := streamSession
			if tc.child == "claude" && sp1.Session != "" {
				// streamSession ("claude-sid-1") takes precedence over pre-minted hs.Session when present in stream.
				wantSID = "claude-sid-1"
			}

			// 2. Child 1 exited without done -> recovery offer carries Resume & ResumeSession, no native ResumeNote.
			recIns, err := e.HandOutAs(run, 1, co)
			if err != nil || len(recIns) != 1 || recIns[0].Kind != wf.InstructionRecovery || recIns[0].Recovery == nil {
				t.Fatalf("expected InstructionRecovery, got %+v, %v", recIns, err)
			}
			rv := recIns[0].Recovery
			if rv.Headless != tc.child || rv.ResumeSession != wantSID || rv.Resume == "" || rv.Commands[wf.RecoveryResume] == "" {
				t.Fatalf("RecoveryView = %+v, want Headless=%s ResumeSession=%s", rv, tc.child, wantSID)
			}
			for _, bad := range []string{"make this harness call first", "collaboration.followup_task"} {
				if strings.Contains(recIns[0].Prompt, bad) {
					t.Errorf("recovery prompt leaked native prose %q:\n%s", bad, recIns[0].Prompt)
				}
			}
			if !strings.Contains(recIns[0].Prompt, "To resume this headless session in place (session "+wantSID+")") {
				t.Errorf("recovery prompt missing headless resume block:\n%s", recIns[0].Prompt)
			}

			// 3. Answer `recover <run> hrWork#1 resume [--resume-text ...]`.
			if err := e.RecoverWith(run, "hrWork#1", wf.RecoveryResume, wf.RecoverOptions{ResumeText: tc.resumeText}); err != nil {
				t.Fatalf("RecoverWith(resume): %v", err)
			}
			stQueued, err := e.Status(run)
			if err != nil {
				t.Fatal(err)
			}
			if stQueued.Ready != 1 || stQueued.Running != 0 || stQueued.Handed != 0 {
				t.Fatalf("queued resume UnitCounts = %+v, want Ready=1 Handed=0 Running=0", stQueued.UnitCounts)
			}
			foundDegraded := false
			for _, dg := range stQueued.Degraded {
				if dg.Kind == wf.DegradedRecovery && dg.Action == "resume: headless session queued for spawn" {
					foundDegraded = true
				}
			}
			if !foundDegraded {
				t.Errorf("expected DegradedRecovery 'resume: headless session queued for spawn', got %+v", stQueued.Degraded)
			}

			// 4. Next hand-out (even from a replaced coordinator session coord-2!) keeps unit name #1, attempt 1,
			// output path, mints fresh claim C2, keeps bare `wf spawn` line, and sets ResumeSession.
			co2 := wf.Coordinator{Harness: tc.coord, Session: "coord-2"}
			ins2, err := e.HandOutAs(run, 1, co2)
			if err != nil || len(ins2) != 1 || ins2[0].Kind != wf.InstructionAgent {
				t.Fatalf("HandOutAs 2 = %+v, %v", ins2, err)
			}
			claim2 := ins2[0].Claim
			if ins2[0].Name != "hrWork#1" || ins2[0].Attempt != 1 || ins2[0].Output != outPath1 {
				t.Fatalf("resumed Instruction changed identity: %+v (want hrWork#1 attempt 1 out=%s)", ins2[0], outPath1)
			}
			if claim2 == "" || claim2 == claim1 {
				t.Fatalf("resumed claim2 = %q, want fresh token != %q", claim2, claim1)
			}
			if ins2[0].ResumeSession != wantSID {
				t.Fatalf("Instruction.ResumeSession = %q, want %q", ins2[0].ResumeSession, wantSID)
			}
			if ins2[0].Spawn != "wf spawn r-e2e --claim "+claim2 {
				t.Fatalf("Instruction.Spawn = %q, want bare spawn command", ins2[0].Spawn)
			}
			rendered := wf.RenderNext(wf.NextResult{Instructions: ins2}, tc.coord, func(verb string, args ...string) string {
				return "wf " + verb + " " + strings.Join(args, " ")
			})
			if !strings.Contains(rendered, fmt.Sprintf("resume the headless %s child for hrWork#1 (session %s)", tc.child, wantSID)) ||
				!strings.Contains(rendered, "\n"+ins2[0].Spawn+"\n") {
				t.Errorf("RenderNext resume output:\n%s", rendered)
			}

			// 5. SpawnWith(C2) launches resumed CLI in place with continuation stdin, SUPER_WF_CLAIM=C1, and fresh log files.
			proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
				proc.setRunning(pid, true)
				switch tc.child {
				case "claude":
					_ = os.WriteFile(stdout, []byte(claudeTotalCostStream(wantSID, "claude-opus-4-6", 300, 0, 0, 30, 0.16, false, false)), 0o600)
				case "codex":
					_ = os.WriteFile(stdout, []byte(codexTurnStream(wantSID, 900, 0, 90)), 0o600)
				case "agy":
					_ = os.WriteFile(stdout, []byte(agyStepAndResultStream(wantSID, "gemini-4-neon-medium", 2, 250, 25, 0, 650, 65, 0, 2, "SUCCESS")), 0o600)
				}
				return nil
			}
			sp2, err := e.SpawnWith(run, claim2, co2, env, wf.SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatalf("SpawnWith 2 (resumed): %v", err)
			}
			if sp2.ResumeOf != wantSID || sp2.Session != wantSID || sp2.Stream == sp1.Stream || sp2.ErrLog == sp1.ErrLog || sp2.Status == sp1.Status {
				t.Fatalf("SpawnResult 2 = %+v (sp1 = %+v)", sp2, sp1)
			}
			argv2 := strings.Join(proc.argvs[1], " ")
			if !strings.Contains(argv2, tc.wantArgFrag+wantSID) && !strings.Contains(argv2, tc.wantArgFrag) {
				t.Errorf("resumed argv = %s, missing %q", argv2, tc.wantArgFrag)
			}
			if !strings.Contains(argv2, wantSID) {
				t.Errorf("resumed argv = %s, missing session %q", argv2, wantSID)
			}
			for _, bad := range tc.forbidFrags {
				if strings.Contains(argv2, bad) {
					t.Errorf("resumed argv = %s, must not contain %q", argv2, bad)
				}
			}
			if !slices.Contains(proc.envs[1], wfharness.ClaimVar+"="+claim1) {
				t.Errorf("resumed child env lacks %s=%s (original bound claim): %v", wfharness.ClaimVar, claim1, proc.envs[1])
			}
			stdin2 := proc.stdins[1]
			if !strings.Contains(stdin2, "You stopped before submitting unit hrWork#1.") || !strings.Contains(stdin2, "--claim "+claim1) {
				t.Errorf("resumed stdin missing continuation/bound-claim guidance:\n%s", stdin2)
			}
			if tc.resumeText != "" && !strings.Contains(stdin2, "Operator resume note: "+tc.resumeText) {
				t.Errorf("resumed stdin missing operator resume note %q:\n%s", tc.resumeText, stdin2)
			}
			if tc.resumeText == "" && strings.Contains(stdin2, "Operator resume note") {
				t.Errorf("resumed stdin unexpectedly carried operator resume note:\n%s", stdin2)
			}

			// If the resumed child re-fetches `wf prompt --claim C1`, it succeeds and surfaces ResumeText too.
			childWho := wfharness.Caller{Harness: tc.child, Session: "coord-2", Agent: wantSID, Is: wfharness.IsChild, FromEnv: true}
			promptAgain, err := e.PromptFetchAs(run, "", claim1, childWho)
			if err != nil {
				t.Fatalf("resumed child PromptFetchAs(C1): %v", err)
			}
			if tc.resumeText != "" && !strings.Contains(promptAgain.Prompt, "Operator resume note: "+tc.resumeText) {
				t.Errorf("re-fetched prompt missing operator resume note:\n%s", promptAgain.Prompt)
			}

			// 6. Resumed child finishes under original bound claim C1 via CLI/Done; zero DegradedChildCaller warnings, 0 losses, 1 turn!
			proc.setRunning(sp2.Pid, false)
			if err := os.WriteFile(outPath1, []byte(`{"summary":"completed after resume"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var doneOut, doneErr bytes.Buffer
			// Submit through CLIWithEnv using childWho's environment markers so noteChildCaller runs on coord-2!
			childEnvMap := map[string]string{
				wfharness.ParentVar: tc.coord + ":coord-2",
				wfharness.ClaimVar:  claim1,
			}
			switch tc.child {
			case "claude":
				childEnvMap["CLAUDECODE"] = "1"
				childEnvMap["CLAUDE_CODE_SESSION_ID"] = wantSID
			case "codex":
				childEnvMap["CODEX_THREAD_ID"] = wantSID
				childEnvMap["CODEX_SESSION_ID"] = wantSID
			case "agy":
				childEnvMap["ANTIGRAVITY_CONVERSATION_ID"] = wantSID
				childEnvMap["ANTIGRAVITY_APP_DATA_DIR"] = filepath.Join(state, "agy")
			}
			if c := wf.CLIWithEnv(wf.MainConfig{Defs: []wf.Registration{{Def: def}}}, []string{"done", string(run), "--claim", claim1, "--state-dir", state}, &doneOut, &doneErr, func(k string) string { return childEnvMap[k] }); c != 0 {
				t.Fatalf("child CLI done exited %d: %s %s", c, doneOut.String(), doneErr.String())
			}

			finalSt, err := e.Status(run)
			if err != nil {
				t.Fatal(err)
			}
			if finalSt.Phase != wf.RunEnded || finalSt.Outcome != wf.Success {
				t.Fatalf("final RunStatus = %+v, want ended/success", finalSt)
			}
			for _, dg := range finalSt.Degraded {
				if dg.Kind == wf.DegradedChildCaller || dg.Kind == wf.DegradedLost {
					t.Errorf("unexpected degraded record on resumed completion: %+v", dg)
				}
			}
		})
	}

	// Real supervised CLI subprocess smoke (Linux fakeHeadlessMain).
	if runtime.GOOS == "linux" {
		t.Run("supervised subprocess CLI end-to-end", func(t *testing.T) {
			e := newHeadlessE2E(t, "claude")
			t.Setenv("WF_TEST_FAKE_MODE", "exit")
			e.must("run", "family-codex", "--run-id", "r1", "--workspace", e.ws)
			c1, _ := e.offer("codex")
			e.must("spawn", "r1", "--claim", c1)
			var recOut string
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
				recOut = e.must("next", "r1", "--timeout", "1s")
				if strings.Contains(recOut, "To resume this headless session in place") {
					break
				}
			}
			if !strings.Contains(recOut, "To resume this headless session in place") {
				t.Fatalf("missing headless resume offer:\n%s", recOut)
			}
			e.must("recover", "r1", "clAsk#1", "resume", "--resume-text", "finish via fakeSingleShot")
			t.Setenv("WF_TEST_FAKE_MODE", "")
			nextOut := e.must("next", "r1", "--timeout", "2s")
			if !strings.Contains(nextOut, "resume the headless codex child for clAsk#1") {
				t.Fatalf("next did not offer resumed codex child:\n%s", nextOut)
			}
			m := headlessSpawnLine.FindStringSubmatch(nextOut)
			if m == nil {
				t.Fatalf("no spawn command alone on its line:\n%s", nextOut)
			}
			c2 := m[2]
			if c2 == c1 {
				t.Fatalf("expected fresh spawn claim token, got %q", c2)
			}
			spOut := e.must("spawn", "r1", "--claim", c2)
			if !strings.Contains(spOut, "resumed clAsk#1 on codex:") {
				t.Errorf("spawn CLI output = %q, want 'resumed clAsk#1 on codex:'", spOut)
			}
			if j := e.waitJournal(`"run_ended"`); !strings.Contains(j, `"Outcome":"success"`) {
				t.Fatalf("supervised resumed run did not succeed:\n%s", j)
			}
			stdinBytes, err := os.ReadFile(filepath.Join(e.fakes, "codex.stdin"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(stdinBytes), "Operator resume note: finish via fakeSingleShot") {
				t.Errorf("supervised resumed stdin lacked operator note:\n%s", string(stdinBytes))
			}
		})
	}
}

func TestHeadlessResumeChildrenCapAndReoffer(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	def := hrSingleAgentDef("hr-cap", "claude", false)
	state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
	proc := newHRProc()
	proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
		if idx == 1 {
			_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-cap-1", "claude-opus-4-6", 400, 0, 0, 40, 0.08, true, true)), 0o600)
		} else {
			proc.setRunning(pid, true)
			_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-cap-1", "claude-opus-4-6", 200, 0, 0, 20, 0.12, false, false)), 0o600)
		}
		return nil
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{def},
		RunID:           "r-cap",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "codex",
		Clock:           clock,
		UnstartedGrace:  5 * time.Minute,
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co1 := wf.Coordinator{Harness: "codex", Session: "s1", Children: 1}
	env := []string{"PATH=" + bin}

	// Launch 1 under --children 1, exits -> recovery -> answer resume.
	ins1, err := e.HandOutAs(run, wf.NextAuto, co1)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %+v, %v", ins1, err)
	}
	if _, err := e.SpawnWith(run, ins1[0].Claim, co1, env, wf.SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	recIns, err := e.HandOutAs(run, wf.NextAuto, co1)
	if err != nil || len(recIns) != 1 || recIns[0].Kind != wf.InstructionRecovery {
		t.Fatalf("expected recovery, got %+v, %v", recIns, err)
	}
	if err := e.Recover(run, "hrWork#1", wf.RecoveryResume); err != nil {
		t.Fatal(err)
	}

	// Under --children 1, queued PendingResume counts as 0 busy and IS handed out immediately!
	ins2, err := e.HandOutAs(run, wf.NextAuto, co1)
	if err != nil || len(ins2) != 1 || ins2[0].Kind != wf.InstructionAgent || ins2[0].ResumeSession != "sid-cap-1" {
		t.Fatalf("HandOutAs 2 under --children 1 deadlocked or wrong: %+v, %v", ins2, err)
	}
	claim2 := ins2[0].Claim

	// While C2 is live and unspawned, it counts as 1 busy (Handed=1, Ready=0, Running=0) -> immediate poll offers nothing.
	stHanded, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if stHanded.Handed != 1 || stHanded.Ready != 0 || stHanded.Running != 0 {
		t.Fatalf("unspawned resume UnitCounts = %+v, want Handed=1 Ready=0 Running=0", stHanded.UnitCounts)
	}
	insBusy, err := e.HandOutAs(run, wf.NextAuto, co1)
	if err != nil || len(insBusy) != 0 {
		t.Fatalf("expected 0 offers while C2 is starting at cap 1, got %+v, %v", insBusy, err)
	}

	// After UnstartedGrace, s1 gets the unspawned resume re-offered under a fresh claim C3 (NotStarted=true).
	advance(6 * time.Minute)
	ins3, err := e.HandOutAs(run, wf.NextAuto, co1)
	if err != nil || len(ins3) != 1 || ins3[0].Claim == claim2 || !ins3[0].NotStarted || ins3[0].ResumeSession != "sid-cap-1" {
		t.Fatalf("expected UnstartedGrace re-offer, got %+v, %v", ins3, err)
	}
	claim3 := ins3[0].Claim

	// Coordinator replacement (s2) also re-offers the unspawned resume under a fresh claim C4.
	co2 := wf.Coordinator{Harness: "codex", Session: "s2", Children: 1}
	ins4, err := e.HandOutAs(run, wf.NextAuto, co2)
	if err != nil || len(ins4) != 1 || ins4[0].Claim == claim3 || ins4[0].ResumeSession != "sid-cap-1" {
		t.Fatalf("expected coordinator-replacement re-offer, got %+v, %v", ins4, err)
	}

	// Spawning C4 succeeds and resumes sid-cap-1.
	sp, err := e.SpawnWith(run, ins4[0].Claim, co2, env, wf.SpawnOptions{SingleShot: true})
	if err != nil || sp.ResumeOf != "sid-cap-1" {
		t.Fatalf("SpawnWith(C4) = %+v, %v", sp, err)
	}
	proc.setRunning(sp.Pid, false)
	if _, err := e.Done(run, "hrWork#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
}

func TestHeadlessResumeUsageAccounting(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	runSingleUnit := func(t *testing.T, child string, streams []string, finalAction string) (wf.UsageReport, wf.RunStatus) {
		t.Helper()
		def := hrSingleAgentDef("hr-usage-"+child, child, false)
		state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		proc := newHRProc()
		proc.onStart = func(idx, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
			if idx-1 < len(streams) && streams[idx-1] != "" {
				_ = os.WriteFile(stdout, []byte(streams[idx-1]), 0o600)
			}
			return nil
		}
		coord := "codex"
		if child == "codex" {
			coord = "claude"
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-u",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         coord,
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: coord, Session: "c-u"}
		env := []string{"PATH=" + bin}

		for i := range streams {
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 || ins[0].Kind != wf.InstructionAgent {
				t.Fatalf("launch %d HandOutAs = %+v, %v", i+1, ins, err)
			}
			if _, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
				t.Fatalf("launch %d SpawnWith: %v", i+1, err)
			}
			if i < len(streams)-1 {
				rec, err := e.HandOutAs(run, 1, co)
				if err != nil || len(rec) != 1 || rec[0].Kind != wf.InstructionRecovery {
					t.Fatalf("launch %d expected recovery, got %+v, %v", i+1, rec, err)
				}
				if err := e.Recover(run, "hrWork#1", wf.RecoveryResume); err != nil {
					t.Fatalf("launch %d Recover(resume): %v", i+1, err)
				}
			}
		}

		switch finalAction {
		case "done":
			if _, err := e.Done(run, "hrWork#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		case "give-up":
			rec, err := e.HandOutAs(run, 1, co)
			if err != nil || len(rec) != 1 || rec[0].Kind != wf.InstructionRecovery {
				t.Fatalf("expected recovery before give-up, got %+v, %v", rec, err)
			}
			if err := e.Recover(run, "hrWork#1", wf.RecoveryGiveUp); err != nil {
				t.Fatal(err)
			}
		case "restart-then-done":
			rec, err := e.HandOutAs(run, 1, co)
			if err != nil || len(rec) != 1 || rec[0].Kind != wf.InstructionRecovery {
				t.Fatalf("expected recovery before restart, got %+v, %v", rec, err)
			}
			if err := e.Recover(run, "hrWork#1", wf.RecoveryRestart); err != nil {
				t.Fatal(err)
			}
			insNext, err := e.HandOutAs(run, 1, co)
			if err != nil || len(insNext) != 1 || insNext[0].Name != "hrWork#2" {
				t.Fatalf("expected hrWork#2 after restart, got %+v, %v", insNext, err)
			}
			proc.onStart = func(_, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
				_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-fresh-2", "claude-opus-4-6", 100, 0, 0, 10, 0.02, false, false)), 0o600)
				return nil
			}
			if _, err := e.SpawnWith(run, insNext[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, "hrWork#2", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
		}

		e.DrainEndedHeadless(run, time.Second)
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		st, err := e.Status(run)
		if err != nil {
			t.Fatal(err)
		}
		return rep, st
	}

	t.Run("claude per-invocation tokens and cumulative total_cost_usd across 2 and 3 launches", func(t *testing.T) {
		rep2, st2 := runSingleUnit(t, "claude", []string{
			claudeTotalCostStream("sid-c1", "claude-opus-4-6", 800, 0, 0, 200, 0.10, true, true),
			claudeTotalCostStream("sid-c1", "claude-opus-4-6", 300, 0, 500, 100, 0.15, false, false),
		}, "done")
		if rep2.Total.TotalTokens != 1400 || rep2.Total.InputTokens != 1100 || rep2.Total.OutputTokens != 300 || rep2.Total.CacheReadTokens != 500 || !approxUSD(rep2.Total.CostUSD, 0.15) || st2.Tokens != 1400 {
			t.Fatalf("2-launch Claude total_cost_usd = %+v (st.Tokens=%d), want 1400 tokens and $0.15", rep2.Total, st2.Tokens)
		}

		// Multi-resume 3-launch chain: (1000, $0.10) -> (400, cum $0.15) -> (600, cum $0.24) => 2000 tokens, $0.24.
		rep3, st3 := runSingleUnit(t, "claude", []string{
			claudeTotalCostStream("sid-c3", "claude-opus-4-6", 800, 0, 0, 200, 0.10, true, true),
			claudeTotalCostStream("sid-c3", "claude-opus-4-6", 300, 0, 500, 100, 0.15, true, false),
			claudeTotalCostStream("sid-c3", "claude-opus-4-6", 500, 0, 700, 100, 0.24, false, false),
		}, "done")
		if rep3.Total.TotalTokens != 2000 || !approxUSD(rep3.Total.CostUSD, 0.24) || st3.Tokens != 2000 {
			t.Fatalf("3-launch Claude chain = %+v (st.Tokens=%d), want 2000 tokens and $0.24", rep3.Total, st3.Tokens)
		}
	})

	t.Run("claude per-invocation tokens and model_usage_since_last_result delta cost", func(t *testing.T) {
		rep, st := runSingleUnit(t, "claude", []string{
			claudeSinceLastCostStream("sid-sl", "claude-opus-4-6", 800, 0, 0, 200, 0.10, 0.10, true),
			claudeSinceLastCostStream("sid-sl", "claude-opus-4-6", 300, 0, 400, 100, 0.15, 0.05, false),
		}, "done")
		if rep.Total.TotalTokens != 1400 || !approxUSD(rep.Total.CostUSD, 0.15) || st.Tokens != 1400 {
			t.Fatalf("Claude since_last cost = %+v (st.Tokens=%d), want 1400 tokens and $0.15", rep.Total, st.Tokens)
		}
	})

	t.Run("agy per-invocation step_update tokens with cumulative result.usage", func(t *testing.T) {
		rep, st := runSingleUnit(t, "agy", []string{
			agyStepAndResultStream("conv-a1", "gemini-4-neon-medium", 1, 1000, 200, 0, 1000, 200, 0, 1, "ERROR"),
			agyStepAndResultStream("conv-a1", "gemini-4-neon-medium", 4, 400, 50, 900, 1400, 250, 900, 2, "SUCCESS"),
		}, "done")
		if rep.Total.InputTokens != 1400 || rep.Total.OutputTokens != 250 || rep.Total.CacheReadTokens != 900 || rep.Total.TotalTokens != 1650 || st.Tokens != 1650 {
			t.Fatalf("Agy resumed usage = %+v (st.Tokens=%d), want 1400 in / 250 out / 900 cache / 1650 total", rep.Total, st.Tokens)
		}
	})

	t.Run("codex cumulative tokens across 2 and 3 launches plus rollover clamp", func(t *testing.T) {
		// codexTurnStream takes (input_including_cached, cached, output): uncached input = input - cached.
		rep2, st2 := runSingleUnit(t, "codex", []string{
			codexTurnStream("tid-1", 1000, 0, 200),
			codexTurnStream("tid-1", 2300, 800, 350), // uncached cumulative = 1500, cached cumulative = 800, out cumulative = 350
		}, "done")
		if rep2.Total.InputTokens != 1500 || rep2.Total.CacheReadTokens != 800 || rep2.Total.OutputTokens != 350 || rep2.Total.TotalTokens != 1850 || st2.Tokens != 1850 {
			t.Fatalf("2-launch Codex cumulative = %+v (st.Tokens=%d), want 1500 in / 800 cache / 350 out / 1850 total", rep2.Total, st2.Tokens)
		}

		// Multi-resume 3-launch Codex chain: 1200 -> 1850 -> 2400.
		rep3, st3 := runSingleUnit(t, "codex", []string{
			codexTurnStream("tid-3", 1000, 0, 200),
			codexTurnStream("tid-3", 1500, 0, 350),
			codexTurnStream("tid-3", 1900, 0, 500),
		}, "done")
		if rep3.Total.InputTokens != 1900 || rep3.Total.OutputTokens != 500 || rep3.Total.TotalTokens != 2400 || st3.Tokens != 2400 {
			t.Fatalf("3-launch Codex chain = %+v (st.Tokens=%d), want 1900 in / 500 out / 2400 total", rep3.Total, st3.Tokens)
		}

		// Rollover on Launch 2 clamps delta at 0 and preserves Launch 1 spend (1000 in, 200 out = 1200).
		repRoll, stRoll := runSingleUnit(t, "codex", []string{
			codexTurnStream("tid-roll", 1000, 0, 200),
			codexTurnStream("tid-roll", 300, 0, 50),
		}, "done")
		if repRoll.Total.InputTokens != 1000 || repRoll.Total.OutputTokens != 200 || repRoll.Total.TotalTokens != 1200 || stRoll.Tokens != 1200 {
			t.Fatalf("Codex rollover usage = %+v (st.Tokens=%d), want Launch 1's 1000/200/1200 preserved", repRoll.Total, stRoll.Tokens)
		}
	})

	t.Run("empty-stream crash on Launch 2 preserves Launch 1 spend on give-up and restart", func(t *testing.T) {
		repGiveUp, _ := runSingleUnit(t, "claude", []string{
			claudeTotalCostStream("sid-crash-1", "claude-opus-4-6", 800, 0, 0, 200, 0.10, true, true),
			"", // Launch 2 crashes before emitting any stream events
		}, "give-up")
		if repGiveUp.Total.TotalTokens != 1000 || !approxUSD(repGiveUp.Total.CostUSD, 0.10) {
			t.Fatalf("give-up after empty Launch 2 dropped Launch 1 spend: %+v", repGiveUp.Total)
		}

		repRestart, _ := runSingleUnit(t, "claude", []string{
			claudeTotalCostStream("sid-crash-2", "claude-opus-4-6", 800, 0, 0, 200, 0.10, true, true),
			"", // Launch 2 crashes empty -> restart runs hrWork#2 (110 tokens, $0.02)
		}, "restart-then-done")
		if repRestart.Total.TotalTokens != 1110 || !approxUSD(repRestart.Total.CostUSD, 0.12) {
			t.Fatalf("restart after empty Launch 2 = %+v, want 1110 tokens and $0.12", repRestart.Total)
		}
	})

	t.Run("forked-then-resumed-then-forked-downstream on Codex and Claude", func(t *testing.T) {
		for _, child := range []string{"codex", "claude"} {
			t.Run(child, func(t *testing.T) {
				d := wf.New("hr-fork-chain-" + child)
				scout := wf.NewAgent[hrScout, hrOut](d).Labels("scout")
				work := wf.NewAgent[hrWork, hrOut](d).Labels("work")
				fin := wf.NewAgent[hrFinal, hrOut](d).Labels("final")
				done := wf.NewTerminal[hrDone](d, wf.Success)
				stop := wf.NewTerminal[hrStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				d.OnFailure(wf.Unavailable, stop)

				scout.Spec(wf.PromptText("scout"), wf.Retry[hrScout](wf.Const(1), scout.To(stop, "x")))
				scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(child)))
				scout.Then(scout.To(work, "to-work"))

				work.Spec(wf.PromptText("work"), wf.Retry[hrWork](wf.Const(1), work.To(stop, "x")))
				work.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(child)), wf.ForkFrom(scout))
				work.Then(work.To(fin, "to-final"))

				fin.Spec(wf.PromptText("final"), wf.Retry[hrFinal](wf.Const(1), fin.To(stop, "x")))
				fin.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(child)), wf.ForkFrom(work))
				fin.Then(fin.To(done, "done"))

				state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
				proc := newHRProc()
				proc.onStart = func(idx, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
					switch child {
					case "codex":
						// idx 1: Scout = 2000 tokens (1800 in, 200 out)
						// idx 2: Work Launch 1 (forked from Scout) = raw 2500 (2200 in, 300 out) -> delta 500
						// idx 3: Work Launch 2 (resumed) = raw 2800 (2450 in, 350 out) -> delta 300 (Work total = 800)
						// idx 4: Final (forked from Work, baseline 2800) = raw 3000 (2600 in, 400 out) -> delta 200
						switch idx {
						case 1:
							_ = os.WriteFile(stdout, []byte(codexTurnStream("t-scout", 1800, 0, 200)), 0o600)
						case 2:
							_ = os.WriteFile(stdout, []byte(codexTurnStream("t-work", 2200, 0, 300)), 0o600)
						case 3:
							_ = os.WriteFile(stdout, []byte(codexTurnStream("t-work", 2450, 0, 350)), 0o600)
						case 4:
							_ = os.WriteFile(stdout, []byte(codexTurnStream("t-final", 2600, 0, 400)), 0o600)
						}
					case "claude":
						// Claude tokens are per-invocation, total_cost_usd is lineage-cumulative!
						// idx 1: Scout = 2000 tokens, $0.20
						// idx 2: Work Launch 1 (forked) = 500 tokens, cum $0.25 -> delta $0.05
						// idx 3: Work Launch 2 (resumed) = 300 tokens, cum $0.28 -> delta $0.03 (Work total = 800, $0.08, Cum = $0.28)
						// idx 4: Final (forked from Work, baseline $0.28) = 200 tokens, cum $0.32 -> delta $0.04
						switch idx {
						case 1:
							_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("c-scout", "claude-opus-4-6", 1800, 0, 0, 200, 0.20, false, false)), 0o600)
						case 2:
							_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("c-work", "claude-opus-4-6", 400, 0, 1800, 100, 0.25, true, true)), 0o600)
						case 3:
							_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("c-work", "claude-opus-4-6", 250, 0, 2200, 50, 0.28, false, false)), 0o600)
						case 4:
							_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("c-final", "claude-opus-4-6", 150, 0, 2450, 50, 0.32, false, false)), 0o600)
						}
					}
					return nil
				}
				coord := "claude"
				if child == "claude" {
					coord = "codex"
				}
				e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{d},
					RunID:           "r-fc",
					StateRoot:       state,
					Workspace:       ws,
					Harness:         coord,
					HeadlessProcess: proc,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
				}).(*wf.Engine)
				wf.SkipForkSessionVerify(e)
				run, err := e.Run(d, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				co := wf.Coordinator{Harness: coord, Session: "c-fc"}
				env := []string{"PATH=" + bin}

				// Scout#1
				ins, _ := e.HandOutAs(run, 1, co)
				if _, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
					t.Fatal(err)
				}
				if _, err := e.Done(run, "hrScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"scout"}`)}); err != nil {
					t.Fatal(err)
				}

				// Work#1 Launch 1 (forks Scout#1, exits without done)
				ins, _ = e.HandOutAs(run, 1, co)
				spW1, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
				if err != nil || spW1.ForkOf == "" {
					t.Fatalf("Work#1 Launch 1 did not fork Scout#1: %+v, %v", spW1, err)
				}
				rec, _ := e.HandOutAs(run, 1, co)
				if len(rec) != 1 || rec[0].Kind != wf.InstructionRecovery || rec[0].Recovery.Resume == "" {
					t.Fatalf("Work#1 expected resumable recovery offer, got %+v", rec)
				}
				if err := e.Recover(run, "hrWork#1", wf.RecoveryResume); err != nil {
					t.Fatal(err)
				}

				// Work#1 Launch 2 (resumes in place, finishes)
				ins, _ = e.HandOutAs(run, 1, co)
				spW2, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
				if err != nil || spW2.ResumeOf == "" || spW2.ForkOf != "" {
					t.Fatalf("Work#1 Launch 2 expected ResumeOf without ForkOf: %+v, %v", spW2, err)
				}
				if _, err := e.Done(run, "hrWork#1", wf.Submission{Output: json.RawMessage(`{"summary":"work"}`)}); err != nil {
					t.Fatal(err)
				}

				// Final#1 (forks Work#1's resumed session!)
				ins, _ = e.HandOutAs(run, 1, co)
				spF, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
				if err != nil || spF.ForkOf != spW2.ResumeOf {
					t.Fatalf("Final#1 ForkOf = %q, want Work#1 resumed session %q (err=%v)", spF.ForkOf, spW2.ResumeOf, err)
				}
				if _, err := e.Done(run, "hrFinal#1", wf.Submission{Output: json.RawMessage(`{"summary":"final"}`)}); err != nil {
					t.Fatal(err)
				}

				e.DrainEndedHeadless(run, time.Second)
				rep, err := e.Usage(run)
				if err != nil {
					t.Fatal(err)
				}
				byLabel := map[string]wf.LabelUsage{}
				for _, g := range rep.ByLabel {
					byLabel[g.Label] = g
				}
				if byLabel["scout"].TotalTokens != 2000 || byLabel["work"].TotalTokens != 800 || byLabel["final"].TotalTokens != 200 || rep.Total.TotalTokens != 3000 {
					t.Fatalf("%s fork+resume+fork token totals: scout=%d work=%d final=%d total=%d (want 2000, 800, 200, 3000)",
						child, byLabel["scout"].TotalTokens, byLabel["work"].TotalTokens, byLabel["final"].TotalTokens, rep.Total.TotalTokens)
				}
				if child == "claude" {
					if !approxUSD(byLabel["scout"].CostUSD, 0.20) || !approxUSD(byLabel["work"].CostUSD, 0.08) || !approxUSD(byLabel["final"].CostUSD, 0.04) || !approxUSD(rep.Total.CostUSD, 0.32) {
						t.Fatalf("claude fork+resume+fork costs: scout=%.4f work=%.4f final=%.4f total=%.4f (want 0.20, 0.08, 0.04, 0.32)",
							byLabel["scout"].CostUSD, byLabel["work"].CostUSD, byLabel["final"].CostUSD, rep.Total.CostUSD)
					}
				}
			})
		}
	})

	t.Run("early-settled Map withdrawal while PendingResume is handed out preserves Launch 1 usage", func(t *testing.T) {
		cd := wf.New("hr-map-child")
		cw := wf.NewAgent[hrWork, hrOut](cd)
		cok := wf.NewTerminal[hrDone](cd, wf.Success)
		cstop := wf.NewTerminal[hrStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, cstop)
		cd.OnFailure(wf.Unavailable, cstop)
		cw.Spec(wf.PromptText("lane work"), wf.Retry[hrWork](wf.Const(1), cw.To(cstop, "x")))
		cw.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		cw.Then(cw.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) hrOut { return hrOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) hrOut { return hrOut{} })

		d := wf.New("hr-map-withdraw")
		m := wf.NewMap[hrMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, wf.Typed[string, hrOut](cd))
		done := wf.NewTerminal[hrDone](d, wf.Success)
		stop := wf.NewTerminal[hrStop](d, wf.Stopped)
		m.Join(wf.Quorum(1), m.To(done, "first"), m.To(stop, "none"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		proc := newHRProc()
		proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
			if idx == 1 {
				// Lane a exits after spending 700 tokens ($0.07)
				_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-lane-a", "claude-opus-4-6", 600, 0, 0, 100, 0.07, true, true)), 0o600)
			} else {
				// Lane b runs and spends 300 tokens ($0.03)
				proc.setRunning(pid, true)
				_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-lane-b", "claude-opus-4-6", 250, 0, 0, 50, 0.03, false, false)), 0o600)
			}
			return nil
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-mw",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "c-mw"}
		env := []string{"PATH=" + bin}

		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		if _, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		spB, err := e.SpawnWith(run, ins[1].Claim, co, env, wf.SpawnOptions{SingleShot: true})
		if err != nil {
			t.Fatal(err)
		}

		// Lane a gets recovery offer -> answer resume -> hand out C2 (do NOT spawn C2 yet!).
		recA, err := e.HandOutAs(run, 1, co)
		if err != nil || len(recA) != 1 || recA[0].Kind != wf.InstructionRecovery {
			t.Fatalf("expected lane a recovery, got %+v, %v", recA, err)
		}
		unitA, unitB := ins[0].Name, ins[1].Name
		if err := e.Recover(run, unitA, wf.RecoveryResume); err != nil {
			t.Fatal(err)
		}
		resOfferA, err := e.HandOutAs(run, 1, co)
		if err != nil || len(resOfferA) != 1 || resOfferA[0].Name != unitA || resOfferA[0].ResumeSession != "sid-lane-a" {
			t.Fatalf("expected lane a resume offer, got %+v, %v", resOfferA, err)
		}

		// Now lane b finishes FirstN(1), early-settling lane a and ending the run while lane a has PendingResume != nil & ResumeClaim != ""!
		proc.setRunning(spB.Pid, false)
		if _, err := e.Done(run, unitB, wf.Submission{Output: json.RawMessage(`{"summary":"winner"}`)}); err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, time.Second)
		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.TotalTokens != 1000 || !approxUSD(rep.Total.CostUSD, 0.10) {
			t.Fatalf("early-settled Map withdrawal dropped PendingResume Launch 1 usage: got %+v, want 1000 tokens and $0.10", rep.Total)
		}
	})
}

func TestHeadlessResumeGracefulFallbacks(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	t.Run("custom --headless-cmd omits Resume and rejects RecoveryResume", func(t *testing.T) {
		def := hrSingleAgentDef("hr-fb-custom", "codex", false)
		state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		proc := newHRProc()
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-custom",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			Headless:        &wf.HeadlessConfig{Cmd: map[string][]string{"codex": {"codex", "exec"}}},
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, _ := e.Run(def, nil, nil)
		co := wf.Coordinator{Harness: "claude", Session: "c1"}
		ins, _ := e.HandOutAs(run, 1, co)
		if _, err := e.SpawnWith(run, ins[0].Claim, co, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		rec, _ := e.HandOutAs(run, 1, co)
		if len(rec) != 1 || rec[0].Recovery == nil || rec[0].Recovery.Resume != "" || rec[0].Recovery.ResumeSession != "" {
			t.Fatalf("custom --headless-cmd unexpectedly offered resume: %+v", rec)
		}
		if err := e.Recover(run, "hrWork#1", wf.RecoveryResume); !errors.Is(err, wf.ErrRejected) {
			t.Fatalf("Recover(resume) err = %v, want ErrRejected", err)
		}
	})

	t.Run("single-shot empty-stdout crash and missing session ID omit Resume", func(t *testing.T) {
		// Codex single-shot launch exits with empty stdout: no session ID & no response -> Resume == "".
		def := hrSingleAgentDef("hr-fb-empty", "codex", false)
		state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		proc := newHRProc()
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-empty",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, _ := e.Run(def, nil, nil)
		co := wf.Coordinator{Harness: "claude", Session: "c1"}
		ins, _ := e.HandOutAs(run, 1, co)
		if _, err := e.SpawnWith(run, ins[0].Claim, co, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		rec, _ := e.HandOutAs(run, 1, co)
		if len(rec) != 1 || rec[0].Recovery == nil || rec[0].Recovery.Resume != "" {
			t.Fatalf("empty-stdout crash offered resume: %+v", rec)
		}

		// Claude single-shot launch (pre-minted hs.Session) that crashes before emitting init or any response -> Resume == "".
		defCl := hrSingleAgentDef("hr-fb-cl-empty", "claude", false)
		stateCl := t.TempDir()
		eCl := wf.NewEngine(wf.FileJournal(stateCl), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{defCl},
			RunID:           "r-cl-empty",
			StateRoot:       stateCl,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: newHRProc(),
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(stateCl, "runs", string(r)) },
		}).(*wf.Engine)
		runCl, _ := eCl.Run(defCl, nil, nil)
		coCl := wf.Coordinator{Harness: "codex", Session: "c1"}
		insCl, _ := eCl.HandOutAs(runCl, 1, coCl)
		if _, err := eCl.SpawnWith(runCl, insCl[0].Claim, coCl, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatal(err)
		}
		recCl, _ := eCl.HandOutAs(runCl, 1, coCl)
		if len(recCl) != 1 || recCl[0].Recovery == nil || recCl[0].Recovery.Resume != "" {
			t.Fatalf("uninitialized Claude single-shot crash offered resume: %+v", recCl)
		}
	})

	t.Run("zero-pid failed start omits Resume", func(t *testing.T) {
		def := hrSingleAgentDef("hr-fb-pid0", "claude", false)
		state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		proc := newHRProc()
		proc.onStart = func(_, _ int, _ []string, _ []string, _, _, _, _ string) error {
			return fmt.Errorf("exec format error")
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-pid0",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "codex",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "c1"}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) == 0 {
			st, _ := e.Status(run)
			t.Fatalf("HandOutAs = %+v, err=%v, status=%+v", ins, err, st)
		}
		if _, err := e.SpawnWith(run, ins[0].Claim, co, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true}); err == nil {
			t.Fatal("expected SpawnWith failure")
		}
		rec, _ := e.HandOutAs(run, 1, co)
		if len(rec) != 1 || rec[0].Recovery == nil || rec[0].Recovery.Resume != "" {
			t.Fatalf("Pid==0 launch failure offered resume: %+v", rec)
		}
	})

	t.Run("codex --ephemeral forked leaf launch omits Resume while PersistLeafForks and Claude leaves offer Resume", func(t *testing.T) {
		runLeafCase := func(t *testing.T, name, childHarness, coordHarness string, persist bool) ([]string, *wf.RecoveryView) {
			t.Helper()
			d := wf.New("hr-fb-ephem-" + name)
			scout := wf.NewAgent[hrScout, hrOut](d)
			work := wf.NewAgent[hrWork, hrOut](d)
			done := wf.NewTerminal[hrDone](d, wf.Success)
			stop := wf.NewTerminal[hrStop](d, wf.Stopped)
			d.OnFailure(wf.Blocked, stop)
			d.OnFailure(wf.Unavailable, stop)
			scout.Spec(wf.PromptText("scout"), wf.Retry[hrScout](wf.Const(1), scout.To(stop, "x")))
			scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)))
			scout.Then(scout.To(work, "next"))
			work.Spec(wf.PromptText("leaf"), wf.Retry[hrWork](wf.Const(1), work.To(stop, "x")))
			work.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)), wf.ForkFrom(scout))
			work.Then(work.To(done, "done"))

			state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
			proc := newHRProc()
			proc.onStart = func(idx, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
				if childHarness == "codex" {
					_ = os.WriteFile(stdout, []byte(codexTurnStream(fmt.Sprintf("tid-ep-%d", idx), 500, 0, 50)), 0o600)
				} else {
					_ = os.WriteFile(stdout, []byte(claudeTotalCostStream(fmt.Sprintf("sid-ep-%d", idx), "claude-opus-4-6", 500, 0, 0, 50, 0.05, true, true)), 0o600)
				}
				return nil
			}
			var hlCfg *wf.HeadlessConfig
			if persist {
				hlCfg = &wf.HeadlessConfig{PersistLeafForks: true}
			}
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           wf.RunID("r-ephem-" + name),
				StateRoot:       state,
				Workspace:       ws,
				Harness:         coordHarness,
				Headless:        hlCfg,
				NoForkRetries:   true,
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := wf.Coordinator{Harness: coordHarness, Session: "c1"}
			env := []string{"PATH=" + bin}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("scout HandOutAs = %+v, %v", ins, err)
			}
			if _, err := e.SpawnWith(run, ins[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, "hrScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
				t.Fatal(err)
			}
			insW, err := e.HandOutAs(run, 1, co)
			if err != nil || len(insW) != 1 {
				t.Fatalf("work HandOutAs = %+v, %v", insW, err)
			}
			if _, err := e.SpawnWith(run, insW[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
				t.Fatal(err)
			}
			recW, err := e.HandOutAs(run, 1, co)
			if err != nil || len(recW) != 1 || recW[0].Recovery == nil {
				t.Fatalf("work recovery HandOutAs = %+v, %v", recW, err)
			}
			return proc.argvs[1], recW[0].Recovery
		}

		// 1. Default Codex leaf fork: passes --ephemeral and omits Resume.
		cxDefaultArgv, cxDefaultRec := runLeafCase(t, "cx-default", "codex", "claude", false)
		if !slices.Contains(cxDefaultArgv, "--ephemeral") {
			t.Fatalf("default Codex leaf fork must pass --ephemeral, got %v", cxDefaultArgv)
		}
		if cxDefaultRec.Resume != "" || cxDefaultRec.ResumeSession != "" {
			t.Fatalf("ephemeral Codex leaf fork must NOT offer resume: %+v", cxDefaultRec)
		}

		// 2. Codex leaf fork with PersistLeafForks: omits --ephemeral and offers Resume.
		cxPersistArgv, cxPersistRec := runLeafCase(t, "cx-persist", "codex", "claude", true)
		if slices.Contains(cxPersistArgv, "--ephemeral") {
			t.Fatalf("PersistLeafForks Codex leaf fork must omit --ephemeral, got %v", cxPersistArgv)
		}
		if cxPersistRec.Resume == "" || cxPersistRec.ResumeSession != "tid-ep-2" {
			t.Fatalf("PersistLeafForks Codex leaf fork must offer resume for tid-ep-2: %+v", cxPersistRec)
		}

		// 3. Default Claude leaf fork: omits --ephemeral and offers Resume.
		clDefaultArgv, clDefaultRec := runLeafCase(t, "cl-default", "claude", "codex", false)
		if slices.Contains(clDefaultArgv, "--ephemeral") {
			t.Fatalf("Claude leaf fork must omit --ephemeral, got %v", clDefaultArgv)
		}
		if clDefaultRec.Resume == "" || clDefaultRec.ResumeSession == "" {
			t.Fatalf("Claude leaf fork must offer resume: %+v", clDefaultRec)
		}
	})

	t.Run("historical Ephemeral true journal omits Resume on Codex and retains Resume on Claude", func(t *testing.T) {
		for _, tc := range []struct {
			childHarness string
			coordHarness string
			wantResume   bool
		}{
			{childHarness: "codex", coordHarness: "claude", wantResume: false},
			{childHarness: "claude", coordHarness: "codex", wantResume: true},
		} {
			t.Run(tc.childHarness, func(t *testing.T) {
				def := hrSingleAgentDef("hr-hist-ephem-"+tc.childHarness, tc.childHarness, false)
				state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
				proc := newHRProc()
				proc.onStart = func(_, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
					if tc.childHarness == "codex" {
						_ = os.WriteFile(stdout, []byte(codexTurnStream("tid-hist-cx", 500, 0, 50)), 0o600)
					} else {
						_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-hist-cl", "claude-opus-4-6", 500, 0, 0, 50, 0.05, true, true)), 0o600)
					}
					return nil
				}
				mkEng := func() *wf.Engine {
					return wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
						Defs:            []*wf.Def{def},
						RunID:           wf.RunID("r-hist-" + tc.childHarness),
						StateRoot:       state,
						Workspace:       ws,
						Harness:         tc.coordHarness,
						HeadlessProcess: proc,
						HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
							return wf.HarnessCheckedData{Available: true}
						},
						RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
					}).(*wf.Engine)
				}
				e1 := mkEng()
				run, err := e1.Run(def, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				co := wf.Coordinator{Harness: tc.coordHarness, Session: "coord-1"}
				ins, err := e1.HandOutAs(run, 1, co)
				if err != nil || len(ins) != 1 {
					st, _ := e1.Status(run)
					t.Fatalf("HandOutAs = %v, %v (status=%+v)", ins, err, st)
				}
				if _, err := e1.SpawnWith(run, ins[0].Claim, co, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true}); err != nil {
					t.Fatal(err)
				}

				// Rewrite the pre-v0.30 JournalHeadlessStarted record in run.db with Ephemeral: true
				// and invalidate cache_schema_version so a fresh Engine folds from events.
				dbPath := filepath.Join(state, "runs", string(run), "run.db")
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := db.Query(`SELECT seq, data FROM events WHERE kind = ?`, int(wf.JournalHeadlessStarted))
				if err != nil {
					db.Close()
					t.Fatal(err)
				}
				type patch struct {
					seq  int64
					data []byte
				}
				var patches []patch
				for rows.Next() {
					var seq int64
					var raw string
					if err := rows.Scan(&seq, &raw); err != nil {
						rows.Close()
						db.Close()
						t.Fatal(err)
					}
					var hs wf.HeadlessStartedData
					if err := json.Unmarshal([]byte(raw), &hs); err != nil {
						rows.Close()
						db.Close()
						t.Fatal(err)
					}
					hs.Ephemeral = true
					patched, err := json.Marshal(hs)
					if err != nil {
						rows.Close()
						db.Close()
						t.Fatal(err)
					}
					patches = append(patches, patch{seq: seq, data: patched})
				}
				rows.Close()
				if len(patches) == 0 {
					db.Close()
					t.Fatal("found no JournalHeadlessStarted rows to patch")
				}
				for _, p := range patches {
					if _, err := db.Exec(`UPDATE events SET data = ? WHERE seq = ?`, string(p.data), p.seq); err != nil {
						db.Close()
						t.Fatal(err)
					}
				}
				if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = 0 WHERE id = 1; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
					db.Close()
					t.Fatal(err)
				}
				db.Close()

				e2 := mkEng()
				rec, err := e2.HandOutAs(run, 1, co)
				if err != nil || len(rec) != 1 || rec[0].Recovery == nil {
					t.Fatalf("HandOutAs recovery = %+v, %v", rec, err)
				}
				hasResume := rec[0].Recovery.Resume != "" && rec[0].Recovery.ResumeSession != ""
				if hasResume != tc.wantResume {
					t.Fatalf("%s historical Ephemeral=true: hasResume=%v (Resume=%q ResumeSession=%q), want %v",
						tc.childHarness, hasResume, rec[0].Recovery.Resume, rec[0].Recovery.ResumeSession, tc.wantResume)
				}
			})
		}
	})

	t.Run("deleted session on disk at Launch 2 falls back to non-resumable offer (no infinite loop)", func(t *testing.T) {
		for _, sub := range []struct {
			name       string
			launch2Out string
		}{
			{"empty stdout stderr-only failure", ""},
			{"claude 0-turn resume_target_not_found result without init", `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":0,"session_id":"sid-del","total_cost_usd":0,"usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0},"errors":["No conversation found"],"startup_failure_reason":"resume_target_not_found"}` + "\n"},
		} {
			t.Run(sub.name, func(t *testing.T) {
				def := hrSingleAgentDef("hr-fb-del", "claude", false)
				state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
				proc := newHRProc()
				proc.onStart = func(idx, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
					if idx == 1 {
						_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-del", "claude-opus-4-6", 500, 0, 0, 50, 0.05, true, true)), 0o600)
					} else if sub.launch2Out != "" {
						_ = os.WriteFile(stdout, []byte(sub.launch2Out), 0o600)
					}
					return nil
				}
				e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{def},
					RunID:           "r-del",
					StateRoot:       state,
					Workspace:       ws,
					Harness:         "codex",
					HeadlessProcess: proc,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
				}).(*wf.Engine)
				run, _ := e.Run(def, nil, nil)
				co := wf.Coordinator{Harness: "codex", Session: "c1"}
				env := []string{"PATH=" + bin}

				ins1, _ := e.HandOutAs(run, 1, co)
				_, _ = e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
				rec1, _ := e.HandOutAs(run, 1, co)
				if rec1[0].Recovery.Resume == "" {
					t.Fatalf("Launch 1 should offer resume: %+v", rec1[0].Recovery)
				}
				_ = e.Recover(run, "hrWork#1", wf.RecoveryResume)
				ins2, _ := e.HandOutAs(run, 1, co)
				_, _ = e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})

				// Launch 2 failed to load deleted session -> fresh recovery offer has Resume == ""!
				rec2, err := e.HandOutAs(run, 1, co)
				if err != nil || len(rec2) != 1 || rec2[0].Kind != wf.InstructionRecovery {
					t.Fatalf("expected second recovery offer, got %+v, %v", rec2, err)
				}
				if rec2[0].Recovery.Resume != "" || rec2[0].Recovery.ResumeSession != "" {
					t.Fatalf("deleted session must NOT re-offer resume in a loop: %+v", rec2[0].Recovery)
				}
			})
		}
	})

	t.Run("login home change or CLI downgrade at SpawnWith clears PendingResume and re-offers without Resume", func(t *testing.T) {
		def := hrSingleAgentDef("hr-fb-home", "codex", false)
		state, ws, binOK := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		binNoResume := makeHRStubBins(t, false)
		proc := newHRProc()
		proc.onStart = func(_, _ int, _ []string, _ []string, _, stdout, _, _ string) error {
			_ = os.WriteFile(stdout, []byte(codexTurnStream("tid-home-1", 700, 0, 70)), 0o600)
			return nil
		}
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-home",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
		run, _ := e.Run(def, nil, nil)
		co := wf.Coordinator{Harness: "claude", Session: "c1"}
		env1 := []string{"PATH=" + binOK, "CODEX_HOME=/home/one"}

		ins1, _ := e.HandOutAs(run, 1, co)
		_, _ = e.SpawnWith(run, ins1[0].Claim, co, env1, wf.SpawnOptions{SingleShot: true})
		_, _ = e.HandOutAs(run, 1, co)
		if err := e.Recover(run, "hrWork#1", wf.RecoveryResume); err != nil {
			t.Fatal(err)
		}
		ins2, _ := e.HandOutAs(run, 1, co)

		// SpawnWith with changed CODEX_HOME fails and immediately emits a fresh recovery offer with Resume == "".
		envChangedHome := []string{"PATH=" + binNoResume, "CODEX_HOME=/home/two"}
		if _, err := e.SpawnWith(run, ins2[0].Claim, co, envChangedHome, wf.SpawnOptions{SingleShot: true}); err == nil {
			t.Fatal("expected SpawnWith incompatibility error on changed CODEX_HOME")
		}
		recAfter, err := e.HandOutAs(run, 1, co)
		if err != nil || len(recAfter) != 1 || recAfter[0].Kind != wf.InstructionRecovery || recAfter[0].Recovery.Resume != "" {
			t.Fatalf("expected non-resumable recovery offer after SpawnWith mismatch, got %+v, %v", recAfter, err)
		}
		// Give up and confirm Launch 1's 770 tokens were preserved through the failed SpawnWith!
		if err := e.Recover(run, "hrWork#1", wf.RecoveryGiveUp); err != nil {
			t.Fatal(err)
		}
		e.DrainEndedHeadless(run, time.Second)
		rep, _ := e.Usage(run)
		if rep.Total.TotalTokens != 770 {
			t.Fatalf("Launch 1 usage lost after failed resume SpawnWith: got %d, want 770", rep.Total.TotalTokens)
		}
	})

	t.Run("fork or rewind while PendingResume is queued loses unit as fork orphan", func(t *testing.T) {
		cd := wf.New("hr-fk-lane")
		cw := wf.NewAgent[hrWork, hrOut](cd)
		cw2 := wf.NewAgent[hrFinal, hrOut](cd)
		cok := wf.NewTerminal[hrDone](cd, wf.Success)
		cstop := wf.NewTerminal[hrStop](cd, wf.Stopped)
		cd.OnFailure(wf.Unavailable, cstop)
		cw.Spec(wf.PromptText("lane step 1"), wf.Retry[hrWork](wf.Const(2), cw.To(cstop, "x")))
		cw.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		cw.Then(cw.To(cw2, "next"))
		cw2.Spec(wf.PromptText("lane step 2"), wf.Retry[hrFinal](wf.Const(1), cw2.To(cstop, "x")))
		cw2.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
		cw2.Then(cw2.To(cok, "ok"))
		wf.Yield(cok, func(wf.Ctx) hrOut { return hrOut{Summary: "ok"} })
		wf.Yield(cstop, func(wf.Ctx) hrOut { return hrOut{} })

		d := wf.New("hr-fb-fork")
		m := wf.NewMap[hrMap](d, wf.FromValues("a", "b"), func(s string) string { return s }, wf.Typed[string, hrOut](cd))
		done := wf.NewTerminal[hrDone](d, wf.Success)
		stop := wf.NewTerminal[hrStop](d, wf.Stopped)
		m.Join(wf.Quorum(2), m.To(done, "all"), m.To(stop, "stopped"))

		state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
		proc := newHRProc()
		proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
			if idx >= 2 {
				proc.setRunning(pid, true)
			}
			_ = os.WriteFile(stdout, []byte(claudeTotalCostStream(fmt.Sprintf("sid-fk-%d", idx), "claude-opus-4-6", 300, 0, 0, 30, 0.03, idx == 1, idx == 1)), 0o600)
			return nil
		}
		reg := wf.NewAdapters()
		if err := reg.Register(hrSnapshotWorld{}); err != nil {
			t.Fatal(err)
		}
		opts := wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r-fksrc",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "codex",
			Snapshots:       true,
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}
		e := wf.NewEngine(wf.FileJournal(state), reg, opts).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "c1"}
		env := []string{"PATH=" + bin}

		ins, err := e.HandOutAs(run, 2, co)
		if err != nil || len(ins) != 2 {
			t.Fatalf("HandOutAs = %+v, %v", ins, err)
		}
		claimA, unitA := ins[0].Claim, ins[0].Name
		claimB, unitB := ins[1].Claim, ins[1].Name
		// 1. Spawn lane A (exits) and lane B; answer resume on lane A so PendingResume is recorded BEFORE lane B transitions to step 2!
		_, _ = e.SpawnWith(run, claimA, co, env, wf.SpawnOptions{SingleShot: true})
		_, _ = e.SpawnWith(run, claimB, co, env, wf.SpawnOptions{SingleShot: true})
		_, _ = e.HandOutAs(run, 2, co)
		if err := e.Recover(run, unitA, wf.RecoveryResume); err != nil {
			t.Fatalf("Recover(%s, resume): %v", unitA, err)
		}
		// 2. Lane B finishes step 1 -> transitions to hrFinal and records a WorldSnapshot while lane A has PendingResume != nil!
		proc.setRunning(9002, false)
		if _, err := e.Done(run, unitB, wf.Submission{Output: json.RawMessage(`{"summary":"b1"}`)}); err != nil {
			t.Fatalf("Done(%s): %v", unitB, err)
		}
		if _, err := e.HandOutAs(run, 2, co); err != nil {
			t.Fatal(err)
		}

		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		var snapSeq int64
		for _, r := range recs {
			if r.Kind == wf.JournalWorldSnapshot {
				var w wf.WorldSnapshotData
				if json.Unmarshal(r.Data, &w) == nil && w.Unavailable == "" {
					snapSeq = r.Seq
				}
			}
		}
		if snapSeq == 0 {
			t.Fatal("expected available WorldSnapshot while PendingResume is live")
		}

		fork, err := e.ForkSnapshot(run, snapSeq, filepath.Join(t.TempDir(), "fork"))
		if err != nil {
			t.Fatalf("ForkSnapshot while sibling PendingResume queued: %v", err)
		}
		forkOpts := opts
		forkOpts.StateRoot = fork.StateDir
		forkOpts.Workspace = fork.Workspace
		forkOpts.RunDir = func(r wf.RunID) string { return filepath.Join(fork.StateDir, "runs", string(r)) }
		fe := wf.NewEngine(wf.FileJournal(fork.StateDir), reg, forkOpts).(*wf.Engine)
		forkIns, err := fe.HandOutAs(fork.Run, 2, co)
		if err != nil || len(forkIns) == 0 {
			t.Fatalf("HandOutAs on rewound fork: %+v, %v", forkIns, err)
		}
		unitAPrefix := strings.TrimSuffix(unitA, "#1")
		foundFreshA := false
		for _, fi := range forkIns {
			if fi.ResumeSession != "" {
				t.Fatalf("rewound fork must NEVER resume source run's session: %+v", fi)
			}
			if fi.Name == unitAPrefix+"#2" {
				foundFreshA = true
			}
		}
		if !foundFreshA {
			t.Fatalf("expected rewound fork to lose PendingResume orphan and offer %s#2, got %+v", unitAPrefix, forkIns)
		}
	})
}

func TestHeadlessResumeRunDriver(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	def := hrSingleAgentDef("hr-drive", "claude", false)
	state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
	proc := newHRProc()
	mode := "turn-end"
	proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
		switch mode {
		case "turn-end":
			// Normal turn end without done -> driveChoice auto-restarts!
			_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-drv-1", "claude-opus-4-6", 200, 0, 0, 20, 0.02, false, false)), 0o600)
		case "limit":
			// Limit end -> drive pauses with exitPaused / DrivePaused and ResumeSession!
			_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-drv-2", "claude-opus-4-6", 500, 0, 0, 50, 0.05, true, true)), 0o600)
		case "resumed":
			proc.setRunning(pid, true)
			_ = os.WriteFile(stdout, []byte(claudeTotalCostStream("sid-drv-2", "claude-opus-4-6", 300, 0, 400, 30, 0.09, false, false)), 0o600)
		}
		return nil
	}
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{def},
		RunID:           "r-drv",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "codex",
		Headless:        &wf.HeadlessConfig{All: "claude"},
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	drv := &wf.RunDriver{
		Run:         run,
		Coordinator: wf.Coordinator{Harness: "codex", Session: "drv-s"},
		Environ:     []string{"PATH=" + bin},
		SingleShot:  true,
		Out:         &logBuf,
	}

	// Step 1 spawns hrWork#1 (exits with HeadlessEndTurn).
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
		t.Fatalf("Step 1 = %v, %v", st, err)
	}
	// Step 2 sees HeadlessEndTurn and auto-answers RecoveryRestart (NOT RecoveryResume!).
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing || !strings.Contains(logBuf.String(), "restart hrWork#1:") {
		t.Fatalf("Step 2 expected automatic restart on HeadlessEndTurn: st=%v err=%v log=%s", st, err, logBuf.String())
	}

	// Step 3 spawns hrWork#2, which hits HeadlessEndLimit.
	mode = "limit"
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
		t.Fatalf("Step 3 = %v, %v", st, err)
	}
	// Step 4 pauses on HeadlessEndLimit with Recovery.ResumeSession == "sid-drv-2".
	if st, err := drv.Step(e); err != nil || st != wf.DrivePaused || len(drv.Paused) != 1 || drv.Paused[0].Recovery == nil || drv.Paused[0].Recovery.ResumeSession != "sid-drv-2" {
		t.Fatalf("Step 4 expected DrivePaused with ResumeSession=sid-drv-2: st=%v err=%v paused=%+v", st, err, drv.Paused)
	}

	// Operator answers `recover r-drv hrWork#2 resume --resume-text "limit reset, finish up"`.
	if err := e.RecoverWith(run, "hrWork#2", wf.RecoveryResume, wf.RecoverOptions{ResumeText: "limit reset, finish up"}); err != nil {
		t.Fatal(err)
	}

	// Step 5 automatically hands out and spawns the resumed headless child!
	mode = "resumed"
	logBuf.Reset()
	if st, err := drv.Step(e); err != nil || st != wf.DriveGoing {
		t.Fatalf("Step 5 = %v, %v", st, err)
	}
	if !strings.Contains(logBuf.String(), "resumed hrWork#2 on claude:") || !strings.Contains(logBuf.String(), "session sid-drv-2") {
		t.Errorf("RunDriver log missing resumed line:\n%s", logBuf.String())
	}
	// Resumed child submits and Step 6 reaches DriveSucceeded.
	lastPid := 9000 + proc.starts
	proc.setRunning(lastPid, false)
	if _, err := e.Done(run, "hrWork#2", wf.Submission{Output: json.RawMessage(`{"summary":"done"}`)}); err != nil {
		t.Fatal(err)
	}
	if st, err := drv.Step(e); err != nil || st != wf.DriveSucceeded {
		t.Fatalf("Step 6 = %v, %v", st, err)
	}
	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	// hrWork#1 (220, $0.02) + hrWork#2 (550 + 330 = 880, cum $0.09) = 1100 tokens, $0.11!
	if rep.Total.TotalTokens != 1100 || !approxUSD(rep.Total.CostUSD, 0.11) {
		t.Fatalf("RunDriver final usage = %+v, want 1100 tokens and $0.11", rep.Total)
	}
}

func TestHeadlessResumeSQLiteCacheAndReplay(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	def := hrSingleAgentDef("hr-sqlite-replay", "codex", false)
	state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
	proc := newHRProc()
	proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
		if idx == 1 {
			_ = os.WriteFile(stdout, []byte(codexTurnStream("tid-sq-1", 1000, 0, 100)), 0o600)
		} else {
			proc.setRunning(pid, true)
			_ = os.WriteFile(stdout, []byte(codexTurnStream("tid-sq-1", 1600, 0, 180)), 0o600)
		}
		return nil
	}
	mkEng := func() *wf.Engine {
		return wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-sq",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "claude",
			HeadlessProcess: proc,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
			RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)
	}

	e1 := mkEng()
	run, err := e1.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "c-sq"}
	env := []string{"PATH=" + bin}

	ins1, _ := e1.HandOutAs(run, 1, co)
	if _, err := e1.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.HandOutAs(run, 1, co); err != nil {
		t.Fatal(err)
	}
	if err := e1.RecoverWith(run, "hrWork#1", wf.RecoveryResume, wf.RecoverOptions{ResumeText: "sqlite roundtrip"}); err != nil {
		t.Fatal(err)
	}

	// Reopen SQLite run.db mid-PendingResume (before resume hand-out) under foldcheck.
	e2 := mkEng()
	ins2, err := e2.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 || ins2[0].ResumeSession != "tid-sq-1" {
		t.Fatalf("after SQLite reopen 1, HandOutAs = %+v, %v", ins2, err)
	}

	// Reopen SQLite run.db again while PendingResume != nil && ResumeClaim != "" under foldcheck.
	e3 := mkEng()
	sp2, err := e3.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil || sp2.ResumeOf != "tid-sq-1" {
		t.Fatalf("after SQLite reopen 2, SpawnWith = %+v, %v", sp2, err)
	}
	proc.setRunning(sp2.Pid, false)
	if _, err := e3.Done(run, "hrWork#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	e3.DrainEndedHeadless(run, time.Second)

	// Verify run.db is materialized at cache_schema_version 9 and downgrade to 7 transparently rebuilds under foldcheck.
	dbPath := filepath.Join(state, "runs", string(run), "run.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotCacheVer int
	if err := db.QueryRow(`SELECT cache_schema_version FROM store_meta WHERE id = 1`).Scan(&gotCacheVer); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if gotCacheVer != 10 {
		db.Close()
		t.Fatalf("cache_schema_version = %d, want 10", gotCacheVer)
	}
	if _, err := db.Exec(`UPDATE store_meta SET cache_schema_version = 7 WHERE id = 1; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	e4 := mkEng()
	st4, err := e4.Status(run)
	if err != nil || st4.Phase != wf.RunEnded || st4.Outcome != wf.Success {
		t.Fatalf("Status after v7->v8 cache fallback = %+v, %v", st4, err)
	}
	rep4, err := e4.Usage(run)
	if err != nil || rep4.Total.TotalTokens != 1780 {
		t.Fatalf("Usage after v7->v8 cache fallback = %+v, %v (want 1780)", rep4, err)
	}

	// Verify wf.Replay replays the journal with a headless recovery resume cleanly (0 differences).
	recs, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	replayRep, err := wf.Replay(recs, def, filepath.Join(state, "runs", string(run)))
	if err != nil {
		t.Fatalf("wf.Replay error: %v", err)
	}
	if replayRep.Stop.Kind != "ended" || len(replayRep.Differences) != 0 {
		t.Fatalf("wf.Replay differences on headless-resumed run: %s", replayRep)
	}
}

// TestHeadlessResumeTTLAndArgvIntegration verifies that B1 (cache-write 5m/1h
// TTL splits, session identity, and bounded Argv journaling), B2 (SpawnGraph
// NodeSpec Model/Effort overrides), C1 (NodeSpec ToolPolicy), and C2 (in-place
// headless session resume) compose cleanly across normal and resumed launches.
func TestHeadlessResumeTTLAndArgvIntegration(t *testing.T) {
	type nodeIn struct{ K string }
	tmpl := wf.New("hr-sg-worker")
	wf.Typed[nodeIn, hrOut](tmpl)
	w := wf.NewAgent[hrWork, hrOut](tmpl)
	wDone := wf.NewTerminal[hrDone](tmpl, wf.Success)
	wStop := wf.NewTerminal[hrStop](tmpl, wf.Stopped)
	tmpl.OnFailure(wf.Blocked, wStop)
	tmpl.OnFailure(wf.Unavailable, wStop)
	w.Spec(wf.PromptText("node work"), wf.Retry[hrWork](wf.Const(1), w.To(wStop, "x")))
	w.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")), wf.ModelTier(wf.TierLight))
	w.Then(w.To(wDone, "ok"))

	rootDef := wf.New("hr-sg-stack")
	sg := wf.NewSpawnGraph[hrMap](rootDef, func(wf.Ctx) (wf.GraphSpec, error) {
		return wf.GraphSpec{
			Nodes: []wf.NodeSpec{{
				ID:       "n1",
				Template: "w",
				Input:    nodeIn{K: "1"},
				Model:    "claude-sonnet-4-6",
				Effort:   "high",
				Tools:    &wf.ToolPolicy{NoMCP: true, DisallowedTools: []string{"WebFetch"}},
			}},
		}, nil
	}).Template("w", tmpl).Bounds(wf.GraphBounds{MaxNodes: 4, MaxDepth: 2})
	sgDone := wf.NewTerminal[hrDone](rootDef, wf.Success)
	sgStop := wf.NewTerminal[hrStop](rootDef, wf.Stopped)
	rootDef.OnFailure(wf.Blocked, sgStop)
	rootDef.OnFailure(wf.Unavailable, sgStop)
	sg.Join(wf.AllOK(), sg.To(sgDone, "ok"), sg.To(sgStop, "partial"))

	state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
	proc := newHRProc()
	proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
		switch idx {
		case 1:
			stream := `{"type":"system","subtype":"init","session_id":"sid-ttl-1","model":"claude-sonnet-4-6","mcp_servers":[]}` + "\n" +
				`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"sid-ttl-1","total_cost_usd":0.10,"usage":{"input_tokens":100,"cache_creation_input_tokens":400,"cache_read_input_tokens":1000,"output_tokens":40,"cache_creation":{"ephemeral_5m_input_tokens":300,"ephemeral_1h_input_tokens":100}}}` + "\n"
			_ = os.WriteFile(stdout, []byte(stream), 0o600)
			proc.setRunning(pid, false)
		case 2:
			stream := `{"type":"system","subtype":"init","session_id":"sid-ttl-1","model":"claude-sonnet-4-6","mcp_servers":[]}` + "\n" +
				`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"sid-ttl-1","total_cost_usd":0.16,"usage":{"input_tokens":50,"cache_creation_input_tokens":200,"cache_read_input_tokens":1500,"output_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":50,"ephemeral_1h_input_tokens":150}}}` + "\n"
			_ = os.WriteFile(stdout, []byte(stream), 0o600)
			proc.setRunning(pid, true)
		}
		return nil
	}
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{rootDef},
		RunID:           "r-stack",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "codex",
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(rootDef, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "codex", Session: "c1"}
	env := []string{"PATH=" + bin}

	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %+v, %v", ins1, err)
	}
	if ins1[0].Dispatch.Model != "claude-sonnet-4-6" || ins1[0].Dispatch.Effort != "high" || ins1[0].Tools == nil || !ins1[0].Tools.NoMCP {
		t.Fatalf("HandOutAs 1 missing NodeSpec Model/Effort/Tools: %+v tools=%+v", ins1[0].Dispatch, ins1[0].Tools)
	}
	sp1, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}

	recOffer, err := e.HandOutAs(run, 1, co)
	if err != nil || len(recOffer) != 1 || recOffer[0].Recovery == nil || recOffer[0].Recovery.ResumeSession != "sid-ttl-1" {
		t.Fatalf("expected recovery resume offer for sid-ttl-1, got %+v, %v", recOffer, err)
	}
	if err := e.Recover(run, sp1.Unit, wf.RecoveryResume); err != nil {
		t.Fatal(err)
	}

	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %+v, %v", ins2, err)
	}
	if ins2[0].ResumeSession != "sid-ttl-1" || ins2[0].Dispatch.Model != "claude-sonnet-4-6" || ins2[0].Dispatch.Effort != "high" || ins2[0].Tools == nil || !ins2[0].Tools.NoMCP {
		t.Fatalf("resumed HandOutAs missing ResumeSession/Model/Effort/Tools: %+v tools=%+v", ins2[0], ins2[0].Tools)
	}
	sp2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	proc.setRunning(sp2.Pid, false)
	if _, err := e.Done(run, sp1.Unit, wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	e.DrainEndedHeadless(run, time.Second)

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Units) != 1 {
		t.Fatalf("rep.Units = %+v, want 1 unit", rep.Units)
	}
	u := rep.Units[0]
	if u.CacheWriteTokens != 600 || u.CacheWrite5mTokens != 350 || u.CacheWrite1hTokens != 250 {
		t.Fatalf("resumed TTL usage = (cw=%d, 5m=%d, 1h=%d), want (600, 350, 250)", u.CacheWriteTokens, u.CacheWrite5mTokens, u.CacheWrite1hTokens)
	}
	if u.CacheWrite5mTokens+u.CacheWrite1hTokens > u.CacheWriteTokens {
		t.Fatalf("TTL split exceeds CacheWriteTokens: %+v", u)
	}
	if u.Effort != "high" || u.Model != "claude-sonnet-4-6" || u.SessionID != "sid-ttl-1" {
		t.Fatalf("resumed unit metadata = (model=%q, effort=%q, session=%q), want (claude-sonnet-4-6, high, sid-ttl-1)", u.Model, u.Effort, u.SessionID)
	}
	if math.Abs(u.CostUSD-0.16) > 1e-9 || !u.CostReported {
		t.Fatalf("resumed cost = (%v, %v), want (0.16, true)", u.CostUSD, u.CostReported)
	}

	// Verify both normal and resumed started launches journaled bounded Argv with NoMCP + DisallowedTools.
	recs, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	var startedArgvs [][]string
	for _, r := range recs {
		if r.Kind != wf.JournalHeadlessStarted {
			continue
		}
		var hs wf.HeadlessStartedData
		if err := json.Unmarshal(r.Data, &hs); err != nil {
			t.Fatal(err)
		}
		if hs.Pid > 0 {
			startedArgvs = append(startedArgvs, hs.Argv)
		}
	}
	if len(startedArgvs) != 2 {
		t.Fatalf("started HeadlessStartedData records = %d, want 2", len(startedArgvs))
	}
	a1, a2 := strings.Join(startedArgvs[0], " "), strings.Join(startedArgvs[1], " ")
	if !strings.Contains(a1, "--strict-mcp-config") || !strings.Contains(a1, "--disallowedTools WebFetch") || strings.Contains(a1, "--resume") {
		t.Fatalf("launch 1 journaled argv = %s", a1)
	}
	if !strings.Contains(a2, "--resume sid-ttl-1") || !strings.Contains(a2, "--strict-mcp-config") || !strings.Contains(a2, "--disallowedTools WebFetch") || !strings.Contains(a2, "--model claude-sonnet-4-6") || !strings.Contains(a2, "--effort high") {
		t.Fatalf("launch 2 journaled argv = %s", a2)
	}
}

func TestCodexResumedMultiCallRolloutNoDoubleCountedCacheDrops(t *testing.T) {
	d := wf.New("hr-cx-resumed-rollout")
	scout := wf.NewAgent[hrScout, hrOut](d)
	work := wf.NewAgent[hrWork, hrOut](d)
	done := wf.NewTerminal[hrDone](d, wf.Success)
	stop := wf.NewTerminal[hrStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)
	scout.Spec(wf.PromptText("resumed multi-call scout"), wf.Retry[hrScout](wf.Const(1), scout.To(stop, "x")))
	scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")))
	scout.Then(scout.To(work, "next"))
	work.Spec(wf.PromptText("forked downstream child"), wf.Retry[hrWork](wf.Const(1), work.To(stop, "x")))
	work.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("codex")), wf.ForkFrom(scout))
	work.Then(work.To(done, "done"))

	state, ws, bin := t.TempDir(), t.TempDir(), makeHRStubBins(t, true)
	codexHome := t.TempDir()
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "12", "20")
	if err := os.MkdirAll(rolloutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scoutRollout := filepath.Join(rolloutDir, "rollout-2026-12-20T05-00-00-tid-res-mc.jsonl")
	childRollout := filepath.Join(rolloutDir, "rollout-2026-12-20T05-05-00-tid-res-child.jsonl")

	toolStream := func(tid string, in, cached, out int64) string {
		return fmt.Sprintf(
			"{\"type\":\"thread.started\",\"thread_id\":%q}\n{\"type\":\"turn.started\"}\n{\"type\":\"item.completed\",\"item\":{\"id\":\"c1\",\"type\":\"command_execution\",\"command\":\"ls\"}}\n{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":%d,\"cached_input_tokens\":%d,\"output_tokens\":%d}}\n",
			tid, in, cached, out,
		)
	}

	proc := newHRProc()
	proc.onStart = func(idx, pid int, _ []string, _ []string, _, stdout, _, _ string) error {
		switch idx {
		case 1:
			// Launch 1 of Scout: 2 calls with 1 cache drop (10000 -> 3000 = 7000 lost), then exits without done.
			// Call 1: in=12000, cached=10000 (uncached=2000, cr=10000)
			// Call 2: in=5500,  cached=3000  (uncached=2500, cr=3000) -> drop #1 = 7000!
			l1Lines := strings.Join([]string{
				`{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
				`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":12000,"cached_input_tokens":10000,"output_tokens":60,"total_tokens":12060},"last_token_usage":{"input_tokens":12000,"cached_input_tokens":10000,"output_tokens":60,"total_tokens":12060}}}}`,
				`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":17500,"cached_input_tokens":13000,"output_tokens":120,"total_tokens":17620},"last_token_usage":{"input_tokens":5500,"cached_input_tokens":3000,"output_tokens":60,"total_tokens":5560}}}}`,
			}, "\n") + "\n"
			if err := os.WriteFile(scoutRollout, []byte(l1Lines), 0o600); err != nil {
				return err
			}
			_ = os.WriteFile(stdout, []byte(toolStream("tid-res-mc", 17500, 13000, 120)), 0o600)
			proc.setRunning(pid, false)
		case 2:
			// Launch 2 (`codex exec resume tid-res-mc`): appends 2 more calls to scoutRollout with 1 more cache drop
			// (11000 -> 2000 = 9000 lost; Call 4 context = 6000).
			l2Append := strings.Join([]string{
				`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":30000,"cached_input_tokens":24000,"output_tokens":190,"total_tokens":30190},"last_token_usage":{"input_tokens":12500,"cached_input_tokens":11000,"output_tokens":70,"total_tokens":12570}}}}`,
				`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":36000,"cached_input_tokens":26000,"output_tokens":260,"total_tokens":36260},"last_token_usage":{"input_tokens":6000,"cached_input_tokens":2000,"output_tokens":70,"total_tokens":6070}}}}`,
			}, "\n") + "\n"
			f, err := os.OpenFile(scoutRollout, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, wErr := f.WriteString(l2Append)
			_ = f.Close()
			if wErr != nil {
				return wErr
			}
			_ = os.WriteFile(stdout, []byte(toolStream("tid-res-mc", 36000, 26000, 260)), 0o600)
			proc.setRunning(pid, true)
		case 3:
			// Downstream forked child reads 5000 cached tokens against Scout's Call-4 context (6000) -> ForkCacheHit!
			cLines := strings.Join([]string{
				`{"type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
				`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":42500,"cached_input_tokens":31000,"output_tokens":310,"total_tokens":42810},"last_token_usage":{"input_tokens":6500,"cached_input_tokens":5000,"output_tokens":50,"total_tokens":6550}}}}`,
			}, "\n") + "\n"
			if err := os.WriteFile(childRollout, []byte(cLines), 0o600); err != nil {
				return err
			}
			_ = os.WriteFile(stdout, []byte(toolStream("tid-res-child", 42500, 31000, 310)), 0o600)
			proc.setRunning(pid, true)
		}
		return nil
	}

	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-cx-res-mc",
		StateRoot:       state,
		Workspace:       ws,
		Harness:         "claude",
		Headless:        &wf.HeadlessConfig{PersistLeafForks: true},
		HeadlessProcess: proc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "c-res-mc"}
	env := []string{"PATH=" + bin, "CODEX_HOME=" + codexHome}

	// Launch 1 of Scout exits without done -> offered for resume -> resumed in Launch 2.
	ins1, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins1) != 1 {
		t.Fatalf("HandOutAs 1 = %+v, %v", ins1, err)
	}
	sp1, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	recOffer, err := e.HandOutAs(run, 1, co)
	if err != nil || len(recOffer) != 1 || recOffer[0].Recovery == nil || recOffer[0].Recovery.ResumeSession != "tid-res-mc" {
		t.Fatalf("expected resume offer for tid-res-mc: %+v, %v", recOffer, err)
	}
	if err := e.Recover(run, sp1.Unit, wf.RecoveryResume); err != nil {
		t.Fatal(err)
	}
	ins2, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins2) != 1 {
		t.Fatalf("HandOutAs 2 = %+v, %v", ins2, err)
	}
	sp2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	proc.setRunning(sp2.Pid, false)
	if _, err := e.Done(run, "hrScout#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}

	// Downstream forked child launches and settles.
	ins3, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins3) != 1 {
		t.Fatalf("HandOutAs 3 = %+v, %v", ins3, err)
	}
	sp3, err := e.SpawnWith(run, ins3[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	if sp3.ForkOf != "tid-res-mc" {
		t.Fatalf("sp3.ForkOf = %q, want tid-res-mc", sp3.ForkOf)
	}
	proc.setRunning(sp3.Pid, false)
	if _, err := e.Done(run, "hrWork#1", wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	e.DrainEndedHeadless(run, time.Second)

	rep, err := e.Usage(run)
	if err != nil {
		t.Fatal(err)
	}
	byUnit := map[string]wf.UnitUsageRow{}
	for _, u := range rep.Units {
		byUnit[u.UnitName] = u
	}
	scoutRow := byUnit["hrScout#1"]
	// Total drops across Launch 1 (1 drop = 7000) + Launch 2 (1 drop = 9000) MUST be 2 (16000), never 3 (23000)!
	if scoutRow.CacheDropCount != 2 || scoutRow.CacheDropLostTokens != 16000 {
		t.Fatalf("resumed scout cache drops = (%d, %d), want (2, 16000)", scoutRow.CacheDropCount, scoutRow.CacheDropLostTokens)
	}
	// FirstTurn* comes from Call 1 (2000 uncached, 10000 cached).
	if scoutRow.FirstTurnInputTokens != 2000 || scoutRow.FirstTurnCacheReadTokens != 10000 {
		t.Fatalf("resumed scout FirstTurn = (in=%d, cr=%d), want (2000, 10000)", scoutRow.FirstTurnInputTokens, scoutRow.FirstTurnCacheReadTokens)
	}
	// Forked child confirms Scout's final context came from Call 4 (6000) and evaluated ForkCacheHit!
	workRow := byUnit["hrWork#1"]
	if workRow.ForkCacheStatus != wf.ForkCacheHit || workRow.ForkParentContext != 6000 {
		t.Fatalf("forked child after resumed scout = (status=%q, parentCtx=%d), want (hit, 6000)", workRow.ForkCacheStatus, workRow.ForkParentContext)
	}
}
