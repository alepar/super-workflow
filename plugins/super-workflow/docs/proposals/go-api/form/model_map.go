package form

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// LabelAttr names the routing dimension of an ordered @<label> rule in --model-map.
type LabelAttr string

const (
	LabelAttrModel   LabelAttr = "model"
	LabelAttrEffort  LabelAttr = "effort"
	LabelAttrHarness LabelAttr = "harness"
)

// ParsedLabelRule is one ordered @<label>[.effort|.harness]=<value> rule.
type ParsedLabelRule struct {
	Label string
	Attr  LabelAttr
	Value string
}

// ParsedModelMap holds the unordered key=value map entries and the ordered
// @<label> routing rules parsed from one or more --model-map flag values.
type ParsedModelMap struct {
	Map        map[string]string // non-@ keys only (nil when empty)
	LabelRules []ParsedLabelRule // @ keys in exact input order (nil when empty)
}

// ErrNotLabelRuleKey refuses a key that is not @<label>[.effort|.harness].
var ErrNotLabelRuleKey = errors.New("want @<label>, @<label>.effort, or @<label>.harness")

// LabelRuleKey is the grammar of an ordered label key in --model-map:
// @<label>, @<label>.effort, or @<label>.harness.
type LabelRuleKey struct{}

func (LabelRuleKey) Name() string { return "label-rule-key" }

func (LabelRuleKey) Samples() []string {
	return []string{"@design", "@code.effort", "@roast-design.harness"}
}

func (LabelRuleKey) Check(s string) error {
	_, _, isLabel, err := ParseLabelRuleKey(s)
	if err != nil {
		return err
	}
	if !isLabel {
		return ErrNotLabelRuleKey
	}
	return nil
}

// ModelMapEntry is the grammar of a single comma-delimited <key>=<value> entry
// in --model-map.
type ModelMapEntry struct{}

func (ModelMapEntry) Name() string { return "model-map-entry" }

func (ModelMapEntry) Samples() []string {
	return []string{
		"strong=opus",
		"all.effort=high",
		"@design=Gemini Neon (High)",
		"@code.harness=codex",
	}
}

func (ModelMapEntry) Check(s string) error {
	if strings.ContainsRune(s, ',') {
		return errors.New("entry must not contain ','")
	}
	_, _, _, err := parseModelMapPair(s)
	return err
}

func init() {
	Register[LabelRuleKey]()
	Register[ModelMapEntry]()
}

// ParseLabelRuleKey parses "@<label>", "@<label>.effort", or "@<label>.harness".
// For keys that do not begin with "@", isLabel is false and err is nil.
func ParseLabelRuleKey(key string) (label string, attr LabelAttr, isLabel bool, err error) {
	if !strings.HasPrefix(key, "@") {
		return "", "", false, nil
	}
	rest := key[1:]
	if rest == "" {
		return "", "", true, fmt.Errorf("empty label in %q: %w", key, ErrNotLabelRuleKey)
	}
	base, suffix, hasDot := strings.Cut(rest, ".")
	if base == "" || !utf8.ValidString(base) {
		return "", "", true, fmt.Errorf("invalid label %q in %q: %w", "@"+base, key, ErrNotUsageLabel)
	}
	if err := (UsageLabel{}).Check(base); err != nil {
		return "", "", true, fmt.Errorf("invalid label %q in %q: %w", "@"+base, key, err)
	}
	if !hasDot {
		return base, LabelAttrModel, true, nil
	}
	switch suffix {
	case "effort":
		return base, LabelAttrEffort, true, nil
	case "harness":
		return base, LabelAttrHarness, true, nil
	default:
		return "", "", true, fmt.Errorf("unknown label attribute %q in %q (%w)", "."+suffix, key, ErrNotLabelRuleKey)
	}
}

// ParseModelMapSpec parses comma-separated key=value entries across one or more
// --model-map occurrences, preserving exact left-to-right order for @<label>
// rules and rejecting duplicate keys across all occurrences.
func ParseModelMapSpec(specs ...string) (ParsedModelMap, error) {
	var out ParsedModelMap
	var seen map[string]bool
	for _, spec := range specs {
		if spec == "" {
			continue
		}
		for _, pair := range strings.Split(spec, ",") {
			key, val, rule, err := parseModelMapPair(pair)
			if err != nil {
				return ParsedModelMap{}, err
			}
			if seen == nil {
				seen = map[string]bool{}
			}
			if seen[key] {
				return ParsedModelMap{}, fmt.Errorf("--model-map maps %q twice", key)
			}
			seen[key] = true
			if rule != nil {
				out.LabelRules = append(out.LabelRules, *rule)
				continue
			}
			if out.Map == nil {
				out.Map = map[string]string{}
			}
			out.Map[key] = val
		}
	}
	return out, nil
}

func parseModelMapPair(pair string) (key, val string, rule *ParsedLabelRule, err error) {
	from, to, ok := strings.Cut(pair, "=")
	if !ok || from == "" || to == "" {
		return "", "", nil, fmt.Errorf("--model-map entry %q is not key=model", pair)
	}
	if !utf8.ValidString(from) || !utf8.ValidString(to) {
		return "", "", nil, fmt.Errorf("--model-map entry %q: %w", pair, ErrInvalidUTF8)
	}
	for _, r := range from {
		if r <= 0x20 || r == 0x7f || r == ',' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "", nil, fmt.Errorf("--model-map entry %q has invalid key %q", pair, from)
		}
	}
	if to[0] == ' ' || to[len(to)-1] == ' ' {
		return "", "", nil, fmt.Errorf("--model-map entry %q has leading or trailing space in value %q", pair, to)
	}
	for _, r := range to {
		if r < 0x20 || r == 0x7f || r == ',' || unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') {
			return "", "", nil, fmt.Errorf("--model-map entry %q has invalid character in value %q", pair, to)
		}
	}
	label, attr, isLabel, err := ParseLabelRuleKey(from)
	if err != nil {
		return "", "", nil, fmt.Errorf("--model-map entry %q: %w", pair, err)
	}
	if isLabel {
		return from, to, &ParsedLabelRule{Label: label, Attr: attr, Value: to}, nil
	}
	return from, to, nil, nil
}

// FormatLabelRule formats a ParsedLabelRule back to its CLI spelling.
func FormatLabelRule(r ParsedLabelRule) string {
	switch r.Attr {
	case LabelAttrEffort:
		return "@" + r.Label + ".effort=" + r.Value
	case LabelAttrHarness:
		return "@" + r.Label + ".harness=" + r.Value
	default:
		return "@" + r.Label + "=" + r.Value
	}
}

// FormatModelMapSpec formats Map (sorted keys) followed by LabelRules (in exact
// priority order) as a single comma-separated --model-map string.
func FormatModelMapSpec(m map[string]string, rules []ParsedLabelRule) string {
	if len(m) == 0 && len(rules) == 0 {
		return ""
	}
	parts := make([]string, 0, len(m)+len(rules))
	if len(m) > 0 {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, k+"="+m[k])
		}
	}
	for _, r := range rules {
		parts = append(parts, FormatLabelRule(r))
	}
	return strings.Join(parts, ",")
}

// FormatLabelRoutes formats ordered label rules separated by ", " for human
// status and usage views, quoting values that contain spaces.
func FormatLabelRoutes(rules []ParsedLabelRule) string {
	if len(rules) == 0 {
		return ""
	}
	parts := make([]string, len(rules))
	for i, r := range rules {
		qr := r
		if strings.Contains(qr.Value, " ") {
			qr.Value = strconv.Quote(qr.Value)
		}
		parts[i] = FormatLabelRule(qr)
	}
	return strings.Join(parts, ", ")
}

// ParseQualifiedHarnessKey splits "<harness>.<rest>" when the prefix before the
// first '.' is recognized by isHarness; otherwise it returns ("", key).
func ParseQualifiedHarnessKey(key string, isHarness func(string) bool) (harness, rest string) {
	h, r, ok := strings.Cut(key, ".")
	if !ok || isHarness == nil || !isHarness(h) {
		return "", key
	}
	return h, r
}

// CutEffortSuffix strips a trailing ".effort" from a --model-map key.
func CutEffortSuffix(key string) (base string, isEffort bool) {
	return strings.CutSuffix(key, ".effort")
}

// HasAtPrefix reports whether s begins with '@'.
func HasAtPrefix(s string) bool {
	return strings.HasPrefix(s, "@")
}

// AgyModelEntry is one row from `agy models` (<slug>\t<Display Name>).
type AgyModelEntry struct {
	Slug        string
	DisplayName string
}

// ParseAgyModelsOutput parses `agy models` stdout into slug/display-name rows,
// skipping header or status lines without a tab separator.
func ParseAgyModelsOutput(raw string) []AgyModelEntry {
	var out []AgyModelEntry
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		slug, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		display, _, _ := strings.Cut(rest, "\t")
		slug = strings.TrimSpace(slug)
		display = strings.TrimSpace(display)
		if slug == "" || display == "" {
			continue
		}
		out = append(out, AgyModelEntry{Slug: slug, DisplayName: display})
	}
	return out
}

// ParsePiModelsOutput parses `pi --list-models` stdout into accepted model IDs.
// When unauthenticated ("No models available"), it returns nil.
func ParsePiModelsOutput(raw string) []string {
	if strings.Contains(raw, "No models available") {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Warning:") || strings.HasPrefix(trimmed, "Error:") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "provider" && (len(fields) == 1 || fields[1] == "model") {
			continue
		}
		if len(fields) == 1 {
			if !strings.HasSuffix(fields[0], ":") {
				add(fields[0])
			}
			continue
		}
		prov, mod := fields[0], fields[1]
		add(prov + "/" + mod)
		add(mod)
		if bare, ok := strings.CutPrefix(mod, "~"); ok && bare != "" {
			add(prov + "/" + bare)
		}
	}
	return out
}

// FormatModelPreview formats up to maxItems supported model names for an error
// message, quoting names that contain spaces and summarizing any remainder.
func FormatModelPreview(models []string, maxItems int) string {
	if len(models) == 0 {
		return ""
	}
	if maxItems <= 0 || maxItems > len(models) {
		maxItems = len(models)
	}
	parts := make([]string, maxItems)
	for i := 0; i < maxItems; i++ {
		m := models[i]
		if strings.Contains(m, " ") {
			m = strconv.Quote(m)
		}
		parts[i] = m
	}
	s := strings.Join(parts, ", ")
	if rem := len(models) - maxItems; rem > 0 {
		s += fmt.Sprintf(" (+%d more)", rem)
	}
	return s
}
