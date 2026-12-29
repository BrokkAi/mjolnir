package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// A wake that the daemon's store stopped after its start was saved is left to
// the session's actor, with no last_error for the child's parent to read,
// unless this launch's worker left an exit record. That record is matched by
// the boot's ID without the store, and its reason is the wake's failure, also
// when the store cannot save it.
func TestAStoreFailurePreservesTheChildWakeUnlessItsWorkerFailed(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	backend, root, err := controller.workerPlacement(context.Background(), core.LatchRelaySession)
	requireNoError(t, err)
	unreadable := fmt.Errorf("observe the worker: %w", &store.LocalFailure{Cause: errors.New("disk I/O error")})
	for _, wake := range []struct {
		name, exit   string
		workerFailed bool
		// unsaved: the store also fails to save the undone wake.
		unsaved bool
	}{
		{"missing", "", false, false},
		{"earlier", `{"launch_id":"an-earlier-launch","reason":"startup failed"}`, false, false},
		{"malformed", `{"launch_id":`, false, false},
		{"matching", `{"launch_id":"this-launch","reason":"startup failed"}`, true, false},
		{"matching and unsaved", `{"launch_id":"this-launch","reason":"startup failed"}`, true, true},
	} {
		t.Run(wake.name, func(t *testing.T) {
			owner, err := store.WorkerTestPermit(context.Background(), core.LatchRelaySession, "undone wake")
			requireNoError(t, err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(context.Background())
			target := controller.State.Sessions.Index(core.LatchRelaySession).Target
			requireNoError(t, store.BeginSessionUnpark(ctx, core.LatchRelaySession, &store.WorkerRestartIntent{OperationID: owner.OperationID(), Target: target}, nil, nil))
			exit := strings.ReplaceAll(wake.exit, "this-launch", owner.OperationID())
			if exit != "" {
				requireNoError(t, os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), []byte(exit), 0o600))
			}
			pending := worker.LaunchRecord{Revision: 1, OperationID: owner.OperationID(), State: worker.LaunchPending}
			record, err := json.Marshal(pending)
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), record, 0o600))
			executor := newFenceFixtureExecutor(t, fencedWakeExecutor{})
			executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = pending })

			id := core.LatchRelaySession
			boot := failedWakeBoot{ID: owner.OperationID()}
			if wake.workerFailed && !wake.unsaved {
				t.Run("unreadable intents", func(t *testing.T) {
					db, err := sql.Open("sqlite", store.DatabasePath())
					requireNoError(t, err)
					defer db.Close()
					_, err = db.Exec("ALTER TABLE worker_restart_intents RENAME TO hidden_intents")
					requireNoError(t, err)
					defer func() {
						_, err := db.Exec("ALTER TABLE hidden_intents RENAME TO worker_restart_intents")
						requireNoError(t, err)
					}()
					var logs strings.Builder
					defer slog.SetDefault(slog.Default())
					slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
					_, err = inspectFailedWake(id, boot, unreadable, executor, &backend, root, true)
					requireNoError(t, err)
					if strings.Contains(logs.String(), "worker_restart_intents") {
						t.Errorf("matching the exit to the known boot read the store: %s", logs.String())
					}
				})
			}
			if wake.unsaved {
				db, err := sql.Open("sqlite", store.DatabasePath())
				requireNoError(t, err)
				defer db.Close()
				defer func() {
					requireNoError(t, store.FailSessionUnpark(ctx, id, boot.ID, store.SessionUnparkFailureRetryable{Detail: "reset fixture"}))
				}()
				// Undoing the wake deletes its boot intent.
				_, err = db.Exec(`CREATE TRIGGER fail_undo BEFORE DELETE ON worker_restart_intents
BEGIN SELECT abs(-9223372036854775808); END`)
				requireNoError(t, err)
				defer func() {
					_, err := db.Exec("DROP TRIGGER fail_undo")
					requireNoError(t, err)
				}()
			}
			outcome, failure := controller.settleFailedUnpark(ctx, owner, id, boot, unreadable, executor, &backend, root)
			recorded, err := store.ReadDurableSessionRecord(id)
			requireNoError(t, err)
			intent, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			if wake.unsaved {
				// The worker's failure is still the wake's, and is reported;
				// the boot stays for the session's actor.
				if outcome != failedWakePending || failure == nil || store.IsLocalFailure(failure) ||
					!strings.Contains(failure.Error(), "startup failed") || !strings.Contains(failure.Error(), "could not record failed wake") {
					t.Errorf("want the worker's unrecorded failure, got outcome %v, error %v, local %v", outcome, failure, store.IsLocalFailure(failure))
				}
				if recorded.State != core.SessionStateRunning || intent == nil || recorded.LastError != nil {
					t.Errorf("want running with its boot and no last_error, got %v, %+v, %v", recorded.State, intent, recorded.LastError)
				}
				return
			}
			if wake.workerFailed {
				workerReason := func(reason string) bool {
					return strings.Contains(reason, "startup failed") && !strings.Contains(reason, "disk I/O error")
				}
				if outcome != failedWakeSettled || failure == nil || store.IsLocalFailure(failure) || !workerReason(failure.Error()) {
					t.Errorf("want the worker's startup failure, got %v", failure)
				}
				if recorded.State != core.SessionStateParked || intent != nil {
					t.Errorf("want parked with no intent, got %v, %+v", recorded.State, intent)
				}
				if recorded.LastError == nil {
					t.Error("missing worker failure")
				} else if !workerReason(*recorded.LastError) {
					t.Errorf("want worker failure in last_error, got %q", *recorded.LastError)
				}
				return
			}
			if outcome != failedWakePending || !store.IsLocalFailure(failure) {
				t.Errorf("want pending with local store failure, got outcome %v, error %v, local %v", outcome, failure, store.IsLocalFailure(failure))
			}
			if recorded.State != core.SessionStateRunning || intent == nil || intent.OperationID != boot.ID {
				t.Errorf("want running with pending boot, got %v, %+v", recorded.State, intent)
			}
			if recorded.LastError != nil {
				t.Errorf("child last_error = %q, want nil", *recorded.LastError)
			}
			if intent != nil {
				requireNoError(t, store.FailSessionUnpark(ctx, id, boot.ID, store.SessionUnparkFailureRetryable{Detail: "reset fixture"}))
			}
		})
	}
}

// uploadingWakeTarget also takes the project-memory files a wake uploads.
type uploadingWakeTarget struct{ *wakeTarget }

func (w uploadingWakeTarget) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "publish-launch") {
		return w.wakeTarget.ExecuteWithStdin(command, input)
	}
	_, err := io.Copy(io.Discard, input)
	return core.CommandOutput{}, err
}

func (w uploadingWakeTarget) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return w.ExecuteWithStdin(command, input)
}

// A wake that cannot use one of the store's tables before its start is saved
// says that this daemon's store failed, whichever table it is.
func TestAWakeReportsEveryUnreadableTableAsAStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	controller := wakingController(t, t.TempDir(), 0)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.NoProjectMemory = false
	requireNoError(t, store.SaveSession(session))
	met, err := store.MeetMissingTables(func() (bool, error) {
		target := newWakeTarget(t)
		target.deadBeforeStart.Store(true)
		target.failedBootJournal = &failedBootJournal{path: filepath.Join(t.TempDir(), core.RelayStateFile), marker: failedBootMarkerAbsent}
		executor := uploadingWakeTarget{target}
		admission := store.SessionAdmission(core.LatchRelaySession)
		defer admission.Release()
		saved := false
		err := controller.UnparkSession(t.Context(), &admission, core.LatchRelaySession, nil, func() { saved = true }, executor, prepareTestWake(t, &controller, t.Context(), executor), nil)
		return saved, err
	})
	requireNoError(t, err)
	for _, table := range []string{"worker_restart_intents", "environment_workers", "session_memory_keys", "session_restart_intents", "sessions"} {
		if !slices.Contains(met, table) {
			t.Errorf("the wake did not need %s", table)
		}
	}
}

// OpenCode's logins are in a database of its own. A wake that cannot read that
// one fails; waiting for this daemon's store would not help.
func TestAnUnreadableOpenCodeDatabaseIsNoStoreFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	controller := wakingController(t, root, 0)
	home := filepath.Join(root, "opencode")
	data, _ := core.HarnessKindOpenCode.NestedDataDir(home)
	requireNoError(t, os.MkdirAll(data, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(data, "opencode.db"), []byte(strings.Repeat("this is no database ", 100)), 0o600))
	controller.Config.Profiles["opencode"] = core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.LastProfile, session.HarnessKind = "opencode", core.HarnessKindOpenCode
	requireNoError(t, store.SaveSession(session))
	executor := newWakeTarget(t)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	err := controller.UnparkSession(t.Context(), &admission, core.LatchRelaySession, nil, nil, executor, prepareTestWake(t, &controller, t.Context(), executor), nil)
	if err == nil || !strings.Contains(err.Error(), "read OpenCode logins") || store.IsLocalFailure(err) {
		t.Fatalf("wake = %v; local store failure = %v, want OpenCode's own failure", err, store.IsLocalFailure(err))
	}
}

func TestWakeKeepsReadyWorkerPendingWhenActivationFails(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	c := wakingController(t, t.TempDir(), 0)
	db, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	// Activation consumes the intent only after the worker is ready.
	_, err = db.Exec(`CREATE TRIGGER fail_activation BEFORE DELETE ON worker_restart_intents
BEGIN SELECT abs(-9223372036854775808); END`)
	requireNoError(t, err)
	id := core.LatchRelaySession
	admission := store.SessionAdmission(id)
	defer admission.Release()
	executor := newWakeTarget(t)
	err = c.UnparkSession(t.Context(), &admission, id, nil, nil, executor, prepareTestWake(t, &c, t.Context(), executor), nil)
	if !store.IsLocalFailure(err) || !errors.Is(err, ErrWakeBootPending) {
		t.Errorf("wake = %v, local = %t, pending = %t, want both", err, store.IsLocalFailure(err), errors.Is(err, ErrWakeBootPending))
	}
	saved, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	intent, err := store.LoadWorkerRestart(id)
	requireNoError(t, err)
	if saved.State != core.SessionStateRunning || saved.LastError != nil || intent == nil {
		t.Errorf("want running with no error and a boot intent, got %v, %v, %+v", saved.State, saved.LastError, intent)
	}
}

// A wake whose failure is known ends with it even when its boot cannot be
// settled. Only one whose failure is still unknown keeps the store failure and
// the pending marker that lets shutdown hand it off.
func TestOnlyAWakeWithoutAKnownFailureIsLeftPendingForHandoff(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !subagentParkInChild(t, parkOnLocalBare) {
		return
	}
	installIsolatedWriter(t)
	c := wakingController(t, t.TempDir(), 0)
	id := core.LatchRelaySession
	backend, root, err := c.workerPlacement(t.Context(), id)
	requireNoError(t, err)
	db, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	unreadable := &store.LocalFailure{Cause: errors.New("disk I/O error")}
	connection := errors.New("connection failed")
	// Shutdown cancelled the readiness wait; that says nothing about the worker.
	cancelled := fmt.Errorf("wait for the woken worker: %w", context.Canceled)
	const (
		matching   = `{"launch_id":"this-launch","reason":"startup failed"}`
		stale      = `{"launch_id":"old","reason":"startup failed"}`
		missingDir = `{"launch_id":"this-launch","reason":"startup failed","harness_startup_failure":{"message":"workspace disappeared","kind":"working_directory_unavailable"}}`
		reason     = "the worker exited: startup failed"
	)
	for _, tc := range []struct {
		name, exit          string
		alive, hideSessions bool
		observe             error
		wantCause           string
	}{
		{"dead without exit", "", false, true, unreadable, ""},
		{"dead stale exit", stale, false, true, unreadable, ""},
		{"dead matching exit", matching, false, true, unreadable, reason},
		{"dead connection failure", matching, false, true, connection, connection.Error()},
		{"dead cancelled matching exit", matching, false, true, cancelled, reason},
		{"dead executor-cancelled matching exit", matching, false, true, core.OperationCancelled("operation cancelled while waiting for ACP runtime startup"), reason},
		{"alive without exit", "", true, false, unreadable, ""},
		{"alive matching exit", matching, true, false, unreadable, reason},
		{"alive missing directory", missingDir, true, true, unreadable, core.MjCommand("trace --session " + id)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, err := store.WorkerTestPermit(t.Context(), id, "unsettled wake")
			requireNoError(t, err)
			defer owner.Release()
			ctx := owner.ScopeBlocking(t.Context())
			boot := failedWakeBoot{ID: owner.OperationID()}
			target := c.State.Sessions.Index(id).Target
			requireNoError(t, store.BeginSessionUnpark(ctx, id, &store.WorkerRestartIntent{OperationID: boot.ID, Target: target}, nil, nil))
			defer func() {
				requireNoError(t, store.FailSessionUnpark(ctx, id, boot.ID, store.SessionUnparkFailureRetryable{Detail: "reset fixture"}))
			}()
			if tc.exit != "" {
				defer func() { requireNoError(t, os.Remove(filepath.Join(root, core.FencedWorkerExitFile))) }()
				exit := strings.ReplaceAll(tc.exit, "this-launch", boot.ID)
				requireNoError(t, os.WriteFile(filepath.Join(root, core.FencedWorkerExitFile), []byte(exit), 0600))
			}
			launch := worker.LaunchRecord{Revision: 1, OperationID: boot.ID, State: worker.LaunchPending}
			data, err := json.Marshal(launch)
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), data, 0600))
			executor := newFenceFixtureExecutor(t, fencedWakeExecutor{alive: tc.alive})
			executor.fence.launch.With(func(record *worker.LaunchRecord) { *record = launch })
			if tc.hideSessions {
				_, err = db.Exec("ALTER TABLE sessions RENAME TO hidden_sessions")
				requireNoError(t, err)
			}
			outcome, failure := c.settleFailedUnpark(ctx, owner, id, boot, tc.observe, executor, &backend, root)
			if tc.hideSessions {
				_, err = db.Exec("ALTER TABLE hidden_sessions RENAME TO sessions")
				requireNoError(t, err)
			}
			pending := tc.wantCause == ""
			if outcome != failedWakePending || failure == nil || store.IsLocalFailure(failure) != pending || errors.Is(failure, ErrWakeBootPending) != pending {
				t.Errorf("outcome %v, error %v, local %v, marker %v, want unsettled with local and marker %v", outcome, failure, store.IsLocalFailure(failure), errors.Is(failure, ErrWakeBootPending), pending)
			}
			if pending {
				if !errors.Is(failure, unreadable) {
					t.Errorf("lost original store failure: %v", failure)
				}
			} else if failure == nil || !strings.Contains(failure.Error(), tc.wantCause) || strings.Contains(failure.Error(), "workspace disappeared") || strings.Contains(failure.Error(), "could not record failed wake") != tc.hideSessions || core.CancellationOnlyError(failure) {
				t.Errorf("want %q with recording failure %v and no cancellation, got %v", tc.wantCause, tc.hideSessions, failure)
			}
			saved, err := store.ReadDurableSessionRecord(id)
			requireNoError(t, err)
			intent, err := store.LoadWorkerRestart(id)
			requireNoError(t, err)
			if saved.State != core.SessionStateRunning || saved.LastError != nil || intent == nil || intent.OperationID != boot.ID {
				t.Errorf("want running with boot and no last_error, got %v, %+v, %v", saved.State, intent, saved.LastError)
			}
		})
	}
}
