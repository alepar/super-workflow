package harness

import (
	"maps"
	"slices"
	"testing"
)

func envMap(kv map[string]string) Env { return func(k string) string { return kv[k] } }

// The built-in detection order and marker order are what the hard-coded
// switch had: Hermes, then pi, then agy, then opencode, then Codex, then
// Claude.
func TestRegistryKeepsBuiltinOrder(t *testing.T) {
	all := envMap(map[string]string{
		"HERMES_SESSION_ID": "h", "CODEX_THREAD_ID": "c", "CLAUDECODE": "1",
		"CLAUDE_CODE_ENTRYPOINT": "cli", "CLAUDE_CODE_SESSION_ID": "s",
	})
	if got := Detect(all); got != "hermes" {
		t.Fatalf("Detect(all) = %q, want hermes", got)
	}
	if got := Detect(envMap(map[string]string{"CODEX_THREAD_ID": "c", "CLAUDECODE": "1"})); got != "codex" {
		t.Fatalf("Detect(codex+claude) = %q, want codex", got)
	}
	if got := Detect(envMap(map[string]string{"CLAUDE_CODE_SESSION_ID": "s"})); got != "claude" {
		t.Fatalf("Detect(claude session only) = %q, want claude", got)
	}
	want := []string{"HERMES_SESSION_ID", "CODEX_THREAD_ID", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_SESSION_ID"}
	if got := Markers(all); !slices.Equal(got, want) {
		t.Fatalf("Markers(all) = %v, want %v", got, want)
	}
	if got, want := Names(), []string{"hermes", "pi", "agy", "opencode", "codex", "claude"}; !slices.Equal(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	withAgy := envMap(map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "a", "CODEX_THREAD_ID": "c", "CLAUDECODE": "1"})
	if got := Markers(withAgy); !slices.Equal(got, []string{"ANTIGRAVITY_CONVERSATION_ID", "CODEX_THREAD_ID", "CLAUDECODE"}) {
		t.Fatalf("Markers(agy+codex+claude) = %v", got)
	}
	if !otherAgent(all) || otherAgent(envMap(map[string]string{"HERMES_SESSION_ID": "h"})) {
		t.Fatal("otherAgent must ignore Hermes's own marker only")
	}
	if !Known("codex") || Known("generic") || Known("nope") {
		t.Fatal("Known must name registered adapters only")
	}
}

type fakeAdapter struct {
	Generic
	markers []string
}

func (f fakeAdapter) Markers() []string { return f.markers }

func (fakeAdapter) SameChild(owner, caller Caller) bool { return owner.Agent == caller.Agent }

// withFreshRegistry runs f against the built-in registry, not yet read, and
// restores the registry afterwards.
func withFreshRegistry(t *testing.T, f func()) {
	t.Helper()
	saved, read := slices.Clone(registry), registryRead.Load()
	t.Cleanup(func() { registry = saved; registryRead.Store(read) })
	registryRead.Store(false)
	f()
}

func TestRegisterAddsANewAdapterFirst(t *testing.T) {
	withFreshRegistry(t, func() {
		if err := Register(fakeAdapter{Generic{name: "fake"}, []string{"FAKE_SESSION"}}); err != nil {
			t.Fatal(err)
		}
		env := envMap(map[string]string{"FAKE_SESSION": "f", "CODEX_THREAD_ID": "c"})
		if got := Detect(env); got != "fake" {
			t.Fatalf("a registered adapter is detected first; Detect = %q", got)
		}
		if got := Markers(env); !slices.Equal(got, []string{"FAKE_SESSION", "CODEX_THREAD_ID"}) {
			t.Fatalf("Markers = %v", got)
		}
		if !Known("fake") || For("fake").Name() != "fake" {
			t.Fatal("For must return the registered adapter")
		}
	})
}

func TestRegisterRefusesAndKeepsTheRegistry(t *testing.T) {
	withFreshRegistry(t, func() {
		before := Names()
		registryRead.Store(false)
		for _, a := range []Adapter{
			fakeAdapter{Generic{name: "codex"}, []string{"OTHER"}},                             // a built-in's name
			fakeAdapter{Generic{name: "antigravity"}, []string{"ANTIGRAVITY_CONVERSATION_ID"}}, // agy's marker
			fakeAdapter{Generic{name: "agy"}, []string{"AGY_OTHER"}},                           // a built-in's name
			fakeAdapter{Generic{name: "generic"}, nil},                                         // reserved
			fakeAdapter{Generic{name: "scripted"}, nil},                                        // reserved
			fakeAdapter{Generic{name: "wrapper"}, []string{"CODEX_THREAD_ID"}},                 // a built-in's marker
			fakeAdapter{Generic{name: "codex-cli"}, []string{"ALIAS_A"}},                       // an alias of a built-in
			fakeAdapter{Generic{name: "Codex"}, []string{"ALIAS_B"}},                           // a case variant
			fakeAdapter{Generic{name: " fresh"}, []string{"ALIAS_C"}},                          // not trimmed
			fakeAdapter{Generic{name: "Generic"}, nil},                                         // a reserved name's variant
			fakeAdapter{Generic{name: "SCRIPTED"}, nil},                                        // a reserved name's variant
		} {
			if err := Register(a); err == nil {
				t.Errorf("Register(%q, %v) must be refused", a.Name(), a.(fakeAdapter).markers)
			}
		}
		if got := Names(); !slices.Equal(got, before) {
			t.Fatalf("a refused registration changed the registry: %v, was %v", got, before)
		}
		if Detect(envMap(map[string]string{"CODEX_THREAD_ID": "c"})) != "codex" {
			t.Fatal("codex detection must survive a refused registration")
		}
		if _, ok := For("codex").(ChildMatcher); !ok {
			t.Fatal("codex keeps its own same-child rule")
		}
		if err := Register(fakeAdapter{Generic{name: "late"}, []string{"LATE"}}); err == nil {
			t.Fatal("Register after the registry was read must be refused")
		}
		if Known("late") {
			t.Fatal("a late registration must not be added")
		}
	})
}

func TestSameChildRules(t *testing.T) {
	cases := []struct {
		harness       string
		owner, caller Caller
		want          bool
	}{
		{"hermes", Caller{Session: "s1"}, Caller{Session: "s1", Agent: "x"}, true},
		{"hermes", Caller{Session: "s1"}, Caller{Session: "s2"}, false},
		{"codex", Caller{Session: "s", Agent: "a"}, Caller{Session: "s", Agent: "a"}, true},
		{"codex", Caller{Session: "s", Agent: ""}, Caller{Session: "s", Agent: "b"}, false},
		{"claude", Caller{Session: "s"}, Caller{Session: "s", Agent: "b"}, true},
		{"claude", Caller{Session: "s", Agent: "a"}, Caller{Session: "s", Agent: "b"}, false},
		{"generic", Caller{Session: "s"}, Caller{Session: "t"}, false},
	}
	for _, c := range cases {
		c.owner.Harness, c.caller.Harness = c.harness, c.harness
		if got := SameChild(c.owner, c.caller); got != c.want {
			t.Errorf("%s SameChild(%+v, %+v) = %v, want %v", c.harness, c.owner, c.caller, got, c.want)
		}
	}
	same := Caller{Harness: "hermes", Session: "s", Root: "/r"}
	if SameChild(same, Caller{Harness: "codex", Session: "s", Root: "/r"}) {
		t.Error("SameChild must be false across harnesses")
	}
	if SameChild(same, Caller{Harness: "hermes", Session: "s", Root: "/other"}) {
		t.Error("SameChild must be false across roots")
	}
	if !SameChild(same, same) {
		t.Error("SameChild of the same caller")
	}
}

func TestCanonicalNames(t *testing.T) {
	for in, want := range map[string]string{
		"claude": "claude", " Claude-Code ": "claude", "claude_code": "claude", "ClaudeCode": "claude",
		"codex-cli": "codex", "CODEX_CLI": "codex", "Hermes": "hermes", "generic": "generic",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeHeadless is fakeAdapter with the Headless method set as adapters have
// always implemented it.
type fakeHeadless struct{ fakeAdapter }

func (fakeHeadless) HeadlessArgv(HeadlessSpawn) []string { return []string{"fake"} }
func (fakeHeadless) HeadlessSession(string) string       { return "" }
func (fakeHeadless) HeadlessIdentity() []string          { return []string{"FAKE_SESSION"} }
func (fakeHeadless) HeadlessHome() string                { return "FAKE_HOME" }
func (fakeHeadless) HeadlessLogin() ([]string, func([]byte, int) bool) {
	return []string{"fake", "login"}, func([]byte, int) bool { return true }
}

// An adapter a binary registers with the original Headless methods is
// still found by HeadlessFor, with or without a profile. Its profile adds
// the billing names a subscription-only run scrubs; with none it proves no
// subscription and reads no stream.
func TestRegisteredHeadlessAdapterKeepsItsLaunchAndTakesAProfile(t *testing.T) {
	withFreshRegistry(t, func() {
		savedProfiles := maps.Clone(headlessProfiles)
		t.Cleanup(func() { headlessProfiles = savedProfiles })
		if err := Register(fakeHeadless{fakeAdapter{Generic{name: "fake"}, []string{"FAKE_SESSION"}}}); err != nil {
			t.Fatal(err)
		}
		for name, why := range map[string]string{"claude": "a built-in's profile is never replaced", "pi": "pi has no headless launch", "Fake": "the name is not canonical"} {
			if err := RegisterHeadlessProfile(name, HeadlessProfile{}); err == nil {
				t.Errorf("RegisterHeadlessProfile(%q) must be refused: %s", name, why)
			}
		}
		if err := RegisterHeadlessProfile("fake", HeadlessProfile{Billing: []string{"FAKE_API_KEY"}}); err != nil {
			t.Fatal(err)
		}
		if err := RegisterHeadlessProfile("fake", HeadlessProfile{}); err == nil {
			t.Error("a second profile for the same adapter must be refused")
		}
		if HeadlessFor("fake") == nil {
			t.Fatal("the registered adapter lost its headless launch")
		}
		if got := HeadlessBilling(); !slices.Contains(got, "FAKE_API_KEY") || !slices.Contains(got, "ANTHROPIC_API_KEY") || !slices.Contains(got, "OPENAI_API_KEY") {
			t.Errorf("HeadlessBilling = %v", got)
		}
		p := HeadlessProfileFor("fake")
		if p.SubscriptionLogin != nil || p.ReadStream("/nonexistent") != (HeadlessReading{}) || p.ReadTailStream("/nonexistent") != (HeadlessReading{}) {
			t.Errorf("a profile that sets neither proves a login or reads a stream: %+v", p)
		}
		fallbackOnly := HeadlessProfile{
			Read: func(stdout string) HeadlessReading {
				return HeadlessReading{LastMessage: "full:" + stdout, Tokens: 7}
			},
		}
		if got := fallbackOnly.ReadTailStream("s"); got.LastMessage != "full:s" || got.Tokens != 7 {
			t.Errorf("ReadTailStream without ReadTail must fall back to Read: %+v", got)
		}
		split := HeadlessProfile{
			Read:     func(string) HeadlessReading { return HeadlessReading{LastMessage: "full", Tokens: 7} },
			ReadTail: func(string) HeadlessReading { return HeadlessReading{LastMessage: "tail"} },
		}
		if split.ReadStream("s").LastMessage != "full" || split.ReadTailStream("s").LastMessage != "tail" || split.ReadTailStream("s").Tokens != 0 {
			t.Errorf("split profile dispatch mismatch: full=%+v tail=%+v", split.ReadStream("s"), split.ReadTailStream("s"))
		}
		if err := RegisterHeadlessProfile("codex", HeadlessProfile{}); err == nil {
			t.Error("RegisterHeadlessProfile after the registry was read must be refused")
		}
	})
}
