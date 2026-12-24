//go:build unix

package harnessinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// installOwnerVariable makes this test binary the owning process that the
// test kills. Its value is the test's directory.
const installOwnerVariable = "MJ_TEST_INSTALL_OWNER"

// A crash releases the install lock while npm or a version probe runs. None of
// them may go on: the next installer deletes the staging directory that npm
// writes to. Nor may the speech engine, whose result nobody would read. The
// programs here and their children ignore the polite signals.
func TestNoInstallCommandOrSpeechEngineOutlivesItsKilledOwner(t *testing.T) {
	commands := map[string]func(root string) error{
		"npm": func(root string) error {
			node := &ManagedNodeRuntime{Node: filepath.Join(root, "program"), Npm: filepath.Join(root, "program")}
			_, err := resolveAtAsyncUsingNode(context.Background(), filepath.Join(root, "cache"),
				core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, installOwnerEnvironment(root), node)
			return err
		},
		"bridge probe": func(root string) error {
			_, err := compatibleBridge(context.Background(), core.HarnessKindCodex, core.NpmBridge{},
				filepath.Join(root, "program"), installOwnerEnvironment(root), core.HarnessRuntimePolicyAmbient, nil)
			return err
		},
		"agy probe": func(root string) error {
			_, err := antigravityMatchesPin(context.Background(), filepath.Join(root, "program"), installOwnerEnvironment(root))
			return err
		},
		"speech engine": func(root string) error {
			_, err := SpeechRuntime{Program: filepath.Join(root, "program")}.Transcribe(context.Background(), "recording.wav")
			return err
		},
	}
	if root := os.Getenv(installOwnerVariable); root != "" {
		name, err := os.ReadFile(filepath.Join(root, "command"))
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("the command ended before its owner was killed: %v", commands[string(name)](root))
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name := range commands {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "command"), []byte(name), 0o600); err != nil {
				t.Fatal(err)
			}
			// npm's children keep writing to the staging directory they run in.
			busy := "sleep 300"
			if name == "npm" {
				busy = "while :; do mkdir -p node_modules/busy; echo x > node_modules/busy/$name; done"
			}
			started := filepath.Join(root, "started")
			harnessTestExecutable(t, filepath.Join(root, "program"), fmt.Sprintf(`#!/bin/sh
trap '' TERM HUP INT
for name in 1 2 3; do
  { %s; } >/dev/null 2>&1 &
done
echo "$PPID $$" > "%s.new"
mv "%s.new" "%s"
wait
`, busy, started, started, started))
			owner := exec.Command(self, "-test.run=^TestNoInstallCommandOrSpeechEngineOutlivesItsKilledOwner$")
			owner.Env = append(os.Environ(), installOwnerVariable+"="+root)
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			killed := false
			defer func() {
				if !killed {
					_ = owner.Process.Kill()
					_ = owner.Wait()
				}
			}()
			var guard, program int
			waitForInstall(t, "the program never started", func() bool {
				report, err := os.ReadFile(started)
				if err != nil {
					return false
				}
				_, err = fmt.Sscan(string(report), &guard, &program)
				return err == nil
			})
			t.Cleanup(func() { _ = syscall.Kill(-program, syscall.SIGKILL) })

			_ = owner.Process.Kill()
			_ = owner.Wait()
			killed = true
			waitForInstall(t, "a process of the program's group outlived its owner", func() bool {
				return errors.Is(syscall.Kill(-program, 0), syscall.ESRCH)
			})
			if name != "npm" {
				return
			}
			// The next installer removes what the crash left, and nothing
			// brings it back.
			harnessRoot := filepath.Join(root, "cache", core.HarnessKindCodex.ID())
			if err := removeAbandonedStaging(harnessRoot); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(harnessRoot)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".install-") {
					t.Errorf("%s is still there", entry.Name())
				}
			}
		})
	}
}

// A cancelled transcription, and an engine that floods its output, leave
// nothing of the engine's process group running once Transcribe returns.
func TestTheSpeechEngineStopsWhenCancelledOrFlooding(t *testing.T) {
	for name, busy := range map[string]string{
		"cancelled": "wait",
		"flooding":  "while :; do head -c 65536 /dev/zero; done",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			started := filepath.Join(root, "started")
			engine := SpeechRuntime{Program: filepath.Join(root, "engine")}
			harnessTestExecutable(t, engine.Program, fmt.Sprintf(`#!/bin/sh
trap '' TERM HUP INT PIPE
sleep 300 &
echo $$ > "%s.new"
mv "%s.new" "%s"
%s
`, started, started, started, busy))
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			ended := make(chan error, 1)
			go func() {
				_, err := engine.Transcribe(ctx, "recording.wav")
				ended <- err
			}()
			var program int
			waitForInstall(t, "the engine never started", func() bool {
				report, err := os.ReadFile(started)
				if err != nil {
					return false
				}
				_, err = fmt.Sscan(string(report), &program)
				return err == nil
			})
			t.Cleanup(func() { _ = syscall.Kill(-program, syscall.SIGKILL) })
			if name == "cancelled" {
				cancel()
			}
			select {
			case err := <-ended:
				if name == "cancelled" && !errors.Is(err, context.Canceled) {
					t.Errorf("error = %v", err)
				}
				if name == "flooding" && (err == nil || !strings.Contains(err.Error(), fmt.Sprintf("output exceeds %d bytes", speechOutputBytes))) {
					t.Errorf("error = %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the transcription did not end")
			}
			if err := syscall.Kill(-program, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("the engine's process group is still there: %v", err)
			}
		})
	}
}

func installOwnerEnvironment(root string) map[string]string {
	return map[string]string{"HOME": root, "PATH": "/usr/bin:/bin"}
}

func waitForInstall(t *testing.T, failure string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if !time.Now().Before(deadline) {
			t.Fatal(failure)
		}
	}
}
