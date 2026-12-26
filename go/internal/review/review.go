// Port of mj-review/src/lib.rs.
//
// Before-push review of committed changes by independent harness sessions.
//
// A review captures the committed changes proposed for publication and asks
// independent reviewer sessions to inspect the same captured trees. An
// optional brief writer summarizes the affected code before the reviewers
// start.
//
// Each reviewer follows Codex's `/review` rubric and returns plain-text
// findings or exactly `No findings.` when there are none. The driver keeps
// reports in launch order, labels their source sessions, and declares the
// group clean only when every reviewer completed cleanly. The host uses the
// result to decide whether to release a pending push or report findings to
// the primary session. The driver can resume from its persisted state after
// a daemon restart.
//
// Terms used throughout:
//
//   - A *reviewer* reads the user messages, changed-file counts and captured
//     tree ids, then gets the diff through its own harness tools.
//   - A *baseline* is the Git tree id that serves as the base of a
//     repository's review diff.
//
// The Rust modules re-export mj_core's review types (`verdict::*`,
// `driver::*`, `CODEX_REVIEW_RUBRIC`, `BRIEF_WRITER_INSTRUCTIONS`); Go
// callers use those from package core directly.

package review

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// UserMessagesLimit is how much of the primary's user messages a review
// prompt embeds.
const UserMessagesLimit = 128 * 1024

// ChangedFilesLimit is how much of the per-file line-count table a prompt
// embeds. At roughly 60 bytes a row that is several hundred files; each
// repository's totals come first in its section, so a cut table still says
// how large the change is.
const ChangedFilesLimit = 32 * 1024

// SynthesisLimit is how much of each reviewer's findings is retained before
// aggregation.
const SynthesisLimit = 32 * 1024

// ReviewCaptureDiffLimit bounds the diff retained in a capture for existing
// review status consumers.
const ReviewCaptureDiffLimit = 96 * 1024

// BoundReviewSection bounds a captured Git patch retained for existing review
// status consumers: it keeps both ends of text and marks the gap.
func BoundReviewSection(text string, limit int, label string) string {
	if len(text) <= limit {
		return text
	}
	marker := "\n…[" + label + " omitted]…\n"
	available := max(limit-len(marker), 0)
	head := available * 3 / 4
	tail := available - head
	headEnd := floorCharBoundary(text, head)
	tailStart := ceilCharBoundary(text, max(len(text)-tail, 0))
	return text[:headEnd] + marker + text[tailStart:]
}

// BoundTail bounds model-authored prose, which puts its conclusions first,
// by keeping the head rather than both ends.
func BoundTail(text string, limit int, label string) string {
	if len(text) <= limit {
		return text
	}
	marker := "\n…[" + label + " truncated]…"
	head := floorCharBoundary(text, max(limit-len(marker), 0))
	return text[:head] + marker
}

// BoundTailWords is text bounded as BoundTail bounds it, worded for each
// reader: cut is the line that ends it when it was cut, which BoundTail
// writes as "…[label truncated]…". Its English is what BoundTail writes.
func BoundTailWords(text string, limit int, cut l10n.Text) l10n.Message {
	if len(text) <= limit {
		return l10n.Msg("%s", text)
	}
	marker := l10n.Msg(cut)
	head := floorCharBoundary(text, max(limit-len(l10n.Msg("%s\n%s", "", marker).English()), 0))
	return l10n.Msg("%s\n%s", text[:head], marker)
}

// OverriddenRepository is a repository an override's notice lists: its root,
// the commits the overridden review covered and the tree it captured.
type OverriddenRepository struct {
	Root, BaseCommit, HeadCommit, Tree string
}

// OverriddenRepositories is the list of repositories an override's notice
// holds, a line for each that ends in a newline, worded for each reader. When
// its English passes limit bytes, it keeps the whole lines that fit and ends
// in a line that says it was cut.
func OverriddenRepositories(repositories []OverriddenRepository, limit int) l10n.Message {
	lines := make([]l10n.Message, len(repositories), len(repositories)+1)
	sizes := make([]int, len(repositories))
	size := 0
	for i, repository := range repositories {
		lines[i] = l10n.Msg("%s: %s..%s (tree %s)",
			BoundTailWords(repository.Root, 1024, "…[repository path truncated]…"),
			BoundTailWords(repository.BaseCommit, 128, "…[base commit truncated]…"),
			BoundTailWords(repository.HeadCommit, 128, "…[head commit truncated]…"),
			BoundTailWords(repository.Tree, 128, "…[tree truncated]…"))
		sizes[i] = len(lines[i].English())
		size += sizes[i] + len("\n")
	}
	if size <= limit {
		// The empty line after the last gives it its newline.
		return joinLines(append(lines, l10n.Msg("%s", "")))
	}
	cut := l10n.Msg("…[repositories truncated]…")
	room := limit - len(cut.English())
	kept, used := 0, 0
	for used+sizes[kept]+len("\n") <= room {
		used += sizes[kept] + len("\n")
		kept++
	}
	return joinLines(append(lines[:kept:kept], cut))
}

// declinedEntry is a finding the author declined to fix and the reason they
// gave, as the reviewers' prompt and the override's notice list it.
func declinedEntry(finding, reason string) l10n.Message {
	return l10n.Msg("- Finding: %s\n  Reason: %s", finding, reason)
}

// DeclinedNotice is the list of overrides an override's notice holds, worded
// for each reader. When its English passes limit bytes, the list is cut as
// BoundTail cuts text, inside a finding or a reason but never inside a label,
// and ends in a line that says it was cut.
func DeclinedNotice(overrides []core.ReviewOverride, limit int) l10n.Message {
	entries := make([]l10n.Message, len(overrides))
	sizes := make([]int, len(overrides))
	size := -len("\n")
	for i, entry := range overrides {
		entries[i] = declinedEntry(indentContinuation(entry.Finding), indentContinuation(entry.Reason))
		sizes[i] = len(entries[i].English())
		size += len("\n") + sizes[i]
	}
	if size <= limit {
		return joinLines(entries)
	}
	cut := l10n.Msg("…[overrides truncated]…")
	room := limit - len(l10n.Msg("%s\n%s", "", cut).English())
	// head is the start of text that fits in the bytes left, "" when none does.
	head := func(text string, left int) string {
		if left <= 0 {
			return ""
		}
		return text[:floorCharBoundary(text, left)]
	}
	kept := 0
	used := -len("\n")
	for kept < len(entries) && used+len("\n")+sizes[kept] <= room {
		used += len("\n") + sizes[kept]
		kept++
	}
	list := entries[:kept:kept]
	if kept < len(entries) {
		used += len("\n")
		finding, reason := indentContinuation(overrides[kept].Finding), indentContinuation(overrides[kept].Reason)
		if part := head(reason, room-used-len(declinedEntry(finding, "").English())); part != "" {
			list = append(list, declinedEntry(finding, part))
		} else if part := head(finding, room-used-len(l10n.Msg("- Finding: %s", "").English())); part != "" {
			list = append(list, l10n.Msg("- Finding: %s", part))
		}
	}
	return joinLines(append(list, cut))
}

// joinLines is parts on lines of their own, joined as a balanced tree so a
// long list nests only as deep as its logarithm.
func joinLines(parts []l10n.Message) l10n.Message {
	switch len(parts) {
	case 0:
		return l10n.Message{}
	case 1:
		return parts[0]
	}
	middle := len(parts) / 2
	return l10n.Msg("%s\n%s", joinLines(parts[:middle]), joinLines(parts[middle:]))
}

// floorCharBoundary is Rust's str::floor_char_boundary: the largest UTF-8
// boundary of text at or below index.
func floorCharBoundary(text string, index int) int {
	if index >= len(text) {
		return len(text)
	}
	for index > 0 && !isCharBoundary(text, index) {
		index--
	}
	return index
}

// ceilCharBoundary is Rust's str::ceil_char_boundary: the smallest UTF-8
// boundary of text at or above index.
func ceilCharBoundary(text string, index int) int {
	if index >= len(text) {
		return len(text)
	}
	for !isCharBoundary(text, index) {
		index++
	}
	return index
}

// isCharBoundary reports whether index starts a UTF-8 sequence of text (or
// is its end), as Rust's str::is_char_boundary.
func isCharBoundary(text string, index int) bool {
	return index == len(text) || text[index]&0xC0 != 0x80
}
