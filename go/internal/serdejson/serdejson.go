// Package serdejson decodes JSON the way a serde-derived Rust struct does,
// on top of encoding/json: a missing required member, a null where a value
// is required, and an unknown member under deny_unknown_fields are refused,
// with serde's error wording. ReadObject also lets callers inspect members
// in input order for checks such as duplicate fields. It imports nothing
// outside the standard library.
//
// The struct tag rules are the ones the port already used everywhere:
//
//   - a member is named by its json tag, else by the Go field name; fields
//     tagged "-" and unexported fields are skipped;
//   - a member is optional when the field is a pointer, has omitempty, or
//     carries serde:"default"; otherwise it is required;
//   - null is refused for a field that is not a pointer or an interface,
//     unless it carries serde:"nullable" (a serde_json::Value or a sealed
//     interface held in another type);
//   - an embedded struct without a json name contributes its fields.
package serdejson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
)

// Struct is the serde-relevant shape of one Go struct type.
type Struct struct {
	Name     string   // type name, for "expected struct X"
	Known    []string // member names, in declaration order
	Required []string // required member names, in declaration order
	NonNull  []string // members that refuse null
}

var structs sync.Map // reflect.Type -> *Struct

// Of describes t (or the struct a pointer type points at), once per type.
func Of(t reflect.Type) *Struct {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if cached, ok := structs.Load(t); ok {
		return cached.(*Struct)
	}
	s := &Struct{Name: t.Name()}
	s.collect(t)
	// Clip cached slices so a caller's append cannot overwrite shared backing arrays.
	s.Known = slices.Clip(s.Known)
	s.Required = slices.Clip(s.Required)
	s.NonNull = slices.Clip(s.NonNull)
	cached, _ := structs.LoadOrStore(t, s)
	return cached.(*Struct)
}

func (s *Struct) collect(t reflect.Type) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if field.Anonymous && name == "" {
			embedded := field.Type
			for embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				s.collect(embedded)
				continue
			}
		}
		if !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		s.Known = append(s.Known, name)
		kind := field.Type.Kind()
		serde := field.Tag.Get("serde")
		if kind != reflect.Pointer && !strings.Contains(options, "omitempty") && serde != "default" {
			s.Required = append(s.Required, name)
		}
		if kind != reflect.Pointer && kind != reflect.Interface && serde != "nullable" {
			s.NonNull = append(s.NonNull, name)
		}
	}
}

// Options selects what Check and Decode refuse beyond a missing required
// member.
type Options struct {
	Valid            bool     // data is known to be valid JSON (what an UnmarshalJSON method receives): do not check it again
	Deny             bool     // serde deny_unknown_fields
	Extra            []string // tag members of an enum, also allowed under Deny
	RejectNull       bool     // null for a non-null field (and for each of Required): "invalid type: null for field `x`"
	Required         []string // members that must be present, instead of the struct's own (required when t is nil)
	NonNull          []string // further members that refuse null under RejectNull (all of t's non-null fields when t is nil)
	StringLists      []string // members that are Vec<String>: a null element is refused
	LenientNonObject bool     // data that is not an object passes Check, left to the decode that follows
	Noun             string   // what a non-object fails to be in "expected a ...", default "map"
}

// Decode checks data against v's struct type as Check does, then decodes it
// into v, a pointer to a struct without its own UnmarshalJSON.
func Decode(data []byte, v any, o Options) error {
	if _, err := Check(data, reflect.TypeOf(v), o); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// Member is one member of a JSON object as it was written: the name decoded,
// and the name literal and the value as subslices of the object.
type Member struct {
	Name    string
	Literal []byte
	Value   json.RawMessage
}

// Members returns the members of the JSON object data holds, in input order.
// data must already be known to be valid JSON, as what an UnmarshalJSON method
// receives is: Members only finds where each member ends, so splitting an
// object costs one search for quotes however large its strings are, and
// nested types can each split their own part without validating the whole
// again. A value that is not an object is isObject false with no error.
func Members(data []byte) (members []Member, isObject bool, err error) {
	isObject, err = walkObject(data, nil, func(member Member) error {
		members = append(members, member)
		return nil
	})
	if err != nil {
		return nil, isObject, err
	}
	return members, isObject, nil
}

// ReadObject reads data once, in input order, and returns the members of the
// JSON object it holds; a member repeated in data keeps its last value. The
// members are subslices of data, never copies. onMember, if not nil, sees
// each member's name before its value is read, and stops the read with its
// error. A value that is not an object is isObject false with no error: the
// caller words it.
func ReadObject(data []byte, onMember func(name string) error) (members map[string]json.RawMessage, isObject bool, err error) {
	return readObject(data, false, onMember)
}

// readObject is ReadObject, without checking the syntax of the members'
// values when valid says data is already known to be valid JSON.
func readObject(data []byte, valid bool, onMember func(name string) error) (members map[string]json.RawMessage, isObject bool, err error) {
	members = map[string]json.RawMessage{}
	isObject, err = walkObject(data, onMember, func(member Member) error {
		if !valid && !json.Valid(member.Value) {
			return syntaxError(data, errSyntax)
		}
		members[member.Name] = member.Value
		return nil
	})
	if err != nil || !isObject {
		return nil, isObject, err
	}
	return members, true, nil
}

// walkObject calls onName (if not nil) with each member's name before its
// value is read, then onMember with the whole member. It finds where values
// end without checking their syntax.
func walkObject(data []byte, onName func(name string) error, onMember func(Member) error) (isObject bool, err error) {
	pos := skipSpace(data, 0)
	if pos == len(data) {
		return false, io.EOF
	}
	if data[pos] != '{' {
		return false, nil
	}
	pos = skipSpace(data, pos+1)
	for first := true; ; first = false {
		if pos < len(data) && data[pos] == '}' && first {
			pos++
			break
		}
		keyEnd, err := scanString(data, pos)
		if err != nil {
			return true, syntaxError(data, err)
		}
		member := Member{Literal: data[pos:keyEnd:keyEnd]}
		if err := json.Unmarshal(member.Literal, &member.Name); err != nil {
			return true, err
		}
		if onName != nil {
			if err := onName(member.Name); err != nil {
				return true, err
			}
		}
		pos = skipSpace(data, keyEnd)
		if pos == len(data) || data[pos] != ':' {
			return true, syntaxError(data, errAt(pos, len(data)))
		}
		start := skipSpace(data, pos+1)
		end, err := scanValue(data, start)
		if err != nil {
			return true, syntaxError(data, err)
		}
		member.Value = json.RawMessage(data[start:end:end])
		if err := onMember(member); err != nil {
			return true, err
		}
		pos = skipSpace(data, end)
		if pos < len(data) && data[pos] == ',' {
			pos = skipSpace(data, pos+1)
			continue
		}
		if pos < len(data) && data[pos] == '}' {
			pos++
			break
		}
		return true, syntaxError(data, errAt(pos, len(data)))
	}
	if skipSpace(data, pos) != len(data) {
		return true, errors.New("trailing characters")
	}
	return true, nil
}

var errSyntax = errors.New("syntax error")

// errAt is io.ErrUnexpectedEOF at the end of data, else a syntax error.
func errAt(pos, length int) error {
	if pos >= length {
		return io.ErrUnexpectedEOF
	}
	return errSyntax
}

// syntaxError is the error for data that ReadObject's scanner refused:
// encoding/json's own syntax error takes precedence even if the scanner also
// ran out of input, while pure truncation stays unexpected EOF.
func syntaxError(data []byte, scan error) error {
	var ignored any
	if err := json.Unmarshal(data, &ignored); err != nil {
		if scan == io.ErrUnexpectedEOF && err.Error() == "unexpected end of JSON input" {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	if scan == io.ErrUnexpectedEOF {
		return scan
	}
	return errors.New("invalid JSON")
}

func skipSpace(data []byte, pos int) int {
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\r' || data[pos] == '\n') {
		pos++
	}
	return pos
}

// scanString returns the end of the string literal that starts at pos.
func scanString(data []byte, pos int) (int, error) {
	if pos >= len(data) || data[pos] != '"' {
		return 0, errAt(pos, len(data))
	}
	for i := pos + 1; ; i++ {
		quote := bytes.IndexByte(data[i:], '"')
		if quote < 0 {
			return 0, io.ErrUnexpectedEOF
		}
		// A quote ends the string unless an odd run of backslashes precedes
		// it. The run cannot reach before i: what is there is the opening
		// quote or an escaped one.
		escapes := 0
		for escapes < quote && data[i+quote-1-escapes] == '\\' {
			escapes++
		}
		i += quote
		if escapes%2 == 0 {
			return i + 1, nil
		}
	}
}

// scanValue returns the end of the JSON value that starts at pos, finding
// only where it stops; json.Valid checks its syntax.
func scanValue(data []byte, pos int) (int, error) {
	if pos >= len(data) {
		return 0, io.ErrUnexpectedEOF
	}
	switch data[pos] {
	case '"':
		return scanString(data, pos)
	case '{', '[':
		depth := 0
		for i := pos; i < len(data); i++ {
			switch data[i] {
			case '"':
				end, err := scanString(data, i)
				if err != nil {
					return 0, err
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					return i + 1, nil
				}
			}
		}
		return 0, io.ErrUnexpectedEOF
	}
	end := pos
	for end < len(data) && !strings.ContainsRune(",}] \t\r\n", rune(data[end])) {
		end++
	}
	if end == pos {
		return 0, errSyntax
	}
	return end, nil
}

// Check reports the first thing serde's derived Deserialize would refuse
// in data, a JSON object, for the struct type t (nil: no struct, only
// o.Required). It reads data once and returns the object's members. An
// unknown member is refused as it is met; then CheckMembers runs.
func Check(data []byte, t reflect.Type, o Options) (map[string]json.RawMessage, error) {
	var known []string
	if t != nil {
		known = Of(t).Known
	}
	members, isObject, err := readObject(data, o.Valid, func(name string) error {
		if o.Deny && !slices.Contains(known, name) && !slices.Contains(o.Extra, name) {
			return Unknown(name, known)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !isObject {
		if o.LenientNonObject {
			return nil, nil
		}
		if !json.Valid(data) {
			var ignored any
			return nil, json.Unmarshal(data, &ignored)
		}
		return nil, o.notObject(data)
	}
	return members, CheckMembers(members, t, o)
}

// CheckMembers refuses what is wrong with the members of an object for the
// struct type t (nil: no struct, only o.Required): each field in
// declaration order is checked for absence and, with RejectNull, null; then
// the StringLists.
func CheckMembers(members map[string]json.RawMessage, t reflect.Type, o Options) error {
	var s Struct
	if t != nil {
		s = *Of(t)
	}
	required := s.Required
	order := s.Known
	if o.Required != nil {
		// The caller's names are in Rust declaration order; fields it does
		// not name follow.
		required = o.Required
		order = slices.Concat(o.Required, s.Known)
	}
	order = slices.Concat(order, o.NonNull)
	for _, name := range order {
		value, present := members[name]
		switch {
		case !present && slices.Contains(required, name):
			return MissingField(name)
		case present && o.RejectNull && isNull(value) &&
			(slices.Contains(s.NonNull, name) || slices.Contains(o.Required, name) || slices.Contains(o.NonNull, name)):
			return fmt.Errorf("invalid type: null for field `%s`", name)
		}
	}
	for _, name := range o.StringLists {
		var elements []json.RawMessage
		if json.Unmarshal(members[name], &elements) != nil {
			continue // not a list: the decode that follows reports it
		}
		for _, element := range elements {
			if isNull(element) {
				return errors.New("invalid type: null, expected a string")
			}
		}
	}
	return nil
}

func (o Options) notObject(data []byte) error {
	noun := o.Noun
	if noun == "" {
		noun = "map"
	}
	return fmt.Errorf("invalid type: %s, expected a %s", Unexpected(data), noun)
}

func isNull(value json.RawMessage) bool { return string(bytes.TrimSpace(value)) == "null" }

// RequireFields refuses a JSON object that lacks one of names, in that
// order, and any other JSON value.
func RequireFields(data []byte, names ...string) error {
	_, err := Check(data, nil, Options{Required: names})
	return err
}

// MissingField is serde's error for an absent required member.
func MissingField(name string) error { return fmt.Errorf("missing field `%s`", name) }

// Unknown is serde's error for a member that is not one of known.
func Unknown(name string, known []string) error {
	return fmt.Errorf("unknown field `%s`, %s", name, Expected(known))
}

// Expected words a list of names as serde's "unknown field" errors do.
func Expected(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "`" + name + "`"
	}
	switch len(quoted) {
	case 0:
		return "there are no fields"
	case 1:
		return "expected " + quoted[0]
	case 2:
		return "expected " + quoted[0] + " or " + quoted[1]
	}
	return "expected one of " + strings.Join(quoted, ", ")
}

// Unexpected names a JSON value as serde_json's "invalid type" errors do.
func Unexpected(data []byte) string {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return "unit value"
	}
	switch trimmed[0] {
	case '"':
		var text string
		_ = json.Unmarshal(trimmed, &text)
		return fmt.Sprintf("string %q", text)
	case '[':
		return "sequence"
	case '{':
		return "map"
	case 't', 'f':
		return "boolean `" + string(trimmed) + "`"
	case 'n':
		return "unit value"
	}
	if bytes.ContainsAny(trimmed, ".eE") {
		return "floating point `" + string(trimmed) + "`"
	}
	return "integer `" + string(trimmed) + "`"
}
