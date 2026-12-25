// Drawing names and free text so that every character is visible and none
// acts on the terminal.

package core

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// printableRune reports the length of text's first rune and whether it is
// printable; an invalid byte is never printable.
func printableRune(text string) (int, bool) {
	r, n := utf8.DecodeRuneInString(text)
	return n, strconv.IsPrint(r) && !(r == utf8.RuneError && n == 1)
}

// printable says whether every rune of text is printable.
func printable(text string) bool {
	for len(text) > 0 {
		n, ok := printableRune(text)
		if !ok {
			return false
		}
		text = text[n:]
	}
	return true
}

// VisiblePath returns a name unchanged unless it contains non-printable runes
// or invalid bytes, has invisible spaces at either edge, or starts with a double
// quote. In those cases it uses strconv.Quote so controls are visible and inert.
// An unquoted name never starts with a double quote, so each displayed name
// decodes to exactly one original name.
func VisiblePath(name string) string {
	if strings.HasPrefix(name, "\"") || strings.HasPrefix(name, " ") || strings.HasSuffix(name, " ") || !printable(name) {
		return strconv.Quote(name)
	}
	return name
}

// VisibleText leaves printable prose unchanged and escapes non-printable
// runes and invalid bytes in place. Older workers may send remedies with
// raw filenames embedded in the prose.
func VisibleText(text string) string {
	if printable(text) {
		return text
	}
	var out strings.Builder
	for len(text) > 0 {
		n, ok := printableRune(text)
		if ok {
			out.WriteString(text[:n])
		} else {
			q := strconv.Quote(text[:n])
			out.WriteString(q[1 : len(q)-1])
		}
		text = text[n:]
	}
	return out.String()
}

// VisibleReport is VisibleText for a report of several lines, such as an
// error or warning written to stderr: it keeps line breaks (a carriage return
// only right before a line feed, where it cannot overwrite anything), tabs
// and the Unicode spaces translations use, such as the no-break space
// (U+00A0) in the French "65 536 caractères".
func VisibleReport(text string) string {
	var out strings.Builder
	for len(text) > 0 {
		n, ok := printableRune(text)
		r, _ := utf8.DecodeRuneInString(text)
		switch {
		case ok, r == '\n', r == '\t', unicode.Is(unicode.Zs, r),
			r == '\r' && strings.HasPrefix(text[n:], "\n"):
			out.WriteString(text[:n])
		default:
			q := strconv.Quote(text[:n])
			out.WriteString(q[1 : len(q)-1])
		}
		text = text[n:]
	}
	return out.String()
}

// ShellQuoteVisible renders one argument for a command shown to the user.
// It returns ansiC=true when the argument needs ANSI-C quoting.
// It uses PosixQuote for printable values and $'...' with three-digit octal
// escapes for each non-printable or invalid byte otherwise. This syntax needs
// a shell such as bash, zsh or ksh (POSIX.1-2024, unsupported by older dash).
// Never use it for commands Mjolnir executes.
func ShellQuoteVisible(value string) (word string, ansiC bool) {
	if printable(value) {
		return PosixQuote(value), false
	}
	var out strings.Builder
	out.WriteString("$'")
	for len(value) > 0 {
		n, ok := printableRune(value)
		if !ok {
			for i := range n {
				fmt.Fprintf(&out, "\\%03o", value[i])
			}
		} else {
			if value[0] == '\\' || value[0] == '\'' {
				out.WriteByte('\\')
			}
			out.WriteString(value[:n])
		}
		value = value[n:]
	}
	out.WriteByte('\'')
	return out.String(), true
}
