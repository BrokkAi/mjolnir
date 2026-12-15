// Port of mj-server/src/server/assets.rs and mj-server/build.rs.
//
// The pre-built web application is checked in under data/web/dist, where the
// build in web/ writes it and //go:embed reaches it. Rust's build script
// generated `AssetCache`, `EmbeddedAsset`, `EMBEDDED_ASSETS` and
// `lookup_asset` from that directory (walked in sorted order, keyed by
// absolute URL path, content type from the extension, cache policy from the
// path); Go builds the same table at start from the embedded files. Rust
// failed the build when `index.html` was missing; Go does at start.

package server

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
)

//go:embed all:data/web/dist
var webDist embed.FS

// webDistRoot is where webDist keeps the application.
const webDistRoot = "data/web/dist"

// assetCache is how long a browser may hold each embedded asset.
type assetCache int

const (
	assetCacheImmutable assetCache = iota
	assetCacheNoCache
	assetCacheNoStore
)

// embeddedAsset is one file from the web distribution, keyed by its absolute
// URL path.
type embeddedAsset struct {
	path        string
	contentType string
	cache       assetCache
	body        []byte
}

// embeddedAssets is the table of every embedded file, sorted by path. It is
// built once, from webDist, by loadEmbeddedAssets.
var embeddedAssets = sync.OnceValue(loadEmbeddedAssets)

// loadEmbeddedAssets walks webDist in sorted order and builds the table
// build.rs generates. It panics when `index.html` is missing, as the Rust
// build fails.
func loadEmbeddedAssets() []embeddedAsset {
	var files []string
	err := fs.WalkDir(webDist, webDistRoot, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			files = append(files, strings.TrimPrefix(name, webDistRoot+"/"))
		}
		return nil
	})
	if err != nil {
		panic("cannot read the embedded web application: " + err.Error())
	}
	sort.Strings(files)
	if !slices.Contains(files, "index.html") {
		panic("data/web/dist/index.html is missing: build the web application first (cd web && npm run build)")
	}
	assets := make([]embeddedAsset, 0, len(files))
	for _, file := range files {
		body, err := webDist.ReadFile(webDistRoot + "/" + file)
		if err != nil {
			panic("cannot read the embedded web asset " + file + ": " + err.Error())
		}
		urlPath := "/" + file
		assets = append(assets, embeddedAsset{
			path:        urlPath,
			contentType: assetContentType(file),
			cache:       assetCachePolicy(urlPath),
			body:        body,
		})
	}
	return assets
}

// lookupAsset is the embedded asset served at path (`/assets/index-....js`),
// if the build that produced this binary shipped one.
func lookupAsset(urlPath string) *embeddedAsset {
	for _, asset := range embeddedAssets() {
		if asset.path == urlPath {
			return &asset
		}
	}
	return nil
}

// assetContentType is the content type served for a file name, by extension.
func assetContentType(file string) string {
	switch strings.TrimPrefix(path.Ext(file), ".") {
	case "html":
		return "text/html; charset=utf-8"
	case "js", "mjs":
		return "text/javascript; charset=utf-8"
	case "css":
		return "text/css; charset=utf-8"
	case "svg":
		return "image/svg+xml"
	case "png":
		return "image/png"
	case "woff2":
		return "font/woff2"
	case "webmanifest":
		return "application/manifest+json"
	case "json":
		return "application/json"
	case "ico":
		return "image/x-icon"
	}
	return "application/octet-stream"
}

// assetCachePolicy: Vite content-hashes everything under `/assets/`, so those
// files are immutable forever. The service worker is the one asset that can
// never be fixed by a later upgrade, so it is never stored. Everything else
// (the HTML shell, icons, the manifest) revalidates: `no-cache` means "ask
// first", so an upgraded application is picked up on the next load while an
// unchanged one costs one conditional request.
func assetCachePolicy(urlPath string) assetCache {
	switch {
	case strings.HasPrefix(urlPath, "/assets/"):
		return assetCacheImmutable
	case urlPath == "/service-worker.js":
		return assetCacheNoStore
	}
	return assetCacheNoCache
}

// assetETags maps each embedded asset's path to its strong ETag, computed on
// first use.
var assetETags = sync.OnceValue(func() map[string]string {
	etags := map[string]string{}
	for _, asset := range embeddedAssets() {
		etags[asset.path] = strongETag(asset.body)
	}
	return etags
})

// encodedETags caches the ETag of an asset in a compressed representation,
// keyed by (path, content encoding).
var encodedETags = struct {
	mu      sync.Mutex
	entries map[[2]string]string
}{entries: map[[2]string]string{}}

const maxStaticAssetBytes = 2 * 1024 * 1024

// contentSecurityPolicy is what the browser is permitted to load and execute.
//
// `default-src 'none'` refuses everything not named below, so a future asset
// has to be allowed deliberately. Script and style come only from this origin,
// which is why none of either may be inline. `img-src` allows `blob:` for
// browser-local attachment previews and keeps `data:` for legacy image content
// rendered in a transcript.
const contentSecurityPolicy = "default-src 'none'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data: blob:; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"frame-src 'self'; " +
	"manifest-src 'self'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'none'"

// loginTerminalContentSecurityPolicy is the sign-in terminal frame's
// document. xterm.js writes inline styles, so this one document alone permits
// them; scripts, fonts and connections stay same-origin, and only this
// origin may frame it.
const loginTerminalContentSecurityPolicy = "default-src 'none'; " +
	"script-src 'self'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'self'"

func viewer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/index.html"), nil
}

func loginTerminalViewer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/login-terminal.html"), nil
}

// hashedAsset serves content-hashed bundles under `/assets/`: present in this
// binary or not at all, so a miss is a plain 404 rather than a stale-file
// fallback. The path is the `{path}` wildcard.
func hashedAsset(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if asset := lookupAsset("/assets/" + r.PathValue("path")); asset != nil {
		return assetResponse(asset), nil
	}
	return StatusResponse(http.StatusNotFound), nil
}

func manifest(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/manifest.webmanifest"), nil
}

func serviceWorker(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/service-worker.js"), nil
}

func pushSyncJS(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/push-sync.js"), nil
}

func icon(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/icon.svg"), nil
}

func icon192(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/icon-192.png"), nil
}

func icon512(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/icon-512.png"), nil
}

func maskable512(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/maskable-512.png"), nil
}

func appleTouchIcon(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return embeddedResponse("/apple-touch-icon.png"), nil
}

// embeddedResponse is a root asset the build always ships; the build fails
// when `index.html` is missing, and the application references the rest.
func embeddedResponse(urlPath string) *Response {
	asset := lookupAsset(urlPath)
	if asset == nil {
		panic("data/web/dist is missing " + urlPath + "; rebuild the web application")
	}
	return assetResponse(asset)
}

func assetResponse(asset *embeddedAsset) *Response {
	var cacheControl string
	switch asset.cache {
	case assetCacheImmutable:
		cacheControl = "public, max-age=31536000, immutable"
	case assetCacheNoCache:
		cacheControl = "no-cache"
	case assetCacheNoStore:
		cacheControl = "no-store"
	}
	response := NewResponse(http.StatusOK)
	response.Body = newBytesBody(asset.body)
	response.Header.Set("Content-Type", asset.contentType)
	response.Header.Set("Cache-Control", cacheControl)
	response.Header.Set("Etag", assetETags()[asset.path])
	return response
}

// finalizeStaticETag: compression changes the representation bytes, so the
// final validator and conditional request check must run outside the
// compression layer. Only static responses carry ETags; streaming events and
// live JSON pass through.
func finalizeStaticETag(state *serverState, r *http.Request, next Next) (*Response, error) {
	requestHeaders := r.Header.Clone()
	response := next(r)
	if response.Status != http.StatusOK {
		return response, nil
	}
	rawETag := response.Header.Get("Etag")
	if rawETag == "" {
		return response, nil
	}
	if encodings := response.Header.Values("Content-Encoding"); len(encodings) > 0 {
		encoding := encodings[0]
		if !visibleASCII(encoding) {
			slog.Warn("invalid content encoding on a static asset", "error", "the content encoding is not visible ASCII")
			closeResponseBody(response)
			return StatusResponse(http.StatusInternalServerError), nil
		}
		key := [2]string{rawETag, encoding}
		encodedETags.mu.Lock()
		cached, ok := encodedETags.entries[key]
		encodedETags.mu.Unlock()
		if ok {
			response.Header.Set("Etag", cached)
			if ifNoneMatch(requestHeaders, cached) {
				markNotModified(response)
			}
			return response, nil
		}

		bytes, err := readBoundedBody(response.Body, maxStaticAssetBytes)
		closeResponseBody(response)
		if err != nil {
			slog.Warn("failed to buffer compressed static asset for its ETag", "error", err)
			return StatusResponse(http.StatusInternalServerError), nil
		}
		encodedETags.mu.Lock()
		etag, ok := encodedETags.entries[key]
		if !ok {
			etag = strongETag(bytes)
			encodedETags.entries[key] = etag
		}
		encodedETags.mu.Unlock()
		response.Header.Set("Etag", etag)
		if ifNoneMatch(requestHeaders, etag) {
			markNotModified(response)
		} else {
			response.Body = newBytesBody(bytes)
		}
		return response, nil
	}

	response.Header.Set("Etag", rawETag)
	if ifNoneMatch(requestHeaders, rawETag) {
		markNotModified(response)
	}
	return response, nil
}

// readBoundedBody is `axum::body::to_bytes(body, limit)`: the whole body, or an
// error when it is longer than limit.
func readBoundedBody(body io.Reader, limit int) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("length limit exceeded")
	}
	return data, nil
}

func closeResponseBody(response *Response) {
	if response.Body != nil {
		response.Body.Close()
	}
}

func markNotModified(response *Response) {
	closeResponseBody(response)
	response.Status = http.StatusNotModified
	response.Header.Del("Content-Encoding")
	response.Header.Del("Content-Length")
	response.Body = nil
}

// strongETag is the quoted hex SHA-256 of the body.
func strongETag(body []byte) string {
	digest := sha256.Sum256(body)
	return `"` + hex.EncodeToString(digest[:]) + `"`
}

// visibleASCII is whether `HeaderValue::to_str` accepts the value: only
// visible ASCII and tabs.
func visibleASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if c := value[i]; c != '\t' && (c < 32 || c > 126) {
			return false
		}
	}
	return true
}

// ifNoneMatch reports whether the request's `If-None-Match` names the ETag.
func ifNoneMatch(requestHeaders http.Header, etag string) bool {
	if !visibleASCII(etag) {
		return false
	}
	for _, value := range requestHeaders.Values("If-None-Match") {
		if !visibleASCII(value) {
			continue
		}
		for _, candidate := range strings.Split(value, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" {
				return true
			}
			if strings.TrimPrefix(candidate, "W/") == etag {
				return true
			}
		}
	}
	return false
}

// securityHeaders are the headers every response carries, applied once as a
// layer so no route can forget them.
//
// The layer also owns `no-store` for live state and authentication, rather
// than leaving it to each handler. A rejected request never reaches its
// handler, so a handler-set header is missing from exactly the responses that
// are least worth storing.
func securityHeaders(state *serverState, r *http.Request, next Next) (*Response, error) {
	path := r.URL.EscapedPath()
	live := strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/auth/")
	response := next(r)
	policy := contentSecurityPolicy
	if path == "/login-terminal" || path == "/login-terminal.html" {
		policy = loginTerminalContentSecurityPolicy
	}
	response.Header.Set("Content-Security-Policy", policy)
	response.Header.Set("X-Content-Type-Options", "nosniff")
	response.Header.Set("Referrer-Policy", "no-referrer")
	if live {
		response.Header.Set("Cache-Control", "no-store")
	}
	return response, nil
}
