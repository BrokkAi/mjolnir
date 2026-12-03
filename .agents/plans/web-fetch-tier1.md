# Tier 1 `web_fetch` HTTP, Caching, and Stub-Detection Improvements

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This document is maintained in accordance with `.agents/PLANS.md` in the repository root.

## Purpose / Big Picture

Mjolnir's `mj-claude` MCP server provides a `web_fetch` tool for harnesses without built-in web fetching (Codex and Antigravity). Today, `web_fetch` sends a bare HTTP GET with `User-Agent: mjolnir-web-fetch/1.0`, no `Accept` or `Accept-Language` headers, no gzip/brotli decompression, case-sensitive `Content-Type` HTML matching, no paging cache across `offset` requests, and no visibility when a site returns an OpenGraph preview stub, JavaScript-required shell, or HTTP 401/403/429 block.

After this change, an agent calling `web_fetch` will negotiate native `text/markdown` on sites that support it, receive transparently decompressed gzip/brotli responses, detect `Content-Type` HTML case-insensitively, page through large documents via `offset` without hitting the origin server on every page, and receive a clear `notice` field whenever an HTTP 401/403/429 block, OpenGraph stub, or JavaScript-required shell prevents real content extraction. A contributor can verify all five behaviors by running the `mj-worker` unit tests for `claude_mcp::web_fetch`.

## Progress

- [x] (2026-12-02 15:52Z) Inspected `mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs`, `mj-worker/src/worker_runtime/claude_mcp/mod.rs`, `mj-worker-mcp/src/claude_mcp.rs`, and `Cargo.toml`.
- [x] (2026-12-02 15:55Z) Authored ExecPlan `.agents/plans/web-fetch-tier1.md`.
- [x] (2026-12-02 15:57Z) Enabled `gzip` and `brotli` on workspace `reqwest` in `Cargo.toml` (`Cargo.lock` required no changes; pure-Rust `flate2`/`miniz_oxide` and `brotli` were already resolved).
- [x] (2026-12-02 15:57Z) Implemented Tier 1 improvements in `web_fetch.rs` and wired `FetchCache` into `Service` in `mod.rs`; 14 `claude_mcp` tests and clippy passed.
- [x] (2026-12-02 16:01Z) Hardened `FetchCache` with per-key generation + RAII `in_flight` guard (`FetchGuard`) and widened `detect_notice` structure/marker lists; 15 `claude_mcp` tests and clippy passed.
- [ ] Commit, run `request_review`, address or override findings, and push to `origin/master`.

## Surprises & Discoveries

- Observation: `mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs` currently lives behind a long-lived worker `Service` struct (`mj-worker/src/worker_runtime/claude_mcp/mod.rs:41-51`) that already owns per-worker state (`monitors`, `jobs`, `wakeup`) and is torn down on shutdown.
  Evidence: `Service::call` at `mj-worker/src/worker_runtime/claude_mcp/mod.rs:69-84` dispatches `"web_fetch" => web_fetch::fetch(a).await`, so passing `&self.fetch_cache` cleanly scopes the paging cache to the worker's lifetime without global state.
- Observation: The existing unit test `claude_mcp_http_redirect_html_unicode_paging` (`web_fetch.rs:77`) uses a short HTML fixture (~50 extracted chars) that contains `<script>` tags alongside `<h1>` and `<p>` tags.
  Evidence: Any JS-shell / stub heuristic that triggers merely on "short text + `<script>`" would false-positive on small valid HTML pages; the heuristic must require explicit JS-gate/challenge text, empty extracted text from non-trivial HTML, or OpenGraph/SPA-root stubs lacking normal body elements.
- Observation: The crate in `mj-worker/` has Cargo package name `brokk-mj-worker-runtime`, not `mj-worker`, and `Cargo.lock` already contained the pure-Rust `flate2` (`miniz_oxide`) and `brotli` dependencies.
  Evidence: `cargo test -p brokk-mj-worker-runtime claude_mcp` ran all 14 tests and `git diff Cargo.lock` was empty.

## Decision Log

- Decision: Guard `FetchCache` writes/evictions with a per-key monotonic generation counter and RAII `in_flight` guard inside the same `Mutex`, and bound abandoned-page retention with `CACHE_TTL` (5 min), `CACHE_MAX_ENTRIES` (16), and `CACHE_MAX_BYTES` (8 MiB).
  Rationale: Prevents an older slow concurrent fetch from overwriting or evicting a newer fast fetch's cached document, prevents abandoned first-page reads from accumulating memory over a long-lived worker's lifetime, and never fails or truncates any fetch because cache eviction/skip simply falls back to a transparent origin re-fetch.
  Date/Author: 2026-12-02 / parent session.

- Decision: Add `gzip` and `brotli` features to workspace `reqwest` in `Cargo.toml` instead of manual decompression.
  Rationale: Both features use pure-Rust decoders (`flate2` default Rust backend and `brotli`), preserving the repo's C-toolchain-free cross-compilation requirement noted above `reqwest` in `Cargo.toml:97-101`, and let `reqwest` negotiate `Accept-Encoding` and decompress transparently.
  Date/Author: 2026-12-02 / parent session.
- Decision: Send `Accept: text/markdown, text/html;q=0.9, text/plain;q=0.8, */*;q=0.1` only when `format == "markdown"`; send `Accept: text/html, application/xhtml+xml, text/plain;q=0.9, */*;q=0.1` for `"text"` and `"raw"`. Keep `User-Agent: mjolnir-web-fetch/1.0`.
  Rationale: When the caller asks for Markdown, servers supporting Markdown-for-agents return clean Markdown directly (skipping HTML conversion), whereas callers asking for `raw` HTML or plain `text` get the raw/HTML document they asked for. We deliberately do not spoof a browser User-Agent.
  Date/Author: 2026-12-02 / parent session.
- Decision: Scope `FetchCache` strictly to active pagination without a speculative size cap or magic TTL: `offset == 0` always fetches fresh from origin (caching the converted document only if `truncated == true`, and clearing any stale entry if not truncated); `offset > 0` serves from cache on a `(url, format)` hit and evicts the entry once `next >= total` reaches the end of the document.
  Rationale: Avoids speculative caps (per `AGENTS.md`), guarantees `offset == 0` is always fresh, prevents re-hitting origin during sequential pagination, and reclaims memory automatically once pagination finishes.
  Date/Author: 2026-12-02 / parent session.
- Decision: Report stub/JS-shell/blocked pages via an optional `notice` string field in the JSON result (omitted when normal) rather than failing with an error.
  Rationale: Agents still benefit from seeing the status code, final URL, and whatever text/metadata came back, while the explicit `notice` prevents silently mistaking a 100-char OpenGraph stub or 403 page for real page content.
  Date/Author: 2026-12-02 / parent session.

## Outcomes & Retrospective

All Tier 1 improvements are implemented and verified by 15 unit tests (`cargo test -p brokk-mj-worker-runtime claude_mcp`) and clean clippy (`cargo clippy -p brokk-mj-worker-runtime --all-targets -- -D warnings`). Enabling `gzip` and `brotli` on `reqwest` required no `Cargo.lock` additions because pure-Rust `flate2`/`miniz_oxide` and `brotli` were already resolved. Generation-ordered cache ownership prevents out-of-order concurrent fetches from overwriting or evicting newer cached documents, and stub/JS-shell/blocked pages now surface an explicit `notice` field instead of silently returning empty or link-preview stubs.

## Context and Orientation

The `mj-claude` MCP server bridges Codex and Antigravity sessions to worker-side utilities over a Unix domain socket. The MCP schema and socket client live in `mj-worker-mcp/src/claude_mcp.rs` (lines 68-98), and the worker-side service lives in `mj-worker/src/worker_runtime/claude_mcp/mod.rs`. That module owns `struct Service` (lines 41-51), instantiated in `start_service` (line 256) and torn down by `ClaudeMcpShutdownGuard::shutdown` (lines 214-228). `Service::call` (lines 69-84) routes `"web_fetch"` to `mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs`.

Workspace HTTP client configuration lives in the root `Cargo.toml` at lines 97-105, where `reqwest = { version = "0.13", default-features = false, features = ["rustls-no-provider", "blocking", "json", "query", "stream"] }`. `mj-worker/Cargo.toml` pulls `reqwest` from the workspace. `web_fetch.rs` currently uses `htmd` for HTML-to-Markdown conversion and `html2text` for HTML-to-plain-text conversion.

## Plan of Work

1. Enable HTTP response decompression in the root `Cargo.toml` by adding `"gzip"` and `"brotli"` to `reqwest.features` (keeping `default-features = false` and `rustls-no-provider`). Verify that `Cargo.lock` updates cleanly with pure-Rust crates (no C `-sys` dependencies added).

2. In `mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs`, define `pub(super) struct FetchCache` holding a `Mutex<BTreeMap<(String, String), CachedFetch>>` (wrapped in `std::sync::Mutex`, never held across `.await`), with `CachedFetch` storing `final_url`, `status`, `status_text`, `content_type`, `bytes`, `content`, and `notice: Option<String>`. Expose `pub(super) async fn fetch(cache: &FetchCache, a: Value) -> Result<Value>`.

3. Update `web_fetch::fetch`:
   - Validate inputs identically (`url` http/https, `format` in `markdown|text|raw`, `offset >= 0`, `max_chars > 0`).
   - When `offset > 0`, check `cache` for `(url, format)`. On hit, slice `content` by `(offset, max)`, compute `next` and `truncated`, evict the cache entry if `!truncated`, and return the JSON response with `"cached": true`, `"duration_ms": started.elapsed().as_millis()`, and `"notice"` included when `Some`.
   - On cache miss or `offset == 0`, build the `reqwest::Client` (keeping `timeout(Duration::from_secs(30))`, `redirect(Policy::limited(10))`, and `user_agent("mjolnir-web-fetch/1.0")`), attach `Accept` (`text/markdown, text/html;q=0.9, text/plain;q=0.8, */*;q=0.1` for `"markdown"`; `text/html, application/xhtml+xml, text/plain;q=0.9, */*;q=0.1` for `"text"` and `"raw"`) and `Accept-Language: en-US,en;q=0.9`.
   - Perform the GET and read the response bytes (reqwest transparently decompresses gzip/brotli). Record `bytes` as `body.len()` (decoded UTF-8/body byte count).
   - Detect HTML case-insensitively: lowercase `content_type`; treat as HTML if `ct_lower.contains("html")`, or if `ct_lower` is not explicitly non-HTML text (`!ct_lower.contains("markdown") && !ct_lower.contains("text/plain") && !ct_lower.contains("json")`) and the trimmed body starts case-insensitively with `<!doctype` or `<html`.
   - Convert HTML as before when `html && format != "raw"`.
   - Compute `notice: Option<String>` via a dedicated pure helper `detect_notice(status, html, format, &raw, &content) -> Option<String>`:
     - For HTTP 401 or 403: report that the origin denied or blocked the automated HTTP request (may require authentication or browser verification).
     - For HTTP 429: report that the origin rate-limited the request.
     - For HTTP 503 when the body contains common challenge/verification markers (`"just a moment"`, `"checking your browser"`, `"cf-browser-verification"`, `"challenge-platform"`): report an anti-bot/browser verification challenge.
     - For HTTP 2xx when `html && format != "raw"`:
       - If raw HTML (lowercased) contains explicit JS-gate/challenge phrases (`"enable javascript"`, `"javascript is required"`, `"javascript must be enabled"`, `"please turn javascript on"`, `"you need to enable javascript"`, `"checking your browser"`, `"cf-browser-verification"`, `"challenge-platform"`) and extracted `content.trim().chars().count() < 600`, report that the page appears to require JavaScript or browser verification.
       - Else if `content.trim().is_empty()` and `raw.trim().len() > 200`, report that HTML conversion produced no readable text and the page likely renders its content with JavaScript.
       - Else if `content.trim().chars().count() < 200`, the lowercased HTML lacks normal body structure tags (`<h1`, `<h2`, `<h3`, `<p>`, `<p `, `<article`, `<main`), and the lowercased HTML contains OpenGraph/Twitter card metadata (`property="og:`, `property='og:`, `name="twitter:`, `name='twitter:`) or common SPA root containers (`id="__next"`, `id="root"`, `id="app"`, `data-reactroot`), report that the page returned minimal HTML with metadata/shell markers and likely serves a link-preview stub to non-browser clients or requires JavaScript to render.
   - Slice `(offset, max)` to compute `page`, `next`, `truncated`. Update `cache` (insert if `truncated`, otherwise remove `(url, format)`). Return the JSON payload with `"cached": false`, and include `"notice": notice` only when `notice.is_some()`.

4. In `mj-worker/src/worker_runtime/claude_mcp/mod.rs`, add `fetch_cache: web_fetch::FetchCache` to `Service`, initialize it in `start_service`, and update `Service::call` to invoke `web_fetch::fetch(&self.fetch_cache, a).await`.

5. Expand unit tests in `mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs`:
   - Keep `claude_mcp_http_redirect_html_unicode_paging` passing (updating its calls to pass `&FetchCache::default()` and verifying `notice` is absent on its valid HTML fixture).
   - Add tests against local `TcpListener` servers proving:
     - `Accept: text/markdown` is sent for `format: "markdown"` and a `text/markdown` response passes through intact (even if starting with `<html` or containing HTML-like snippets), while `format: "raw"` does not prefer `text/markdown`.
     - `Content-Encoding: gzip` and `Content-Encoding: br` responses decompress cleanly.
     - Case-insensitive `Content-Type: TEXT/HTML; charset=utf-8` converts to Markdown.
     - Paging cache: `offset=0` fetches once (`cached: false`), `offset=N` serves from cache (`cached: true`, server request count stays 1), reaching the final page evicts the cache, and a subsequent `offset=0` hits the server again (`cached: false`, request count increments).
     - Stub / JS-shell / blocked detection: ChatGPT-style OpenGraph stub (`<meta property="og:title"...><body><a href="...">Check out this chat</a></body>`), blank React SPA shell (`<div id="root"></div><script ...>`), JS-required page, HTTP 403, and HTTP 429 each return a descriptive `notice`; a small normal HTML page with `<script>` + `<h1>`/`<p>` omits `notice`.

## Concrete Steps

All commands run from `/home/jonathan/Projects/mjolnir/.mj/clones/8079e9ae2630fbe040c470b5eac0b7bc`:

    cargo test -p brokk-mj-worker-runtime claude_mcp
    cargo clippy -p brokk-mj-worker-runtime --all-targets -- -D warnings

Expect all 15 `claude_mcp` unit tests (including the new Tier 1 tests) to pass and clippy to exit 0 with no warnings.

## Validation and Acceptance

Acceptance is proven when:
1. `cargo test -p brokk-mj-worker-runtime claude_mcp` passes with new tests covering markdown `Accept` negotiation, `gzip` and `brotli` decompression, case-insensitive `Content-Type`, paging cache hit/refresh/eviction, concurrent out-of-order completion ordering, and `notice` reporting on OpenGraph stub, SPA shell, JS-required, 403, and 429 responses (with no false positive on normal small HTML).
2. `cargo clippy -p brokk-mj-worker-runtime --all-targets -- -D warnings` passes cleanly.
3. `git diff Cargo.lock` introduces only pure-Rust compression crates (no C `-sys` crates; in practice, `Cargo.lock` had no diff because pure-Rust `flate2`/`miniz_oxide` and `brotli` were already present).

## Idempotence and Recovery

All edits are additive or localized to `Cargo.toml`, `Cargo.lock`, and `mj-worker/src/worker_runtime/claude_mcp/{mod,web_fetch}.rs`. Tests bind ephemeral `127.0.0.1:0` sockets and touch no external network or persistent state, so rerunning them is safe and idempotent.

## Artifacts and Notes

None yet.

## Interfaces and Dependencies

In `Cargo.toml`:

    reqwest = { version = "0.13", default-features = false, features = ["rustls-no-provider", "blocking", "json", "query", "stream", "gzip", "brotli"] }

In `mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs`:

    #[derive(Default)]
    pub(super) struct FetchCache { ... }

    pub(super) async fn fetch(cache: &FetchCache, a: Value) -> Result<Value>
