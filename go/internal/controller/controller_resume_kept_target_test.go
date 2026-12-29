package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// keptTargetIDs makes each fixture's session distinct, so subtests share one
// store.
var keptTargetIDs atomic.Int64

func nextKeptTargetID() string { return fmt.Sprintf("%032x", keptTargetIDs.Add(1)) }

// keptTargetHost is a Podman host with the one container of a stopped
// session. It answers the engine commands Resume runs against that container
// and records every command it runs, in order.
type keptTargetHost struct {
	t  *testing.T
	id string
	// state is the container's Podman state: "exited", "running", or "" when
	// the container does not exist.
	state string
	// failing names the purpose of a command that fails.
	failing string
	// cancelAfter names the purpose after which a person cancels the
	// operation: later commands are refused unless they are shutdown-only.
	cancelAfter string
	// shutdownAfter names the purpose after which the daemon shuts the
	// operation down: later commands are refused, shutdown-only or not.
	shutdownAfter string

	mu        sync.Mutex
	commands  []string
	refused   []string
	marked    []string
	cancelled bool
	shutdown  bool
}

func (h *keptTargetHost) executor() *ctlTestExecutor {
	return &ctlTestExecutor{
		execute: h.execute,
		cancelled: func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.cancelled || h.shutdown
		},
		shutdown: func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.shutdown
		},
	}
}

func (h *keptTargetHost) execute(command *core.CommandSpec) (core.CommandOutput, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// A cancelled executor refuses what a person's cancel stops, as the real
	// one does; only a command marked shutdown-only still runs.
	if h.shutdown || h.cancelled && !command.IsShutdownOnly() {
		h.refused = append(h.refused, command.Purpose)
		return core.CommandOutput{}, core.OperationCancelled("refused: " + command.Purpose)
	}
	h.commands = append(h.commands, command.Purpose)
	if command.IsShutdownOnly() {
		h.marked = append(h.marked, command.Purpose)
	}
	defer func() {
		if h.cancelAfter == command.Purpose {
			h.cancelled = true
		}
		if h.shutdownAfter == command.Purpose {
			h.shutdown = true
		}
	}()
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

// refusedCommands are the commands a cancelled executor refused.
func (h *keptTargetHost) refusedCommands() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.refused)
}

// shutdownOnlyCommands are the commands that ran marked shutdown-only.
func (h *keptTargetHost) shutdownOnlyCommands() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.marked)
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
	var containerTemplate core.ContainerTemplate
	requireNoError(t, json.Unmarshal([]byte("{}"), &containerTemplate))
	for _, name := range []string{"podman", "other-podman"} {
		config.Targets[name] = core.TargetTemplateSshPodman{
			SSH:               core.SshConnection{Host: "builder.test", ExtraArgs: []string{}},
			ContainerTemplate: containerTemplate,
		}
	}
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

func resumeKeptTarget(t *testing.T, controller *Controller, keptTargetID string, host *keptTargetHost, profileID, targetID string) keptTargetResume {
	t.Helper()
	var result keptTargetResume
	result.err = store.WorkerTestScope(context.Background(), keptTargetID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
			ctx, keptTargetID, profileID, targetID,
			store.SessionResumeOptions{}, nil, host.executor(), func() { result.accepted = true },
		)
		return err
	})
	return result
}

// The container is started, the stop's wire files removed and the record
// committed Error with its environment active. Resume's classification of the
// restarted container then fails (the host answers nothing else), which keeps
// that state: the repair that follows is the Error-state repair.
func TestResumeRestartsAStoppedKeptTargetInPlace(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	controller, keptTargetID := keptTargetController(t)
	before := readKeptTargetStore(t, keptTargetID)
	requireKeptTargetStopped(t, keptTargetID, before)
	host := &keptTargetHost{t: t, id: keptTargetID, state: "exited"}

	result := resumeKeptTarget(t, controller, keptTargetID, host, "codex", "podman")

	if result.err == nil || !strings.Contains(alternateErrorText(result.err), "Could not establish the existing environment") {
		t.Fatalf("resume error = %v, want the repair's unknown-environment refusal", result.err)
	}
	if !result.accepted {
		t.Fatal("Resume was not accepted after it reopened the target")
	}
	commands := host.ran()
	start := slices.Index(commands, "start stopped Mjolnir session container")
	clear := slices.Index(commands, "clear worker suspend records")
	if start < 0 || clear < start {
		t.Fatalf("commands = %v, want the container started, then the stop's wire files removed", commands)
	}
	if slices.Contains(commands, "stop exact Podman session container without removing storage") {
		t.Fatalf("commands = %v: a committed reopen stopped the container again", commands)
	}
	after := readKeptTargetStore(t, keptTargetID)
	if after.record.State != core.SessionStateError || !reflect.DeepEqual(after.record.Target, before.record.Target) ||
		after.record.LastError != nil || after.closeKind.Valid || after.consent.Valid {
		t.Fatalf("record after reopen = %+v, close_kind %v, closing_consent %v", *after.record, after.closeKind, after.consent)
	}
	if after.environmentID != before.environmentID || after.phase != store.EnvironmentPhaseActive {
		t.Fatalf("environment = %s %s, want %s active", after.environmentID, after.phase, before.environmentID)
	}
	requireNoError(t, store.AdmitEnvironmentWorker(keptTargetID, before.record.Target))
	if cached := controller.State.Sessions.GetShared(keptTargetID); cached.State != core.SessionStateError || cached.Target == nil {
		t.Fatalf("the controller holds %v with target %v", cached.State, cached.Target)
	}
}

// A reopen that fails after it started the container stops it again, even
// after a person's cancel, and leaves the session as Suspend left it. A
// container that was already running is neither started nor stopped.
func TestResumeOfAKeptTargetThatFailsBeforeTheCommitStopsTheContainerAgain(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const (
		start = "start stopped Mjolnir session container"
		stop  = "stop exact Podman session container without removing storage"
	)
	for _, tc := range []struct {
		name string
		// state is the container's state when Resume begins.
		state string
		// failing, cancelAfter and shutdownAfter are the keptTargetHost fields.
		failing, cancelAfter, shutdownAfter string
		// sabotage runs before Resume.
		sabotage func(t *testing.T)
		want     string
		// wantStarted: Resume started the container; wantStopped: it ran the
		// stop that undoes that, shutdown-only.
		wantStarted, wantStopped bool
		wantState                string
	}{
		{name: "wire files cannot be removed", state: "exited", failing: "clear worker suspend records", want: "clear the stopped target's suspend records", wantStarted: true, wantStopped: true, wantState: "exited"},
		{name: "cancelled by a person before the commit", state: "exited", cancelAfter: "clear worker suspend records", want: "Resume cancelled before it reopened the stopped target", wantStarted: true, wantStopped: true, wantState: "exited"},
		{name: "daemon shutdown before the commit", state: "exited", shutdownAfter: "clear worker suspend records", want: "stop the stopped session's container again", wantStarted: true, wantState: "running"},
		{name: "commit refused", state: "exited", want: "forced lifecycle save failure", wantStarted: true, wantStopped: true, wantState: "exited", sabotage: func(t *testing.T) {
			execDatabase(t, "CREATE TRIGGER refuse_reopen BEFORE UPDATE OF state ON sessions WHEN NEW.state='error' BEGIN SELECT RAISE(ABORT, 'forced lifecycle save failure'); END")
		}},
		{name: "already running", state: "running", failing: "clear worker suspend records", want: "clear the stopped target's suspend records", wantState: "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, keptTargetID := keptTargetController(t)
			want := readKeptTargetStore(t, keptTargetID)
			requireKeptTargetStopped(t, keptTargetID, want)
			if tc.sabotage != nil {
				tc.sabotage(t)
				defer execDatabase(t, "DROP TRIGGER IF EXISTS refuse_reopen")
			}
			host := &keptTargetHost{t: t, id: keptTargetID, state: tc.state, failing: tc.failing, cancelAfter: tc.cancelAfter, shutdownAfter: tc.shutdownAfter}

			result := resumeKeptTarget(t, controller, keptTargetID, host, "codex", "podman")

			if result.err == nil || !strings.Contains(alternateErrorText(result.err), tc.want) {
				t.Fatalf("resume error = %v, want it to mention %q", result.err, tc.want)
			}
			if result.accepted {
				t.Fatal("Resume was accepted although the target was not reopened")
			}
			commands := host.ran()
			if got := slices.Contains(commands, start); got != tc.wantStarted {
				t.Fatalf("commands = %v, started = %v, want %v", commands, got, tc.wantStarted)
			}
			if got := slices.Contains(commands, stop); got != tc.wantStopped {
				t.Fatalf("commands = %v, stopped = %v, want %v", commands, got, tc.wantStopped)
			}
			if tc.wantStopped {
				if commands[len(commands)-1] != stop || !slices.Contains(host.shutdownOnlyCommands(), stop) {
					t.Fatalf("commands = %v, shutdown-only %v: want the stop last and marked shutdown-only", commands, host.shutdownOnlyCommands())
				}
			}
			if tc.shutdownAfter != "" && !slices.Contains(host.refusedCommands(), stop) {
				t.Fatalf("refused = %v, want the daemon shutdown to refuse the stop", host.refusedCommands())
			}
			if got := host.containerState(); got != tc.wantState {
				t.Fatalf("container state = %q, want %q", got, tc.wantState)
			}
			requireKeptTargetStopped(t, keptTargetID, want)
			if cached := controller.State.Sessions.GetShared(keptTargetID); cached.State != core.SessionStateStopped {
				t.Fatalf("the controller holds %v", cached.State)
			}
		})
	}
}

func TestResumeOfAKeptTargetWhoseStartFailsDoesNotStopItAgain(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	controller, keptTargetID := keptTargetController(t)
	want := readKeptTargetStore(t, keptTargetID)
	host := &keptTargetHost{t: t, id: keptTargetID, state: "exited", failing: "start stopped Mjolnir session container"}

	result := resumeKeptTarget(t, controller, keptTargetID, host, "codex", "podman")

	if result.err == nil || !strings.Contains(alternateErrorText(result.err), "Everything was kept. Retry Resume when the target is reachable.") {
		t.Fatalf("resume error = %v, want the unknown-environment error", result.err)
	}
	if result.accepted {
		t.Fatal("Resume was accepted although the target was not reopened")
	}
	commands := host.ran()
	if !slices.Contains(commands, "start stopped Mjolnir session container") ||
		slices.Contains(commands, "stop exact Podman session container without removing storage") {
		t.Fatalf("commands = %v, want a failed start and no second stop", commands)
	}
	requireKeptTargetStopped(t, keptTargetID, want)
}

func TestResumeOfAKeptTargetRefusesWithoutChangeWhenItCannotRestartIt(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name              string
		state             string
		profileID, target string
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, keptTargetID := keptTargetController(t)
			want := readKeptTargetStore(t, keptTargetID)
			requireKeptTargetStopped(t, keptTargetID, want)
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
		requireNoError(t, store.ReopenKeptEnvironment(&reopened))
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
			return controller.reopenKeptTarget(&stale, "codex", "podman", host.executor())
		})

		if err == nil || !strings.Contains(err.Error(), "changed before Resume reopened") {
			t.Fatalf("reopen after a cleanup = %v", err)
		}
		// The stored record is read before the host is asked anything, so the
		// container is neither inspected, started nor stopped.
		if commands, refused := host.ran(), host.refusedCommands(); len(commands) != 0 || len(refused) != 0 {
			t.Fatalf("a refused reopen ran %v and was refused %v", commands, refused)
		}
		after := readKeptTargetStore(t, keptTargetID)
		if after.record.State != core.SessionStateStopped || after.record.Target != nil || after.phase != store.EnvironmentPhaseReclaimed {
			t.Fatalf("the refused reopen changed the store: %+v (record %+v)", after, *after.record)
		}
	})
}
