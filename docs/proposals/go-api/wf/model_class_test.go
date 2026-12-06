package wf_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ha "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

type modelClassAgent struct{}

func TestModelClassInputInPromptTemplate(t *testing.T) {
	cases := []struct {
		name        string
		harnessName string
		tier        wf.Tier
		modelMap    map[string]string
		wantClass   string
		wantCompact bool
	}{
		{
			name:        "claude-haiku-compact",
			harnessName: "claude",
			tier:        wf.TierLight,
			wantClass:   "compact",
			wantCompact: true,
		},
		{
			name:        "claude-sonnet-standard",
			harnessName: "claude",
			tier:        wf.TierStandard,
			wantClass:   "standard",
			wantCompact: false,
		},
		{
			name:        "claude-opus-frontier",
			harnessName: "claude",
			tier:        wf.TierStrong,
			wantClass:   "frontier",
			wantCompact: false,
		},
		{
			name:        "codex-luna-compact",
			harnessName: "codex",
			tier:        wf.TierLight,
			wantClass:   "compact",
			wantCompact: true,
		},
		{
			name:        "codex-sol-standard",
			harnessName: "codex",
			tier:        wf.TierStandard,
			wantClass:   "standard",
			wantCompact: false,
		},
		{
			name:        "codex-astra-frontier",
			harnessName: "codex",
			tier:        wf.TierStrong,
			wantClass:   "frontier",
			wantCompact: false,
		},
		{
			name:        "codex-override-to-mini-compact",
			harnessName: "codex",
			tier:        wf.TierStrong,
			modelMap:    map[string]string{"strong": "gpt-5.4-mini"},
			wantClass:   "compact",
			wantCompact: true,
		},
		{
			name:        "pi-deepseek-flash-compact",
			harnessName: "pi",
			tier:        wf.TierLight,
			wantClass:   "compact",
			wantCompact: true,
		},
		{
			name:        "opencode-inherited-unknown",
			harnessName: "opencode",
			tier:        wf.TierLight,
			wantClass:   "unknown",
			wantCompact: false,
		},
		{
			name:        "unknown-model-unknown",
			harnessName: "codex",
			tier:        wf.TierLight,
			modelMap:    map[string]string{"light": "custom-unclassified-v1"},
			wantClass:   "unknown",
			wantCompact: false,
		},
	}

	const tmpl = "Base task.\n\n{{#if MODEL_CLASS is compact}}\nCOMPACT_ONLY_GUIDANCE\n{{/if}}\n"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := wf.New("model-class-" + tc.name)
			assetsDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(assetsDir, "work.tmpl.md"), []byte(tmpl), 0o600); err != nil {
				t.Fatal(err)
			}
			d.Assets(assetsDir)

			a := wf.NewAgent[modelClassAgent, string](d)
			done, bad := twoTerminals(d)
			d.OnFailure(wf.Blocked, bad)
			a.Spec(
				wf.PromptTemplate("{assets}/work.tmpl.md", wf.ModelClass()),
				wf.Retry[modelClassAgent](wf.Const(1), a.To(bad, "exhausted")).NoRecovery(),
			)
			a.Dispatch(wf.ModelTier(tc.tier))
			a.Then(a.To(done, "ok"))

			if ps := d.Lint(); len(ps) != 0 {
				t.Fatalf("Lint: %v", ps)
			}

			h := newHarnessOpts(t, d, nil, wf.EngineOptions{
				Harness:  tc.harnessName,
				ModelMap: tc.modelMap,
			})
			run := h.run(d, nil)
			ins := h.next(run)
			if len(ins) != 1 {
				t.Fatalf("Next len = %d, want 1", len(ins))
			}
			got := ins[0]
			if got.Inputs["MODEL_CLASS"] != tc.wantClass {
				t.Errorf("Inputs[MODEL_CLASS] = %q, want %q", got.Inputs["MODEL_CLASS"], tc.wantClass)
			}
			hasCompact := strings.Contains(got.Prompt, "COMPACT_ONLY_GUIDANCE")
			if hasCompact != tc.wantCompact {
				t.Errorf("Prompt has COMPACT_ONLY_GUIDANCE = %v, want %v\nprompt:\n%s", hasCompact, tc.wantCompact, got.Prompt)
			}
		})
	}
}

func TestModelClassInputInPromptTextAndLintRejection(t *testing.T) {
	t.Run("PromptText", func(t *testing.T) {
		d := wf.New("model-class-text")
		a := wf.NewAgent[modelClassAgent, string](d)
		done, bad := twoTerminals(d)
		d.OnFailure(wf.Blocked, bad)
		a.Spec(
			wf.PromptText("Class={{MODEL_CLASS}}", wf.ModelClass()),
			wf.Retry[modelClassAgent](wf.Const(1), a.To(bad, "exhausted")).NoRecovery(),
		)
		a.Dispatch(wf.ModelTier(wf.TierLight))
		a.Then(a.To(done, "ok"))

		if ps := d.Lint(); len(ps) != 0 {
			t.Fatalf("Lint: %v", ps)
		}

		h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "claude"})
		run := h.run(d, nil)
		ins := h.next(run)
		if got := ins[0].Inputs["MODEL_CLASS"]; got != "compact" {
			t.Fatalf("Inputs[MODEL_CLASS] = %q, want compact", got)
		}
	})

	t.Run("LintRejectsUnknownEnumCase", func(t *testing.T) {
		d := wf.New("model-class-bad-enum")
		assetsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(assetsDir, "bad.tmpl.md"), []byte("{{#if MODEL_CLASS is bogus}}\nx\n{{/if}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d.Assets(assetsDir)
		a := wf.NewAgent[modelClassAgent, string](d)
		done, bad := twoTerminals(d)
		d.OnFailure(wf.Blocked, bad)
		a.Spec(
			wf.PromptTemplate("{assets}/bad.tmpl.md", wf.ModelClass()),
			wf.Retry[modelClassAgent](wf.Const(1), a.To(bad, "exhausted")).NoRecovery(),
		)
		a.Then(a.To(done, "ok"))

		ps := d.Lint()
		if len(ps) == 0 {
			t.Fatal("expected Lint to reject bogus MODEL_CLASS enum case")
		}
	})
}

const modelClassBranchTemplate = `{{#match MODEL_CLASS}}
{{#when compact}}
CLASS=compact
{{#when standard}}
CLASS=standard
{{#when frontier}}
CLASS=frontier
{{#otherwise}}
CLASS=unknown
{{/match}}
`

func modelClassDef(t *testing.T, name string, useTemplate, bindClass bool) (*wf.Def, string) {
	t.Helper()
	var spec wf.Prompt
	var assetsDir string
	if useTemplate {
		assetsDir = t.TempDir()
		src := "Plain template.\n"
		inputs := []wf.Input(nil)
		if bindClass {
			src = modelClassBranchTemplate
			inputs = []wf.Input{wf.ModelClass()}
		}
		writeFile(t, assetsDir, "work.tmpl.md", src)
		spec = wf.PromptTemplate("{assets}/work.tmpl.md", inputs...)
	} else {
		if bindClass {
			spec = wf.PromptText("CLASS={{MODEL_CLASS}}", wf.ModelClass())
		} else {
			spec = wf.PromptText("Plain text.")
		}
	}
	d, a := simple(name, spec)
	a.Dispatch(wf.ModelTier(wf.TierStandard))
	if assetsDir != "" {
		d.Assets(assetsDir)
	}
	return d, "eA"
}

func previewPromptRender(t *testing.T, d *wf.Def, state, model, harnessName string) string {
	t.Helper()
	args := []string{"prompt", "render", "--state", state, "--model", model}
	if harnessName != "" {
		args = append(args, "--harness", harnessName)
	}
	var out, errb bytes.Buffer
	code := wf.CLI(wf.MainConfig{Defs: []wf.Registration{{Def: d}}}, args, &out, &errb)
	if code != 0 {
		t.Fatalf("prompt render %v exit %d: %s%s", args, code, out.String(), errb.String())
	}
	var res struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("decode preview output: %v\n%s", err, out.String())
	}
	return res.Prompt
}

func TestModelClassPreviewLiveParity(t *testing.T) {
	d, stateName := modelClassDef(t, "model-class-parity", true, true)

	// Without --harness, bare "flash" is harness-dependent and must resolve to
	// "unknown" (never guess "compact").
	previewBareFlash := previewPromptRender(t, d, stateName, "flash", "")
	if !strings.Contains(previewBareFlash, "CLASS=unknown") {
		t.Fatalf("preview --model flash (no --harness) did not resolve to unknown:\n%s", previewBareFlash)
	}

	cases := []struct {
		name           string
		harnessName    string
		previewHarness string
		model          string
		wantMarker     string
	}{
		{
			name:           "agy-flash-standard",
			harnessName:    "agy",
			previewHarness: "agy",
			model:          "flash",
			wantMarker:     "CLASS=standard",
		},
		{
			name:           "claude-haiku-unambiguous-compact",
			harnessName:    "claude",
			previewHarness: "",
			model:          "claude-haiku-5-5",
			wantMarker:     "CLASS=compact",
		},
		{
			name:           "pi-deepseek-flash-unambiguous-compact",
			harnessName:    "pi",
			previewHarness: "",
			model:          "deepseek-v4.1-flash",
			wantMarker:     "CLASS=compact",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preview := previewPromptRender(t, d, stateName, tc.model, tc.previewHarness)
			if !strings.Contains(preview, tc.wantMarker) {
				t.Fatalf("preview missing %q:\n%s", tc.wantMarker, preview)
			}

			h := newHarnessOpts(t, d, nil, wf.EngineOptions{
				Harness:  tc.harnessName,
				ModelMap: map[string]string{"standard": tc.model},
			})
			run := h.run(d, nil)
			ins := h.next(run)
			if len(ins) != 1 {
				t.Fatalf("Next len = %d, want 1", len(ins))
			}
			if !strings.Contains(ins[0].Prompt, tc.wantMarker) {
				t.Fatalf("live prompt missing %q:\n%s", tc.wantMarker, ins[0].Prompt)
			}
		})
	}
}

func TestModelClassOfferAmbiguity(t *testing.T) {
	// pi with "gpt-5.4-mini" (TemplateTarget{}, ModelClass "compact") vs
	// opencode (inherited model "", TemplateTarget{}, ModelClass "unknown"):
	// both have the same empty prompttmpl.Target{}, so any ambiguity comes
	// strictly from ModelClass.
	makeTwoOffers := func(t *testing.T, d *wf.Def) (*harness, *wf.Engine, wf.RunID, wf.Instruction, wf.Instruction) {
		t.Helper()
		h := newHarnessOpts(t, d, nil, wf.EngineOptions{
			Harness:       "opencode",
			ModelMap:      map[string]string{"standard": "gpt-5.4-mini"},
			HandOutWindow: time.Minute,
		})
		run := h.run(d, nil)
		e := h.e.(*wf.Engine)
		// Sessionless first offer leaves the segment unbound so a second offer
		// after HandOutWindow can carry a different harness/model in the same segment.
		offer1 := claimVariantOffer(t, e, run, wf.Coordinator{Harness: "pi"}, "gpt-5.4-mini")
		h.now = h.now.Add(2 * time.Minute)
		offer2 := claimVariantOffer(t, e, run, wf.Coordinator{Harness: "opencode", Session: "coord"}, "")
		return h, e, run, offer1, offer2
	}

	for _, tc := range []struct {
		name          string
		useTemplate   bool
		bindClass     bool
		wantAmbiguous bool
	}{
		{"PromptTemplate_with_ModelClass", true, true, true},
		{"PromptText_with_ModelClass", false, true, true},
		{"PromptTemplate_without_ModelClass", true, false, false},
		{"PromptText_without_ModelClass", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := modelClassDef(t, "ambig-"+tc.name, tc.useTemplate, tc.bindClass)
			h, e, run, offer1, offer2 := makeTwoOffers(t, d)

			_, err := e.PromptFetchWhole(run, offer1.Name, "", ha.Caller{})
			if tc.wantAmbiguous {
				if !errors.Is(err, wf.ErrRejected) || !strings.Contains(err.Error(), "different template variants") {
					t.Fatalf("name-only fetch err = %v, want ErrRejected mentioning different template variants", err)
				}
				// Explicit --claim succeeds and delivers the chosen offer's class.
				fetched1, err := e.PromptFetchWhole(run, "", offer1.Claim, segChild("pi", "", "kid"))
				if err != nil {
					t.Fatalf("fetch offer1 by claim: %v", err)
				}
				if fetched1.Inputs["MODEL_CLASS"] != "compact" {
					t.Errorf("offer1 MODEL_CLASS = %q, want compact", fetched1.Inputs["MODEL_CLASS"])
				}
				// Verify offer2's frozen class in the journal is "standard".
				offers := h.kind(run, wf.JournalHandedOut)
				if len(offers) != 2 {
					t.Fatalf("handed out count = %d, want 2", len(offers))
				}
				var second wf.HandedOutData
				if err := json.Unmarshal(offers[1].Data, &second); err != nil {
					t.Fatal(err)
				}
				if second.Claim != offer2.Claim || second.Spawn == nil || second.Spawn.ModelClass != "unknown" {
					t.Fatalf("second offer spawn = %+v, want ModelClass=unknown", second.Spawn)
				}
			} else {
				if err != nil {
					t.Fatalf("name-only fetch on non-consuming state failed unexpectedly: %v", err)
				}
				// Non-consuming states must omit ModelClass from journal records.
				for _, rec := range h.kind(run, wf.JournalInstructionIssued) {
					if bytes.Contains(rec.Data, []byte(`"ModelClass"`)) {
						t.Errorf("non-consuming issue record unexpectedly contains ModelClass: %s", rec.Data)
					}
				}
				for _, rec := range h.kind(run, wf.JournalHandedOut) {
					if bytes.Contains(rec.Data, []byte(`"ModelClass"`)) {
						t.Errorf("non-consuming hand-out record unexpectedly contains ModelClass: %s", rec.Data)
					}
				}
			}
		})
	}
}

func TestModelClassFrozenOnReplayAndRefetch(t *testing.T) {
	for _, useTemplate := range []bool{true, false} {
		name := "PromptText"
		if useTemplate {
			name = "PromptTemplate"
		}
		t.Run(name, func(t *testing.T) {
			d, _ := modelClassDef(t, "freeze-"+name, useTemplate, true)
			h := newHarnessOpts(t, d, nil, wf.EngineOptions{
				Harness:  "claude",
				ModelMap: map[string]string{"standard": "claude-haiku-5-5"},
			})
			run := h.run(d, nil)
			e := h.e.(*wf.Engine)
			co := wf.Coordinator{Harness: "claude", Session: "coord"}
			offer := claimVariantOffer(t, e, run, co, "claude-haiku-5-5")

			// Mutate the journal so the recorded model is now "claude-opus-5-5"
			// (frontier under the current adapter), while the frozen ModelClass
			// remains "compact".
			records := withBinding(t, h.records(run), 1, "claude-opus-5-5")
			for i, r := range records {
				switch r.Kind {
				case wf.JournalInstructionIssued:
					var issued wf.InstructionIssuedData
					if err := json.Unmarshal(r.Data, &issued); err != nil {
						t.Fatal(err)
					}
					if issued.ModelClass != "compact" {
						t.Fatalf("issued.ModelClass = %q, want compact", issued.ModelClass)
					}
					issued.Dispatch.Model = "claude-opus-5-5"
					raw, err := json.Marshal(issued)
					if err != nil {
						t.Fatal(err)
					}
					records[i].Data = raw
				case wf.JournalHandedOut:
					var hand wf.HandedOutData
					if err := json.Unmarshal(r.Data, &hand); err != nil {
						t.Fatal(err)
					}
					if hand.Spawn == nil || hand.Spawn.ModelClass != "compact" {
						t.Fatalf("hand.Spawn = %+v, want ModelClass=compact", hand.Spawn)
					}
					hand.Spawn.Model = "claude-opus-5-5"
					raw, err := json.Marshal(hand)
					if err != nil {
						t.Fatal(err)
					}
					records[i].Data = raw
				}
			}

			// Re-fetch on a fresh engine loaded from the mutated journal must
			// preserve the frozen "compact" class rather than reclassifying opus.
			j2 := wf.MemJournal()
			unlock, err := j2.Lock(run)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range records {
				if err := j2.Append(r); err != nil {
					unlock()
					t.Fatal(err)
				}
			}
			unlock()
			e2 := wf.NewEngine(j2, h.reg, wf.EngineOptions{
				Defs:    []*wf.Def{d},
				Harness: "claude",
				Clock:   func() time.Time { return h.now },
			}).(*wf.Engine)
			fetched, err := e2.PromptFetchWhole(run, "", offer.Claim, segChild("claude", "coord", "kid"))
			if err != nil {
				t.Fatalf("re-fetch: %v", err)
			}
			if fetched.Inputs["MODEL_CLASS"] != "compact" {
				t.Fatalf("re-fetched MODEL_CLASS = %q, want compact", fetched.Inputs["MODEL_CLASS"])
			}
			if !strings.Contains(fetched.Prompt, "CLASS=compact") {
				t.Fatalf("re-fetched prompt did not use frozen compact class:\n%s", fetched.Prompt)
			}

			// Replay must also preserve the frozen "compact" class.
			if res, err := e2.Done(run, offer.Name, wf.Submission{Output: json.RawMessage(`{}`)}); err != nil || res.Class != wf.Accepted {
				t.Fatalf("done = %+v, %v", res, err)
			}
			unlock2, err := j2.Lock(run)
			if err != nil {
				t.Fatal(err)
			}
			completed, err := j2.Records(run)
			unlock2()
			if err != nil {
				t.Fatal(err)
			}
			replayedIssues := replayedOf(t, completed, d, wf.JournalInstructionIssued)
			if len(replayedIssues) != 1 {
				t.Fatalf("replayed issues = %d, want 1", len(replayedIssues))
			}
			var rIssued wf.InstructionIssuedData
			if err := json.Unmarshal(replayedIssues[0].Data, &rIssued); err != nil {
				t.Fatal(err)
			}
			if rIssued.ModelClass != "compact" {
				t.Fatalf("replayed issue.ModelClass = %q, want compact", rIssued.ModelClass)
			}
			if !strings.Contains(rIssued.Prompt, "CLASS=compact") {
				t.Fatalf("replayed issue prompt did not use frozen compact class:\n%s", rIssued.Prompt)
			}

			replayedHands := replayedOf(t, completed, d, wf.JournalHandedOut)
			if len(replayedHands) != 1 {
				t.Fatalf("replayed hand-outs = %d, want 1", len(replayedHands))
			}
			var rHand wf.HandedOutData
			if err := json.Unmarshal(replayedHands[0].Data, &rHand); err != nil {
				t.Fatal(err)
			}
			if rHand.Spawn == nil || rHand.Spawn.ModelClass != "compact" {
				t.Fatalf("replayed hand.Spawn = %+v, want ModelClass=compact", rHand.Spawn)
			}

			// Legacy records without ModelClass decode cleanly and fall back to
			// classifying the recorded model.
			legacy := make([]wf.JournalRecord, len(records))
			copy(legacy, records)
			for i, r := range legacy {
				switch r.Kind {
				case wf.JournalInstructionIssued:
					var issued wf.InstructionIssuedData
					if err := json.Unmarshal(r.Data, &issued); err != nil {
						t.Fatal(err)
					}
					issued.ModelClass = ""
					raw, err := json.Marshal(issued)
					if err != nil {
						t.Fatal(err)
					}
					if bytes.Contains(raw, []byte(`"ModelClass"`)) {
						t.Fatalf("empty ModelClass was not omitted from InstructionIssuedData: %s", raw)
					}
					legacy[i].Data = raw
				case wf.JournalHandedOut:
					var hand wf.HandedOutData
					if err := json.Unmarshal(r.Data, &hand); err != nil {
						t.Fatal(err)
					}
					if hand.Spawn != nil {
						hand.Spawn.ModelClass = ""
					}
					raw, err := json.Marshal(hand)
					if err != nil {
						t.Fatal(err)
					}
					if bytes.Contains(raw, []byte(`"ModelClass"`)) {
						t.Fatalf("empty ModelClass was not omitted from HandOutSpawn: %s", raw)
					}
					legacy[i].Data = raw
				}
			}
			jLegacy := wf.MemJournal()
			unlockLegacy, err := jLegacy.Lock(run)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range legacy {
				if err := jLegacy.Append(r); err != nil {
					unlockLegacy()
					t.Fatal(err)
				}
			}
			unlockLegacy()
			eLegacy := wf.NewEngine(jLegacy, h.reg, wf.EngineOptions{
				Defs:    []*wf.Def{d},
				Harness: "claude",
				Clock:   func() time.Time { return h.now },
			}).(*wf.Engine)
			legacyFetched, err := eLegacy.PromptFetchWhole(run, "", offer.Claim, segChild("claude", "coord", "kid"))
			if err != nil {
				t.Fatalf("legacy re-fetch: %v", err)
			}
			if legacyFetched.Inputs["MODEL_CLASS"] != "frontier" {
				t.Fatalf("legacy fallback MODEL_CLASS = %q, want frontier", legacyFetched.Inputs["MODEL_CLASS"])
			}
		})
	}
}

type countingClassifierAdapter struct {
	ha.Generic
	calls *atomic.Int32
}

func (a countingClassifierAdapter) Name() string { return "modelclass-probe" }
func (a countingClassifierAdapter) ModelClass(model string) string {
	a.calls.Add(1)
	return ha.ModelClassCompact
}

var modelClassProbeCalls atomic.Int32

func init() {
	if err := ha.Register(countingClassifierAdapter{calls: &modelClassProbeCalls}); err != nil {
		panic(err)
	}
}

func TestModelClassNonConsumerNeverCallsClassifier(t *testing.T) {
	for _, useTemplate := range []bool{true, false} {
		name := "PromptText"
		if useTemplate {
			name = "PromptTemplate"
		}
		t.Run("non-consumer/"+name, func(t *testing.T) {
			modelClassProbeCalls.Store(0)
			d, _ := modelClassDef(t, "nonconsumer-"+name, useTemplate, false)
			h := newHarnessOpts(t, d, nil, wf.EngineOptions{
				Harness:  "modelclass-probe",
				ModelMap: map[string]string{"standard": "probe-model"},
			})
			run := h.run(d, nil)
			e := h.e.(*wf.Engine)
			co := wf.Coordinator{Harness: "modelclass-probe", Session: "coord"}
			offer := claimVariantOffer(t, e, run, co, "probe-model")
			if _, err := e.PromptFetchWhole(run, "", offer.Claim, segChild("modelclass-probe", "coord", "kid")); err != nil {
				t.Fatalf("PromptFetchWhole: %v", err)
			}
			if got := modelClassProbeCalls.Load(); got != 0 {
				t.Fatalf("ModelClass called %d times for non-consuming %s state, want 0", got, name)
			}
		})
	}

	t.Run("consumer/PromptTemplate", func(t *testing.T) {
		modelClassProbeCalls.Store(0)
		d, _ := modelClassDef(t, "consumer-probe", true, true)
		h := newHarnessOpts(t, d, nil, wf.EngineOptions{
			Harness:  "modelclass-probe",
			ModelMap: map[string]string{"standard": "probe-model"},
		})
		run := h.run(d, nil)
		e := h.e.(*wf.Engine)
		co := wf.Coordinator{Harness: "modelclass-probe", Session: "coord"}
		offer := claimVariantOffer(t, e, run, co, "probe-model")
		fetched, err := e.PromptFetchWhole(run, "", offer.Claim, segChild("modelclass-probe", "coord", "kid"))
		if err != nil {
			t.Fatalf("PromptFetchWhole: %v", err)
		}
		if fetched.Inputs["MODEL_CLASS"] != "compact" {
			t.Fatalf("MODEL_CLASS = %q, want compact", fetched.Inputs["MODEL_CLASS"])
		}
		if got := modelClassProbeCalls.Load(); got == 0 {
			t.Fatal("expected ModelClass to be called for consuming state")
		}
	})
}
