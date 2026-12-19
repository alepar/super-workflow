package wf

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

func TestExecutableOnAcceptsAbsolutePathsAndBareNames(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	execFile := filepath.Join(dir, "claude-pinned")
	nonExec := filepath.Join(dir, "not-exec")
	pathExec := filepath.Join(other, "claude")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nonExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathExec, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Absolute executable path resolves directly even with empty PATH.
	if got := executableOn("", execFile); got != execFile {
		t.Errorf("executableOn(\"\", %q) = %q, want %q", execFile, got, execFile)
	}
	// Absolute path to non-executable file, directory, or missing file returns "".
	for _, bad := range []string{nonExec, dir, filepath.Join(dir, "missing"), "", "./claude", "sub/claude"} {
		if got := executableOn(other, bad); got != "" {
			t.Errorf("executableOn(%q, %q) = %q, want empty", other, bad, got)
		}
	}
	// Bare name still resolves on PATH.
	if got := executableOn(other, "claude"); got != pathExec {
		t.Errorf("executableOn(%q, \"claude\") = %q, want %q", other, got, pathExec)
	}
}

func TestAdditiveControlsPreserveSubscriptionOnlyAndArgv(t *testing.T) {
	pinnedDir := t.TempDir()
	pinnedBin := filepath.Join(pinnedDir, "claude-custom")
	if err := os.WriteFile(pinnedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var gotLoginArgv []string
	prev := loginCheck
	loginCheck = func(argv, _ []string, _ string) ([]byte, int) {
		gotLoginArgv = slices.Clone(argv)
		return []byte(loginSubscription), 0
	}
	t.Cleanup(func() { loginCheck = prev })

	cfg := HeadlessConfig{
		Bins:              map[string]string{"claude": pinnedBin},
		NoMCP:             true,
		MCPConfig:         "/etc/mcp.json",
		ExtraAllowedTools: []string{"Bash(git *)", "WebSearch"},
		DisallowedTools:   []string{"WebFetch"},
		SubscriptionOnly:  true,
	}
	r := newSSRun(t, func(o *EngineOptions) { o.Headless = &cfg })
	// Empty PATH proves the pinned absolute binary is resolved directly, not via PATH.
	if _, err := r.e.SpawnWith(r.id, r.claim, r.co, []string{"PATH=" + t.TempDir()}, SpawnOptions{}); err != nil {
		t.Fatalf("spawn with pinned binary and additive controls failed: %v", err)
	}
	if !slices.Equal(gotLoginArgv, []string{pinnedBin, "auth", "status"}) {
		t.Errorf("login check ran %v, want [%s auth status]", gotLoginArgv, pinnedBin)
	}
	if r.p.started != 1 || len(r.p.argv) == 0 || r.p.argv[0] != pinnedBin {
		t.Fatalf("started %d with argv %v, want argv[0]=%q", r.p.started, r.p.argv, pinnedBin)
	}
	joined := strings.Join(r.p.argv, " ")
	for _, want := range []string{
		"--strict-mcp-config",
		"--mcp-config /etc/mcp.json",
		"--disallowedTools WebFetch",
		"Bash(git *) WebSearch",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("spawn argv lacks %q:\n%s", want, joined)
		}
	}

	// Non-executable pinned absolute path fails closed under --subscription-only.
	badBin := filepath.Join(pinnedDir, "missing-claude")
	badCfg := cfg
	badCfg.Bins = map[string]string{"claude": badBin}
	rBad := newSSRun(t, func(o *EngineOptions) { o.Headless = &badCfg })
	if _, err := rBad.e.SpawnWith(rBad.id, rBad.claim, rBad.co, []string{"PATH=" + t.TempDir()}, SpawnOptions{}); !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "is not an executable file") {
		t.Fatalf("expected non-executable refusal, got %v", err)
	}
}

func TestAdditiveControlsPreserveReadStreamRecovery(t *testing.T) {
	pinnedDir := t.TempDir()
	pinnedBin := filepath.Join(pinnedDir, "claude-pinned")
	if err := os.WriteFile(pinnedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := HeadlessConfig{
		Bins:              map[string]string{"claude": pinnedBin},
		NoMCP:             true,
		ExtraAllowedTools: []string{"WebSearch"},
		DisallowedTools:   []string{"WebFetch"},
	}
	r := newSSRun(t, func(o *EngineOptions) { o.Headless = &cfg })
	res, err := r.e.SpawnWith(r.id, r.claim, r.co, []string{"PATH=" + t.TempDir()}, SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatal(err)
	}
	outFile := strings.TrimSuffix(res.ErrLog, ".stderr") + ".stdout"
	if res.ErrLog == "" {
		t.Fatal("no headless_started ErrLog recorded")
	}
	stream := `{"type":"assistant","message":{"content":[{"type":"text","text":"stopping early"}]}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false}` + "\n"
	if err := os.WriteFile(outFile, []byte(stream), 0o600); err != nil {
		t.Fatal(err)
	}
	r.p.leaderExited = true

	ins, err := r.e.HandOutAs(r.id, 1, r.co)
	if err != nil || len(ins) != 1 || ins[0].Kind != InstructionRecovery || ins[0].Recovery == nil {
		t.Fatalf("want recovery instruction, got err=%v ins=%+v", err, ins)
	}
	v := ins[0].Recovery
	if v.Stream != outFile || v.Ended != string(harness.HeadlessEndTurn) || v.LastMessage != "stopping early" {
		t.Errorf("ReadStream recovery not preserved: Stream=%q Ended=%q LastMessage=%q", v.Stream, v.Ended, v.LastMessage)
	}
}

func TestAdditiveControlsPreserveSeedFork(t *testing.T) {
	pinnedDir := t.TempDir()
	pinnedBin := filepath.Join(pinnedDir, "claude-pinned")
	if err := os.WriteFile(pinnedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	type scoutStep struct{}
	assets := t.TempDir()
	tmpl := "{{#if FORKED}}Delta task.{{else}}Full task.{{/if}}\n"
	if err := os.WriteFile(filepath.Join(assets, "task.tmpl.md"), []byte(tmpl), 0o600); err != nil {
		t.Fatal(err)
	}
	d := New("seed-controls")
	scout := NewAgent[scoutStep, ssAnswer](d)
	a := NewAgent[ssAsk, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	gaveUp := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, gaveUp)
	d.OnFailure(Unavailable, gaveUp)
	scout.Spec(PromptText("Explore the repo."), Retry[scoutStep](Const(1), scout.To(gaveUp, "gave up")))
	toA := scout.To(a, "explored")
	scout.Route(func(ssAnswer, Ctx) Edge[scoutStep] { return toA }, toA)
	scout.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierTop))
	a.Spec(PromptTemplate("{assets}/task.tmpl.md", Forked()), Retry[ssAsk](Const(1), a.To(gaveUp, "gave up")))
	next := a.To(done, "ok")
	a.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return next }, next)
	a.Dispatch(OnFamily(FamilyNamed("claude")), ModelTier(TierLight), ForkFrom(scout))
	d.Assets(assets)

	var startedArgvs [][]string
	proc := &seedOKProcess{onStart: func(argv []string, stdout string) {
		startedArgvs = append(startedArgvs, slices.Clone(argv))
		if len(startedArgvs) == 1 {
			_ = os.WriteFile(stdout, []byte(`{"type":"system","subtype":"init","session_id":"scout-s"}`+"\n"+`{"type":"result","subtype":"success","is_error":false}`+"\n"), 0o600)
			return
		}
		if slices.Contains(argv, "--settings") {
			guard := `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
			initEv := `{"type":"system","subtype":"init","permissionMode":"dontAsk"}` + "\n"
			okEv := `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1}` + "\n"
			turn := initEv + `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n" + okEv
			_ = os.WriteFile(stdout, []byte(guard+turn), 0o600)
		}
	}}
	root := t.TempDir()
	runDir := func(id RunID) string { return filepath.Join(root, "runs", string(id)) }
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	cfg := &HeadlessConfig{
		Bins:              map[string]string{"claude": pinnedBin},
		NoMCP:             true,
		MCPConfig:         "/etc/mcp.json",
		ExtraAllowedTools: []string{"WebSearch"},
		DisallowedTools:   []string{"WebFetch"},
	}
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs: []*Def{d}, RunID: "r1", Clock: func() time.Time { return now }, StateRoot: root, RunDir: runDir,
		Harness: "codex", Headless: cfg, HeadlessProcess: proc,
	}).(*Engine)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "codex", Session: "s1"}
	env := []string{"PATH=" + t.TempDir()}

	// Complete scout first so its session is recorded for ForkFrom bridge seeding.
	scoutIns, err := e.HandOutAs(id, 1, co)
	if err != nil || len(scoutIns) != 1 || scoutIns[0].Claim == "" {
		t.Fatalf("want scout offer: %v %+v", err, scoutIns)
	}
	scoutRes, err := e.SpawnWith(id, scoutIns[0].Claim, co, env, SpawnOptions{SingleShot: true})
	if err != nil {
		t.Fatalf("SpawnWith scout failed: %v", err)
	}
	if _, err := e.Done(id, scoutIns[0].Name, Submission{Output: json.RawMessage(`{"ok":true}`)}); err != nil {
		t.Fatalf("Done scout failed: %v", err)
	}

	ins, err := e.HandOutAs(id, 1, co)
	if err != nil || len(ins) != 1 || ins[0].Claim == "" {
		t.Fatalf("want one offer: %v %+v", err, ins)
	}
	claim := ins[0].Claim

	seeds, err := e.SeedShared(id, []string{claim}, 1, co, env)
	if err != nil || len(seeds) != 1 {
		t.Fatalf("SeedShared with additive controls = (%v, %v), want 1 seed", seeds, err)
	}
	if len(startedArgvs) != 2 {
		t.Fatalf("want 2 launches (scout + bridge), got %d", len(startedArgvs))
	}
	seedJoined := strings.Join(startedArgvs[1], " ")
	for _, want := range []string{pinnedBin, "--resume " + scoutRes.Session + " --fork-session", "--strict-mcp-config", "--mcp-config /etc/mcp.json", "--disallowedTools WebFetch"} {
		if !strings.Contains(seedJoined, want) {
			t.Errorf("seed argv lacks %q:\n%s", want, seedJoined)
		}
	}
	if strings.Contains(seedJoined, "WebSearch") {
		t.Errorf("seed argv must not include ExtraAllowedTools:\n%s", seedJoined)
	}

	res, err := e.SpawnWith(id, claim, co, env, SpawnOptions{SingleShot: true, Seeds: seeds})
	if err != nil {
		t.Fatalf("SpawnWith fork failed: %v", err)
	}
	if res.Seed != seeds[0] {
		t.Errorf("SpawnResult.Seed = %q, want %q", res.Seed, seeds[0])
	}
	if len(startedArgvs) != 3 {
		t.Fatalf("want 3 launches (scout + bridge + fork), got %d", len(startedArgvs))
	}
	forkJoined := strings.Join(startedArgvs[2], " ")
	for _, want := range []string{pinnedBin, "--resume " + seeds[0] + " --fork-session", "--strict-mcp-config", "--mcp-config /etc/mcp.json", "--disallowedTools WebFetch", "WebSearch"} {
		if !strings.Contains(forkJoined, want) {
			t.Errorf("fork argv lacks %q:\n%s", want, forkJoined)
		}
	}
}

type seedOKProcess struct {
	onStart func(argv []string, stdout string)
}

func (p *seedOKProcess) Start(argv, _ []string, _, _, stdout, _, _ string) (int, uint64, error) {
	if p.onStart != nil {
		p.onStart(argv, stdout)
	}
	return 5151, 1, nil
}
func (*seedOKProcess) State(HeadlessStartedData) HeadlessState { return HeadlessExited }
func (*seedOKProcess) Stop(HeadlessStartedData) error          { return nil }
func (*seedOKProcess) Sandboxed() string                       { return "" }

func TestHeadlessAdditiveFlagsValidationAndOrNil(t *testing.T) {
	badArgs := []struct {
		name string
		args []string
		want string
	}{
		{"family-bin missing equals", []string{"run", "x", "--family-bin", "claude"}, "family-bin"},
		{"family-bin unknown harness", []string{"run", "x", "--family-bin", "nope=/bin/x"}, "family-bin"},
		{"family-bin relative slash", []string{"run", "x", "--family-bin", "claude=./claude"}, "family-bin"},
		{"family-bin empty value", []string{"run", "x", "--family-bin", "claude="}, "family-bin"},
		{"mcp-config relative", []string{"run", "x", "--headless-mcp-config", "mcp.json"}, "headless-mcp-config"},
		{"allow-tool empty", []string{"run", "x", "--headless-allow-tool", ""}, "headless-allow-tool"},
		{"disallow-tool empty", []string{"run", "x", "--headless-disallow-tool", ""}, "headless-disallow-tool"},
		{"sandbox unknown", []string{"run", "x", "--headless-sandbox", "bogus"}, "headless-sandbox"},
		{"sandbox empty", []string{"run", "x", "--headless-sandbox", ""}, "headless-sandbox"},
		{"profile empty", []string{"run", "x", "--headless-profile", ""}, "headless-profile"},
	}
	for _, tc := range badArgs {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := CLI(MainConfig{}, tc.args, &out, &errOut); code == 0 || !strings.Contains(errOut.String(), tc.want) {
				t.Errorf("CLI(%v) exit=%d stderr=%q, want non-zero mentioning %q", tc.args, code, errOut.String(), tc.want)
			}
		})
	}

	// Each additive field alone makes orNil() non-nil so it is journaled.
	for _, cfg := range []HeadlessConfig{
		{Bins: map[string]string{"claude": "/opt/claude"}},
		{NoMCP: true},
		{MCPConfig: "/etc/mcp.json"},
		{ExtraAllowedTools: []string{"WebSearch"}},
		{DisallowedTools: []string{"WebFetch"}},
		{Sandbox: harness.SandboxInherit},
		{Profile: "review"},
	} {
		if cfg.orNil() == nil {
			t.Errorf("%+v.orNil() = nil, want non-nil", cfg)
		}
	}
	if (HeadlessConfig{}).orNil() != nil {
		t.Errorf("zero HeadlessConfig.orNil() != nil")
	}
	if err := (&HeadlessConfig{Sandbox: "invalid"}).problem(); !errors.Is(err, ErrRejected) {
		t.Errorf("invalid HeadlessConfig.Sandbox problem() = %v, want ErrRejected", err)
	}
	if err := (&HeadlessConfig{Sandbox: harness.SandboxInherit}).problem(); err != nil {
		t.Errorf("valid HeadlessConfig.Sandbox problem() = %v, want nil", err)
	}
}

func TestHeadlessCodexSandboxAndProfileFlowToSpawn(t *testing.T) {
	d := New("codex-sandbox-flow")
	a := NewAgent[ssAsk, ssAnswer](d)
	done := NewTerminal[ssDone](d, Success)
	gaveUp := NewTerminal[ssGaveUp](d, Stopped)
	d.OnFailure(Blocked, gaveUp)
	d.OnFailure(Unavailable, gaveUp)
	a.Spec(PromptText("Edit workspace."), Retry[ssAsk](Const(1), a.To(gaveUp, "gave up")))
	next := a.To(done, "ok")
	a.Route(func(ssAnswer, Ctx) Edge[ssAsk] { return next }, next)
	a.Dispatch(OnFamily(FamilyNamed("codex")), ModelTier(TierStrong), Writable())

	var gotArgv []string
	proc := &seedOKProcess{onStart: func(argv []string, _ string) { gotArgv = slices.Clone(argv) }}
	root := t.TempDir()
	ws := t.TempDir()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	e := NewEngine(MemJournal(), NewAdapters(), EngineOptions{
		Defs:            []*Def{d},
		RunID:           "r1",
		Workspace:       ws,
		Clock:           func() time.Time { return now },
		StateRoot:       root,
		Harness:         "claude",
		Headless:        &HeadlessConfig{Sandbox: harness.SandboxInherit, Profile: "full-dev"},
		HeadlessProcess: proc,
	}).(*Engine)
	id, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co := Coordinator{Harness: "claude", Session: "s1"}
	ins, err := e.HandOutAs(id, 1, co)
	if err != nil || len(ins) != 1 || ins[0].Claim == "" {
		t.Fatalf("want one offer: %v %+v", err, ins)
	}
	if _, err := e.SpawnWith(id, ins[0].Claim, co, []string{"PATH=" + t.TempDir()}, SpawnOptions{}); err != nil {
		t.Fatalf("SpawnWith failed: %v", err)
	}
	joined := strings.Join(gotArgv, " ")
	if strings.Contains(joined, " -s ") {
		t.Errorf("codex argv with SandboxInherit must omit -s:\n%s", joined)
	}
	for _, want := range []string{"-p full-dev", "-C " + ws + " --add-dir " + root} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex argv lacks %q:\n%s", want, joined)
		}
	}
}

func TestHeadlessAgyInternalGuards(t *testing.T) {
	hl := harness.HeadlessFor("agy")
	if hl == nil || hl.HeadlessHome() != "" {
		t.Fatalf("agy headless = %v, home = %q", hl, hl.HeadlessHome())
	}
	cfg := &HeadlessConfig{Homes: map[string]string{"agy": "/ignored"}}
	if err := cfg.problem(); !errors.Is(err, ErrRejected) {
		t.Errorf("HeadlessConfig{Homes[agy]}.problem() = %v, want ErrRejected", err)
	}
	env := childEnv([]string{"PATH=/bin", "ANTIGRAVITY_CONVERSATION_ID=c1", "ANTIGRAVITY_APP_DATA_DIR=/d"}, cfg, "agy", hl, "")
	if !slices.Equal(env, []string{"PATH=/bin"}) {
		t.Errorf("childEnv for agy = %v, want [PATH=/bin]", env)
	}

	// Headless vs interactive model resolution for agy.
	mHeadless, _, err := resolveTiersFor("agy", []Tier{TierStrong}, map[string]string{"strong": "gemini-4-carbon-high"}, true)
	if err != nil || mHeadless["strong"].Model != "gemini-4-carbon-high" {
		t.Errorf("resolveTiersFor(agy, headless=true, canonical) = (%v, %v)", mHeadless, err)
	}
	if _, _, err := resolveTiersFor("agy", []Tier{TierStrong}, map[string]string{"strong": "flash"}, true); !errors.Is(err, errBadModelMap) {
		t.Errorf("resolveTiersFor(agy, headless=true, flash) = %v, want errBadModelMap", err)
	}
	mInteractive, _, err := resolveTiers("agy", []Tier{TierStrong}, map[string]string{"strong": "flash"})
	if err != nil || mInteractive["strong"].Model != "flash" {
		t.Errorf("resolveTiers(agy, interactive, flash) = (%v, %v)", mInteractive, err)
	}
}
