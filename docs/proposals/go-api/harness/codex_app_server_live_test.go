package harness_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func init() {
	if slices.Contains(os.Args[1:], "--wf-live-test-mcp-server") {
		runLiveTestStdioMCPServer()
		os.Exit(0)
	}
}

func runLiveTestStdioMCPServer() {
	br := bufio.NewReader(os.Stdin)
	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err != nil {
				return
			}
			continue
		}
		useContentLength := false
		if trimmed[0] != '{' {
			// Support Content-Length framing as well as newline-delimited JSON-RPC.
			contentLen := 0
			for len(trimmed) > 0 {
				lower := strings.ToLower(string(trimmed))
				if strings.HasPrefix(lower, "content-length:") {
					n, _ := strconv.Atoi(strings.TrimSpace(string(trimmed[len("content-length:"):])))
					contentLen = n
				}
				hdrLine, hErr := br.ReadBytes('\n')
				if hErr != nil {
					return
				}
				trimmed = bytes.TrimSpace(hdrLine)
			}
			if contentLen <= 0 {
				continue
			}
			body := make([]byte, contentLen)
			if _, rErr := io.ReadFull(br, body); rErr != nil {
				return
			}
			trimmed = body
			useContentLength = true
		}

		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(trimmed, &req) != nil || len(bytes.TrimSpace(req.ID)) == 0 || bytes.Equal(bytes.TrimSpace(req.ID), []byte("null")) {
			if err != nil {
				return
			}
			continue
		}

		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "good_mcp", "version": "1.0.0"},
			}
		case "tools/list":
			result = map[string]any{
				"tools": []any{
					map[string]any{
						"name":        "alpha_ping",
						"description": "Deterministic test tool alpha",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
					map[string]any{
						"name":        "beta_status",
						"description": "Deterministic test tool beta",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					},
				},
			}
		default:
			result = map[string]any{}
		}

		respBytes, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
		if useContentLength {
			_, _ = fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n", len(respBytes))
			_, _ = os.Stdout.Write(respBytes)
		} else {
			_, _ = os.Stdout.Write(append(respBytes, '\n'))
		}
		if err != nil {
			return
		}
	}
}

func prepareIsolatedLiveCodexHome(t *testing.T) string {
	t.Helper()
	// Place isolated CODEX_HOME under workspace-adjacent or user cache dir if possible,
	// falling back to t.TempDir(), and copy only auth.json so live runs never mutate ~/.codex/sessions.
	baseDir, err := os.MkdirTemp("", "wf-live-codex-home-*")
	if err != nil {
		baseDir = t.TempDir()
	} else {
		t.Cleanup(func() { _ = os.RemoveAll(baseDir) })
	}
	srcHome := os.Getenv("CODEX_HOME")
	if srcHome == "" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			srcHome = filepath.Join(h, ".codex")
		}
	}
	if srcHome != "" {
		if authBytes, err := os.ReadFile(filepath.Join(srcHome, "auth.json")); err == nil {
			if err := os.WriteFile(filepath.Join(baseDir, "auth.json"), authBytes, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return baseDir
}

func runLiveCodexChild(
	t *testing.T,
	ctx context.Context,
	cx harness.Headless,
	plan harness.LaunchPlan,
	baseEnv []string,
	dir string,
	brief string,
	onInit func(outPath string) error,
) (outPath string, err error) {
	t.Helper()
	if plan.Driver == nil {
		t.Fatalf("expected Model A LaunchPlan.Driver, got %+v", plan)
	}
	outPath = filepath.Join(t.TempDir(), "live.stdout")
	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer outFile.Close()

	var stderrBuf bytes.Buffer
	inR, inW, err := os.Pipe()
	if err != nil {
		return "", err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return "", err
	}

	cmd := exec.Command(plan.Argv[0], plan.Argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(slices.Clone(baseEnv), plan.Env...)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return "", err
	}
	_ = inR.Close()
	_ = outW.Close()

	var initCb func(harness.HeadlessInit) error
	if onInit != nil {
		initCb = func(harness.HeadlessInit) error { return onInit(outPath) }
	}
	driveErr := cx.DriveLaunch(ctx, harness.HeadlessDriveIO{
		Kind:        plan.Driver.Kind,
		Config:      plan.Driver.Config,
		Brief:       strings.NewReader(brief),
		ChildStdin:  inW,
		ChildStdout: outR,
		StreamOut:   outFile,
		Log:         &stderrBuf,
		OnInit:      initCb,
	})
	_ = inW.Close()
	_ = outR.Close()

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(500 * time.Millisecond):
		_ = cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-waitDone
		}
	}
	if driveErr != nil {
		return outPath, fmt.Errorf("%w (stderr: %s)", driveErr, stderrBuf.String())
	}
	return outPath, nil
}

func countRolloutFiles(root string) int {
	sessRoot := filepath.Join(root, "sessions")
	count := 0
	_ = filepath.WalkDir(sessRoot, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".jsonl") {
			count++
		}
		return nil
	})
	return count
}

func buildLargeContextPrompt() string {
	var b strings.Builder
	b.WriteString("You are participating in a prompt-cache verification benchmark.\n")
	b.WriteString("Read the following reference specification carefully, then follow the final instruction.\n\n")
	for i := 1; i <= 180; i++ {
		fmt.Fprintf(&b, "Section %03d: Component_%03d routes typed events through immutable assessment stage %d with deterministic hash key sha256:%08x-%08x and zero side-channel state mutation.\n",
			i, i, i%7, i*2654435761, (i+17)*2246822519)
	}
	b.WriteString("\nFinal instruction: Reply with the single word READY and nothing else. Do not call any tools or run any commands.\n")
	return b.String()
}

func TestLiveCodexAppServerMCPAndEphemeralFanOut(t *testing.T) {
	if os.Getenv("WF_LIVE_HARNESS_TEST") != "1" {
		t.Skip("set WF_LIVE_HARNESS_TEST=1 to run live codex app-server integration tests")
	}
	codexBin, err := exec.LookPath("codex")
	if err != nil {
		t.Fatalf("codex binary not found on PATH: %v", err)
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	harness.ResetCodexMCPListCache()
	harness.ResetCodexAppServerProbeCache()
	cx := harness.HeadlessFor("codex")
	codexHome := prepareIsolatedLiveCodexHome(t)
	workDir := t.TempDir()
	stateDir := t.TempDir()

	baseEnv := append(
		harness.ScrubbedEnv(os.Environ(), append(harness.HeadlessScrub(), "CODEX_HOME")),
		"CODEX_HOME="+codexHome,
	)
	lctx := harness.LaunchContext{
		Bin: codexBin,
		Dir: workDir,
		Env: baseEnv,
		RunCheck: func(argv, env []string, dir string) ([]byte, int) {
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Dir = dir
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				if ee, ok := errors.AsType[*exec.ExitError](err); ok {
					return out, ee.ExitCode()
				}
				return out, 1
			}
			return out, 0
		},
	}

	t.Run("byte-0 live MCP good_mcp and bad_mcp detection aborts before turn/start", func(t *testing.T) {
		mcpPath := filepath.Join(t.TempDir(), "live-mcp-mixed.json")
		mcpDoc := map[string]any{
			"mcpServers": map[string]any{
				"good_mcp": map[string]any{
					"command": selfExe,
					"args":    []string{"--wf-live-test-mcp-server"},
				},
				"bad_mcp": map[string]any{
					"command": "/bin/false",
				},
			},
		}
		rawMCP, _ := json.Marshal(mcpDoc)
		if err := os.WriteFile(mcpPath, rawMCP, 0o600); err != nil {
			t.Fatal(err)
		}

		plan, err := cx.BuildLaunch(lctx, harness.HeadlessSpawn{
			Bin:       codexBin,
			Workspace: workDir,
			StateDir:  stateDir,
			NoMCP:     true,
			MCPConfig: mcpPath,
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}

		abortErr := errors.New("byte-0 mcp fault detected")
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()

		outPath, runErr := runLiveCodexChild(t, ctx, cx, plan, baseEnv, workDir, "Should never reach LLM", func(p string) error {
			initReading := cx.ReadInit(p)
			if !initReading.Observed || !initReading.ToolsObserved {
				return fmt.Errorf("expected Observed && ToolsObserved, got %+v", initReading)
			}
			if initReading.MCPToolCounts["good_mcp"] != 2 {
				return fmt.Errorf("good_mcp tool count = %d, want 2 (init=%+v)", initReading.MCPToolCounts["good_mcp"], initReading)
			}
			failed := initReading.FailedMCP()
			if len(failed) != 1 || failed[0].Name != "bad_mcp" {
				return fmt.Errorf("FailedMCP = %+v, want [bad_mcp]", failed)
			}
			return abortErr
		})
		if !errors.Is(runErr, abortErr) {
			t.Fatalf("runErr = %v, want %v", runErr, abortErr)
		}
		// Verify zero LLM tokens were spent!
		r := cx.ReadStream(outPath)
		if r.Usage.TotalTokens != 0 || r.End != harness.HeadlessEndNone {
			t.Fatalf("expected zero tokens spent on byte-0 OnInit abort, got %+v", r)
		}
	})

	t.Run("6-way ephemeral leaf fork fan-out cache hit parity and zero child rollout files", func(t *testing.T) {
		mcpPath := filepath.Join(t.TempDir(), "live-mcp-good.json")
		mcpDoc := map[string]any{
			"mcpServers": map[string]any{
				"good_mcp": map[string]any{
					"command": selfExe,
					"args":    []string{"--wf-live-test-mcp-server"},
				},
			},
		}
		rawMCP, _ := json.Marshal(mcpDoc)
		if err := os.WriteFile(mcpPath, rawMCP, 0o600); err != nil {
			t.Fatal(err)
		}

		parentPlan, err := cx.BuildLaunch(lctx, harness.HeadlessSpawn{
			Bin:         codexBin,
			Workspace:   workDir,
			StateDir:    stateDir,
			Effort:      "low",
			NoMCP:       true,
			MCPConfig:   mcpPath,
			MinMCPTools: map[string]int{"good_mcp": 2},
		})
		if err != nil {
			t.Fatalf("parent BuildLaunch: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		parentOut, err := runLiveCodexChild(t, ctx, cx, parentPlan, baseEnv, workDir, buildLargeContextPrompt(), func(p string) error {
			hi := cx.ReadInit(p)
			if len(hi.FailedMCP()) > 0 || len(hi.MinToolViolations(map[string]int{"good_mcp": 2})) > 0 {
				return fmt.Errorf("parent init violation: %+v", hi)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("parent launch failed: %v", err)
		}

		parentInit := cx.ReadInit(parentOut)
		parentSnap := parentInit.Snapshot()
		if !parentSnap.Observed || !parentSnap.ToolsObserved || parentSnap.MCPToolCounts["good_mcp"] != 2 {
			t.Fatalf("parent InitSnapshot = %+v", parentSnap)
		}
		parentReading := cx.ReadStream(parentOut)
		if parentReading.Session == "" || parentReading.End != harness.HeadlessEndTurn || !parentReading.PerCallTurnUsage {
			t.Fatalf("parent ReadStream = %+v", parentReading)
		}
		if parentReading.Usage.LastTurnContextTokens < 4096 {
			t.Fatalf("parent LastTurnContextTokens = %d, want >= 4096 for cache parity check", parentReading.Usage.LastTurnContextTokens)
		}
		rolloutsAfterParent := countRolloutFiles(codexHome)
		if rolloutsAfterParent != 1 {
			t.Fatalf("rollout files after persisted parent = %d, want 1", rolloutsAfterParent)
		}

		const fanOut = 6
		type childRes struct {
			idx     int
			outPath string
			err     error
		}
		results := make([]childRes, fanOut)
		var wg sync.WaitGroup
		for i := range fanOut {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				cPlan, bErr := cx.BuildLaunch(lctx, harness.HeadlessSpawn{
					Bin:         codexBin,
					Workspace:   workDir,
					StateDir:    stateDir,
					Effort:      "low",
					ForkOf:      parentReading.Session,
					Ephemeral:   true,
					NoMCP:       true,
					MCPConfig:   mcpPath,
					MinMCPTools: map[string]int{"good_mcp": 2},
				})
				if bErr != nil {
					results[idx] = childRes{idx: idx, err: bErr}
					return
				}
				prompt := fmt.Sprintf("Leaf child %d: Reply with READY_%d and nothing else. Do not call any tools.", idx, idx)
				outP, rErr := runLiveCodexChild(t, ctx, cx, cPlan, baseEnv, workDir, prompt, nil)
				results[idx] = childRes{idx: idx, outPath: outP, err: rErr}
			}(i)
		}
		wg.Wait()

		hits := 0
		for _, res := range results {
			if res.err != nil {
				t.Fatalf("ephemeral leaf fork %d failed: %v", res.idx, res.err)
			}
			cInit := cx.ReadInit(res.outPath)
			if diff := cInit.CompareParity(parentSnap); diff != nil {
				t.Fatalf("child %d InitSnapshot parity diff = %+v", res.idx, diff)
			}
			cr := cx.ReadStream(res.outPath)
			if cr.End != harness.HeadlessEndTurn || !cr.PerCallTurnUsage || cr.CumulativeCacheDrops || cr.Usage.FirstTurnAggregated {
				t.Fatalf("child %d ReadStream = %+v", res.idx, cr)
			}
			t.Logf("child %d: FirstTurnCacheRead=%d FirstTurnInput=%d parentCtx=%d model=%s",
				res.idx, cr.Usage.FirstTurnCacheReadTokens, cr.Usage.FirstTurnInputTokens, parentReading.Usage.LastTurnContextTokens, cr.Usage.Model)
			if cr.Usage.FirstTurnCacheReadTokens*2 >= parentReading.Usage.LastTurnContextTokens {
				hits++
			}
		}
		if hits != fanOut {
			t.Fatalf("ephemeral fork cache hits = %d/%d, want %d/%d", hits, fanOut, fanOut, fanOut)
		}
		rolloutsAfterChildren := countRolloutFiles(codexHome)
		if rolloutsAfterChildren != 1 {
			t.Fatalf("rollout files after 6 ephemeral leaf forks = %d, want 1 (zero child rollout files)", rolloutsAfterChildren)
		}
	})
}
