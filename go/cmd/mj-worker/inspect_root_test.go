// Port of mj-worker-bin/tests/inspect_root.rs: read-only inspection of
// stopped and live worker roots.

//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func inspectRoot(t *testing.T, root, mode string) core.CommandOutput {
	t.Helper()
	command := core.NewCommandSpec(workerExecutable, []string{
		"worker", "inspect-root", "--mode", mode, "--command-id", "missing", "--root", root,
	})
	output, err := core.CancellableProcessExecutorWithTimeout(20 * time.Second).Execute(&command)
	if err != nil {
		t.Fatalf("run inspect-root: %v", err)
	}
	return output
}

// inspectValue decodes what inspect-root printed.
func inspectValue(t *testing.T, output core.CommandOutput) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(output.Stdout, &value); err != nil {
		t.Fatalf("inspect-root writes JSON: %v: %s", err, output.Stdout)
	}
	return value
}

func TestInspectRootPreservesOldSnapshotRefusesLiveLockAndFence(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	out := inspectRoot(t, missing, "summary")
	if out.Status != 0 {
		t.Fatalf("status %d: %s", out.Status, out.Stdout)
	}
	if inspectValue(t, out)["present"] != false {
		t.Fatalf("a missing root is not present: %s", out.Stdout)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("inspection created %s: %v", missing, err)
	}
	lock, err := os.Create(filepath.Join(dir, "worker.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	snapshot := core.NewRelaySnapshot("test")
	snapshot.FormatVersion = 35
	encoded, err := core.SerdeJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, core.RelayStateFile)
	if err := os.WriteFile(statePath, encoded, 0o666); err != nil {
		t.Fatal(err)
	}
	// One request changes something and waits for the daemon; the other can be
	// repeated.
	requests := map[string]core.SubagentToolRequest{
		"decision": {RequestID: "decision", CreatedAtMs: 1, Action: core.SubagentToolActionProposeDecision{}},
		"listing":  {RequestID: "listing", CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}},
	}
	writeJSON(t, filepath.Join(dir, "subagents.json"), map[string]any{"requests": requests, "results": map[string]any{}})
	for _, mode := range []string{"receipt-check", "summary", "export-events"} {
		asked := core.EpochMillis()
		out := inspectRoot(t, dir, mode)
		if out.Status != 0 {
			t.Fatalf("%s", out.Stdout)
		}
		value := inspectValue(t, out)
		if value["present"] != true {
			t.Fatalf("%s: %s", mode, out.Stdout)
		}
		if mode == "receipt-check" && jsonPath(value, "handled_commands", "missing") != false {
			t.Fatalf("receipt-check: %s", out.Stdout)
		}
		// The daemon reads the state's times against the clock that recorded
		// them.
		if at, ok := value["worker_time_ms"].(float64); mode == "summary" && (!ok || int64(at) < asked || int64(at) > core.EpochMillis()) {
			t.Fatalf("summary: %s", out.Stdout)
		}
		if mode == "summary" && value["unfinished_tool_requests"] != 1.0 {
			t.Fatalf("summary: %s", out.Stdout)
		}
		if mode == "export-events" && !reflect.DeepEqual(value["events"], []any{}) {
			t.Fatalf("export-events: %s", out.Stdout)
		}
		if got, err := os.ReadFile(statePath); err != nil || string(got) != string(encoded) {
			t.Fatalf("%s rewrote the snapshot: %v", mode, err)
		}
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	out = inspectRoot(t, dir, "summary")
	if out.Status != 42 {
		t.Fatalf("status %d: %s", out.Status, out.Stdout)
	}
	if inspectValue(t, out)["error"] != "root_in_use_by_live_worker" {
		t.Fatalf("%s", out.Stdout)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"format_version":1036}`), 0o666); err != nil {
		t.Fatal(err)
	}
	out = inspectRoot(t, dir, "summary")
	if out.Status == 0 {
		t.Fatalf("an unsupported snapshot must fail: %s", out.Stdout)
	}
	value := inspectValue(t, out)
	if value["error"] != "unsupported_schema_version" || value["format_version"] != float64(1036) {
		t.Fatalf("%s", out.Stdout)
	}
}

func TestInspectExportReadsSealedAndActiveEventsInOrderWithReceipts(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	relay, err := worker.DurableRelayOpen(root, "inspect-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	opened := func(id string) core.RelayObservation {
		return core.RelayObservationSessionOpened{NativeSessionID: id}
	}
	if _, err := relay.RecordObservation(opened("original")); err != nil {
		t.Fatal(err)
	}
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "request",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "receipt-1",
			Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
				{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "fixture"}},
			}},
		},
	})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", response.Body)
	}
	if _, err := relay.RecordObservation(opened("next")); err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	// Reconstruct a legacy root to exercise inspection of both sealed and
	// active JSONL segments, using the relay's authoritative state and events.
	snapshot, err := worker.ReadRelaySnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	relayEvents, err := worker.ReadRelayEvents(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "relay.db")); err != nil {
		t.Fatal(err)
	}
	encodedSnapshot, err := core.SerdeJSON(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, core.RelayStateFile), encodedSnapshot, 0o666); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(root, core.RelayJournalDir)
	if err := os.MkdirAll(journal, 0o777); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(journal, "active.jsonl")
	var data []byte
	for _, event := range relayEvents {
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		data = append(append(data, encoded...), '\n')
	}
	var expected []any
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var event any
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		expected = append(expected, event)
	}
	split := bytes.IndexByte(data, '\n') + 1
	first := filepath.Join(root, "first-event")
	if err := os.WriteFile(first, data[:split], 0o666); err != nil {
		t.Fatal(err)
	}
	compressed, err := exec.Command("gzip", "-c", first).Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(journal, "segment-00000000000000000001-00000000000000000001.jsonl.gz"), compressed, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(active, data[split:], 0o666); err != nil {
		t.Fatal(err)
	}
	out := inspectRoot(t, root, "export-events")
	if out.Status != 0 {
		t.Fatalf("%s", out.Stdout)
	}
	value := inspectValue(t, out)
	events, ok := value["events"].([]any)
	if !ok || len(events) < 3 {
		t.Fatalf("events = %#v", value["events"])
	}
	if !reflect.DeepEqual(events, expected) {
		t.Fatalf("events = %#v, want %#v", events, expected)
	}
	var ordinals []float64
	for _, event := range events {
		ordinal, ok := jsonPath(event, "ordinal").(float64)
		if !ok {
			t.Fatalf("event without an ordinal: %#v", event)
		}
		ordinals = append(ordinals, ordinal)
	}
	for index := 1; index < len(ordinals); index++ {
		if ordinals[index] != ordinals[index-1]+1 {
			t.Fatalf("ordinals %v are not consecutive", ordinals)
		}
	}
	receipt, ok := jsonPath(value, "handled_commands", "receipt-1").(map[string]any)
	if !ok {
		t.Fatalf("no receipt: %s", out.Stdout)
	}
	if _, ok := receipt["accepted_ordinal"].(float64); !ok {
		t.Fatalf("receipt = %#v", receipt)
	}
	if _, ok := receipt["outcome"]; !ok {
		t.Fatalf("receipt = %#v", receipt)
	}
	found := false
	for _, event := range events {
		if jsonPath(event, "command_id") == "receipt-1" {
			found = true
		}
	}
	if !found {
		t.Fatal("no event carries the receipt's command")
	}
}
