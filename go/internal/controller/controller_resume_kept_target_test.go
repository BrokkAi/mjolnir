package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// keptTargetIDs makes each fixture's session distinct, so subtests share one
// store.
var keptTargetIDs atomic.Int64

func nextKeptTargetID() string { return fmt.Sprintf("%032x", keptTargetIDs.Add(1)) }

// keptTargetHost is a Podman host with the one container of a stopped
// session. It answers the engine and probe commands Resume runs against that
// container and records every command it runs, in order. Any other command
// fails, which ends a repair at the first step the host cannot stage.
type keptTargetHost struct {
	t  *testing.T
	id string
	// state is the container's Podman state: "exited", "running", or "" when
	// the container does not exist.
	state string
	// failing names the purpose of a command that fails.
	failing string

	mu       sync.Mutex
	commands []string
}

func (h *keptTargetHost) executor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: h.execute}
}

func (h *keptTargetHost) execute(command *core.CommandSpec) (core.CommandOutput, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commands = append(h.commands, command.Purpose)
	if h.failing == command.Purpose {
		return core.CommandOutput{Status: 1, Stderr: []byte(command.Purpose + " refused")}, nil
	}
	switch command.Purpose {
	case "check for Mjolnir session container":
		if h.state == "" {
			return core.CommandOutput{Stdout: []byte("[]")}, nil
		}
		return podmanListing(h.t, h.id, h.id, h.state), nil
	case "inspect Mjolnir session container":
		return recoveryInspect(h.t, h.id, h.id, h.state), nil
	case "start stopped Mjolnir session container":
		h.state = "running"
	case "probe running Mjolnir session container", "clear worker suspend records":
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "probe Mjolnir worker root":
		return core.CommandOutput{Stdout: []byte("recoverable\n")}, nil
	case "inspect session container storage":
		return core.CommandOutput{Stdout: []byte("[]")}, nil
	case "probe retained environment directory":
		return core.CommandOutput{Stdout: []byte("present\n")}, nil
	case "stop exact Podman session container without removing storage":
		h.state = "exited"
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command: %s", command.Purpose)
	}
	return core.CommandOutput{}, nil
}

func (h *keptTargetHost) ran() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.commands)
}

func (h *keptTargetHost) containerState() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state
}

// keptTargetController is a controller whose session Suspend left Stopped
// with its Podman container, as a Suspend without a recovery copy does: the
// environment retiring, the stop's close kind and consent stored, and a
// cleanup's kept-checkout failure recorded.
func keptTargetController(t *testing.T) (*Controller, string) {
	t.Helper()
	keptTargetID := nextKeptTargetID()
	container, err := core.ResourceName(keptTargetID)
	requireNoError(t, err)
	session := store.CheckpointTestSession(keptTargetID)
	session.State = core.SessionStateStopped
	session.Target = core.TargetLocatorSshPodman{
		Host:        "builder.test",
		ContainerID: container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorHostPath{
			Path:     "/retained",
			Helper:   []string{},
			Resource: "retained",
		},
	}
	projectDirectory := "/retained/project"
	session.ProjectDirectory = &projectDirectory
	session.SetLastFailure(core.SessionFailureDeferredCleanupKeptCheckout, "deferred target cleanup failed: kept")
	config := ResumeCompatibilityConfig()
	profileHome := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(profileHome, "auth.json"), []byte("{}"), 0o600))
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	var containerTemplate core.ContainerTemplate
	requireNoError(t, json.Unmarshal([]byte("{}"), &containerTemplate))
	for _, name := range []string{"podman", "other-podman"} {
		config.Targets[name] = core.TargetTemplateSshPodman{
			SSH:               core.SshConnection{Host: "builder.test", ExtraArgs: []string{}},
			ContainerTemplate: containerTemplate,
		}
	}
	// The placement records how it was reached, so a template that is
	// repointed later no longer names it.
	runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["podman"])
	session.TargetRuntime = &runtime
	state := core.NewStateState()
	state.Sessions.Insert(keptTargetID, session)
	controller := &Controller{Config: config, State: state}
	PersistControllerFixture(controller)
	consent, err := json.Marshal(map[string]any{"consent": core.SuspendConsent{Interrupt: true}})
	requireNoError(t, err)
	execDatabase(t, fmt.Sprintf("UPDATE sessions SET close_kind='suspend', closing_consent='%s' WHERE session_id='%s'", consent, keptTargetID))
	environment, err := store.SessionEnvironment(keptTargetID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("the fixture has no environment")
	}
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	return controller, keptTargetID
}

// keptTargetStore is what Resume's reopen may change about the session.
type keptTargetStore struct {
	record        *core.SessionRecord
	environmentID string
	phase         store.EnvironmentPhase
	closeKind     sql.NullString
	consent       sql.NullString
}

func readKeptTargetStore(t *testing.T, keptTargetID string) keptTargetStore {
	t.Helper()
	record, err := store.ReadDurableSessionRecord(keptTargetID)
	requireNoError(t, err)
	environment, err := store.SessionEnvironment(keptTargetID)
	requireNoError(t, err)
	got := keptTargetStore{record: record, environmentID: environment.ID, phase: environment.Phase}
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	requireNoError(t, connection.QueryRow("SELECT close_kind, closing_consent FROM sessions WHERE session_id=?1", keptTargetID).Scan(&got.closeKind, &got.consent))
	return got
}

// requireKeptTargetStopped fails unless the store still holds the stopped
// session, its stop's records and its retiring environment as the fixture
// left them.
func requireKeptTargetStopped(t *testing.T, keptTargetID string, want keptTargetStore) {
	t.Helper()
	got := readKeptTargetStore(t, keptTargetID)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the store changed:\n got %+v (record %+v)\nwant %+v (record %+v)", got, *got.record, want, *want.record)
	}
	if got.record.State != core.SessionStateStopped || got.record.Target == nil || got.phase != store.EnvironmentPhaseRetiring ||
		!got.closeKind.Valid || !got.consent.Valid || got.record.LastError == nil {
		t.Fatalf("the fixture is not a kept stopped target: %+v (record %+v)", got, *got.record)
	}
}

type keptTargetResume struct {
	accepted bool
	err      error
}

// keptTargetResume runs Resume of the kept session. prep and the grant are
// the daemon's: a first-pass preparation request, and the commit grant.
func resumeKeptTargetWith(t *testing.T, controller *Controller, keptTargetID string, host *keptTargetHost, profileID, targetID string, grant func() bool, prep LifecycleWorker) keptTargetResume {
	t.Helper()
	return resumeKeptTargetDurably(t, controller, keptTargetID, host, profileID, targetID, grant, prep, nil)
}

// resumeKeptTargetDurably is resumeKeptTargetWith for a Resume the daemon
// accepts durably (nil: it records nothing).
func resumeKeptTargetDurably(t *testing.T, controller *Controller, keptTargetID string, host *keptTargetHost, profileID, targetID string, grant func() bool, prep LifecycleWorker, durable *store.SessionResumeDurable) keptTargetResume {
	t.Helper()
	var result keptTargetResume
	result.err = store.WorkerTestScope(context.Background(), keptTargetID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionWithConfirmedLoss(
			ctx, keptTargetID, profileID, targetID,
			store.SessionResumeOptions{CommitGrant: grant, Durable: durable}, nil, nil, host.executor(),
			func() { result.accepted = true }, nil, prep, nil,
		)
		return err
	})
	return result
}

func resumeKeptTarget(t *testing.T, controller *Controller, keptTargetID string, host *keptTargetHost, profileID, targetID string) keptTargetResume {
	t.Helper()
	return resumeKeptTargetWith(t, controller, keptTargetID, host, profileID, targetID, nil, LifecycleWorker{})
}

// Resume commits the reopen first, then repairs the Error-state session in
// place in the same pass: the repair starts a stopped container, removes the
// stop's wire files before it stages the worker, and stops nothing. A
// preparation request the daemon would have asked for is dropped, so the
// repair stages under the lease this Resume holds.
func TestResumeRestartsAStoppedKeptTargetInPlace(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const (
		start = "start stopped Mjolnir session container"
		clear = "clear worker suspend records"
		stop  = "stop exact Podman session container without removing storage"
		// staging is the first command that stages the worker. The host
		// cannot answer it, so the repair ends there.
		staging = "inspect session container storage"
	)
	for _, state := range []string{"exited", "running"} {
		t.Run("container "+state, func(t *testing.T) {
			controller, keptTargetID := keptTargetController(t)
			before := readKeptTargetStore(t, keptTargetID)
			requireKeptTargetStopped(t, keptTargetID, before)
			host := &keptTargetHost{t: t, id: keptTargetID, state: state}
			firstPass := errors.New("prepare the worker, then resume again")

			result := resumeKeptTargetWith(t, controller, keptTargetID, host, "codex", "podman", nil, LifecycleWorker{Request: firstPass})

			if result.err == nil || errors.Is(result.err, firstPass) {
				t.Fatalf("resume error = %v, want the repair's own failure, not the preparation request", result.err)
			}
			if !result.accepted {
				t.Fatal("Resume was not accepted after it reopened the target")
			}
			commands := host.ran()
			startedAt, clearedAt := slices.Index(commands, start), slices.Index(commands, clear)
			if (state == "exited") != (startedAt >= 0) {
				t.Fatalf("commands = %v: the container was %s", commands, state)
			}
			if stagedAt := slices.Index(commands, staging); clearedAt < 0 || clearedAt < startedAt || stagedAt < clearedAt {
				t.Fatalf("commands = %v, want the wire files removed after the start and before the worker is staged", commands)
			}
			if slices.Contains(commands, stop) {
				t.Fatalf("commands = %v: a committed reopen stopped the container", commands)
			}
			after := readKeptTargetStore(t, keptTargetID)
			if after.record.State != core.SessionStateError || !reflect.DeepEqual(after.record.Target, before.record.Target) ||
				after.closeKind.Valid || after.consent.Valid {
				t.Fatalf("record after reopen = %+v, close_kind %v, closing_consent %v", *after.record, after.closeKind, after.consent)
			}
			if after.environmentID != before.environmentID || after.phase != store.EnvironmentPhaseActive {
				t.Fatalf("environment = %s %s, want %s active", after.environmentID, after.phase, before.environmentID)
			}
			requireNoError(t, store.AdmitEnvironmentWorker(keptTargetID, before.record.Target))
		})
	}
}

// Nothing is written or run on the host until the one commit: a cancel that
// wins the race against it (the grant refuses) leaves the stopped record,
// its stop's records and the retiring environment as they were, and the host
// saw only reads.
func TestResumeOfAKeptTargetCancelledBeforeTheCommitChangesNothing(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	controller, keptTargetID := keptTargetController(t)
	want := readKeptTargetStore(t, keptTargetID)
	requireKeptTargetStopped(t, keptTargetID, want)
	host := &keptTargetHost{t: t, id: keptTargetID, state: "exited"}
	asked := 0

	result := resumeKeptTargetWith(t, controller, keptTargetID, host, "codex", "podman", func() bool { asked++; return false }, LifecycleWorker{})

	if !errors.Is(result.err, core.ErrOperationCancelled) || asked != 1 {
		t.Fatalf("resume error = %v after %d grant questions, want a cancellation after one", result.err, asked)
	}
	if result.accepted {
		t.Fatal("Resume was accepted although the target was not reopened")
	}
	for _, command := range host.ran() {
		if strings.Contains(command, "start") || strings.Contains(command, "stop") || strings.Contains(command, "clear") {
			t.Fatalf("commands = %v: a cancelled Resume changed the host", host.ran())
		}
	}
	if got := host.containerState(); got != "exited" {
		t.Fatalf("container state = %q, want it left stopped", got)
	}
	requireKeptTargetStopped(t, keptTargetID, want)
	if cached := controller.State.Sessions.GetShared(keptTargetID); cached.State != core.SessionStateStopped {
		t.Fatalf("the controller holds %v", cached.State)
	}
}

// A durable Resume records its intent in the transaction that reopens the
// target, so a cancel that wins the race leaves no row, and a Resume that is
// replayed after the reopen committed repairs the Error session in place
// without reopening it again, as the first pass did.
func TestDurableResumeOfAKeptTargetRecordsItsIntentWithTheReopenAndReplaysWithoutReopening(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	controller, keptTargetID := keptTargetController(t)
	durable := &store.SessionResumeDurable{OperationID: "resume-operation", Origin: store.SessionResumeOriginOrdinary}
	host := &keptTargetHost{t: t, id: keptTargetID, state: "exited"}

	cancelled := resumeKeptTargetDurably(t, controller, keptTargetID, host, "codex", "podman", func() bool { return false }, LifecycleWorker{}, durable)
	if !errors.Is(cancelled.err, core.ErrOperationCancelled) || cancelled.accepted {
		t.Fatalf("cancelled resume = %v, accepted %v", cancelled.err, cancelled.accepted)
	}
	if row, err := store.LoadSessionResumeIntent(keptTargetID); err != nil || row != nil {
		t.Fatalf("a cancelled reopen left the intent %+v (%v)", row, err)
	}

	firstPass := errors.New("prepare the worker, then resume again")
	for pass := range 2 {
		result := resumeKeptTargetDurably(t, controller, keptTargetID, host, "codex", "podman", nil, LifecycleWorker{Request: firstPass}, durable)
		if result.err == nil || errors.Is(result.err, firstPass) || !result.accepted {
			t.Fatalf("pass %d: resume error = %v, accepted %v, want the repair's own failure after acceptance", pass, result.err, result.accepted)
		}
		row, err := store.LoadSessionResumeIntent(keptTargetID)
		requireNoError(t, err)
		if row == nil || row.OperationID != "resume-operation" || !row.ReopenedKept || row.Phase != store.SessionResumePhaseRepairing {
			t.Fatalf("pass %d: intent = %+v", pass, row)
		}
	}

	// A replay that finds the retained environment confirmed lost refuses: it
	// does not restore a recovery copy or place the session afresh.
	before := readKeptTargetStore(t, keptTargetID)
	var refusal error
	requireNoError(t, store.WorkerTestScope(context.Background(), keptTargetID, func(ctx context.Context) error {
		_, refusal = controller.ResumeSessionWithConfirmedLoss(ctx, keptTargetID, "codex", "podman",
			store.SessionResumeOptions{Durable: durable}, nil, TargetLossClassificationLost{Value: &ConfirmedTargetLoss{}},
			host.executor(), func() {}, nil, LifecycleWorker{}, nil)
		return nil
	}))
	if _, refused := core.RefusalOf(refusal); !refused || !strings.Contains(refusal.Error(), "retained environment changed") {
		t.Fatalf("a replay over a lost environment = %v", refusal)
	}
	if after := readKeptTargetStore(t, keptTargetID); !reflect.DeepEqual(after, before) {
		t.Fatalf("the refused replay changed the store from %+v to %+v", before, after)
	}
}

// A start that fails after the commit is a failed session that keeps its
// environment: Error, target kept, environment active, nothing stopped. The
// next Resume repairs it, and starts the container, removes the stop's wire
// files and only then stages the worker.
func TestResumeOfAKeptTargetWhoseStartFailsIsRepairedByTheNextResume(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const (
		start = "start stopped Mjolnir session container"
		clear = "clear worker suspend records"
		stop  = "stop exact Podman session container without removing storage"
		// staging is the first command that stages the worker. The host
		// cannot answer it, so the repair ends there.
		staging = "inspect session container storage"
	)
	controller, keptTargetID := keptTargetController(t)
	before := readKeptTargetStore(t, keptTargetID)
	host := &keptTargetHost{t: t, id: keptTargetID, state: "exited", failing: start}

	first := resumeKeptTarget(t, controller, keptTargetID, host, "codex", "podman")

	if first.err == nil || !strings.Contains(alternateErrorText(first.err), "Everything was kept. Retry Resume when the target is reachable.") {
		t.Fatalf("resume error = %v, want the unknown-environment error", first.err)
	}
	if !first.accepted {
		t.Fatal("Resume was not accepted after it reopened the target")
	}
	if commands := host.ran(); slices.Contains(commands, clear) || slices.Contains(commands, stop) {
		t.Fatalf("commands = %v, want a failed start and nothing after it", commands)
	}
	failed := readKeptTargetStore(t, keptTargetID)
	if failed.record.State != core.SessionStateError || !reflect.DeepEqual(failed.record.Target, before.record.Target) ||
		failed.phase != store.EnvironmentPhaseActive || failed.closeKind.Valid || failed.consent.Valid {
		t.Fatalf("after the failed start: %+v (record %+v)", failed, *failed.record)
	}

	host.mu.Lock()
	host.failing, host.commands = "", nil
	host.mu.Unlock()
	second := resumeKeptTarget(t, controller, keptTargetID, host, "codex", "podman")

	commands := host.ran()
	startedAt, clearedAt := slices.Index(commands, start), slices.Index(commands, clear)
	if stagedAt := slices.Index(commands, staging); second.err == nil || startedAt < 0 || clearedAt < startedAt || stagedAt < clearedAt {
		t.Fatalf("retry = %v with commands %v, want the start, the wire files removed, then the staging step", second.err, commands)
	}
}

func TestResumeOfAKeptTargetRefusesWithoutChangeWhenItCannotRestartIt(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	elsewhere := func(host string) func(*Controller) {
		return func(controller *Controller) {
			template := controller.Config.Targets["podman"].(core.TargetTemplateSshPodman)
			template.SSH.Host = host
			controller.Config.Targets["podman"] = template
		}
	}
	for _, tc := range []struct {
		name              string
		state             string
		profileID, target string
		change            func(*Controller)
		wantRefusal       string
		wantCommands      []string
	}{
		{
			name: "container gone", state: "", profileID: "codex", target: "podman",
			wantRefusal:  "stopped target podman is gone, so Resume cannot restart it in place",
			wantCommands: []string{"check for Mjolnir session container"},
		},
		{
			name: "different target", state: "exited", profileID: "codex", target: "other-podman",
			wantRefusal: "Resume repairs the existing environment. Resume with profile codex on target podman",
		},
		{
			name: "different profile", state: "exited", profileID: "other", target: "podman",
			wantRefusal: "Resume repairs the existing environment. Resume with profile codex on target podman",
		},
		{
			name: "template repointed to another host", state: "exited", profileID: "codex", target: "podman",
			change:      elsewhere("other-builder.test"),
			wantRefusal: "The target's connection settings changed since the session was suspended",
		},
		{
			name: "template changed to another kind", state: "exited", profileID: "codex", target: "podman",
			change: func(controller *Controller) {
				var containerTemplate core.ContainerTemplate
				requireNoError(t, json.Unmarshal([]byte("{}"), &containerTemplate))
				controller.Config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: containerTemplate}
			},
			wantRefusal: "The target's connection settings changed since the session was suspended",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, keptTargetID := keptTargetController(t)
			want := readKeptTargetStore(t, keptTargetID)
			requireKeptTargetStopped(t, keptTargetID, want)
			if tc.change != nil {
				tc.change(controller)
			}
			host := &keptTargetHost{t: t, id: keptTargetID, state: tc.state}

			result := resumeKeptTarget(t, controller, keptTargetID, host, tc.profileID, tc.target)

			if result.err == nil || !strings.Contains(alternateErrorText(result.err), tc.wantRefusal) {
				t.Fatalf("resume error = %v, want %q", result.err, tc.wantRefusal)
			}
			if result.accepted {
				t.Fatal("a refused Resume was accepted")
			}
			if commands := host.ran(); !slices.Equal(commands, tc.wantCommands) {
				t.Fatalf("commands = %v, want %v", commands, tc.wantCommands)
			}
			requireKeptTargetStopped(t, keptTargetID, want)
		})
	}
}

// Resume asks whether the target is kept through CleanupStoppedTargetForResume
// first. When it cannot find out, it has retired nothing, so it records no
// cleanup failure over the one the session already carries; the same
// failure from a deferred cleanup is recorded, because that cleanup is the
// one that reports it.
func TestACleanupForResumeThatCannotObserveTheTargetRecordsNoFailure(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	cleanup := map[string]func(*Controller, context.Context, string, core.CommandExecutor) error{
		"for resume": func(c *Controller, ctx context.Context, id string, executor core.CommandExecutor) error {
			return c.CleanupStoppedTargetForResume(ctx, id, executor, nil)
		},
		"deferred": func(c *Controller, ctx context.Context, id string, executor core.CommandExecutor) error {
			return c.CleanupStoppedTarget(ctx, id, executor, nil)
		},
	}
	for _, name := range []string{"for resume", "deferred"} {
		t.Run(name, func(t *testing.T) {
			controller, keptTargetID := keptTargetController(t)
			execDatabase(t, fmt.Sprintf(`UPDATE sessions SET closing_consent='{"consent":"x"}' WHERE session_id='%s'`, keptTargetID))
			before := *controller.State.Sessions.GetShared(keptTargetID)
			host := &keptTargetHost{t: t, id: keptTargetID, state: "exited"}

			_, err := lifecycleAScope(t, keptTargetID, func(ctx context.Context) (struct{}, error) {
				return struct{}{}, cleanup[name](controller, ctx, keptTargetID, host.executor())
			})

			if err == nil {
				t.Fatal("the cleanup succeeded although it could not read the stop's consent")
			}
			after := controller.State.Sessions.GetShared(keptTargetID)
			recorded := !reflect.DeepEqual(after.LastFailure, before.LastFailure)
			if recorded != (name == "deferred") {
				t.Fatalf("last failure before %+v, after %+v; recorded = %v", before.LastFailure, after.LastFailure, recorded)
			}
		})
	}
}

// Resume reopens the target under the session's worker permit, and a deferred
// cleanup retires it under the same permit, from a controller that may have
// been loaded earlier. Each reads the store again, so whichever commits second
// refuses and changes nothing.
func TestAStaleDeferredCleanupAndAReopenOfAKeptTargetExcludeEachOther(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	t.Run("cleanup after a reopen", func(t *testing.T) {
		controller, keptTargetID := keptTargetController(t)
		before := readKeptTargetStore(t, keptTargetID)
		reopened := *before.record
		reopened.State = core.SessionStateError
		reopened.LastError, reopened.LastFailure = nil, nil
		requireNoError(t, store.ReopenKeptEnvironment(&reopened, nil, nil))
		host := &keptTargetHost{t: t, id: keptTargetID, state: "running"}

		_, err := lifecycleAScope(t, keptTargetID, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, controller.CleanupStoppedTarget(ctx, keptTargetID, host.executor(), nil)
		})

		if err == nil || !strings.Contains(err.Error(), "whose stopped target changed") {
			t.Fatalf("cleanup from a controller loaded before the reopen = %v", err)
		}
		if commands := host.ran(); len(commands) != 0 {
			t.Fatalf("a refused cleanup ran %v", commands)
		}
		after := readKeptTargetStore(t, keptTargetID)
		if after.phase != store.EnvironmentPhaseActive || after.record.State != core.SessionStateError || after.record.Target == nil {
			t.Fatalf("the cleanup retired the reopened environment: %+v (record %+v)", after, *after.record)
		}
	})
	t.Run("reopen after a cleanup", func(t *testing.T) {
		controller, keptTargetID := keptTargetController(t)
		stale := *controller.State.Sessions.GetShared(keptTargetID)
		// The cleanup committed its retirement; the container still exists
		// because the cleanup's own removal command has not run yet.
		cleaned := stale
		cleaned.Target = nil
		requireNoError(t, store.SaveLifecycleSession(&cleaned))
		environment, err := store.SessionEnvironment(keptTargetID)
		requireNoError(t, err)
		requireNoError(t, store.FinishEnvironmentRetirement(environment.ID))
		host := &keptTargetHost{t: t, id: keptTargetID, state: "exited"}

		err = store.WorkerTestScope(context.Background(), keptTargetID, func(context.Context) error {
			return controller.reopenKeptTarget(&stale, "codex", "podman", host.executor(), nil, nil)
		})

		if err == nil || !strings.Contains(err.Error(), "changed before Resume reopened") {
			t.Fatalf("reopen after a cleanup = %v", err)
		}
		// The stored record is read before the host is asked anything.
		if commands := host.ran(); len(commands) != 0 {
			t.Fatalf("a refused reopen ran %v", commands)
		}
		after := readKeptTargetStore(t, keptTargetID)
		if after.record.State != core.SessionStateStopped || after.record.Target != nil || after.phase != store.EnvironmentPhaseReclaimed {
			t.Fatalf("the refused reopen changed the store: %+v (record %+v)", after, *after.record)
		}
	})
}

// The records of the stop that kept a target are stale once its worker is
// known to be dead: a repair that finds the worker missing, or that just
// installed it (parent runtime rebuilt), clears them before it launches the
// new one. A reserved swap replaces a worker that was alive until now, so the
// records it finds are not the stop's and stay.
func TestRepairClearsTheStopRecordsOfAKeptTargetOnlyForADeadWorker(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const clear = "clear worker suspend records"
	for _, tc := range []struct {
		name   string
		worker func(t *testing.T) retainedWorker
		want   bool
	}{
		{"missing", func(*testing.T) retainedWorker { return retainedWorkerMissing{} }, true},
		{"installed", func(*testing.T) retainedWorker {
			return retainedWorkerInstalled{value: &workerlaunch.StagedWorkerProfile{}}
		}, true},
		{"reserved swap", func(t *testing.T) retainedWorker {
			swap, err := core.UpgradeActivityUnlessDraining("kept target swap test")
			requireNoError(t, err)
			return retainedWorkerReserved{v0: swap, v1: &workerlaunch.StagedWorkerProfile{}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, keptTargetID := keptTargetController(t)
			reopened := *controller.State.Sessions.GetShared(keptTargetID)
			reopened.State = core.SessionStateError
			reopened.LastError, reopened.LastFailure = nil, nil
			requireNoError(t, store.ReopenKeptEnvironment(&reopened, nil, nil))
			controller.State.Sessions.Insert(keptTargetID, reopened)
			host := &keptTargetHost{t: t, id: keptTargetID, state: "running"}

			// The host cannot launch a worker, so the repair ends after the
			// step under test.
			_ = store.WorkerTestScope(context.Background(), keptTargetID, func(ctx context.Context) error {
				_, err := controller.repairExistingEnvironment(ctx, keptTargetID, tc.worker(t), resumeRepair{}, host.executor(), LifecycleWorker{}, nil)
				return err
			})

			if cleared := slices.Contains(host.ran(), clear); cleared != tc.want {
				t.Fatalf("commands = %v, cleared = %v, want %v", host.ran(), cleared, tc.want)
			}
		})
	}
}

// A session migrated from another Mjolnir host keeps a host-bare locator
// while its target is configured as ssh-bare. Resume keeps its place as long
// as the SSH connection still names that host.
func TestATemplateNamesTheHostBarePlacementAMigratedSessionKept(t *testing.T) {
	locator := core.TargetLocatorSshHostBare{Host: "builder.test", DataRoot: "/var/lib/mj"}
	backend, err := core.TargetsTargetLocatorFromRecordedTarget(core.RecordedTarget{
		Locator: locator,
		Runtime: &core.TargetRuntimeSettings{Kind: "ssh-host-bare", Connection: core.TargetConnectionSsh{SSH: core.SshConnection{Host: "builder.test", ExtraArgs: []string{}}}},
	})
	requireNoError(t, err)
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"builder.test", true},
		{"other-builder.test", false},
	} {
		template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: tc.host, ExtraArgs: []string{}}}
		if got := templateNamesRetainedPlacement(template, locator, &backend); got != tc.want {
			t.Fatalf("template for %s names the host-bare placement = %v, want %v", tc.host, got, tc.want)
		}
	}
}
