package worker

import (
	"slices"
	"strings"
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

// A warning the ACP runtime emits, and the notice that it restarts the harness,
// reach the relay journal with their words, including the sentence one quotes;
// a diagnostic emitted without words has none.
func TestARuntimeWarningKeepsItsWordsInTheRelayJournal(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	inFlight := map[string]core.RelayCommand{}
	stalled := turnStallMessage(core.HarnessKindMuse, core.StallVerdictSilent{SilentMs: 630_000})
	restarting := l10n.Msg(acpBridgeRestartWarning)
	for _, event := range []core.RuntimeEvent{
		core.RuntimeWarningOf(stalled),
		core.RuntimeEventHarnessRestarting{Message: restarting.English(), Words: &restarting},
		core.RuntimeEventWarning{Message: "native agent update: bad index"},
	} {
		if err := recordRuntimeEventLocked(relay, inFlight, event, nil); err != nil {
			t.Fatal(err)
		}
	}
	french := l10n.For("fr")
	var english, worded []string
	for _, event := range retainedEvents(relay) {
		if warning, ok := event.Observation.(core.RelayObservationWarning); ok {
			english = append(english, warning.Message)
			if warning.Words == nil {
				worded = append(worded, "")
				continue
			}
			worded = append(worded, warning.Words.In(french))
		}
	}
	if want := []string{stalled.English(), string(acpBridgeRestartWarning), "native agent update: bad index"}; !slices.Equal(english, want) {
		t.Errorf("the journal's warnings read %q, want %q", english, want)
	}
	if len(worded) != 3 || !strings.Contains(worded[0], "environ 10 minutes") || strings.Contains(worded[0], "activity") ||
		worded[1] != french.T(acpBridgeRestartWarning) || worded[1] == english[1] || worded[2] != "" {
		t.Errorf("the journal's warnings read in French %q", worded)
	}
}
