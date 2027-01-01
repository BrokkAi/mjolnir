//go:build unix

package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A full disk must be recognised on a host that does not use English (#2578).
func TestMoveOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	// The key belongs to the host, whatever the session there runs in.
	for name, destination := range map[string]func(*targets.FullDiskHost) *core.TargetsTargetLocator{
		"host": (*targets.FullDiskHost).Bare, "container": (*targets.FullDiskHost).Container,
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			locator := hostShellLocator(destination(host))
			err := stageMode0600File(core.ProcessExecutor{}, &locator, host.Home+"/moved/file", []byte("key"))
			host.CheckRecorded(t, err, host.Home)
		})
	}
}

// The reader of a same-host transfer can fail for lack of space too, and its
// error is not about the destination, even when that is a container as well.
func TestSameHostMoveOutOfAContainerRecordsTheFullEngineStorage(t *testing.T) {
	for name, destination := range map[string]func(host *targets.FullDiskHost) *core.TargetsTargetLocator{
		"to the host": (*targets.FullDiskHost).Bare, "to a container": (*targets.FullDiskHost).Container,
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)

			bin := t.TempDir()
			core.InstallScriptOnlyFake(bin, "podman", `case "$*" in *receive-move-stream*) cat >/dev/null; exit 1 ;; esac
echo "Error: open $HOME/`+core.ContainerStoragePodman.Path()+`/exec: no space left on device" >&2
exit 125
`)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			cfg := WorkerStreamConfig{SourceWorkerBin: "false", DestinationWorkerBin: "false"}
			_, err := transferSameHostStreamConfig(host.Container(), "/var/lib/hel/archive", destination(host), host.Home+"/moved/file", transportSHA256(nil), core.ProcessExecutor{}, &cfg)
			host.CheckRecorded(t, err, targets.EngineStorageMount)
		})
	}
}

// `cp` translates the full disk too (#2599).
func TestSnapshotCacheOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_FULL_DISK_CHILD") {
		return
	}
	installIsolatedWriter(t)

	// Recovery finds a partial destination checkout that the stopped source never owned.
	for name, write := range map[string]func(host *targets.FullDiskHost, archive string) error{
		"promote": func(host *targets.FullDiskHost, archive string) error {
			_, err := PromoteHostSnapshotCache(&HostCachePromotion{
				MachineID: new(core.MachineID("full-disk")),
				SessionID: targets.FullDiskSession, Locator: host.Container(), SourceHostPath: archive,
				KnownRemoteHome: &host.Home, SHA256: transportSHA256([]byte("archive")),
			}, core.ProcessExecutor{})
			return err
		},
		"stage": func(host *targets.FullDiskHost, archive string) error {
			return stageVerifiedHostCacheToTarget(core.ProcessExecutor{}, host.Bare(), targets.FullDiskSession, archive, "worker/archive.hel.zip")
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			archive := filepath.Join(host.Home, "archive")
			if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Without hard links the archive is copied.

			bin := t.TempDir()
			core.InstallScriptOnlyFake(bin, "ln", "exit 1\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			host.CheckRecorded(t, write(host, archive), host.Home)
		})
	}
}

// `podman cp` names the container's path, and its status is the engine's own
// whatever failed.
func TestCheckpointIntoAFullContainerHoldsTheWholeHost(t *testing.T) {
	for name, write := range map[string]func(locator *core.TargetsTargetLocator, archive string) error{
		"specification": func(locator *core.TargetsTargetLocator, archive string) error {
			return uploadCheckpointSpec(core.ProcessExecutor{}, locator, targets.FullDiskSession, archive, "/var/lib/hel/spec.json")
		},
		"cached snapshot": func(locator *core.TargetsTargetLocator, archive string) error {
			return stageVerifiedHostCacheToTarget(core.ProcessExecutor{}, locator, targets.FullDiskSession, archive, "/var/lib/hel/archive.hel.zip")
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)
			archive := filepath.Join(host.Home, "archive")
			if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			host.CheckRecorded(t, write(host.Container(), archive), targets.WholeHost)
		})
	}
}

func TestMoveRecoveryRetainsCleanupWarning(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_MOVE_RECOVERY_WARNING") {
		return
	}
	installIsolatedWriter(t)

	// Recovery finds a partial destination checkout that the stopped source never owned.
	destination := ManagedWorktreeSession(CommittedRepository(t), failedSessionID)
	destination.State = core.SessionStateError
	destination.Target = nil
	source := store.CheckpointTestSession(destination.ID)
	source.BundleID, source.WorkspaceID = destination.BundleID, destination.WorkspaceID
	source.State = core.SessionStateStopped
	op := SourceRecoveryOperation(&source)
	op.RecoverySession = &source
	op.Phase = core.MovePhaseRestoring
	op.CancellationRequested = true
	controller := preflightController(ResumeCompatibilityConfig(), destination)
	requireNoError(t, store.SaveState(&controller.State))
	requireNoError(t, store.SaveMoveOperation(&op))

	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "mbx", `#!/bin/sh
[ "$1" = --version ] && exit 0
echo "move cache failure" >&2
exit 1
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(buildcache.EnableForTest())

	var progress noticeRecorder
	recorder := rollbackNoticeRecorder{CommandExecutor: &progress}
	admission := store.SessionAdmission(destination.ID)
	defer admission.Release()
	_, err := store.RunAdmitted(context.Background(), &admission, destination.ID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.recoverMoveManagedBody(ctx, &admission, &op, &recorder, nil, LifecycleWorker{})
	})
	if err == nil || !strings.Contains(err.Error(), "destination restoration was interrupted") {
		t.Fatalf("unexpected recovery result: %v", err)
	}
	if !strings.Contains(strings.Join(recorder.retained, "\n"), "move cache failure") || strings.Contains(strings.Join(progress.notices, "\n"), "move cache failure") {
		t.Fatalf("retained=%q transient=%q recovery=%v", recorder.retained, progress.notices, err)
	}
}
