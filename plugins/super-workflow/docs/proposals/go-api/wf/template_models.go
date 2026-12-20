package wf

import (
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

var modelClassValues = []string{
	harness.ModelClassCompact,
	harness.ModelClassStandard,
	harness.ModelClassFrontier,
	harness.ModelClassUnknown,
}

// resolveModelClass classifies model using harness h's optional ModelClassifier
// capability. Inherited-model harnesses and unrecognized models resolve to
// "unknown".
func resolveModelClass(model, h string) string {
	if _, inherited := noModelHarness(h); inherited {
		return harness.ModelClassUnknown
	}
	return harness.ClassifyModel(harness.For(normalizeHarness(h)), model)
}

var templateModelFamilies = []string{"claude", "gpt", "gemini", "open"}
var templateModelClasses = []string{"light", "standard", "strong", "top"}

// templateTarget classifies a resolved model or a harness-specific alias.
// An unrecognized or inherited model takes the template's default arms.
func templateTarget(model, h string) prompttmpl.Target {
	if _, inherited := noModelHarness(h); inherited {
		return prompttmpl.Target{}
	}
	t := harness.LookupModelTarget(harness.For(normalizeHarness(h)), model)
	return prompttmpl.Target{Family: t.Family, Class: t.Class}
}
