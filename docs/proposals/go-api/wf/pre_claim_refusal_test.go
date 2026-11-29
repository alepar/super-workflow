package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ha "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

// preClaimDef is A -> Done, with A's Blocked failures routed to Bad and
// any backoff schedule given for Blocked.
func preClaimDef(name string, prompt wf.Prompt, backoff ...time.Duration) *wf.Def {
	d := wf.New(name)
	a := wf.NewAgent[eA, eOut](d)
	done, bad := twoTerminals(d)
	policy := wf.Retry[eA](wf.Const(2), a.To(bad, "gave up"))
	if len(backoff) > 0 {
		policy = policy.OnClassBackoff(wf.Blocked, a.To(bad, "blocked"), backoff...)
	} else {
		policy = policy.OnClass(wf.Blocked, a.To(bad, "blocked"))
	}
	a.Spec(prompt, policy)
	next := a.To(done, "done")
	a.Route(func(eOut, wf.Ctx) wf.Edge[eA] { return next }, next)
	return d
}

// tinyEnvelope cannot hold page one's contract and continuation.
var tinyEnvelope = ha.PromptEnvelope{Bytes: 400, Lines: 12, Columns: 80}

// A paged unit whose page one cannot fit its child's envelope is not handed
// out forever: the failed fetch claims the attempt and fails it Blocked with
// the typed overflow as its reason, so the run takes the Blocked route.
func TestPagedOverflowSettlesBlocked(t *testing.T) {
	for _, backoff := range [][]time.Duration{nil, {10 * time.Second, 20 * time.Second}} {
		d := preClaimDef("pre-claim-paged", wf.PromptText("Do the work.\n"+strings.Repeat("Constraint line. ", 40)), backoff...)
		h := newHarnessOpts(t, d, nil, wf.EngineOptions{PagedPrompts: true})
		run := h.run(d, nil)
		e := h.e.(*wf.Engine)
		ins := handOutAs(t, h, run, 1, "boss")
		if len(ins) != 1 {
			t.Fatalf("hand-out = %+v", ins)
		}
		_, err := e.PromptPage(run, ins[0].Name, claimToken(t, ins[0]), codexChild("boss", "k"), wf.PromptPageRequest{Page: 1, Envelope: tinyEnvelope})
		var overflow *wf.PromptOverflowError
		if !errors.As(err, &overflow) {
			t.Fatalf("fetch = %v, want a PromptOverflowError", err)
		}
		if overflow.Unit != ins[0].Name || overflow.Envelope != tinyEnvelope || overflow.Framing <= 0 || overflow.Overflow == (ha.PromptEnvelope{}) {
			t.Fatalf("overflow = %+v", overflow)
		}
		var settled *wf.PromptRefusedError
		if !errors.As(err, &settled) || settled.Unit != ins[0].Name {
			t.Fatalf("fetch = %v, want the refusal reported as settled", err)
		}
		if got := attemptStarted(t, h, run); len(got) != 1 || got[0].Agent != "k" {
			t.Fatalf("attempt_started = %+v, want the fetching child's claim", got)
		}
		if n := len(h.kind(run, wf.JournalBackoffScheduled)); n != 0 {
			t.Fatalf("backoff_scheduled = %d, want none: a refusal of the engine's own is not retried on a clock", n)
		}
		refused := h.kind(run, wf.JournalRefused)
		if len(refused) != 1 || refused[0].Class != wf.Blocked || !strings.Contains(string(refused[0].Data), "prompt envelope") {
			t.Fatalf("refused = %+v, want one Blocked failure naming the overflow", refused)
		}
		statusOf(t, h.status(run), wf.RunEnded, "eBad")
	}
}

// With no Blocked route an agent state's refusal halts, offered to the
// coordinator as a recovery: the unit is no longer handed out.
func TestPagedOverflowWithoutRouteIsOffered(t *testing.T) {
	d, _ := simple("pre-claim-halt", wf.PromptText("Do the work.\n"+strings.Repeat("Constraint line. ", 40)))
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{PagedPrompts: true})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	ins := handOutAs(t, h, run, 1, "boss")
	if _, err := e.PromptPage(run, ins[0].Name, claimToken(t, ins[0]), codexChild("boss", "k"), wf.PromptPageRequest{Page: 1, Envelope: tinyEnvelope}); err == nil {
		t.Fatal("fetch succeeded")
	}
	again := handOutAs(t, h, run, 1, "boss")
	if len(again) != 1 || again[0].Kind != wf.InstructionRecovery {
		t.Fatalf("after the refusal next = %+v, want the recovery offer", again)
	}
}

// The non-paged fetch settles a render refusal too: here the prompt
// selector picks a file outside its candidates once the unit is handed out.
// The render journals the Blocked failure itself, and the fetch reports it.
func TestPromptRenderRefusalSettlesBlocked(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "prompts", "a.md"), []byte("Do the work."), 0o644); err != nil {
		t.Fatal(err)
	}
	ref := "prompts/a.md"
	d := wf.New("pre-claim-render")
	wf.Typed[eItem, eRes](d)
	a := wf.NewAgent[eA, eOut](d)
	done, bad := twoTerminals(d)
	a.Spec(wf.PromptFor(func(eItem) string { return ref }, []string{"prompts/a.md"}),
		wf.Retry[eA](wf.Const(2), a.To(bad, "gave up")).OnClass(wf.Blocked, a.To(bad, "blocked")))
	next := a.To(done, "done")
	a.Route(func(eOut, wf.Ctx) wf.Edge[eA] { return next }, next)
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{Workspace: ws})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	ins := handOutAs(t, h, run, 1, "boss")
	if len(ins) != 1 {
		t.Fatalf("hand-out = %+v", ins)
	}
	ref = "prompts/elsewhere.md"
	_, err := e.PromptFetchAs(run, ins[0].Name, claimToken(t, ins[0]), codexChild("boss", "k"))
	var settled *wf.PromptRefusedError
	if !errors.As(err, &settled) {
		t.Fatalf("fetch = %v, want the refusal reported as settled", err)
	}
	if recs := h.kind(run, wf.JournalPromptOffCandidates); len(recs) != 1 || recs[0].Class != wf.Blocked {
		t.Fatalf("prompt_off_candidates = %+v, want one Blocked failure", recs)
	}
	statusOf(t, h.status(run), wf.RunEnded, "eBad")
}

// A transient build error is no refusal of the unit: nothing is journaled,
// the unit stays handed, and once the fault clears a newer coordinator is
// offered it again and that offer's child runs it. Here the out directory the
// result path lives in is briefly a file.
func TestTransientBuildErrorLeavesUnitHanded(t *testing.T) {
	state := t.TempDir()
	d := preClaimDef("pre-claim-transient", wf.PromptText("Do the work."))
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) }})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	ins := handOutAs(t, h, run, 1, "boss")
	out := filepath.Join(state, "runs", string(run), "out")
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.PromptFetchAs(run, ins[0].Name, claimToken(t, ins[0]), codexChild("boss", "k"))
	var settled *wf.PromptRefusedError
	if err == nil || errors.As(err, &settled) {
		t.Fatalf("fetch = %v, want the I/O error, not a settled refusal", err)
	}
	if got := attemptStarted(t, h, run); len(got) != 0 {
		t.Fatalf("attempt_started = %+v, want none", got)
	}
	if refused := h.kind(run, wf.JournalRefused); len(refused) != 0 {
		t.Fatalf("refused = %+v, want none", refused)
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	again := handOutAs(t, h, run, 1, "boss2")
	if len(again) != 1 || again[0].Name != ins[0].Name {
		t.Fatalf("newer coordinator's next = %+v, want %s offered again", again, ins[0].Name)
	}
	fetchAs(t, h, run, again[0], codexChild("boss2", "k2"))
	if _, err := e.Done(run, again[0].Name, wf.Submission{Output: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	statusOf(t, h.status(run), wf.RunEnded, "eDone")
}

// Through the CLI the child that hit the refusal is told its attempt is
// spent and to end its task: there is no failed left for it to run. The
// state directory's long path makes page one's commands overflow the
// default envelope, the shape of the defect in the field.
func TestPagedOverflowCLIGuidance(t *testing.T) {
	d := preClaimDef("pre-claim-cli", wf.PromptText("Do the work."))
	state := t.TempDir()
	for i := 0; i < 8; i++ {
		state = filepath.Join(state, strings.Repeat("d", 200))
	}
	sd := []string{"--state-dir", state}
	mustSingle(t, d, append([]string{"run", "--workspace", t.TempDir(), "--paged-prompts", "--run-id", "r1"}, sd...)...)
	var ins []wf.Instruction
	if err := json.Unmarshal([]byte(mustSingle(t, d, append([]string{"wf", "next", "1", "--json"}, sd...)...)), &ins); err != nil || len(agentsOf(ins)) != 1 {
		t.Fatalf("next: %+v %v", ins, err)
	}
	unit := agentsOf(ins)[0]
	home := t.TempDir()
	env := func(k string) string {
		switch k {
		case "CODEX_SESSION_ID":
			return "boss"
		case "CODEX_THREAD_ID":
			return "kid"
		case "CODEX_HOME":
			return home
		}
		return ""
	}
	cfg := wf.MainConfig{Adapters: clConfig().Adapters, Defs: []wf.Registration{{Def: d}}, Binary: "super"}
	var stdout, stderr bytes.Buffer
	code := wf.CLIWithEnv(cfg, append([]string{"wf", "prompt", "--claim", claimToken(t, unit)}, sd...), &stdout, &stderr, env)
	got := stderr.String()
	if code != 5 || !strings.Contains(got, "prompt envelope cannot fit") || !strings.Contains(got, "this attempt is spent") ||
		!strings.Contains(got, "end only your child task") || strings.Contains(got, "run your failed command") {
		t.Fatalf("prompt = %d\n%s", code, got)
	}
}
