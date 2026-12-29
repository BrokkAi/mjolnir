// Windows fixtures of the CPU counter tests, and the tests of a process tree
// rooted at an arbitrary process.

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// cpuTestWorkerJob is the job of the process that became a worker for a
// test. A worker never closes it: it ends with the process, which kills what
// is still in the job.
var cpuTestWorkerJob *core.OwnedJob

// assignCpuTestWorkerJob makes this process what a Windows worker is: the
// owner of the kill-on-close job that carries its name.
func assignCpuTestWorkerJob(t *testing.T) {
	t.Helper()
	pid := uint32(os.Getpid())
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	if cpuTestWorkerJob, err = core.OwnedJobAssignCurrentProcessNamed(core.WorkerJobName(pid, birth)); err != nil {
		t.Fatal(err)
	}
}

func ownCPUTime(t *testing.T) time.Duration {
	return cpuTestTime(t, uint32(os.Getpid()))
}

func cpuTestTime(t *testing.T, pid uint32) time.Duration {
	t.Helper()
	_, cpu, err := windowsProcessCPU(pid)
	if err != nil {
		t.Fatalf("read CPU time of %d: %v", pid, err)
	}
	return cpu
}

const cpuTreeRole = "MJ_CPU_TREE_TEST_ROLE"

// cpuTreeBurn is the CPU the owner and the grandchild each spend.
const cpuTreeBurn = 500 * time.Millisecond

// The owner is a worker with a named job that has burned CPU; it starts root,
// an ordinary process, which starts a grandchild that burns CPU. The tree of
// root holds root and the grandchild but not the owner, though all three
// share the owner's job. The owner ending ends the job, and with it the rest.
func TestProcessTreeCpuTimeCountsAnArbitraryRootSeparatelyFromItsWorkerJob(t *testing.T) {
	ready := filepath.Join(os.Getenv("MJ_CPU_TEST_DIR"), "grandchild")
	switch os.Getenv(cpuTreeRole) {
	case "":
		runCpuTestCommand(t, t.TempDir(), cpuTreeRole+"=owner")
	case "root":
		startCpuTreeProcess(t, "grandchild")
		time.Sleep(time.Minute)
	case "grandchild":
		burnOwnCPU(t, cpuTreeBurn)
		if err := core.AtomicWrite(ready, []byte(strconv.Itoa(os.Getpid()))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
	case "owner":
		assignCpuTestWorkerJob(t)
		burnOwnCPU(t, cpuTreeBurn)
		root := startCpuTreeProcess(t, "root")
		var text []byte
		for deadline := time.Now().Add(time.Minute); text == nil; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the grandchild did not announce itself")
			}
			text, _ = os.ReadFile(ready)
		}
		grandchild, err := strconv.ParseUint(string(text), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		rootPid := uint32(root.Process.Pid)
		treeNow := func() time.Duration { return cpuTestTime(t, rootPid) + cpuTestTime(t, uint32(grandchild)) }
		// Both are idle now, so the readings around the count bound it.
		ownerBefore, before := ownCPUTime(t), treeNow()
		got, err := ProcessTreeCpuTime(rootPid)
		if err != nil {
			t.Fatal(err)
		}
		if after := treeNow(); before < cpuTreeBurn || got < before || got > after {
			t.Fatalf("tree of root = %s, want between %s and %s, with the owner's %s left out", got, before, after, ownerBefore)
		}
		// The worker's own root counts its whole job.
		whole, err := ProcessTreeCpuTime(uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		if whole < ownerBefore+before {
			t.Fatalf("tree of owner = %s, want at least %s", whole, ownerBefore+before)
		}
	}
}

// startCpuTreeProcess starts this test in a new process with the given role,
// sharing this process's output.
func startCpuTreeProcess(t *testing.T, role string) *exec.Cmd {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	command.Env = append(os.Environ(), cpuTreeRole+"="+role)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	return command
}

func TestProcessTreeCpuTimeFailsForAMissingRoot(t *testing.T) {
	if got, err := ProcessTreeCpuTime(^uint32(0)); err == nil {
		t.Fatalf("counted %s for a process that does not exist", got)
	}
}
