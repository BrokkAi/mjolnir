//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// pinTestEngine stands in for Podman on a host that holds one upgrade's
// temporary image tag, the file "pin".
const pinTestEngine = `#!/bin/sh
cd "${0%/*}" || exit 1
printf '%s\n' "$*" >>log
case "$*" in
    "image inspect "*)
        touch inspected
        while [ -f stall ]; do sleep .02; done
        if [ -f unreachable ]; then echo "connection refused" >&2; exit 125; fi
        if [ ! -f pin ]; then echo "image not known" >&2; exit 125; fi
        echo sha256:target ;;
    "container inspect "*)
        [ -f backup ] || { echo "no such container" >&2; exit 1; }
        case "$3" in
            *-upgrade-upgrade-test|source-container) id=source-container ;;
            *) [ ! -f renamed ] || { echo "no such container" >&2; exit 1; }
               id=replacement ;;
        esac
        echo '[{"Id":"'"$id"'","Name":"fixture","Image":"sha256:image","Mounts":[],"HostConfig":{},"State":{"Status":"exited","Running":false},"Config":{"Image":"fixture","Labels":{"dev.mj.managed":"true","dev.mj.session":"session-1","dev.mj.container-upgrade":"upgrade-test"}}}]' ;;
    "rm source-container")
        if [ -f stuck ]; then echo "container is in use" >&2; exit 125; fi
        rm backup ;;
    "untag "*) rm pin ;;
    "container ls "*|"volume ls "*|"rm --force "*|info*) ;;
    *) echo "no such container" >&2; exit 1 ;;
esac
`

// Hard-won: #2499: ending an upgrade outside its own lifecycle left its
// temporary image tag on the host. The recorded upgrade is what remembers the
// tag, so it stays until the tag was tried, and neither startup nor another
// operation on the session gets ahead of that.
func TestEveryEndOfAContainerUpgradeReleasesItsImageTag(t *testing.T) {
	for _, mode := range []string{"cancelled", "cancelled-stalled", "cancelled-unreachable", "restarted", "restarted-stalled",
		"parked", "parked-stalled", "committed", "suspending", "stopped-stalled", "destroyed"} {
		t.Run(mode, func(t *testing.T) { checkContainerUpgradeImageTag(t, mode) })
	}
}

func TestContainerUpgradeDestroyPreemption(t *testing.T) {
	for _, mode := range []string{"destroy", "child", "stuck", "unreserved", "timeout"} {
		t.Run(mode, func(t *testing.T) { checkContainerUpgradeImageTag(t, "preempt-"+mode) })
	}
}

func checkContainerUpgradeImageTag(t *testing.T, mode string) {
	if !startupPromptTestStore(t) {
		return
	}
	const id, operation = "session-1", "upgrade-test"
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	exists := func(name string) bool { _, err := os.Stat(path(name)); return err == nil }
	must(os.WriteFile(path("podman"), []byte(pinTestEngine), 0700))
	if mode != "preempt-unreserved" {
		must(os.WriteFile(path("pin"), nil, 0600))
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	how, engine, _ := strings.Cut(mode, "-")
	stalled := engine == "stalled"
	if stalled {
		must(os.WriteFile(path("stall"), nil, 0600))
		defer func() { _ = os.Remove(path("stall")) }()
	}
	if engine == "unreachable" {
		must(os.WriteFile(path("unreachable"), nil, 0600))
	}

	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	switch how {
	case "parked", "committed":
		session.State = core.SessionStateParked
	case "suspending":
		session.State = core.SessionStateDestroying
	case "stopped":
		// The suspend that ended the session left its container to a cleanup.
		loaded := controller.StoppedPodmanCleanupController(id)
		checkpoint := controller.WriteNetworkCheckpointArchive(dir, id, 7)
		loaded.State.Sessions.GetMut(id).Checkpoint = &checkpoint
		must(loaded.Config.Save())
		session = *loaded.State.Sessions.GetShared(id)
	}
	must(store.SaveSession(&session))
	if how == "suspending" {
		_, err := store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
		must(err)
		must(store.RecordSuspendGeneration(id, 1, false))
	}
	plan := targets.ContainerUpgradeTestPlan(id)
	plan.ImagePinReserved = mode != "preempt-unreserved"
	state := testRuntimeState(t)
	insertTestSession(state, session)
	// These three also run off the test's goroutine, so they return what fails.
	recorded := func() (bool, error) {
		saved, err := store.LoadSessionRestart(id)
		return saved != nil, err
	}
	begin := func() error {
		_, err := store.BeginContainerUpgrade(id, operation, new(atomic.Bool), plan, nil)
		return err
	}
	next := func(kind lifecycleKind) (lifecycleWatch, error) {
		return state.admitLifecycle(ctx, id, kind, lifecycleStartRequest("", nil, nil),
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				if upgrading, err := recorded(); err != nil {
					return nil, err
				} else if upgrading || exists("pin") {
					return nil, errors.New("the next operation ran before the upgrade ended")
				}
				return daemonLifecycleResultDone{}, nil
			})
	}

	ended := make(chan error, 1)
	switch how {
	case "preempt":
		started := make(chan LifecycleControl, 1)
		finish := make(chan struct{})
		upgrade, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindUpgradeContainer,
			func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				started <- control
				select {
				case <-finish:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return nil, errors.New("upgrade interrupted")
			})
		must(err)
		control := <-started
		must(begin())
		must(state.bindRestartIntent(id, operation))
		if plan.ImagePinReserved {
			if !control.GrantCommit() {
				t.Fatal("commit refused")
			}
			result, err := store.TryCommitContainerUpgrade(id, operation, nil)
			must(err)
			if _, ok := result.(store.ContainerUpgradeCommitCommitted); !ok {
				t.Fatalf("commit = %#v", result)
			}
			// The source was renamed but no replacement was installed.
			must(os.WriteFile(path("backup"), nil, 0600))
			must(os.WriteFile(path("renamed"), nil, 0600))
		}
		if engine == "timeout" {
			state.forceDestroyPreemptTimeout = 200 * time.Millisecond
			_, err := next(lifecycleKindForceDestroy)
			close(finish)
			_, _ = runtimeStateWaitLifecycleResult(ctx, upgrade)
			if err == nil || !strings.Contains(err.Error(), "can no longer be cancelled") {
				t.Fatalf("preemption error = %v", err)
			}
			saved, err := recorded()
			must(err)
			if !saved || !exists("backup") || !exists("pin") {
				t.Fatal("timed out destroy lost the upgrade")
			}
			return
		}
		kind := lifecycleKindForceDestroy
		if engine == "child" || engine == "stuck" {
			kind = lifecycleKindStopSubagent
		}
		if engine == "stuck" {
			must(os.WriteFile(path("stuck"), nil, 0600))
		}
		go func() {
			destroy, err := next(kind)
			if err == nil {
				_, err = runtimeStateWaitLifecycleResult(ctx, destroy)
			}
			ended <- err
		}()
		startupTestWaitUntil(t, daemonTestWait, "destroy to preempt", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycleIntents[id]) > 0 })
		})
		close(finish)
		upgrade.Close()
		if engine == "stuck" {
			// A child's stop requires its cleanup, so it fails and keeps the
			// record that names the backup for the retry.
			if err := <-ended; err == nil {
				t.Fatal("the child's stop ignored the backup it could not remove")
			}
			saved, err := recorded()
			must(err)
			if !saved || !exists("backup") {
				t.Fatal("the failed child stop forgot the backup")
			}
			return
		}
	case "cancelled":
		// The upgrade failed before its commit, and its owner has ended.
		const failure = "the new image failed its check"
		failed, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindUpgradeContainer,
			func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				if err := begin(); err != nil {
					return nil, err
				}
				if err := state.bindRestartIntent(id, operation); err != nil {
					return nil, err
				}
				return nil, errors.New(failure)
			})
		must(err)
		if _, err := runtimeStateWaitLifecycleResult(ctx, failed); err == nil || !strings.Contains(err.Error(), failure) {
			t.Fatalf("the failed upgrade ended with %v", err)
		}
		state.removeCompletedLifecycle(failed)
		go func() { ended <- state.CancelContainerUpgrade(ctx, id) }()
	case "restarted", "parked", "committed", "suspending", "stopped":
		// The last daemon stopped before it finished the cancel, or a later
		// operation on the session left the upgrade behind.
		must(begin())
		switch how {
		case "restarted":
			must(store.RequestSessionRestartCancel(id, operation))
		case "committed":
			must(os.WriteFile(path("backup"), nil, 0600))
			outcome, err := store.TryCommitContainerUpgrade(id, operation, nil)
			must(err)
			if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
				t.Fatalf("commit = %#v", outcome)
			}
		}
		intents, err := store.LoadSessionRestarts()
		must(err)
		_, err = state.recoverRestarts(ctx, intents)
		must(err)
		state.resumeRetainedCleanups(ctx)
		ended <- nil
	case "destroyed":
		// No lifecycle of this daemon knows of the upgrade.
		must(begin())
		destroy, err := next(lifecycleKindDestroyStopped)
		must(err)
		_, err = runtimeStateWaitLifecycleResult(ctx, destroy)
		ended <- err
	}
	if stalled {
		startupTestWaitUntil(t, daemonTestWait, "the engine", func() bool { return exists("inspected") })
		upgrading, err := recorded()
		must(err)
		if !upgrading {
			t.Fatal("a daemon that stops now forgets the tag")
		}
		if how == "stopped" {
			must(os.Remove(path("stall")))
		} else {
			type started struct {
				watch lifecycleWatch
				err   error
			}
			waiting := make(chan started, 1)
			go func() {
				watch, err := next(lifecycleKindSuspend)
				waiting <- started{watch, err}
			}()
			select {
			case early := <-waiting:
				t.Fatalf("another operation did not wait for the stalled engine: %v", early.err)
			case <-time.After(100 * time.Millisecond):
			}
			must(os.Remove(path("stall")))
			suspend := <-waiting
			must(suspend.err)
			_, err := runtimeStateWaitLifecycleResult(ctx, suspend.watch)
			must(err)
		}
	}
	must(<-ended)
	if engine == "unreserved" && exists("log") {
		t.Error("unreserved upgrade contacted host")
	}
	unreachable := engine == "unreachable"
	startupTestWaitUntil(t, daemonTestWait, "the end of the upgrade", func() bool {
		upgrading, err := recorded()
		must(err)
		return !upgrading && !fencedLifecycleRunning(state, id) && exists("pin") == unreachable
	})
	if how == "stopped" {
		startupTestWaitUntil(t, daemonTestWait, "the cleanup that waited for the upgrade", func() bool {
			record := resumeDurableRecord(t, id)
			return record != nil && record.Target == nil && !fencedLifecycleRunning(state, id)
		})
	}
	if how == "suspending" {
		if generation, err := store.LoadSuspendGeneration(id); err != nil || generation == nil {
			t.Errorf("the interrupted suspend lost its saved generation: %v, %v", generation, err)
		}
	}
	if exists("backup") {
		t.Error("backup survived committed upgrade cleanup")
	}
	notices := strings.Join(resumeNoticeTexts(state), "\n")
	for _, failure := range []string{"what the upgrade left on the host", "could not"} {
		if strings.Contains(notices, failure) != unreachable {
			t.Errorf("notices: %q", notices)
		}
	}
	if verdict := state.ActiveLifecycles(); len(verdict) != 0 {
		t.Errorf("active lifecycles = %+v, want none", verdict)
	}
}
