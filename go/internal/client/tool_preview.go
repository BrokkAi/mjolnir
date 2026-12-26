package client

import (
	"reflect"
	"slices"
	"strings"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// BrowserToolDisplay selects how the browser and desktop draw tool calls.
type BrowserToolDisplay struct {
	Layout      core.ToolOutput
	OutputLines int
}

// DefaultBrowserToolDisplay is the Settings default: grouped calls with five
// inline output rows when the inline layout is selected.
func DefaultBrowserToolDisplay() BrowserToolDisplay {
	return BrowserToolDisplay{
		Layout:      core.DefaultToolOutput(),
		OutputLines: core.DefaultToolOutputLines,
	}
}

// BrowserToolDisplayFromAdvanced reads the display settings from a session's
// advanced configuration.
func BrowserToolDisplayFromAdvanced(advanced *core.AdvancedConfig) BrowserToolDisplay {
	display := DefaultBrowserToolDisplay()
	if advanced != nil {
		if advanced.ToolOutput != "" {
			display.Layout = advanced.ToolOutput
		}
		display.OutputLines = advanced.ToolOutputLines
	}
	return display
}

func (d BrowserToolDisplay) normalized() BrowserToolDisplay {
	if d.Layout != core.ToolOutputInline {
		d.Layout = core.ToolOutputGrouped
	}
	if d.OutputLines < 0 {
		d.OutputLines = 0
	}
	if d.OutputLines > core.MaxToolOutputLines {
		d.OutputLines = core.MaxToolOutputLines
	}
	return d
}

// ToolPreviewLine is one row of an inline tool call's output. Error is set for
// the diagnostic line of a failed call so each surface can word its prefix in
// the reader's language.
type ToolPreviewLine struct {
	// Words holds the status message when Mjolnir wrote this line.
	Words *l10n.Message `json:"-"`
	Text  string        `json:"text,omitempty"`
	Error *string       `json:"error,omitempty"`
}

// In renders one preview row in the reader’s language.
func (line ToolPreviewLine) In(l l10n.Localizer) string {
	if line.Words == nil {
		return line.Text
	}
	return core.SanitizeTerminalText(line.Words.In(l))
}

// BrowserToolPreview is the clipped output an inline tool call shows before it
// is opened: the first and last rows around the count of rows left out.
type BrowserToolPreview struct {
	Head    []ToolPreviewLine `json:"head"`
	Omitted int               `json:"omitted,omitempty"`
	Tail    []ToolPreviewLine `json:"tail"`
}

// In is the preview as a reader of l's language is shown it: each row Mjolnir
// wrote is worded in l, and each row too long for the browser is clipped for
// that reader. The projection's preview is shared by every request and stays
// as it is.
func (p BrowserToolPreview) In(l l10n.Localizer) BrowserToolPreview {
	// The projection words its rows in English.
	reword := l.Language() != l10n.English
	shown := func(lines []ToolPreviewLine) []ToolPreviewLine {
		lines = slices.Clone(lines)
		for i, line := range lines {
			if line.Words != nil && reword {
				line.Text = line.In(l)
			}
			line.Text = TruncateBrowserLine(l, line.Text)
			if line.Error != nil {
				value := TruncateBrowserLine(l, *line.Error)
				line.Error = &value
			}
			lines[i] = line
		}
		return lines
	}
	p.Head, p.Tail = shown(p.Head), shown(p.Tail)
	return p
}

// Keep the line offsets in the sanitized output, before trimming the outer newlines.
func previewOutput(entry *core.ChatEntry) []ToolPreviewLine {
	var output strings.Builder
	words := map[int]*l10n.Message{}
	line := 0
	for _, d := range entry.ToolContent {
		text := d.English()
		if entry.ToolError != nil && *entry.ToolError == text {
			continue
		}
		if line > 0 {
			output.WriteByte('\n')
		}
		output.WriteString(text)
		line += strings.Count(text, "\n")
		if !d.Words.IsZero() {
			// A copy, so the cached preview does not keep the output alive.
			status := d.Words
			words[line] = &status
		}
		line++
	}
	text := output.String()
	first := len(text) - len(strings.TrimLeft(text, "\n"))
	var lines []ToolPreviewLine
	for i, t := range rustLines(strings.Trim(text, "\n")) {
		lines = append(lines, ToolPreviewLine{Text: t, Words: words[first+i]})
	}
	return lines
}

// ToolInlinePreviewLines is every row an inline tool call can show before the
// output limit clips it: diffstats, output, and the error diagnostic. Reads and
// searches show no output unless they failed.
func ToolInlinePreviewLines(entry *core.ChatEntry) []ToolPreviewLine {
	explored := entry.ToolPresentation != nil &&
		(entry.ToolPresentation.ToolKind == acp.ToolKindRead || entry.ToolPresentation.ToolKind == acp.ToolKindSearch)
	failed := entry.ToolStatus != nil && *entry.ToolStatus == core.ToolStatusFailed
	lines := make([]ToolPreviewLine, 0, len(entry.ToolDiffstats))
	for _, diff := range entry.ToolDiffstats {
		lines = append(lines, ToolPreviewLine{Text: diff})
	}
	if failed || !explored {
		lines = append(lines, previewOutput(entry)...)
	}
	if failed && entry.ToolError != nil {
		errorLines := rustLines(*entry.ToolError)
		if len(errorLines) == 0 {
			errorLines = []string{""}
		}
		first := errorLines[0]
		lines = append(lines, ToolPreviewLine{Error: &first})
		for _, line := range errorLines[1:] {
			lines = append(lines, ToolPreviewLine{Text: line})
		}
	}
	return lines
}

// SelectToolPreview clips lines to limit rows, the way an inline tool call
// draws them: the first and last rows with a marker for the rows left out. A
// zero limit hides the output.
func SelectToolPreview(lines []ToolPreviewLine, limit int) *BrowserToolPreview {
	if len(lines) == 0 {
		return nil
	}
	if limit <= 0 {
		return nil
	}
	if len(lines) <= limit {
		return &BrowserToolPreview{Head: slices.Clone(lines), Tail: []ToolPreviewLine{}}
	}
	kept := limit - 1
	if kept < 0 {
		kept = 0
	}
	headCount := kept / 2
	tailCount := kept - headCount
	omitted := len(lines) - kept
	head := slices.Clone(lines[:headCount])
	var tail []ToolPreviewLine
	if tailCount > 0 {
		tail = slices.Clone(lines[len(lines)-tailCount:])
	} else {
		tail = []ToolPreviewLine{}
	}
	return &BrowserToolPreview{Head: head, Omitted: omitted, Tail: tail}
}

// compactToolPreviewSource keeps enough of a tool's preview lines to answer
// any configured output limit without retaining the full output.
type compactToolPreviewSource struct {
	head  []ToolPreviewLine
	tail  []ToolPreviewLine
	total int
}

func compactToolPreviewLines(lines []ToolPreviewLine) compactToolPreviewSource {
	truncate := func(line ToolPreviewLine) ToolPreviewLine {
		if line.Error != nil {
			value := keepToClip(*line.Error, BrowserLineBytes)
			return ToolPreviewLine{Error: &value}
		}
		return ToolPreviewLine{Text: keepToClip(line.Text, BrowserLineBytes), Words: line.Words}
	}
	for i := range lines {
		lines[i] = truncate(lines[i])
	}
	limit := core.MaxToolOutputLines
	source := compactToolPreviewSource{total: len(lines)}
	if len(lines) <= limit {
		source.head = slices.Clone(lines)
		return source
	}
	source.head = slices.Clone(lines[:limit])
	source.tail = slices.Clone(lines[len(lines)-limit:])
	return source
}

func (s compactToolPreviewSource) preview(limit int) *BrowserToolPreview {
	if s.total == 0 || limit <= 0 {
		return nil
	}
	limit = min(limit, core.MaxToolOutputLines)
	if s.total <= limit {
		return &BrowserToolPreview{Head: slices.Clone(s.head[:s.total]), Tail: []ToolPreviewLine{}}
	}
	kept := limit - 1
	headCount := kept / 2
	tailCount := kept - headCount
	omitted := s.total - kept
	head := slices.Clone(s.head[:headCount])
	var tail []ToolPreviewLine
	if tailCount > 0 {
		source := s.tail
		if s.total <= len(s.head) {
			source = s.head
		}
		tail = slices.Clone(source[len(source)-tailCount:])
	} else {
		tail = []ToolPreviewLine{}
	}
	return &BrowserToolPreview{Head: head, Omitted: omitted, Tail: tail}
}

func toolPreviewLineEqual(a, b ToolPreviewLine) bool {
	return reflect.DeepEqual(a.Words, b.Words) && a.Text == b.Text && optionalStringEqual(a.Error, b.Error)
}

func browserToolPreviewEqual(a, b *BrowserToolPreview) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Omitted == b.Omitted &&
		slices.EqualFunc(a.Head, b.Head, toolPreviewLineEqual) &&
		slices.EqualFunc(a.Tail, b.Tail, toolPreviewLineEqual)
}
