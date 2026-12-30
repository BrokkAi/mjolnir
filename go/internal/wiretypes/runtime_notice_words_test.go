package wiretypes

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// One publication serves terminals of several languages at once, so wording a
// frame's notices for one client must leave the shared frame as it was for the
// next.
func TestFramesWordTheirNoticesForEachClientWithoutChangingTheSharedFrame(t *testing.T) {
	words := l10n.Msg("Settings")
	notices := []RuntimeNotice{{ID: 1, Text: words.English(), Words: &words}, {ID: 2, Text: "made as a sentence"}}
	diagnostics := []StartupDiagnostic{{Text: words.English(), Words: &words}}
	shared := RuntimeMetadata{Notices: notices, StartupDiagnostics: diagnostics}
	snapshot := RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &RuntimeProjection{Metadata: shared}}
	delta := RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{Metadata: &shared}}
	french := l10n.For("fr")
	for name, frame := range map[string]RuntimeFrame{"snapshot": snapshot, "delta": delta} {
		var shown []RuntimeNotice
		var diagnosed []StartupDiagnostic
		if frame.Projection != nil {
			shown, diagnosed = frame.In(french).Projection.Metadata.Notices, frame.In(french).Projection.Metadata.StartupDiagnostics
		} else {
			shown, diagnosed = frame.In(french).Changes.Metadata.Notices, frame.In(french).Changes.Metadata.StartupDiagnostics
		}
		if shown[0].Text != "Paramètres" || shown[1].Text != "made as a sentence" || diagnosed[0].Text != "Paramètres" {
			t.Errorf("%s: worded notices %+v, startup diagnostics %+v", name, shown, diagnosed)
		}
		if notices[0].Text != "Settings" || diagnostics[0].Text != "Settings" {
			t.Errorf("%s: wording a frame changed the shared notice %+v or diagnostic %+v", name, notices[0], diagnostics[0])
		}
		var english []RuntimeNotice
		if frame.Projection != nil {
			english = frame.In(l10n.For(l10n.English)).Projection.Metadata.Notices
		} else {
			english = frame.In(l10n.For(l10n.English)).Changes.Metadata.Notices
		}
		if english[0].Text != "Settings" {
			t.Errorf("%s: English notices %+v", name, english)
		}
	}
}

// The questions a frame and a session's tail carry are worded for each client
// too, a reviewer's among them, and the shared ones stay as they were.
func TestFramesWordTheirQuestionsForEachClientWithoutChangingTheSharedFrame(t *testing.T) {
	message := l10n.Msg("Settings")
	plain := core.ElicitationRequest{ID: "form-1", Message: "Asked by the agent", Fields: []core.ElicitationField{}}
	worded := core.ElicitationRequest{ID: "form-2", Message: message.English(), Fields: []core.ElicitationField{}, Words: &core.ElicitationWords{Message: &message}}
	header := core.MaterializedSessionEmpty("asking")
	header.PendingElicitations = []core.ElicitationRequest{plain, worded}
	metadata := RuntimeMetadata{Reviews: []RuntimeReviewView{{
		Status: message.English(), StatusWords: &message, Roles: []core.RoleStatus{{Role: "reviewer-1", Label: "Reviewer 1"}, {Role: "reviewer-2", Label: "Renamed"}},
		Verdict: &VerdictView{Kind: VerdictKindFailed, Text: message.English(), Words: &message},
	}, {Questions: []ReviewerQuestion{{Request: plain}, {Request: worded}}}}}
	snapshot := RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &RuntimeProjection{Metadata: metadata}}
	delta := RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{
		Metadata:    &metadata,
		Transcripts: []KeyedTranscriptChange{{ID: "quiet"}, {ID: "asking", Change: TranscriptChange{Items: TranscriptItems{Header: &header}}}},
	}}
	for _, test := range []struct {
		language l10n.Language
		want     string
		role     string
	}{{"fr", "Paramètres", "Relecteur 1"}, {l10n.English, "Settings", "Reviewer 1"}} {
		in := l10n.For(test.language)
		shown := map[string][]core.ElicitationRequest{
			"tail":  SessionTailReply{Header: &header}.In(in).Header.PendingElicitations,
			"delta": delta.In(in).Changes.Transcripts[1].Change.Items.Header.PendingElicitations,
		}
		for name, metadata := range map[string]RuntimeMetadata{
			"snapshot's review": snapshot.In(in).Projection.Metadata, "delta's review": *delta.In(in).Changes.Metadata,
		} {
			review := metadata.Reviews[0]
			if review.Status != test.want || review.Roles[0].Label != test.role || review.Roles[1].Label != "Renamed" || review.Verdict.Text != test.want {
				t.Errorf("%s: %s reads %q, %q, %q, want %q", test.language, name, review.Status, review.Roles[0].Label, review.Verdict.Text, test.want)
			}
			for _, question := range metadata.Reviews[1].Questions {
				shown[name] = append(shown[name], question.Request)
			}
		}
		for name, requests := range shown {
			if len(requests) != 2 || requests[0].Message != plain.Message || requests[1].Message != test.want {
				t.Errorf("%s: the %s shows %+v, want %q", test.language, name, requests, test.want)
			}
		}
	}
}

// The questions on cards, in both Priority views and in alerts are worded for each client,
// and the shared ones stay as they were. Words that do not say the message, and
// a message without words, leave it alone.
func TestFramesWordTheirCardsPriorityAndAlertsForEachClientWithoutChangingTheSharedFrame(t *testing.T) {
	message, stale := l10n.Msg("Settings"), l10n.Msg("Resume this goal?")
	forms := []struct {
		message string
		words   *l10n.Message
	}{{message.English(), &message}, {"Asked by the agent", nil}, {"Rewritten by an older daemon", &stale}}
	var cards core.SnapshotMap[string, NotificationCard]
	var items []core.PriorityItem
	for i, form := range forms {
		id := string(rune('a' + i))
		cards.Insert(id, NotificationCard{Form: &CardForm{Source: CardFormSourceElicitation, RequestID: id, Message: form.message, Words: form.words}})
		items = append(items, core.PriorityItem{ID: id, Form: &core.PriorityFormRef{RequestID: id, Message: form.message, Words: form.words}})
	}
	cards.Insert("no question", NotificationCard{})
	items = append(items, core.PriorityItem{ID: "no question"})
	long := l10n.Msg("Review failed: %s", strings.Repeat("because ", 40))
	alerts := []AlertEvent{
		{Sequence: 1, Text: message.English(), Words: &message},
		// Desktop notifications and pushes show the alert line as it is, so
		// AlertLine removes what would act on the display.
		{Sequence: 2, Text: AlertLine("abc\u202etxt.exe \x1b[31mred\x1b[0m\u0085 bell\x07")},
		{Sequence: 3, Text: AlertLine(long.English()), Words: &long},
	}
	metadata := RuntimeMetadata{NotificationCards: &cards, AlertEvents: alerts}
	notifications, activity := &core.PriorityNotifications{Items: items}, &core.PriorityActivity{Items: items}
	snapshot := RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &RuntimeProjection{Metadata: metadata, PriorityNotifications: notifications, PriorityActivity: activity}}
	delta := RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{Metadata: &metadata, PriorityNotifications: notifications, PriorityActivity: activity}}
	for _, test := range []struct {
		language l10n.Language
		want     string
	}{{"fr", "Paramètres"}, {"es", "Configuración"}, {l10n.English, "Settings"}} {
		in := l10n.For(test.language)
		if want := message.In(in); want != test.want {
			t.Fatalf("%s: the catalog says %q", test.language, want)
		}
		projection, changes := snapshot.In(in).Projection, delta.In(in).Changes
		for where, shown := range map[string][]AlertEvent{"snapshot": projection.Metadata.AlertEvents, "delta": changes.Metadata.AlertEvents} {
			for i, want := range []string{test.want, "abctxt.exe red bell", AlertLine(long.In(in))} {
				if shown[i].Text != want {
					t.Errorf("%s: the %s's alert reads %q, want %q", test.language, where, shown[i].Text, want)
				}
			}
		}
		for where, shown := range map[string][]core.PriorityItem{
			"snapshot's notifications": projection.PriorityNotifications.Items, "snapshot's activity": projection.PriorityActivity.Items,
			"delta's notifications": changes.PriorityNotifications.Items, "delta's activity": changes.PriorityActivity.Items,
		} {
			for i, want := range []string{test.want, forms[1].message, forms[2].message} {
				if shown[i].Form.Message != want {
					t.Errorf("%s: the %s asks %q, want %q", test.language, where, shown[i].Form.Message, want)
				}
			}
		}
		for where, shown := range map[string]*core.SnapshotMap[string, NotificationCard]{
			"snapshot's card": projection.Metadata.NotificationCards, "delta's card": changes.Metadata.NotificationCards,
		} {
			for i, want := range []string{test.want, forms[1].message, forms[2].message} {
				if card := shown.GetShared(string(rune('a' + i))); card.Form.Message != want {
					t.Errorf("%s: the %s asks %q, want %q", test.language, where, card.Form.Message, want)
				}
			}
		}
	}
}

func TestFramesWordViewErrorsWithoutChangingTheSharedFrame(t *testing.T) {
	words := l10n.Msg("Settings")
	view := &RuntimeSessionView{Error: &ViewError{Kind: ViewErrorKindUnreachable, Message: words.English(), Words: &words}}
	snapshot := RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &RuntimeProjection{}}
	snapshot.Projection.Sessions.Insert("s", *view)
	delta := RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{Sessions: KeyChanges[RuntimeSessionView]{{ID: "s", Value: view}}}}
	french := l10n.For("fr")
	full := snapshot.In(french).Projection.Sessions.GetShared("s")
	update := delta.In(french).Changes.Sessions[0].Value
	if full.Error.Detail() != "Paramètres" || update.Error.Detail() != "Paramètres" {
		t.Fatalf("snapshot %q, delta %q", full.Error.Detail(), update.Error.Detail())
	}
	if snapshot.Projection.Sessions.GetShared("s").Error.Detail() != "Settings" || delta.Changes.Sessions[0].Value.Error.Detail() != "Settings" {
		t.Fatal("localization changed the shared frame")
	}
}
