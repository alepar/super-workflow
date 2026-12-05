package wf

import (
	"fmt"
	"strings"

	"github.com/alepar/super-workflow/docs/proposals/go-api/harness"
	"github.com/alepar/super-workflow/docs/proposals/go-api/prompttmpl"
)

// feedSplit is what splitFeed knows about the document besides its text.
type feedSplit struct {
	// commandPrefix recognizes a command line by the executable the engine
	// prints (isCommandLine).
	commandPrefix string
	// wholeLines are lines the engine wrote that stay whole: membership, by
	// the exact line.
	wholeLines map[string]bool
	// contractFences are engine-written output-contract fenced blocks keyed by
	// their exact fenced text: membership, by the exact block, so an oversized
	// contract spills to a file while author fences stay inline or overflow.
	contractFences map[string]feedBlock
	// spill moves a data block that fits no page to a file and returns the
	// one line that stands for it. nil when the engine has nowhere to write.
	spill func(feedBlock) (string, error)
}

// feedBlock is a spillable fenced block (a labelled data block from
// prompttmpl.DataFences, or an engine-written output contract fence): Payload
// is the value between its fence lines, with neither fence nor the line break
// before the closing one.
type feedBlock struct {
	Info        string // the fence's info string
	Payload     string
	Instruction bool // true for engine-written instructions (output contract), false for task data
}

// The boundaries a page may end at, largest first.
const (
	feedCutSection   = iota // before a heading
	feedCutParagraph        // at a blank line
	feedCutLine             // at a line break
	feedCutSentence         // after a sentence
	feedCutWord             // between words
	feedCutInWord           // inside a word that alone exceeds a page
)

// feedAtom is the smallest piece splitFeed moves between pages: a word, or
// a solid piece that is never wrapped or cut (a command line, a code span
// with the text around it, a fenced block, a file line).
type feedAtom struct {
	gap   string // the white space before it in the document
	text  string
	cut   int // the boundary before it
	solid bool
	block *feedBlock // a data block, which can move to a file
}

// splitFeed cuts parts, in order, into page bodies that each fit room's
// bytes and lines, with nothing left out. Each part is read on its own: a
// fence one part leaves open does not reach the next, so text the engine
// writes after a value is never inside the value's block. A page ends at the
// largest boundary in its back half: a section, else a paragraph, a line, a
// sentence, a word. Prose wraps between words at room.Columns. Only a prose
// word that alone exceeds a page is cut inside. A command line, a code span
// and a closed fenced block are never wrapped or cut. A data block that
// fits no page goes to a file through o.spill; any other solid piece that
// fits no page is a PromptOverflowError (Page, Block and BlockLine set).
func splitFeed(parts []string, room harness.PromptEnvelope, o feedSplit) ([]string, error) {
	if room.Bytes <= 0 || room.Lines <= 0 || room.Columns < 8 {
		return nil, fmt.Errorf("invalid prompt envelope")
	}
	var atoms []feedAtom
	for _, part := range parts {
		from := len(atoms)
		atoms = append(atoms, feedAtoms(part, o)...)
		if from > 0 && from < len(atoms) {
			atoms[from].gap = "\n\n" + atoms[from].gap
			atoms[from].cut = min(atoms[from].cut, feedCutParagraph)
		}
	}
	var pages []string
	for start := 0; start < len(atoms); {
		end := feedReach(atoms, start, room)
		if end == start {
			var err error
			if atoms, err = shrinkAtom(atoms, start, room, o, len(pages)+1); err != nil {
				return nil, err
			}
			continue
		}
		if end < len(atoms) {
			end = feedCut(atoms, start, end)
		}
		pages = append(pages, renderAtoms(atoms[start:end], room.Columns))
		start = end
	}
	if len(pages) == 0 {
		pages = []string{""}
	}
	return pages, nil
}

func feedFits(atoms []feedAtom, room harness.PromptEnvelope) bool {
	page := renderAtoms(atoms, room.Columns)
	return len(page) <= room.Bytes && strings.Count(page, "\n") <= room.Lines
}

// feedReach is the furthest end for which atoms[start:end] fits one page.
func feedReach(atoms []feedAtom, start int, room harness.PromptEnvelope) int {
	fits, step := start, 1
	for fits < len(atoms) {
		next := min(fits+step, len(atoms))
		if !feedFits(atoms[start:next], room) {
			over := next
			for over-fits > 1 {
				if mid := (fits + over) / 2; feedFits(atoms[start:mid], room) {
					fits = mid
				} else {
					over = mid
				}
			}
			return fits
		}
		fits, step = next, step*2
	}
	return fits
}

// feedCut is where the page that could hold atoms[start:reach] ends: the
// largest boundary in its back half, the latest among equals. The front half
// is not searched, so a heading near the top of a page does not end it there.
func feedCut(atoms []feedAtom, start, reach int) int {
	size := 0
	for _, a := range atoms[start:reach] {
		size += len(a.gap) + len(a.text)
	}
	cut, best, tail := reach, atoms[reach].cut, 0
	for k := reach - 1; k > start; k-- {
		tail += len(atoms[k].gap) + len(atoms[k].text)
		if tail*2 > size {
			break
		}
		if atoms[k].cut < best {
			cut, best = k, atoms[k].cut
		}
	}
	return cut
}

// shrinkAtom makes room for atoms[i], which alone exceeds a page: a fenced
// block becomes its file line, a prose word is cut at the most that fits.
func shrinkAtom(atoms []feedAtom, i int, room harness.PromptEnvelope, o feedSplit, page int) ([]feedAtom, error) {
	a := atoms[i]
	switch {
	case a.block != nil && o.spill != nil:
		line, err := o.spill(*a.block)
		if err != nil {
			return nil, err
		}
		atoms[i] = feedAtom{gap: a.gap, text: line, cut: a.cut, solid: true}
		return atoms, nil
	case a.solid:
		return nil, &PromptOverflowError{Page: page, Block: len(a.text), BlockLine: pieceStart(a.text)}
	}
	runes := []rune(a.text)
	fits, over := 0, len(runes)
	for over-fits > 1 {
		mid := (fits + over) / 2
		if feedFits([]feedAtom{{gap: a.gap, text: string(runes[:mid])}}, room) {
			fits = mid
		} else {
			over = mid
		}
	}
	if fits == 0 {
		return nil, &PromptOverflowError{Page: page, Block: len(a.text), BlockLine: pieceStart(a.text)}
	}
	rest := feedAtom{text: string(runes[fits:]), cut: feedCutInWord}
	atoms[i].text = string(runes[:fits])
	return append(atoms[:i+1], append([]feedAtom{rest}, atoms[i+1:]...)...), nil
}

// renderAtoms is one page body. The first atom keeps only its indentation;
// a prose line wraps between words at columns.
func renderAtoms(atoms []feedAtom, columns int) string {
	var b strings.Builder
	col := 0
	for k, a := range atoms {
		indent, broke := gapIndent(a.gap)
		switch {
		case k == 0:
			b.WriteString(indent)
			col = len(indent)
		case broke:
			b.WriteString(a.gap)
			col = len(indent)
		case a.gap != "" && col > 0 && col+len(a.gap)+textColumns(a.text) > columns:
			b.WriteByte('\n')
			col = 0
		default:
			b.WriteString(a.gap)
			col += len(a.gap)
		}
		b.WriteString(a.text)
		col += textColumns(a.text)
	}
	b.WriteByte('\n')
	return b.String()
}

// pieceStart is the start of s's first line, enough to find the piece by.
func pieceStart(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			s = s[:i]
			break
		}
	}
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return escapeControl(s)
}

// gapIndent is the spaces after gap's last line break, and whether it has one.
func gapIndent(gap string) (string, bool) {
	for i := len(gap) - 1; i >= 0; i-- {
		if gap[i] == '\n' {
			return gap[i+1:], true
		}
	}
	return "", false
}

// textColumns conservatively counts a non-ASCII rune as two columns.
func textColumns(s string) int {
	n := 0
	for _, r := range s {
		if r > 127 {
			n++
		}
		n++
	}
	return n
}

// feedAtoms reads doc into atoms. Rejoined with their gaps they are doc,
// except that a control character in prose is escaped and trailing white
// space is dropped.
func feedAtoms(doc string, o feedSplit) []feedAtom {
	lines := readableLines(doc)
	data, fences := prompttmpl.DataFences(lines), prompttmpl.CodeFences(lines)
	var atoms []feedAtom
	gap := ""
	add := func(a feedAtom) {
		a.gap, gap = gap, ""
		atoms = append(atoms, a)
	}
	lineCut := func(line string) int {
		switch {
		case prompttmpl.HeadingLine(line):
			return feedCutSection
		case strings.Count(gap, "\n") > 1:
			return feedCutParagraph
		}
		return feedCutLine
	}
	for i := 0; i < len(lines); i++ {
		if i > 0 {
			gap += "\n"
		}
		for len(fences) > 0 && fences[0].Open < i {
			fences = fences[1:] // inside a data block already taken
		}
		line := lines[i]
		switch {
		case len(data) > 0 && i == data[0].Label:
			d := data[0]
			data = data[1:]
			add(feedAtom{text: joinedLines(lines[d.Label : d.Close+1]), cut: lineCut(line), solid: true,
				block: &feedBlock{Info: d.Info, Payload: joinedLines(lines[d.Payload:d.Close])}})
			i = d.Close
		case len(fences) > 0 && i == fences[0].Open && fences[0].Closed:
			// A fence that is never closed is no block: a value that opens
			// one cannot take the text after it into a piece that stays whole.
			f := fences[0]
			fences = fences[1:]
			text := joinedLines(lines[f.Open : f.Close+1])
			var block *feedBlock
			if b, ok := o.contractFences[text]; ok {
				b := b
				block = &b
			}
			add(feedAtom{text: text, cut: lineCut(line), solid: true, block: block})
			i = f.Close
		case strings.TrimSpace(line) == "":
		case isCommandLine(line, o.commandPrefix):
			cut := lineCut(line)
			text := strings.TrimLeft(line, " ")
			gap += line[:len(line)-len(text)]
			add(feedAtom{text: text, cut: cut, solid: true})
		default:
			cut := lineCut(line)
			for rest := line; rest != ""; {
				before, whole, after := cutWhole(rest, o.wholeLines)
				for _, w := range proseWords(before) {
					gap += w.gap
					if !w.solid {
						w.text = escapeControl(w.text)
					}
					add(feedAtom{text: w.text, cut: cut, solid: w.solid})
					cut = feedCutWord
					if endsSentence(w.text) {
						cut = feedCutSentence
					}
				}
				if whole != "" {
					gap += trailingSpaces(before)
					add(feedAtom{text: whole, cut: cut, solid: true})
					cut = feedCutWord
				}
				rest = after
			}
		}
	}
	return atoms
}

// cutWhole finds the first of the whole lines that line holds: the text
// before it, the line itself and the text after. With none, all is before.
func cutWhole(line string, whole map[string]bool) (before, found, after string) {
	at := len(line)
	for w := range whole {
		for i := 0; w != "" && i+len(w) <= len(line) && i <= at; i++ {
			if line[i:i+len(w)] == w {
				if i < at || len(w) > len(found) {
					at, found = i, w
				}
				break
			}
		}
	}
	return line[:at], found, line[at+len(found):]
}

func trailingSpaces(s string) string {
	return s[len(strings.TrimRight(s, " ")):]
}

func joinedLines(lines []string) string {
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String()
}

type proseWord struct {
	gap, text string
	solid     bool // holds a code span or a quoted shell word
}

// proseWords is line's words with the spaces before each. A code span, and
// a single-quoted shell word that starts a word, stay in one word with the
// text that touches them, whatever spaces they hold.
func proseWords(line string) []proseWord {
	var words []proseWord
	for i := 0; i < len(line); {
		j := i
		for j < len(line) && line[j] == ' ' {
			j++
		}
		if j == len(line) {
			break
		}
		k, solid := j, false
		if end := quotedEnd(line, j); end > 0 {
			k, solid = end, true
		}
		for k < len(line) && line[k] != ' ' {
			if line[k] != '`' {
				k++
				continue
			}
			n := backticks(line, k)
			if end := spanEnd(line, k+n, n); end > 0 {
				k, solid = end, true
			} else {
				k += n
			}
		}
		words = append(words, proseWord{gap: line[i:j], text: line[j:k], solid: solid})
		i = k
	}
	return words
}

// quotedEnd is the index after the single-quoted shell word that starts at
// line[from] (sink.Quote writes a quote inside one as '\”); 0 when none
// starts there or it is never closed.
func quotedEnd(line string, from int) int {
	if line[from] != '\'' {
		return 0
	}
	for i := from + 1; i < len(line); i++ {
		if line[i] != '\'' {
			continue
		}
		if i+3 < len(line) && line[i+1] == '\\' && line[i+2] == '\'' && line[i+3] == '\'' {
			i += 3
			continue
		}
		return i + 1
	}
	return 0
}

// backticks is the length of the backtick run at line[i:].
func backticks(line string, i int) int {
	n := 0
	for i+n < len(line) && line[i+n] == '`' {
		n++
	}
	return n
}

// spanEnd is the index after the run of exactly n backticks that closes a
// code span whose content starts at from; 0 when the line has none.
func spanEnd(line string, from, n int) int {
	for i := from; i < len(line); i++ {
		if line[i] != '`' {
			continue
		}
		run := backticks(line, i)
		if run == n {
			return i + run
		}
		i += run - 1
	}
	return 0
}

func endsSentence(word string) bool {
	word = strings.TrimRight(word, "\"')]*_")
	return word != "" && strings.ContainsRune(".!?", rune(word[len(word)-1]))
}
