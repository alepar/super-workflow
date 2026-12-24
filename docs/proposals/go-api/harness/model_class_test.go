package harness_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// minimalAdapter implements harness.Adapter directly without embedding Generic
// and with a zero ModelSpec (nil Classify), testing unwrap fallback when an
// outer wrapper leaves Models() empty.
type minimalAdapter struct{}

func (minimalAdapter) Name() string                              { return "minimal" }
func (minimalAdapter) Identity() harness.IdentitySpec            { return harness.IdentitySpec{} }
func (minimalAdapter) Caller(harness.Env) harness.Caller         { return harness.Caller{} }
func (minimalAdapter) Coordinator() harness.CoordinatorSpec      { return harness.CoordinatorSpec{} }
func (minimalAdapter) Tiers() map[string]harness.Tier            { return nil }
func (minimalAdapter) AgentType() string                         { return "" }
func (minimalAdapter) Models() harness.ModelSpec                 { return harness.ModelSpec{} }
func (minimalAdapter) SpawnLine(harness.Spawn) string            { return "" }
func (minimalAdapter) ResumeLine(string, string) string          { return "" }
func (minimalAdapter) Limits(harness.Env, string) harness.Limits { return harness.Limits{} }
func (minimalAdapter) Transcripts() harness.TranscriptReader     { return nil }
func (minimalAdapter) Headless() harness.Headless                { return nil }

var _ harness.Adapter = minimalAdapter{}

type wrappedAdapter struct {
	harness.Adapter
}

func (w wrappedAdapter) Models() harness.ModelSpec { return harness.ModelSpec{} }
func (w wrappedAdapter) Unwrap() harness.Adapter   { return w.Adapter }

// taggedAdapter is a non-comparable value decorator (contains a slice field).
type taggedAdapter struct {
	harness.Adapter
	tags []string
}

func (t taggedAdapter) Models() harness.ModelSpec { return harness.ModelSpec{} }
func (t taggedAdapter) Unwrap() harness.Adapter   { return t.Adapter }

type cyclicAdapter struct {
	minimalAdapter
	next harness.Adapter
}

func (c *cyclicAdapter) Unwrap() harness.Adapter { return c.next }

type bogusClassifierAdapter struct {
	minimalAdapter
}

func (bogusClassifierAdapter) Models() harness.ModelSpec {
	return harness.ModelSpec{Classify: func(string) string { return "not-a-valid-class" }}
}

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
		{"codex", "gpt-5-mini", harness.ModelClassCompact},
		{"codex", "o3-mini", harness.ModelClassCompact},
		{"codex", "o4-mini", harness.ModelClassCompact},
		{"codex", "gpt-6.1-sol", harness.ModelClassStandard},
		{"codex", "gpt-6.2-sol", harness.ModelClassStandard},
		{"codex", "gpt-6-astra", harness.ModelClassFrontier},
		{"codex", "gpt-6.2-astra", harness.ModelClassFrontier},
		{"codex", "gpt-6.1-terra", harness.ModelClassFrontier},
		{"codex", "gpt-5", harness.ModelClassFrontier},
		{"codex", "gpt-5.4", harness.ModelClassFrontier},
		{"codex", "gpt-5.3-codex", harness.ModelClassFrontier},
		{"codex", "gpt-5-pro", harness.ModelClassFrontier},
		{"codex", "o3", harness.ModelClassFrontier},
		{"codex", "o3-pro", harness.ModelClassFrontier},
		{"codex", "gpt-50", harness.ModelClassUnknown},
		{"codex", "o30", harness.ModelClassUnknown},
		{"codex", "foo3", harness.ModelClassUnknown},
		{"codex", "fable", harness.ModelClassUnknown},
		{"codex", "gpt-custom", harness.ModelClassUnknown},
		{"codex", "", harness.ModelClassUnknown},

		// agy
		{"agy", "flash_lite", harness.ModelClassCompact},
		{"agy", "hydrogen", harness.ModelClassCompact},
		{"agy", "Gemini Hydrogen (Low)", harness.ModelClassCompact},
		{"agy", "gemini-4-hydrogen-low", harness.ModelClassCompact},
		{"agy", "flash", harness.ModelClassStandard},
		{"agy", "helium", harness.ModelClassStandard},
		{"agy", "Gemini Helium (High)", harness.ModelClassStandard},
		{"agy", "gemini-4-helium-high", harness.ModelClassStandard},
		{"agy", "gemini-3.8-flash-low", harness.ModelClassStandard},
		{"agy", "gemini-3.8-flash-high", harness.ModelClassStandard},
		{"agy", "pro", harness.ModelClassFrontier},
		{"agy", "carbon", harness.ModelClassFrontier},
		{"agy", "Gemini Carbon (High)", harness.ModelClassFrontier},
		{"agy", "Gemini Carbon (Medium)", harness.ModelClassFrontier},
		{"agy", "Orchestrator (Carbon)", harness.ModelClassFrontier},
		{"agy", "gemini-4-carbon-high", harness.ModelClassFrontier},
		{"agy", "neon", harness.ModelClassFrontier},
		{"agy", "Gemini Neon (High)", harness.ModelClassFrontier},
		{"agy", "Orchestrator (Neon)", harness.ModelClassFrontier},
		{"agy", "gemini-4-neon-medium", harness.ModelClassFrontier},
		{"agy", "inherit", harness.ModelClassUnknown},
		{"agy", "", harness.ModelClassUnknown},

		// pi / Generic / opencode / hermes
		{"pi", "openrouter/deepseek/deepseek-v4.1-flash-1017", harness.ModelClassCompact},
		{"pi", "openrouter/z-ai/glm-5.3-flash", harness.ModelClassFrontier},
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
		{"generic", "gemini-3.8-flash-low", harness.ModelClassStandard},
		{"generic", "gemini-3.8-flash-high", harness.ModelClassStandard},
		{"generic", "gpt-5.4", harness.ModelClassFrontier},
		{"generic", "o3", harness.ModelClassFrontier},
		{"generic", "gpt-50", harness.ModelClassUnknown},
		{"generic", "o30", harness.ModelClassUnknown},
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
	if got := harness.LookupModelTarget(cycA, "flash"); got != (harness.ModelTarget{}) {
		t.Errorf("LookupModelTarget(cyclic, flash) = %+v, want empty", got)
	}
}

func TestTierModelClassConsistency(t *testing.T) {
	classRank := map[string]int{
		harness.ModelClassCompact:  1,
		harness.ModelClassStandard: 2,
		harness.ModelClassFrontier: 3,
	}
	for _, h := range harness.Names() {
		a := harness.For(h)
		tiers := a.Tiers()
		if len(tiers) == 0 {
			continue
		}
		for tier, tm := range tiers {
			if tm.Model == "" || tm.Model == "inherit" {
				if got := harness.ClassifyModel(a, tm.Model); got != harness.ModelClassUnknown {
					t.Errorf("%s tier %s (%q): ClassifyModel = %q, want unknown", h, tier, tm.Model, got)
				}
				if got := harness.LookupModelTarget(a, tm.Model); got != (harness.ModelTarget{}) {
					t.Errorf("%s tier %s (%q): LookupModelTarget = %+v, want empty", h, tier, tm.Model, got)
				}
				continue
			}
			target := harness.LookupModelTarget(a, tm.Model)
			if target.Family == "" || target.Class == "" {
				t.Errorf("%s tier %s (%q): LookupModelTarget = %+v, want catalogued target", h, tier, tm.Model, target)
			}
			gotClass := harness.ClassifyModel(a, tm.Model)
			wantClass := harness.ModelClassForTemplateClass(target.Class)
			if gotClass != wantClass || gotClass == harness.ModelClassUnknown {
				t.Errorf("%s tier %s (%q): ClassifyModel = %q, ModelClassForTemplateClass(%q) = %q", h, tier, tm.Model, gotClass, target.Class, wantClass)
			}
			switch tier {
			case "light":
				if gotClass != harness.ModelClassCompact {
					t.Errorf("%s light (%q) classified as %q, want compact", h, tm.Model, gotClass)
				}
			case "standard":
				if light, ok := tiers["light"]; ok && tm.Model != light.Model && gotClass != harness.ModelClassStandard {
					t.Errorf("%s standard (%q) classified as %q, want standard", h, tm.Model, gotClass)
				}
				if light, ok := tiers["light"]; ok && classRank[gotClass] < classRank[harness.ClassifyModel(a, light.Model)] {
					t.Errorf("%s standard (%q) ranked below light (%q)", h, tm.Model, light.Model)
				}
				if strong, ok := tiers["strong"]; ok && classRank[gotClass] > classRank[harness.ClassifyModel(a, strong.Model)] {
					t.Errorf("%s standard (%q) ranked above strong (%q)", h, tm.Model, strong.Model)
				}
			case "strong", "top":
				if gotClass != harness.ModelClassFrontier {
					t.Errorf("%s %s (%q) classified as %q, want frontier", h, tier, tm.Model, gotClass)
				}
			}
		}
	}
}

func TestCatalogAndAliasModelClassAgreement(t *testing.T) {
	concrete := map[string]harness.ModelTarget{
		"claude-haiku-5-5":      {Family: "claude", Class: "light"},
		"claude-sonnet-5-5":     {Family: "claude", Class: "standard"},
		"claude-opus-5-5":       {Family: "claude", Class: "strong"},
		"gpt-6-luna":            {Family: "gpt", Class: "light"},
		"gpt-6.2-sol":           {Family: "gpt", Class: "standard"},
		"gpt-6.1-terra":         {Family: "gpt", Class: "strong"},
		"gpt-6.2-astra":         {Family: "gpt", Class: "top"},
		"gemini-3.8-flash-low":  {Family: "gemini", Class: "standard"},
		"gemini-3.8-flash-high": {Family: "gemini", Class: "standard"},
		"openrouter/deepseek/deepseek-v4.1-flash-1017": {Family: "open", Class: "light"},
		"openrouter/z-ai/glm-5.3-flash":                {Family: "open", Class: "strong"},
	}
	for _, h := range []string{"claude", "codex", "agy", "pi", "opencode", "hermes", "generic"} {
		a := harness.For(h)
		for model, want := range concrete {
			if got := harness.LookupModelTarget(a, model); got != want {
				t.Errorf("LookupModelTarget(%s, %q) = %+v, want %+v", h, model, got, want)
			}
			wantCls := harness.ModelClassForTemplateClass(want.Class)
			if gotCls := harness.ClassifyModel(a, model); gotCls != wantCls {
				t.Errorf("ClassifyModel(%s, %q) = %q, want %q", h, model, gotCls, wantCls)
			}
		}
	}

	aliases := []struct {
		harness string
		alias   string
		want    harness.ModelTarget
	}{
		{"claude", "haiku", harness.ModelTarget{Family: "claude", Class: "light"}},
		{"claude", "sonnet", harness.ModelTarget{Family: "claude", Class: "standard"}},
		{"claude", "opus", harness.ModelTarget{Family: "claude", Class: "strong"}},
		{"claude", "fable", harness.ModelTarget{Family: "claude", Class: "top"}},
		{"agy", "flash_lite", harness.ModelTarget{Family: "gemini", Class: "light"}},
		{"agy", "hydrogen", harness.ModelTarget{Family: "gemini", Class: "light"}},
		{"agy", "Gemini Hydrogen (Low)", harness.ModelTarget{Family: "gemini", Class: "light"}},
		{"agy", "gemini-4-hydrogen-low", harness.ModelTarget{Family: "gemini", Class: "light"}},
		{"agy", "flash", harness.ModelTarget{Family: "gemini", Class: "standard"}},
		{"agy", "helium", harness.ModelTarget{Family: "gemini", Class: "standard"}},
		{"agy", "Gemini Helium (High)", harness.ModelTarget{Family: "gemini", Class: "standard"}},
		{"agy", "gemini-4-helium-high", harness.ModelTarget{Family: "gemini", Class: "standard"}},
		{"agy", "pro", harness.ModelTarget{Family: "gemini", Class: "strong"}},
		{"agy", "carbon", harness.ModelTarget{Family: "gemini", Class: "strong"}},
		{"agy", "Gemini Carbon (High)", harness.ModelTarget{Family: "gemini", Class: "strong"}},
		{"agy", "Orchestrator (Carbon)", harness.ModelTarget{Family: "gemini", Class: "strong"}},
		{"agy", "gemini-4-carbon-high", harness.ModelTarget{Family: "gemini", Class: "strong"}},
		{"agy", "neon", harness.ModelTarget{Family: "gemini", Class: "top"}},
		{"agy", "Gemini Neon (High)", harness.ModelTarget{Family: "gemini", Class: "top"}},
		{"agy", "Orchestrator (Neon)", harness.ModelTarget{Family: "gemini", Class: "top"}},
		{"agy", "gemini-4-neon-medium", harness.ModelTarget{Family: "gemini", Class: "top"}},
	}
	for _, tc := range aliases {
		for _, a := range []harness.Adapter{harness.For(tc.harness), wrappedAdapter{Adapter: harness.For(tc.harness)}} {
			if got := harness.LookupModelTarget(a, tc.alias); got != tc.want {
				t.Errorf("LookupModelTarget(%s, %q) = %+v, want %+v", tc.harness, tc.alias, got, tc.want)
			}
			wantCls := harness.ModelClassForTemplateClass(tc.want.Class)
			if gotCls := harness.ClassifyModel(a, tc.alias); gotCls != wantCls {
				t.Errorf("ClassifyModel(%s, %q) = %q, want %q", tc.harness, tc.alias, gotCls, wantCls)
			}
		}
	}
}

func TestDiscoverModelsAndDiscoveryHint(t *testing.T) {
	harness.ResetModelDiscoveryCache()
	t.Cleanup(harness.ResetModelDiscoveryCache)

	// 1. DiscoveryHint presence and Unwrap() delegation.
	for _, tc := range []struct {
		name string
		want string
	}{
		{"agy", "agy models"},
		{"claude", "opus, sonnet, haiku, opusplan, default"},
		{"codex", "models_cache.json"},
		{"pi", "pi --list-models"},
	} {
		a := harness.For(tc.name)
		hint := harness.ModelDiscoveryHint(a)
		if !strings.Contains(hint, tc.want) {
			t.Errorf("ModelDiscoveryHint(%s) = %q, want substring %q", tc.name, hint, tc.want)
		}
		if wHint := harness.ModelDiscoveryHint(wrappedAdapter{Adapter: a}); wHint != hint {
			t.Errorf("ModelDiscoveryHint(wrapped(%s)) = %q, want %q", tc.name, wHint, hint)
		}
	}

	// 2. agy DiscoverModels: fake script with header + <slug>\t<Display Name> lines, interactive vs headless, and missing binary fallback.
	fakeBinDir := t.TempDir()
	fakeAgy := filepath.Join(fakeBinDir, "agy")
	const agyScript = "#!/bin/sh\n" +
		"if [ \"$1\" = \"models\" ]; then\n" +
		"  printf 'Fetching available models...\\n'\n" +
		"  printf 'gemini-4-neon-high\\tGemini Neon (High)\\n'\n" +
		"  printf 'gemini-4-carbon-high\\tGemini Carbon (High)\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakeAgy, []byte(agyScript), 0o755); err != nil {
		t.Fatal(err)
	}
	envWithPath := func(dir string) harness.Env {
		return func(k string) string {
			if k == "PATH" {
				return dir
			}
			return os.Getenv(k)
		}
	}

	gotInt, err := harness.DiscoverModels(context.Background(), wrappedAdapter{Adapter: harness.For("agy")}, envWithPath(fakeBinDir), "", false)
	if err != nil {
		t.Fatalf("DiscoverModels(agy, interactive): %v", err)
	}
	wantInt := []string{"inherit", "flash_lite", "flash", "pro", "Gemini Neon (High)", "Gemini Carbon (High)"}
	if !reflect.DeepEqual(gotInt, wantInt) {
		t.Fatalf("DiscoverModels(agy, interactive) = %v, want %v", gotInt, wantInt)
	}

	gotHL, err := harness.DiscoverModels(context.Background(), harness.For("agy"), envWithPath(fakeBinDir), "", true)
	if err != nil {
		t.Fatalf("DiscoverModels(agy, headless): %v", err)
	}
	wantHL := []string{"inherit", "gemini-4-neon-high", "gemini-4-carbon-high"}
	if !reflect.DeepEqual(gotHL, wantHL) {
		t.Fatalf("DiscoverModels(agy, headless) = %v, want %v", gotHL, wantHL)
	}

	emptyDir := t.TempDir()
	if gotMissing, err := harness.DiscoverModels(context.Background(), harness.For("agy"), envWithPath(emptyDir), "", false); err != nil || gotMissing != nil {
		t.Fatalf("DiscoverModels(agy, missing bin) = (%v, %v), want (nil, nil)", gotMissing, err)
	}

	// 3. codex DiscoverModels: temp CODEX_HOME/models_cache.json and missing cache fallback.
	codexDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexDir, "models_cache.json"), []byte(`{"models":[{"slug":"gpt-5.3-codex"},{"slug":"gpt-5.4-mini"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	codexEnv := func(dir string) harness.Env {
		return func(k string) string {
			if k == "CODEX_HOME" {
				return dir
			}
			return os.Getenv(k)
		}
	}
	gotCodex, err := harness.DiscoverModels(context.Background(), harness.For("codex"), codexEnv(codexDir), "", false)
	if err != nil || !reflect.DeepEqual(gotCodex, []string{"gpt-5.3-codex", "gpt-5.4-mini"}) {
		t.Fatalf("DiscoverModels(codex) = (%v, %v), want [gpt-5.3-codex gpt-5.4-mini]", gotCodex, err)
	}
	if gotNoCache, err := harness.DiscoverModels(context.Background(), harness.For("codex"), codexEnv(t.TempDir()), "", false); err != nil || gotNoCache != nil {
		t.Fatalf("DiscoverModels(codex, missing cache) = (%v, %v), want (nil, nil)", gotNoCache, err)
	}

	// 4. pi DiscoverModels: table output and unauthenticated fallback.
	fakePi := filepath.Join(fakeBinDir, "pi")
	const piScript = "#!/bin/sh\n" +
		"if [ \"$1\" = \"--list-models\" ]; then\n" +
		"  printf 'provider  model               context\\n'\n" +
		"  printf 'openrouter  z-ai/glm-5.3-flash  1.0M\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(fakePi, []byte(piScript), 0o755); err != nil {
		t.Fatal(err)
	}
	gotPi, err := harness.DiscoverModels(context.Background(), harness.For("pi"), envWithPath(fakeBinDir), "", false)
	if err != nil || !slices.Contains(gotPi, "openrouter/z-ai/glm-5.3-flash") {
		t.Fatalf("DiscoverModels(pi) = (%v, %v), want openrouter/z-ai/glm-5.3-flash", gotPi, err)
	}

	unauthDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unauthDir, "pi"), []byte("#!/bin/sh\nprintf 'Warning: No models available.\\n'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if gotUnauth, err := harness.DiscoverModels(context.Background(), harness.For("pi"), envWithPath(unauthDir), "", false); err != nil || gotUnauth != nil {
		t.Fatalf("DiscoverModels(pi, unauth) = (%v, %v), want (nil, nil)", gotUnauth, err)
	}
}
