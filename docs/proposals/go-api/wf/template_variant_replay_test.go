package wf_test

import (
	"encoding/json"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
	"github.com/alepar/super-workflow/docs/proposals/go-api/wf"
)

func TestTemplateVariantReplayUsesRecordedFacts(t *testing.T) {
	d := claimVariantDef(t, false)
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Harness: "codex", ModelMap: map[string]string{"strong": "claude-haiku-5-5"},
	})
	run := h.run(d, nil)
	e := h.e.(*wf.Engine)
	offer := claimVariantOffer(t, e, run, wf.Coordinator{Harness: "codex", Session: "coord"}, "claude-haiku-5-5")
	checkClaimVariant(t, fetchClaimVariant(t, e, run, offer.Claim, segChild("codex", "coord", "kid"), false), "claude", "light")
	if res, err := e.Done(run, offer.Name, wf.Submission{Output: json.RawMessage(`{}`)}); err != nil || res.Class != wf.Accepted {
		t.Fatalf("done = %+v, %v", res, err)
	}

	// Model metadata in the journal now disagrees with the frozen target.
	// A replay that classifies the spawn again would choose GPT instead.
	records := withBinding(t, h.records(run), 1, "gpt-6.2-astra")
	for i, r := range records {
		if r.Kind != wf.JournalHandedOut {
			continue
		}
		var hand wf.HandedOutData
		if err := json.Unmarshal(r.Data, &hand); err != nil {
			t.Fatal(err)
		}
		hand.Spawn.Model = "gpt-6.2-astra"
		raw, err := json.Marshal(hand)
		if err != nil {
			t.Fatal(err)
		}
		records[i].Data = raw
	}

	want := prompttmpl.Target{Family: "claude", Class: "light"}
	issued := replayedOf(t, records, d, wf.JournalInstructionIssued)
	if len(issued) != 1 {
		t.Fatalf("replay issued %d prompts, want one", len(issued))
	}
	var issue wf.InstructionIssuedData
	if err := json.Unmarshal(issued[0].Data, &issue); err != nil {
		t.Fatal(err)
	}
	if issue.TemplateTarget == nil || *issue.TemplateTarget != want {
		t.Fatalf("replayed issue target = %+v, want %+v", issue.TemplateTarget, want)
	}
	checkClaimVariant(t, issue.Prompt, "claude", "light")

	offered := replayedOf(t, records, d, wf.JournalHandedOut)
	if len(offered) != 1 {
		t.Fatalf("replay handed out %d units, want one", len(offered))
	}
	var hand wf.HandedOutData
	if err := json.Unmarshal(offered[0].Data, &hand); err != nil {
		t.Fatal(err)
	}
	if hand.Spawn == nil || hand.Spawn.TemplateTarget == nil || *hand.Spawn.TemplateTarget != want || hand.Spawn.Model != "gpt-6.2-astra" {
		t.Fatalf("replayed spawn = %+v, want the recorded model and target %+v", hand.Spawn, want)
	}
}

func TestTemplateVariantReplayKeepsWaveDispatch(t *testing.T) {
	d := claimVariantDef(t, false)
	h := newHarnessOpts(t, d, nil, wf.EngineOptions{
		Harness: "codex", ModelMap: map[string]string{"strong": "claude-haiku-5-5"},
	})
	run := h.run(d, nil)
	h.handOut(run, 0) // Issue the prompt before changing the model, with no offer.
	if err := h.e.(*wf.Engine).Stop(run, "change the model"); err != nil {
		t.Fatal(err)
	}
	resumed := boundaryEngine(h, d, map[string]string{"strong": "gpt-6.2-astra"})
	if err := resumed.Resume(run); err != nil {
		t.Fatal(err)
	}
	wave, err := resumed.Next(run, "")
	agents := agentsOf(wave)
	if err != nil || len(agents) != 1 || agents[0].Dispatch.Model != "claude-haiku-5-5" {
		t.Fatalf("wave = %+v, %v", wave, err)
	}
	checkClaimVariant(t, agents[0].Prompt, "claude", "light")
	issued, offers := claimVariantRecords(t, h, run)
	if len(offers) != 1 || offers[0].Spawn.Model != agents[0].Dispatch.Model ||
		*offers[0].Spawn.TemplateTarget != *issued.TemplateTarget {
		t.Fatalf("wave offer disagrees with issued dispatch and target: %+v", offers)
	}
	res, err := resumed.Submit(run, wf.Submission{Token: agents[0].Token, Output: json.RawMessage(`{}`)})
	if err != nil || res.Class != wf.Accepted {
		t.Fatalf("submit = %+v, %v", res, err)
	}
	replayedOf(t, h.records(run), d, wf.JournalHandedOut)
}
