// Go-only: TOML 1.0, the version every Mjolnir crate reads. The Rust
// workspace parses TOML with toml 0.8 and toml_edit 0.20, which implement
// TOML 1.0; BurntSushi/toml v1.6.0 implements TOML 1.1 and so accepts
// documents Rust refuses. DecodeTOML is the one decoder the Go build uses.

package core

import (
	"errors"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// DecodeTOML is BurntSushi's toml.Decode restricted to TOML 1.0: a document
// using syntax TOML 1.1 added is refused with toml_edit's message and
// position, before anything is decoded into v. Those additions are a
// local time or date-time without seconds, the `\e` and `\xHH` escapes, and
// an inline table with a newline, a comment or a trailing comma.
//
// toml parses in document order and reports the first error it meets, so a
// syntax error ahead of the TOML 1.1 construct is reported instead of it.
func DecodeTOML(text string, v any) (toml.MetaData, error) {
	if violation := tomlSpec10Violation(text); violation != nil {
		var document map[string]any
		_, err := toml.Decode(text, &document)
		var earlier toml.ParseError
		if errors.As(err, &earlier) && earlier.Position.Start < violation.Position.Start {
			return toml.MetaData{}, err
		}
		return toml.MetaData{}, *violation
	}
	return toml.Decode(text, v)
}

const (
	tomlInvalidEscape      = "invalid escape sequence\nexpected `b`, `f`, `n`, `r`, `t`, `u`, `U`, `\\`, `\"`"
	tomlInvalidInlineTable = "invalid inline table\nexpected `}`"
	tomlInvalidTime        = "invalid time"
	tomlInvalidDateTime    = "invalid date-time"
)

// tomlSpecScanner walks a document far enough to find TOML 1.1 syntax. It
// stops (reporting nothing) at anything it does not expect, which leaves a
// malformed document to the decoder's own error.
type tomlSpecScanner struct {
	text string
	at   int
	// violation is the first TOML 1.1 construct found, if any.
	violation *toml.ParseError
}

// tomlSpec10Violation is the first TOML 1.1-only construct in text, as a
// toml.ParseError with toml_edit's message and position, or nil.
func tomlSpec10Violation(text string) *toml.ParseError {
	scanner := &tomlSpecScanner{text: text}
	scanner.document()
	return scanner.violation
}

// refuse records a violation at offset and stops the scan.
func (s *tomlSpecScanner) refuse(offset int, message string) bool {
	line, lineStart := 1, 0
	for index := 0; index < offset && index < len(s.text); index++ {
		if s.text[index] == '\n' {
			line++
			lineStart = index + 1
		}
	}
	// toml_edit counts the column in characters.
	column := utf8.RuneCountInString(s.text[lineStart:min(offset, len(s.text))]) + 1
	s.violation = &toml.ParseError{
		Message:  message,
		Position: toml.Position{Line: line, Col: column, Start: offset, Len: 1},
		Line:     line,
	}
	return false
}

func (s *tomlSpecScanner) peek(offset int) byte {
	if s.at+offset < len(s.text) {
		return s.text[s.at+offset]
	}
	return 0
}

func (s *tomlSpecScanner) skipSpaces() {
	for s.at < len(s.text) && (s.text[s.at] == ' ' || s.text[s.at] == '\t') {
		s.at++
	}
}

// skipComment skips a comment up to, not including, its newline.
func (s *tomlSpecScanner) skipComment() {
	for s.at < len(s.text) && s.text[s.at] != '\n' {
		s.at++
	}
}

// skipBlank skips whitespace, newlines and comments, as allowed between
// array elements and between top-level expressions.
func (s *tomlSpecScanner) skipBlank() {
	for s.at < len(s.text) {
		switch s.text[s.at] {
		case ' ', '\t', '\r', '\n':
			s.at++
		case '#':
			s.skipComment()
		default:
			return
		}
	}
}

func tomlBareKeyByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func tomlKeyStart(c byte) bool {
	return tomlBareKeyByte(c) || c == '"' || c == '\''
}

func (s *tomlSpecScanner) document() {
	for {
		s.skipBlank()
		if s.at >= len(s.text) {
			return
		}
		if s.text[s.at] == '[' {
			s.at++
			array := s.peek(0) == '['
			if array {
				s.at++
			}
			if !s.key() || s.peek(0) != ']' {
				return
			}
			s.at++
			if array {
				if s.peek(0) != ']' {
					return
				}
				s.at++
			}
		} else {
			if !s.key() || s.peek(0) != '=' {
				return
			}
			s.at++
			s.skipSpaces()
			if !s.value() {
				return
			}
		}
		s.skipSpaces()
		switch s.peek(0) {
		case '#':
			s.skipComment()
		case '\r', '\n', 0:
		default:
			return
		}
	}
}

// key scans a dotted key and the spaces around it.
func (s *tomlSpecScanner) key() bool {
	for {
		s.skipSpaces()
		switch c := s.peek(0); {
		case c == '"':
			if !s.basicString() {
				return false
			}
		case c == '\'':
			if !s.literalString() {
				return false
			}
		case tomlBareKeyByte(c):
			for s.at < len(s.text) && tomlBareKeyByte(s.text[s.at]) {
				s.at++
			}
		default:
			return false
		}
		s.skipSpaces()
		if s.peek(0) != '.' {
			return true
		}
		s.at++
	}
}

func (s *tomlSpecScanner) value() bool {
	switch c := s.peek(0); c {
	case '"':
		return s.basicString()
	case '\'':
		return s.literalString()
	case '[':
		return s.array()
	case '{':
		return s.inlineTable()
	case 0:
		return false
	default:
		return s.bareValue()
	}
}

// basicString scans a basic or multi-line basic string, refusing the
// escapes TOML 1.1 added.
func (s *tomlSpecScanner) basicString() bool {
	multiline := s.peek(1) == '"' && s.peek(2) == '"'
	if multiline {
		s.at += 3
	} else {
		s.at++
	}
	for s.at < len(s.text) {
		switch c := s.text[s.at]; c {
		case '\\':
			escape := s.peek(1)
			switch escape {
			case 'b', 't', 'n', 'f', 'r', '"', '\\', 'u', 'U':
				s.at += 2
			case 'e', 'x':
				// toml_edit points just past the escape's letter.
				return s.refuse(s.at+2, tomlInvalidEscape)
			case ' ', '\t', '\r', '\n':
				if !multiline {
					return false
				}
				s.at++
			default:
				return false
			}
		case '"':
			if !multiline {
				s.at++
				return true
			}
			if s.peek(1) == '"' && s.peek(2) == '"' {
				s.at += 3
				// Up to two more quotes belong to the content.
				for range 2 {
					if s.peek(0) == '"' {
						s.at++
					}
				}
				return true
			}
			s.at++
		case '\n':
			if !multiline {
				return false
			}
			s.at++
		default:
			s.at++
		}
	}
	return false
}

func (s *tomlSpecScanner) literalString() bool {
	if s.peek(1) == '\'' && s.peek(2) == '\'' {
		s.at += 3
		for s.at < len(s.text) {
			if s.text[s.at] == '\'' && s.peek(1) == '\'' && s.peek(2) == '\'' {
				s.at += 3
				for range 2 {
					if s.peek(0) == '\'' {
						s.at++
					}
				}
				return true
			}
			s.at++
		}
		return false
	}
	s.at++
	for s.at < len(s.text) {
		switch s.text[s.at] {
		case '\'':
			s.at++
			return true
		case '\n':
			return false
		}
		s.at++
	}
	return false
}

func (s *tomlSpecScanner) array() bool {
	s.at++
	for {
		s.skipBlank()
		if s.peek(0) == ']' {
			s.at++
			return true
		}
		if !s.value() {
			return false
		}
		s.skipBlank()
		switch s.peek(0) {
		case ',':
			s.at++
		case ']':
			s.at++
			return true
		default:
			return false
		}
	}
}

// inlineTable scans an inline table, which TOML 1.0 keeps on one line with
// no comment and no trailing comma. toml_edit reports what stands where a
// key or the closing brace must, and a comma no key follows at the comma.
func (s *tomlSpecScanner) inlineTable() bool {
	s.at++
	s.skipSpaces()
	if s.peek(0) == '}' {
		s.at++
		return true
	}
	for {
		if !tomlKeyStart(s.peek(0)) {
			if s.at >= len(s.text) {
				return false
			}
			return s.refuse(s.at, tomlInvalidInlineTable)
		}
		if !s.key() || s.peek(0) != '=' {
			return false
		}
		s.at++
		s.skipSpaces()
		if !s.value() {
			return false
		}
		s.skipSpaces()
		switch s.peek(0) {
		case ',':
			comma := s.at
			s.at++
			s.skipSpaces()
			if !tomlKeyStart(s.peek(0)) {
				if s.at >= len(s.text) {
					return false
				}
				return s.refuse(comma, tomlInvalidInlineTable)
			}
		case '}':
			s.at++
			return true
		case 0:
			return false
		default:
			return s.refuse(s.at, tomlInvalidInlineTable)
		}
	}
}

func tomlDigits(text string) bool {
	for index := 0; index < len(text); index++ {
		if text[index] < '0' || text[index] > '9' {
			return false
		}
	}
	return text != ""
}

func tomlBareValueByte(c byte) bool {
	return tomlBareKeyByte(c) || c == '+' || c == '.' || c == ':'
}

// bareValue scans a number, boolean, date or time, refusing a time without
// seconds.
func (s *tomlSpecScanner) bareValue() bool {
	start := s.at
	for s.at < len(s.text) && tomlBareValueByte(s.text[s.at]) {
		s.at++
	}
	token := s.text[start:s.at]
	date := len(token) == 10 && tomlDigits(token[:4]) && token[4] == '-' &&
		tomlDigits(token[5:7]) && token[7] == '-' && tomlDigits(token[8:10])
	// A date and time may be separated by a space.
	if date && s.peek(0) == ' ' && tomlDigits(s.text[min(s.at+1, len(s.text)):min(s.at+3, len(s.text))]) &&
		s.peek(3) == ':' {
		s.at++
		for s.at < len(s.text) && tomlBareValueByte(s.text[s.at]) {
			s.at++
		}
		token = s.text[start:s.at]
	}
	if s.at == start {
		return false
	}
	colon := -1
	for index := 0; index < len(token); index++ {
		if token[index] == ':' {
			colon = index
			break
		}
	}
	if colon < 0 {
		return true
	}
	if colon < 2 || colon+3 > len(token) || !tomlDigits(token[colon-2:colon]) || !tomlDigits(token[colon+1:colon+3]) {
		return false
	}
	if colon+3 == len(token) || token[colon+3] != ':' {
		message := tomlInvalidTime
		if len(token) >= 10 && tomlDigits(token[:4]) && token[4] == '-' {
			message = tomlInvalidDateTime
		}
		return s.refuse(start+colon+3, message)
	}
	return true
}
