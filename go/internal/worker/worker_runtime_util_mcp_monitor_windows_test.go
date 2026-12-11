//go:build windows

package worker

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMonitorRunsGitBashInOwnedJob(t *testing.T) {
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	command, err := utilMCPMonitorCommand(environment, `printf '%070000d' 0`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.Base(command.Path), "bash.exe") {
		t.Fatalf("shell = %s", command.Path)
	}
	stdout, stderr, job, err := startUserShell(command)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer stderr.Close()
	defer job.Close()
	out, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if len(out) != 70000 || strings.Trim(string(out), "0") != "" {
		t.Fatalf("output length %d", len(out))
	}
}

func TestWindowsMonitorStopsItsChildProcess(t *testing.T) {
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	command, err := utilMCPMonitorCommand(environment, `"$BASH" -c 'read -r pid < /proc/self/winpid; printf "%s\n" "$pid"; while :; do :; done' & wait`)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, job, err := startUserShell(command)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	defer stderr.Close()
	defer job.Close()
	type result struct {
		text string
		err  error
	}
	line := make(chan result, 1)
	go func() { text, err := bufio.NewReader(stdout).ReadString('\n'); line <- result{text, err} }()
	var text string
	select {
	case got := <-line:
		if got.err != nil {
			t.Fatal(got.err)
		}
		text = got.text
	case <-time.After(10 * time.Second):
		t.Fatal("monitor did not report its child")
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(text), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := windows.CloseHandle(handle); err != nil {
			t.Errorf("close process handle: %v", err)
		}
	}()
	job.Kill()
	_ = command.Wait() // Termination is expected to return a non-zero exit status.
	status, err := windows.WaitForSingleObject(handle, 5000)
	if err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("monitor child did not stop: status=%d err=%v", status, err)
	}
}

func TestWindowsMonitorReportsMissingGitBash(t *testing.T) {
	t.Setenv("PATH", "")
	_, err := utilMCPMonitorCommand(map[string]string{}, "echo hello")
	if err == nil || !strings.Contains(err.Error(), "Git for Windows bash") {
		t.Fatalf("missing Git Bash error = %v", err)
	}
}

func TestWindowsGitBashFindsExecutableOnPath(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.Link(path, filepath.Join(directory, "gh.exe")); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	for key := range environment {
		if strings.EqualFold(key, "PATH") {
			delete(environment, key)
		}
	}
	environment["PATH"] = directory + string(os.PathListSeparator) + os.Getenv("PATH")
	command, err := utilMCPMonitorCommand(environment, `command -v gh; gh -test.list '^TestWindowsMonitorReportsMissingGitBash$'`)
	if err != nil {
		t.Fatal(err)
	}
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() {
		t.Fatalf("Git Bash gh lookup: %v: %s", err, output.Stderr)
	}
	if !strings.Contains(string(output.Stdout), "gh") || !strings.Contains(string(output.Stdout), "TestWindowsMonitorReportsMissingGitBash") {
		t.Fatalf("Git Bash did not find and execute gh.exe: %s", output.Stdout)
	}
}

func TestWindowsMonitorUsesSessionPath(t *testing.T) {
	path := os.Getenv("PATH")
	if path == "" {
		t.Fatal("test worker has no Git PATH")
	}
	t.Setenv("PATH", "")
	if _, err := utilMCPMonitorCommand(map[string]string{"PATH": path}, "echo ok"); err != nil {
		t.Fatalf("Git on session PATH was not found: %v", err)
	}
	t.Setenv("PATH", path)
	if _, err := utilMCPMonitorCommand(map[string]string{"PATH": t.TempDir()}, "echo ok"); err == nil || !strings.Contains(err.Error(), "Git for Windows bash") {
		t.Fatalf("Git outside session PATH was accepted: %v", err)
	}
}

func TestWindowsBlockedMonitorResolutionDoesNotBlockStop(t *testing.T) {
	root := core.ShortTempDir(t)
	relay, err := openRelay(t, root, "monitor-resolution", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{}
	for _, item := range os.Environ() {
		if key, value, ok := strings.Cut(item, "="); ok {
			environment[key] = value
		}
	}
	guard, err := utilMCPStartService(root, root, environment, core.HarnessKindCodex, false, nil, NewRelayCell(relay), newDispatchWakeChannel())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Shutdown()
	arguments := jsonvalue.Object{{Key: "description", Value: "test"}, {Key: "command", Value: "while :; do :; done"}, {Key: "persistent", Value: true}}
	first, err := utilMCPMonitorStart(guard.service, arguments)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := first.(jsonvalue.Object).Get("task_id")
	gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
	guard.service.monitorBeforeResolveMu.Lock()
	guard.service.monitorBeforeResolve = gate
	guard.service.monitorBeforeResolveMu.Unlock()
	started := make(chan error, 1)
	go func() { _, err := utilMCPMonitorStart(guard.service, arguments); started <- err }()
	select {
	case <-gate.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("resolution did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, stopErr := utilMCPMonitorStop(ctx, guard.service, id.(string))
	close(gate.release)
	startErr := <-started
	if stopErr != nil {
		t.Fatalf("stop while resolution blocked: %v", stopErr)
	}
	if startErr == nil {
		t.Fatal("closed resolver gate unexpectedly started a monitor")
	}
}
