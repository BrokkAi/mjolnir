// Port of the tests of mj-controller/src/controller/provisioning/tests.rs,
// lines 2550-2986.

package controller

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Answers every command with success, creating the directory a clone would.
// Like the real executor, it refuses to start a command once cancelled and
// stops a running one; it holds the cache cleanup's container listing until
// released.
type gitCacheGcExecutor struct {
	core.CommandExecutorDefaults
	mu             *sync.Mutex
	purposes       *[]string
	listingStarted *atomic.Bool
	releaseListing *atomic.Bool
	cancel         context.Context
}

func (e *gitCacheGcExecutor) CancellationRequested() bool { return e.cancel.Err() != nil }

func (e *gitCacheGcExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *gitCacheGcExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.cancel.Err() != nil
}

func (e *gitCacheGcExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *gitCacheGcExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *gitCacheGcExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *gitCacheGcExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *gitCacheGcExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if e.cancel.Err() != nil {
		return core.CommandOutput{}, errors.New("operation cancelled")
	}
	e.mu.Lock()
	*e.purposes = append(*e.purposes, command.Purpose)
	e.mu.Unlock()
	if command.Purpose == "find live container Git cache snapshots" {
		e.listingStarted.Store(true)
		for !e.releaseListing.Load() {
			if e.cancel.Err() != nil {
				return core.CommandOutput{}, errors.New("operation cancelled")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if command.Program == "git" && slices.Contains(command.Args, "clone") {
		if err := os.MkdirAll(command.Args[len(command.Args)-1], 0o700); err != nil {
			return core.CommandOutput{}, err
		}
	}
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

// The deferred cleanup is restartable background work: it holds no handoff
// admission, a handoff cancels it at once, and a handoff already draining
// does not start it.
func TestTheGitCacheCleanupHoldsNoAdmissionAndAHandoffCancelsIt(t *testing.T) {
	var mu sync.Mutex
	var purposes []string
	var listingStarted, releaseListing atomic.Bool
	executor := func(cancel context.Context) core.CommandExecutor {
		return &gitCacheGcExecutor{
			mu:             &mu,
			purposes:       &purposes,
			listingStarted: &listingStarted,
			releaseListing: &releaseListing,
			cancel:         cancel,
		}
	}
	recorded := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(purposes)
	}
	// This computer's cache is worked on in this process, under HOME.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	// The cleanup writes this once it has finished.
	marker := filepath.Join(home, ".cache", "mjolnir", "git", "last-gc")
	finished := func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}
	target := podmanTarget()
	bundle := core.ProjectBundleSpec{
		Primary: "app",
		Repositories: []core.RepositorySpec{{
			URL:           ctlStr("https://github.com/example/app.git"),
			PushURLs:      []string{},
			Destination:   "app",
			GitRef:        nil,
			Reference:     nil,
			HistoryCutoff: nil,
		}},
	}
	var mounts []core.AdditionalMount
	prepared, err := buildcache.Prepare(target, "session-12345678", &bundle, &mounts, nil, nil, nil, executor(context.Background()))
	requireNoError(t, err)
	if prepared == nil {
		t.Fatal("the fake host has Git")
	}
	if prepared.PendingGC == nil {
		t.Fatal("the preparation owes the cache a cleanup")
	}
	gc := *prepared.PendingGC
	waitForListing := func() {
		for !listingStarted.Load() {
			time.Sleep(5 * time.Millisecond)
		}
	}
	reset := func() {
		mu.Lock()
		purposes = nil
		mu.Unlock()
		listingStarted.Store(false)
		releaseListing.Store(false)
	}

	// Running to completion: holds no admission, so a handoff is not delayed.
	reset()
	gate := core.NewGate()
	task := deferGitCacheGc(gate, gc, executor)
	if task == nil {
		t.Fatal("an open gate")
	}
	waitForListing()
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("active labels = %v", labels)
	}
	releaseListing.Store(true)
	_, err = task.Join(t.Context())
	requireNoError(t, err)
	if got := recorded(); !slices.Contains(got, "find live container Git cache snapshots") || !finished() {
		t.Fatalf("the cleanup did not finish: %q", got)
	}
	requireNoError(t, os.Remove(marker))

	// A handoff cancels the running cleanup before it prunes,
	// whether it is waiting (draining) or has closed admission, and closing
	// is not held back by the cleanup.
	for _, closing := range []bool{false, true} {
		reset()
		gate := core.NewGate()
		task := deferGitCacheGc(gate, gc, executor)
		if task == nil {
			t.Fatal("an open gate")
		}
		waitForListing()
		if closing {
			if !gate.TryClose() {
				t.Fatal("the cleanup does not hold the handoff back")
			}
		} else {
			gate.BeginDraining()
		}
		_, err := task.Join(t.Context())
		requireNoError(t, err)
		want := []string{"find live container Git cache snapshots"}
		if got := recorded(); !slices.Equal(got, want) || finished() {
			t.Fatalf("the cancelled cleanup must not reach the prune: %q", got)
		}
	}

	// A handoff already draining does not start it at all.
	reset()
	gate = core.NewGate()
	gate.BeginDraining()
	if deferGitCacheGc(gate, gc, executor) != nil {
		t.Fatal("a draining gate must not start the cleanup")
	}
	if got := recorded(); len(got) != 0 {
		t.Fatalf("purposes = %q", got)
	}
}

// A held real Git checkout overlaps file staging. Harness preflight waits for
// the published checkout, and a preflight failure rolls back after both lanes.
//
// Hard-won: 8a928a08b: harness preflight inspected an unfinished checkout.
func TestManagedCheckoutOverlapsPayloadAndFinishesBeforeFailedLaunchCleanup(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_CHECKOUT_PAYLOAD_OVERLAP"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).
			Env("MJ_INSTANCE", "checkout-payload-overlap").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}) {
		return
	}
	installIsolatedWriter(t)
	source := CommittedRepository(t)
	root, err := core.EvalSymlinks(source)
	requireNoError(t, err)
	home := filepath.Join(core.CurrentDataLayout().Root(), "codex-home")
	requireNoError(t, os.MkdirAll(home, 0o777))
	config := core.DefaultConfig()
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = loggedInCodexProfile(t, home)
	requireNoError(t, config.Save())
	record := RawSessionOn("localhost", root)
	record.State = core.SessionStateProvisioning
	record.Target = nil
	record.NativeSessionID = nil
	createManagedWorktree := true
	record.CreateManagedWorktree = &createManagedWorktree
	record.NoProjectMemory = true
	requireNoError(t, store.SaveSession(&record))
	controller, err := ControllerLoad()
	requireNoError(t, err)

	started := make(chan struct{}, 1)
	staged := make(chan struct{}, 1)
	executor := &overlapExecutor{
		checkoutStarted:    started,
		awaitCheckout:      started,
		preparationStarted: staged,
		awaitPreparation:   staged,
		checkout:           filepath.Join(root, ".mj", "clones", record.ID),
	}
	skipWhenUnported(t, func() {
		err := store.WorkerTestScopeAsync(t.Context(), record.ID, func(ctx context.Context) error {
			return controller.RunCreate(
				ctx,
				record.ID,
				executor,
				false,
				false,
				func() error { panic("failed setup cannot commit") },
				func() bool { return false },
			)
		})
		if err == nil || !strings.Contains(alternateErrorText(err), "injected harness preflight failure") {
			t.Fatalf("error = %v", err)
		}
		if !executor.checkoutFinished.Load() {
			t.Fatal("the checkout must finish before the failed launch is cleaned up")
		}
		reloaded, err := ControllerLoad()
		requireNoError(t, err)
		if state := reloaded.State.Sessions.GetShared(record.ID).State; state != core.SessionStateError {
			t.Fatalf("state = %v, want Error", state)
		}
		checkout := filepath.Join(root, ".mj", "clones", record.ID)
		if _, err := os.Stat(checkout); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rollback must remove the completed checkout: %v", err)
		}
		if _, err := os.Stat(checkout + ".provisioning"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the provisioning marker remains: %v", err)
		}
		if info, err := os.Stat(filepath.Join(root, "nested", "file.txt")); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("source remains intact: %v", err)
		}
	})
}

// overlapExecutor holds the checkout and the worker file staging until each
// has seen the other start, so the two lanes are proven to overlap; a
// harness preflight that runs before the checkout finished fails the test.
type overlapExecutor struct {
	core.CommandExecutorDefaults
	checkoutStarted    chan struct{}
	awaitCheckout      chan struct{}
	preparationStarted chan struct{}
	awaitPreparation   chan struct{}
	checkoutFinished   atomic.Bool
	checkout           string
}

func (e *overlapExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *overlapExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *overlapExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *overlapExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *overlapExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *overlapExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *overlapExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return core.ProcessExecutor{}.ExecuteWithStdin(command, input)
}

func (e *overlapExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	const bound = 20 * time.Second
	switch command.Purpose {
	case "select managed clone starting branch":
		e.checkoutStarted <- struct{}{}
		select {
		case <-e.awaitPreparation:
		case <-time.After(bound):
			return core.CommandOutput{}, errors.New("worker file staging did not overlap checkout: timed out waiting on channel")
		}
		result, err := core.ProcessExecutor{}.Execute(command)
		e.checkoutFinished.Store(true)
		return result, err
	case "install local worker ownership marker":
		select {
		case <-e.awaitCheckout:
		case <-time.After(bound):
			return core.CommandOutput{}, errors.New("checkout did not overlap worker file staging: timed out waiting on channel")
		}
		e.preparationStarted <- struct{}{}
		return core.ProcessExecutor{}.Execute(command)
	case "prepare exact managed harness before worker startup":
		if info, err := os.Stat(e.checkout); err != nil || !info.IsDir() {
			panic("harness preflight needs the published checkout")
		}
		if !e.checkoutFinished.Load() {
			panic("harness preflight ran before the checkout finished")
		}
		return core.CommandOutput{}, errors.New("injected harness preflight failure")
	case "start detached Mjolnir worker":
		panic("a failed setup must not start a worker")
	}
	return core.ProcessExecutor{}.Execute(command)
}

func TestProvisioningPermissionChangesRespectTargetOwnership(t *testing.T) {
	const child = "MJ_PROVISION_PERMISSION_CHANGE_TEST"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).Env("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	}) {
		return
	}
	installIsolatedWriter(t)
	for _, container := range []bool{false, true} {
		config := sshDockerRegistrationConfig(t)
		if !container {
			template, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"ssh-bare","host":"builder","permissions":"yolo"}`))
			requireNoError(t, err)
			config.Targets["docker"] = template
		}
		session := store.CheckpointTestSession(provisionedSession)
		session.State = core.SessionStateProvisioning
		session.TargetTemplateID = "docker"
		session.LastProfile = "codex"
		session.Target = nil
		runtime := core.TargetRuntimeSettingsFromTemplateWithGuardian(config.Targets["docker"], config.Guardian)
		session.TargetRuntime = &runtime
		if container {
			config.Guardian.ContainerPermissions = core.PermissionModeGuardian
		} else {
			template, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"ssh-bare","host":"builder","permissions":"guardian"}`))
			requireNoError(t, err)
			config.Targets["docker"] = template
		}
		requireNoError(t, store.SaveSession(&session))
		state := core.NewStateState()
		state.EnvironmentOwners.Insert(session.ID, session.ID)
		state.Sessions.Insert(session.ID, session)
		controller := &Controller{Config: config, State: state}
		executor := provRecordingExecutorFailing("verify SSH connectivity")
		skipWhenUnported(t, func() {
			err := store.WorkerTestScopeAsync(t.Context(), provisionedSession, func(ctx context.Context) error {
				return controller.provisionSessionWithFailureDisposition(
					ctx,
					provisionedSession,
					executor,
					nil,
					provisioningFailureDispositionPreserve,
					repositorySeedRestore{value: nil},
				)
			})
			if err == nil {
				t.Fatal("provisioning must fail")
			}
			detail := alternateErrorText(err)
			if container {
				if strings.Contains(strings.ToLower(detail), "target access settings changed") {
					t.Fatalf("%s", detail)
				}
			} else if !strings.Contains(strings.ToLower(detail), "target access settings changed before provisioning") {
				t.Fatalf("%s", detail)
			}
		})
	}
}

func TestFailedStartupClearsPriorLifecycleFailureKind(t *testing.T) {
	state := core.NewStateState()
	session := store.CheckpointTestSession("startup-failure-kind")
	session.SetLastFailure(core.SessionFailureDestruction, "worker bootstrap failed: cause")
	state.Sessions.Insert(session.ID, session)
	applyFailedStartup(&state, session.ID, "", "worker bootstrap failed: cause")
	current := state.Sessions.GetShared(session.ID)
	if current.FailureKind() != "" || current.LastFailure != nil {
		t.Fatalf("raw startup failure retained kind: %+v", current.LastFailure)
	}
	if _, public := current.PublicError(); public {
		t.Fatal("raw startup failure became a public lifecycle failure")
	}
}

// A create that no step needs a GitHub token for must not look one up, so a
// credential provider that fails (here a session token path naming a
// directory) cannot fail it, with or without --no-github-credentials. The
// daemon's own provisioning still takes the token when a clone needs it.
func TestACreateOnAPlainDirectoryNeverLooksUpAGithubToken(t *testing.T) {
	const child = "MJ_TEST_PLAIN_DIRECTORY_CREATE_NO_TOKEN_LOOKUP"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).
			Env("MJ_INSTANCE", "plain-directory-no-token").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}) {
		return
	}
	installIsolatedWriter(t)
	home := filepath.Join(core.CurrentDataLayout().Root(), "codex-home")
	requireNoError(t, os.MkdirAll(home, 0o777))
	config := core.DefaultConfig()
	config.Targets["ssh-bare"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder"}, Permissions: core.PermissionModeYolo, WorkspacePrefix: "/srv"}
	config.Profiles["codex"] = loggedInCodexProfile(t, home)
	unreadable := t.TempDir()
	config.Github.SessionTokenPath = &unreadable
	requireNoError(t, config.Save())
	for _, noGithubCredentials := range []bool{true, false} {
		record := RawSessionOn("ssh-bare", "/srv/plain")
		record.State = core.SessionStateProvisioning
		record.Target = nil
		record.NativeSessionID = nil
		record.NoGithubCredentials = noGithubCredentials
		// Use the directory in place. A managed checkout would require Git.
		record.CreateManagedWorktree = new(false)
		record.NoProjectMemory = true
		requireNoError(t, store.SaveSession(&record))
		controller, err := ControllerLoad()
		requireNoError(t, err)
		err = store.WorkerTestScopeAsync(t.Context(), record.ID, func(ctx context.Context) error {
			_, err := controller.prepareOwnedCreate(ctx, record.ID, &tokenPlacementExecutor{}, false, false)
			return err
		})
		if err != nil {
			t.Fatalf("no_github_credentials=%v: the create failed: %s", noGithubCredentials, alternateErrorText(err))
		}
	}
}
