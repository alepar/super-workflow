package wf_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	ha "github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

const claimVariantTemplate = `{{#match @model}}
{{#when claude}}
Template family is claude.
{{#when gpt}}
Template family is gpt.
{{#otherwise}}
Template family is default.
{{/match}}

{{#match @class}}
{{#when light}}
Template class is light.
{{#when standard}}
Template class is standard.
{{#when strong}}
Template class is strong.
{{#when top}}
Template class is top.
{{#otherwise}}
Template class is default.
{{/match}}
`

func claimVariantDef(t *testing.T, paged bool, opts ...wf.DispatchOption) *wf.Def {
	t.Helper()
	assets := t.TempDir()
	source := claimVariantTemplate
	if paged {
		source = strings.Repeat("Read this fixture row.\n\n", 200) + source
	}
	writeFile(t, assets, "variant.tmpl.md", source)
	d, a := simple("claim-variant", wf.PromptTemplate("{assets}/variant.tmpl.md"))
	a.Dispatch(wf.ModelTier(wf.TierStrong)).Dispatch(opts...)
	return d.Assets(assets)
}

func claimVariantOffer(t *testing.T, e *wf.Engine, run wf.RunID, co wf.Coordinator, model string) wf.Instruction {
	t.Helper()
	instructions, err := e.HandOutAs(run, 1, co)
	if err != nil {
		t.Fatal(err)
	}
	agents := agentsOf(instructions)
	if len(agents) != 1 || agents[0].Claim == "" || agents[0].Dispatch.Model != model {
		t.Fatalf("hand-out = %+v, want one agent offer using %q", instructions, model)
	}
	return agents[0]
}

func claimVariantRecords(t *testing.T, h *harness, run wf.RunID) (wf.InstructionIssuedData, []wf.HandedOutData) {
	t.Helper()
	issues := h.kind(run, wf.JournalInstructionIssued)
	if len(issues) != 1 {
		t.Fatalf("issues = %d, want one", len(issues))
	}
	var issued wf.InstructionIssuedData
	if err := json.Unmarshal(issues[0].Data, &issued); err != nil {
		t.Fatal(err)
	}
	var offers []wf.HandedOutData
	for _, rec := range h.kind(run, wf.JournalHandedOut) {
		var offer wf.HandedOutData
		if err := json.Unmarshal(rec.Data, &offer); err != nil {
			t.Fatal(err)
		}
		if offer.Spawn == nil || offer.Spawn.TemplateTarget == nil {
			t.Fatalf("offer %q has no recorded template target: %+v", offer.Claim, offer.Spawn)
		}
		offers = append(offers, offer)
	}
	return issued, offers
}

func checkClaimVariant(t *testing.T, body, family, class string) {
	t.Helper()
	for _, want := range []struct{ prefix, value string }{
		{"Template family is ", family}, {"Template class is ", class},
	} {
		if strings.Count(body, want.prefix) != 1 || !strings.Contains(body, want.prefix+want.value+".") {
			t.Fatalf("prompt does not contain just the %q branch:\n%s", want.prefix+want.value, body)
		}
	}
}

func fetchClaimVariant(t *testing.T, e *wf.Engine, run wf.RunID, token string, who ha.Caller, paged bool) string {
	t.Helper()
	if !paged {
		fetched, err := e.PromptFetchWhole(run, "", token, who)
		if err != nil {
			t.Fatal(err)
		}
		return fetched.Prompt
	}
	// From page one, whatever an earlier fetch of this unit served.
	var body strings.Builder
	for request := 1; ; request = 0 {
		page, err := e.PromptPage(run, "", token, who, wf.PromptPageRequest{Page: request})
		if err != nil {
			t.Fatal(err)
		}
		body.WriteString(page.Delivered)
		if page.Page == page.Pages {
			if page.Pages < 2 {
				t.Fatal("expected a multi-page template prompt")
			}
			return body.String()
		}
	}
}

func TestTemplateVariantUsesResolvedModel(t *testing.T) {
	for _, tc := range []struct {
		model, family, class string
		target               prompttmpl.Target
	}{
		{"claude-haiku-5-5", "claude", "light", prompttmpl.Target{Family: "claude", Class: "light"}},
		{"unlisted-model", "default", "default", prompttmpl.Target{}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			d := claimVariantDef(t, false)
			h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "codex", ModelMap: map[string]string{"strong": tc.model}})
			run := h.run(d, nil)
			e := h.e.(*wf.Engine)
			offer := claimVariantOffer(t, e, run, wf.Coordinator{Harness: "codex", Session: "coord"}, tc.model)
			issued, hands := claimVariantRecords(t, h, run)
			if len(hands) != 1 || issued.TemplateTarget == nil || *issued.TemplateTarget != *hands[0].Spawn.TemplateTarget {
				t.Fatalf("issued target = %+v, hand-outs = %+v", issued.TemplateTarget, hands)
			}
			if got := *issued.TemplateTarget; got != tc.target {
				t.Fatalf("issued target = %+v, want %+v", got, tc.target)
			}
			checkClaimVariant(t, issued.Prompt, tc.family, tc.class)
			checkClaimVariant(t, fetchClaimVariant(t, e, run, offer.Claim, segChild("codex", "coord", "kid"), false), tc.family, tc.class)
		})
	}
}

func TestTemplateVariantFollowsOlderWinningOffer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		paged        bool
		resumeBefore bool
	}{
		{name: "whole"},
		{name: "paged", paged: true},
		{name: "whole after resume", resumeBefore: true},
		{name: "paged after resume", paged: true, resumeBefore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := claimVariantDef(t, tc.paged)
			h := newHarnessOpts(t, d, nil, wf.EngineOptions{
				Harness: "claude", PagedPrompts: tc.paged, HandOutWindow: time.Minute,
			})
			run := h.run(d, nil)
			e := h.e.(*wf.Engine)
			// The sessionless offer leaves this segment unbound. Its first named
			// coordinator can use a different model without expiring the old claim.
			old := claimVariantOffer(t, e, run, wf.Coordinator{Harness: "codex"}, "gpt-6.2-astra")
			h.now = h.now.Add(2 * time.Minute)
			coord := wf.Coordinator{Harness: "claude", Session: "coord"}
			latest := claimVariantOffer(t, e, run, coord, "opus")
			if old.Name != latest.Name || old.Claim == latest.Claim {
				t.Fatalf("re-offer = %s with claim %q, want %s with a fresh claim", latest.Name, latest.Claim, old.Name)
			}
			issued, hands := claimVariantRecords(t, h, run)
			if len(hands) != 2 || hands[0].Segment != hands[1].Segment {
				t.Fatalf("hand-outs = %+v, want two offers in the same segment", hands)
			}
			for i, want := range []prompttmpl.Target{{Family: "gpt", Class: "top"}, {Family: "claude", Class: "strong"}} {
				if got := *hands[i].Spawn.TemplateTarget; got != want {
					t.Fatalf("offer %d target = %+v, want %+v", i+1, got, want)
				}
			}
			checkClaimVariant(t, issued.Prompt, "claude", "strong")
			if tc.resumeBefore {
				if err := e.Stop(run, "resume before offering again"); err != nil {
					t.Fatal(err)
				}
				resumed := boundaryEngine(h, d, map[string]string{"strong": "gpt-6-luna"})
				if err := resumed.Resume(run); err != nil {
					t.Fatal(err)
				}
				if _, err := resumed.PromptFetchWhole(run, old.Name, "", ha.Caller{}); !errors.Is(err, wf.ErrRejected) || !strings.Contains(err.Error(), "expired") {
					t.Fatalf("name-only fetch of expired offers = %v, want expired offer refusal", err)
				}
				return
			}
			if _, err := e.PromptFetchWhole(run, old.Name, "", ha.Caller{}); !errors.Is(err, wf.ErrRejected) || !strings.Contains(err.Error(), "--claim") {
				t.Fatalf("name-only fetch with two different variants = %v, want a refusal requesting --claim", err)
			}
			who := segChild("codex", "", "kid")
			checkClaimVariant(t, fetchClaimVariant(t, e, run, old.Claim, who, tc.paged), "gpt", "top")
			if _, err := e.PromptFetchWhole(run, "", latest.Claim, segChild("claude", "coord", "late")); !errors.Is(err, wf.ErrRejected) {
				t.Fatalf("fetch with newer claim after older one won = %v, want ErrRejected", err)
			}
			if err := e.Stop(run, "change model"); err != nil {
				t.Fatal(err)
			}
			resumed := boundaryEngine(h, d, map[string]string{"strong": "gpt-6-luna"})
			if err := resumed.Resume(run); err != nil {
				t.Fatal(err)
			}
			if _, err := resumed.HandOutAs(run, 0, coord); err != nil {
				t.Fatal(err)
			}
			checkClaimVariant(t, fetchClaimVariant(t, resumed, run, old.Claim, who, tc.paged), "gpt", "top")
			if !tc.paged {
				res, err := resumed.Done(run, old.Name, wf.Submission{Output: json.RawMessage(`{}`)})
				if err != nil || res.Class != wf.Accepted {
					t.Fatalf("done = %+v, %v", res, err)
				}
				hands := replayedOf(t, h.records(run), d, wf.JournalHandedOut)
				if len(hands) != 1 {
					t.Fatalf("replay offers = %d, want one", len(hands))
				}
				var replay wf.HandedOutData
				if err := json.Unmarshal(hands[0].Data, &replay); err != nil {
					t.Fatal(err)
				}
				if replay.Spawn == nil || replay.Spawn.Model != "gpt-6.2-astra" || replay.Spawn.TemplateTarget == nil ||
					*replay.Spawn.TemplateTarget != (prompttmpl.Target{Family: "gpt", Class: "top"}) {
					t.Fatalf("replay did not preserve the older winning offer: %+v", replay.Spawn)
				}
			}
		})
	}
}

func TestTemplateVariantFollowsReofferAfterResume(t *testing.T) {
	d := claimVariantDef(t, false)
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "codex", ModelMap: map[string]string{"strong": "claude-haiku-5-5"}})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	co := wf.Coordinator{Harness: "codex", Session: "coord"}
	old := claimVariantOffer(t, e, run, co, "claude-haiku-5-5")
	if err := e.Stop(run, "change model"); err != nil {
		t.Fatal(err)
	}
	resumed := boundaryEngine(h, d, map[string]string{"strong": "gpt-6.2-sol"})
	if err := resumed.Resume(run); err != nil {
		t.Fatal(err)
	}
	latest := claimVariantOffer(t, resumed, run, co, "gpt-6.2-sol")
	if old.Name != latest.Name || old.Claim == latest.Claim {
		t.Fatalf("re-offer = %s with claim %q, want %s with a fresh claim", latest.Name, latest.Claim, old.Name)
	}
	if _, err := resumed.PromptFetchWhole(run, "", old.Claim, segChild("codex", "coord", "late")); !errors.Is(err, wf.ErrRejected) {
		t.Fatalf("fetch with claim from before resume = %v, want ErrRejected", err)
	}
	issued, hands := claimVariantRecords(t, h, run)
	if len(hands) != 2 || hands[0].Segment == hands[1].Segment {
		t.Fatalf("hand-outs = %+v, want two offers from different segments", hands)
	}
	checkClaimVariant(t, issued.Prompt, "claude", "light")
	checkClaimVariant(t, fetchClaimVariant(t, resumed, run, latest.Claim, segChild("codex", "coord", "kid"), false), "gpt", "standard")
}

type claimVariantProcess struct {
	fakeProc
	argv []string
}

func (p *claimVariantProcess) Start(argv, env []string, dir, stdin, stdout, stderr, status string) (int, uint64, error) {
	p.argv = slices.Clone(argv)
	return p.fakeProc.Start(argv, env, dir, stdin, stdout, stderr, status)
}

func TestTemplateVariantMatchesPinnedHeadlessLaunch(t *testing.T) {
	d := claimVariantDef(t, false, wf.OnFamily(wf.FamilyOther))
	process := &claimVariantProcess{}
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Harness: "claude", StateRoot: t.TempDir(), Workspace: t.TempDir(), HeadlessProcess: process,
		ModelMap: map[string]string{"claude.strong.effort": "low"},
		Headless: &wf.HeadlessConfig{Cmd: map[string][]string{"claude": {"fake-claude", "{model}", "{effort}"}}},
	})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	// The sessionless Codex offer sends FamilyOther to Claude. Binding the
	// segment to Claude changes where fresh offers would send FamilyOther.
	offer := claimVariantOffer(t, e, run, wf.Coordinator{Harness: "codex"}, "opus")
	co := wf.Coordinator{Harness: "claude", Session: "coord"}
	if _, err := e.HandOutAs(run, 0, co); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Spawn(run, offer.Claim, co, nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"fake-claude", "opus", "low"}; !slices.Equal(process.argv, want) {
		t.Fatalf("headless launch = %q, want offered argv %q", process.argv, want)
	}
	checkClaimVariant(t, fetchClaimVariant(t, e, run, offer.Claim, segChild("claude", "coord", "kid"), false), "claude", "strong")
}

func TestTemplateTokenBindsOnPreviouslyServedPage(t *testing.T) {
	d := claimVariantDef(t, true)
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{Harness: "claude", PagedPrompts: true})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	co := wf.Coordinator{Harness: "claude", Session: "coord"}
	offer := claimVariantOffer(t, e, run, co, "opus")
	req := wf.PromptPageRequest{Page: 1}
	first, err := e.PromptPage(run, offer.Name, "", ha.Caller{}, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.PromptPage(run, "", offer.Claim, segChild("claude", "coord", "kid"), req)
	if err != nil || second.Delivered != first.Delivered {
		t.Fatalf("tokened reread changed page 1: %v", err)
	}
	fetches := h.kind(run, wf.JournalPromptFetched)
	var bind wf.PromptFetchedData
	if len(fetches) != 2 {
		t.Fatalf("prompt fetches = %d, want the first read and the token binding", len(fetches))
	}
	if err := json.Unmarshal(fetches[1].Data, &bind); err != nil || bind.Claim != offer.Claim {
		t.Fatalf("tokened reread did not bind its claim: %+v, %v", bind, err)
	}
}
