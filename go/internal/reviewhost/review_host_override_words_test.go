package reviewhost

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// recordedOverrideNotice is the notice an override of overrides records for
// the findings of review reviewID, which said synthesis, over the repositories
// deltas. The journal refuses it, which ends the override there.
func recordedOverrideNotice(t *testing.T, name string, overrides []core.ReviewOverride, reviewID, synthesis string, deltas []core.RepoDelta) core.RelayCommandRecordNotice {
	t.Helper()
	return recordedOverrideNoticeOf(t, name, overrides, reviewID, synthesis, nil, deltas)
}

// recordedOverrideNoticeOf is recordedOverrideNotice for a review whose
// reviewers' outcomes the store recorded as roles.
func recordedOverrideNoticeOf(t *testing.T, name string, overrides []core.ReviewOverride, reviewID, synthesis string, roles []core.ReviewerOutcomeSlot, deltas []core.RepoDelta) core.RelayCommandRecordNotice {
	t.Helper()
	session := testSessionID(name)
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.reviewerOutcomes = map[string][]core.ReviewerOutcomeSlot{reviewID: roles}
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
	// The synthesis is worded from its reviewers' recorded outcomes.
	synthesis, roles := settledReviewers(t, "[P2] fix the regression\nin the retry", "Review blocked: harness exited")
	short := recordedOverrideNoticeOf(t, "override-words-short", []core.ReviewOverride{
		declined("[P2] Keep the queue order\nacross a live update", "The order is intentional.\nIt matches the protocol."),
		declined("[P3] 支持 Unicode é", "Outside the requested scope."),
	}, "review-1", synthesis, roles, app)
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
			for _, english := range []string{"- Finding: ", "  Reason: ", "(tree ", "(tre", " truncated]…", "Reviewer ", "Review failed: ", "Independent reviewer reports"} {
				if strings.Contains(worded, english) {
					t.Errorf("%s: the notice keeps %q in English:\n%s", language, english, worded)
				}
			}
		}
	}
}

// settledReviewers is the synthesis of a group whose reviewers answered
// answers, and their outcomes as the store reads them back.
func settledReviewers(t *testing.T, answers ...string) (string, []core.ReviewerOutcomeSlot) {
	t.Helper()
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{}, "review", len(answers))
	driver.DeltaCaptured([]core.RepoDelta{groupCRepoDelta("/app")})
	for i, command := range driver.AwaitedCommands() {
		driver.RoleTurnCompleted(command[1], []string{"alpha", "beta", "gamma"}[i], answers[i])
	}
	findings, ok := driver.LastVerdict().(core.ReviewVerdictFindings)
	if !ok {
		t.Fatalf("the group did not report findings: %#v", driver.LastVerdict())
	}
	roles := driver.Snapshot().Roles
	for i := range roles {
		stored, err := json.Marshal(roles[i].Outcome)
		if err != nil {
			t.Fatal(err)
		}
		if roles[i].Outcome, err = core.UnmarshalReviewVerdict(stored); err != nil {
			t.Fatal(err)
		}
	}
	return findings.Synthesis, roles
}

// The synthesis an override quotes is worded for each reader from its
// reviewers' recorded outcomes and cut where its English was always cut. A
// heading the cut would split is left out whole. A review recorded without
// its reviewers' outcomes, or with outcomes that do not give its synthesis,
// is quoted in English as before.
func TestPushOverrideNoticeCutsTheWordedSynthesis(t *testing.T) {
	app := []core.RepoDelta{pushDelta("/workspace/app", "newtree")}
	const marker = "\n…[overridden findings truncated]…"
	room := 16*1024 - len(marker)
	prefix := func(synthesis string) string {
		return strings.ToValidUTF8(synthesis[:room], "") + marker
	}
	quoted := func(notice core.RelayCommandRecordNotice) string {
		_, after, _ := strings.Cut(notice.Text, "\nOverridden synthesis (review review-1):\n")
		synthesis, _, _ := strings.Cut(after, "\nRepositories:\n")
		return synthesis
	}
	long, longRoles := settledReviewers(t, "[P2] "+strings.Repeat("é", 4000), "[P3] "+strings.Repeat("ü", 6000))
	// The second reviewer's heading starts five bytes before the cut.
	head, _ := settledReviewers(t, "[P2] x", "[P3] y")
	first := room - 5 - (len(head) - len("[P2] x\n\nReviewer 2 (session beta)\n[P3] y")) - len("\n\n")
	split, splitRoles := settledReviewers(t, "[P2] "+strings.Repeat("x", first-len("[P2] ")), "[P3] "+strings.Repeat("y", 4000))
	heading := strings.Index(split, "\n\nReviewer 2 (session beta)") + len("\n\n")
	if heading != room-5 {
		t.Fatalf("the second heading starts at %d, want %d", heading, room-5)
	}
	legacy := slices.Clone(longRoles)
	legacy[0].Outcome = core.ReviewVerdictFindings{Synthesis: legacy[0].Outcome.(core.ReviewVerdictFindings).Synthesis}
	for _, tc := range []struct {
		name, synthesis string
		roles           []core.ReviewerOutcomeSlot
		english         string
		worded          bool
	}{
		{"cut in a report", long, longRoles, prefix(long), true},
		{"cut in a heading", split, splitRoles, split[:heading] + marker, true},
		{"not recorded", long, nil, prefix(long), false},
		{"recorded before headings had words", long, legacy, prefix(long), false},
		{"recorded for another synthesis", long, splitRoles, prefix(long), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notice := recordedOverrideNoticeOf(t, "override-synthesis", oneOverride("Out of scope."), "review-1", tc.synthesis, tc.roles, app)
			if got := quoted(notice); got != tc.english {
				t.Fatalf("the English synthesis is %d bytes ending %q, want %d bytes ending %q", len(got), got[max(len(got)-80, 0):], len(tc.english), tc.english[max(len(tc.english)-80, 0):])
			}
			if english := notice.Words.English(); english != notice.Text {
				t.Fatal("the words do not say the notice's English")
			}
			for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
				l := l10n.For(language)
				worded := notice.Words.In(l)
				if !strings.Contains(worded, "\n"+l.T("…[overridden findings truncated]…")+"\n") {
					t.Errorf("%s: the cut is not said in the reader's language", language)
				}
				if got := strings.Contains(worded, l.F("Reviewer %d (session %s)", 1, "alpha")); got != tc.worded {
					t.Errorf("%s: the first heading worded is %v, want %v", language, got, tc.worded)
				}
				if tc.worded && (strings.Contains(worded, "Reviewer ") || strings.Contains(worded, "Independent reviewer")) {
					t.Errorf("%s: the synthesis keeps English headings", language)
				}
			}
		})
	}
}
