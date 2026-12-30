// Port of mj-core/src/diagnostic.rs.

// Provider failure details attached to a single completed turn.

package core

import (
	"errors"
	"math"
	"strconv"
	"strings"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/jsonvalue"
)

const QuotaStopReason = "QuotaLimit"

// TurnDiagnostic describes a provider failure of one completed turn.
type TurnDiagnostic struct {
	Message string `json:"message"`
	// LoginFingerprint is the hash of the Claude or Codex access token present before
	// the failed prompt. Credential bytes never enter the journal. Older
	// turns have no evidence.
	LoginFingerprint *string `json:"login_fingerprint,omitempty"`
	Code             *string `json:"code,omitempty"`
	HTTPStatus       *uint16 `json:"http_status,omitempty"`
	// ResetAt is the provider-supplied reset value, without guessing a
	// timezone or deadline.
	ResetAt *string `json:"reset_at,omitempty"`
	// RetryAfterSeconds is the provider-supplied retry delay in seconds
	// (from HTTP `Retry-After` or provider JSON `retryAfter`/`retry_after`),
	// when numeric.
	RetryAfterSeconds *uint64 `json:"retry_after_seconds,omitempty"`
}

// TurnDiagnosticFromACP is the diagnostic of an ACP error response.
func TurnDiagnosticFromACP(harness HarnessKind, err *acp.RPCError) TurnDiagnostic {
	code := acpErrorCodeText(err.Code)
	diagnostic := TurnDiagnostic{Message: err.Message, Code: &code}
	if len(err.Data) > 0 {
		if data, parseErr := jsonvalue.Parse(err.Data); parseErr == nil && data != nil {
			diagnostic.enrich(data)
		}
	}
	// ACP v1 leaves this server error code available to other bridges.
	if harness == HarnessKindCodex && err.Code == -32003 {
		code := "quota_exceeded"
		diagnostic.Code = &code
		if data, parseErr := jsonvalue.Parse(err.Data); parseErr == nil {
			// This is the bridge's computed recovery time, not a meter's
			// individual reset from a quota snapshot.
			if reset, ok := jvString(jvGet(data, "resetsAt")); ok {
				diagnostic.ResetAt = &reset
			}
		}
	}
	return diagnostic
}

// acpErrorCodeText is the Display text of the Rust ACP crate's ErrorCode,
// which is what a diagnostic's code holds for an ACP error: the standard
// name of a known code, "Unknown error" for any other.
func acpErrorCodeText(code int) string {
	switch code {
	case -32700:
		return "Parse error"
	case -32600:
		return "Invalid request"
	case -32601:
		return "Method not found"
	case -32602:
		return "Invalid params"
	case -32603:
		return "Internal error"
	case -32800:
		return "Request cancelled"
	case acp.ErrorCodeAuthRequired:
		return "Authentication required"
	case acp.ErrorCodeResourceNotFound:
		return "Resource not found"
	}
	return "Unknown error"
}

// TurnDiagnosticFromProvider is the diagnostic of a provider error object,
// or nil when it has no message.
func TurnDiagnosticFromProvider(err any) *TurnDiagnostic {
	message, ok := jvString(jvGet(err, "message"))
	if !ok {
		return nil
	}
	diagnostic := TurnDiagnostic{Message: message}
	diagnostic.enrich(err)
	return &diagnostic
}

func (d *TurnDiagnostic) enrich(data any) {
	if message, ok := jvString(jvGet(data, "message")); ok {
		d.Message = message
	}
	if code, ok := jvString(jvGet(data, "code")); ok {
		d.Code = &code
	} else if code, ok := CodexErrorKind(data); ok {
		// Preserve provider metadata as evidence; retryability is Jev's decision.
		d.Code = &code
	}
	details, ok := jvGet(data, "details")
	if !ok {
		details = data
	}
	d.HTTPStatus = nil
	status, ok := jvGet(details, "statusCode")
	if !ok {
		status, ok = jvGet(details, "status")
	}
	if value, isU64 := jvUint64(status, ok); isU64 && value <= math.MaxUint16 {
		narrowed := uint16(value)
		d.HTTPStatus = &narrowed
	}
	d.ResetAt = nil
	reset, ok := jvGet(details, "resetAt")
	if !ok {
		reset, ok = jvGet(details, "reset_at")
	}
	if ok {
		switch reset := reset.(type) {
		case string:
			text := reset
			d.ResetAt = &text
		case int64, uint64, float64:
			if encoded, err := jsonvalue.Marshal(reset); err == nil {
				text := string(encoded)
				d.ResetAt = &text
			}
		}
	}
	d.enrichRetryAfter(data)
}

// enrichRetryAfter reads a retry delay from the provider's details, error
// body, top level, or a Retry-After header; the first usable value wins.
func (d *TurnDiagnostic) enrichRetryAfter(data any) {
	var objects []any
	if details, ok := jvGet(data, "details"); ok {
		objects = append(objects, details)
	}
	if errorValue, ok := jvGet(data, "error"); ok {
		objects = append(objects, errorValue)
	}
	objects = append(objects, data)
	keys := []string{"retryAfter", "retry_after", "retryAfterSeconds", "retry_after_seconds", "retryAfterMs", "retry_after_ms"}
	for _, object := range objects {
		for _, key := range keys {
			if value, ok := jvGet(object, key); ok {
				d.applyRetryAfter(value, strings.HasSuffix(key, "Ms") || strings.HasSuffix(key, "_ms"))
			}
		}
		headerValue, _ := jvGet(object, "headers")
		if headers, ok := headerValue.(jsonvalue.Object); ok {
			// serde_json is built with preserve_order here, so its map holds
			// each key once, at its first position, with its last value;
			// Keys and Get read it the same way.
			for _, name := range headers.Keys() {
				if strings.EqualFold(name, "retry-after") {
					value, _ := headers.Get(name)
					d.applyRetryAfter(value, false)
				}
			}
		}
	}
}

// applyRetryAfter takes a delay in seconds (or milliseconds, rounded up)
// from a number or numeric string; any other string is a reset time.
func (d *TurnDiagnostic) applyRetryAfter(value any, millis bool) {
	text, isText := value.(string)
	if n, ok := jvUint64(value, true); ok {
		d.setRetryAfter(n, millis)
		return
	}
	if isText {
		if n, ok := parseRustUnsigned(strings.TrimSpace(text)); ok {
			d.setRetryAfter(n, millis)
			return
		}
	}
	var numeric float64
	hasNumeric := false
	switch number := value.(type) {
	case int64:
		numeric, hasNumeric = float64(number), true
	case uint64:
		numeric, hasNumeric = float64(number), true
	case float64:
		numeric, hasNumeric = number, true
	case string:
		numeric, hasNumeric = parseRustF64(strings.TrimSpace(number))
	}
	switch {
	case hasNumeric:
		if !math.IsInf(numeric, 0) && !math.IsNaN(numeric) && numeric > 0 && d.RetryAfterSeconds == nil {
			seconds := math.Ceil(numeric)
			if millis {
				seconds = math.Ceil(numeric / 1000.0)
			}
			if seconds <= float64(math.MaxUint64) {
				// Rust's `as u64` saturates at the top of the range.
				converted := uint64(math.MaxUint64)
				if seconds < float64(math.MaxUint64) {
					converted = uint64(seconds)
				}
				d.RetryAfterSeconds = &converted
			}
		}
	case d.ResetAt == nil && isText:
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			d.ResetAt = &trimmed
		}
	}
}

func (d *TurnDiagnostic) setRetryAfter(n uint64, millis bool) {
	if n == 0 || d.RetryAfterSeconds != nil {
		return
	}
	if millis {
		n = n/1000 + min(n%1000, 1)
	}
	d.RetryAfterSeconds = &n
}

// parseRustF64 is Rust's `str::parse::<f64>`: an optional sign, decimal
// digits with an optional point and exponent, or inf, infinity or nan in
// any case. Out-of-range values are infinite rather than refused.
func parseRustF64(text string) (float64, bool) {
	if strings.ContainsAny(text, "xX_pP") {
		return 0, false
	}
	// Rust takes a sign before nan; strconv.ParseFloat does not.
	unsigned := text
	if unsigned != "" && (unsigned[0] == '+' || unsigned[0] == '-') {
		unsigned = unsigned[1:]
	}
	if strings.EqualFold(unsigned, "nan") {
		return math.NaN(), true
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		var numError *strconv.NumError
		if errors.As(err, &numError) && errors.Is(numError.Err, strconv.ErrRange) {
			return value, true
		}
		return 0, false
	}
	return value, true
}

// IsTypedUsageLimitCode recognizes an explicit provider code for an
// exhausted usage limit.
func (d *TurnDiagnostic) IsTypedUsageLimitCode() bool {
	if d.Code == nil {
		return false
	}
	switch *d.Code {
	case "usage_limit", "quota_exceeded", "provider.quota_exceeded",
		// Codex's `codexErrorInfo` for an exhausted plan (J-25).
		"usageLimitExceeded", "usage_limit_exceeded":
		return true
	}
	return false
}

// IsUsageLimit reports an exhausted account quota. Only apply to trusted
// provider failures, never arbitrary chat or tool text.
func (d *TurnDiagnostic) IsUsageLimit() bool {
	if d.IsTypedUsageLimitCode() {
		return true
	}
	// Typed non-account limits must never be reclassified from their prose.
	if d.Code != nil && *d.Code == "limit" {
		return false
	}
	message := strings.ToLower(d.Message)
	if !strings.Contains(message, "usage limit") && !strings.Contains(message, "usage-limit") &&
		!strings.Contains(message, "quota") {
		return false
	}
	for _, word := range []string{"exceeded", "exhausted", "reached", "used up"} {
		if strings.Contains(message, word) {
			return true
		}
	}
	return false
}

// IsRateLimit reports a provider rate limit. Only apply to trusted
// failed-turn diagnostics, never chat or tool text.
func (d *TurnDiagnostic) IsRateLimit() bool {
	// An explicit 429 wins even over a request or login category.
	if d.HTTPStatus != nil && *d.HTTPStatus == 429 {
		return true
	}
	if (d.Code != nil && (*d.Code == "request" || *d.Code == AuthFailureKind)) ||
		(d.HTTPStatus != nil && *d.HTTPStatus < 500) {
		return false
	}
	if d.Code != nil {
		switch *d.Code {
		case "limit", "rate_limit", "rate_limit_exceeded", "rateLimitExceeded",
			"too_many_requests", "tooManyRequests", "resource_exhausted", "RESOURCE_EXHAUSTED":
			return true
		}
	}
	if d.HTTPStatus == nil && !d.IsUsageLimit() {
		message := ASCIILowercase(d.Message)
		for _, phrase := range []string{
			"too many requests", "rate limit", "rate-limit", "ratelimit",
			"http 429", "status 429", "status: 429", "error 429", "code 429", "(429)",
			"throttl", "requests per minute", "tokens per minute",
			"concurrency limit", "concurrent request",
		} {
			if strings.Contains(message, phrase) {
				return true
			}
		}
	}
	return false
}

// IsOverload reports a provider overload or service error. Only apply to
// trusted failed-turn diagnostics, never chat or tool text.
func (d *TurnDiagnostic) IsOverload() bool {
	// An explicit overload status wins even over a request or login
	// category.
	if d.HTTPStatus != nil {
		switch *d.HTTPStatus {
		case 500, 502, 503, 504, 529:
			return true
		}
	}
	if (d.Code != nil && (*d.Code == "request" || *d.Code == AuthFailureKind)) ||
		(d.HTTPStatus != nil && *d.HTTPStatus < 500) {
		return false
	}
	if d.Code != nil {
		switch *d.Code {
		case "service", "overloaded", "overloaded_error", "capacity_exceeded", "server_overloaded":
			return true
		}
	}
	// Any status left here is 5xx.
	message := ASCIILowercase(d.Message)
	for _, phrase := range []string{
		"overloaded", "at capacity", "server is busy", "service unavailable",
		"http 529", "status 529", "status: 529", "http 503", "status 503", "status: 503",
	} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// SessionFailure is a failure record a bridge attaches under
// `_meta.jetbrains.air.sessionFailure` when the client lists `sessionFailure`
// among its AIR capabilities: on the prompt response of a turn that failed
// (whose stop reason still says `end_turn`), and on `session_info_update` for
// warnings and retries. Records that share an `id` are revisions of one
// notice.
type SessionFailure struct {
	ID string
	// Category is `connection`, `access`, `limit`, `request`, `service` or
	// `unknown`.
	Category string
	// Severity is `error` or `warning`; a record without one is an error.
	Severity string
	Title    string
	Details  *string
	// Actions is what the bridge says may help: `retry`, `login`,
	// `new_session`.
	Actions []string
}

// SessionFailureFromMeta reads the failure record from an ACP `_meta`
// object; a nil meta is an absent one.
func SessionFailureFromMeta(meta jsonvalue.Object) *SessionFailure {
	if meta == nil {
		return nil
	}
	record, ok := jvPointer(meta, "/jetbrains/air/sessionFailure")
	if !ok {
		return nil
	}
	text := func(key string) (string, bool) { return jvString(jvGet(record, key)) }
	title, ok := text("title")
	if !ok {
		return nil
	}
	failure := &SessionFailure{Title: title, Severity: "error", Actions: []string{}}
	failure.ID, _ = text("id")
	failure.Category, _ = text("category")
	if severity, ok := text("severity"); ok {
		failure.Severity = severity
	}
	if details, ok := text("details"); ok && strings.TrimSpace(details) != "" {
		failure.Details = &details
	}
	if actions, ok := jvGet(record, "actions"); ok {
		if list, isList := actions.([]any); isList {
			for _, action := range list {
				if name, isString := action.(string); isString {
					failure.Actions = append(failure.Actions, name)
				}
			}
		}
	}
	return failure
}

func (f *SessionFailure) IsError() bool { return f.Severity != "warning" }

// TurnDiagnosticFromSessionFailure is the diagnostic of a turn the bridge
// reported as failed with a typed record. Claude and Codex identify account
// quota as `limit` with no actions. Rate limits offer `retry`, budget/context
// limits `new_session`. Keep those limits distinct from quota even when their
// title mentions usage. A rejected login is `access`; credential sync reads
// its code.
//
// Codex often passes the provider's error body through as the title
// (`{"type":"error","error":{"message":...},"status":400}`); the diagnostic
// then takes the provider's sentence and status from it.
func TurnDiagnosticFromSessionFailure(failure *SessionFailure) TurnDiagnostic {
	code := failure.Category
	switch {
	case failure.Category == "limit" && len(failure.Actions) == 0:
		code = "usageLimitExceeded"
	case failure.Category == "access":
		code = AuthFailureKind
	case failure.Category == "":
		code = "session_failure"
	}
	diagnostic := TurnDiagnostic{Message: failure.Title, Code: &code}
	if body, err := jsonvalue.Parse([]byte(failure.Title)); err == nil {
		diagnostic.enrichRetryAfter(body)
		message, ok := jvPointer(body, "/error/message")
		if !ok {
			message, ok = jvGet(body, "message")
		}
		if text, isString := jvString(message, ok); isString {
			diagnostic.Message = text
		}
		// The status is read whenever the title is JSON, with or without a
		// message.
		diagnostic.HTTPStatus = nil
		if status, isU64 := jvUint64(jvGet(body, "status")); isU64 && status <= math.MaxUint16 {
			narrowed := uint16(status)
			diagnostic.HTTPStatus = &narrowed
		}
	}
	if failure.Details != nil {
		diagnostic.Message = diagnostic.Message + ": " + *failure.Details
	}
	return diagnostic
}

// AuthFailureKind is Codex's error kind for a rejected login, which
// credential sync matches.
const AuthFailureKind = "unauthorized"

// CodexErrorKind is the kind of error the Codex bridge names beside the
// JSON-RPC code, in either spelling its versions use: a string such as
// `usageLimitExceeded`, or an object whose single key is the kind.
func CodexErrorKind(data any) (string, bool) {
	info, ok := jvGet(data, "codexErrorInfo")
	if !ok {
		info, ok = jvGet(data, "codex_error_info")
	}
	if !ok {
		return "", false
	}
	switch kind := info.(type) {
	case string:
		return kind, true
	case jsonvalue.Object:
		if keys := kind.Keys(); len(keys) == 1 {
			return keys[0], true
		}
	}
	return "", false
}

// jvGet is serde_json's Value::get with a string key: the member of an
// object, or nothing for any other value.
func jvGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// jvPointer is serde_json's Value::pointer for object keys and array
// indexes.
func jvPointer(value any, pointer string) (any, bool) {
	if pointer == "" {
		return value, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch target := value.(type) {
		case jsonvalue.Object:
			next, ok := target.Get(token)
			if !ok {
				return nil, false
			}
			value = next
		case []any:
			// serde_json refuses a leading `+` and leading zeros.
			index, err := strconv.ParseUint(token, 10, 64)
			if err != nil || strings.HasPrefix(token, "+") ||
				(len(token) > 1 && token[0] == '0') || index >= uint64(len(target)) {
				return nil, false
			}
			value = target[index]
		default:
			return nil, false
		}
	}
	return value, true
}

// jvString is serde_json's Value::as_str of a lookup result.
func jvString(value any, ok bool) (string, bool) {
	if !ok {
		return "", false
	}
	text, isString := value.(string)
	return text, isString
}

// jvUint64 is serde_json's Value::as_u64 of a lookup result.
func jvUint64(value any, ok bool) (uint64, bool) {
	if !ok {
		return 0, false
	}
	switch number := value.(type) {
	case int64:
		return uint64(number), number >= 0
	case uint64:
		return number, true
	}
	return 0, false
}

// jvInt64 is serde_json's Value::as_i64 of a lookup result.
func jvInt64(value any, ok bool) (int64, bool) {
	if !ok {
		return 0, false
	}
	switch number := value.(type) {
	case int64:
		return number, true
	case uint64:
		return int64(number), number <= math.MaxInt64
	}
	return 0, false
}
