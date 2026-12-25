package core

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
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
	// A start cancelled while it waits for the directory fails as cancelled,
	// and the command never runs.
	for _, name := range []string{"Execute", "ExecuteWithStdin"} {
		marker := filepath.Join(t.TempDir(), "ran")
		spec := NewCommandSpec("touch", []string{marker})
		spec.Cwd = &dir
		cancelled := new(atomic.Bool)
		executor := NewCancellableProcessExecutor(cancelled)
		result := make(chan error, 1)
		go func() {
			var err error
			if name == "Execute" {
				_, err = executor.Execute(&spec)
			} else {
				_, err = executor.ExecuteWithStdin(&spec, strings.NewReader(""))
			}
			result <- err
		}()
		select {
		case err := <-result:
			t.Fatalf("cancelled %s never changed directory: %v", name, err)
		case held := <-next:
			cancelled.Store(true)
			err := <-result
			release(held)
			if !errors.Is(err, ErrOperationCancelled) {
				t.Errorf("cancelled %s: %v", name, err)
			}
		}
		if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("cancelled %s ran its command: %v", name, err)
		}
	}
}
