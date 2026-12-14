// Port of brokk-sessionwiki 0.34.30 src/redact.rs.

package brokksessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Redact is s with known secret shapes replaced by `[redacted:<kind>]`
// markers.
func Redact(s string) string {
	return core.RedactSecrets(s)
}
