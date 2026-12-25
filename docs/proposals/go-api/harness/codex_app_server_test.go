package harness_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

type fakeRPCFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func runFakeCodexPeer(
	t *testing.T,
	ctx context.Context,
	plan harness.LaunchPlan,
	brief string,
	onInit func(outPath string, hi harness.HeadlessInit) error,
	peerFn func(t *testing.T, r *bufio.Reader, writeFrame func(v any), recorded *[]fakeRPCFrame),
) (outPath string, logText string, recorded []fakeRPCFrame, driveErr error) {
	t.Helper()
	if plan.Driver == nil {
		t.Fatal("expected non-nil LaunchPlan.Driver")
	}
	cx := harness.HeadlessFor("codex")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	outPath = filepath.Join(t.TempDir(), "child.stdout")
	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer outFile.Close()

	var logBuf bytes.Buffer
	var recMu sync.Mutex
	writeFrame := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Errorf("marshal fake peer frame: %v", err)
			return
		}
		b = append(b, '\n')
		_, _ = outW.Write(b)
	}

	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		defer outW.Close()
		defer inR.Close()
		br := bufio.NewReaderSize(inR, 64<<10)
		peerFn(t, br, writeFrame, &recorded)
	}()

	var initCb func(harness.HeadlessInit) error
	if onInit != nil {
		initCb = func(hi harness.HeadlessInit) error { return onInit(outPath, hi) }
	}
	driveErr = cx.DriveLaunch(ctx, harness.HeadlessDriveIO{
		Kind:        plan.Driver.Kind,
		Config:      plan.Driver.Config,
		Brief:       strings.NewReader(brief),
		ChildStdin:  inW,
		ChildStdout: outR,
		StreamOut:   outFile,
		Log:         &logBuf,
		OnInit:      initCb,
	})
	_ = inW.Close()
	_ = outR.Close()
	<-peerDone
	recMu.Lock()
	defer recMu.Unlock()
	return outPath, logBuf.String(), slices.Clone(recorded), driveErr
}

func readPeerFrame(r *bufio.Reader, recorded *[]fakeRPCFrame) (fakeRPCFrame, bool) {
	line, err := r.ReadBytes('\n')
	if len(bytes.TrimSpace(line)) == 0 && err != nil {
		return fakeRPCFrame{}, false
	}
	var f fakeRPCFrame
	if json.Unmarshal(bytes.TrimSpace(line), &f) != nil {
		return fakeRPCFrame{}, false
	}
	*recorded = append(*recorded, f)
	return f, true
}

func appServerProbeCtx(t *testing.T, extraEnv ...string) harness.LaunchContext {
	t.Helper()
	env := append([]string{"CODEX_HOME=" + t.TempDir()}, extraEnv...)
	return harness.LaunchContext{
		Dir: t.TempDir(),
		Env: env,
		RunCheck: func(argv, _ []string, _ string) ([]byte, int) {
			if slices.Contains(argv, "app-server") && slices.Contains(argv, "--help") {
				return []byte("Usage: codex app-server [OPTIONS]\n      --stdio\n"), 0
			}
			if slices.Contains(argv, "mcp") && slices.Contains(argv, "list") {
				return []byte(`[{"name":"cfg_srv","enabled":true}]`), 0
			}
			return nil, 1
		},
	}
}

func TestCodexTransportSelectionProbeCacheAndSecretHygiene(t *testing.T) {
	harness.ResetCodexMCPListCache()
	harness.ResetCodexAppServerProbeCache()
	t.Cleanup(func() {
		harness.ResetCodexMCPListCache()
		harness.ResetCodexAppServerProbeCache()
	})

	cx := harness.HeadlessFor("codex")

	t.Run("probe cache hit mtime invalidation and fallback conditions", func(t *testing.T) {
		harness.ResetCodexAppServerProbeCache()
		binPath := filepath.Join(t.TempDir(), "codex")
		if err := os.WriteFile(binPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		var probes atomic.Int32
		probeOutput := "Usage: codex app-server\n      --stdio\n"
		probeExit := 0
		ctx := harness.LaunchContext{
			Bin: binPath,
			Dir: t.TempDir(),
			Env: []string{"CODEX_HOME=" + t.TempDir()},
			RunCheck: func(argv, _ []string, _ string) ([]byte, int) {
				if slices.Contains(argv, "app-server") {
					probes.Add(1)
					return []byte(probeOutput), probeExit
				}
				return []byte(`[]`), 0
			},
		}

		plan1, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch 1: %v", err)
		}
		if plan1.Driver == nil || plan1.NoInitEvent || !slices.Contains(plan1.Argv, "app-server") || !slices.Contains(plan1.Argv, "--stdio") {
			t.Fatalf("expected app-server LaunchPlan, got %+v", plan1)
		}
		if probes.Load() != 1 {
			t.Fatalf("probes = %d, want 1", probes.Load())
		}

		// Second BuildLaunch hits cache (still 1 probe).
		plan2, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s"})
		if err != nil || plan2.Driver == nil {
			t.Fatalf("BuildLaunch 2: %+v, %v", plan2, err)
		}
		if probes.Load() != 1 {
			t.Fatalf("expected cached probe (1), got %d", probes.Load())
		}

		// Updating binary mtime invalidates cache; if older binary fails probe, falls back to exec.
		probeExit = 1
		future := time.Now().Add(3 * time.Second)
		if err := os.Chtimes(binPath, future, future); err != nil {
			t.Fatal(err)
		}
		planFallback, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch after mtime bump: %v", err)
		}
		if probes.Load() != 2 || planFallback.Driver != nil || !planFallback.NoInitEvent || !slices.Contains(planFallback.Argv, "exec") {
			t.Fatalf("expected exec fallback after mtime invalidation: probes=%d plan=%+v", probes.Load(), planFallback)
		}

		// Profile forces fallback in auto mode, and errors in explicit app-server mode.
		probeExit = 0
		harness.ResetCodexAppServerProbeCache()
		profPlan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s", Profile: "review"})
		if err != nil || profPlan.Driver != nil || !profPlan.NoInitEvent || !slices.Contains(profPlan.Argv, "-p") {
			t.Fatalf("Profile auto fallback = %+v, %v", profPlan, err)
		}

		explicitAppCtx := ctx
		explicitAppCtx.Env = append(slices.Clone(ctx.Env), harness.CodexTransportVar+"=app-server")
		if _, err := cx.BuildLaunch(explicitAppCtx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s", Profile: "review"}); err == nil {
			t.Fatal("expected explicit app-server + Profile to return an error")
		}

		// SUPER_WF_CODEX_TRANSPORT=exec skips probing completely.
		probes.Store(0)
		execCtx := ctx
		execCtx.Env = append(slices.Clone(ctx.Env), harness.CodexTransportVar+"=EXEC")
		execPlan, err := cx.BuildLaunch(execCtx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s"})
		if err != nil || execPlan.Driver != nil || !execPlan.NoInitEvent || probes.Load() != 0 {
			t.Fatalf("exec transport = %+v, err=%v, probes=%d", execPlan, err, probes.Load())
		}

		// Invalid SUPER_WF_CODEX_TRANSPORT value fails fast.
		badCtx := ctx
		badCtx.Env = append(slices.Clone(ctx.Env), harness.CodexTransportVar+"=websocket")
		if _, err := cx.BuildLaunch(badCtx, harness.HeadlessSpawn{Bin: binPath, StateDir: "/s"}); err == nil {
			t.Fatal("expected invalid SUPER_WF_CODEX_TRANSPORT error")
		}
	})

	t.Run("zero secret leakage in Argv and Driver.Config", func(t *testing.T) {
		const (
			envSecret = "super_secret_stdio_token_value"
			hdrSecret = "super_secret_http_bearer_value"
		)
		mcpPath := filepath.Join(t.TempDir(), "mcp-secrets.json")
		mcpRaw := `{
			"mcpServers": {
				"local_srv": {
					"command": "/usr/bin/local-mcp",
					"env": {"MCP_API_SECRET": "` + envSecret + `"}
				},
				"remote_srv": {
					"url": "https://mcp.example.invalid/v1",
					"httpHeaders": {"Authorization": "Bearer ` + hdrSecret + `"}
				}
			}
		}`
		if err := os.WriteFile(mcpPath, []byte(mcpRaw), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx := appServerProbeCtx(t)
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{
			Workspace:   "/workspace",
			StateDir:    "/state",
			Writable:    true,
			Model:       "gpt-6.3-astra",
			Effort:      "high",
			NoMCP:       true,
			MCPConfig:   mcpPath,
			MinMCPTools: map[string]int{"local_srv": 2, "missing_srv": 1},
		})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		if plan.Driver == nil || plan.NoInitEvent {
			t.Fatalf("expected app-server driver plan: %+v", plan)
		}
		// Under app-server, MinMCPTools is natively enforced via byte-0 thread.init (zero min-mcp-tools warnings).
		if len(plan.Unsupported) != 0 {
			t.Fatalf("unexpected Unsupported in app-server mode: %+v", plan.Unsupported)
		}
		argvText := strings.Join(plan.Argv, " ")
		cfgText := string(plan.Driver.Config)
		for _, secret := range []string{envSecret, hdrSecret} {
			if strings.Contains(argvText, secret) {
				t.Fatalf("plan.Argv leaked secret %q: %s", secret, argvText)
			}
			if strings.Contains(cfgText, secret) {
				t.Fatalf("plan.Driver.Config leaked secret %q: %s", secret, cfgText)
			}
		}
		envText := strings.Join(plan.Env, "\n")
		if !strings.Contains(envText, "MCP_API_SECRET="+envSecret) || !strings.Contains(envText, "Bearer "+hdrSecret) {
			t.Fatalf("plan.Env missing secret bindings: %v", plan.Env)
		}
	})
}

func TestCodexAppServerModesSandboxAndProtocolNormalization(t *testing.T) {
	cx := harness.HeadlessFor("codex")
	ctx := appServerProbeCtx(t)

	t.Run("fresh fork(ephemeral+excludeTurns) resume and sandbox mappings", func(t *testing.T) {
		cases := []struct {
			name        string
			req         harness.HeadlessSpawn
			wantMethod  string
			wantEph     bool
			wantExclude bool
			wantSandbox string
			wantPolType string
			wantRoots   []string
		}{
			{
				name: "fresh read-mostly default danger-full-access",
				req: harness.HeadlessSpawn{
					Workspace: "/w",
					StateDir:  "/s",
					Model:     "gpt-6.3-astra",
					Effort:    "medium",
				},
				wantMethod:  "thread/start",
				wantSandbox: "danger-full-access",
				wantPolType: "dangerFullAccess",
			},
			{
				name: "fresh explicit off maps to danger-full-access",
				req: harness.HeadlessSpawn{
					Workspace: "/w",
					StateDir:  "/s",
					Sandbox:   harness.SandboxOff,
					Model:     "gpt-6.3-astra",
					Effort:    "medium",
				},
				wantMethod:  "thread/start",
				wantSandbox: "danger-full-access",
				wantPolType: "dangerFullAccess",
			},
			{
				name: "ephemeral leaf fork writable explicit workspace-write",
				req: harness.HeadlessSpawn{
					Workspace: "/w",
					StateDir:  "/s",
					Writable:  true,
					Sandbox:   harness.SandboxWorkspaceWrite,
					ForkOf:    "parent-thread-1",
					Ephemeral: true,
					Model:     "gpt-6.3-astra",
					Effort:    "high",
				},
				wantMethod:  "thread/fork",
				wantEph:     true,
				wantExclude: true,
				wantSandbox: "workspace-write",
				wantPolType: "workspaceWrite",
				wantRoots:   []string{"/w", "/s"},
			},
			{
				name: "bridge seed fork forces read-only and non-ephemeral",
				req: harness.HeadlessSpawn{
					Workspace: "/w",
					StateDir:  "/s",
					Writable:  true,
					Seed:      true,
					ForkOf:    "parent-thread-1",
					Ephemeral: true,
					Model:     "gpt-6.3-mini",
				},
				wantMethod:  "thread/fork",
				wantEph:     false,
				wantExclude: true,
				wantSandbox: "read-only",
				wantPolType: "readOnly",
			},
			{
				name: "resume danger-full-access",
				req: harness.HeadlessSpawn{
					Workspace: "/w",
					StateDir:  "/s",
					ResumeOf:  "prior-thread-9",
					Sandbox:   harness.SandboxDangerFullAccess,
					Model:     "gpt-6.3-astra",
				},
				wantMethod:  "thread/resume",
				wantEph:     false,
				wantExclude: true,
				wantSandbox: "danger-full-access",
				wantPolType: "dangerFullAccess",
			},
			{
				name: "inherit sandbox omits sandbox overrides",
				req: harness.HeadlessSpawn{
					Workspace: "/w",
					StateDir:  "/s",
					Sandbox:   harness.SandboxInherit,
				},
				wantMethod:  "thread/start",
				wantSandbox: "",
				wantPolType: "",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				plan, err := cx.BuildLaunch(ctx, tc.req)
				if err != nil {
					t.Fatalf("BuildLaunch: %v", err)
				}
				var openParams map[string]any
				var turnParams map[string]any
				var sawUnsub bool

				outPath, _, _, driveErr := runFakeCodexPeer(t, context.Background(), plan, "Prompt body", nil,
					func(t *testing.T, r *bufio.Reader, writeFrame func(v any), rec *[]fakeRPCFrame) {
						for {
							f, ok := readPeerFrame(r, rec)
							if !ok {
								return
							}
							switch f.Method {
							case "initialize":
								writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
							case "initialized":
							case "thread/start", "thread/fork", "thread/resume":
								_ = json.Unmarshal(f.Params, &openParams)
								writeFrame(map[string]any{
									"id": f.ID,
									"result": map[string]any{
										"model":  "gpt-6.3-astra",
										"thread": map[string]any{"id": "child-tid-42"},
									},
								})
							case "mcpServerStatus/list":
								writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
							case "turn/start":
								_ = json.Unmarshal(f.Params, &turnParams)
								writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-1"}}})
								// Include >64 KiB agentMessage and userMessage/hookPrompt to test large-line support & bridge filtering.
								bigReply := "READY " + strings.Repeat("a", 80<<10)
								writeFrame(map[string]any{
									"method": "item/completed",
									"params": map[string]any{"item": map[string]any{"id": "u1", "type": "userMessage"}},
								})
								writeFrame(map[string]any{
									"method": "item/completed",
									"params": map[string]any{"item": map[string]any{"id": "h1", "type": "hookPrompt"}},
								})
								writeFrame(map[string]any{
									"method": "item/completed",
									"params": map[string]any{"item": map[string]any{"id": "r1", "type": "reasoning", "summary": []string{"step 1", "step 2"}}},
								})
								writeFrame(map[string]any{
									"method": "item/completed",
									"params": map[string]any{"item": map[string]any{"id": "m1", "type": "agentMessage", "text": bigReply}},
								})
								writeFrame(map[string]any{
									"method": "turn/completed",
									"params": map[string]any{"turn": map[string]any{"id": "turn-1", "status": "completed", "items": []any{}}},
								})
							case "thread/unsubscribe":
								sawUnsub = true
								writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"status": "unsubscribed"}})
								return
							}
						}
					})
				if driveErr != nil {
					t.Fatalf("DriveLaunch: %v", driveErr)
				}
				if !sawUnsub {
					t.Error("expected thread/unsubscribe on clean completion")
				}
				if openParams == nil || turnParams == nil {
					t.Fatalf("missing openParams (%v) or turnParams (%v)", openParams, turnParams)
				}
				gotEph, _ := openParams["ephemeral"].(bool)
				if gotEph != tc.wantEph {
					t.Errorf("ephemeral = %v, want %v (params=%v)", gotEph, tc.wantEph, openParams)
				}
				gotExcl, _ := openParams["excludeTurns"].(bool)
				if gotExcl != tc.wantExclude {
					t.Errorf("excludeTurns = %v, want %v (params=%v)", gotExcl, tc.wantExclude, openParams)
				}
				gotSandbox, _ := openParams["sandbox"].(string)
				if gotSandbox != tc.wantSandbox {
					t.Errorf("open sandbox = %q, want %q", gotSandbox, tc.wantSandbox)
				}
				if tc.wantPolType == "" {
					if _, hasPol := turnParams["sandboxPolicy"]; hasPol {
						t.Errorf("expected nil sandboxPolicy on SandboxInherit, got %v", turnParams["sandboxPolicy"])
					}
				} else {
					pol, _ := turnParams["sandboxPolicy"].(map[string]any)
					if pol == nil || pol["type"] != tc.wantPolType {
						t.Fatalf("turn sandboxPolicy = %v, want type=%q", pol, tc.wantPolType)
					}
					if tc.wantPolType == "dangerFullAccess" {
						if _, hasNet := pol["networkAccess"]; hasNet {
							t.Errorf("dangerFullAccess must omit networkAccess, got %v", pol)
						}
					}
					if len(tc.wantRoots) > 0 {
						rawRoots, _ := pol["writableRoots"].([]any)
						var gotRoots []string
						for _, rr := range rawRoots {
							if s, ok := rr.(string); ok {
								gotRoots = append(gotRoots, s)
							}
						}
						if !slices.Equal(gotRoots, tc.wantRoots) {
							t.Errorf("writableRoots = %v, want %v", gotRoots, tc.wantRoots)
						}
					}
				}
				// Verify bridge stream check passes when only userMessage/hookPrompt/reasoning/agentMessage appeared!
				if !cx.Fork().Bridge().VerifyStream(outPath) {
					rawOut, _ := os.ReadFile(outPath)
					t.Fatalf("codexBridgeOK rejected clean 1-turn stream:\n%s", rawOut[:min(len(rawOut), 1024)])
				}
			})
		}
	})

	t.Run("MCP startup settlement pagination and synchronous OnInit zero-token abort", func(t *testing.T) {
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Workspace: "/w", StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}

		var listCalls int
		var sawTurnStart bool
		var sawUnsub bool
		abortSentinel := errors.New("byte-0 init policy aborted launch")

		outPath, _, _, driveErr := runFakeCodexPeer(t, context.Background(), plan, "Do not run",
			func(p string, directInit harness.HeadlessInit) error {
				if !directInit.Observed || !directInit.ToolsObserved || directInit.MCPToolCounts["good_srv"] != 2 {
					t.Errorf("OnInit direct HeadlessInit mismatch: %+v", directInit)
				}
				initReading := cx.ReadInit(p)
				if !initReading.Observed || !initReading.ToolsObserved {
					t.Errorf("OnInit saw unobserved HeadlessInit: %+v", initReading)
				}
				if initReading.MCPToolCounts["good_srv"] != 2 {
					t.Errorf("MCPToolCounts = %+v, want good_srv=2", initReading.MCPToolCounts)
				}
				wantFailed := []harness.HeadlessMCPServer{
					{Name: "auth_srv", Status: "needs-auth"},
					{Name: "broken_srv", Status: "failed"},
				}
				if !slices.Equal(directInit.FailedMCP(), wantFailed) || !slices.Equal(initReading.FailedMCP(), wantFailed) {
					t.Errorf("FailedMCP = direct %+v / stream %+v, want %+v", directInit.FailedMCP(), initReading.FailedMCP(), wantFailed)
				}
				return abortSentinel
			},
			func(t *testing.T, r *bufio.Reader, writeFrame func(v any), rec *[]fakeRPCFrame) {
				for {
					f, ok := readPeerFrame(r, rec)
					if !ok {
						return
					}
					switch f.Method {
					case "initialize":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
					case "thread/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-mcp"}}})
						writeFrame(map[string]any{"method": "mcpServer/startupStatus/updated", "params": map[string]any{"name": "good_srv", "status": "starting"}})
						writeFrame(map[string]any{"method": "mcpServer/startupStatus/updated", "params": map[string]any{"name": "broken_srv", "status": "starting"}})
					case "mcpServerStatus/list":
						var p struct {
							Cursor string `json:"cursor"`
						}
						_ = json.Unmarshal(f.Params, &p)
						if p.Cursor == "" {
							listCalls++
						}
						if listCalls == 1 {
							// First poll: servers still starting; emit transitions right after responding.
							writeFrame(map[string]any{
								"id": f.ID,
								"result": map[string]any{
									"data": []any{
										map[string]any{"name": "good_srv", "runtimeStatus": "starting", "tools": map[string]any{}},
										map[string]any{"name": "broken_srv", "runtimeStatus": "starting", "tools": map[string]any{}},
									},
								},
							})
							writeFrame(map[string]any{"method": "mcpServer/startupStatus/updated", "params": map[string]any{"name": "good_srv", "status": "ready"}})
							writeFrame(map[string]any{"method": "mcpServer/startupStatus/updated", "params": map[string]any{"name": "broken_srv", "status": "failed"}})
						} else if p.Cursor == "" {
							// Second poll, page 1 of 2:
							writeFrame(map[string]any{
								"id": f.ID,
								"result": map[string]any{
									"data": []any{
										map[string]any{
											"name":          "good_srv",
											"runtimeStatus": "connected",
											"tools": map[string]any{
												"ping":  map[string]any{"name": "ping"},
												"query": map[string]any{"name": "query"},
											},
										},
										map[string]any{"name": "off_srv", "runtimeStatus": "disabled", "tools": map[string]any{}},
									},
									"nextCursor": "page-2",
								},
							})
						} else {
							// Second poll, page 2 of 2:
							writeFrame(map[string]any{
								"id": f.ID,
								"result": map[string]any{
									"data": []any{
										map[string]any{"name": "broken_srv", "runtimeStatus": "failed", "tools": map[string]any{}, "toolsError": "handshake failed"},
										map[string]any{"name": "auth_srv", "runtimeStatus": "authenticationRequired", "tools": map[string]any{}},
									},
								},
							})
						}
					case "turn/start":
						sawTurnStart = true
					case "thread/unsubscribe":
						sawUnsub = true
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"status": "unsubscribed"}})
						return
					}
				}
			})

		if !errors.Is(driveErr, abortSentinel) {
			t.Fatalf("driveErr = %v, want %v", driveErr, abortSentinel)
		}
		if sawTurnStart {
			t.Fatal("turn/start MUST NOT be sent when OnInit fails")
		}
		if !sawUnsub {
			t.Error("expected best-effort thread/unsubscribe on OnInit abort")
		}
		if listCalls != 2 {
			t.Errorf("listCalls = %d, want 2 (initial starting poll + settled poll)", listCalls)
		}
		initAfter := cx.ReadInit(outPath)
		if !initAfter.Observed || initAfter.MCPToolCounts["good_srv"] != 2 {
			t.Fatalf("post-abort ReadInit = %+v", initAfter)
		}
	})

	t.Run("ServerRequest -32601 rejection item normalization multi-call token_usage and rate-limit error", func(t *testing.T) {
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Workspace: "/w", StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}

		var gotRejection fakeRPCFrame
		outPath, logText, _, driveErr := runFakeCodexPeer(t, context.Background(), plan, "Run tools", nil,
			func(t *testing.T, r *bufio.Reader, writeFrame func(v any), rec *[]fakeRPCFrame) {
				for {
					f, ok := readPeerFrame(r, rec)
					if !ok {
						return
					}
					if f.Error != nil {
						gotRejection = f
						// After our ServerRequest is rejected, finish the turn with items, token_usage, and rate-limit failure.
						writeFrame(map[string]any{
							"method": "item/completed",
							"params": map[string]any{
								"item": map[string]any{
									"id":   "fc1",
									"type": "fileChange",
									"changes": []any{
										map[string]any{"path": "pkg/foo.go", "kind": map[string]any{"type": "update", "move_path": nil}},
									},
								},
							},
						})
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-tools",
								"turnId":   "turn-9",
								"tokenUsage": map[string]any{
									"last":               map[string]any{"inputTokens": 15000, "cachedInputTokens": 12000, "outputTokens": 90, "reasoningOutputTokens": 40, "totalTokens": 15090},
									"total":              map[string]any{"inputTokens": 15000, "cachedInputTokens": 12000, "outputTokens": 90, "reasoningOutputTokens": 40, "totalTokens": 15090},
									"modelContextWindow": 272000,
								},
							},
						})
						// Transient retry error (willRetry=true) should be logged, not emitted as terminal error.
						writeFrame(map[string]any{
							"method": "error",
							"params": map[string]any{
								"threadId":  "tid-tools",
								"turnId":    "turn-9",
								"willRetry": true,
								"error":     map[string]any{"message": "retrying 429", "codexErrorInfo": map[string]any{"httpConnectionFailed": map[string]any{"httpStatusCode": 429}}},
							},
						})
						writeFrame(map[string]any{
							"method": "turn/completed",
							"params": map[string]any{
								"threadId": "tid-tools",
								"turn": map[string]any{
									"id":     "turn-9",
									"status": "failed",
									"items":  []any{},
									"error": map[string]any{
										"message":        "You have hit your ChatGPT usage limit",
										"codexErrorInfo": "usageLimitExceeded",
									},
								},
							},
						})
						continue
					}
					switch f.Method {
					case "initialize":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{}})
					case "thread/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-tools"}}})
					case "mcpServerStatus/list":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
					case "turn/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-9"}}})
						// Send unexpected interactive ServerRequest (id + method)!
						writeFrame(map[string]any{
							"id":     777,
							"method": "item/commandExecution/requestApproval",
							"params": map[string]any{"command": "rm -rf /"},
						})
					case "thread/unsubscribe":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{}})
						return
					}
				}
			})

		if driveErr == nil {
			t.Fatal("expected non-nil driveErr on turn.status=failed")
		}
		if gotRejection.Error == nil || gotRejection.Error.Code != -32601 || string(bytes.TrimSpace(gotRejection.ID)) != "777" {
			t.Fatalf("ServerRequest rejection = %+v, want id=777 code=-32601", gotRejection)
		}
		if !strings.Contains(logText, "item/commandExecution/requestApproval") || !strings.Contains(logText, "willRetry=true") {
			t.Errorf("driver log missing expected diagnostics:\n%s", logText)
		}
		reading := cx.ReadStream(outPath)
		if reading.End != harness.HeadlessEndLimit || !strings.Contains(reading.Detail, "usage limit") {
			t.Fatalf("ReadStream End = (%q, %q), want HeadlessEndLimit", reading.End, reading.Detail)
		}
		if reading.LastTool != "file_change update pkg/foo.go" {
			t.Fatalf("LastTool = %q, want flattened PatchChangeKind 'file_change update pkg/foo.go'", reading.LastTool)
		}
		if !reading.PerCallTurnUsage || reading.Usage.InputTokens != 3000 || reading.Usage.CacheReadTokens != 12000 || reading.Usage.OutputTokens != 90 {
			t.Fatalf("partial usage before turn.failed = %+v", reading)
		}
		if cx.Fork().Bridge().VerifyStream(outPath) {
			t.Fatal("codexBridgeOK must reject stream containing file_change and turn.failed")
		}
	})

	t.Run("ctx cancellation mid-turn sends turn/interrupt and recovers partial usage", func(t *testing.T) {
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Workspace: "/w", StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		dCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		sawInterrupt := make(chan fakeRPCFrame, 1)
		outPath, _, _, driveErr := runFakeCodexPeer(t, dCtx, plan, "Long turn", nil,
			func(t *testing.T, r *bufio.Reader, writeFrame func(v any), rec *[]fakeRPCFrame) {
				for {
					f, ok := readPeerFrame(r, rec)
					if !ok {
						return
					}
					switch f.Method {
					case "initialize":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{}})
					case "thread/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-cancel"}}})
					case "mcpServerStatus/list":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"data": []any{}}})
					case "turn/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-cancel-1"}}})
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-cancel",
								"turnId":   "turn-cancel-1",
								"tokenUsage": map[string]any{
									"last":  map[string]any{"inputTokens": 9000, "cachedInputTokens": 8000, "outputTokens": 55, "reasoningOutputTokens": 15, "totalTokens": 9055},
									"total": map[string]any{"inputTokens": 9000, "cachedInputTokens": 8000, "outputTokens": 55, "reasoningOutputTokens": 15, "totalTokens": 9055},
								},
							},
						})
						// Trigger cancel once Call 1 tokenUsage is flushed.
						time.AfterFunc(30*time.Millisecond, cancel)
					case "turn/interrupt":
						sawInterrupt <- f
						return
					}
				}
			})

		if !errors.Is(driveErr, context.Canceled) {
			t.Fatalf("driveErr = %v, want context.Canceled", driveErr)
		}
		select {
		case intr := <-sawInterrupt:
			if !strings.Contains(string(intr.Params), "tid-cancel") || !strings.Contains(string(intr.Params), "turn-cancel-1") {
				t.Fatalf("turn/interrupt params = %s", intr.Params)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected turn/interrupt before stdin close on ctx cancel")
		}
		reading := cx.ReadStream(outPath)
		if !reading.PerCallTurnUsage || reading.Usage.InputTokens != 1000 || reading.Usage.CacheReadTokens != 8000 || reading.Usage.OutputTokens != 55 {
			t.Fatalf("partial usage after cancel = %+v", reading)
		}
	})

	t.Run("oversized 7000-tool thread.init reaches OnInit directly and decodes via ReadInit", func(t *testing.T) {
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Workspace: "/w", StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}
		const toolTotal = 7000
		abortSentinel := errors.New("missing required server on oversized init")
		var sawTurnStart bool
		var directSnap harness.InitSnapshot

		outPath, _, _, driveErr := runFakeCodexPeer(t, context.Background(), plan, "Do not run",
			func(_ string, directInit harness.HeadlessInit) error {
				if !directInit.Observed || !directInit.ToolsObserved || directInit.MCPToolCounts["good_srv"] != toolTotal {
					t.Errorf("directInit = (Observed=%v, ToolsObserved=%v, good_srv=%d), want %d",
						directInit.Observed, directInit.ToolsObserved, directInit.MCPToolCounts["good_srv"], toolTotal)
				}
				violations := directInit.MinToolViolations(map[string]int{"missing_srv": 1})
				if len(violations) != 1 || violations[0].Server != "missing_srv" {
					t.Errorf("MinToolViolations = %+v, want missing_srv violation", violations)
				}
				directSnap = directInit.Snapshot()
				return abortSentinel
			},
			func(t *testing.T, r *bufio.Reader, writeFrame func(v any), rec *[]fakeRPCFrame) {
				for {
					f, ok := readPeerFrame(r, rec)
					if !ok {
						return
					}
					switch f.Method {
					case "initialize":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"userAgent": "codex/0.179.0"}})
					case "thread/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-oversized"}}})
					case "mcpServerStatus/list":
						tools := make(map[string]any, toolTotal)
						for i := range toolTotal {
							name := "tool_" + strings.Repeat("x", 90) + "_" + string(rune('a'+(i%26))) + strconvFormatInt(i)
							tools[name] = map[string]any{"name": name}
						}
						writeFrame(map[string]any{
							"id": f.ID,
							"result": map[string]any{
								"data": []any{
									map[string]any{"name": "good_srv", "runtimeStatus": "connected", "tools": tools},
								},
							},
						})
					case "turn/start":
						sawTurnStart = true
					case "thread/unsubscribe":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"status": "unsubscribed"}})
						return
					}
				}
			})

		if !errors.Is(driveErr, abortSentinel) {
			t.Fatalf("driveErr = %v, want %v", driveErr, abortSentinel)
		}
		if sawTurnStart {
			t.Fatal("turn/start MUST NOT be sent when OnInit fails on oversized init")
		}
		info, statErr := os.Stat(outPath)
		if statErr != nil || info.Size() <= 512<<10 {
			t.Fatalf("expected >512 KiB stdout stream for oversized thread.init, got size=%d err=%v", info.Size(), statErr)
		}
		streamInit := cx.ReadInit(outPath)
		if !streamInit.Observed || !streamInit.ToolsObserved || streamInit.MCPToolCounts["good_srv"] != toolTotal {
			t.Fatalf("ReadInit failed to decode >512 KiB thread.init: Observed=%v ToolsObserved=%v count=%d",
				streamInit.Observed, streamInit.ToolsObserved, streamInit.MCPToolCounts["good_srv"])
		}
		if streamInit.CompareParity(directSnap) != nil {
			t.Fatalf("ReadInit parity mismatch against direct OnInit snapshot: %+v", streamInit.CompareParity(directSnap))
		}
	})

	t.Run("scopes notifications strictly to opened threadId and active turnId window", func(t *testing.T) {
		plan, err := cx.BuildLaunch(ctx, harness.HeadlessSpawn{Workspace: "/w", StateDir: "/s"})
		if err != nil {
			t.Fatalf("BuildLaunch: %v", err)
		}

		outPath, _, _, driveErr := runFakeCodexPeer(t, context.Background(), plan, "Scoped turn",
			func(_ string, directInit harness.HeadlessInit) error {
				if len(directInit.FailedMCP()) != 0 {
					t.Errorf("foreign-thread startupStatus leaked into FailedMCP: %+v", directInit.FailedMCP())
				}
				return nil
			},
			func(t *testing.T, r *bufio.Reader, writeFrame func(v any), rec *[]fakeRPCFrame) {
				for {
					f, ok := readPeerFrame(r, rec)
					if !ok {
						return
					}
					switch f.Method {
					case "initialize":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{}})
					case "thread/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"model": "gpt-6.3-astra", "thread": map[string]any{"id": "tid-active"}}})
						// Foreign-thread MCP failure must NOT contaminate tid-active's thread.init.
						writeFrame(map[string]any{
							"method": "mcpServer/startupStatus/updated",
							"params": map[string]any{"threadId": "tid-foreign", "name": "foreign_broken_srv", "status": "failed"},
						})
						// Pre-turn/start notifications (even matching tid-active) must be ignored.
						writeFrame(map[string]any{
							"method": "turn/started",
							"params": map[string]any{"threadId": "tid-active", "turn": map[string]any{"id": "turn-pre"}},
						})
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-pre",
								"tokenUsage": map[string]any{
									"last":  map[string]any{"inputTokens": 99000, "cachedInputTokens": 0, "outputTokens": 999, "totalTokens": 99999},
									"total": map[string]any{"inputTokens": 99000, "cachedInputTokens": 0, "outputTokens": 999, "totalTokens": 99999},
								},
							},
						})
						writeFrame(map[string]any{
							"method": "item/completed",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-pre",
								"item":     map[string]any{"id": "pre-msg", "type": "agentMessage", "text": "PRE_TURN_NOISE"},
							},
						})
						writeFrame(map[string]any{
							"method": "error",
							"params": map[string]any{
								"threadId":  "tid-active",
								"turnId":    "turn-pre",
								"willRetry": false,
								"error":     map[string]any{"message": "PRE_TURN_ERROR", "codexErrorInfo": "usageLimitExceeded"},
							},
						})
						writeFrame(map[string]any{
							"method": "turn/completed",
							"params": map[string]any{"threadId": "tid-active", "turn": map[string]any{"id": "turn-pre", "status": "completed"}},
						})
					case "mcpServerStatus/list":
						writeFrame(map[string]any{
							"id": f.ID,
							"result": map[string]any{
								"data": []any{
									map[string]any{"name": "good_srv", "runtimeStatus": "connected", "tools": map[string]any{"ping": map[string]any{"name": "ping"}}},
								},
							},
						})
					case "turn/start":
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-active"}}})
						// Foreign threadId notifications during active turn -> ignored.
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-foreign",
								"turnId":   "turn-active",
								"tokenUsage": map[string]any{
									"last":  map[string]any{"inputTokens": 77000, "cachedInputTokens": 0, "outputTokens": 777, "totalTokens": 77777},
									"total": map[string]any{"inputTokens": 77000, "cachedInputTokens": 0, "outputTokens": 777, "totalTokens": 77777},
								},
							},
						})
						writeFrame(map[string]any{
							"method": "item/completed",
							"params": map[string]any{
								"threadId": "tid-foreign",
								"turnId":   "turn-active",
								"item":     map[string]any{"id": "foreign-msg", "type": "agentMessage", "text": "FOREIGN_THREAD_NOISE"},
							},
						})
						writeFrame(map[string]any{
							"method": "turn/completed",
							"params": map[string]any{"threadId": "tid-foreign", "turn": map[string]any{"id": "turn-active", "status": "failed"}},
						})
						// Mismatched turnId notifications on active thread -> ignored.
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-stale",
								"tokenUsage": map[string]any{
									"last":  map[string]any{"inputTokens": 55000, "cachedInputTokens": 0, "outputTokens": 555, "totalTokens": 55555},
									"total": map[string]any{"inputTokens": 55000, "cachedInputTokens": 0, "outputTokens": 555, "totalTokens": 55555},
								},
							},
						})
						writeFrame(map[string]any{
							"method": "item/completed",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-stale",
								"item":     map[string]any{"id": "stale-cmd", "type": "commandExecution", "command": "echo STALE"},
							},
						})
						writeFrame(map[string]any{
							"method": "error",
							"params": map[string]any{
								"threadId":  "tid-active",
								"turnId":    "turn-stale",
								"willRetry": false,
								"error":     map[string]any{"message": "STALE_TURN_LIMIT", "codexErrorInfo": "usageLimitExceeded"},
							},
						})
						writeFrame(map[string]any{
							"method": "turn/completed",
							"params": map[string]any{"threadId": "tid-active", "turn": map[string]any{"id": "turn-stale", "status": "failed"}},
						})

						// Valid active (tid-active, turn-active) notifications -> recorded!
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-active",
								"tokenUsage": map[string]any{
									"last":  map[string]any{"inputTokens": 5000, "cachedInputTokens": 4000, "outputTokens": 30, "reasoningOutputTokens": 10, "totalTokens": 5030},
									"total": map[string]any{"inputTokens": 5000, "cachedInputTokens": 4000, "outputTokens": 30, "reasoningOutputTokens": 10, "totalTokens": 5030},
								},
							},
						})
						writeFrame(map[string]any{
							"method": "item/completed",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-active",
								"item":     map[string]any{"id": "valid-msg", "type": "agentMessage", "text": "SCOPED_OK"},
							},
						})
						writeFrame(map[string]any{
							"method": "turn/completed",
							"params": map[string]any{
								"threadId": "tid-active",
								"turn":     map[string]any{"id": "turn-active", "status": "completed", "items": []any{}},
							},
						})
					case "thread/unsubscribe":
						// Post-turn/completed notifications arriving before unsubscribe response -> ignored!
						writeFrame(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-active",
								"tokenUsage": map[string]any{
									"last":  map[string]any{"inputTokens": 88000, "cachedInputTokens": 0, "outputTokens": 888, "totalTokens": 88888},
									"total": map[string]any{"inputTokens": 93000, "cachedInputTokens": 4000, "outputTokens": 918, "totalTokens": 93918},
								},
							},
						})
						writeFrame(map[string]any{
							"method": "item/completed",
							"params": map[string]any{
								"threadId": "tid-active",
								"turnId":   "turn-active",
								"item":     map[string]any{"id": "post-msg", "type": "agentMessage", "text": "POST_TURN_NOISE"},
							},
						})
						writeFrame(map[string]any{
							"method": "error",
							"params": map[string]any{
								"threadId":  "tid-active",
								"turnId":    "turn-active",
								"willRetry": false,
								"error":     map[string]any{"message": "POST_TURN_ERROR", "codexErrorInfo": "usageLimitExceeded"},
							},
						})
						writeFrame(map[string]any{"id": f.ID, "result": map[string]any{"status": "unsubscribed"}})
						return
					}
				}
			})

		if driveErr != nil {
			t.Fatalf("DriveLaunch: %v", driveErr)
		}
		reading := cx.ReadStream(outPath)
		if reading.End != harness.HeadlessEndTurn {
			t.Fatalf("End = (%q, %q), want HeadlessEndTurn", reading.End, reading.Detail)
		}
		if reading.LastMessage != "SCOPED_OK" || reading.LastTool != "" {
			t.Fatalf("LastMessage=%q LastTool=%q, want SCOPED_OK and empty LastTool", reading.LastMessage, reading.LastTool)
		}
		if reading.Usage.InputTokens != 1000 || reading.Usage.CacheReadTokens != 4000 || reading.Usage.OutputTokens != 30 || reading.Usage.TotalTokens != 1030 || reading.Usage.LastTurnContextTokens != 5000 {
			t.Fatalf("Usage contaminated by out-of-scope notifications: %+v", reading.Usage)
		}
	})
}

func strconvFormatInt(n int) string {
	var buf [20]byte
	i := len(buf)
	if n == 0 {
		return "0"
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + (n % 10))
		n /= 10
	}
	return string(buf[i:])
}
