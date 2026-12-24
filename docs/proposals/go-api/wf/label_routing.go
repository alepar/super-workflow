package wf

import (
	"fmt"
	"slices"
	"sort"

	"github.com/alepar/super-workflow/docs/proposals/go-api/form"
	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// LabelRuleAttr names the routing dimension of an ordered @<label> rule in --model-map.
type LabelRuleAttr = form.LabelAttr

const (
	LabelRuleModel   = form.LabelAttrModel   // "model"
	LabelRuleEffort  = form.LabelAttrEffort  // "effort"
	LabelRuleHarness = form.LabelAttrHarness // "harness"
)

// LabelRule is one ordered label-based routing rule from --model-map.
// Rules are evaluated in slice order (first match wins per dimension).
type LabelRule struct {
	Label string        `json:"label"`
	Attr  LabelRuleAttr `json:"attr"`
	Value string        `json:"value"`
}

// ParseModelMapSpec parses comma-separated key=value entries across one or more
// --model-map flag values, returning unordered map entries and ordered @<label>
// routing rules.
func ParseModelMapSpec(specs ...string) (map[string]string, []LabelRule, error) {
	parsed, err := form.ParseModelMapSpec(specs...)
	if err != nil {
		return nil, nil, err
	}
	var rules []LabelRule
	if len(parsed.LabelRules) > 0 {
		rules = make([]LabelRule, len(parsed.LabelRules))
		for i, r := range parsed.LabelRules {
			rules[i] = LabelRule{Label: r.Label, Attr: r.Attr, Value: r.Value}
		}
	}
	return parsed.Map, rules, nil
}

func toFormLabelRules(rules []LabelRule) []form.ParsedLabelRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]form.ParsedLabelRule, len(rules))
	for i, r := range rules {
		out[i] = form.ParsedLabelRule{Label: r.Label, Attr: r.Attr, Value: r.Value}
	}
	return out
}

func modelMapSpecText(m map[string]string, rules []LabelRule) string {
	return form.FormatModelMapSpec(m, toFormLabelRules(rules))
}

func labelRoutesText(rules []LabelRule) string {
	return form.FormatLabelRoutes(toFormLabelRules(rules))
}

func flattenLabelRules(sets ...[]LabelRule) []LabelRule {
	var total int
	for _, s := range sets {
		total += len(s)
	}
	if total == 0 {
		return nil
	}
	out := make([]LabelRule, 0, total)
	for _, s := range sets {
		out = append(out, s...)
	}
	return out
}

// walkDefAgentStates visits every reachable agent state in def (descending into
// Sub, Map, and SpawnGraph child definitions via stepKind.childDefs), computing
// each state's relative path and static effective label set matching
// runState.effectiveLabels.
func walkDefAgentStates(def *Def, visit func(statePath string, n *node, k *agentKind, effectiveLabels []string)) {
	if def == nil {
		return
	}
	onPath := map[*Def]bool{}
	var walk func(d *Def, prefix string, inherited []string)
	walk = func(d *Def, prefix string, inherited []string) {
		if d == nil || onPath[d] {
			return
		}
		onPath[d] = true
		defer delete(onPath, d)

		dLabels := append(append([]string(nil), inherited...), d.labels...)
		for _, n := range d.nodes {
			if n == nil || n.kind == nil {
				continue
			}
			path := n.name
			if prefix != "" {
				path = prefix + "/" + n.name
			}
			if k, ok := n.kind.(*agentKind); ok {
				eff := canonicalLabels(append(append([]string(nil), dLabels...), n.labels...))
				visit(path, n, k, eff)
			}
			children := n.kind.childDefs()
			if len(children) > 0 {
				chInherited := append(append([]string(nil), dLabels...), n.labels...)
				for _, ch := range children {
					if ch == nil {
						continue
					}
					chPrefix := path
					if len(children) > 1 && ch.name != "" {
						chPrefix = path + "/" + ch.name
					}
					walk(ch, chPrefix, chInherited)
				}
			}
		}
	}
	walk(def, "", nil)
}

// collectAgentLabels returns the sorted unique labels across all reachable
// agent states in def.
func collectAgentLabels(def *Def) []string {
	var all []string
	walkDefAgentStates(def, func(_ string, _ *node, _ *agentKind, effectiveLabels []string) {
		all = append(all, effectiveLabels...)
	})
	return canonicalLabels(all)
}

type labelMatch struct {
	harness      string
	harnessLabel string
	harnessSet   bool
	model        string
	modelLabel   string
	modelSet     bool
	effort       string
	effortSet    bool
}

// matchLabelRules evaluates ordered label rules against unitLabels in three
// passes (harness -> model -> effort) with the cross-harness model barrier.
func matchLabelRules(unitLabels []string, rules []LabelRule) labelMatch {
	if len(unitLabels) == 0 || len(rules) == 0 {
		return labelMatch{}
	}
	has := make(map[string]bool, len(unitLabels))
	for _, l := range unitLabels {
		has[l] = true
	}
	var labelHarness map[string]string
	for _, r := range rules {
		if r.Attr == LabelRuleHarness {
			if labelHarness == nil {
				labelHarness = map[string]string{}
			}
			if _, exists := labelHarness[r.Label]; !exists {
				labelHarness[r.Label] = normalizeHarness(r.Value)
			}
		}
	}

	var m labelMatch
	harnessIdx := -1
	for i, r := range rules {
		if r.Attr == LabelRuleHarness && has[r.Label] {
			m.harness = normalizeHarness(r.Value)
			m.harnessLabel = r.Label
			m.harnessSet = true
			harnessIdx = i
			break
		}
	}

	for i, r := range rules {
		if r.Attr != LabelRuleModel || !has[r.Label] {
			continue
		}
		if m.harnessSet && i > harnessIdx && r.Label != m.harnessLabel {
			if labelHarness[r.Label] != m.harness {
				continue
			}
		}
		m.model = r.Value
		m.modelLabel = r.Label
		m.modelSet = true
		break
	}

	for _, r := range rules {
		if r.Attr == LabelRuleEffort && has[r.Label] {
			m.effortSet = true
			if r.Value == EffortHarnessDefault {
				m.effort = ""
			} else {
				m.effort = r.Value
			}
			break
		}
	}
	return m
}

func checkNoAtKeysInModelMap(modelMap map[string]string) error {
	if len(modelMap) == 0 {
		return nil
	}
	keys := make([]string, 0, len(modelMap))
	for k := range modelMap {
		if form.HasAtPrefix(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	return fmt.Errorf("%w: key %q: use LabelRules / ParseModelMapSpec for ordered @label rules", errBadModelMap, keys[0])
}

func labelRuleKeyString(r LabelRule) string {
	switch r.Attr {
	case LabelRuleEffort:
		return "@" + r.Label + ".effort"
	case LabelRuleHarness:
		return "@" + r.Label + ".harness"
	default:
		return "@" + r.Label
	}
}

// checkLabelRules validates label rule syntax, duplicate keys, membership in
// def's reachable agent labels, effort values, and registered harness names.
func checkLabelRules(def *Def, rules []LabelRule) error {
	if len(rules) == 0 {
		return nil
	}
	var valid []string
	if def != nil {
		valid = collectAgentLabels(def)
	}
	seen := make(map[string]bool, len(rules))
	for _, r := range rules {
		if err := (form.UsageLabel{}).Check(r.Label); err != nil {
			return fmt.Errorf("%w: invalid label %q: %v", errBadModelMap, "@"+r.Label, err)
		}
		switch r.Attr {
		case LabelRuleModel, LabelRuleEffort, LabelRuleHarness:
		default:
			return fmt.Errorf("%w: unknown label attribute %q on @%s", errBadModelMap, r.Attr, r.Label)
		}
		rawKey := labelRuleKeyString(r)
		if r.Value == "" {
			return fmt.Errorf("%w: %s has empty value", errBadModelMap, rawKey)
		}
		if seen[rawKey] {
			return fmt.Errorf("%w: --model-map maps %q twice", errBadModelMap, rawKey)
		}
		seen[rawKey] = true
		if def != nil && !slices.Contains(valid, r.Label) {
			if len(valid) == 0 {
				return fmt.Errorf("%w: unknown label %q; definition %s declares no agent labels", errBadModelMap, "@"+r.Label, def.name)
			}
			atValid := make([]string, len(valid))
			for i, v := range valid {
				atValid[i] = "@" + v
			}
			return fmt.Errorf("%w: unknown label %q; valid labels for %s: %s", errBadModelMap, "@"+r.Label, def.name, joinComma(atValid))
		}
		switch r.Attr {
		case LabelRuleEffort:
			if r.Value != EffortHarnessDefault && !slices.Contains(dispatchEfforts, r.Value) {
				return fmt.Errorf("%w: @%s.effort=%s: effort %q is not one of %s, %s",
					errBadModelMap, r.Label, r.Value, r.Value, joinComma(dispatchEfforts), EffortHarnessDefault)
			}
		case LabelRuleHarness:
			canon := normalizeHarness(r.Value)
			if canon == "" || canon == "generic" || canon == ScriptedHarness || !harness.Known(canon) {
				names := slices.Clone(harness.Names())
				sort.Strings(names)
				return fmt.Errorf("%w: @%s.harness=%s: unknown harness %q; valid harnesses: %s",
					errBadModelMap, r.Label, r.Value, r.Value, joinComma(names))
			}
		}
	}
	return nil
}

// checkLabelTargetValues validates @<label>.harness headless launch support and
// @<label>=<model> values against the resolved target harness(es) once the
// segment's coordinator harness or HeadlessConfig.All is known.
func checkLabelTargetValues(def *Def, coord string, cfg *HeadlessConfig, rules []LabelRule) error {
	return checkLabelTargetValuesWith(def, coord, cfg, rules, modelCheckOpts{cfg: cfg})
}

func checkLabelTargetValuesWith(def *Def, coord string, cfg *HeadlessConfig, rules []LabelRule, opts modelCheckOpts) error {
	opts.cfg = cfg
	if len(rules) == 0 {
		return nil
	}
	normCoord := normalizeHarness(coord)
	all := headlessAll(cfg)
	if normCoord == "" && all == "" {
		return nil
	}
	if all == "" && normCoord != "generic" && !harness.Known(normCoord) {
		return nil
	}
	primary := normCoord
	if all != "" {
		primary = all
	}

	labelHarness := map[string]string{}
	for _, r := range rules {
		if r.Attr != LabelRuleHarness {
			continue
		}
		h := normalizeHarness(r.Value)
		if _, exists := labelHarness[r.Label]; !exists {
			labelHarness[r.Label] = h
		}
		if (all != "" || h != normCoord) && harness.HeadlessFor(h) == nil {
			hlNames := headlessNames()
			sort.Strings(hlNames)
			if all == "" && normCoord != "" {
				return fmt.Errorf("%w: @%s.harness=%s: harness %s has no headless launch for %s coordinator (headless harnesses: %s)",
					errBadModelMap, r.Label, r.Value, h, normCoord, joinComma(hlNames))
			}
			return fmt.Errorf("%w: @%s.harness=%s: harness %s has no headless launch (headless harnesses: %s)",
				errBadModelMap, r.Label, r.Value, h, joinComma(hlNames))
		}
	}

	validateModel := func(label, model, targetHarness string, isHeadless bool) error {
		return validateTargetModel("@"+label, model, targetHarness, isHeadless, opts)
	}

	checkedRule := map[string]bool{}
	labelReachesPrimary := map[string]bool{}
	var firstErr error
	if def != nil {
		walkDefAgentStates(def, func(_ string, _ *node, k *agentKind, effLabels []string) {
			if firstErr != nil {
				return
			}
			m := matchLabelRules(effLabels, rules)
			fam := hintsOf(k.dispatch).Family
			if m.harnessSet {
				fam = Family(m.harness)
			}
			t, ok := resolveFamily(fam, normCoord, cfg)
			if !ok {
				return
			}
			effH := normCoord
			isHeadless := false
			if t != "" {
				effH = t
				isHeadless = true
			}
			if effH == primary {
				for _, l := range effLabels {
					labelReachesPrimary[l] = true
				}
			}
			if !m.modelSet {
				return
			}
			if !m.harnessSet && primary != "" && effH != "" && effH != primary {
				return
			}
			checkedRule[m.modelLabel] = true
			if err := validateModel(m.modelLabel, m.model, effH, isHeadless); err != nil {
				firstErr = err
			}
		})
	}
	if firstErr != nil {
		return firstErr
	}

	for _, r := range rules {
		if r.Attr != LabelRuleModel || checkedRule[r.Label] {
			continue
		}
		if lh, ok := labelHarness[r.Label]; ok {
			if err := validateModel(r.Label, r.Value, lh, all != "" || lh != normCoord); err != nil {
				return err
			}
			continue
		}
		if (def == nil || labelReachesPrimary[r.Label]) && primary != "" {
			if err := validateModel(r.Label, r.Value, primary, all != ""); err != nil {
				return err
			}
		}
	}
	return nil
}
