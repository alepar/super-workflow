package wftest_test

import (
	"os"
	"path/filepath"
	"testing"

	hn "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// liveProc is a HeadlessProcess whose children start and stay alive: the
// crash scenarios exercise the records, not process liveness.
type liveProc struct{ starts *int }

func (p liveProc) Start(_, _ []string, _, _, _, _, _ string) (int, uint64, error) {
	*p.starts++
	return 4000 + *p.starts, 1, nil
}
func (liveProc) State(wf.HeadlessStartedData) wf.HeadlessState { return wf.HeadlessRunning }
func (liveProc) Stop(wf.HeadlessStartedData) error             { return nil }
func (liveProc) Sandboxed() string                             { return "" }

// crHeadlessDef is crSimpleDef's agent on the claude harness, for a codex
// coordinator.
func crHeadlessDef() *wf.Def {
	d := wf.New("cr-headless").Version(1)
	a := wf.NewAgent[crA, crOut](d)
	done := wf.NewTerminal[crDone](d, wf.Success)
	next := a.To(done, "done")
	a.Spec(wf.PromptText("do it"), wf.Retry[crA](wf.Const(2), next))
	a.Route(func(crOut, wf.Ctx) wf.Edge[crA] { return next }, next)
	a.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")), wf.ModelTier(wf.TierLight))
	return d
}

func headlessRun(t *testing.T, crash bool) *drv {
	starts := 0
	state := t.TempDir()
	return newDrv(t, crash, crHeadlessDef(), nil, func(o *wf.EngineOptions) {
		o.StateRoot = state
		o.HeadlessProcess = liveProc{&starts}
		o.HeadlessCheck = func(child, coord string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true, Version: child + " 1.0"}
		}
	})
}

var crCodex = wf.Coordinator{Harness: "codex", Session: "s1"}

// finishHeadless spawns the unit's claude child and finishes it as that
// child (a claude caller under the codex coordinator's session).
func (h *drv) finishHeadless(units []wf.Instruction, spawnAt bool) {
	h.t.Helper()
	e := func() *wf.Engine { return h.e.(*wf.Engine) }
	for _, in := range units {
		claim := claimOf(h.t, in)
		spawn := func() {
			_, err := e().Spawn(h.id, claim, crCodex, nil)
			h.must(err)
		}
		if spawnAt {
			h.at(wf.JournalHeadlessStarted, func() { _, _ = e().Spawn(h.id, claim, crCodex, nil) })
			if h.crash {
				// The crash came after the record: the restarted engine
				// sees the child started and running.
				if _, err := e().Spawn(h.id, claim, crCodex, nil); err == nil {
					h.t.Fatal("a second spawn of a running child was not refused")
				}
			}
		} else {
			spawn()
		}
		_, err := e().PromptFetchAs(h.id, in.Name, claim, hn.Caller{Harness: "claude", Session: "s1", Agent: "kid-" + in.Name, Is: hn.IsChild, FromEnv: true})
		h.must(err)
		_, err = e().Done(h.id, in.Name, wf.Submission{Output: []byte(`{"OK":true}`)})
		h.must(err)
	}
}

// A crash right after a segment's preflight record: the restarted engine
// keeps the check and hands the unit out on the claude harness, and the run
// finishes as uncrashed.
func init() {
	crashPoints[wf.JournalHarnessChecked] = scenario(wf.JournalHarnessChecked, headlessRun, func(h *drv) {
		var wave []wf.Instruction
		h.at(wf.JournalHarnessChecked, func() { wave, _ = h.e.(*wf.Engine).HandOutAs(h.id, 1, crCodex) })
		if h.crash {
			var err error
			wave, err = h.e.(*wf.Engine).HandOutAs(h.id, 1, crCodex)
			h.must(err)
			if len(agentUnits(wave)) == 0 {
				// The cut call had handed it out: the same session's next
				// offers it again.
				wave, err = h.e.(*wf.Engine).HandOutAs(h.id, 1, crCodex)
				h.must(err)
			}
		}
		h.finishHeadless(agentUnits(wave), false)
	})
}

// A crash right after the spawn verb's record: the child runs, a second
// spawn of it is refused, and it finishes the run as uncrashed.
func init() {
	crashPoints[wf.JournalHeadlessStarted] = scenario(wf.JournalHeadlessStarted, headlessRun, func(h *drv) {
		wave, err := h.e.(*wf.Engine).HandOutAs(h.id, 1, crCodex)
		h.must(err)
		h.finishHeadless(agentUnits(wave), true)
	})
}

// A crash between a segment's coordinator record and its preflight: the
// next call of the segment runs the preflight it missed.
func TestMissedPreflightRunsOnTheNextCall(t *testing.T) {
	h := headlessRun(t, true)
	h.atBefore(wf.JournalHarnessChecked, func() { _, _ = h.e.(*wf.Engine).HandOutAs(h.id, 1, crCodex) })
	if _, err := h.e.(*wf.Engine).HandOutAs(h.id, 1, crCodex); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range h.records() {
		if r.Kind == wf.JournalHarnessChecked {
			n++
		}
	}
	if n != 1 {
		t.Errorf("harness_checked records: %d, want 1", n)
	}
}

// seedProc is a HeadlessProcess whose seed sessions end their turn at once
// and whose children stay alive.
type seedProc struct{ starts *int }

func (p seedProc) Start(_, _ []string, _, _, stdout, _, _ string) (int, uint64, error) {
	*p.starts++
	return 4000 + *p.starts, 1, os.WriteFile(stdout, []byte(`{"type":"system","subtype":"hook_response","hook_event":"SessionStart","stderr":"wf-seed-guard","exit_code":0}`+"\n"+`{"type":"system","subtype":"init","permissionMode":"dontAsk","session_id":"scout-s"}`+"\n"+`{"type":"result","subtype":"success","is_error":false,"num_turns":1}`+"\n"), 0o600)
}
func (seedProc) State(wf.HeadlessStartedData) wf.HeadlessState { return wf.HeadlessExited }
func (seedProc) Stop(wf.HeadlessStartedData) error             { return nil }
func (seedProc) Sandboxed() string                             { return "" }

// seedRun is headlessRun for a cross-model ForkFrom step that seeds a bridge session.
func seedRun(t *testing.T, crash bool) *drv {
	starts := 0
	state, assets := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "a.tmpl.md"), []byte("{{#if FORKED}}Delta.{{else}}Full.{{/if}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	type crScout struct{}
	d := wf.New("cr-seed").Version(1)
	scout := wf.NewAgent[crScout, crOut](d)
	a := wf.NewAgent[crA, crOut](d)
	done := wf.NewTerminal[crDone](d, wf.Success)
	toA := scout.To(a, "explored")
	scout.Spec(wf.PromptText("Explore."), wf.Retry[crScout](wf.Const(2), toA))
	scout.Route(func(crOut, wf.Ctx) wf.Edge[crScout] { return toA }, toA)
	scout.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")), wf.ModelTier(wf.TierTop))
	next := a.To(done, "done")
	a.Spec(wf.PromptTemplate("{assets}/a.tmpl.md", wf.Forked()), wf.Retry[crA](wf.Const(2), next))
	a.Route(func(crOut, wf.Ctx) wf.Edge[crA] { return next }, next)
	a.Dispatch(wf.OnFamily(wf.FamilyNamed("claude")), wf.ModelTier(wf.TierLight), wf.ForkFrom(scout))
	d.Assets(assets)
	return newDrv(t, crash, d, nil, func(o *wf.EngineOptions) {
		o.StateRoot = state
		o.RunDir = func(run wf.RunID) string { return filepath.Join(state, "runs", string(run)) }
		o.HeadlessProcess = seedProc{&starts}
		o.HeadlessCheck = func(child, coord string, _ *wf.HeadlessConfig, _ string) wf.HarnessCheckedData {
			return wf.HarnessCheckedData{Available: true, Version: child + " 1.0"}
		}
	})
}

// A crash right after a seed session's reservation, before its process
// starts: the restarted engine keeps the reservation and starts no seed
// for it, and the run finishes as uncrashed.
func init() {
	crashPoints[wf.JournalHeadlessSeeded] = scenario(wf.JournalHeadlessSeeded, seedRun, func(h *drv) {
		e := func() *wf.Engine { return h.e.(*wf.Engine) }
		bin, claudeDir := h.t.TempDir(), h.t.TempDir()
		h.must(os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755))
		env := []string{"PATH=" + bin, "CLAUDE_CONFIG_DIR=" + claudeDir}
		// Complete scout first so its session is recorded for ForkFrom bridge seeding.
		scoutWave, err := e().HandOutAs(h.id, 1, crCodex)
		h.must(err)
		scoutUnit := agentUnits(scoutWave)[0]
		scoutSpawn, err := e().SpawnWith(h.id, claimOf(h.t, scoutUnit), crCodex, env, wf.SpawnOptions{SingleShot: true})
		h.must(err)
		projDir := filepath.Join(claudeDir, "projects", "-ws")
		h.must(os.MkdirAll(projDir, 0o755))
		h.must(os.WriteFile(filepath.Join(projDir, scoutSpawn.Session+".jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600))
		_, err = e().Done(h.id, scoutUnit.Name, wf.Submission{Output: []byte(`{"OK":true}`)})
		h.must(err)

		wave, err := e().HandOutAs(h.id, 1, crCodex)
		h.must(err)
		units := agentUnits(wave)
		var claims []string
		for _, in := range units {
			claims = append(claims, claimOf(h.t, in))
		}
		seeds := func() (n int) {
			for _, r := range h.records() {
				if r.Kind == wf.JournalHeadlessSeeded {
					n++
				}
			}
			return n
		}
		h.at(wf.JournalHeadlessSeeded, func() { _, _ = e().SeedShared(h.id, claims, 1, crCodex, env) })
		before := seeds()
		again, err := e().SeedShared(h.id, claims, 1, crCodex, env)
		h.must(err)
		if before == 0 || len(again) != 0 || seeds() != before {
			h.t.Errorf("%d seed records, then %d and %d more seeds ready: want the reservation kept", before, seeds(), len(again))
		}
		h.finishHeadless(units, false)
	})
}
