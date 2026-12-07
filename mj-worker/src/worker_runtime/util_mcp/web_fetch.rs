use super::*;

// Eviction bounds retain abandoned pages, not requests: a miss transparently re-fetches.
const CACHE_TTL: Duration = Duration::from_secs(300);
const CACHE_MAX_ENTRIES: usize = 16;
const CACHE_MAX_BYTES: usize = 8 * 1024 * 1024;

pub(super) struct FetchCache {
    state: Mutex<CacheState>,
    ttl: Duration,
    max_entries: usize,
    max_bytes: usize,
}

impl Default for FetchCache {
    fn default() -> Self {
        Self {
            state: Mutex::new(CacheState::default()),
            ttl: CACHE_TTL,
            max_entries: CACHE_MAX_ENTRIES,
            max_bytes: CACHE_MAX_BYTES,
        }
    }
}

#[derive(Default)]
struct CacheState {
    generation: u64,
    entries: BTreeMap<(String, String), KeyState>,
}

#[derive(Default)]
struct KeyState {
    latest: u64,
    in_flight: usize,
    document: Option<CachedFetch>,
}

impl CacheState {
    fn expire(&mut self, now: std::time::Instant, ttl: Duration) {
        self.entries.retain(|_, entry| {
            if entry
                .document
                .as_ref()
                .is_some_and(|doc| now.duration_since(doc.last_used) >= ttl)
            {
                entry.document = None;
            }
            entry.in_flight > 0 || entry.document.is_some()
        });
    }

    fn enforce_limits(
        &mut self,
        protected: &(String, String),
        max_entries: usize,
        max_bytes: usize,
    ) {
        loop {
            let (count, bytes) = self
                .entries
                .values()
                .filter_map(|e| e.document.as_ref())
                .fold((0usize, 0usize), |(count, bytes), doc| {
                    (count + 1, bytes.saturating_add(doc.content.len()))
                });
            if count <= max_entries && bytes <= max_bytes {
                break;
            }
            let oldest = self
                .entries
                .iter()
                .filter(|(key, _)| *key != protected)
                .filter_map(|(key, entry)| {
                    entry
                        .document
                        .as_ref()
                        .map(|doc| (key.clone(), doc.last_used))
                })
                .min_by_key(|(_, used)| *used)
                .map(|(key, _)| key);
            let Some(key) = oldest else {
                break;
            };
            let entry = self.entries.get_mut(&key).unwrap();
            entry.document = None;
            if entry.in_flight == 0 {
                self.entries.remove(&key);
            }
        }
    }
}

struct FetchGuard<'a> {
    cache: &'a FetchCache,
    key: (String, String),
    generation: u64,
}

impl FetchGuard<'_> {
    fn complete(&self, document: Option<CachedFetch>) {
        let mut cache = self.cache.state.lock().unwrap();
        cache.expire(std::time::Instant::now(), self.cache.ttl);
        let state = cache.entries.get_mut(&self.key).unwrap();
        if state.latest == self.generation {
            state.document = document.filter(|doc| doc.content.len() <= self.cache.max_bytes);
            cache.enforce_limits(&self.key, self.cache.max_entries, self.cache.max_bytes);
        }
    }
}

impl Drop for FetchGuard<'_> {
    fn drop(&mut self) {
        let mut cache = self.cache.state.lock().unwrap();
        let state = cache.entries.get_mut(&self.key).unwrap();
        state.in_flight -= 1;
        if state.in_flight == 0 && state.document.is_none() {
            cache.entries.remove(&self.key);
        }
    }
}

#[derive(Clone)]
struct CachedFetch {
    final_url: String,
    status: u16,
    status_text: String,
    content_type: String,
    bytes: usize,
    content: String,
    notice: Option<String>,
    last_used: std::time::Instant,
}

impl CachedFetch {
    fn page(
        &self,
        url: &str,
        format: &str,
        offset: usize,
        max: usize,
        cached: bool,
        started: std::time::Instant,
    ) -> (Value, bool) {
        let total = self.content.chars().count();
        let page: String = self.content.chars().skip(offset).take(max).collect();
        let next = offset.saturating_add(page.chars().count());
        let truncated = next < total;
        let mut result = json!({"url":url,"final_url":self.final_url,"status":self.status,"status_text":self.status_text,"content_type":self.content_type,"bytes":self.bytes,"duration_ms":started.elapsed().as_millis(),"format":format,"content":page,"offset":offset,"next_offset":if truncated {Some(next)} else {None},"total_chars":total,"truncated":truncated,"cached":cached});
        if let Some(notice) = &self.notice {
            result["notice"] = json!(notice);
        }
        (result, truncated)
    }
}

fn detect_notice(
    status: u16,
    html: bool,
    format: &str,
    raw: &str,
    content: &str,
) -> Option<String> {
    if status == 401 || status == 403 {
        return Some("The origin denied or blocked the automated HTTP request; authentication or browser verification may be required.".into());
    }
    if status == 429 {
        return Some("The origin rate-limited the request.".into());
    }
    let lower = raw.to_ascii_lowercase();
    let challenge = [
        "just a moment",
        "checking your browser",
        "cf-browser-verification",
        "challenge-platform",
    ];
    if status == 503 && challenge.iter().any(|s| lower.contains(s)) {
        return Some("The origin returned an anti-bot or browser verification challenge.".into());
    }
    if !(200..300).contains(&status) || !html || format == "raw" {
        return None;
    }
    let count = content.trim().chars().count();
    let gates = [
        "enable javascript",
        "javascript is required",
        "javascript must be enabled",
        "please turn javascript on",
        "you need to enable javascript",
        "checking your browser",
        "cf-browser-verification",
        "challenge-platform",
    ];
    if count < 600 && gates.iter().any(|s| lower.contains(s)) {
        return Some("The page appears to require JavaScript or browser verification.".into());
    }
    if count == 0 && raw.trim().len() > 200 {
        return Some("HTML conversion produced no readable text; the page likely renders its content with JavaScript.".into());
    }
    let structure = [
        "<h1", "<h2", "<h3", "<h4", "<h5", "<h6", "<p>", "<p ", "<article", "<main", "<pre",
        "<table",
    ];
    let markers = [
        "property=\"og:",
        "property='og:",
        "name=\"twitter:",
        "name='twitter:",
        "id=\"__next\"",
        "id='__next'",
        "id=\"root\"",
        "id='root'",
        "id=\"app\"",
        "id='app'",
        "data-reactroot",
    ];
    if count < 200
        && !structure.iter().any(|s| lower.contains(s))
        && markers.iter().any(|s| lower.contains(s))
    {
        return Some("The page returned minimal HTML with metadata or shell markers; it may be a link-preview stub or require JavaScript to render.".into());
    }
    None
}

pub(super) async fn fetch(cache: &FetchCache, a: Value) -> Result<Value> {
    let url = required(&a, "url")?;
    let parsed = reqwest::Url::parse(&url)?;
    anyhow::ensure!(
        ["http", "https"].contains(&parsed.scheme()),
        "URL must use HTTP or HTTPS"
    );
    let format = a["format"].as_str().unwrap_or("markdown");
    anyhow::ensure!(
        ["markdown", "text", "raw"].contains(&format),
        "invalid format"
    );
    let offset = a["offset"].as_u64().unwrap_or(0) as usize;
    let max = a["max_chars"].as_u64().unwrap_or(32768) as usize;
    anyhow::ensure!(max > 0, "max_chars must be positive");
    let started = std::time::Instant::now();
    let key = (url.clone(), format.to_owned());
    let guard = {
        let mut state = cache.state.lock().unwrap();
        state.expire(started, cache.ttl);
        if offset > 0
            && let Some(entry) = state.entries.get_mut(&key)
            && let Some(document) = &mut entry.document
        {
            document.last_used = started;
            let (result, truncated) = document.page(&url, format, offset, max, true, started);
            if !truncated {
                entry.document = None;
                if entry.in_flight == 0 {
                    state.entries.remove(&key);
                }
            }
            return Ok(result);
        }
        state.generation = state
            .generation
            .checked_add(1)
            .expect("fetch generation exhausted");
        let generation = state.generation;
        let entry = state.entries.entry(key.clone()).or_default();
        entry.latest = generation;
        entry.in_flight += 1;
        if offset == 0 {
            entry.document = None;
        }
        FetchGuard {
            cache,
            key,
            generation,
        }
    };
    let _ = rustls::crypto::ring::default_provider().install_default();
    let client = reqwest::Client::builder()
        .timeout(Duration::from_secs(30))
        .redirect(reqwest::redirect::Policy::limited(10))
        .user_agent("mjolnir-web-fetch/1.0")
        .build()?;
    let accept = if format == "markdown" {
        "text/markdown, text/html;q=0.9, text/plain;q=0.8, */*;q=0.1"
    } else {
        "text/html, application/xhtml+xml, text/plain;q=0.9, */*;q=0.1"
    };
    let response = client
        .get(parsed)
        .header(reqwest::header::ACCEPT, accept)
        .header(reqwest::header::ACCEPT_LANGUAGE, "en-US,en;q=0.9")
        .send()
        .await?;
    let final_url = response.url().to_string();
    let status = response.status();
    let content_type = response
        .headers()
        .get(reqwest::header::CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_owned();
    let body = response.bytes().await?;
    let raw = String::from_utf8_lossy(&body);
    let ct_lower = content_type.to_ascii_lowercase();
    let html = ct_lower.contains("html")
        || (!["markdown", "text/plain", "json"]
            .iter()
            .any(|s| ct_lower.contains(s))
            && ["<!doctype", "<html"]
                .iter()
                .any(|prefix| raw.trim_start().to_ascii_lowercase().starts_with(prefix)));
    let content = if html && format != "raw" {
        if format == "markdown" {
            htmd::HtmlToMarkdown::builder()
                .skip_tags(vec!["script", "style", "noscript", "template"])
                .build()
                .convert(&raw)?
        } else {
            html2text::from_read_with_decorator(
                raw.as_bytes(),
                usize::MAX,
                html2text::render::TrivialDecorator::new(),
            )?
        }
    } else {
        raw.to_string()
    };
    let notice = detect_notice(status.as_u16(), html, format, &raw, &content);
    let document = CachedFetch {
        final_url,
        status: status.as_u16(),
        status_text: status.canonical_reason().unwrap_or("").into(),
        content_type,
        bytes: body.len(),
        content,
        notice,
        last_used: std::time::Instant::now(),
    };
    let (result, truncated) = document.page(&url, format, offset, max, false, started);
    guard.complete(truncated.then_some(document));
    Ok(result)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[tokio::test]
    async fn util_mcp_http_redirect_html_unicode_paging() {
        use tokio::net::TcpListener;
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let server = mj_core::runtime::spawn(async move {
            for n in 0..5 {
                let (mut stream, _) = listener.accept().await.unwrap();
                use tokio::io::{AsyncReadExt, AsyncWriteExt};
                let mut req = Vec::new();
                let mut chunk = [0; 1024];
                while !req.windows(4).any(|window| window == b"\r\n\r\n") {
                    let read = stream.read(&mut chunk).await.unwrap();
                    assert!(read > 0, "request ended before its headers");
                    req.extend_from_slice(&chunk[..read]);
                }
                let body = "<html><script src='ignored'></script><h1>hé😀</h1><p><a data-href='https://wrong.example' href='https://example.com'>link &amp; more</a><code>x</code></p><script>bad; if (a < b) { console.log(1); }</script><p>after x < y</p><a title=\"a > b\" href=\"/docs\">Docs</a></html>";
                let reply = if n == 0 {
                    format!(
                        "HTTP/1.1 302 Found\r\nLocation: http://{addr}/final\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                    )
                } else {
                    format!(
                        "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                        body.len()
                    )
                };
                stream.write_all(reply.as_bytes()).await.unwrap();
                stream.shutdown().await.unwrap();
            }
        });
        let cache = FetchCache::default();
        let result = fetch(
            &cache,
            json!({"url":format!("http://{addr}/"),"offset":2,"max_chars":3}),
        )
        .await
        .unwrap();
        assert_eq!(result["content"], "hé😀");
        assert_eq!(result["next_offset"], 5);
        assert!(result["final_url"].as_str().unwrap().ends_with("/final"));
        assert!(result.get("notice").is_none());
        let whole = fetch(&cache, json!({"url":format!("http://{addr}/final")}))
            .await
            .unwrap();
        let content = whole["content"].as_str().unwrap();
        assert!(content.contains("# hé😀"));
        assert!(content.contains("[link & more](https://example.com)"));
        assert!(content.contains("`x`"));
        assert!(!content.contains("bad"));
        assert!(!content.contains("console.log"));
        assert!(content.contains("after"));
        assert!(content.contains("[Docs](/docs \"a > b\")"));
        assert!(!content.contains("b\" href="));
        assert!(content.contains("x < y"));
        let text = fetch(
            &cache,
            json!({"url":format!("http://{addr}/final"),"format":"text"}),
        )
        .await
        .unwrap();
        let text = text["content"].as_str().unwrap();
        assert!(text.contains("hé😀") && text.contains("Docs") && text.contains("x < y"));
        assert!(!text.contains("[Docs]") && !text.contains("console.log"));
        let raw = fetch(
            &cache,
            json!({"url":format!("http://{addr}/final"),"format":"raw"}),
        )
        .await
        .unwrap();
        assert!(raw["content"].as_str().unwrap().contains("<script>bad;"));
        server.await.unwrap();
        assert!(
            fetch(&cache, json!({"url":"file:///etc/passwd"}))
                .await
                .is_err()
        );
    }

    async fn serve(
        responses: Vec<(String, Vec<u8>)>,
    ) -> (String, mj_core::runtime::JoinHandle<Vec<String>>) {
        use tokio::io::AsyncReadExt;
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}/", listener.local_addr().unwrap());
        let task = mj_core::runtime::spawn(async move {
            let mut requests = Vec::new();
            for (headers, body) in responses {
                let (mut stream, _) = listener.accept().await.unwrap();
                let mut request = vec![0; 4096];
                let n = stream.read(&mut request).await.unwrap();
                requests.push(String::from_utf8_lossy(&request[..n]).to_ascii_lowercase());
                let head = format!(
                    "HTTP/1.1 {headers}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    body.len()
                );
                stream.write_all(head.as_bytes()).await.unwrap();
                stream.write_all(&body).await.unwrap();
            }
            requests
        });
        (url, task)
    }

    #[tokio::test]
    async fn util_mcp_http_negotiation_and_decoding() {
        // Both compressed bodies decode to <html><h1>Compressed</h1></html>.
        let gzip = vec![
            31, 139, 8, 0, 0, 0, 0, 0, 2, 255, 179, 201, 40, 201, 205, 177, 179, 201, 48, 180, 115,
            206, 207, 45, 40, 74, 45, 46, 78, 77, 177, 209, 7, 114, 129, 4, 72, 6, 0, 186, 80, 81,
            108, 32, 0, 0, 0,
        ];
        let brotli = vec![
            139, 15, 128, 60, 104, 116, 109, 108, 62, 60, 104, 49, 62, 67, 111, 109, 112, 114, 101,
            115, 115, 101, 100, 60, 47, 104, 49, 62, 60, 47, 104, 116, 109, 108, 62, 3,
        ];
        let markdown = b"<html Markdown remains unchanged".to_vec();
        let (url, server) = serve(vec![
            (
                "200 OK\r\nContent-Type: text/markdown".into(),
                markdown.clone(),
            ),
            (
                "200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip".into(),
                gzip,
            ),
            (
                "200 OK\r\nContent-Type: text/html\r\nContent-Encoding: br".into(),
                brotli,
            ),
            ("200 OK\r\nContent-Type: text/plain".into(), b"raw".to_vec()),
        ])
        .await;
        let cache = FetchCache::default();
        let first = fetch(&cache, json!({"url":url})).await.unwrap();
        assert_eq!(first["content"], String::from_utf8(markdown).unwrap());
        for _ in 0..2 {
            let result = fetch(&cache, json!({"url":url})).await.unwrap();
            assert!(result["content"].as_str().unwrap().contains("# Compressed"));
            assert_eq!(result["bytes"], 32);
        }
        fetch(&cache, json!({"url":url,"format":"raw"}))
            .await
            .unwrap();
        let requests = server.await.unwrap();
        assert!(requests[0].contains("accept: text/markdown, text/html;q=0.9"));
        assert!(requests[0].contains("accept-language: en-us,en;q=0.9"));
        assert!(requests[3].contains("accept: text/html, application/xhtml+xml"));
        assert!(!requests[3].contains("text/markdown"));
    }

    #[tokio::test]
    async fn util_mcp_http_pagination_cache_refresh_and_eviction() {
        let response = (
            "200 OK\r\nContent-Type: text/plain".to_string(),
            b"abcdefghij".to_vec(),
        );
        let (url, server) = serve(vec![response.clone(), response.clone(), response]).await;
        let cache = FetchCache::default();
        let first = fetch(&cache, json!({"url":url,"max_chars":4}))
            .await
            .unwrap();
        assert_eq!(first["cached"], false);
        let second = fetch(&cache, json!({"url":url,"offset":4,"max_chars":4}))
            .await
            .unwrap();
        assert_eq!(second["content"], "efgh");
        assert_eq!(second["cached"], true);
        let last = fetch(&cache, json!({"url":url,"offset":8,"max_chars":4}))
            .await
            .unwrap();
        assert_eq!(last["cached"], true);
        assert_eq!(last["truncated"], false);
        assert!(cache.state.lock().unwrap().entries.is_empty());
        let fresh = fetch(&cache, json!({"url":url,"max_chars":4}))
            .await
            .unwrap();
        assert_eq!(fresh["cached"], false);
        let refresh = fetch(&cache, json!({"url":url})).await.unwrap();
        assert_eq!(refresh["cached"], false);
        assert!(cache.state.lock().unwrap().entries.is_empty());
        assert_eq!(server.await.unwrap().len(), 3);
    }

    #[tokio::test]
    async fn util_mcp_http_notices_for_stubs_and_blocks() {
        let cases = [
            (
                "200 OK",
                "<html><meta property=\"og:title\" content=\"chat\"><body><a href=\"/\">Check out this chat</a></body></html>",
                "stub",
            ),
            (
                "200 OK",
                "<html><div id=\"root\"></div><script src=\"app.js\"></script></html>",
                "shell",
            ),
            (
                "200 OK",
                "<html><p>You need to enable JavaScript</p></html>",
                "JavaScript",
            ),
            ("403 Forbidden", "forbidden", "blocked"),
            ("401 Unauthorized", "unauthorized", "authentication"),
            ("429 Too Many Requests", "slow down", "rate-limited"),
            ("503 Service Unavailable", "Just a moment", "challenge"),
        ];
        let responses = cases
            .iter()
            .map(|(status, body, _)| {
                (
                    format!("{status}\r\nContent-Type: text/html"),
                    body.as_bytes().to_vec(),
                )
            })
            .collect();
        let (url, server) = serve(responses).await;
        let cache = FetchCache::default();
        for (_, _, expected) in cases {
            let result = fetch(&cache, json!({"url":url})).await.unwrap();
            assert!(
                result["notice"].as_str().unwrap().contains(expected),
                "{result}"
            );
        }
        server.await.unwrap();
    }

    #[tokio::test]
    async fn util_mcp_http_older_fetch_cannot_replace_newer_cache() {
        use tokio::io::AsyncReadExt;
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}/", listener.local_addr().unwrap());
        let (first_accepted, first_ready) = tokio::sync::oneshot::channel();
        let (release_old, wait_old) = tokio::sync::oneshot::channel();
        let server = mj_core::runtime::spawn(async move {
            let (mut old, _) = listener.accept().await.unwrap();
            let mut buffer = [0; 4096];
            assert!(old.read(&mut buffer).await.unwrap() > 0);
            first_accepted.send(()).unwrap();
            let (mut new, _) = listener.accept().await.unwrap();
            assert!(new.read(&mut buffer).await.unwrap() > 0);
            new.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 11\r\nConnection: close\r\n\r\nnew-content").await.unwrap();
            wait_old.await.unwrap();
            old.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 3\r\nConnection: close\r\n\r\nold").await.unwrap();
        });
        let cache = Arc::new(FetchCache::default());
        let old_cache = cache.clone();
        let old_url = url.clone();
        let old = mj_core::runtime::spawn(async move {
            fetch(&old_cache, json!({"url":old_url,"max_chars":4}))
                .await
                .unwrap()
        });
        first_ready.await.unwrap();
        let new = fetch(&cache, json!({"url":url,"max_chars":4}))
            .await
            .unwrap();
        assert_eq!(new["content"], "new-");
        release_old.send(()).unwrap();
        assert_eq!(old.await.unwrap()["content"], "old");
        let page = fetch(&cache, json!({"url":url,"offset":4,"max_chars":10}))
            .await
            .unwrap();
        assert_eq!(page["cached"], true);
        assert_eq!(page["content"], "content");
        server.await.unwrap();
        assert!(cache.state.lock().unwrap().entries.is_empty());
    }

    #[tokio::test]
    async fn util_mcp_http_expired_cache_refetches() {
        let response = (
            "200 OK\r\nContent-Type: text/plain".into(),
            b"abcdefghij".to_vec(),
        );
        let (url, server) = serve(vec![response.clone(), response]).await;
        // Zero TTL expires entries immediately on the next access without subtracting
        // from Instant::now(), which can underflow on freshly booted CI VMs.
        let cache = FetchCache {
            ttl: Duration::ZERO,
            ..FetchCache::default()
        };
        fetch(&cache, json!({"url":url,"max_chars":2}))
            .await
            .unwrap();
        let page = fetch(&cache, json!({"url":url,"offset":2,"max_chars":2}))
            .await
            .unwrap();
        assert_eq!(page["cached"], false);
        assert_eq!(page["content"], "cd");
        assert_eq!(server.await.unwrap().len(), 2);
    }

    #[tokio::test]
    async fn util_mcp_http_cache_lru_entry_and_byte_limits() {
        let response = (
            "200 OK\r\nContent-Type: text/plain".into(),
            b"abcdefghij".to_vec(),
        );
        let (base, server) = serve(vec![response.clone(); 6]).await;
        let cache = FetchCache {
            max_entries: 2,
            max_bytes: 20,
            ..FetchCache::default()
        };
        let a = format!("{base}a");
        let b = format!("{base}b");
        let c = format!("{base}c");
        for url in [&a, &b] {
            fetch(&cache, json!({"url":url,"max_chars":2}))
                .await
                .unwrap();
        }
        let hit = fetch(&cache, json!({"url":a,"offset":2,"max_chars":2}))
            .await
            .unwrap();
        assert_eq!(hit["cached"], true);
        fetch(&cache, json!({"url":c,"max_chars":2})).await.unwrap();
        {
            let state = cache.state.lock().unwrap();
            assert_eq!(state.entries.len(), 2);
            assert!(!state.entries.contains_key(&(b.clone(), "markdown".into())));
        }
        assert_eq!(
            fetch(&cache, json!({"url":a,"offset":2,"max_chars":2}))
                .await
                .unwrap()["cached"],
            true
        );
        assert_eq!(
            fetch(&cache, json!({"url":b,"offset":2,"max_chars":2}))
                .await
                .unwrap()["cached"],
            false
        );
        // Byte pressure evicts older documents even when the entry limit allows more.
        let byte_cache = FetchCache {
            max_entries: 4,
            max_bytes: 15,
            ..FetchCache::default()
        };
        fetch(&byte_cache, json!({"url":a,"max_chars":2}))
            .await
            .unwrap();
        fetch(&byte_cache, json!({"url":b,"max_chars":2}))
            .await
            .unwrap();
        {
            let state = byte_cache.state.lock().unwrap();
            assert_eq!(state.entries.len(), 1);
            assert!(state.entries.contains_key(&(b.clone(), "markdown".into())));
        }
        assert_eq!(server.await.unwrap().len(), 6);
    }

    #[tokio::test]
    async fn util_mcp_http_oversized_document_is_served_without_retention() {
        let response = (
            "200 OK\r\nContent-Type: text/plain".into(),
            b"abcdefghij".to_vec(),
        );
        let (url, server) = serve(vec![response.clone(), response]).await;
        let cache = FetchCache {
            max_bytes: 5,
            ..FetchCache::default()
        };
        let page = fetch(&cache, json!({"url":url,"max_chars":2}))
            .await
            .unwrap();
        assert_eq!(page["content"], "ab");
        assert_eq!(page["truncated"], true);
        assert!(cache.state.lock().unwrap().entries.is_empty());
        let page = fetch(&cache, json!({"url":url,"offset":2,"max_chars":2}))
            .await
            .unwrap();
        assert_eq!(page["content"], "cd");
        assert_eq!(page["cached"], false);
        assert!(cache.state.lock().unwrap().entries.is_empty());
        assert_eq!(server.await.unwrap().len(), 2);
    }
}
