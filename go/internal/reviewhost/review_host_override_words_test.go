package reviewhost

import (
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// recordedOverrideNotice is the notice an override of overrides records for
// the findings of review reviewID, which said synthesis, over the repositories
// deltas. The journal refuses it, which ends the override there.
func recordedOverrideNotice(t *testing.T, name string, overrides []core.ReviewOverride, reviewID, synthesis string, deltas []core.RepoDelta) core.RelayCommandRecordNotice {
	t.Helper()
	session := testSessionID(name)
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	trees := map[string][2]string{}
	for _, delta := range deltas {
		trees[delta.Root] = [2]string{delta.CurrentTree, *delta.HeadCommit}
	}
	environment.setState(core.TurnReviewState{PushFindings: []core.PushFindingsRecord{{ReviewID: reviewID, Trees: trees, Synthesis: synthesis}}})
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, overrides)
	answerOverrideCapture(t, manager, deltas)
	submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit)
	if !isSubmit {
		t.Fatal("expected the notice's submit")
	}
	notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
	if !isNotice || notice.Words == nil {
		t.Fatalf("expected a notice with its words, got %#v", submit.Command)
	}
	groupCMustSend(t, submit.Reply, sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "journal unavailable"}})
	groupCRefused(t, awaitPush(t, request))
	groupCShutdown(t, host)
	return notice
}

// Everything Mjolnir writes in the notice is worded for each reader: the
// findings an override declines, their reasons, the repositories' lines and
// each line that says a part was cut. The agent reads the English the notice
// has always had; only the list of repositories is now cut between lines.
func TestPushOverrideNoticeIsWordedForEachReader(t *testing.T) {
	app := []core.RepoDelta{pushDelta("/workspace/app", "newtree")}
	short := recordedOverrideNotice(t, "override-words-short", []core.ReviewOverride{
		declined("[P2] Keep the queue order\nacross a live update", "The order is intentional.\nIt matches the protocol."),
		declined("[P3] 支持 Unicode é", "Outside the requested scope."),
	}, "review-1", "fix the regression", app)
	var long []core.ReviewOverride
	for range 6 {
		long = append(long, declined(strings.Repeat("é", 900), strings.Repeat("ü", 1900)))
	}
	truncated := recordedOverrideNotice(t, "override-words-truncated", long, "review-1", "fix the regression", app)
	// A finding and a reason past their own bounds are cut where they
	// always were.
	finding, reason := "[P2] "+strings.Repeat("é", 1500), "Out of scope.\n"+strings.Repeat("ü", 2500)
	fields := recordedOverrideNotice(t, "override-words-fields", []core.ReviewOverride{declined(finding, reason)}, "review-1", "fix the regression", app)
	// These fixtures all exceed their limits. Compare each prefix up to
	// the last complete UTF-8 character before the literal English cut.
	prefix := func(value string, limit int, marker string) string {
		return strings.ToValidUTF8(value[:limit-len(marker)], "") + marker
	}
	entry := fmt.Sprintf("- Finding: %s\n  Reason: %s\n",
		strings.ReplaceAll(prefix(finding, 2*1024, "\n…[finding truncated]…"), "\n", "\n    "),
		strings.ReplaceAll(prefix(reason, 4*1024, "\n…[override reason truncated]…"), "\n", "\n    "))
	if !strings.Contains(fields.Text, entry+"Overridden synthesis (review ") {
		t.Fatalf("the English notice does not cut the finding and its reason as it did:\n%s", fields.Text)
	}
	if !strings.Contains(truncated.Text, "\n…[overrides truncated]…\nOverridden synthesis (review ") {
		t.Fatalf("the English notice ends the cut list with its marker: %s", truncated.Text)
	}
	// Every part after the findings passes its bound, and so does each value
	// of a repository's line.
	var many []core.RepoDelta
	for i := range 12 {
		base, head := strings.Repeat("a", 130), strings.Repeat("b", 40)
		many = append(many, core.RepoDelta{
			Root:        fmt.Sprintf("/workspace/%02d-%s", i, strings.Repeat("ü", 520)),
			BaseCommit:  &base,
			HeadCommit:  &head,
			CurrentTree: fmt.Sprintf("%02d%s", i, strings.Repeat("t", 140)),
		})
	}
	reviewID, synthesis := strings.Repeat("r", 600), strings.Repeat("é", 9000)
	cut := recordedOverrideNotice(t, "override-words-cut", oneOverride("Out of scope."), reviewID, synthesis, many)
	var repositories []string
	for _, delta := range many {
		repositories = append(repositories, fmt.Sprintf("%s: %s..%s (tree %s)\n",
			prefix(delta.Root, 1024, "\n…[repository path truncated]…"), prefix(*delta.BaseCommit, 128, "\n…[base commit truncated]…"),
			*delta.HeadCommit, prefix(delta.CurrentTree, 128, "\n…[tree truncated]…")))
	}
	// The review id and the synthesis are cut where they always were; the
	// list of repositories keeps the whole lines that fit in its 8 KiB.
	kept := 0
	for len(strings.Join(repositories[:kept+1], ""))+len("…[repositories truncated]…") <= 8*1024 {
		kept++
	}
	tail := fmt.Sprintf("\nOverridden synthesis (review %s):\n%s\nRepositories:\n%s…[repositories truncated]…",
		prefix(reviewID, 512, "\n…[review id truncated]…"), prefix(synthesis, 16*1024, "\n…[overridden findings truncated]…"),
		strings.Join(repositories[:kept], ""))
	if kept == 0 || !strings.HasSuffix(cut.Text, tail) {
		t.Fatalf("the English notice is not cut as expected:\n%s", cut.Text)
	}
	var golden []string
	for _, language := range []l10n.Language{l10n.English, "fr", "es", "pt-BR"} {
		golden = append(golden, fmt.Sprintf("== %s ==\n%s", language, short.Words.In(l10n.For(language))))
	}
	core.AssertGolden(t, "testdata", "override-notice-languages", strings.Join(golden, "\n"))
	for _, notice := range []struct {
		core.RelayCommandRecordNotice
		cuts []l10n.Text
	}{
		{short, nil},
		{truncated, []l10n.Text{"…[overrides truncated]…"}},
		{fields, []l10n.Text{"…[finding truncated]…", "…[override reason truncated]…"}},
		{cut, []l10n.Text{"…[review id truncated]…", "…[overridden findings truncated]…", "…[repositories truncated]…",
			"…[repository path truncated]…", "…[base commit truncated]…", "…[tree truncated]…"}},
	} {
		if english := notice.Words.English(); english != notice.Text {
			t.Fatalf("the words say %q in English, the notice %q", english, notice.Text)
		}
		for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
			worded := notice.Words.In(l10n.For(language))
			for _, line := range notice.cuts {
				if !strings.Contains(worded, "\n"+l10n.For(language).T(line)) && !strings.Contains(worded, "\n    "+l10n.For(language).T(line)) {
					t.Errorf("%s: the notice does not say %q in the reader's language:\n%s", language, line, worded)
				}
			}
			for _, english := range []string{"- Finding: ", "  Reason: ", "(tree ", "(tre", " truncated]…"} {
				if strings.Contains(worded, english) {
					t.Errorf("%s: the notice keeps %q in English:\n%s", language, english, worded)
				}
			}
		}
	}
}
