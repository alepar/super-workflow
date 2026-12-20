package wf_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	hssAsk   struct{}
	hssAsk2  struct{}
	hssDone  struct{}
	hssStop  struct{}
	hssReply struct {
		OK bool `json:"OK"`
	}
)

type envCaptureProc struct {
	mu     sync.Mutex
	starts int
	envs   [][]string
	argvs  [][]string
	stdins []string
	outs   []string
}

func (p *envCaptureProc) Start(argv, env []string, _, stdin, stdout, _, _ string) (int, uint64, error) {
	inBytes, _ := os.ReadFile(stdin)
	if err := os.MkdirAll(filepath.Dir(stdout), 0o755); err != nil {
		return 0, 0, err
	}
	_ = os.WriteFile(stdout, []byte(drTurnEnded), 0o600)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	pid := 9100 + p.starts
	p.envs = append(p.envs, slices.Clone(env))
	p.argvs = append(p.argvs, slices.Clone(argv))
	p.stdins = append(p.stdins, string(inBytes))
	p.outs = append(p.outs, stdout)
	return pid, uint64(pid), nil
}

func (p *envCaptureProc) State(wf.HeadlessStartedData) wf.HeadlessState { return wf.HeadlessExited }
func (p *envCaptureProc) Stop(wf.HeadlessStartedData) error             { return nil }
func (p *envCaptureProc) Sandboxed() string                             { return "" }

func makeAllStubBins(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"claude", "codex", "agy"} {
		script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"" + name + " 9.9.9\"; exit 0; fi\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func buildHSSDef(t *testing.T, name string, useTemplate bool, family wf.Family, writable bool, extraInputs ...wf.Input) *wf.Def {
	t.Helper()
	d := wf.New(name)
	a := wf.NewAgent[hssAsk, hssReply](d)
	done := wf.NewTerminal[hssDone](d, wf.Success)
	stop := wf.NewTerminal[hssStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	if useTemplate {
		assets := t.TempDir()
		tmpl := "Inspect the repository and report readiness.\n"
		if err := os.WriteFile(filepath.Join(assets, "task.tmpl.md"), []byte(tmpl), 0o600); err != nil {
			t.Fatal(err)
		}
		d.Assets(assets)
		a.Spec(wf.PromptTemplate("{assets}/task.tmpl.md", extraInputs...), wf.Retry[hssAsk](wf.Const(1), a.To(stop, "gave up")))
	} else {
		a.Spec(wf.PromptText("Inspect the repository and report readiness.", extraInputs...), wf.Retry[hssAsk](wf.Const(1), a.To(stop, "gave up")))
	}
	a.Then(a.To(done, "ok"))

	var disp []wf.DispatchOption
	if family != "" {
		disp = append(disp, wf.OnFamily(family), wf.ModelTier(wf.TierTop))
	}
	if writable {
		disp = append(disp, wf.Writable())
	}
	if len(disp) > 0 {
		a.Dispatch(disp...)
	}
	return d
}

func newHSSCmdRecorder(t *testing.T) *cmdRecorder {
	t.Helper()
	r := newCmdRecorder(t)
	// Cross-harness childErrLog requires errLogPathOK (no spaces in StateRoot);
	// keep spaces in r.bin and r.ws so shell quoting is still exercised.
	r.state = filepath.Join(t.TempDir(), "state-dir")
	return r
}

func assertFileSubmissionText(t *testing.T, where, text, outPath string) {
	t.Helper()
	if strings.Contains(text, "--stdin") {
		t.Errorf("%s unexpectedly contains --stdin:\n%s", where, text)
	}
	if strings.Contains(text, "<<'EOF'") {
		t.Errorf("%s unexpectedly contains <<'EOF':\n%s", where, text)
	}
	if !strings.Contains(text, outPath) {
		t.Errorf("%s missing allocated output path %q:\n%s", where, outPath, text)
	}
	if !strings.Contains(text, "validate") {
		t.Errorf("%s missing validate instruction:\n%s", where, text)
	}
}

func assertStdinSubmissionText(t *testing.T, where, text string) {
	t.Helper()
	if !strings.Contains(text, "--stdin") || !strings.Contains(text, "<<'EOF'") {
		t.Errorf("%s missing single-turn --stdin <<'EOF':\n%s", where, text)
	}
}

func TestReadOnlyClaudeHeadlessUsesFileSubmissionAndCanonicalHashes(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	bin := makeAllStubBins(t)

	for _, useTemplate := range []bool{false, true} {
		modeName := "PromptText"
		if useTemplate {
			modeName = "PromptTemplate"
		}
		t.Run(modeName, func(t *testing.T) {
			// 1. Non-writable Claude headless: non-single-shot (childPage + prompt.md) & cmdRecorder check + Replay.
			rClaude := newHSSCmdRecorder(t)
			dClaude := buildHSSDef(t, "hss-ro", useTemplate, wf.FamilyNamed("claude"), false)
			proc := &envCaptureProc{}
			hClaude := recordedHarness(t, rClaude, dClaude, wf.EngineOptions{
				StateRoot:       rClaude.state,
				Binary:          rClaude.bin,
				Harness:         "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
			})
			eClaude := hClaude.e.(*wf.Engine)
			coCodex := wf.Coordinator{Harness: "codex", Session: "coord-x"}
			runClaude := hClaude.run(dClaude, nil)
			nr, err := eClaude.NextWait(runClaude, 1, coCodex, 0)
			if err != nil || len(nr.Instructions) != 1 {
				t.Fatalf("NextWait claude = %+v, %v", nr, err)
			}
			inClaude := nr.Instructions[0]
			claim := claimToken(t, inClaude)

			fClaude, err := eClaude.PromptFetch(runClaude, inClaude.Name, claim)
			if err != nil {
				t.Fatalf("PromptFetch claude: %v", err)
			}
			assertFileSubmissionText(t, "non-writable claude childPage", fClaude.Delivered, inClaude.Output)
			assertFileSubmissionText(t, "non-writable claude prompt body", fClaude.Prompt, inClaude.Output)
			if n := rClaude.check(t, "claude prompt page", fClaude.Delivered); n < 1 {
				t.Errorf("expected printed commands in childPage, got %d", n)
			}
			if n := rClaude.check(t, "claude prompt body", fClaude.Prompt); n < 4 {
				t.Errorf("expected >=4 printed commands in prompt body, got %d", n)
			}

			// Settle via file-based validate + done and verify clean Replay (0 stale, 0 differences).
			if err := os.WriteFile(inClaude.Output, []byte(`{"OK":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if vres, err := eClaude.Validate(runClaude, inClaude.Name, wf.Submission{Output: []byte(`{"OK":true}`)}); err != nil || vres.Class != wf.Accepted {
				t.Fatalf("Validate = %+v, %v", vres, err)
			}
			if dres, err := eClaude.Done(runClaude, inClaude.Name, wf.Submission{Output: []byte(`{"OK":true}`)}); err != nil || dres.Class != wf.Accepted {
				t.Fatalf("Done = %+v, %v", dres, err)
			}
			rep, err := wf.Replay(hClaude.records(runClaude), dClaude, filepath.Join(rClaude.state, "runs", string(runClaude)))
			if err != nil {
				t.Fatalf("Replay error: %v", err)
			}
			if len(rep.Differences) != 0 || len(rep.Stale) != 0 {
				t.Fatalf("Replay differences=%+v stale=%+v, want 0 each", rep.Differences, rep.Stale)
			}

			// Compare PromptShapeHash with an identical Codex headless child on the same definition structure.
			rCodex := newHSSCmdRecorder(t)
			dCodex := buildHSSDef(t, "hss-ro", useTemplate, wf.FamilyNamed("codex"), false)
			hCodex := recordedHarness(t, rCodex, dCodex, wf.EngineOptions{
				StateRoot:       rCodex.state,
				Binary:          rCodex.bin,
				Harness:         "claude",
				HeadlessProcess: &envCaptureProc{},
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
			})
			eCodex := hCodex.e.(*wf.Engine)
			coClaude := wf.Coordinator{Harness: "claude", Session: "coord-c"}
			runCodex := hCodex.run(dCodex, nil)
			nrCodex, err := eCodex.NextWait(runCodex, 1, coClaude, 0)
			if err != nil || len(nrCodex.Instructions) != 1 {
				t.Fatalf("NextWait codex = %+v, %v", nrCodex, err)
			}
			inCodex := nrCodex.Instructions[0]
			fCodex, err := eCodex.PromptFetch(runCodex, inCodex.Name, claimToken(t, inCodex))
			if err != nil {
				t.Fatalf("PromptFetch codex: %v", err)
			}
			assertStdinSubmissionText(t, "non-writable codex prompt body", fCodex.Prompt)
			if fClaude.PromptShapeHash != fCodex.PromptShapeHash {
				t.Errorf("PromptShapeHash mismatch: claude=%s vs codex=%s", fClaude.PromptShapeHash, fCodex.PromptShapeHash)
			}

			// Also verify identical PromptHash when workspace, state, runID, binary, and claim match.
			t.Run("SingleShotAndExactHashParity", func(t *testing.T) {
				stateSS, wsSS := t.TempDir(), t.TempDir()
				procSS := &envCaptureProc{}
				eSS := wf.NewEngine(wf.FileJournal(stateSS), wf.NewAdapters(), wf.EngineOptions{
					Defs:            []*wf.Def{dClaude},
					RunID:           "r-ss",
					StateRoot:       stateSS,
					Workspace:       wsSS,
					Binary:          "/bin/wf",
					Harness:         "codex",
					HeadlessProcess: procSS,
					HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
						return wf.HarnessCheckedData{Available: true}
					},
					RunDir: func(r wf.RunID) string { return filepath.Join(stateSS, "runs", string(r)) },
				}).(*wf.Engine)
				runSS, err := eSS.Run(dClaude, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				handed, err := eSS.HandOutAs(runSS, 1, coCodex)
				if err != nil || len(handed) != 1 {
					t.Fatalf("HandOutAs: %v", err)
				}
				if _, err := eSS.SpawnWith(runSS, handed[0].Claim, coCodex, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true}); err != nil {
					t.Fatalf("SpawnWith single-shot claude: %v", err)
				}
				if len(procSS.stdins) != 1 {
					t.Fatalf("procSS.stdins = %d, want 1", len(procSS.stdins))
				}
				assertFileSubmissionText(t, "single-shot non-writable claude stdin", procSS.stdins[0], handed[0].Output)
			})

			// 2. Writable Claude headless, Codex (ro/rw), Agy (ro/rw), and Native Claude subagent all keep --stdin <<'EOF'.
			matrix := []struct {
				label        string
				coordHarness string
				family       wf.Family
				writable     bool
			}{
				{"writable-claude-headless", "codex", wf.FamilyNamed("claude"), true},
				{"readonly-codex-headless", "claude", wf.FamilyNamed("codex"), false},
				{"writable-codex-headless", "claude", wf.FamilyNamed("codex"), true},
				{"readonly-agy-headless", "claude", wf.FamilyNamed("agy"), false},
				{"writable-agy-headless", "claude", wf.FamilyNamed("agy"), true},
				{"native-claude-subagent", "claude", "", false},
			}
			for _, tc := range matrix {
				t.Run(tc.label, func(t *testing.T) {
					r := newHSSCmdRecorder(t)
					def := buildHSSDef(t, "hss-"+tc.label, useTemplate, tc.family, tc.writable)
					h := recordedHarness(t, r, def, wf.EngineOptions{
						StateRoot:       r.state,
						Binary:          r.bin,
						Harness:         tc.coordHarness,
						HeadlessProcess: &envCaptureProc{},
						HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
							return wf.HarnessCheckedData{Available: true}
						},
					})
					e := h.e.(*wf.Engine)
					co := wf.Coordinator{Harness: tc.coordHarness, Session: "sess-1"}
					run := h.run(def, nil)
					nr, err := e.NextWait(run, 1, co, 0)
					if err != nil || len(nr.Instructions) != 1 {
						t.Fatalf("NextWait %s = %+v, %v", tc.label, nr, err)
					}
					in := nr.Instructions[0]
					f, err := e.PromptFetch(run, in.Name, claimToken(t, in))
					if err != nil {
						t.Fatalf("PromptFetch %s: %v", tc.label, err)
					}
					assertStdinSubmissionText(t, tc.label+" page", f.Delivered)
					assertStdinSubmissionText(t, tc.label+" body", f.Prompt)
					r.check(t, tc.label+" page", f.Delivered)
					r.check(t, tc.label+" body", f.Prompt)
				})
			}
		})
	}
}

func TestReadOnlyClaudeHeadlessForkedAndFileSubmission(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	bin := makeAllStubBins(t)

	for _, useTemplate := range []bool{false, true} {
		modeName := "PromptText"
		if useTemplate {
			modeName = "PromptTemplate"
		}
		t.Run(modeName, func(t *testing.T) {
			assets := t.TempDir()
			if err := os.WriteFile(filepath.Join(assets, "rev.tmpl.md"), []byte("{{#if FORKED}}FORKED_VARIANT{{else}}FRESH_VARIANT{{/if}}\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			makeDef := func(childHarness string) *wf.Def {
				d := wf.New("hss-fork")
				scout := wf.NewAgent[hssAsk, hssReply](d)
				rev := wf.NewAgent[hssAsk2, hssReply](d)
				done := wf.NewTerminal[hssDone](d, wf.Success)
				stop := wf.NewTerminal[hssStop](d, wf.Stopped)
				d.OnFailure(wf.Blocked, stop)
				d.OnFailure(wf.Unavailable, stop)

				scout.Spec(wf.PromptText("Scout the repo."), wf.Retry[hssAsk](wf.Const(1), scout.To(stop, "x")))
				scout.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)))
				scout.Then(scout.To(rev, "next"))

				if useTemplate {
					d.Assets(assets)
					rev.Spec(wf.PromptTemplate("{assets}/rev.tmpl.md", wf.Forked()), wf.Retry[hssAsk2](wf.Const(1), rev.To(stop, "x")))
				} else {
					rev.Spec(wf.PromptText("Review forked={{FORKED}}.", wf.Forked()), wf.Retry[hssAsk2](wf.Const(1), rev.To(stop, "x")))
				}
				rev.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed(childHarness)), wf.ForkFrom(scout))
				rev.Then(rev.To(done, "done"))
				return d
			}

			dClaude := makeDef("claude")
			state, ws := t.TempDir(), t.TempDir()
			proc := &envCaptureProc{}
			e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
				Defs:            []*wf.Def{dClaude},
				RunID:           "r-fork",
				StateRoot:       state,
				Workspace:       ws,
				Binary:          "/bin/wf",
				Harness:         "codex",
				HeadlessProcess: proc,
				HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
					return wf.HarnessCheckedData{Available: true}
				},
				RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
			}).(*wf.Engine)
			wf.SkipForkSessionVerify(e)

			run, err := e.Run(dClaude, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			co := wf.Coordinator{Harness: "codex", Session: "c-fork"}
			env := []string{"PATH=" + bin}

			ins1, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins1) != 1 {
				t.Fatalf("HandOutAs scout: %v", err)
			}
			if _, err := e.SpawnWith(run, ins1[0].Claim, co, env, wf.SpawnOptions{SingleShot: true}); err != nil {
				t.Fatalf("SpawnWith scout: %v", err)
			}
			if err := os.WriteFile(ins1[0].Output, []byte(`{"OK":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, ins1[0].Name, wf.Submission{Output: []byte(`{"OK":true}`)}); err != nil {
				t.Fatalf("Done scout: %v", err)
			}

			ins2, err := e.HandOutAs(run, 1, co)
			if err != nil || len(ins2) != 1 {
				t.Fatalf("HandOutAs rev: %v", err)
			}
			sr2, err := e.SpawnWith(run, ins2[0].Claim, co, env, wf.SpawnOptions{SingleShot: true})
			if err != nil {
				t.Fatalf("SpawnWith rev: %v", err)
			}
			if sr2.ForkOf == "" {
				t.Fatalf("expected rev to fork upstream claude session, got ForkOf=%q", sr2.ForkOf)
			}
			delivered := proc.stdins[1]
			assertFileSubmissionText(t, "forked non-writable claude rev", delivered, ins2[0].Output)
			if useTemplate {
				if !strings.Contains(delivered, "FORKED_VARIANT") || strings.Contains(delivered, "FRESH_VARIANT") {
					t.Errorf("delivered template missing FORKED_VARIANT:\n%s", delivered)
				}
			} else {
				if !strings.Contains(delivered, "Review forked=true.") || strings.Contains(delivered, "### FORKED") {
					t.Errorf("delivered text missing interpolated forked=true (or leaked ### FORKED):\n%s", delivered)
				}
			}

			if err := os.WriteFile(ins2[0].Output, []byte(`{"OK":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Done(run, ins2[0].Name, wf.Submission{Output: []byte(`{"OK":true}`)}); err != nil {
				t.Fatalf("Done rev: %v", err)
			}

			recs, err := wf.ReadJournal(state, run)
			if err != nil {
				t.Fatal(err)
			}
			rep, err := wf.Replay(recs, dClaude, filepath.Join(state, "runs", string(run)))
			if err != nil {
				t.Fatalf("Replay error: %v", err)
			}
			if len(rep.Differences) != 0 || len(rep.Stale) != 0 {
				t.Fatalf("Replay differences=%+v stale=%+v, want 0 each", rep.Differences, rep.Stale)
			}
		})
	}
}

func TestReadOnlyClaudeHeadlessPagedPromptsNoDuplicateSpills(t *testing.T) {
	largePayload := strings.Repeat("line of oversized bound payload for spill testing\n", 800)

	runPagedFor := func(t *testing.T, coordHarness, childHarness string) (*wf.PromptPacket, []string) {
		t.Helper()
		r := newHSSCmdRecorder(t)
		def := buildHSSDef(t, "hss-paged", false, wf.FamilyNamed(childHarness), false, wf.Bound("big", largePayload))
		h := recordedHarness(t, r, def, wf.EngineOptions{
			StateRoot:       r.state,
			Binary:          r.bin,
			Harness:         coordHarness,
			PagedPrompts:    true,
			HeadlessProcess: &envCaptureProc{},
			HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
				return wf.HarnessCheckedData{Available: true}
			},
		})
		e := h.e.(*wf.Engine)
		co := wf.Coordinator{Harness: coordHarness, Session: "sess-p"}
		run := h.run(def, nil)
		nr, err := e.NextWait(run, 1, co, 0)
		if err != nil || len(nr.Instructions) != 1 {
			t.Fatalf("NextWait(%s) = %+v, %v", childHarness, nr, err)
		}
		in := nr.Instructions[0]
		tok := claimToken(t, in)
		who := hn.Caller{Harness: childHarness, Session: "sess-p", Agent: "child-1", Is: hn.IsChild}

		var pages []string
		for {
			page, err := e.PromptPage(run, "", tok, who, wf.PromptPageRequest{})
			if err != nil {
				t.Fatalf("PromptPage(%s): %v", childHarness, err)
			}
			pages = append(pages, page.Delivered)
			r.check(t, fmt.Sprintf("%s page %d", childHarness, page.Page), page.Delivered)
			if page.Page == page.Pages {
				break
			}
		}
		pkt := packetOf(t, h, run)
		if err := os.WriteFile(in.Output, []byte(`{"OK":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Done(run, in.Name, wf.Submission{Output: []byte(`{"OK":true}`)}); err != nil {
			t.Fatalf("Done(%s): %v", childHarness, err)
		}
		return pkt, pages
	}

	pktClaude, pagesClaude := runPagedFor(t, "codex", "claude")
	pktCodex, pagesCodex := runPagedFor(t, "claude", "codex")

	// 1. Exactly one spilled file (renderBodyWithForked ran once, no duplicate spills).
	if len(pktClaude.Files) != 1 {
		t.Fatalf("claude packet.Files = %+v (len %d), want 1 spill file", pktClaude.Files, len(pktClaude.Files))
	}

	// 2. Claude pages advertise file-based validate/done and never --stdin or <<'EOF'; Codex pages keep --stdin <<'EOF'.
	joinedClaude := strings.Join(pagesClaude, "\n")
	if strings.Contains(joinedClaude, "--stdin") || strings.Contains(joinedClaude, "<<'EOF'") {
		t.Fatalf("paged non-writable claude pages contain --stdin or <<'EOF':\n%s", joinedClaude)
	}
	if !strings.Contains(joinedClaude, "validate") {
		t.Fatalf("paged non-writable claude pages lack validate command:\n%s", joinedClaude)
	}
	joinedCodex := strings.Join(pagesCodex, "\n")
	assertStdinSubmissionText(t, "paged codex pages", joinedCodex)

	// 3. Canonical PromptShapeHash matches Codex identically.
	if pktClaude.PromptShapeHash != pktCodex.PromptShapeHash {
		t.Errorf("paged PromptShapeHash mismatch: claude=%s vs codex=%s", pktClaude.PromptShapeHash, pktCodex.PromptShapeHash)
	}
}

func TestSpawnSetsChildTmpDirAndRefusesSymlink(t *testing.T) {
	bin := makeAllStubBins(t)
	d := buildHSSDef(t, "hss-tmp", false, wf.FamilyNamed("codex"), false)

	// 1. SpawnWith sets TMPDIR=<abs StateRoot>/tmp, creates it as a real dir, and scrubs inherited TMPDIR.
	state, ws := t.TempDir(), t.TempDir()
	proc := &envCaptureProc{}
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-tmp",
		StateRoot:       state,
		Workspace:       ws,
		Binary:          "/bin/wf",
		Harness:         "claude",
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
	co := wf.Coordinator{Harness: "claude", Session: "c-tmp"}
	ins, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs: %v", err)
	}
	environ := []string{"PATH=" + bin, "TMPDIR=/inherited/outside/sandbox", "HOME=" + state}
	if _, err := e.SpawnWith(run, ins[0].Claim, co, environ, wf.SpawnOptions{}); err != nil {
		t.Fatalf("SpawnWith: %v", err)
	}
	if len(proc.envs) != 1 {
		t.Fatalf("proc.envs = %d, want 1", len(proc.envs))
	}
	wantTmp := filepath.Join(state, "tmp")
	st, err := os.Lstat(wantTmp)
	if err != nil || !st.IsDir() {
		t.Fatalf("Lstat(%q) = %v, %v; want real directory", wantTmp, st, err)
	}
	var tmpEntries []string
	for _, kv := range proc.envs[0] {
		if strings.HasPrefix(kv, "TMPDIR=") {
			tmpEntries = append(tmpEntries, kv)
		}
	}
	if len(tmpEntries) != 1 || tmpEntries[0] != "TMPDIR="+wantTmp {
		t.Fatalf("child TMPDIR entries = %v, want [TMPDIR=%s]", tmpEntries, wantTmp)
	}

	// 2. Symlinked <StateRoot>/tmp is refused and starts no child.
	badState, badWS := t.TempDir(), t.TempDir()
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(badState, "tmp")); err != nil {
		t.Fatal(err)
	}
	badProc := &envCaptureProc{}
	eBad := wf.NewEngine(wf.FileJournal(badState), wf.NewAdapters(), wf.EngineOptions{
		Defs:            []*wf.Def{d},
		RunID:           "r-bad-tmp",
		StateRoot:       badState,
		Workspace:       badWS,
		Binary:          "/bin/wf",
		Harness:         "claude",
		HeadlessProcess: badProc,
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(badState, "runs", string(r)) },
	}).(*wf.Engine)
	badRun, err := eBad.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	badIns, err := eBad.HandOutAs(badRun, 1, co)
	if err != nil || len(badIns) != 1 {
		t.Fatalf("HandOutAs(bad): %v", err)
	}
	_, err = eBad.SpawnWith(badRun, badIns[0].Claim, co, environ, wf.SpawnOptions{})
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("SpawnWith with symlinked tmp = %v, want not a real directory error", err)
	}
	if badProc.starts != 0 {
		t.Fatalf("badProc.starts = %d, want 0", badProc.starts)
	}
}

func TestSupervisedHeadlessChildExecutesHeredocWithStateTmpDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real osProcess supervisor liveness reads /proc on linux")
	}
	state, ws := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	markerFile := filepath.Join(state, "heredoc-result.txt")
	scriptFile := filepath.Join(t.TempDir(), "child-heredoc.sh")
	// Verify TMPDIR equals <state>/tmp, mktemp uses TMPDIR by default, and a shell <<'EOF' heredoc succeeds.
	script := `#!/bin/sh
set -eu
want_tmp="$1"
out_file="$2"
if [ "${TMPDIR:-}" != "$want_tmp" ]; then
	echo "unexpected TMPDIR=${TMPDIR:-}" >&2
	exit 11
fi
probe="$(mktemp)"
case "$probe" in
	"$want_tmp"/*) rm -f "$probe" ;;
	*) echo "mktemp path $probe outside $want_tmp" >&2; rm -f "$probe"; exit 12 ;;
esac
cat <<'EOF' > "$out_file"
{"heredoc":"ok"}
EOF
`
	if err := os.WriteFile(scriptFile, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := buildHSSDef(t, "hss-sup", false, wf.FamilyNamed("codex"), false)
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
		Defs:      []*wf.Def{d},
		RunID:     "r-sup",
		StateRoot: state,
		Workspace: ws,
		Binary:    exe,
		Harness:   "claude",
		Headless: &wf.HeadlessConfig{
			Cmd: map[string][]string{
				"codex": {"/bin/sh", scriptFile, filepath.Join(state, "tmp"), markerFile},
			},
		},
		HeadlessCheck: func(_, _ string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true}
		},
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := wf.Coordinator{Harness: "claude", Session: "c-sup"}
	ins, err := e.HandOutAs(run, 1, co)
	if err != nil || len(ins) != 1 {
		t.Fatalf("HandOutAs: %v", err)
	}
	// Pass an unwritable/nonexistent inherited TMPDIR to verify SpawnWith + supervisor override it cleanly.
	environ := append(os.Environ(), "TMPDIR=/nonexistent/read-only-tmp")
	sr, err := e.SpawnWith(run, ins[0].Claim, co, environ, wf.SpawnOptions{})
	if err != nil {
		t.Fatalf("SpawnWith supervised: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		b, rerr := os.ReadFile(markerFile)
		if rerr == nil && strings.TrimSpace(string(b)) == `{"heredoc":"ok"}` {
			break
		}
		if time.Now().After(deadline) {
			errBytes, _ := os.ReadFile(sr.ErrLog)
			statusBytes, _ := os.ReadFile(sr.Status)
			t.Fatalf("timed out waiting for supervised heredoc result; stderr=%q status=%q", string(errBytes), string(statusBytes))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
