package harness

import "strings"

// Model class identifiers returned by ClassifyModel and ModelClassifier.
const (
	ModelClassCompact  = "compact"
	ModelClassStandard = "standard"
	ModelClassFrontier = "frontier"
	ModelClassUnknown  = "unknown"
)

// ModelTarget describes a catalogued model's family ("claude", "gpt",
// "gemini", "open") and template class ("light", "standard", "strong", "top").
type ModelTarget struct {
	Family string
	Class  string
}

// ModelClassForTemplateClass maps a template class ("light", "standard",
// "strong", "top") to its ModelClass ("compact", "standard", "frontier"), or
// ModelClassUnknown when unrecognized.
func ModelClassForTemplateClass(class string) string {
	switch class {
	case "light":
		return ModelClassCompact
	case "standard":
		return ModelClassStandard
	case "strong", "top":
		return ModelClassFrontier
	default:
		return ModelClassUnknown
	}
}

// knownModelTargets is the single catalog of concrete model IDs whose family
// and template class apply across every harness.
var knownModelTargets = map[string]ModelTarget{
	"claude-haiku-5-5":      {Family: "claude", Class: "light"},
	"claude-sonnet-5-5":     {Family: "claude", Class: "standard"},
	"claude-opus-5-5":       {Family: "claude", Class: "strong"},
	"gpt-6-luna":            {Family: "gpt", Class: "light"},
	"gpt-6.2-sol":           {Family: "gpt", Class: "standard"},
	"gpt-6.1-terra":         {Family: "gpt", Class: "strong"},
	"gpt-6.2-astra":         {Family: "gpt", Class: "top"},
	"gemini-3.8-flash-low":  {Family: "gemini", Class: "standard"},
	"gemini-3.8-flash-high": {Family: "gemini", Class: "standard"},
	"openrouter/deepseek/deepseek-v4.1-flash-1017": {Family: "open", Class: "light"},
	"openrouter/z-ai/glm-5.3-flash":                {Family: "open", Class: "strong"},
}

type modelAliasProvider interface {
	modelAliases() map[string]ModelTarget
}

var claudeModelAliases = map[string]ModelTarget{
	"haiku":  {Family: "claude", Class: "light"},
	"sonnet": {Family: "claude", Class: "standard"},
	"opus":   {Family: "claude", Class: "strong"},
	"fable":  {Family: "claude", Class: "top"},
}

var agyModelAliases = map[string]ModelTarget{
	"flash_lite": {Family: "gemini", Class: "light"},
	"flash":      {Family: "gemini", Class: "standard"},
	"pro":        {Family: "gemini", Class: "strong"},
	"carbon":     {Family: "gemini", Class: "strong"},
	"neon":       {Family: "gemini", Class: "top"},
}

func (claude) modelAliases() map[string]ModelTarget { return claudeModelAliases }
func (agy) modelAliases() map[string]ModelTarget    { return agyModelAliases }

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

// LookupModelTarget resolves model against the concrete model catalog first,
// then against harness-scoped aliases on a (unwrapping adapter decorators that
// implement Unwrap() Adapter up to a fixed depth bound). Unrecognized or
// inherited models return the zero ModelTarget.
func LookupModelTarget(a Adapter, model string) ModelTarget {
	if model == "" {
		return ModelTarget{}
	}
	if t, ok := knownModelTargets[model]; ok {
		return t
	}
	for range maxUnwrapDepth {
		if a == nil {
			return ModelTarget{}
		}
		if p, ok := a.(modelAliasProvider); ok {
			return p.modelAliases()[model]
		}
		u, ok := a.(adapterUnwrapper)
		if !ok {
			return ModelTarget{}
		}
		a = u.Unwrap()
	}
	return ModelTarget{}
}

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

func knownModelClass(a Adapter, lowerModel string) string {
	if t, ok := knownModelTargets[lowerModel]; ok {
		if cls := ModelClassForTemplateClass(t.Class); cls != ModelClassUnknown {
			return cls
		}
	}
	if p, ok := a.(modelAliasProvider); ok {
		if t, ok := p.modelAliases()[lowerModel]; ok {
			if cls := ModelClassForTemplateClass(t.Class); cls != ModelClassUnknown {
				return cls
			}
		}
	}
	return ""
}

// ModelClass classifies Claude model names and aliases.
func (c claude) ModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if cls := knownModelClass(c, m); cls != "" {
		return cls
	}
	switch {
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
func (c codex) ModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if cls := knownModelClass(c, m); cls != "" {
		return cls
	}
	switch {
	case hasModelToken(m, "luna") || hasModelToken(m, "mini") || hasModelToken(m, "nano"):
		return ModelClassCompact
	case hasModelToken(m, "sol"):
		return ModelClassStandard
	case hasModelToken(m, "astra") || hasModelToken(m, "terra") || hasModelAlphaNumToken(m, "gpt-5") || hasModelAlphaNumToken(m, "o3"):
		return ModelClassFrontier
	default:
		return ""
	}
}

// ModelClass classifies Antigravity tier names and catalogued concrete models.
func (a agy) ModelClass(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	return knownModelClass(a, m)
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
	if cls := knownModelClass(nil, m); cls != "" {
		return cls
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
	if hasModelAlphaNumToken(m, "gpt-5") || hasModelAlphaNumToken(m, "o3") {
		return ModelClassFrontier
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

// hasModelAlphaNumToken reports whether lowercased model m contains tok bounded
// by non-alphanumeric characters (or string edges), matching versioned family
// prefixes like "gpt-5", "gpt-5.4", "o3", and "o3-pro" while rejecting "gpt-50"
// or "o30".
func hasModelAlphaNumToken(m, tok string) bool {
	if tok == "" || len(m) < len(tok) {
		return false
	}
	for i := 0; i+len(tok) <= len(m); i++ {
		if m[i:i+len(tok)] != tok {
			continue
		}
		if i > 0 && isASCIIAlphaNum(m[i-1]) {
			continue
		}
		if end := i + len(tok); end < len(m) && isASCIIAlphaNum(m[end]) {
			continue
		}
		return true
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z'
}

func isASCIIAlphaNum(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9')
}
