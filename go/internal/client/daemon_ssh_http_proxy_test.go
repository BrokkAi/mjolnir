// Port of the tests in mj-client/src/daemon/ssh_http_proxy.rs.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	proxyTestRealToken = "fixture-remote-api-token"
	proxyTestProtected = "/api/v1/protected"
)

type proxyObservation struct {
	path              string
	authorization     []string
	containsRealToken bool
}

type proxyProvedKey struct{}

// proxyTestUpstream serves the daemon's side of the SSH forward on
// listener: the identity challenge, and, when authentic, the protected path.
// Each connection remembers whether it answered the challenge.
func proxyTestUpstream(t *testing.T, listener net.Listener, observed chan<- proxyObservation, authentic bool) *http.Server {
	server := &http.Server{
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, proxyProvedKey{}, &atomic.Bool{})
		},
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			proved := request.Context().Value(proxyProvedKey{}).(*atomic.Bool)
			path := request.URL.Path
			authorization := request.Header.Values("Authorization")
			contains := strings.Contains(request.RequestURI, proxyTestRealToken)
			for _, values := range request.Header {
				for _, value := range values {
					contains = contains || strings.Contains(value, proxyTestRealToken)
				}
			}
			observed <- proxyObservation{path: path, authorization: authorization, containsRealToken: contains}
			writer.Header().Set("Content-Type", "application/json")
			switch {
			case path == "/api/v1/prove":
				if len(authorization) != 0 {
					t.Errorf("the identity challenge carried a credential: %q", authorization)
				}
				if request.Host != "127.0.0.1" {
					t.Errorf("challenge host %q", request.Host)
				}
				nonce, found := strings.CutPrefix(request.URL.RawQuery, "nonce=")
				if !found || !IsValidProofNonce(nonce) {
					t.Errorf("challenge query %q", request.URL.RawQuery)
				}
				proved.Store(authentic)
				key := "wrong-key"
				if authentic {
					key = proxyTestRealToken
				}
				body, _ := json.Marshal(map[string]string{"mac": HTTPAPIProofHex(key, nonce)})
				_, _ = writer.Write(body)
			case authentic:
				if path != proxyTestProtected {
					t.Errorf("path %q", path)
				}
				if !proved.Load() {
					t.Errorf("request used a different upstream socket from the proof")
				}
				if len(authorization) == 1 && authorization[0] == "Bearer "+proxyTestRealToken {
					payload, err := io.ReadAll(request.Body)
					if err != nil {
						t.Errorf("read the payload: %v", err)
					}
					body, _ := json.Marshal(string(payload))
					_, _ = writer.Write(body)
				} else {
					if len(authorization) != 0 {
						t.Errorf("unexpected authorization %q", authorization)
					}
					writer.WriteHeader(http.StatusUnauthorized)
				}
			default:
				t.Errorf("imposter received a request other than the identity challenge: %s", path)
				writer.WriteHeader(http.StatusTeapot)
			}
		}),
	}
	go func() { _ = server.Serve(listener) }()
	return server
}

func TestSshHTTPProxyStreamsAndRejectsReboundImposterBeforeSendingBearer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := netip.MustParseAddrPort(listener.Addr().String())
	observed := make(chan proxyObservation, 64)
	real := proxyTestUpstream(t, listener, observed, true)
	proxy, err := startSshHTTPProxy(address, proxyTestRealToken)
	if err != nil {
		t.Fatal(err)
	}
	var stopOnce sync.Once
	defer stopOnce.Do(proxy.stop)
	url, localToken := proxy.endpoint()
	if localToken == proxyTestRealToken {
		t.Fatal("the proxy hands out the remote token")
	}
	typed, err := NewHttpDaemonClient(url, localToken)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	plain := &http.Client{Transport: transport}
	protectedURL := url + proxyTestProtected
	next := func() proxyObservation {
		t.Helper()
		select {
		case observation := <-observed:
			return observation
		case <-ctx.Done():
			t.Fatal("no upstream request")
			return proxyObservation{}
		}
	}
	empty := func(message string) {
		t.Helper()
		select {
		case observation := <-observed:
			t.Fatalf("%s: %+v", message, observation)
		default:
		}
	}
	get := func(authorization []string) int {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, protectedURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range authorization {
			request.Header.Add("Authorization", value)
		}
		response, err := plain.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response.StatusCode
	}

	if status := get([]string{"Bearer bad-token"}); status != http.StatusUnauthorized {
		t.Fatalf("a wrong token got %d", status)
	}
	if status := get([]string{"Bearer " + localToken, "Bearer " + localToken}); status != http.StatusUnauthorized {
		t.Fatalf("duplicate authorization got %d", status)
	}
	empty("invalid local auth reached upstream")

	if status := get(nil); status != http.StatusUnauthorized {
		t.Fatalf("an anonymous request got %d", status)
	}
	proof := next()
	if proof.path != "/api/v1/prove" || proof.containsRealToken {
		t.Fatalf("proof %+v", proof)
	}
	anonymous := next()
	if anonymous.path != proxyTestProtected || len(anonymous.authorization) != 0 || anonymous.containsRealToken {
		t.Fatalf("anonymous %+v", anonymous)
	}

	payload := strings.Repeat("streamed payload ", 8*1024)
	for range 2 {
		echoed, err := HttpPostBytes[string](ctx, typed, proxyTestProtected, []byte(payload), "application/octet-stream", nil)
		if err != nil {
			t.Fatal(err)
		}
		if echoed != payload {
			t.Fatalf("echoed %d bytes, sent %d", len(echoed), len(payload))
		}
	}
	proof = next()
	if proof.path != "/api/v1/prove" || proof.containsRealToken {
		t.Fatalf("proof %+v", proof)
	}
	for range 2 {
		authenticated := next()
		if authenticated.path != proxyTestProtected || len(authenticated.authorization) != 1 ||
			authenticated.authorization[0] != "Bearer "+proxyTestRealToken {
			t.Fatalf("authenticated %+v", authenticated)
		}
	}
	empty("the proven connection was not reused")

	if err := real.Close(); err != nil {
		t.Fatal(err)
	}
	imposterListener, err := net.Listen("tcp", address.String())
	if err != nil {
		t.Fatal(err)
	}
	imposter := proxyTestUpstream(t, imposterListener, observed, false)
	fresh, err := NewHttpDaemonClient(url, localToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range []*HttpDaemonClient{typed, fresh} {
		_, err := HttpGetJSON[string](ctx, client, proxyTestProtected)
		var failure *HttpApiError
		if !errors.As(err, &failure) || failure.Status != http.StatusBadGateway {
			t.Fatalf("error %v, want 502", err)
		}
	}
	if err := imposter.Close(); err != nil {
		t.Fatal(err)
	}
	count := 0
	for {
		select {
		case request := <-observed:
			if request.path != "/api/v1/prove" || len(request.authorization) != 0 || request.containsRealToken {
				t.Fatalf("the imposter saw %+v", request)
			}
			count++
			continue
		default:
		}
		break
	}
	if count == 0 {
		t.Fatal("the impersonation fixture never received a proof challenge")
	}
	stopOnce.Do(proxy.stop)
}
