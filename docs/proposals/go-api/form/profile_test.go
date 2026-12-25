package form_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

func TestProfileName(t *testing.T) {
	valid := []string{
		"tri-harness",
		"fast_dev",
		"v2.prod",
		"A",
		"0",
		"none-like",
		"None",
		strings.Repeat("a", 64),
	}
	for _, s := range valid {
		if err := form.CheckProfileName(s); err != nil {
			t.Errorf("CheckProfileName(%q) = %v, want nil", s, err)
		}
		got, err := form.Parse[form.ProfileName](s)
		if err != nil || got.String() != s {
			t.Errorf("Parse[ProfileName](%q) = (%q, %v)", s, got, err)
		}
	}

	invalid := []string{
		"",
		"none",
		"-leading",
		".leading",
		"_leading",
		"has space",
		"has/slash",
		"has=eq",
		"has:colon",
		"bad\x00nul",
		"bad\xffutf8",
		strings.Repeat("a", 65),
	}
	for _, s := range invalid {
		err := form.CheckProfileName(s)
		if err == nil {
			t.Errorf("CheckProfileName(%q) accepted, want error", s)
			continue
		}
		if !errors.Is(err, form.ErrNotProfileName) {
			t.Errorf("CheckProfileName(%q) error = %v, want ErrNotProfileName", s, err)
		}
	}
}

func TestRoleSandboxFlag(t *testing.T) {
	cases := []struct {
		raw  string
		role string
		mode string
	}{
		{"critique=read-only", "critique", "read-only"},
		{"main/Design=off", "main/Design", "off"},
		{"code=workspace-write", "code", "workspace-write"},
		{"roast_code=danger-full-access", "roast_code", "danger-full-access"},
		{"sub/child/Judge=inherit", "sub/child/Judge", "inherit"},
	}
	for _, tc := range cases {
		role, mode, err := form.ParseRoleSandboxFlag(tc.raw)
		if err != nil || role != tc.role || mode != tc.mode {
			t.Fatalf("ParseRoleSandboxFlag(%q) = (%q, %q, %v), want (%q, %q, nil)",
				tc.raw, role, mode, err, tc.role, tc.mode)
		}
		if got := form.FormatRoleSandboxFlag(role, mode); got != tc.raw {
			t.Errorf("FormatRoleSandboxFlag(%q, %q) = %q, want %q", role, mode, got, tc.raw)
		}
		parsed, err := form.Parse[form.RoleSandboxFlag](tc.raw)
		if err != nil || parsed.String() != tc.raw {
			t.Errorf("Parse[RoleSandboxFlag](%q) = (%q, %v)", tc.raw, parsed, err)
		}
	}

	invalid := []string{
		"",
		"critique",
		"critique=",
		"=off",
		"bad role=off",
		"critique=bad mode",
		"critique=off=extra",
		"critique=off\n",
		"\x00=off",
		"critique=\xff",
	}
	for _, bad := range invalid {
		_, _, err := form.ParseRoleSandboxFlag(bad)
		if err == nil {
			t.Errorf("ParseRoleSandboxFlag(%q) accepted, want error", bad)
			continue
		}
		if !errors.Is(err, form.ErrNotRoleSandboxFlag) {
			t.Errorf("ParseRoleSandboxFlag(%q) error = %v, want ErrNotRoleSandboxFlag", bad, err)
		}
	}
}
