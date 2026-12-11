package wiretypes

import (
	"testing"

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
			shown = frame.NoticesIn(french).Projection.Metadata.Notices
		} else {
			shown = frame.NoticesIn(french).Changes.Metadata.Notices
		}
		if shown[0].Text != "Paramètres" || shown[1].Text != "made as a sentence" {
			t.Errorf("%s: worded notices %+v", name, shown)
		}
		if notices[0].Text != "Settings" {
			t.Errorf("%s: wording a frame changed the shared notice: %+v", name, notices[0])
		}
		var english []RuntimeNotice
		if frame.Projection != nil {
			english = frame.NoticesIn(l10n.For(l10n.English)).Projection.Metadata.Notices
		} else {
			english = frame.NoticesIn(l10n.For(l10n.English)).Changes.Metadata.Notices
		}
		if english[0].Text != "Settings" {
			t.Errorf("%s: English notices %+v", name, english)
		}
	}
}
