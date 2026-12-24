package harness

import (
	"strings"
	"testing"
)

func TestAgyCheckModel(t *testing.T) {
	check := For("agy").Models().Check
	if check == nil {
		t.Fatal("agy must supply Models().Check")
	}
	for _, m := range []string{
		"inherit", "flash_lite", "flash", "pro",
		"Gemini Neon (High)", "Gemini Carbon (High)", "Gemini Carbon (Medium)",
		"Gemini Helium (XHigh)", "Gemini Hydrogen (Low)",
		"Orchestrator (Neon)", "Orchestrator (Carbon)",
	} {
		if err := check(m); err != nil {
			t.Errorf("%s refused: %v", m, err)
		}
	}
	for _, m := range []string{
		"gemini-3.8-flash-high", "gemini-4-neon-medium",
		"", " ", "Flash", "pro ", " Gemini Neon (High)", "Gemini Neon (High) ",
		"Gemini  Neon (High)", "Gemini\tNeon", "Gemini\nNeon", "--flag", "opus", "gpt-6.2-astra",
	} {
		err := check(m)
		if err == nil || !strings.Contains(err.Error(), "inherit, flash_lite, flash, pro") {
			t.Errorf("%q: %v, want a refusal naming the four values", m, err)
		}
	}
	clCheck := For("claude").Models().Check
	if clCheck == nil {
		t.Fatal("claude must supply structural Models().Check")
	}
	if err := clCheck("claude-opus-4-6"); err != nil {
		t.Errorf("claude refused valid slug: %v", err)
	}
	if err := clCheck("Gemini Neon (High)"); err == nil {
		t.Error("claude accepted space-containing Antigravity display name")
	}
}
