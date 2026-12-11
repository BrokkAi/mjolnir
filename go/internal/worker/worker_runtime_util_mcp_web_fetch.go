// Port of mj-worker/src/worker_runtime/util_mcp/web_fetch.rs.

package worker

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/andybalholm/brotli"
	"github.com/jaytaylor/html2text"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// utilMCPHTMLEntityRestore undoes the base plugin's text transformer,
// which writes `<`, `>` and `&` in text as `&lt;`, `&gt;` and `&amp;`; htmd
// leaves them as they are. The base plugin replaces every `&` in text, so in
// its output each `&` starts one of these three entities, and one
// left-to-right pass over them restores the text exactly, whatever else it
// holds. None of their characters is one the converter marks for Markdown
// escaping, so the marks it adds between the two transformers leave them
// whole.
var utilMCPHTMLEntityRestore = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")

// utilMCPHTMLToMarkdown is htmd's HtmlToMarkdown with script, style,
// noscript and template skipped.
func utilMCPHTMLToMarkdown(html string) (string, error) {
	conv := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(), commonmark.NewCommonmarkPlugin()))
	for _, tag := range []string{"script", "style", "noscript", "template"} {
		conv.Register.TagType(tag, converter.TagTypeRemove, converter.PriorityStandard)
	}
	// After the base plugin's transformer, which runs at PriorityStandard.
	conv.Register.TextTransformer(func(_ converter.Context, content string) string {
		return utilMCPHTMLEntityRestore.Replace(content)
	}, converter.PriorityStandard+10)
	return conv.ConvertString(html)
}

// utilMCPHTMLToText is html2text's plain rendering with no line width.
func utilMCPHTMLToText(html string) (string, error) {
	return html2text.FromString(html, html2text.Options{})
}

// utilMCPWebFetchRedirects is reqwest's `Policy::limited(10)`.
const utilMCPWebFetchRedirects = 10

// Eviction bounds retain abandoned pages, not requests: a miss transparently
// re-fetches. The values are Rust's.
const (
	utilMCPFetchCacheTTL        = 300 * time.Second
	utilMCPFetchCacheMaxEntries = 16
	utilMCPFetchCacheMaxBytes   = 8 * 1024 * 1024
)

// utilMCPFetchCache is the worker-scoped cache of truncated web_fetch
// documents (Rust's FetchCache), so sequential offset pagination serves
// cached slices without re-hitting the origin while offset=0 always
// refreshes.
type utilMCPFetchCache struct {
	mu         sync.Mutex
	state      utilMCPCacheState
	ttl        time.Duration
	maxEntries int
	maxBytes   int
}

func newUtilMCPFetchCache() *utilMCPFetchCache {
	return &utilMCPFetchCache{
		state:      utilMCPCacheState{entries: map[utilMCPFetchKey]*utilMCPKeyState{}},
		ttl:        utilMCPFetchCacheTTL,
		maxEntries: utilMCPFetchCacheMaxEntries,
		maxBytes:   utilMCPFetchCacheMaxBytes,
	}
}

// utilMCPFetchKey is Rust's `(String, String)` key: the URL and the
// format. Rust's BTreeMap orders it by URL, then format.
type utilMCPFetchKey struct{ url, format string }

func (a utilMCPFetchKey) less(b utilMCPFetchKey) bool {
	if a.url != b.url {
		return a.url < b.url
	}
	return a.format < b.format
}

type utilMCPCacheState struct {
	generation uint64
	entries    map[utilMCPFetchKey]*utilMCPKeyState
}

// nextGeneration orders cache decisions even when the platform clock ties.
func (s *utilMCPCacheState) nextGeneration() uint64 {
	if s.generation == math.MaxUint64 {
		panic("fetch generation exhausted")
	}
	s.generation++
	return s.generation
}

type utilMCPKeyState struct {
	latest   uint64
	inFlight int
	document *utilMCPCachedFetch
}

// sortedKeys is the BTreeMap's iteration order.
func (s *utilMCPCacheState) sortedKeys() []utilMCPFetchKey {
	keys := make([]utilMCPFetchKey, 0, len(s.entries))
	for key := range s.entries {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].less(keys[j]) })
	return keys
}

func (s *utilMCPCacheState) expire(now time.Time, ttl time.Duration) {
	for key, entry := range s.entries {
		if entry.document != nil && utilMCPInstantDurationSince(now, entry.document.lastUsed) >= ttl {
			entry.document = nil
		}
		if entry.inFlight == 0 && entry.document == nil {
			delete(s.entries, key)
		}
	}
}

// utilMCPInstantDurationSince is Instant::duration_since, which saturates
// to zero when the other instant is later.
func utilMCPInstantDurationSince(now, earlier time.Time) time.Duration {
	return max(now.Sub(earlier), 0)
}

func (s *utilMCPCacheState) enforceLimits(protected utilMCPFetchKey, maxEntries, maxBytes int) {
	for {
		count, bytes := 0, 0
		for _, entry := range s.entries {
			if entry.document != nil {
				count++
				bytes = int(core.SaturatingAddUint64(uint64(bytes), uint64(len(entry.document.content))))
			}
		}
		if count <= maxEntries && bytes <= maxBytes {
			return
		}
		// The lock-owned sequence orders use even if clock readings tie.
		var oldest utilMCPFetchKey
		var oldestUsed uint64
		found := false
		for _, key := range s.sortedKeys() {
			entry := s.entries[key]
			if key == protected || entry.document == nil {
				continue
			}
			if !found || entry.document.lastUsedOrder < oldestUsed {
				oldest, oldestUsed, found = key, entry.document.lastUsedOrder, true
			}
		}
		if !found {
			return
		}
		entry := s.entries[oldest]
		entry.document = nil
		if entry.inFlight == 0 {
			delete(s.entries, oldest)
		}
	}
}

// utilMCPFetchGuard tracks one in-flight fetch (Rust's RAII FetchGuard):
// release runs on every exit path, cancelled and failed fetches included.
type utilMCPFetchGuard struct {
	cache      *utilMCPFetchCache
	key        utilMCPFetchKey
	generation uint64
}

// complete stores the fetched document unless a newer fetch of the same key
// has started since, so an older slow completion cannot overwrite or evict a
// newer cached document.
func (g *utilMCPFetchGuard) complete(document *utilMCPCachedFetch) {
	g.cache.mu.Lock()
	defer g.cache.mu.Unlock()
	g.cache.state.expire(time.Now(), g.cache.ttl)
	state := g.cache.state.entries[g.key]
	if state.latest == g.generation {
		state.document = nil
		if document != nil && len(document.content) <= g.cache.maxBytes {
			document.lastUsedOrder = g.cache.state.nextGeneration()
			state.document = document
		}
		g.cache.state.enforceLimits(g.key, g.cache.maxEntries, g.cache.maxBytes)
	}
}

func (g *utilMCPFetchGuard) release() {
	g.cache.mu.Lock()
	defer g.cache.mu.Unlock()
	state := g.cache.state.entries[g.key]
	state.inFlight--
	if state.inFlight == 0 && state.document == nil {
		delete(g.cache.state.entries, g.key)
	}
}

type utilMCPCachedFetch struct {
	finalURL      string
	status        int
	statusText    string
	contentType   string
	bytes         int
	content       string
	notice        string
	hasNotice     bool
	lastUsed      time.Time
	lastUsedOrder uint64
}

// page returns one page of the document and whether more remains.
func (d *utilMCPCachedFetch) page(address, format string, offset, maxChars uint64, cached bool, started time.Time) (jsonvalue.Object, bool) {
	total := uint64(utf8.RuneCountInString(d.content))
	start := min(offset, total)
	taken := min(maxChars, total-start)
	from := utilMCPAdvanceRunes(d.content, 0, start)
	page := d.content[from:utilMCPAdvanceRunes(d.content, from, taken)]
	next := core.SaturatingAddUint64(offset, taken)
	truncated := next < total
	var nextOffset any
	if truncated {
		nextOffset = next
	}
	result := jsonvalue.Object{
		{Key: "url", Value: address},
		{Key: "final_url", Value: d.finalURL},
		{Key: "status", Value: int64(d.status)},
		{Key: "status_text", Value: d.statusText},
		{Key: "content_type", Value: d.contentType},
		{Key: "bytes", Value: int64(d.bytes)},
		{Key: "duration_ms", Value: time.Since(started).Milliseconds()},
		{Key: "format", Value: format},
		{Key: "content", Value: page},
		{Key: "offset", Value: offset},
		{Key: "next_offset", Value: nextOffset},
		{Key: "total_chars", Value: total},
		{Key: "truncated", Value: truncated},
		{Key: "cached", Value: cached},
	}
	if d.hasNotice {
		result = append(result, jsonvalue.Member{Key: "notice", Value: d.notice})
	}
	return result, truncated
}

// utilMCPAdvanceRunes is the byte index `count` characters after byte index
// `from`, or the end of the text.
func utilMCPAdvanceRunes(text string, from int, count uint64) int {
	index := from
	for ; count > 0 && index < len(text); count-- {
		_, width := utf8.DecodeRuneInString(text[index:])
		index += width
	}
	return index
}

// utilMCPDetectNotice describes a blocked or unreadable fetch: HTTP
// 401/403/429, an anti-bot challenge, and minimal OpenGraph/SPA/JavaScript
// stub HTML, so the model is not left with silently empty content.
func utilMCPDetectNotice(status int, html bool, format, raw, content string) (string, bool) {
	if status == 401 || status == 403 {
		return "The origin denied or blocked the automated HTTP request; authentication or browser verification may be required.", true
	}
	if status == 429 {
		return "The origin rate-limited the request.", true
	}
	lower := core.ASCIILowercase(raw)
	containsAny := func(needles ...string) bool {
		for _, needle := range needles {
			if strings.Contains(lower, needle) {
				return true
			}
		}
		return false
	}
	if status == 503 && containsAny("just a moment", "checking your browser", "cf-browser-verification", "challenge-platform") {
		return "The origin returned an anti-bot or browser verification challenge.", true
	}
	if status < 200 || status >= 300 || !html || format == "raw" {
		return "", false
	}
	count := utf8.RuneCountInString(strings.TrimFunc(content, unicode.IsSpace))
	if count < 600 && containsAny(
		"enable javascript",
		"javascript is required",
		"javascript must be enabled",
		"please turn javascript on",
		"you need to enable javascript",
		"checking your browser",
		"cf-browser-verification",
		"challenge-platform",
	) {
		return "The page appears to require JavaScript or browser verification.", true
	}
	if count == 0 && len(strings.TrimFunc(raw, unicode.IsSpace)) > 200 {
		return "HTML conversion produced no readable text; the page likely renders its content with JavaScript.", true
	}
	if count < 200 &&
		!containsAny("<h1", "<h2", "<h3", "<h4", "<h5", "<h6", "<p>", "<p ", "<article", "<main", "<pre", "<table") &&
		containsAny(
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
		) {
		return "The page returned minimal HTML with metadata or shell markers; it may be a link-preview stub or require JavaScript to render.", true
	}
	return "", false
}

// utilMCPDecodeBody undoes the Content-Encoding reqwest's gzip and brotli
// features decode (tower-http's Decompression): the first Content-Encoding
// value, exactly `gzip` or `br`. Anything else is left as received. Like
// async-compression's decoders, which do not read more than one member, it
// decodes the first gzip member or brotli stream and ignores whatever
// follows it.
func utilMCPDecodeBody(header http.Header, body io.Reader) (io.Reader, error) {
	switch header.Get("Content-Encoding") {
	case "gzip":
		reader, err := gzip.NewReader(body)
		if err != nil {
			return nil, err
		}
		reader.Multistream(false)
		return reader, nil
	case "br":
		return utilMCPBrotliFirstStream{brotli.NewReader(body)}, nil
	}
	return body, nil
}

// utilMCPBrotliFirstStream ends the body where its first brotli stream
// does. The decoder reports input after the stream as an error once all of the
// stream's output has been delivered; that is the end of the body here.
//
// github.com/andybalholm/brotli v1.3.0 does not export that error, so it is
// recognised by its text, "brotli: excessive input". A module update that
// rewords it would make a response with bytes after its stream fail instead of
// ending; TestUtilMcpHttpNegotiationAndDecoding (the brotli trailer and
// two-stream cases) pins the behaviour, so check it when the module changes.
type utilMCPBrotliFirstStream struct{ reader *brotli.Reader }

func (s utilMCPBrotliFirstStream) Read(p []byte) (int, error) {
	n, err := s.reader.Read(p)
	if err != nil && err.Error() == "brotli: excessive input" {
		return n, io.EOF
	}
	return n, err
}

func utilMCPWebFetch(ctx context.Context, cache *utilMCPFetchCache, arguments any) (any, error) {
	address, err := utilMCPRequired(arguments, "url")
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("URL must use HTTP or HTTPS")
	}
	format, ok := utilMCPStr(arguments, "format")
	if !ok {
		format = "markdown"
	}
	if format != "markdown" && format != "text" && format != "raw" {
		return nil, errors.New("invalid format")
	}
	offset, _ := utilMCPU64(arguments, "offset")
	maxChars, ok := utilMCPU64(arguments, "max_chars")
	if !ok {
		maxChars = 32768
	}
	if maxChars == 0 {
		return nil, errors.New("max_chars must be positive")
	}
	started := time.Now()
	key := utilMCPFetchKey{url: address, format: format}
	guard, served, cachedPage := cache.begin(key, address, format, offset, maxChars, started)
	if served {
		return cachedPage, nil
	}
	defer guard.release()
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > utilMCPWebFetchRedirects {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "mjolnir-web-fetch/1.0")
	if format == "markdown" {
		request.Header.Set("Accept", "text/markdown, text/html;q=0.9, text/plain;q=0.8, */*;q=0.1")
	} else {
		request.Header.Set("Accept", "text/html, application/xhtml+xml, text/plain;q=0.9, */*;q=0.1")
	}
	request.Header.Set("Accept-Language", "en-US,en;q=0.9")
	// reqwest's gzip and brotli features ask for `gzip,br` and decode what
	// comes back; naming it here also keeps net/http from decoding gzip
	// itself, so one path decodes both.
	request.Header.Set("Accept-Encoding", "gzip,br")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	finalURL := response.Request.URL.String()
	contentType := response.Header.Get("Content-Type")
	decoded, err := utilMCPDecodeBody(response.Header, response.Body)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(decoded)
	if err != nil {
		return nil, err
	}
	raw := core.LossyUTF8(body)
	contentTypeLower := core.ASCIILowercase(contentType)
	leading := core.ASCIILowercase(strings.TrimLeftFunc(raw, unicode.IsSpace))
	html := strings.Contains(contentTypeLower, "html")
	if !html {
		explicit := false
		for _, kind := range []string{"markdown", "text/plain", "json"} {
			explicit = explicit || strings.Contains(contentTypeLower, kind)
		}
		html = !explicit && (strings.HasPrefix(leading, "<!doctype") || strings.HasPrefix(leading, "<html"))
	}
	content := raw
	if html && format != "raw" {
		var err error
		if format == "markdown" {
			content, err = utilMCPHTMLToMarkdown(raw)
		} else {
			content, err = utilMCPHTMLToText(raw)
		}
		if err != nil {
			return nil, err
		}
	}
	notice, hasNotice := utilMCPDetectNotice(response.StatusCode, html, format, raw, content)
	document := &utilMCPCachedFetch{
		finalURL:    finalURL,
		status:      response.StatusCode,
		statusText:  utilMCPCanonicalReasons[response.StatusCode],
		contentType: contentType,
		bytes:       len(body),
		content:     content,
		notice:      notice,
		hasNotice:   hasNotice,
		lastUsed:    time.Now(),
	}
	result, truncated := document.page(address, format, offset, maxChars, false, started)
	if truncated {
		guard.complete(document)
	} else {
		guard.complete(nil)
	}
	return result, nil
}

// begin takes the cache lock once to decide the fetch: an offset call that
// finds a cached document is served from it (served is true, and the page is
// returned); any other call registers a new generation for the key and
// returns the guard that tracks it.
func (c *utilMCPFetchCache) begin(key utilMCPFetchKey, address, format string, offset, maxChars uint64, started time.Time) (guard *utilMCPFetchGuard, served bool, page jsonvalue.Object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state.expire(started, c.ttl)
	if entry := c.state.entries[key]; offset > 0 && entry != nil && entry.document != nil {
		entry.document.lastUsed = started
		entry.document.lastUsedOrder = c.state.nextGeneration()
		page, truncated := entry.document.page(address, format, offset, maxChars, true, started)
		if !truncated {
			entry.document = nil
			if entry.inFlight == 0 {
				delete(c.state.entries, key)
			}
		}
		return nil, true, page
	}
	generation := c.state.nextGeneration()
	entry := c.state.entries[key]
	if entry == nil {
		entry = &utilMCPKeyState{}
		c.state.entries[key] = entry
	}
	entry.latest = generation
	entry.inFlight++
	if offset == 0 {
		entry.document = nil
	}
	return &utilMCPFetchGuard{cache: c, key: key, generation: generation}, false, nil
}

// utilMCPCanonicalReasons is the http crate's StatusCode::canonical_reason
// table (http 1.4.1), which differs from Go's http.StatusText for 203, 413,
// 414 and 416. An unlisted status has no reason ("").
var utilMCPCanonicalReasons = map[int]string{
	100: "Continue",
	101: "Switching Protocols",
	102: "Processing",
	103: "Early Hints",
	200: "OK",
	201: "Created",
	202: "Accepted",
	203: "Non Authoritative Information",
	204: "No Content",
	205: "Reset Content",
	206: "Partial Content",
	207: "Multi-Status",
	208: "Already Reported",
	226: "IM Used",
	300: "Multiple Choices",
	301: "Moved Permanently",
	302: "Found",
	303: "See Other",
	304: "Not Modified",
	305: "Use Proxy",
	307: "Temporary Redirect",
	308: "Permanent Redirect",
	400: "Bad Request",
	401: "Unauthorized",
	402: "Payment Required",
	403: "Forbidden",
	404: "Not Found",
	405: "Method Not Allowed",
	406: "Not Acceptable",
	407: "Proxy Authentication Required",
	408: "Request Timeout",
	409: "Conflict",
	410: "Gone",
	411: "Length Required",
	412: "Precondition Failed",
	413: "Payload Too Large",
	414: "URI Too Long",
	415: "Unsupported Media Type",
	416: "Range Not Satisfiable",
	417: "Expectation Failed",
	418: "I'm a teapot",
	421: "Misdirected Request",
	422: "Unprocessable Entity",
	423: "Locked",
	424: "Failed Dependency",
	425: "Too Early",
	426: "Upgrade Required",
	428: "Precondition Required",
	429: "Too Many Requests",
	431: "Request Header Fields Too Large",
	451: "Unavailable For Legal Reasons",
	500: "Internal Server Error",
	501: "Not Implemented",
	502: "Bad Gateway",
	503: "Service Unavailable",
	504: "Gateway Timeout",
	505: "HTTP Version Not Supported",
	506: "Variant Also Negotiates",
	507: "Insufficient Storage",
	508: "Loop Detected",
	510: "Not Extended",
	511: "Network Authentication Required",
}
