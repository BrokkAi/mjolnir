// Go-only: accessors for serde_json::Value in acp-go's jsonvalue
// representation (nil, bool, string, int64, uint64, float64, []any,
// jsonvalue.Object), named after the Value methods the crate's adapters use.

package brokksessionwiki

import (
	"errors"
	"math"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// jsonlValidity tracks valid rows and skipped malformed nonblank rows.
type jsonlValidity struct {
	seen      bool
	valid     bool
	malformed bool
}

func (v *jsonlValidity) parse(line string) (any, bool) {
	value, ok := jsParse(line)
	if v != nil {
		v.seen = true
		v.valid = v.valid || ok
		v.malformed = v.malformed || (!ok && strings.TrimSpace(line) != "")
	}
	return value, ok
}

func (v *jsonlValidity) err() error {
	if v.seen && !v.valid {
		return errors.New("nonempty JSONL has no valid JSON records")
	}
	return nil
}

// jsParse is `serde_json::from_str::<Value>(text).ok()`.
func jsParse(text string) (any, bool) {
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		return nil, false
	}
	return value, true
}

// jsParseBytes is `serde_json::from_slice::<Value>(data).ok()`.
func jsParseBytes(data []byte) (any, bool) {
	value, err := jsonvalue.Parse(data)
	if err != nil {
		return nil, false
	}
	return value, true
}

// jsGet is Value::get(key): the member of an object, absent for any other
// value.
func jsGet(v any, key string) (any, bool) {
	object, ok := v.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// jsIndex is `v[key]`: the member of an object, null (nil) for a missing
// member or any other value.
func jsIndex(v any, key string) any {
	member, _ := jsGet(v, key)
	return member
}

// jsPath is `v[k0][k1]...`.
func jsPath(v any, keys ...string) any {
	for _, key := range keys {
		v = jsIndex(v, key)
	}
	return v
}

// jsStr is Value::as_str.
func jsStr(v any) (string, bool) {
	text, ok := v.(string)
	return text, ok
}

// jsStrOr is `v.as_str().unwrap_or("")`.
func jsStrOr(v any) string {
	text, _ := v.(string)
	return text
}

// jsI64 is Value::as_i64: an integer that fits i64 (a float never does).
func jsI64(v any) (int64, bool) {
	switch number := v.(type) {
	case int64:
		return number, true
	case uint64:
		if number <= math.MaxInt64 {
			return int64(number), true
		}
	}
	return 0, false
}

// jsU64 is Value::as_u64: a non-negative integer (a float never is one).
func jsU64(v any) (uint64, bool) {
	switch number := v.(type) {
	case int64:
		if number >= 0 {
			return uint64(number), true
		}
	case uint64:
		return number, true
	}
	return 0, false
}

// jsBool is Value::as_bool.
func jsBool(v any) (bool, bool) {
	flag, ok := v.(bool)
	return flag, ok
}

// jsArray is Value::as_array.
func jsArray(v any) ([]any, bool) {
	array, ok := v.([]any)
	return array, ok
}

// jsObject is Value::as_object.
func jsObject(v any) (jsonvalue.Object, bool) {
	object, ok := v.(jsonvalue.Object)
	return object, ok
}

// jsNonblank is `adapters::nonblank`: the string of a value when it is not
// blank.
func jsNonblank(v any) (string, bool) {
	text, ok := v.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}
