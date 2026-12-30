// Port of brokk-sessionwiki 0.34.30 src/redact.rs.
//
// Strip credentials from text before it is stored in the index. The bar is
// high-confidence shapes: better to miss an exotic token than to redact
// ordinary code.

package core

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// SanitizeAndRedactHistory removes terminal escape sequences and draw controls
// before redacting credentials so escapes cannot split a token across
// non-token bytes.
func SanitizeAndRedactHistory(s string) string {
	return RedactHistorySecrets(SanitizeTerminalText(s))
}

// RedactHistorySecrets is s with known secret shapes replaced by `[redacted:<kind>]`
// markers. Rust returns a borrowed Cow when nothing changed; Go returns s
// itself then.
func RedactHistorySecrets(s string) string {
	if historyCredential.MatchString(s) {
		s = historyCredential.ReplaceAllStringFunc(s, func(match string) string {
			if strings.HasPrefix(strings.ToLower(match), "basic") {
				decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(match[5:]))
				if err != nil || !bytes.ContainsRune(decoded, ':') {
					return match
				}
			}
			return "[redacted:credential]"
		})
	}
	suspicious := false
	for _, marker := range []string{"eyJ", "PRIVATE KEY", "sk-", "AKIA", "gh", "xox", "AIza", "_live_"} {
		if strings.Contains(s, marker) {
			suspicious = true
			break
		}
	}
	if !suspicious {
		return s
	}
	return redactTokens(redactPEMBlocks(s))
}

// redactPEMBlocks replaces whole private key blocks with one
// marker.
func redactPEMBlocks(s string) string {
	if !strings.Contains(s, "PRIVATE KEY-----") {
		return s
	}
	const begin = "-----BEGIN "
	var out strings.Builder
	i := 0
	for i < len(s) {
		rel := strings.Index(s[i:], begin)
		if rel < 0 {
			out.WriteString(s[i:])
			break
		}
		start := i + rel
		after := s[start+len(begin):]
		headerRel := strings.Index(after, "-----")
		if headerRel < 0 {
			out.WriteString(s[i:])
			break
		}
		header := after[:headerRel]
		headerEnd := start + len(begin) + headerRel + 5
		if !strings.Contains(header, "PRIVATE KEY") {
			// Not a private-key block: keep it verbatim and continue past it.
			out.WriteString(s[i:headerEnd])
			i = headerEnd
			continue
		}
		// The footer must be a real `-----END ...PRIVATE KEY-----`, not just
		// the next `PRIVATE KEY-----` (which could be another BEGIN header).
		footer := -1
		if end := strings.Index(s[headerEnd:], "-----END"); end >= 0 {
			if key := strings.Index(s[headerEnd+end:], "PRIVATE KEY-----"); key >= 0 {
				footer = end + key + len("PRIVATE KEY-----")
			}
		}
		out.WriteString(s[i:start])
		out.WriteString("[redacted:private-key]")
		if footer >= 0 {
			i = headerEnd + footer
		} else {
			i = len(s) // unterminated: redact to the end
		}
	}
	return out.String()
}

func isTokenChar(ch rune) bool {
	return ch < utf8.RuneSelf && (('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z') || ('0' <= ch && ch <= '9') ||
		ch == '_' || ch == '-' || ch == '.')
}

// secretKind is the secret kind a single token looks like, if
// any.
func secretKind(t string) (string, bool) {
	if strings.HasPrefix(t, "eyJ") {
		parts := strings.Split(t, ".")
		if len(parts) == 3 && strings.HasPrefix(parts[1], "eyJ") && !slices.Contains(parts, "") {
			return "jwt", true
		}
	}
	if strings.HasPrefix(t, "sk-") && len(t) >= 20 {
		return "openai", true
	}
	if (strings.HasPrefix(t, "sk_live_") || strings.HasPrefix(t, "rk_live_")) && len(t) >= 20 {
		return "stripe", true
	}
	if strings.HasPrefix(t, "AIza") && len(t) >= 30 {
		return "google", true
	}
	// AWS access key IDs are exactly 20 chars (AKIA + 16 upper/digit).
	if strings.HasPrefix(t, "AKIA") && len(t) == 20 && strings.Trim(t[4:], "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == "" {
		return "aws", true
	}
	if strings.HasPrefix(t, "github_pat_") && len(t) >= 40 {
		return "github", true
	}
	switch t[:min(len(t), 4)] {
	case "ghp_", "gho_", "ghu_", "ghs_", "ghr_":
		if len(t) >= 20 {
			return "github", true
		}
	}
	if len(t) >= 15 {
		switch t[:5] {
		case "xoxb-", "xoxp-", "xoxa-", "xoxr-", "xoxs-":
			return "slack", true
		}
	}
	return "", false
}

func flushToken(token *strings.Builder, out *strings.Builder) {
	if token.Len() == 0 {
		return
	}
	text := token.String()
	// Trailing dots are sentence punctuation, not part of a secret.
	trimmed := strings.TrimRight(text, ".")
	if kind, ok := secretKind(trimmed); ok {
		out.WriteString("[redacted:" + kind + "]")
		out.WriteString(text[len(trimmed):])
	} else {
		out.WriteString(text)
	}
	token.Reset()
}

// redactTokens replaces each maximal run of token characters
// that looks like a secret with a marker.
func redactTokens(s string) string {
	var out, token strings.Builder
	for _, ch := range s {
		if isTokenChar(ch) {
			token.WriteRune(ch)
		} else {
			flushToken(&token, &out)
			out.WriteRune(ch)
		}
	}
	flushToken(&token, &out)
	return out.String()
}

// Free text masking is best effort. Structured parameters are scrubbed
// before encoding so escapes and nested objects cannot bypass field checks.
var historyCredential = regexp.MustCompile(`(?i)\b(?:proxy-)?authorization\s*:[^\r\n]*|\bbasic\s+[a-z0-9+/]{4,}={0,2}|https?://[^/\s@]+@|(?:--(?:token|password|api-key)|-u|AWS_SECRET_ACCESS_KEY)[ =](?:"[^"]*"|'[^']*'|\S+)`)
var historyFieldName = strings.NewReplacer("-", "", "_", "")

// IsHistoryCredentialField identifies fields whose whole value is private.
func IsHistoryCredentialField(name string) bool {
	switch strings.ToLower(historyFieldName.Replace(name)) {
	case "authorization", "proxyauthorization", "password", "passwd", "secret", "clientsecret", "apikey", "accesskey", "awssecretaccesskey", "token", "accesstoken", "refreshtoken", "idtoken", "privatekey", "cookie", "setcookie":
		return true
	}
	return false
}

// RedactHistoryJSONValue returns a copy of v with every JSON object key and
// string leaf sanitized and redacted, and every credential field's whole value
// replaced with "[redacted:credential]". It never writes into its argument.
func RedactHistoryJSONValue(v any) any {
	switch t := v.(type) {
	case string:
		return SanitizeAndRedactHistory(t)
	case []any:
		if t == nil {
			return t
		}
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = RedactHistoryJSONValue(x)
		}
		return out
	case map[string]any:
		if t == nil {
			return t
		}
		out := make(map[string]any, len(t))
		for _, k := range slices.Sorted(maps.Keys(t)) {
			cleanKey := SanitizeTerminalText(k)
			outKey := RedactHistorySecrets(cleanKey)
			if IsHistoryCredentialField(cleanKey) {
				out[outKey] = "[redacted:credential]"
				continue
			}
			out[outKey] = RedactHistoryJSONValue(t[k])
		}
		return out
	case jsonvalue.Object:
		if t == nil {
			return t
		}
		out := make(jsonvalue.Object, len(t))
		for i, member := range t {
			cleanKey := SanitizeTerminalText(member.Key)
			outKey := RedactHistorySecrets(cleanKey)
			if IsHistoryCredentialField(cleanKey) {
				out[i] = jsonvalue.Member{Key: outKey, Value: "[redacted:credential]"}
				continue
			}
			out[i] = jsonvalue.Member{Key: outKey, Value: RedactHistoryJSONValue(member.Value)}
		}
		return out
	}
	return v
}

func HistorySpawnParams(raw json.RawMessage) json.RawMessage {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil || v == nil {
		return nil
	}
	v = UnwrapMjolnirMCPArguments(v)
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(RedactHistoryJSONValue(v))
	return b
}
