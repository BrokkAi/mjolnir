package core

import (
	"strings"
	"testing"
)

// serde_json 1.0.154's own messages for text that is not one JSON value, read
// with serde_json::from_slice::<Value> under the float_roundtrip feature.
// Each row is an input and the error a compiled Rust program printed for it.
func TestSerdeJSONValueErrorIsWhatSerdeJSONSays(t *testing.T) {
	for _, c := range []struct{ input, message string }{
		{"[", "EOF while parsing a list at line 1 column 1"},
		{"[\t", "EOF while parsing a list at line 1 column 2"},
		{"[[[[1]]\n]", "EOF while parsing a list at line 2 column 1"},
		{"\"", "EOF while parsing a string at line 1 column 1"},
		{"\r\"", "EOF while parsing a string at line 1 column 2"},
		{"\"\\ud800", "EOF while parsing a string at line 1 column 7"},
		{"", "EOF while parsing a value at line 1 column 0"},
		{"\t", "EOF while parsing a value at line 1 column 1"},
		{"  {\"fomat_version\":", "EOF while parsing a value at line 1 column 19"},
		{"{", "EOF while parsing an object at line 1 column 1"},
		{" {", "EOF while parsing an object at line 1 column 2"},
		{"  {\"fortat_version\":1", "EOF while parsing an object at line 1 column 21"},
		{"\"\x00", "control character (\\u0000-\\u001F) found while parsing a string at line 1 column 2"},
		{"\"\x01", "control character (\\u0000-\\u001F) found while parsing a string at line 1 column 2"},
		{"\"ua\nc\xc3\xa9\"", "control character (\\u0000-\\u001F) found while parsing a string at line 2 column 0"},
		{"[1n", "expected `,` or `]` at line 1 column 3"},
		{"[6[", "expected `,` or `]` at line 1 column 3"},
		{"[[[[1-]]]]", "expected `,` or `]` at line 1 column 6"},
		{"{\"a\":1\"bf", "expected `,` or `}` at line 1 column 7"},
		{"{\"a\":12\"b", "expected `,` or `}` at line 1 column 8"},
		{"{\"a\":{\"b\":{\"c\":[1,2,3]}7}", "expected `,` or `}` at line 1 column 24"},
		{"{\"a\"\x01", "expected `:` at line 1 column 5"},
		{"{\"a\"\"", "expected `:` at line 1 column 5"},
		{"  {\"format_version\"\x00:1036", "expected `:` at line 1 column 20"},
		{"f ", "expected ident at line 1 column 2"},
		{"f+", "expected ident at line 1 column 2"},
		{"[n[[[]]]]", "expected ident at line 1 column 3"},
		{"\x00", "expected value at line 1 column 1"},
		{"\x01", "expected value at line 1 column 1"},
		{"/[[[1]]", "expected value at line 1 column 1"},
		{"\"\\,", "invalid escape at line 1 column 3"},
		{"\"\\-", "invalid escape at line 1 column 3"},
		{"{\"\\udc0r0\"", "invalid escape at line 1 column 8"},
		{"-\t", "invalid number at line 1 column 2"},
		{"-\r", "invalid number at line 1 column 2"},
		{"01e400", "invalid number at line 1 column 2"},
		{"\"a\xa0\"", "invalid unicode code point at line 1 column 3"},
		{"\"b\xa9\"", "invalid unicode code point at line 1 column 3"},
		{"\"[b\xffc\xc3\xa9\"", "invalid unicode code point at line 1 column 4"},
		{"{-", "key must be a string at line 1 column 2"},
		{"{1", "key must be a string at line 1 column 2"},
		{"{\"a\":{b\":{\"c\":[1,2,3]}}", "key must be a string at line 1 column 7"},
		{"\"\\udE00", "lone leading surrogate in hex escape at line 1 column 7"},
		{"\"\\udc00", "lone leading surrogate in hex escape at line 1 column 7"},
		{"\"\\udc300\"", "lone leading surrogate in hex escape at line 1 column 7"},
		{"1E400", "number out of range at line 1 column 5"},
		{"1e399", "number out of range at line 1 column 5"},
		{"1e9999959999\xc3", "number out of range at line 1 column 12"},
		{"0]", "trailing characters at line 1 column 2"},
		{"0a", "trailing characters at line 1 column 2"},
		{"0]99999999999", "trailing characters at line 1 column 2"},
		{"[1,]", "trailing comma at line 1 column 4"},
		{"[[[1,]]]", "trailing comma at line 1 column 6"},
		{"[[[[[1]],]", "trailing comma at line 1 column 10"},
		{"\"\\ud800\r", "unexpected end of hex escape at line 1 column 8"},
		{"\"\\ud800u", "unexpected end of hex escape at line 1 column 8"},
		{"\"\\ud800\\xdc00\"", "unexpected end of hex escape at line 1 column 9"},
		{"corrupt state", "expected value at line 1 column 1"},
		{strings.Repeat("[", 128), "recursion limit exceeded at line 1 column 128"},
		{strings.Repeat("[", 127) + strings.Repeat("]", 127) + " x", "trailing characters at line 1 column 256"},
	} {
		err := SerdeJSONValueError([]byte(c.input))
		if err == nil || err.Error() != c.message {
			t.Errorf("%q: got %v, want %q", c.input, err, c.message)
		}
	}
	for _, valid := range []string{"null", " {\"a\":[1,-0.5e3,\"\\ud83d\\ude00\"]}\n", strings.Repeat("[", 127) + strings.Repeat("]", 127)} {
		if err := SerdeJSONValueError([]byte(valid)); err != nil {
			t.Errorf("%q: %v", valid, err)
		}
	}
}
