package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// RedactSecrets replaces high-confidence credential shapes with
// `[redacted:<kind>]` markers. Ordinary code is left alone when none of the
// secret prefixes occurs.
func RedactSecrets(s string) string {
	lower := strings.ToLower(s)
	suspicious := false
	for _, marker := range []string{"eyj", "private key", "sk-", "akia", "gh", "github_pat_", "xox", "aiza", "_live_", "=", ":", "--", "-u", "bearer", "basic"} {
		if strings.Contains(lower, marker) {
			suspicious = true
			break
		}
	}
	if !suspicious {
		return s
	}
	return redactStructuredSecrets(redactTokens(redactPEMBlocks(s)))
}

var structuredAuth = regexp.MustCompile(`(?i)(authorization\s*:\s*)?\b(bearer|basic)\s+([A-Za-z0-9._~+/=-]+)`)
var structuredURL = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/"'@:]+:[^\s/"'@]+@`)
var structuredHeader = regexp.MustCompile(`(?i)(^|[^a-z0-9_-])([a-z][a-z0-9_-]*)([ \t]*:[ \t]*)`)
var structuredAssignment = regexp.MustCompile(`(?i)(^|[^a-z0-9_!=<>-])((?:--)?[a-z_][a-z0-9_-]*)=("(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|[^\s;&|]+)`)
var structuredJSONKey = regexp.MustCompile(`("(?:\\.|[^"\\])*")\s*:`)
var variableReference = regexp.MustCompile(`^\$(?:[a-zA-Z_][a-zA-Z0-9_]*|\{[a-zA-Z_][a-zA-Z0-9_]*\})$`)

const credentialFlagNames = `(?:token|api-key|apikey|password|passwd|secret|access-token|auth-token|client-secret|refresh-token|id-token)`

var credentialFlag = regexp.MustCompile(`(?i)^--` + credentialFlagNames + `$`)
var structuredFlag = regexp.MustCompile(`(?i)(^|\s)(--` + credentialFlagNames + `|--user|-u)\s+("(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'|[^\s;&|]+)`)

func looksLikeAuthToken(token string) bool {
	hasUpper, hasLower, hasOther := false, false, false
	for i := 0; i < len(token); i++ {
		c := token[i]
		switch {
		case 'A' <= c && c <= 'Z':
			hasUpper = true
		case 'a' <= c && c <= 'z':
			hasLower = true
		default:
			hasOther = true
		}
	}
	// Reject plain all-lowercase or TitleCase English words such as
	// "basic authentication" unless preceded by an Authorization header.
	if hasOther {
		return true
	}
	return hasUpper && hasLower && !(token[0] >= 'A' && token[0] <= 'Z' && strings.ToLower(token[1:]) == token[1:])
}

func credentialKey(key string) bool {
	key = strings.ToUpper(key)
	switch key {
	case "ACCESSTOKEN", "REFRESHTOKEN", "CLIENTSECRET", "IDTOKEN":
		return true
	}
	if strings.HasPrefix(key, "--") {
		return credentialFlag.MatchString(key)
	}
	key = strings.ReplaceAll(key, "-", "_")
	if key == "AUTHORIZATION" || key == "PROXY_AUTHORIZATION" {
		return true
	}
	for _, suffix := range []string{"SECRET", "SECRET_KEY", "SECRET_ACCESS_KEY", "SESSION_TOKEN", "API_KEY", "APIKEY", "ACCESS_KEY", "ACCESS_TOKEN", "AUTH_TOKEN", "TOKEN", "PASSWORD", "PASSWD", "PRIVATE_KEY"} {
		if key == suffix || strings.HasSuffix(key, "_"+suffix) {
			return true
		}
	}
	return false
}

func literalSecret(value string, quoted bool) bool {
	if value == "" || variableReference.MatchString(value) || isRedactionMarker(value) {
		return false
	}
	// Parsed strings, argv operands and quoted values are already known
	// to be strings, even when their contents look like code or JSON scalars.
	if quoted {
		return true
	}
	switch strings.ToLower(value) {
	case "true", "false", "0", "1", "null", "nil", "none":
		return false
	}
	return !strings.Contains(value, "(")
}

func isRedactionMarker(value string) bool {
	return strings.HasPrefix(value, "[redacted:") && strings.HasSuffix(value, "]") && !strings.ContainsAny(value[len("[redacted:"):len(value)-1], "]\n")
}

func splitSecretQuote(value string) (string, string, string) {
	if len(value) >= 2 && (value[0] == '\'' || value[0] == '"') && value[len(value)-1] == value[0] {
		return value[:1], value[1 : len(value)-1], value[len(value)-1:]
	}
	return "", value, ""
}

func headerValueBoundary(prefix, raw string) string {
	if len(prefix) == 1 && (prefix[0] == '\'' || prefix[0] == '"') {
		if end := headerQuoteEnd(raw, prefix[0]); end >= 0 {
			return raw[:end]
		}
		return raw
	}
	if len(raw) > 0 && (raw[0] == '\'' || raw[0] == '"') {
		if end := headerQuoteEnd(raw[1:], raw[0]); end >= 0 {
			return raw[:end+2]
		}
	}
	return raw
}

func headerQuoteEnd(value string, quote byte) int {
	for i := 0; i < len(value); i++ {
		if value[i] != quote {
			continue
		}
		backslashes := 0
		for j := i - 1; j >= 0 && value[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return i
		}
	}
	return -1
}

func alreadyRedactedAuthHeader(key, value string) bool {
	if !strings.EqualFold(key, "authorization") && !strings.EqualFold(key, "proxy-authorization") {
		return false
	}
	_, value, _ = splitSecretQuote(value)
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "bearer [redacted:bearer]", "basic [redacted:basic]":
		return true
	default:
		return false
	}
}

func redactStructuredHeaders(s string) string {
	matches := structuredHeader.FindAllStringSubmatchIndex(s, -1)
	var out strings.Builder
	written := 0
	for _, match := range matches {
		if match[0] < written {
			continue
		}
		key := s[match[4]:match[5]]
		if !credentialKey(key) {
			continue
		}
		valueStart := match[1]
		lineEnd := valueStart + strings.IndexAny(s[valueStart:], "\r\n")
		if lineEnd < valueStart {
			lineEnd = len(s)
		}
		value := headerValueBoundary(s[match[2]:match[3]], s[valueStart:lineEnd])
		valueEnd := valueStart + len(value)
		out.WriteString(s[written:valueStart])
		if alreadyRedactedAuthHeader(key, value) {
			out.WriteString(value)
		} else {
			out.WriteString(redactCommandValue(value, false))
		}
		written = valueEnd
	}
	if written == 0 {
		return s
	}
	out.WriteString(s[written:])
	return out.String()
}

func redactStructuredSecrets(s string) string {
	s = structuredAuth.ReplaceAllStringFunc(s, func(match string) string {
		parts := structuredAuth.FindStringSubmatch(match)
		token := parts[3]
		if parts[1] == "" && (len(token) < 8 || !looksLikeAuthToken(token)) {
			return match
		}
		return match[:len(match)-len(token)] + "[redacted:" + strings.ToLower(parts[2]) + "]"
	})
	s = structuredURL.ReplaceAllStringFunc(s, func(match string) string {
		start := strings.Index(match, "://") + 3
		return match[:start] + redactCommandValue(match[start:len(match)-1], true) + "@"
	})
	s = redactStructuredHeaders(s)
	s = redactEmbeddedJSON(s)
	s = structuredAssignment.ReplaceAllStringFunc(s, func(match string) string {
		parts := structuredAssignment.FindStringSubmatch(match)
		userFlag := strings.EqualFold(parts[2], "--user")
		if userFlag || (strings.HasPrefix(parts[2], "--") && credentialKey(parts[2])) {
			return parts[1] + parts[2] + "=" + redactCommandValue(parts[3], userFlag)
		}
		if !credentialKey(parts[2]) || strings.HasPrefix(parts[3], "=") {
			return match
		}
		left, value, right := splitSecretQuote(parts[3])
		if !literalSecret(value, left != "") {
			return match
		}
		return parts[1] + parts[2] + "=" + left + "[redacted:secret]" + right
	})
	s = structuredFlag.ReplaceAllStringFunc(s, func(match string) string {
		parts := structuredFlag.FindStringSubmatch(match)
		userFlag := strings.EqualFold(parts[2], "-u") || strings.EqualFold(parts[2], "--user")
		return match[:len(match)-len(parts[3])] + redactCommandValue(parts[3], userFlag)
	})
	return s
}

// redactEmbeddedJSON decodes credential values without changing surrounding text.
func redactEmbeddedJSON(s string) string {
	matches := structuredJSONKey.FindAllStringSubmatchIndex(s, -1)
	var out strings.Builder
	written, consumed := 0, 0
	for _, match := range matches {
		if match[0] < consumed {
			continue
		}
		var key string
		if json.Unmarshal([]byte(s[match[2]:match[3]]), &key) != nil || (!credentialKey(key) && !commandKey(key)) {
			continue
		}
		if commandKey(key) && !strings.HasPrefix(strings.TrimLeft(s[match[1]:], " \t\r\n"), "[") {
			continue
		}
		decoder := json.NewDecoder(strings.NewReader(s[match[1]:]))
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil {
			continue
		}
		end := match[1] + int(decoder.InputOffset())
		consumed = end
		value, err := jsonvalue.Parse(raw)
		if err != nil {
			continue
		}
		redacted := redactJSONMember(key, value)
		if reflect.DeepEqual(value, redacted) {
			continue
		}
		replacement, err := jsonvalue.Marshal(redacted)
		if err != nil {
			continue
		}
		start := end - len(raw)
		out.WriteString(s[written:start])
		out.Write(replacement)
		written = end
	}
	if written == 0 {
		return s
	}
	out.WriteString(s[written:])
	return out.String()
}

// RedactCommandArgs returns a redacted copy, treating each argument as a
// complete value even when it contains spaces.
func RedactCommandArgs(argv []string) []string {
	result := make([]string, len(argv))
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if key, value, ok := strings.Cut(arg, "="); ok && (credentialKey(key) || strings.EqualFold(key, "--user")) {
			result[i] = key + "=" + redactCommandValue(value, strings.EqualFold(key, "--user"))
			continue
		}
		result[i] = RedactSecrets(arg)
		userFlag := strings.EqualFold(arg, "-u") || strings.EqualFold(arg, "--user")
		if (credentialKey(arg) && strings.HasPrefix(arg, "--") || userFlag) && i+1 < len(argv) {
			i++
			result[i] = redactCommandValue(argv[i], userFlag)
		}
	}
	return result
}

func redactCommandValue(value string, userFlag bool) string {
	left, inner, right := splitSecretQuote(value)
	if userFlag {
		user, pass, ok := strings.Cut(inner, ":")
		if !ok || !literalSecret(pass, true) {
			return RedactSecrets(value)
		}
		return left + user + ":[redacted:credential]" + right
	}
	redacted := redactCredentialValue(inner).(string)
	return left + redacted + right
}

func redactCredentialValue(value any) any {
	switch value := value.(type) {
	case string:
		if literalSecret(value, true) {
			return "[redacted:secret]"
		}
		return value
	case []any:
		redacted := make([]any, len(value))
		for i, element := range value {
			redacted[i] = redactCredentialValue(element)
		}
		return redacted
	default:
		return RedactJSONValue(value)
	}
}

func commandKey(key string) bool {
	switch strings.ToLower(key) {
	case "command", "cmd", "argv":
		return true
	}
	return false
}

func redactJSONMember(key string, value any) any {
	if credentialKey(key) {
		return redactCredentialValue(value)
	}
	if commandKey(key) {
		if elements, ok := value.([]any); ok {
			argv := make([]string, len(elements))
			for i, element := range elements {
				var stringOK bool
				argv[i], stringOK = element.(string)
				if !stringOK {
					return RedactJSONValue(value)
				}
			}
			redacted := make([]any, len(elements))
			for i, arg := range RedactCommandArgs(argv) {
				redacted[i] = arg
			}
			return redacted
		}
	}
	return RedactJSONValue(value)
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
			redacted[i] = jsonvalue.Member{Key: RedactSecrets(member.Key), Value: redactJSONMember(member.Key, member.Value)}
		}
		return redacted
	case map[string]any:
		redacted := make(map[string]any, len(value))
		for key, element := range value {
			redacted[RedactSecrets(key)] = redactJSONMember(key, element)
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
