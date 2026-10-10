package main

import (
	"bufio"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// box drives ReadLine over a pty of the given width, submits, and renders the
// framed input (the two rules plus content) into rows via a small terminal
// model. A sentinel reply is printed after ReadLine returns so the row the reply
// lands on is unambiguous.
func box(t *testing.T, width int, prompt, keys string) ([]string, int) {
	t.Helper()
	ptmx, pts, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()
	defer pts.Close()
	_ = pty.Setsize(pts, &pty.Winsize{Rows: 40, Cols: uint16(width)})
	if restore, ok := makeRawInput(pts.Fd()); ok {
		defer restore()
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin = pts
	outR, outW, _ := os.Pipe()
	os.Stdout = outW
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()

	go func() { io.WriteString(ptmx, keys) }()
	captured := make(chan string, 1)
	go func() { b, _ := io.ReadAll(outR); captured <- string(b) }()
	lr := &lineReader{in: bufio.NewReader(pts), raw: true}
	done := make(chan struct{})
	const marker = "REPLYHERE"
	go func() {
		lr.ReadLine(prompt)
		io.WriteString(outW, marker)
		outW.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLine did not return")
	}
	rows := vtRows(<-captured, width)
	markerRow := -1
	for i, r := range rows {
		if strings.Contains(r, marker) {
			markerRow = i
			break
		}
	}
	return rows, markerRow
}

// vtRows replays the editor's output into text rows. It models the pieces the
// editor emits: UTF-8 runes, CR, LF (which also carries the carriage return via
// ONLCR, as the tty applies), CUU/CUD, CHA (absolute column), and ED/EL erase.
func vtRows(s string, w int) []string {
	grid := [][]rune{{}}
	cr, cc := 0, 0
	ensure := func(r, c int) {
		for len(grid) <= r {
			grid = append(grid, []rune{})
		}
		for len(grid[r]) <= c {
			grid[r] = append(grid[r], ' ')
		}
	}
	i := 0
	for i < len(s) {
		c := s[i]
		if c == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			num, has := 0, false
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				num = num*10 + int(s[j]-'0')
				has = true
				j++
			}
			if j < len(s) {
				switch s[j] {
				case 'A':
					if !has {
						num = 1
					}
					if cr -= num; cr < 0 {
						cr = 0
					}
				case 'B':
					if !has {
						num = 1
					}
					cr += num
				case 'G':
					if !has {
						num = 1
					}
					cc = num - 1
				case 'J':
					ensure(cr, cc)
					grid[cr] = grid[cr][:cc]
					grid = grid[:cr+1]
				case 'K':
					ensure(cr, cc)
					grid[cr] = grid[cr][:cc]
				}
			}
			i = j + 1
			continue
		}
		switch {
		case c == '\r':
			cc = 0
		case c == '\n':
			cr++
			cc = 0 // ONLCR
		case c < 0x20:
		default:
			n := 1
			r := rune(c)
			switch {
			case c >= 0xf0:
				n = 4
			case c >= 0xe0:
				n = 3
			case c >= 0xc0:
				n = 2
			}
			if n > 1 && i+n <= len(s) {
				r = []rune(s[i : i+n])[0]
			}
			if cc >= w {
				cr++
				cc = 0
			}
			ensure(cr, cc)
			grid[cr][cc] = r
			cc++
			i += n
			continue
		}
		i++
	}
	out := make([]string, len(grid))
	for r := range grid {
		out[r] = strings.TrimRight(string(grid[r]), " ")
	}
	return out
}

func TestBoxFraming(t *testing.T) {
	rule := func(w int) string { return strings.Repeat("─", w) }

	cases := []struct {
		name    string
		width   int
		keys    string
		content []string // expected rows between the two rules
	}{
		{"single", 24, "hello world\r", []string{"> hello world"}},
		{"multiline", 24, "first line\nsecond line\r", []string{"> first line", "second line"}},
		{"wrapped", 16, "abcdefghijklmnopqrstuv\r", []string{"> abcdefghijklmn", "opqrstuv"}},
		{"fullwidth", 12, "abcdefghij\r", []string{"> abcdefghij"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rows, marker := box(t, c.width, "> ", c.keys)
			if marker < 0 {
				t.Fatalf("reply marker not found in %q", rows)
			}
			if rows[0] != rule(c.width) {
				t.Errorf("row0 = %q, want top rule", rows[0])
			}
			// The bottom rule is the row just above the reply.
			if got := rows[marker-1]; got != rule(c.width) {
				t.Errorf("row above reply = %q, want bottom rule", got)
			}
			// Content rows sit between the two rules, in order, with no rule
			// fragments bleeding into them.
			got := rows[1 : marker-1]
			if len(got) != len(c.content) {
				t.Fatalf("content rows = %q, want %q", got, c.content)
			}
			for i := range c.content {
				if got[i] != c.content[i] {
					t.Errorf("content row %d = %q, want %q", i, got[i], c.content[i])
				}
				if strings.Contains(got[i], "─") {
					t.Errorf("content row %d has a rule fragment: %q", i, got[i])
				}
			}
		})
	}
}
