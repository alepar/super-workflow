package harness

import "strings"

// Model class identifiers returned by ClassifyModel and ModelClassifier.
const (
	ModelClassCompact  = "compact"
	ModelClassStandard = "standard"
	ModelClassFrontier = "frontier"
	ModelClassUnknown  = "unknown"
)

// ModelClassifier is an optional capability on Adapter that classifies a
// resolved model string for that harness into ModelClassCompact ("compact"),
// ModelClassStandard ("standard"), ModelClassFrontier ("frontier"), or "" when
// unknown.
type ModelClassifier interface {
	ModelClass(model string) string
}

var _ = []ModelClassifier{claude{}, codex{}, agy{}, pi{}, opencode{}, hermes{}, Generic{}}

type adapterUnwrapper interface {
	Unwrap() Adapter
}

const maxUnwrapDepth = 16

// ClassifyModel classifies model using a's optional ModelClassifier capability,
// unwrapping adapter decorators that implement Unwrap() Adapter up to a fixed
// depth bound. Empty, missing, or unrecognized values normalize to
// ModelClassUnknown ("unknown").
func ClassifyModel(a Adapter, model string) string {
	for range maxUnwrapDepth {
		if a == nil {
			return ModelClassUnknown
		}
		if mc, ok := a.(ModelClassifier); ok {
			return normalizeModelClass(mc.ModelClass(model))
		}
		u, ok := a.(adapterUnwrapper)
		if !ok {
			return ModelClassUnknown
		}
		a = u.Unwrap()
	}
	return ModelClassUnknown
}

func normalizeModelClass(cls string) string {
	switch cls {
	case ModelClassCompact, ModelClassStandard, ModelClassFrontier:
		return cls
	default:
		return ModelClassUnknown
	}
}

// ModelClass classifies Claude model names and aliases.
func (claude) ModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case m == "":
		return ""
	case hasModelToken(m, "haiku"):
		return ModelClassCompact
	case hasModelToken(m, "sonnet"):
		return ModelClassStandard
	case hasModelToken(m, "opus") || hasModelToken(m, "fable"):
		return ModelClassFrontier
	default:
		return ""
	}
}

// ModelClass classifies Codex model names.
func (codex) ModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case m == "":
		return ""
	case hasModelToken(m, "luna") || hasModelToken(m, "mini") || hasModelToken(m, "nano"):
		return ModelClassCompact
	case hasModelToken(m, "sol"):
		return ModelClassStandard
	case hasModelToken(m, "astra") || hasModelToken(m, "terra"):
		return ModelClassFrontier
	default:
		return ""
	}
}

// ModelClass classifies Antigravity tier names.
func (agy) ModelClass(model string) string {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "flash_lite":
		return ModelClassCompact
	case "flash":
		return ModelClassStandard
	case "pro", "carbon", "neon":
		return ModelClassFrontier
	default:
		return ""
	}
}

// ModelClass classifies generic / multi-provider model strings.
func (Generic) ModelClass(model string) string {
	return genericModelClass(model)
}

// ModelClass classifies pi model strings.
func (pi) ModelClass(model string) string {
	return genericModelClass(model)
}

// ModelClass classifies opencode model strings.
func (opencode) ModelClass(model string) string {
	return genericModelClass(model)
}

func genericModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	// Bare "flash" is a harness-dependent alias (e.g. standard on agy vs
	// compact in qualified model IDs like deepseek-v4.1-flash). Defer to
	// unknown when no harness context is present.
	if m == "flash" {
		return ""
	}
	for _, tok := range []string{"flash", "mini", "nano", "haiku", "luna"} {
		if hasModelToken(m, tok) {
			return ModelClassCompact
		}
	}
	for _, tok := range []string{"sonnet", "sol"} {
		if hasModelToken(m, tok) {
			return ModelClassStandard
		}
	}
	for _, tok := range []string{"opus", "astra", "pro", "terra", "fable"} {
		if hasModelToken(m, tok) {
			return ModelClassFrontier
		}
	}
	return ""
}

// hasModelToken reports whether lowercased model m contains tok bounded by
// non-alphabetic characters (or string edges), preventing false positives such
// as "pro" matching "provider" or "sol" matching "console".
func hasModelToken(m, tok string) bool {
	if tok == "" || len(m) < len(tok) {
		return false
	}
	for i := 0; i+len(tok) <= len(m); i++ {
		if m[i:i+len(tok)] != tok {
			continue
		}
		if i > 0 && isASCIIAlpha(m[i-1]) {
			continue
		}
		if end := i + len(tok); end < len(m) && isASCIIAlpha(m[end]) {
			continue
		}
		return true
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z'
}
