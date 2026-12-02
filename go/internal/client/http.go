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
	"net/http"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	baseURL                string
	token                  string
	instanceID             *string
	sharesClientFilesystem bool
	http                   *http.Client
	// sshLease keeps the process-private forward alive while this client
	// is reachable.
	sshLease *SshLease
}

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

func httpApiErrorFromResponse(response *http.Response) *HttpApiError {
	handoffHeader := len(response.Header.Values("mj-handoff")) > 0 ||
		response.Header.Get("x-mj-upgrade") == "pending"
	body, _ := io.ReadAll(response.Body)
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
	}
}

// NewHttpDaemonClient builds a client of baseURL that sends token as its
// bearer credential: user agent `mj/<version>`, no proxy, no redirects.
func NewHttpDaemonClient(baseURL, token string) (*HttpDaemonClient, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &HttpDaemonClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http: &http.Client{
			Transport: httpUserAgentTransport{inner: transport},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// HttpDaemonClientFromDaemonClient connects to the HTTP API of the daemon
// client is connected to.
func HttpDaemonClientFromDaemonClient(ctx context.Context, client *DaemonClient) (*HttpDaemonClient, error) {
	identity, err := client.Identity(ctx)
	if err != nil {
		return nil, err
	}
	baseURL, token, ok, err := client.DirectAPIEndpoint(&identity)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("The daemon did not publish a loopback HTTP API endpoint. If it predates the loopback HTTP API, update and restart the daemon.")
	}
	api, err := NewHttpDaemonClient(baseURL, token)
	if err != nil {
		return nil, err
	}
	api.sharesClientFilesystem = client.SharesClientFilesystem(identity)
	instance := identity.InstanceID
	api.instanceID = &instance
	api.sshLease = client.SSHLease()
	return api, nil
}

func (c *HttpDaemonClient) InstanceID() (string, bool) {
	if c.instanceID == nil {
		return "", false
	}
	return *c.instanceID, true
}

func (c *HttpDaemonClient) SharesClientFilesystem() bool { return c.sharesClientFilesystem }

func (c *HttpDaemonClient) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/"+strings.TrimLeft(path, "/"), body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	return request, nil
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

func (c *HttpDaemonClient) send(request *http.Request) (*http.Response, error) {
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		defer response.Body.Close()
		return nil, httpApiErrorFromResponse(response)
	}
	return response, nil
}

func httpDecodeJSON[T any](c *HttpDaemonClient, request *http.Request, err error) (T, error) {
	var decoded T
	if err != nil {
		return decoded, err
	}
	response, err := c.send(request)
	if err != nil {
		return decoded, err
	}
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

func (c *HttpDaemonClient) jsonRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	encoded, err := core.SerdeJSON(body)
	if err != nil {
		return nil, err
	}
	request, err := c.request(ctx, method, path, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	return request, nil
}

func HttpGetJSON[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	request, err := c.request(ctx, http.MethodGet, path, nil)
	return httpDecodeJSON[T](c, request, err)
}

// HttpGetJSONQuery sends query as the URL's query string, its pairs in
// order and form-urlencoded, as reqwest's `query` writes them.
func HttpGetJSONQuery[T any](ctx context.Context, c *HttpDaemonClient, path string, query [][2]string) (T, error) {
	request, err := c.request(ctx, http.MethodGet, path, nil)
	if err == nil {
		encoded := make([]string, len(query))
		for index, pair := range query {
			encoded[index] = httpFormURLEncode(pair[0]) + "=" + httpFormURLEncode(pair[1])
		}
		request.URL.RawQuery = strings.Join(encoded, "&")
	}
	return httpDecodeJSON[T](c, request, err)
}

// httpFormURLEncode is form_urlencoded::byte_serialize: unreserved bytes
// as they are, a space as `+`, every other byte percent-encoded.
func httpFormURLEncode(text string) string {
	var encoded strings.Builder
	for index := 0; index < len(text); index++ {
		switch b := text[index]; {
		case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9', b == '*', b == '-', b == '.', b == '_':
			encoded.WriteByte(b)
		case b == ' ':
			encoded.WriteByte('+')
		default:
			fmt.Fprintf(&encoded, "%%%02X", b)
		}
	}
	return encoded.String()
}

func HttpPostJSON[T any](ctx context.Context, c *HttpDaemonClient, path string, body any) (T, error) {
	request, err := c.jsonRequest(ctx, http.MethodPost, path, body)
	return httpDecodeJSON[T](c, request, err)
}

func HttpPostEmpty[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	request, err := c.request(ctx, http.MethodPost, path, nil)
	return httpDecodeJSON[T](c, request, err)
}

func HttpPutJSON[T any](ctx context.Context, c *HttpDaemonClient, path string, body any) (T, error) {
	request, err := c.jsonRequest(ctx, http.MethodPut, path, body)
	return httpDecodeJSON[T](c, request, err)
}

func HttpDeleteJSON[T any](ctx context.Context, c *HttpDaemonClient, path string) (T, error) {
	request, err := c.request(ctx, http.MethodDelete, path, nil)
	return httpDecodeJSON[T](c, request, err)
}

// httpNoContent sends request and discards a successful answer's body.
func (c *HttpDaemonClient) httpNoContent(request *http.Request, err error) error {
	if err != nil {
		return err
	}
	response, err := c.send(request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

func (c *HttpDaemonClient) PostJSONNoContent(ctx context.Context, path string, body any) error {
	return c.httpNoContent(c.jsonRequest(ctx, http.MethodPost, path, body))
}

func (c *HttpDaemonClient) PostEmptyNoContent(ctx context.Context, path string) error {
	return c.httpNoContent(c.request(ctx, http.MethodPost, path, nil))
}

func (c *HttpDaemonClient) PutJSONNoContent(ctx context.Context, path string, body any) error {
	return c.httpNoContent(c.jsonRequest(ctx, http.MethodPut, path, body))
}

func (c *HttpDaemonClient) DeleteNoContent(ctx context.Context, path string) error {
	return c.httpNoContent(c.request(ctx, http.MethodDelete, path, nil))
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
	request, err := c.request(ctx, http.MethodPost, path, bytes.NewReader(body))
	if err == nil {
		for name, values := range headers {
			request.Header.Del(name)
			for _, value := range values {
				request.Header.Add(name, value)
			}
		}
		request.Header.Set("Content-Type", contentType)
	}
	return httpDecodeJSON[T](c, request, err)
}

// GetStream returns the successful response for the caller to read. Keep
// this client reachable until the stream is consumed to retain its SSH
// forward.
func (c *HttpDaemonClient) GetStream(ctx context.Context, path string) (*http.Response, error) {
	request, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	return c.send(request)
}
