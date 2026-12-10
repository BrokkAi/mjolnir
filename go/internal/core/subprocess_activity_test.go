//go:build linux

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestSubprocessActivityCancellationAndPipes(t *testing.T) {
	t.Run("short commands", func(t *testing.T) {
		var calls atomic.Int32
		for i := 0; i < 4; i++ {
			output, err := RunWithInputActivity(context.Background(), exec.Command("sh", "-c", "exit 7"), nil, nil, func() { calls.Add(1) })
			if err != nil || output.Status.ExitCode() != 7 {
				t.Fatalf("command %d: status %v err %v", i, output.Status, err)
			}
			if calls.Load() != int32(i+1) {
				t.Fatalf("command %d: activity reports %d", i, calls.Load())
			}
		}
	})
	t.Run("sleeping group", func(t *testing.T) {
		pidfile := filepath.Join(t.TempDir(), "pid")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		done := make(chan error, 1)
		go func() {
			_, err := RunWithInputActivity(ctx, exec.Command("sh", "-c", `sleep 30 & echo $! > "$1"; wait`, "sh", pidfile), nil, nil, func() { calls.Add(1) })
			done <- err
		}()
		var pid int
		deadline := time.After(5 * time.Second)
		for pid == 0 {
			select {
			case <-deadline:
				t.Fatal("child did not start")
			default:
			}
			data, _ := os.ReadFile(pidfile)
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(2200 * time.Millisecond)
		if calls.Load() != 0 {
			t.Fatalf("sleep produced %d activity reports", calls.Load())
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
		// Killing a group is asynchronous; wait for the grandchild to exit.
		deadlineAt := time.Now().Add(5 * time.Second)
		for {
			stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if os.IsNotExist(err) || strings.Contains(string(stat), ") Z ") {
				break
			}
			if time.Now().After(deadlineAt) {
				t.Fatalf("grandchild survived: %s (%v)", stat, err)
			}
			time.Sleep(10 * time.Millisecond)
		}

	})
	for _, tc := range []struct {
		name, tail  string
		waitForExit bool
	}{
		{"detached pipe holder", "sleep 30", false},
		{"detached pipe holder after leader exit", "exit 0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidfile := filepath.Join(t.TempDir(), "detached-pid")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			completed := make(chan struct{}, 1)
			script := `setsid sh -c 'echo $$ > "$1"; exec sleep 30' sh "$1" & ` + tc.tail
			go func() {
				_, err := RunWithInputActivity(ctx, exec.Command("sh", "-c", script, "sh", pidfile), make([]byte, 1024*1024), nil, func() {
					select {
					case completed <- struct{}{}:
					default:
					}
				})
				done <- err
			}()
			pid := 0
			deadline := time.After(5 * time.Second)
			for pid == 0 {
				select {
				case <-deadline:
					cancel()
					err := <-done
					t.Fatalf("detached process did not start: %v", err)
				default:
				}
				data, _ := os.ReadFile(pidfile)
				pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
				time.Sleep(10 * time.Millisecond)
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			if tc.waitForExit {
				select {
				case <-completed:
				case <-time.After(5 * time.Second):
					cancel()
					err := <-done
					t.Fatalf("leader did not exit: %v", err)
				}
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel: %v", err)
				}
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(pid, syscall.SIGKILL)
				err := <-done
				t.Fatalf("detached pipe holder blocked cancellation: %v", err)
			}
		})
	}

	t.Run("output", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var calls atomic.Int32
		cmd := exec.Command("sh", "-c", `sleep 1.2; head -c 131072 /dev/zero; sleep 2`)
		out, err := RunWithInputActivity(ctx, cmd, make([]byte, 131072), nil, func() { calls.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Stdout) != 131072 || calls.Load() == 0 {
			t.Fatalf("output %d activity %d", len(out.Stdout), calls.Load())
		}
	})
}
