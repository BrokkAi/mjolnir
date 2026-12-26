// Tests of the router and extractors in server_http_support.go, which have no
// Rust counterpart: they pin the answers axum gives and every handler's
// clients read (the empty 404, the 405 with `allow`, the plain-text extractor
// rejections, the JSON 413 of a named body limit, layer order and the
// compression negotiation).

package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func echoHandler(label string) Handler {
	return func(_ context.Context, _ *serverState, r *http.Request) (*Response, error) {
		return TextResponse(http.StatusOK, label+" "+r.PathValue("id")+" "+r.PathValue("path")), nil
	}
}

func TestRouterMatchesLikeAxum(t *testing.T) {
	handler := NewRouter().
		Route(http.MethodGet, "/workspaces/drafts", echoHandler("drafts")).
		Route(http.MethodGet, "/workspaces/{id}", echoHandler("workspace")).
		Route(http.MethodPost, "/workspaces/{id}", echoHandler("created")).
		Route(http.MethodGet, "/assets/{*path}", echoHandler("asset")).
		Route(http.MethodGet, "/", echoHandler("root")).
		Serve(&serverState{})
	for _, check := range []struct {
		method, target string
		status         int
		body, allow    string
	}{
		// A literal beats a parameter, and the parameter is percent-decoded.
		{http.MethodGet, "/workspaces/drafts", 200, "drafts  ", ""},
		{http.MethodGet, "/workspaces/a%20b", 200, "workspace a b ", ""},
		{http.MethodGet, "/workspaces/a%2Fb", 200, "workspace a/b ", ""},
		{http.MethodGet, "/assets/one/two.js", 200, "asset  one/two.js", ""},
		{http.MethodGet, "/", 200, "root  ", ""},
		// Nothing is cleaned or redirected: an unknown path is the empty 404.
		{http.MethodGet, "/workspaces/", 404, "", ""},
		{http.MethodGet, "/assets/", 404, "", ""},
		{http.MethodGet, "//workspaces/x", 404, "", ""},
		{http.MethodGet, "/nothing", 404, "", ""},
		// A known path with another method is the empty 405 naming its methods.
		{http.MethodDelete, "/workspaces/x", 405, "", "GET,HEAD,POST"},
		{http.MethodPut, "/", 405, "", "GET,HEAD"},
		// A HEAD request is answered by the GET route without its body.
		{http.MethodHead, "/workspaces/x", 200, "", ""},
	} {
		response := request(handler, check.method, check.target, nil, "")
		if response.Code != check.status || response.Body.String() != check.body || response.Header().Get("Allow") != check.allow {
			t.Errorf("%s %s = %d %q allow %q, want %d %q allow %q", check.method, check.target,
				response.Code, response.Body.String(), response.Header().Get("Allow"), check.status, check.body, check.allow)
		}
	}
}

func TestRouterLayersWrapRoutesFromTheInnermostAndSplitRouteLayersFromLayers(t *testing.T) {
	var order []string
	mark := func(name string) Middleware {
		return func(_ *serverState, r *http.Request, next Next) (*Response, error) {
			order = append(order, name+" in")
			response := next(r)
			order = append(order, name+" out")
			response.Header.Add("X-Layers", name)
			return response, nil
		}
	}
	handler := NewRouter().
		Route(http.MethodGet, "/a", echoHandler("a"), mark("method")).
		RouteLayer(mark("route")).
		Layer(mark("router")).
		Route(http.MethodGet, "/b", echoHandler("b")).
		Serve(&serverState{})

	response := request(handler, http.MethodGet, "/a", nil, "")
	if got := strings.Join(response.Header().Values("X-Layers"), ","); got != "method,route,router" {
		t.Fatalf("layers answered %q, want method,route,router", got)
	}
	if got := strings.Join(order, "|"); got != "router in|route in|method in|method out|route out|router out" {
		t.Fatalf("layer order = %s", got)
	}
	// The 404 passes through Layer's layers only. The 405 of /a passes through
	// every layer of its path, RouteLayer's included: axum's Router::route_layer
	// wraps each path's method router with its fallback, which is why the Rust
	// daemon answers a wrong method without credentials with 401 and not 405.
	// /b was added after the layers, so it has none.
	order = nil
	if code := request(handler, http.MethodGet, "/missing", nil, "").Code; code != 404 || strings.Join(order, "|") != "router in|router out" {
		t.Fatalf("404 = %d through %v", code, order)
	}
	order = nil
	if code := request(handler, http.MethodPost, "/a", nil, "").Code; code != 405 || strings.Join(order, "|") != "router in|route in|method in|method out|route out|router out" {
		t.Fatalf("405 = %d through %v", code, order)
	}
	order = nil
	if got := request(handler, http.MethodGet, "/b", nil, "").Header().Get("X-Layers"); got != "" || len(order) != 0 {
		t.Fatalf("/b carried layers %q %v", got, order)
	}
}

func TestExtractorsRefuseAsAxumDoesBeforeTheHandlerRuns(t *testing.T) {
	type body struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	handler := NewRouter().
		Route(http.MethodPost, "/json", func(_ context.Context, _ *serverState, r *http.Request) (*Response, error) {
			decoded, err := ExtractJSON[body](r, true)
			if err != nil {
				return nil, err
			}
			return JSONResponse(http.StatusOK, decoded), nil
		}, namedBodyLimit(64)).
		Serve(&serverState{})
	for _, check := range []struct {
		contentType, body string
		status            int
		text              string
	}{
		{"application/json", `{"key":"a","value":"b"}`, 200, `{"key":"a","value":"b"}`},
		{"application/vnd.mj+json; charset=utf-8", `{"key":"a","value":"b"}`, 200, `{"key":"a","value":"b"}`},
		{"", `{"key":"a","value":"b"}`, 415, "Expected request with `Content-Type: application/json`"},
		{"text/plain", `{"key":"a","value":"b"}`, 415, "Expected request with `Content-Type: application/json`"},
		{"application/json", `{"key":`, 400, "Failed to parse the request body as JSON: EOF while parsing a value at line 1 column 7"},
		{"application/json", `{"key":"a"}`, 422, "Failed to deserialize the JSON body into the target type: missing field `value`"},
		{"application/json", `{"key":"a","value":"b","x":1}`, 422, "Failed to deserialize the JSON body into the target type: unknown field `x`, expected `key` or `value`"},
		// The named limit's refusal is the JSON the API's callers read.
		{"application/json", `{"key":"` + strings.Repeat("a", 64) + `","value":"b"}`, 413, `{"error":"the request body is larger than this request accepts (64 bytes)"}`},
	} {
		response := request(handler, http.MethodPost, "/json", map[string]string{"Content-Type": check.contentType}, check.body)
		if response.Code != check.status || response.Body.String() != check.text {
			t.Errorf("%q %q = %d %q, want %d %q", check.contentType, check.body, response.Code, response.Body.String(), check.status, check.text)
		}
	}
}

func TestQueryExtractionFollowsSerdeUrlencoded(t *testing.T) {
	type query struct {
		Workspace *string `json:"workspace_id"`
		All       bool    `json:"all" serde:"default"`
		Count     uint64  `json:"count"`
	}
	handler := NewRouter().
		Route(http.MethodGet, "/q", func(_ context.Context, _ *serverState, r *http.Request) (*Response, error) {
			decoded, err := ExtractQuery[query](r, true)
			if err != nil {
				return nil, err
			}
			return JSONResponse(http.StatusOK, decoded), nil
		}).
		Serve(&serverState{})
	for _, check := range []struct {
		target string
		status int
		text   string
	}{
		{"/q?count=3&workspace_id=a%20b+c&all=true", 200, `{"workspace_id":"a b c","all":true,"count":3}`},
		{"/q?count=3", 200, `{"workspace_id":null,"all":false,"count":3}`},
		{"/q?all=true", 400, "Failed to deserialize query string: missing field `count`"},
		{"/q?count=3&count=4", 400, "Failed to deserialize query string: duplicate field `count`"},
		{"/q?count=-1", 400, "Failed to deserialize query string: count: invalid digit found in string"},
		{"/q?count=3&all=yes", 400, "Failed to deserialize query string: all: provided string was not `true` or `false`"},
		{"/q?count=3&x=1", 400, "Failed to deserialize query string: x: unknown field `x`, expected one of `workspace_id`, `all`, `count`"},
	} {
		response := request(handler, http.MethodGet, check.target, nil, "")
		if response.Code != check.status || response.Body.String() != check.text {
			t.Errorf("%s = %d %q, want %d %q", check.target, response.Code, response.Body.String(), check.status, check.text)
		}
	}
}

func TestErrorsRenderAsTheirOwnResponse(t *testing.T) {
	code := "some_code"
	for _, check := range []struct {
		err    error
		status int
		body   string
	}{
		{apiErrorBadRequest("nope").withCode(&code), 400, `{"error":"nope","code":"some_code"}`},
		{ApiFailureConflict("busy"), 409, `{"error":"busy"}`},
		{core.RefusalUnusablef("gone").Final(), 400, `{"error":"gone","final":true}`},
		{errors.New("disk on fire"), 500, `{"error":"disk on fire"}`},
		{&Rejection{Status: 422, Message: "bad"}, 422, "bad"},
	} {
		response := ErrorResponse(context.Background(), check.err)
		body, _ := io.ReadAll(response.Body)
		if response.Status != check.status || string(body) != check.body {
			t.Errorf("%v = %d %q, want %d %q", check.err, response.Status, body, check.status, check.body)
		}
	}
	handoff := ErrorResponse(context.Background(), ApiFailureHandoff())
	if handoff.Status != 503 || handoff.Header.Get("Retry-After") != "1" || handoff.Header.Get(UpgradeHeader) != "pending" {
		t.Errorf("handoff = %d %v", handoff.Status, handoff.Header)
	}
	if got := ApiFailureConflict("busy").Error(); got != "409 Conflict: busy" {
		t.Errorf("Display = %q", got)
	}
	if got := NewApiFailure(413, "big").Error(); got != "413 Payload Too Large: big" {
		t.Errorf("Display = %q", got)
	}
}

func TestCompressionNegotiatesGzipAndBrotliAndSkipsWhatTowerHttpSkips(t *testing.T) {
	text := strings.Repeat("compress me ", 100)
	handler := NewRouter().
		Route(http.MethodGet, "/text", func(context.Context, *serverState, *http.Request) (*Response, error) {
			return TextResponse(http.StatusOK, text), nil
		}).
		Route(http.MethodGet, "/small", func(context.Context, *serverState, *http.Request) (*Response, error) {
			return TextResponse(http.StatusOK, "tiny"), nil
		}).
		Route(http.MethodGet, "/image", func(context.Context, *serverState, *http.Request) (*Response, error) {
			return BytesResponse(http.StatusOK, "image/png", []byte(text)), nil
		}).
		Layer(compressionLayer).
		Serve(&serverState{})

	for _, encoding := range []string{"gzip", "br"} {
		response := request(handler, http.MethodGet, "/text", map[string]string{"Accept-Encoding": encoding}, "")
		if got := response.Header().Get("Content-Encoding"); got != encoding {
			t.Fatalf("%s: content-encoding = %q", encoding, got)
		}
		if !strings.Contains(strings.ToLower(response.Header().Get("Vary")), "accept-encoding") {
			t.Fatalf("%s: vary = %q", encoding, response.Header().Get("Vary"))
		}
		var reader io.Reader
		if encoding == "gzip" {
			unzipped, err := gzip.NewReader(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			reader = unzipped
		} else {
			reader = brotli.NewReader(response.Body)
		}
		compressedLength := response.Body.Len()
		decoded, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(decoded, []byte(text)) {
			t.Fatalf("%s: decoded %d bytes, err %v", encoding, len(decoded), err)
		}
		if compressedLength >= len(text) {
			t.Fatalf("%s did not reduce the body", encoding)
		}
	}
	// A tie between gzip and br goes to br; a refused encoding is not used.
	if got := request(handler, http.MethodGet, "/text", map[string]string{"Accept-Encoding": "gzip, br"}, "").Header().Get("Content-Encoding"); got != "br" {
		t.Fatalf("gzip, br chose %q", got)
	}
	if got := request(handler, http.MethodGet, "/text", map[string]string{"Accept-Encoding": "br;q=0, gzip;q=0.5"}, "").Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("br;q=0, gzip;q=0.5 chose %q", got)
	}
	// No encoding asked, a body under 32 bytes, and an image stay as they are.
	for _, check := range []struct{ path, accept string }{{"/text", ""}, {"/small", "gzip"}, {"/image", "gzip"}} {
		response := request(handler, http.MethodGet, check.path, map[string]string{"Accept-Encoding": check.accept}, "")
		if response.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%s was encoded %q", check.path, response.Header().Get("Content-Encoding"))
		}
	}
}
