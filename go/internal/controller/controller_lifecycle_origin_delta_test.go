// Port of the tests of mj-controller/src/controller/lifecycle/origin_delta.rs.
// Rust: #[cfg(all(test, unix))]

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const (
	originDeltaSession   = "0123456789abcdef0123456789abcdef"
	originDeltaOperation = "origin-delta-suspend-test"
)

// originDeltaChild runs the calling test alone in an exact child with its
// own store and marker set to value (Rust: `IsolatedTest::new(test_name(..))
// .env(MARKER, value).isolated_store(dir).run()`), and reports whether this
// is that child.
func originDeltaChild(t *testing.T, marker string, values []string, configure func(test *targets.IsolatedTest, root string)) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	for _, value := range values {
		root := t.TempDir()
		test := targets.NewIsolatedTest(targets.TestName("controller::lifecycle::origin_delta::tests", t.Name())).
			Env(marker, value).
			IsolatedStore(root)
		if configure != nil {
			configure(test, root)
		}
		runIsolatedChild(t, test)
	}
	return false
}

func originDeltaReasonOf(err error) (sessiontypes.LifecycleFailureReason, bool) {
	var reason sessiontypes.LifecycleFailureReason
	if errors.As(err, &reason) {
		return reason, true
	}
	return 0, false
}

func requireSuspendPending(t *testing.T, err error) {
	t.Helper()
	if reason, ok := originDeltaReasonOf(err); !ok || reason != sessiontypes.LifecycleFailureReasonSuspendPending {
		t.Fatalf("reason = %v, %v; error: %v", reason, ok, err)
	}
}

func requireNoSuspendPending(t *testing.T, err error) {
	t.Helper()
	if reason, ok := originDeltaReasonOf(err); ok && reason == sessiontypes.LifecycleFailureReasonSuspendPending {
		t.Fatalf("the error carries SuspendPending: %v", err)
	}
}

func TestCutCheckedQuiescenceRefusalDefersQuotaMove(t *testing.T) {
	rejection := func(code core.RelayErrorCode) error {
		return &sessionruntime.RelayRejected{Err: core.NewRelayProtocolError(code, "cut changed", false, nil)}
	}
	skipWhenUnported(t, func() {
		unchanged, deferred := quiesceRejection(rejection(core.RelayErrorCodeInvalidState))
		if unchanged != nil || deferred == nil {
			t.Fatalf("an InvalidState rejection was not deferred: %v, %v", unchanged, deferred)
		}
		if !CheckpointWasDeferred(deferred) {
			t.Fatal("the deferral is not a deferred checkpoint")
		}
		unchanged, deferred = quiesceRejection(rejection(core.RelayErrorCodeInternal))
		if deferred != nil || unchanged == nil {
			t.Fatalf("an Internal rejection was deferred: %v, %v", unchanged, deferred)
		}
		if CheckpointWasDeferred(unchanged) {
			t.Fatal("an Internal rejection is a deferred checkpoint")
		}
	})
}

// A target's shell: runs the remote command line an SSH command carries in
// a local `sh`, as the SSH daemon would, and records each command's
// purpose.
type originRemoteShell struct {
	core.CommandExecutorDefaults
	mu       sync.Mutex
	purposes []string
	notices  []string
	// Reported as the operation's cancellation.
	cancelled        atomic.Bool
	failStopReadback atomic.Bool
	// A cancellation kills the first wait, as it kills its SSH process.
	cancelDuringFirstWait bool
	afterWait             func()
}

func (s *originRemoteShell) count(purpose string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, seen := range s.purposes {
		if seen == purpose {
			count++
		}
	}
	return count
}

func (s *originRemoteShell) purposeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.purposes)
}

func (s *originRemoteShell) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	s.mu.Lock()
	s.purposes = append(s.purposes, command.Purpose)
	s.mu.Unlock()
	if command.Purpose == "read suspend record "+core.WorkerSuspendRequest && s.failStopReadback.Load() {
		return core.CommandOutput{}, errors.New("source temporarily unreachable")
	}
	if s.cancelled.Load() && !command.IsShutdownOnly() {
		return core.CommandOutput{}, errors.New("a cancelled operation must run on the shutdown-only view")
	}
	waiting := command.Purpose == "wait for suspend worker exit"
	if waiting && s.cancelDuringFirstWait && !s.cancelled.Swap(true) {
		return core.CommandOutput{}, errors.New("ssh was killed by the cancellation")
	}
	local := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
	if input, ok := command.SensitiveStdin(); ok {
		local = local.WithSensitiveStdin(slices.Clone(input))
	}
	output, err := core.ProcessExecutor{}.Execute(&local)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if waiting && s.afterWait != nil {
		s.afterWait()
	}
	return output, nil
}

func (s *originRemoteShell) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return s.Execute(command)
}

func (s *originRemoteShell) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return s.Execute(command)
}

func (s *originRemoteShell) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return s.Execute(command)
}

func (s *originRemoteShell) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return s.ExecuteCleanup(command)
}

func (s *originRemoteShell) CancellationRequested() bool { return s.cancelled.Load() }

func (s *originRemoteShell) CancellationRequestedWithoutDeadline() bool {
	return s.CancellationRequested()
}

func (s *originRemoteShell) NotifyNotice(notice string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, notice)
}

func (s *originRemoteShell) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func originDeltaBackend() core.TargetsTargetLocator {
	workerID := originDeltaSession
	return core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "user@remote.example", SSHArgs: []string{}},
		Workspace: "/remote/clone",
		WorkerID:  &workerID,
	}
}

// A worker root with spaces in its path, holding a `hel` that reports the
// worker alive until it has been asked `dead_after` times.
func originDeltaWorkerRoot(t *testing.T, deadAfter uint32) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "worker root")
	requireNoError(t, os.MkdirAll(root, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(root, "dead_after"), []byte(strconv.FormatUint(uint64(deadAfter), 10)), 0o644))
	core.InstallFakeCommand(root, "hel", `#!/bin/sh
root=$(dirname "$0")
[ "$1 $2" = "worker identity-alive" ] || { echo "unrecognized subcommand '$1'" >&2; exit 2; }
[ ! -e "$root/unsupported" ] || { echo "error: unrecognized subcommand 'identity-alive'" >&2; exit 2; }
asked=$(( $(cat "$root/asked" 2>/dev/null || echo 0) + 1 ))
echo "$asked" > "$root/asked"
if [ "$asked" -ge "$(cat "$root/dead_after")" ]; then echo dead; else echo alive; fi
`)
	return root
}

func originDeltaAttempt(root string) *originDeltaSuspend {
	return &originDeltaSuspend{
		sessionID:            originDeltaSession,
		backend:              originDeltaBackend(),
		root:                 root,
		checkout:             "/remote/clone",
		childSessions:        nil,
		operation:            originDeltaOperation,
		requestRecordedField: true,
		acceptedField:        true,
	}
}

func originDeltaRecordRequest(t *testing.T, root string) {
	t.Helper()
	body, err := core.SerdeJSON(core.SuspendRequest{
		Operation:     originDeltaOperation,
		Worker:        core.WorkerIdentity{Pid: 4242, Start: 99},
		Checkout:      "/remote/clone",
		ChildSessions: []string{},
	})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerSuspendRequest), body, 0o644))
}

func originDeltaAsked(t *testing.T, root string) uint32 {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(root, "asked"))
	requireNoError(t, err)
	asked, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	requireNoError(t, err)
	return uint32(asked)
}

// originDeltaProbe is the handoff test's executor: it runs commands for real
// and reports what the test tells it, and it checks that resumable work is
// begun and ended in pairs.
type originDeltaProbe struct {
	core.CommandExecutorDefaults
	active          atomic.Bool
	shutdown        atomic.Bool
	cancelled       atomic.Bool
	begun           atomic.Int64
	ended           atomic.Int64
	rejectReadmit   bool
	failedAssertion atomic.Pointer[string]
}

func (p *originDeltaProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.Execute(command)
}

func (p *originDeltaProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithoutDeadline(command)
}

func (p *originDeltaProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithStdinWithoutDeadline(command, input)
}

func (p *originDeltaProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *originDeltaProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *originDeltaProbe) CancellationRequested() bool { return p.cancelled.Load() }

func (p *originDeltaProbe) CancellationRequestedWithoutDeadline() bool {
	return p.CancellationRequested()
}

func (p *originDeltaProbe) ShutdownInterrupted() bool { return p.shutdown.Load() }

func (p *originDeltaProbe) BeginResumableWork() error {
	if p.active.Swap(true) {
		message := "resumable work was begun twice"
		p.failedAssertion.Store(&message)
		panic(message)
	}
	p.begun.Add(1)
	return nil
}

func (p *originDeltaProbe) EndResumableWork(string) error {
	if !p.active.Swap(false) {
		message := "resumable work was ended without being begun"
		p.failedAssertion.Store(&message)
		panic(message)
	}
	p.ended.Add(1)
	if p.rejectReadmit {
		return errors.New("handoff closed admission")
	}
	return nil
}

func (p *originDeltaProbe) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func TestCutCheckedQuiescenceHandoffYieldsAdmissionAndPreservesPending(t *testing.T) {
	const child = "MJ_TEST_CUT_HANDOFF_CHILD"
	if !originDeltaChild(t, child, []string{"rpc", "confirm", "invalid", "readmission", "user_empty", "user_recorded"}, nil) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		session := store.CheckpointTestSession(core.LatchRelaySession)
		requireNoError(t, store.SaveSession(&session))
		root := os.Getenv("MJ_DATA_DIR")
		relayRoot := filepath.Join(root, "relay")
		requireNoError(t, os.MkdirAll(relayRoot, 0o755))
		hook := filepath.Join(root, "cut-hook")
		mode := os.Getenv(child)
		target := LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, false)
		target.Spec.Env["MJ_TEST_CUT_QUIESCE_HOOK"] = hook
		target.Spec.Env["MJ_TEST_CUT_QUIESCE_MODE"] = mode
		target.Spec.Env[core.LatchRelayMaxProtocol] = strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, target)
		handle := waitForLatchSession(ctx, t, channels)
		admission := store.SessionAdmission(handle.SessionID)
		lease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		var relay controllerRelayLease = controllerRelayLeaseManaged{handle: *handle.Clone(), lease: lease}
		snapshot, err := controllerRelayLeaseConnectionMut(&relay).Sync(ctx)
		requireNoError(t, err)
		cursor := core.RelayCursor{
			Ordinal: snapshot.Operational.Get().LatestOrdinal,
			Digest:  snapshot.Operational.Get().LatestDigest,
		}
		workerRoot := filepath.Join(root, "worker")
		requireNoError(t, os.MkdirAll(workerRoot, 0o755))
		attempt := &originDeltaSuspend{
			sessionID:            core.LatchRelaySession,
			backend:              core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot},
			root:                 workerRoot,
			checkout:             filepath.Join(root, "checkout"),
			childSessions:        nil,
			operation:            originDeltaOperation,
			requestRecordedField: false,
			acceptedField:        false,
		}
		probe := &originDeltaProbe{rejectReadmit: mode == "readmission"}

		signalDone := make(chan struct{})
		go func() {
			defer close(signalDone)
			marker := hook + ".requested"
			if mode == "confirm" {
				marker = hook + ".confirm"
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				if time.Now().After(deadline) {
					message := "the cut hook was never reached in mode " + mode
					probe.failedAssertion.Store(&message)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !probe.active.Load() {
				message := "upgrade admission must be yielded before the worker reaches " + mode
				probe.failedAssertion.Store(&message)
			}
			switch mode {
			case "rpc", "confirm":
				probe.shutdown.Store(true)
			case "user_empty", "user_recorded":
				if mode == "user_recorded" {
					if err := core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRequest, core.SuspendRequest{
						Operation:     originDeltaOperation,
						Worker:        core.WorkerIdentity{Pid: 999_999_999, Start: 1},
						Checkout:      filepath.Join(root, "checkout"),
						ChildSessions: []string{},
					}); err != nil {
						message := err.Error()
						probe.failedAssertion.Store(&message)
					}
				}
				probe.cancelled.Store(true)
			default:
				if err := os.WriteFile(hook+".release", []byte("release"), 0o644); err != nil {
					message := err.Error()
					probe.failedAssertion.Store(&message)
				}
			}
		}()
		result := attempt.requestCutCheckedStop(ctx, &admission, &relay, "barrier-command", cursor, probe)
		<-signalDone
		requireNoError(t, os.WriteFile(hook+".release", []byte("release"), 0o644))
		if message := probe.failedAssertion.Load(); message != nil {
			t.Fatal(*message)
		}
		if probe.begun.Load() != 1 || probe.ended.Load() != 1 || probe.active.Load() {
			t.Fatalf("begun = %d, ended = %d, active = %v", probe.begun.Load(), probe.ended.Load(), probe.active.Load())
		}
		if mode == "user_recorded" {
			requireNoError(t, result)
			if !attempt.requestRecordedField {
				t.Fatal("the stop request was not recorded")
			}
			requireNoError(t, attempt.waitForStop(ctx, probe))
			restart, present, err := core.WorkerSuspendRead[core.SuspendReceipt](workerRoot, core.WorkerSuspendRestart)
			requireNoError(t, err)
			if !present {
				t.Fatal("no restart record")
			}
			if restart.Operation != originDeltaOperation || restart.Error == nil {
				t.Fatalf("%+v", restart)
			}
			return
		}
		if result == nil {
			t.Fatal("the stop succeeded")
		}
		switch mode {
		case "invalid":
			if !CheckpointWasDeferred(result) {
				t.Fatalf("%v", result)
			}
			requireNoSuspendPending(t, result)
		case "user_empty":
			if !strings.Contains(strings.Join(core.ErrorChain(result), ": "), "operation was cancelled while waiting for quiescence") {
				t.Fatalf("%v", result)
			}
			requireNoSuspendPending(t, result)
			if attempt.requestRecordedField {
				t.Fatal("a stop was recorded")
			}
		default:
			requireSuspendPending(t, result)
			if attempt.requestRecordedField {
				t.Fatal("a stop was recorded")
			}
			if mode == "rpc" {
				if managed, ok := relay.(controllerRelayLeaseManaged); !ok || managed.lease == nil {
					t.Fatal("handoff must not try to confirm or release the barrier")
				}
			}
		}
	})
}

// originDeltaCancelProbe refuses every command but the cleanup view's once
// cancelled, and remembers what it was asked.
type originDeltaCancelProbe struct {
	core.CommandExecutorDefaults
	cancelled atomic.Bool
	mu        sync.Mutex
	after     []originDeltaAfterCancel
}

type childStopProbe struct {
	originDeltaCancelProbe
	children atomic.Int64
}

func (p *childStopProbe) StopBorrowedWorkersBeforeQuiesce(context.Context) error {
	p.children.Add(1)
	return nil
}

type suspendHandoffProbe struct {
	childStopProbe
	gate                 originDeltaProbe
	checkCleanup         bool
	cleanupSeen          atomic.Bool
	rejectCleanupReadmit bool
}

func (p *suspendHandoffProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if p.checkCleanup && command.Purpose == "clear worker suspend records" {
		p.cleanupSeen.Store(true)
		if !p.gate.active.Load() {
			message := "suspend cleanup did not yield upgrade admission"
			p.gate.failedAssertion.Store(&message)
		}
		p.gate.rejectReadmit = p.rejectCleanupReadmit
	}
	return p.childStopProbe.Execute(command)
}

func (p *suspendHandoffProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}
func (p *suspendHandoffProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return p.Execute(command)
}
func (p *suspendHandoffProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}
func (p *suspendHandoffProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *suspendHandoffProbe) BeginResumableWork() error { return p.gate.BeginResumableWork() }
func (p *suspendHandoffProbe) EndResumableWork(label string) error {
	return p.gate.EndResumableWork(label)
}
func (p *suspendHandoffProbe) ShutdownInterrupted() bool { return p.gate.ShutdownInterrupted() }

type originDeltaAfterCancel struct {
	purpose string
	cleanup bool
}

func (p *originDeltaCancelProbe) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if p.cancelled.Load() {
		p.mu.Lock()
		p.after = append(p.after, originDeltaAfterCancel{command.Purpose, command.IsShutdownOnly()})
		p.mu.Unlock()
		if !command.IsShutdownOnly() {
			return core.CommandOutput{}, fmt.Errorf("cancelled executor refused non-cleanup command: %s", command.Purpose)
		}
	}
	local := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
	if input, ok := command.SensitiveStdin(); ok {
		local = local.WithSensitiveStdin(slices.Clone(input))
	}
	return core.ProcessExecutor{}.Execute(&local)
}

func (p *originDeltaCancelProbe) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *originDeltaCancelProbe) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *originDeltaCancelProbe) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *originDeltaCancelProbe) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *originDeltaCancelProbe) CancellationRequested() bool { return p.cancelled.Load() }

func (p *originDeltaCancelProbe) CancellationRequestedWithoutDeadline() bool {
	return p.CancellationRequested()
}

func (p *originDeltaCancelProbe) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func TestQuotaCancelledUnrequestedStopRestoresTheLiveSession(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_QUOTA_UNREQUESTED_CANCEL_CHILD"
	if !originDeltaChild(t, child, []string{"1"}, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_TEST_CUT_QUIESCE_HOOK", filepath.Join(root, "data", "hook")).
			Env("MJ_TEST_CUT_QUIESCE_MODE", "user_empty").
			Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		data := os.Getenv("MJ_DATA_DIR")
		relayRoot := filepath.Join(data, "relay")
		requireNoError(t, os.MkdirAll(relayRoot, 0o755))
		seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "test")
		requireNoError(t, err)
		_, err = seed.RecordObservation(core.RelayObservationSessionOpened{
			NativeSessionID:               "native-session",
			Resumed:                       true,
			NativeContinuityLost:          false,
			ReplacedUnusedNativeSessionID: nil,
		})
		requireNoError(t, err)
		_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
		requireNoError(t, err)
		submit := func(id string, command core.RelayCommand) {
			t.Helper()
			answer := seed.Handle(core.RelayRequestEnvelope{
				RequestID:       "req-" + id,
				ProtocolVersion: core.RelayProtocolVersion,
				Request:         core.RelayRequestSubmit{CommandID: id, Command: command},
			})
			if ok, isOk := answer.Body.(core.RelayResponseBodyOk); !isOk {
				t.Fatalf("%+v", answer)
			} else if _, accepted := ok.Payload.(core.RelayResponsePayloadAccepted); !accepted {
				t.Fatalf("%+v", answer)
			}
		}
		submit("user-prompt", core.RelayCommandPrompt{Prompt: textPrompt("work")})
		_, err = seed.ClaimPendingCommands(true)
		requireNoError(t, err)
		_, err = seed.RecordCommandCompleted("user-prompt", core.RelayCommandOutcomePrompt{StopReason: "QuotaLimit"})
		requireNoError(t, err)
		if assessment := seed.OperationalState().Assessment; assessment != nil {
			updated := *assessment
			action := core.AssessmentActionRecoverQuota
			updated.Action = &action
			updated.Status = core.StatusDeferred
			_, err = seed.RecordObservation(core.RelayObservationTurnAssessmentUpdated{Assessment: updated})
			requireNoError(t, err)
		}
		state := seed.OperationalState()
		submit("quota-record", core.RelayCommandSetQuotaRecovery{
			Expected: core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest},
			Recovery: &core.QuotaRecovery{
				UserCommandID:      *state.Continuation.UserCommandID,
				CompletedCommandID: *state.Continuation.CompletedCommandID,
				ProfileID:          "profile",
				ResetAtMs:          nil,
				RetryAtMs:          nil,
				Notice:             "quota",
				Submitted:          false,
			},
		})
		seed.Shutdown()
		controller, channels, handle := CloseCutControllerWith(ctx, core.SessionStateRunning, false)
		root := filepath.Join(data, "remote-worker")
		requireNoError(t, os.MkdirAll(root, 0o755))
		core.InstallScriptOnlyFake(root, "hel", "case \"$1 $2\" in 'worker identity-alive'|'worker liveness') echo alive;; *) exit 1;; esac\n")
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, originDeltaOperation))
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendCapability, core.WorkerIdentity{Pid: 1234, Start: 1}))
		checkout := filepath.Join(data, "checkout")
		requireNoError(t, os.MkdirAll(checkout, 0o755))
		controller.State.Sessions.GetMut(core.LatchRelaySession).ProjectDirectory = &checkout
		localBackend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &localBackend)
		requireNoError(t, err)
		requireNoError(t, launch.Write(filepath.Join(root, "launch.json")))
		attempt := originDeltaAttempt(root)
		attempt.sessionID = core.LatchRelaySession
		latchSession := core.LatchRelaySession
		attempt.backend.WorkerID = &latchSession
		attempt.requestRecordedField = false
		previous := *controller.State.Sessions.GetShared(core.LatchRelaySession)
		admission := store.SessionAdmission(core.LatchRelaySession)
		lease, err := handle.LeaseConnection(ctx, &admission)
		requireNoError(t, err)
		var held controllerRelayLease = controllerRelayLeaseManaged{handle: *handle, lease: lease}
		cancelled := &originDeltaCancelProbe{}
		mode, present, err := attempt.liveWorkerMode(cancelled)
		requireNoError(t, err)
		if !present || mode != core.WorkerRunModeHarness {
			t.Fatalf("live worker mode = %v, %v", mode, present)
		}
		capable, err := attempt.workerCapable(cancelled)
		requireNoError(t, err)
		if !capable {
			t.Fatal("the worker is not capable")
		}
		reached := make(chan bool, 1)
		go func() {
			marker := filepath.Join(data, "hook.requested")
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(marker); err == nil {
					cancelled.cancelled.Store(true)
					reached <- true
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			reached <- false
		}()
		sealed := false
		_, _, stopErr := controller.prepareCheckpointStop(
			ctx,
			&admission,
			core.LatchRelaySession,
			cancelled,
			&channels.Control,
			attempt,
			&previous,
			&held,
			false,
			nil,
			false,
			SuspendSettlementSuspend,
			false,
			latchExclusivityQuota,
			&sealed,
			"", false)
		found := <-reached
		requireNoError(t, os.WriteFile(filepath.Join(data, "hook.release"), []byte("release"), 0o644))
		if !found {
			t.Fatalf("quiescence RPC was never reached: %v", stopErr)
		}
		if stopErr == nil {
			t.Fatal("the stop succeeded")
		}
		if !strings.Contains(strings.Join(core.ErrorChain(stopErr), ": "), "cancelled while waiting for quiescence") {
			t.Fatalf("%v", stopErr)
		}
		if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateRunning {
			t.Fatalf("state = %v", got)
		}
		if _, err := os.Stat(filepath.Join(root, core.WorkerSuspendAccepted)); err == nil {
			t.Fatal("the accepted record survived")
		}
		cancelled.mu.Lock()
		commands := slices.Clone(cancelled.after)
		cancelled.mu.Unlock()
		if !slices.Contains(commands, originDeltaAfterCancel{"probe Mjolnir worker daemon liveness", true}) {
			t.Fatalf("%v", commands)
		}
		if !slices.Contains(commands, originDeltaAfterCancel{"clear worker suspend records", true}) {
			t.Fatalf("%v", commands)
		}
		for _, command := range commands {
			if !command.cleanup {
				t.Fatalf("%v", commands)
			}
		}
	})
}

func TestCutCheckedStopReadbackRequiresMatchingRequest(t *testing.T) {
	root := originDeltaWorkerRoot(t, 1)
	executor := &originRemoteShell{}
	pending := originDeltaAttempt(root)
	pending.requestRecordedField = false
	requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{
		Operation: originDeltaOperation,
		Error:     nil,
	}))
	closed := pending.confirmCutCheckedStop(errors.New("refused"), true, executor)
	if closed == nil {
		t.Fatal("a closed barrier with no request succeeded")
	}
	requireNoSuspendPending(t, closed)
	open := pending.confirmCutCheckedStop(errors.New("refused"), false, executor)
	requireSuspendPending(t, open)
	if pending.requestRecordedField {
		t.Fatal("a request was recorded")
	}
	originDeltaRecordRequest(t, root)
	path := filepath.Join(root, core.WorkerSuspendRequest)
	body, err := os.ReadFile(path)
	requireNoError(t, err)
	var request core.SuspendRequest
	requireNoError(t, json.Unmarshal(body, &request))
	request.Checkout = "/other"
	body, err = core.SerdeJSON(request)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(path, body, 0o644))
	mismatch := pending.confirmCutCheckedStop(errors.New("refused"), true, executor)
	requireSuspendPending(t, mismatch)
	originDeltaRecordRequest(t, root)
	executor.failStopReadback.Store(true)
	unreadable := pending.confirmCutCheckedStop(errors.New("refused"), true, executor)
	requireSuspendPending(t, unreadable)
	executor.failStopReadback.Store(false)
	requireNoError(t, pending.confirmCutCheckedStop(errors.New("lost reply"), false, executor))
	if !pending.requestRecordedField {
		t.Fatal("the request was not recorded")
	}
}

func TestReceiptWithoutRequestNeverBypassesWorkerExitWait(t *testing.T) {
	root := originDeltaWorkerRoot(t, 2)
	executor := &originRemoteShell{}
	attempt := originDeltaAttempt(root)
	requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{
		Operation: originDeltaOperation,
		Error:     nil,
	}))
	err := attempt.waitForStop(context.Background(), executor)
	if err == nil {
		t.Fatal("the wait succeeded without a request")
	}
	requireSuspendPending(t, err)
	if !strings.Contains(strings.Join(core.ErrorChain(err), ": "), "worker did not record the suspend request") {
		t.Fatalf("%v", err)
	}
	if got := executor.count("wait for suspend worker exit"); got != 0 {
		t.Fatalf("waits = %d", got)
	}
	originDeltaRecordRequest(t, root)
	requireNoError(t, attempt.waitForStop(context.Background(), executor))
	if originDeltaAsked(t, root) < 2 {
		t.Fatalf("asked = %d", originDeltaAsked(t, root))
	}
	if executor.count("wait for suspend worker exit") < 1 {
		t.Fatal("the wait never ran")
	}
}

func TestABatchOfWireReadsTellsPresentMissingAndFailingFilesApartInOneCommand(t *testing.T) {
	root := originDeltaWorkerRoot(t, 1)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerSuspendAccepted), []byte("\"op\"\n"), 0o644))
	// A file that exists but cannot be read is an error, not a missing file.
	requireNoError(t, os.Mkdir(filepath.Join(root, core.WorkerSuspendProgress), 0o755))
	shell := &originRemoteShell{}
	backend := originDeltaBackend()

	read := func(names ...string) ([]*[]byte, error) {
		return readWireBatch(&backend, originDeltaSession, root, names, "read test records", shell)
	}
	answers, err := read(core.WorkerSuspendRequest, core.WorkerSuspendAccepted)
	requireNoError(t, err)
	if len(answers) != 2 || answers[0] != nil || answers[1] == nil || string(*answers[1]) != "\"op\"" {
		t.Fatalf("%v", answers)
	}
	if got := shell.count("read test records"); got != 1 {
		t.Fatalf("commands = %d", got)
	}

	_, err = read(core.WorkerSuspendAccepted, core.WorkerSuspendProgress)
	if err == nil {
		t.Fatal("an unreadable file was read")
	}
	if text := strings.Join(core.ErrorChain(err), ": "); !strings.Contains(text, "read suspend record suspend-progress.json failed (status 1)") {
		t.Fatalf("%s", text)
	}
	if got := shell.count("read test records"); got != 2 {
		t.Fatalf("commands = %d", got)
	}
}

func TestTheAcceptanceAndOriginChecksShareOneCommandAndStopAtAnAcceptedSuspend(t *testing.T) {
	root := originDeltaWorkerRoot(t, 1)
	var repositories []string
	for _, name := range []string{"with origin", "without origin"} {
		path := filepath.Join(root, name)
		requireNoError(t, os.MkdirAll(path, 0o755))
		store.TestGit(path, []string{"init", "--quiet"})
		repositories = append(repositories, path)
	}
	store.TestGit(repositories[0], []string{"remote", "add", "origin", "https://example.com/app.git"})
	shell := &originRemoteShell{}
	backend := originDeltaBackend()

	origins, notAccepted, err := readAcceptedAndOrigins(&backend, originDeltaSession, root, repositories, shell)
	requireNoError(t, err)
	if !notAccepted || !reflect.DeepEqual(origins, []bool{true, false}) {
		t.Fatalf("%v, %v", origins, notAccepted)
	}
	if got := shell.purposeCount(); got != 1 {
		t.Fatalf("commands = %d", got)
	}

	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerSuspendAccepted), []byte("\"op\""), 0o644))
	_, notAccepted, err = readAcceptedAndOrigins(&backend, originDeltaSession, root, repositories, shell)
	requireNoError(t, err)
	if notAccepted {
		t.Fatal("an accepted suspend applies without origins")
	}
	if got := shell.purposeCount(); got != 2 {
		t.Fatalf("commands = %d", got)
	}
}

func TestOneBoundedRemoteWaitCoversManyLivenessChecksUntilTheWorkerExits(t *testing.T) {
	root := originDeltaWorkerRoot(t, 4)
	originDeltaRecordRequest(t, root)
	shell := &originRemoteShell{}
	requireNoError(t, originDeltaAttempt(root).waitForStop(context.Background(), shell))
	// Four checks of the worker, one command on the connection.
	if got := originDeltaAsked(t, root); got != 4 {
		t.Fatalf("asked = %d", got)
	}
	if got := shell.count("wait for suspend worker exit"); got != 1 {
		t.Fatalf("waits = %d", got)
	}
	if got := shell.purposeCount(); got != 2 {
		t.Fatalf("commands = %d, want the request read and the wait", got)
	}
}

func TestAWorkerStillAliveAfterTheBoundedWaitReportsProgressAndIsAwaitedAgain(t *testing.T) {
	root := originDeltaWorkerRoot(t, 1_000)
	originDeltaRecordRequest(t, root)
	progress, err := core.SerdeJSON(core.SuspendProgress{
		Operation:     originDeltaOperation,
		RemainingPids: []uint32{9002, 9003},
	})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerSuspendProgress), progress, 0o644))
	shell := &originRemoteShell{
		// The worker exits while the controller is between waits.
		afterWait: func() {
			if err := os.WriteFile(filepath.Join(root, "dead_after"), []byte("1"), 0o644); err != nil {
				panic(err)
			}
		},
	}
	requireNoError(t, originDeltaAttempt(root).waitForStop(context.Background(), shell))
	if got := shell.count("wait for suspend worker exit"); got != 2 {
		t.Fatalf("waits = %d", got)
	}
	if got := originDeltaAsked(t, root); got <= 20 {
		t.Fatalf("the first wait polled until its bound: asked = %d", got)
	}
	shell.mu.Lock()
	notices := slices.Clone(shell.notices)
	shell.mu.Unlock()
	if !reflect.DeepEqual(notices, []string{"Waiting for the session's processes to stop (PIDs 9002, 9003)"}) {
		t.Fatalf("%q", notices)
	}
}

func TestACancellationThatKillsTheRemoteWaitIsRecordedAndTheWaitContinuesUncancelled(t *testing.T) {
	root := originDeltaWorkerRoot(t, 2)
	originDeltaRecordRequest(t, root)
	cancellable := &originRemoteShell{cancelDuringFirstWait: true}
	requireNoError(t, originDeltaAttempt(root).waitForStop(context.Background(), cancellable))
	// The killed wait, then the wait that continues on the shutdown-only
	// view (the shell refuses any other command once cancelled).
	if got := cancellable.count("wait for suspend worker exit"); got != 2 {
		t.Fatalf("waits = %d", got)
	}
	body, err := os.ReadFile(filepath.Join(root, core.WorkerSuspendRestart))
	requireNoError(t, err)
	var restart core.SuspendReceipt
	requireNoError(t, json.Unmarshal(body, &restart))
	if restart.Operation != originDeltaOperation || restart.Error == nil || *restart.Error != "suspend was cancelled" {
		t.Fatalf("%+v", restart)
	}
}

func TestAWorkerWithoutIdentityAliveFailsTheWaitWithItsOwnRefusal(t *testing.T) {
	root := originDeltaWorkerRoot(t, 1)
	originDeltaRecordRequest(t, root)
	requireNoError(t, os.WriteFile(filepath.Join(root, "unsupported"), nil, 0o644))
	shell := &originRemoteShell{}
	err := originDeltaAttempt(root).waitForStop(context.Background(), shell)
	if err == nil {
		t.Fatal("the wait succeeded")
	}
	text := strings.Join(core.ErrorChain(err), ": ")
	if !strings.Contains(text, "check suspend worker liveness failed (status 2)") ||
		!strings.Contains(text, "unrecognized subcommand 'identity-alive'") {
		t.Fatalf("%s", text)
	}
	if got := shell.count("wait for suspend worker exit"); got != 1 {
		t.Fatalf("waits = %d", got)
	}
}

// The reserved cut must be checked after Closing; legacy and interrupt stops keep their old route.
func TestReservedSuspendStopRoutesAndRollback(t *testing.T) {
	testReservedSuspendStop(t, []string{"invalid", "legacy", "interrupt", "recovery_busy", "recovery_no_lease_busy", "prechild_busy", "accepted"})
}

func TestCutRefusalCleanupYieldsAdmission(t *testing.T) {
	testReservedSuspendStop(t, []string{"invalid", "readmission"})
}

func TestAlreadyQuiescentSuspendWithoutLiveActor(t *testing.T) {
	testReservedSuspendStop(t, []string{"parked"})
}

func TestDeadWorkerSuspendRecoveryWithoutActor(t *testing.T) {
	testReservedSuspendStop(t, []string{"dead_recovery"})
}

func TestRecoveredSuspendPreservesActiveReview(t *testing.T) {
	testReservedSuspendStop(t, []string{"review", "review_nochild"})
}

func TestRecoveredSuspendLeaseYieldsUpgradeAdmission(t *testing.T) {
	testReservedSuspendStop(t, []string{"lease_stall"})
}

func testReservedSuspendStop(t *testing.T, modes []string) {
	t.Helper()
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_RESERVED_CUT_CHILD"
	if !originDeltaChild(t, child, modes, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_TEST_CUT_QUIESCE_HOOK", filepath.Join(root, "data", "hook")).
			Env("MJ_TEST_CUT_QUIESCE_MODE_FROM", child).
			Env("MJ_TEST_CUT_QUIESCE_WORKER_ROOT", filepath.Join(root, "data", "remote-worker")).
			Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10))
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		if os.Getenv(child) == "legacy" {
			t.Setenv(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayCutCheckedQuiesceProtocol-1), 10))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		data := os.Getenv("MJ_DATA_DIR")
		root := filepath.Join(data, "remote-worker")
		requireNoError(t, os.MkdirAll(root, 0755))
		script := fmt.Sprintf("case \"$1 $2\" in 'worker identity-alive') if [ -f %q ]; then echo dead; else echo alive; fi;; 'worker liveness') echo alive;; 'worker quiesce') touch %q; exit 1;; *) exit 1;; esac\n", filepath.Join(data, "hook.requested"), filepath.Join(data, "ordinary-stop"))
		if os.Getenv(child) == "dead_recovery" {
			script = fmt.Sprintf("case \"$1 $2\" in 'worker liveness') touch %q; echo dead;; *) exit 1;; esac\n", filepath.Join(data, "liveness-checked"))
		}
		core.InstallScriptOnlyFake(root, "hel", script)
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, originDeltaOperation))
		requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendCapability, core.WorkerIdentity{Pid: 1234, Start: 1}))
		controller, channels, handle := CloseCutControllerWith(ctx, core.SessionStateRunning, false)
		checkout := filepath.Join(data, "checkout")
		requireNoError(t, os.MkdirAll(checkout, 0755))
		controller.State.Sessions.GetMut(core.LatchRelaySession).ProjectDirectory = &checkout
		backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
		requireNoError(t, err)
		requireNoError(t, launch.Write(filepath.Join(root, "launch.json")))
		attempt := originDeltaAttempt(root)
		attempt.sessionID = core.LatchRelaySession
		id := core.LatchRelaySession
		attempt.backend.WorkerID = &id
		attempt.requestRecordedField = false
		if os.Getenv(child) == "parked" {
			attempt.operation = "parked-origin-delta-suspend-test"
		}
		previous := *controller.State.Sessions.GetShared(id)
		if os.Getenv(child) == "recovery_busy" || os.Getenv(child) == "recovery_no_lease_busy" || os.Getenv(child) == "dead_recovery" || os.Getenv(child) == "review" || os.Getenv(child) == "review_nochild" || os.Getenv(child) == "lease_stall" {
			previous.State = core.SessionStateClosing
		}
		admission := store.SessionAdmission(id)
		var barrier string
		var held controllerRelayLease
		var ready core.ManagedSessionSnapshot
		if os.Getenv(child) == "interrupt" || os.Getenv(child) == "recovery_busy" {
			lease, err := handle.LeaseConnection(ctx, &admission)
			requireNoError(t, err)
			held = controllerRelayLeaseManaged{handle: *handle, lease: lease}
		} else if os.Getenv(child) != "recovery_no_lease_busy" && os.Getenv(child) != "parked" && os.Getenv(child) != "dead_recovery" && os.Getenv(child) != "review" && os.Getenv(child) != "review_nochild" && os.Getenv(child) != "lease_stall" {
			reservation, err := ReserveSuspendIdle(ctx, &admission, &channels.Control, id, false)
			requireNoError(t, err)
			if os.Getenv(child) == "legacy" {
				if reservation.CutChecked() {
					t.Fatal("legacy relay claimed cut-checked support")
				}
				requireNoError(t, reservation.ConfirmIdle(ctx))
			}
			barrier = reservationCommandID(&reservation)
			held = takeReservationLease(&reservation)
			// Only the refusal case reads the cut up front, to compare it
			// with the request; the others leave the barrier's readiness to
			// the stop, which must wait for it.
			if os.Getenv(child) == "invalid" {
				ready, err = waitForCheckpointBarrier(ctx, controllerRelayLeaseConnectionMut(&held), id, barrier, checkpointBarrierTimeout, barrierBusyPolicyOf(latchExclusivityInterrupt), previous.HarnessKind)
				requireNoError(t, err)
			}
		}
		if os.Getenv(child) == "recovery_busy" || os.Getenv(child) == "recovery_no_lease_busy" || os.Getenv(child) == "prechild_busy" {
			requireNoError(t, os.WriteFile(filepath.Join(data, "hook.busy"), []byte("busy"), 0644))
		}
		if os.Getenv(child) != "lease_stall" {
			requireNoError(t, os.WriteFile(filepath.Join(data, "hook.release"), []byte("release"), 0644))
		}
		executor := &suspendHandoffProbe{}
		if t.Name() == "TestCutRefusalCleanupYieldsAdmission" {
			executor.checkCleanup = true
			executor.rejectCleanupReadmit = os.Getenv(child) == "readmission"
		}
		sealed := false
		manager := &channels.Control
		if os.Getenv(child) == "parked" || os.Getenv(child) == "dead_recovery" {
			// This manager has no actor for the parked session.
			empty := spawnLatchSessionManager(ctx, t)
			manager = &empty.Control
		}
		var reviewer chan error
		var reviewRoot string
		if mode := os.Getenv(child); mode == "review" || mode == "review_nochild" || mode == "lease_stall" {
			reviewRoot = filepath.Join(data, "relay")
			requireNoError(t, os.MkdirAll(reviewRoot, 0o755))
			target := LatchRelayTarget(reviewRoot, nil, ReleaseSupportSupported, false)
			if mode == "review" || mode == "review_nochild" {
				target.Spec.Args[1] = `if [ -e "$MJ_TEST_LATCH_RELAY_ROOT/block" ]; then touch "$MJ_TEST_LATCH_RELAY_ROOT/reviewer-started"; while [ ! -e "$MJ_TEST_LATCH_RELAY_ROOT/release" ]; do sleep 0.01; done; fi; ` + target.Spec.Args[1]
			} else {
				target.Spec.Env["MJ_TEST_CUT_QUIESCE_HOOK"] = filepath.Join(data, "hook")
				target.Spec.Env["MJ_TEST_CUT_QUIESCE_MODE"] = "lease_stall"
			}
			other := spawnLatchSessionManager(ctx, t)
			sendLatchTargets(t, other, target)
			otherHandle := waitForLatchSession(ctx, t, other)
			requireNoError(t, otherHandle.SyncNow(ctx))
			manager = &other.Control
			if mode == "review" || mode == "review_nochild" {
				requireNoError(t, os.WriteFile(filepath.Join(reviewRoot, "block"), nil, 0o644))
				reviewer = make(chan error, 1)
				go func() { _, err := otherHandle.Reviewer(ctx, client.ReviewerActionCaptureDelta{}); reviewer <- err }()
				deadline := time.Now().Add(10 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(reviewRoot, "reviewer-started")); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("review did not start")
					}
					time.Sleep(10 * time.Millisecond)
				}
			} else {
				executor.gate.rejectReadmit = true
				go func() {
					deadline := time.Now().Add(10 * time.Second)
					for {
						if _, err := os.Stat(filepath.Join(data, "hook.lease")); err == nil {
							if !executor.gate.active.Load() {
								message := "lease waited without yielding admission"
								executor.gate.failedAssertion.Store(&message)
							}
							executor.gate.shutdown.Store(true)
							return
						}
						if time.Now().After(deadline) {
							message := "lease did not reach reservation"
							executor.gate.failedAssertion.Store(&message)
							executor.gate.shutdown.Store(true)
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
		}
		_, stopErr := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
			_, _, err := controller.prepareCheckpointStop(ctx, &admission, id, executor, manager, attempt, &previous, &held, (os.Getenv(child) == "prechild_busy" || os.Getenv(child) == "recovery_busy" || os.Getenv(child) == "recovery_no_lease_busy" || os.Getenv(child) == "parked" || os.Getenv(child) == "dead_recovery" || os.Getenv(child) == "review" || os.Getenv(child) == "lease_stall"), nil, true, SuspendSettlementSuspend, false, latchExclusivityInterrupt, &sealed, barrier, os.Getenv(child) != "interrupt")
			return struct{}{}, err
		})
		if t.Name() == "TestCutRefusalCleanupYieldsAdmission" {
			if !executor.cleanupSeen.Load() {
				t.Fatalf("cut refusal did not clear worker records: %v", stopErr)
			}
			if message := executor.gate.failedAssertion.Load(); message != nil {
				t.Fatal(*message)
			}
			if executor.gate.active.Load() {
				t.Fatal("cleanup left admission yielded")
			}
			state := controller.State.Sessions.Index(id).State
			if os.Getenv(child) == "readmission" {
				requireSuspendPending(t, stopErr)
				if state != core.SessionStateClosing {
					t.Fatalf("state = %v, want Closing", state)
				}
			} else {
				if stopErr == nil || !CheckpointWasDeferred(stopErr) || state != core.SessionStateRunning {
					t.Fatalf("refusal = %v, state = %v", stopErr, state)
				}
			}
			return
		}
		if os.Getenv(child) == "lease_stall" {
			requireNoError(t, os.WriteFile(filepath.Join(data, "hook.release"), nil, 0o644))
			requireSuspendPending(t, stopErr)
			if message := executor.gate.failedAssertion.Load(); message != nil {
				t.Fatal(*message)
			}
			if executor.gate.begun.Load() != 1 || executor.gate.ended.Load() != 1 || executor.children.Load() != 0 || controller.State.Sessions.Index(id).State != core.SessionStateClosing {
				t.Fatalf("handoff: begun=%d ended=%d children=%d state=%v", executor.gate.begun.Load(), executor.gate.ended.Load(), executor.children.Load(), controller.State.Sessions.Index(id).State)
			}
			return
		}
		if os.Getenv(child) == "review" || os.Getenv(child) == "review_nochild" {
			if stopErr == nil || !strings.Contains(stopErr.Error(), "review in progress") || !CheckpointWasDeferred(stopErr) {
				t.Fatalf("expected review refusal: %v", stopErr)
			}
			if executor.children.Load() != 0 || controller.State.Sessions.Index(id).State != core.SessionStateRunning {
				t.Fatalf("review refusal stopped children or failed to restore: %v", stopErr)
			}
			select {
			case err := <-reviewer:
				t.Fatalf("review ended before release: %v", err)
			default:
			}
			requireNoError(t, os.WriteFile(filepath.Join(reviewRoot, "release"), nil, 0o644))
			select {
			case err := <-reviewer:
				if err != nil && strings.Contains(err.Error(), "cancelled for session lifecycle") {
					t.Fatalf("review cancelled: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("review did not finish")
			}
			return
		}
		if os.Getenv(child) == "dead_recovery" {
			if _, err := os.Stat(filepath.Join(data, "liveness-checked")); err != nil {
				t.Fatalf("dead worker liveness was not checked: %v; stop error: %v", err, stopErr)
			}
			if executor.children.Load() != 1 {
				t.Fatalf("dead worker recovery did not reach child stop: %v", stopErr)
			}
			return
		}
		if os.Getenv(child) == "parked" {
			if executor.children.Load() != 1 {
				t.Fatalf("parked suspend did not reach child stop: %v", stopErr)
			}
			return
		}
		if mode := os.Getenv(child); mode == "recovery_busy" || mode == "recovery_no_lease_busy" || mode == "prechild_busy" {
			if stopErr == nil || !CheckpointWasDeferred(stopErr) || !core.IsInterruptSuspendRefusal(stopErr.Error()) {
				t.Fatalf("expected deferred refusal: %v", stopErr)
			}
			if executor.children.Load() != 0 {
				t.Fatal("borrowed children were stopped")
			}
			session := controller.State.Sessions.Index(id)
			if session.State != core.SessionStateRunning || session.LastError != nil {
				t.Fatalf("state = %v, last error = %v", session.State, session.LastError)
			}
			if _, err := os.Stat(filepath.Join(data, "hook.requested")); !os.IsNotExist(err) {
				t.Fatal("quiescence requested despite busy reservation")
			}
			if _, err := os.Stat(filepath.Join(data, "ordinary-stop")); !os.IsNotExist(err) {
				t.Fatal("ordinary stop was called")
			}
			return
		}
		if mode := os.Getenv(child); mode == "legacy" || mode == "interrupt" {
			if _, err := os.Stat(filepath.Join(data, "ordinary-stop")); err != nil {
				t.Fatalf("ordinary stop not called: %v; stop error: %v", err, stopErr)
			}
			if _, err := os.Stat(filepath.Join(data, "hook.requested")); !os.IsNotExist(err) {
				t.Fatal("unexpected cut-checked stop")
			}
			return
		}
		if os.Getenv(child) == "accepted" {
			// This remote stand-in root is not the checkpoint worker's canonical
			// target root, so the following restart is expected to fail there.
			if stopErr != nil && stopErr.Error() != "stop wedged Mjolnir worker before retrying checkpoint: worker owner does not cover the selected root" {
				t.Fatalf("accepted stop failed before checkpoint worker restart: %v", stopErr)
			}
			if !attempt.requestRecorded() {
				t.Fatalf("cut-checked stop was not accepted: %v", stopErr)
			}
			recorded, present, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
			requireNoError(t, err)
			if !present || recorded.Operation != originDeltaOperation {
				t.Fatalf("worker stop record = %+v (present %v)", recorded, present)
			}
			if _, err := os.Stat(filepath.Join(data, "ordinary-stop")); !os.IsNotExist(err) {
				t.Fatal("ordinary stop was called")
			}
			return
		}
		if stopErr == nil || !CheckpointWasDeferred(stopErr) || !core.IsInterruptSuspendRefusal(stopErr.Error()) {
			t.Fatalf("expected deferred interrupt refusal, got %v", stopErr)
		}
		var refusal core.Refusal
		if !errors.As(stopErr, &refusal) || refusal.Kind() != core.RefusalKindPrecondition {
			t.Fatalf("expected precondition refusal, got %v", stopErr)
		}
		requestData, err := os.ReadFile(filepath.Join(data, "hook.requested"))
		requireNoError(t, err)
		var request core.RelayRequestRequestQuiesce
		requireNoError(t, json.Unmarshal(requestData, &request))
		if request.BarrierCommandID != barrier || ready.Operational.Get().CheckpointReady == nil || request.Expected != *ready.Operational.Get().CheckpointReady {
			t.Fatalf("quiesce request = %+v, barrier = %s, cut = %+v", request, barrier, ready.Operational.Get().CheckpointReady)
		}
		session := controller.State.Sessions.Index(id)
		if session.State != core.SessionStateRunning || session.LastError != nil {
			t.Fatalf("state = %v, error = %v", session.State, session.LastError)
		}
		next, err := handle.LeaseConnectionForIdleSuspend(ctx, &admission, "second-reservation")
		requireNoError(t, err)
		next.Close()
	})
}
