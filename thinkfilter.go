package main

import "strings"

// thinkFilter strips reasoning blocks a model sometimes emits inside its
// content stream — a <think>…</think> (or <reasoning>, <antThinking>) wrapper
// that leaks into the answer, seen on a -no-thinking run (CC-17). Real thinking
// arrives on a separate channel (onReason); this only cleans content.
//
// It is fed streamed deltas and returns the text safe to display so far,
// holding back any trailing fragment that might be the start of a tag until
// more arrives or flush() is called at the end of the turn. Tag matching is
// ASCII case-insensitive.
type thinkFilter struct {
	inThink bool
	buf     string // held tail: a possible partial tag, or dropped think text
}

var (
	thinkOpen  = []string{"<think>", "<thinking>", "<reasoning>", "<antthinking>"}
	thinkClose = []string{"</think>", "</thinking>", "</reasoning>", "</antthinking>"}
)

func (f *thinkFilter) feed(s string) string {
	work := f.buf + s
	low := asciiLower(work)
	var out strings.Builder
	i := 0
	for i < len(work) {
		if !f.inThink {
			idx, n := firstTag(low, i, thinkOpen)
			if idx < 0 {
				hold := partialTailLen(low[i:], thinkOpen)
				out.WriteString(work[i : len(work)-hold])
				f.buf = work[len(work)-hold:]
				return out.String()
			}
			out.WriteString(work[i:idx])
			i = idx + n
			f.inThink = true
		} else {
			idx, n := firstTag(low, i, thinkClose)
			if idx < 0 {
				// Still inside the block: drop the visible part, keep only a tail
				// that might be the start of a close tag for the next delta.
				hold := partialTailLen(low[i:], thinkClose)
				f.buf = work[len(work)-hold:]
				return out.String()
			}
			i = idx + n
			f.inThink = false
		}
	}
	f.buf = ""
	return out.String()
}

// flush returns any held text at the end of the turn. A tail held outside a
// block was a partial open tag that never completed, so it is real content and
// is shown; a tail held inside a block is dropped.
func (f *thinkFilter) flush() string {
	out := ""
	if !f.inThink {
		out = f.buf
	}
	f.buf = ""
	f.inThink = false
	return out
}

// firstTag returns the earliest index at or after from where any tag occurs in
// low, and that tag's length, or (-1, 0) if none does.
func firstTag(low string, from int, tags []string) (int, int) {
	best, bestLen := -1, 0
	for _, t := range tags {
		if j := strings.Index(low[from:], t); j >= 0 {
			if idx := from + j; best < 0 || idx < best {
				best, bestLen = idx, len(t)
			}
		}
	}
	return best, bestLen
}

// partialTailLen returns the length of the longest suffix of s that is a proper
// prefix of some tag, so a tag split across deltas is not emitted early.
func partialTailLen(s string, tags []string) int {
	maxLen := 0
	for _, t := range tags {
		limit := len(t) - 1
		if limit > len(s) {
			limit = len(s)
		}
		for k := 1; k <= limit; k++ {
			if s[len(s)-k:] == t[:k] && k > maxLen {
				maxLen = k
			}
		}
	}
	return maxLen
}

// asciiLower lowercases ASCII letters only, preserving byte length so indices
// into the result map back onto the original string.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}
