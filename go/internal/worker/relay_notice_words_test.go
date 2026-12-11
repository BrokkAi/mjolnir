package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// A notice recorded with its words reaches the relay journal with them, beside
// the English text an older reader shows; one recorded without words has none.
func TestARecordedNoticeKeepsItsWordsInTheRelayJournal(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	words := l10n.Msg("Settings")
	submitRelay(relay, "notice-words", core.RecordNoticeOf(words))
	submitRelay(relay, "notice-plain", core.RelayCommandRecordNotice{Text: "Written without words"})

	var notices []core.RelayObservationNotice
	for _, event := range retainedEvents(relay) {
		if notice, ok := event.Observation.(core.RelayObservationNotice); ok {
			notices = append(notices, notice)
		}
	}
	if len(notices) != 2 {
		t.Fatalf("the journal holds %d notices, want 2: %+v", len(notices), notices)
	}
	if notices[0].Message != "Settings" || notices[0].Words == nil || notices[0].Words.In(l10n.For("fr")) != "Paramètres" {
		t.Errorf("the recorded notice is %+v, want its English text and its words", notices[0])
	}
	if notices[1].Message != "Written without words" || notices[1].Words != nil {
		t.Errorf("the plain notice is %+v, want English text only", notices[1])
	}
}
