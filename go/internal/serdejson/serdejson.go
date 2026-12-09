// Package serdejson decodes JSON the way a serde-derived Rust struct does,
// on top of encoding/json: a missing required member, a null where a value
// is required, an unknown member under deny_unknown_fields, a repeated
// member and a member of the wrong case are all refused, with serde's error
// wording. It imports nothing outside the standard library.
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
	Deny             bool     // serde deny_unknown_fields
	Extra            []string // tag members of an enum, also allowed under Deny
	ExactCase        bool     // serde matches a member to a field by exact name; encoding/json ignores case
	RejectDup        bool     // a repeated member that is a field: "duplicate field `x`"
	RejectNull       bool     // null for a non-null field (and for each of Required): "invalid type: null for field `x`"
	Required         []string // members that must be present, instead of the struct's own (required when t is nil)
	StringLists      []string // members that are Vec<String>: a null element is refused
	LenientNonObject bool     // data that is not an object passes Check, left to the decode that follows
	Noun             string   // what a non-object fails to be in "expected a ...", default "map"
}

// Decode checks data against v's struct type as Check does, then decodes it
// into v, a pointer to a struct without its own UnmarshalJSON. With
// ExactCase and without Deny, members that match a field only by case are
// dropped first, as serde ignores them.
func Decode(data []byte, v any, o Options) error {
	t := reflect.TypeOf(v)
	if _, err := Check(data, t, o); err != nil {
		return err
	}
	if o.ExactCase && !o.Deny {
		var err error
		if data, err = withoutFoldedMembers(data, Of(t).Known, o.Extra); err != nil {
			return err
		}
	}
	return json.Unmarshal(data, v)
}

// withoutFoldedMembers is data without the members that match a field only
// by case, which encoding/json would fill and serde ignores. Members that
// are fields or enum tags (extra) stay, in input order and repeated as they
// are, so the decode that follows still sees every value. data is returned
// as it is when there is no such member or when it is not an object.
func withoutFoldedMembers(data []byte, known, extra []string) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return data, nil
	}
	var kept bytes.Buffer
	kept.WriteByte('{')
	dropped := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, _ := key.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if !slices.Contains(known, name) && !slices.Contains(extra, name) &&
			slices.ContainsFunc(known, func(field string) bool { return strings.EqualFold(name, field) }) {
			dropped = true
			continue
		}
		if kept.Len() > 1 {
			kept.WriteByte(',')
		}
		quoted, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		kept.Write(quoted)
		kept.WriteByte(':')
		kept.Write(value)
	}
	if !dropped {
		return data, nil
	}
	kept.WriteByte('}')
	return kept.Bytes(), nil
}

// Check reports the first thing serde's derived Deserialize would refuse
// in data, a JSON object, for the struct type t (nil: no struct, only
// o.Required). It returns the object's members. Members repeated in data
// keep their last value. Unknown and repeated members are found in input
// order, then each field in declaration order is checked for absence and
// null.
func Check(data []byte, t reflect.Type, o Options) (map[string]json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		if o.LenientNonObject {
			return nil, nil
		}
		if json.Valid(data) {
			return nil, o.notObject(data)
		}
		return nil, err
	}
	if members == nil && !o.LenientNonObject {
		return nil, o.notObject(data)
	}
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
	if o.Deny || o.RejectDup {
		if err := o.checkMembers(data, &s); err != nil {
			return nil, err
		}
	}
	for _, name := range order {
		value, present := members[name]
		switch {
		case !present && slices.Contains(required, name):
			return nil, MissingField(name)
		case present && o.RejectNull && isNull(value) &&
			(slices.Contains(s.NonNull, name) || slices.Contains(o.Required, name)):
			return nil, fmt.Errorf("invalid type: null for field `%s`", name)
		}
	}
	for _, name := range o.StringLists {
		var elements []json.RawMessage
		if json.Unmarshal(members[name], &elements) != nil {
			continue // not a list: the decode that follows reports it
		}
		for _, element := range elements {
			if isNull(element) {
				return nil, errors.New("invalid type: null, expected a string")
			}
		}
	}
	return members, nil
}

// checkMembers walks data's members in input order for the first unknown or
// repeated one.
func (o Options) checkMembers(data []byte, s *Struct) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if _, err := decoder.Token(); err != nil {
		return err
	}
	var seen map[string]bool
	if o.RejectDup {
		seen = map[string]bool{}
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		name, _ := key.(string)
		isField := slices.Contains(s.Known, name)
		if o.Deny && !isField && !slices.Contains(o.Extra, name) {
			return Unknown(name, s.Known)
		}
		if seen != nil && isField {
			if seen[name] {
				return fmt.Errorf("duplicate field `%s`", name)
			}
			seen[name] = true
		}
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return err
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
		return "null"
	}
	if bytes.ContainsAny(trimmed, ".eE") {
		return "floating point `" + string(trimmed) + "`"
	}
	return "integer `" + string(trimmed) + "`"
}
