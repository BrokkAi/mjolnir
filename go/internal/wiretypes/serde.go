// Port of the serde encoding helpers in mj-client/src/daemon.rs: the JSON
// forms serde writes and reads that encoding/json does not produce by itself.

package wiretypes

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DaemonPair is a Rust two-element tuple, which serde writes as a JSON array
// [First, Second].
type DaemonPair[A, B any] struct {
	First  A
	Second B
}

func (p DaemonPair[A, B]) MarshalJSON() ([]byte, error) {
	first, err := DaemonMarshalValue(p.First)
	if err != nil {
		return nil, err
	}
	second, err := DaemonMarshalValue(p.Second)
	if err != nil {
		return nil, err
	}
	return DaemonMarshalJSON([]json.RawMessage{first, second})
}

func (p *DaemonPair[A, B]) UnmarshalJSON(data []byte) error {
	return DaemonDecodeTuple(data, "", &p.First, &p.Second)
}

// DaemonMarshalJSON encodes v as serde_json does: without Go's HTML escaping
// of <, > and &, and without a trailing newline.
func DaemonMarshalJSON(v any) ([]byte, error) {
	var buffer strings.Builder
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(buffer.String(), "\n")), nil
}

// DaemonMarshalValue is DaemonMarshalJSON with a nil slice or map written as
// [] or {}, as serde writes an empty Vec or map.
func DaemonMarshalValue(v any) ([]byte, error) {
	value := reflect.ValueOf(v)
	if value.IsValid() && value.Kind() == reflect.Slice && value.IsNil() {
		return []byte("[]"), nil
	}
	if value.IsValid() && value.Kind() == reflect.Map && value.IsNil() {
		return []byte("{}"), nil
	}
	return DaemonMarshalJSON(v)
}

// DaemonMarshalStruct encodes a struct value (a method-less copy of the type
// being encoded) with its nil slice and map fields written as [] and {}, as
// serde writes an empty Vec or map. Fields tagged omitempty stay omitted.
func DaemonMarshalStruct(v any) ([]byte, error) {
	value := reflect.ValueOf(v)
	filled := reflect.New(value.Type()).Elem()
	filled.Set(value)
	for i := range filled.NumField() {
		field := filled.Field(i)
		if !field.CanSet() {
			continue
		}
		switch {
		case field.Kind() == reflect.Slice && field.IsNil():
			field.Set(reflect.MakeSlice(field.Type(), 0, 0))
		case field.Kind() == reflect.Map && field.IsNil():
			field.Set(reflect.MakeMap(field.Type()))
		case field.Kind() == reflect.Pointer && !field.IsNil() && field.Elem().Kind() == reflect.Slice && field.Elem().IsNil():
			empty := reflect.New(field.Type().Elem())
			empty.Elem().Set(reflect.MakeSlice(field.Type().Elem(), 0, 0))
			field.Set(empty)
		}
	}
	return DaemonMarshalJSON(filled.Interface())
}

// DaemonAdjacentJSON writes a serde adjacently tagged variant:
// {"<tag>":"<name>","<content>":<body>}, or {"<tag>":"<name>"} for a unit
// variant (body nil).
func DaemonAdjacentJSON(tag, content, name string, body []byte) ([]byte, error) {
	var buffer strings.Builder
	buffer.WriteByte('{')
	daemonWriteMember(&buffer, tag, daemonQuote(name))
	if body != nil {
		buffer.WriteByte(',')
		daemonWriteMember(&buffer, content, body)
	}
	buffer.WriteByte('}')
	return []byte(buffer.String()), nil
}

// DaemonAdjacentStruct is DaemonAdjacentJSON for a struct variant; fields is
// a method-less copy of the variant.
func DaemonAdjacentStruct(tag, content, name string, fields any) ([]byte, error) {
	body, err := DaemonMarshalStruct(fields)
	if err != nil {
		return nil, err
	}
	return DaemonAdjacentJSON(tag, content, name, body)
}

// DaemonAdjacentValue is DaemonAdjacentJSON for a newtype variant.
func DaemonAdjacentValue(tag, content, name string, value any) ([]byte, error) {
	body, err := DaemonMarshalValue(value)
	if err != nil {
		return nil, err
	}
	return DaemonAdjacentJSON(tag, content, name, body)
}

// DaemonAdjacentTuple is DaemonAdjacentJSON for a tuple variant, whose
// content is an array of its values.
func DaemonAdjacentTuple(tag, content, name string, values ...any) ([]byte, error) {
	items := make([]json.RawMessage, 0, len(values))
	for _, value := range values {
		item, err := DaemonMarshalValue(value)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	body, err := DaemonMarshalJSON(items)
	if err != nil {
		return nil, err
	}
	return DaemonAdjacentJSON(tag, content, name, body)
}

// DaemonInternalJSON writes a serde internally tagged variant: the tag first,
// then the members of fields (a method-less struct copy, or nil for a unit
// variant).
func DaemonInternalJSON(tag, name string, fields any) ([]byte, error) {
	var buffer strings.Builder
	buffer.WriteByte('{')
	daemonWriteMember(&buffer, tag, daemonQuote(name))
	if fields != nil {
		body, err := DaemonMarshalStruct(fields)
		if err != nil {
			return nil, err
		}
		inner := strings.TrimSpace(string(body))
		if len(inner) < 2 || inner[0] != '{' {
			return nil, fmt.Errorf("internally tagged variant %q is not an object", name)
		}
		if members := strings.TrimSpace(inner[1 : len(inner)-1]); members != "" {
			buffer.WriteByte(',')
			buffer.WriteString(members)
		}
	}
	buffer.WriteByte('}')
	return []byte(buffer.String()), nil
}

// DaemonExternalJSON writes a serde externally tagged variant:
// {"<name>":<body>}, or "<name>" for a unit variant (body nil).
func DaemonExternalJSON(name string, body []byte) ([]byte, error) {
	if body == nil {
		return daemonQuote(name), nil
	}
	var buffer strings.Builder
	buffer.WriteByte('{')
	daemonWriteMember(&buffer, name, body)
	buffer.WriteByte('}')
	return []byte(buffer.String()), nil
}

func daemonQuote(text string) []byte {
	quoted, _ := DaemonMarshalJSON(text)
	return quoted
}

func daemonWriteMember(buffer *strings.Builder, key string, value []byte) {
	buffer.Write(daemonQuote(key))
	buffer.WriteByte(':')
	buffer.Write(value)
}

// DaemonObject reads a JSON object's members.
func DaemonObject(data []byte) (map[string]json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}
	if members == nil {
		return nil, errors.New("invalid type: null, expected a map")
	}
	return members, nil
}

// DaemonSplitAdjacent reads the tag and content of a serde adjacently tagged
// value. The content is nil when absent.
func DaemonSplitAdjacent(data []byte, tag, content string) (string, json.RawMessage, error) {
	members, err := DaemonObject(data)
	if err != nil {
		return "", nil, err
	}
	raw, ok := members[tag]
	if !ok {
		return "", nil, DaemonMissingField(tag)
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return "", nil, fmt.Errorf("field `%s`: %w", tag, err)
	}
	return name, members[content], nil
}

// DaemonSplitInternal reads the tag of a serde internally tagged value.
func DaemonSplitInternal(data []byte, tag string) (string, error) {
	name, _, err := DaemonSplitAdjacent(data, tag, "")
	return name, err
}

// DaemonSplitExternal reads a serde externally tagged value: a bare string
// for a unit variant (nil content), or an object with one member.
func DaemonSplitExternal(data []byte) (string, json.RawMessage, error) {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		return name, nil, nil
	}
	members, err := DaemonObject(data)
	if err != nil {
		return "", nil, err
	}
	if len(members) != 1 {
		return "", nil, errors.New("invalid type: map, expected a map with a single key")
	}
	for key, body := range members {
		return key, body, nil
	}
	panic("unreachable")
}

// DaemonDecodeStruct decodes a JSON object into the struct v points to, as
// serde's derive does: every member through DaemonDecodeValue, a missing
// member refused unless its field is a pointer, omitempty or tagged
// serde:"default", and with deny any member that is not a field (or one of
// extra) refused.
func DaemonDecodeStruct(data []byte, v any, deny bool, extra ...string) error {
	if data == nil {
		return errors.New("invalid type: unit value, expected a struct")
	}
	members, err := DaemonObject(data)
	if err != nil {
		return err
	}
	target := reflect.ValueOf(v).Elem()
	structType := target.Type()
	known := make(map[string]bool, structType.NumField()+len(extra))
	for _, name := range extra {
		known[name] = true
	}
	var names []string
	for i := range structType.NumField() {
		field := structType.Field(i)
		tag := field.Tag.Get("json")
		if tag == "-" || !field.IsExported() {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if name == "" {
			name = field.Name
		}
		known[name] = true
		names = append(names, name)
		raw, present := members[name]
		if !present {
			optional := field.Type.Kind() == reflect.Pointer || strings.Contains(","+options+",", ",omitempty,") ||
				field.Tag.Get("serde") == "default"
			if !optional {
				return DaemonMissingField(name)
			}
			continue
		}
		if err := DaemonDecodeValue(raw, target.Field(i).Addr().Interface()); err != nil {
			return fmt.Errorf("field `%s`: %w", name, err)
		}
	}
	if deny {
		keys := make([]string, 0, len(members))
		for key := range members {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if !known[key] {
				quoted := make([]string, len(names))
				for i, name := range names {
					quoted[i] = "`" + name + "`"
				}
				return fmt.Errorf("unknown field `%s`, expected one of %s", key, strings.Join(quoted, ", "))
			}
		}
	}
	return nil
}

// daemonInterfaceDecoders decodes the sealed interfaces that plain
// encoding/json cannot fill, keyed by interface type. Filled in init so the
// decoders, which reach this map, take no part in package initialization
// order.
var daemonInterfaceDecoders = map[reflect.Type]func([]byte) (any, error){}

func DaemonRegister[I any](decode func([]byte) (I, error)) {
	daemonInterfaceDecoders[reflect.TypeFor[I]()] = func(data []byte) (any, error) {
		return decode(data)
	}
}

func init() {
	DaemonRegister(core.UnmarshalMachineJSON)
	DaemonRegister(core.UnmarshalQuotaProviderJSON)
	DaemonRegister(core.UnmarshalTargetTemplateJSON)
	DaemonRegister(core.UnmarshalLoginStatus)
	DaemonRegister(core.UnmarshalNotificationDismissal)
	DaemonRegister(core.UnmarshalCompletionHostJSON)
	DaemonRegister(core.UnmarshalProjectDiscoveryRequestJSON)
	DaemonRegister(core.UnmarshalSessionResourceAllocationJSON)
	DaemonRegister(core.UnmarshalRelayCommandJSON)
	DaemonRegister(core.UnmarshalSessionReviewJSON)
	DaemonRegister(core.UnmarshalTurnReviewPhase)
	DaemonRegister(core.UnmarshalResumeRepositorySourcePreflight)
	DaemonRegister(UnmarshalStartupPromptOutcomeJSON)
	DaemonRegister(UnmarshalMachineFindingJSON)
	DaemonRegister(UnmarshalUiActionJSON)
}

// DaemonDecodeValue decodes one JSON value into target (a pointer), routing
// the sealed interfaces in daemonInterfaceDecoders, and slices and maps of
// them, through their owners' decoders. Empty data reads as null.
func DaemonDecodeValue(data []byte, target any) error {
	if len(data) == 0 {
		data = []byte("null")
	}
	pointer := reflect.ValueOf(target)
	if !daemonNeedsDecoder(pointer.Type().Elem()) {
		return json.Unmarshal(data, target)
	}
	element := pointer.Elem()
	elementType := element.Type()
	null := string(data) == "null"
	if decode, ok := daemonInterfaceDecoders[elementType]; ok {
		if null {
			element.Set(reflect.Zero(elementType))
			return nil
		}
		value, err := decode(data)
		if err != nil {
			return err
		}
		if value == nil {
			element.Set(reflect.Zero(elementType))
		} else {
			element.Set(reflect.ValueOf(value))
		}
		return nil
	}
	switch elementType.Kind() {
	case reflect.Slice:
		if null {
			element.Set(reflect.Zero(elementType))
			return nil
		}
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		decoded := reflect.MakeSlice(elementType, len(items), len(items))
		for i, item := range items {
			if err := DaemonDecodeValue(item, decoded.Index(i).Addr().Interface()); err != nil {
				return err
			}
		}
		element.Set(decoded)
		return nil
	case reflect.Map:
		if null {
			element.Set(reflect.Zero(elementType))
			return nil
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(data, &members); err != nil {
			return err
		}
		decoded := reflect.MakeMapWithSize(elementType, len(members))
		for key, member := range members {
			item := reflect.New(elementType.Elem())
			if err := DaemonDecodeValue(member, item.Interface()); err != nil {
				return err
			}
			decoded.SetMapIndex(reflect.ValueOf(key).Convert(elementType.Key()), item.Elem())
		}
		element.Set(decoded)
		return nil
	case reflect.Pointer:
		if null {
			element.Set(reflect.Zero(elementType))
			return nil
		}
		item := reflect.New(elementType.Elem())
		if err := DaemonDecodeValue(data, item.Interface()); err != nil {
			return err
		}
		element.Set(item)
		return nil
	default:
		return json.Unmarshal(data, target)
	}
}

// daemonNeedsDecoder reports whether values of t hold a registered sealed
// interface directly, or through slices, maps or pointers.
func daemonNeedsDecoder(t reflect.Type) bool {
	for {
		if _, ok := daemonInterfaceDecoders[t]; ok {
			return true
		}
		switch t.Kind() {
		case reflect.Slice, reflect.Map, reflect.Pointer:
			t = t.Elem()
		default:
			return false
		}
	}
}

// DaemonDecodeRequired decodes a newtype variant's content, which serde
// requires to be present.
func DaemonDecodeRequired(body json.RawMessage, content string, target any) error {
	if body == nil {
		return DaemonMissingField(content)
	}
	return DaemonDecodeValue(body, target)
}

// DaemonDecodeTuple decodes a JSON array with exactly one element per
// target, as serde reads a tuple. content names the missing member for an
// absent body; empty means the body is required data.
func DaemonDecodeTuple(body json.RawMessage, content string, targets ...any) error {
	if body == nil && content != "" {
		return DaemonMissingField(content)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		return err
	}
	if items == nil || len(items) != len(targets) {
		return fmt.Errorf("invalid length %d, expected a tuple of size %d", len(items), len(targets))
	}
	for i, target := range targets {
		if err := DaemonDecodeValue(items[i], target); err != nil {
			return err
		}
	}
	return nil
}

// DaemonStructVariant decodes the content of one struct variant of an
// adjacently tagged enum into T.
func DaemonStructVariant[T any, I any](body json.RawMessage, content string) (I, error) {
	var value T
	var zero I
	if body == nil {
		return zero, DaemonMissingField(content)
	}
	if err := DaemonDecodeStruct(body, &value, false); err != nil {
		return zero, err
	}
	return any(value).(I), nil
}

func DaemonMissingField(name string) error {
	return fmt.Errorf("missing field `%s`", name)
}

// DaemonUnknownVariant is serde's error for a tag no variant has.
func DaemonUnknownVariant(name string, expected []string) error {
	quoted := make([]string, len(expected))
	for i, variant := range expected {
		quoted[i] = "`" + variant + "`"
	}
	switch len(quoted) {
	case 1:
		return fmt.Errorf("unknown variant `%s`, expected %s", name, quoted[0])
	case 2:
		return fmt.Errorf("unknown variant `%s`, expected %s or %s", name, quoted[0], quoted[1])
	}
	return fmt.Errorf("unknown variant `%s`, expected one of %s", name, strings.Join(quoted, ", "))
}

// DaemonByteArrayJSON writes bytes as serde writes a Vec<u8>: an array of
// numbers.
func DaemonByteArrayJSON(bytes []byte) json.RawMessage {
	numbers := make([]uint16, len(bytes))
	for i, b := range bytes {
		numbers[i] = uint16(b)
	}
	encoded, _ := json.Marshal(numbers)
	return encoded
}

// DaemonDecodeByteArray reads serde's Vec<u8>: an array of numbers 0-255.
func DaemonDecodeByteArray(data json.RawMessage) ([]byte, error) {
	var numbers []uint8
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return nil, fmt.Errorf("invalid type: expected a sequence of bytes")
	}
	numbers = make([]uint8, len(raw))
	for i, item := range raw {
		if err := json.Unmarshal(item, &numbers[i]); err != nil {
			return nil, err
		}
	}
	return numbers, nil
}

// SessionExternalStruct writes an externally tagged struct variant;
// fields is a method-less copy of the variant.
func SessionExternalStruct(name string, fields any) ([]byte, error) {
	body, err := DaemonMarshalStruct(fields)
	if err != nil {
		return nil, err
	}
	return DaemonExternalJSON(name, body)
}

// SessionExternalVariant decodes the content of an externally tagged struct
// variant into T.
func SessionExternalVariant[T any, I any](body []byte) (I, error) {
	var value T
	var zero I
	if body == nil {
		return zero, errors.New("invalid type: unit variant, expected struct variant")
	}
	if err := DaemonDecodeStruct(body, &value, false); err != nil {
		return zero, err
	}
	return any(value).(I), nil
}
