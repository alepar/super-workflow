package form

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ProfileNone is the reserved profile name that disables profile loading
// (--profile none or default = "none").
const ProfileNone = "none"

const maxProfileNameBytes = 64

var (
	// ErrNotProfileName is the refusal of an invalid profile identifier.
	ErrNotProfileName = errors.New("invalid profile name")
	// ErrNotRoleSandboxFlag is the refusal of a string not in <role>=<mode> form.
	ErrNotRoleSandboxFlag = errors.New("want <role>=<mode>")
)

// ProfileName is the grammar of a named run profile in profiles.toml:
// 1..64 bytes of [A-Za-z0-9][A-Za-z0-9._-]*, excluding reserved "none".
type ProfileName struct{}

func (ProfileName) Name() string { return "profile-name" }
func (ProfileName) Samples() []string {
	return []string{"tri-harness", "fast_dev", "v2.prod", "A1"}
}

func (ProfileName) Check(s string) error {
	return CheckProfileName(s)
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// CheckProfileName validates a profile identifier: non-empty, at most 64 bytes,
// valid UTF-8, starts with [A-Za-z0-9], remaining bytes in [A-Za-z0-9._-], and
// not the reserved opt-out name "none".
func CheckProfileName(s string) error {
	if s == "" {
		return fmt.Errorf("%w: empty profile name", ErrNotProfileName)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: invalid UTF-8", ErrNotProfileName)
	}
	if len(s) > maxProfileNameBytes {
		return fmt.Errorf("%w: %q exceeds %d bytes", ErrNotProfileName, s, maxProfileNameBytes)
	}
	if s == ProfileNone {
		return fmt.Errorf("%w: %q is reserved for profile opt-out", ErrNotProfileName, s)
	}
	if !isASCIIAlphaNum(s[0]) {
		return fmt.Errorf("%w: %q must start with an ASCII letter or digit", ErrNotProfileName, s)
	}
	for i := 1; i < len(s); i++ {
		b := s[i]
		if !isASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' {
			return fmt.Errorf("%w: %q must contain only [A-Za-z0-9._-]", ErrNotProfileName, s)
		}
	}
	return nil
}

// RoleSandboxFlag is the CLI flag grammar "<role>=<mode>" for --headless-role-sandbox.
type RoleSandboxFlag struct{}

func (RoleSandboxFlag) Name() string { return "role-sandbox-flag" }
func (RoleSandboxFlag) Samples() []string {
	return []string{"critique=read-only", "main/Design=off", "code=workspace-write"}
}

func (RoleSandboxFlag) Check(s string) error {
	_, _, err := ParseRoleSandboxFlag(s)
	return err
}

func validSandboxModeToken(mode string) bool {
	if mode == "" || !utf8.ValidString(mode) {
		return false
	}
	for i := 0; i < len(mode); i++ {
		b := mode[i]
		if b <= ' ' || b == 0x7f || b == '=' {
			return false
		}
	}
	return true
}

// ParseRoleSandboxFlag parses "<role>=<mode>".
func ParseRoleSandboxFlag(s string) (role, mode string, err error) {
	r, m, found := strings.Cut(s, "=")
	if !found || !validRoleToken(r) || !validSandboxModeToken(m) {
		return "", "", fmt.Errorf("%w: got %q", ErrNotRoleSandboxFlag, s)
	}
	return r, m, nil
}

// FormatRoleSandboxFlag formats role and mode as "<role>=<mode>".
func FormatRoleSandboxFlag(role, mode string) string {
	return role + "=" + mode
}

func init() {
	Register[ProfileName]()
	Register[RoleSandboxFlag]()
}
