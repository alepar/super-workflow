package wf

import (
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

func TestTemplateTargetUsesConcreteModelAndScopedAliases(t *testing.T) {
	for _, test := range []struct {
		model, harness string
		family, class  string
	}{
		{"haiku", "claude", "claude", "light"},
		{"sonnet", "claude", "claude", "standard"},
		{"opus", "claude", "claude", "strong"},
		{"fable", "claude-code", "claude", "top"},
		{"fable", "codex", "", ""},
		{"claude-haiku-5-5", "codex", "claude", "light"},
		{"claude-sonnet-5-5", "", "claude", "standard"},
		{"claude-opus-5-5", "", "claude", "strong"},
		{"gpt-6-luna", "codex", "gpt", "light"},
		{"gpt-6.2-sol", "codex", "gpt", "standard"},
		{"gpt-6.1-terra", "codex", "gpt", "strong"},
		{"gpt-6.2-astra", "generic", "gpt", "top"},
		{"gpt-6.2-astra", "opencode", "", ""},
		{"gpt-6.2-astra-future", "codex", "", ""},
		{"flash_lite", "agy", "gemini", "light"},
		{"flash", "agy", "gemini", "standard"},
		{"flash", "generic", "", ""},
		{"gemini-3.8-flash-low", "", "gemini", "standard"},
		{"gemini-3.8-flash-high", "", "gemini", "standard"},
		{"pro", "agy", "gemini", "strong"},
		{"pro", "codex", "", ""},
		{"carbon", "agy", "gemini", "strong"},
		{"neon", "agy", "gemini", "top"},
		{"openrouter/deepseek/deepseek-v4.1-flash-1017", "pi", "open", "light"},
		{"openrouter/z-ai/glm-5.3-flash", "pi", "open", "strong"},
		{"inherit", "agy", "", ""},
		{"", "claude", "", ""},
	} {
		t.Run(test.harness+"/"+test.model, func(t *testing.T) {
			want := prompttmpl.Target{Family: test.family, Class: test.class}
			if got := templateTarget(test.model, test.harness); got != want {
				t.Errorf("target = %+v, want %+v", got, want)
			}
			if test.class != "" {
				wantCls := harness.ModelClassForTemplateClass(test.class)
				if gotCls := resolveModelClass(test.model, test.harness); gotCls != wantCls {
					t.Errorf("resolveModelClass(%q, %q) = %q, want %q", test.model, test.harness, gotCls, wantCls)
				}
			}
		})
	}
}
