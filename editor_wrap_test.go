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

// readLineScreen drives ReadLine over a pty of the given width, pressing Enter
// to submit, then prints marker where the model's reply would begin. It returns
// the number of blank rows between the last input row and marker: 0 means the
// reply starts flush under the prompt. A line that exactly fills the width must
// not leave a blank row (regression: the submit path used to print a newline on
// top of echo's own wrap newline).
func readLineScreen(t *testing.T, width int, prompt, keys, marker string) int {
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
	out := <-captured

	// Count blank rows between the last non-blank input row and the marker row
	// by replaying the newlines into a simple row list.
	rows := renderRows(out, width)
	markerRow, lastInputRow := -1, -1
	for i, r := range rows {
		if strings.Contains(r, marker) {
			markerRow = i
			break
		}
		if strings.TrimSpace(r) != "" {
			lastInputRow = i
		}
	}
	if markerRow < 0 || lastInputRow < 0 {
		t.Fatalf("could not locate rows in %q (rows=%v)", out, rows)
	}
	return markerRow - lastInputRow - 1
}

// renderRows replays print/CR/LF/CHA(absolute column)/ED/EL into a list of text
// rows. It is deliberately minimal: enough to place the input echo and marker.
func renderRows(s string, w int) []string {
	grid := [][]rune{make([]rune, 0)}
	cr, cc := 0, 0
	ensure := func(r, c int) {
		for len(grid) <= r {
			grid = append(grid, make([]rune, 0))
		}
		for len(grid[r]) <= c {
			grid[r] = append(grid[r], ' ')
		}
	}
	put := func(ch rune) {
		if cc >= w {
			cr++
			cc = 0
		}
		ensure(cr, cc)
		grid[cr][cc] = ch
		cc++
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
					cr -= num
					if cr < 0 {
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
		switch c {
		case '\r':
			cc = 0
		case '\n':
			cr++
			cc = 0
		case 0x1b:
		default:
			put(rune(c))
		}
		i++
	}
	out := make([]string, len(grid))
	for r := range grid {
		out[r] = strings.TrimRight(string(grid[r]), " ")
	}
	return out
}

// readLineAtWidth drives ReadLine over a pty of the given width and returns the
// submitted string, so tests can exercise behavior that depends on soft-wrap.
func readLineAtWidth(t *testing.T, width int, prompt, keys string) string {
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
	_, outW, _ := os.Pipe()
	os.Stdout = outW
	defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()

	go func() { io.WriteString(ptmx, keys) }()
	lr := &lineReader{in: bufio.NewReader(pts), raw: true}
	got := make(chan string, 1)
	go func() {
		s, _ := lr.ReadLine(prompt)
		outW.Close()
		got <- s
	}()
	select {
	case s := <-got:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLine did not return")
		return ""
	}
}

func TestReadLineVerticalNavSoftWrap(t *testing.T) {
	// width 12, prompt "> " (2 cols): "abcdefghijklmn" wraps after "abcdefghij"
	// (row0) with "klmn" on row1. From the end (row1, screen col 4), Up moves to
	// the same *screen* column on row0; because row0 carries the 2-col prompt,
	// screen col 4 there sits before index 2. Insert 'Z' -> "abZcdefghijklmn".
	// That it crossed a soft wrap (not a logical newline) is the point.
	if got := readLineAtWidth(t, 12, "> ", "abcdefghijklmn\x1b[AZ\r"); got != "abZcdefghijklmn" {
		t.Errorf("soft-wrap up+insert = %q want abZcdefghijklmn", got)
	}
}

func TestReadLineSubmitNoBlankLine(t *testing.T) {
	// prompt "> " (2 cols) + 10 chars = width 12 exactly: the fill forces echo's
	// wrap newline. The reply must still start flush under the prompt.
	if gap := readLineScreen(t, 12, "> ", "abcdefghij\r", "REPLY"); gap != 0 {
		t.Errorf("full-width line: %d blank rows before reply, want 0", gap)
	}
	// A short line (no wrap) must likewise have no gap.
	if gap := readLineScreen(t, 12, "> ", "abc\r", "REPLY"); gap != 0 {
		t.Errorf("short line: %d blank rows before reply, want 0", gap)
	}
	// A multi-line prompt whose last line fills the width: still no gap.
	if gap := readLineScreen(t, 12, "> ", "hi\nabcdefghijkl\r", "REPLY"); gap != 0 {
		t.Errorf("multiline full-width: %d blank rows before reply, want 0", gap)
	}
}
