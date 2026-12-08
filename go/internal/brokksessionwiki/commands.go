// Port of brokk-sessionwiki 0.34.30 src/commands.rs: the briefing, the only
// part Mjolnir uses. The rest of the file is the standalone command line.

package brokksessionwiki

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// BriefMarkdown is a session's briefing as Markdown, for embedders that show
// it in their own interface. It is the same markdown the CLI prints, without
// going through the command line. The source path is left out, since an
// embedder's paths mean nothing to its reader.
func BriefMarkdown(session *Session, maxChars int, includeTools bool) string {
	return briefText(session, maxChars, includeTools, false)
}

// briefText is the markdown briefing used by `brief` and as LLM input for
// `summarize`.
func briefText(session *Session, maxChars int, includeTools bool, includeSource bool) string {
	var blocks []string
	for i := range session.Messages {
		m := &session.Messages[i]
		// Every caller sends this somewhere: `brief` is written to be pasted
		// into another session, `recall` prints it for the same, `summarize`
		// pipes it to an external LLM CLI, and the MCP server hands it to a
		// connected agent. The index these same messages are stored in has
		// had credentials stripped since the beginning; this path had not, so
		// the one place the text leaves the machine was the one place it was
		// whole.
		//
		// Stripped BEFORE the budget below: a truncated secret is still a
		// leaked prefix, and the marker that replaces it is short.
		text := Redact(strings.TrimSpace(m.Text))
		switch m.Role {
		case RoleUser:
			blocks = append(blocks, "**User:**\n"+text)
		case RoleAssistant:
			blocks = append(blocks, "**Assistant:**\n"+text)
		case RoleTool:
			if IsCompactSummaryMessage(m) {
				block := "> [tool] " + text
				if includeTools {
					if event, ok := m.Tool.(*ToolEventSummary); ok {
						if output, ok := RenderOutput(&event.Summary, 8*1024, 80); ok {
							output = Redact(output)
							block += "\n"
							block += output
						}
					}
				}
				blocks = append(blocks, block)
			} else if includeTools {
				blocks = append(blocks, "> [tool] "+Truncate(text, 200))
			}
		}
	}

	// Budgeting: keep the head and the tail, drop the middle. The opening
	// frames the task and the tail holds the latest state - both matter more
	// than the middle of a long session. Cap individual blocks first, or a
	// single giant message starves both ends.
	blockCap := max(maxChars/4, 400)
	for i, b := range blocks {
		if utf8.RuneCountInString(b) > blockCap {
			blocks[i] = string([]rune(b)[:blockCap]) + "\n*[... message truncated ...]*"
		}
	}
	total := 0
	for _, b := range blocks {
		total += len(b) + 2
	}
	var body string
	if total <= maxChars {
		body = strings.Join(blocks, "\n\n")
	} else {
		half := maxChars / 2
		var head []string
		used := 0
		for _, b := range blocks {
			if used+len(b) > half {
				break
			}
			used += len(b) + 2
			head = append(head, b)
		}
		var tail []string
		usedTail := 0
		for i := len(blocks) - 1; i >= 0; i-- {
			b := blocks[i]
			if usedTail+len(b) > half || len(head)+len(tail) >= len(blocks) {
				break
			}
			usedTail += len(b) + 2
			tail = append(tail, b)
		}
		// The tail was collected newest first.
		for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
			tail[i], tail[j] = tail[j], tail[i]
		}
		omitted := len(blocks) - len(head) - len(tail)
		parts := append([]string(nil), head...)
		if omitted > 0 {
			parts = append(parts, fmt.Sprintf("*[... %d messages omitted ...]*", omitted))
		}
		parts = append(parts, tail...)
		body = strings.Join(parts, "\n\n")
	}

	// The Source line is the absolute session-file path; omitted for the MCP
	// path so a home dir / username never reaches a consuming agent.
	sourceLine := ""
	if includeSource {
		sourceLine = "\n- Source: " + Redact(session.Path)
	}
	title := Redact(session.Title)
	tool := Redact(session.Tool)
	project := Redact(session.Project)
	return fmt.Sprintf("# Previous session: %s\n\n- Tool: %s | Project: %s | Date: %s%s\n\n%s\n",
		title, tool, project, FmtDate(session.Started), sourceLine, body)
}
