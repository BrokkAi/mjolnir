// Drawing names and free text so that no character acts on the terminal or
// reorders the text around it.
//
// One rule covers every way Mjolnir draws text it did not write: a rune for
// which drawControl is true is never written raw. Two families of functions
// apply it, and differ only in what they do with such a rune and with the
// other runes a reader cannot see:
//
//   - SanitizeTerminalText and SanitizeTerminalLine (transcript.go) draw
//     prose: transcripts, titles, notices. They remove whole escape sequences,
//     because harness and tool output carries colour and title codes whose
//     bytes mean nothing to a reader, and drop every other draw control. They
//     keep the other invisible runes (the zero width joiner in an emoji, a
//     variation selector, a private-use icon, a character newer than Go's
//     Unicode tables), which prose needs and which act on nothing.
//   - VisiblePath, VisibleText and VisibleReport draw text whose exact
//     characters matter: a filename, an argument, an error. They escape every
//     rune VisibleRune rejects, draw controls included, so two names that
//     differ only in an invisible rune look different and the escape shows
//     what was there. VisibleReport keeps the line breaks, tabs and spaces a
//     report of several lines needs.

package core

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// drawControl reports whether r acts on the terminal or on the text around it
// when written raw: a C0 or C1 control (ESC starts every escape sequence, a
// carriage return goes back over the line) or a bidirectional control
// (U+202E RIGHT-TO-LEFT OVERRIDE shows "abc\u202etxt.exe" as "abcexe.txt").
// Line feed and tab are controls too; each caller decides where it keeps
// them.
func drawControl(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
}

// VisibleRune reports whether r draws something a reader can see: it is one
// strconv.IsPrint accepts and not one of the default-ignorable runes it also
// accepts, which draw nothing (U+034F COMBINING GRAPHEME JOINER, the
// variation selectors, the Hangul fillers and the Khmer inherent vowels).
// Every Default_Ignorable_Code_Point rune of another kind (format characters
// such as the zero width joiner) is one strconv.IsPrint rejects.
func VisibleRune(r rune) bool {
	return strconv.IsPrint(r) && !unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// printableRune reports the length of text's first rune and whether it is
// visible (VisibleRune); an invalid byte never is.
func printableRune(text string) (int, bool) {
	r, n := utf8.DecodeRuneInString(text)
	return n, VisibleRune(r) && !(r == utf8.RuneError && n == 1)
}

// writeEscaped writes one rune or invalid byte as a Go string literal escapes
// it: \x1b, \n, \u034f, \U000e0100 or \xff. strconv.Quote would write a
// default-ignorable rune raw, because strconv.IsPrint accepts it;
// strconv.QuoteToASCII escapes every non-ASCII rune and otherwise agrees.
func writeEscaped(out *strings.Builder, char string) {
	q := strconv.QuoteToASCII(char)
	out.WriteString(q[1 : len(q)-1])
}

// printable says whether every rune of text is visible.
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

// VisiblePath returns a name unchanged unless it contains invisible runes
// or invalid bytes, has invisible spaces at either edge, or starts with a double
// quote. In those cases it writes the name as a Go string literal, as
// strconv.Quote does but escaping every invisible rune, so controls are
// visible and inert and strconv.Unquote gives the name back. An unquoted name
// never starts with a double quote, so each displayed name decodes to exactly
// one original name.
func VisiblePath(name string) string {
	if !strings.HasPrefix(name, "\"") && !strings.HasPrefix(name, " ") && !strings.HasSuffix(name, " ") && printable(name) {
		return name
	}
	var out strings.Builder
	out.WriteByte('"')
	for len(name) > 0 {
		n, ok := printableRune(name)
		if ok && name[0] != '"' && name[0] != '\\' {
			out.WriteString(name[:n])
		} else {
			writeEscaped(&out, name[:n])
		}
		name = name[n:]
	}
	out.WriteByte('"')
	return out.String()
}

// VisibleText leaves visible prose unchanged and escapes invisible runes and
// invalid bytes in place. Older workers may send remedies with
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
			writeEscaped(&out, text[:n])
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
			writeEscaped(&out, text[:n])
		}
		text = text[n:]
	}
	return out.String()
}

// ShellQuoteVisible renders one argument for a command shown to the user.
// It returns ansiC=true when the argument needs ANSI-C quoting.
// It uses PosixQuote for visible values and $'...' with three-digit octal
// escapes for each byte of an invisible rune and each invalid byte otherwise.
// This syntax needs a shell such as bash, zsh or ksh (POSIX.1-2024,
// unsupported by older dash).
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
