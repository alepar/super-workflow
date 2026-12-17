package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	hpkg "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	sdA       struct{}
	sdA1      struct{}
	sdA2      struct{}
	sdB       struct{}
	sdC       struct{}
	sdC2      struct{}
	sdSub     struct{}
	sdKidWork struct{}
	sdKidDone struct{}
	sdFin     struct{}
	sdHalt    struct{}
)

func sdSnapshotAdapters(t *testing.T) *wf.Adapters {
	t.Helper()
	reg := wf.NewAdapters()
	if err := reg.Register(&snapshotRuntime{}); err != nil {
		t.Fatal(err)
	}
	return reg
}

func sdSnapshotEngine(state, ws string, reg *wf.Adapters, defs ...*wf.Def) *wf.Engine {
	return wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      defs,
		Workspace: ws,
		StateRoot: state,
		Snapshots: true,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
}

func sdStepDone(t *testing.T, e *wf.Engine, run wf.RunID, state string, output string, tokens int, artifacts map[string]string) {
	t.Helper()
	ins, err := e.Next(run, "")
	if err != nil {
		t.Fatalf("next for %s: %v", state, err)
	}
	in := sbOnly(t, ins, state)
	res, err := e.Submit(run, wf.Submission{
		Child:     in.Child,
		Token:     in.Token,
		Attempt:   in.Attempt,
		Output:    json.RawMessage(output),
		Tokens:    tokens,
		Artifacts: artifacts,
	})
	if err != nil {
		t.Fatalf("submit %s: %v", state, err)
	}
	if res.Class != wf.Accepted {
		t.Fatalf("submit %s class = %v, want accepted (refusal=%v)", state, res.Class, res.Refusal)
	}
}

func TestRewindUnchangedDryRunJSONSnapshot(t *testing.T) {
	m := failedMarkerRun(t)
	beforeEntries, err := os.ReadDir(m.state)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "should-not-exist")

	// --out omitted and --dry-run --json set: must succeed without creating any files.
	code, stdout, stderr := cliCall(m.cfg, "wf", "dev", "rewind",
		"--to", "unchanged", "--changed", "rewind-to/rwCheck", "--dry-run", "--json",
		"--state-dir", m.state, "--workspace", m.ws, "--run-id", string(m.run))
	if code != 0 {
		t.Fatalf("dry-run rewind = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var rep wf.UnchangedReport
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal dry-run report: %v\nstdout=%s", err, stdout)
	}
	if rep.Run != "" || rep.Snapshot != nil {
		t.Fatalf("dry-run should not produce a fork: %+v", rep)
	}
	if rep.Diverged.State != "rewind-to/rwCheck" || rep.Cut <= 0 || rep.Kept <= 0 {
		t.Fatalf("unexpected dry-run report: %+v", rep)
	}
	afterEntries, err := os.ReadDir(m.state)
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeEntries) != len(afterEntries) {
		t.Fatalf("state dir changed during dry-run: %d -> %d", len(beforeEntries), len(afterEntries))
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("out dir should not exist: %v", err)
	}

	// Non-dry-run --json creates the fork and prints valid JSON with Run and Snapshot.
	code, stdout, stderr = cliCall(m.cfg, "wf", "dev", "rewind",
		"--to", "unchanged", "--changed", "rewind-to/rwCheck", "--out", out, "--json",
		"--state-dir", m.state, "--workspace", m.ws, "--run-id", string(m.run))
	if code != 0 {
		t.Fatalf("rewind --json = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var realRep wf.UnchangedReport
	if err := json.Unmarshal([]byte(stdout), &realRep); err != nil {
		t.Fatalf("unmarshal report: %v\nstdout=%s", err, stdout)
	}
	if realRep.Run != m.run || realRep.Snapshot == nil || realRep.Cut != rep.Cut {
		t.Fatalf("real report = %+v, dry-run = %+v", realRep, rep)
	}
}

func TestRewindBeforeStateAndCheckpoints(t *testing.T) {
	ws, state := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "data"), []byte("v1"), 0o600)
	reg := sdSnapshotAdapters(t)

	// Linear A -> B -> Done.
	d := wf.New("before-linear")
	a := wf.NewAgent[sdA, string](d)
	b := wf.NewAgent[sdB, string](d)
	done := wf.NewTerminal[sdFin](d, wf.Success)
	stop := wf.NewTerminal[sdHalt](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	a.Spec(wf.PromptText("a"), wf.Retry(wf.Const(1), a.To(stop, "fail")))
	a.Then(a.To(b, "next"))
	b.Spec(wf.PromptText("b"), wf.Retry(wf.Const(1), b.To(stop, "fail")))
	b.Then(b.To(done, "ok"))

	e := sdSnapshotEngine(state, ws, reg, d)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sdStepDone(t, e, run, "sdA", `"ok"`, 0, nil)
	sdStepDone(t, e, run, "sdB", `"ok"`, 0, nil)

	cfg := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: d}}, Binary: "super"}
	code, stdout, stderr := cliCall(cfg, "wf", "dev", "checkpoints", "--json", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 0 {
		t.Fatalf("dev checkpoints = %d stderr=%s", code, stderr)
	}
	var cps []wf.Checkpoint
	if err := json.Unmarshal([]byte(stdout), &cps); err != nil {
		t.Fatalf("unmarshal checkpoints: %v\n%s", err, stdout)
	}
	if len(cps) < 2 {
		t.Fatalf("expected at least 2 checkpoints, got %+v", cps)
	}

	// Single visit of sdB via bare name and qualified name succeeds.
	for _, target := range []string{"before:sdB", "before:before-linear/sdB"} {
		out := filepath.Join(t.TempDir(), "fork")
		code, stdout, stderr = cliCall(cfg, "wf", "dev", "rewind", "--to", target, "--out", out, "--state-dir", state, "--workspace", ws, "--run-id", string(run))
		if code != 0 {
			t.Fatalf("rewind --to %s = %d stdout=%q stderr=%q", target, code, stdout, stderr)
		}
		fState, fWS := filepath.Join(out, "state"), filepath.Join(out, "workspace")
		fe := sdSnapshotEngine(fState, fWS, reg, d)
		ins, err := fe.Next(run, "")
		if err != nil {
			t.Fatalf("fork next: %v", err)
		}
		sbOnly(t, ins, "sdB")
	}

	// Looping workflow: sdB visited twice -> --to before:sdB must refuse listing both seqs.
	ws2, state2 := t.TempDir(), t.TempDir()
	_ = os.WriteFile(filepath.Join(ws2, "data"), []byte("v1"), 0o600)
	dl := wf.New("before-loop")
	la := wf.NewAgent[sdA, string](dl)
	lb := wf.NewAgent[sdB, string](dl)
	ldone := wf.NewTerminal[sdFin](dl, wf.Success)
	lstop := wf.NewTerminal[sdHalt](dl, wf.Stopped)
	dl.OnFailure(wf.Blocked, lstop)
	la.Spec(wf.PromptText("a"), wf.Retry(wf.Const(1), la.To(lstop, "fail")))
	la.Then(la.To(lb, "to-b"))
	lb.Spec(wf.PromptText("b"), wf.Retry(wf.Const(1), lb.To(lstop, "fail")))
	again := lb.To(la, "again")
	finish := lb.To(ldone, "done")
	lb.Route(func(s string, _ wf.Ctx) wf.Edge[sdB] {
		if s == "again" {
			return again
		}
		return finish
	}, again, finish)

	el := sdSnapshotEngine(state2, ws2, reg, dl)
	lrun, err := el.Run(dl, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sdStepDone(t, el, lrun, "sdA", `"1"`, 0, nil)
	sdStepDone(t, el, lrun, "sdB", `"again"`, 0, nil)
	sdStepDone(t, el, lrun, "sdA", `"2"`, 0, nil)
	sdStepDone(t, el, lrun, "sdB", `"done"`, 0, nil)

	lcfg := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: dl}}, Binary: "super"}
	outLoop := filepath.Join(t.TempDir(), "fork-loop")
	code, _, stderr = cliCall(lcfg, "wf", "dev", "rewind", "--to", "before:sdB", "--out", outLoop, "--state-dir", state2, "--workspace", ws2, "--run-id", string(lrun))
	if code == 0 {
		t.Fatalf("expected refusal for multi-visit --to before:sdB, got exit 0")
	}
	if !strings.Contains(stderr, "entered 2 times") {
		t.Fatalf("expected multi-visit refusal message, got:\n%s", stderr)
	}
	// Verify both transition-to-sdB checkpoint seqs are named.
	lcps, err := el.Checkpoints(lrun)
	if err != nil {
		t.Fatal(err)
	}
	var transSeqs []string
	for _, cp := range lcps {
		if cp.State == "sdA" && cp.Before == wf.JournalTransition.String() {
			transSeqs = append(transSeqs, strconv.FormatInt(cp.Seq, 10))
		}
	}
	if len(transSeqs) != 2 {
		t.Fatalf("expected 2 sdA->sdB checkpoints, got %v", transSeqs)
	}
	for _, seqStr := range transSeqs {
		if !strings.Contains(stderr, seqStr) {
			t.Errorf("multi-visit refusal missing candidate seq %s:\n%s", seqStr, stderr)
		}
	}
}

func TestRewindHaltBeforeReshapedDef(t *testing.T) {
	ws, state := t.TempDir(), t.TempDir()
	reg := wf.NewAdapters()

	// v1: A -> B -> Done.
	v1 := wf.New("reshape")
	a1 := wf.NewAgent[sdA, string](v1)
	b1 := wf.NewAgent[sdB, string](v1)
	d1 := wf.NewTerminal[sdFin](v1, wf.Success)
	s1 := wf.NewTerminal[sdHalt](v1, wf.Stopped)
	v1.OnFailure(wf.Blocked, s1)
	a1.Spec(wf.PromptText("a"), wf.Retry(wf.Const(1), a1.To(s1, "fail")))
	a1.Then(a1.To(b1, "next"))
	b1.Spec(wf.PromptText("b"), wf.Retry(wf.Const(1), b1.To(s1, "fail")))
	b1.Then(b1.To(d1, "done"))

	e1 := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      []*wf.Def{v1},
		Workspace: ws,
		StateRoot: state,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e1.Run(v1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sdStepDone(t, e1, run, "sdA", `"a"`, 0, nil)
	sdStepDone(t, e1, run, "sdB", `"b"`, 0, nil)

	// v2: A -> A1 -> A2 -> B -> Done.
	v2 := wf.New("reshape")
	a2 := wf.NewAgent[sdA, string](v2)
	m1 := wf.NewAgent[sdA1, string](v2)
	m2 := wf.NewAgent[sdA2, string](v2)
	b2 := wf.NewAgent[sdB, string](v2)
	d2 := wf.NewTerminal[sdFin](v2, wf.Success)
	s2 := wf.NewTerminal[sdHalt](v2, wf.Stopped)
	v2.OnFailure(wf.Blocked, s2)
	a2.Spec(wf.PromptText("a"), wf.Retry(wf.Const(1), a2.To(s2, "fail")))
	a2.Then(a2.To(m1, "to-a1"))
	m1.Spec(wf.PromptText("a1"), wf.Retry(wf.Const(1), m1.To(s2, "fail")))
	m1.Then(m1.To(m2, "to-a2"))
	m2.Spec(wf.PromptText("a2"), wf.Retry(wf.Const(1), m2.To(s2, "fail")))
	m2.Then(m2.To(b2, "to-b"))
	b2.Spec(wf.PromptText("b"), wf.Retry(wf.Const(1), b2.To(s2, "fail")))
	b2.Then(b2.To(d2, "done"))

	cfg2 := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: v2}}, Binary: "super"}
	code, stdout, stderr := cliCall(cfg2, "wf", "dev", "rewind",
		"--to", "unchanged", "--halt-before", "sdB",
		"--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 0 {
		t.Fatalf("rewind --halt-before = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	fork, err := wf.ParseRunID(strings.TrimSpace(stdout))
	if err != nil {
		t.Fatalf("parse fork id %q: %v", stdout, err)
	}

	// Adopt and run A -> A1 -> A2.
	e2 := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      []*wf.Def{v2},
		Workspace: ws,
		StateRoot: state,
		Adopt:     true,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	if _, _, err := e2.AdoptOnly(fork); err != nil {
		t.Fatalf("adopt fork: %v", err)
	}
	sdStepDone(t, e2, fork, "sdA", `"a"`, 0, nil)
	sdStepDone(t, e2, fork, "sdA1", `"a1"`, 0, nil)
	sdStepDone(t, e2, fork, "sdA2", `"a2"`, 0, nil)

	// Next must halt cleanly at sdB without issuing sdB.
	var drvOut bytes.Buffer
	drv := &wf.RunDriver{Run: fork, Out: &drvOut, JSON: true}
	ds, err := drv.Step(e2)
	if err != nil {
		t.Fatalf("RunDriver.Step at breakpoint: %v", err)
	}
	if ds != wf.DrivePaused {
		t.Fatalf("RunDriver.Step = %v, want DrivePaused", ds)
	}
	recs, err := wf.ReadJournal(state, fork)
	if err != nil {
		t.Fatal(err)
	}
	var sawHalt bool
	for _, r := range recs {
		if r.Kind == wf.JournalBreakpointHalted && r.State == "sdB" {
			sawHalt = true
		}
		if r.Kind == wf.JournalInstructionIssued && r.State == "sdB" {
			t.Fatalf("sdB was issued despite --halt-before sdB")
		}
	}
	if !sawHalt {
		t.Fatalf("expected JournalBreakpointHalted at sdB")
	}

	// Clearing breakpoints with --halt-before "" records HaltBeforeSet=true and empty HaltBefore.
	code, _, stderr = cliCall(cfg2, "wf", "dev", "rewind",
		"--to", "unchanged", "--halt-before", "",
		"--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 0 {
		t.Fatalf("rewind --halt-before '' = %d stderr=%q", code, stderr)
	}
}

func TestRewindParamOverrideAndValidation(t *testing.T) {
	ws, state := t.TempDir(), t.TempDir()
	reg := wf.NewAdapters()

	d := wf.New("param-rw")
	topic := d.Param("topic")
	d.Param("label")
	spec := d.Param("spec").Path(wf.WorkspaceRelative)
	a := wf.NewAgent[sdA, string](d)
	b := wf.NewAgent[sdB, string](d)
	done := wf.NewTerminal[sdFin](d, wf.Success)
	stop := wf.NewTerminal[sdHalt](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	a.Spec(wf.PromptText("a {{t}}", wf.As("t", topic)), wf.Retry(wf.Const(1), a.To(stop, "fail")))
	a.Then(a.To(b, "next"))
	b.Spec(wf.PromptText("b {{t}} {{s}}", wf.As("t", topic), wf.As("s", spec)), wf.Retry(wf.Const(1), b.To(stop, "fail")))
	b.Then(b.To(done, "done"))

	e := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d, map[string]string{"topic": "old", "spec": "docs/a.md"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sdStepDone(t, e, run, "sdA", `"a"`, 0, nil)
	sdStepDone(t, e, run, "sdB", `"b"`, 0, nil)

	cfg := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: d}}, Binary: "super"}
	forkWithParams := func(params ...string) string {
		args := []string{"wf", "dev", "rewind", "--to", "unchanged", "--changed", "param-rw/sdB",
			"--state-dir", state, "--workspace", ws, "--run-id", string(run)}
		for _, p := range params {
			args = append(args, "--param", p)
		}
		code, stdout, stderr := cliCall(cfg, args...)
		if code != 0 {
			t.Fatalf("rewind with %v = %d stderr=%q", params, code, stderr)
		}
		return strings.TrimSpace(stdout)
	}
	first := forkWithParams("label=a,topic=b")
	second := forkWithParams("label=a", "topic=b")
	if first == second {
		t.Errorf("distinct override maps resolved to the same fork %s", first)
	}
	if again := forkWithParams("label=a,topic=b"); again != first {
		t.Errorf("identical override map did not reuse fork: got %s, want %s", again, first)
	}

	workspaceFork := forkWithParams("spec=docs/same.md")
	runFork := forkWithParams("spec=" + filepath.Join(state, "runs", string(run), "docs/same.md"))
	if workspaceFork == runFork {
		t.Errorf("workspace-relative and run-relative overrides share fork %s", workspaceFork)
	}
	if againWS := forkWithParams("spec=docs/same.md"); againWS != workspaceFork {
		t.Errorf("identical workspace-relative override did not reuse fork: got %s, want %s", againWS, workspaceFork)
	}

	// Invalid format -> exit 2.
	code, _, _ := cliCall(cfg, "wf", "dev", "rewind", "--to", "unchanged", "--changed", "param-rw/sdB", "--param", "nope", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 2 {
		t.Fatalf("bad param format = %d, want 2", code)
	}

	// Unknown param -> exit 4 (ErrRejected).
	code, _, stderr := cliCall(cfg, "wf", "dev", "rewind", "--to", "unchanged", "--changed", "param-rw/sdB", "--param", "bogus=1", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 4 || !strings.Contains(stderr, "unknown parameter") {
		t.Fatalf("unknown param = %d stderr=%q, want exit 4", code, stderr)
	}

	// Escaping path param -> exit 4.
	code, _, _ = cliCall(cfg, "wf", "dev", "rewind", "--to", "unchanged", "--changed", "param-rw/sdB", "--param", "spec=../escape.md", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 4 {
		t.Fatalf("escaping path param = %d, want 4", code)
	}

	// Valid override merges into folded state.
	code, stdout, stderr := cliCall(cfg, "wf", "dev", "rewind",
		"--to", "unchanged", "--changed", "param-rw/sdB",
		"--param", "topic=new", "--param", "spec=docs/b.md",
		"--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 0 {
		t.Fatalf("valid param override = %d stderr=%q", code, stderr)
	}
	fork, err := wf.ParseRunID(strings.TrimSpace(stdout))
	if err != nil {
		t.Fatal(err)
	}
	ins, err := e.Next(fork, "")
	if err != nil {
		t.Fatal(err)
	}
	in := sbOnly(t, ins, "sdB")
	if !strings.Contains(in.Prompt, "b new ") || !strings.Contains(in.Prompt, filepath.Join("docs", "b.md")) {
		t.Fatalf("fork prompt did not reflect overridden params: %q", in.Prompt)
	}
}

func TestOutputsSinceRewindAndArtifactKey(t *testing.T) {
	ws, state := t.TempDir(), t.TempDir()
	reg := wf.NewAdapters()

	kid := wf.New("kid")
	kw := wf.NewAgent[sdKidWork, string](kid)
	kdone := wf.NewTerminal[sdKidDone](kid, wf.Success)
	kstop := wf.NewTerminal[sdHalt](kid, wf.Stopped)
	kid.OnFailure(wf.Blocked, kstop)
	kw.Spec(wf.PromptText("kid"), wf.Retry(wf.Const(1), kw.To(kstop, "fail")))
	kw.Then(kw.To(kdone, "ok"))
	wf.Yield(kdone, func(wf.Ctx) string { return "yielded" })
	wf.Yield(kstop, func(wf.Ctx) string { return "" })

	buildDef := func(renameC bool) *wf.Def {
		d := wf.New("out-def")
		a := wf.NewAgent[sdA, string](d)
		wf.NewArtifact[string](a, "plan", "plan.txt")
		sub := wf.NewSub[sdSub](d, wf.Typed[struct{}, string](kid), func(wf.Ctx) struct{} { return struct{}{} })
		done := wf.NewTerminal[sdFin](d, wf.Success)
		stop := wf.NewTerminal[sdHalt](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)

		a.Spec(wf.PromptText("a"), wf.Retry(wf.Const(1), a.To(stop, "fail")))
		a.Then(a.To(sub, "to-sub"))

		checkGood := wf.Checkf("good", func(s string, _ wf.Ctx) error {
			if s != "good" {
				return errors.New("not good")
			}
			return nil
		})
		if !renameC {
			c := wf.NewAgent[sdC, string](d)
			wf.NewArtifact[string](c, "spec", "spec.txt")
			sub.Exits(wf.OnExit[sdKidDone](sub.To(c, "to-c")), wf.OnExit[sdHalt](sub.To(stop, "fail")))
			c.Spec(wf.PromptText("c"), wf.Retry(wf.Const(2), c.To(stop, "fail")), checkGood)
			c.Then(c.To(done, "done"))
		} else {
			c2 := wf.NewAgent[sdC2, string](d)
			wf.NewArtifact[string](c2, "spec", "spec.txt")
			sub.Exits(wf.OnExit[sdKidDone](sub.To(c2, "to-c2")), wf.OnExit[sdHalt](sub.To(stop, "fail")))
			c2.Spec(wf.PromptText("c2"), wf.Retry(wf.Const(2), c2.To(stop, "fail")), checkGood)
			c2.Then(c2.To(done, "done"))
		}
		return d
	}

	d1 := buildDef(false)
	e := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      []*wf.Def{d1},
		Workspace: ws,
		StateRoot: state,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(ws, "plan.txt")
	specBad := filepath.Join(ws, "spec-bad.txt")
	specGood := filepath.Join(ws, "spec-good.txt")
	_ = os.WriteFile(planFile, []byte("plan"), 0o600)
	_ = os.WriteFile(specBad, []byte("bad"), 0o600)
	_ = os.WriteFile(specGood, []byte("good"), 0o600)

	sdStepDone(t, e, run, "sdA", `"a"`, 0, map[string]string{"plan": planFile})
	sdStepDone(t, e, run, "kid/sdKidWork", `"yielded"`, 0, nil)
	// First attempt of sdC is refused; its artifact must NOT appear in outputs.
	ins, err := e.Next(run, "")
	if err != nil {
		t.Fatal(err)
	}
	inC := sbOnly(t, ins, "sdC")
	res, err := e.Submit(run, wf.Submission{
		Token: inC.Token, Attempt: inC.Attempt, Output: json.RawMessage(`"bad"`),
		Artifacts: map[string]string{"spec": specBad},
	})
	if err != nil || res.Class != wf.Refused {
		t.Fatalf("expected refused submission, got %+v %v", res, err)
	}
	sdStepDone(t, e, run, "sdC", `"good"`, 0, map[string]string{"spec": specGood})

	fullOutputs, err := e.Outputs(run, 0)
	if err != nil {
		t.Fatal(err)
	}
	var submittedSeq, acceptedSeq int64
	for _, entry := range fullOutputs.Entries {
		if entry.Key == "artifact:spec" {
			submittedSeq = entry.Seq
		}
		if entry.Key == "state:out-def/sdC" {
			acceptedSeq = entry.Seq
		}
	}
	if submittedSeq == 0 || acceptedSeq <= submittedSeq {
		t.Fatalf("expected submittedSeq < acceptedSeq, got %d, %d", submittedSeq, acceptedSeq)
	}
	sliced, err := e.Outputs(run, submittedSeq)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range sliced.Entries {
		if entry.Seq <= submittedSeq {
			t.Errorf("since %d returned %s at seq %d", submittedSeq, entry.Key, entry.Seq)
		}
	}

	cfg1 := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: d1}}, Binary: "super"}
	// Never rewound -> exit 4.
	code, _, _ := cliCall(cfg1, "wf", "outputs", "--since-rewind", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 4 {
		t.Fatalf("outputs --since-rewind on unrewound run = %d, want 4", code)
	}
	// Mutually exclusive -> exit 2.
	code, _, _ = cliCall(cfg1, "wf", "outputs", "--since-seq", "0", "--since-rewind", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 2 {
		t.Fatalf("outputs --since-seq --since-rewind = %d, want 2", code)
	}

	// Rewind to before sdSub and switch producer of spec from sdC to sdC2.
	d2 := buildDef(true)
	cfg2 := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: d2}}, Binary: "super"}
	code, stdout, stderr := cliCall(cfg2, "wf", "dev", "rewind", "--to", "unchanged", "--changed", "out-def/sdSub", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 0 {
		t.Fatalf("rewind = %d stderr=%s", code, stderr)
	}
	fork, err := wf.ParseRunID(strings.TrimSpace(stdout))
	if err != nil {
		t.Fatal(err)
	}
	e2 := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs: []*wf.Def{d2}, Workspace: ws, StateRoot: state, Adopt: true,
		RunDir: func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	if _, _, err := e2.AdoptOnly(fork); err != nil {
		t.Fatal(err)
	}
	sdStepDone(t, e2, fork, "kid/sdKidWork", `"yielded-2"`, 0, nil)
	// Submit refused attempt with specBad, then accepted with specGood.
	ins, err = e2.Next(fork, "")
	if err != nil {
		t.Fatal(err)
	}
	inC2 := sbOnly(t, ins, "sdC2")
	res, err = e2.Submit(fork, wf.Submission{
		Token: inC2.Token, Attempt: inC2.Attempt, Output: json.RawMessage(`"bad"`),
		Artifacts: map[string]string{"spec": specBad},
	})
	if err != nil || res.Class != wf.Refused {
		t.Fatalf("expected refused, got %+v %v", res, err)
	}
	sdStepDone(t, e2, fork, "sdC2", `"good"`, 0, map[string]string{"spec": specGood})

	code, stdout, stderr = cliCall(cfg2, "wf", "outputs", "--since-rewind", "--json", "--state-dir", state, "--workspace", ws, "--run-id", string(fork))
	if code != 0 {
		t.Fatalf("outputs --since-rewind = %d stderr=%s", code, stderr)
	}
	var outRep wf.OutputsReport
	if err := json.Unmarshal([]byte(stdout), &outRep); err != nil {
		t.Fatal(err)
	}
	keys := map[string]wf.OutputEntry{}
	for _, entry := range outRep.Entries {
		if entry.Key == "state:out-def/sdA" || entry.Key == "artifact:plan" {
			t.Errorf("pre-cut entry leaked into --since-rewind: %+v", entry)
		}
		if entry.Kind == "artifact" && entry.Path == specBad {
			t.Errorf("refused artifact leaked into outputs: %+v", entry)
		}
		keys[entry.Key] = entry
	}
	for _, want := range []string{"state:kid/sdKidWork", "yield:out-def/sdSub", "artifact:spec", "state:out-def/sdC2"} {
		if _, ok := keys[want]; !ok {
			t.Errorf("missing expected output key %q in %+v", want, outRep.Entries)
		}
	}
	if keys["artifact:spec"].Path != specGood || keys["artifact:spec"].State != "sdC2" {
		t.Errorf("artifact:spec = %+v, want path %s state sdC2", keys["artifact:spec"], specGood)
	}
	if keys["yield:out-def/sdSub"].Outcome != wf.Success {
		t.Errorf("yield outcome = %v, want success", keys["yield:out-def/sdSub"].Outcome)
	}
}

func TestUsageSinceRewindExcludesPreCut(t *testing.T) {
	ws, state := t.TempDir(), t.TempDir()
	reg := wf.NewAdapters()

	d := wf.New("usage-rw")
	a := wf.NewAgent[sdA, string](d)
	b := wf.NewAgent[sdB, string](d)
	done := wf.NewTerminal[sdFin](d, wf.Success)
	stop := wf.NewTerminal[sdHalt](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	a.Spec(wf.PromptText("a"), wf.Retry(wf.Const(1), a.To(stop, "fail")))
	a.Then(a.To(b, "next"))
	b.Spec(wf.PromptText("b"), wf.Retry(wf.Const(1), b.To(stop, "fail")))
	b.Then(b.To(done, "done"))

	e := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)
	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Hand out & claim via HandOutAs/PromptFetchAs/Done so unit usage is recorded.
	runUnit := func(eng *wf.Engine, id wf.RunID, stateName string, tokens int) {
		ins, err := eng.HandOutAs(id, 1, wf.Coordinator{Harness: "claude", Session: "s1", Program: true})
		if err != nil {
			t.Fatal(err)
		}
		in := sbOnly(t, ins, stateName)
		if _, err := eng.PromptFetchAs(id, in.Name, in.Claim, hpkg.Caller{Harness: "claude", Agent: "a1"}); err != nil {
			t.Fatal(err)
		}
		res, err := eng.Done(id, in.Name, wf.Submission{Output: json.RawMessage(`"ok"`), Tokens: tokens})
		if err != nil || res.Class != wf.Accepted {
			t.Fatalf("done %s = %+v %v", stateName, res, err)
		}
	}
	runUnit(e, run, "sdA", 100)
	runUnit(e, run, "sdB", 250)

	cfg := wf.MainConfig{Adapters: reg, Defs: []wf.Registration{{Def: d}}, Binary: "super"}
	code, stdout, stderr := cliCall(cfg, "wf", "dev", "rewind", "--to", "unchanged", "--changed", "usage-rw/sdB", "--state-dir", state, "--workspace", ws, "--run-id", string(run))
	if code != 0 {
		t.Fatalf("rewind = %d stderr=%s", code, stderr)
	}
	fork, err := wf.ParseRunID(strings.TrimSpace(stdout))
	if err != nil {
		t.Fatal(err)
	}
	runUnit(e, fork, "sdB", 300)

	// Full usage (also populates SQLite cache if enabled).
	full, err := e.Usage(fork)
	if err != nil {
		t.Fatal(err)
	}
	if full.Total.TotalTokens != 400 || full.Total.UnitCount != 2 {
		t.Fatalf("full usage = %+v, want 400 tokens / 2 units", full.Total)
	}

	// Slice usage via CLI --since-rewind --json.
	code, stdout, stderr = cliCall(cfg, "wf", "usage", "--since-rewind", "--json", "--state-dir", state, "--workspace", ws, "--run-id", string(fork))
	if code != 0 {
		t.Fatalf("usage --since-rewind = %d stderr=%s", code, stderr)
	}
	var sliced wf.UsageReport
	if err := json.Unmarshal([]byte(stdout), &sliced); err != nil {
		t.Fatal(err)
	}
	if sliced.Total.TotalTokens != 300 || sliced.Total.UnitCount != 1 {
		t.Fatalf("sliced usage = %+v, want 300 tokens / 1 unit", sliced.Total)
	}

	// Full usage must remain 400 (SQLite cache not polluted by UsageSince).
	fullAfter, err := e.Usage(fork)
	if err != nil {
		t.Fatal(err)
	}
	if fullAfter.Total.TotalTokens != 400 || fullAfter.Total.UnitCount != 2 {
		t.Fatalf("full usage after slice = %+v, want 400 / 2", fullAfter.Total)
	}
}

func TestLegacyRewoundDataFold(t *testing.T) {
	legacy := `{"From":"r1","Seq":5,"State":"sdA"}`
	var d wf.RewoundData
	if err := json.Unmarshal([]byte(legacy), &d); err != nil {
		t.Fatal(err)
	}
	if d.HaltBeforeSet || d.HaltBefore != nil || d.Params != nil || d.ParamPaths != nil {
		t.Fatalf("legacy decode populated new fields: %+v", d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HaltBefore", "HaltBeforeSet", "Params", "ParamPaths"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("legacy RewoundData marshaled unexpected key %q: %s", key, raw)
		}
	}
}
