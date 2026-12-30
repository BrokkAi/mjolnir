package nativeparser

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Redact removes terminal escape sequences and draw controls before redacting
// credentials so an escape sequence splitting a token cannot evade detection
// or survive later truncation as literal CSI/OSC text.
func Redact(s string) string { return core.RedactHistorySecrets(core.SanitizeTerminalText(s)) }
