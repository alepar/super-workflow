package form

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const mcpToolPrefix = "mcp__"

var (
	// ErrNotMCPServerName is the refusal of an invalid MCP server name.
	ErrNotMCPServerName = errors.New("invalid MCP server name")
	// ErrNotMCPToolRule is the refusal of a string not in mcp__<server>__<tool> form.
	ErrNotMCPToolRule = errors.New("want mcp__<server>__<tool>")
	// ErrNotMinMCPToolFlag is the refusal of a string not in <server>=<positive-int> form.
	ErrNotMinMCPToolFlag = errors.New("want <server>=<min-tools>")
	// ErrNotRoleMinMCPToolFlag is the refusal of a string not in <role>=<server>=<positive-int> form.
	ErrNotRoleMinMCPToolFlag = errors.New("want <role>=<server>=<min-tools>")
	// ErrNotEnvVarName is the refusal of a string not in POSIX [A-Za-z_][A-Za-z0-9_]* form.
	ErrNotEnvVarName = errors.New("want [A-Za-z_][A-Za-z0-9_]*")
	// ErrInvalidEnvVarValue is the refusal of an environment variable value containing a NUL byte or invalid UTF-8.
	ErrInvalidEnvVarValue = errors.New("environment variable value contains NUL or invalid UTF-8")
)

// MCPServerName is the grammar of one MCP server identifier.
type MCPServerName struct{}

func (MCPServerName) Name() string { return "mcp-server-name" }
func (MCPServerName) Samples() []string {
	return []string{"herdr-threads", "github_mcp", "db.prod", "srv__v2"}
}

func (MCPServerName) Check(s string) error {
	return CheckMCPServerName(s)
}

// CheckMCPServerName validates an MCP server identifier: non-empty, valid UTF-8,
// no ASCII whitespace, control characters, or '=', and not option-shaped ('-...').
func CheckMCPServerName(s string) error {
	if s == "" {
		return fmt.Errorf("%w: empty server name", ErrNotMCPServerName)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: invalid UTF-8", ErrNotMCPServerName)
	}
	if s[0] == '-' {
		return fmt.Errorf("%w: %q must not start with '-'", ErrNotMCPServerName, s)
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= ' ' || b == 0x7f {
			return fmt.Errorf("%w: %q contains whitespace or control characters", ErrNotMCPServerName, s)
		}
		if b == '=' {
			return fmt.Errorf("%w: %q must not contain '='", ErrNotMCPServerName, s)
		}
	}
	return nil
}

// MCPToolRule is the grammar of an MCP tool identifier or wildcard rule:
// mcp__<server>__<tool> (where <tool> may be "*").
type MCPToolRule struct{}

func (MCPToolRule) Name() string { return "mcp-tool-rule" }
func (MCPToolRule) Samples() []string {
	return []string{"mcp__herdr-threads__thread_list", "mcp__github__*", "mcp__db.prod__query"}
}

func (MCPToolRule) Check(s string) error {
	if _, _, ok := ParseMCPToolServer(s, nil); !ok {
		return ErrNotMCPToolRule
	}
	return nil
}

func validMCPToolPart(s string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= ' ' || b == 0x7f {
			return false
		}
	}
	return true
}

// ParseMCPToolServer parses an MCP tool identifier or permission rule of the
// form "mcp__<server>__<tool>". When knownServers is non-empty, matching
// prefers the longest known server name so server names containing "__"
// disambiguate cleanly before falling back to the first "__" separator.
func ParseMCPToolServer(tool string, knownServers []string) (server, toolName string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(tool, mcpToolPrefix)
	if !hasPrefix || rest == "" || !utf8.ValidString(rest) {
		return "", "", false
	}
	if len(knownServers) > 0 {
		sorted := slices.Clone(knownServers)
		slices.SortFunc(sorted, func(a, b string) int {
			if len(a) != len(b) {
				return len(b) - len(a)
			}
			return strings.Compare(a, b)
		})
		for _, cand := range sorted {
			if CheckMCPServerName(cand) != nil {
				continue
			}
			prefix := cand + "__"
			if after, matched := strings.CutPrefix(rest, prefix); matched && validMCPToolPart(after) {
				return cand, after, true
			}
		}
	}
	srv, after, found := strings.Cut(rest, "__")
	if !found || CheckMCPServerName(srv) != nil || !validMCPToolPart(after) {
		return "", "", false
	}
	return srv, after, true
}

// FormatMCPToolName formats server and toolName as "mcp__<server>__<toolName>".
func FormatMCPToolName(server, toolName string) string {
	return mcpToolPrefix + server + "__" + toolName
}

// MinMCPToolFlag is the CLI flag grammar "<server>=<positive-int>".
type MinMCPToolFlag struct{}

func (MinMCPToolFlag) Name() string { return "min-mcp-tool-flag" }
func (MinMCPToolFlag) Samples() []string {
	return []string{"herdr-threads=3", "github=1", "db.prod=12"}
}

func (MinMCPToolFlag) Check(s string) error {
	_, _, err := ParseMinMCPToolFlag(s)
	return err
}

func parseCanonicalPositiveInt(s string) (int, bool) {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 0
}

// ParseMinMCPToolFlag parses "<server>=<minCount>" where minCount >= 1.
func ParseMinMCPToolFlag(s string) (server string, minCount int, err error) {
	srv, rawCount, found := strings.Cut(s, "=")
	if !found {
		return "", 0, fmt.Errorf("%w: got %q", ErrNotMinMCPToolFlag, s)
	}
	if err := CheckMCPServerName(srv); err != nil {
		return "", 0, err
	}
	n, ok := parseCanonicalPositiveInt(rawCount)
	if !ok {
		return "", 0, fmt.Errorf("%w: minimum tool count %q must be a positive integer", ErrNotMinMCPToolFlag, rawCount)
	}
	return srv, n, nil
}

// FormatMinMCPToolFlag formats server and minCount as "<server>=<minCount>".
func FormatMinMCPToolFlag(server string, minCount int) string {
	return server + "=" + strconv.Itoa(minCount)
}

// RoleMinMCPToolFlag is the CLI flag grammar "<role>=<server>=<positive-int>".
type RoleMinMCPToolFlag struct{}

func (RoleMinMCPToolFlag) Name() string { return "role-min-mcp-tool-flag" }
func (RoleMinMCPToolFlag) Samples() []string {
	return []string{"judge=herdr-threads=3", "main/review=github=1", "ui=playwright=5"}
}

func (RoleMinMCPToolFlag) Check(s string) error {
	_, _, _, err := ParseRoleMinMCPToolFlag(s)
	return err
}

func validRoleToken(role string) bool {
	if role == "" || !utf8.ValidString(role) {
		return false
	}
	for i := 0; i < len(role); i++ {
		b := role[i]
		if b <= ' ' || b == 0x7f || b == '=' {
			return false
		}
	}
	return true
}

// ParseRoleMinMCPToolFlag parses "<role>=<server>=<minCount>" where minCount >= 1.
func ParseRoleMinMCPToolFlag(s string) (role, server string, minCount int, err error) {
	r, rest, found := strings.Cut(s, "=")
	if !found || !validRoleToken(r) {
		return "", "", 0, fmt.Errorf("%w: got %q", ErrNotRoleMinMCPToolFlag, s)
	}
	srv, n, err := ParseMinMCPToolFlag(rest)
	if err != nil {
		return "", "", 0, fmt.Errorf("%w: %v", ErrNotRoleMinMCPToolFlag, err)
	}
	return r, srv, n, nil
}

// FormatRoleMinMCPToolFlag formats role, server, and minCount as "<role>=<server>=<minCount>".
func FormatRoleMinMCPToolFlag(role, server string, minCount int) string {
	return role + "=" + FormatMinMCPToolFlag(server, minCount)
}

// EnvVarName is the POSIX environment variable identifier grammar: ^[A-Za-z_][A-Za-z0-9_]*$.
type EnvVarName struct{}

var _ Patterned = EnvVarName{}

func (EnvVarName) Name() string    { return "env-var-name" }
func (EnvVarName) Pattern() string { return "^[A-Za-z_][A-Za-z0-9_]*$" }
func (EnvVarName) Samples() []string {
	return []string{"API_TOKEN", "WF_MCP_HDR_REMOTE_0", "_LOCAL_VAR"}
}

func (EnvVarName) Check(s string) error {
	return CheckEnvVarName(s)
}

func isASCIIEnvStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isASCIIEnvCont(b byte) bool {
	return isASCIIEnvStart(b) || (b >= '0' && b <= '9')
}

// CheckEnvVarName validates a POSIX environment variable identifier:
// non-empty ASCII [A-Za-z_][A-Za-z0-9_]*.
func CheckEnvVarName(s string) error {
	if s == "" || !isASCIIEnvStart(s[0]) {
		return ErrNotEnvVarName
	}
	for i := 1; i < len(s); i++ {
		if !isASCIIEnvCont(s[i]) {
			return ErrNotEnvVarName
		}
	}
	return nil
}

// CheckEnvVarValue validates that s can be passed as an OS environment variable
// value in UTF-8 configs without NUL truncation.
func CheckEnvVarValue(s string) error {
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return ErrInvalidEnvVarValue
	}
	return nil
}

// SanitizeEnvVarToken maps an arbitrary label (such as an MCP server name) into
// a non-empty uppercase ASCII [A-Z0-9_]+ token suitable for embedding in a
// minted environment variable name.
func SanitizeEnvVarToken(s string) string {
	var b strings.Builder
	prevUnderscore := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - ('a' - 'A'))
			prevUnderscore = false
		case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
			prevUnderscore = false
		default:
			if !prevUnderscore {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
	}
	out := strings.TrimSuffix(b.String(), "_")
	if out == "" {
		return "SRV"
	}
	return out
}

func init() {
	Register[MCPServerName]()
	Register[MCPToolRule]()
	Register[MinMCPToolFlag]()
	Register[RoleMinMCPToolFlag]()
	Register[EnvVarName]()
}
