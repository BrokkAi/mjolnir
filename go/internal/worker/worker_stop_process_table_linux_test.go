// Port of the tests of mj-worker/src/worker_stop/process_table.rs.
//
// Linux only: they parse /proc/<pid>/stat. A Windows worker stops its tree
// through its job object instead of a process table.

package worker

import "testing"

func TestACommandNameWithSpacesAndParenthesesDoesNotShiftTheFields(t *testing.T) {
	entry, found, err := processTableParse(42, "42 (a) b (c) S 7 9 9 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 123456 0 0")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("process not found")
	}
	if entry.ppid != 7 || entry.pgid != 9 || entry.start != 123456 {
		t.Fatalf("%+v", entry)
	}
	if entry.zombie {
		t.Fatal("not a zombie")
	}
}

func TestADeadProcessReadsAsGone(t *testing.T) {
	dead := "238378 (exe) X 0 -1 -1 0 -1 4210764 0 0 0 0 0 0 0 0 20 0 1 0 0 0 0"
	if _, found, err := processTableParse(238378, dead); err != nil || found {
		t.Fatalf("a dead process read as found=%v, err=%v", found, err)
	}
	if _, found, err := processTableParse(238378, ""); err != nil || found {
		t.Fatalf("an empty stat read as found=%v, err=%v", found, err)
	}
}
