// Port of the wake tests of mj-controller/src/controller/subagent_park.rs:
// unpark, the parked Move boot and its recovery, and readiness observation.
//
// Every test runs in a child with a store of its own, once on each placement
// this host runs (`subagentParkInChild`), and skips, naming the stub, while a
// function it reaches in another unit is not ported yet.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// publishedLaunchPurpose is what the target records when the controller
// publishes the launch settings a worker will read. The command has no purpose
// of its own.
const publishedLaunchPurpose = "publish worker launch settings"

type failedBootMarker int

const (
	failedBootMarkerAbsent failedBootMarker = iota
	failedBootMarkerStarted
	failedBootMarkerPresent
	failedBootMarkerUnreadable
	failedBootMarkerFence
	failedBootMarkerInUse
)

type failedBootJournal struct {
	path   string
	marker failedBootMarker
	// nextBootStarts lets the next launch succeed: the journal belongs to a
	// boot that failed before this executor was made.
	nextBootStarts bool
}

// withoutHostKeychain gives a fake Claude profile an API key, so that on macOS
// it never consults the host's Claude Keychain.
func withoutHostKeychain(profile core.HarnessProfile) core.HarnessProfile {
	resolved := maps.Clone(profile.Environment.Resolved(core.ThisMachineOS()))
	if resolved == nil {
		resolved = map[string]string{}
	}
	resolved["ANTHROPIC_API_KEY"] = "test-only-key"
	profile.Environment = core.EnvironmentFromMap(resolved)
	return profile
}

// Target command boundaries are controlled; the store and relay journal
// are real. A detached launch must already have its active record and intent.
//
// Rust's `assert!` inside the executor is `t.Errorf` here: the executor runs on
// goroutines of the code under test, where a test must not call `t.Fatal`.
type wakeTarget struct {
	core.CommandExecutorDefaults
	t *testing.T
	// container carries out the commands of the parkInContainer placement.
	// It is nil on the local bare placement, where the commands that install
	// and read the launch configuration run on this machine.
	container         *parkContainer
	cancelled         atomic.Bool
	deadBeforeStart   atomic.Bool
	refuseEventExport atomic.Bool

	checkMoveAdmission bool
	moveStops          atomic.Int32
	moveExports        atomic.Int32
	refuseSettlement   atomic.Bool

	failNoticeRemoval bool
	noticePath        string
	relayRoot         string // stand-in relay journal, separate from the staged worker root
	failedBootJournal *failedBootJournal
	purposes          async.Mutex[[]string]
	admission         async.Mutex[*core.UpgradeWork]
	gate              *core.Gate
	observing         *async.Notify
	launch            async.Mutex[worker.LaunchRecord]
	settings          async.Mutex[[]byte]
	// launchAtReceiptCheck is the launch record as it was when the journal was
	// first read for a Move's receipts, and nil if that never happened.
	launchAtReceiptCheck async.Mutex[*worker.LaunchRecord]
}

func newWakeTarget(t *testing.T) *wakeTarget {
	return &wakeTarget{t: t, relayRoot: t.TempDir(), container: newParkContainer(t), gate: core.NewGate(), observing: async.NewNotify()}
}

func (w *wakeTarget) recordPurpose(purpose string) {
	w.purposes.With(func(purposes *[]string) { *purposes = append(*purposes, purpose) })
}

func (w *wakeTarget) recordedPurposes() []string {
	var copied []string
	w.purposes.With(func(purposes *[]string) { copied = slices.Clone(*purposes) })
	return copied
}

// Rust: `CommandExecutor::pause_deadline`.
func (w *wakeTarget) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (w *wakeTarget) CancellationRequestedWithoutDeadline() bool {
	return w.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (w *wakeTarget) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return w.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (w *wakeTarget) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return w.ExecuteWithStdin(command, input)
}

// ExecuteWithStdin models publication of a fenced launch, including its settings.
func (w *wakeTarget) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !slices.Contains(command.Args, "publish-launch") {
		return core.CommandOutput{}, errors.New("unexpected streamed command")
	}
	w.recordPurpose(publishedLaunchPurpose)
	data, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	arg := func(name string) string {
		i := slices.Index(command.Args, name)
		if i < 0 || i+1 >= len(command.Args) {
			return ""
		}
		return command.Args[i+1]
	}
	digest := sha256.Sum256(data)
	var settings core.WorkerLaunchConfig
	if err := json.Unmarshal(data, &settings); err != nil {
		return core.CommandOutput{}, err
	}
	if hex.EncodeToString(digest[:]) != arg("--settings-digest") {
		return core.CommandOutput{}, errors.New("settings digest mismatch")
	}
	var result worker.LaunchResult
	w.launch.With(func(r *worker.LaunchRecord) {
		if strconv.FormatUint(r.Revision, 10) != arg("--expected-revision") || string(r.State) != arg("--expected-state") {
			result = worker.LaunchUnexpectedRevision
			return
		}
		*r = worker.LaunchRecord{Revision: r.Revision + 1, State: worker.LaunchPending, OperationID: arg("--operation-id"), BuildID: arg("--build-id"), BootInputs: "/fixture/boot.json"}
		result = worker.LaunchPublished
	})
	if result == worker.LaunchPublished {
		w.settings.With(func(current *[]byte) { *current = data })
		root := arg("--root")
		if w.container != nil {
			root = w.container.path(root)
		}
		var record []byte
		w.launch.With(func(r *worker.LaunchRecord) { record, _ = json.Marshal(r) })
		if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), record, 0600); err != nil {
			return core.CommandOutput{}, err
		}
		if err := os.WriteFile(filepath.Join(root, core.FencedWorkerSettingsFile), data, 0600); err != nil {
			return core.CommandOutput{}, err
		}
	}
	return core.CommandOutput{Stdout: []byte(result)}, nil
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (w *wakeTarget) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return w.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (w *wakeTarget) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return w.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (w *wakeTarget) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe retained environment directory" {
		return core.CommandOutput{Stdout: []byte("present")}, nil
	}

	w.recordPurpose(command.Purpose)
	if command.Purpose == "stop Mjolnir worker daemon" {
		if w.checkMoveAdmission {
			w.moveStops.Add(1)
			if labels := core.UpgradeActiveLabels(); !slices.Contains(labels, "stop unclaimed parked Move worker") {
				w.t.Errorf("stop without global guard: %v", labels)
			}
		}
		// A stopped worker holds its journal no longer, and neither may the
		// process that stands in for it: closing the journal removes its WAL
		// under whoever reads it next.
		if err := worker.StopStandInRelay(w.relayRoot); err != nil {
			return core.CommandOutput{}, err
		}
		w.deadBeforeStart.Store(true)
		return core.CommandOutput{}, nil
	}
	if command.Purpose == "remove a parked sub-agent's daemon-return notice" && w.failNoticeRemoval {
		return core.CommandOutput{}, errors.New("notice removal failed")
	}
	if w.container != nil {
		if output, answered := w.container.engineAnswer(command); answered {
			return output, nil
		}
	}
	if command.Purpose == "remove a parked sub-agent's daemon-return notice" && w.noticePath != "" {
		if err := os.Remove(w.noticePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return core.CommandOutput{}, err
		}
	}
	if slices.Contains(command.Args, "finish-cutover") {
		return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
	}
	if command.Purpose == "inspect worker launch state" {
		fenced := false
		w.launch.With(func(record *worker.LaunchRecord) { fenced = record.State != "" })
		if !fenced {
			return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, nil
		}
		return core.CommandOutput{}, nil
	}
	if slices.Contains(command.Args, "build-id") {
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	}
	if slices.Contains(command.Args, "read-launch") {
		var data []byte
		w.launch.With(func(r *worker.LaunchRecord) { data, _ = json.Marshal(r) })
		return core.CommandOutput{Stdout: data}, nil
	}
	if slices.Contains(command.Args, "revoke-launch") {
		var result worker.LaunchResult
		w.launch.With(func(record *worker.LaunchRecord) {
			arg := func(name string) string {
				i := slices.Index(command.Args, name)
				if i < 0 || i+1 >= len(command.Args) {
					return ""
				}
				return command.Args[i+1]
			}
			if strconv.FormatUint(record.Revision, 10) != arg("--expected-revision") || string(record.State) != arg("--expected-state") || record.OperationID != arg("--operation-id") {
				result = worker.LaunchUnexpectedRevision
				return
			}
			switch record.State {
			case worker.LaunchPending:
				record.State = worker.LaunchRevoked
				result = worker.LaunchDidRevoke
			case worker.LaunchAccepted:
				result = worker.LaunchAlreadyAccepted
			default:
				result = worker.LaunchAlreadyRevoked
			}
			record.Revision++
		})
		return core.CommandOutput{Stdout: []byte(result)}, nil
	}

	if w.container != nil {
		if output, answered := w.container.answer(command); answered {
			return output, nil
		}
	} else {
		switch command.Purpose {
		case "install local worker launch configuration",
			"replace stale Mjolnir worker launch config",
			"read parked Move worker launch config":
			return core.ProcessExecutor{}.Execute(command)
		}
	}
	if command.Purpose == "start detached Mjolnir worker" {
		w.launch.With(func(r *worker.LaunchRecord) {
			args := strings.Join(command.Args, " ")
			for _, value := range []string{"--launch-id", r.OperationID, "--launch-revision", strconv.FormatUint(r.Revision, 10), r.BootInputs} {
				if value == "" || !strings.Contains(args, value) {
					w.t.Errorf("fenced start missing %q: %s", value, args)
				}
			}
		})
		if journal := w.failedBootJournal; journal != nil && !journal.nextBootStarts {
			snapshot := core.NewRelaySnapshot(core.LatchRelaySession)
			if journal.marker == failedBootMarkerPresent || journal.marker == failedBootMarkerStarted {
				receipt := "parked-move:failed-boot-move"
				if journal.marker == failedBootMarkerStarted {
					receipt = "parked-move-started:failed-boot-move"
				}
				snapshot.HandledCommands[receipt] = core.HandledRelayCommand{
					AcceptedOrdinal:  0,
					TerminalIdentity: nil,
					TerminalOrdinal:  nil,
					Outcome:          nil,
					Failure:          nil,
				}
			}
			var bytes []byte
			if journal.marker == failedBootMarkerUnreadable {
				bytes = []byte("unreadable")
			} else {
				encoded, err := core.SerdeJSON(snapshot)
				if err != nil {
					return core.CommandOutput{}, err
				}
				bytes = encoded
			}
			if err := os.WriteFile(journal.path, bytes, 0o666); err != nil {
				return core.CommandOutput{}, err
			}
			return core.CommandOutput{}, errors.New("simulated destination harness startup failure")
		}
		w.deadBeforeStart.Store(false)
		if w.gate.TryClose() {
			w.t.Errorf("launch must hold admission")
		}
		state, known, err := store.LoadSessionState(core.LatchRelaySession)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if !known || state != core.SessionStateRunning {
			w.t.Errorf("the session is %q (known: %v) at launch, want running", state, known)
		}
		intent, err := store.LoadWorkerRestart(core.LatchRelaySession)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if intent == nil {
			w.t.Errorf("the launch has no durable restart intent")
		}
		if err := store.SeedSessionDraftInput(core.LatchRelaySession, "newer draft"); err != nil {
			return core.CommandOutput{}, err
		}
	}
	var stdout []byte
	switch {
	case command.Purpose == "inspect stopped worker":
		args := strings.Join(command.Args, " ")
		if w.moveStops.Load() > 0 {
			if global, local := core.UpgradeActiveLabels(), w.gate.ActiveLabels(); len(global)+len(local) != 0 {
				w.t.Errorf("post-stop inspection (export=%t) held global %v and executor %v", strings.Contains(args, "export-events"), global, local)
			}
			if strings.Contains(args, "export-events") {
				w.moveExports.Add(1)
			}
		}
		if !strings.Contains(args, "receipt-check") {
			mode := "summary"
			if strings.Contains(args, "export-events") {
				if w.refuseEventExport.Load() {
					w.t.Error("stopped snapshot already rules out rollback, unexpected export-events")
					return core.CommandOutput{}, errors.New("journal event export refused")
				}
				mode = "export-events"
			}
			// Wait for any retiring stand-in relay daemon to finish closing
			// SQLite so its WAL removal cannot race with InspectRoot.
			if err := worker.WaitStandInRelayDaemonStopped(w.relayRoot); err != nil {
				return core.CommandOutput{}, err
			}
			data, err := worker.InspectRoot(w.relayRoot, mode, nil)
			return core.CommandOutput{Stdout: data}, err
		}
		var launch worker.LaunchRecord
		w.launch.With(func(record *worker.LaunchRecord) { launch = *record })
		w.launchAtReceiptCheck.With(func(first **worker.LaunchRecord) {
			if *first == nil {
				*first = &launch
			}
		})
		journal := w.failedBootJournal
		if journal == nil {
			panic("called `Option::unwrap()` on a `None` value")
		}
		if journal.marker == failedBootMarkerUnreadable {
			return core.CommandOutput{}, errors.New("unreadable relay")
		}
		if journal.marker == failedBootMarkerFence || journal.marker == failedBootMarkerInUse {
			output := core.CommandOutput{Status: 1, Stdout: []byte(`{"error":"unsupported_schema_version","format_version":1036}`)}
			if journal.marker == failedBootMarkerInUse {
				output = core.CommandOutput{Status: 42, Stdout: []byte(`{"error":"root_in_use_by_live_worker"}`)}
			}
			output.Stderr = []byte{}
			return output, nil
		}
		encoded, err := core.SerdeJSON(map[string]any{"handled_commands": map[string]bool{
			"parked-move:failed-boot-move":         journal.marker == failedBootMarkerPresent,
			"parked-move-started:failed-boot-move": journal.marker == failedBootMarkerStarted,
		}})
		if err != nil {
			return core.CommandOutput{}, err
		}
		stdout = encoded
	case command.Purpose == "detect target platform":
		system, architecture := "Linux", runtime.GOARCH
		if runtime.GOOS == "darwin" {
			system = "Darwin"
		}
		switch architecture {
		case "amd64":
			architecture = "x86_64"
		case "arm64":
			architecture = "aarch64"
		}
		stdout = []byte(fmt.Sprintf("%s %s\n", system, architecture))
	case command.Purpose == "probe Mjolnir worker daemon liveness":
		if w.deadBeforeStart.Load() {
			stdout = []byte("dead\n")
		} else {
			stdout = []byte("alive\n")
		}
	default:
		stdout = []byte{}
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
}

// Rust: `CommandExecutor::cancellation_requested`.
func (w *wakeTarget) CancellationRequested() bool {
	return w.cancelled.Load()
}

// Rust: `CommandExecutor::begin_resumable_work`.
func (w *wakeTarget) BeginResumableWork() error {
	var held *core.UpgradeWork
	w.admission.With(func(admission **core.UpgradeWork) {
		held = *admission
		*admission = nil
	})
	yielded := held != nil
	if held != nil {
		held.Release()
	}
	if labels := w.gate.ActiveLabels(); len(labels) != 0 {
		w.t.Errorf("resumable observation must yield daemon admission: %v", labels)
	}
	w.recordPurpose("yield admission")
	if yielded {
		w.observing.NotifyOne()
	}
	return nil
}

// Rust: `CommandExecutor::end_resumable_work`.
func (w *wakeTarget) EndResumableWork(label string) error {
	if w.checkMoveAdmission {
		if prior := w.gate.ActiveLabels(); len(prior) != 0 {
			w.t.Errorf("readmission %q while holding %v", label, prior)
		}
		if label == "settle parked Move evidence" && w.refuseSettlement.Swap(false) {
			if w.moveExports.Load() == 0 {
				w.t.Error("settlement attempted before journal export")
			}
			return errors.New("handoff during journal export")
		}
	}
	work, err := w.gate.Enter(label)
	if err != nil {
		return err
	}
	w.admission.With(func(admission **core.UpgradeWork) { *admission = work })
	w.recordPurpose(fmt.Sprintf("hold admission: %s", label))
	return nil
}

// A parked child registered under its parent, its worker stand-in installed
// as the child's `hel` and its profile staged under `root`.
func wakingController(t *testing.T, root string, startupDelayMs uint64) Controller {
	t.Helper()
	return wakingControllerWithRelay(t, root, startupDelayMs, true)
}

func wakingControllerWithRelay(t *testing.T, root string, startupDelayMs uint64, running bool) Controller {
	t.Helper()
	registerParkChild(t, root)
	parent, err := store.ReadDurableSessionRecord(parkParentID)
	requireNoError(t, err)
	if parent == nil {
		t.Fatal("the parent was not saved")
	}
	parent.ProjectDirectory = &root
	parent.TargetTemplateID = "local-bare"
	placeParkSession(t, parent, root)
	parent.NoProjectMemory = true
	requireNoError(t, store.SaveSession(parent))
	child, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if child == nil {
		t.Fatal("the child was not saved")
	}
	child.State = core.SessionStateParked
	child.TargetTemplateID = "local-bare"
	placeParkSession(t, child, root)
	child.ProjectDirectory = &root
	child.NoProjectMemory = true
	requireNoError(t, store.SaveSession(child))
	// The child's worker is the stand-in relay, journaling under root.
	relay := parkedWorkerRelay(t, root, running)
	controller := loadedParkController(t)
	controller.Config = ResumeCompatibilityConfig()
	switch currentParkPlacement(t) {
	case parkOnLocalBare:
		workerRoot := filepath.Join(root, core.LatchRelaySession)
		requireNoError(t, os.MkdirAll(workerRoot, 0o777))
		var script strings.Builder
		script.WriteString("#!/bin/sh\n")
		for _, key := range slices.Sorted(maps.Keys(relay.Spec.Env)) {
			fmt.Fprintf(&script, "export %s=%s\n", key, core.PosixQuote(relay.Spec.Env[key]))
		}
		fmt.Fprintf(&script, "export %s=%d\nexec %s\n",
			core.LatchRelayStartupDelayMs, startupDelayMs,
			core.JoinRemoteCommand(append([]string{relay.Spec.Program}, relay.Spec.Args...)))
		core.InstallScriptOnlyFake(workerRoot, "hel", script.String())
	case parkInContainer:
		env := maps.Clone(relay.Spec.Env)
		env[core.LatchRelayStartupDelayMs] = strconv.FormatUint(startupDelayMs, 10)
		installParkContainerRelay(t, env)
		controller.Config.Targets[parkContainerTemplateID] = parkContainerTemplate()
	}
	home := filepath.Join(root, "profile")
	requireNoError(t, os.MkdirAll(home, 0o777))
	controller.Config.Profiles["codex"] = loggedInCodexProfile(t, home)
	stageRelayWorkerRoot(t, root, &controller)
	return controller
}

// Hard-won: #1508: a refused unpark left a running record and endless reconnects.
func TestDeadUnparkReturnsToParkedAndReleasesItsBootAtomically(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		root := t.TempDir()
		controller := wakingController(t, root, 0)
		target := controller.State.Sessions.Index(core.LatchRelaySession).Target
		owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "test unpark")
		requireNoError(t, err)
		if owner == nil {
			t.Fatal("no worker permit")
		}
		defer owner.Release()
		ctx := owner.Scope(context.Background())
		intent := store.WorkerRestartIntent{
			OperationID:  owner.OperationID(),
			Target:       target,
			ParkedAt:     emptyParkedMoveCut(),
			DesiredBuild: "",
		}
		previous := *controller.State.Sessions.Index(core.LatchRelaySession)
		destination := previous
		destination.LastProfile = "moved-profile"
		destination.HarnessKind = core.HarnessKindClaude
		destination.NativeSessionID = nil
		requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &intent, &destination, nil))
		detail := "workspace routing discovery unauthorized (401)"
		evidence := core.WakeFailure{
			Kind:        core.WakeFailureAuthentication,
			ProfileID:   "codex",
			StagedLogin: core.LoginFingerprintFile{Value: "staged"},
		}
		// A stale completion must leave the current boot and state intact.
		if store.FailSessionUnpark(ctx, core.LatchRelaySession, "stale-owner",
			store.SessionUnparkFailureRetryable{Detail: detail, Evidence: &evidence}) == nil {
			t.Fatal("a stale completion was accepted")
		}
		state, known, err := store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		if !known || state != core.SessionStateRunning {
			t.Fatalf("state = %q (known: %v)", state, known)
		}
		requireNoError(t, store.FailSessionUnpark(ctx, core.LatchRelaySession, owner.OperationID(),
			store.SessionUnparkFailureRetryable{Detail: detail, Evidence: &evidence}))
		record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if record.State != core.SessionStateParked {
			t.Fatalf("state = %q", record.State)
		}
		if record.LastProfile != previous.LastProfile {
			t.Fatalf("last_profile = %q, want %q", record.LastProfile, previous.LastProfile)
		}
		if record.HarnessKind != previous.HarnessKind {
			t.Fatalf("harness_kind = %q, want %q", record.HarnessKind, previous.HarnessKind)
		}
		if !reflect.DeepEqual(record.NativeSessionID, previous.NativeSessionID) {
			t.Fatalf("native_session_id = %v, want %v", record.NativeSessionID, previous.NativeSessionID)
		}
		if record.LastError == nil {
			t.Fatal("the failure was not recorded")
		}
		saved := *record.LastError
		if !strings.HasPrefix(saved, detail) {
			t.Fatalf("%s", saved)
		}
		decodedDetail, decodedEvidence := core.WakeFailureDecode(saved)
		if decodedDetail != detail || !reflect.DeepEqual(decodedEvidence, &evidence) {
			t.Fatalf("decoded (%q, %+v), want (%q, %+v)", decodedDetail, decodedEvidence, detail, evidence)
		}
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if pending != nil {
			t.Fatal("the failed boot's intent survived")
		}
		// The same child can accept a later wake after login repair.
		requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &intent, nil, nil))
		state, known, err = store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		if !known || state != core.SessionStateRunning {
			t.Fatalf("state = %q (known: %v)", state, known)
		}
	})
}

// Hard-won: a6ad3cc3c: unpark waited for a resumed provider retry to finish and then stopped it.
func TestUnparkAcceptsNativeReadinessWhileDurableWorkIsRunning(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		root := t.TempDir()
		controller := wakingController(t, root, 0)
		executor := newWakeTarget(t)
		_, workerRoot, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
		requireNoError(t, err)
		if currentParkPlacement(t) == parkInContainer {
			workerRoot = executor.container.path(workerRoot)
		}
		requireNoError(t, os.MkdirAll(workerRoot, 0700))
		executor.noticePath = filepath.Join(workerRoot, core.DaemonReturnNoticeFile)
		requireNoError(t, os.WriteFile(executor.noticePath, []byte("stale"), 0600))
		bounded, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		admission := store.SessionAdmission(core.LatchRelaySession)
		err = controller.UnparkSession(bounded, &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, bounded, executor), nil)
		if bounded.Err() != nil {
			t.Fatal("a running turn must not delay readiness")
		}
		requireNoError(t, err)
		if _, err := os.Stat(executor.noticePath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale notice remains: %v", err)
		}
		purposes := executor.recordedPurposes()
		notice := slices.Index(purposes, "remove a parked sub-agent's daemon-return notice")
		start := slices.Index(purposes, "start detached Mjolnir worker")
		if notice < 0 || start <= notice {
			t.Fatalf("notice must be removed before start: %v", purposes)
		}
		if !executor.gate.TryClose() {
			t.Fatal("the unpark still holds daemon admission")
		}
		record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if record.State != core.SessionStateRunning {
			t.Fatalf("state = %q", record.State)
		}
		if record.DraftInput != "newer draft" {
			t.Fatalf("draft_input = %q", record.DraftInput)
		}
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if pending != nil {
			t.Fatal("the boot intent was not released")
		}
		snapshot, err := worker.ReadRelaySnapshot(root)
		requireNoError(t, err)
		if snapshot.ActivePrompt == nil || snapshot.ActivePrompt.CommandID != "seed-running-prompt" {
			t.Fatalf("active prompt = %+v", snapshot.ActivePrompt)
		}
		if slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
			t.Fatal("the unpark stopped the worker")
		}
	})
}

func TestParkedMoveStartsDestinationInTheExistingEnvironment(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	parkedMoveCase(t, ParkedMoveCaseSameHarness)
}

func TestSubagentMoveParkedCrossHarnessAndBootRecovery(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	parkedMoveCase(t, ParkedMoveCaseCrossHarness)
}

type ParkedMoveCase int

const (
	ParkedMoveCaseSameHarness ParkedMoveCase = iota
	ParkedMoveCaseCrossHarness
	ParkedMoveCaseDeadBoot
	ParkedMoveCaseLiveBoot
	ParkedMoveCaseQuota
	ParkedMoveCaseRecoveredQuota
)

// Rust: `Option::as_deref` against `then_some`: both absent, or both the
// same text.
func optionalString(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

func sameOptionalText(got *string, want *string) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func parkedMoveCase(t *testing.T, kind ParkedMoveCase) {
	t.Helper()
	skipWhenUnported(t, func() { runParkedMoveCase(t, kind) })
}

func runParkedMoveCase(t *testing.T, kind ParkedMoveCase) {
	t.Helper()
	crossHarness := kind == ParkedMoveCaseCrossHarness
	pendingBoot := kind == ParkedMoveCaseDeadBoot || kind == ParkedMoveCaseLiveBoot || kind == ParkedMoveCaseRecoveredQuota
	deadBoot := kind == ParkedMoveCaseDeadBoot || kind == ParkedMoveCaseRecoveredQuota
	quota := kind == ParkedMoveCaseQuota || kind == ParkedMoveCaseRecoveredQuota
	ctx := context.Background()
	installIsolatedWriter(t)
	root := t.TempDir()
	// The destination's worker starts idle.
	controller := wakingControllerWithRelay(t, root, 0, false)
	workerRoot := parkWorkerRootOnHost(t, &controller)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600))
	seed, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "pre-clear-thread",
		Resumed:                       true,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
	})
	requireNoError(t, err)
	_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	requireNoError(t, err)
	// The child ran `/clear` before it was parked, so its journal owns a
	// second conversation, and park recorded that one in the row.
	seed.SetTurnVerdictHarness(core.HarnessKindCodex)
	seed.Handle(core.RelayRequestEnvelope{
		RequestID:       "clear-context",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "clear-context",
			Command:   core.RelayCommandClearContext{},
		},
	})
	claimed, err := seed.ClaimPendingCommands(true)
	requireNoError(t, err)
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands, want 1", len(claimed))
	}
	_, err = seed.RecordCommandCompleted("clear-context", core.RelayCommandOutcomeContextCleared{
		NativeSessionID: "cleared-codex-thread",
		Memory:          nil,
	})
	requireNoError(t, err)
	seed.Handle(core.RelayRequestEnvelope{
		RequestID:       "previous-assignment",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "previous-assignment",
			Command: core.RelayCommandPrompt{
				Prompt: textPrompt("Keep the previous implementation and continue its tests."),
			},
		},
	})
	claimed, err = seed.ClaimPendingCommands(true)
	requireNoError(t, err)
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands, want 1", len(claimed))
	}
	_, err = seed.RecordCommandCompleted("previous-assignment", core.RelayCommandOutcomePrompt{
		WorkFacts:  nil,
		Diagnostic: nil,
		StopReason: "end_turn",
		Usage:      nil,
	})
	requireNoError(t, err)
	saveParkedRelayHistory(t, seed)
	seed.Shutdown()

	cleared := "cleared-codex-thread"
	sourceAws := "source-aws"
	child := controller.State.Sessions.GetMut(core.LatchRelaySession)
	child.NativeSessionID = &cleared
	child.StagedAwsProfile = &sourceAws
	requireNoError(t, store.SaveSession(controller.State.Sessions.Index(core.LatchRelaySession)))
	previous := *controller.State.Sessions.Index(core.LatchRelaySession)
	controller.Config.Profiles["destination"] = controller.Config.Profiles["codex"]
	if crossHarness {
		destination := controller.Config.Profiles["destination"]
		destination.Kind = core.HarnessKindClaude
		controller.Config.Profiles["destination"] = withoutHostKeychain(destination)
	}
	operation := SourceRecoveryOperation(&previous)
	operation.InPlace = true
	// In place: the destination is the child's own target, which Rust's
	// fixture names as `local-bare`.
	template := previous.TargetTemplateID
	operation.Selection.TargetTemplateID = &template
	executor := newWakeTarget(t)
	executor.relayRoot = root
	if quota {
		operation.Queue = core.ResumeQueueDispositionStart
		reason := "quota exhausted"
		operation.QuotaStopReason = &reason
		continuation := core.QuotaMoveContinuationPrompt
		operation.QuotaContinuation = &continuation
		command := "saved-quota-continuation"
		operation.InPlaceContinuationCommandID = &command
	}
	if pendingBoot {
		destination := previous
		destination.LastProfile = "destination"
		staged := Controller{Config: controller.Config, State: controller.State}
		staged.State.Sessions.Insert(core.LatchRelaySession, destination)
		backend, _, err := staged.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		launch, err := staged.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
		requireNoError(t, err)
		workerstaging.ApplyAwsLaunchEnvironment(launch.Environment, launch.HarnessHome, &core.AwsCredentialSource{Environment: map[string]string{"AWS_PROFILE": "destination-aws"}}, backend.HostOS())
		parkedMove := core.ParkedMoveLaunch{
			OperationID:            operation.OperationID,
			DiscardNativeSessionID: nil,
			PromptContext:          nil,
			DiscardQueuedPrompts:   operation.Queue == core.ResumeQueueDispositionDiscard,
			QuotaContinuation:      nil,
		}
		if quota {
			parkedMove.QuotaContinuation = &core.InitialWorkerCommand{
				CommandID: "saved-quota-continuation",
				Command:   core.RelayCommandPrompt{Prompt: core.PromptBlocks()},
				Optional:  false,
			}
		}
		launch.ParkedMove = &parkedMove
		requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))
		settings, err := os.ReadFile(filepath.Join(workerRoot, "launch.json"))
		requireNoError(t, err)
		executor.settings.With(func(data *[]byte) { *data = settings })
		owner, err := store.WorkerTestPermit(ctx, core.LatchRelaySession, "interrupted parked Move boot")
		requireNoError(t, err)
		if owner == nil {
			t.Fatal("no worker permit")
		}
		destinationAws := "destination-aws"
		stagedAws := &destinationAws
		requireNoError(t, store.BeginSessionUnpark(owner.ScopeBlocking(ctx), core.LatchRelaySession,
			&store.WorkerRestartIntent{
				OperationID:  owner.OperationID(),
				Target:       previous.Target,
				ParkedAt:     parkedRelayCut(t, root),
				DesiredBuild: "",
			}, &destination, &stagedAws))
		if deadBoot {
			// An older daemon stored no source to return to.
			connection, err := store.OpenConnection(store.DatabasePath())
			requireNoError(t, err)
			_, err = connection.Exec("UPDATE worker_restart_intents SET parked_source_json = NULL")
			requireNoError(t, err)
			requireNoError(t, connection.Close())
		}
		owner.Release()
		state, err := store.LoadState()
		requireNoError(t, err)
		controller.State = state
		operation.Phase = core.MovePhaseDestinationStarting
		requireNoError(t, store.SaveMoveOperation(&operation))
		executor.deadBeforeStart.Store(deadBoot)
		requireNoError(t, executor.EndResumableWork("recover parked Move"))
	}
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	if pendingBoot {
		outcome, err := controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
		if err != nil {
			t.Fatalf("recovery: %v, purposes: %v", err, executor.recordedPurposes())
		}
		if outcome.Outcome != "completed" {
			t.Fatalf("%+v, error: %v", outcome, optionalString(outcome.Error))
		}
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if pending != nil {
			t.Fatal("the parked Move boot intent survived")
		}
		events := executor.recordedPurposes()
		starts := 0
		for _, purpose := range events {
			if purpose == "start detached Mjolnir worker" {
				starts++
			}
		}
		wantStarts := 0
		if deadBoot {
			wantStarts = 1
		}
		if starts != wantStarts {
			t.Fatalf("starts = %d, want %d", starts, wantStarts)
		}
		yielded := slices.Index(events, "yield admission")
		if yielded < 0 {
			t.Fatal("readiness must release admission")
		}
		held := slices.Index(events, "hold admission: settle parked Move worker boot")
		if held < 0 {
			t.Fatal("completion must reacquire admission")
		}
		if yielded >= held {
			t.Fatalf("admission was yielded at %d but held at %d", yielded, held)
		}
		if deadBoot {
			started := slices.Index(events, "start detached Mjolnir worker")
			if started >= yielded {
				t.Fatal("only readiness observation yields; worker start holds admission")
			}
		}
		aws := controller.State.Sessions.Index(core.LatchRelaySession).StagedAwsProfile
		if aws == nil || *aws != "destination-aws" {
			t.Fatalf("staged_aws_profile = %v", aws)
		}
	} else {
		requireNoError(t, controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Prepared: prepareTestWake(t, &controller, ctx, executor)}))
	}
	if executor.gate.TryClose() {
		t.Fatal("Move completion must hold daemon admission")
	}
	if crossHarness {
		events := executor.recordedPurposes()
		yielded := slices.Index(events, "yield admission")
		if yielded < 0 {
			t.Fatal("handoff generation yields admission")
		}
		held := slices.Index(events, "hold admission: commit parked Move destination")
		if held < 0 {
			t.Fatal("destination commit reacquires admission")
		}
		started := slices.Index(events, "start detached Mjolnir worker")
		if !(yielded < held && held < started) {
			t.Fatalf("yielded %d, held %d, started %d", yielded, held, started)
		}
	}
	var launch core.WorkerLaunchConfig
	executor.settings.With(func(data *[]byte) { err = json.Unmarshal(*data, &launch) })
	requireNoError(t, err)
	if crossHarness && launch.Environment["ANTHROPIC_API_KEY"] != "test-only-key" {
		t.Fatalf("ANTHROPIC_API_KEY = %q", launch.Environment["ANTHROPIC_API_KEY"])
	}
	parked := launch.ParkedMove
	if parked == nil {
		t.Fatal("parked Move launch envelope")
	}
	if parked.OperationID != operation.OperationID {
		t.Fatalf("operation_id = %q, want %q", parked.OperationID, operation.OperationID)
	}
	var wantDiscard *string
	if crossHarness {
		wantDiscard = &cleared
	}
	if !sameOptionalText(parked.DiscardNativeSessionID, wantDiscard) {
		t.Fatalf("the Move discards the conversation the parked child's row names: got %v, want %v",
			parked.DiscardNativeSessionID, wantDiscard)
	}
	if parked.DiscardQueuedPrompts != (operation.Queue == core.ResumeQueueDispositionDiscard) {
		t.Fatalf("discard_queued_prompts = %v", parked.DiscardQueuedPrompts)
	}
	if crossHarness {
		if parked.PromptContext == nil || !strings.Contains(*parked.PromptContext, "previous implementation") {
			t.Fatalf("prompt_context = %v", parked.PromptContext)
		}
	} else if parked.PromptContext != nil {
		t.Fatalf("prompt_context = %q", *parked.PromptContext)
	}
	var wantContinuation *string
	if quota {
		id := "saved-quota-continuation"
		wantContinuation = &id
	}
	var gotContinuation *string
	if parked.QuotaContinuation != nil {
		gotContinuation = &parked.QuotaContinuation.CommandID
	}
	if !sameOptionalText(gotContinuation, wantContinuation) {
		t.Fatalf("quota continuation = %v, want %v", gotContinuation, wantContinuation)
	}
	if command := parked.QuotaContinuation; command != nil {
		if !reflect.DeepEqual(command.Command, core.RelayCommandPrompt{Prompt: core.PromptBlocks()}) {
			t.Fatalf("quota continuation command = %#v", command.Command)
		}
	}
	var wantNative *string
	if !crossHarness {
		wantNative = &cleared
	}
	if !sameOptionalText(launch.NativeSessionID, wantNative) {
		t.Fatalf("the destination continues the conversation the parked child's row names: got %v, want %v",
			launch.NativeSessionID, wantNative)
	}
	if crossHarness {
		operation.Phase = core.MovePhaseDestinationStarting
		operation.InPlaceState = core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced}
		requireNoError(t, store.SaveMoveOperation(&operation))
		recovery := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.RecoverMoveManagedControlled(ctx, &recovery, operation, newWakeTarget(t), &channels.Control, LifecycleWorker{})
		requireNoError(t, err)
		if outcome.Outcome != "interrupted" {
			t.Fatalf("missing intent was mistaken for readiness: %+v", outcome)
		}
		pending, err := store.WorkerReadinessPending(core.LatchRelaySession)
		requireNoError(t, err)
		if !pending {
			t.Fatal("actor cannot observe the destination without an intent")
		}
		owner, err := store.WorkerTestPermit(ctx, core.LatchRelaySession, "observe the destination")
		requireNoError(t, err)
		thread := "destination-thread"
		_, err = store.ObserveWorkerRestartOutcome(owner, previous.Target, &core.ManagedSessionSnapshot{
			Operational: core.NewSharedSnapshot(core.RelayOperationalState{NativeSessionID: &thread}),
		}, &store.ParkedMoveReceipt{MoveID: operation.OperationID, BootID: "", State: store.ParkedMoveApplied})
		owner.Release()
		requireNoError(t, err)
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	saved, err := store.LoadMoveOperation(core.LatchRelaySession)
	requireNoError(t, err)
	if saved == nil || saved.Phase != core.MovePhaseCompleted {
		t.Fatalf("the Move did not complete: %+v", saved)
	}
	said := fmt.Sprintf("Switched from %s / %s to destination / %s in place; the workspace and environment were kept. Queued work was discarded; ready and idle. The interrupted prompt was not replayed.",
		previous.LastProfile, template, template)
	if quota {
		said = fmt.Sprintf("Switched from %s to destination in place because quota exhausted; the workspace and environment were kept. Queued work was accepted.",
			previous.LastProfile)
	}
	requireSwitchedInPlaceNotice(t, operation.OperationID, said)
	active, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if active.LastProfile != "destination" {
		t.Fatalf("last_profile = %q", active.LastProfile)
	}
	if !reflect.DeepEqual(active.Target, previous.Target) {
		t.Fatalf("target = %#v, want %#v", active.Target, previous.Target)
	}
	if active.State != core.SessionStateRunning {
		t.Fatalf("state = %q", active.State)
	}
}

func TestFailedParkedMoveWithoutJournalMarkerRollsBackSource(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	failedParkedBootCase(t, failedBootMarkerAbsent)
}

func TestFailedParkedMoveWithJournalMarkerKeepsDestination(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	failedParkedBootCase(t, failedBootMarkerPresent)
}

func TestFailedParkedMoveWithStartedMarkerKeepsDestination(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	failedParkedBootCase(t, failedBootMarkerStarted)
}

func TestFailedParkedMoveWithUnreadableJournalKeepsDestination(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	failedParkedBootCase(t, failedBootMarkerUnreadable)
}

func TestFailedParkedMoveWithSchemaFenceKeepsDestination(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	failedParkedBootCase(t, failedBootMarkerFence)
}

func TestFailedParkedMoveWithLiveRootKeepsDestination(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	failedParkedBootCase(t, failedBootMarkerInUse)
}

func failedParkedBootCase(t *testing.T, marker failedBootMarker) {
	t.Helper()
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		controller := wakingController(t, root, 0)
		previous := *controller.State.Sessions.Index(core.LatchRelaySession)
		controller.Config.Profiles["destination"] = controller.Config.Profiles["codex"]
		destination := previous
		destination.LastProfile = "destination"
		parked := core.ParkedMoveLaunch{
			OperationID:            "failed-boot-move",
			DiscardNativeSessionID: nil,
			PromptContext:          nil,
			DiscardQueuedPrompts:   false,
			QuotaContinuation:      nil,
		}
		operation := SourceRecoveryOperation(&previous)
		operation.OperationID = parked.OperationID
		operation.InPlace = true
		operation.Phase = core.MovePhaseDestinationStarting
		requireNoError(t, store.SaveMoveOperation(&operation))
		executor := newWakeTarget(t)
		executor.checkMoveAdmission = true
		executor.deadBeforeStart.Store(true)
		executor.failedBootJournal = &failedBootJournal{
			path:   filepath.Join(parkWorkerRootOnHost(t, &controller), core.RelayStateFile),
			marker: marker,
		}
		admission := store.SessionAdmission(core.LatchRelaySession)
		unparkErr := controller.UnparkSession(ctx, &admission, core.LatchRelaySession, &struct {
			V0 *core.SessionRecord
			V1 core.ParkedMoveLaunch
		}{&destination, parked}, nil, executor, prepareTestWake(t, &controller, ctx, executor), nil)
		if prior := executor.gate.ActiveLabels(); len(prior) != 0 {
			t.Fatalf("failed launch returned to the foreground Move holding %v", prior)
		}
		if unparkErr == nil {
			t.Fatal("the failed boot was reported as a success")
		}
		if !strings.Contains(unparkErr.Error(), "simulated destination harness startup failure") {
			t.Fatalf("%v", unparkErr)
		}
		active, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		rolledBack := marker == failedBootMarkerAbsent
		wantState, wantProfile := core.SessionStateRunning, destination.LastProfile
		if rolledBack {
			wantState, wantProfile = core.SessionStateParked, previous.LastProfile
		}
		if active.State != wantState {
			t.Fatalf("state = %q, want %q", active.State, wantState)
		}
		if active.LastProfile != wantProfile {
			t.Fatalf("last_profile = %q, want %q", active.LastProfile, wantProfile)
		}
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if (pending != nil) == rolledBack {
			t.Fatalf("boot intent present = %v with rolled back = %v", pending != nil, rolledBack)
		}
		outcome, err := controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: unparkErr}, executor)
		requireNoError(t, err)
		want := "interrupted"
		if rolledBack {
			want = "failed"
		}
		if outcome.Outcome != want {
			t.Fatalf("outcome = %q, want %q: %+v", outcome.Outcome, want, outcome)
		}
	})
}

// Hard-won: #1898: any failure of a parked in-place Move left a record that refused every retry and Resume over a checkpoint archive the Move never had.
func TestFailedParkedMoveLeavesTheChildParkedAndMovable(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		controller := wakingController(t, t.TempDir(), 0)
		previous := *controller.State.Sessions.Index(core.LatchRelaySession)
		requireNoError(t, os.WriteFile(filepath.Join(controller.Config.Profiles["codex"].Home, "auth.json"), []byte("{}"), 0o600))
		controller.Config.Profiles["destination"] = controller.Config.Profiles["codex"]
		channels, err := sessionruntime.SpawnSessionManager(ctx)
		requireNoError(t, err)
		admission := store.SessionAdmission(core.LatchRelaySession)
		catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
		newMove := func() core.MoveOperation {
			operation := SourceRecoveryOperation(&previous)
			operation.OperationID = "failed-boot-move"
			operation.InPlace = true
			operation.Selection.TargetTemplateID = &previous.TargetTemplateID
			return operation
		}
		// The child is where the Move found it, and a new Move is accepted.
		requireMovable := func(after string) {
			t.Helper()
			state, err := store.LoadState()
			requireNoError(t, err)
			controller.State = state
			record := controller.State.Sessions.Index(core.LatchRelaySession)
			if record.State != core.SessionStateParked || record.LastProfile != previous.LastProfile {
				t.Fatalf("%s: the child is %s on %s", after, record.State, record.LastProfile)
			}
			if message := optionalString(record.LastError); !strings.Contains(message, "still parked on its previous profile") {
				t.Fatalf("%s: guidance = %q", after, message)
			}
			if saved, err := store.LoadMoveOperation(core.LatchRelaySession); err != nil {
				t.Fatal(err)
			} else if saved != nil && (saved.RecoverySession != nil || saved.HoldsRetryState() ||
				(saved.Phase == core.MovePhaseCancelled && !saved.IsResolved())) {
				t.Fatalf("%s: the Move still owns the child: %+v", after, saved)
			}
			// The container fixture opens a host checkout, which only a
			// bare target can prepare.
			if currentParkPlacement(t) == parkInContainer {
				return
			}
			if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, newMove().Selection, newWakeTarget(t), nil, nil); err != nil {
				t.Fatalf("%s: a new Move is refused: %v", after, err)
			}
		}

		for _, failure := range []string{"staging", "dead boot", "cancelled"} {
			executor := newWakeTarget(t)
			operation := newMove()
			want := "failed"
			switch failure {
			case "staging":
				executor.failNoticeRemoval = true
			case "cancelled":
				operation.CancellationRequested = true
				want = "cancelled"
			case "dead boot":
				executor.deadBeforeStart.Store(true)
				executor.failedBootJournal = &failedBootJournal{
					path:   filepath.Join(parkWorkerRootOnHost(t, &controller), core.RelayStateFile),
					marker: failedBootMarkerAbsent,
				}
			}
			requireNoError(t, store.SaveMoveOperation(&operation))
			moveErr := controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Prepared: prepareTestWake(t, &controller, ctx, executor)})
			outcome, err := controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: moveErr}, executor)
			requireNoError(t, err)
			if outcome.Outcome != want {
				t.Fatalf("%s: outcome = %+v", failure, outcome)
			}
			requireMovable(failure)
		}

		// Rows that 3.5.0 already left stuck are released at startup.
		for _, phase := range []core.MovePhase{core.MovePhaseFailed, core.MovePhaseCancelled} {
			stuck := newMove()
			stuck.Phase = phase
			stuck.RecoverySession = &previous
			published := core.SessionRecord{}
			published.SetLastFailureWords(core.SessionFailureMove, failedMoveMessage(nil, false,
				reportMissingMoveCheckpoint(&stuck), stuck.OperationID))
			_, err := store.SaveMoveOutcome(&stuck, published.LastError, published.LastFailureFact(), false, core.NoInPlaceMoveNotice)
			requireNoError(t, err)
			_, err = ReconcileManagedCheckpointArchives()
			requireNoError(t, err)
			requireMovable("a stuck " + string(phase) + " row")
		}

		operation := newMove()
		operation.OperationID = "retried-move"
		requireNoError(t, store.SaveMoveOperation(&operation))
		retryExecutor := newWakeTarget(t)
		requireNoError(t, controller.ExecuteMove(ctx, &admission, &operation, nil, retryExecutor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Prepared: prepareTestWake(t, &controller, ctx, retryExecutor)}))
		requireNoError(t, channels.Shutdown.Shutdown(ctx))
		moved, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if moved.State != core.SessionStateRunning || moved.LastProfile != "destination" {
			t.Fatalf("the retried Move left the child %s on %s", moved.State, moved.LastProfile)
		}
	})
}

// Hard-won: #1898: nothing started the stopped container of a parked sub-agent, so neither a Move nor a message could wake it.
func TestWakeStartsTheStoppedContainerOfAParkedChild(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		// Each wake reopens the same journal. An idle child has no running
		// prompt to seed again after the previous worker exits.
		controller := wakingControllerWithRelay(t, t.TempDir(), 0, false)
		controller.Config.Profiles["destination"] = controller.Config.Profiles["codex"]
		channels, err := sessionruntime.SpawnSessionManager(ctx)
		requireNoError(t, err)
		admission := store.SessionAdmission(core.LatchRelaySession)
		borrowed := *controller.State.Sessions.Index(core.LatchRelaySession)
		owned := borrowed
		name, err := core.ResourceName(core.LatchRelaySession)
		requireNoError(t, err)
		owned.Target = core.TargetLocatorLocalDocker{ContainerID: name}

		// park puts the child back to sleep in a container of this status.
		park := func(record core.SessionRecord, status string) *wakeTarget {
			t.Helper()
			requireNoError(t, store.SaveSession(&record))
			controller.State.Sessions.Insert(core.LatchRelaySession, record)
			executor := newWakeTarget(t)
			executor.container.setStatus(status)
			if docker, ok := record.Target.(core.TargetLocatorLocalDocker); ok && docker.BorrowedFrom == nil {
				executor.container.owner = core.LatchRelaySession
			}
			return executor
		}
		wake := func(executor *wakeTarget) error {
			return controller.UnparkSession(ctx, &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, ctx, executor), nil)
		}
		requireRefused := func(name string, executor *wakeTarget, err error, want string) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s: error = %v, want %q", name, err, want)
			}
			if slices.Contains(executor.recordedPurposes(), "start stopped Mjolnir Docker session container") || slices.Contains(executor.recordedPurposes(), "start stopped Mjolnir session container") {
				t.Fatalf("%s: the container was started", name)
			}
			record, err := store.LoadSessionRecord(core.LatchRelaySession)
			requireNoError(t, err)
			if record.State != core.SessionStateParked {
				t.Fatalf("%s: the child is %s", name, record.State)
			}
		}

		executor := park(borrowed, "missing")
		requireRefused("missing", executor, wake(executor), "no longer exists")
		removing := borrowed
		parkDuringRemoval(&controller, &removing)
		executor = park(removing, "removing")
		requireRefused("removal interrupted", executor, wake(executor), "Close the sub-agent")

		executor = park(borrowed, "exited")
		executor.container.foreignLabel = true
		requireRefused("foreign", executor, wake(executor), "owned by another session")

		parent, err := store.ReadDurableSessionRecord(parkParentID)
		requireNoError(t, err)
		closing := *parent
		closing.State = core.SessionStateClosing
		requireNoError(t, store.SaveSession(&closing))
		executor = park(borrowed, "exited")
		requireRefused("closing parent", executor, wake(executor), core.BorrowRefusalParentNotAcceptingWork{}.Error())
		requireNoError(t, store.SaveSession(parent))

		for _, record := range []core.SessionRecord{borrowed, owned} {
			executor = park(record, "exited")
			requireNoError(t, wake(executor))
			requireAwake(t, "wake", "codex")

			executor = park(record, "exited")
			operation := SourceRecoveryOperation(&record)
			operation.InPlace = true
			operation.Selection.TargetTemplateID = &record.TargetTemplateID
			requireNoError(t, store.SaveMoveOperation(&operation))
			requireNoError(t, controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Prepared: prepareTestWake(t, &controller, ctx, executor)}))
			requireAwake(t, "Move", "destination")
		}
		requireNoError(t, channels.Shutdown.Shutdown(ctx))

		executor = park(borrowed, "exited")
		_, err = store.BeginContainerUpgrade(parkParentID, "upgrade-test", new(atomic.Bool), targets.ContainerUpgradeTestPlan(parkParentID), nil)
		requireNoError(t, err)
		requireRefused("upgrading parent", executor, wake(executor), core.BorrowRefusalContainerUpgrading{}.Error())

		// The upgrade waits for a wake that comes before its commit. After the
		// commit the running container is the replacement, which is not ready.
		executor = park(borrowed, "running")
		requireNoError(t, wake(executor))
		requireAwake(t, "wake before the commit", "codex")
		executor = park(borrowed, "running")
		commit, err := store.TryCommitContainerUpgrade(parkParentID, "upgrade-test", nil)
		requireNoError(t, err)
		if !commit.IsCommitted() {
			t.Fatalf("the upgrade did not commit: %+v", commit)
		}
		requireRefused("replaced container", executor, wake(executor), core.BorrowRefusalContainerUpgrading{}.Error())
		for _, purpose := range executor.recordedPurposes() {
			if !strings.HasSuffix(purpose, "Mjolnir Docker session container") {
				t.Fatalf("the refused wake touched the replacement: %q", purpose)
			}
		}
	})
}

func requireAwake(t *testing.T, after, profileID string) {
	t.Helper()
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record.State != core.SessionStateRunning || record.LastProfile != profileID {
		t.Fatalf("%s left the child %s on %s", after, record.State, record.LastProfile)
	}
}

func TestParkedMoveFailureSettlementUsesTheDurableBootState(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		root := t.TempDir()
		controller := wakingController(t, root, 0)
		previous := *controller.State.Sessions.Index(core.LatchRelaySession)
		operation := SourceRecoveryOperation(&previous)
		operation.InPlace = true
		operation.Phase = core.MovePhaseDestinationStarting
		requireNoError(t, store.SaveMoveOperation(&operation))
		owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "transient parked Move boot")
		requireNoError(t, err)
		if owner == nil {
			t.Fatal("no worker permit")
		}
		defer owner.Release()
		ctx := owner.ScopeBlocking(context.Background())
		intent := store.WorkerRestartIntent{
			OperationID:  owner.OperationID(),
			Target:       previous.Target,
			DesiredBuild: "",
		}
		requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &intent, nil, nil))
		// The controller still caches Parked, while boot acceptance is durable.
		if state := controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateParked {
			t.Fatalf("cached state = %q", state)
		}
		outcome, err := controller.FinishMoveResult(&operation,
			async.Result[struct{}]{Err: errors.New("temporary readiness disconnect")}, newWakeTarget(t))
		requireNoError(t, err)
		if outcome.Outcome != "interrupted" {
			t.Fatalf("%+v", outcome)
		}
		if operation.Phase != core.MovePhaseDestinationStarting {
			t.Fatalf("phase = %q", operation.Phase)
		}
		saved, err := store.LoadMoveOperation(core.LatchRelaySession)
		requireNoError(t, err)
		if saved == nil || !saved.IsActive() {
			t.Fatalf("the Move is not active: %+v", saved)
		}
		if operation.Error == nil || !strings.Contains(*operation.Error, "temporary readiness disconnect") {
			t.Fatalf("error = %v", operation.Error)
		}
		requireNoError(t, store.FailSessionUnpark(ctx, core.LatchRelaySession, owner.OperationID(),
			store.SessionUnparkFailureRetryable{Detail: "worker exited", Evidence: nil}))
		// Conversely, a stale Running cache must not retain a rolled-back boot.
		if state := controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateRunning {
			t.Fatalf("cached state = %q", state)
		}
		outcome, err = controller.FinishMoveResult(&operation,
			async.Result[struct{}]{Err: errors.New("worker exited")}, newWakeTarget(t))
		requireNoError(t, err)
		if outcome.Outcome != "failed" {
			t.Fatalf("%+v", outcome)
		}
		if operation.Phase != core.MovePhaseFailed {
			t.Fatalf("phase = %q", operation.Phase)
		}
		if state := controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateParked {
			t.Fatalf("cached state = %q", state)
		}
		operation.Phase = core.MovePhaseDestinationStarting
		requireNoError(t, store.SaveMoveOperation(&operation))
		requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &intent, nil, nil))
		requireNoError(t, store.FailSessionUnpark(ctx, core.LatchRelaySession, owner.OperationID(),
			store.SessionUnparkFailureWorkingDirectoryUnavailable{Value: "checkout disappeared"}))
		controller.State.Sessions.GetMut(core.LatchRelaySession).State = core.SessionStateRunning
		outcome, err = controller.FinishMoveResult(&operation,
			async.Result[struct{}]{Err: errors.New("checkout disappeared")}, newWakeTarget(t))
		requireNoError(t, err)
		if outcome.Outcome != "failed" {
			t.Fatalf("%+v", outcome)
		}
		if operation.Phase != core.MovePhaseFailed {
			t.Fatalf("phase = %q", operation.Phase)
		}
		if state := controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateError {
			t.Fatalf("cached state = %q", state)
		}
	})
}

// Hard-won: #1547: a woken child started with the login it parked with, which a renewal had revoked.
func TestUnparkStartsTheWorkerWithTheProfilesCurrentLogin(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		root := t.TempDir()
		controller := wakingController(t, root, 0)
		profile := controller.Config.Profiles["codex"]
		backend, _, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
		requireNoError(t, err)
		staged := filepath.Join(parkHostPath(t, targets.TargetProfileHome(&backend, core.LatchRelaySession, &profile)),
			profile.Kind.CredentialFileName())
		requireNoError(t, os.MkdirAll(filepath.Dir(staged), 0o777))
		requireNoError(t, os.WriteFile(staged, []byte(`{"login":"the one the child parked with"}`), 0o666))
		requireNoError(t, os.WriteFile(profile.AuthenticationMarker(), []byte(`{"login":"renewed while it was parked"}`), 0o666))
		admission := store.SessionAdmission(core.LatchRelaySession)
		executor := newWakeTarget(t)
		requireNoError(t, controller.UnparkSession(context.Background(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, context.Background(), executor), nil))
		// An upgraded daemon's settings must not land beside the worker the
		// session parked with (#2185).
		purposes := executor.recordedPurposes()
		checked := slices.Index(purposes, "identify installed Mjolnir worker binary")
		published := slices.Index(purposes, publishedLaunchPurpose)
		if checked < 0 || published < checked {
			t.Fatalf("worker checked at %d, settings published at %d: %q", checked, published, purposes)
		}
		// Staging the profile must not copy the live settings, before or
		// after the check: the publication above is the only write.
		for i, purpose := range purposes {
			if purpose == "install local worker launch configuration" || purpose == "upload worker launch configuration" {
				t.Fatalf("live worker settings written by %q at %d, before the publication at %d: %q", purpose, i, published, purposes)
			}
		}
		contents, err := os.ReadFile(staged)
		requireNoError(t, err)
		if string(contents) != `{"login":"renewed while it was parked"}` {
			t.Fatalf("the staged login is %s", contents)
		}
	})
}

// A stub reached on the unparking goroutine would crash the test binary, so
// its panic is carried back to the test goroutine, where skipWhenUnported
// reads it.
type unparkResult struct {
	err      error
	panicked any
}

// Hard-won: a6ad3cc3c: readiness observation held daemon admission and cancellation stopped accepted worker work.
func TestSlowUnparkReleasesHandoffAndItsNextActorPreservesTheLiveBoot(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		controller := wakingController(t, root, 60_000)
		executor := newWakeTarget(t)
		results := make(chan unparkResult, 1)
		go func() {
			var result unparkResult
			defer func() {
				result.panicked = recover()
				results <- result
			}()
			admission := store.SessionAdmission(core.LatchRelaySession)
			result.err = controller.UnparkSession(ctx, &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, ctx, executor), nil)
		}()
		waiting, cancelWaiting := context.WithTimeout(ctx, 10*time.Second)
		defer cancelWaiting()
		notified := make(chan error, 1)
		go func() { notified <- executor.observing.Notified(waiting) }()
		select {
		case err := <-notified:
			requireNoError(t, err)
		case result := <-results:
			if result.panicked != nil {
				panic(result.panicked)
			}
			t.Fatalf("the unpark ended before observing readiness: %v", result.err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			snapshot, err := worker.ReadRelaySnapshot(root)
			if err == nil && snapshot.ActivePrompt != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the stand-in relay never reported its running prompt")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !executor.gate.TryClose() {
			t.Fatal("harness readiness must not hold handoff")
		}
		executor.cancelled.Store(true)
		var result unparkResult
		select {
		case result = <-results:
		case <-time.After(10 * time.Second):
			t.Fatal("the cancelled unpark did not end")
		}
		if result.panicked != nil {
			panic(result.panicked)
		}
		if result.err == nil || !strings.Contains(result.err.Error(), "cancelled") {
			t.Fatalf("%v", result.err)
		}
		// The next actor settles the boot, so a daemon shutdown that stopped
		// this wake hands it over instead of reporting it.
		if !errors.Is(result.err, ErrWakeBootPending) {
			t.Fatalf("the live boot's wake error is not marked pending: %v", result.err)
		}
		state, known, err := store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		if !known || state != core.SessionStateRunning {
			t.Fatalf("state = %q (known: %v)", state, known)
		}
		phase, err := store.WorkerRestartPhaseOf(core.LatchRelaySession)
		requireNoError(t, err)
		if phase == nil || *phase != store.WorkerRestartPhaseAwaitingReadiness {
			t.Fatalf("phase = %v", phase)
		}
		record, err := store.ReadDurableSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		sourceTarget := record.Target
		snapshot, err := worker.ReadRelaySnapshot(root)
		requireNoError(t, err)
		if snapshot.ActivePrompt == nil || snapshot.ActivePrompt.CommandID != "seed-running-prompt" {
			t.Fatalf("active prompt = %+v", snapshot.ActivePrompt)
		}
		target := LatchRelayTarget(root, nil, ReleaseSupportSupported, false)
		livenessProbe := core.NewCommandSpec("printf", []string{"alive\n"}).WithPurpose("probe Mjolnir worker daemon liveness")
		backend, workerRoot, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		plan := sessiontypes.WorkerRecoveryPlan{
			LaunchLocator: backend,
			LaunchRoot:    workerRoot,
			SourceTarget:  sourceTarget,
			Target:        nil,
			Workspace:     nil,
			ExitRecord:    nil,
			LivenessProbe: targets.WorkerControlPlanFromCommandSpec(livenessProbe),
			BinaryRefresh: nil,
			LaunchRefresh: nil,
			Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
				Description: "a live wake must not be restarted",
				Commands:    []core.CommandSpec{core.NewCommandSpec("false", nil)},
			}),
		}
		target.WorkerRecovery = &plan
		executor.cancelled.Store(false)
		sessionID := core.LatchRelaySession
		recovered, err := sessionruntime.RecoverWorkerControlled(ctx, plan, true, &sessionID, executor)
		requireNoError(t, err)
		if recovered.Kind != sessionruntime.WorkerRecoveryOutcomeKindStarting {
			t.Fatalf("recovery = %+v", recovered)
		}
		channels, err := sessionruntime.SpawnSessionManager(ctx)
		requireNoError(t, err)
		requireNoError(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{target}))
		handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
		requireNoError(t, err)
		requireNoError(t, handle.SyncNow(ctx))
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if pending != nil {
			t.Fatal("the live boot's intent was not released")
		}
		view := handle.CurrentView()
		if view.Snapshot == nil || !view.Snapshot.Operational.Get().NativeSessionIsReady() {
			t.Fatal("the native session is not ready")
		}
		starts := 0
		for _, purpose := range executor.recordedPurposes() {
			if purpose == "start detached Mjolnir worker" {
				starts++
			}
		}
		if starts != 1 {
			t.Fatalf("starts = %d, want 1", starts)
		}
		if slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
			t.Fatal("the live wake was stopped")
		}
		requireNoError(t, channels.Shutdown.Shutdown(ctx))
	})
}

func TestFailedWakePublicationRollsBackItsBootIntent(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		root := t.TempDir()
		controller := wakingController(t, root, 0)
		connection, err := openTestStoreDB()
		requireNoError(t, err)
		defer connection.Close()
		_, err = connection.Exec(`CREATE TRIGGER reject_wake BEFORE UPDATE OF state ON sessions
             WHEN NEW.state='running' AND OLD.state='parked'
             BEGIN SELECT RAISE(ABORT, 'wake publication failed'); END;`)
		requireNoError(t, err)
		owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "test wake transaction")
		requireNoError(t, err)
		if owner == nil {
			t.Fatal("no worker permit")
		}
		defer owner.Release()
		err = store.BeginSessionUnpark(owner.ScopeBlocking(context.Background()), core.LatchRelaySession,
			&store.WorkerRestartIntent{
				OperationID:  owner.OperationID(),
				Target:       controller.State.Sessions.Index(core.LatchRelaySession).Target,
				DesiredBuild: "",
			}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "wake publication failed") {
			t.Fatalf("%v", err)
		}
		state, known, err := store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		if !known || state != core.SessionStateParked {
			t.Fatalf("state = %q (known: %v)", state, known)
		}
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if pending != nil {
			t.Fatal("the failed wake left its boot intent")
		}
	})
}

func TestUnparkNoticeRemovalFailureStopsWake(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		controller := wakingController(t, t.TempDir(), 0)
		executor := newWakeTarget(t)
		executor.failNoticeRemoval = true
		admission := store.SessionAdmission(core.LatchRelaySession)
		defer admission.Release()
		err := controller.UnparkSession(context.Background(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, context.Background(), executor), nil)
		if err == nil || !strings.Contains(err.Error(), "notice removal failed") {
			t.Fatalf("wake error: %v", err)
		}
		if slices.Contains(executor.recordedPurposes(), "start detached Mjolnir worker") {
			t.Fatal("worker started despite notice removal failure")
		}
	})
}

func prepareTestWake(t *testing.T, c *Controller, ctx context.Context, executor core.CommandExecutor) *PreparedWorker {
	if c.State.Sessions.Index(core.LatchRelaySession).State != core.SessionStateParked {
		return nil
	}
	prepared := c.PrepareWake(ctx, core.LatchRelaySession, executor)
	t.Cleanup(prepared.Close)
	return prepared
}

func saveParkedRelayHistory(t *testing.T, seed *worker.DurableRelay) {
	t.Helper()
	history := core.MaterializedSessionEmpty(core.LatchRelaySession)
	events, err := seed.EventsAfter(0, core.RelayEventGenesisDigest)
	requireNoError(t, err)
	for i := range events {
		projected, err := transcript.ProjectRelayEvent(&history, &events[i])
		requireNoError(t, err)
		requireNoError(t, transcript.ApplyCommittedProjectionEvent(&history, &events[i], projected.Mutation))
	}
	requireNoError(t, store.SaveMaterializedSession(&history))
}
