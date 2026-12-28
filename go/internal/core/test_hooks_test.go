// Port of the tests in mj-core/src/test_hooks.rs.

package core

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTestHooksStayOffWithoutExplicitOptIn(t *testing.T) {
	if TestHooksEnabled() || TestFixturesEnabled() {
		t.Fatal("test hooks or fixtures are on without an opt-in")
	}
}

// Hard-won: #2419: a reader could see the marker after it was created and before it was filled.
func TestReachTestHookPublishesAWholeMarkerAndKeepsTheFirst(t *testing.T) {
	const name = "marker_publication"
	t.Setenv("MJ_TEST_HOOK", name)
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	EnableTestHooks()
	t.Cleanup(func() { testHooksEnabled.Store(false) })
	want := fmt.Sprintf("pid=%d\n", os.Getpid())
	for range 20 {
		directory := t.TempDir()
		t.Setenv("MJ_TEST_HOOK_DIR", directory)
		if err := os.WriteFile(filepath.Join(directory, name+".continue"), nil, 0o666); err != nil {
			t.Fatal(err)
		}
		reached := filepath.Join(directory, name+".reached")
		// Each reader takes the marker the moment it appears, as a waiting
		// test does. ReadSharedFile lets Windows remove the staged file meanwhile.
		// Once the hook has returned, a missing marker is a failure.
		var returned atomic.Bool
		var readers sync.WaitGroup
		for range 4 {
			readers.Go(func() {
				last := returned.Load()
				body, err := ReadSharedFile(reached)
				for errors.Is(err, fs.ErrNotExist) && !last {
					last = returned.Load()
					body, err = ReadSharedFile(reached)
				}
				if err != nil || string(body) != want {
					t.Errorf("marker %q, error %v; want %q", body, err, want)
				}
			})
		}
		err := ReachTestHook(name)
		returned.Store(true)
		readers.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(directory); err != nil || len(entries) != 2 {
			t.Fatalf("hook directory holds %v, error %v; want the marker and its continuation", entries, err)
		}

		const first = "pid=1\n"
		if err := os.WriteFile(reached, []byte(first), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := ReachTestHook(name); err != nil {
			t.Fatal(err)
		}
		if body, err := os.ReadFile(reached); err != nil || string(body) != first {
			t.Fatalf("marker %q, error %v; want the first process's %q", body, err, first)
		}
	}
}

func TestFakeCommandPreservesArgumentsOutputAndStatusWithRestrictedPath(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "tools with spaces")
	if err := os.Mkdir(directory, 0o777); err != nil {
		t.Fatal(err)
	}
	InstallFakeCommand(directory, "fake tool", "printf '<%s>\\n' \"$@\"; printf 'diagnostic\\n' >&2; exit 23\n")
	command := func() *exec.Cmd {
		// Rust resolves the program against the child's PATH; here it is
		// looked up in the same restricted directory.
		command := exec.Command(filepath.Join(directory, "fake tool"), "two words", "", "quote'and$dollar")
		command.Args[0] = "fake tool"
		command.Env = []string{"PATH=" + directory}
		return command
	}
	output, err := RunWithInput(command(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status.ExitCode() != 23 {
		t.Fatalf("status %v", output.Status)
	}
	if string(output.Stdout) != "<two words>\n<>\n<quote'and$dollar>\n" {
		t.Fatalf("stdout %q", output.Stdout)
	}
	if string(output.Stderr) != "diagnostic\n" {
		t.Fatalf("stderr %q", output.Stderr)
	}

	InstallFakeCommand(directory, "fake tool", "printf 'replacement\\n'\n")
	output, err = RunWithInput(command(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("status %v", output.Status)
	}
	if string(output.Stdout) != "replacement\n" || len(output.Stderr) != 0 {
		t.Fatalf("stdout %q stderr %q", output.Stdout, output.Stderr)
	}
}

func TestFakeCommandStreamsInputWhileItsScriptIsOpenForWriting(t *testing.T) {
	directory := t.TempDir()
	InstallFakeCommand(directory, "echo-input", "exec /bin/cat\n")
	// An inherited writer can outlive installation. Reading the script
	// through an interpreter must still work while that writer is open.
	writer, err := os.OpenFile(filepath.Join(directory, "echo-input.script"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	input := bytes.Repeat([]byte{'x'}, 200*1024)
	output, err := RunWithInput(exec.Command(filepath.Join(directory, "echo-input")), input)
	_ = writer.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("status %v", output.Status)
	}
	if !bytes.Equal(output.Stdout, input) || len(output.Stderr) != 0 {
		t.Fatalf("stdout %d bytes, stderr %q", len(output.Stdout), output.Stderr)
	}
}

const heldCommandDirectory = "MJ_TEST_WRITE_GATES"

// The fake may start after its test has already died. Neither reparenting
// nor a missing test directory can be relied on to reveal that loss.
func TestHeldCommandsAbortAfterTheirTestExits(t *testing.T) {
	if root := os.Getenv(heldCommandDirectory); root != "" {
		for name, script := range map[string]string{
			"shell":  TestShellGate(t, "release"),
			"python": TestPythonGate(t) + "wait_for_file('release')",
		} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(0) // Like a killed test, do not run cleanup.
	}
	root := t.TempDir()
	owner := heldCommandOwner(root)
	if out, err := RunCapturingStdout(owner); err != nil || !out.Status.Success() {
		t.Fatalf("write gates: %v, %v, %s%s", err, out.Status, out.Stdout, out.Stderr)
	}
	checkHeldCommandsAbort(t, root)
}

func heldCommandOwner(directory string) *exec.Cmd {
	owner := exec.Command(os.Args[0], "-test.run=^TestHeldCommandsAbortAfterTheirTestExits$")
	owner.Env = append(os.Environ(), heldCommandDirectory+"="+directory)
	return owner
}

func checkHeldCommandsAbort(t *testing.T, root string) {
	t.Helper()
	for name, program := range map[string]string{"shell": subprocessShell(t), "python": TestPython()} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(program, name)
			cmd.Dir = root
			out, err := RunBounded(t.Context(), cmd, 4096, 10*time.Second)
			if err != nil || out.Status.ExitCode() != 1 || len(out.Stderr) != 0 {
				t.Fatalf("held command: %v, %v, %s", err, out.Status, out.Stderr)
			}
		})
	}
}
