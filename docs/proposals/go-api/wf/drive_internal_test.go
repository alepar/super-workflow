package wf

import (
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
