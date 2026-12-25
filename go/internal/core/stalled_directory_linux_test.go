package core

import (
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestStalledDirectoryDoesNotBlockOtherStarts(t *testing.T) {
	if !InAProcessOfItsOwn(t) {
		return
	}
	debug.SetGCPercent(-1)
	dir := t.TempDir()
	if out, err := Capture(t.Context(), exec.Command("git", "init", dir)); err != nil || !out.Status.Success() {
		t.Fatalf("git init: %s %v", out.Stderr, err)
	}
	next, release := HoldCalls(t, unix.SYS_CHDIR)
	for _, name := range []string{"CanonicalRepository", "Execute", "ExecuteWithStdin"} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if name == "CanonicalRepository" {
				root, err := CanonicalRepository(dir)
				if err != nil || root != dir {
					t.Errorf("repository root %q, %v", root, err)
				}
				return
			}
			spec := &CommandSpec{Program: "pwd", Cwd: &dir}
			var out CommandOutput
			var err error
			if name == "Execute" {
				out, err = ProcessExecutor{}.Execute(spec)
			} else {
				out, err = ProcessExecutor{}.ExecuteWithStdin(spec, strings.NewReader(""))
			}
			if err != nil || out.Status != 0 || string(out.Stdout) != dir+"\n" {
				t.Errorf("%s: %q %q %v", name, out.Stdout, out.Stderr, err)
			}
		}()
		select {
		case <-done:
			t.Fatalf("%s never changed directory", name)
		case held := <-next:
			t.Logf("%s stuck in chdir", name)
			runtime.GC()
			if out, err := Capture(t.Context(), exec.Command("true")); err != nil || !out.Status.Success() {
				t.Errorf("beside %s: %v %s", name, err, out.Stderr)
			}
			release(held)
		}
		// Git can enter the repository more than once.
	drain:
		for {
			select {
			case held := <-next:
				release(held)
			case <-done:
				break drain
			}
		}
	}
}
