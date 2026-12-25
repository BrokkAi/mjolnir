package core

import (
	"errors"
	"fmt"
	"testing"
)

// An error can carry a filename, Git output or a remote message. The report
// must show its control characters escaped, so none clears the screen,
// rings the bell, overwrites a line or reorders the text, while its own line
// breaks, the "Caused by:" layout, tabs and the no-break spaces translations
// use still print as they are.
func TestMainErrorReportEscapesControlCharactersAndKeepsLineBreaks(t *testing.T) {
	root := errors.New("remote said \x1b[2J\x1b[31mred\x07\r\nsecond\tline\rover\u0085 \u202eevil \xff\x7f\u2028end")
	middle := fmt.Errorf("fetch branch \u202ebad\x1b]0;title\x07\nwith a second line: %w", root)
	top := fmt.Errorf("read prompt file /tmp/a\x1b[2Jb\rc (65\u00a0536 bytes)\nsecond line: %w", middle)

	want := "Error: read prompt file /tmp/a\\x1b[2Jb\\rc (65\u00a0536 bytes)\n" +
		"second line\n" +
		"\n" +
		"Caused by:\n" +
		"    0: fetch branch \\u202ebad\\x1b]0;title\\a\n" +
		"       with a second line\n" +
		"    1: remote said \\x1b[2J\\x1b[31mred\\a\r\n" +
		"       second\tline\\rover\\u0085 \\u202eevil \\xff\\x7f\\u2028end\n"
	if got := MainErrorReport(top); got != want {
		t.Fatalf("MainErrorReport:\n got %q\nwant %q", got, want)
	}
}
