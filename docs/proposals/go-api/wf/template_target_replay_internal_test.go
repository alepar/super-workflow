package wf

import (
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

func replayTargetRecord(kind JournalKind, state, data string) JournalRecord {
	return JournalRecord{Kind: kind, Instance: "worker", State: state, Data: []byte(data)}
}

func TestReplayTemplateOfferUsesFirstBoundClaim(t *testing.T) {
	for _, tc := range []struct {
		name       string
		firstFetch string
		wantModel  string
		wantEffort string
		sameTarget bool
	}{
		{name: "tokened first fetch", wantModel: "older", wantEffort: "high"},
		{name: "tokenless whole fetch before binding", firstFetch: `{"Name":"work#1","Whole":true}`, wantModel: "older", wantEffort: "high"},
		{name: "tokenless packet before binding", firstFetch: `{"Name":"work#1","Packet":{"Pages":["prompt"],"Codes":[""]},"Page":1}`, wantModel: "older", wantEffort: "high", sameTarget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recs := []JournalRecord{
				replayTargetRecord(JournalRunStarted, "", `{"Harness":"codex"}`),
				replayTargetRecord(JournalInstructionIssued, "work", `{"Token":"task","TemplateTarget":{"Family":"issued"}}`),
				replayTargetRecord(JournalHandedOut, "work", `{"Name":"work#1","Token":"task","Claim":"first","Spawn":{"Model":"older","Effort":"high","TemplateTarget":{}}}`),
				replayTargetRecord(JournalHandedOut, "work", `{"Name":"work#1","Token":"task","Claim":"second","Spawn":{"Model":"newer","TemplateTarget":{"Family":"new"}}}`),
			}
			if tc.sameTarget {
				// A name-only fetch is unambiguous only if the offers agree.
				recs[3] = replayTargetRecord(JournalHandedOut, "work", `{"Name":"work#1","Token":"task","Claim":"second","Spawn":{"Model":"newer","TemplateTarget":{}}}`)
			}
			if tc.firstFetch != "" {
				recs = append(recs, replayTargetRecord(JournalPromptFetched, "work", tc.firstFetch))
			}
			recs = append(recs,
				replayTargetRecord(JournalPromptFetched, "work", `{"Name":"work#1","Claim":"first"}`),
				replayTargetRecord(JournalPromptFetched, "work", `{"Name":"work#1"}`),
			)
			rm := recordedEventModels(recs)
			if model, effort, ok := rm.handOut("worker", "work", 0); !ok || model != tc.wantModel || effort != tc.wantEffort {
				t.Fatalf("replay handout = (%q, %q, %t), want (%q, %q, true)", model, effort, ok, tc.wantModel, tc.wantEffort)
			}
			wantTarget := prompttmpl.Target{}
			if spawn, ok := rm.templateOffer("worker", "work", 0); !ok || spawn == nil || spawn.TemplateTarget == nil || *spawn.TemplateTarget != wantTarget {
				t.Fatalf("replay offer = (%+v, %t), want frozen target %+v", spawn, ok, wantTarget)
			}
		})
	}
}

func TestReplayTemplateSourceFactsDistinguishMissingLegacyAndUnknown(t *testing.T) {
	rm := recordedEventModels([]JournalRecord{
		replayTargetRecord(JournalRunStarted, "", `{"Harness":"codex"}`),
		replayTargetRecord(JournalInstructionIssued, "work", `{"Token":"task1"}`),
		replayTargetRecord(JournalHandedOut, "work", `{"Name":"work#1","Token":"task1"}`),
		replayTargetRecord(JournalPromptFetched, "work", `{"Name":"work#1"}`),
		replayTargetRecord(JournalInstructionIssued, "other", `{"Token":"task2","TemplateTarget":{"Family":"other"}}`),
		replayTargetRecord(JournalInstructionIssued, "work", `{"Token":"task3","TemplateTarget":{}}`),
	})
	if target, ok := rm.issueTemplateTarget("worker", "work", 0); !ok || target != nil {
		t.Fatalf("legacy issue = (%+v, %t), want (nil, true)", target, ok)
	}
	if target, ok := rm.issueTemplateTarget("worker", "work", 1); !ok || target == nil || *target != (prompttmpl.Target{}) {
		t.Fatalf("second issue = (%+v, %t), want the explicitly unknown target", target, ok)
	}
	if target, ok := rm.issueTemplateTarget("worker", "work", 2); ok || target != nil {
		t.Fatalf("missing issue = (%+v, %t), want (nil, false)", target, ok)
	}
	if offer, ok := rm.templateOffer("worker", "work", 0); !ok || offer != nil {
		t.Fatalf("legacy offer = (%+v, %t), want (nil, true)", offer, ok)
	}
	if offer, ok := rm.templateOffer("worker", "work", 1); ok || offer != nil {
		t.Fatalf("missing offer = (%+v, %t), want (nil, false)", offer, ok)
	}
}

func TestReplayLegacyOfferKeepsLatestBeforeFirstFetch(t *testing.T) {
	rm := recordedEventModels([]JournalRecord{
		replayTargetRecord(JournalRunStarted, "", `{"Harness":"codex"}`),
		replayTargetRecord(JournalInstructionIssued, "work", `{"Token":"task"}`),
		replayTargetRecord(JournalHandedOut, "work", `{"Name":"work#1","Token":"task","Claim":"first","Spawn":{"Model":"older"}}`),
		replayTargetRecord(JournalHandedOut, "work", `{"Name":"work#1","Token":"task","Claim":"second","Spawn":{"Model":"newer"}}`),
		replayTargetRecord(JournalPromptFetched, "work", `{"Name":"work#1","Claim":"first"}`),
	})
	if model, _, ok := rm.handOut("worker", "work", 0); !ok || model != "newer" {
		t.Fatalf("replay legacy handout = (%q, %t), want the latest offer before fetch", model, ok)
	}
}
