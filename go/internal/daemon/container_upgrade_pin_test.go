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
    "untag "*) rm pin ;;
    *) echo "no such container" >&2; exit 1 ;;
esac
`

// Hard-won: #2499: ending an upgrade outside its own lifecycle left its
// temporary image tag on the host. The recorded upgrade is what remembers the
// tag, so it stays until the tag was tried, and neither startup nor another
// operation on the session gets ahead of that.
func TestEveryEndOfAContainerUpgradeReleasesItsImageTag(t *testing.T) {
	for _, mode := range []string{"cancelled", "cancelled-stalled", "cancelled-unreachable", "restarted", "restarted-stalled", "superseded", "destroyed"} {
		t.Run(mode, func(t *testing.T) { checkContainerUpgradeImageTag(t, mode) })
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
	must(os.WriteFile(path("pin"), nil, 0600))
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
	if how == "superseded" {
		session.State = core.SessionStateParked
	}
	must(store.SaveSession(&session))
	plan := targets.ContainerUpgradeTestPlan(id)
	plan.ImagePinReserved = true
	state := testRuntimeState(t)
	insertTestSession(state, session)
	recorded := func() bool {
		t.Helper()
		saved, err := store.LoadSessionRestart(id)
		must(err)
		return saved != nil
	}
	begin := func() {
		t.Helper()
		_, err := store.BeginContainerUpgrade(id, operation, new(atomic.Bool), plan, nil)
		must(err)
	}
	next := func(kind lifecycleKind) lifecycleWatch {
		t.Helper()
		result, err := state.startOrJoinLifecycle(ctx, id, kind,
			func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				if recorded() || exists("pin") {
					t.Error("the next operation ran before the upgrade ended")
				}
				return daemonLifecycleResultDone{}, nil
			})
		must(err)
		return result
	}

	ended := make(chan error, 1)
	switch how {
	case "cancelled":
		// The upgrade failed before its commit, and its owner has ended.
		failed, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindUpgradeContainer,
			func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				begin()
				if err := state.bindRestartIntent(id, operation); err != nil {
					return nil, err
				}
				return nil, errors.New("the new image failed its check")
			})
		must(err)
		if _, err := runtimeStateWaitLifecycleResult(ctx, failed); err == nil {
			t.Fatal("the failed upgrade reported success")
		}
		state.removeCompletedLifecycle(failed)
		go func() { ended <- state.CancelContainerUpgrade(ctx, id) }()
	case "restarted", "superseded":
		// The last daemon stopped before it finished the cancel.
		begin()
		must(store.RequestSessionRestartCancel(id, operation))
		intents, err := store.LoadSessionRestarts()
		must(err)
		_, err = state.recoverRestarts(ctx, intents)
		must(err)
		ended <- nil
	case "destroyed":
		// No lifecycle of this daemon knows of the upgrade.
		begin()
		_, err := runtimeStateWaitLifecycleResult(ctx, next(lifecycleKindDestroyStopped))
		ended <- err
	}
	if stalled {
		startupTestWaitUntil(t, daemonTestWait, "the engine", func() bool { return exists("inspected") })
		if !recorded() {
			t.Fatal("a daemon that stops now forgets the tag")
		}
		waiting := make(chan lifecycleWatch, 1)
		go func() { waiting <- next(lifecycleKindSuspend) }()
		select {
		case <-waiting:
			t.Fatal("another operation started over the stalled engine")
		case <-time.After(100 * time.Millisecond):
		}
		must(os.Remove(path("stall")))
		_, err := runtimeStateWaitLifecycleResult(ctx, <-waiting)
		must(err)
	}
	must(<-ended)
	unreachable := engine == "unreachable"
	startupTestWaitUntil(t, daemonTestWait, "the end of the upgrade", func() bool {
		return !recorded() && !fencedLifecycleRunning(state, id) && exists("pin") == unreachable
	})
	if notices := strings.Join(resumeNoticeTexts(state), "\n"); strings.Contains(notices, "temporary image reference") != unreachable {
		t.Errorf("notices: %q", notices)
	}
	if verdict := state.ActiveLifecycles(); len(verdict) != 0 {
		t.Errorf("active lifecycles = %+v, want none", verdict)
	}
}
