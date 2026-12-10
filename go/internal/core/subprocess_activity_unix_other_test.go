//go:build unix && !linux

package core

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A stalled ps must not hold the worker after its Git capture is cancelled.
func TestProcessGroupActivityCancelsStalledPS(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	script := []byte("#!/bin/sh\necho $$ > \"$PS_TEST_PID\"\nexec sleep 30\n")
	if err := os.WriteFile(filepath.Join(dir, "ps"), script, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PS_TEST_PID", pidfile)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { processGroupActivity(ctx, 12345); close(done) }()
	deadline := time.After(5 * time.Second)
	pid := 0
	for pid == 0 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("ps did not start")
		default:
		}
		data, _ := os.ReadFile(pidfile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ps did not stop on cancellation")
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("ps pid %d survived", pid)
	}
}
