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

// recordedOverrideNotice is the notice an override of overrides records. The
// journal refuses it, which ends the override there.
func recordedOverrideNotice(t *testing.T, name string, overrides []core.ReviewOverride) core.RelayCommandRecordNotice {
	t.Helper()
	session := testSessionID(name)
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, overrides)
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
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

// The findings an override declines, their reasons and the line that says the
// list was cut are worded for each reader, the cut one included; the agent
// reads the English the notice has always had.
func TestPushOverrideNoticeIsWordedForEachReader(t *testing.T) {
	short := recordedOverrideNotice(t, "override-words-short", []core.ReviewOverride{
		declined("[P2] Keep the queue order\nacross a live update", "The order is intentional.\nIt matches the protocol."),
		declined("[P3] 支持 Unicode é", "Outside the requested scope."),
	})
	var long []core.ReviewOverride
	for range 6 {
		long = append(long, declined(strings.Repeat("é", 900), strings.Repeat("ü", 1900)))
	}
	truncated := recordedOverrideNotice(t, "override-words-truncated", long)
	if !strings.Contains(truncated.Text, "\n…[overrides truncated]…\nOverridden synthesis (review ") {
		t.Fatalf("the English notice ends the cut list with its marker: %s", truncated.Text)
	}
	var golden []string
	for _, language := range []l10n.Language{l10n.English, "fr", "es", "pt-BR"} {
		golden = append(golden, fmt.Sprintf("== %s ==\n%s", language, short.Words.In(l10n.For(language))))
	}
	core.AssertGolden(t, "testdata", "override-notice-languages", strings.Join(golden, "\n"))
	for _, notice := range []struct {
		core.RelayCommandRecordNotice
		cut bool
	}{{short, false}, {truncated, true}} {
		if english := notice.Words.English(); english != notice.Text {
			t.Fatalf("the words say %q in English, the notice %q", english, notice.Text)
		}
		for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
			worded := notice.Words.In(l10n.For(language))
			if notice.cut && !strings.Contains(worded, "\n"+l10n.For(language).T("…[overrides truncated]…")+"\n") {
				t.Errorf("%s: the cut list does not say so in the reader's language:\n%s", language, worded)
			}
			for _, english := range []string{"- Finding: ", "  Reason: ", "…[overrides truncated]…"} {
				if strings.Contains(worded, english) {
					t.Errorf("%s: the notice keeps %q in English:\n%s", language, english, worded)
				}
			}
		}
	}
}
