package wf

import (
	"flag"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
)

// HarnessModelDiscovery describes how to query the supported model list for one harness.
type HarnessModelDiscovery struct {
	Harness string `json:"harness"`
	Hint    string `json:"hint"`
}

// DefLabelModels lists the reachable agent state paths covered by one label.
type DefLabelModels struct {
	Label  string   `json:"label"`
	States []string `json:"states"` // sorted unique state paths relative to def (e.g. "Design", "DesignRoast/RoastExplore")
}

// DefModels summarizes the model tiers, static per-state efforts, and agent
// labels declared across a workflow definition and its reachable children.
type DefModels struct {
	Def            string                  `json:"def"`
	Tiers          map[Tier][]string       `json:"tiers,omitempty"`          // tier -> sorted unique short state names
	OwnEfforts     []string                `json:"ownEfforts,omitempty"`     // sorted "State=effort"
	Labels         []DefLabelModels        `json:"labels,omitempty"`         // sorted by Label
	ModelDiscovery []HarnessModelDiscovery `json:"modelDiscovery,omitempty"` // sorted by Harness
}

// InspectModels inspects def and its reachable child definitions for model
// tiers, static per-state efforts, and effective agent labels.
func InspectModels(def *Def) DefModels {
	if def == nil {
		return DefModels{}
	}
	out := DefModels{Def: def.name}
	tierSet := map[Tier]map[string]bool{}
	effortSet := map[string]bool{}
	labelSet := map[string]map[string]bool{}

	addTier := func(t Tier, state string) {
		if t == "" {
			return
		}
		if tierSet[t] == nil {
			tierSet[t] = map[string]bool{}
		}
		tierSet[t][state] = true
	}

	walkDefAgentStates(def, func(statePath string, n *node, k *agentKind, effLabels []string) {
		h := hintsOf(k.dispatch)
		addTier(h.Tier, n.name)
		if k.retry != nil {
			for _, step := range k.retry.escalate {
				addTier(step.Tier, n.name)
			}
		}
		if h.Effort != "" {
			effortSet[n.name+"="+h.Effort] = true
		}
		for _, l := range effLabels {
			if labelSet[l] == nil {
				labelSet[l] = map[string]bool{}
			}
			labelSet[l][statePath] = true
		}
	})

	for _, t := range dispatchTiers {
		set := tierSet[t]
		if len(set) == 0 {
			continue
		}
		if out.Tiers == nil {
			out.Tiers = map[Tier][]string{}
		}
		names := make([]string, 0, len(set))
		for s := range set {
			names = append(names, s)
		}
		sort.Strings(names)
		out.Tiers[t] = names
	}

	if len(effortSet) > 0 {
		out.OwnEfforts = make([]string, 0, len(effortSet))
		for s := range effortSet {
			out.OwnEfforts = append(out.OwnEfforts, s)
		}
		sort.Strings(out.OwnEfforts)
	}

	if len(labelSet) > 0 {
		labels := make([]string, 0, len(labelSet))
		for l := range labelSet {
			labels = append(labels, l)
		}
		sort.Strings(labels)
		out.Labels = make([]DefLabelModels, len(labels))
		for i, l := range labels {
			set := labelSet[l]
			states := make([]string, 0, len(set))
			for s := range set {
				states = append(states, s)
			}
			sort.Strings(states)
			out.Labels[i] = DefLabelModels{Label: l, States: states}
		}
	}

	hNames := slices.Clone(harness.Names())
	sort.Strings(hNames)
	for _, h := range hNames {
		if hint := harness.ModelDiscoveryHint(harness.For(h)); hint != "" {
			out.ModelDiscovery = append(out.ModelDiscovery, HarnessModelDiscovery{
				Harness: h,
				Hint:    hint,
			})
		}
	}
	return out
}

// RenderModelsHelp renders a human-readable --model-map reference for def,
// including its tiers, effective agent labels, and states with static efforts.
func RenderModelsHelp(def *Def) string {
	m := InspectModels(def)
	var b strings.Builder
	b.WriteString("--model-map <entry>[,<entry>...] (repeatable)\n")
	b.WriteString("  <tier>=<model>              override model for tier (light, standard, strong, top)\n")
	b.WriteString("  <tier>.effort=<effort>      override effort for tier (low, medium, high, xhigh, max, or harness default)\n")
	b.WriteString("  all=<model>                 override model for every tier\n")
	b.WriteString("  all.effort=<effort>         override effort for every tier\n")
	b.WriteString("  <harness>.<tier>[.effort]=… override tier model or effort for child harness <harness>\n")
	b.WriteString("  <harness>.all[.effort]=…    override all tiers for child harness <harness>\n")
	b.WriteString("  @<label>=<model>            ordered override for agent units carrying <label> (first match wins)\n")
	b.WriteString("  @<label>.effort=<effort>    ordered effort override for agent units carrying <label> (first match wins)\n")
	b.WriteString("  @<label>.harness=<harness>  ordered target-harness override for agent units carrying <label> (first match wins)\n")

	fmt.Fprintf(&b, "\ntiers %s uses, and the steps each runs:\n", m.Def)
	if len(m.Tiers) == 0 {
		b.WriteString("  (none)\n")
	} else {
		for _, t := range dispatchTiers {
			if states := m.Tiers[t]; len(states) > 0 {
				fmt.Fprintf(&b, "  %-8s %s\n", t, joinComma(states))
			}
		}
	}

	if len(m.Labels) > 0 {
		fmt.Fprintf(&b, "\nlabels %s uses, and the agent states each covers:\n", m.Def)
		width := 8
		for _, row := range m.Labels {
			if w := len(row.Label) + 1; w > width {
				width = w
			}
		}
		for _, row := range m.Labels {
			fmt.Fprintf(&b, "  %-*s %s\n", width, "@"+row.Label, joinComma(row.States))
		}
	}

	if len(m.OwnEfforts) > 0 {
		b.WriteString("\nsteps with their own effort (<tier>.effort and all.effort do not override them; @<label>.effort does):\n")
		fmt.Fprintf(&b, "  %s\n", joinComma(m.OwnEfforts))
	}

	if len(m.ModelDiscovery) > 0 {
		b.WriteString("\nModel discovery by harness:\n")
		width := 8
		for _, row := range m.ModelDiscovery {
			if len(row.Harness) > width {
				width = len(row.Harness)
			}
		}
		for _, row := range m.ModelDiscovery {
			fmt.Fprintf(&b, "  %-*s %s\n", width, row.Harness, row.Hint)
		}
	}
	return b.String()
}

func init() {
	Subcommands = append(Subcommands, Subcommand{
		Name:    "models",
		Flags:   []string{"--json"},
		Summary: "list the model tiers, agent labels, and --model-map routing keys <definition> uses (--json: DefModels)",
		handle:  modelsCommand,
	})
}

func modelsCommand(c *cli, row Subcommand, args []string) int {
	fs := flag.NewFlagSet(row.Name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	asJSON := fs.Bool("json", false, "print DefModels as JSON")
	usageText := "models: usage: models <definition> [--json]"
	name, rest := "", args
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		name, rest = args[0], args[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return c.failf(exitUsage, "%s", usageText)
	}
	if name == "" && fs.NArg() == 1 {
		name = fs.Arg(0)
	} else if fs.NArg() > 0 {
		return c.failf(exitUsage, "%s", usageText)
	}
	if name == "" && c.cfg.named() && len(c.cfg.Defs) > 0 {
		name = c.cfg.Defs[0].Def.name
	}
	if name == "" {
		return c.failf(exitUsage, "models: expected <definition>")
	}
	reg := c.registration(name)
	if reg == nil {
		return c.failf(exitUsage, "models: unknown definition %s", name)
	}
	if *asJSON {
		return c.printJSON(InspectModels(reg.Def))
	}
	fmt.Fprint(c.stdout, RenderModelsHelp(reg.Def))
	return exitOK
}
