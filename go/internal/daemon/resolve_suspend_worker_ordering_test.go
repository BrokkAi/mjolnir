//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// An older hel can accept resolve and still leave the
// trailing preflight uploading a worker under the checkout's idle barriers.
func TestResolveSuspendBlockersWorkerUpload(t *testing.T) {
	for _, mode := range []string{"old", "unsupported", "current", "busy", "refusal", "failure", "cancel", "stopped"} {
		t.Run(mode, func(t *testing.T) {
			if isolatedTestStore(t, daemonTestsModule) {
				checkResolveUpload(t, mode)
			}
		})
	}
}

func checkResolveUpload(t *testing.T, mode string) {
	const id, child = core.LatchRelaySession, "resolve-child"
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	read := func(name string) string { b, _ := os.ReadFile(path(name)); return string(b) }
	root := ".local/share/hel/workers/" + id
	installWorkerOrderingRemote(t, dir, root)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	t.Setenv("MJ_RESOLVE_MODE", mode)
	script := `#!/bin/sh
cd "$MJ_TEST_REMOTE" || exit 1
case "$2" in
build-id) echo x >> probes; echo BUILD;;
resolve-suspend-blockers|suspend-preflight)
cat >/dev/null
name=${0##*/}
echo "$2 ${name%.script}" >> calls
if [ "$2" = suspend-preflight ]; then
 echo '{"accepted_origins":{"project":null},"keep_dir_bytes":42}'
 exit 0
fi
if [ "$MJ_RESOLVE_MODE" = failure ]; then echo 'resolve broke' >&2; exit 1; fi
echo '{"cleared_hidden_paths":[],"moved_worktrees":[],"skipped_worktrees":[]}';;
*) exit 1;;
esac
exit 0
`
	current := strings.Replace(script, "BUILD", core.WorkerBuildID(), 1)
	pinWorkerWithPrefix(t, []byte(current))
	live := strings.Replace(script, "BUILD", "old", 1)
	if mode == "current" {
		live = current
	} else if mode == "unsupported" {
		live = strings.Replace(live, "cat >/dev/null", `echo "unrecognized subcommand 'resolve-suspend-blockers'" >&2; exit 2`, 1)
	}
	fencedMustNoError(t, "remove stale", os.Remove(path(root+"/hel")))
	core.InstallScriptOnlyFake(path(root), "hel", live)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	sessionState := core.SessionStateRunning
	if mode == "stopped" {
		sessionState = core.SessionStateStopped
	}
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, ctx, sessionState, false, func(s *core.SessionRecord, c *core.Config) {
		remote := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		c.Targets["remote"] = remote
		s.TargetTemplateID = "remote"
		s.ProjectDirectory = &dir
		s.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: ".local/share/hel/workspaces/" + id}
		runtime := core.TargetRuntimeSettingsFromTemplate(remote)
		s.TargetRuntime = &runtime
	})
	controller.WaitUntilTheActorServesAgain(ctx, handle)
	fencedMustNoError(t, "config", ctl.Config.Save())
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	relay := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")
	fencedMustNoError(t, "track barriers", os.WriteFile(filepath.Join(relay, "upgrade-goal-peer"), nil, 0600))
	barrier := func() bool {
		data, _ := os.ReadFile(filepath.Join(relay, "upgrade-requests.log"))
		return strings.Contains(string(data), "begin_checkpoint")
	}
	state := moveTestRuntime(t, ctl, channels.Control)
	if mode == "stopped" {
		// A regression must report an unexpected upload without blocking on the latch.
		fencedMustNoError(t, "release", os.WriteFile(path("upload.release"), []byte("go"), 0600))
		_, err := state.ResolveSuspendBlockers(ctx, id)
		const want = "Session must be running (idle) or parked to fix suspend blockers (current state: Stopped)."
		if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.Message() != want {
			t.Errorf("resolve = %v, want precondition %q", err, want)
		}
		if read("probes") != "" || read("upload") != "" || read("calls") != "" {
			t.Errorf("stopped session contacted worker: probes=%q uploads=%q calls=%q", read("probes"), read("upload"), read("calls"))
		}
		return
	}
	borrower := runtimeTestSession(child, ctl.State.Sessions.GetShared(id).WorkspaceID, core.SessionStateParked)
	if mode == "refusal" {
		borrower.State = core.SessionStateProvisioning
	}
	resumeRegisterSubagent(t, &borrower, runtimeTestSubagent(child, id), false)
	gate := state.sessionGate()
	request, disconnect := context.WithCancel(ctx)
	defer disconnect()
	done := make(chan error, 1)
	go func() {
		result, err := state.ResolveSuspendBlockers(request, id)
		if err == nil && (result.Preflight.KeepDirBytes != 42 || len(result.Preflight.AcceptedOrigins) != 1) {
			t.Errorf("missing trailing inventory: %+v", result.Preflight)
		}
		done <- err
	}()
	var held *core.ForegroundAdmission
	var err error
loop:
	for {
		select {
		case err = <-done:
			break loop
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
			if read("upload") == "" || read("upload.release") != "" {
				continue
			}
			if barrier() {
				t.Error("idle barrier before upload completed")
			}
			if labels := core.UpgradeActiveLabels(); strings.Contains(strings.Join(labels, ","), "resolve suspend blockers") {
				t.Errorf("upgrade admission during upload: %v", labels)
			}
			for _, sid := range []string{id, child} {
				if labels := gate.ForegroundReservationLabels(sid); len(labels) != 0 {
					t.Errorf("foreground %s during upload: %v", sid, labels)
				}
			}
			registration := state.borrowerRegistrationGate(id)
			if _, ok := registration.TryLock(); ok {
				registration.Unlock()
			} else {
				t.Error("borrower registration locked during upload")
			}
			if attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerObservation); refusal == nil {
				probe, stop := context.WithTimeout(ctx, time.Second)
				permit, e := store.WorkerPermitAcquire(probe, id, attempt)
				stop()
				attempt.Release()
				if e != nil {
					t.Error(e)
				} else {
					permit.Release()
				}
			} else {
				t.Errorf("worker observation refused during upload: %v", refusal)
			}
			// Never disconnect an already admitted mutation. It would keep
			// running after the caller returned and race fixture teardown.
			if mode == "cancel" && !barrier() {
				disconnect()
			}
			if mode == "busy" {
				held, _ = gate.TryEnterForeground(child, "busy borrower", core.LifecycleOriginPerson)
				if held != nil {
					defer held.Release()
				}
			}
			fencedMustNoError(t, "release", os.WriteFile(path("upload.release"), []byte("go"), 0600))
		}
	}
	want := map[string]string{"refusal": "Provisioning", "busy": "busy", "failure": "resolve broke", "cancel": "context canceled"}[mode]
	if (err != nil) != (want != "") || err != nil && !strings.Contains(errorChainText(err), want) {
		t.Errorf("resolve = %v, want %q", err, want)
	}
	if read("probes") != "x\n" {
		t.Errorf("want one build probe, got %q", read("probes"))
	}
	if want == "" && !barrier() {
		t.Error("no worker idle barrier")
	}
	if link, e := os.Readlink(path(root + "/hel")); e != nil || link != core.ScriptOnlyFakeDispatcher() || read(root+"/hel.script") != live {
		t.Error("live hel changed")
	}
	if files, e := filepath.Glob(path(root + "/hel.prepared-*")); e != nil || len(files) > 0 {
		t.Errorf("left staged worker %v: %v", files, e)
	}
	uploads := strings.Count(read("upload"), "x")
	calls := strings.Fields(read("calls"))
	if mode == "current" {
		if uploads != 0 || strings.Join(calls, " ") != "resolve-suspend-blockers hel suspend-preflight hel" {
			t.Errorf("current: uploads=%d calls=%v", uploads, calls)
		}
		return
	}
	if uploads != 1 {
		t.Errorf("uploads=%d want 1", uploads)
	}
	switch mode {
	case "busy", "refusal", "cancel":
		if len(calls) != 0 {
			t.Errorf("refused but ran %v", calls)
		}
	case "failure":
		if len(calls) != 2 || !strings.HasPrefix(calls[1], "hel.prepared-") {
			t.Errorf("failed worker: %v", calls)
		}
	default:
		if len(calls) != 4 || calls[0] != "resolve-suspend-blockers" || calls[2] != "suspend-preflight" || !strings.HasPrefix(calls[1], "hel.prepared-") || calls[1] != calls[3] {
			t.Errorf("want same staged worker, got %v", calls)
		}
	}
}
