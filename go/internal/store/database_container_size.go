// Port of mj-store/src/database/container_size.rs.

// Breaking revision 132: one durable per-session container size.

package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// containerSizeDecode reads JSON text as serde_json::Value: objects as
// map[string]any, whose keys Go encodes sorted as serde_json's map does, and
// numbers as json.Number so none is rounded.
func containerSizeDecode(text []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if decoder.More() {
		return nil, fmt.Errorf("trailing characters")
	}
	return value, nil
}

// containerSizePointer is serde_json's Value::pointer_mut: the value a JSON
// pointer names, or nil when it names nothing.
func containerSizePointer(value any, pointer string) any {
	if pointer == "" {
		return value
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch target := value.(type) {
		case map[string]any:
			next, ok := target[token]
			if !ok {
				return nil
			}
			value = next
		case []any:
			if token == "" || token[0] == '+' || (len(token) > 1 && token[0] == '0') {
				return nil
			}
			index, err := strconv.ParseUint(token, 10, 64)
			if err != nil || index >= uint64(len(target)) {
				return nil
			}
			value = target[index]
		default:
			return nil
		}
	}
	return value
}
