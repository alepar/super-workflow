package wf

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// RenderUsage formats a grouped-by-label usage summary table with an inclusive
// row per label, a horizontal separator, a deduped TOTAL row, and any
// applicable unreported-cost or coordinator-compaction footer notes.
func RenderUsage(rep UsageReport) string {
	rows := slices.Clone(rep.ByLabel)
	slices.SortFunc(rows, func(a, b LabelUsage) int {
		return cmp.Compare(a.Label, b.Label)
	})

	showReasoning := rep.Total.ReasoningTokens > 0
	if !showReasoning {
		for _, r := range rows {
			if r.ReasoningTokens > 0 {
				showReasoning = true
				break
			}
		}
	}

	headers := []string{"LABEL", "UNITS", "INPUT", "OUTPUT", "CACHE READ", "CACHE WRITE"}
	if showReasoning {
		headers = append(headers, "REASONING")
	}
	headers = append(headers, "COST")

	formatCells := func(r LabelUsage, fallbackLabel string) []string {
		cells := make([]string, 0, len(headers))
		cells = append(cells,
			cmp.Or(r.Label, fallbackLabel),
			formatGroupedInt(int64(r.UnitCount)),
			formatGroupedInt(r.InputTokens),
			formatGroupedInt(r.OutputTokens),
			formatGroupedInt(r.CacheReadTokens),
			formatGroupedInt(r.CacheWriteTokens),
		)
		if showReasoning {
			cells = append(cells, formatGroupedInt(r.ReasoningTokens))
		}
		cells = append(cells, formatUsageCost(r))
		return cells
	}

	formattedRows := make([][]string, len(rows))
	for i, r := range rows {
		formattedRows[i] = formatCells(r, "")
	}
	totalCells := formatCells(rep.Total, "TOTAL")

	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len(h)
	}
	for _, cells := range formattedRows {
		for i, c := range cells {
			if len(c) > widths[i] {
				widths[i] = len(c)
			}
		}
	}
	for i, c := range totalCells {
		if len(c) > widths[i] {
			widths[i] = len(c)
		}
	}

	lineWidth := 0
	for i, w := range widths {
		if i > 0 {
			lineWidth += 2
		}
		lineWidth += w
	}

	var b strings.Builder
	writeRow := func(cells []string) {
		for i, c := range cells {
			if i > 0 {
				b.WriteString("  ")
			}
			pad := widths[i] - len(c)
			if i == 0 {
				b.WriteString(c)
				for range pad {
					b.WriteByte(' ')
				}
			} else {
				for range pad {
					b.WriteByte(' ')
				}
				b.WriteString(c)
			}
		}
		b.WriteByte('\n')
	}

	writeRow(headers)
	for _, cells := range formattedRows {
		writeRow(cells)
	}
	b.WriteString(strings.Repeat("-", lineWidth))
	b.WriteByte('\n')
	writeRow(totalCells)

	switch {
	case rep.Total.UnreportedCostUnits == 1:
		b.WriteString("Note: 1 transcript had no reported cost\n")
	case rep.Total.UnreportedCostUnits > 1:
		fmt.Fprintf(&b, "Note: %d transcripts had no reported cost\n", rep.Total.UnreportedCostUnits)
	}
	if rep.CoordinatorPartial {
		b.WriteString("Note: coordinator usage is partial (baseline unavailable, or transcript rotated/compacted)\n")
	}
	return b.String()
}

func formatUsageCost(row LabelUsage) string {
	if row.UnitCount == 0 {
		return "$0.00"
	}
	if row.ReportedCostUnits == 0 && row.CostUSD == 0 {
		return "--"
	}
	if row.CostUSD > 0 && row.CostUSD < 0.01 {
		return fmt.Sprintf("$%.4f", row.CostUSD)
	}
	return fmt.Sprintf("$%.2f", row.CostUSD)
}

func formatGroupedInt(n int64) string {
	neg := n < 0
	var u uint64
	if neg {
		u = uint64(-(n + 1)) + 1
	} else {
		u = uint64(n)
	}
	raw := strconv.FormatUint(u, 10)
	if len(raw) <= 3 {
		if neg {
			return "-" + raw
		}
		return raw
	}
	var b strings.Builder
	commas := (len(raw) - 1) / 3
	total := len(raw) + commas
	if neg {
		total++
	}
	b.Grow(total)
	if neg {
		b.WriteByte('-')
	}
	rem := len(raw) % 3
	if rem == 0 {
		rem = 3
	}
	b.WriteString(raw[:rem])
	for i := rem; i < len(raw); i += 3 {
		b.WriteByte(',')
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}
