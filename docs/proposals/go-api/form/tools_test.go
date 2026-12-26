package form_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
)

func TestBuiltinToolNameAndFlags(t *testing.T) {
	for _, ok := range []string{"Bash", "Read", "Grep", "Glob", "WebSearch", "default", "none"} {
		if err := form.CheckBuiltinToolName(ok); err != nil {
			t.Errorf("CheckBuiltinToolName(%q) = %v, want nil", ok, err)
		}
		got, err := form.Parse[form.BuiltinToolName](ok)
		if err != nil || got.String() != ok {
			t.Errorf("Parse[BuiltinToolName](%q) = (%q, %v)", ok, got, err)
		}
	}

	for _, bad := range []string{
		"",
		"-tools",
		"--bad",
		"Bash(git *)",
		"Read)",
		"(Read",
		"Bash Read",
		"Bash,Read",
		"Read\t",
		"Read\n",
		"Read\x00",
		"bad\xff",
	} {
		err := form.CheckBuiltinToolName(bad)
		if err == nil {
			t.Errorf("CheckBuiltinToolName(%q) accepted, want error", bad)
			continue
		}
		if !errors.Is(err, form.ErrNotBuiltinToolName) {
			t.Errorf("CheckBuiltinToolName(%q) err = %v, want ErrNotBuiltinToolName", bad, err)
		}
	}

	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"Read", []string{"Read"}},
		{"Bash,Read,Grep", []string{"Bash", "Read", "Grep"}},
		{"default", []string{"default"}},
		{"none", []string{"none"}},
	} {
		got, err := form.ParseBuiltinToolsFlag(tc.raw)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("ParseBuiltinToolsFlag(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
		if formatted := form.FormatBuiltinToolsFlag(got); formatted != tc.raw {
			t.Errorf("FormatBuiltinToolsFlag(%v) = %q, want %q", got, formatted, tc.raw)
		}
		if p, err := form.Parse[form.BuiltinToolsFlag](tc.raw); err != nil || p.String() != tc.raw {
			t.Errorf("Parse[BuiltinToolsFlag](%q) = (%q, %v)", tc.raw, p, err)
		}
	}

	for _, bad := range []string{
		"",
		",",
		"Read,",
		",Read",
		"Read,,Grep",
		"default,Read",
		"Read,default",
		"none,Read",
		"Read,none",
		"default,none",
		"default,default",
		"none,none",
		"Bash(git *)",
		"-x",
		"Read, Grep",
	} {
		if _, err := form.ParseBuiltinToolsFlag(bad); !errors.Is(err, form.ErrNotBuiltinToolsFlag) {
			t.Errorf("ParseBuiltinToolsFlag(%q) err = %v, want ErrNotBuiltinToolsFlag", bad, err)
		}
	}
}

func TestRoleBuiltinToolsAndSkillPathFlags(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		role  string
		names []string
	}{
		{"scout=Read,Grep", "scout", []string{"Read", "Grep"}},
		{"main/Judge=none", "main/Judge", []string{"none"}},
		{"worker=default", "worker", []string{"default"}},
	} {
		role, names, err := form.ParseRoleBuiltinToolsFlag(tc.raw)
		if err != nil || role != tc.role || !slices.Equal(names, tc.names) {
			t.Fatalf("ParseRoleBuiltinToolsFlag(%q) = (%q, %v, %v)", tc.raw, role, names, err)
		}
		if formatted := form.FormatRoleBuiltinToolsFlag(role, names); formatted != tc.raw {
			t.Errorf("FormatRoleBuiltinToolsFlag = %q, want %q", formatted, tc.raw)
		}
		if p, err := form.Parse[form.RoleBuiltinToolsFlag](tc.raw); err != nil || p.String() != tc.raw {
			t.Errorf("Parse[RoleBuiltinToolsFlag](%q) = (%q, %v)", tc.raw, p, err)
		}
	}
	for _, bad := range []string{
		"",
		"scout",
		"=Read",
		"scout=",
		"bad role=Read",
		"scout=default,Read",
		"scout=none,Bash",
		"scout=Bash(git *)",
	} {
		if _, _, err := form.ParseRoleBuiltinToolsFlag(bad); !errors.Is(err, form.ErrNotRoleBuiltinToolsFlag) {
			t.Errorf("ParseRoleBuiltinToolsFlag(%q) err = %v, want ErrNotRoleBuiltinToolsFlag", bad, err)
		}
	}

	for _, tc := range []struct {
		raw  string
		role string
		path string
	}{
		{"scout=/ws/skills/heavy/SKILL.md", "scout", "/ws/skills/heavy/SKILL.md"},
		{"main/Judge=/etc/skills/my skill/SKILL.md", "main/Judge", "/etc/skills/my skill/SKILL.md"},
	} {
		role, p, err := form.ParseRoleSkillPathFlag(tc.raw)
		if err != nil || role != tc.role || p != tc.path {
			t.Fatalf("ParseRoleSkillPathFlag(%q) = (%q, %q, %v)", tc.raw, role, p, err)
		}
		if formatted := form.FormatRoleSkillPathFlag(role, p); formatted != tc.raw {
			t.Errorf("FormatRoleSkillPathFlag = %q, want %q", formatted, tc.raw)
		}
		if parsed, err := form.Parse[form.RoleSkillPathFlag](tc.raw); err != nil || parsed.String() != tc.raw {
			t.Errorf("Parse[RoleSkillPathFlag](%q) = (%q, %v)", tc.raw, parsed, err)
		}
	}
	for _, bad := range []string{
		"",
		"scout",
		"=a",
		"=/abs/SKILL.md",
		"scout=",
		"scout=relative/SKILL.md",
		"scout= /abs/SKILL.md",
		"scout=/abs/SKILL.md ",
		"scout=-/abs/SKILL.md",
		"scout=/abs/\x00/SKILL.md",
		"bad role=/abs/SKILL.md",
	} {
		if _, _, err := form.ParseRoleSkillPathFlag(bad); !errors.Is(err, form.ErrNotRoleSkillPathFlag) {
			t.Errorf("ParseRoleSkillPathFlag(%q) err = %v, want ErrNotRoleSkillPathFlag", bad, err)
		}
	}
}
