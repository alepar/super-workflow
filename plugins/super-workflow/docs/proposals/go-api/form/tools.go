package form

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// BuiltinToolsDefault is the sole-element sentinel that restores the
	// harness default built-in tool set on merge.
	BuiltinToolsDefault = "default"
	// BuiltinToolsNone is the sole-element sentinel that disables all built-in
	// tools on harnesses that support it (e.g. Claude `--tools ""`).
	BuiltinToolsNone = "none"
)

var (
	// ErrNotBuiltinToolName is the refusal of an invalid bare built-in tool name.
	ErrNotBuiltinToolName = errors.New("invalid built-in tool name")
	// ErrNotBuiltinToolsFlag is the refusal of an invalid built-in tools flag list.
	ErrNotBuiltinToolsFlag = errors.New("want comma-separated built-in tool names (or \"default\" or \"none\")")
	// ErrNotRoleBuiltinToolsFlag is the refusal of a string not in <role>=<tool1[,tool2...]> form.
	ErrNotRoleBuiltinToolsFlag = errors.New("want <role>=<tool1[,tool2...]>")
	// ErrNotRoleSkillPathFlag is the refusal of a string not in <role>=<absolute-path> form.
	ErrNotRoleSkillPathFlag = errors.New("want <role>=<absolute-path>")
)

// BuiltinToolName is the grammar of one bare built-in tool identifier (or one
// of the sentinels "default" / "none").
type BuiltinToolName struct{}

func (BuiltinToolName) Name() string { return "builtin-tool-name" }
func (BuiltinToolName) Samples() []string {
	return []string{"Bash", "Read", "Grep", "Glob", BuiltinToolsDefault, BuiltinToolsNone}
}

func (BuiltinToolName) Check(s string) error {
	return CheckBuiltinToolName(s)
}

// CheckBuiltinToolName validates one bare built-in tool name: non-empty, valid
// UTF-8, no leading '-', no whitespace/commas/control characters, and no
// permission-pattern parentheses '(' or ')'.
func CheckBuiltinToolName(s string) error {
	if s == "" {
		return fmt.Errorf("%w: empty tool name", ErrNotBuiltinToolName)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: invalid UTF-8", ErrNotBuiltinToolName)
	}
	if s[0] == '-' {
		return fmt.Errorf("%w: %q must not start with '-'", ErrNotBuiltinToolName, s)
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: %q contains whitespace or control characters", ErrNotBuiltinToolName, s)
		}
		if r == ',' || r == '(' || r == ')' {
			return fmt.Errorf("%w: %q must be a bare tool name (no commas or parentheses)", ErrNotBuiltinToolName, s)
		}
	}
	return nil
}

// CheckBuiltinTools validates a slice of built-in tool names: every entry must
// satisfy CheckBuiltinToolName, and the sentinels "default" and "none" are
// valid only as a sole element.
func CheckBuiltinTools(names []string) error {
	for _, name := range names {
		if err := CheckBuiltinToolName(name); err != nil {
			return err
		}
	}
	if len(names) > 1 {
		for _, name := range names {
			if name == BuiltinToolsDefault || name == BuiltinToolsNone {
				return fmt.Errorf("%w: sentinel %q must be the sole element", ErrNotBuiltinToolName, name)
			}
		}
	}
	return nil
}

// BuiltinToolsFlag is the CLI flag grammar "<tool1>[,<tool2>...]" (or sole
// "default" / "none") for --headless-builtin-tools.
type BuiltinToolsFlag struct{}

func (BuiltinToolsFlag) Name() string { return "builtin-tools-flag" }
func (BuiltinToolsFlag) Samples() []string {
	return []string{"Bash,Read,Grep", "Read", BuiltinToolsDefault, BuiltinToolsNone}
}

func (BuiltinToolsFlag) Check(s string) error {
	_, err := ParseBuiltinToolsFlag(s)
	return err
}

// ParseBuiltinToolsFlag parses a comma-separated list of bare built-in tool
// names (or sole "default" / "none").
func ParseBuiltinToolsFlag(s string) ([]string, error) {
	if s == "" || !utf8.ValidString(s) {
		return nil, fmt.Errorf("%w: got %q", ErrNotBuiltinToolsFlag, s)
	}
	parts := strings.Split(s, ",")
	if err := CheckBuiltinTools(parts); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNotBuiltinToolsFlag, err)
	}
	return parts, nil
}

// FormatBuiltinToolsFlag formats built-in tool names as a comma-separated list.
func FormatBuiltinToolsFlag(names []string) string {
	return strings.Join(names, ",")
}

// RoleBuiltinToolsFlag is the CLI flag grammar "<role>=<tool1[,tool2...]>" for
// --headless-role-builtin-tools.
type RoleBuiltinToolsFlag struct{}

func (RoleBuiltinToolsFlag) Name() string { return "role-builtin-tools-flag" }
func (RoleBuiltinToolsFlag) Samples() []string {
	return []string{"scout=Read,Grep,Glob", "main/Judge=none", "worker=default"}
}

func (RoleBuiltinToolsFlag) Check(s string) error {
	_, _, err := ParseRoleBuiltinToolsFlag(s)
	return err
}

// ParseRoleBuiltinToolsFlag parses "<role>=<tool1[,tool2...]>".
func ParseRoleBuiltinToolsFlag(s string) (role string, names []string, err error) {
	r, rest, found := strings.Cut(s, "=")
	if !found || !validRoleToken(r) {
		return "", nil, fmt.Errorf("%w: got %q", ErrNotRoleBuiltinToolsFlag, s)
	}
	names, err = ParseBuiltinToolsFlag(rest)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrNotRoleBuiltinToolsFlag, err)
	}
	return r, names, nil
}

// FormatRoleBuiltinToolsFlag formats role and names as "<role>=<tool1[,tool2...]>".
func FormatRoleBuiltinToolsFlag(role string, names []string) string {
	return role + "=" + FormatBuiltinToolsFlag(names)
}

// RoleSkillPathFlag is the CLI flag grammar "<role>=<absolute-path>" for
// --headless-role-disable-skill.
type RoleSkillPathFlag struct{}

func (RoleSkillPathFlag) Name() string { return "role-skill-path-flag" }
func (RoleSkillPathFlag) Samples() []string {
	return []string{"scout=/workspace/skills/heavy/SKILL.md", "main/Judge=/etc/skills/a/SKILL.md"}
}

func (RoleSkillPathFlag) Check(s string) error {
	_, _, err := ParseRoleSkillPathFlag(s)
	return err
}

// ParseRoleSkillPathFlag parses "<role>=<absolute-path>".
func ParseRoleSkillPathFlag(s string) (role, path string, err error) {
	r, p, found := strings.Cut(s, "=")
	if !found || !validRoleToken(r) {
		return "", "", fmt.Errorf("%w: got %q", ErrNotRoleSkillPathFlag, s)
	}
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || trimmed != p || p[0] == '-' || !utf8.ValidString(p) || hasControl(p) || !filepath.IsAbs(p) {
		return "", "", fmt.Errorf("%w: got %q", ErrNotRoleSkillPathFlag, s)
	}
	return r, p, nil
}

// FormatRoleSkillPathFlag formats role and path as "<role>=<path>".
func FormatRoleSkillPathFlag(role, path string) string {
	return role + "=" + path
}

func init() {
	Register[BuiltinToolName]()
	Register[BuiltinToolsFlag]()
	Register[RoleBuiltinToolsFlag]()
	Register[RoleSkillPathFlag]()
}
