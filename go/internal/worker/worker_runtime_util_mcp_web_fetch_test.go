package worker

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func TestUtilMcpHttpRedirectHtmlUnicodePaging(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			for n := range 5 {
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				// Read the whole header block: the client may split its request.
				var request []byte
				chunk := make([]byte, 1024)
				for !bytes.Contains(request, []byte("\r\n\r\n")) {
					read, err := stream.Read(chunk)
					if err != nil || read == 0 {
						return fmt.Errorf("request ended before its headers: %v", err)
					}
					request = append(request, chunk[:read]...)
				}
				body := "<html><script src='ignored'></script><h1>hé😀</h1><p><a data-href='https://wrong.example' href='https://example.com'>link &amp; more</a><code>x</code></p><script>bad; if (a < b) { console.log(1); }</script><p>after x < y</p><a title=\"a > b\" href=\"/docs\">Docs</a></html>"
				reply := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
				if n == 0 {
					reply = fmt.Sprintf("HTTP/1.1 302 Found\r\nLocation: http://%s/final\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", address)
				}
				if _, err := stream.Write([]byte(reply)); err != nil {
					return err
				}
				// Rust shuts the write side down, ending the response cleanly.
				if tcp, ok := stream.(*net.TCPConn); ok {
					if err := tcp.CloseWrite(); err != nil {
						return err
					}
				}
				stream.Close()
			}
			return nil
		}()
	}()
	cache := newUtilMCPFetchCache()
	result, err := utilMCPWebFetch(context.Background(), cache, jsonvalue.Object{
		{Key: "url", Value: "http://" + address + "/"}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(3)},
	})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(jsonvalue.Object)
	content, _ := object.Get("content")
	next, _ := object.Get("next_offset")
	final, _ := object.Get("final_url")
	if content != "hé😀" || next != uint64(5) || !strings.HasSuffix(final.(string), "/final") {
		t.Fatalf("%v", object)
	}
	if _, ok := object.Get("notice"); ok {
		t.Fatalf("%v", object)
	}
	whole, err := utilMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}})
	if err != nil {
		t.Fatal(err)
	}
	text, _ := whole.(jsonvalue.Object).Get("content")
	for _, wanted := range []string{"# hé😀", "[link & more](https://example.com)", "`x`", "[Docs](/docs \"a > b\")", "x < y"} {
		if !strings.Contains(text.(string), wanted) {
			t.Fatalf("%q lacks %q", text, wanted)
		}
	}
	if strings.Contains(text.(string), "bad") || strings.Contains(text.(string), "console.log") || !strings.Contains(text.(string), "after") ||
		strings.Contains(text.(string), `b" href=`) {
		t.Fatal(text)
	}
	plain, err := utilMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}, {Key: "format", Value: "text"}})
	if err != nil {
		t.Fatal(err)
	}
	plainText, _ := plain.(jsonvalue.Object).Get("content")
	if p := plainText.(string); !strings.Contains(p, "hé😀") || !strings.Contains(p, "Docs") || !strings.Contains(p, "x < y") ||
		strings.Contains(p, "[Docs]") || strings.Contains(p, "console.log") {
		t.Fatalf("%q", p)
	}
	raw, err := utilMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}, {Key: "format", Value: "raw"}})
	if err != nil {
		t.Fatal(err)
	}
	if rawText, _ := raw.(jsonvalue.Object).Get("content"); !strings.Contains(rawText.(string), "<script>bad;") {
		t.Fatalf("%q", rawText)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if _, err := utilMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "file:///etc/passwd"}}); err == nil {
		t.Fatal("a file URL was fetched")
	}
}

// utilMCPTestResponse is one canned answer: the status line and headers
// after "HTTP/1.1 ", and the body.
type utilMCPTestResponse struct {
	headers string
	body    []byte
}

// utilMCPTestServed is what utilMCPTestServe saw: the lowercased
// requests, in order, or the error that ended the server.
type utilMCPTestServed struct {
	requests []string
	err      error
}

// utilMCPTestServe answers one request per response, in order, each on its
// own connection, and returns the URL and the channel that yields the
// requests it saw (Rust's test-only serve).
func utilMCPTestServe(t *testing.T, responses []utilMCPTestResponse) (string, <-chan utilMCPTestServed) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	served := make(chan utilMCPTestServed, 1)
	go func() {
		var requests []string
		for _, response := range responses {
			stream, err := listener.Accept()
			if err != nil {
				served <- utilMCPTestServed{err: err}
				return
			}
			request := make([]byte, 4096)
			n, err := stream.Read(request)
			if err != nil {
				stream.Close()
				served <- utilMCPTestServed{err: err}
				return
			}
			requests = append(requests, strings.ToLower(string(request[:n])))
			head := fmt.Sprintf("HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", response.headers, len(response.body))
			_, err = stream.Write(append([]byte(head), response.body...))
			stream.Close()
			if err != nil {
				served <- utilMCPTestServed{err: err}
				return
			}
		}
		served <- utilMCPTestServed{requests: requests}
	}()
	return "http://" + listener.Addr().String() + "/", served
}

func utilMCPTestFinish(t *testing.T, served <-chan utilMCPTestServed) []string {
	t.Helper()
	result := <-served
	if result.err != nil {
		t.Fatal(result.err)
	}
	return result.requests
}

func utilMCPTestFetch(t *testing.T, cache *utilMCPFetchCache, arguments jsonvalue.Object) jsonvalue.Object {
	t.Helper()
	result, err := utilMCPWebFetch(context.Background(), cache, arguments)
	if err != nil {
		t.Fatal(err)
	}
	return result.(jsonvalue.Object)
}

func utilMCPTestField(t *testing.T, object jsonvalue.Object, key string) any {
	t.Helper()
	value, ok := object.Get(key)
	if !ok {
		t.Fatalf("%v has no %q", object, key)
	}
	return value
}

// utilMCPTestCacheEntries is the number of keys the cache holds.
func utilMCPTestCacheEntries(cache *utilMCPFetchCache) int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.state.entries)
}

func TestUtilMcpHttpNegotiationAndDecoding(t *testing.T) {
	// Both compressed bodies decode to <html><h1>Compressed</h1></html>.
	gzipBody := []byte{
		31, 139, 8, 0, 0, 0, 0, 0, 2, 255, 179, 201, 40, 201, 205, 177, 179, 201, 48, 180, 115,
		206, 207, 45, 40, 74, 45, 46, 78, 77, 177, 209, 7, 114, 129, 4, 72, 6, 0, 186, 80, 81,
		108, 32, 0, 0, 0,
	}
	brotliBody := []byte{
		139, 15, 128, 60, 104, 116, 109, 108, 62, 60, 104, 49, 62, 67, 111, 109, 112, 114, 101,
		115, 115, 101, 100, 60, 47, 104, 49, 62, 60, 47, 104, 116, 109, 108, 62, 3,
	}
	// reqwest decodes the first gzip member or brotli stream and ignores what
	// follows it: trailing bytes are not an error, and a second member is not
	// read.
	var secondMember bytes.Buffer
	secondWriter := gzip.NewWriter(&secondMember)
	if _, err := secondWriter.Write([]byte("<html><h1>Second</h1></html>")); err != nil || secondWriter.Close() != nil {
		t.Fatal("compress the second member")
	}
	withTrailer := func(body []byte, trailer ...byte) []byte {
		return append(slices.Clone(body), trailer...)
	}
	markdown := []byte("<html Markdown remains unchanged")
	url, served := utilMCPTestServe(t, []utilMCPTestResponse{
		{"200 OK\r\nContent-Type: text/markdown", markdown},
		{"200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip", gzipBody},
		{"200 OK\r\nContent-Type: text/html\r\nContent-Encoding: br", brotliBody},
		{"200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip", withTrailer(gzipBody, 'j', 'u', 'n', 'k')},
		{"200 OK\r\nContent-Type: text/html\r\nContent-Encoding: br", withTrailer(brotliBody, 'j')},
		{"200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip", withTrailer(gzipBody, secondMember.Bytes()...)},
		{"200 OK\r\nContent-Type: text/plain", []byte("raw")},
	})
	cache := newUtilMCPFetchCache()
	first := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
	if got := utilMCPTestField(t, first, "content"); got != string(markdown) {
		t.Fatalf("%q", got)
	}
	for range 5 {
		result := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
		if content := utilMCPTestField(t, result, "content").(string); !strings.Contains(content, "# Compressed") {
			t.Fatalf("%q", content)
		}
		if got := utilMCPTestField(t, result, "bytes"); got != int64(32) {
			t.Fatalf("%v", got)
		}
	}
	utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "format", Value: "raw"}})
	requests := utilMCPTestFinish(t, served)
	if len(requests) != 7 {
		t.Fatalf("%d requests", len(requests))
	}
	if !strings.Contains(requests[0], "accept: text/markdown, text/html;q=0.9") {
		t.Fatal(requests[0])
	}
	if !strings.Contains(requests[0], "accept-language: en-us,en;q=0.9") {
		t.Fatal(requests[0])
	}
	if !strings.Contains(requests[6], "accept: text/html, application/xhtml+xml") {
		t.Fatal(requests[6])
	}
	if strings.Contains(requests[6], "text/markdown") {
		t.Fatal(requests[6])
	}
}

func TestUtilMcpHttpPaginationCacheRefreshAndEviction(t *testing.T) {
	response := utilMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	url, served := utilMCPTestServe(t, []utilMCPTestResponse{response, response, response})
	cache := newUtilMCPFetchCache()
	first := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
	if got := utilMCPTestField(t, first, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	second := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(4)}, {Key: "max_chars", Value: int64(4)}})
	if got := utilMCPTestField(t, second, "content"); got != "efgh" {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, second, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	last := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(8)}, {Key: "max_chars", Value: int64(4)}})
	if got := utilMCPTestField(t, last, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, last, "truncated"); got != false {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	fresh := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
	if got := utilMCPTestField(t, fresh, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	refresh := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
	if got := utilMCPTestField(t, refresh, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	if got := len(utilMCPTestFinish(t, served)); got != 3 {
		t.Fatalf("%d requests", got)
	}
}

func TestUtilMcpHttpNoticesForStubsAndBlocks(t *testing.T) {
	cases := []struct{ status, body, expected string }{
		{
			"200 OK",
			"<html><meta property=\"og:title\" content=\"chat\"><body><a href=\"/\">Check out this chat</a></body></html>",
			"stub",
		},
		{
			"200 OK",
			"<html><div id=\"root\"></div><script src=\"app.js\"></script></html>",
			"shell",
		},
		{
			"200 OK",
			"<html><p>You need to enable JavaScript</p></html>",
			"JavaScript",
		},
		{"403 Forbidden", "forbidden", "blocked"},
		{"401 Unauthorized", "unauthorized", "authentication"},
		{"429 Too Many Requests", "slow down", "rate-limited"},
		{"503 Service Unavailable", "Just a moment", "challenge"},
	}
	responses := make([]utilMCPTestResponse, 0, len(cases))
	for _, c := range cases {
		responses = append(responses, utilMCPTestResponse{c.status + "\r\nContent-Type: text/html", []byte(c.body)})
	}
	url, served := utilMCPTestServe(t, responses)
	cache := newUtilMCPFetchCache()
	for _, c := range cases {
		result := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
		notice, ok := result.Get("notice")
		if !ok || !strings.Contains(notice.(string), c.expected) {
			t.Fatalf("%v", result)
		}
	}
	utilMCPTestFinish(t, served)
}

func TestUtilMcpHttpOlderFetchCannotReplaceNewerCache(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	url := "http://" + listener.Addr().String() + "/"
	firstAccepted := make(chan struct{})
	releaseOld := make(chan struct{})
	server := make(chan error, 1)
	go func() {
		server <- func() error {
			buffer := make([]byte, 4096)
			old, err := listener.Accept()
			if err != nil {
				return err
			}
			defer old.Close()
			if n, err := old.Read(buffer); err != nil || n == 0 {
				return fmt.Errorf("the old request was not read: %v", err)
			}
			close(firstAccepted)
			newer, err := listener.Accept()
			if err != nil {
				return err
			}
			defer newer.Close()
			if n, err := newer.Read(buffer); err != nil || n == 0 {
				return fmt.Errorf("the new request was not read: %v", err)
			}
			if _, err := newer.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 11\r\nConnection: close\r\n\r\nnew-content")); err != nil {
				return err
			}
			<-releaseOld
			_, err = old.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 3\r\nConnection: close\r\n\r\nold"))
			return err
		}()
	}()
	cache := newUtilMCPFetchCache()
	oldResult := make(chan jsonvalue.Object, 1)
	go func() {
		result, err := utilMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
		if err != nil {
			t.Error(err)
			close(oldResult)
			return
		}
		oldResult <- result.(jsonvalue.Object)
	}()
	<-firstAccepted
	newer := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
	if got := utilMCPTestField(t, newer, "content"); got != "new-" {
		t.Fatalf("%v", got)
	}
	close(releaseOld)
	old, ok := <-oldResult
	if !ok {
		t.FailNow()
	}
	if got := utilMCPTestField(t, old, "content"); got != "old" {
		t.Fatalf("%v", got)
	}
	page := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(4)}, {Key: "max_chars", Value: int64(10)}})
	if got := utilMCPTestField(t, page, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, page, "content"); got != "content" {
		t.Fatalf("%v", got)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
	if got := utilMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
}

func TestUtilMcpHttpExpiredCacheRefetches(t *testing.T) {
	response := utilMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	url, served := utilMCPTestServe(t, []utilMCPTestResponse{response, response})
	// Zero TTL expires entries immediately on the next access.
	cache := newUtilMCPFetchCache()
	cache.ttl = 0
	utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(2)}})
	page := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}})
	if got := utilMCPTestField(t, page, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, page, "content"); got != "cd" {
		t.Fatalf("%v", got)
	}
	if got := len(utilMCPTestFinish(t, served)); got != 2 {
		t.Fatalf("%d requests", got)
	}
}

func TestUtilMcpHttpCacheLruEntryAndByteLimits(t *testing.T) {
	response := utilMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	responses := make([]utilMCPTestResponse, 6)
	for i := range responses {
		responses[i] = response
	}
	base, served := utilMCPTestServe(t, responses)
	cache := newUtilMCPFetchCache()
	cache.maxEntries = 2
	cache.maxBytes = 20
	a, b, c := base+"a", base+"b", base+"c"
	for _, url := range []string{a, b} {
		utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(2)}})
	}
	hit := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: a}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}})
	if got := utilMCPTestField(t, hit, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	// Force equal clock readings: eviction must still honor the later hit.
	cache.mu.Lock()
	cache.state.entries[utilMCPFetchKey{a, "markdown"}].document.lastUsed = cache.state.entries[utilMCPFetchKey{b, "markdown"}].document.lastUsed
	cache.mu.Unlock()
	utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: c}, {Key: "max_chars", Value: int64(2)}})
	cache.mu.Lock()
	if len(cache.state.entries) != 2 {
		t.Fatalf("%d entries", len(cache.state.entries))
	}
	if _, ok := cache.state.entries[utilMCPFetchKey{b, "markdown"}]; ok {
		t.Fatal("the least recently used entry was kept")
	}
	cache.mu.Unlock()
	if got := utilMCPTestField(t, utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: a}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}}), "cached"); got != true {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: b}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}}), "cached"); got != false {
		t.Fatalf("%v", got)
	}
	// Byte pressure evicts older documents even when the entry limit allows more.
	byteCache := newUtilMCPFetchCache()
	byteCache.maxEntries = 4
	byteCache.maxBytes = 15
	utilMCPTestFetch(t, byteCache, jsonvalue.Object{{Key: "url", Value: a}, {Key: "max_chars", Value: int64(2)}})
	utilMCPTestFetch(t, byteCache, jsonvalue.Object{{Key: "url", Value: b}, {Key: "max_chars", Value: int64(2)}})
	byteCache.mu.Lock()
	if len(byteCache.state.entries) != 1 {
		t.Fatalf("%d entries", len(byteCache.state.entries))
	}
	if _, ok := byteCache.state.entries[utilMCPFetchKey{b, "markdown"}]; !ok {
		t.Fatal("the newest entry was evicted")
	}
	byteCache.mu.Unlock()
	if got := len(utilMCPTestFinish(t, served)); got != 6 {
		t.Fatalf("%d requests", got)
	}
}

func TestUtilMcpHttpOversizedDocumentIsServedWithoutRetention(t *testing.T) {
	response := utilMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	url, served := utilMCPTestServe(t, []utilMCPTestResponse{response, response})
	cache := newUtilMCPFetchCache()
	cache.maxBytes = 5
	page := utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(2)}})
	if got := utilMCPTestField(t, page, "content"); got != "ab" {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, page, "truncated"); got != true {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	page = utilMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}})
	if got := utilMCPTestField(t, page, "content"); got != "cd" {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestField(t, page, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	if got := utilMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	if got := len(utilMCPTestFinish(t, served)); got != 2 {
		t.Fatalf("%d requests", got)
	}
}
