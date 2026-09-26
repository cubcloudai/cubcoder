package main

import (
	"os"
	"strings"
)

// mdRenderer turns the model's streamed markdown answer into styled terminal
// output. Streaming makes this line-oriented: deltas are buffered until a
// newline completes a line, then that line is rendered (a code fence spans
// lines, so fence state is kept between them). Off a TTY it passes bytes
// through untouched, so piped/scripted output keeps literal markdown.
type mdRenderer struct {
	enabled bool
	buf     strings.Builder // the current, not-yet-complete line
	inFence bool            // inside a ``` / ~~~ code block
}

func newMDRenderer(enabled bool) *mdRenderer { return &mdRenderer{enabled: enabled} }

func (m *mdRenderer) reset() {
	m.buf.Reset()
	m.inFence = false
}

// write consumes a streamed delta, rendering every line it completes and
// holding the trailing partial line for the next delta.
func (m *mdRenderer) write(s string) {
	if !m.enabled {
		os.Stdout.WriteString(s)
		return
	}
	m.buf.WriteString(s)
	data := m.buf.String()
	m.buf.Reset()
	for {
		i := strings.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		os.Stdout.WriteString(m.renderLine(data[:i]) + "\n")
		data = data[i+1:]
	}
	m.buf.WriteString(data)
}

// flush renders any buffered partial line (no trailing newline). Called when
// something else is about to take the terminal (a tool line, the footer) so a
// half-streamed line isn't left dangling in the buffer.
func (m *mdRenderer) flush() {
	if m.buf.Len() == 0 {
		return
	}
	line := m.buf.String()
	m.buf.Reset()
	if m.enabled {
		os.Stdout.WriteString(m.renderLine(line))
	} else {
		os.Stdout.WriteString(line)
	}
}

// renderLine styles one complete line and returns it (no trailing newline). It
// updates fence state as a side effect, so it must be called in line order.
func (m *mdRenderer) renderLine(line string) string {
	trimmed := strings.TrimSpace(line)

	// Code fences toggle a verbatim block. The opening fence shows its language
	// label dimmed; the closing fence a dim rule, so the block has clear edges.
	if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
		m.inFence = !m.inFence
		if m.inFence {
			if lang := strings.TrimSpace(strings.TrimLeft(trimmed, "`~")); lang != "" {
				return dim + lang + reset
			}
		}
		return dim + "───" + reset
	}
	if m.inFence {
		// Verbatim code: a dim left gutter, no inline markdown parsing.
		return dim + "│ " + reset + line
	}

	// Headings: bold cyan, markers stripped. No inline styling — a nested ANSI
	// reset would drop the heading's own bold/color for the rest of the line.
	if h := headingLevel(trimmed); h > 0 {
		return bold + cyan + stripInline(strings.TrimSpace(trimmed[h:])) + reset
	}
	// Horizontal rule.
	if isRule(trimmed) {
		return dim + strings.Repeat("─", ruleWidth()) + reset
	}
	// Blockquote: dim the whole line (again, no nested styling).
	if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
		return dim + "│ " + stripInline(strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))) + reset
	}
	// List items: keep the author's indent, swap the marker for a cyan bullet
	// (unordered) or keep the number (ordered), then style the rest inline.
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	rest := line[len(indent):]
	if _, after, ok := unorderedItem(rest); ok {
		return indent + cyan + "•" + reset + " " + renderInline(after)
	}
	if num, after, ok := orderedItem(rest); ok {
		return indent + cyan + num + reset + " " + renderInline(after)
	}

	return renderInline(line)
}

// headingLevel returns the number of leading '#'s (1–6) if line is an ATX
// heading (`#`s then a space), else 0.
func headingLevel(trimmed string) int {
	n := 0
	for n < len(trimmed) && trimmed[n] == '#' {
		n++
	}
	if n >= 1 && n <= 6 && n < len(trimmed) && trimmed[n] == ' ' {
		return n
	}
	return 0
}

// isRule reports whether trimmed is a horizontal rule: three or more of the
// same -, *, or _ (spaces allowed between).
func isRule(trimmed string) bool {
	for _, ch := range []byte{'-', '*', '_'} {
		s := strings.ReplaceAll(trimmed, " ", "")
		if len(s) >= 3 && strings.Count(s, string(ch)) == len(s) {
			return true
		}
	}
	return false
}

func unorderedItem(s string) (marker, rest string, ok bool) {
	if len(s) >= 2 && (s[0] == '-' || s[0] == '*' || s[0] == '+') && s[1] == ' ' {
		return s[:1], s[2:], true
	}
	return "", "", false
}

// orderedItem matches "N. " or "N) " and returns the "N." marker plus the rest.
func orderedItem(s string) (marker, rest string, ok bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i+1 >= len(s) || (s[i] != '.' && s[i] != ')') || s[i+1] != ' ' {
		return "", "", false
	}
	return s[:i] + ".", s[i+2:], true
}

// ruleWidth picks a rule length from the terminal width, clamped to a tidy
// range so it never spans an ultrawide terminal or collapses on a narrow one.
func ruleWidth() int {
	w := termWidth(os.Stdout.Fd())
	if w <= 0 {
		return 40
	}
	w -= 2
	if w > 60 {
		w = 60
	}
	if w < 8 {
		w = 8
	}
	return w
}

// renderInline styles inline markdown within one line: `code`, **bold**,
// *italic*, and [text](url). The base style is normal text, so the reset after
// each span returns correctly to the paragraph default. Underscore emphasis is
// deliberately not handled — snake_case and file_names would mangle.
func renderInline(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i := 0; i < len(r); {
		switch {
		case r[i] == '`':
			if j := indexRune(r, i+1, '`'); j >= 0 {
				b.WriteString(cyan + string(r[i+1:j]) + reset)
				i = j + 1
				continue
			}
		case r[i] == '*' && i+1 < len(r) && r[i+1] == '*':
			if j := indexDouble(r, i+2, '*'); j >= 0 {
				b.WriteString(bold + renderInline(string(r[i+2:j])) + reset)
				i = j + 2
				continue
			}
		case r[i] == '*':
			if j := indexSingleStar(r, i+1); j >= 0 {
				b.WriteString(italic + string(r[i+1:j]) + reset)
				i = j + 1
				continue
			}
		case r[i] == '[':
			if text, url, end, ok := parseLink(r, i); ok {
				b.WriteString(underline + text + reset + dim + " (" + url + ")" + reset)
				i = end
				continue
			}
		}
		b.WriteRune(r[i])
		i++
	}
	return b.String()
}

// stripInline removes inline markdown markers without styling, for contexts
// that carry their own outer style (headings, blockquotes).
func stripInline(s string) string {
	rep := strings.NewReplacer("**", "", "`", "")
	return rep.Replace(s)
}

func indexRune(r []rune, from int, ch rune) int {
	for i := from; i < len(r); i++ {
		if r[i] == ch {
			return i
		}
	}
	return -1
}

func indexDouble(r []rune, from int, ch rune) int {
	for i := from; i+1 < len(r); i++ {
		if r[i] == ch && r[i+1] == ch {
			return i
		}
	}
	return -1
}

// indexSingleStar finds the next lone '*' (not part of '**') at or after from.
func indexSingleStar(r []rune, from int) int {
	for i := from; i < len(r); i++ {
		if r[i] == '*' {
			if i+1 < len(r) && r[i+1] == '*' {
				i++ // skip a '**' pair
				continue
			}
			return i
		}
	}
	return -1
}

// parseLink parses [text](url) starting at r[i]=='['. It returns the text, url,
// and the index just past the closing ')'.
func parseLink(r []rune, i int) (text, url string, end int, ok bool) {
	close := indexRune(r, i+1, ']')
	if close < 0 || close+1 >= len(r) || r[close+1] != '(' {
		return "", "", 0, false
	}
	paren := indexRune(r, close+2, ')')
	if paren < 0 {
		return "", "", 0, false
	}
	return string(r[i+1 : close]), string(r[close+2 : paren]), paren + 1, true
}
