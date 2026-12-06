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

// These concrete IDs keep the same class wherever they run, even if several
// dispatch tiers use the same model or a model map moves it to another tier.
var templateModelTargets = map[string]prompttmpl.Target{
	"claude-haiku-5-5":      {Family: "claude", Class: "light"},
	"claude-sonnet-5-5":     {Family: "claude", Class: "standard"},
	"claude-opus-5-5":       {Family: "claude", Class: "strong"},
	"gpt-6-luna":            {Family: "gpt", Class: "light"},
	"gpt-6.1-terra":         {Family: "gpt", Class: "standard"},
	"gpt-6.2-sol":           {Family: "gpt", Class: "strong"},
	"gpt-6.2-astra":         {Family: "gpt", Class: "top"},
	"gemini-3.8-flash-low":  {Family: "gemini", Class: "standard"},
	"gemini-3.8-flash-high": {Family: "gemini", Class: "standard"},
	"openrouter/deepseek/deepseek-v4.1-flash-1017": {Family: "open", Class: "light"},
	"openrouter/z-ai/glm-5.3-flash":                {Family: "open", Class: "strong"},
}

var templateModelAliases = map[string]map[string]prompttmpl.Target{
	"claude": {
		"haiku":  {Family: "claude", Class: "light"},
		"sonnet": {Family: "claude", Class: "standard"},
		"opus":   {Family: "claude", Class: "strong"},
		"fable":  {Family: "claude", Class: "top"},
	},
	"agy": {
		"flash_lite": {Family: "gemini", Class: "light"},
		"flash":      {Family: "gemini", Class: "standard"},
		"carbon":     {Family: "gemini", Class: "strong"},
		"neon":       {Family: "gemini", Class: "top"},
	},
}

// templateTarget classifies a resolved model or a harness-specific alias.
// An unrecognized or inherited model takes the template's default arms.
func templateTarget(model, harness string) prompttmpl.Target {
	if _, inherited := noModelHarness(harness); inherited {
		return prompttmpl.Target{}
	}
	if target, ok := templateModelTargets[model]; ok {
		return target
	}
	return templateModelAliases[normalizeHarness(harness)][model]
}
