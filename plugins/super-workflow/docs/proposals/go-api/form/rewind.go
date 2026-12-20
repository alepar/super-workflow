package form

import (
	"errors"
	"strings"
)

const beforeTargetPrefix = "before:"

// BeforeTarget is the rewind target grammar "before:<state>".
type BeforeTarget struct{}

// ErrNotBeforeTarget is the refusal of a string that is not a BeforeTarget.
var ErrNotBeforeTarget = errors.New("want before:<state>")

func (BeforeTarget) Name() string { return "before-target" }
func (BeforeTarget) Samples() []string {
	return []string{"before:review", "before:main/review", "before:/main/sub/review"}
}

func (BeforeTarget) Check(s string) error {
	if _, ok := ParseBeforeTarget(s); !ok {
		return ErrNotBeforeTarget
	}
	return nil
}

// ParseBeforeTarget parses "before:<state>" and returns the trimmed state name.
func ParseBeforeTarget(s string) (string, bool) {
	rest, ok := strings.CutPrefix(s, beforeTargetPrefix)
	if !ok {
		return "", false
	}
	state := strings.TrimSpace(rest)
	if state == "" {
		return "", false
	}
	return state, true
}

// FormatBeforeTarget formats a state name as "before:<state>".
func FormatBeforeTarget(state string) string {
	return beforeTargetPrefix + strings.TrimSpace(state)
}

// ParamKV is the CLI parameter assignment grammar "key=value".
type ParamKV struct{}

// ErrNotParamKV is the refusal of a string that is not a ParamKV.
var ErrNotParamKV = errors.New("want key=value")

func (ParamKV) Name() string      { return "param-kv" }
func (ParamKV) Samples() []string { return []string{"topic=auth", "empty=", "url=https://a/b?c=1"} }

func (ParamKV) Check(s string) error {
	if _, _, ok := ParseParamKV(s); !ok {
		return ErrNotParamKV
	}
	return nil
}

// ParseParamKV parses "key=value", splitting on the first "=". Empty keys are rejected.
func ParseParamKV(s string) (key, value string, ok bool) {
	k, v, found := strings.Cut(s, "=")
	if !found || k == "" {
		return "", "", false
	}
	return k, v, true
}

// FormatParamKV formats a key and value as "key=value".
func FormatParamKV(key, value string) string {
	return key + "=" + value
}

// SplitCommaList splits a comma-separated flag value, trimming whitespace and
// dropping empty elements.
func SplitCommaList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func init() {
	Register[BeforeTarget]()
	Register[ParamKV]()
}
