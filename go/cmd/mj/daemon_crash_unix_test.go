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
	contents := waitForCrashLog(t, daemonDiagnosticLog(t, data, second.Pid), "previous daemon crashed")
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
	contents = waitForCrashLog(t, daemonDiagnosticLog(t, data, third.Pid), "the daemon is serving")
	if strings.Contains(string(contents), "previous daemon crashed") {
		t.Fatalf("crash was reported twice: %s", contents)
	}
	if exists(clean) {
		t.Fatal("clean daemon crash file was not removed")
	}
}

func waitForCrashLog(t *testing.T, path, marker string) []byte {
	t.Helper()
	var contents []byte
	waitForManualDaemonReady(t, func() bool {
		contents, _ = os.ReadFile(path)
		return strings.Contains(string(contents), marker)
	}, "daemon log did not contain "+marker)
	return contents
}

// The real daemon consumes a local crash once and honors an opt-out on restart.
func TestDaemonTelemetryCrashCollection(t *testing.T) {
	t.Setenv("CI", "false")
	t.Setenv("DO_NOT_TRACK", "0")
	t.Setenv("MJ_TELEMETRY_DSN", "https://example.invalid/1")
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	logs := filepath.Join(data, "logs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storage.path(), "config", "config.toml"), []byte("version = 1\n[phone]\nenabled = false\n[telemetry]\nenabled = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	writeCrash := func(name, capture string) {
		t.Helper()
		consent := ""
		if capture == "upload" {
			b, err := os.ReadFile(filepath.Join(data, "telemetry", "consent"))
			if err != nil {
				t.Fatal(err)
			}
			consent = string(b)
		}
		sample := `mj-crash {"schema":1,"process":"daemon","version":"1.2.3","revision":"abcdef1234567","channel":"development","os":"linux","arch":"amd64","launch":"` + name + `","capture":"` + capture + `","consent":"` + consent + `"}` + "\npanic: runtime error: invalid memory address or nil pointer dereference\n"
		if err := os.WriteFile(filepath.Join(logs, name+".crash"), []byte(sample), 0600); err != nil {
			t.Fatal(err)
		}
	}
	files := func() []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(data, "telemetry", "local", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	stop := func() {
		t.Helper()
		result := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
		if !result.Status.Success() {
			t.Fatalf("stop: %s", result.Stderr)
		}
	}
	name := "mj-daemon-20261211T000000Z-123"
	writeCrash(name, "local")
	first := startHostDaemon(t, storage)
	content := waitForCrashLog(t, daemonDiagnosticLog(t, data, first.Pid), "previous daemon crashed")
	if !strings.Contains(string(content), "telemetry decided") || len(files()) != 1 || !exists(filepath.Join(logs, name+".crash.handled")) {
		t.Fatalf("crash not collected: %s files=%v", content, files())
	}
	event, err := os.ReadFile(files()[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(event), "runtime_error/nil_pointer") {
		t.Fatalf("event: %s", event)
	}
	stop()
	second := startHostDaemon(t, storage)
	content = waitForCrashLog(t, daemonDiagnosticLog(t, data, second.Pid), "the daemon is serving")
	if strings.Contains(string(content), "previous daemon crashed") || len(files()) != 1 {
		t.Fatalf("duplicate crash: %s", content)
	}
	stop()
	pending := filepath.Join(data, "telemetry", "pending", "test.json")
	if err := os.WriteFile(pending, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DO_NOT_TRACK", "1")
	name = "mj-daemon-20261211T000000Z-124"
	writeCrash(name, "upload")
	third := startHostDaemon(t, storage)
	content = waitForCrashLog(t, daemonDiagnosticLog(t, data, third.Pid), "previous daemon crashed")
	if !strings.Contains(string(content), "DO_NOT_TRACK") || len(files()) != 1 || exists(pending) {
		t.Fatalf("opt-out failed: %s", content)
	}
	stop()
	t.Setenv("DO_NOT_TRACK", "0")
	fourth := startHostDaemon(t, storage)
	content = waitForCrashLog(t, daemonDiagnosticLog(t, data, fourth.Pid), "the daemon is serving")
	if strings.Contains(string(content), "previous daemon crashed") || len(files()) != 1 || exists(pending) {
		t.Fatalf("opt-in resurrected crash: %s", content)
	}
	stop()
}

func TestDaemonStatusShowsTelemetryDecision(t *testing.T) {
	t.Setenv("CI", "false")
	t.Setenv("DO_NOT_TRACK", "0")
	t.Setenv("MJ_TELEMETRY_DSN", "https://example.invalid/1")
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	logs := filepath.Join(data, "logs")
	root := filepath.Join(data, "telemetry")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storage.path(), "config", "config.toml"), []byte("version = 1\n[phone]\nenabled = false\n[telemetry]\nenabled = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	consent := strings.Repeat("a", 32)
	if err := os.WriteFile(filepath.Join(root, "consent"), []byte(consent), 0600); err != nil {
		t.Fatal(err)
	}
	name := "mj-daemon-20261211T000000Z-789"
	sample := `mj-crash {"schema":1,"process":"daemon","version":"1.2.3","revision":"abcdef1234567","channel":"development","os":"linux","arch":"amd64","launch":"` + name + `","capture":"upload","consent":"` + consent + `"}` + "\npanic: runtime error: invalid memory address or nil pointer dereference\n"
	if err := os.WriteFile(filepath.Join(logs, name+".crash"), []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		t.Helper()
		result := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
		if !result.Status.Success() {
			t.Fatalf("stop: %s", result.Stderr)
		}
	}
	first := startHostDaemon(t, storage)
	waitForCrashLog(t, daemonDiagnosticLog(t, data, first.Pid), "previous daemon crashed")
	status := runCaptured(t, upgradeCommand(t, storage, "daemon", "status"))
	if !status.Status.Success() {
		t.Fatalf("daemon status: %s", status.Stderr)
	}
	want := "Telemetry: collect: on; upload: on (development DSN); spool path " + root + "; 1 pending event"
	if !strings.Contains(string(status.Stdout), want) {
		t.Fatalf("daemon status did not report %q:\n%s", want, status.Stdout)
	}
	stop()

	t.Setenv("DO_NOT_TRACK", "1")
	second := startHostDaemon(t, storage)
	waitForCrashLog(t, daemonDiagnosticLog(t, data, second.Pid), "the daemon is serving")
	status = runCaptured(t, upgradeCommand(t, storage, "daemon", "status"))
	if !status.Status.Success() {
		t.Fatalf("daemon status: %s", status.Stderr)
	}
	want = "Telemetry: collect: off; upload: off (DO_NOT_TRACK); spool path " + root + "; 0 pending events"
	if !strings.Contains(string(status.Stdout), want) {
		t.Fatalf("daemon status did not report %q:\n%s", want, status.Stdout)
	}
	stop()
}

func TestDaemonCrashWaitsForUnavailableSpool(t *testing.T) {
	t.Setenv("CI", "false")
	t.Setenv("DO_NOT_TRACK", "0")
	t.Setenv("MJ_TELEMETRY_DSN", "")
	storage := upgradeStorage(t)
	data := filepath.Join(storage.path(), "data")
	logs := filepath.Join(data, "logs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(storage.path(), "config", "config.toml")
	if err := os.WriteFile(config, []byte("version = 1\n[phone]\nenabled = false\n[telemetry]\nenabled = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(data, "telemetry")
	if err := os.WriteFile(root, []byte("unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	name := "mj-daemon-20261211T000000Z-456"
	crash := filepath.Join(logs, name+".crash")
	sample := `mj-crash {"schema":1,"process":"daemon","version":"1.2.3","revision":"abcdef1234567","channel":"development","os":"linux","arch":"amd64","launch":"` + name + `","capture":"local","consent":""}` + "\npanic: runtime error: invalid memory address or nil pointer dereference\n"
	if err := os.WriteFile(crash, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	first := startHostDaemon(t, storage)
	content := waitForCrashLog(t, daemonDiagnosticLog(t, data, first.Pid), "the daemon is serving")
	if !strings.Contains(string(content), "spool not opened") || strings.Contains(string(content), "previous daemon crashed") || !exists(crash) {
		t.Fatalf("crash not retained: %s", content)
	}
	result := runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
	if !result.Status.Success() {
		t.Fatal(result.Stderr)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	second := startHostDaemon(t, storage)
	content = waitForCrashLog(t, daemonDiagnosticLog(t, data, second.Pid), "previous daemon crashed")
	events, err := filepath.Glob(filepath.Join(root, "local", "*.json"))
	if err != nil || len(events) != 1 || !exists(crash+".handled") {
		t.Fatalf("crash not collected: %v %v %s", events, err, content)
	}
	result = runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
	if !result.Status.Success() {
		t.Fatal(result.Stderr)
	}
	third := startHostDaemon(t, storage)
	content = waitForCrashLog(t, daemonDiagnosticLog(t, data, third.Pid), "the daemon is serving")
	if strings.Contains(string(content), "previous daemon crashed") {
		t.Fatalf("crash logged twice: %s", content)
	}
	result = runCaptured(t, upgradeCommand(t, storage, "daemon", "stop"))
	if !result.Status.Success() {
		t.Fatal(result.Stderr)
	}
}
