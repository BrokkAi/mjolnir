// Port of mj-client/src/http.rs.
//
// Typed access to the daemon's direct HTTP API.

package client

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// maxProofResponseBytes bounds the answer to an identity proof request.
const maxProofResponseBytes = 8 * 1024

// HttpProof is the daemon's answer to `GET /api/v1/prove`.
type HttpProof struct {
	Mac string `json:"mac"`
}

// decodeHTTPProof decodes a proof as serde does: `mac` is a required string.
func decodeHTTPProof(body []byte) (HttpProof, bool) {
	var decoded struct {
		Mac *string `json:"mac"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil || decoded.Mac == nil {
		return HttpProof{}, false
	}
	return HttpProof{Mac: *decoded.Mac}, true
}

// IsValidProofNonce reports whether nonce is 32 to 128 hexadecimal digits.
func IsValidProofNonce(nonce string) bool {
	if len(nonce) < 32 || len(nonce) > 128 {
		return false
	}
	for i := range len(nonce) {
		if !isASCIIHexDigit(nonce[i]) {
			return false
		}
	}
	return true
}

func isASCIIHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func proofNonce() (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate HTTP proof nonce: %w", err)
	}
	return core.LowerHex(random), nil
}

func encodeSegment(segment string) (string, error) {
	// The URL parser resolves dot segments even when percent-encoded.
	if segment == "" || segment == "." || segment == ".." {
		return "", errors.New("invalid API path segment")
	}
	return percentEncode(segment), nil
}

// percentEncode is value form-urlencoded with spaces as %20.
func percentEncode(value string) string {
	return strings.ReplaceAll(core.FormURLEncode(value), "+", "%20")
}

func proofMAC(token, nonce string) hash.Hash {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("mjolnir-http-api-identity-v1\x00"))
	mac.Write([]byte(nonce))
	return mac
}

// HTTPAPIProofHex is the daemon's proof that it holds token, over nonce.
func HTTPAPIProofHex(token, nonce string) string {
	return core.LowerHex(proofMAC(token, nonce).Sum(nil))
}

// VerifyHTTPAPIProof checks macHex, 64 hexadecimal digits, against the proof
// of token over nonce, in constant time.
func VerifyHTTPAPIProof(token, nonce, macHex string) bool {
	if len(macHex) != 64 {
		return false
	}
	for i := range len(macHex) {
		if !isASCIIHexDigit(macHex[i]) {
			return false
		}
	}
	decoded, err := hex.DecodeString(macHex)
	if err != nil {
		return false
	}
	return hmac.Equal(proofMAC(token, nonce).Sum(nil), decoded)
}

// HttpDaemonClient is an authenticated client of the daemon's direct HTTP
// API.
type HttpDaemonClient struct {
	// endpointMu guards endpoint and refreshing. Rust keeps the endpoint in
	// a tokio RwLock whose write guard is held across a refresh; here
	// refreshing stands for that guard, so a request reads the endpoint
	// only once no refresh is in flight, and waiting for it ends with the
	// request's context as dropping the Rust future does.
	endpointMu sync.Mutex
	endpoint   endpointState
	// refreshing is closed when the refresh in flight ends; nil when none
	// runs.
	refreshing     chan struct{}
	connector      *DaemonConnector
	allowReconnect bool
	http           *http.Client
	// localEndpoint reads the endpoint the local daemon publishes now; tests
	// replace it (Rust's #[cfg(test)] test_reconnect).
	localEndpoint func(ctx context.Context) (*endpointState, error)
}

type endpointState struct {
	baseURL                string
	token                  string
	instanceID             *string
	sharesClientFilesystem bool
	previousMetadata       *DaemonMetadata
	// sshLease keeps the process-private forward alive while this endpoint
	// is in use.
	sshLease   *SshLease
	generation uint64
}

func newEndpointState(baseURL, token string) endpointState {
	return endpointState{baseURL: strings.TrimRight(baseURL, "/"), token: token}
}

// resolveEndpointState is the HTTP endpoint of the daemon client is
// connected to, nil when it publishes none.
func resolveEndpointState(ctx context.Context, client *DaemonClient) (*endpointState, error) {
	identity, err := client.Identity(ctx)
	if err != nil {
		return nil, err
	}
	baseURL, token, ok, err := client.DirectAPIEndpoint(&identity)
	if err != nil || !ok {
		return nil, err
	}
	endpoint := newEndpointState(baseURL, token)
	instance := identity.InstanceID
	endpoint.instanceID = &instance
	endpoint.sharesClientFilesystem = client.SharesClientFilesystem(identity)
	metadata := client.metadata
	endpoint.previousMetadata = &metadata
	endpoint.sshLease = client.SSHLease()
	return &endpoint, nil
}

func (e *endpointState) url(path string) string {
	return e.baseURL + "/" + strings.TrimLeft(path, "/")
}

func (e *endpointState) authorize(request *http.Request) {
	request.Header.Set("Authorization", "Bearer "+e.token)
}

const missingEndpoint = "The daemon did not publish a loopback HTTP API endpoint. If it predates the loopback HTTP API, update and restart the daemon."

// ErrMissingAPIEndpoint reports that the daemon published no loopback HTTP
// API endpoint this client can reach, such as a daemon older than that API.
var ErrMissingAPIEndpoint = errors.New(missingEndpoint)

// HttpApiError is a non-success answer of the daemon's HTTP API.
type HttpApiError struct {
	Status        int
	Code          *string
	Message       string
	handoffHeader bool
}

// Error is Rust's Display: "HTTP <status>: <message>".
func (e *HttpApiError) Error() string {
	return fmt.Sprintf("HTTP %s: %s", httpStatusDisplay(e.Status), e.Message)
}

// IsHandoff reports whether the daemon refused because it is handing off to
// its replacement.
func (e *HttpApiError) IsHandoff() bool {
	return e.Status == http.StatusServiceUnavailable &&
		(e.handoffHeader || (e.Code != nil && *e.Code == "daemon_handoff"))
}

// httpStatusDisplay is the http crate's StatusCode Display: the code and its
// canonical reason.
func httpStatusDisplay(status int) string {
	reason := http.StatusText(status)
	if reason == "" {
		reason = "<unknown status code>"
	}
	return strconv.Itoa(status) + " " + reason
}

func httpApiErrorFromResponse(response *http.Response) (*HttpApiError, error) {
	handoffHeader := len(response.Header.Values("mj-handoff")) > 0 ||
		response.Header.Get("x-mj-upgrade") == "pending"
	body, err := io.ReadAll(response.Body)
	if err != nil {
		// reqwest reports a failed read of the error body as a
		// reqwest::Error, a failure of the transport.
		return nil, TransportError{Err: err}
	}
	var decoded struct {
		Error *string `json:"error"`
		Code  *string `json:"code"`
	}
	var message string
	var code *string
	if err := json.Unmarshal(body, &decoded); err == nil && decoded.Error != nil {
		message, code = *decoded.Error, decoded.Code
	} else if strings.TrimSpace(string(body)) == "" {
		message = httpStatusDisplay(response.StatusCode)
	} else {
		message = string(body)
	}
	return &HttpApiError{
		Status:        response.StatusCode,
		Code:          code,
		Message:       message,
		handoffHeader: handoffHeader,
	}, nil
}

// TransportError marks a failure reading a response body. With a failed
// send (net/http's *url.Error) it is what reqwest calls a reqwest::Error: the
// exchange failed, not the daemon's answer.
type TransportError struct{ Err error }

func (e TransportError) Error() string { return e.Err.Error() }
func (e TransportError) Unwrap() error { return e.Err }

// IsTransportError reports whether err's chain holds a transport failure,
// as Rust's `error.is::<reqwest::Error>()` does: a failed send or a failed
// read of an error body. A failed read or decode of a success body in
// httpJSON is not marked, where Rust's is a reqwest::Error; no caller asks
// this question of such a result.
func IsTransportError(err error) bool {
	var sent *url.Error
	var body TransportError
	return errors.As(err, &sent) || errors.As(err, &body)
}

// NewHttpDaemonClient builds a client of baseURL that sends token as its
// bearer credential: user agent `mj/<version>`, no proxy, no redirects. It
// never reconnects.
func NewHttpDaemonClient(baseURL, token string) (*HttpDaemonClient, error) {
	return httpDaemonClientWithEndpoint(newEndpointState(baseURL, token), nil, false), nil
}

func httpDaemonClientWithEndpoint(endpoint endpointState, connector *DaemonConnector, allowReconnect bool) *HttpDaemonClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &HttpDaemonClient{
		endpoint:       endpoint,
		connector:      connector,
		allowReconnect: allowReconnect,
		// Rust turns reqwest's retries off (retry::never()). net/http's
		// Transport replays a request on its own only when it reused an idle
		// connection and either wrote nothing of the request or the request
		// is a GET, HEAD, OPTIONS or TRACE (or carries an Idempotency-Key
		// header, which this client never sends), so it never replays a
		// mutation that may have reached the daemon.
		http: &http.Client{
			Transport: httpUserAgentTransport{inner: transport},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	client.localEndpoint = client.connectLocalEndpoint
	return client
}

// HttpDaemonClientFromDaemonClient connects to the HTTP API of the daemon
// client is connected to. It reconnects on an explicit handoff refusal.
func HttpDaemonClientFromDaemonClient(ctx context.Context, client *DaemonClient) (*HttpDaemonClient, error) {
	endpoint, err := resolveEndpointState(ctx, client)
	if err != nil {
		return nil, err
	}
	if endpoint == nil {
		return nil, ErrMissingAPIEndpoint
	}
	return httpDaemonClientWithEndpoint(*endpoint, client.Connector(), true), nil
}

// readEndpoint is the current endpoint, once no refresh is in flight.
func (c *HttpDaemonClient) readEndpoint(ctx context.Context) (endpointState, error) {
	for {
		c.endpointMu.Lock()
		refreshing := c.refreshing
		if refreshing == nil {
			endpoint := c.endpoint
			c.endpointMu.Unlock()
			return endpoint, nil
		}
		c.endpointMu.Unlock()
		select {
		case <-refreshing:
		case <-ctx.Done():
			return endpointState{}, ctx.Err()
		}
	}
}

func (c *HttpDaemonClient) InstanceID(ctx context.Context) (*string, error) {
	endpoint, err := c.readEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	return endpoint.instanceID, nil
}

func (c *HttpDaemonClient) SharesClientFilesystem(ctx context.Context) (bool, error) {
	endpoint, err := c.readEndpoint(ctx)
	if err != nil {
		return false, err
	}
	return endpoint.sharesClientFilesystem, nil
}

func (c *HttpDaemonClient) refreshDaemonEndpoint(ctx context.Context, stale *endpointState) (endpointState, error) {
	if c.connector != nil {
		if stale.previousMetadata == nil {
			return endpointState{}, errors.New("missing daemon metadata for HTTP reconnect")
		}
		client, err := c.connector.refresh(ctx, *stale.previousMetadata)
		if err != nil {
			return endpointState{}, err
		}
		defer client.Close()
		endpoint, err := resolveEndpointState(ctx, client)
		if err != nil {
			return endpointState{}, err
		}
		if endpoint == nil {
			return endpointState{}, ErrMissingAPIEndpoint
		}
		return *endpoint, nil
	}
	for {
		// Accept whichever endpoint is currently published, including the
		// original daemon if an abandoned handoff reopens admission after
		// its drain lapses. While it is still draining, the outer retry
		// loop receives another explicit handoff refusal and backs off.
		endpoint, err := c.localEndpoint(ctx)
		if err != nil {
			return endpointState{}, err
		}
		if endpoint != nil {
			return *endpoint, nil
		}
		if err := daemonSleep(ctx, 250*time.Millisecond); err != nil {
			return endpointState{}, err
		}
	}
}

// connectLocalEndpoint is the endpoint the local daemon publishes now, nil
// while none answers or the one that answers is shutting down.
func (c *HttpDaemonClient) connectLocalEndpoint(ctx context.Context) (*endpointState, error) {
	client, err := ConnectExisting(ctx)
	if err != nil {
		return nil, nil
	}
	defer client.Close()
	endpoint, err := resolveEndpointState(ctx, client)
	var refusal DaemonRefusal
	if errors.Is(err, DaemonTransportLost{}) ||
		(errors.As(err, &refusal) && strings.HasPrefix(refusal.Message, "daemon is shutting down;")) {
		return nil, nil
	}
	return endpoint, err
}

// refreshEndpoint replaces stale with the daemon's current endpoint. One
// refresh runs at a time; a caller whose endpoint another refresh already
// replaced takes that one.
func (c *HttpDaemonClient) refreshEndpoint(ctx context.Context, stale *endpointState) (endpointState, error) {
	if err := daemonSleep(ctx, 100*time.Millisecond); err != nil {
		return endpointState{}, err
	}
	for {
		c.endpointMu.Lock()
		if refreshing := c.refreshing; refreshing != nil {
			c.endpointMu.Unlock()
			select {
			case <-refreshing:
				continue
			case <-ctx.Done():
				return endpointState{}, ctx.Err()
			}
		}
		if c.endpoint.generation != stale.generation {
			endpoint := c.endpoint
			c.endpointMu.Unlock()
			return endpoint, nil
		}
		done := make(chan struct{})
		c.refreshing = done
		c.endpointMu.Unlock()
		replacement, err := c.refreshDaemonEndpoint(ctx, stale)
		c.endpointMu.Lock()
		if err == nil {
			replacement.generation = c.endpoint.generation + 1
			c.endpoint = replacement
		}
		endpoint := c.endpoint
		c.refreshing = nil
		close(done)
		c.endpointMu.Unlock()
		if err != nil {
			return endpointState{}, err
		}
		return endpoint, nil
	}
}

// httpRequest is one request as it is sent again after a handoff: its body
// is serialized once and its query encoded once.
type httpRequest struct {
	method      string
	path        string
	query       string
	body        []byte
	contentType string
	headers     http.Header
}

func (r *httpRequest) build(ctx context.Context, endpoint *endpointState) (*http.Request, error) {
	var body io.Reader
	if r.body != nil {
		body = bytes.NewReader(r.body)
	}
	request, err := http.NewRequestWithContext(ctx, r.method, endpoint.url(r.path), body)
	if err != nil {
		return nil, err
	}
	if r.query != "" {
		request.URL.RawQuery = r.query
	}
	for name, values := range r.headers {
		request.Header.Del(name)
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	if r.contentType != "" {
		request.Header.Set("Content-Type", r.contentType)
	}
	endpoint.authorize(request)
	if value, ok := sshAuthSockHeader(); ok {
		request.Header.Set(SSHAuthSockHeader, value)
	}
	SetAcceptLanguage(request)
	return request, nil
}

// SetAcceptLanguage states the language this process shows its person, so the
// daemon, which serves clients of several languages at once, words its
// refusals and notices in it. English, the daemon's own, needs no header.
func SetAcceptLanguage(request *http.Request) {
	if language := l10n.Active(); language != l10n.English {
		request.Header.Set("Accept-Language", string(language))
	}
}

// SSHAuthSockHeader carries the ssh-agent socket this client's login session
// is using, sent with every API request so a running daemon can reach an
// agent that started after it did. The daemon ignores a path that is not a
// live socket on its own host.
const SSHAuthSockHeader = "x-mj-ssh-auth-sock"

// sshAuthSockHeader is the header value for this process's agent socket, when
// it has one that can legally travel in a header. The daemon checks whether
// the path is live.
func sshAuthSockHeader() (string, bool) {
	value, ok := os.LookupEnv("SSH_AUTH_SOCK")
	if !ok || value == "" || !filepath.IsAbs(value) || !utf8.ValidString(value) {
		return "", false
	}
	// `HeaderValue::from_str`: every byte is visible or a tab, and never DEL.
	for index := 0; index < len(value); index++ {
		if b := value[index]; (b < 32 && b != '\t') || b == 127 {
			return "", false
		}
	}
	return value, true
}

// httpUserAgentTransport names this client on every request, as reqwest's
// `user_agent` does.
type httpUserAgentTransport struct {
	inner http.RoundTripper
}

func (t httpUserAgentTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Header.Get("User-Agent") == "" {
		request = request.Clone(request.Context())
		request.Header.Set("User-Agent", "mj/"+core.PackageVersion)
	}
	return t.inner.RoundTrip(request)
}

// httpSendOnce sends request once on client and turns a non-success answer
// into an HttpApiError.
func httpSendOnce(client *http.Client, request *http.Request) (*http.Response, error) {
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		defer response.Body.Close()
		failure, err := httpApiErrorFromResponse(response)
		if err != nil {
			return nil, err
		}
		return nil, failure
	}
	return response, nil
}

// SentTo records the daemon an HTTP request was last sent to, for a caller
// that must know it whether or not an answer comes. Each attempt records its
// daemon before it is sent, so a replay after a handoff refusal replaces the
// record. An attempt whose context has ended is neither recorded nor sent
// (net/http checks the context before it dials), so a caller that reads the
// record after cancelling the context sees every daemon that can receive the
// request.
type SentTo struct{ instanceID atomic.Pointer[string] }

type sentToKey struct{}

// WithSentTo is ctx with requests made under it recorded in sent.
func WithSentTo(ctx context.Context, sent *SentTo) context.Context {
	return context.WithValue(ctx, sentToKey{}, sent)
}

// InstanceID is the instance ID of the daemon the last attempt was sent to
// (DaemonIdentity.InstanceID), and "" when none was sent or the endpoint
// named no daemon.
func (s *SentTo) InstanceID() string {
	if id := s.instanceID.Load(); id != nil {
		return *id
	}
	return ""
}

// recordSentTo records endpoint's daemon for the attempt about to be sent
// under ctx. One whose context has ended is not sent.
func recordSentTo(ctx context.Context, endpoint *endpointState) {
	if ctx.Err() != nil {
		return
	}
	id := ""
	if endpoint.instanceID != nil {
		id = *endpoint.instanceID
	}
	storeSentTo(ctx, id)
}

// clearSentTo records that no daemon holds the request: the one it was sent
// to refused it for its handoff, and no replacement has been asked yet.
func clearSentTo(ctx context.Context) { storeSentTo(ctx, "") }

func storeSentTo(ctx context.Context, id string) {
	if sent, ok := ctx.Value(sentToKey{}).(*SentTo); ok {
		sent.instanceID.Store(&id)
	}
}

// send answers the successful response and the SSH lease of the endpoint
// that delivered it. With reconnect, an explicit handoff refusal refreshes
// the endpoint and sends the same request again.
func (c *HttpDaemonClient) send(ctx context.Context, spec *httpRequest, reconnect bool) (*http.Response, *SshLease, error) {
	endpoint, err := c.readEndpoint(ctx)
	if err != nil {
		return nil, nil, err
	}
	request, err := spec.build(ctx, &endpoint)
	if err != nil {
		return nil, nil, err
	}
	if !reconnect || !c.allowReconnect {
		response, err := c.sendAttempt(ctx, &endpoint, request)
		return response, endpoint.sshLease, err
	}
	for {
		response, err := c.sendAttempt(ctx, &endpoint, request)
		var failure *HttpApiError
		if !errors.As(err, &failure) || !failure.IsHandoff() {
			return response, endpoint.sshLease, err
		}
		// Only explicit non-admission permits replay. Keep the serialized
		// body and query from the original attempt.
		clearSentTo(ctx)
		if endpoint, err = c.refreshEndpoint(ctx, &endpoint); err != nil {
			return nil, nil, err
		}
		if request, err = spec.build(ctx, &endpoint); err != nil {
			return nil, nil, err
		}
	}
}

// sendAttempt sends request to endpoint once, recording the daemon it goes
// to (SentTo). An attempt that could not connect never reached that daemon,
// so it clears the record.
func (c *HttpDaemonClient) sendAttempt(ctx context.Context, endpoint *endpointState, request *http.Request) (*http.Response, error) {
	recordSentTo(ctx, endpoint)
	response, err := httpSendOnce(c.http, request)
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		clearSentTo(ctx)
	}
	return response, err
}

func httpJSON[T any](ctx context.Context, c *HttpDaemonClient, spec *httpRequest, reconnect bool) (T, error) {
	var decoded T
	// Keep the exact forward that delivered the response while reading its
	// body. Other calls may have already refreshed the client endpoint.
	response, lease, err := c.send(ctx, spec, reconnect)
	if err != nil {
		return decoded, err
	}
	defer runtime.KeepAlive(lease)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return decoded, err
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return decoded, err
	}
	return decoded, nil
}

// jsonBody is body serialized as the request's JSON.
func jsonBody(method, path string, body any) (*httpRequest, error) {
	encoded, err := core.SerdeJSON(body)
	if err != nil {
		return nil, err
	}
	return &httpRequest{method: method, path: path, body: encoded, contentType: "application/json"}, nil
}

// httpUnit is Rust's `()` as a reply: serde_json reads it only from null.
type httpUnit struct{}

func (*httpUnit) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) != "null" {
		return fmt.Errorf("invalid type: %s, expected unit", data)
	}
	return nil
}

// daemonBody decodes a reply as the daemon's TCP replies were decoded
// (wiretypes.DaemonDecodeValue), which fills sealed interfaces and collections of
// them.
type daemonBody[T any] struct{ value T }

func (v *daemonBody[T]) UnmarshalJSON(data []byte) error {
	return wiretypes.DaemonDecodeValue(data, &v.value)
}

func HttpGetJSON[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodGet, path: path}, true)
}

// HttpGetJSONQuery sends query as the URL's query string, its pairs in
// order and form-urlencoded, as reqwest's `query` writes them.
func HttpGetJSONQuery[T any](ctx context.Context, c *HttpDaemonClient, path string, query [][2]string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodGet, path: path, query: core.FormURLEncodePairs(query)}, true)
}

// httpGetJSONQueryOnce is HttpGetJSONQuery without a reconnect.
func httpGetJSONQueryOnce[T any](ctx context.Context, c *HttpDaemonClient, path string, query [][2]string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodGet, path: path, query: core.FormURLEncodePairs(query)}, false)
}

func HttpPostJSON[T any](ctx context.Context, c *HttpDaemonClient, path string, body any) (T, error) {
	spec, err := jsonBody(http.MethodPost, path, body)
	if err != nil {
		var zero T
		return zero, err
	}
	return httpJSON[T](ctx, c, spec, true)
}

func HttpPostEmpty[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodPost, path: path}, true)
}

// httpPostEmptyOnce is HttpPostEmpty without a reconnect.
func httpPostEmptyOnce[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodPost, path: path}, false)
}

// HttpPostEmptyQuery posts no body, with query as the URL's query string.
func HttpPostEmptyQuery[T any](ctx context.Context, c *HttpDaemonClient, path string, query [][2]string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodPost, path: path, query: core.FormURLEncodePairs(query)}, true)
}

func HttpPutJSON[T any](ctx context.Context, c *HttpDaemonClient, path string, body any) (T, error) {
	spec, err := jsonBody(http.MethodPut, path, body)
	if err != nil {
		var zero T
		return zero, err
	}
	return httpJSON[T](ctx, c, spec, true)
}

func HttpDeleteJSON[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	return httpJSON[T](ctx, c, &httpRequest{method: http.MethodDelete, path: path}, true)
}

// noContent sends spec and discards a successful answer's body.
func (c *HttpDaemonClient) noContent(ctx context.Context, spec *httpRequest, err error) error {
	if err != nil {
		return err
	}
	response, _, err := c.send(ctx, spec, true)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func (c *HttpDaemonClient) PostJSONNoContent(ctx context.Context, path string, body any) error {
	spec, err := jsonBody(http.MethodPost, path, body)
	return c.noContent(ctx, spec, err)
}

func (c *HttpDaemonClient) PostEmptyNoContent(ctx context.Context, path string) error {
	return c.noContent(ctx, &httpRequest{method: http.MethodPost, path: path}, nil)
}

func (c *HttpDaemonClient) PatchJSONNoContent(ctx context.Context, path string, body any) error {
	spec, err := jsonBody(http.MethodPatch, path, body)
	return c.noContent(ctx, spec, err)
}

func (c *HttpDaemonClient) PutJSONNoContent(ctx context.Context, path string, body any) error {
	spec, err := jsonBody(http.MethodPut, path, body)
	return c.noContent(ctx, spec, err)
}

func (c *HttpDaemonClient) DeleteNoContent(ctx context.Context, path string) error {
	return c.noContent(ctx, &httpRequest{method: http.MethodDelete, path: path}, nil)
}

// HttpPostBytes posts body with contentType and any further headers.
func HttpPostBytes[T any](
	ctx context.Context,
	c *HttpDaemonClient,
	path string,
	body []byte,
	contentType string,
	headers http.Header,
) (T, error) {
	if body == nil {
		body = []byte{}
	}
	return httpJSON[T](ctx, c, &httpRequest{
		method:      http.MethodPost,
		path:        path,
		body:        body,
		contentType: contentType,
		headers:     headers,
	}, true)
}

// GetStream returns the successful response for the caller to read. The
// response body keeps the SSH forward that delivered it alive until the
// stream is consumed. It never reconnects.
func (c *HttpDaemonClient) GetStream(ctx context.Context, path string) (*http.Response, error) {
	response, lease, err := c.send(ctx, &httpRequest{method: http.MethodGet, path: path}, false)
	if err != nil {
		return nil, err
	}
	if lease != nil {
		response.Body = leasedBody{ReadCloser: response.Body, lease: lease}
	}
	return response, nil
}

// leasedBody holds the SSH lease of the forward a stream arrives through
// (Rust keeps it in the response's extensions).
type leasedBody struct {
	io.ReadCloser
	lease *SshLease
}
