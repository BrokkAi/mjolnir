package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A host path stand-in that must reach the daemon log only.
const privateWorkingDirectoryMarker = "private-worker-directory-marker"

type failedWakeReadOnlyExecutor struct {
	core.ProcessExecutor
	wantDigest   string
	present      bool
	liveness     string
	launchID     string
	reads        int
	platforms    int
	layoutStatus int
}

func (e *failedWakeReadOnlyExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte(e.liveness + "\n")}, nil
	case "inspect worker launch state":
		if e.layoutStatus != 0 {
			return core.CommandOutput{Status: e.layoutStatus}, nil
		}
		return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
	case "verify shared Mjolnir worker":
		if e.wantDigest != "" && strings.Contains(strings.Join(command.Args, " "), e.wantDigest) {
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		return core.CommandOutput{}, errors.New("unexpected store verification")
	case "detect target platform":
		e.platforms++
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "":
		if strings.Contains(strings.Join(command.Args, " "), "read-launch") {
			return core.CommandOutput{Status: 2, Stderr: []byte("error: unrecognized subcommand 'read-launch'")}, nil
		}
		if !strings.Contains(strings.Join(command.Args, " "), "windows-probe") {
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", command.Args)
		}
		if !strings.Contains(strings.Join(command.Args, " "), e.wantDigest) {
			return core.CommandOutput{}, errors.New("wrong exit digest")
		}
		e.reads++
		if !e.present {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`{"launch_id":%q,"reason":"startup failed","harness_startup_failure":{"message":%q,"kind":"working_directory_unavailable"}}`, e.launchID, privateWorkingDirectoryMarker)), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("forbidden publication or store operation %q", command.Purpose)
	}
}

func TestFailedUnparkWindowsLiveOrUnknownSkipsEvidence(t *testing.T) {
	for _, liveness := range []string{"alive", "starting", "invalid"} {
		t.Run(liveness, func(t *testing.T) {
			backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
			executor := &failedWakeReadOnlyExecutor{liveness: liveness}
			controller := &Controller{}
			_, err := controller.settleFailedUnpark(context.Background(), nil, "session", failedWakeBoot{}, errors.New("connection failed"), executor, backend, "worker")
			if err == nil || executor.reads != 0 || executor.platforms != 0 {
				t.Fatalf("err=%v reads=%d platforms=%d", err, executor.reads, executor.platforms)
			}
		})
	}
}

func TestFailedUnparkWindowsEvidencePresent(t *testing.T) {
	failedUnparkWindowsEvidence(t, true, false)
}
func TestFailedUnparkWindowsEvidenceAbsent(t *testing.T) {
	failedUnparkWindowsEvidence(t, false, false)
}

func TestFailedUnparkWindowsLateBuild(t *testing.T) { failedUnparkWindowsEvidence(t, true, true) }
func failedUnparkWindowsEvidence(t *testing.T, present, late bool) {
	t.Helper()
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	log := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	defer slog.SetDefault(previous)
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	executor := &failedWakeReadOnlyExecutor{present: present, liveness: "dead"}
	result := workerstaging.WorkerBinarySourceResult{Availability: workerstaging.WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: strings.Repeat("a", 64)}}
	if late {
		result = workerstaging.WorkerBinarySourceResult{Error: "missing at startup"}
		source := filepath.Join(t.TempDir(), "worker")
		requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
		t.Setenv("MJ_WORKER_BINARY", source)
		digest, err := core.WorkerExecutableDigest(source)
		requireNoError(t, err)
		executor.wantDigest = digest
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: result}})
	if late {
		requireNoError(t, workerstaging.PrepareWindowsCleanupWorker(t.Context(), executor, backend))
	}
	controller := wakingController(t, t.TempDir(), 0)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "failed wake evidence")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no permit")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	executor.launchID = owner.OperationID()
	fenced := newFenceFixtureExecutor(t, executor)
	_, err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, errors.New("connection failed"), fenced, backend, "worker")
	warnings := strings.Join(log.At(slog.LevelWarn), "\n")
	if err == nil || executor.reads != 1 || downloads.Load() != 0 || (!present && !strings.Contains(warnings, "could not read the failed wake's worker exit record")) {
		t.Fatalf("error=%v reads=%d downloads=%d warnings=%s", err, executor.reads, downloads.Load(), warnings)
	}
	if present {
		trace := core.MjCommand("trace --session " + core.LatchRelaySession)
		record, loadErr := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, loadErr)
		if strings.Contains(err.Error(), privateWorkingDirectoryMarker) || !strings.Contains(err.Error(), trace) ||
			record == nil || record.LastError == nil || strings.Contains(*record.LastError, privateWorkingDirectoryMarker) || !strings.Contains(*record.LastError, trace) ||
			!strings.Contains(warnings, privateWorkingDirectoryMarker) {
			t.Fatalf("error=%v record=%+v warnings=%s, want trace command in both, marker only in warning", err, record, warnings)
		}
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatal("failed wake intent remains")
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	expected := core.SessionStateParked
	if present {
		expected = core.SessionStateError
	}
	if !known || state != expected {
		t.Fatalf("state=%v known=%v expected=%v", state, known, expected)
	}
}

type truncatedWakeEvidenceExecutor struct{ core.ProcessExecutor }

func (truncatedWakeEvidenceExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "inspect worker launch state":
		return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
	case "read the Mjolnir worker's exit record":
		return core.CommandOutput{Stdout: []byte(`{"reason":"truncated`)}, nil
	default:
		if strings.Contains(strings.Join(command.Args, " "), "read-launch") {
			return core.CommandOutput{Status: 2, Stderr: []byte("error: unrecognized subcommand 'read-launch'")}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
	}
}

func TestFailedUnparkWithTruncatedExitRollsBack(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "truncated wake evidence")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("no permit")
	}
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	_, err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, errors.New("connection failed"), truncatedWakeEvidenceExecutor{}, backend, "worker")
	if err == nil || strings.Contains(err.Error(), "unpark remains pending") {
		t.Fatalf("error=%v", err)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending != nil {
		t.Fatal("truncated exit evidence left the pending intent")
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state != core.SessionStateParked {
		t.Fatalf("state=%v known=%v", state, known)
	}
}

func TestFailedUnparkFenceReadFailureKeepsIntent(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "failed fence read")
	requireNoError(t, err)
	defer owner.Release()
	ctx := owner.ScopeBlocking(context.Background())
	target := controller.State.Sessions.Index(core.LatchRelaySession).Target
	requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	executor := &failedWakeReadOnlyExecutor{liveness: "dead", layoutStatus: 2}
	_, err = controller.settleFailedUnpark(ctx, owner, core.LatchRelaySession, failedWakeBoot{ID: owner.OperationID()}, errors.New("connection failed"), executor, backend, "worker")
	if err == nil || !strings.Contains(err.Error(), "read the worker launch fence") {
		t.Fatalf("error=%v", err)
	}
	pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
	requireNoError(t, err)
	if pending == nil {
		t.Fatal("failed fence read settled intent")
	}
	state, known, err := store.LoadSessionState(core.LatchRelaySession)
	requireNoError(t, err)
	if !known || state == core.SessionStateParked || state == core.SessionStateError {
		t.Fatalf("unexpected rollback state=%v known=%v", state, known)
	}
}
