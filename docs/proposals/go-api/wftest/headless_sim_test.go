package wftest_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type hsAsk struct{}
type hsNative struct{}
type hsOut struct {
	OK bool `json:"ok"`
}
type hsDone struct{}

func TestSimWithHeadlessSingleShotAndSharedPrompt(t *testing.T) {
	assets := t.TempDir()
	tmpl := "{{#shared}}\n# Role\n\nReview the diff.\n\n{{@contract form=types}}\n\n{{diff}}\n{{/shared}}\nCheck lane {{lane}}.\n"
	if err := os.WriteFile(filepath.Join(assets, "review.tmpl.md"), []byte(tmpl), 0o600); err != nil {
		t.Fatal(err)
	}

	d := wf.New("headless-sim").Version(1)
	review := wf.NewAgent[hsAsk, hsOut](d)
	native := wf.NewAgent[hsNative, hsOut](d)
	done := wf.NewTerminal[hsDone](d, wf.Success)

	toNative := review.To(native, "reviewed")
	review.Spec(wf.PromptTemplate("{assets}/review.tmpl.md",
		wf.Untrusted("diff", wf.Bound("diff", "diff --git a/x b/x")),
		wf.Label("lane", wf.Bound("lane", "correctness")),
	), wf.Retry[hsAsk](wf.Const(1), toNative))
	review.Route(func(hsOut, wf.Ctx) wf.Edge[hsAsk] { return toNative }, toNative)
	review.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("claude")))

	toDone := native.To(done, "finished")
	native.Spec(wf.PromptText("Summarize the review."), wf.Retry[hsNative](wf.Const(1), toDone))
	native.Route(func(hsOut, wf.Ctx) wf.Edge[hsNative] { return toDone }, toDone)
	d.Assets(assets)

	hl := wftest.NewFakeHeadless()
	tr := wftest.New(d,
		wftest.WithTB(t),
		wftest.Cap(2),
		wftest.WithHeadless("codex", hl),
	).Run(
		wftest.Submit(review, hsOut{OK: true}),
		wftest.Submit(native, hsOut{OK: true}),
	)

	wftest.AssertRoute(t, tr, "hsAsk", "hsNative", "hsDone")
	if tr.Terminal() != "hsDone" {
		t.Fatalf("terminal = %q, want hsDone", tr.Terminal())
	}
	launches := tr.HeadlessLaunches()
	if len(launches) != 1 {
		t.Fatalf("headless launches = %d, want 1 (only cross-harness unit)", len(launches))
	}
	if len(hl.Launches()) != 1 {
		t.Fatalf("FakeHeadless.Launches = %d, want 1", len(hl.Launches()))
	}
	l := launches[0]
	sysIdx := slices.Index(l.Argv, "--append-system-prompt-file")
	if sysIdx < 0 || sysIdx+1 >= len(l.Argv) {
		t.Fatalf("expected --append-system-prompt-file in argv: %q", l.Argv)
	}
	sysBytes, err := os.ReadFile(l.Argv[sysIdx+1])
	if err != nil {
		t.Fatalf("read system prompt file: %v", err)
	}
	if !strings.Contains(string(sysBytes), "# Role\n\nReview the diff.") || strings.Contains(string(sysBytes), "diff --git") {
		t.Errorf("unexpected system prompt:\n%s", sysBytes)
	}
	if !strings.Contains(l.Brief, "Check lane `correctness`.") || !strings.Contains(l.Brief, "## Task Data") || strings.Contains(l.Brief, "# Role") {
		t.Errorf("unexpected non-shared brief:\n%s", l.Brief)
	}
}

func TestSimWithHeadlessNilStubAndFaultInjection(t *testing.T) {
	d := wf.New("headless-nil").Version(1)
	a := wf.NewAgent[hsAsk, hsOut](d)
	done := wf.NewTerminal[hsDone](d, wf.Success)
	next := a.To(done, "ok")
	a.Spec(wf.PromptText("Do the task."), wf.Retry[hsAsk](wf.Const(1), next))
	a.Route(func(hsOut, wf.Ctx) wf.Edge[hsAsk] { return next }, next)
	a.Dispatch(wf.ModelTier(wf.TierLight), wf.OnFamily(wf.FamilyNamed("claude")))

	// Passing nil uses a default FakeHeadless whose launches appear on Trace.
	tr := wftest.New(d,
		wftest.WithTB(t),
		wftest.Cap(1),
		wftest.WithHeadless("codex", nil),
	).Run(wftest.Submit(a, hsOut{OK: true}))
	if tr.Terminal() != "hsDone" || len(tr.HeadlessLaunches()) != 1 {
		t.Fatalf("terminal=%q launches=%d, want hsDone and 1", tr.Terminal(), len(tr.HeadlessLaunches()))
	}

	// FakeHeadless.SetStartError surfaces spawn failures cleanly.
	hl := wftest.NewFakeHeadless()
	hl.SetStartError(errors.New("synthetic start failure"))
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		wftest.New(d, wftest.Cap(1), wftest.WithHeadless("codex", hl)).Run(wftest.Submit(a, hsOut{OK: true}))
	}()
	if panicked == nil || !strings.Contains(panicked.(string), "synthetic start failure") {
		t.Fatalf("expected start error panic, got %v", panicked)
	}
}
