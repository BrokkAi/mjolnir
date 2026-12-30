package nativeparser

import (
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// Redact removes terminal escape sequences and draw controls before redacting
// credentials so an escape sequence splitting a token cannot evade detection
// or survive later truncation as literal CSI/OSC text.
func Redact(s string) string { return core.SanitizeAndRedactHistory(s) }

// redactJSONStrings returns a copy of value with every string key and leaf
// sanitized and redacted, and credential fields masked; it never writes into
// its argument.
func redactJSONStrings(value any) any {
	return core.RedactHistoryJSONValue(value)
}

// redactJSONOutput sanitizes and redacts a complete tool output. Valid JSON
// payloads use the shared token-level check before returning original text so
// JSON-escaped controls and credentials in earlier repeated object keys cannot
// bypass redaction.
func redactJSONOutput(text string) string {
	sanitized := core.SanitizeTerminalText(text)
	if trimmed := strings.TrimSpace(sanitized); trimmed != "" && strings.IndexByte(`[{"`, trimmed[0]) >= 0 {
		if parsed, ok := jsParse(trimmed); ok {
			return transcript.RedactToolJSON(sanitized, parsed)
		}
	}
	return core.RedactHistorySecrets(sanitized)
}
