package worker

import (
	"maps"
	"reflect"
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

// An interruption the ACP runtime emits, the one a harness restart records and
// the one a restarted worker writes reach the relay journal with their words;
// one that is only an error's text has none.
func TestAnInterruptionKeepsItsWordsInTheRelayJournal(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	rtMust(relay.RecordObservation(rtSessionConfigured()))
	start := func(id string) map[string]core.RelayCommand {
		submitRelay(relay, id, prompt(id))
		claimed := rtMust(relay.ClaimPendingCommands(true))
		if len(claimed) != 1 || claimed[0].CommandID != id {
			t.Fatalf("claimed %#v, want %s", claimed, id)
		}
		return map[string]core.RelayCommand{id: claimed[0].Command}
	}
	closed := l10n.Msg("prompt interrupted because the session was closed")
	unconfirmed := l10n.Msg("Steering delivery is unconfirmed: %s", "connection lost")
	for id, event := range map[string]core.RuntimeEvent{
		"prompt-closed":      core.RuntimeInterruptionOf("prompt-closed", core.OutcomeReasonRequestedCancellation, closed),
		"prompt-unconfirmed": core.RuntimeInterruptionOf("prompt-unconfirmed", core.OutcomeReasonRuntimeFailure, unconfirmed),
		"prompt-plain":       core.RuntimeEventCommandInterrupted{RequestID: "prompt-plain", Reason: core.OutcomeReasonRuntimeFailure, Message: "bridge failed"},
	} {
		if err := recordRuntimeEventLocked(relay, start(id), event, nil); err != nil {
			t.Fatal(err)
		}
	}
	start("prompt-restarted")
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))

	french := l10n.For("fr")
	read := map[string][2]string{}
	for _, event := range retainedEvents(relay) {
		if interrupted, ok := event.Observation.(core.RelayObservationCommandInterrupted); ok {
			line := [2]string{interrupted.Message}
			if interrupted.Words != nil {
				line[1] = interrupted.Words.In(french)
			}
			read[interrupted.CommandID] = line
		}
	}
	restarted := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
	want := map[string][2]string{
		"prompt-closed":      {closed.English(), closed.In(french)},
		"prompt-unconfirmed": {"Steering delivery is unconfirmed: connection lost", unconfirmed.In(french)},
		"prompt-plain":       {"bridge failed", ""},
		"prompt-restarted":   {restarted.English(), restarted.In(french)},
	}
	if !maps.Equal(read, want) {
		t.Errorf("the journal's interruptions read %q, want %q", read, want)
	}
	for id, line := range want {
		if line[0] == line[1] {
			t.Errorf("%s has no French translation", id)
		}
	}
}

// A line whose text and words do not fit one event together keeps the whole
// English text and no words; one whose text alone does not fit is shortened
// as a line without words is.
func TestAnOversizedLineIsRecordedInEnglishAlone(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	fits := strings.Repeat("x", core.RelayEventByteBudget*3/4) + " the end"
	tooLong := strings.Repeat("y", core.RelayEventByteBudget*3/2) + " the end"
	notice := l10n.Msg("prompt failed: %s", fits)
	for _, observation := range []core.RelayObservation{
		core.RelayWarningOf(l10n.Msg("prompt failed: %s", fits)),
		core.RelayObservationNotice{Message: notice.English(), Words: &notice},
		core.RelayWarningOf(l10n.Msg("prompt failed: %s", tooLong)),
		core.RelayObservationWarning{Message: "prompt failed: " + tooLong},
	} {
		if _, err := relay.RecordObservation(observation); err != nil {
			t.Fatal(err)
		}
	}
	oversized := l10n.Msg("Steering delivery is unconfirmed: %s", fits)
	clamped, err := core.ClampObservation(core.RelayObservationCommandInterrupted{
		CommandID: "prompt-1", Command: core.RelayCommandKindPrompt, Message: oversized.English(), Words: &oversized,
	}, core.RelayEventByteBudget)
	if interrupted, ok := clamped.(core.RelayObservationCommandInterrupted); err != nil || !ok ||
		interrupted.Words != nil || interrupted.Message != oversized.English() {
		t.Errorf("an oversized interruption was not recorded whole in English alone (%v)", err)
	}
	form := core.ElicitationRequest{ID: "form-1", Message: oversized.English(), Fields: []core.ElicitationField{}}
	clamped, err = core.ClampObservation(core.RelayObservationElicitationRequested{
		Request: form, Words: &core.ElicitationWords{Fields: map[string]core.ElicitationFieldWords{"action": {Title: &oversized}}},
	}, core.RelayEventByteBudget)
	if asked, ok := clamped.(core.RelayObservationElicitationRequested); err != nil || !ok || asked.Words != nil || !reflect.DeepEqual(asked.Request, form) {
		t.Errorf("an oversized question was not recorded whole in English alone (%v)", err)
	}
	var lines []string
	for _, event := range retainedEvents(relay) {
		switch line := event.Observation.(type) {
		case core.RelayObservationWarning:
			if line.Words != nil {
				t.Error("an oversized warning kept its words")
			}
			lines = append(lines, line.Message)
		case core.RelayObservationNotice:
			if line.Words != nil {
				t.Error("an oversized notice kept its words")
			}
			lines = append(lines, line.Message)
		default:
		}
	}
	if len(lines) != 4 {
		t.Fatalf("the journal holds %d lines, want 4", len(lines))
	}
	for index, line := range lines[:2] {
		if line != "prompt failed: "+fits {
			t.Errorf("line %d holds %d bytes, want the whole text of %d", index, len(line), len("prompt failed: "+fits))
		}
	}
	if lines[2] != lines[3] || !strings.Contains(lines[2], "mj truncated") {
		t.Errorf("a line too long by itself holds %d bytes, want the %d a line without words keeps", len(lines[2]), len(lines[3]))
	}
}

// The question about a model that is gone reaches the relay journal with its
// words and keeps them when the worker restarts, while the question the worker
// compares with its live one stays as it was asked.
func TestARecoveryQuestionKeepsItsWordsInTheRelayJournal(t *testing.T) {
	root := t.TempDir()
	relay := rtMust(openRelay(t, root, session, "test"))
	title, message := l10n.Msg("Settings"), l10n.Msg("Review failed: %s", "the reviewer stopped")
	titleText := title.English()
	request := core.ElicitationRequest{ID: "form-1", Title: &titleText, Message: message.English(), Fields: []core.ElicitationField{{
		ID: "choice", Title: title.English(), Kind: core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "a", Title: title.English()}}},
	}}}
	fields := map[string]core.ElicitationFieldWords{"choice": {Title: &title, Options: map[string]*l10n.Message{"a": &title}}}
	event := core.RuntimeEventElicitationRequested{Request: request, Words: &core.ElicitationWords{Title: &title, Message: &message, Fields: fields}}
	if err := recordRuntimeEventLocked(relay, map[string]core.RelayCommand{}, event, nil); err != nil {
		t.Fatal(err)
	}
	if held := relay.snapshot.PendingElicitations["form-1"]; !reflect.DeepEqual(held, &request) {
		t.Errorf("the worker holds the question %+v, want %+v", held, request)
	}
	relay.Shutdown()
	relay = rtMust(openRelay(t, root, session, "test"))

	french := l10n.For("fr")
	var asked int
	for _, event := range retainedEvents(relay) {
		question, ok := event.Observation.(core.RelayObservationElicitationRequested)
		if !ok {
			continue
		}
		asked++
		if !reflect.DeepEqual(question.Request, request) {
			t.Errorf("the journal's question is %+v, want %+v", question.Request, request)
		}
		if words := question.Words; words == nil || words.Title.In(french) != "Paramètres" || words.Message.In(french) != message.In(french) || words.Description != nil ||
			!reflect.DeepEqual(words.Fields, fields) {
			t.Errorf("the journal's question has the words %+v", words)
		}
	}
	if asked != 1 {
		t.Errorf("the journal holds %d questions, want 1", asked)
	}
}
