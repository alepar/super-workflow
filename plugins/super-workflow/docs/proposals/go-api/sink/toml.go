package sink

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// ErrInvalidUTF8 is the refusal of non-UTF-8 text in a TOML sink, which TOML 1.0
// cannot represent verbatim.
var ErrInvalidUTF8 = errors.New("value is not valid UTF-8")

// TOMLField is one key = rawTOMLValue entry of a TOML inline table.
type TOMLField struct {
	Key   string
	Value TOMLValue
}

// TOMLValue is a value already encoded in TOML 1.0 syntax by a sink constructor.
type TOMLValue struct {
	raw string
}

// String returns the encoded TOML value syntax.
func (v TOMLValue) String() string { return v.raw }

// TOMLBool returns a TOML boolean literal ("true" or "false").
func TOMLBool(b bool) TOMLValue {
	if b {
		return TOMLValue{raw: "true"}
	}
	return TOMLValue{raw: "false"}
}

func isBareTOMLKeyByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// TOMLKey formats k as a TOML 1.0 bare key when k is non-empty [A-Za-z0-9_-]+,
// otherwise as a TOML basic string key. Refuses NUL bytes and invalid UTF-8.
func TOMLKey(k string) (string, error) {
	if err := validText(k); err != nil {
		return "", err
	}
	if !utf8.ValidString(k) {
		return "", ErrInvalidUTF8
	}
	if k != "" {
		bare := true
		for i := 0; i < len(k); i++ {
			if !isBareTOMLKeyByte(k[i]) {
				bare = false
				break
			}
		}
		if bare {
			return k, nil
		}
	}
	v, err := TOMLString(k)
	if err != nil {
		return "", err
	}
	return v.raw, nil
}

// TOMLString formats s as a TOML 1.0 basic string ("..."), using only valid
// TOML 1.0 escape sequences (never Go's \a, \v, or \xNN). Refuses NUL bytes
// and invalid UTF-8.
func TOMLString(s string) (TOMLValue, error) {
	if err := validText(s); err != nil {
		return TOMLValue{}, err
	}
	if !utf8.ValidString(s) {
		return TOMLValue{}, ErrInvalidUTF8
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return TOMLValue{raw: b.String()}, nil
}

// TOMLStringArray formats items as a TOML 1.0 array of basic strings.
func TOMLStringArray(items []string) (TOMLValue, error) {
	parts := make([]string, len(items))
	for i, item := range items {
		v, err := TOMLString(item)
		if err != nil {
			return TOMLValue{}, err
		}
		parts[i] = v.raw
	}
	return TOMLValue{raw: "[" + strings.Join(parts, ", ") + "]"}, nil
}

// TOMLTableArray formats tables as a TOML 1.0 array of inline tables.
func TOMLTableArray(tables []TOMLValue) TOMLValue {
	parts := make([]string, len(tables))
	for i, tbl := range tables {
		parts[i] = tbl.raw
	}
	return TOMLValue{raw: "[" + strings.Join(parts, ", ") + "]"}
}

// TOMLInlineTable formats fields in order as a TOML 1.0 inline table {k = v, ...}.
func TOMLInlineTable(fields []TOMLField) (TOMLValue, error) {
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		k, err := TOMLKey(f.Key)
		if err != nil {
			return TOMLValue{}, err
		}
		parts = append(parts, k+" = "+f.Value.raw)
	}
	return TOMLValue{raw: "{" + strings.Join(parts, ", ") + "}"}, nil
}

// TOMLStringMap formats m in sorted key order as a TOML 1.0 inline table of string values.
func TOMLStringMap(m map[string]string) (TOMLValue, error) {
	keys := slices.Sorted(maps.Keys(m))
	fields := make([]TOMLField, 0, len(keys))
	for _, k := range keys {
		v, err := TOMLString(m[k])
		if err != nil {
			return TOMLValue{}, err
		}
		fields = append(fields, TOMLField{Key: k, Value: v})
	}
	return TOMLInlineTable(fields)
}

var safeTOMLMCPServerFields = [...]string{
	"enabled",
	"required",
	"enabled_tools",
	"disabled_tools",
	"startup_timeout_sec",
	"tool_timeout_sec",
}

func scanTOMLKeySegment(s string) (key string, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' {
		var b strings.Builder
		i := 1
		for i < len(s) {
			if s[i] == '\\' {
				if i+1 >= len(s) {
					return "", "", false
				}
				b.WriteByte(s[i+1])
				i += 2
				continue
			}
			if s[i] == '"' {
				return b.String(), s[i+1:], true
			}
			b.WriteByte(s[i])
			i++
		}
		return "", "", false
	}
	if s[0] == '\'' {
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", "", false
		}
		return s[1 : 1+end], s[2+end:], true
	}
	i := 0
	for i < len(s) && isBareTOMLKeyByte(s[i]) {
		i++
	}
	if i == 0 {
		return "", "", false
	}
	return s[:i], s[i:], true
}

// RedactTOMLMCPServerOverride redacts sensitive values in a TOML `-c` / `--config`
// override targeting `mcp_servers` before an argv slice is written to durable
// journal records. Safe policy scalars/arrays (`mcp_servers={}`,
// `mcp_servers.<name>.enabled=...`, `required=...`, `enabled_tools=...`,
// `disabled_tools=...`, timeouts) are preserved verbatim; server inline-table
// definitions (`mcp_servers.<name>={...}`) and transport/header/env overrides
// are replaced with `{<redacted>}` or `"<redacted>"`.
func RedactTOMLMCPServerOverride(arg string) string {
	flagPrefix := ""
	body := arg
	for _, p := range []string{"-c=", "--config="} {
		if after, ok := strings.CutPrefix(body, p); ok {
			flagPrefix = p
			body = after
			break
		}
	}
	trimmed := strings.TrimLeft(body, " \t")
	if !strings.HasPrefix(trimmed, "mcp_servers") {
		return arg
	}
	leadWS := body[:len(body)-len(trimmed)]
	afterRoot := trimmed[len("mcp_servers"):]
	afterRootTrim := strings.TrimLeft(afterRoot, " \t")
	if strings.HasPrefix(afterRootTrim, "=") {
		rhs := strings.TrimSpace(afterRootTrim[1:])
		if rhs == "{}" {
			return arg
		}
		return flagPrefix + leadWS + "mcp_servers={<redacted>}"
	}
	if !strings.HasPrefix(afterRoot, ".") {
		return arg
	}
	var keys []string
	cur := afterRoot[1:]
	for {
		k, rem, ok := scanTOMLKeySegment(cur)
		if !ok {
			return arg
		}
		keys = append(keys, k)
		if strings.HasPrefix(rem, ".") {
			cur = rem[1:]
			continue
		}
		remTrim := strings.TrimLeft(rem, " \t")
		if !strings.HasPrefix(remTrim, "=") {
			return arg
		}
		lhsLen := len(trimmed) - len(rem)
		lhs := trimmed[:lhsLen]
		rhs := strings.TrimSpace(remTrim[1:])
		if len(keys) == 2 && slices.Contains(safeTOMLMCPServerFields[:], keys[1]) && !strings.HasPrefix(rhs, "{") {
			return arg
		}
		if strings.HasPrefix(rhs, "{") {
			return flagPrefix + leadWS + lhs + "={<redacted>}"
		}
		return flagPrefix + leadWS + lhs + `="<redacted>"`
	}
}
