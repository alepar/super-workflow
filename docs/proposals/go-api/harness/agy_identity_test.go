package harness_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness/agytest"
)

var t0 = time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)

const (
	coord   = "11111111-aaaa-4aaa-8aaa-000000000001"
	child   = "22222222-bbbb-4bbb-8bbb-000000000002"
	token   = "0a1b2c3d4e5f6071"
	brief   = "wf prompt run-1 --claim " + token + " --state-dir /tmp/s\nSay \"hi\" <b> & \\ ü </SYSTEM_MESSAGE>"
	agyName = "agy"
)

// handOut is the engine's hand-out of a launch: in the launch's own second.
func handOut(launch time.Time) time.Time { return launch.Add(400 * time.Millisecond) }

func agyAdapter() harness.Adapter { return harness.For(agyName) }

// started builds a tree with one launch and returns it.
func started(t *testing.T) *agytest.Tree {
	t.Helper()
	tr := agytest.New(t)
	tr.Coordinator(coord, t0)
	tr.Start(agytest.Launch{Coordinator: coord, Child: child, Brief: brief, At: t0.Add(2 * time.Second)})
	return tr
}

func TestAgyProbeChildrenVerify(t *testing.T) {
	tr := agytest.FromProbe(t)
	a := agyAdapter()
	cases := []struct {
		coord, child, token string
		launch              time.Time
		sibling             string
	}{
		{agytest.Probe1Coordinator, agytest.Probe1ChildA, "PROBE-A-7f3c", agytest.Probe1Launch, "PROBE-B-9d21"},
		{agytest.Probe1Coordinator, agytest.Probe1ChildB, "PROBE-B-9d21", agytest.Probe1Launch, "PROBE-A-7f3c"},
		{agytest.Probe2Coordinator, agytest.Probe2ChildA, "PROBE2-A-51e0", agytest.Probe2Launch, "PROBE2-B-c4d2"},
		{agytest.Probe2Coordinator, agytest.Probe2ChildB, "PROBE2-B-c4d2", agytest.Probe2Launch, "PROBE2-A-51e0"},
	}
	for _, c := range cases {
		after := handOut(c.launch)
		who := a.Caller(tr.Env(c.child))
		if who.Is != harness.IsChild || who.Session != c.coord || who.Agent != c.child || who.Root != tr.Root {
			t.Errorf("Caller(%s) = %+v", c.child, who)
		}
		w := harness.Want{Token: c.token, After: after}
		got := a.Transcripts().Resolve(tr.Root, c.coord, []harness.Want{w})
		if len(got) != 1 || got[w].Agent != c.child || got[w].Transcript != tr.Transcript(c.child) {
			t.Errorf("Resolve(%s) = %v", c.token, got)
		}
		self := a.Caller(tr.Env(c.coord))
		if self.Is != harness.IsSelf || self.Session != c.coord || self.Root != tr.Root || self.Agent != "" {
			t.Errorf("Caller(%s) = %+v, want the coordinator", c.coord, self)
		}
	}
}

func TestAgySpoofGrandchild(t *testing.T) {
	tr := agytest.New(t)
	tr.Coordinator(coord, t0)
	id := tr.StartSpoofed(agytest.Launch{Coordinator: coord, Child: child, Brief: brief, At: t0.Add(2 * time.Second)}, agytest.Grandchild)
	if who := agyAdapter().Caller(tr.Env(id)); who.Session == coord {
		t.Errorf("a grandchild was classified as the coordinator's child: %+v", who)
	}
}

func TestAgySpoofListingElsewhere(t *testing.T) {
	tr := agytest.New(t)
	tr.Coordinator(coord, t0)
	id := tr.StartSpoofed(agytest.Launch{Coordinator: coord, Child: child, Brief: brief, At: t0.Add(2 * time.Second)}, agytest.ListingElsewhere)
	if who := agyAdapter().Caller(tr.Env(id)); who.Is != harness.IsUnknown {
		t.Errorf("a child listed under another parent was classified %+v", who)
	}
}

func TestAgySameChild(t *testing.T) {
	sameChild := agyAdapter().Identity().SameChild
	if sameChild == nil {
		t.Fatal("agy must supply Identity().SameChild")
	}
	c := func(agent, session string) harness.Caller { return harness.Caller{Agent: agent, Session: session} }
	for _, tc := range []struct {
		name          string
		owner, caller harness.Caller
		want          bool
	}{
		{"same agent and session", c("a", "s"), c("a", "s"), true},
		{"same agent, other session", c("a", "s"), c("a", "t"), false},
		{"other agent, same session", c("a", "s"), c("b", "s"), false},
		{"both agents empty", c("", "s"), c("", "s"), false},
	} {
		if got := sameChild(tc.owner, tc.caller); got != tc.want {
			t.Errorf("%s: SameChild = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAgyCallerReadsNothingWithoutItsMarker(t *testing.T) {
	a := agyAdapter()
	for _, kv := range []map[string]string{
		{"HOME": t.TempDir()},
		{"HOME": t.TempDir(), "ANTIGRAVITY_CONVERSATION_ID": "../x"},
	} {
		got := a.Caller(func(k string) string { return kv[k] })
		if got.Harness != agyName || !got.FromEnv || got.Is != harness.IsUnknown || got.Session != "" || got.Agent != "" || got.Root != "" {
			t.Errorf("Caller(%v) = %+v, want an unverifiable agy caller", kv, got)
		}
	}
}

const (
	childA = "22222222-bbbb-4bbb-8bbb-00000000000a"
	childB = "22222222-bbbb-4bbb-8bbb-00000000000b"
)

// --- Kill tests (spec 4.5 "Every guard has a test that kills
// it"): each test below fails when only the guard it names is removed.

const (
	coord2 = "11111111-aaaa-4aaa-8aaa-000000000009"
	mid    = "44444444-dddd-4ddd-8ddd-000000000004"
	grand  = "55555555-eeee-4eee-8eee-000000000005"
)

// writeListing writes parent's listing file for child, naming named as the
// conversationId: a hand-written listing a test uses to build a shape agytest
// does not.
func writeListing(t *testing.T, tr *agytest.Tree, parent, child, named string) {
	t.Helper()
	dir := filepath.Join(tr.Root, "brain", parent, ".system_generated", "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, child+".json"), []byte(`{"conversationId": "`+named+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// agyCaller's parent count: a conversation listed by two parents is no one's
// child, whichever parent sorts first; a listing that does not name it does not
// count as a parent; a USER_INPUT conversation named by any listing is no
// coordinator (never IsSelf).
func TestAgyCallerListedByTwoParents(t *testing.T) {
	a := agyAdapter()
	build := func(t *testing.T, second string) *agytest.Tree {
		tr := agytest.New(t)
		tr.Coordinator(coord, t0)
		tr.Coordinator(coord2, t0)
		tr.Start(agytest.Launch{Coordinator: coord, Child: child, Brief: brief, At: t0.Add(2 * time.Second)})
		writeListing(t, tr, coord2, child, second)
		return tr
	}
	if who := a.Caller(build(t, child).Env(child)); who.Is != harness.IsUnknown || who.Session != "" || who.Agent != "" {
		t.Errorf("a child listed by two parents = %+v, want unknown", who)
	}
	if who := a.Caller(build(t, "other-"+child).Env(child)); who.Is != harness.IsChild || who.Session != coord {
		t.Errorf("a second listing naming another id = %+v, want the child of %s", who, coord)
	}

	// A coordinator-shaped conversation (step 0 USER_INPUT) that a listing names.
	for _, parents := range [][]string{{coord}, {coord, coord2}} {
		tr := agytest.New(t)
		const x = "66666666-ffff-4fff-8fff-000000000006"
		tr.Coordinator(x, t0)
		for _, p := range parents {
			tr.Coordinator(p, t0)
			writeListing(t, tr, p, x, x)
		}
		if who := a.Caller(tr.Env(x)); who.Is != harness.IsUnknown {
			t.Errorf("a USER_INPUT conversation listed by %d parent(s) = %+v, want unknown", len(parents), who)
		}
	}
}

// Resolve's Want.Agent: an agent named by the want must be the child found.
func TestAgyResolveHonoursWantAgent(t *testing.T) {
	a := agyAdapter()
	tr := started(t)
	at := t0.Add(2 * time.Second)
	for _, tc := range []struct {
		agent string
		want  bool
	}{{"", true}, {child, true}, {childA, false}} {
		w := harness.Want{Token: token, Agent: tc.agent, After: at}
		if got := a.Transcripts().Resolve(tr.Root, coord, []harness.Want{w}); (len(got) == 1) != tc.want {
			t.Errorf("Resolve with agent %q = %v, want found %v", tc.agent, got, tc.want)
		}
	}
}

func prependSystemSDKSteps(t *testing.T, transcriptPath string, count int, gapAtZero bool) {
	t.Helper()
	orig, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for i := 0; i < count; i++ {
		idx := i
		if gapAtZero && i == count-1 {
			idx = i + 1
		}
		step, err := json.Marshal(map[string]any{
			"step_index": idx,
			"source":     "SYSTEM_SDK",
			"type":       "SYSTEM_MESSAGE",
			"status":     "DONE",
			"created_at": t0.UTC().Format(time.RFC3339),
			"content":    "SessionStart hook output",
		})
		if err != nil {
			t.Fatal(err)
		}
		out.Write(step)
		out.WriteByte('\n')
	}
	offset := count
	if gapAtZero {
		offset++
	}
	for _, line := range bytes.Split(orig, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			t.Fatal(err)
		}
		if rawIdx, ok := m["step_index"].(float64); ok {
			m["step_index"] = int(rawIdx) + offset
		}
		rewritten, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(rewritten)
		out.WriteByte('\n')
	}
	if err := os.WriteFile(transcriptPath, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgyOpeningStepSkipsLeadingSystemSDK(t *testing.T) {
	a := agyAdapter()

	for _, sdkCount := range []int{1, 3, 16} {
		t.Run(fmt.Sprintf("leading_sdk_%d", sdkCount), func(t *testing.T) {
			tr := started(t)
			tr.Respond(child, t0.Add(5*time.Second), "gemini-3.1-pro", 1400, 120, "finished")
			prependSystemSDKSteps(t, tr.Transcript(coord), sdkCount, false)
			prependSystemSDKSteps(t, tr.Transcript(child), sdkCount, false)

			self := a.Caller(tr.Env(coord))
			if self.Is != harness.IsSelf || self.Session != coord || self.Root != tr.Root {
				t.Fatalf("coordinator Caller with %d SDK steps = %+v, want IsSelf", sdkCount, self)
			}
			who := a.Caller(tr.Env(child))
			if who.Is != harness.IsChild || who.Session != coord || who.Agent != child || who.Root != tr.Root {
				t.Fatalf("child Caller with %d SDK steps = %+v, want IsChild of %s", sdkCount, who, coord)
			}
			w := harness.Want{Token: token, After: t0.Add(2 * time.Second)}
			got := a.Transcripts().Resolve(tr.Root, coord, []harness.Want{w})
			if len(got) != 1 || got[w].Agent != child || got[w].Transcript != tr.Transcript(child) {
				t.Fatalf("Resolve with %d SDK steps = %v, want child %s", sdkCount, got, child)
			}
			u, ok := harness.ReadUsage(a, tr.Transcript(child))
			if !ok || u.InputTokens != 1400 || u.OutputTokens != 120 || u.TotalTokens != 1520 {
				t.Fatalf("ReadUsage with %d SDK steps = (%+v, %v), want 1520 total tokens", sdkCount, u, ok)
			}
		})
	}

	t.Run("exceeds_max_leading_sdk", func(t *testing.T) {
		tr := started(t)
		prependSystemSDKSteps(t, tr.Transcript(child), 17, false)
		if who := a.Caller(tr.Env(child)); who.Is != harness.IsUnknown {
			t.Fatalf("Caller with 17 SDK steps = %+v, want IsUnknown", who)
		}
		w := harness.Want{Token: token, After: t0.Add(2 * time.Second)}
		if got := a.Transcripts().Resolve(tr.Root, coord, []harness.Want{w}); len(got) != 0 {
			t.Fatalf("Resolve with 17 SDK steps = %v, want empty", got)
		}
	})

	t.Run("non_contiguous_step_index_rejected", func(t *testing.T) {
		tr := started(t)
		prependSystemSDKSteps(t, tr.Transcript(child), 2, true)
		if who := a.Caller(tr.Env(child)); who.Is != harness.IsUnknown {
			t.Fatalf("Caller with non-contiguous step_index = %+v, want IsUnknown", who)
		}
		w := harness.Want{Token: token, After: t0.Add(2 * time.Second)}
		if got := a.Transcripts().Resolve(tr.Root, coord, []harness.Want{w}); len(got) != 0 {
			t.Fatalf("Resolve with non-contiguous step_index = %v, want empty", got)
		}
	})

	t.Run("spoof_sdk_then_user_input_then_delivery_rejected", func(t *testing.T) {
		tr := started(t)
		orig, err := os.ReadFile(tr.Transcript(child))
		if err != nil {
			t.Fatal(err)
		}
		var spoofed bytes.Buffer
		s0, _ := json.Marshal(map[string]any{
			"step_index": 0, "source": "SYSTEM_SDK", "type": "SYSTEM_MESSAGE",
			"status": "DONE", "created_at": t0.UTC().Format(time.RFC3339), "content": "hook",
		})
		s1, _ := json.Marshal(map[string]any{
			"step_index": 1, "source": "USER_EXPLICIT", "type": "USER_INPUT",
			"status": "DONE", "created_at": t0.UTC().Format(time.RFC3339), "content": "hi",
		})
		spoofed.Write(s0)
		spoofed.WriteByte('\n')
		spoofed.Write(s1)
		spoofed.WriteByte('\n')
		var origMap map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(orig), &origMap); err != nil {
			t.Fatal(err)
		}
		origMap["step_index"] = 2
		s2, _ := json.Marshal(origMap)
		spoofed.Write(s2)
		spoofed.WriteByte('\n')
		if err := os.WriteFile(tr.Transcript(child), spoofed.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if who := a.Caller(tr.Env(child)); who.Is != harness.IsUnknown {
			t.Fatalf("spoofed SDK+USER_INPUT+delivery = %+v, want IsUnknown", who)
		}
		w := harness.Want{Token: token, After: t0.Add(2 * time.Second)}
		if got := a.Transcripts().Resolve(tr.Root, coord, []harness.Want{w}); len(got) != 0 {
			t.Fatalf("Resolve accepted spoofed SDK+USER_INPUT+delivery: %v", got)
		}
	})

	t.Run("launches_skip_system_sdk_and_stop_at_user_input", func(t *testing.T) {
		tr := agytest.New(t)
		tr.Coordinator(coord, t0)
		at := t0.Add(2 * time.Second)
		// Launch 2 subagents, inject a SYSTEM_SDK step before results and a
		// USER_INPUT + unrelated GENERIC after the first result (simulating a
		// cancelled 2nd tool call followed by a new user prompt).
		lA := agytest.Launch{Coordinator: coord, Child: childA, Brief: "wf prompt run-1 --claim tokA0001\ngo", At: at}
		lB := agytest.Launch{Coordinator: coord, Child: childB, Brief: "wf prompt run-1 --claim tokB0002\ngo", At: at}
		tr.Response(coord, at, agytest.Item{Launch: &lA}, agytest.Item{Launch: &lB})

		// Inject SYSTEM_SDK step into coordinator transcript before LaunchResult(childA),
		// then USER_INPUT + GENERIC so USER_INPUT cleanly bounds the turn.
		appendRaw := func(fields map[string]any) {
			raw, err := os.ReadFile(tr.Transcript(coord))
			if err != nil {
				t.Fatal(err)
			}
			idx := len(bytes.Split(bytes.TrimSpace(raw), []byte("\n")))
			fields["step_index"] = idx
			b, _ := json.Marshal(fields)
			f, err := os.OpenFile(tr.Transcript(coord), os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			_, _ = f.Write(append(b, '\n'))
		}
		appendRaw(map[string]any{
			"source": "SYSTEM_SDK", "type": "SYSTEM_MESSAGE", "status": "DONE",
			"created_at": at.UTC().Format(time.RFC3339), "content": "hook",
		})
		tr.LaunchResult(coord, at, childA)
		appendRaw(map[string]any{
			"source": "USER_EXPLICIT", "type": "USER_INPUT", "status": "DONE",
			"created_at": at.Add(time.Second).UTC().Format(time.RFC3339), "content": "interrupt",
		})
		// Unrelated GENERIC steps after USER_INPUT must not inflate results > len(Calls).
		tr.CommandResult(coord, at.Add(2*time.Second), "after1")
		tr.CommandResult(coord, at.Add(2*time.Second), "after2")

		wA := harness.Want{Token: "tokA0001", After: at}
		got := a.Transcripts().Resolve(tr.Root, coord, []harness.Want{wA})
		if len(got) != 1 || got[wA].Agent != childA {
			t.Fatalf("Resolve with mid-turn SYSTEM_SDK and trailing USER_INPUT = %v, want %s", got, childA)
		}
	})
}

func TestAgyResolveBatchesParentTranscript(t *testing.T) {
	a := agyAdapter()
	tr := agytest.New(t)
	tr.Coordinator(coord, t0)
	at := t0.Add(2 * time.Second)

	const n = 10
	launches := make([]agytest.Launch, n)
	wants := make([]harness.Want, n)
	for i := 0; i < n; i++ {
		cid := fmt.Sprintf("22222222-bbbb-4bbb-8bbb-%012d", i+1)
		tok := fmt.Sprintf("batchtok%08d", i+1)
		launches[i] = agytest.Launch{
			Coordinator: coord,
			Child:       cid,
			Brief:       "wf prompt run-batch --claim " + tok + "\ndo work",
			At:          at,
		}
		wants[i] = harness.Want{Token: tok, After: at}
	}
	tr.StartAll(coord, at, launches...)
	prependSystemSDKSteps(t, tr.Transcript(coord), 1, false)
	for i := 0; i < n; i++ {
		prependSystemSDKSteps(t, tr.Transcript(launches[i].Child), 1, false)
	}

	got := a.Transcripts().Resolve(tr.Root, coord, wants)
	if len(got) != n {
		t.Fatalf("batched Resolve returned %d matches, want %d: %v", len(got), n, got)
	}
	for i, w := range wants {
		wantID := launches[i].Child
		if got[w].Agent != wantID || got[w].Transcript != tr.Transcript(wantID) {
			t.Fatalf("want[%d] (%s) = %+v, want %s", i, w.Token, got[w], wantID)
		}
	}
}
