// Go-only: the message serde_json gives for text that is not one JSON value.
// jsonvalue.Parse (acp-go) refuses such text with one error, ErrInvalid,
// where Rust's serde_json::from_slice::<Value> names what it found and
// where ("expected value at line 1 column 1"). Callers whose Rust twin
// shows that text to a person or compares it use SerdeJSONValueError.

package core

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"
)

// serdeJSONRecursionLimit is serde_json's depth for a value read by
// from_slice: remaining_depth starts here and the read fails when nesting
// takes it to zero.
const serdeJSONRecursionLimit = 128

// SerdeJSONValueError is the error serde_json::from_slice::<Value>(data)
// returns, with its message, line and column, or nil when serde_json reads
// data as one JSON value. It follows serde_json 1.0 with the float_roundtrip
// feature, the slice reader's positions, and the Value visitor: errors that
// only a typed target raises do not exist here. The invalid-UTF-8 column
// follows serde_json 1.0.154, which points at the first invalid byte; earlier
// releases point at the closing quote.
func SerdeJSONValueError(data []byte) error {
	scan := serdeJSONScan{data: data, remaining: serdeJSONRecursionLimit}
	if err := scan.value(); err != nil {
		return err
	}
	// Deserializer::end.
	if _, ok := scan.whitespace(); ok {
		return scan.peekError("trailing characters")
	}
	return nil
}

// serdeJSONError is a serde_json syntax error: its Display text is
// "<message> at line <line> column <column>".
type serdeJSONError struct {
	message      string
	line, column int
}

func (e *serdeJSONError) Error() string {
	return fmt.Sprintf("%s at line %d column %d", e.message, e.line, e.column)
}

// serdeJSONScan is serde_json's Deserializer over a SliceRead, reduced to
// finding the first error. index is SliceRead::index.
type serdeJSONScan struct {
	data      []byte
	index     int
	remaining int
}

// positionOf is SliceRead::position_of_index.
func (s *serdeJSONScan) positionOf(i int) (line, column int) {
	start := bytes.LastIndexByte(s.data[:i], '\n') + 1
	return 1 + bytes.Count(s.data[:start], []byte{'\n'}), i - start
}

// positionError is Deserializer::error and read.rs's error: the position of
// the next byte to read.
func (s *serdeJSONScan) positionError(message string) error {
	line, column := s.positionOf(s.index)
	return &serdeJSONError{message, line, column}
}

// peekError is Deserializer::peek_error: the position of the byte peek
// returned.
func (s *serdeJSONScan) peekError(message string) error {
	line, column := s.positionOf(min(len(s.data), s.index+1))
	return &serdeJSONError{message, line, column}
}

// whitespace is parse_whitespace: the first byte that is not whitespace,
// not consumed.
func (s *serdeJSONScan) whitespace() (byte, bool) {
	for s.index < len(s.data) {
		switch b := s.data[s.index]; b {
		case ' ', '\n', '\t', '\r':
			s.index++
		default:
			return b, true
		}
	}
	return 0, false
}

// peekOrNull is peek_or_null: 0 at the end of the input.
func (s *serdeJSONScan) peekOrNull() byte {
	if s.index < len(s.data) {
		return s.data[s.index]
	}
	return 0
}

func serdeJSONIsDigit(b byte) bool { return '0' <= b && b <= '9' }

// value is Value's deserialize_any.
func (s *serdeJSONScan) value() error {
	b, ok := s.whitespace()
	if !ok {
		return s.peekError("EOF while parsing a value")
	}
	switch {
	case b == 'n':
		s.index++
		return s.ident("ull")
	case b == 't':
		s.index++
		return s.ident("rue")
	case b == 'f':
		s.index++
		return s.ident("alse")
	case b == '-':
		start := s.index
		s.index++
		return s.number(start)
	case serdeJSONIsDigit(b):
		return s.number(s.index)
	case b == '"':
		s.index++
		_, err := s.str()
		return err
	case b == '[':
		return s.nested(s.sequence)
	case b == '{':
		return s.nested(s.object)
	}
	return s.peekError("expected value")
}

// nested is check_recursion! around a sequence or a map.
func (s *serdeJSONScan) nested(body func() error) error {
	s.remaining--
	if s.remaining == 0 {
		return s.peekError("recursion limit exceeded")
	}
	s.index++
	if err := body(); err != nil {
		return err
	}
	s.remaining++
	return nil
}

// sequence is Value's visit_seq with SeqAccess::next_element_seed, then
// end_seq consuming the closing bracket.
func (s *serdeJSONScan) sequence() error {
	first := true
	for {
		b, ok := s.whitespace()
		if !ok {
			return s.peekError("EOF while parsing a list")
		}
		if b == ']' {
			s.index++
			return nil
		}
		if first {
			first = false
		} else if b == ',' {
			s.index++
			next, ok := s.whitespace()
			if !ok {
				return s.peekError("EOF while parsing a value")
			}
			if next == ']' {
				return s.peekError("trailing comma")
			}
		} else {
			return s.peekError("expected `,` or `]`")
		}
		if err := s.value(); err != nil {
			return err
		}
	}
}

// object is Value's visit_map with MapAccess::next_key_seed and
// next_value_seed, then end_map consuming the closing brace.
func (s *serdeJSONScan) object() error {
	first := true
	for {
		b, ok := s.whitespace()
		if !ok {
			return s.peekError("EOF while parsing an object")
		}
		if b == '}' {
			s.index++
			return nil
		}
		if first {
			first = false
			if b != '"' {
				return s.peekError("key must be a string")
			}
		} else if b == ',' {
			s.index++
			next, ok := s.whitespace()
			switch {
			case !ok:
				return s.peekError("EOF while parsing a value")
			case next == '}':
				return s.peekError("trailing comma")
			case next != '"':
				return s.peekError("key must be a string")
			}
		} else {
			return s.peekError("expected `,` or `}`")
		}
		// MapKey::deserialize_any eats the quote and reads the string.
		s.index++
		if _, err := s.str(); err != nil {
			return err
		}
		// parse_object_colon.
		colon, ok := s.whitespace()
		if !ok {
			return s.peekError("EOF while parsing an object")
		}
		if colon != ':' {
			return s.peekError("expected `:`")
		}
		s.index++
		if err := s.value(); err != nil {
			return err
		}
	}
}

// ident is parse_ident, after the first letter of null, true or false.
func (s *serdeJSONScan) ident(rest string) error {
	for i := 0; i < len(rest); i++ {
		if s.index >= len(s.data) {
			return s.positionError("EOF while parsing a value")
		}
		next := s.data[s.index]
		s.index++
		if next != rest[i] {
			return s.positionError("expected ident")
		}
	}
	return nil
}

// number is parse_any_number: the sign, if any, is consumed, and start is
// where the number began. It follows the float_roundtrip path, whose errors
// are the same as the plain one's.
func (s *serdeJSONScan) number(start int) error {
	// parse_integer.
	if s.index >= len(s.data) {
		return s.positionError("EOF while parsing a value")
	}
	first := s.data[s.index]
	s.index++
	switch {
	case first == '0':
		if serdeJSONIsDigit(s.peekOrNull()) {
			return s.peekError("invalid number")
		}
	case '1' <= first && first <= '9':
		for serdeJSONIsDigit(s.peekOrNull()) {
			s.index++
		}
	default:
		return s.positionError("invalid number")
	}
	// parse_number, then parse_decimal.
	if s.peekOrNull() == '.' {
		s.index++
		digits := 0
		for serdeJSONIsDigit(s.peekOrNull()) {
			s.index++
			digits++
		}
		if digits == 0 {
			if s.index < len(s.data) {
				return s.peekError("invalid number")
			}
			return s.peekError("EOF while parsing a value")
		}
	}
	// parse_exponent.
	if c := s.peekOrNull(); c == 'e' || c == 'E' {
		s.index++
		positive := true
		switch s.peekOrNull() {
		case '+':
			s.index++
		case '-':
			s.index++
			positive = false
		}
		if s.index >= len(s.data) {
			return s.positionError("EOF while parsing a value")
		}
		next := s.data[s.index]
		s.index++
		if !serdeJSONIsDigit(next) {
			return s.positionError("invalid number")
		}
		exponent := int64(next - '0')
		for serdeJSONIsDigit(s.peekOrNull()) {
			digit := int64(s.data[s.index] - '0')
			s.index++
			if exponent*10+digit > math.MaxInt32 {
				// parse_exponent_overflow: the digit that overflowed is
				// consumed; a nonzero significand with a positive exponent
				// fails here, anything else reads the rest of the digits.
				if !serdeJSONZeroSignificand(s.data[start:s.index]) && positive {
					return s.positionError("number out of range")
				}
				for serdeJSONIsDigit(s.peekOrNull()) {
					s.index++
				}
				return nil
			}
			exponent = exponent*10 + digit
		}
	}
	// f64_from_parts: a magnitude beyond f64 is out of range.
	if f, err := strconv.ParseFloat(string(s.data[start:s.index]), 64); err != nil && math.IsInf(f, 0) {
		return s.positionError("number out of range")
	}
	return nil
}

// serdeJSONZeroSignificand reports whether the mantissa digits of a number
// are all zero.
func serdeJSONZeroSignificand(number []byte) bool {
	for _, b := range number {
		if b == 'e' || b == 'E' {
			break
		}
		if '1' <= b && b <= '9' {
			return false
		}
	}
	return true
}

// str is SliceRead::parse_str_bytes with validation, after the opening
// quote.
func (s *serdeJSONScan) str() ([]byte, error) {
	start := s.index
	var scratch []byte
	for {
		// skip_to_escape.
		for s.index < len(s.data) && !(s.data[s.index] == '"' || s.data[s.index] == '\\' || s.data[s.index] < 0x20) {
			s.index++
		}
		if s.index == len(s.data) {
			return nil, s.positionError("EOF while parsing a string")
		}
		switch s.data[s.index] {
		case '"':
			var slice []byte
			if scratch == nil {
				slice = s.data[start:s.index]
			} else {
				slice = append(scratch, s.data[start:s.index]...)
			}
			s.index++
			return slice, s.validUTF8(slice)
		case '\\':
			scratch = append(scratch, s.data[start:s.index]...)
			s.index++
			var err error
			if scratch, err = s.escape(scratch); err != nil {
				return nil, err
			}
			start = s.index
		default:
			s.index++
			return nil, s.positionError("control character (\\u0000-\\u001F) found while parsing a string")
		}
	}
}

// validUTF8 is as_str: the error points at the first invalid byte, counted
// back from the closing quote.
func (s *serdeJSONScan) validUTF8(slice []byte) error {
	for i := 0; i < len(slice); {
		r, size := utf8.DecodeRune(slice[i:])
		if r == utf8.RuneError && size == 1 {
			line, column := s.positionOf(s.index)
			return &serdeJSONError{"invalid unicode code point", line, max(0, column-(len(slice)-i))}
		}
		i += size
	}
	return nil
}

// nextOrEOF is next_or_eof.
func (s *serdeJSONScan) nextOrEOF() (byte, error) {
	if s.index >= len(s.data) {
		return 0, s.positionError("EOF while parsing a string")
	}
	b := s.data[s.index]
	s.index++
	return b, nil
}

// peekOrEOF is peek_or_eof.
func (s *serdeJSONScan) peekOrEOF() (byte, error) {
	if s.index >= len(s.data) {
		return 0, s.positionError("EOF while parsing a string")
	}
	return s.data[s.index], nil
}

// escape is parse_escape, after the backslash, appending to scratch.
func (s *serdeJSONScan) escape(scratch []byte) ([]byte, error) {
	ch, err := s.nextOrEOF()
	if err != nil {
		return nil, err
	}
	switch ch {
	case '"', '\\', '/':
		return append(scratch, ch), nil
	case 'b':
		return append(scratch, '\b'), nil
	case 'f':
		return append(scratch, '\f'), nil
	case 'n':
		return append(scratch, '\n'), nil
	case 'r':
		return append(scratch, '\r'), nil
	case 't':
		return append(scratch, '\t'), nil
	case 'u':
		return s.unicodeEscape(scratch)
	}
	return nil, s.positionError("invalid escape")
}

// hexEscape is decode_hex_escape.
func (s *serdeJSONScan) hexEscape() (uint32, error) {
	if len(s.data)-s.index < 4 {
		s.index = len(s.data)
		return 0, s.positionError("EOF while parsing a string")
	}
	digits := s.data[s.index : s.index+4]
	s.index += 4
	var n uint32
	for _, d := range digits {
		var v uint32
		switch {
		case '0' <= d && d <= '9':
			v = uint32(d - '0')
		case 'a' <= d && d <= 'f':
			v = uint32(d-'a') + 10
		case 'A' <= d && d <= 'F':
			v = uint32(d-'A') + 10
		default:
			return 0, s.positionError("invalid escape")
		}
		n = n<<4 | v
	}
	return n, nil
}

// unicodeEscape is parse_unicode_escape with validation, after "\u".
func (s *serdeJSONScan) unicodeEscape(scratch []byte) ([]byte, error) {
	n, err := s.hexEscape()
	if err != nil {
		return nil, err
	}
	if n >= 0xDC00 && n <= 0xDFFF {
		return nil, s.positionError("lone leading surrogate in hex escape")
	}
	if n < 0xD800 || n > 0xDBFF {
		return utf8.AppendRune(scratch, rune(n)), nil
	}
	// A leading surrogate needs a trailing one in a second escape.
	for _, want := range []byte{'\\', 'u'} {
		b, err := s.peekOrEOF()
		if err != nil {
			return nil, err
		}
		s.index++
		if b != want {
			return nil, s.positionError("unexpected end of hex escape")
		}
	}
	n2, err := s.hexEscape()
	if err != nil {
		return nil, err
	}
	if n2 < 0xDC00 || n2 > 0xDFFF {
		return nil, s.positionError("lone leading surrogate in hex escape")
	}
	return utf8.AppendRune(scratch, rune((n-0xD800)<<10|(n2-0xDC00))+0x10000), nil
}
