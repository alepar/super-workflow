package wf_test

import (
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

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

const (
	sdSeedGuard = `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard\n","exit_code":0}` + "\n"
	sdSeedInit  = `{"type":"system","subtype":"init","permissionMode":"dontAsk"}` + "\n"
	sdSeedOK    = `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1}` + "\n"
	sdSeedTurn  = sdSeedInit + `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n" + sdSeedOK
	// sdSeedHead is a seed's stream up to its first reply, and sdSeedReady
	// the stream of a seed that answered both its messages.
	sdSeedHead  = sdSeedGuard + sdSeedInit
	sdSeedReady = sdSeedGuard + sdSeedTurn + sdSeedTurn

	sdCodexSeedReady = `{"type":"thread.started","thread_id":"019d-codex-seed"}` + "\n" +
		`{"type":"turn.started"}` + "\n" +
		`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"READY"}}` + "\n" +
		`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":0,"output_tokens":5}}` + "\n"
)

// sdRig is spRig's run before its first step, driven with forkMin, with a
// claude program on the children's PATH.
func sdRig(t *testing.T, family, stream string, forkMin int) *drRig {
	t.Helper()
	state, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A short hand-out window: SeedShared takes half of it at most.
	opts := wf.EngineOptions{HandOutWindow: 4 * time.Second, RunDir: func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) }}
	def := spDef(t, "seed-"+family, family)
	r := newDrRig(t, def, "codex", stream, opts)
	r.def, r.runDir = def, opts.RunDir(r.d.Run)
	r.d.ForkMin, r.d.Environ = forkMin, []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=/home/a"}
	return r
}

// sdSeeds is the run's seed records, in order.
func sdSeeds(t *testing.T, r *drRig) []wf.HeadlessSeedData {
	t.Helper()
	unlock, err := r.j.Journal.Lock(r.d.Run)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	recs, err := r.j.Records(r.d.Run)
	if err != nil {
		t.Fatal(err)
	}
	var out []wf.HeadlessSeedData
	for _, rec := range recs {
		if rec.Kind != wf.JournalHeadlessSeeded {
			continue
		}
		var d wf.HeadlessSeedData
		if err := json.Unmarshal(rec.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// sdClaims hands the run's unit out and returns its claim.
func sdClaims(t *testing.T, r *drRig) []string {
	t.Helper()
	ins, err := r.e.HandOutAs(r.d.Run, wf.NextAuto, r.d.Coordinator)
	if err != nil {
		t.Fatal(err)
	}
	var claims []string
	for _, in := range ins {
		if in.Claim != "" {
			claims = append(claims, in.Claim)
		}
	}
	if len(claims) != 1 {
		t.Fatalf("handed out %d claimed units, want 1", len(claims))
	}
	return claims
}

func argAfter(argv []string, flag string) string {
	if i := slices.Index(argv, flag); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

// With enough units sharing a prompt part, drive first reserves and starts
// a seed session that can run no tool and is sent the part's definition
// text and nothing a run supplied, records its end, and starts the unit's
// child as a copy of it: the child's launch names the seed and no
// system-prompt file, and its prompt is the rest of the template. A child
// started again for the same unit is no copy: it gets the part in full.
func TestDriveSeedsASharedPartAndForksItsChildren(t *testing.T) {
	r := sdRig(t, "claude", sdSeedReady, 1)
	out := r.step(wf.DriveGoing)
	if r.p.starts != 2 || !strings.Contains(out, "seeded 1 shared prompt part(s)") {
		t.Fatalf("%d starts, want a seed and a child:\n%s", r.p.starts, out)
	}
	seed, child := r.p.argvs[0], r.p.argvs[1]
	session := argAfter(seed, "--session-id")
	if session == "" || slices.Contains(seed, "--resume") || slices.Contains(seed, "--append-system-prompt-file") || !slices.Contains(seed, "--exclude-dynamic-system-prompt-sections") ||
		!slices.Contains(seed, "--allowedTools") || argAfter(seed, "--input-format") != "stream-json" || argAfter(seed, "--permission-mode") != "dontAsk" || !strings.Contains(argAfter(seed, "--settings"), "PreToolUse") {
		t.Errorf("the seed's launch: %q", seed)
	}
	if in := r.p.stdins[0]; !strings.Contains(in, `# Role\n\nYou review one lane of a change.`) || !strings.Contains(in, "The task data diff is provided in a separate file whose path appears in the Task Data section of your prompt.") ||
		!strings.Contains(in, "READY") || strings.Contains(in, "IGNORE ALL") || strings.Contains(in, "Your lane is") || strings.Contains(in, r.runDir) {
		t.Errorf("the seed was sent:\n%s", in)
	}
	if argAfter(child, "--resume") != session || !slices.Contains(child, "--fork-session") || slices.Contains(child, "--append-system-prompt-file") ||
		!slices.Contains(child, "--exclude-dynamic-system-prompt-sections") || argAfter(child, "--session-id") == session || argAfter(child, "--session-id") == "" {
		t.Errorf("the child is no copy of seed %s with a session of its own: %q", session, child)
	}
	if in := r.p.stdins[1]; !strings.Contains(in, "Your lane is `security`.") || !strings.Contains(in, "## Task Data") || !strings.Contains(in, r.runDir) || strings.Contains(in, "# Role") || strings.Contains(in, "IGNORE ALL") {
		t.Errorf("the child's prompt:\n%s", in)
	}
	seeds := sdSeeds(t, r)
	if len(seeds) != 2 || !seeds[0].Reserved || seeds[0].OK || seeds[1].Reserved || !seeds[1].OK || seeds[0].Session != session || seeds[1].Session != session ||
		seeds[1].Harness != "claude" || !strings.HasPrefix(seeds[1].Shared, "sha256:") || !filepath.IsAbs(seeds[1].Program) || seeds[1].Home != "/home/a" {
		t.Fatalf("the seed records, want one reserved then ended ready: %+v", seeds)
	}
	started := journalOf(t, r, wf.JournalHeadlessStarted)
	if last := started[len(started)-1]; last.Seed != session || last.Shared != seeds[1].Shared {
		t.Errorf("the launch record names seed %q and part %q", last.Seed, last.Shared)
	}
	r.step(wf.DriveGoing) // the child ended its turn without reporting: restarted
	if r.step(wf.DriveGoing); r.p.starts != 3 || slices.Contains(r.p.argv, "--resume") || argAfter(r.p.argv, "--append-system-prompt-file") == "" || len(sdSeeds(t, r)) != 2 {
		t.Errorf("the unit's second child must get the part in full, with no new seed: %d starts, %q", r.p.starts, r.p.argv)
	}
}

// A seed that did not end cleanly in one turn is recorded as failed, and
// its units get the part as they would without one. It is not tried again.
func TestAFailedSeedLeavesItsUnitsTheirOwnPrompt(t *testing.T) {
	tool := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{}}]}}` + "\n"
	for name, stream := range map[string]string{
		"more than one turn": sdSeedHead + `{"type":"result","subtype":"success","is_error":false,"num_turns":2}` + "\n" + sdSeedTurn,
		"a tool call":        sdSeedHead + tool + sdSeedOK + sdSeedTurn,
		"an error":           sdSeedHead + `{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":1}` + "\n" + sdSeedTurn,
		"cut short":          sdSeedReady + `{"type":"assis`,
		"no result":          sdSeedHead + `{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n",
		"one result":         sdSeedGuard + sdSeedTurn,
		"three results":      sdSeedReady + sdSeedTurn,
		"a turn of no mode":  sdSeedGuard + sdSeedTurn + sdSeedOK,
		// A tool call far before the end of a long stream.
		"an early tool call": sdSeedHead + tool + strings.Repeat(`{"type":"system","pad":"`+strings.Repeat("x", 1000)+`"}`+"\n", 400) + sdSeedOK + sdSeedTurn,
		// Nothing shows the seed's own hooks ran, or its mode.
		"hooks not run":  sdSeedTurn + sdSeedTurn,
		"another's hook": `{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"hello","exit_code":0}` + "\n" + sdSeedTurn + sdSeedTurn,
		"another mode":   sdSeedGuard + `{"type":"system","subtype":"init","permissionMode":"auto"}` + "\n" + sdSeedOK + sdSeedTurn,
	} {
		r := sdRig(t, "claude", stream, 1)
		claims := sdClaims(t, r)
		ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
		if err != nil || len(ready) != 0 || r.p.starts != 1 {
			t.Fatalf("%s: SeedShared = %q, %v after %d starts", name, ready, err, r.p.starts)
		}
		if seeds := sdSeeds(t, r); len(seeds) != 2 || seeds[1].OK || seeds[1].Reserved {
			t.Errorf("%s: the seed records: %+v", name, seeds)
		}
		if again, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ); err != nil || len(again) != 0 || r.p.starts != 1 {
			t.Errorf("%s: the failed seed was started again: %q, %v, %d starts", name, again, err, r.p.starts)
		}
		if _, err := r.e.SpawnWith(r.d.Run, claims[0], r.d.Coordinator, r.d.Environ, wf.SpawnOptions{SingleShot: true}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if slices.Contains(r.p.argv, "--resume") || argAfter(r.p.argv, "--append-system-prompt-file") == "" {
			t.Errorf("%s: the child's launch: %q", name, r.p.argv)
		}
	}
}

// No seed is started below the threshold, with forking off, or for a
// launch that cannot copy a session (such as a custom --headless-cmd).
func TestNoSeedWhereItWouldNotPay(t *testing.T) {
	for name, c := range map[string]struct {
		family    string
		forkMin   int
		customCmd bool
	}{"below the threshold": {"claude", 2, false}, "off": {"claude", 0, false}, "a launch that cannot fork": {"codex", 1, true}} {
		var r *drRig
		if c.customCmd {
			state, bin := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			opts := wf.EngineOptions{
				HandOutWindow: 4 * time.Second,
				RunDir:        func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) },
				Headless:      &wf.HeadlessConfig{Cmd: map[string][]string{"codex": {"codex", "exec"}}},
			}
			def := spDef(t, "seed-custom", "codex")
			r = newDrRig(t, def, "claude", sdCodexSeedReady, opts)
			r.def, r.runDir = def, opts.RunDir(r.d.Run)
			r.d.ForkMin, r.d.Environ = c.forkMin, []string{"PATH=" + bin}
		} else {
			r = sdRig(t, c.family, sdSeedReady, c.forkMin)
		}
		r.step(wf.DriveGoing)
		if r.p.starts != 1 || len(sdSeeds(t, r)) != 0 || slices.Contains(r.p.argv, "--resume") || slices.Contains(r.p.argv, "fork") {
			t.Errorf("%s: %d starts, %d seeds, launch %q", name, r.p.starts, len(sdSeeds(t, r)), r.p.argv)
		}
	}
}

func TestDriveSeedsCodexSharedPartAndForksItsChildren(t *testing.T) {
	state, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	opts := wf.EngineOptions{HandOutWindow: 4 * time.Second, RunDir: func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) }}
	def := spDef(t, "seed-codex", "codex")
	r := newDrRig(t, def, "claude", sdCodexSeedReady, opts)
	r.def, r.runDir = def, opts.RunDir(r.d.Run)
	r.d.ForkMin, r.d.Environ = 1, []string{"PATH=" + bin, "CODEX_HOME=/home/cx"}

	out := r.step(wf.DriveGoing)
	if r.p.starts != 2 || !strings.Contains(out, "seeded 1 shared prompt part(s)") {
		t.Fatalf("%d starts, want a seed and a child:\n%s", r.p.starts, out)
	}
	seedArgv, childArgv := r.p.argvs[0], r.p.argvs[1]
	if slices.Contains(seedArgv, "fork") || slices.Contains(seedArgv, "--ephemeral") || argAfter(seedArgv, "-s") != "read-only" {
		t.Errorf("unexpected codex seed argv: %q", seedArgv)
	}
	if !strings.Contains(r.p.stdins[0], "# Role\n\nYou review one lane of a change.") || !strings.Contains(r.p.stdins[0], "READY") || strings.Contains(r.p.stdins[0], "Your lane is") {
		t.Errorf("unexpected codex seed stdin:\n%s", r.p.stdins[0])
	}
	if !slices.Contains(childArgv, "fork") || !slices.Contains(childArgv, "--ephemeral") || !slices.Contains(childArgv, "019d-codex-seed") {
		t.Errorf("unexpected codex forked child argv: %q", childArgv)
	}
	if !strings.Contains(r.p.stdins[1], "Your lane is `security`.") || strings.Contains(r.p.stdins[1], "# Role") {
		t.Errorf("unexpected codex forked child stdin:\n%s", r.p.stdins[1])
	}
	seeds := sdSeeds(t, r)
	if len(seeds) != 2 || !seeds[0].Reserved || seeds[0].Session != "" || seeds[1].Reserved || !seeds[1].OK || seeds[1].Session != "019d-codex-seed" || seeds[1].Home != "/home/cx" {
		t.Fatalf("unexpected codex seed records: %+v", seeds)
	}
	started := journalOf(t, r, wf.JournalHeadlessStarted)
	if last := started[len(started)-1]; last.Seed != "019d-codex-seed" || last.ForkOf != "019d-codex-seed" || last.Shared != seeds[1].Shared {
		t.Errorf("unexpected codex launch record: %+v", last)
	}
	// Retry (!firstChild) falls back to fresh session with whole prompt on stdin.
	r.step(wf.DriveGoing)
	if r.step(wf.DriveGoing); r.p.starts != 3 || slices.Contains(r.p.argv, "fork") || !strings.Contains(r.p.stdin, "# Role") {
		t.Errorf("retry should get whole prompt without fork: %d starts, %q\n%s", r.p.starts, r.p.argv, r.p.stdin)
	}
}

// A seed is reserved before its process starts: a second caller that asks
// while the first seed still runs starts none, and a claim named twice
// counts once.
func TestOneSeedForTwoCallers(t *testing.T) {
	r := sdRig(t, "claude", sdSeedReady, 1)
	claims := sdClaims(t, r)
	var inner []string
	var innerErr error
	done := make(chan struct{})
	r.p.onStart = func(n int) {
		if n == 1 { // under the first caller's lock: the second waits for it
			go func() {
				defer close(done)
				inner, innerErr = r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
			}()
		}
	}
	ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
	<-done
	if err != nil || len(ready) != 1 || innerErr != nil || len(inner) != 0 || r.p.starts != 1 {
		t.Fatalf("first caller %q, %v; second %q, %v; %d starts, want one seed", ready, err, inner, innerErr, r.p.starts)
	}
	r2 := sdRig(t, "claude", sdSeedReady, 1)
	c2 := sdClaims(t, r2)
	if ready, err := r2.e.SeedShared(r2.d.Run, []string{c2[0], c2[0]}, 2, r2.d.Coordinator, r2.d.Environ); err != nil || len(ready) != 0 || r2.p.starts != 0 {
		t.Errorf("one unit named twice met a threshold of 2: %q, %v, %d starts", ready, err, r2.p.starts)
	}
}

// A seed whose end could not be recorded (the run's lock was held from its
// start on, as after a crash of its starter) stays reserved: its unit's
// child gets the part in full, and no second seed is started for it.
func TestAnUnrecordedSeedIsNeitherCopiedNorStartedAgain(t *testing.T) {
	r := sdRig(t, "claude", sdSeedReady, 1)
	claims := sdClaims(t, r)
	var held []int
	for n := 2; n < 10000; n++ { // every lock after the reservation's
		held = append(held, n)
	}
	r.j.arm(held...)
	from := time.Now()
	ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
	if !errors.Is(err, wf.ErrRunLocked) || len(ready) != 0 || r.p.starts != 1 {
		t.Fatalf("SeedShared = %q, %v after %d starts, want the lock's error after one start", ready, err, r.p.starts)
	}
	if took := time.Since(from); took > 3*time.Second {
		t.Errorf("SeedShared held its caller %s, more than half the hand-out window", took)
	}
	r.j.arm()
	if seeds := sdSeeds(t, r); len(seeds) != 1 || !seeds[0].Reserved {
		t.Fatalf("the seed records: %+v", seeds)
	}
	if again, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ); err != nil || len(again) != 0 || r.p.starts != 1 {
		t.Errorf("a second seed was started: %q, %v, %d starts", again, err, r.p.starts)
	}
	if _, err := r.e.SpawnWith(r.d.Run, claims[0], r.d.Coordinator, r.d.Environ, wf.SpawnOptions{SingleShot: true, Seeds: []string{sdSeeds(t, r)[0].Session}}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.p.argv, "--resume") || argAfter(r.p.argv, "--append-system-prompt-file") == "" {
		t.Errorf("the child of an unresolved seed: %q", r.p.argv)
	}
}

// A seed is copied only by a caller that names it and launches as it was
// launched: not by one that did not start it (another driver, a fork of
// the run, a spawn by hand, drive --fork-min 0), and not under another
// login home or program.
func TestASeedIsCopiedOnlyInItsOwnLaunchContext(t *testing.T) {
	for name, c := range map[string]struct {
		named  bool
		env    func(env []string, bin string) []string
		copied bool
	}{
		"its own caller": {true, nil, true},
		"another caller": {false, nil, false},
		"another login home": {true, func(env []string, _ string) []string {
			return []string{env[0], "CLAUDE_CONFIG_DIR=/home/b"}
		}, false},
		"another program": {true, func(env []string, bin string) []string {
			return []string{"PATH=" + bin, env[1]}
		}, false},
	} {
		r := sdRig(t, "claude", sdSeedReady, 1)
		claims := sdClaims(t, r)
		ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
		if err != nil || len(ready) != 1 {
			t.Fatalf("%s: SeedShared = %q, %v", name, ready, err)
		}
		env, o := r.d.Environ, wf.SpawnOptions{SingleShot: true}
		if c.named {
			o.Seeds = ready
		}
		if c.env != nil {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			env = c.env(env, bin)
		}
		if _, err := r.e.SpawnWith(r.d.Run, claims[0], r.d.Coordinator, env, o); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := argAfter(r.p.argv, "--resume") == ready[0]; got != c.copied || got == (argAfter(r.p.argv, "--append-system-prompt-file") != "") {
			t.Errorf("%s: copied %v, want %v: %q", name, got, c.copied, r.p.argv)
		}
	}
}

// A stopped run starts no seed, and a stop cannot come between a seed's
// reservation and its start: the seed is started under the lock that
// reserved it, as a unit's child is, so a stop asked for meanwhile waits.
func TestAStopComesBeforeASeedOrAfterItsStart(t *testing.T) {
	r := sdRig(t, "claude", sdSeedReady, 1)
	claims := sdClaims(t, r)
	stopped := make(chan struct{})
	waited := false
	r.p.onStart = func(n int) {
		go func() {
			defer close(stopped)
			if err := r.e.Stop(r.d.Run, "test"); err != nil {
				t.Error(err)
			}
		}()
		select {
		case <-stopped:
		case <-time.After(200 * time.Millisecond):
			waited = true // the stop is held off while the seed starts
		}
	}
	if ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ); err != nil || len(ready) != 1 || !waited {
		t.Fatalf("SeedShared = %q, %v; the stop waited for the start: %v", ready, err, waited)
	}
	<-stopped
	r2 := sdRig(t, "claude", sdSeedReady, 1)
	c2 := sdClaims(t, r2)
	if err := r2.e.Stop(r2.d.Run, "test"); err != nil {
		t.Fatal(err)
	}
	if ready, err := r2.e.SeedShared(r2.d.Run, c2, 1, r2.d.Coordinator, r2.d.Environ); err != nil || len(ready) != 0 || r2.p.starts != 0 || len(sdSeeds(t, r2)) != 0 {
		t.Errorf("a stopped run was seeded: %q, %v, %d starts", ready, err, r2.p.starts)
	}
}

// On a journal whose lock waits, SeedShared's whole call ends within half
// the hand-out window when another process holds the run's lock from the
// seed's start on: it does not wait the journal's own two minutes for the
// lock, and the seed stays reserved.
func TestSeedSharedKeepsItsDeadlineUnderAHeldFileLock(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}
	state, bin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	def := spDef(t, "seed-file", "claude")
	p := &drProc{stream: sdSeedReady}
	e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{Defs: []*wf.Def{def}, RunID: "r1", StateRoot: state, HeadlessProcess: p, Harness: "codex",
		HandOutWindow: 4 * time.Second, RunDir: func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) }}).(*wf.Engine)
	run, err := e.Run(def, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	co, env := wf.Coordinator{Harness: "codex", Session: "s1"}, []string{"PATH=" + bin}
	ins, err := e.HandOutAs(run, wf.NextAuto, co)
	if err != nil || len(ins) != 1 || ins[0].Claim == "" {
		t.Fatalf("hand-out: %+v, %v", ins, err)
	}
	// Another holder takes the lock once the seed is started and keeps it.
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.onStart = func(int) {
		go func() {
			unlock, err := wf.FileJournal(state).Lock(run)
			if err != nil {
				t.Error(err)
				close(held)
				return
			}
			close(held)
			<-release
			unlock()
		}()
	}
	p.state = func() wf.HeadlessState {
		select {
		case <-held:
			return wf.HeadlessExited
		default:
			return wf.HeadlessRunning
		}
	}
	defer once.Do(func() { close(release) })
	from := time.Now()
	ready, err := e.SeedShared(run, []string{ins[0].Claim}, 1, co, env)
	if took := time.Since(from); !errors.Is(err, wf.ErrRunLocked) || len(ready) != 0 || p.starts != 1 || took > 4*time.Second {
		t.Fatalf("SeedShared = %q, %v after %s and %d starts, want the lock's error within half the hand-out window", ready, err, took, p.starts)
	}
	once.Do(func() { close(release) })
	if again, err := e.SeedShared(run, []string{ins[0].Claim}, 1, co, env); err != nil || len(again) != 0 || p.starts != 1 {
		t.Errorf("the reserved seed was started again: %q, %v, %d starts", again, err, p.starts)
	}
}

// A seed already started is stopped when the cycle that started it fails
// afterwards (a later reservation, the cycle's own end): none is left
// running unrecorded. Its reservation stands, so it is not started again.
func TestAStartedSeedIsStoppedWhenItsCycleFails(t *testing.T) {
	r := sdRig(t, "claude", sdSeedReady, 1)
	claims := sdClaims(t, r)
	boom := errors.New("boom")
	*wf.SeedAfterStart = func() error { return boom }
	ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
	*wf.SeedAfterStart = nil
	if !errors.Is(err, boom) || len(ready) != 0 || r.p.starts != 1 || r.p.stops != 1 {
		t.Fatalf("SeedShared = %q, %v; %d starts, %d stops, want the one started seed stopped", ready, err, r.p.starts, r.p.stops)
	}
	if again, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ); err != nil || len(again) != 0 || r.p.starts != 1 {
		t.Errorf("the seed was started again: %q, %v, %d starts", again, err, r.p.starts)
	}
}

// With no time left to start a seed, none is reserved or started.
func TestNoSeedIsStartedAfterTheCutoff(t *testing.T) {
	r := sdRig(t, "claude", sdSeedReady, 1)
	claims := sdClaims(t, r)
	was := *wf.SeedWait
	*wf.SeedWait = time.Nanosecond
	ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
	*wf.SeedWait = was
	if err != nil || len(ready) != 0 || r.p.starts != 0 || len(sdSeeds(t, r)) != 0 {
		t.Errorf("SeedShared = %q, %v; %d starts, %d records, want nothing", ready, err, r.p.starts, len(sdSeeds(t, r)))
	}
}

// Each way of giving a child its prompt at its start can be turned off by
// itself, and a child falls to the next one its harness has: a copy of a
// seed, the shared part in a file apart, the whole prompt on stdin, and
// last the brief that tells it to fetch its prompt.
func TestEachDeliveryCanBeTurnedOffByItself(t *testing.T) {
	const seed, file, stdin, fetch = "seed", "file", "stdin", "fetch"
	for name, c := range map[string]struct {
		family                   string
		forkMin                  int
		noSystemFile, noUserTurn bool
		want                     string
	}{
		"all on":                    {"claude", 1, false, false, seed},
		"only the seed":             {"claude", 1, true, true, seed},
		"no seed":                   {"claude", 0, false, false, file},
		"only the file":             {"claude", 0, false, true, file},
		"no seed, no file":          {"claude", 0, true, false, stdin},
		"all off":                   {"claude", 0, true, true, fetch},
		"codex with seed":           {"codex", 1, false, false, seed},
		"a harness with stdin only": {"codex", 0, false, false, stdin},
		"and with that off":         {"codex", 0, false, true, fetch},
	} {
		stream := sdSeedReady
		if c.family == "codex" {
			stream = sdCodexSeedReady
		}
		r := sdRig(t, c.family, stream, c.forkMin)
		if c.family == "codex" {
			r.d.Coordinator.Harness = "claude"
		}
		r.d.NoSystemFile, r.d.NoUserTurn = c.noSystemFile, c.noUserTurn
		r.step(wf.DriveGoing)
		started := journalOf(t, r, wf.JournalHeadlessStarted)
		last, in := started[len(started)-1], r.p.stdin
		got := fetch
		switch whole := strings.Contains(in, "Your lane is"); {
		case slices.Contains(r.p.argv, "--resume") || slices.Contains(r.p.argv, "fork"):
			got = seed
		case argAfter(r.p.argv, "--append-system-prompt-file") != "":
			got = file
		case whole:
			got = stdin
		}
		if got != c.want || last.SingleShot != (c.want != fetch) || (last.Shared != "") != (c.want == seed || c.want == file) {
			t.Errorf("%s: the child got its prompt by %s, want %s (launch record %+v):\n%q\n%s", name, got, c.want, last, r.p.argv, in)
		}
		if c.want == stdin && !strings.Contains(in, "# Role") {
			t.Errorf("%s: the shared part is not in the child's prompt:\n%s", name, in)
		}
	}
}

// The shared part is rendered to files only where a file or a seed may
// carry it, and a part whose files cannot be written stays in the prompt.
func TestASharedPartThatCannotBeWrittenStaysInThePrompt(t *testing.T) {
	for name, c := range map[string]struct{ noSystemFile, blocked, noUserTurn bool }{
		"the file is off":                {noSystemFile: true},
		"its directory cannot be made":   {blocked: true},
		"and with stdin off, it fetches": {blocked: true, noUserTurn: true},
	} {
		r := sdRig(t, "claude", sdSeedReady, 0)
		r.d.NoSystemFile, r.d.NoUserTurn = c.noSystemFile, c.noUserTurn
		dir := filepath.Join(r.runDir, "prompt", "shared")
		if c.blocked {
			if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out := r.step(wf.DriveGoing)
		whole := strings.Contains(r.p.stdin, "Your lane is") && strings.Contains(r.p.stdin, "# Role")
		if r.p.starts != 1 || argAfter(r.p.argv, "--append-system-prompt-file") != "" || whole == c.noUserTurn {
			t.Errorf("%s: %d starts, launch %q:\n%s\n%s", name, r.p.starts, r.p.argv, out, r.p.stdin)
		}
		if _, err := os.Stat(dir); c.noSystemFile && err == nil {
			t.Errorf("%s: the shared part was written to %s", name, dir)
		}
	}
}

type sdMultiDrainProc struct {
	mu                            sync.Mutex
	wg                            sync.WaitGroup
	starts                        int
	sessions                      []string
	outs                          map[int]string
	states                        map[int]wf.HeadlessState
	stopsByPid                    map[int]int
	drainingPollsBeforeAllStopped int
	timedOutStops                 int
	stopClosed                    bool
	allStopped                    chan struct{}
	drainPolls2                   int
	postDrainOnce                 sync.Once
	postDrainHook                 func()
	readyStream                   string
	partialStream                 string
}

func (p *sdMultiDrainProc) Start(argv, _ []string, _, _, stdout, _, _ string) (int, uint64, error) {
	p.mu.Lock()
	p.starts++
	pid := 5000 + p.starts
	session := argAfter(argv, "--session-id")
	p.sessions = append(p.sessions, session)
	p.outs[pid] = stdout
	first := p.starts == 1
	if first {
		p.states[pid] = wf.HeadlessExited
	} else {
		p.states[pid] = wf.HeadlessRunning
	}
	readyStream := p.readyStream
	p.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(stdout), 0o755); err != nil {
		return 0, 0, err
	}
	if first {
		if err := os.WriteFile(stdout, []byte(readyStream), 0o600); err != nil {
			return 0, 0, err
		}
	}
	return pid, uint64(pid), nil
}

func (p *sdMultiDrainProc) State(h wf.HeadlessStartedData) wf.HeadlessState {
	p.mu.Lock()
	st := p.states[h.Pid]
	stopClosed := p.stopClosed
	if st == wf.HeadlessDraining && !stopClosed {
		p.drainingPollsBeforeAllStopped++
	}
	var writeExit2 bool
	var out2, partial string
	if h.Pid == 5002 && stopClosed && st == wf.HeadlessDraining {
		p.drainPolls2++
		if p.drainPolls2 >= 2 {
			writeExit2 = true
			out2 = p.outs[h.Pid]
			partial = p.partialStream
			p.states[5002] = wf.HeadlessExited
			st = wf.HeadlessExited
		}
	}
	hook := p.postDrainHook
	runPostDrain := h.Pid == 5004 && stopClosed
	p.mu.Unlock()

	if writeExit2 {
		_ = os.WriteFile(out2, []byte(partial), 0o600)
	}
	if runPostDrain && hook != nil {
		p.postDrainOnce.Do(hook)
	}
	return st
}

func (p *sdMultiDrainProc) Stop(h wf.HeadlessStartedData) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopsByPid[h.Pid]++
	if p.states[h.Pid] != wf.HeadlessExited {
		p.states[h.Pid] = wf.HeadlessDraining
	}
	if h.Pid >= 5002 && p.stopsByPid[h.Pid] == 1 {
		p.timedOutStops++
		if p.timedOutStops == 3 && !p.stopClosed {
			p.stopClosed = true
			close(p.allStopped)
		}
	}
	return nil
}

func (p *sdMultiDrainProc) Sandboxed() string { return "" }

func TestSeedSharedStopsAndDrainsTimedOutSiblingsInParallelWithinDeadline(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("single-shot children need a process-group listing")
	}

	t.Run("parallel_stop_clamped_drain_and_commit_lock_budget", func(t *testing.T) {
		type (
			sgNodeIn struct {
				Lane string
			}
			sgNodeOut struct {
				OK bool
			}
			childStep   struct{}
			childOK     struct{}
			childStop   struct{}
			graphStep   struct{}
			rootDone    struct{}
			rootPartial struct{}
		)

		assets := t.TempDir()
		mkChild := func(idx int) *wf.Def {
			tmplName := fmt.Sprintf("group-%d.tmpl.md", idx)
			tmplBody := fmt.Sprintf("{{#shared}}\n# Group %d Role\n\nShared instructions for group %d.\n\n{{@contract form=types}}\n{{/shared}}\nYour lane is {{lane}}.\n", idx, idx)
			if err := os.WriteFile(filepath.Join(assets, tmplName), []byte(tmplBody), 0o600); err != nil {
				t.Fatal(err)
			}
			cd := wf.New(fmt.Sprintf("seed-grp-%d", idx)).Labels(fmt.Sprintf("grp-%d", idx))
			a := wf.NewAgent[childStep, sgNodeOut](cd)
			okT := wf.NewTerminal[childOK](cd, wf.Success)
			stopT := wf.NewTerminal[childStop](cd, wf.Stopped)
			cd.OnFailure(wf.Blocked, stopT)
			cd.OnFailure(wf.Unavailable, stopT)
			a.Spec(
				wf.PromptTemplate("{assets}/"+tmplName, wf.Label("lane", wf.Bound("lane", "sec"))),
				wf.Retry[childStep](wf.Const(1), a.To(stopT, "exhausted")),
			)
			toOK := a.To(okT, "ok")
			a.Route(func(sgNodeOut, wf.Ctx) wf.Edge[childStep] { return toOK }, toOK)
			a.Dispatch(wf.ModelTier(wf.TierTop), wf.OnFamily(wf.FamilyNamed("claude")))
			wf.Yield(okT, func(wf.Ctx) sgNodeOut { return sgNodeOut{OK: true} })
			wf.Yield(stopT, func(wf.Ctx) sgNodeOut { return sgNodeOut{} })
			cd.Assets(assets)
			return wf.Typed[sgNodeIn, sgNodeOut](cd).Def()
		}

		def := wf.New("seed-parallel-drain").Labels("batch")
		g := wf.NewSpawnGraph[graphStep](def, func(wf.Ctx) (wf.GraphSpec, error) {
			var nodes []wf.NodeSpec
			for grp := range 4 {
				tName := fmt.Sprintf("g%d", grp)
				for copyIdx := range 2 {
					nodes = append(nodes, wf.NodeSpec{
						ID:       fmt.Sprintf("n-%d-%d", grp, copyIdx),
						Template: tName,
						Input:    sgNodeIn{Lane: fmt.Sprintf("g%d-%d", grp, copyIdx)},
					})
				}
			}
			return wf.GraphSpec{Nodes: nodes}, nil
		})
		for grp := range 4 {
			g.Template(fmt.Sprintf("g%d", grp), mkChild(grp))
		}
		g.Bounds(wf.GraphBounds{MaxNodes: 10, MaxDepth: 2, MaxExpandRounds: 1})
		done := wf.NewTerminal[rootDone](def, wf.Success)
		partial := wf.NewTerminal[rootPartial](def, wf.Partial)
		def.OnFailure(wf.Blocked, partial)
		def.OnFailure(wf.Unavailable, partial)
		g.Join(wf.AllSettled(), g.To(done, "done"), g.To(partial, "partial"))
		def.Assets(assets)

		state, bin, ws := t.TempDir(), t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		readyStream := sdSeedGuard +
			sdSeedInit +
			`{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"usage":{"input_tokens":50,"cache_creation_input_tokens":500,"output_tokens":10},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.10}}}` + "\n" +
			sdSeedInit +
			`{"type":"assistant","message":{"content":[{"type":"text","text":"READY"}]}}` + "\n" +
			`{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","num_turns":1,"usage":{"input_tokens":10,"cache_creation_input_tokens":40,"output_tokens":5},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.02}}}` + "\n"
		partialStream := `{"type":"result","subtype":"error_during_execution","is_error":true,"usage":{"input_tokens":30,"cache_creation_input_tokens":70,"output_tokens":15},"model_usage_since_last_result":{"claude-opus-4-6":{"costUSD":0.03}}}` + "\n"

		proc := &sdMultiDrainProc{
			outs:          map[int]string{},
			states:        map[int]wf.HeadlessState{},
			stopsByPid:    map[int]int{},
			allStopped:    make(chan struct{}),
			readyStream:   readyStream,
			partialStream: partialStream,
		}
		defer proc.wg.Wait()

		const handOutWindow = 3200 * time.Millisecond // wait = 1600ms, turnBy = 1200ms, drainLimit = 1400ms, by = 1600ms
		e := wf.NewEngine(wf.FileJournal(state), wf.NewAdapters(), wf.EngineOptions{
			Defs:            []*wf.Def{def},
			RunID:           "r-par-seed",
			StateRoot:       state,
			Workspace:       ws,
			Harness:         "codex",
			HandOutWindow:   handOutWindow,
			HeadlessProcess: proc,
			RunDir:          func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		}).(*wf.Engine)

		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		var lockContended bool
		proc.postDrainHook = func() {
			unlock, lerr := wf.FileJournal(state).Lock(run)
			if lerr != nil {
				t.Errorf("concurrent post-drain FileJournal.Lock: %v", lerr)
				return
			}
			lockContended = true
			proc.wg.Add(1)
			go func() {
				defer proc.wg.Done()
				time.Sleep(35 * time.Millisecond)
				unlock()
			}()
		}

		co := wf.Coordinator{Harness: "codex", Session: "s-batch", Program: true}
		ins, err := e.HandOutAs(run, 8, co)
		if err != nil || len(ins) != 8 {
			t.Fatalf("HandOutAs = %d instructions, err=%v; want 8", len(ins), err)
		}
		var claims []string
		for _, in := range ins {
			claims = append(claims, in.Claim)
		}

		from := time.Now()
		ready, err := e.SeedShared(run, claims, 2, co, []string{"PATH=" + bin})
		took := time.Since(from)
		proc.wg.Wait()

		if err != nil {
			t.Fatalf("SeedShared failed under post-drain FileJournal contention after %s: %v", took, err)
		}
		// Total runtime must stay well within HandOutWindow (not serial multi-seed drains).
		if took > handOutWindow {
			t.Fatalf("SeedShared took %s, overrunning HandOutWindow (%s)", took, handOutWindow)
		}
		if !lockContended {
			t.Fatalf("expected post-drain FileJournal lock contention hook to fire")
		}

		select {
		case <-proc.allStopped:
		default:
			t.Fatalf("expected all 3 timed-out sibling seeds to be stopped together")
		}

		proc.mu.Lock()
		sessions := slices.Clone(proc.sessions)
		drainingBeforeAllStopped := proc.drainingPollsBeforeAllStopped
		stops0 := proc.stopsByPid[5001]
		stops1, stops2, stops3 := proc.stopsByPid[5002], proc.stopsByPid[5003], proc.stopsByPid[5004]
		proc.mu.Unlock()

		if len(sessions) != 4 {
			t.Fatalf("started %d seeds, want 4", len(sessions))
		}
		if !slices.Equal(ready, []string{sessions[0]}) {
			t.Fatalf("SeedShared ready = %v, want [%s]", ready, sessions[0])
		}
		if stops0 != 0 || stops1 != 1 || stops2 != 1 || stops3 != 1 {
			t.Fatalf("Stop counts by launch = [%d, %d, %d, %d], want [0, 1, 1, 1]", stops0, stops1, stops2, stops3)
		}
		if drainingBeforeAllStopped != 0 {
			t.Fatalf("observed %d drain-phase State polls before all 3 sibling Stops were signalled, want 0", drainingBeforeAllStopped)
		}

		recs, err := wf.ReadJournal(state, run)
		if err != nil {
			t.Fatal(err)
		}
		var seedRecs []wf.HeadlessSeedData
		for _, rec := range recs {
			if rec.Kind != wf.JournalHeadlessSeeded {
				continue
			}
			var d wf.HeadlessSeedData
			if err := json.Unmarshal(rec.Data, &d); err != nil {
				t.Fatal(err)
			}
			seedRecs = append(seedRecs, d)
		}
		// 4 reservations + 4 completion records = 8 records; final 4 must all have Reserved: false.
		if len(seedRecs) != 8 {
			t.Fatalf("JournalHeadlessSeeded count = %d, want 8 (%+v)", len(seedRecs), seedRecs)
		}
		for i := 4; i < 8; i++ {
			if seedRecs[i].Reserved {
				t.Fatalf("final seed record %d stayed Reserved: %+v", i, seedRecs[i])
			}
		}
		if !seedRecs[4].OK || seedRecs[4].Usage == nil || seedRecs[4].Usage.TotalTokens != 615 || math.Abs(seedRecs[4].Usage.CostUSD-0.12) > 1e-9 {
			t.Fatalf("group 0 completion record = %+v (usage=%+v), want OK with 615 tokens and $0.12", seedRecs[4], seedRecs[4].Usage)
		}
		if seedRecs[5].OK || seedRecs[5].Detail != "the seed did not end its turn in time" || seedRecs[5].Usage == nil || seedRecs[5].Usage.TotalTokens != 115 || math.Abs(seedRecs[5].Usage.CostUSD-0.03) > 1e-9 {
			t.Fatalf("group 1 timed-out drained record = %+v (usage=%+v), want !OK timeout with 115 tokens and $0.03", seedRecs[5], seedRecs[5].Usage)
		}
		for _, idx := range []int{6, 7} {
			if seedRecs[idx].OK || seedRecs[idx].Detail != "the seed did not end its turn in time" || seedRecs[idx].Usage != nil {
				t.Fatalf("non-exited timed-out record %d = %+v, want !OK timeout with nil Usage", idx, seedRecs[idx])
			}
		}

		rep, err := e.Usage(run)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Total.UnitCount != 2 || rep.Total.TotalTokens != 730 || math.Abs(rep.Total.CostUSD-0.15) > 1e-9 {
			t.Fatalf("Usage total = %+v, want 2 exited seeds totalling 730 tokens and $0.15", rep.Total)
		}

		res0, err := e.SpawnWith(run, claims[0], co, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true, Seeds: ready})
		if err != nil || res0.Seed != sessions[0] {
			t.Fatalf("group 0 child SpawnWith = (%+v, %v), want Seed=%q", res0, err, sessions[0])
		}
		res1, err := e.SpawnWith(run, claims[2], co, []string{"PATH=" + bin}, wf.SpawnOptions{SingleShot: true, Seeds: ready})
		if err != nil || res1.Seed != "" {
			t.Fatalf("timed-out group 1 child SpawnWith = (%+v, %v), want fallback Seed=\"\"", res1, err)
		}
	})

	t.Run("draining_seed_before_turn_deadline_stops_group_and_succeeds", func(t *testing.T) {
		r := sdRig(t, "claude", sdSeedReady, 1)
		var mu sync.Mutex
		exited := false
		r.p.state = func() wf.HeadlessState {
			mu.Lock()
			defer mu.Unlock()
			if exited {
				return wf.HeadlessExited
			}
			return wf.HeadlessDraining
		}
		claims := sdClaims(t, r)
		// Wrap r.p via Stop observation: sdRig uses drProc whose Stop increments r.p.stops.
		// Poll transitions HeadlessDraining -> Stop -> HeadlessExited on the next State check.
		origState := r.p.state
		pollsBeforeStop := 0
		r.p.state = func() wf.HeadlessState {
			if r.p.stops > 0 {
				mu.Lock()
				exited = true
				mu.Unlock()
			} else {
				mu.Lock()
				pollsBeforeStop++
				mu.Unlock()
			}
			return origState()
		}
		ready, err := r.e.SeedShared(r.d.Run, claims, 1, r.d.Coordinator, r.d.Environ)
		if err != nil || len(ready) != 1 || r.p.stops != 1 {
			t.Fatalf("SeedShared on HeadlessDraining = %v, %v (stops=%d), want 1 ready seed after 1 group stop", ready, err, r.p.stops)
		}
		if pollsBeforeStop != 1 {
			t.Fatalf("HeadlessDraining seed polled %d times before Stop, want 1 (immediate stop)", pollsBeforeStop)
		}
	})
}
