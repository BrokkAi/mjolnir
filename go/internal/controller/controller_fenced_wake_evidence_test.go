package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWakeExitMatchesLaunch(t *testing.T) {
	var exit workerstaging.WorkerExitRecord
	if err := json.Unmarshal([]byte(`{"launch_id":"old","reason":"no space left on device"}`), &exit); err != nil {
		t.Fatal(err)
	}
	if wakeExitMatchesLaunch(&exit, "new") || wakeExitMatchesLaunch(&exit, "") {
		t.Fatal("accepted stale evidence")
	}
	if !wakeExitMatchesLaunch(&exit, "old") {
		t.Fatal("ignored matching evidence")
	}
}

type fencedWakeExecutor struct {
	core.ProcessExecutor
	root  string
	alive bool
}

func (f fencedWakeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		if f.alive {
			return core.CommandOutput{Stdout: []byte("alive")}, nil
		}
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	}
	if command.Purpose == "inspect stopped worker" {
		if strings.Contains(strings.Join(command.Args, " "), "summary") {
			data, err := worker.InspectRoot(f.root, "summary", nil)
			return core.CommandOutput{Stdout: data}, err
		}
		return core.CommandOutput{Stdout: []byte(`{"handled_commands":{"parked-move:missing-directory-move":false,"parked-move-started:missing-directory-move":false}}`)}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
}

func TestFailedWakeStaleFencedExit(t *testing.T)    { testFailedWakeFencedExit(t, false, false) }
func TestFailedWakeMatchingFencedExit(t *testing.T) { testFailedWakeFencedExit(t, true, false) }

// Hard-won: #1898: a Move that found the working directory gone left the child in Error on the destination profile.
func TestParkedMoveWithoutItsWorkingDirectoryReturnsToTheSource(t *testing.T) {
	testFailedWakeFencedExit(t, true, true)
}

func testFailedWakeFencedExit(t *testing.T, matching, moving bool) {
	t.Helper()
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	backend, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "fenced wake evidence")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	source := *controller.State.Sessions.Index(core.LatchRelaySession)
	target := source.Target
	boot := failedWakeBoot{ID: owner.OperationID()}
	var destination *core.SessionRecord
	if moving {
		moved := source
		moved.LastProfile = "destination"
		destination = &moved
		boot.MoveOperationID = "missing-directory-move"
	}
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target, ParkedAt: emptyParkedMoveCut()}, destination, nil))
	launchID := "previous-launch"
	if matching {
		launchID = owner.OperationID()
	}
	data, err := json.Marshal(map[string]any{"launch_id": launchID, "reason": "startup failed", "harness_startup_failure": map[string]string{"message": "workspace disappeared", "kind": "working_directory_unavailable"}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.FencedWorkerExitFile), data, 0600))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{root: root})
	pending := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending}
	stateBytes, err := json.Marshal(pending)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile), stateBytes, 0600))
	executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = pending })
	_, settled := controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, boot, errors.New("connection failed"), executor, &backend, workerRoot)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	want := core.SessionStateParked
	if matching && !moving {
		want = core.SessionStateError
	}
	if matching && (settled == nil || !strings.Contains(settled.Error(), core.MjCommand("trace --session "+core.LatchRelaySession)) || strings.Contains(settled.Error(), "workspace disappeared")) {
		t.Fatalf("settle error = %v, want the missing directory", settled)
	}
	if !known || state != want {
		t.Fatalf("state = %v (known %v), want %v", state, known, want)
	}
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.LastProfile != source.LastProfile {
		t.Fatalf("last_profile = %q, want the source's %q", record.LastProfile, source.LastProfile)
	}
	executor.fence.launch.With(func(record *worker.LaunchRecord) {
		if record.State != worker.LaunchRevoked {
			t.Fatalf("launch state = %q, want revoked", record.State)
		}
	})
}

func TestFailedWakeAcceptedHeldRemainsRunning(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	controller := wakingController(t, t.TempDir(), 0)
	backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "held wake")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	executor.occupied = true
	accepted := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchAccepted}
	stateBytes, err := json.Marshal(accepted)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), stateBytes, 0600))
	executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = accepted })
	_, _ = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, errors.New("connection failed"), executor, &backend, root)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateRunning {
		t.Fatalf("state = %v (known %v), want running", state, known)
	}
}

// A fenced worker that died before writing an exit leaves the reserved
// padded `null` placeholder. That is "no exit record": the local wake
// path must not error on it or log at WARN.
func TestFailedWakeFencedExitPlaceholderNull(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	controller := wakingController(t, t.TempDir(), 0)
	backend, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "fenced wake placeholder")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	placeholder := append([]byte("null"), bytes.Repeat([]byte{' '}, worker.ReservedExitRecordBytes-len("null"))...)
	placeholder[worker.ReservedExitRecordBytes-1] = '\n'
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.FencedWorkerExitFile), placeholder, 0600))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	pending := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending}
	stateBytes, err := json.Marshal(pending)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile), stateBytes, 0600))
	executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = pending })
	log := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	_, err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, errors.New("connection failed"), executor, &backend, workerRoot)
	slog.SetDefault(previous)
	if err == nil || err.Error() != "connection failed" {
		t.Fatalf("settle error = %v, want the observed failure", err)
	}
	if warnings := log.At(slog.LevelWarn); len(warnings) != 0 {
		t.Fatalf("placeholder exit record logged at WARN: %q", warnings)
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateParked {
		t.Fatalf("state = %v (known %v), want parked (no exit record)", state, known)
	}
}

func TestFailedWakeLegacyExit(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv(subagentParkPlacementKey, string(parkOnLocalBare))
	controller := wakingController(t, t.TempDir(), 0)
	backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "legacy wake evidence")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	data := []byte(`{"reason":"startup failed","harness_startup_failure":{"message":"workspace disappeared","kind":"working_directory_unavailable"}}`)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerExitFile), data, 0600))
	executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
	_, _ = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, errors.New("connection failed"), executor, &backend, root)
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateError {
		t.Fatalf("state = %v (known %v), want error", state, known)
	}
}

func TestLegacyParkedMoveFencedExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker failedBootMarker
	}{
		{"matching", 0}, {"stale", 0}, {"untagged", 0}, {"missing", 0}, {"untyped", 0}, {"unclaimed", 0},
		{"started", failedBootMarkerStarted}, {"applied", failedBootMarkerPresent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !subagentParkInChild(t, parkOnLocalBare) {
				return
			}
			installIsolatedWriter(t)
			m := interruptParkedMove(t, false, launchWithoutCut, tc.marker)
			id := m.source.ID
			intent, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			moveID, err := store.StartingParkedMoveID(id)
			requireNoError(t, err)
			if moveID != m.operation.OperationID || intent == nil || intent.OperationID == "" || !intent.HasParkedSource || intent.ParkedAt != nil {
				t.Fatalf("expected active legacy Move, got %q %+v", moveID, intent)
			}
			owner, err := store.WorkerTestPermit(context.Background(), id, "legacy Move settlement")
			requireNoError(t, err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(context.Background())
			backend, root, err := m.controller.workerPlacement(ctx, id)
			requireNoError(t, err)
			boot := failedWakeBoot{ID: intent.OperationID, MoveOperationID: moveID, Unclaimed: tc.name == "unclaimed"}
			launch := boot.ID
			failure := map[string]string{"message": "workspace disappeared", "kind": "working_directory_unavailable"}
			switch tc.name {
			case "stale":
				launch = "old"
			case "untagged":
				launch = ""
			case "untyped":
				delete(failure, "kind")
			}
			if tc.name != "missing" {
				data, err := json.Marshal(map[string]any{"launch_id": launch, "reason": "startup failed", "harness_startup_failure": failure})
				requireNoError(t, err)
				requireNoError(t, os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), data, 0600))
			}
			outcome, settled := m.controller.settleFailedUnpark(ctx, owner, id, boot, errors.New("connection failed"), m.executor, &backend, root)
			m.target.launchAtReceiptCheck.With(func(first **worker.LaunchRecord) {
				if *first == nil || (*first).State != worker.LaunchRevoked {
					t.Fatalf("expected fence before receipts, got %+v (%v)", *first, settled)
				}
			})
			if tc.name == "matching" {
				if outcome != failedWakeSettled || settled == nil || !strings.Contains(settled.Error(), core.MjCommand("trace --session "+id)) || strings.Contains(settled.Error(), "workspace disappeared") {
					t.Errorf("want missing directory rollback, got %v %v", outcome, settled)
				}
				m.requireParkedOnSource(t)
				return
			}
			record, err := store.LoadSessionRecord(id)
			requireNoError(t, err)
			saved, err := store.LoadMoveOperation(id)
			requireNoError(t, err)
			if record.LastProfile != "destination" {
				t.Fatalf("lost destination: %q", record.LastProfile)
			}
			if tc.marker != failedBootMarkerAbsent {
				if outcome != failedWakeMoveTookEffect || saved.Phase != core.MovePhaseDestinationStarting {
					t.Fatalf("receipt ignored: %v %v %+v", outcome, settled, saved)
				}
				return
			}
			if outcome != failedWakeMoveFailed || saved.Phase != core.MovePhaseFailed || optionalString(saved.Error) == "" {
				t.Fatalf("want visible Move failure, got %v %v %+v", outcome, settled, saved)
			}
		})
	}
}

// An older worker reports the parked native thread but no use evidence.
type noNativeEvidenceExecutor struct{ core.CommandExecutor }

func (e noNativeEvidenceExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	out, err := e.CommandExecutor.Execute(cmd)
	if err != nil || cmd.Purpose != "inspect stopped worker" || !strings.Contains(strings.Join(cmd.Args, " "), "summary") {
		return out, err
	}
	var summary map[string]json.RawMessage
	if err := json.Unmarshal(out.Stdout, &summary); err != nil {
		return out, err
	}
	delete(summary, "native_use_evidence")
	out.Stdout, err = json.Marshal(summary)
	return out, err
}

func TestCrossHarnessParkedMoveFencedExit(t *testing.T) {
	for _, name := range []string{"missing-directory", "other-failure"} {
		t.Run(name, func(t *testing.T) {
			if !subagentParkInChild(t, parkOnLocalBare) {
				return
			}
			installIsolatedWriter(t)
			m := interruptParkedMove(t, false, beforeWake, failedBootMarkerAbsent)
			id := m.source.ID
			relay := openUnusedParkedRelay(t, m.target.relayRoot, *m.source.NativeSessionID)
			saveParkedRelayHistory(t, relay)
			relay.Shutdown()
			cut := parkedRelayCut(t, m.target.relayRoot)
			cut.NativeUseEvidence = nil
			profile := m.controller.Config.Profiles["destination"]
			profile.Kind = core.HarnessKindClaude
			m.controller.Config.Profiles["destination"] = profile
			requireNoError(t, m.controller.applyInPlaceDestination(&m.operation))
			dest := m.controller.State.Sessions.Index(id)
			owner, err := store.WorkerTestPermit(context.Background(), id, "cross-harness parked Move")
			requireNoError(t, err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(context.Background())
			backend, root, err := m.controller.workerPlacement(ctx, id)
			requireNoError(t, err)
			boot := failedWakeBoot{ID: owner.OperationID(), MoveOperationID: m.operation.OperationID}
			requireNoError(t, store.BeginSessionUnpark(ctx, id, &store.WorkerRestartIntent{OperationID: boot.ID, Target: m.source.Target, ParkedAt: cut}, dest, nil))
			intent, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			record, err := store.LoadSessionRecord(id)
			requireNoError(t, err)
			if !intent.HasParkedSource || intent.ParkedAt == nil || optionalString(intent.ParkedAt.NativeSessionID) != *m.source.NativeSessionID || record.HarnessKind == m.source.HarnessKind || record.NativeSessionID != nil {
				t.Fatalf("invalid cross-harness fixture: %v -> %v, native %q, intent %+v", m.source.HarnessKind, record.HarnessKind, optionalString(record.NativeSessionID), intent)
			}
			pending := worker.LaunchRecord{Revision: 1, OperationID: boot.ID, State: worker.LaunchPending}
			m.target.launch.With(func(record *worker.LaunchRecord) { *record = pending })
			exit := map[string]any{"launch_id": boot.ID, "reason": "startup failed"}
			if name == "missing-directory" {
				exit["harness_startup_failure"] = map[string]string{"message": "workspace disappeared", "kind": "working_directory_unavailable"}
			}
			for file, value := range map[string]any{core.WorkerLaunchStateFile: pending, core.FencedWorkerExitFile: exit} {
				data, err := json.Marshal(value)
				requireNoError(t, err)
				requireNoError(t, os.WriteFile(filepath.Join(root, file), data, 0600))
			}
			outcome, settled := m.controller.settleFailedUnpark(ctx, owner, id, boot, errors.New("connection failed"), noNativeEvidenceExecutor{m.executor}, &backend, root)
			if name == "missing-directory" {
				if outcome != failedWakeSettled || settled == nil || !strings.Contains(settled.Error(), core.MjCommand("trace --session "+id)) || strings.Contains(settled.Error(), "workspace disappeared") {
					t.Errorf("want missing directory rollback, got %v %v", outcome, settled)
				}
				m.requireParkedOnSource(t)
				return
			}
			saved, err := store.LoadMoveOperation(id)
			requireNoError(t, err)
			record, err = store.LoadSessionRecord(id)
			requireNoError(t, err)
			if outcome != failedWakeMoveFailed || saved.Phase != core.MovePhaseFailed || optionalString(saved.Error) == "" || record.HarnessKind != dest.HarnessKind || record.LastProfile != "destination" {
				t.Fatalf("expected visible failure on destination, got %v %v %+v", outcome, settled, saved)
			}
			if record.NativeSessionID != nil {
				t.Fatalf("destination %v inherited %v thread %q", record.HarnessKind, m.source.HarnessKind, *record.NativeSessionID)
			}
		})
	}
}

func TestParkedMoveUnreadableExit(t *testing.T) {
	for _, malformed := range []struct{ name, data string }{{"truncated", `{"reason":`}, {"missing-reason", `{}`}} {
		for _, journal := range []string{"clean", "used", "no-cut"} {
			t.Run(malformed.name+"/"+journal, func(t *testing.T) {
				testParkedMoveUnreadableExit(t, journal, malformed.data)
			})
		}
	}
	t.Run("retry", func(t *testing.T) { testParkedMoveUnreadableExit(t, "no-cut", "") })
}

func testParkedMoveUnreadableExit(t *testing.T, journal, data string) {
	t.Helper()
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	stage := launchWithUnusedNative
	if journal == "no-cut" {
		stage = launchWithoutCut
	}
	m := interruptParkedMove(t, false, stage, failedBootMarkerAbsent)
	id := m.source.ID
	if journal == "used" {
		relay, err := worker.DurableRelayOpen(m.target.relayRoot, id, "1.0.0")
		requireNoError(t, err)
		requireNoError(t, relay.MarkNativeSessionUsed())
		relay.Shutdown()
	}
	intent, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(context.Background(), id, "unreadable Move exit")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	backend, root, err := m.controller.workerPlacement(ctx, id)
	requireNoError(t, err)
	boot := failedWakeBoot{ID: intent.OperationID, MoveOperationID: m.operation.OperationID}
	settle := func() (failedWakeOutcome, error) {
		return m.controller.settleFailedUnpark(ctx, owner, id, boot, errors.New("connection failed"), m.executor, &backend, root)
	}
	path := filepath.Join(root, core.FencedWorkerExitFile)
	retry := data == ""
	if retry {
		// A directory at the exit path causes a read error even as root.
		requireNoError(t, os.Mkdir(path, 0700))
		outcome, err := settle()
		if outcome != failedWakePending || err == nil {
			t.Fatalf("expected retryable read failure, got %v %v", outcome, err)
		}
		requireNoError(t, os.Remove(path))
		data = fmt.Sprintf(`{"launch_id":%q,"reason":"startup failed","harness_startup_failure":{"message":"workspace disappeared","kind":"working_directory_unavailable"}}`, boot.ID)
	}
	requireNoError(t, os.WriteFile(path, []byte(data), 0600))
	outcome, settled := settle()
	if journal == "clean" || retry {
		if outcome != failedWakeSettled || settled == nil || retry && (!strings.Contains(settled.Error(), core.MjCommand("trace --session "+id)) || strings.Contains(settled.Error(), "workspace disappeared")) {
			t.Fatalf("want rollback, got %v %v", outcome, settled)
		}
		m.requireParkedOnSource(t)
		return
	}
	saved, err := store.LoadMoveOperation(id)
	requireNoError(t, err)
	record, err := store.LoadSessionRecord(id)
	requireNoError(t, err)
	pending, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	if outcome != failedWakeMoveFailed || saved.Phase != core.MovePhaseFailed || optionalString(saved.Error) == "" || record.LastProfile != "destination" || pending != nil {
		t.Fatalf("want visible failure on destination with intent retired, got %v %v (phase %v, profile %q, pending %t)", outcome, settled, saved.Phase, record.LastProfile, pending != nil)
	}
}
