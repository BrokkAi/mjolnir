package client

import (
	"slices"
	"strings"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	Text  string  `json:"text,omitempty"`
	Error *string `json:"error,omitempty"`
}

// BrowserToolPreview is the clipped output an inline tool call shows before it
// is opened: the first and last rows around the count of rows left out.
type BrowserToolPreview struct {
	Head    []ToolPreviewLine `json:"head"`
	Omitted int               `json:"omitted,omitempty"`
	Tail    []ToolPreviewLine `json:"tail"`
}

func toolContentWithoutError(entry *core.ChatEntry) []string {
	var content []string
	for _, text := range entry.ToolContent {
		if entry.ToolError == nil || *entry.ToolError != text {
			content = append(content, text)
		}
	}
	return content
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
		output := strings.Join(toolContentWithoutError(entry), "\n")
		for _, line := range rustLines(strings.Trim(output, "\n")) {
			lines = append(lines, ToolPreviewLine{Text: line})
		}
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
			value := TruncateBrowserLine(*line.Error)
			return ToolPreviewLine{Error: &value}
		}
		return ToolPreviewLine{Text: TruncateBrowserLine(line.Text)}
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
	return a.Text == b.Text && optionalStringEqual(a.Error, b.Error)
}

func browserToolPreviewEqual(a, b *BrowserToolPreview) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Omitted == b.Omitted &&
		slices.EqualFunc(a.Head, b.Head, toolPreviewLineEqual) &&
		slices.EqualFunc(a.Tail, b.Tail, toolPreviewLineEqual)
}
