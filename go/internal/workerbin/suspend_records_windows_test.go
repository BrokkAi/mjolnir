package workerbin

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsSuspendCommandsNative(t *testing.T) {
	exe := os.Getenv("MJ_NATIVE_WORKER")
	if exe == "" {
		t.Skip("MJ_NATIVE_WORKER is not set")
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
