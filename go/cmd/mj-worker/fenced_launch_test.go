package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// publishTestLaunch exercises the same publication and acceptance CLI as a daemon.
func publishTestLaunch(t *testing.T, root, config string) []string {
	t.Helper()
	settings, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := worker.ReadLaunchRecord(root)
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("worker-owner-test-%d", previous.Revision+1)
	build, err := exec.Command(workerExecutable, "worker", "build-id").Output()
	if err != nil {
		t.Fatalf("read worker build id: %v", err)
	}
	digest := sha256.Sum256(settings)
	cmd := exec.Command(workerExecutable, "worker", "publish-launch", "--root", root, "--operation-id", id, "--expected-revision", fmt.Sprint(previous.Revision), "--expected-state", string(previous.State), "--build-id", strings.TrimSpace(string(build)), "--settings-digest", fmt.Sprintf("%x", digest))
	cmd.Stdin = bytes.NewReader(settings)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("publish launch: %v: %s", err, output)
	}
	record, err := worker.ReadLaunchRecord(root)
	if err != nil || record.OperationID != id || record.State != worker.LaunchPending {
		t.Fatalf("published launch: %+v: %v; %s", record, err, output)
	}
	return []string{"worker", "run", "--root", root, "--config", record.BootInputs, "--launch-id", id, "--launch-revision", fmt.Sprint(record.Revision)}
}
