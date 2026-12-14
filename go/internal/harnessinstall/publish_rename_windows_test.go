//go:build windows

package harnessinstall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// publishFixture is a staging tree with a file at its top and one to hold, in
// bin/under, and the name it publishes to.
func publishFixture(t *testing.T, under string) (root, staging, held, destination string) {
	t.Helper()
	root = t.TempDir()
	staging = filepath.Join(root, ".install-held")
	held = filepath.Join(staging, "bin", under, "held.txt")
	if err := os.MkdirAll(filepath.Dir(held), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(staging, "top.txt"), held} {
		if err := os.WriteFile(file, []byte("held"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	return root, staging, held, filepath.Join(root, "published")
}

// heldFileDepths is where a held file sits: on a path Restart Manager takes,
// and past MAX_PATH, as deep in node_modules, beside files that are not.
var heldFileDepths = []struct{ name, under string }{
	{"within MAX_PATH", ""},
	{"past MAX_PATH", strings.Repeat("deep-directory-", 16)},
}

// holdFileInAnotherProcess starts a process that keeps file open until
// release is called, and waits until it has opened it.
func holdFileInAnotherProcess(t *testing.T, root, file string) (pid int, release func()) {
	t.Helper()
	marker := filepath.Join(root, "holder")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(executable)
	holder.Env = append(os.Environ(), "MJ_TEST_HOLD_FILE="+file, "MJ_TEST_HOLD_FILE_MARKER="+marker)
	if err := core.SpawnChild(holder); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = holder.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		<-exited
	})
	for {
		if _, err := os.Stat(marker + ".started"); err == nil {
			break
		}
		select {
		case <-exited:
			t.Fatal("the holder exited before it opened the file")
		case <-time.After(10 * time.Millisecond):
		}
	}
	return holder.Process.Pid, func() {
		if err := os.WriteFile(marker+".release", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		<-exited
	}
}

// waitNotices delivers the holders named by each publish wait notice.
type waitNotices chan string

func (n waitNotices) Enabled(context.Context, slog.Level) bool { return true }
func (n waitNotices) WithAttrs([]slog.Attr) slog.Handler       { return n }
func (n waitNotices) WithGroup(string) slog.Handler            { return n }
func (n waitNotices) Handle(_ context.Context, record slog.Record) error {
	if record.Message != publishWaitMessage {
		return nil
	}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "holders" {
			select {
			case n <- attr.Value.String():
			default:
			}
		}
		return true
	})
	return nil
}

func captureWaitNotices(t *testing.T) waitNotices {
	t.Helper()
	notices := make(waitNotices, 1)
	previous := slog.Default()
	slog.SetDefault(slog.New(notices))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return notices
}

// Windows refuses to rename a folder while another process has a file in it
// open, as a scanner does just after the file is written. The publish rename
// names that process, waits, and goes through once it closes the file.
//
// Hard-won: ef945790d: with a path past MAX_PATH in the staged tree the wait
// could not ask who held a file, so the publish failed at once.
func TestPublishRenameWaitsForAnotherProcessToCloseItsFile(t *testing.T) {
	for _, depth := range heldFileDepths {
		t.Run(depth.name, func(t *testing.T) {
			root, staging, held, destination := publishFixture(t, depth.under)
			notices := captureWaitNotices(t)
			pid, release := holdFileInAnotherProcess(t, root, held)

			published := make(chan error, 1)
			go func() { published <- publishRename(context.Background(), staging, destination) }()
			select {
			case holders := <-notices:
				if !strings.Contains(holders, fmt.Sprintf("pid %d", pid)) {
					t.Fatalf("the wait names %q, not the holder's pid %d", holders, pid)
				}
			case err := <-published:
				t.Fatalf("the rename returned while another process held a file in the tree: %v", err)
			}
			release()
			if err := <-published; err != nil {
				t.Fatalf("rename after the holder closed its file: %v", err)
			}
			if _, err := os.Stat(filepath.Join(destination, "bin", depth.under, "held.txt")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The wait ends on cancellation and publishes nothing.
func TestPublishRenameWaitEndsOnCancellation(t *testing.T) {
	root, staging, held, destination := publishFixture(t, "")
	notices := captureWaitNotices(t)
	_, release := holdFileInAnotherProcess(t, root, held)
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	published := make(chan error, 1)
	go func() { published <- publishRename(ctx, staging, destination) }()
	select {
	case <-notices:
	case err := <-published:
		t.Fatalf("the rename returned while another process held a file in the tree: %v", err)
	}
	cancel()
	if err := <-published; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled publish = %v, want context.Canceled", err)
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a cancelled publish left %s: %v", destination, err)
	}
}

// A file this process holds is a defect, not something a wait can outlast:
// the refusal comes back at once and says so.
func TestPublishRenameRefusesAtOnceWhenThisProcessHoldsAFile(t *testing.T) {
	for _, depth := range heldFileDepths {
		t.Run(depth.name, func(t *testing.T) {
			_, staging, held, destination := publishFixture(t, depth.under)
			file, err := os.Open(held)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()

			err = publishRename(context.Background(), staging, destination)
			if err == nil {
				t.Fatal("Windows renamed a folder while this process had a file in it open")
			}
			for _, want := range []string{
				fmt.Sprintf("pid %d, this process", os.Getpid()),
				"the destination does not exist",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %q does not say %q", err, want)
				}
			}
		})
	}
}
