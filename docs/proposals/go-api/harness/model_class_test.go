package harness_test

import (
	"testing"
	"time"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// minimalAdapter implements harness.Adapter directly without embedding Generic
// and without implementing the optional ModelClassifier capability.
type minimalAdapter struct{}

func (minimalAdapter) Name() string                       { return "minimal" }
func (minimalAdapter) Caller(harness.Env) harness.Caller  { return harness.Caller{} }
func (minimalAdapter) OutputLimit(harness.Env) (int, int) { return 0, 0 }
func (minimalAdapter) Resolve(string, string, []harness.Want) map[harness.Want]harness.Child {
	return nil
}
func (minimalAdapter) Tiers() map[string]harness.Tier          { return nil }
func (minimalAdapter) AgentType() string                       { return "" }
func (minimalAdapter) SpawnLine(harness.Spawn) string          { return "" }
func (minimalAdapter) ChildrenDieWithCoordinator() bool        { return false }
func (minimalAdapter) Ended(string) bool                       { return false }
func (minimalAdapter) Limit(harness.Env, string) (int, string) { return 0, "" }
func (minimalAdapter) ResumeLine(string, string) string        { return "" }
func (minimalAdapter) ReadAny(string, []string) (bool, bool)   { return false, false }
func (minimalAdapter) ToolLimit(harness.Env) time.Duration     { return 0 }

var _ harness.Adapter = minimalAdapter{}

type wrappedAdapter struct {
	harness.Adapter
}

func (w wrappedAdapter) Unwrap() harness.Adapter { return w.Adapter }

// taggedAdapter is a non-comparable value decorator (contains a slice field).
type taggedAdapter struct {
	harness.Adapter
	tags []string
}

func (t taggedAdapter) Unwrap() harness.Adapter { return t.Adapter }

type cyclicAdapter struct {
	minimalAdapter
	next harness.Adapter
}

func (c *cyclicAdapter) Unwrap() harness.Adapter { return c.next }

type bogusClassifierAdapter struct {
	minimalAdapter
}

func (bogusClassifierAdapter) ModelClass(string) string { return "not-a-valid-class" }

func TestClassifyModel(t *testing.T) {
	cases := []struct {
		harness string
		model   string
		want    string
	}{
		// claude
		{"claude", "haiku", harness.ModelClassCompact},
		{"claude", "claude-haiku-5-5", harness.ModelClassCompact},
		{"claude", "sonnet", harness.ModelClassStandard},
		{"claude", "claude-sonnet-5-5", harness.ModelClassStandard},
		{"claude", "opus", harness.ModelClassFrontier},
		{"claude", "claude-opus-5-5", harness.ModelClassFrontier},
		{"claude", "fable", harness.ModelClassFrontier},
		{"claude", "unknown-model", harness.ModelClassUnknown},
		{"claude", "", harness.ModelClassUnknown},

		// codex
		{"codex", "gpt-6-luna", harness.ModelClassCompact},
		{"codex", "gpt-5.4-mini", harness.ModelClassCompact},
		{"codex", "gpt-5.4-nano", harness.ModelClassCompact},
		{"codex", "gpt-6.1-sol", harness.ModelClassStandard},
		{"codex", "gpt-6.2-sol", harness.ModelClassStandard},
		{"codex", "gpt-6-astra", harness.ModelClassFrontier},
		{"codex", "gpt-6.2-astra", harness.ModelClassFrontier},
		{"codex", "gpt-6.1-terra", harness.ModelClassFrontier},
		{"codex", "gpt-custom", harness.ModelClassUnknown},
		{"codex", "", harness.ModelClassUnknown},

		// agy
		{"agy", "flash_lite", harness.ModelClassCompact},
		{"agy", "flash", harness.ModelClassStandard},
		{"agy", "pro", harness.ModelClassFrontier},
		{"agy", "inherit", harness.ModelClassUnknown},
		{"agy", "", harness.ModelClassUnknown},

		// pi / Generic / opencode / hermes
		{"pi", "openrouter/deepseek/deepseek-v4.1-flash-1017", harness.ModelClassCompact},
		{"pi", "openrouter/z-ai/glm-5.3-flash", harness.ModelClassCompact},
		{"pi", "deepseek-v4.1-flash", harness.ModelClassCompact},
		{"pi", "gpt-5-mini", harness.ModelClassCompact},
		{"pi", "claude-haiku-5-5", harness.ModelClassCompact},
		{"pi", "gpt-6-luna", harness.ModelClassCompact},
		{"pi", "anthropic/claude-sonnet-4", harness.ModelClassStandard},
		{"pi", "openai/gpt-6.2-sol", harness.ModelClassStandard},
		{"pi", "anthropic/claude-opus-4", harness.ModelClassFrontier},
		{"pi", "openai/gpt-6.2-astra", harness.ModelClassFrontier},
		{"pi", "google/gemini-2.5-pro", harness.ModelClassFrontier},
		{"generic", "deepseek-v4.1-flash-1017", harness.ModelClassCompact},
		{"generic", "gpt-6.2-sol", harness.ModelClassStandard},
		{"generic", "gemini-2.5-pro", harness.ModelClassFrontier},
		{"opencode", "deepseek-v4.1-flash", harness.ModelClassCompact},
		{"opencode", "claude-sonnet-5-5", harness.ModelClassStandard},
		{"opencode", "claude-opus-5-5", harness.ModelClassFrontier},
		{"hermes", "gpt-6-luna", harness.ModelClassCompact},
		{"hermes", "gpt-6.2-sol", harness.ModelClassStandard},
		{"hermes", "gpt-6.2-astra", harness.ModelClassFrontier},

		// harness-dependent bare alias "flash" is unknown without agy context
		{"generic", "flash", harness.ModelClassUnknown},
		{"pi", "flash", harness.ModelClassUnknown},
		{"opencode", "flash", harness.ModelClassUnknown},
		{"hermes", "flash", harness.ModelClassUnknown},

		// token boundary guards (no false positives)
		{"generic", "provider/custom-v1", harness.ModelClassUnknown},
		{"generic", "console/custom-v1", harness.ModelClassUnknown},
		{"generic", "custom-model", harness.ModelClassUnknown},
		{"generic", "", harness.ModelClassUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.harness+"/"+tc.model, func(t *testing.T) {
			if got := harness.ClassifyModel(harness.For(tc.harness), tc.model); got != tc.want {
				t.Errorf("ClassifyModel(For(%q), %q) = %q, want %q", tc.harness, tc.model, got, tc.want)
			}
		})
	}
}

func TestClassifyModelOptionalCapabilityAndUnwrap(t *testing.T) {
	if got := harness.ClassifyModel(nil, "claude-haiku-5-5"); got != harness.ModelClassUnknown {
		t.Errorf("ClassifyModel(nil, ...) = %q, want %q", got, harness.ModelClassUnknown)
	}
	if got := harness.ClassifyModel(minimalAdapter{}, "claude-haiku-5-5"); got != harness.ModelClassUnknown {
		t.Errorf("ClassifyModel(minimalAdapter{}, ...) = %q, want %q", got, harness.ModelClassUnknown)
	}
	if got := harness.ClassifyModel(wrappedAdapter{Adapter: harness.For("agy")}, "flash"); got != harness.ModelClassStandard {
		t.Errorf("ClassifyModel(wrapped(agy), flash) = %q, want %q", got, harness.ModelClassStandard)
	}
	if got := harness.ClassifyModel(wrappedAdapter{Adapter: minimalAdapter{}}, "claude-haiku-5-5"); got != harness.ModelClassUnknown {
		t.Errorf("ClassifyModel(wrapped(minimal), ...) = %q, want %q", got, harness.ModelClassUnknown)
	}
	if got := harness.ClassifyModel(bogusClassifierAdapter{}, "anything"); got != harness.ModelClassUnknown {
		t.Errorf("ClassifyModel(bogusClassifier, ...) = %q, want %q", got, harness.ModelClassUnknown)
	}

	// Nested non-comparable value decorators must unwrap without panicking.
	nested := taggedAdapter{
		Adapter: taggedAdapter{
			Adapter: harness.For("agy"),
			tags:    []string{"inner"},
		},
		tags: []string{"outer"},
	}
	if got := harness.ClassifyModel(nested, "flash"); got != harness.ModelClassStandard {
		t.Errorf("ClassifyModel(nested non-comparable, flash) = %q, want %q", got, harness.ModelClassStandard)
	}

	// Cyclic wrapper chain must terminate cleanly as unknown.
	cycA := &cyclicAdapter{}
	cycB := &cyclicAdapter{next: cycA}
	cycA.next = cycB
	if got := harness.ClassifyModel(cycA, "claude-haiku-5-5"); got != harness.ModelClassUnknown {
		t.Errorf("ClassifyModel(cyclic, ...) = %q, want %q", got, harness.ModelClassUnknown)
	}
}
