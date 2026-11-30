package prompttmpl

import (
	"sort"
	"strings"
)

// Tokens retain source coordinates even when a structural tag consumes its
// surrounding line or a backslash escapes a literal delimiter.
type token struct {
	pos        Position
	text       string
	after      string
	eol        string
	tag        bool
	standalone bool
}

func lex(file, source string) ([]token, *Diagnostic) {
	lines := lineOffsets(source)
	pos := func(at int) Position {
		line := sourceLine(lines, at)
		return Position{File: file, Line: line + 1, Column: at - lines[line] + 1, Offset: at}
	}
	var tokens []token
	literal := func(start, end int) *Diagnostic {
		if start == end {
			return nil
		}
		text, legacy := literalText(source, start, end, lines)
		if legacy >= 0 {
			return parseIssue(LegacyToken, pos(legacy), "legacy bracket token; use a template tag or escape the opening bracket")
		}
		tokens = append(tokens, token{pos: pos(start), text: text})
		return nil
	}

	start := 0
	for at := 0; at < len(source); {
		if begins(source[at:], `\{{`) {
			at += 3
			continue
		}
		if !begins(source[at:], "{{") {
			at++
			continue
		}
		end := at + 2
		for end < len(source) && !begins(source[end:], "}}") {
			end++
		}
		if end == len(source) {
			return nil, parseIssue(Syntax, pos(at), "unclosed template tag")
		}
		body := strings.TrimSpace(source[at+2 : end])
		end += 2
		comment := begins(body, "!")
		if !comment && !singleTagLine(source, at, end) {
			return nil, parseIssue(Syntax, pos(at), "tag must fit on one line")
		}

		line := sourceLine(lines, at)
		last := sourceLine(lines, end)
		after := source[end:lineBoundary(lines, last+2, len(source))]
		lo, hi, eol, only := wholeTagLine(source, lines, line, last, at, end)
		standalone := only && topLevelIndent(source[lo:at])
		if only && (comment || structural(body)) {
			if diag := literal(start, lo); diag != nil {
				return nil, diag
			}
			start = hi
		} else {
			if diag := literal(start, at); diag != nil {
				return nil, diag
			}
			start = end
		}
		if !comment {
			tokens = append(tokens, token{pos: pos(at), text: body, tag: true, standalone: standalone, after: after, eol: eol})
		}
		at = start
	}
	if diag := literal(start, len(source)); diag != nil {
		return nil, diag
	}
	return tokens, nil
}

func lineOffsets(source string) []int {
	starts := []int{0}
	for i := range len(source) {
		if source[i] == '\n' || source[i] == '\r' && (i+1 == len(source) || source[i+1] != '\n') {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func sourceLine(lines []int, at int) int {
	return sort.Search(len(lines), func(i int) bool { return lines[i] > at }) - 1
}

func lineBoundary(lines []int, i, length int) int {
	if i >= len(lines) {
		return length
	}
	return lines[i]
}

func singleTagLine(source string, start, end int) bool {
	for i := start; i < end; i++ {
		if source[i] == '\r' || source[i] == '\n' {
			return false
		}
	}
	return true
}

// wholeTagLine also handles a multiline author comment. Its entire line
// extent is removed when neither end shares a line with literal content.
func wholeTagLine(source string, lines []int, first, last, start, end int) (lo, hi int, eol string, ok bool) {
	lo, hi = lines[first], lineBoundary(lines, last+1, len(source))
	tail := hi
	if tail > end && source[tail-1] == '\n' {
		tail--
	}
	if tail > end && source[tail-1] == '\r' {
		tail--
	}
	if !horizontalSpace(source[lo:start]) || !horizontalSpace(source[end:tail]) {
		return lo, hi, "", false
	}
	return lo, hi, source[tail:hi], true
}

func structural(body string) bool {
	return body == "else" || len(body) != 0 && (body[0] == '#' || body[0] == '/' || body[0] == '>')
}

func horizontalSpace(s string) bool {
	for i := range len(s) {
		if s[i] != ' ' && s[i] != '\t' {
			return false
		}
	}
	return true
}

func topLevelIndent(s string) bool {
	if len(s) > 3 {
		return false
	}
	for i := range len(s) {
		if s[i] != ' ' {
			return false
		}
	}
	return true
}

func literalText(source string, start, end int, lines []int) (string, int) {
	var out strings.Builder
	from := start
	slashes := 0
	for i := start; i < end; i++ {
		switch source[i] {
		case '\\':
			if i+3 <= end && begins(source[i:end], `\{{`) {
				out.WriteString(source[from:i])
				out.WriteString("{{")
				i += 2
				from = i + 1
				slashes = 0
			} else {
				slashes++
			}
		case '[':
			if slashes%2 == 0 && legacyBracket(source, i, end, lines) {
				return "", i
			}
			fallthrough
		default:
			slashes = 0
		}
	}
	if from == start {
		return source[start:end], -1
	}
	out.WriteString(source[from:end])
	return out.String(), -1
}

// Bare uppercase labels are reserved for the legacy-token diagnostic. A
// literal bare label can escape its bracket. Explicit Markdown links and link
// definitions, checkboxes, and brackets surrounding a tag remain literal.
func legacyBracket(source string, at, end int, lines []int) bool {
	i := at + 1
	if i == end || !uppercase(source[i]) {
		return false
	}
	for i < end && (uppercase(source[i]) || digit(source[i]) || source[i] == '_') {
		i++
	}
	if i == end || source[i] != ']' {
		return false
	}
	i++
	if i < end {
		switch source[i] {
		case '(', '[':
			return false
		case ':':
			if topLevelIndent(source[lines[sourceLine(lines, at)]:at]) {
				return false
			}
		}
	}
	// The second bracket in [description][LABEL] is a link reference.
	return at == 0 || source[at-1] != ']'
}

func begins(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

func ends(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}

func uppercase(b byte) bool { return b >= 'A' && b <= 'Z' }
func letter(b byte) bool    { return uppercase(b) || b >= 'a' && b <= 'z' }
func digit(b byte) bool     { return b >= '0' && b <= '9' }
