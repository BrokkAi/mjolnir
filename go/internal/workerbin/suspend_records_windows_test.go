package workerbin

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsSuspendCommandsNative(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	run := func(input []byte, args ...string) []byte {
		t.Helper()
		out, err := core.RunWithInput(exec.Command(exe, append([]string{"worker"}, args...)...), input)
		if err != nil || !out.Status.Success() {
			t.Fatalf("worker %v: %v: %s", args, err, out.Stderr)
		}
		return out.Stdout
	}
	name := core.WorkerSuspendProgress
	write := func(body []byte) {
		run(body, "write-suspend-record", "--root", root, "--name", name, "--size", strconv.Itoa(len(body)))
	}
	first := []byte(`{"operation":"one","remaining_pids":[]}`)
	write(first)
	records := targets.ParseFramedProbes(run(nil, "read-suspend-records", "--root", root, "--name", name, "--name", "missing"), targets.DefaultProbeFrames)
	if records[name].Status != 0 || !bytes.Equal(records[name].Stdout, first) || records["missing"].Status != 44 {
		t.Fatalf("read %v", records)
	}
	// An in-place Move reads its reload candidate's launch file by a name
	// the controller joins with `/` (#1794).
	layout := core.WorkerRootLayouts(true)
	nested := layout.ReloadCandidates + "/candidate/" + layout.Settings
	if err := os.MkdirAll(filepath.Join(root, layout.ReloadCandidates, "candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, layout.ReloadCandidates, "candidate", layout.Settings), first, 0600); err != nil {
		t.Fatal(err)
	}
	records = targets.ParseFramedProbes(run(nil, "read-suspend-records", "--root", root, "--name", nested), targets.DefaultProbeFrames)
	if records[nested].Status != 0 || !bytes.Equal(records[nested].Stdout, first) {
		t.Fatalf("read nested %v", records)
	}

	a, b := bytes.Repeat([]byte("a"), 128*1024), bytes.Repeat([]byte("b"), 128*1024)
	write(a)
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			data, err := core.ReadSharedFile(filepath.Join(root, name))
			if err != nil {
				done <- err
				return
			}
			if !bytes.Equal(data, a) && !bytes.Equal(data, b) {
				done <- fmt.Errorf("partial record: %d bytes", len(data))
				return
			}
		}
	}()
	for i := 0; i < 10; i++ {
		write(b)
		write(a)
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run(nil, "clear-suspend-records", "--root", root, "--name", name, "--name", "missing")
	if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
		t.Fatalf("clear: %v", err)
	}
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		out, err := core.RunWithInput(exec.Command("git", args...), nil)
		if err != nil || !out.Status.Success() {
			t.Fatalf("git: %v %s", err, out.Stderr)
		}
	}
	git("init", repo)
	git("-C", repo, "config", "remote.origin.url", "somewhere")
	origins := targets.ParseFramedProbes(run(nil, "suspend-origins", "--root", root, "--repository", repo), targets.DefaultProbeFrames)
	if origins["accepted"].Status != 44 || origins["origin0"].Status != 0 {
		t.Fatalf("origins %+v", origins)
	}
	if err := os.WriteFile(filepath.Join(root, core.WorkerSuspendAccepted), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	origins = targets.ParseFramedProbes(run(nil, "suspend-origins", "--root", root, "--repository", repo), targets.DefaultProbeFrames)
	if origins["accepted"].Status != 0 || len(origins) != 1 {
		t.Fatalf("accepted %+v", origins)
	}

	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	pid, start := strconv.FormatUint(uint64(identity.Pid), 10), strconv.FormatUint(identity.Start, 10)
	if got := string(run(nil, "identity-alive", "--pid", pid, "--start", start)); got != "alive\n" {
		t.Fatalf("identity %q", got)
	}
	poll := targets.ParseFramedProbes(run(nil, "poll-suspend-worker", "--root", root, "--pid", pid, "--start", start), targets.DefaultProbeFrames)
	if string(poll["alive"].Stdout) != "alive" || poll["progress"].Status != 44 {
		t.Fatalf("poll %+v", poll)
	}
	poll = targets.ParseFramedProbes(run(nil, "poll-suspend-worker", "--root", root, "--pid", pid, "--start", strconv.FormatUint(identity.Start+1, 10)), targets.DefaultProbeFrames)
	if string(poll["alive"].Stdout) != "dead" {
		t.Fatalf("dead poll %+v", poll)
	}
}

func TestWindowsBuildIDCommandNative(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), binary, 0700); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	command, err := targets.OperationsFor(locator, nil).WorkerBuildIDCommand(id)
	if err != nil {
		t.Fatal(err)
	}
	output, err := (core.ProcessExecutor{}).Execute(&command)
	if err != nil || output.Status != 0 || strings.TrimSpace(string(output.Stdout)) != core.WorkerBuildID() {
		t.Fatalf("build-id: stdout=%s stderr=%s err=%v", output.Stdout, output.Stderr, err)
	}
}
