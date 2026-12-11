// Port of mj-server/src/server/auth.rs.
//
// The viewer's sign-in: the six-digit code, the signed session cookie and its
// renewal and revocation, and the constant-time comparison every credential
// check uses. The cookie value is `<viewer>.<expiry>.<hmac>` signed with
// HMAC-SHA256 under the persisted cookie key.

package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// recordCodeFailure counts a wrong viewer code against the guard.
func recordCodeFailure(state *serverState) {
	state.codeGuard.mu.Lock()
	defer state.codeGuard.mu.Unlock()
	state.codeGuard.guard.recordFailureAt(time.Now())
}

func codeLocked(state *serverState) bool {
	state.codeGuard.mu.Lock()
	defer state.codeGuard.mu.Unlock()
	return state.codeGuard.guard.lockedAt(time.Now())
}

func resetCodeFailures(state *serverState) {
	state.codeGuard.mu.Lock()
	defer state.codeGuard.mu.Unlock()
	state.codeGuard.guard = codeGuardState{}
}

// generateViewerCode is a random six-digit code.
func generateViewerCode() (string, error) {
	// Rejection sampling avoids modulo bias in the deliberately small code
	// space. Online attempts are separately rate-limited.
	const codeRange uint32 = 1_000_000
	const limit = math.MaxUint32 - (math.MaxUint32 % codeRange)
	for {
		var bytes [4]byte
		if _, err := rand.Read(bytes[:]); err != nil {
			return "", fmt.Errorf("generate Mjolnir viewer code: %w", err)
		}
		value := binary.LittleEndian.Uint32(bytes[:])
		if value < limit {
			return fmt.Sprintf("%06d", value%codeRange), nil
		}
	}
}

// deriveLoginToken is a stable credential with a signing purpose separate from
// session cookies.
func deriveLoginToken(key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("mjolnir:viewer-login-token:v1"))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// generateViewerID is a random name for one viewer, minted at unlock.
//
// The cookie used to sign only an expiry, which meant two phones unlocking in
// the same second received byte-identical cookies and one phone's cookie
// changed on every login. Nothing keyed to it could mean anything: a draft
// would have leaked between phones and vanished on re-login. This is the
// identity everything per-viewer hangs from.
func generateViewerID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("generate Mjolnir viewer id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(id[:]), nil
}

func signedCookieValue(key []byte, viewer string, expiry uint64) string {
	// The signed text separates its parts with a character the parts cannot
	// contain, so no two different pairs can produce the same signed text.
	canonical := fmt.Sprintf("%s|%d", viewer, expiry)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(canonical))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s.%d.%s", viewer, expiry, signature)
}

// viewerCookie is a verified cookie: the viewer it names and when it expires.
type viewerCookie struct {
	viewer string
	expiry uint64
}

// cookieRejection is the static reason a cookie was refused: `absent`,
// `malformed`, `bad_signature`, `expired` (and `revoked`, which the viewer
// revocation list adds).
type cookieRejection string

func (r cookieRejection) Error() string { return string(r) }

// validateCookie verifies a cookie value against the key and the clock. The
// error is a cookieRejection holding the static reason Rust returns.
func validateCookie(key []byte, value *string, now uint64) (viewerCookie, error) {
	if value == nil {
		return viewerCookie{}, cookieRejection("absent")
	}
	parts := strings.Split(*value, ".")
	if len(parts) != 3 {
		return viewerCookie{}, cookieRejection("malformed")
	}
	viewer := parts[0]
	expiry, ok := parseRustU64(parts[1])
	if !ok {
		return viewerCookie{}, cookieRejection("malformed")
	}
	expected := signedCookieValue(key, viewer, expiry)
	if !constantTimeEq([]byte(expected), []byte(*value)) {
		return viewerCookie{}, cookieRejection("bad_signature")
	}
	if now >= expiry {
		return viewerCookie{}, cookieRejection("expired")
	}
	return viewerCookie{viewer: viewer, expiry: expiry}, nil
}

// parseRustU64 is `str::parse::<u64>`: decimal digits, with an optional
// leading `+` (which strconv does not accept).
func parseRustU64(text string) (uint64, bool) {
	if rest, ok := strings.CutPrefix(text, "+"); ok {
		text = rest
	}
	if text == "" || text[0] == '+' {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 64)
	return value, err == nil
}

// requestCookie is the viewer cookie's value in the request headers, if any.
// Like `HeaderValue::to_str`, it reads only the first `Cookie` header and only
// visible ASCII.
func requestCookie(headers http.Header) *string {
	values := headers.Values("Cookie")
	if len(values) == 0 {
		return nil
	}
	header := values[0]
	for i := 0; i < len(header); i++ {
		if c := header[i]; c < 32 && c != '\t' || c > 126 {
			return nil
		}
	}
	return cookieValue(header, CookieName)
}

// authenticatedViewer is the viewer a request's cookie proves: not valid, or
// revoked, is an *apiError (401).
func authenticatedViewer(state *serverState, headers http.Header) (viewerCookie, error) {
	now := nowUnix()
	cookie, err := validateCookie(state.cookieKey, requestCookie(headers), now)
	if err == nil && state.viewerRevocations.contains(cookie.viewer, now) {
		err = cookieRejection("revoked")
	}
	if err != nil {
		slog.Debug("viewer session cookie rejected", "reason", err.Error())
		return viewerCookie{}, apiErrorUnauthorized()
	}
	return cookie, nil
}

// cookieRenewal is the sliding-expiry policy of one viewer: the lifetime to
// renew to, and whether the cookie persists (`Max-Age`) or ends with the
// browser session.
type cookieRenewal struct {
	ttl        time.Duration
	persistent bool
}

// renewalPolicy: only phone logins explicitly opt into sliding expiry. Legacy
// cookies have no signed policy marker, so retain their original expiry. Nil
// means no renewal.
func renewalPolicy(state *serverState, viewer string) *cookieRenewal {
	switch {
	case strings.HasPrefix(viewer, "session:"):
		return &cookieRenewal{ttl: ephemeralSessionTTL}
	case strings.HasPrefix(viewer, "phone:"):
		if state.sessionTTL == 0 {
			return &cookieRenewal{ttl: ephemeralSessionTTL}
		}
		return &cookieRenewal{ttl: state.sessionTTL, persistent: true}
	}
	return nil
}

// renewViewerResponse adds the renewed cookie to a response, unless the
// response already sets one.
func renewViewerResponse(state *serverState, cookie *viewerCookie, response *Response) error {
	now := nowUnix()
	if state.viewerRevocations.contains(cookie.viewer, now) ||
		cookie.expiry <= now ||
		renewalPolicy(state, cookie.viewer) == nil {
		return nil
	}
	renewed, err := viewerSessionCookie(state, cookie.viewer, now)
	if err != nil {
		return err
	}
	if len(response.Header.Values("Set-Cookie")) == 0 {
		response.Header.Set("Set-Cookie", renewed)
	}
	return nil
}

// viewerSessionCookie is the `Set-Cookie` value signing a viewer in.
func viewerSessionCookie(state *serverState, viewer string, now uint64) (string, error) {
	policy := renewalPolicy(state, viewer)
	if policy == nil {
		panic("new phone cookies carry a renewal policy")
	}
	validity := uint64(policy.ttl / time.Second)
	expiry := now + validity
	if expiry < now {
		expiry = math.MaxUint64
	}
	value := signedCookieValue(state.cookieKey, viewer, expiry)
	var maxAge *uint64
	if policy.persistent {
		maxAge = &validity
	}
	return sessionCookieHeader(value, maxAge, state.secureCookie)
}

// revokeViewer records the request's viewer as signed out, durably (the write
// runs off the request goroutine and finishes, and is reported, even when the
// caller goes away).
func revokeViewer(ctx context.Context, state *serverState, headers http.Header) error {
	now := nowUnix()
	cookie, err := validateCookie(state.cookieKey, requestCookie(headers), now)
	if err != nil {
		return nil
	}
	// Include any renewed response that was generated before this logout but
	// has not reached the browser yet, even if it used a newer cookie expiry.
	var renewalTTL time.Duration
	if policy := renewalPolicy(state, cookie.viewer); policy != nil {
		renewalTTL = policy.ttl
	}
	revocations := state.viewerRevocations
	done := make(chan error, 1)
	go func() {
		err := revocations.revoke(cookie.viewer, cookie.expiry, renewalTTL)
		if err != nil {
			// Report even if the HTTP caller disconnected while disk I/O ran.
			slog.Error("could not persist viewer logout", "error", err)
		}
		done <- err
	}()
	failed := newApiErrorf(http.StatusInternalServerError, "could not persist logout; retry")
	select {
	case err := <-done:
		if err != nil {
			return failed
		}
		return nil
	case <-ctx.Done():
		return failed
	}
}

// sessionCookieHeader is the `Set-Cookie` header text for a cookie value:
// `HttpOnly`, `SameSite=Strict`, `Path=/`, `Secure` when secure, and `Max-Age`
// when given.
func sessionCookieHeader(value string, maxAge *uint64, secure bool) (string, error) {
	header := fmt.Sprintf("%s=%s; Path=/; HttpOnly; SameSite=Strict", CookieName, value)
	if secure {
		header += "; Secure"
	}
	if maxAge != nil {
		header += fmt.Sprintf("; Max-Age=%d", *maxAge)
	}
	// `HeaderValue::from_str` refuses control characters other than tab.
	for i := 0; i < len(header); i++ {
		if c := header[i]; c < 32 && c != '\t' || c == 127 {
			return "", newApiError(http.StatusInternalServerError, "cookie creation failed") //l10n:ignore an in-process random-number failure, not something a person acts on; the log has the cause
		}
	}
	return header, nil
}

// clearCookieHeader is the `Set-Cookie` header text that removes the cookie.
func clearCookieHeader(secure bool) string {
	secureAttribute := ""
	if secure {
		secureAttribute = "; Secure"
	}
	return fmt.Sprintf("%s=; Path=/; HttpOnly; SameSite=Strict%s; Max-Age=0", CookieName, secureAttribute)
}

// viewerClientID is the stored-state key for the viewer making this request.
func viewerClientID(state *serverState, headers http.Header) *string {
	cookie, err := authenticatedViewer(state, headers)
	if err != nil {
		return nil
	}
	id := "phone:" + cookie.viewer
	return &id
}

// cookieValue is the value of the named cookie in a `Cookie` header, if
// present.
func cookieValue(header, name string) *string {
	for _, part := range strings.Split(header, ";") {
		cookieName, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && cookieName == name {
			return &value
		}
	}
	return nil
}

// constantTimeEq compares two credentials without leaking where they differ.
func constantTimeEq(left, right []byte) bool {
	return subtle.ConstantTimeCompare(left, right) == 1
}

// nowUnix is the current Unix time in seconds.
func nowUnix() uint64 {
	seconds := time.Now().Unix()
	if seconds < 0 {
		return math.MaxUint64
	}
	return uint64(seconds)
}
