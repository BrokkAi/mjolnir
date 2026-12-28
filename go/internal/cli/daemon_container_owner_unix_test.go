//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// engineOwnerVariable makes this test binary the owning process that the test
// kills. Its value names the engine command that is running then.
const engineOwnerVariable = "MJ_TEST_ENGINE_OWNER"

// blockingEngineScript is an engine whose command named by engineOwnerVariable
// runs until the test creates the file "release". Its ps lists the container
// MJ_TEST_ENGINE_LISTED, which is not running.
func blockingEngineScript(t *testing.T) string {
	return `#!/bin/sh
trap '' TERM HUP INT
if [ "$1" = "$MJ_TEST_ENGINE_OWNER" ]; then
  echo $$ > "$MJ_TEST_ENGINE_ROOT/started.new"
  mv "$MJ_TEST_ENGINE_ROOT/started.new" "$MJ_TEST_ENGINE_ROOT/started"
  ` + core.TestShellGate(t, `"$MJ_TEST_ENGINE_ROOT/release"`) + `
  echo > "$MJ_TEST_ENGINE_ROOT/finished"
  exit 0
fi
case "$*" in
  'image inspect'*) exit 1 ;;
  'ps '*'--format={{.Names}}'*) echo "$MJ_TEST_ENGINE_LISTED" ;;
  'ps '*'--format {{.State}}'*) echo exited ;;
  'ps '*) [ -z "$MJ_TEST_ENGINE_LISTED" ] || printf 'id\t%s\n' "$MJ_TEST_ENGINE_LISTED" ;;
esac
`
}

// A killed mj leaves no engine command running that only reads or pulls. One
// that changes a container still finishes: Podman cannot start a container
// whose run, start, stop or rm was cut off.
func TestOnlyEngineCommandsThatChangeAContainerOutliveAKilledOwner(t *testing.T) {
	spec := testContainerSpec(nil)
	spec.engine = core.DaemonRuntimePodman
	commands := map[string]struct {
		listed   string
		finishes bool
		run      func(ctx context.Context) error
	}{
		"pull": {run: func(ctx context.Context) error {
			_, _, err := resolveImage(ctx, "podman", &core.DaemonConfig{})
			return err
		}},
		"ps": {run: func(ctx context.Context) error {
			_, err := listContainers(ctx, "podman", "id=id", "{{.ID}}")
			return err
		}},
		"inspect": {run: func(ctx context.Context) error {
			_, err := inspectContainer(ctx, "podman", "id", "{{.HostConfig.Init}}")
			return err
		}},
		"run": {finishes: true, run: func(ctx context.Context) error {
			_, err := ensureContainerRunning(ctx, "podman", spec)
			return err
		}},
		"start": {finishes: true, listed: spec.name, run: func(ctx context.Context) error {
			_, err := ensureContainerRunning(ctx, "podman", spec)
			return err
		}},
		"rm": {finishes: true, listed: "predecessor", run: func(ctx context.Context) error {
			return removeIdlePredecessors(ctx, "podman", spec)
		}},
		"stop": {finishes: true, run: func(ctx context.Context) error { return stopContainer(ctx, spec.engine, "id") }},
		"exec": {finishes: true, run: func(ctx context.Context) error {
			return execContainerDaemon(ctx, "podman", spec, "id", "token", nil)
		}},
	}
	if name := os.Getenv(engineOwnerVariable); name != "" {
		t.Fatalf("the command ended before its owner was killed: %v", commands[name].run(context.Background()))
	}
	self, err := os.Executable()
	check(t, err)
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			core.InstallFakeCommand(root, "podman", blockingEngineScript(t))
			owner := exec.Command(self, "-test.run=^TestOnlyEngineCommandsThatChangeAContainerOutliveAKilledOwner$")
			owner.Env = append(os.Environ(),
				engineOwnerVariable+"="+name,
				"MJ_TEST_ENGINE_ROOT="+root,
				"MJ_TEST_ENGINE_LISTED="+command.listed,
				"MJ_DATA_DIR="+root,
				"MJ_CONFIG_DIR="+root,
				"PATH="+root+string(os.PathListSeparator)+os.Getenv("PATH"))
			check(t, owner.Start())
			defer func() {
				_ = owner.Process.Kill()
				_ = owner.Wait()
			}()
			await := func(failure string, done func() bool) {
				t.Helper()
				for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal(failure)
					}
				}
			}
			var engine int
			await("the engine command never started", func() bool {
				report, err := os.ReadFile(filepath.Join(root, "started"))
				if err != nil {
					return false
				}
				_, err = fmt.Sscan(string(report), &engine)
				return err == nil
			})
			t.Cleanup(func() { _ = syscall.Kill(-engine, syscall.SIGKILL) })

			check(t, owner.Process.Kill())
			_ = owner.Wait()
			if command.finishes {
				check(t, os.WriteFile(filepath.Join(root, "release"), nil, 0o600))
				await("the engine command did not finish", func() bool {
					return pathExists(filepath.Join(root, "finished"))
				})
				return
			}
			await("the engine command outlived its owner", func() bool {
				return errors.Is(syscall.Kill(-engine, 0), syscall.ESRCH)
			})
		})
	}
}
