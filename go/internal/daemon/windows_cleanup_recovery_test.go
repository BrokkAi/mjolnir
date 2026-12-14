//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestRecoveryDestroyWindowsPreparationBeforeAdmission(t *testing.T) {
	for _, mode := range []string{"recovery", "marker", "bad-confirm", "bad-drain", "handoff", "disconnect", "busy"} {
		t.Run(mode, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0700); err != nil {
				t.Fatal(err)
			}
			marker, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
			t.Cleanup(func() {
				_ = os.WriteFile(release, nil, 0600)
				pidText, err := os.ReadFile(marker)
				if err != nil {
					return
				}
				pid, err := strconv.Atoi(string(pidText))
				if err != nil {
					return
				}
				deadline := time.Now().Add(5 * time.Second)
				for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if syscall.Kill(pid, 0) == nil {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					t.Errorf("fake SSH process %d did not exit during cleanup", pid)
				}
			})
			t.Setenv("MJ_TEST_DESTROY_STARTED", marker)
			t.Setenv("MJ_TEST_DESTROY_RELEASE", release)
			t.Setenv("MJ_TEST_DESTROY_COMMANDS", filepath.Join(dir, "commands"))
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$MJ_TEST_DESTROY_COMMANDS"
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *find*) printf '.local/share/hel/workers/recovery-windows-preparation/ownership.json\n'; exit 0;;
 *--hel-run*) printf '%s' "$$" > "$MJ_TEST_DESTROY_STARTED.tmp"; mv "$MJ_TEST_DESTROY_STARTED.tmp" "$MJ_TEST_DESTROY_STARTED"; while [ ! -e "$MJ_TEST_DESTROY_RELEASE" ]; do sleep 0.05; done; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *) exit 0;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			source := filepath.Join(dir, "hel.exe")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
				{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
			}})
			workspace, err := store.CreateWorkspace("recovery preparation")
			if err != nil {
				t.Fatal(err)
			}
			session := runtimeTestSession("recovery-windows-preparation", workspace.ID, core.SessionStateRunning)
			session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
			session.TargetRuntime = &settings
			if mode != "recovery" {
				config := core.DefaultConfig()
				config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
				if err := config.Save(); err != nil {
					t.Fatal(err)
				}
			} else if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			state := testRuntimeStateLoadingTheStore(t)
			api := startTestDashboardHTTPAPI(t, state)
			if mode == "bad-confirm" || mode == "bad-drain" {
				if mode == "bad-drain" {
					core.UpgradeGate().BeginDraining()
					defer core.UpgradeGate().ExpireDrainForTest()
				}
				err := api.HTTP.DestroyRecovery(t.Context(), session.ID, "winbox", "wrong", false)
				if err == nil || !strings.Contains(err.Error(), "--confirm must exactly match") {
					t.Fatalf("confirmation: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "commands")); !os.IsNotExist(err) {
					t.Fatalf("invalid confirmation contacted host: %v", err)
				}
				return
			}
			finished := make(chan error, 1)
			requestCtx, cancelRequest := context.WithCancel(t.Context())
			defer cancelRequest()
			go func() {
				finished <- api.HTTP.DestroyRecovery(requestCtx, session.ID, "winbox", session.ID, false)
			}()
			pollDaemonTest(t, daemonTestWait, "orphan Windows preparation", func() bool {
				select {
				case err := <-finished:
					commands, _ := os.ReadFile(filepath.Join(dir, "commands"))
					t.Fatalf("orphan finished before preparation: %v; commands: %s", err, commands)
				default:
				}
				_, err := os.Stat(marker)
				return err == nil
			})
			if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
				t.Fatalf("HTTP preparation held admission: %v", labels)
			}
			if mode == "busy" {
				entered, releaseLifecycle := make(chan struct{}), make(chan struct{})
				lifecycle, err := state.startOrJoinLifecycle(t.Context(), "other-lifecycle", lifecycleKindResume, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
					close(entered)
					<-releaseLifecycle
					return daemonLifecycleResultDone{}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				defer lifecycle.Close()
				<-entered
				if err := os.WriteFile(release, nil, 0600); err != nil {
					t.Fatal(err)
				}
				err = <-finished
				close(releaseLifecycle)
				if _, waitErr := runtimeStateWaitLifecycleResult(t.Context(), lifecycle); waitErr != nil {
					t.Fatal(waitErr)
				}
				if err == nil || !strings.Contains(err.Error(), "cannot rename configuration") {
					t.Fatalf("active lifecycle was not refused: %v", err)
				}
				return
			}
			if mode == "disconnect" {
				pidText, err := os.ReadFile(marker)
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(string(pidText))
				if err != nil {
					t.Fatal(err)
				}
				cancelRequest()
				if err := <-finished; err == nil {
					t.Fatal("disconnected request succeeded")
				}
				pollDaemonTest(t, daemonTestWait, "cancelled recovery SSH exit", func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH })
				if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
					t.Fatalf("cancelled preparation held admission: %v", labels)
				}
				return
			}
			if mode == "handoff" {
				core.UpgradeGate().BeginDraining()
				defer core.UpgradeGate().ExpireDrainForTest()
				if err := <-finished; err == nil {
					t.Fatal("handoff did not refuse orphan destroy")
				}
				if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
					t.Fatalf("refused destroy held admission: %v", labels)
				}
				return
			}
			admission, refusal := state.sessionGateField.TryEnterForeground(session.ID, "test", core.LifecycleOriginPerson)
			if refusal != nil {
				t.Fatalf("preparation held foreground: %v", refusal)
			}
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			permit, err := store.WorkerPermitAcquire(ctx, session.ID, admission)
			cancel()
			if err != nil {
				admission.Release()
				t.Fatalf("preparation held worker permit: %v", err)
			}
			permit.Release()
			admission.Release()
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := <-finished; err == nil {
				t.Fatal("expected recovery to refuse the non-orphan session")
			}
		})
	}
}

func TestWindowsPreparationReapsCancelledUpload(t *testing.T) {
	for _, mode := range []string{"cleanup", "create"} {
		t.Run(mode, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0700); err != nil {
				t.Fatal(err)
			}
			marker, release := filepath.Join(dir, "upload-pid"), filepath.Join(dir, "release")
			t.Setenv("MJ_TEST_UPLOAD_PID", marker)
			t.Setenv("MJ_TEST_UPLOAD_RELEASE", release)
			t.Cleanup(func() {
				_ = os.WriteFile(release, nil, 0600)
				data, err := os.ReadFile(marker)
				if err != nil {
					return
				}
				pid, err := strconv.Atoi(string(data))
				if err != nil {
					return
				}
				deadline := time.Now().Add(5 * time.Second)
				for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if syscall.Kill(pid, 0) == nil {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					t.Errorf("fake upload %d did not exit", pid)
				}
			})
			script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *--hel-run*) exit 1;;
 *tar.exe*) cat >/dev/null; printf '%s' "$$" > "$MJ_TEST_UPLOAD_PID.tmp"; mv "$MJ_TEST_UPLOAD_PID.tmp" "$MJ_TEST_UPLOAD_PID"; while [ ! -e "$MJ_TEST_UPLOAD_RELEASE" ]; do sleep 0.05; done; exit 0;;
 *) exit 0;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			source := filepath.Join(dir, "hel.exe")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
				{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
			}})
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			control := NewLifecycleControl()
			done := make(chan error, 1)
			go func() {
				if mode == "create" {
					done <- prepareWindowsCreateHosts(ctx, windowsCreateHostInventory{prospective: &locator}, &control)
				} else {
					executor := control.executor().WithCancellation(ctx)
					done <- prepareWindowsCleanupHostsUsing(ctx, []core.TargetsTargetLocator{locator}, executor)
				}
			}()
			pollDaemonTest(t, daemonTestWait, "blocked Windows upload", func() bool { _, err := os.Stat(marker); return err == nil })
			data, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(string(data))
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			if err := <-done; err == nil {
				t.Fatal("cancelled preparation succeeded")
			}
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
				t.Fatalf("upload %d still alive after preparation returned: %v", pid, err)
			}
		})
	}
}
