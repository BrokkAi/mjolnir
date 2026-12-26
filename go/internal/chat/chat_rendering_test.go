// Tests of mj-chat/src/chat/rendering.rs.

package chat

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func renderingText(lines []Line) []string {
	texts := make([]string, len(lines))
	for i, line := range lines {
		texts[i] = line.String()
	}
	return texts
}

func TestSanitizerRemovesTerminalControlsAndNormalizesCarriageReturns(t *testing.T) {
	if got := sanitizeTerminalText("safe\x1b[31mred\x1b[0m\rnext\u0007"); got != "safered\nnext" {
		t.Fatalf("sanitized = %q", got)
	}
}

// Hard-won: 6c06003: OSC window-title payloads leaked into rendered transcripts
func TestSanitizerConsumesOscPayloadsAndTwoByteEscapes(t *testing.T) {
	cases := []struct{ input, want string }{
		// A build tool setting the window title, terminated by BEL and by ST.
		{"\x1b]0;make: build\x07done", "done"},
		{"\x1b]2;cargo test\x1b\\done", "done"},
		// Charset selection and cursor save/restore.
		{"\x1b(B\x1b)0plain\x1b7saved\x1b8", "plainsaved"},
		// An OSC that is never terminated stops at the line break instead of
		// eating the rest of the transcript.
		{"\x1b]0;title\nnext line", "\nnext line"},
		// An OSC ended by another escape does not swallow that escape's own
		// sequence, and nesting cannot recurse without bound.
		{"\x1b]0;title\x1b[31mred", "red"},
		{strings.Repeat("\x1b]", 50_000), ""},
	}
	for _, c := range cases {
		if got := sanitizeTerminalText(c.input); got != c.want {
			t.Errorf("sanitizeTerminalText(%.40q) = %q, want %q", c.input, got, c.want)
		}
	}
}

// Each row after a line's first says what its break removed, so copying can
// join the rows back: a space between words, nothing inside a word.
func TestWrappedRowsRecordWhatEachBreakRemoved(t *testing.T) {
	rows, _, copies := wrapStyledLineForCopy(RawLine("alpha beta abcdefghijkl"), 8, 2)
	if got, want := renderingText(rows), []string{"alpha", "  beta a", "  bcdefg", "  hijkl"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
	want := []rowCopy{
		{},
		{lead: 2, joins: &rowCopyJoinSpace},
		{lead: 2, joins: &rowCopyJoinCut},
		{lead: 2, joins: &rowCopyJoinCut},
	}
	if !reflect.DeepEqual(copies, want) {
		t.Fatalf("copies = %+v, want %+v", copies, want)
	}
}

func TestGraphemeWrapperNeverSplitsJoinedOrCombiningCharacters(t *testing.T) {
	rendered := renderingText(WrapStyledLine(RawLine("a 👩‍💻 é ｶﾞ z"), 4, 0))
	for _, cluster := range []string{"👩‍💻", "é", "ｶﾞ"} {
		found := false
		for _, line := range rendered {
			if strings.Contains(line, cluster) {
				found = true
			}
		}
		if !found {
			t.Errorf("no row holds %q whole: %q", cluster, rendered)
		}
	}
}

// Plain characters skip the grapheme library, so they must be split exactly as
// the library splits them, whatever stands beside them or in the next span,
// and rows counted without wrapping must be the rows wrapping makes.
func TestPlainTextIsSplitAsTheGraphemeLibraryDoesAndCountedAsItWraps(t *testing.T) {
	atoms := []string{
		"a", " ", "~", "1", "#", "\t", "\r\n", "\r", "\n", "\x1b", "\x7f",
		"\u0301",           // combining acute accent
		"\u200d", "\ufe0f", // zero width joiner, emoji variation selector
		"\ufe0f\u20e3", // makes a digit a keycap
		"\u0600",       // a mark that joins the character after it
		"é", "я", "—", "→", "│", "界", "あ", "ー", "。", "Ａ", "ｶﾞ", "\u3000",
		"가", "\u1100", "\u11a8", // a Hangul syllable, and jamo that join one
		"👩\u200d💻", "🇫🇷", "\xff",
	}
	check := func(spans ...string) {
		t.Helper()
		line := Line{}
		var want []string
		for _, text := range spans {
			line.Spans = append(line.Spans, Span{Content: text})
			width := 0
			for rest := text; rest != ""; {
				cluster, libraryWidth := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
				if size, _ := plainCluster(cluster); size > 0 && (size != len(cluster) || displayWidth(cluster) != libraryWidth) {
					t.Fatalf("%q is %d wide, the library has %d", cluster, displayWidth(cluster), libraryWidth)
				}
				want = append(want, cluster)
				width += displayWidth(cluster)
				rest = rest[len(cluster):]
			}
			if got := displayWidth(text); got != width {
				t.Fatalf("%q is %d wide, its clusters are %d", text, got, width)
			}
		}
		buffer := newStyledBuffer(&line)
		var got []string
		for next := range buffer.graphemes() {
			cluster := buffer.text[next.start:next.end]
			got = append(got, cluster)
			if int(next.width) != displayWidth(cluster) || next.whitespace != (strings.TrimSpace(cluster) == "") {
				t.Fatalf("%q in %q: width %d, whitespace %v", cluster, spans, next.width, next.whitespace)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%q split into %q, the library has %q", spans, got, want)
		}
	}
	checkCount := func(text string, width, indent int) {
		t.Helper()
		if got, want := plainRowCount(text, width, indent), len(WrapStyledLine(LineFrom(RawSpan(text)), width, indent)); got != want {
			t.Fatalf("%q at width %d, indent %d: counted %d rows, wrapped into %d", text, width, indent, got, want)
		}
	}
	for character := rune(utf8.RuneSelf); character <= utf8.MaxRune; character++ {
		if plainRuneWidth(character) == 0 {
			continue
		}
		text := string(character)
		check(text + text + "a" + text)
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 10_000 {
		var text strings.Builder
		for range random.IntN(60) {
			// Mostly letters, so words of every length meet the row's end.
			atom := "w"
			switch random.IntN(4) {
			case 0:
				atom = " "
			case 1:
				atom = atoms[random.IntN(len(atoms))]
			}
			text.WriteString(atom)
		}
		checkCount(text.String(), 1+random.IntN(30), random.IntN(5))
	}
	for _, first := range atoms {
		for _, second := range atoms {
			for _, third := range atoms {
				check(first + second + third)
				for _, width := range []int{1, 2, 3, 5} {
					checkCount(first+second+third, width, 1)
				}
				check(first, second+third)
				check(first+second, third)
			}
		}
	}
}

func appendRenderedMarkdown(output *strings.Builder, label string, buffer *uv.Buffer, details []string) {
	if output.Len() > 0 {
		output.WriteByte('\n')
	}
	fmt.Fprintf(output, "=== %s (%dx%d) ===\n", label, buffer.Width(), buffer.Height())
	output.WriteString(strings.Join(BufferLines(buffer), "\n"))
	output.WriteByte('\n')
	for _, detail := range details {
		output.WriteString(detail + "\n")
	}
}

func drawMarkdownLines(lines []Line, width int) *uv.Buffer {
	buffer := uv.NewBuffer(width, max(len(lines), 1))
	frame := NewFrame(buffer)
	frame.RenderWidget(NewParagraph(TextFrom(lines...)), frame.Area())
	return buffer
}

// optionColorDebug is Rust's Debug of a style's Option<Color>.
func optionColorDebug(c Color) string {
	if !c.IsSet() {
		return "None"
	}
	return "Some(" + c.GoString() + ")"
}

func markdownStyleDetails(lines []logicalLine) []string {
	details := make([]string, len(lines))
	for row, logical := range lines {
		spans := make([]string, len(logical.line.Spans))
		for i, span := range logical.line.Spans {
			spans[i] = fmt.Sprintf("%s:fg=%s:mod=%#v", core.RustDebugString(span.Content), optionColorDebug(span.Style.Fg), span.Style.AddModifier)
		}
		if len(spans) == 0 {
			details[row] = fmt.Sprintf("row %d styles: <empty>", row)
		} else {
			details[row] = fmt.Sprintf("row %d styles: %s", row, strings.Join(spans, " | "))
		}
	}
	return details
}

func renderedSpanStyles(lines []Line) string {
	var colors []Color
	for _, line := range lines {
		for _, span := range line.Spans {
			if len(colors) == 0 || colors[len(colors)-1] != span.Style.Fg {
				colors = append(colors, span.Style.Fg)
			}
		}
	}
	names := make([]string, len(colors))
	for i, c := range colors {
		names[i] = optionColorDebug(c)
	}
	return strings.Join(names, " -> ")
}

func logicalLineLines(parsed []logicalLine) []Line {
	lines := make([]Line, len(parsed))
	for i, logical := range parsed {
		lines[i] = logical.line
	}
	return lines
}

// linkDestination may encode only what a browser encodes itself in every
// http(s) URL component, so the request does not change: controls, DEL,
// non-ASCII, and of printable ASCII only space, '"', '<' and '>'. Whatever
// it returns, a notice draws unchanged.
func TestLinkDestinationEncodesOnlyWhatBrowsersEncodeAndNoticesKeep(t *testing.T) {
	var encodedASCII strings.Builder
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		destination := linkDestination("a" + string(r) + "b")
		if notice := core.SanitizeTerminalLine(destination); notice != destination {
			t.Errorf("%U: the notice shows %q for %q", r, notice, destination)
		}
		if ' ' <= r && r <= '~' && destination != "a"+string(r)+"b" {
			encodedASCII.WriteRune(r)
		}
	}
	if got := encodedASCII.String(); got != ` "<>` {
		t.Errorf("printable ASCII encoded: %q", got)
	}
}

func TestGoldenTranscriptMarkdownRender(t *testing.T) {
	var output strings.Builder

	parsed := markdownLines(
		"# Heading\n\n- **bold** and `code`\n\n```rust\nfn main() {}",
		Style{},
		Style{}.Foreground(ThemePalette().Success),
		40,
	)
	appendRenderedMarkdown(&output, "heading list and incomplete fenced code",
		drawMarkdownLines(logicalLineLines(parsed), 40), markdownStyleDetails(parsed))

	parsed = markdownLines(
		"| Name | Description |\n| --- | --- |\n| alpha | a long explanation |",
		Style{}, Style{}, 18,
	)
	appendRenderedMarkdown(&output, "narrow-width table fallback records",
		drawMarkdownLines(logicalLineLines(parsed), 32), markdownStyleDetails(parsed))

	parsed = markdownLines(
		"| Name | Score |\n| :--- | ---: |\n| alpha | 7 |",
		Style{}, Style{}, 40,
	)
	appendRenderedMarkdown(&output, "aligned Markdown table and header rule",
		drawMarkdownLines(logicalLineLines(parsed), 40), markdownStyleDetails(parsed))

	// A character reference resolves after the source was sanitized, so the
	// drawn text must not get back a control the sanitizer would have
	// removed. A link destination is not drawn; linkDestination encodes what
	// a reader could not see in it.
	parsed = markdownLines(
		"rlo abc&#x202e;txt &#8238;&rlm;&lrm;&#x61c;&#x2066; esc &#x1b;[31mred&#x1b;[0m c1 &#x9b; del &#127; nul &#0;\n"+
			"cr a&#13;b crlf c&#13;&#10;d tab[&#9;] zwj &#x1F468;&zwj;&#x1F469; [link](https://example.com/&#x202e;gpj.exe)\n"+
			"[ref link][ref]\n\n[ref]: https://example.com/&#x202e;fdp.exe\n\n"+
			"```go&#x202e;&#10;x\nfn()\n```",
		Style{}, Style{}, 60,
	)
	referenceDetails := markdownStyleDetails(parsed)
	for row, logical := range parsed {
		for _, link := range logical.links {
			referenceDetails = append(referenceDetails, fmt.Sprintf("row %d link destination: %s", row, core.RustDebugString(link.url)))
		}
	}
	appendRenderedMarkdown(&output, "character references never draw a control",
		drawMarkdownLines(logicalLineLines(parsed), 60), referenceDetails)

	// Open link, Copy link and their notices all use the recorded
	// destination: what a browser removes is removed, what a reader cannot
	// see, or a URL cannot hold as written, is percent-encoded, and the rest
	// stays as written. A notice sanitizes
	// its line, so a destination it would change is named.
	parsed = markdownLines(
		"[esc](https://example.com/&#x1b;[31m)\n\n"+
			"[after escape](https://example.com/%A&#x1b;x)\n\n"+
			"[breaks](&#32;&#x1b;https://exa&#10;mple.com/a&#13;b&#9;c&#x1f;&#32;)\n\n"+
			"[controls](https://example.com/a&#x7f;b&#x85;c&#0;d)\n\n"+
			"[bidi](https://example.com/a&#x202e;b&#x200e;c&#x2066;d)\n\n"+
			"[quoted](<https://example.com/a \"b\" \\<c\\>`d`>)\n\n"+
			"[invisible](https://example.com/?q=a&#x2028;b&#xa0;c&#x200b;d&#x34f;e&#xfe0f;f)\n\n"+
			"[kept](https://[::1]:8080/a%20b/café|x\\\\y?a=1&b=2&q=a`b#sec)\n\n"+
			"autolink <https://example.com/auto\u00a0b\u202ec>\n\n"+
			"bare https://example.com/plain\u200bb\n\n"+
			"[mail](mailto:a@example.com?subject=hi&#x20;there)\n\n"+
			"[notes](<my notes.md>)",
		Style{}, Style{}, 60,
	)
	var destinationDetails []string
	for row, logical := range parsed {
		for i, link := range logical.links {
			if i > 0 && logical.links[i-1].url == link.url {
				continue
			}
			detail := fmt.Sprintf("row %d link destination: %s", row, core.RustDebugString(link.url))
			if notice := core.SanitizeTerminalLine(link.url); notice != link.url {
				detail += " · notice shows " + core.RustDebugString(notice)
			}
			destinationDetails = append(destinationDetails, detail)
		}
	}
	appendRenderedMarkdown(&output, "link destinations open and copy as their notices show them",
		drawMarkdownLines(logicalLineLines(parsed), 60), destinationDetails)

	prefix := "bifrost2 · 2 repositories "
	path := "/workspace/project/run-1000/session-9275cf63/scratchpad/replay-with-a-long-stable-name"
	plain := RawLine(prefix + path)
	styled := LineFrom(
		StyledSpan(prefix, Style{}.Foreground(ColorYellow)),
		StyledSpan(path, Style{}.Foreground(ColorBlue)),
	)
	for _, width := range []int{1, 12, 40, 80} {
		plainRows := WrapStyledLine(plain, width, 0)
		appendRenderedMarkdown(&output, fmt.Sprintf("plain long path wrap at width %d", width),
			drawMarkdownLines(plainRows, width), []string{fmt.Sprintf("rows=%d", len(plainRows))})

		styledRows, sources := wrapStyledLineWithSources(styled, width, 0)
		aligned := true
		for i, row := range styledRows {
			if i >= len(sources) || row.Width() != len(sources[i]) {
				aligned = false
			}
		}
		details := []string{
			fmt.Sprintf("rows=%d source rows=%d widths aligned=%t", len(styledRows), len(sources), aligned),
			fmt.Sprintf("style runs=%s", renderedSpanStyles(styledRows)),
		}
		appendRenderedMarkdown(&output, fmt.Sprintf("styled long path wrap at width %d", width),
			drawMarkdownLines(styledRows, width), details)
	}

	plainText := truncateToWidth("alpha, beta", 7)
	styledLine := LineFrom(
		StyledSpan("alpha,", Style{}.Foreground(ThemePalette().Error)),
		StyledSpan(" beta", Style{}.Foreground(ColorBlue)),
	)
	truncated := TruncateLineToWidth(styledLine, 7)
	appendRenderedMarkdown(&output, "ellipsis trims cutoff punctuation and whitespace",
		drawMarkdownLines([]Line{RawLine(plainText)}, 7), nil)
	var style Color
	if n := len(truncated.Spans); n > 0 {
		style = truncated.Spans[n-1].Style.Fg
	}
	appendRenderedMarkdown(&output, "styled ellipsis preserves its trailing span style",
		drawMarkdownLines([]Line{truncated}, 7), []string{fmt.Sprintf("ellipsis fg=%s", optionColorDebug(style))})

	core.AssertGolden(t, "testdata", "transcript-markdown-render", output.String())
}

func TestTruncationRespectsWideGlyphsAndKeepsCombiningSequencesIntact(t *testing.T) {
	if got := truncateToWidth("界éabc", 4); got != "界é…" {
		t.Errorf("truncated = %q", got)
	}
	if got := truncateToWidth("👩‍💻 abc", 3); got != "👩‍💻…" {
		t.Errorf("truncated = %q", got)
	}
	for width := range 8 {
		text := truncateToWidth("界é👩‍💻 abc", width)
		if displayWidth(text) > width {
			t.Errorf("%q exceeds %d cells", text, width)
		}
	}
}

// The ASCII set reaches the composer's border, where the microphone was the
// last glyph a console without UTF-8 could not draw.
//
// Hard-won: 57f76ac: ASCII mode still rendered the microphone button as Unicode
func TestTheASCIIMicrophoneButtonIsPlainText(t *testing.T) {
	WithSymbols(core.SymbolSetAscii, func() {
		text := voiceButtonLine(true, false).String()
		for _, character := range text {
			if character >= utf8.RuneSelf {
				t.Fatalf("%q is not ASCII", text)
			}
		}
		area, ok := voiceButtonArea(uv.Rect(0, 0, 40, 3))
		if !ok {
			t.Fatal("a chip fits")
		}
		if displayWidth(text) != area.Dx() {
			t.Fatalf("the chip's width follows the glyph: %d != %d", displayWidth(text), area.Dx())
		}
	})
}
