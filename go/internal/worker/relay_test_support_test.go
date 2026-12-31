// Port of the test_support module of mj-worker/src/relay.rs, and of its
// other cfg(test) items.
//
// Like the Rust helpers, these panic on an unexpected result instead of
// taking a *testing.T, so callers pass the same arguments as in Rust.

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"

// glideAnswer is a recorded GLiDE answer whose frozen rule gives expected
// (await_input, finished, wait, retry_provider, recover_quota or
// uncertain). background replaces the leftover-process distribution
// [needed, unneeded, unclear] when a test needs a particular quiet judgment.
func glideAnswer(expected string, background *[3]float64) core.Probabilities {
	encoded, err := jsonvalue.Marshal(testSamples())
	if err != nil {
		panic(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var samples []map[string]any
	if err := decoder.Decode(&samples); err != nil {
		panic(err)
	}
	index := slices.IndexFunc(samples, func(sample map[string]any) bool { return sample["expected"] == expected })
	if index < 0 {
		panic(fmt.Sprintf("no recorded GLiDE answer for %s", expected))
	}
	answer := samples[index]
	if background != nil {
		answers := answer["answers"].(map[string]any)
		axis, _ := answers["background"].(map[string]any)
		if axis == nil {
			axis = map[string]any{}
			answers["background"] = axis
		}
		axis["probabilities"] = map[string]any{
			"needed":   background[0],
			"unneeded": background[1],
			"unclear":  background[2],
		}
	}
	rewritten, err := jsonvalue.Marshal(answer)
	if err != nil {
		panic(err)
	}
	value, err := jsonvalue.Parse(rewritten)
	if err != nil {
		panic(err)
	}
	probabilities, err := core.ProbabilitiesParse(value)
	if err != nil {
		panic(err)
	}
	return probabilities
}

// relayTempDir is t.TempDir for the root of a relay that is given a verdict
// harness. Such a relay writes Jev diagnostics from the decision log's own
// goroutine (Rust's writer thread), so the cleanup first drains that writer:
// the directory is removed only after the writes queued during the test have
// landed.
func relayTempDir(t *testing.T) string {
	root := t.TempDir()
	t.Cleanup(func() {
		// The read is ordered after every queued write; its answer is unused.
		_, _ = core.JevRead(filepath.Join(root, "jev-decisions"), session, nil)
	})
	return root
}

func relayRequest(requestID string, request core.RelayRequest) core.RelayRequestEnvelope {
	return core.RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	}
}

func submitRelay(relay *DurableRelay, commandID string, command core.RelayCommand) uint64 {
	response := relay.Handle(relayRequest("request-"+commandID, core.RelayRequestSubmit{CommandID: commandID, Command: command}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	accepted, isAccepted := ok.Payload.(core.RelayResponsePayloadAccepted)
	if !isOk || !isAccepted {
		panic(fmt.Sprintf("expected accepted relay command, got %#v", response.Body))
	}
	if accepted.CommandID != commandID {
		panic(fmt.Sprintf("accepted command %q, expected %q", accepted.CommandID, commandID))
	}
	return accepted.Ordinal
}

func relayTestDigestAt(relay *DurableRelay, ordinal uint64) string {
	digest, ok, err := relay.digestAt(ordinal)
	if err != nil || !ok {
		panic(fmt.Sprintf("no digest at ordinal %d: %v", ordinal, err))
	}
	return digest
}

func attachRelay(relay *DurableRelay, requestID string, afterOrdinal uint64) core.RelayResponseEnvelope {
	afterDigest := relayTestDigestAt(relay, afterOrdinal)
	return relay.Handle(relayRequest(requestID, core.RelayRequestAttach{AfterOrdinal: afterOrdinal, AfterDigest: afterDigest}))
}

func acknowledgeRelay(relay *DurableRelay, requestID string, throughOrdinal uint64) core.RelayResponseEnvelope {
	throughDigest := relayTestDigestAt(relay, throughOrdinal)
	return relay.Handle(relayRequest(requestID, core.RelayRequestAcknowledge{ThroughOrdinal: throughOrdinal, ThroughDigest: throughDigest}))
}

func prompt(text string) core.RelayCommand {
	block := acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}
	return core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{block}}
}

func setConfig(key, value string) core.RelayCommand {
	return core.RelayCommandSetConfig{Key: key, Value: value}
}

// completeAppliedConfig journals what the worker does once the harness
// applies a SetConfig: the applied value, then the completion.
func completeAppliedConfig(t *testing.T, relay *DurableRelay, commandID, key, value string) {
	t.Helper()
	if _, err := relay.RecordObservation(core.RelayObservationConfigurationUpdated{Key: key, Value: value}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandCompleted(commandID, core.RelayCommandOutcomeConfigured{}); err != nil {
		t.Fatal(err)
	}
}

func queuedCommandIDs(relay *DurableRelay) []string {
	var ids []string
	for _, queued := range relay.OperationalState().QueuedPrompts {
		ids = append(ids, queued.CommandID)
	}
	return ids
}

func finishPrompt(relay *DurableRelay, commandID string) {
	if _, err := relay.RecordCommandCompleted(commandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"}); err != nil {
		panic(err)
	}
}

func retainedEvents(relay *DurableRelay) []core.RelayEvent {
	events, err := relay.EventsAfter(relay.snapshot.RetainedThrough(), relay.snapshot.RetainedDigest())
	if err != nil {
		panic(err)
	}
	return events
}

func submitRelease(relay *DurableRelay, commandID, barrierCommandID string) core.RelayResponseEnvelope {
	return relay.Handle(relayRequest("request-"+commandID, core.RelayRequestSubmit{
		CommandID: commandID,
		Command:   core.RelayCommandReleaseCheckpoint{BarrierCommandID: barrierCommandID},
	}))
}

func submitFloor(relay *DurableRelay, commandID string, through core.RelayCursor) core.RelayResponseEnvelope {
	return relay.Handle(relayRequest("request-"+commandID, core.RelayRequestSubmit{
		CommandID: commandID,
		Command:   core.RelayCommandAdvanceRecoveryFloor{Through: through},
	}))
}

func readyCheckpoint(relay *DurableRelay, commandID string) core.RelayCursor {
	submitRelay(relay, commandID, core.RelayCommandBeginCheckpoint{})
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		panic(err)
	}
	if len(claimed) != 1 || claimed[0].CommandID != commandID {
		panic(fmt.Sprintf("expected only %s claimed, got %#v", commandID, claimed))
	}
	if _, err := relay.RecordCheckpointReady(commandID); err != nil {
		panic(err)
	}
	return *relay.OperationalState().CheckpointReady
}

// liveBaselineWaitMessage is the wait notice a live baseline would publish
// now, if anything blocks it.
func (r *DurableRelay) liveBaselineWaitMessage() (string, bool) {
	blockers := englishBlockers(r.adoptionBlockers())
	if len(blockers) == 0 {
		return "", false
	}
	return "waiting for " + strings.Join(blockers, "; "), true
}

// injectCommitWriteFault makes the next commit fail as a write that rolled
// back.
func (r *DurableRelay) injectCommitWriteFault() {
	r.db.setFault(relayCommitFaultWrite)
}

// injectCommitWriteFaultAfter lets commits succeed before the next one fails
// as a write that rolled back.
func (r *DurableRelay) injectCommitWriteFaultAfter(commits int) {
	r.db.setFault(relayCommitFaultWrite)
	r.db.faultAfter = commits
}

// clearCommitFault drops a fault that has not fired yet.
func (r *DurableRelay) clearCommitFault() {
	r.db.fault = nil
	r.db.faultAfter = 0
}

// injectCommitSyncFault makes the next commit fail as a sync, which fences
// every later write.
func (r *DurableRelay) injectCommitSyncFault() {
	r.db.setFault(relayCommitFaultSync)
}

// exportLegacyRoot closes the relay and rewrites its root as the legacy
// engine left it: relay-state.json and a journal holding every retained
// event, with no database.
func exportLegacyRoot(relay *DurableRelay) {
	root := relay.Root()
	snapshot := relay.snapshot.Clone()
	snapshot.FormatVersion = core.RelayStateVersion
	events, err := relay.db.eventsAfter(snapshot.RetainedThrough(), snapshot.RetainedDigest(), snapshot.RetainedThrough(), snapshot.RetainedDigest())
	if err != nil {
		panic(fmt.Sprintf("called unwrap on an error: %v", err))
	}
	relay.Shutdown()
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(filepath.Join(root, core.RelayDBFile+suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			panic(fmt.Sprintf("remove legacy fixture database: %v", err))
		}
	}
	if err := os.MkdirAll(filepath.Join(root, core.RelayJournalDir), 0o777); err != nil {
		panic(err)
	}
	var journal []byte
	for _, event := range events {
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			panic(err)
		}
		journal = append(append(journal, encoded...), '\n')
	}
	if err := os.WriteFile(filepath.Join(root, core.RelayJournalDir, core.RelayActiveSegment), journal, 0o666); err != nil {
		panic(err)
	}
	encoded, err := core.SerdeJSON(snapshot)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.RelayStateFile), encoded, 0o666); err != nil {
		panic(err)
	}
}

// persistRelaySnapshot persists the snapshot without ever recreating the
// worker root. Session teardown deletes that directory while this daemon may
// still be alive, and a recreated root holding only a snapshot cannot be
// reopened: its frontier would run ahead of a journal that no longer exists.
func persistRelaySnapshot(root string, snapshot *core.RelaySnapshot) error {
	body, err := workerRuntimeMarshalJSON(snapshot)
	if err != nil {
		return err
	}
	return core.AtomicWriteExisting(filepath.Join(root, core.RelayStateFile), body)
}

// consumeTestClaudeStop is the acknowledgement of a Claude task stop, as the
// adapter writes it.
func consumeTestClaudeStop(relay *DurableRelay, sessionID string) bool {
	update := standInSessionUpdate(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"**Task stopped by user:** sleeper."}}`)
	return relay.consumeClaudeStopAcknowledgement(&sessionID, &update)
}

// closedWithTest ends an opened relay's hold on its root when the test ends.
// Rust closed relay.db when the relay dropped; here an open one outlives the
// test, and Windows cannot remove a directory that holds an open file. The
// cleanup runs before the test's directories go, and after those of whatever
// the test built on the relay later. Shutdown twice is harmless, so a test
// that shuts its relay down to reopen the root is unaffected.
func closedWithTest(t testing.TB, relay *DurableRelay, err error) (*DurableRelay, error) {
	if err == nil {
		t.Cleanup(relay.Shutdown)
	}
	return relay, err
}

func openRelay(t testing.TB, root, sessionID, relayVersion string) (*DurableRelay, error) {
	relay, err := DurableRelayOpen(root, sessionID, relayVersion)
	return closedWithTest(t, relay, err)
}

func openRelayForHarness(t testing.TB, root, sessionID, relayVersion string, harness core.HarnessKind, initialCommands []core.InitialWorkerCommand) (*DurableRelay, error) {
	relay, err := DurableRelayOpenForHarness(root, sessionID, relayVersion, harness, initialCommands)
	return closedWithTest(t, relay, err)
}

func openRelayForHarnessWithParkedMove(t testing.TB, root, sessionID, relayVersion string, harness core.HarnessKind, initialCommands []core.InitialWorkerCommand, parkedMove *core.ParkedMoveLaunch) (*DurableRelay, error) {
	relay, err := DurableRelayOpenForLaunch(root, relayVersion, &core.WorkerLaunchConfig{
		SessionID: sessionID, Harness: harness, InitialCommands: initialCommands, ParkedMove: parkedMove,
	})
	return closedWithTest(t, relay, err)
}

func openRelayForCheckpoint(t testing.TB, root, sessionID, relayVersion string) (*DurableRelay, error) {
	relay, err := DurableRelayOpenForCheckpoint(root, sessionID, relayVersion)
	return closedWithTest(t, relay, err)
}

func openRelayForCheckpointWithInitialCommands(t testing.TB, root, sessionID, relayVersion string, initialCommands []core.InitialWorkerCommand) (*DurableRelay, error) {
	relay, err := DurableRelayOpenForCheckpointWithInitialCommands(root, sessionID, relayVersion, initialCommands)
	return closedWithTest(t, relay, err)
}
