package wf

import (
	"encoding/json"
	"errors"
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

// drive waits once after the first child of a shared prompt part, when more
// children follow, and not for a part it started a child of a moment ago,
// a child with no shared part, or a zero stagger.
func TestDriveStaggersTheFirstChildOfASharedPart(t *testing.T) {
	var slept []time.Duration
	d := &RunDriver{Stagger: 4 * time.Second, Sleep: func(w time.Duration) { slept = append(slept, w) }}
	d.stagger("sha256:a", true)  // first of a, siblings follow: wait
	d.stagger("sha256:a", true)  // a is under way
	d.stagger("", true)          // no shared part
	d.stagger("sha256:b", false) // first of b, nothing follows in this step
	d.stagger("sha256:b", true)  // b was started a moment ago
	if len(slept) != 1 || slept[0] != 4*time.Second {
		t.Errorf("slept %v, want one wait of 4s", slept)
	}
	d.warm["sha256:a"] = time.Now().Add(-2 * driveSharedWarm) // long ago: the cache is taken to be gone
	if d.stagger("sha256:a", true); len(slept) != 2 {
		t.Errorf("a part started long ago was not staggered again: %v", slept)
	}
	off := &RunDriver{Sleep: func(w time.Duration) { slept = append(slept, w) }}
	if off.stagger("sha256:c", true); len(slept) != 2 {
		t.Errorf("a zero stagger waited: %v", slept)
	}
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
