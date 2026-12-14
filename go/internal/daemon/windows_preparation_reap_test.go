//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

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
