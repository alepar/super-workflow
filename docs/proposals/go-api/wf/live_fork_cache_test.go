package wf_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/sink"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	liveScout  struct{}
	liveMap    struct{}
	liveWorker struct{}
	liveDone   struct{}
	liveStop   struct{}
	liveOut    struct {
		Summary string `json:"summary"`
	}
)

type envEntry struct {
	val string
	set bool
}

// liveInitialEnv captures real host login-home variables at package init time
// before TestMain replaces CODEX_HOME / CLAUDE_CONFIG_DIR with empty temp dirs.
var liveInitialEnv = func() map[string]envEntry {
	m := map[string]envEntry{}
	for _, k := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "HERMES_HOME"} {
		v, ok := os.LookupEnv(k)
		m[k] = envEntry{val: v, set: ok}
	}
	return m
}()

func restoreLiveHomeEnv(t *testing.T) {
	t.Helper()
	prev := map[string]envEntry{}
	for k, initV := range liveInitialEnv {
		cur, ok := os.LookupEnv(k)
		prev[k] = envEntry{val: cur, set: ok}
		if initV.set {
			_ = os.Setenv(k, initV.val)
		} else {
			_ = os.Unsetenv(k)
		}
	}
	t.Cleanup(func() {
		for k, p := range prev {
			if p.set {
				_ = os.Setenv(k, p.val)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	})
}

func liveChildEnviron() []string {
	drop := append(hn.HeadlessScrub(), hn.ParentVar, hn.ClaimVar)
	var out []string
	for _, kv := range hn.ScrubbedEnv(os.Environ(), drop) {
		k, _, _ := strings.Cut(kv, "=")
		if k == wf.NextWaitCapEnv {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func liveForkCacheFanoutCount() int {
	raw := strings.TrimSpace(os.Getenv("WF_LIVE_FANOUT"))
	if raw == "" {
		return 6
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 4 {
		return 4
	}
	return n
}

// liveForkCacheContextDoc builds a deterministic ~29 KB (~7,000+ BPE tokens)
// technical specification document comfortably above forkParityMinParentContext (4096).
func liveForkCacheContextDoc() string {
	var b strings.Builder
	b.WriteString("# Distributed Workflow Telemetry & Routing Specification Corpus\n\n")
	domains := []string{"scheduler", "journal", "checkpoint", "artifact", "recovery", "quota", "dispatch", "lineage"}
	verbs := []string{"reconciles", "validates", "materializes", "partitions", "checksums", "indexes", "audits", "normalizes"}
	for i := 1; i <= 180; i++ {
		dom := domains[i%len(domains)]
		vb := verbs[(i*3)%len(verbs)]
		fmt.Fprintf(&b,
			"## Section %03d (%s.%s.v%d)\n"+
				"Endpoint `rpc/%s/op_%03d` %s monotonic sequence frame `seq_%05d` with digest `sha256:%08x%08x` "+
				"and retention window `%dm` across quorum shard `shard-%02d` (max payload `%d KiB`, retry floor `%dms`).\n\n",
			i, dom, vb, (i%5)+1,
			dom, i, vb, i*37, uint32(i*2654435761), uint32(i*2246822519),
			15+(i%45), (i%16)+1, 64+(i%192), 120+(i*7)%850,
		)
	}
	return b.String()
}

func writeLiveForkCacheAssets(assetsDir string) error {
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		return err
	}
	doc := liveForkCacheContextDoc()
	if err := os.WriteFile(filepath.Join(assetsDir, "context.txt"), []byte(doc), 0o600); err != nil {
		return err
	}
	scoutTmpl := "Reference context:\n\n" + doc + "\n" +
		"Do not inspect files or run any other commands. Submit done immediately with `{\"summary\":\"ready\"}`.\n"
	if err := os.WriteFile(filepath.Join(assetsDir, "scout.tmpl.md"), []byte(scoutTmpl), 0o600); err != nil {
		return err
	}
	workerTmpl := "{{#if FORKED}}\n" +
		"Context is already in this session. Submit done immediately for lane {{item}} with summary set to the lane name above. Do not run any other commands.\n" +
		"{{else}}\n" +
		"Reference context:\n\n" + doc + "\n" +
		"Submit done immediately for lane {{item}} with summary set to the lane name above. Do not run any other commands.\n" +
		"{{/if}}\n"
	return os.WriteFile(filepath.Join(assetsDir, "worker.tmpl.md"), []byte(workerTmpl), 0o600)
}

func buildLiveForkCacheDef(assetsDir, harnessName, model string, fanout int) *wf.Def {
	dispOpts := func(extra ...wf.DispatchOption) []wf.DispatchOption {
		opts := []wf.DispatchOption{wf.OnFamily(wf.FamilyNamed(harnessName)), wf.Effort("low")}
		if model != "" {
			opts = append(opts, wf.Model(model))
		}
		return append(opts, extra...)
	}

	child := wf.New("live-fork-worker")
	worker := wf.NewAgent[liveWorker, liveOut](child)
	cok := wf.NewTerminal[liveDone](child, wf.Success)
	cstop := wf.NewTerminal[liveStop](child, wf.Stopped)
	child.OnFailure(wf.Blocked, cstop)
	child.OnFailure(wf.Unavailable, cstop)
	worker.Spec(
		wf.PromptTemplate("{assets}/worker.tmpl.md", wf.Forked(), wf.Label("item", wf.ChildInput())),
		wf.Retry[liveWorker](wf.Const(1), worker.To(cstop, "worker-failed")),
	)
	worker.Dispatch(dispOpts()...)
	worker.Then(worker.To(cok, "ok"))
	wf.Yield(cok, func(c wf.Ctx) liveOut { return wf.OutputOf(c, worker) })
	wf.Yield(cstop, func(wf.Ctx) liveOut { return liveOut{} })
	child.Assets(assetsDir)

	items := make([]string, fanout)
	for i := range items {
		items[i] = fmt.Sprintf("w%d", i+1)
	}

	root := wf.New("live-fork-cache")
	scout := wf.NewAgent[liveScout, liveOut](root)
	fan := wf.NewMap[liveMap](root, wf.FromValues(items...), func(s string) string { return s }, wf.Typed[string, liveOut](child))
	done := wf.NewTerminal[liveDone](root, wf.Success)
	stop := wf.NewTerminal[liveStop](root, wf.Stopped)
	root.OnFailure(wf.Blocked, stop)
	root.OnFailure(wf.Unavailable, stop)

	scout.Spec(
		wf.PromptTemplate("{assets}/scout.tmpl.md"),
		wf.Retry[liveScout](wf.Const(1), scout.To(stop, "scout-failed")),
	)
	scout.Dispatch(dispOpts()...)
	scout.Then(scout.To(fan, "fanout"))

	fan.Dispatch(wf.ForkFrom(scout))
	fan.Join(wf.AllSettled(), fan.To(done, "done"), fan.To(stop, "partial"))
	root.Assets(assetsDir)
	return root
}

// TestLiveForkCacheHelper is the zero-build CLI entry point invoked by the
// wf-live wrapper script inside live child sessions when WF_LIVE_HELPER=1.
func TestLiveForkCacheHelper(t *testing.T) {
	if os.Getenv("WF_LIVE_HELPER") != "1" {
		return
	}
	assetsDir := os.Getenv("WF_LIVE_ASSETS")
	harnessName := os.Getenv("WF_LIVE_HARNESS")
	model := os.Getenv("WF_LIVE_MODEL")
	fanout, err := strconv.Atoi(os.Getenv("WF_LIVE_FANOUT"))
	if err != nil || fanout < 4 {
		fanout = 6
	}
	def := buildLiveForkCacheDef(assetsDir, harnessName, model, fanout)
	code := wf.CLI(wf.MainConfig{
		Defs: []wf.Registration{{Def: def}},
	}, flag.Args(), os.Stdout, os.Stderr)
	os.Exit(code)
}

func liveHarnessLoggedIn(name string, env []string) (bool, string) {
	hl := hn.HeadlessFor(name)
	if hl == nil {
		return false, "no headless adapter"
	}
	defaultBin := hl.EnvSpec().DefaultBin
	if defaultBin == "" {
		return false, "no default executable"
	}
	bin, err := exec.LookPath(defaultBin)
	if err != nil {
		return false, fmt.Sprintf("%s not on PATH", defaultBin)
	}
	spec := hl.LoginCheck(bin)
	if len(spec.Argv) == 0 || spec.LoggedIn == nil {
		return false, "no login check"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Env = env
	out, runErr := cmd.CombinedOutput()
	exitCode := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if !spec.LoggedIn(out, exitCode) {
		return false, fmt.Sprintf("%s exited %d: %s", strings.Join(spec.Argv, " "), exitCode, strings.TrimSpace(string(out)))
	}
	return true, bin
}

func selectLiveHarnesses(t *testing.T, env []string) []string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("WF_LIVE_HARNESSES"))
	if raw != "" {
		var list []string
		for _, part := range strings.Split(raw, ",") {
			h := hn.Canonical(strings.TrimSpace(part))
			if h == "" {
				continue
			}
			ok, detail := liveHarnessLoggedIn(h, env)
			if !ok {
				t.Fatalf("explicitly requested harness %q unavailable: %s", h, detail)
			}
			list = append(list, h)
		}
		if len(list) == 0 {
			t.Fatalf("WF_LIVE_HARNESSES=%q selected no harnesses", raw)
		}
		return list
	}
	okCx, detailCx := liveHarnessLoggedIn("codex", env)
	if !okCx {
		t.Fatalf("default live harness codex unavailable: %s", detailCx)
	}
	list := []string{"codex"}
	if okCl, detailCl := liveHarnessLoggedIn("claude", env); okCl {
		list = append(list, "claude")
	} else {
		t.Logf("skipping optional claude live fan-out check (%s)", detailCl)
	}
	return list
}

func TestLiveForkCacheDefLint(t *testing.T) {
	assetsDir := t.TempDir()
	if err := writeLiveForkCacheAssets(assetsDir); err != nil {
		t.Fatalf("writeLiveForkCacheAssets: %v", err)
	}
	for _, h := range []string{"codex", "claude"} {
		def := buildLiveForkCacheDef(assetsDir, h, "", 4)
		if ps := def.Lint(); len(ps) != 0 {
			t.Fatalf("%s def.Lint: %v", h, ps)
		}
	}
}

func TestLiveForkCacheFanout(t *testing.T) {
	if os.Getenv("WF_LIVE_HARNESS_TEST") != "1" {
		t.Skip("set WF_LIVE_HARNESS_TEST=1 to run live harness KV-cache smoke tests")
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	restoreLiveHomeEnv(t)
	childEnv := liveChildEnviron()
	harnesses := selectLiveHarnesses(t, childEnv)
	fanout := liveForkCacheFanoutCount()

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for _, harnessName := range harnesses {
		harnessName := harnessName
		t.Run(harnessName, func(t *testing.T) {
			var model string
			switch harnessName {
			case "codex":
				model = strings.TrimSpace(os.Getenv("WF_LIVE_CODEX_MODEL"))
			case "claude":
				model = strings.TrimSpace(os.Getenv("WF_LIVE_CLAUDE_MODEL"))
			}

			rootDir := t.TempDir()
			stateDir := filepath.Join(rootDir, "state")
			wsDir := filepath.Join(rootDir, "ws")
			assetsDir := filepath.Join(rootDir, "assets")
			binDir := filepath.Join(stateDir, "bin")
			for _, dir := range []string{stateDir, wsDir, binDir} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeLiveForkCacheAssets(assetsDir); err != nil {
				t.Fatalf("writeLiveForkCacheAssets: %v", err)
			}

			wfBin := filepath.Join(binDir, "wf-live")
			wrapper := fmt.Sprintf(
				"#!/bin/sh\nWF_LIVE_HELPER=1 WF_LIVE_ASSETS=%s WF_LIVE_HARNESS=%s WF_LIVE_MODEL=%s WF_LIVE_FANOUT=%d exec %s -test.run=^TestLiveForkCacheHelper$ -- \"$@\"\n",
				sink.Quote(assetsDir),
				sink.Quote(harnessName),
				sink.Quote(model),
				fanout,
				sink.Quote(exe),
			)
			if err := os.WriteFile(wfBin, []byte(wrapper), 0o755); err != nil {
				t.Fatalf("write wf-live wrapper: %v", err)
			}

			def := buildLiveForkCacheDef(assetsDir, harnessName, model, fanout)
			if ps := def.Lint(); len(ps) != 0 {
				t.Fatalf("def.Lint: %v", ps)
			}

			hlCfg := &wf.HeadlessConfig{
				All:          harnessName,
				NoMCP:        true,
				SkipMCPCheck: true,
			}
			e := wf.NewEngine(wf.FileJournal(stateDir), wf.NewAdapters(), wf.EngineOptions{
				Defs:      []*wf.Def{def},
				RunID:     wf.RunID("live-fc-" + harnessName),
				StateRoot: stateDir,
				Workspace: wsDir,
				Binary:    wfBin,
				Harness:   harnessName,
				Headless:  hlCfg,
				RunDir:    func(r wf.RunID) string { return filepath.Join(stateDir, "runs", string(r)) },
				VerbLine: func(run wf.RunID, verb string, args ...string) string {
					parts := []string{sink.Quote(wfBin), verb, sink.Quote(string(run))}
					for _, a := range args {
						if strings.HasPrefix(a, "<") && strings.HasSuffix(a, ">") {
							parts = append(parts, a)
						} else {
							parts = append(parts, sink.Quote(a))
						}
					}
					return strings.Join(append(parts, "--state-dir", sink.Quote(stateDir)), " ")
				},
			}).(*wf.Engine)

			run, err := e.Run(def, nil, nil)
			if err != nil {
				t.Fatalf("e.Run: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			var drvOut bytes.Buffer
			drv := &wf.RunDriver{
				Run: run,
				Coordinator: wf.Coordinator{
					Harness:  harnessName,
					Session:  "live-driver-" + harnessName,
					Children: fanout,
					Program:  true,
				},
				Environ:    childEnv,
				SingleShot: true,
				Stagger:    5 * time.Second,
				ForkMin:    wf.DefaultForkMin,
				Ctx:        ctx,
				Out:        &drvOut,
			}

			var finalDrive wf.DriveState
			for {
				st, stepErr := drv.Step(e)
				if stepErr != nil {
					t.Fatalf("RunDriver.Step error: %v\ndriver output:\n%s", stepErr, drvOut.String())
				}
				if st == wf.DriveSucceeded || st == wf.DriveEnded || st == wf.DrivePaused {
					finalDrive = st
					break
				}
				if err := ctx.Err(); err != nil {
					_ = e.Stop(run, "live test timeout")
					t.Fatalf("live run timed out: %v\ndriver output:\n%s", err, drvOut.String())
				}
				time.Sleep(200 * time.Millisecond)
			}
			e.DrainEndedHeadless(run, 15*time.Second)

			rs, err := e.Status(run)
			if err != nil {
				t.Fatalf("e.Status: %v", err)
			}
			if finalDrive != wf.DriveSucceeded || rs.Phase != wf.RunEnded || rs.Outcome != wf.Success {
				t.Fatalf("live run did not succeed: drive=%v phase=%q outcome=%q paused=%+v degraded=%+v\ndriver output:\n%s",
					finalDrive, rs.Phase, rs.Outcome, drv.Paused, rs.Degraded, drvOut.String())
			}

			// 1. Journaled HeadlessStartedData & finalized UnitUsageSnapshot assertions.
			recs, err := wf.ReadJournal(stateDir, run)
			if err != nil {
				t.Fatalf("ReadJournal: %v", err)
			}
			startedByUnit := map[string]wf.HeadlessStartedData{}
			pendingByUnit := map[string]wf.HeadlessStartedData{}
			snapByUnit := map[string]wf.UnitUsageSnapshot{}
			for _, r := range recs {
				switch r.Kind {
				case wf.JournalHeadlessStarted:
					var hs wf.HeadlessStartedData
					if err := json.Unmarshal(r.Data, &hs); err != nil {
						t.Fatalf("unmarshal HeadlessStartedData: %v", err)
					}
					if hs.Pid == 0 {
						pendingByUnit[hs.Name] = hs
					} else {
						startedByUnit[hs.Name] = hs
					}
				case wf.JournalMetadataAttached:
					var md wf.MetadataAttachedData
					if err := json.Unmarshal(r.Data, &md); err != nil {
						t.Fatalf("unmarshal MetadataAttachedData: %v", err)
					}
					if md.UnitUsage != nil {
						snapByUnit[md.UnitUsage.Unit] = *md.UnitUsage
					}
				}
			}

			scoutHS, ok := startedByUnit["liveScout#1"]
			if !ok {
				t.Fatalf("missing started HeadlessStartedData for liveScout#1: %+v", startedByUnit)
			}
			if scoutHS.Ephemeral || slices.Contains(scoutHS.Argv, "--ephemeral") {
				t.Fatalf("liveScout#1 must not be ephemeral: Ephemeral=%v Argv=%q", scoutHS.Ephemeral, scoutHS.Argv)
			}

			// 2. Parent usage assertions.
			rep, err := e.Usage(run)
			if err != nil {
				t.Fatalf("e.Usage: %v", err)
			}
			usageByUnit := map[string]wf.UnitUsageRow{}
			for _, u := range rep.Units {
				usageByUnit[u.UnitName] = u
			}
			scoutUsage, ok := usageByUnit["liveScout#1"]
			if !ok {
				t.Fatalf("missing UnitUsageRow for liveScout#1: %+v", rep.Units)
			}
			scoutSnap, ok := snapByUnit["liveScout#1"]
			if !ok {
				t.Fatalf("missing finalized UnitUsageSnapshot for liveScout#1: %+v", snapByUnit)
			}
			parentSessionID := scoutUsage.SessionID
			if parentSessionID == "" {
				t.Fatalf("liveScout#1 recorded empty SessionID: %+v", scoutUsage)
			}
			parentCtx := scoutSnap.Usage.LastTurnContextTokens
			if parentCtx < 4096 || scoutSnap.Usage.LastTurnAggregated {
				t.Fatalf("liveScout#1 LastTurnContextTokens=%d LastTurnAggregated=%v, want >=4096 and !LastTurnAggregated (snap=%+v)",
					parentCtx, scoutSnap.Usage.LastTurnAggregated, scoutSnap)
			}

			// 3. Leaf launch & Call-1 KV-cache hit rate assertions.
			wantEphemeral := harnessName == "codex"
			var table strings.Builder
			fmt.Fprintf(&table, "\n%-26s %10s %11s %15s %18s %8s %10s %6s\n",
				"unit", "parentCtx", "deltaInput", "deltaCacheRead", "firstTurnCacheRead", "ftAgg", "parity", "hit")
			hits := 0
			for i := 1; i <= fanout; i++ {
				unitName := fmt.Sprintf("liveMap/w%d/liveWorker#1", i)
				hs, ok := startedByUnit[unitName]
				if !ok {
					t.Fatalf("missing started HeadlessStartedData for %s", unitName)
				}
				pend, hasPend := pendingByUnit[unitName]
				if hs.ForkOf != parentSessionID {
					t.Fatalf("%s ForkOf = %q, want parent session %q (degraded=%+v)", unitName, hs.ForkOf, parentSessionID, rs.Degraded)
				}
				usesAppServer := slices.Contains(hs.Argv, "app-server")
				hasEphemFlag := slices.Contains(hs.Argv, "--ephemeral")
				wantEphemFlag := wantEphemeral && !usesAppServer
				if hs.Ephemeral != wantEphemeral || hasEphemFlag != wantEphemFlag || (hasPend && pend.Ephemeral != wantEphemeral) {
					t.Fatalf("%s ephemeral mismatch for %s: started.Ephemeral=%v pending.Ephemeral=%v hasFlag=%v want=%v wantFlag=%v argv=%q",
						unitName, harnessName, hs.Ephemeral, pend.Ephemeral, hasEphemFlag, wantEphemeral, wantEphemFlag, hs.Argv)
				}

				u, ok := usageByUnit[unitName]
				if !ok {
					t.Fatalf("missing UnitUsageRow for %s", unitName)
				}
				snap, ok := snapByUnit[unitName]
				if !ok {
					t.Fatalf("missing UnitUsageSnapshot for %s", unitName)
				}
				ftAgg := snap.Usage.FirstTurnAggregated
				var isHit bool
				if !ftAgg {
					isHit = u.ForkCacheStatus == wf.ForkCacheHit
				} else {
					isHit = u.InputTokens*2 < parentCtx && u.CacheReadTokens >= parentCtx
				}
				if isHit {
					hits++
				}
				fmt.Fprintf(&table, "%-26s %10d %11d %15d %18d %8t %10q %6t\n",
					unitName, parentCtx, u.InputTokens, u.CacheReadTokens,
					u.FirstTurnCacheReadTokens, ftAgg, u.ForkCacheStatus, isHit)
			}
			t.Logf("%s live fan-out KV-cache summary (parent=%s, model=%q, hits=%d/%d):%s",
				harnessName, parentSessionID, scoutUsage.Model, hits, fanout, table.String())

			if len(rep.ForkCacheWarnings) != 0 {
				t.Fatalf("%s recorded unexpected ForkCacheWarnings: %+v%s", harnessName, rep.ForkCacheWarnings, table.String())
			}
			if hits*100 < fanout*80 {
				t.Fatalf("%s Call-1 KV-cache hit rate = %d/%d (< 80%% threshold)%s", harnessName, hits, fanout, table.String())
			}
		})
	}
}
