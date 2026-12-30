package nativeparser

import (
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Redact removes terminal escape sequences and draw controls before redacting
// credentials so an escape sequence splitting a token cannot evade detection
// or survive later truncation as literal CSI/OSC text.
func Redact(s string) string { return core.SanitizeAndRedactHistory(s) }

func redactJSONStringsChanged(value any) (any, bool) {
	switch v := value.(type) {
	case string:
		redacted := Redact(v)
		return redacted, redacted != v
	case []any:
		out := make([]any, len(v))
		changed := false
		for i, element := range v {
			next, c := redactJSONStringsChanged(element)
			out[i] = next
			changed = changed || c
		}
		return out, changed
	case jsonvalue.Object:
		if v == nil {
			return v, false
		}
		out := make(jsonvalue.Object, len(v))
		changed := false
		for i, member := range v {
			cleanKey := core.SanitizeTerminalText(member.Key)
			key := core.RedactHistorySecrets(cleanKey)
			if core.IsHistoryCredentialField(cleanKey) {
				alreadyRedacted, ok := member.Value.(string)
				out[i] = jsonvalue.Member{Key: key, Value: "[redacted:credential]"}
				changed = changed || key != member.Key || !ok || alreadyRedacted != "[redacted:credential]"
				continue
			}
			next, c := redactJSONStringsChanged(member.Value)
			out[i] = jsonvalue.Member{Key: key, Value: next}
			changed = changed || key != member.Key || c
		}
		return out, changed
	}
	return value, false
}

// redactJSONStrings returns a copy of value with every string key and leaf
// sanitized and redacted; it never writes into its argument.
func redactJSONStrings(value any) any {
	out, _ := redactJSONStringsChanged(value)
	return out
}

// redactJSONOutput sanitizes and redacts a complete tool output. Valid JSON
// payloads are decoded before redacting string leaves so JSON-escaped terminal
// controls like \u001b cannot split a credential across the raw-text redactor.
func redactJSONOutput(text string) string {
	sanitized := core.SanitizeTerminalText(text)
	if trimmed := strings.TrimSpace(sanitized); trimmed != "" && strings.IndexByte(`[{"`, trimmed[0]) >= 0 {
		if parsed, ok := jsParse(trimmed); ok {
			redacted, changed := redactJSONStringsChanged(parsed)
			if !changed {
				return sanitized
			}
			if encoded, err := jsonvalue.Marshal(redacted); err == nil {
				return string(encoded)
			}
		}
	}
	return core.RedactHistorySecrets(sanitized)
}
