package worker

import (
	"os/exec"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A helper that the harness started a moment before it was ready and work that
// began a moment after it are told apart, although all of it happens within
// one second. With the whole-second ages of ps both counted as work, and a
// session with such a helper could never be parked.
func TestProcessAgesTellApartStartsWithinOneSecond(t *testing.T) {
	start := func() uint32 {
		t.Helper()
		command := exec.Command("/bin/sleep", "60")
		if err := core.SpawnChild(command); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = command.Process.Kill()
			_ = command.Wait()
		})
		return uint32(command.Process.Pid)
	}
	helper := start()
	time.Sleep(50 * time.Millisecond)
	readyMs := core.EpochMillis()
	time.Sleep(50 * time.Millisecond)
	work := start()

	table, err := readTable("start-times")
	if err != nil {
		t.Fatal(err)
	}
	readyAge := table.SampledMs - readyMs
	found := 0
	for _, row := range table.Rows {
		switch row.Pid {
		case helper:
			found++
			if row.AgeMs < readyAge+table.ResolutionMs {
				t.Errorf("the helper is %d ms old, readiness %d ms", row.AgeMs, readyAge)
			}
		case work:
			found++
			if row.AgeMs >= readyAge+table.ResolutionMs {
				t.Errorf("the work is %d ms old, readiness %d ms", row.AgeMs, readyAge)
			}
		}
	}
	if found != 2 {
		t.Fatalf("found %d of the 2 processes among %d", found, len(table.Rows))
	}
}
