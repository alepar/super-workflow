package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClaudeEarlySettleBuildLaunchAndScrub(t *testing.T) {
	// 1. Validate compile-time claudeSettleSettings is valid JSON with PostToolUse Bash hook.
	var parsed struct {
		Hooks struct {
			PostToolUse []struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"PostToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(claudeSettleSettings), &parsed); err != nil {
		t.Fatalf("claudeSettleSettings invalid JSON: %v", err)
	}
	if len(parsed.Hooks.PostToolUse) != 1 || parsed.Hooks.PostToolUse[0].Matcher != "Bash" || len(parsed.Hooks.PostToolUse[0].Hooks) != 1 {
		t.Fatalf("unexpected PostToolUse hook shape: %+v", parsed)
	}
	cmd := parsed.Hooks.PostToolUse[0].Hooks[0].Command
	if !strings.Contains(cmd, SettleFileVar) || !strings.Contains(cmd, `"continue":false`) {
		t.Fatalf("unexpected PostToolUse command: %q", cmd)
	}

	// 2. Capability levels across built-in headless harnesses.
	if got := HeadlessFor("claude").Capabilities().EarlySettle.Level; got != SupportNative {
		t.Errorf("claude EarlySettle = %v, want SupportNative", got)
	}
	if got := HeadlessFor("codex").Capabilities().EarlySettle.Level; got != SupportNative {
		t.Errorf("codex EarlySettle = %v, want SupportNative", got)
	}
	if got := HeadlessFor("agy").Capabilities().EarlySettle.Level; got != SupportUnsupported {
		t.Errorf("agy EarlySettle = %v, want SupportUnsupported", got)
	}

	// 3. SettleFileVar is scrubbed from child environments.
	if !slices.Contains(HeadlessScrub(), SettleFileVar) {
		t.Fatalf("HeadlessScrub() missing %s: %v", SettleFileVar, HeadlessScrub())
	}

	cl := HeadlessFor("claude")
	base := HeadlessSpawn{
		Workspace: "/w",
		StateDir:  "/s",
		WF:        "/bin/wf",
	}

	// 4. SettledPath empty (e.g. fork-target parent) omits --settings and SettleFileVar.
	noSettle, err := cl.BuildLaunch(LaunchContext{}, base)
	if err != nil {
		t.Fatalf("BuildLaunch(no settle): %v", err)
	}
	if slices.Contains(noSettle.Argv, "--settings") {
		t.Errorf("SettledPath==\"\" unexpectedly emitted --settings: %v", noSettle.Argv)
	}
	if len(noSettle.Env) != 0 {
		t.Errorf("SettledPath==\"\" unexpectedly emitted Env: %v", noSettle.Env)
	}

	// 5. SettledPath set emits --settings claudeSettleSettings (before --allowedTools) + SUPER_WF_SETTLE_FILE.
	withSettleReq := base
	withSettleReq.SettledPath = "/s/unit.status.settled"
	withSettle, err := cl.BuildLaunch(LaunchContext{}, withSettleReq)
	if err != nil {
		t.Fatalf("BuildLaunch(with settle): %v", err)
	}
	settingsIdx := slices.Index(withSettle.Argv, "--settings")
	allowedIdx := slices.Index(withSettle.Argv, "--allowedTools")
	if settingsIdx < 0 || settingsIdx+1 >= len(withSettle.Argv) {
		t.Fatalf("missing --settings in argv: %v", withSettle.Argv)
	}
	if allowedIdx >= 0 && settingsIdx > allowedIdx {
		t.Errorf("--settings (idx %d) must precede variadic --allowedTools (idx %d): %v", settingsIdx, allowedIdx, withSettle.Argv)
	}
	if withSettle.Argv[settingsIdx+1] != claudeSettleSettings {
		t.Errorf("--settings value = %q, want %q", withSettle.Argv[settingsIdx+1], claudeSettleSettings)
	}
	wantEnv := SettleFileVar + "=/s/unit.status.settled"
	if !slices.Contains(withSettle.Env, wantEnv) {
		t.Errorf("LaunchPlan.Env = %v, want %q", withSettle.Env, wantEnv)
	}

	// 6. Seed launch ignores SettledPath and keeps claudeSeedSettings without SUPER_WF_SETTLE_FILE.
	seedReq := withSettleReq
	seedReq.Seed = true
	seedPlan, err := cl.BuildLaunch(LaunchContext{}, seedReq)
	if err != nil {
		t.Fatalf("BuildLaunch(seed): %v", err)
	}
	seedSettingsIdx := slices.Index(seedPlan.Argv, "--settings")
	if seedSettingsIdx < 0 || seedPlan.Argv[seedSettingsIdx+1] != claudeSeedSettings {
		t.Errorf("seed launch --settings = %v, want claudeSeedSettings", seedPlan.Argv)
	}
	if slices.Contains(seedPlan.Env, wantEnv) {
		t.Errorf("seed launch unexpectedly emitted %q in Env: %v", wantEnv, seedPlan.Env)
	}
}

func TestCodexAppServerEarlySettle(t *testing.T) {
	ResetCodexAppServerProbeCache()
	ResetCodexMCPListCache()
	t.Cleanup(func() {
		ResetCodexAppServerProbeCache()
		ResetCodexMCPListCache()
	})

	cx := HeadlessFor("codex")
	probeCtx := LaunchContext{
		Dir: t.TempDir(),
		Env: []string{"CODEX_HOME=" + t.TempDir()},
		RunCheck: func(argv, _ []string, _ string) ([]byte, int) {
			if slices.Contains(argv, "app-server") && slices.Contains(argv, "--help") {
				return []byte("Usage: codex app-server [OPTIONS]\n      --stdio\n"), 0
			}
			return nil, 1
		},
	}

	// Seed launch must keep EarlySettle=false even if SettledPath is populated.
	seedCfg := buildCodexAppServerConfig(HeadlessSpawn{
		Workspace:   "/w",
		StateDir:    "/s",
		Seed:        true,
		SettledPath: "/s/seed.status.settled",
	})
	if seedCfg.EarlySettle {
		t.Fatal("buildCodexAppServerConfig(Seed=true) set EarlySettle=true")
	}

	type peerFrame struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}

	runDriver := func(
		t *testing.T,
		ctx context.Context,
		req HeadlessSpawn,
		settledPath string,
		peer func(t *testing.T, r *bufio.Reader, writeFrame func(any)),
	) (outPath string, logText string, driveErr error) {
		t.Helper()
		plan, err := cx.BuildLaunch(probeCtx, req)
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		if plan.Driver == nil {
			t.Fatal("expected non-nil LaunchPlan.Driver")
		}
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		outPath = filepath.Join(t.TempDir(), "child.stdout")
		outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer outFile.Close()

		var logBuf bytes.Buffer
		var writeMu sync.Mutex
		writeFrame := func(v any) {
			b, err := json.Marshal(v)
			if err != nil {
				t.Errorf("marshal frame: %v", err)
				return
			}
			b = append(b, '\n')
			writeMu.Lock()
			_, _ = outW.Write(b)
			writeMu.Unlock()
		}

		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			defer outW.Close()
			defer inR.Close()
			peer(t, bufio.NewReaderSize(inR, 64<<10), writeFrame)
		}()

		driveErr = cx.DriveLaunch(ctx, HeadlessDriveIO{
			Kind:        plan.Driver.Kind,
			Config:      plan.Driver.Config,
			Brief:       strings.NewReader("run task"),
			ChildStdin:  inW,
			ChildStdout: outR,
			StreamOut:   outFile,
			Log:         &logBuf,
			SettledPath: settledPath,
		})
		_ = inW.Close()
		_ = outR.Close()
		<-peerDone
		return outPath, logBuf.String(), driveErr
	}

	readFrame := func(r *bufio.Reader) (peerFrame, bool) {
		line, err := r.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			return peerFrame{}, false
		}
		var f peerFrame
		if json.Unmarshal(bytes.TrimSpace(line), &f) != nil {
			return peerFrame{}, false
		}
		return f, true
	}

	t.Run("item_completed_triggers_interrupt_clean_turn_completed_and_unsubscribe", func(t *testing.T) {
		settled := filepath.Join(t.TempDir(), "u.status.settled")
		var sawInterrupt, sawUnsub bool
		outPath, _, err := runDriver(t, context.Background(), HeadlessSpawn{
			Workspace:   "/w",
			StateDir:    "/s",
			Model:       "gpt-6.3-astra",
			SettledPath: settled,
		}, settled, func(t *testing.T, r *bufio.Reader, writeFrame func(any)) {
			for {
				f, ok := readFrame(r)
				if !ok {
					return
				}
				switch f.Method {
				case "initialize":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
				case "initialized":
				case "thread/start":
					writeFrame(map[string]any{
						"id":     f.ID,
						"result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-1"}},
					})
				case "mcpServerStatus/list":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
				case "turn/start":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-1"}}})
					writeFrame(map[string]any{
						"method": "thread/tokenUsage/updated",
						"params": map[string]any{
							"threadId": "tid-1",
							"turnId":   "turn-1",
							"tokenUsage": map[string]any{
								"last":  map[string]any{"inputTokens": 1200, "cachedInputTokens": 800, "outputTokens": 150, "totalTokens": 1350},
								"total": map[string]any{"inputTokens": 1200, "cachedInputTokens": 800, "outputTokens": 150, "totalTokens": 1350},
							},
						},
					})
					if err := os.WriteFile(settled, []byte("settled\n"), 0o600); err != nil {
						t.Errorf("write settled: %v", err)
					}
					writeFrame(map[string]any{
						"method": "item/completed",
						"params": map[string]any{
							"threadId": "tid-1",
							"turnId":   "turn-1",
							"item":     map[string]any{"id": "cmd-1", "type": "commandExecution", "command": "wf done", "exitCode": 0, "status": "completed"},
						},
					})
				case "turn/interrupt":
					sawInterrupt = true
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{}})
					writeFrame(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{
							"threadId": "tid-1",
							"turn":     map[string]any{"id": "turn-1", "status": "interrupted", "error": nil},
						},
					})
				case "thread/unsubscribe":
					sawUnsub = true
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"status": "unsubscribed"}})
					return
				}
			}
		})
		if err != nil {
			t.Fatalf("DriveLaunch error: %v", err)
		}
		if !sawInterrupt {
			t.Fatal("expected turn/interrupt after .settled appeared")
		}
		if !sawUnsub {
			t.Fatal("expected thread/unsubscribe on non-ephemeral early settle")
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte(`"turn.failed"`)) {
			t.Fatalf("unexpected turn.failed in normalized stream:\n%s", raw)
		}
		if !bytes.Contains(raw, []byte(`"turn.completed"`)) {
			t.Fatalf("missing turn.completed in normalized stream:\n%s", raw)
		}
		reading := cx.ReadStream(outPath)
		if reading.End != HeadlessEndTurn {
			t.Fatalf("ReadStream.End = %q, want %q", reading.End, HeadlessEndTurn)
		}
		if reading.Usage.InputTokens != 400 || reading.Usage.CacheReadTokens != 800 || reading.Usage.OutputTokens != 150 || reading.Usage.LastTurnContextTokens != 1200 {
			t.Fatalf("ReadStream.Usage = %+v, want input=400 cacheRead=800 output=150 lastCtx=1200", reading.Usage)
		}
	})

	t.Run("ephemeral_ticker_catches_settled_and_skips_unsubscribe", func(t *testing.T) {
		settled := filepath.Join(t.TempDir(), "u.status.settled")
		var sawInterrupt, sawUnsub bool
		outPath, _, err := runDriver(t, context.Background(), HeadlessSpawn{
			Workspace:   "/w",
			StateDir:    "/s",
			ForkOf:      "parent-1",
			Ephemeral:   true,
			Model:       "gpt-6.3-astra",
			SettledPath: settled,
		}, settled, func(t *testing.T, r *bufio.Reader, writeFrame func(any)) {
			for {
				f, ok := readFrame(r)
				if !ok {
					return
				}
				switch f.Method {
				case "initialize":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
				case "initialized":
				case "thread/fork":
					writeFrame(map[string]any{
						"id":     f.ID,
						"result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-eph"}},
					})
				case "mcpServerStatus/list":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
				case "turn/start":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-eph"}}})
					writeFrame(map[string]any{
						"method": "thread/tokenUsage/updated",
						"params": map[string]any{
							"threadId": "tid-eph",
							"turnId":   "turn-eph",
							"tokenUsage": map[string]any{
								"last":  map[string]any{"inputTokens": 500, "outputTokens": 75, "totalTokens": 575},
								"total": map[string]any{"inputTokens": 500, "outputTokens": 75, "totalTokens": 575},
							},
						},
					})
					// Write .settled asynchronously with NO item/completed so the 10ms ticker triggers.
					go func() {
						time.Sleep(25 * time.Millisecond)
						_ = os.WriteFile(settled, []byte("settled\n"), 0o600)
					}()
				case "turn/interrupt":
					sawInterrupt = true
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{}})
					writeFrame(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{
							"threadId": "tid-eph",
							"turn":     map[string]any{"id": "turn-eph", "status": "interrupted", "error": nil},
						},
					})
				case "thread/unsubscribe":
					sawUnsub = true
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"status": "unsubscribed"}})
				}
			}
		})
		if err != nil {
			t.Fatalf("DriveLaunch error: %v", err)
		}
		if !sawInterrupt {
			t.Fatal("expected 10ms ticker to send turn/interrupt")
		}
		if sawUnsub {
			t.Fatal("ephemeral early settle should skip thread/unsubscribe")
		}
		reading := cx.ReadStream(outPath)
		if reading.End != HeadlessEndTurn || reading.Usage.TotalTokens != 575 {
			t.Fatalf("ReadStream = (End=%q, TotalTokens=%d), want (%q, 575)", reading.End, reading.Usage.TotalTokens, HeadlessEndTurn)
		}
	})

	t.Run("bounded_safety_timeout_when_peer_ignores_interrupt", func(t *testing.T) {
		saved := codexEarlySettleTimeout
		codexEarlySettleTimeout = 60 * time.Millisecond
		t.Cleanup(func() { codexEarlySettleTimeout = saved })

		settled := filepath.Join(t.TempDir(), "u.status.settled")
		outPath, _, err := runDriver(t, context.Background(), HeadlessSpawn{
			Workspace:   "/w",
			StateDir:    "/s",
			ForkOf:      "parent-1",
			Ephemeral:   true,
			SettledPath: settled,
		}, settled, func(t *testing.T, r *bufio.Reader, writeFrame func(any)) {
			for {
				f, ok := readFrame(r)
				if !ok {
					return
				}
				switch f.Method {
				case "initialize":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
				case "initialized":
				case "thread/fork":
					writeFrame(map[string]any{
						"id":     f.ID,
						"result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-to"}},
					})
				case "mcpServerStatus/list":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
				case "turn/start":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-to"}}})
					writeFrame(map[string]any{
						"method": "thread/tokenUsage/updated",
						"params": map[string]any{
							"threadId": "tid-to",
							"turnId":   "turn-to",
							"tokenUsage": map[string]any{
								"last":  map[string]any{"inputTokens": 300, "outputTokens": 40, "totalTokens": 340},
								"total": map[string]any{"inputTokens": 300, "outputTokens": 40, "totalTokens": 340},
							},
						},
					})
					_ = os.WriteFile(settled, []byte("settled\n"), 0o600)
				case "turn/interrupt":
					// Deliberately never send turn/completed.
				}
			}
		})
		if err != nil {
			t.Fatalf("DriveLaunch error on safety timeout: %v", err)
		}
		reading := cx.ReadStream(outPath)
		if reading.End != HeadlessEndTurn || reading.Usage.TotalTokens != 340 {
			t.Fatalf("ReadStream = (End=%q, TotalTokens=%d), want (%q, 340)", reading.End, reading.Usage.TotalTokens, HeadlessEndTurn)
		}
	})

	t.Run("ctx_cancel_remains_forced_abort_even_with_early_settle_enabled", func(t *testing.T) {
		settled := filepath.Join(t.TempDir(), "u.status.settled")
		ctx, cancel := context.WithCancel(context.Background())
		_, _, err := runDriver(t, ctx, HeadlessSpawn{
			Workspace:   "/w",
			StateDir:    "/s",
			SettledPath: settled,
		}, settled, func(t *testing.T, r *bufio.Reader, writeFrame func(any)) {
			for {
				f, ok := readFrame(r)
				if !ok {
					return
				}
				switch f.Method {
				case "initialize":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
				case "initialized":
				case "thread/start":
					writeFrame(map[string]any{
						"id":     f.ID,
						"result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-stop"}},
					})
				case "mcpServerStatus/list":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
				case "turn/start":
					writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-stop"}}})
					cancel()
				}
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DriveLaunch err = %v, want context.Canceled", err)
		}
	})
}
