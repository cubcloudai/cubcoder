package main

import "testing"

// feedAll streams s one rune at a time through the filter plus a final flush,
// the worst case for tags split across deltas.
func feedAll(f *thinkFilter, chunks []string) string {
	out := ""
	for _, c := range chunks {
		out += f.feed(c)
	}
	return out + f.flush()
}

func TestThinkFilter(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{"no tags", []string{"hello world"}, "hello world"},
		{"whole block", []string{"a<think>secret</think>b"}, "ab"},
		{"case insensitive", []string{"a<antThinking>x</antThinking>b"}, "ab"},
		{"split open tag", []string{"a<thi", "nk>x</think>b"}, "ab"},
		{"split close tag", []string{"a<think>x</thi", "nk>b"}, "ab"},
		{"rune by rune", splitRunes("keep<reasoning>drop</reasoning>end"), "keepend"},
		{"lone lt not a tag", []string{"1 < 2 and 3 > 2"}, "1 < 2 and 3 > 2"},
		{"unclosed partial shows", []string{"done<thi"}, "done<thi"},
		{"only block", []string{"<think>all of it</think>"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var f thinkFilter
			if got := feedAll(&f, c.chunks); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func splitRunes(s string) []string {
	var out []string
	for _, r := range s {
		out = append(out, string(r))
	}
	return out
}
