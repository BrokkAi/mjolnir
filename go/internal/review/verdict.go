// Port of mj-review/src/verdict.rs.
//
// Classify plain-text reviewer output. The verdict types themselves are
// core's (Rust re-exports mj_core::review::verdict::*).

package review

import (
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// NoFindings is the exact trimmed reply that signals a clean review.
const NoFindings = "No findings."

// ReviewOutputVerdict accepts a blocked marker only at the start. A finding
// quoting the marker or a later admission of failure remains a finding.
// Blocked roles follow the lifecycle failure path (no handback persisted,
// retry required even when all other reviewers are clean).
func ReviewOutputVerdict(text string) core.ReviewVerdict {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return core.ReviewFailureOf(l10n.Msg("the reviewer returned an empty report"))
	}
	if equalIgnoreASCIICase(trimmed, NoFindings) {
		return core.ReviewVerdictClean{}
	}
	if reason, blocked := extractBlockedReason(trimmed); blocked {
		if reason == "" {
			return core.ReviewFailureOf(l10n.Msg("the reviewer reported the review was blocked"))
		}
		return core.ReviewFailureOf(BoundTailOf(reason, SynthesisLimit, "…[review failure truncated]…").Words())
	}
	report := BoundTailOf(trimmed, SynthesisLimit, "…[review output truncated]…")
	verdict := core.ReviewVerdictFindings{Synthesis: report.Words().English()}
	if report.Cut != "" {
		cut := l10n.Msg(report.Cut)
		verdict.Cut = &cut
	}
	return verdict
}

// extractBlockedReason is whether text says the review was blocked, and the
// reviewer's own reason, empty when it gave none.
func extractBlockedReason(text string) (string, bool) {
	first, rest, _ := strings.Cut(text, "\n")
	label, detail, ok := strings.Cut(strings.TrimLeft(first, "#> \t"), ":")
	if !ok {
		return "", false
	}
	const markers = "*_`"
	name := strings.Trim(label, markers)
	if !equalIgnoreASCIICase(name, "review blocked") && !equalIgnoreASCIICase(name, "review incomplete") {
		return "", false
	}
	// Accept both **Review blocked**: and **Review blocked:**. Preserve
	// Markdown belonging to the reason itself.
	open := label[:len(label)-len(strings.TrimLeft(label, markers))]
	if strings.HasSuffix(label, name) && open != "" {
		if after, closed := strings.CutPrefix(detail, open); closed {
			detail = after
		} else {
			detail = strings.TrimSuffix(detail, open)
		}
	}
	return strings.TrimSpace(strings.TrimSpace(detail) + "\n" + strings.TrimSpace(rest)), true
}

// equalIgnoreASCIICase is Rust's str::eq_ignore_ascii_case: only ASCII
// letters fold, unlike strings.EqualFold.
func equalIgnoreASCIICase(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
