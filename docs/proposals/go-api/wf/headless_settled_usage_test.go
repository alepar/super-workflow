package wf_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// streamProc is a fake HeadlessProcess that records each launch's stdout path,
// pid, and live flag so tests can write stream JSONL and toggle HeadlessExited.
type streamProc struct {
	nextPid int
	live    map[int]bool
	outs    map[int]string
}

func newStreamProc() *streamProc {
	return &streamProc{
		nextPid: 5000,
		live:    map[int]bool{},
		outs:    map[int]string{},
	}
}

func (p *streamProc) Start(_, _ []string, _, _, outFile, _, _ string) (int, uint64, error) {
	p.nextPid++
	pid := p.nextPid
	p.live[pid] = true
	p.outs[pid] = outFile
	return pid, uint64(pid), nil
}

func (p *streamProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	if p.live[h.Pid] {
		return wf.HeadlessRunning
	}
	return wf.HeadlessExited
}

func (p *streamProc) Stop(h wf.HeadlessStartedData) error {
	p.live[h.Pid] = false
	return nil
}

func (p *streamProc) Sandboxed() string { return "" }

type (
	hsStep1 struct{}
	hsStep2 struct{}
)

func twoStepHeadlessDef(name, target string) *wf.Def {
	d := wf.New(name)
	a1 := wf.NewAgent[hsStep1, clAnswer](d)
	a2 := wf.NewAgent[hsStep2, clAnswer](d)
	done := wf.NewTerminal[clDone](d, wf.Success)
	gaveUp := wf.NewTerminal[clGaveUp](d, wf.Stopped)
	d.OnFailure(wf.Blocked, gaveUp)
	d.OnFailure(wf.Unavailable, gaveUp)
	a1.Spec(wf.PromptText("step 1"), wf.Retry[hsStep1](wf.Const(1), a1.To(gaveUp, "gave up")))
	to2 := a1.To(a2, "next")
	a1.Route(func(clAnswer, wf.Ctx) wf.Edge[hsStep1] { return to2 }, to2)
	a1.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(target)))

	a2.Spec(wf.PromptText("step 2"), wf.Retry[hsStep2](wf.Const(1), a2.To(gaveUp, "gave up")))
	toDone := a2.To(done, "ok")
	a2.Route(func(clAnswer, wf.Ctx) wf.Edge[hsStep2] { return toDone }, toDone)
	a2.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(target)))
	return d
}

func singleStepHeadlessDef(name, target string) *wf.Def {
	return clFamilyDef(name, wf.FamilyNamed(target), wf.TierTop)
}

// B7: settled headless units (done, failed, lost/killed) preserve Pid, Stream,
// Handle and Harness in Status() across both SQLite (FileJournal) and MemJournal.
func TestSettledHeadlessUnitsPreservePidStreamHandle(t *testing.T) {
	for _, backend := range []string{"sqlite", "mem"} {
		t.Run(backend, func(t *testing.T) {
			for _, outcome := range []string{"done", "failed", "lost"} {
				t.Run(outcome, func(t *testing.T) {
					stateDir := t.TempDir()
					var j wf.Journal
					if backend == "sqlite" {
						j = wf.FileJournal(stateDir)
					} else {
						j = wf.MemJournal()
					}
					d := singleStepHeadlessDef("settled-"+outcome, "claude")
					p := newStreamProc()
					opts := wf.EngineOptions{
						Defs:            []*wf.Def{d},
						RunID:           "r1",
						StateRoot:       stateDir,
						Workspace:       t.TempDir(),
						Harness:         "codex",
						Headless:        &wf.HeadlessConfig{HandleEnv: "SEAT_NAME"},
						HeadlessProcess: p,
						HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
							return wf.HarnessCheckedData{Available: true}
						},
					}
					e := wf.NewEngine(j, wf.NewAdapters(), opts).(*wf.Engine)
					run, err := e.Run(d, nil, nil)
					if err != nil {
						t.Fatal(err)
					}
					co := wf.Coordinator{Harness: "codex", Session: "coord-1"}
					ins, err := e.HandOutAs(run, 1, co)
					if err != nil || len(ins) != 1 {
						t.Fatalf("HandOutAs: %v (%d)", err, len(ins))
					}
					res, err := e.Spawn(run, ins[0].Claim, co, nil)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
						t.Fatal(err)
					}
					// Grab the live UnitStatus to compare against after settling.
					liveSt, err := e.Status(run)
					if err != nil {
						t.Fatal(err)
					}
					var liveUnit wf.UnitStatus
					for _, u := range liveSt.Units {
						if u.Name == ins[0].Name {
							liveUnit = u
						}
					}
					if liveUnit.Pid != res.Pid || liveUnit.Stream == "" || liveUnit.Handle == "" || liveUnit.Harness != "claude" {
						t.Fatalf("live unit missing headless metadata: %+v", liveUnit)
					}

					switch outcome {
					case "done":
						if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
							t.Fatal(err)
						}
					case "failed":
						if _, err := e.Failed(run, ins[0].Name, "boom"); err != nil {
							t.Fatal(err)
						}
					case "lost":
						p.live[res.Pid] = false
						if _, err := e.HandOutAs(run, 0, co); err != nil {
							t.Fatal(err)
						}
						if err := e.Recover(run, ins[0].Name, wf.RecoveryRestart); err != nil {
							t.Fatal(err)
						}
					}

					st, err := e.Status(run)
					if err != nil {
						t.Fatal(err)
					}
					var settled wf.UnitStatus
					found := false
					for _, u := range st.Units {
						if u.Name == ins[0].Name {
							settled = u
							found = true
						}
					}
					if !found {
						t.Fatalf("settled unit %s missing from status: %+v", ins[0].Name, st.Units)
					}
					if settled.State != outcome {
						t.Errorf("state = %q, want %q", settled.State, outcome)
					}
					if settled.Pid != liveUnit.Pid || settled.Stream != liveUnit.Stream || settled.Handle != liveUnit.Handle || settled.Harness != "claude" {
						t.Errorf("settled unit lost headless metadata:\n got %+v\nwant pid=%d stream=%q handle=%q harness=claude",
							settled, liveUnit.Pid, liveUnit.Stream, liveUnit.Handle)
					}
				})
			}
		})
	}
}

// B8: wf tail works on a settled (completed) headless unit now that Status
// preserves its stream and pid.
func TestTailOnSettledHeadlessUnit(t *testing.T) {
	e := newHeadlessE2E(t, "generic")
	t.Setenv("WF_TEST_FAKE_MODE", "single")
	e.must("run", "family-none", "--run-id", "r1", "--workspace", e.ws, "--headless", "claude")
	e.must("drive", "r1", "--poll", "100ms")

	// Verify tail works on the settled unit and points to its stdout stream.
	var ut wf.UnitTail
	if err := json.Unmarshal([]byte(e.must("tail", "r1", "clAsk#1", "--json")), &ut); err != nil {
		t.Fatal(err)
	}
	if ut.Unit != "clAsk#1" || ut.State != "done" || ut.Pid == 0 || ut.Stream == "" {
		t.Fatalf("tail --json on settled unit = %+v", ut)
	}
	// Populate the settled unit's stream file with Claude stream-json and verify tail reads it.
	streamBody := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}},{"type":"text","text":"All tests pass."}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","usage":{"input_tokens":50,"cache_creation_input_tokens":10,"output_tokens":20}}` + "\n"
	if err := os.WriteFile(ut.Stream, []byte(streamBody), 0o600); err != nil {
		t.Fatal(err)
	}
	out := e.must("tail", "r1", "clAsk#1")
	for _, want := range []string{"clAsk#1: done on claude (pid ", "stream: ", "last tool call: Bash", "last message: All tests pass.", "turn-ended (success completed)"} {
		if !strings.Contains(out, want) {
			t.Errorf("tail on settled unit lacks %q:\n%s", want, out)
		}
	}
	if err := json.Unmarshal([]byte(e.must("tail", "r1", "clAsk#1", "--json")), &ut); err != nil {
		t.Fatal(err)
	}
	if ut.Ended != "turn-ended" || ut.LastMessage != "All tests pass." || !strings.HasPrefix(ut.LastTool, "Bash ") {
		t.Errorf("tail --json after stream write = %+v", ut)
	}
}

// G13/B14: headless token usage from public stdout streams is harvested once
// when the child process reaches HeadlessExited, never double-counted, and
// never clobbers an explicit usage attachment.
func TestHeadlessUsageHarvestedIdempotentlyOnExit(t *testing.T) {
	cases := []struct {
		name       string
		harness    string
		streamBody string
		wantTokens int
	}{
		{
			name:    "claude",
			harness: "claude",
			streamBody: `{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}` + "\n" +
				`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":9000,"output_tokens":25}}` + "\n",
			wantTokens: 175,
		},
		{
			name:    "codex multi-turn",
			harness: "codex",
			streamBody: `{"type":"turn.started"}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":60,"cached_input_tokens":20,"output_tokens":10}}` + "\n" +
				`{"type":"turn.started"}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":90,"cached_input_tokens":30,"output_tokens":15}}` + "\n",
			wantTokens: 125,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			j := wf.FileJournal(stateDir)
			d := singleStepHeadlessDef("usage-"+tc.harness, tc.harness)
			p := newStreamProc()
			coordHarness := "codex"
			if tc.harness == "codex" {
				coordHarness = "claude"
			}
			opts := wf.EngineOptions{
				Defs:            []*wf.Def{d},
				RunID:           "r1",
				StateRoot:       stateDir,
				Workspace:       t.TempDir(),
				Harness:         coordHarness,
				HeadlessProcess: p,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
			}
			e := wf.NewEngine(j, wf.NewAdapters(), opts).(*wf.Engine)
			run, err := e.Run(d, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := wf.Coordinator{Harness: coordHarness, Session: "coord-1"}
			ins, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins) != 1 {
				t.Fatalf("HandOutAs: %v (%d)", err, len(ins))
			}
			res, err := e.Spawn(run, ins[0].Claim, co, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p.outs[res.Pid], []byte(tc.streamBody), 0o600); err != nil {
				t.Fatal(err)
			}
			// Child calls Done while its CLI process is still live: no tokens harvested yet.
			if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
				t.Fatal(err)
			}
			if st, err := e.Status(run); err != nil || st.Tokens != 0 {
				t.Fatalf("while still live: tokens=%d err=%v, want 0", st.Tokens, err)
			}

			// Child exits: next drive harvests tokens once.
			p.live[res.Pid] = false
			if _, err := e.HandOutAs(run, 0, co); err != nil {
				t.Fatal(err)
			}
			if st, err := e.Status(run); err != nil || st.Tokens != tc.wantTokens {
				t.Fatalf("after exit: tokens=%d err=%v, want %d", st.Tokens, err, tc.wantTokens)
			}

			// Another drive does not double-count.
			if _, err := e.HandOutAs(run, 0, co); err != nil {
				t.Fatal(err)
			}
			if st, err := e.Status(run); err != nil || st.Tokens != tc.wantTokens {
				t.Fatalf("after second drive: tokens=%d err=%v, want %d", st.Tokens, err, tc.wantTokens)
			}
			recs, err := wf.ReadJournal(stateDir, run)
			if err != nil {
				t.Fatal(err)
			}
			attached := 0
			for _, r := range recs {
				if r.Kind == wf.JournalMetadataAttached {
					attached++
				}
			}
			if attached != 1 {
				t.Fatalf("metadata_attached count = %d, want 1", attached)
			}
		})
	}

	t.Run("explicit usage is not clobbered or double-counted", func(t *testing.T) {
		stateDir := t.TempDir()
		j := wf.MemJournal()
		d := singleStepHeadlessDef("usage-explicit", "claude")
		p := newStreamProc()
		opts := wf.EngineOptions{
			Defs:            []*wf.Def{d},
			RunID:           "r1",
			StateRoot:       stateDir,
			Workspace:       t.TempDir(),
			Harness:         "codex",
			HeadlessProcess: p,
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
		}
		e := wf.NewEngine(j, wf.NewAdapters(), opts).(*wf.Engine)
		run, err := e.Run(d, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		co := wf.Coordinator{Harness: "codex", Session: "coord-1"}
		ins, err := e.HandOutAs(run, 1, co)
		if err != nil || len(ins) != 1 {
			t.Fatalf("HandOutAs: %v (%d)", err, len(ins))
		}
		res, err := e.Spawn(run, ins[0].Claim, co, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.outs[res.Pid], []byte(`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":500,"output_tokens":100}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Child explicitly submits usage=42 on Done.
		if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`), Tokens: 42}); err != nil {
			t.Fatal(err)
		}
		p.live[res.Pid] = false
		if _, err := e.HandOutAs(run, 0, co); err != nil {
			t.Fatal(err)
		}
		if st, err := e.Status(run); err != nil || st.Tokens != 42 {
			t.Fatalf("tokens = %d (err %v), want 42 (explicit usage preserved)", st.Tokens, err)
		}
	})
}

// G13/B14: RunBudget.Tokens trips on harvested headless token usage before the
// next agent step is issued.
func TestRunBudgetTokensTripsOnHarvestedHeadlessUsage(t *testing.T) {
	stateDir := t.TempDir()
	j := wf.FileJournal(stateDir)
	d := twoStepHeadlessDef("budget-headless", "claude")
	p := newStreamProc()
	opts := wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r1",
		StateRoot:       stateDir,
		Workspace:       t.TempDir(),
		Harness:         "codex",
		RunBudget:       wf.RunBudget{Tokens: 100},
		HeadlessProcess: p,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
	}
	e := wf.NewEngine(j, wf.NewAdapters(), opts).(*wf.Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "codex", Session: "coord-1"}
	ins, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs: %v (%d)", err, len(ins))
	}
	res, err := e.Spawn(run, ins[0].Claim, co, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PromptClaim(run, ins[0].Name, ins[0].Claim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.outs[res.Pid], []byte(`{"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":110,"cache_creation_input_tokens":20,"output_tokens":20}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Mark process exited so Done's drive harvests the 150 tokens before step2 is issued.
	p.live[res.Pid] = false
	if _, err := e.Done(run, ins[0].Name, wf.Submission{Output: json.RawMessage(`{"OK":true}`)}); err != nil {
		t.Fatal(err)
	}
	st, err := e.Status(run)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tokens != 150 {
		t.Errorf("tokens = %d, want 150", st.Tokens)
	}
	if !st.Stopped || st.BudgetStop != "run budget spent: 150 tokens" {
		t.Fatalf("run status: stopped=%v budgetStop=%q, want stopped with 'run budget spent: 150 tokens'", st.Stopped, st.BudgetStop)
	}
}
