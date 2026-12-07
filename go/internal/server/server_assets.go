// Port of mj-server/src/server/assets.rs and mj-server/build.rs.
//
// The pre-built web application is checked in under mj-server/src/web/dist;
// go/scripts/sync-assets.sh copies it to data/web/dist, which //go:embed
// reaches. Rust's build script generates `AssetCache`, `EmbeddedAsset`,
// `EMBEDDED_ASSETS` and `lookup_asset` from that directory (walked in sorted
// order, keyed by absolute URL path, content type from the extension, cache
// policy from the path); Go builds the same table at start from the embedded
// files. Rust fails the build when `index.html` is missing; Go does at start.

package server

import (
	"context"
	"embed"
	"net/http"
	"path"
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
	panic("unported: mj-server/build.rs main")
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
	panic("unported: mj-server/src/server/assets.rs ASSET_ETAGS")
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
	"manifest-src 'self'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"frame-ancestors 'none'"

func viewer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs viewer")
}

// hashedAsset serves content-hashed bundles under `/assets/`: present in this
// binary or not at all, so a miss is a plain 404 rather than a stale-file
// fallback. The path is the `{path}` wildcard.
func hashedAsset(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs hashed_asset")
}

func manifest(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs manifest")
}

func serviceWorker(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs service_worker")
}

func pushSyncJS(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs push_sync_js")
}

func icon(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs icon")
}

func icon192(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs icon_192")
}

func icon512(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs icon_512")
}

func maskable512(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs maskable_512")
}

func appleTouchIcon(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs apple_touch_icon")
}

// embeddedResponse is a root asset the build always ships; the build fails
// when `index.html` is missing, and the application references the rest.
func embeddedResponse(urlPath string) *Response {
	panic("unported: mj-server/src/server/assets.rs embedded_response")
}

func assetResponse(asset *embeddedAsset) *Response {
	panic("unported: mj-server/src/server/assets.rs asset_response")
}

// finalizeStaticETag: compression changes the representation bytes, so the
// final validator and conditional request check must run outside the
// compression layer. Only static responses carry ETags; streaming events and
// live JSON pass through.
func finalizeStaticETag(state *serverState, r *http.Request, next Next) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs finalize_static_etag")
}

func markNotModified(response *Response) {
	panic("unported: mj-server/src/server/assets.rs mark_not_modified")
}

// strongETag is the quoted hex SHA-256 of the body.
func strongETag(body []byte) string {
	panic("unported: mj-server/src/server/assets.rs strong_etag")
}

// ifNoneMatch reports whether the request's `If-None-Match` names the ETag.
func ifNoneMatch(requestHeaders http.Header, etag string) bool {
	panic("unported: mj-server/src/server/assets.rs if_none_match")
}

// securityHeaders are the headers every response carries, applied once as a
// layer so no route can forget them.
//
// The layer also owns `no-store` for live state and authentication, rather
// than leaving it to each handler. A rejected request never reaches its
// handler, so a handler-set header is missing from exactly the responses that
// are least worth storing.
func securityHeaders(state *serverState, r *http.Request, next Next) (*Response, error) {
	panic("unported: mj-server/src/server/assets.rs security_headers")
}
