package wf

import (
	"context"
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

// drive restarts on one thing only: a headless child the engine started
// whose CLI's parsed final event says the turn ended normally. A failed
// turn, a stream with no end, and every offer that is not such a child's
// are left to a person.
func TestDriveChoice(t *testing.T) {
	resets := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		v           RecoveryView
		choice, why string
	}{
		"claude ended its turn":          {RecoveryView{Headless: "claude", Stream: "/s", Ended: "turn-ended"}, RecoveryRestart, ""},
		"codex ended its turn":           {RecoveryView{Headless: "codex", Stream: "/s", Ended: "turn-ended"}, RecoveryRestart, ""},
		"claude with no end in a stream": {RecoveryView{Headless: "claude", Stream: "/s", Result: "missing"}, "", "holds no end of the turn"},
		"claude with no stream at all":   {RecoveryView{Headless: "claude"}, "", "holds no end of the turn"},
		"claude reported an error":       {RecoveryView{Headless: "claude", Stream: "/s", Ended: "error"}, "", "may be a usage limit it did not name"},
		"codex reported a failed turn":   {RecoveryView{Headless: "codex", Stream: "/s", Ended: "error"}, "", "may be a usage limit it did not name"},
		"claude hit its limit":           {RecoveryView{Headless: "claude", Stream: "/s", Ended: "limit"}, "", "usage limit refused the turn"},
		"a limit with its reset":         {RecoveryView{Headless: "claude", Stream: "/s", Ended: "limit", LimitResets: resets}, "", "the limit resets at 2026-12-08T12:00:00Z"},
		"an end this engine cannot name": {RecoveryView{Headless: "claude", Stream: "/s", Ended: "novel"}, "", "does not know"},
		"a native child with transcript": {RecoveryView{Transcript: "/t", Result: "missing"}, "", "a judgment on the failure's cause"},
		"a native child with a stream":   {RecoveryView{Stream: "/s", Ended: "turn-ended"}, "", "a judgment on the failure's cause"},
		"a failure with no route":        {RecoveryView{GiveUp: "halts the unit"}, "", "a judgment on the failure's cause"},
		"a spent retry budget":           {RecoveryView{Restarts: 1}, "", "a judgment on the failure's cause"},
	} {
		choice, why := driveChoice(c.v)
		if choice != c.choice || !strings.Contains(why, c.why) || (c.why == "") != (why == "") {
			t.Errorf("%s: got %q, %q; want %q, a reason holding %q", name, choice, why, c.choice, c.why)
		}
	}
}

// Under HeadlessConfig.All no family resolves to the coordinator's own
// subagent, and "other" is relative to All.
func TestResolveFamilyUnderAll(t *testing.T) {
	all := &HeadlessConfig{All: "claude"}
	for _, c := range []struct {
		f      Family
		coord  string
		cfg    *HeadlessConfig
		target string
		ok     bool
	}{
		{"", "generic", all, "claude", true},
		{"", "claude", all, "claude", true},
		{FamilyNamed("claude"), "claude", all, "claude", true},
		{FamilyNamed("codex"), "codex", all, "codex", true},
		{FamilyOther, "generic", all, "codex", true},
		{FamilyOther, "codex", all, "codex", true},
		{FamilyOther, "generic", &HeadlessConfig{All: "claude", Other: map[string]string{"claude": "claude"}}, "", false},
		// Without All, as before.
		{"", "claude", nil, "", true},
		{FamilyNamed("claude"), "claude", nil, "", true},
		{FamilyNamed("codex"), "claude", nil, "codex", true},
		{FamilyOther, "claude", nil, "codex", true},
		{FamilyOther, "generic", nil, "", false},
	} {
		if target, ok := resolveFamily(c.f, c.coord, c.cfg); target != c.target || ok != c.ok {
			t.Errorf("resolveFamily(%q, %q, %+v) = %q, %v; want %q, %v", c.f, c.coord, c.cfg, target, ok, c.target, c.ok)
		}
	}
}

type mockWarmProc struct {
	state HeadlessState
}

func (m *mockWarmProc) Start([]string, []string, string, string, string, string, string) (int, uint64, error) {
	return 100, 1, nil
}
func (m *mockWarmProc) State(HeadlessStartedData) HeadlessState { return m.state }
func (m *mockWarmProc) Stop(HeadlessStartedData) error          { return nil }
func (m *mockWarmProc) Sandboxed() string                       { return "" }

// drive holds sibling launches behind the first cold child of a shared
// cacheable prefix or direct fork until its first response event or process
// exit, bounded by Stagger.
func TestDriveStaggersTheFirstChildOfASharedPart(t *testing.T) {
	writeStream := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "child.stdout")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("release on first response event mid-hold after init-only polls", func(t *testing.T) {
		stream := writeStream(t, `{"type":"system","subtype":"init","session_id":"s1"}`+"\n")
		proc := &mockWarmProc{state: HeadlessRunning}
		var slept []time.Duration
		d := &RunDriver{
			Stagger: 5 * time.Second,
			Sleep: func(w time.Duration) {
				slept = append(slept, w)
				if len(slept) == 3 {
					// Poll 3: child emits a thinking-only assistant response event.
					_ = os.WriteFile(stream, []byte(
						`{"type":"system","subtype":"init","session_id":"s1"}`+"\n"+
							`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"working"}]}}`+"\n",
					), 0o600)
				}
			},
		}
		res := SpawnResult{
			Harness: "claude",
			Model:   "sonnet",
			Effort:  "high",
			Stream:  stream,
			Status:  "/tmp/s1.status",
			Shared:  "sha256:part-a",
		}
		d.warmUp(proc, res, true)
		var total time.Duration
		for _, w := range slept {
			total += w
		}
		if len(slept) != 3 || total != 150*time.Millisecond {
			t.Fatalf("slept %v (total %v), want 3 polls totaling 150ms", slept, total)
		}
		// Subsequent sibling with the same warmKey releases immediately (0 sleeps).
		d.warmUp(proc, res, true)
		if len(slept) != 3 {
			t.Fatalf("warmed sibling slept again: %v", slept)
		}
	})

	t.Run("immediate release on HeadlessExited and HeadlessDraining", func(t *testing.T) {
		for _, st := range []HeadlessState{HeadlessExited, HeadlessDraining} {
			var slept []time.Duration
			d := &RunDriver{
				Stagger: 5 * time.Second,
				Sleep:   func(w time.Duration) { slept = append(slept, w) },
			}
			proc := &mockWarmProc{state: st}
			res := SpawnResult{
				Harness: "claude",
				Model:   "sonnet",
				Stream:  writeStream(t, ""),
				Status:  "/tmp/exited.status",
				Shared:  "sha256:fast-exit",
			}
			d.warmUp(proc, res, true)
			if len(slept) != 0 {
				t.Errorf("state %v: slept %v, want 0 sleeps", st, slept)
			}
			// Marked ready so later siblings do not cascade-hold either.
			proc.state = HeadlessRunning
			d.warmUp(proc, res, true)
			if len(slept) != 0 {
				t.Errorf("state %v sibling: slept %v, want 0 sleeps", st, slept)
			}
		}
	})

	t.Run("silent stream caps at Stagger and marks group warm; TTL expiry re-arms", func(t *testing.T) {
		var slept []time.Duration
		d := &RunDriver{
			Stagger: 120 * time.Millisecond,
			Sleep:   func(w time.Duration) { slept = append(slept, w) },
		}
		proc := &mockWarmProc{state: HeadlessRunning}
		res := SpawnResult{
			Harness: "codex",
			Model:   "gpt-5.4",
			Stream:  writeStream(t, `{"type":"thread.started","thread_id":"t1"}`+"\n"+`{"type":"turn.started"}`+"\n"),
			Status:  "/tmp/t1.status",
			Shared:  "sha256:cap",
		}
		d.warmUp(proc, res, true)
		if !slices.Equal(slept, []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 20 * time.Millisecond}) {
			t.Fatalf("slept %v, want [50ms 50ms 20ms]", slept)
		}
		// Next sibling does not sleep again.
		d.warmUp(proc, res, true)
		if len(slept) != 3 {
			t.Fatalf("sibling after cap slept again: %v", slept)
		}
		// After driveSharedWarm expires, hold re-arms once.
		key, ok := warmKeyOf(res)
		if !ok {
			t.Fatal("warmKeyOf returned false")
		}
		entry := d.warm[key]
		entry.at = time.Now().Add(-2 * driveSharedWarm)
		d.warm[key] = entry
		slept = nil
		d.warmUp(proc, res, true)
		if len(slept) != 3 {
			t.Fatalf("expired warm entry did not re-arm hold: %v", slept)
		}
	})

	t.Run("Seed skips hold; direct ForkOf, SharedPrefix, and distinct Model/Effort/Writable isolate keys", func(t *testing.T) {
		var slept []time.Duration
		d := &RunDriver{
			Stagger: 50 * time.Millisecond,
			Sleep:   func(w time.Duration) { slept = append(slept, w) },
		}
		proc := &mockWarmProc{state: HeadlessRunning}

		// Completed #shared seed and completed ForkFrom bridge both skip hold.
		d.warmUp(proc, SpawnResult{Harness: "claude", Seed: "seed-1", ForkOf: "seed-1", Shared: "sha256:s"}, true)
		d.warmUp(proc, SpawnResult{Harness: "claude", Seed: "bridge-1", ForkOf: "bridge-1"}, true)
		// Empty prefix / non-forked skips hold.
		d.warmUp(proc, SpawnResult{Harness: "claude"}, true)
		if len(slept) != 0 {
			t.Fatalf("seeded or non-shared launch slept: %v", slept)
		}

		// Direct ForkOf (no bridge) triggers hold.
		forkBase := SpawnResult{Harness: "claude", Model: "sonnet", Effort: "medium", ForkOf: "up-sess", Status: "/tmp/f.status"}
		d.warmUp(proc, forkBase, true)
		if len(slept) != 1 {
			t.Fatalf("direct ForkOf slept %d times, want 1", len(slept))
		}
		d.warmUp(proc, forkBase, true)
		if len(slept) != 1 {
			t.Fatalf("second direct ForkOf sibling slept again: %v", slept)
		}

		// Inline SharedPrefix (Shared == "") triggers hold.
		inlineBase := SpawnResult{Harness: "agy", Model: "gemini-4-neon-medium", SharedPrefix: "sha256:inline", Status: "/tmp/a.status"}
		d.warmUp(proc, inlineBase, true)
		if len(slept) != 2 {
			t.Fatalf("inline SharedPrefix slept %d times, want 2 total", len(slept))
		}

		// Distinct Model, Effort, Writable, or Harness on same SharedPrefix each get their own warmKey.
		for _, variant := range []SpawnResult{
			{Harness: "agy", Model: "gemini-4-carbon-high", SharedPrefix: "sha256:inline", Status: "/tmp/a2.status"},
			{Harness: "agy", Model: "gemini-4-neon-medium", Effort: "high", SharedPrefix: "sha256:inline", Status: "/tmp/a3.status"},
			{Harness: "agy", Model: "gemini-4-neon-medium", Writable: true, SharedPrefix: "sha256:inline", Status: "/tmp/a4.status"},
			{Harness: "codex", Model: "gemini-4-neon-medium", SharedPrefix: "sha256:inline", Status: "/tmp/a5.status"},
		} {
			before := len(slept)
			d.warmUp(proc, variant, true)
			if len(slept) != before+1 {
				t.Errorf("variant %+v shared warmKey with %+v", variant, inlineBase)
			}
		}
	})

	t.Run("singleton records unready entry and subsequent step reuses response", func(t *testing.T) {
		s1 := writeStream(t, `{"event":"init","init":{"model":"gemini-4-neon-medium"}}`+"\n")
		var slept []time.Duration
		d := &RunDriver{
			Stagger: 200 * time.Millisecond,
			Sleep:   func(w time.Duration) { slept = append(slept, w) },
		}
		proc := &mockWarmProc{state: HeadlessRunning}
		res1 := SpawnResult{Harness: "agy", Model: "gemini-4-neon-medium", SharedPrefix: "sha256:sing", Stream: s1, Status: "/tmp/s1.status"}

		// Step 1: singleton (!hasSibling) does not sleep and records ready=false.
		d.warmUp(proc, res1, false)
		key, _ := warmKeyOf(res1)
		if len(slept) != 0 || d.warm[key].ready {
			t.Fatalf("singleton slept=%v ready=%v, want 0 sleeps and ready=false", slept, d.warm[key].ready)
		}

		// Step 1's singleton emits a response before Step 2 arrives -> Step 2 releases with 0 sleeps.
		_ = os.WriteFile(s1, []byte(
			`{"event":"init","init":{"model":"gemini-4-neon-medium"}}`+"\n"+
				`{"event":"step_update","step_update":{"step_index":0,"state":"ACTIVE","step_type":"thinking"}}`+"\n",
		), 0o600)
		res2 := res1
		res2.Stream = writeStream(t, "")
		d.warmUp(proc, res2, true)
		if len(slept) != 0 || !d.warm[key].ready {
			t.Fatalf("step 2 after responded singleton: slept=%v ready=%v, want 0 sleeps and ready=true", slept, d.warm[key].ready)
		}

		// Also verify: if Step 1's singleton has NOT responded yet when Step 2 starts holding,
		// Step 1's singleton responding on poll 1 releases Step 2 early!
		sEarly := writeStream(t, "")
		d2 := &RunDriver{
			Stagger: 200 * time.Millisecond,
			Sleep: func(w time.Duration) {
				slept = append(slept, w)
				_ = os.WriteFile(sEarly, []byte(`{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"ok"}}`+"\n"), 0o600)
			},
		}
		first := SpawnResult{Harness: "agy", Model: "m", SharedPrefix: "sha256:p", Stream: sEarly, Status: "/tmp/e1.status"}
		d2.warmUp(proc, first, false)
		second := SpawnResult{Harness: "agy", Model: "m", SharedPrefix: "sha256:p", Stream: writeStream(t, ""), Status: "/tmp/e2.status"}
		d2.warmUp(proc, second, true)
		if len(slept) != 1 {
			t.Fatalf("prior singleton responding mid-poll should release after 1 poll, slept=%v", slept)
		}
	})

	t.Run("stagger zero and context cancellation", func(t *testing.T) {
		proc := &mockWarmProc{state: HeadlessRunning}
		var slept []time.Duration
		off := &RunDriver{Stagger: 0, Sleep: func(w time.Duration) { slept = append(slept, w) }}
		off.warmUp(proc, SpawnResult{Harness: "claude", Shared: "sha256:off", Status: "/tmp/o.status"}, true)
		if len(slept) != 0 {
			t.Fatalf("zero stagger slept: %v", slept)
		}

		// Cancellation via d.Ctx wakes a real-clock hold immediately and leaves ready=false.
		ctx, cancel := context.WithCancel(context.Background())
		dc := &RunDriver{Ctx: ctx, Stagger: 5 * time.Second}
		res := SpawnResult{Harness: "claude", Shared: "sha256:ctx", Stream: writeStream(t, ""), Status: "/tmp/c.status"}
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		dc.warmUp(proc, res, true)
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("cancelled hold took %v, want immediate wake", elapsed)
		}
		key, _ := warmKeyOf(res)
		if dc.warm[key].ready {
			t.Fatal("cancelled hold marked prefix ready")
		}
	})

	t.Run("hasWarmSibling matches only agent spawns with identical warmKey", func(t *testing.T) {
		res := SpawnResult{Harness: "claude", Model: "sonnet", Effort: "high", Writable: false, Shared: "sha256:part-1"}
		wantKey, _ := warmKeyOf(res)
		otherDigest := wantKey
		otherDigest.ID = "sha256:part-2"
		otherKind := wantKey
		otherKind.Kind, otherKind.ID = warmFork, "sha256:part-1"
		otherModel := wantKey
		otherModel.Model = "opus"

		keys := map[string]warmKey{
			"c-sub":    wantKey, // Spawn == "" (coordinator subagent, ignored)
			"c-diff-d": otherDigest,
			"c-diff-k": otherKind,
			"c-diff-m": otherModel,
			"c-match":  wantKey,
		}
		nonMatching := []Instruction{
			{Kind: InstructionWait},
			{Kind: InstructionAgent, Spawn: "", Claim: "c-sub"},
			{Kind: InstructionAgent, Spawn: "wf spawn", Claim: "c-none"}, // seeded or no #shared/ForkOf
			{Kind: InstructionAgent, Spawn: "wf spawn", Claim: "c-diff-d"},
			{Kind: InstructionAgent, Spawn: "wf spawn", Claim: "c-diff-k"},
			{Kind: InstructionAgent, Spawn: "wf spawn", Claim: "c-diff-m"},
		}
		if hasWarmSibling(nonMatching, keys, res) {
			t.Fatal("hasWarmSibling matched non-matching warmKeys")
		}
		if hasWarmSibling(nonMatching, keys, SpawnResult{Harness: "claude", Seed: "s1", ForkOf: "s1", Shared: "sha256:part-1"}) {
			t.Fatal("hasWarmSibling matched seeded SpawnResult")
		}
		matching := append(slices.Clone(nonMatching), Instruction{
			Kind:  InstructionAgent,
			Spawn: "wf spawn",
			Claim: "c-match",
		})
		if !hasWarmSibling(matching, keys, res) {
			t.Fatal("hasWarmSibling missed matching warmKey sibling")
		}
	})

	t.Run("awaitWarm drops prior unready child that exited without a response", func(t *testing.T) {
		s1 := writeStream(t, `{"type":"system","subtype":"init"}`+"\n")
		var slept []time.Duration
		d := &RunDriver{
			Stagger: 200 * time.Millisecond,
			Sleep:   func(w time.Duration) { slept = append(slept, w) },
		}
		proc := &mockWarmProc{state: HeadlessRunning}
		res1 := SpawnResult{Harness: "claude", Model: "sonnet", Shared: "sha256:crash", Stream: s1, Status: "/tmp/c1.status"}
		d.warmUp(proc, res1, false)
		key, _ := warmKeyOf(res1)

		// Prior child crashes without emitting any response event.
		proc.state = HeadlessExited
		if !d.awaitWarm(proc, key) {
			t.Fatal("awaitWarm reported cancelled on non-cancelled driver")
		}
		if _, exists := d.warm[key]; exists || len(slept) != 0 {
			t.Fatalf("dead unresponded warm entry remained=%v slept=%v, want deleted with 0 sleeps", exists, slept)
		}
	})
}

// childEnv is the one environment both the login check and the child get:
// it holds the handle, and a billing variable named in the coordinator's
// environment is gone from a subscription-only child with the handle set.
func TestChildEnvHoldsTheHandleTheCheckSees(t *testing.T) {
	hl := harness.HeadlessFor("claude")
	cfg := &HeadlessConfig{HandleEnv: "SEAT_NAME", SubscriptionOnly: true}
	env := childEnv([]string{"SEAT_NAME=mine", "ANTHROPIC_API_KEY=k", "KEEP=1"}, cfg, "claude", hl, "wf-1")
	if !slices.Equal(env, []string{"KEEP=1", "SEAT_NAME=wf-1"}) {
		t.Errorf("childEnv = %q", env)
	}
	if err := (&HeadlessConfig{HandleEnv: "ANTHROPIC_API_KEY"}).problem(); !errors.Is(err, ErrRejected) {
		t.Errorf("a billing variable as the handle variable: %v", err)
	}
}

func TestCoordinatorTiersUnderHeadlessAll(t *testing.T) {
	type stepIn struct{}
	type stepOut struct{}
	type doneOut struct{}
	type stopOut struct{}

	def := New("tiers-headless")
	done := NewTerminal[doneOut](def, Success)
	gaveUp := NewTerminal[stopOut](def, Stopped)
	def.OnFailure(Blocked, gaveUp)
	def.OnFailure(Unavailable, gaveUp)
	a := NewAgent[stepIn, stepOut](def)
	a.Spec(PromptText("a"), Retry[stepIn](Const(1), a.To(gaveUp, "gave up")))
	a.Dispatch(ModelTier(TierLight))
	b := NewAgent[stepIn, stepOut](def)
	b.Spec(PromptText("b"), Retry[stepIn](Const(1), b.To(gaveUp, "gave up")))
	b.Dispatch(ModelTier(TierStrong), OnFamily(FamilyOther))
	c := NewAgent[stepIn, stepOut](def)
	c.Spec(PromptText("c"), Retry[stepIn](Const(1), c.To(gaveUp, "gave up")))
	c.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
	ab := a.To(b, "ab")
	a.Route(func(stepOut, Ctx) Edge[stepIn] { return ab }, ab)
	bc := b.To(c, "bc")
	b.Route(func(stepOut, Ctx) Edge[stepIn] { return bc }, bc)
	cd := c.To(done, "cd")
	c.Route(func(stepOut, Ctx) Edge[stepIn] { return cd }, cd)

	all := &HeadlessConfig{All: "claude"}
	if got := coordinatorTiers(def, "generic", all); len(got) != 0 {
		t.Fatalf("coordinatorTiers under HeadlessConfig.All = %v, want empty", got)
	}
	if got := coordinatorTiers(def, "claude", all); len(got) != 0 {
		t.Fatalf("coordinatorTiers under HeadlessConfig.All (claude coord) = %v, want empty", got)
	}
	if got := coordinatorTiers(def, "generic", nil); !slices.Equal(got, []Tier{TierLight}) {
		t.Fatalf("coordinatorTiers for generic mixed = %v, want [light]", got)
	}
	if got := coordinatorTiers(def, "codex", nil); !slices.Equal(got, []Tier{TierLight, TierTop}) {
		t.Fatalf("coordinatorTiers for codex mixed = %v, want [light top]", got)
	}

	// HeadlessConfig.All with a generic coordinator: zero coordinator models,
	// child tables populated, and zero DegradedTiers records at start or after
	// binding a segment (even with child-qualified --model-map keys).
	t.Run("all headless with generic coordinator", func(t *testing.T) {
		j := MemJournal()
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:      []*Def{def},
			RunID:     "r-all",
			StateRoot: t.TempDir(),
			Harness:   "generic",
			ModelMap:  map[string]string{"claude.light": "sonnet"},
			Headless:  all,
		}).(*Engine)
		run, err := e.Run(def, nil, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if _, err := e.HandOutAs(run, 1, Coordinator{Harness: "generic", Session: "s1"}); err != nil {
			t.Fatalf("HandOutAs: %v", err)
		}
		unlock, err := j.Lock(run)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		recs, err := j.Records(run)
		unlock()
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		var started RunStartedData
		for _, r := range recs {
			if r.Kind == JournalRunStarted {
				if err := json.Unmarshal(r.Data, &started); err != nil {
					t.Fatal(err)
				}
			}
			if r.Kind == JournalDegraded {
				var dg DegradedData
				if err := json.Unmarshal(r.Data, &dg); err == nil && dg.Kind == DegradedTiers {
					t.Errorf("unexpected DegradedTiers under HeadlessConfig.All: %+v", dg)
				}
			}
		}
		if len(started.Models) != 0 {
			t.Errorf("started.Models = %v, want empty", started.Models)
		}
		if started.ChildModels["claude"].Models[string(TierLight)] != "sonnet" {
			t.Errorf("claude child light model = %q, want sonnet", started.ChildModels["claude"].Models[string(TierLight)])
		}
		if started.ChildModels["codex"].Models[string(TierStrong)] == "" || started.ChildModels["codex"].Models[string(TierTop)] == "" {
			t.Errorf("codex child models = %v, want strong and top", started.ChildModels["codex"].Models)
		}
	})

	// Mixed coordinator + headless run on generic: only coordinator-owned
	// TierLight is degraded; codex-owned TierTop is resolved in ChildModels
	// and not reported as degraded.
	t.Run("mixed generic coordinator and headless child", func(t *testing.T) {
		mixed := New("tiers-mixed")
		md := NewTerminal[doneOut](mixed, Success)
		mg := NewTerminal[stopOut](mixed, Stopped)
		mixed.OnFailure(Blocked, mg)
		mixed.OnFailure(Unavailable, mg)
		m1 := NewAgent[stepIn, stepOut](mixed)
		m1.Spec(PromptText("m1"), Retry[stepIn](Const(1), m1.To(mg, "gave up")))
		m1.Dispatch(ModelTier(TierLight))
		m2 := NewAgent[stepIn, stepOut](mixed)
		m2.Spec(PromptText("m2"), Retry[stepIn](Const(1), m2.To(mg, "gave up")))
		m2.Dispatch(ModelTier(TierTop), OnFamily(FamilyNamed("codex")))
		e12 := m1.To(m2, "next")
		m1.Route(func(stepOut, Ctx) Edge[stepIn] { return e12 }, e12)
		e2d := m2.To(md, "done")
		m2.Route(func(stepOut, Ctx) Edge[stepIn] { return e2d }, e2d)

		j := MemJournal()
		e := NewEngine(j, NewAdapters(), EngineOptions{
			Defs:      []*Def{mixed},
			RunID:     "r-mixed",
			StateRoot: t.TempDir(),
			Harness:   "generic",
		}).(*Engine)
		run, err := e.Run(mixed, nil, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		unlock, err := j.Lock(run)
		if err != nil {
			t.Fatalf("Lock: %v", err)
		}
		recs, err := j.Records(run)
		unlock()
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		var degraded []DegradedData
		for _, r := range recs {
			if r.Kind == JournalDegraded {
				var dg DegradedData
				if err := json.Unmarshal(r.Data, &dg); err == nil && dg.Kind == DegradedTiers {
					degraded = append(degraded, dg)
				}
			}
		}
		if len(degraded) != 1 {
			t.Fatalf("got %d DegradedTiers records (%+v), want 1", len(degraded), degraded)
		}
		if !strings.Contains(degraded[0].Cause, "light") || strings.Contains(degraded[0].Cause, "top") {
			t.Errorf("degraded cause = %q, want only coordinator-owned tier light", degraded[0].Cause)
		}
	})
}

func TestHeadlessArgvDropsEmptyOptionalPlaceholders(t *testing.T) {
	hl := harness.HeadlessFor("claude")
	base := harness.HeadlessSpawn{
		Workspace: "/ws",
		StateDir:  "/st",
		WF:        "/bin/wf",
	}

	cases := []struct {
		name  string
		tmpl  []string
		spawn harness.HeadlessSpawn
		want  []string
	}{
		{
			name:  "separate flags all optional empty",
			tmpl:  []string{"claude", "-p", "--append-system-prompt-file", "{system}", "--model", "{model}", "--effort", "{effort}", "--session-id", "{session}", "--add-dir", "{state}", "-"},
			spawn: base,
			want:  []string{"claude", "-p", "--add-dir", "/st", "-"},
		},
		{
			name:  "combined --flag={placeholder} all optional empty",
			tmpl:  []string{"claude", "-p", "--append-system-prompt-file={system}", "--model={model}", "-e={effort}", "--session-id={session}", "--ws={workspace}"},
			spawn: base,
			want:  []string{"claude", "-p", "--ws=/ws"},
		},
		{
			name: "non-empty optional placeholders kept in both forms",
			tmpl: []string{"claude", "-p", "--append-system-prompt-file", "{system}", "--model={model}", "--effort", "{effort}", "--session-id={session}"},
			spawn: harness.HeadlessSpawn{
				Workspace:  "/ws",
				StateDir:   "/st",
				WF:         "/bin/wf",
				SystemFile: "/tmp/sys.md",
				Model:      "opus",
				Effort:     "high",
				Session:    "sess-1",
			},
			want: []string{"claude", "-p", "--append-system-prompt-file", "/tmp/sys.md", "--model=opus", "--effort", "high", "--session-id=sess-1"},
		},
		{
			name:  "standalone empty optional not preceded by flag does not eat prior non-flag or earlier flag",
			tmpl:  []string{"tool", "-p", "--model", "{model}", "{effort}", "pos", "{session}", "-", "{system}"},
			spawn: base,
			want:  []string{"tool", "-p", "pos", "-"},
		},
		{
			name:  "partial empty optional drops only empty ones",
			tmpl:  []string{"claude", "-p", "--model", "{model}", "--effort", "{effort}", "--system={system}", "--session-id={session}"},
			spawn: harness.HeadlessSpawn{Workspace: "/ws", StateDir: "/st", WF: "/bin/wf", Model: "sonnet", Session: "u-9"},
			want:  []string{"claude", "-p", "--model", "sonnet", "--session-id=u-9"},
		},
		{
			name:  "required placeholders untouched even when empty",
			tmpl:  []string{"tool", "--ws", "{workspace}", "--state", "{state}", "--run", "{run}", "--unit", "{unit}", "--wf", "{wf}"},
			spawn: harness.HeadlessSpawn{},
			want:  []string{"tool", "--ws", "", "--state", "", "--run", "r1", "--unit", "u1", "--wf", ""},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &HeadlessConfig{Cmd: map[string][]string{"claude": tc.tmpl}}
			got, err := headlessArgv(cfg, "claude", hl, tc.spawn, "r1", "u1")
			if err != nil {
				t.Fatalf("headlessArgv: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}
