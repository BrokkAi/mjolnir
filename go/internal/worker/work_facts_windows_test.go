package worker

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsWorkFactsWorkerMemberImageAndBirth(t *testing.T) {
	// Isolate the kill-on-close job in a fresh copy of the test binary.
	const child = "MJ_WORK_FACTS_JOB_TEST"
	if os.Getenv(child) == "" {
		runCpuTestCommand(t, t.TempDir(), child+"=1")
		return
	}
	assignCpuTestWorkerJob(t)
	self, err := core.CurrentWorkerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	birth, err := core.ProcessBirthIdentity(self.Pid)
	if err != nil {
		t.Fatal(err)
	}
	table, err := readTable("")
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Rows) != 1 || table.Rows[0].Pid != self.Pid {
		t.Fatalf("expected only the worker in its job, got %+v", table.Rows)
	}
	got := table.Reader.describe(&table.Rows[0])
	if got.Identity != birth || !got.ExeAuthoritative || got.Exe == nil || *got.Exe != got.Command {
		t.Fatalf("worker description = %+v, want authoritative image and birth %s", got, birth)
	}
	image, err := os.Stat(got.Command)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Stat(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(image, exe) {
		t.Fatalf("worker image = %q, want %q", got.Command, os.Args[0])
	}

	stale := self
	stale.Start++
	parentPID := uint32(os.Getppid())
	parentBirth, err := core.ProcessBirthIdentity(parentPID)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := core.WindowsWorkerIdentity(parentPID, parentBirth)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []core.WorkerIdentity{stale, parent} {
		if path, found, err := cpuTestWorkerJob.WorkerMemberImage(id); err != nil || found || path != "" {
			t.Errorf("image for %+v = %q, %v, %v, want absent without error", id, path, found, err)
		}
	}
}
