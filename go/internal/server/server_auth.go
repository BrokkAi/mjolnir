// Port of mj-server/src/server/auth.rs.
//
// The viewer's sign-in: the six-digit code, the signed session cookie and its
// renewal and revocation, and the constant-time comparison every credential
// check uses. The cookie value is `<viewer>.<expiry>.<hmac>` signed with
// HMAC-SHA256 under the persisted cookie key.

package server

import (
	"context"
	"net/http"
	"time"
)

// recordCodeFailure counts a wrong viewer code against the guard.
func recordCodeFailure(state *serverState) {
	panic("unported: mj-server/src/server/auth.rs record_code_failure")
}

func codeLocked(state *serverState) bool {
	panic("unported: mj-server/src/server/auth.rs code_locked")
}

func resetCodeFailures(state *serverState) {
	panic("unported: mj-server/src/server/auth.rs reset_code_failures")
}

// generateViewerCode is a random six-digit code.
func generateViewerCode() (string, error) {
	panic("unported: mj-server/src/server/auth.rs generate_viewer_code")
}

// deriveLoginToken is a stable credential with a signing purpose separate from
// session cookies.
func deriveLoginToken(key []byte) string {
	panic("unported: mj-server/src/server/auth.rs derive_login_token")
}

// generateViewerID is a random name for one viewer, minted at unlock.
//
// The cookie used to sign only an expiry, which meant two phones unlocking in
// the same second received byte-identical cookies and one phone's cookie
// changed on every login. Nothing keyed to it could mean anything: a draft
// would have leaked between phones and vanished on re-login. This is the
// identity everything per-viewer hangs from.
func generateViewerID() (string, error) {
	panic("unported: mj-server/src/server/auth.rs generate_viewer_id")
}

func signedCookieValue(key []byte, viewer string, expiry uint64) string {
	panic("unported: mj-server/src/server/auth.rs signed_cookie_value")
}

// viewerCookie is a verified cookie: the viewer it names and when it expires.
type viewerCookie struct {
	viewer string
	expiry uint64
}

// validateCookie verifies a cookie value against the key and the clock. The
// error text is the static reason Rust returns.
func validateCookie(key []byte, value *string, now uint64) (viewerCookie, error) {
	panic("unported: mj-server/src/server/auth.rs validate_cookie")
}

// requestCookie is the viewer cookie's value in the request headers, if any.
func requestCookie(headers http.Header) *string {
	panic("unported: mj-server/src/server/auth.rs request_cookie")
}

// authenticatedViewer is the viewer a request's cookie proves: not valid, or
// revoked, is an *apiError (401).
func authenticatedViewer(state *serverState, headers http.Header) (viewerCookie, error) {
	panic("unported: mj-server/src/server/auth.rs authenticated_viewer")
}

// cookieRenewal is the sliding-expiry policy of one viewer: the lifetime to
// renew to, and whether the cookie is ephemeral.
type cookieRenewal struct {
	ttl       time.Duration
	ephemeral bool
}

// renewalPolicy: only phone logins explicitly opt into sliding expiry. Legacy
// cookies have no signed policy marker, so retain their original expiry. Nil
// means no renewal.
func renewalPolicy(state *serverState, viewer string) *cookieRenewal {
	panic("unported: mj-server/src/server/auth.rs renewal_policy")
}

// renewViewerResponse adds the renewed cookie to a response.
func renewViewerResponse(state *serverState, cookie *viewerCookie, response *Response) error {
	panic("unported: mj-server/src/server/auth.rs renew_viewer_response")
}

// viewerSessionCookie is the `Set-Cookie` value signing a viewer in.
func viewerSessionCookie(state *serverState, viewer string, now uint64) (string, error) {
	panic("unported: mj-server/src/server/auth.rs viewer_session_cookie")
}

// revokeViewer records the request's viewer as signed out, durably (the write
// runs off the request goroutine).
func revokeViewer(ctx context.Context, state *serverState, headers http.Header) error {
	panic("unported: mj-server/src/server/auth.rs revoke_viewer")
}

// sessionCookieHeader is the `Set-Cookie` header text for a cookie value:
// `HttpOnly`, `SameSite=Strict`, `Path=/`, `Secure` when secure, and `Max-Age`
// when given.
func sessionCookieHeader(value string, maxAge *uint64, secure bool) (string, error) {
	panic("unported: mj-server/src/server/auth.rs session_cookie_header")
}

// clearCookieHeader is the `Set-Cookie` header text that removes the cookie.
func clearCookieHeader(secure bool) string {
	panic("unported: mj-server/src/server/auth.rs clear_cookie_header")
}

// viewerClientID is the stored-state key for the viewer making this request.
func viewerClientID(state *serverState, headers http.Header) *string {
	panic("unported: mj-server/src/server/auth.rs viewer_client_id")
}

// cookieValue is the value of the named cookie in a `Cookie` header, if
// present.
func cookieValue(header, name string) *string {
	panic("unported: mj-server/src/server/auth.rs cookie_value")
}

// constantTimeEq compares two credentials without leaking where they differ.
func constantTimeEq(left, right []byte) bool {
	panic("unported: mj-server/src/server/auth.rs constant_time_eq")
}

// nowUnix is the current Unix time in seconds.
func nowUnix() uint64 {
	panic("unported: mj-server/src/server/auth.rs now_unix")
}
