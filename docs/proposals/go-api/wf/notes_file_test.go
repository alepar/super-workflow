package wf_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type (
	nfWork   struct{}
	nfReview struct{}
	nfMap    struct{}
	nfGraph  struct{}
	nfDone   struct{}
	nfStop   struct{}

	nfOut struct {
		Summary string `json:"summary"`
		Return  bool   `json:"return,omitempty"`
	}
)

// fetchPromptBody starts the unit and returns its full rendered prompt body
// (not the file-delivery wrapper page).
func fetchPromptBody(t *testing.T, h *harness, run wf.RunID, ins wf.Instruction, agent string) string {
	t.Helper()
	if err := h.e.Started(run, ins.Name, claim(agent)); err != nil {
		t.Fatal(err)
	}
	pf, err := h.e.(*wf.Engine).PromptFetch(run, ins.Name, "")
	if err != nil {
		t.Fatal(err)
	}
	return pf.Prompt
}

// extractNotesPath pulls the path from the rendered Scratch Notes block.
func extractNotesPath(t *testing.T, prompt string) string {
	t.Helper()
	const prefix = "Notes file (optional, persists across retries of this step): "
	_, rest, ok := strings.Cut(prompt, prefix)
	if !ok {
		t.Fatalf("prompt missing notes file line:\n%s", prompt)
	}
	line, _, _ := strings.Cut(rest, "\n")
	if line == "" {
		t.Fatalf("empty notes file path in prompt:\n%s", prompt)
	}
	return line
}

func TestNotesFileLintHashInspectAndCompositeRejection(t *testing.T) {
	t.Parallel()

	buildDef := func(opts ...wf.DispatchOption) *wf.Def {
		d := wf.New("nf-lint")
		a := wf.NewAgent[nfWork, nfOut](d)
		done := wf.NewTerminal[nfDone](d, wf.Success)
		stop := wf.NewTerminal[nfStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)
		a.Spec(wf.PromptText("do work"), wf.Retry[nfWork](wf.Const(2), a.To(stop, "x")))
		if len(opts) > 0 {
			a.Dispatch(opts...)
		}
		a.Then(a.To(done, "ok"))
		return d
	}

	// Def.Hash() invariance when omitted, and hash/Inspect/Render visibility when set.
	base := buildDef()
	same := buildDef()
	withNotes := buildDef(wf.NotesFile("checkpoint.md"))
	withNested := buildDef(wf.NotesFile("sub/progress.md"))
	if base.Hash() != same.Hash() {
		t.Fatalf("baseline Def.Hash drifted: %s vs %s", base.Hash(), same.Hash())
	}
	if base.Hash() == withNotes.Hash() {
		t.Fatalf("NotesFile must change Def.Hash (%s)", base.Hash())
	}
	if ps := withNotes.Lint(); len(ps) != 0 {
		t.Fatalf("valid NotesFile lint problems = %v", ps)
	}
	if ps := withNested.Lint(); len(ps) != 0 {
		t.Fatalf("valid nested NotesFile lint problems = %v", ps)
	}
	if got := wf.Inspect(withNotes).States[0].Dispatch; got != `notes-file="checkpoint.md"` {
		t.Fatalf("StateView.Dispatch = %q, want notes-file=\"checkpoint.md\"", got)
	}
	if rendered := withNotes.Render(); !strings.Contains(rendered, `dispatch: notes-file="checkpoint.md"`) {
		t.Fatalf("Render missing notes-file dispatch:\n%s", rendered)
	}

	// Invalid names must all fail RuleDispatchHint.
	invalid := []string{
		"",
		".",
		"..",
		"../escape.md",
		"a/../b.md",
		"a/./b.md",
		"/abs/notes.md",
		`sub\notes.md`,
		"a//b.md",
		"notes.md/",
		" leading.md",
		"trailing.md ",
		"bad\nname.md",
		"bad\x00name.md",
	}
	for _, name := range invalid {
		d := buildDef(wf.NotesFile(name))
		if !hasProblemRule(d.Lint(), wf.RuleDispatchHint) {
			t.Errorf("NotesFile(%q) did not trigger RuleDispatchHint: %v", name, d.Lint())
		}
	}

	// Duplicate NotesFile fails RuleDispatchHint.
	dup := buildDef(wf.NotesFile("a.md"), wf.NotesFile("b.md"))
	if !hasProblemRule(dup.Lint(), wf.RuleDispatchHint) {
		t.Errorf("duplicate NotesFile did not trigger RuleDispatchHint: %v", dup.Lint())
	}

	// Rejected on Map.Dispatch and SpawnGraph.Dispatch.
	mkChild := func(name string) wf.Child[string, nfOut] {
		cd := wf.New(name)
		a := wf.NewAgent[nfWork, nfOut](cd)
		okT := wf.NewTerminal[nfDone](cd, wf.Success)
		stopT := wf.NewTerminal[nfStop](cd, wf.Stopped)
		cd.OnFailure(wf.Blocked, stopT)
		cd.OnFailure(wf.Unavailable, stopT)
		a.Spec(wf.PromptText("child"), wf.Retry[nfWork](wf.Const(1), a.To(stopT, "x")))
		a.Then(a.To(okT, "ok"))
		wf.Yield(okT, func(wf.Ctx) nfOut { return nfOut{Summary: "ok"} })
		wf.Yield(stopT, func(wf.Ctx) nfOut { return nfOut{} })
		return wf.Typed[string, nfOut](cd)
	}
	dm := wf.New("nf-map-reject")
	m := wf.NewMap[nfMap](dm, wf.FromValues("a"), func(s string) string { return s }, mkChild("nf-mc"))
	mdone := wf.NewTerminal[nfDone](dm, wf.Success)
	mstop := wf.NewTerminal[nfStop](dm, wf.Stopped)
	dm.OnFailure(wf.Blocked, mstop)
	dm.OnFailure(wf.Unavailable, mstop)
	m.Dispatch(wf.NotesFile("bad.md"))
	m.Join(wf.AllSettled(), m.To(mdone, "ok"), m.To(mstop, "stop"))
	if !hasProblemRule(dm.Lint(), wf.RuleDispatchHint) {
		t.Errorf("Map.Dispatch(NotesFile) did not trigger RuleDispatchHint: %v", dm.Lint())
	}

	dg := wf.New("nf-graph-reject")
	g := wf.NewSpawnGraph[nfGraph](dg, func(wf.Ctx) (wf.GraphSpec, error) {
		return wf.GraphSpec{Nodes: []wf.NodeSpec{{ID: "n1", Template: "t1", Input: "a"}}}, nil
	})
	g.Template("t1", mkChild("nf-gc").Def())
	g.Bounds(wf.GraphBounds{MaxNodes: 2, MaxDepth: 1})
	gdone := wf.NewTerminal[nfDone](dg, wf.Success)
	gstop := wf.NewTerminal[nfStop](dg, wf.Stopped)
	dg.OnFailure(wf.Blocked, gstop)
	dg.OnFailure(wf.Unavailable, gstop)
	g.Dispatch(wf.NotesFile("bad.md"))
	g.Join(wf.AllSettled(), g.To(gdone, "ok"), g.To(gstop, "stop"))
	if !hasProblemRule(dg.Lint(), wf.RuleDispatchHint) {
		t.Errorf("SpawnGraph.Dispatch(NotesFile) did not trigger RuleDispatchHint: %v", dg.Lint())
	}
}

func TestNotesFileStabilityRetriesPreamblesSandboxAndArtifactsExclusion(t *testing.T) {
	d := wf.New("nf-lifecycle")
	work := wf.NewAgent[nfWork, nfOut](d)
	done := wf.NewTerminal[nfDone](d, wf.Success)
	stop := wf.NewTerminal[nfStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	work.Spec(wf.PromptText("Inspect the codebase."), wf.Retry[nfWork](wf.Const(4), work.To(stop, "x")))
	work.Dispatch(wf.NotesFile("sub/notes.md"))
	work.Then(work.To(done, "ok"))

	state, ws := t.TempDir(), t.TempDir()
	runDir := func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) }
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Workspace: ws,
		StateRoot: state,
		RunDir:    runDir,
	})
	run, u1 := handOneUnit(t, h, d)
	p1Text := fetchPromptBody(t, h, run, u1, "a1")
	p1 := extractNotesPath(t, p1Text)

	// Path must live under StateDir/<runDir>/scratch/notes/ (writable in read-only sandboxes), NOT workspace.
	wantRoot := filepath.Join(runDir(run), "scratch", "notes") + string(filepath.Separator)
	if !strings.HasPrefix(p1, wantRoot) {
		t.Fatalf("notes path %q not under %q", p1, wantRoot)
	}
	if strings.HasPrefix(p1, ws) {
		t.Fatalf("notes path %q must not live inside workspace %q", p1, ws)
	}
	if fi, err := os.Stat(filepath.Dir(p1)); err != nil || !fi.IsDir() {
		t.Fatalf("notes parent dir %q was not created: %v", filepath.Dir(p1), err)
	}
	// First attempt should NOT mention partial work from an earlier attempt.
	if strings.Contains(p1Text, "was lost while running") || strings.Contains(p1Text, "may already hold partial work") {
		t.Fatalf("attempt 1 prompt should not have retry preamble:\n%s", p1Text)
	}

	// Simulate worker writing partial checkpoint notes before being lost.
	if err := os.WriteFile(p1, []byte("checkpoint: 3/5 files scanned\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Attempt 1 lost -> Attempt 2 must receive the EXACT same notes path, preserved line 1, and notes sentence!
	h.now = h.now.Add(time.Minute)
	u2 := loseRunning(t, h, run, u1)
	p2Text := fetchPromptBody(t, h, run, u2, "a2")
	p2 := extractNotesPath(t, p2Text)
	if p2 != p1 {
		t.Fatalf("notes path changed across AttemptLost: %q vs %q", p2, p1)
	}
	body2 := afterRules(t, p2Text)
	line1, rest2, _ := strings.Cut(body2, "\n")
	wantLine1Prefix := "this is unit " + u2.Name + "; the attempt before it, unit " + u1.Name + ", was lost while running; its workspace "
	if !strings.HasPrefix(line1, wantLine1Prefix) || !strings.HasSuffix(line1, " may hold partial work") {
		t.Fatalf("lost-attempt line 1 drifted: %q", line1)
	}
	line2, _, _ := strings.Cut(rest2, "\n")
	if line2 != "Check "+p1+" for any partial work from the lost attempt." {
		t.Fatalf("lost-attempt line 2 = %q, want notes check sentence naming %s", line2, p1)
	}
	if got, err := os.ReadFile(p2); err != nil || string(got) != "checkpoint: 3/5 files scanned\n" {
		t.Fatalf("notes file content lost across retry: %q, %v", got, err)
	}

	// Attempt 2 fails transient -> Attempt 3 keeps exact same notes path AND gets non-predecessor retry preamble!
	if _, err := h.e.(*wf.Engine).FailedAs(run, u2.Name, "transient error", wf.FailTransient); err != nil {
		t.Fatal(err)
	}
	ins3 := h.handOut(run, 1)
	if len(ins3) != 1 || ins3[0].Attempt != 3 {
		t.Fatalf("HandOut 3 = %+v", ins3)
	}
	p3Text := fetchPromptBody(t, h, run, ins3[0], "a3")
	p3 := extractNotesPath(t, p3Text)
	if p3 != p1 {
		t.Fatalf("notes path changed across transient retry: %q vs %q", p3, p1)
	}
	if !strings.Contains(p3Text, "This is attempt 3 of this step; "+p1+" may already hold partial work from an earlier attempt.") {
		t.Fatalf("attempt 3 transient retry missing notes preamble:\n%s", p3Text)
	}

	// Verify PromptHash is invariant to notes file contents!
	pfBefore, err := h.e.(*wf.Engine).PromptFetch(run, ins3[0].Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p3, []byte("completely different notes content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pfAfter, err := h.e.(*wf.Engine).PromptFetch(run, ins3[0].Name, "")
	if err != nil {
		t.Fatal(err)
	}
	if pfBefore.PromptHash != pfAfter.PromptHash || pfBefore.PromptShapeHash != pfAfter.PromptShapeHash {
		t.Fatalf("PromptHash drifted after editing notes file: (%s,%s) vs (%s,%s)",
			pfBefore.PromptHash, pfBefore.PromptShapeHash, pfAfter.PromptHash, pfAfter.PromptShapeHash)
	}

	// Done succeeds and NEVER adds the notes file to SubmittedData.Artifacts.
	res, err := h.e.(*wf.Engine).Done(run, ins3[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"done"}`)})
	if err != nil || res.Class != wf.Accepted {
		t.Fatalf("Done = %+v, %v", res, err)
	}
	for _, r := range h.kind(run, wf.JournalSubmitted) {
		var sd wf.SubmittedData
		if err := json.Unmarshal(r.Data, &sd); err != nil {
			t.Fatal(err)
		}
		if len(sd.Artifacts) != 0 {
			t.Fatalf("SubmittedData.Artifacts must not contain NotesFile: %+v", sd.Artifacts)
		}
	}
}

func TestNotesFileOptionalOnDoneAndDistinctAcrossStatesMapAndSendBack(t *testing.T) {
	// 1. State A (NotesFile) -> State B (NotesFile) with SendBack to A:
	//    - A visit 1 != B visit 1 != A visit 2
	//    - Done succeeds without ever creating the notes file!
	d := wf.New("nf-distinct")
	a := wf.NewAgent[nfWork, nfOut](d)
	b := wf.NewAgent[nfReview, nfOut](d)
	done := wf.NewTerminal[nfDone](d, wf.Success)
	stop := wf.NewTerminal[nfStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	a.Spec(wf.PromptText("step A"), wf.Retry[nfWork](wf.Const(2), a.To(stop, "x")))
	a.Dispatch(wf.NotesFile("notes.md"))
	a.Then(a.To(b, "toB"))

	b.Spec(wf.PromptText("step B"), wf.Retry[nfReview](wf.Const(2), b.To(stop, "x")))
	b.Dispatch(wf.NotesFile("notes.md"))
	toDone := b.To(done, "done")
	sendBack := b.SendBack(a, "revise", func(nfOut) []string { return []string{"needs another pass"} }, wf.Const(2), b.To(stop, "exhausted"))
	b.Route(func(o nfOut, _ wf.Ctx) wf.Edge[nfReview] {
		if o.Return {
			return sendBack
		}
		return toDone
	}, toDone, sendBack)

	state, ws := t.TempDir(), t.TempDir()
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Workspace: ws,
		StateRoot: state,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	})
	run, uA1 := handOneUnit(t, h, d)
	pA1 := extractNotesPath(t, fetchPromptBody(t, h, run, uA1, "a1"))
	// Submit WITHOUT writing pA1 (must not be refused).
	if res, err := h.e.(*wf.Engine).Done(run, uA1.Name, wf.Submission{Output: json.RawMessage(`{"summary":"v1"}`)}); err != nil || res.Class != wf.Accepted {
		t.Fatalf("Done A1 without writing notes = %+v, %v", res, err)
	}

	uB1 := h.handOut(run, 1)[0]
	pB1 := extractNotesPath(t, fetchPromptBody(t, h, run, uB1, "b1"))
	if pB1 == pA1 {
		t.Fatalf("distinct states shared notes path: %q", pA1)
	}
	if res, err := h.e.(*wf.Engine).Done(run, uB1.Name, wf.Submission{Output: json.RawMessage(`{"summary":"back","return":true}`)}); err != nil || res.Class != wf.Accepted {
		t.Fatalf("Done B1 sendback = %+v, %v", res, err)
	}

	uA2 := h.handOut(run, 1)[0]
	pA2 := extractNotesPath(t, fetchPromptBody(t, h, run, uA2, "a2"))
	if pA2 == pA1 || pA2 == pB1 {
		t.Fatalf("SendBack visit 2 collided with earlier notes path: A1=%q B1=%q A2=%q", pA1, pB1, pA2)
	}

	// 2. Map items declaring the same NotesFile name get distinct paths.
	cd := wf.New("nf-map-item")
	ma := wf.NewAgent[nfWork, nfOut](cd)
	mok := wf.NewTerminal[nfDone](cd, wf.Success)
	mstop := wf.NewTerminal[nfStop](cd, wf.Stopped)
	cd.OnFailure(wf.Blocked, mstop)
	cd.OnFailure(wf.Unavailable, mstop)
	ma.Spec(wf.PromptText("item work"), wf.Retry[nfWork](wf.Const(1), ma.To(mstop, "x")))
	ma.Dispatch(wf.NotesFile("notes.md"))
	ma.Then(ma.To(mok, "ok"))
	wf.Yield(mok, func(wf.Ctx) nfOut { return nfOut{Summary: "ok"} })
	wf.Yield(mstop, func(wf.Ctx) nfOut { return nfOut{} })

	md := wf.New("nf-map")
	mp := wf.NewMap[nfMap](md, wf.FromValues("one", "two"), func(s string) string { return s }, wf.Typed[string, nfOut](cd))
	mdone := wf.NewTerminal[nfDone](md, wf.Success)
	mfstop := wf.NewTerminal[nfStop](md, wf.Stopped)
	md.OnFailure(wf.Blocked, mfstop)
	md.OnFailure(wf.Unavailable, mfstop)
	mp.Join(wf.AllSettled(), mp.To(mdone, "ok"), mp.To(mfstop, "stop"))

	mState, mWs := t.TempDir(), t.TempDir()
	mh := newHarnessOpts(t, md, nil, wf.EngineOptions{
		Workspace: mWs,
		StateRoot: mState,
		RunDir:    func(r wf.RunID) string { return filepath.Join(mState, "runs", string(r)) },
	})
	mRun := mh.run(md, nil)
	mIns := mh.handOut(mRun, 2)
	if len(mIns) != 2 {
		t.Fatalf("map HandOut = %+v", mIns)
	}
	pm1 := extractNotesPath(t, fetchPromptBody(t, mh, mRun, mIns[0], "m1"))
	pm2 := extractNotesPath(t, fetchPromptBody(t, mh, mRun, mIns[1], "m2"))
	if pm1 == pm2 {
		t.Fatalf("distinct Map children shared notes path: %q", pm1)
	}
}

func TestLostAttemptPreambleForAllocatedArtifactsAndTypedTemplates(t *testing.T) {
	t.Run("optional_allocated_artifact_without_notes_file", func(t *testing.T) {
		d := wf.New("alloc-opt-preamble")
		work := wf.NewAgent[nfWork, nfOut](d)
		done := wf.NewTerminal[nfDone](d, wf.Success)
		stop := wf.NewTerminal[nfStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		wf.NewArtifact[string](work, "findings.md").Optional()
		work.Spec(wf.PromptText("Audit files."), wf.Retry[nfWork](wf.Const(2), work.To(stop, "x")))
		work.Then(work.To(done, "ok"))

		state, ws := t.TempDir(), t.TempDir()
		h := newHarnessOpts(t, d, nil, wf.EngineOptions{
			Workspace: ws,
			StateRoot: state,
			RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		})
		run, u1 := handOneUnit(t, h, d)
		_ = fetchPromptBody(t, h, run, u1, "a1")
		h.now = h.now.Add(time.Minute)
		u2 := loseRunning(t, h, run, u1)
		body2 := afterRules(t, fetchPromptBody(t, h, run, u2, "a2"))
		line1, rest2, _ := strings.Cut(body2, "\n")
		wantPrefix := "this is unit " + u2.Name + "; the attempt before it, unit " + u1.Name + ", was lost while running; its workspace "
		if !strings.HasPrefix(line1, wantPrefix) || !strings.HasSuffix(line1, " may hold partial work") {
			t.Fatalf("line 1 = %q", line1)
		}
		line2, _, _ := strings.Cut(rest2, "\n")
		if line2 != "Check the allocated artifact paths below for any partial work from the lost attempt." {
			t.Fatalf("line 2 = %q", line2)
		}
	})

	t.Run("typed_template_with_both_notes_file_and_optional_artifact", func(t *testing.T) {
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "work.tmpl.md"), []byte("Inspect carefully.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New("tmpl-notes-and-alloc")
		work := wf.NewAgent[nfWork, nfOut](d)
		done := wf.NewTerminal[nfDone](d, wf.Success)
		stop := wf.NewTerminal[nfStop](d, wf.Stopped)
		d.OnFailure(wf.Blocked, stop)
		d.OnFailure(wf.Unavailable, stop)

		wf.NewArtifact[string](work, "report.md").Optional()
		work.Spec(wf.PromptTemplate("{assets}/work.tmpl.md"), wf.Retry[nfWork](wf.Const(2), work.To(stop, "x")))
		work.Dispatch(wf.NotesFile("scratch.md"))
		work.Then(work.To(done, "ok"))
		d.Assets(assets)

		state, ws := t.TempDir(), t.TempDir()
		h := newHarnessOpts(t, d, nil, wf.EngineOptions{
			Workspace: ws,
			StateRoot: state,
			RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
		})
		run, u1 := handOneUnit(t, h, d)
		p1Text := fetchPromptBody(t, h, run, u1, "a1")
		p1 := extractNotesPath(t, p1Text)
		if !strings.Contains(p1Text, "## Artifacts") || !strings.Contains(p1Text, "## Scratch Notes") {
			t.Fatalf("typed template missing Artifacts or Scratch Notes block:\n%s", p1Text)
		}
		if strings.Index(p1Text, "## Artifacts") > strings.Index(p1Text, "## Scratch Notes") {
			t.Fatalf("expected ## Scratch Notes after ## Artifacts:\n%s", p1Text)
		}

		h.now = h.now.Add(time.Minute)
		u2 := loseRunning(t, h, run, u1)
		body2 := afterRules(t, fetchPromptBody(t, h, run, u2, "a2"))
		line1, rest2, _ := strings.Cut(body2, "\n")
		wantPrefix := "this is unit " + u2.Name + "; the attempt before it, unit " + u1.Name + ", was lost while running; its workspace "
		if !strings.HasPrefix(line1, wantPrefix) || !strings.HasSuffix(line1, " may hold partial work") {
			t.Fatalf("line 1 = %q", line1)
		}
		line2, _, _ := strings.Cut(rest2, "\n")
		wantLine2 := "Check " + p1 + " and the allocated artifact paths below for any partial work from the lost attempt."
		if line2 != wantLine2 {
			t.Fatalf("line 2 = %q, want %q", line2, wantLine2)
		}
	})
}

func TestNotesFileForkIsolation(t *testing.T) {
	d := wf.New("nf-fork")
	a := wf.NewAgent[nfWork, nfOut](d)
	b := wf.NewAgent[nfReview, nfOut](d)
	done := wf.NewTerminal[nfDone](d, wf.Success)
	stop := wf.NewTerminal[nfStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	a.Spec(wf.PromptText("step A"), wf.Retry[nfWork](wf.Const(1), a.To(stop, "x")))
	a.Dispatch(wf.NotesFile("notes.md"))
	a.Then(a.To(b, "next"))

	b.Spec(wf.PromptText("step B"), wf.Retry[nfReview](wf.Const(1), b.To(stop, "x")))
	b.Dispatch(wf.NotesFile("notes.md"))
	b.Then(b.To(done, "done"))

	ws, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "data"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg := wf.NewAdapters()
	if err := reg.Register(&snapshotRuntime{}); err != nil {
		t.Fatal(err)
	}
	e := wf.NewEngine(wf.FileJournal(state), reg, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: ws,
		StateRoot: state,
		Snapshots: true,
		RunDir:    func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) },
	}).(*wf.Engine)

	run, err := e.Run(d, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	insA, err := e.HandOut(run, 1)
	if err != nil || len(insA) != 1 {
		t.Fatalf("HandOut A = %+v, %v", insA, err)
	}
	if err := e.Started(run, insA[0].Name, claim("a1")); err != nil {
		t.Fatal(err)
	}
	pAFetch, err := e.PromptFetch(run, insA[0].Name, "")
	if err != nil {
		t.Fatal(err)
	}
	srcNotesA := extractNotesPath(t, pAFetch.Prompt)
	if err := os.WriteFile(srcNotesA, []byte("source-run secret notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Done(run, insA[0].Name, wf.Submission{Output: json.RawMessage(`{"summary":"a"}`)}); err != nil {
		t.Fatal(err)
	}
	insB, err := e.HandOut(run, 1)
	if err != nil || len(insB) != 1 {
		t.Fatalf("HandOut B = %+v, %v", insB, err)
	}
	if err := e.Started(run, insB[0].Name, claim("b1")); err != nil {
		t.Fatal(err)
	}
	pBFetch, err := e.PromptFetch(run, insB[0].Name, "")
	if err != nil {
		t.Fatal(err)
	}
	srcNotesB := extractNotesPath(t, pBFetch.Prompt)
	if err := os.WriteFile(srcNotesB, []byte("source-run B notes"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fork the run from nfReview's snapshot and verify B's notes path is under the forked RunDir and NOT copied from source!
	recs, err := wf.ReadJournal(state, run)
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	for _, r := range recs {
		if r.Kind == wf.JournalWorldSnapshot && r.State == "nfReview" {
			seq = r.Seq
		}
	}
	if seq == 0 {
		t.Fatalf("no snapshot recorded for nfReview")
	}
	fork, err := e.ForkSnapshot(run, seq, filepath.Join(t.TempDir(), "fork"))
	if err != nil {
		t.Fatalf("ForkSnapshot: %v", err)
	}
	fe := wf.NewEngine(wf.FileJournal(fork.StateDir), reg, wf.EngineOptions{
		Defs:      []*wf.Def{d},
		Workspace: fork.Workspace,
		StateRoot: fork.StateDir,
		Snapshots: true,
		RunDir:    func(r wf.RunID) string { return filepath.Join(fork.StateDir, "runs", string(r)) },
	}).(*wf.Engine)
	fIns, err := fe.HandOut(run, 1)
	if err != nil || len(fIns) != 1 {
		t.Fatalf("fork HandOut = %+v, %v", fIns, err)
	}
	if err := fe.Started(run, fIns[0].Name, claim("fb1")); err != nil {
		t.Fatal(err)
	}
	fPrompt, err := fe.PromptFetch(run, fIns[0].Name, "")
	if err != nil {
		t.Fatal(err)
	}
	forkNotesB := extractNotesPath(t, fPrompt.Prompt)
	wantForkRoot := filepath.Join(fork.StateDir, "runs", string(run), "scratch", "notes") + string(filepath.Separator)
	if !strings.HasPrefix(forkNotesB, wantForkRoot) {
		t.Fatalf("fork notes path %q not under fork dir %q", forkNotesB, wantForkRoot)
	}
	if forkNotesB == srcNotesB {
		t.Fatalf("fork reused source notes path %q", srcNotesB)
	}
	if _, err := os.Stat(forkNotesB); !os.IsNotExist(err) {
		t.Fatalf("fork must not copy source notes file; stat err = %v", err)
	}
}

func TestNotesFileReplayDeterminism(t *testing.T) {
	d := wf.New("nf-replay")
	work := wf.NewAgent[nfWork, nfOut](d)
	done := wf.NewTerminal[nfDone](d, wf.Success)
	stop := wf.NewTerminal[nfStop](d, wf.Stopped)
	d.OnFailure(wf.Blocked, stop)
	d.OnFailure(wf.Unavailable, stop)

	work.Spec(wf.PromptText("Inspect the codebase."), wf.Retry[nfWork](wf.Const(2), work.To(stop, "x")))
	work.Dispatch(wf.NotesFile("checkpoint.md"))
	work.Then(work.To(done, "ok"))

	state, ws := t.TempDir(), t.TempDir()
	runDir := func(r wf.RunID) string { return filepath.Join(state, "runs", string(r)) }
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Workspace: ws,
		StateRoot: state,
		RunDir:    runDir,
	})
	run, u1 := handOneUnit(t, h, d)
	p1 := extractNotesPath(t, fetchPromptBody(t, h, run, u1, "a1"))
	if err := os.WriteFile(p1, []byte("runtime scratch text\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.(*wf.Engine).Done(run, u1.Name, wf.Submission{Output: json.RawMessage(`{"summary":"ok"}`)}); err != nil {
		t.Fatal(err)
	}
	rep, err := wf.Replay(h.records(run), d, runDir(run))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(rep.Stale) != 0 || len(rep.Differences) != 0 || rep.Stop.Kind != "ended" {
		t.Fatalf("Replay = %+v, want Stale=0 Differences=0 Stop.Kind=ended", rep)
	}
}
