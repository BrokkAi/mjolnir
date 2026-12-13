//go:build linux || darwin

package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// A worker that re-executes itself for its login environment keeps one crash
// file for its attempt, and a worker launched with its login environment
// already ready, as the e2e scripts launch it, starts an attempt of its own.
func TestWorkerCrashFilesFollowTheAttemptAcrossTheLoginReexec(t *testing.T) {
	scratch := t.TempDir()
	root := filepath.Join(scratch, "worker")
	// attempts names the attempts whose crash files hold a header. While a
	// worker starts, its file can exist before its header is written; only
	// a settled root (settled) fails on such a file.
	attempts := func(settled bool) map[string]bool {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(root, "worker-crash-*.txt"))
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, path := range paths {
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			line, err := bufio.NewReader(file).ReadString('\n')
			_ = file.Close()
			if !settled && err != nil {
				continue
			}
			var header telemetry.CrashHeader
			if err != nil || !strings.HasPrefix(line, "mj-crash ") || json.Unmarshal([]byte(strings.TrimPrefix(line, "mj-crash ")), &header) != nil {
				t.Fatalf("%s has no crash header: %q %v", path, line, err)
			}
			attempt := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "worker-crash-"), ".txt")
			if header.Capture != "upload" || header.Consent != strings.Repeat("a", 32) {
				t.Fatalf("crash capture did not survive re-exec: %+v", header)
			}
			if header.Launch != attempt {
				t.Fatalf("%s names attempt %q", path, header.Launch)
			}
			found[attempt] = true
		}
		return found
	}

	t.Setenv(core.WorkerTelemetryCapture, "")
	t.Setenv(core.WorkerTelemetryConsent, "")
	if err := os.Unsetenv(core.WorkerTelemetryCapture); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv(core.WorkerTelemetryConsent); err != nil {
		t.Fatal(err)
	}
	reexecuted := startRealWorker(t, root, scratch, map[string]any{core.WorkerTelemetryCapture: "upload", core.WorkerTelemetryConsent: strings.Repeat("a", 32)})
	cleanup(t, []int{reexecuted.Process.Pid}, nil)
	waitFor(t, filepath.Join(root, "control.sock"))
	first := attempts(true)
	if len(first) != 1 {
		t.Fatalf("a login re-exec left %d crash files: %v", len(first), first)
	}
	if stop, _ := hel(t, []string{"stop"}, root); !stop.success() {
		t.Fatal(stop)
	}
	_ = reexecuted.Wait()

	ready := exec.Command(workerExecutable, append([]string{"--login-environment-ready"}, publishTestLaunch(t, root, filepath.Join(scratch, "launch.json"))...)...)
	ready.Env = append(os.Environ(), "MJ_INSTANCE=qa-worker-stop")
	if err := core.SpawnChild(ready); err != nil {
		t.Fatalf("start worker: %v", err)
	}
	cleanup(t, []int{ready.Process.Pid}, nil)
	exited := make(chan error, 1)
	go func() { exited <- ready.Wait() }()
	// Nine tenths of the time left before go test's deadline, so cleanup
	// still stops the worker; no deadline (-timeout 0) waits as long as it
	// takes.
	var expired <-chan time.Time
	if deadline, ok := t.Deadline(); ok {
		expired = time.After(time.Until(deadline) * 9 / 10)
	}
	for len(attempts(false)) < 2 {
		select {
		case err := <-exited:
			t.Fatalf("worker exited before it opened its crash file: %v", err)
		case <-expired:
			t.Fatal("the worker launched with its login environment ready never opened a crash file of its own")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if stop, _ := hel(t, []string{"stop"}, root); !stop.success() {
		t.Fatal(stop)
	}
	<-exited //nolint:errcheck // The stop may end the worker by signal.
	if second := attempts(true); len(second) != 2 {
		t.Fatalf("crash files after the second worker: %v", second)
	}
}
