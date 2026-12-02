package wf

import (
	"strings"
	"testing"
	"time"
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
