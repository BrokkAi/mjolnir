// Port of mj-cli/tests/pty_screen/mod.rs: the text a terminal user sees,
// projected from the bytes a PTY carries.
//
// Shared by the Unix PTY tests and the Windows ConPTY smoke. ConPTY
// re-renders the console instead of passing the child's bytes through, so
// tests on both platforms match what is visible rather than particular
// escape sequences.

package main

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

const (
	ptyRows    = 24
	ptyColumns = 80
)

// ptyOutput keeps the terminal's current cells independently of the
// captured byte log. A differential renderer can retain an unchanged space
// and move the cursor over it, so the words visible together on screen need
// not be contiguous in the PTY stream.
type ptyOutput struct {
	raw                     []byte
	parser                  *ansi.Parser
	answeredBackgroundQuery bool
	answeredDeviceQuery     bool
	screen                  *ptyScreen
	timeline                *terminalTimeline
}

// terminalTimeline is when the fixture terminal was polled and what it did,
// so a failure shows whether the terminal answered late or the program read
// the answer late.
type terminalTimeline struct {
	started  time.Time
	lastPoll *time.Time
	// longestGap is the longest time between two polls, and when it ended.
	longestGap [2]time.Duration
	notes      []timelineNote
	// awaitingNextQuery is when the background query was answered, until the
	// next query shows that the program read the answer.
	awaitingNextQuery *time.Time
}

type timelineNote struct {
	at   time.Duration
	what string
}

func newTerminalTimeline() *terminalTimeline {
	return &terminalTimeline{started: time.Now()}
}

func (t *terminalTimeline) polled() {
	now := time.Now()
	if t.lastPoll != nil {
		if gap := now.Sub(*t.lastPoll); gap > t.longestGap[0] {
			t.longestGap = [2]time.Duration{gap, now.Sub(t.started)}
		}
	}
	t.lastPoll = &now
}

func (t *terminalTimeline) note(what string) {
	t.notes = append(t.notes, timelineNote{at: time.Since(t.started), what: what})
}

func (t *terminalTimeline) String() string {
	text := fmt.Sprintf("polled for %.3fs, longest gap between polls %.3fs ending at %.3fs",
		time.Since(t.started).Seconds(), t.longestGap[0].Seconds(), t.longestGap[1].Seconds())
	for _, note := range t.notes {
		text += fmt.Sprintf("; %s at %.3fs", note.what, note.at.Seconds())
	}
	return text
}

func newPtyOutput() *ptyOutput {
	output := &ptyOutput{parser: ansi.NewParser(), screen: newPtyScreen(), timeline: newTerminalTimeline()}
	output.parser.SetHandler(output.screen.handler())
	return output
}

func (o *ptyOutput) extend(bytes []byte) {
	o.raw = append(o.raw, bytes...)
	for _, b := range bytes {
		o.parser.Advance(b)
	}
}

// clear starts a new raw capture without forgetting unchanged screen cells.
func (o *ptyOutput) clear() { o.raw = o.raw[:0] }

func (o *ptyOutput) backgroundQueryNeedsAnswer(query []byte) bool {
	return !o.answeredBackgroundQuery && bytes.Contains(o.raw, query)
}

func (o *ptyOutput) deviceQueryNeedsAnswer(query []byte) bool {
	return !o.answeredDeviceQuery && bytes.Contains(o.raw, query)
}

func (o *ptyOutput) String() string { return string(o.raw) }

// ptyScreen is the cells of the terminal: Rust's PtyScreen.
type ptyScreen struct {
	cells       [][]string
	row, column int
	savedCursor [2]int
}

func newPtyScreen() *ptyScreen {
	screen := &ptyScreen{}
	screen.reset()
	return screen
}

// reset is `*self = Self::new()`.
func (s *ptyScreen) reset() {
	s.cells = make([][]string, ptyRows)
	for row := range s.cells {
		s.cells[row] = blankRow()
	}
	s.row, s.column, s.savedCursor = 0, 0, [2]int{}
}

func blankRow() []string {
	row := make([]string, ptyColumns)
	for column := range row {
		row[column] = " "
	}
	return row
}

func (s *ptyScreen) contents() string {
	rows := make([]string, len(s.cells))
	for index, row := range s.cells {
		rows[index] = strings.Join(row, "")
	}
	return strings.Join(rows, "\n")
}

func (s *ptyScreen) newline() {
	if s.row+1 == ptyRows {
		s.cells = append(s.cells[1:], blankRow())
	} else {
		s.row++
	}
}

// handler interprets the cursor and erasure operations emitted by the
// terminal renderer. The parser owns escape and UTF-8 parsing, including
// sequences split between reads; styles and input-mode changes do not affect
// the text projection.
func (s *ptyScreen) handler() ansi.Handler {
	return ansi.Handler{
		Print: s.print,
		Execute: func(b byte) {
			switch b {
			case '\r':
				s.column = 0
			case '\n', 0x0b, 0x0c:
				s.newline()
			case 0x08:
				s.column = max(s.column-1, 0)
			case '\t':
				s.column = min((s.column/8+1)*8, ptyColumns-1)
			}
		},
		HandleCsi: s.csi,
		HandleEsc: func(cmd ansi.Cmd) {
			switch cmd.Final() {
			case '7':
				s.savedCursor = [2]int{s.row, s.column}
			case '8':
				s.row, s.column = s.savedCursor[0], s.savedCursor[1]
			case 'c':
				s.reset()
			}
		},
	}
}

func (s *ptyScreen) print(character rune) {
	text := string(character)
	width := ansi.StringWidth(text)
	if width == 0 {
		if s.column > 0 {
			column := min(s.column, ptyColumns) - 1
			s.cells[s.row][column] += text
		}
		return
	}
	if s.column+width > ptyColumns {
		s.newline()
		s.column = 0
	}
	s.cells[s.row][s.column] = text
	for column := s.column + 1; column < s.column+width; column++ {
		s.cells[s.row][column] = ""
	}
	s.column += width
}

func (s *ptyScreen) csi(cmd ansi.Cmd, params ansi.Params) {
	// The first value of each parameter group, as vte yields it; a missing
	// value is 0.
	var values []int
	startsGroup := true
	for _, parameter := range params {
		if startsGroup {
			values = append(values, parameter.Param(0))
		}
		startsGroup = !parameter.HasMore()
	}
	value := func(index int) int {
		if index < len(values) {
			return values[index]
		}
		return 0
	}
	distance := max(value(0), 1)
	action := cmd.Final()
	if cmd.Prefix() != 0 || cmd.Intermediate() != 0 {
		if cmd.Prefix() == '?' && cmd.Intermediate() == 0 && (action == 'h' || action == 'l') {
			for _, candidate := range values {
				if candidate == 1049 {
					s.reset()
					break
				}
			}
		}
		return
	}
	switch action {
	case 'H', 'f':
		s.row = min(max(value(0), 1)-1, ptyRows-1)
		s.column = min(max(value(1), 1)-1, ptyColumns-1)
	case 'A':
		s.row = max(s.row-distance, 0)
	case 'B', 'e':
		s.row = min(s.row+distance, ptyRows-1)
	case 'C', 'a':
		s.column = min(s.column+distance, ptyColumns-1)
	case 'D':
		s.column = max(s.column-distance, 0)
	case 'E', 'F':
		if action == 'E' {
			s.row = min(s.row+distance, ptyRows-1)
		} else {
			s.row = max(s.row-distance, 0)
		}
		s.column = 0
	case 'G', '`':
		s.column = min(max(distance-1, 0), ptyColumns-1)
	case 'd':
		s.row = min(max(distance-1, 0), ptyRows-1)
	case 'J', 'K':
		cursor := s.row*ptyColumns + min(s.column, ptyColumns-1)
		for rowIndex, row := range s.cells {
			for column := range row {
				position := rowIndex*ptyColumns + column
				erase := false
				switch value(0) {
				case 0:
					erase = position >= cursor
				case 1:
					erase = position <= cursor
				case 2, 3:
					erase = true
				}
				if erase && (action == 'J' || rowIndex == s.row) {
					row[column] = " "
				}
			}
		}
	case 'X':
		start := min(s.column, ptyColumns-1)
		for column := start; column < min(start+distance, ptyColumns); column++ {
			s.cells[s.row][column] = " "
		}
	case 's':
		s.savedCursor = [2]int{s.row, s.column}
	case 'u':
		s.row, s.column = s.savedCursor[0], s.savedCursor[1]
	}
}
