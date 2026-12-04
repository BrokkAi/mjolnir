// Port of the tests in mj-core/src/daemon_ancestry.rs.

package core

import "testing"

// Hard-won: #1718: non-UTF-8 task names aborted the ancestry walk.
func TestParsesParentAfterNonUTF8TaskNameAndLastParenthesis(t *testing.T) {
	if parent, ok := parentPID([]byte("19 (bad\xff)name) S 42 1 1")); !ok || parent != 42 {
		t.Fatalf("parent %d, %v", parent, ok)
	}
}

// v2.65.0's mj-controller/src/targets/worker_daemon.rs matches this form.
func TestRecognizesTheFrozenWorkerCommandWithNonUTF8Root(t *testing.T) {
	root, ok := workerRootFromCommand([]byte("/opt/hel\x00worker\x00run\x00--root\x00/worker/\xff\x00--config\x00file\x00"))
	if !ok || root != "/worker/\xff" {
		t.Fatalf("root %q, %v", root, ok)
	}
	if _, ok := workerRootFromCommand([]byte("/opt/hel\x00worker\x00stop\x00--root\x00/worker/1\x00")); ok {
		t.Fatal("a worker stop command is not a worker")
	}
}
