// Port of mj-worker/src/worker_runtime/claude_mcp/web_fetch.rs.

//go:build unix

package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// claudeMCPParseRadix is Rust's `u32::from_str_radix`: an optional `+` and
// digits of the radix that fit.
func claudeMCPParseRadix(text string, radix int) (rune, bool) {
	digits := strings.TrimPrefix(text, "+")
	if digits == "" || strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
		return 0, false
	}
	value, err := strconv.ParseUint(digits, radix, 32)
	if err != nil {
		return 0, false
	}
	return rune(value), true
}

// claudeMCPChar is Rust's `char::from_u32`.
func claudeMCPChar(value rune) (rune, bool) {
	if value > unicode.MaxRune || (value >= 0xD800 && value <= 0xDFFF) {
		return 0, false
	}
	return value, true
}

func claudeMCPEntities(text string) string {
	var out strings.Builder
	rest := text
	for {
		i := strings.IndexByte(rest, '&')
		if i < 0 {
			break
		}
		out.WriteString(rest[:i])
		rest = rest[i:]
		limit := min(16, len(rest))
		for limit < len(rest) && !utf8.RuneStart(rest[limit]) {
			limit--
		}
		if end := strings.IndexByte(rest[:limit], ';'); end >= 0 {
			entity := rest[1:end]
			decoded, ok := rune(0), false
			switch entity {
			case "amp":
				decoded, ok = '&', true
			case "lt":
				decoded, ok = '<', true
			case "gt":
				decoded, ok = '>', true
			case "quot":
				decoded, ok = '"', true
			case "apos", "#39":
				decoded, ok = '\'', true
			case "nbsp":
				decoded, ok = ' ', true
			default:
				var value rune
				var parsed bool
				if hex, found := strings.CutPrefix(entity, "#x"); found {
					value, parsed = claudeMCPParseRadix(hex, 16)
				} else if hex, found := strings.CutPrefix(entity, "#X"); found {
					value, parsed = claudeMCPParseRadix(hex, 16)
				}
				if !parsed {
					if decimal, found := strings.CutPrefix(entity, "#"); found {
						value, parsed = claudeMCPParseRadix(decimal, 10)
					}
				}
				if parsed {
					decoded, ok = claudeMCPChar(value)
				}
			}
			if ok {
				out.WriteRune(decoded)
				rest = rest[end+1:]
				continue
			}
		}
		out.WriteByte('&')
		rest = rest[1:]
	}
	out.WriteString(rest)
	return out.String()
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

func claudeMCPEndsWithSpace(text string) bool {
	last, size := utf8.DecodeLastRuneInString(text)
	return size > 0 && unicode.IsSpace(last)
}

// claudeMCPLines is Rust's `str::lines`.
func claudeMCPLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// claudeMCPFindClosingTag is the index just past the first `</hidden>`
// (any ASCII case, ASCII whitespace before `>`), -1 when there is none. It
// scans in place.
func claudeMCPFindClosingTag(rest, hidden string) int {
	pos := 0
	for {
		relative := strings.Index(rest[pos:], "</")
		if relative < 0 {
			return -1
		}
		name := pos + relative + 2
		if name+len(hidden) <= len(rest) && strings.EqualFold(rest[name:name+len(hidden)], hidden) &&
			claudeMCPIsASCIIOnly(rest[name:name+len(hidden)]) {
			end := name + len(hidden)
			for end < len(rest) && claudeMCPIsASCIISpace(rest[end]) {
				end++
			}
			if end < len(rest) && rest[end] == '>' {
				return end + 1
			}
		}
		pos = name
	}
}

func claudeMCPIsASCIIOnly(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] >= 0x80 {
			return false
		}
	}
	return true
}

// claudeMCPFindTagEnd is the index of the `>` that closes the tag rest
// starts with, outside quoted attribute values; an unclosed quote falls back
// to the first `>`.
func claudeMCPFindTagEnd(rest string) int {
	var quote byte
	for i := 1; i < len(rest); i++ {
		b := rest[i]
		switch {
		case quote != 0:
			if b == quote {
				quote = 0
			}
		case b == '\'' || b == '"':
			quote = b
		case b == '>':
			return i
		}
	}
	return strings.IndexByte(rest, '>')
}

func claudeMCPConvert(html string, markdown bool) string {
	var out strings.Builder
	rest := html
	var skip *string
	var links []string
	pre := false
	for rest != "" {
		if skip != nil {
			end := claudeMCPFindClosingTag(rest, *skip)
			if end < 0 {
				rest = ""
			} else {
				rest = rest[end:]
			}
			skip = nil
			continue
		}
		if strings.HasPrefix(rest, "<!--") {
			if n := strings.Index(rest, "-->"); n >= 0 {
				rest = rest[n+3:]
			} else {
				rest = ""
			}
			continue
		}
		if strings.HasPrefix(rest, "<") {
			end := claudeMCPFindTagEnd(rest)
			if end < 0 {
				break
			}
			tag := rest[1:end]
			lower := claudeMCPASCIILower(tag)
			closing := strings.HasPrefix(lower, "/")
			name := ""
			if fields := strings.Fields(strings.TrimLeft(lower, "/")); len(fields) > 0 {
				name = strings.TrimRight(fields[0], "/")
			}
			rest = rest[end+1:]
			if slices.Contains([]string{"script", "style", "noscript", "template"}, name) &&
				!closing && !strings.HasSuffix(strings.TrimRightFunc(tag, unicode.IsSpace), "/") {
				hidden := name
				skip = &hidden
				continue
			}
			if markdown {
				switch name {
				case "h1", "h2", "h3", "h4", "h5", "h6":
					out.WriteString("\n\n")
					if !closing {
						out.WriteString(strings.Repeat("#", int(name[1]-'0')))
						out.WriteByte(' ')
					}
				case "a":
					if closing {
						if len(links) > 0 {
							href := links[len(links)-1]
							links = links[:len(links)-1]
							out.WriteString("](" + href + ")")
						}
					} else if href, ok := claudeMCPAttribute(tag, "href"); ok {
						links = append(links, claudeMCPEntities(href))
						out.WriteByte('[')
					}
				case "li":
					out.WriteByte('\n')
					if !closing {
						out.WriteString("- ")
					}
				case "pre":
					out.WriteString("\n```\n")
					pre = !closing
				case "code":
					if !pre {
						out.WriteByte('`')
					}
				}
			}
			if slices.Contains([]string{"p", "div", "br", "tr", "ul", "ol"}, name) {
				out.WriteByte('\n')
			}
			continue
		}
		end := strings.IndexByte(rest, '<')
		if end < 0 {
			end = len(rest)
		}
		if skip != nil {
			rest = rest[end:]
			continue
		}
		text := claudeMCPEntities(rest[:end])
		if pre {
			out.WriteString(text)
		} else {
			whitespace := claudeMCPEndsWithSpace(out.String())
			for _, c := range text {
				if unicode.IsSpace(c) {
					if !whitespace {
						out.WriteByte(' ')
					}
					whitespace = true
				} else {
					out.WriteRune(c)
					whitespace = false
				}
			}
		}
		rest = rest[end:]
	}
	var clean strings.Builder
	blank := false
	for _, line := range claudeMCPLines(out.String()) {
		line = strings.TrimRightFunc(line, unicode.IsSpace)
		if line == "" {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		clean.WriteString(line)
		clean.WriteByte('\n')
	}
	return strings.TrimFunc(clean.String(), unicode.IsSpace)
}

func claudeMCPIsASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
}

func claudeMCPAttribute(tag, key string) (string, bool) {
	lower := claudeMCPASCIILower(tag)
	needle := key + "="
	index := -1
	for from := 0; ; {
		found := strings.Index(lower[from:], needle)
		if found < 0 {
			break
		}
		at := from + found
		if at > 0 && claudeMCPIsASCIISpace(tag[at-1]) {
			index = at
			break
		}
		from = at + len(needle)
	}
	if index < 0 {
		return "", false
	}
	value := tag[index+len(key)+1:]
	if strings.HasPrefix(value, "'") || strings.HasPrefix(value, `"`) {
		quote := value[:1]
		inner, _, _ := strings.Cut(value[1:], quote)
		return inner, true
	}
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return "", false
	}
	return fields[0], true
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
		content = claudeMCPConvert(raw, format == "markdown")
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
		{Key: "status_text", Value: http.StatusText(response.StatusCode)},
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
