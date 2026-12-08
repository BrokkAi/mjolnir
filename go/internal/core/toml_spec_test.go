package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// No Rust counterpart: Rust's toml 0.8 (toml_edit 0.20) reads TOML 1.0 and
// refuses the syntax TOML 1.1 added, which BurntSushi/toml v1.6.0 accepts.
// Each refusal's message and position is what toml 0.8.2's
// `toml::from_str::<toml::Table>` reported for the same input (span start,
// and the line and character column of its Display).
func TestTOML11SyntaxIsRefusedWhereToml08RefusesIt(t *testing.T) {
	const (
		escape = "invalid escape sequence\nexpected `b`, `f`, `n`, `r`, `t`, `u`, `U`, `\\`, `\"`"
		inline = "invalid inline table\nexpected `}`"
	)
	refused := []struct {
		text               string
		line, column, from int
		message            string
	}{
		{"a = 07:32\n", 1, 10, 9, "invalid time"},
		{"a = 1979-05-27T07:32Z\n", 1, 21, 20, "invalid date-time"},
		{"a = 1979-05-27 07:32\n", 1, 21, 20, "invalid date-time"},
		{"a = 1979-05-27T07:32\n", 1, 21, 20, "invalid date-time"},
		{"a = 1979-05-27T07:32+05:00\n", 1, 21, 20, "invalid date-time"},
		{"a = 1979-05-27t07:32z\n", 1, 21, 20, "invalid date-time"},
		{"a = {b.c = 1, d = 07:32}\n", 1, 24, 23, "invalid time"},
		{"a = {b = 1,}\n", 1, 11, 10, inline},
		{"a = {b = 1,  }\n", 1, 11, 10, inline},
		{"a = {b = 1,\n c = 2}\n", 1, 11, 10, inline},
		{"a = {b = 1 # c\n}\n", 1, 12, 11, inline},
		{"a = {\nb = 1}\n", 1, 6, 5, inline},
		{"a = {b = 1\n}\n", 1, 11, 10, inline},
		{"a = { # c\n b=1}\n", 1, 7, 6, inline},
		{"a = {b = {c = 1,}}\n", 1, 16, 15, inline},
		{"a = [{b = 1}, {c = [1,2,],}]\n", 1, 26, 25, inline},
		{`a = "\e"` + "\n", 1, 8, 7, escape},
		{`a = "\xff"` + "\n", 1, 8, 7, escape},
		{`a = """x\e"""` + "\n", 1, 11, 10, escape},
		{"a = \"\"\"\\\n  \\e\"\"\"\n", 2, 5, 13, escape},
		{`"\e" = 1` + "\n", 1, 4, 3, escape},
		{`[a."\x41"]` + "\n", 1, 7, 6, escape},
	}
	for _, refusal := range refused {
		var document map[string]any
		_, err := DecodeTOML(refusal.text, &document)
		var parseError toml.ParseError
		if !errors.As(err, &parseError) {
			t.Fatalf("%q was accepted or failed otherwise: %v", refusal.text, err)
		}
		if parseError.Message != refusal.message || parseError.Position.Line != refusal.line ||
			parseError.Position.Col != refusal.column || parseError.Position.Start != refusal.from {
			t.Fatalf("%q: %q at line %d, column %d, offset %d", refusal.text, parseError.Message,
				parseError.Position.Line, parseError.Position.Col, parseError.Position.Start)
		}
		if document != nil {
			t.Fatalf("%q decoded %v before the refusal", refusal.text, document)
		}
		// The toml_edit grammar port reports the same message at the same
		// byte, in the text toml prints.
		text, offset, refusedByGrammar := rustTOMLParse(refusal.text)
		if !refusedByGrammar || offset != refusal.from || !strings.HasSuffix(text, refusal.message+"\n") {
			t.Fatalf("%q: the grammar port says %q at offset %d (refused %v)", refusal.text, text, offset, refusedByGrammar)
		}
	}
	// toml 0.8.2's Display: the position, the source line, a caret under the
	// column, and the message.
	_, err := TOMLTableFromStr("a = 07:32\n")
	if err == nil || err.Error() != "TOML parse error at line 1, column 10\n  |\n1 | a = 07:32\n  |          ^\ninvalid time\n" {
		t.Fatalf("%v", err)
	}
	if offset, ok := TOMLErrorOffset(err); !ok || offset != 9 {
		t.Fatalf("offset %d %v", offset, ok)
	}

	// TOML 1.0 documents toml 0.8.2 reads are still read.
	accepted := []string{
		`a = 'x\e'` + "\n",
		`a = "x\\e"` + "\n",
		"a = [07:32:00, 1979-05-27T07:32:00Z]\nb = 07:32:00.5\n",
		"a = 07:32:00\nb = 1979-05-27\nc = 1979-05-27T07:32:00-07:00\nd = 1979-05-27 07:32:00.999\n",
		"a = {}\nb = { }\nc = {\t}\n",
		"a = { b = 1 , c = 2 }\n",
		"a = {b = [1,\n2], c = 3}\n",
		"a = {b = 1}\t# ok\nc=2\n",
		"a = [\n  1, # one\n  2,\n]\n",
		"a = \"\"\"\nx \"\" y\"\"\"\"\"\nb = '''\nz'''\n",
		"[x.\"y z\".'w']\nk = \"\\u00e9\\t\"\n[[t]]\nv = -1_000\nf = +inf\ng = 6.02e23\n",
	}
	for _, text := range accepted {
		var document map[string]any
		if _, err := DecodeTOML(text, &document); err != nil {
			t.Fatalf("%q: %v", text, err)
		}
	}
}

// No Rust counterpart: toml 0.8.2 parses in document order, so an error
// ahead of a TOML 1.1 construct is the one reported. The first two lines are
// what toml 0.8.2 reported for those inputs ("invalid integer" on line 1, a
// duplicate key on line 2); the messages are BurntSushi's own.
func TestAnEarlierTOMLErrorIsReportedAheadOfTOML11Syntax(t *testing.T) {
	cases := []struct {
		text string
		line int
	}{
		{"a = 1__2\nb = 07:32\n", 1},
		{"a = 1\na = 2\nb = 07:32\n", 2},
		// The TOML 1.1 construct is the first error.
		{"a = 07:32\nb = 1__2\n", 1},
	}
	for _, c := range cases {
		var document map[string]any
		_, err := DecodeTOML(c.text, &document)
		var parseError toml.ParseError
		if !errors.As(err, &parseError) {
			t.Fatalf("%q was accepted or failed otherwise: %v", c.text, err)
		}
		if parseError.Position.Line != c.line {
			t.Fatalf("%q: %q at line %d, want line %d", c.text, parseError.Message, parseError.Position.Line, c.line)
		}
		if document != nil {
			t.Fatalf("%q decoded %v", c.text, document)
		}
		// The grammar port is what prints toml's text, and it reads in
		// document order too.
		text, _, refusedByGrammar := rustTOMLParse(c.text)
		if !refusedByGrammar || !strings.HasPrefix(text, fmt.Sprintf("TOML parse error at line %d,", c.line)) {
			t.Fatalf("%q: the grammar port says %q (refused %v), want line %d", c.text, text, refusedByGrammar, c.line)
		}
	}
}
