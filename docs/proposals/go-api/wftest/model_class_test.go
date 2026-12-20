package wftest_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wftest"
)

type (
	mcStepA struct{}
	mcStepB struct{}
	mcDone  struct{}
	mcFail  struct{}
	mcOut   struct {
		OK bool `json:"ok"`
	}
)

const mcTemplateSrc = `Base instructions.

{{#if MODEL_CLASS is compact}}
COMPACT_GUIDANCE_ACTIVE
{{else}}
STANDARD_OR_FRONTIER_GUIDANCE_ACTIVE
{{/if}}
`

func buildModelClassSimDef(t *testing.T, name string, tiered bool) *wf.Def {
	t.Helper()
	assets := t.TempDir()
	if err := os.WriteFile(filepath.Join(assets, "step.tmpl.md"), []byte(mcTemplateSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	d := wf.New(name)
	d.Assets(assets)
	a := wf.NewAgent[mcStepA, mcOut](d)
	done := wf.NewTerminal[mcDone](d, wf.Success)
	fail := wf.NewTerminal[mcFail](d, wf.Stopped)
	d.OnFailure(wf.Blocked, fail)
	a.Spec(
		wf.PromptTemplate("{assets}/step.tmpl.md", wf.ModelClass()),
		wf.Retry[mcStepA](wf.Const(1), a.To(fail, "exhausted")),
	)
	if tiered {
		a.Dispatch(wf.ModelTier(wf.TierStrong))
	}
	a.Then(a.To(done, "ok"))
	return d
}

func issuedRecords(t *testing.T, tr *wftest.Trace) []wf.InstructionIssuedData {
	t.Helper()
	var out []wf.InstructionIssuedData
	for _, r := range tr.Journal() {
		if r.Kind != wf.JournalInstructionIssued {
			continue
		}
		var d wf.InstructionIssuedData
		if err := json.Unmarshal(r.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestWithModelClassWavePlay(t *testing.T) {
	for _, tiered := range []bool{false, true} {
		label := "untiered"
		if tiered {
			label = "tiered"
		}
		t.Run(label, func(t *testing.T) {
			d := buildModelClassSimDef(t, "wftest-mc-"+label, tiered)

			trCompact := wftest.New(d,
				wftest.WithTB(t),
				wftest.WithModelClass(harness.ModelClassCompact),
			).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))
			issC := issuedRecords(t, trCompact)
			if len(issC) != 1 {
				t.Fatalf("compact issued = %d, want 1", len(issC))
			}
			if issC[0].ModelClass != harness.ModelClassCompact || issC[0].Inputs["MODEL_CLASS"] != harness.ModelClassCompact {
				t.Fatalf("compact issued class = %q / input = %q, want compact", issC[0].ModelClass, issC[0].Inputs["MODEL_CLASS"])
			}
			if !strings.Contains(issC[0].Prompt, "COMPACT_GUIDANCE_ACTIVE") || strings.Contains(issC[0].Prompt, "STANDARD_OR_FRONTIER_GUIDANCE_ACTIVE") {
				t.Fatalf("compact prompt did not take compact branch:\n%s", issC[0].Prompt)
			}

			trFrontier := wftest.New(d,
				wftest.WithTB(t),
				wftest.WithModelClass(harness.ModelClassFrontier),
			).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))
			issF := issuedRecords(t, trFrontier)
			if len(issF) != 1 {
				t.Fatalf("frontier issued = %d, want 1", len(issF))
			}
			if issF[0].ModelClass != harness.ModelClassFrontier || issF[0].Inputs["MODEL_CLASS"] != harness.ModelClassFrontier {
				t.Fatalf("frontier issued class = %q / input = %q, want frontier", issF[0].ModelClass, issF[0].Inputs["MODEL_CLASS"])
			}
			if !strings.Contains(issF[0].Prompt, "STANDARD_OR_FRONTIER_GUIDANCE_ACTIVE") || strings.Contains(issF[0].Prompt, "COMPACT_GUIDANCE_ACTIVE") {
				t.Fatalf("frontier prompt did not take non-compact branch:\n%s", issF[0].Prompt)
			}
		})
	}
}

func TestWithHarnessAndModelMapWavePlay(t *testing.T) {
	t.Run("claude modelMap all=haiku remaps TierStrong to compact", func(t *testing.T) {
		d := buildModelClassSimDef(t, "wftest-claude-map", true)
		tr := wftest.New(d,
			wftest.WithTB(t),
			wftest.WithHarness("claude"),
			wftest.WithModelMap(map[string]string{"all": "haiku"}),
		).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))

		iss := issuedRecords(t, tr)
		if len(iss) != 1 {
			t.Fatalf("issued = %d, want 1", len(iss))
		}
		if iss[0].Dispatch.Model != "haiku" {
			t.Fatalf("Dispatch.Model = %q, want haiku", iss[0].Dispatch.Model)
		}
		if iss[0].ModelClass != harness.ModelClassCompact {
			t.Fatalf("ModelClass = %q, want compact", iss[0].ModelClass)
		}
		if !strings.Contains(iss[0].Prompt, "COMPACT_GUIDANCE_ACTIVE") {
			t.Fatalf("prompt missing COMPACT_GUIDANCE_ACTIVE:\n%s", iss[0].Prompt)
		}
	})

	t.Run("codex mixed tiers resolve compact then frontier in one run", func(t *testing.T) {
		assets := t.TempDir()
		if err := os.WriteFile(filepath.Join(assets, "step.tmpl.md"), []byte(mcTemplateSrc), 0o600); err != nil {
			t.Fatal(err)
		}
		d := wf.New("wftest-codex-mixed")
		d.Assets(assets)
		a := wf.NewAgent[mcStepA, mcOut](d)
		b := wf.NewAgent[mcStepB, mcOut](d)
		done := wf.NewTerminal[mcDone](d, wf.Success)
		fail := wf.NewTerminal[mcFail](d, wf.Stopped)
		d.OnFailure(wf.Blocked, fail)

		a.Spec(wf.PromptTemplate("{assets}/step.tmpl.md", wf.ModelClass()), wf.Retry[mcStepA](wf.Const(1), a.To(fail, "exhausted")))
		a.Dispatch(wf.ModelTier(wf.TierLight))
		a.Then(a.To(b, "next"))

		b.Spec(wf.PromptTemplate("{assets}/step.tmpl.md", wf.ModelClass()), wf.Retry[mcStepB](wf.Const(1), b.To(fail, "exhausted")))
		b.Dispatch(wf.ModelTier(wf.TierStrong))
		b.Then(b.To(done, "done"))

		tr := wftest.New(d,
			wftest.WithTB(t),
			wftest.WithHarness("codex"),
		).Run(
			wftest.Submit(a, mcOut{OK: true}),
			wftest.Submit(b, mcOut{OK: true}),
		)

		iss := issuedRecords(t, tr)
		if len(iss) != 2 {
			t.Fatalf("issued = %d, want 2", len(iss))
		}
		if iss[0].ModelClass != harness.ModelClassCompact || !strings.Contains(iss[0].Prompt, "COMPACT_GUIDANCE_ACTIVE") {
			t.Fatalf("step A class=%q prompt:\n%s", iss[0].ModelClass, iss[0].Prompt)
		}
		if iss[1].ModelClass != harness.ModelClassFrontier || !strings.Contains(iss[1].Prompt, "STANDARD_OR_FRONTIER_GUIDANCE_ACTIVE") {
			t.Fatalf("step B class=%q prompt:\n%s", iss[1].ModelClass, iss[1].Prompt)
		}
	})
}

func TestCapWithHarnessModelMapAndModelClass(t *testing.T) {
	extractCapFacts := func(t *testing.T, tr *wftest.Trace) (started wf.RunStartedData, hand wf.HandedOutData, pkt *wf.PromptPacket) {
		t.Helper()
		for _, r := range tr.Journal() {
			switch r.Kind {
			case wf.JournalRunStarted:
				if err := json.Unmarshal(r.Data, &started); err != nil {
					t.Fatal(err)
				}
			case wf.JournalHandedOut:
				if err := json.Unmarshal(r.Data, &hand); err != nil {
					t.Fatal(err)
				}
			case wf.JournalPromptFetched:
				var pf wf.PromptFetchedData
				if err := json.Unmarshal(r.Data, &pf); err != nil {
					t.Fatal(err)
				}
				if pf.Packet != nil {
					pkt = pf.Packet
				}
			}
		}
		return started, hand, pkt
	}

	t.Run("Cap + WithHarness + WithModelMap delivers compact prompt via PromptFetch and PagedPrompts", func(t *testing.T) {
		d := buildModelClassSimDef(t, "wftest-cap-map", true)

		// Non-paged Cap(2) (PromptFetch).
		tr := wftest.New(d,
			wftest.WithTB(t),
			wftest.Cap(2),
			wftest.WithHarness("claude"),
			wftest.WithModelMap(map[string]string{"all": "haiku"}),
		).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))

		started, hand, _ := extractCapFacts(t, tr)
		if started.Harness != "claude" {
			t.Fatalf("run_started.Harness = %q, want claude", started.Harness)
		}
		if hand.Spawn == nil || hand.Spawn.Model != "haiku" || hand.Spawn.ModelClass != harness.ModelClassCompact {
			t.Fatalf("handed out spawn = %+v, want Model=haiku ModelClass=compact", hand.Spawn)
		}

		// Paged Cap(2) verifies the delivered page text directly.
		trPaged := wftest.New(d,
			wftest.WithTB(t),
			wftest.Cap(2),
			wftest.PagedPrompts(),
			wftest.WithHarness("claude"),
			wftest.WithModelMap(map[string]string{"all": "haiku"}),
		).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))

		_, _, pkt := extractCapFacts(t, trPaged)
		if pkt == nil || !strings.Contains(strings.Join(pkt.Pages, "\n"), "COMPACT_GUIDANCE_ACTIVE") {
			t.Fatalf("paged prompt missing COMPACT_GUIDANCE_ACTIVE: %+v", pkt)
		}
	})

	t.Run("Cap + WithModelClass overrides class independently of harness and tier", func(t *testing.T) {
		d := buildModelClassSimDef(t, "wftest-cap-pin", true)
		tr := wftest.New(d,
			wftest.WithTB(t),
			wftest.Cap(2),
			wftest.PagedPrompts(),
			wftest.WithHarness("claude"),
			wftest.WithModelClass(harness.ModelClassCompact),
		).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))

		_, hand, pkt := extractCapFacts(t, tr)
		if hand.Spawn == nil || hand.Spawn.Model != "opus" || hand.Spawn.ModelClass != harness.ModelClassCompact {
			t.Fatalf("spawn = %+v, want Model=opus with pinned ModelClass=compact", hand.Spawn)
		}
		if pkt == nil || !strings.Contains(strings.Join(pkt.Pages, "\n"), "COMPACT_GUIDANCE_ACTIVE") {
			t.Fatalf("paged prompt missing COMPACT_GUIDANCE_ACTIVE: %+v", pkt)
		}
	})

	t.Run("WithHeadless sets deterministic run_started.Harness and honors explicit WithHarness", func(t *testing.T) {
		d := buildModelClassSimDef(t, "wftest-headless-harness", true)

		trDefault := wftest.New(d,
			wftest.WithTB(t),
			wftest.Cap(1),
			wftest.WithHeadless("codex", nil),
		).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))
		startedDefault, _, _ := extractCapFacts(t, trDefault)
		if startedDefault.Harness != "codex" {
			t.Fatalf("WithHeadless default run_started.Harness = %q, want codex", startedDefault.Harness)
		}

		trCross := wftest.New(d,
			wftest.WithTB(t),
			wftest.Cap(1),
			wftest.WithHarness("claude"),
			wftest.WithHeadless("codex", nil),
		).Run(wftest.SubmitAt("mcStepA", mcOut{OK: true}))
		startedCross, handCross, _ := extractCapFacts(t, trCross)
		if startedCross.Harness != "claude" {
			t.Fatalf("WithHarness+WithHeadless run_started.Harness = %q, want claude", startedCross.Harness)
		}
		if handCross.Spawn == nil || handCross.Spawn.ModelClass != harness.ModelClassFrontier {
			t.Fatalf("codex coordinator hand-out spawn = %+v, want frontier", handCross.Spawn)
		}
	})
}

func TestWithHarnessAndModelClassOptionValidationPanics(t *testing.T) {
	assertPanics := func(t *testing.T, what string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic for %s", what)
			}
		}()
		fn()
	}

	assertPanics(t, "empty WithHarness", func() {
		wftest.WithHarness("")
	})
	assertPanics(t, "invalid WithModelClass", func() {
		wftest.WithModelClass("bogus")
	})
}
