//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// A runtime crash survives daemon replacement and is reported only once.
func TestDaemonCrashReportedOnce(t *testing.T) {
	t.Parallel()
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	logs := filepath.Join(data, "logs")
	first := startHostDaemon(t, storage)
	crashes, err := filepath.Glob(filepath.Join(logs, "mj-daemon-*.crash"))
	if err != nil || len(crashes) != 1 {
		t.Fatalf("crash files %v: %v", crashes, err)
	}
	crashed := crashes[0]
	sendSignal(t, int(first.Pid), syscall.SIGQUIT)
	waitForDaemonExit(t, func() bool { return !client.ProcessIsAlive(first.Pid) }, "crashed daemon did not exit")
	second := startHostDaemon(t, storage)
	contents, err := os.ReadFile(daemonDiagnosticLog(t, data, second.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(contents), "previous daemon crashed") != 1 || !strings.Contains(string(contents), `category="signal/SIGQUIT"`) {
		t.Fatalf("unexpected crash record: %s", contents)
	}
	if !exists(crashed+".handled") || exists(crashed) {
		t.Fatal("crash file was not marked handled")
	}
	crashes, err = filepath.Glob(filepath.Join(logs, "mj-daemon-*.crash"))
	if err != nil || len(crashes) != 1 {
		t.Fatalf("successor crash files %v: %v", crashes, err)
	}
	clean := crashes[0]
	stopped := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
	if !stopped.Status.Success() {
		t.Fatalf("stop: %s", stopped.Stderr)
	}
	third := startHostDaemon(t, storage)
	contents, err = os.ReadFile(daemonDiagnosticLog(t, data, third.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "previous daemon crashed") {
		t.Fatalf("crash was reported twice: %s", contents)
	}
	if exists(clean) {
		t.Fatal("clean daemon crash file was not removed")
	}
}
