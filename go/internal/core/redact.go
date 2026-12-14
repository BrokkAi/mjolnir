package core

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// RedactSecrets replaces high-confidence credential shapes with
// `[redacted:<kind>]` markers. Ordinary code is left alone when none of the
// secret prefixes occurs.
func RedactSecrets(s string) string {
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

// RedactJSONValue redacts every string and object key while preserving the
// JSON value's types and container shape.
func RedactJSONValue(value any) any {
	switch value := value.(type) {
	case string:
		return RedactSecrets(value)
	case []any:
		redacted := make([]any, len(value))
		for i, element := range value {
			redacted[i] = RedactJSONValue(element)
		}
		return redacted
	case jsonvalue.Object:
		redacted := make(jsonvalue.Object, len(value))
		for i, member := range value {
			redacted[i] = jsonvalue.Member{Key: RedactSecrets(member.Key), Value: RedactJSONValue(member.Value)}
		}
		return redacted
	case map[string]any:
		redacted := make(map[string]any, len(value))
		for key, element := range value {
			redacted[RedactSecrets(key)] = RedactJSONValue(element)
		}
		return redacted
	}
	return value
}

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
			out.WriteString(s[i:headerEnd])
			i = headerEnd
			continue
		}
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
			i = len(s)
		}
	}
	return out.String()
}

func isTokenChar(ch rune) bool {
	return ch < utf8.RuneSelf && (('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z') || ('0' <= ch && ch <= '9') ||
		ch == '_' || ch == '-' || ch == '.')
}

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
	trimmed := strings.TrimRight(text, ".")
	if kind, ok := secretKind(trimmed); ok {
		out.WriteString("[redacted:" + kind + "]")
		out.WriteString(text[len(trimmed):])
	} else {
		out.WriteString(text)
	}
	token.Reset()
}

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

// RedactDiagnosticSecrets replaces every long token run in provider
// diagnostics and classifier evidence. Session indexing uses the narrower
// RedactSecrets policy above to avoid redacting ordinary source text.
func RedactDiagnosticSecrets(text string) string {
	return redactDiagnosticTokenRuns(text, func(string) string { return "[redacted]" })
}

func anonymousLabel(text string, labels map[string]int) string {
	label, ok := labels[text]
	if !ok {
		label = len(labels)
		labels[text] = label
	}
	return fmt.Sprintf("[redacted token %d]", label)
}

func redactSecretsDistinct(text string, labels map[string]int) string {
	return redactDiagnosticTokenRuns(text, func(token string) string {
		if !strings.ContainsFunc(token, redactASCIIAlphanumeric) {
			return anonymousLabel(token, labels)
		}
		var result strings.Builder
		start := 0
		for index, ch := range token {
			if !redactASCIIAlphanumeric(ch) {
				if start < index {
					result.WriteString(anonymousLabel(token[start:index], labels))
				}
				result.WriteRune(ch)
				start = index + utf8.RuneLen(ch)
			}
		}
		if start < len(token) {
			result.WriteString(anonymousLabel(token[start:], labels))
		}
		return result.String()
	})
}

func redactASCIIAlphanumeric(ch rune) bool {
	return ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
}

func redactDiagnosticTokenRuns(text string, replacement func(string) string) string {
	isToken := func(ch rune) bool {
		return redactASCIIAlphanumeric(ch) || ch == '-' || ch == '_' || ch == '.' || ch == '+'
	}
	var redacted, run strings.Builder
	redacted.Grow(len(text))
	flush := func() {
		if run.Len() >= 24 {
			redacted.WriteString(replacement(run.String()))
		} else {
			redacted.WriteString(run.String())
		}
		run.Reset()
	}
	for _, ch := range text {
		if isToken(ch) {
			run.WriteRune(ch)
		} else {
			flush()
			redacted.WriteRune(ch)
		}
	}
	flush()
	return redacted.String()
}

// RedactJSONStrings redacts every string value in serialized evidence, except
// Mjolnir's own identifiers, which the receiver matches against each other.
func RedactJSONStrings(value *any) {
	redactJSONStringsWith(value, true, RedactDiagnosticSecrets)
}

func RedactJSONStringsDistinct(value *any, labels map[string]int) {
	redactJSONStringsWith(value, false, func(text string) string {
		return redactSecretsDistinct(text, labels)
	})
}

func AnonymizeJSONStrings(value *any, labels map[string]int) {
	redactJSONStringsWith(value, false, func(text string) string {
		return anonymousLabel(text, labels)
	})
}

func redactJSONStringsWith(value *any, keepIDs bool, redactor func(string) string) {
	switch typed := (*value).(type) {
	case string:
		*value = redactor(typed)
	case []any:
		for index := range typed {
			redactJSONStringsWith(&typed[index], keepIDs, redactor)
		}
	case jsonvalue.Object:
		for index := range typed {
			key := typed[index].Key
			if keepIDs && (key == "id" || strings.HasSuffix(key, "_id")) {
				continue
			}
			redactJSONStringsWith(&typed[index].Value, keepIDs, redactor)
		}
	}
}
