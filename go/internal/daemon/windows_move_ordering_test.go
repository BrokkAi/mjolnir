//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsInPlaceMoveKeepsAcceptedConfig(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = core.LatchRelaySession
	ctx := t.Context()
	dir := t.TempDir()
	t.Chdir(dir)
	ctl, s := sshRecordedSource(t, dir)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	ctl.Config.Targets["remote"] = win
	moveSessionMust(t, ctl.Config.Save())
	runtime := core.TargetRuntimeSettingsFromTemplate(win)
	s.TargetRuntime = &runtime
	s.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: "workspace/" + id}
	s.NoProjectMemory = false
	s.ProjectDirectory = new(`C:\work\repo`)
	fencedSaveSession(t, s)
	op := controller.InPlaceOperation(&ctl, controller.InPlaceDestinationProfile)
	op.Phase = core.MovePhaseCapturing
	root := filepath.Join(dir, id)
	moveSessionMust(t, os.MkdirAll(root, 0700))
	launch := fmt.Sprintf(`{"session_id":%q,"harness":"codex","bridge_command":"false","bridge_args":[],"harness_home":%q,"environment":{},"cwd":"workspace","execution_policy":true}`, id, filepath.Join(root, "profile"))
	moveSessionMust(t, os.WriteFile(filepath.Join(root, "launch.json"), []byte(launch), 0600))
	relay := worker.SeedSourceRelay(root)
	worker.SeedInPlaceHold(relay, op.OperationID, false)
	snap, err := worker.ReadRelaySnapshot(relay)
	moveSessionMust(t, err)
	op.InPlaceState.FenceDispatch(*snap.OperationalState().StoreID)
	fencedSaveMove(t, &op)
	source := filepath.Join(dir, "hel.exe")
	moveSessionMust(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	// Deliver the Windows reload candidate to the local relay's worker root.
	t.Setenv("MJ_MOVE_ROOT", root)
	t.Setenv("MJ_MOVE_MISSING", string(targets.AppendSuspendProbe(nil, "worker-exit.json", nil, 44)))
	installWindowsOrderingSSH(t, dir, `#!/bin/sh
set -e
echo MJOLNIR-SSH-SESSION-STARTED
for command do :; done
case "$*" in *-oBatchMode=yes*) echo "used edited SSH settings" >&2; exit 1;; esac
case "$command" in
 *PROCESSOR_ARCHITECTURE*) echo AMD64; exit 0;;
 *where.exe*) echo home-entered; exit 1;;
 *worker-exit.json*) printf "%s" "$MJ_MOVE_MISSING";;
 *windows-memory-seed*) cat > "$MJ_MOVE_ROOT/seed";;
 *reload-candidates*)
   path=$(printf '%s' "$command" | tr '\\' '/' | sed 's|.*/reload-candidates/||;s|".*||')
   dst="$MJ_MOVE_ROOT/reload-candidates/$path"
   case "$path" in */*) ;; *) exit 0;; esac
   mkdir -p "$(dirname "$dst")/profile"
   case "$dst" in
    */manifest.json) sed "s|\"target_profile_home\": *\"[^\"]*\"|\"target_profile_home\":\"$MJ_MOVE_ROOT/profile\"|" > "$dst";;
    */profile) cat >/dev/null;;
    *) cat > "$dst";;
   esac;;
esac
printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2
`)
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	channels := controller.StartSourceRelayManager(ctx, relay)
	defer sessionruntime.WaitForRelayProxiesForTest(t)
	defer func() { moveSessionMust(t, channels.Shutdown.Shutdown(ctx)) }()
	state := moveTestRuntime(t, ctl, channels.Control)
	watch, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindMove, func(_ context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		// Edit the target after acceptance, before the lifecycle prepares the helper.
		request := state.moveWorker(&ctl, id, op.OperationID, control, nil, func() {}).Request
		edited := core.DeepClone(ctl.Config)
		win.SSH.ExtraArgs = []string{"-oBatchMode=yes"}
		edited.Targets["remote"] = win
		if err := edited.Save(); err != nil {
			return nil, err
		}
		return nil, request
	})
	moveSessionMust(t, err)
	result, err := runtimeStateWaitLifecycleResult(ctx, watch)
	moveSessionMust(t, err)
	out := result.(daemonLifecycleResultMove).value
	if out.Error != nil {
		t.Error(*out.Error)
	}
	if out.Outcome != "completed" || movesLoadSession(t, id).LastProfile != controller.InPlaceDestinationProfile {
		t.Fatalf("Move settled as %+v", out)
	}
	moveSessionMustRead(t, filepath.Join(root, "seed"))

	// A fresh controller would have prepared the helper with different SSH options.
	fresh, err := controller.ControllerLoad()
	moveSessionMust(t, err)
	backend, err := targets.BackendLocator(s.Target, s, &fresh.Config)
	moveSessionMust(t, err)
	if !slices.Contains(backend.SSH.SSHArgs, "-oBatchMode=yes") {
		t.Fatalf("edited SSH options missing from fresh placement: %+v", backend.SSH)
	}
}
