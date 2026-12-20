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
	for _, m := range []string{"inherit", "flash_lite", "flash", "pro"} {
		if err := check(m); err != nil {
			t.Errorf("%s refused: %v", m, err)
		}
	}
	for _, m := range []string{"gemini-3.8-flash-high", "", "Flash", "pro ", "opus"} {
		err := check(m)
		if err == nil || !strings.Contains(err.Error(), "inherit, flash_lite, flash, pro") {
			t.Errorf("%q: %v, want a refusal naming the four values", m, err)
		}
	}
	if For("claude").Models().Check != nil {
		t.Error("claude takes any model value")
	}
}
