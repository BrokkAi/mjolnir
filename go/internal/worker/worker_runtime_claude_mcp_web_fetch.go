// Port of mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs.

//go:build unix

package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/jaytaylor/html2text"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// claudeMCPHTMLEntityRestore undoes the base plugin's text transformer,
// which writes `<`, `>` and `&` in text as `&lt;`, `&gt;` and `&amp;`; htmd
// leaves them as they are. The base plugin replaces every `&` in text, so in
// its output each `&` starts one of these three entities, and one
// left-to-right pass over them restores the text exactly, whatever else it
// holds. None of their characters is one the converter marks for Markdown
// escaping, so the marks it adds between the two transformers leave them
// whole.
var claudeMCPHTMLEntityRestore = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")

// claudeMCPHTMLToMarkdown is htmd's HtmlToMarkdown with script, style,
// noscript and template skipped.
func claudeMCPHTMLToMarkdown(html string) (string, error) {
	conv := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(), commonmark.NewCommonmarkPlugin()))
	for _, tag := range []string{"script", "style", "noscript", "template"} {
		conv.Register.TagType(tag, converter.TagTypeRemove, converter.PriorityStandard)
	}
	// After the base plugin's transformer, which runs at PriorityStandard.
	conv.Register.TextTransformer(func(_ converter.Context, content string) string {
		return claudeMCPHTMLEntityRestore.Replace(content)
	}, converter.PriorityStandard+10)
	return conv.ConvertString(html)
}

func claudeMCPASCIILower(text string) string {
	bytes := []byte(text)
	for i, b := range bytes {
		if b >= 'A' && b <= 'Z' {
			bytes[i] = b + ('a' - 'A')
		}
	}
	return string(bytes)
}

// claudeMCPHTMLToText is html2text's plain rendering with no line width.
func claudeMCPHTMLToText(html string) (string, error) {
	return html2text.FromString(html, html2text.Options{})
}

// claudeMCPWebFetchRedirects is reqwest's `Policy::limited(10)`.
const claudeMCPWebFetchRedirects = 10

func claudeMCPWebFetch(ctx context.Context, arguments any) (any, error) {
	address, err := claudeMCPRequired(arguments, "url")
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
	format, ok := claudeMCPStr(arguments, "format")
	if !ok {
		format = "markdown"
	}
	if format != "markdown" && format != "text" && format != "raw" {
		return nil, errors.New("invalid format")
	}
	offset, _ := claudeMCPU64(arguments, "offset")
	maxChars, ok := claudeMCPU64(arguments, "max_chars")
	if !ok {
		maxChars = 32768
	}
	if maxChars == 0 {
		return nil, errors.New("max_chars must be positive")
	}
	started := time.Now()
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > claudeMCPWebFetchRedirects {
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
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	finalURL := response.Request.URL.String()
	contentType := response.Header.Get("Content-Type")
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	raw := core.LossyUTF8(body)
	leading := claudeMCPASCIILower(strings.TrimLeftFunc(raw, unicode.IsSpace))
	html := strings.Contains(contentType, "html") || strings.HasPrefix(leading, "<!doctype") || strings.HasPrefix(leading, "<html")
	content := raw
	if html && format != "raw" {
		var err error
		if format == "markdown" {
			content, err = claudeMCPHTMLToMarkdown(raw)
		} else {
			content, err = claudeMCPHTMLToText(raw)
		}
		if err != nil {
			return nil, err
		}
	}
	runes := []rune(content)
	total := uint64(len(runes))
	start := min(offset, total)
	stop := min(start+maxChars, total)
	page := string(runes[start:stop])
	next := offset + (stop - start)
	if next < offset {
		next = ^uint64(0)
	}
	var nextOffset any
	if next < total {
		nextOffset = next
	}
	return jsonvalue.Object{
		{Key: "url", Value: address},
		{Key: "final_url", Value: finalURL},
		{Key: "status", Value: int64(response.StatusCode)},
		{Key: "status_text", Value: claudeMCPCanonicalReasons[response.StatusCode]},
		{Key: "content_type", Value: contentType},
		{Key: "bytes", Value: int64(len(body))},
		{Key: "duration_ms", Value: time.Since(started).Milliseconds()},
		{Key: "format", Value: format},
		{Key: "content", Value: page},
		{Key: "offset", Value: offset},
		{Key: "next_offset", Value: nextOffset},
		{Key: "total_chars", Value: total},
		{Key: "truncated", Value: next < total},
	}, nil
}

// claudeMCPCanonicalReasons is the http crate's StatusCode::canonical_reason
// table (http 1.4.1), which differs from Go's http.StatusText for 203, 413,
// 414 and 416. An unlisted status has no reason ("").
var claudeMCPCanonicalReasons = map[int]string{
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
