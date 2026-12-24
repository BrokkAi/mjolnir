package wiretypes

import (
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
	snapshot := RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &RuntimeProjection{Metadata: RuntimeMetadata{Notices: notices}}}
	delta := RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{Metadata: &RuntimeMetadata{Notices: notices}}}
	french := l10n.For("fr")
	for name, frame := range map[string]RuntimeFrame{"snapshot": snapshot, "delta": delta} {
		var shown []RuntimeNotice
		if frame.Projection != nil {
			shown = frame.In(french).Projection.Metadata.Notices
		} else {
			shown = frame.In(french).Changes.Metadata.Notices
		}
		if shown[0].Text != "Paramètres" || shown[1].Text != "made as a sentence" {
			t.Errorf("%s: worded notices %+v", name, shown)
		}
		if notices[0].Text != "Settings" {
			t.Errorf("%s: wording a frame changed the shared notice: %+v", name, notices[0])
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
	metadata := RuntimeMetadata{Reviews: []RuntimeReviewView{{}, {Questions: []ReviewerQuestion{{Request: plain}, {Request: worded}}}}}
	snapshot := RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &RuntimeProjection{Metadata: metadata}}
	delta := RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{
		Metadata:    &metadata,
		Transcripts: []KeyedTranscriptChange{{ID: "quiet"}, {ID: "asking", Change: TranscriptChange{Items: TranscriptItems{Header: &header}}}},
	}}
	for _, test := range []struct {
		language l10n.Language
		want     string
	}{{"fr", "Paramètres"}, {l10n.English, "Settings"}} {
		in := l10n.For(test.language)
		shown := map[string][]core.ElicitationRequest{
			"tail":  SessionTailReply{Header: &header}.In(in).Header.PendingElicitations,
			"delta": delta.In(in).Changes.Transcripts[1].Change.Items.Header.PendingElicitations,
		}
		for name, metadata := range map[string]RuntimeMetadata{
			"snapshot's review": snapshot.In(in).Projection.Metadata, "delta's review": *delta.In(in).Changes.Metadata,
		} {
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
