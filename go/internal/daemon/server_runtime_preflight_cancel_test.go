package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Run as git so the test can stall one checkout on every platform.
func init() {
	root := os.Getenv("MJ_TEST_PREFLIGHT_GATE")
	if root == "" {
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "-C" && os.Args[2] == root {
		if err := os.WriteFile(filepath.Join(root, "entered"), nil, 0600); err != nil {
			panic(err)
		}
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			if _, err := os.Stat(filepath.Join(root, "release")); err == nil {
				os.Exit(1)
			}
			time.Sleep(10 * time.Millisecond)
		}
		os.Exit(1)
	}
	cmd := exec.Command(os.Getenv("MJ_TEST_PREFLIGHT_GIT"), os.Args[1:]...)
	status, err := core.RunInherited(cmd)
	if err != nil {
		panic(err)
	}
	os.Exit(status.ExitCode())
}

func TestCancelNewPreflightGit(t *testing.T) {
	for _, phase := range []string{"requested", "configured"} {
		t.Run(phase, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			config.Targets["podman"] = core.TargetTemplateLocalPodman{}
			root, err := core.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			project := root
			if phase == "configured" {
				project = t.TempDir()
				store.TestGit(project, []string{"init", "--quiet"})
				config.ReplaceBundle("saved", core.ProjectBundle{PrimaryRepo: "saved", Repositories: []core.ProjectRepository{{ID: "saved", Local: &root}}})
			}
			var cancel atomic.Bool
			err = interruptBlockedGit(t, root, func() error {
				_, err := preflightNewRequest(config, client.NewSessionPreflightRequest{TargetID: "podman", ProjectDirectory: &project}, core.NewCancellableProcessExecutor(&cancel))
				return err
			}, func() { cancel.Store(true) })
			if !errors.Is(err, core.ErrOperationCancelled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
		})
	}
}

func interruptBlockedGit(t *testing.T, root string, run func() error, interrupt func()) error {
	t.Helper()
	originalPath := os.Getenv("PATH")
	defer t.Setenv("PATH", originalPath)
	defer t.Setenv("MJ_TEST_PREFLIGHT_GATE", "")
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyExecutable(exe, filepath.Join(bin, filepath.Base(git))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_PREFLIGHT_GATE", root)
	t.Setenv("MJ_TEST_PREFLIGHT_GIT", git)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	done := make(chan error, 1)
	go func() { done <- run(); close(done) }()
	defer func() {
		if !t.Failed() {
			return
		}
		if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Logf("operation returned during cleanup: %v", err)
		}
	}()
	timeout := time.After(15 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "entered")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("operation ended before blocked Git: %v", err)
		case <-timeout:
			t.Fatal("Git never entered")
		case <-time.After(10 * time.Millisecond):
		}
	}
	interrupt()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("operation still blocked in Git after cancellation")
		return nil
	}
}

func drainDuringGit(t *testing.T, root string, run func() error) error {
	t.Helper()
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	return interruptBlockedGit(t, root, run, func() {
		if labels := gate.ActiveLabels(); len(labels) != 0 {
			t.Errorf("Git discovery holds upgrade admission: %v", labels)
		}
		gate.BeginDraining()
	})
}

func assertPreflightHandoff(t *testing.T, err error) {
	t.Helper()
	if !isUpgradeHandoffRefusal(err) || err.Error() != core.UpgradeHandoffWaitingRefusal().Error() {
		t.Fatalf("PreflightNew outer error = %v, want upgrade handoff waiting refusal", err)
	}
}

func TestQueuedPreflightNewInterruptedByDrain(t *testing.T) {
	testQueuedPreflightNew(t, func(*testing.T, context.CancelFunc) {
		core.UpgradeGate().BeginDraining()
	}, assertPreflightHandoff)
}

func TestQueuedPreflightNewHandoffBeforeShutdown(t *testing.T) {
	testQueuedPreflightNew(t, func(t *testing.T, cancel context.CancelFunc) {
		// Shutdown can follow closure before the drain watcher runs.
		closed := core.UpgradeGate().TryClose()
		cancel()
		if !closed {
			t.Error("queued read-only preflight prevented gate closure")
		}
	}, assertPreflightHandoff)
}

func TestQueuedPreflightNewExplicitShutdown(t *testing.T) {
	testQueuedPreflightNew(t, func(t *testing.T, cancel context.CancelFunc) {
		cancel()
	}, func(t *testing.T, err error) {
		if isUpgradeHandoffRefusal(err) || !reflect.DeepEqual(err, viewerUnavailable()) {
			t.Fatalf("PreflightNew outer error = %v, want viewer unavailable", err)
		}
	})
}

func testQueuedPreflightNew(t *testing.T, interrupt func(*testing.T, context.CancelFunc), check func(*testing.T, error)) {
	t.Helper()
	// Keep the process gate's replacement notification channels inside
	// this test's subprocess. They belong to the synctest bubble.
	if !inIsolatedParkedTest(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		gate := core.UpgradeGate()
		gate.ExpireDrainForTest() // create the notification channel inside the bubble

		backend := &ApiBackend{exports: listingExports{}, preflightSlots: async.NewSemaphore(0)}
		shutdown, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := backend.PreflightNew(context.Background(), client.NewSessionPreflightRequest{}, false, nil, shutdown)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("preflight returned before interruption with no slot available: %v", err)
		default:
		}
		interrupt(t, cancel)
		synctest.Wait()
		select {
		case err := <-done:
			check(t, err)
		default:
			t.Fatal("queued preflight did not return after interruption")
		}
	})
}

func TestInFlightPreflightNewInterruptedByDrain(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	config.Targets["podman"] = core.TargetTemplateLocalPodman{}
	var exports listingExports
	exports.projection.Metadata.Config = core.NewSharedSnapshot(config)
	backend := &ApiBackend{exports: exports, preflightSlots: async.NewSemaphore(1)}
	request := client.NewSessionPreflightRequest{TargetID: "podman", ProjectDirectory: &project}
	err = drainDuringGit(t, project, func() error {
		_, err := backend.PreflightNew(t.Context(), request, false, nil, t.Context())
		// Wait for the blocking task to reap Git before restoring PATH.
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		slot, waitErr := backend.preflightSlots.Acquire(ctx)
		if waitErr != nil {
			return waitErr
		}
		slot.Release()
		return err
	})
	assertPreflightHandoff(t, err)
}

func TestDirectoryLaunchHandoffInterruptsGit(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	project, workspace, state := restoreFixture(t, func(*core.Config, string) {})
	before := restoreConfigContents(t)
	err := drainDuringGit(t, project, func() error {
		_, err := admitRestore(t, state, client.CreateSessionRequest{
			WorkspaceID: workspace, ProfileID: "codex", TargetTemplateID: "podman",
			Title: "directory", ProjectDirectory: &project, DirectoryLaunch: true,
		})
		return err
	})
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("expected handoff refusal, got %v", err)
	}
	assertNoRestoreRegistration(t, before)
}

// #2048: a create of a saved project reads its checkout's Git metadata before
// anything is written. A Git that never answers must stop with the create,
// whoever ends it, hold no upgrade admission, and leave nothing registered.
func TestCreateStopsABlockedGitMetadataReadWithoutPersisting(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	// Each cause has its own checkout, so no case sees another's gate files.
	causes := []string{"caller", "lifecycle", "handoff", "runtime"}
	roots := map[string]string{}
	for _, cause := range causes {
		root, err := core.Canonicalize(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		roots[cause] = root
	}
	_, workspace, state := restoreFixture(t, func(config *core.Config, _ string) {
		for cause, root := range roots {
			config.ReplaceBundle(cause, store.LocalBundle(root))
		}
	})
	before := restoreConfigContents(t)
	// Daemon shutdown stays cancelled, so its case is last.
	runtimeShutdown, stopRuntime := context.WithCancel(t.Context())
	defer stopRuntime()
	state.shutdown = runtimeShutdown
	for _, cause := range causes {
		ctx, cancelCaller := context.WithCancel(t.Context())
		defer cancelCaller()
		control := NewLifecycleControl()
		policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
		request := client.CreateSessionRequest{
			WorkspaceID: workspace, ProfileID: "codex", BundleID: cause, TargetTemplateID: "podman",
			Subagents: &policy, AdditionalMounts: []core.AdditionalMount{}, Title: cause,
		}
		run := func() error {
			if cause == "lifecycle" {
				_, _, _, err := state.StartCreateSessionControlled(ctx, request, control, nil, nil, false, core.ContainerSizeOverride{}, false)
				return err
			}
			_, err := state.startCreateSession(ctx, request)
			return err
		}
		var err error
		switch cause {
		case "caller":
			err = interruptBlockedGit(t, roots[cause], run, cancelCaller)
		case "lifecycle":
			err = interruptBlockedGit(t, roots[cause], run, func() { control.cancelForShutdown() })
		case "runtime":
			err = interruptBlockedGit(t, roots[cause], run, stopRuntime)
		case "handoff":
			err = drainDuringGit(t, roots[cause], run)
		}
		if cause == "handoff" && !isUpgradeHandoffRefusal(err) ||
			cause != "handoff" && !(errors.Is(err, core.ErrOperationCancelled) || errors.Is(err, context.Canceled)) {
			t.Fatalf("%s: the create ended with %v", cause, err)
		}
		if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
			t.Fatalf("%s: the stopped create still holds upgrade admission: %v", cause, labels)
		}
		assertNoRestoreRegistration(t, before)
		if intents, err := store.LoadSessionCreateIntents(); err != nil || len(intents) != 0 {
			t.Fatalf("%s: create intents %+v, %v", cause, intents, err)
		}
	}
}

// #2048: creating a bundle inspects its checkout before it writes anything.
// While Git blocks there, another config change must still finish, and a
// handoff must stop the inspection with a refusal and save no bundle. The
// request's own "bundle creation" admission stays held until it returns.
func TestCreateBundleFromSourcesBlockedInGitLetsConfigChangeFinishAndStopsOnHandoff(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	checkout, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, _, state := restoreFixture(t, func(*core.Config, string) {})

	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	admission, err := gate.EnterUnlessDraining("bundle creation")
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Release()

	var created controller.QuickBundleCreation
	var afterSave string
	err = interruptBlockedGit(t, checkout, func() error {
		var err error
		created, err = state.CreateBundleFromSources(t.Context(), []string{checkout}, false, nil)
		return err
	}, func() {
		saved := make(chan error, 1)
		go func() { saved <- state.SaveSidebarSize(t.Context(), core.PaneSizeMinimized) }()
		select {
		case err := <-saved:
			if err != nil {
				t.Errorf("config change during blocked Git failed: %v", err)
			}
		case <-time.After(daemonTestWait):
			// interruptBlockedGit releases Git on failure, which lets the
			// stuck save finish; join it then.
			t.Cleanup(func() {
				if err := <-saved; err != nil {
					t.Errorf("config change during cleanup: %v", err)
				}
			})
			t.Fatal("config change waited for the blocked checkout inspection")
		}
		if config, err := core.ConfigLoad(); err != nil || config.SidebarSize != core.PaneSizeMinimized {
			t.Fatalf("saved sidebar size %v, %v", config.SidebarSize, err)
		}
		afterSave = restoreConfigContents(t)
		if labels := gate.ActiveLabels(); !slices.Equal(labels, []string{"bundle creation"}) {
			t.Errorf("admissions during inspection = %v, want only the request's", labels)
		}
		gate.BeginDraining()
	})
	if !isUpgradeHandoffRefusal(err) {
		t.Fatalf("expected handoff refusal, got %v", err)
	}
	if created.BundleID != "" {
		t.Fatalf("refused creation returned %+v", created)
	}
	assertNoRestoreRegistration(t, afterSave)
}

type bundleExportsRefusingCreation struct {
	ExportRuntime
	calls atomic.Int32
}

func (e *bundleExportsRefusingCreation) CreateBundleFromSources(context.Context, []string, bool, *core.UpgradeWork) (controller.QuickBundleCreation, error) {
	e.calls.Add(1)
	return controller.QuickBundleCreation{}, errors.New("the bundle creation should not have started")
}

func TestCreateBundleClientDisconnectWhileQueuedForSlot(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		gate := core.UpgradeGate()
		gate.ExpireDrainForTest() // create the notification channel inside the bubble
		exports := &bundleExportsRefusingCreation{}
		backend := &ApiBackend{exports: exports, bundleSlots: async.NewSemaphore(1)}
		held, err := backend.bundleSlots.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// Frees the slot if an assertion below stops the test early, so a
		// task that stayed queued ends before the bubble does.
		defer held.Release()
		admission, err := gate.EnterUnlessDraining("bundle creation")
		if err != nil {
			t.Fatal(err)
		}
		defer admission.Release()

		ctx, disconnect := context.WithCancel(context.Background())
		defer disconnect()
		done := make(chan error, 1)
		go func() {
			_, err := backend.CreateBundle(ctx, "source", nil, false, admission)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("CreateBundle returned before the disconnect with no slot free: %v", err)
		default:
		}
		if labels := gate.ActiveLabels(); !slices.Equal(labels, []string{"bundle creation"}) {
			t.Fatalf("admissions while queued = %v, want only the request's", labels)
		}

		disconnect()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("CreateBundle outer error = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("queued CreateBundle did not return after the client disconnected")
		}
		if labels := gate.ActiveLabels(); len(labels) != 0 {
			t.Fatalf("the disconnected request still holds upgrade admission: %v", labels)
		}
		if !gate.IsOpen() || gate.IsDraining() {
			t.Fatal("the disconnect closed or drained the upgrade gate")
		}

		// A queued creation that outlived the disconnect would take this slot.
		held.Release()
		synctest.Wait()
		if exports.calls.Load() != 0 {
			t.Fatal("the disconnected request started its bundle creation when a slot freed")
		}
		if got := backend.bundleSlots.AvailablePermits(); got != 1 {
			t.Fatalf("available bundle slots = %d, want 1", got)
		}
	})
}

func TestCreateBundleClientDisconnectStopsBlockedGitInspection(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	checkout, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, _, state := restoreFixture(t, func(*core.Config, string) {})
	before := restoreConfigContents(t)
	gate := core.UpgradeGate()
	admission, err := gate.EnterUnlessDraining("bundle creation")
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Release()
	backend := &ApiBackend{exports: delegationExports{state}, bundleSlots: async.NewSemaphore(1)}

	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	err = interruptBlockedGit(t, checkout, func() error {
		_, err := backend.CreateBundle(ctx, checkout, nil, false, admission)
		return err
	}, disconnect)
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("the disconnected request still holds upgrade admission: %v", labels)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateBundle outer error = %v, want context.Canceled", err)
	}
	if !gate.IsOpen() || gate.IsDraining() {
		t.Fatal("the disconnect closed or drained the upgrade gate")
	}
	if got := backend.bundleSlots.AvailablePermits(); got != 1 {
		t.Fatalf("available bundle slots = %d, want 1", got)
	}
	assertNoRestoreRegistration(t, before)
}

// Hide the underlying cancel context so WithCancel registers through
// AfterFunc. prepareBeforeAdmission detaches its child after its last
// cancellation check, just before the save waits for configMutation.
type bundleInspectionContext struct {
	context.Context
	detached chan struct{}
}

func (c bundleInspectionContext) Value(any) any { return nil }

func (c bundleInspectionContext) AfterFunc(f func()) func() bool {
	stop := context.AfterFunc(c.Context, f)
	return func() bool {
		stopped := stop()
		close(c.detached)
		return stopped
	}
}

func TestCreateBundleClientDisconnectWhileWaitingForConfigMutation(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	_, _, state := restoreFixture(t, func(*core.Config, string) {})
	before := restoreConfigContents(t)
	clientCtx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	ctx := bundleInspectionContext{clientCtx, make(chan struct{})}
	done := make(chan error, 1)
	state.configMutation.Lock()
	go func() {
		_, err := state.CreateBundleFromSources(ctx, []string{"https://github.com/example/disconnected.git"}, true, nil)
		done <- err
	}()
	select {
	case <-ctx.detached:
	case <-time.After(daemonTestWait):
		t.Error("bundle inspection did not detach")
	}
	disconnect()
	state.configMutation.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("CreateBundleFromSources returned %v, want context.Canceled", err)
	}
	assertNoRestoreRegistration(t, before)
}
