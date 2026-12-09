package cli

import (
	"runtime"
	"testing"
	"time"
)

func TestStallsInsideTheIntervalAreHeldAndReportedWithTheNextLine(t *testing.T) {
	var l loopStallsLimiter
	start := time.Now()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	check := func(offset, total int, want loopStallsSuppressed, ok bool) {
		t.Helper()
		got, admitted := l.admit(start.Add(ms(offset)), ms(total))
		if admitted != ok || (ok && got != want) {
			t.Errorf("at %d: got %v, %v; want %v, %v", offset, got, admitted, want, ok)
		}
	}
	check(0, 150, loopStallsSuppressed{}, true)
	check(200, 400, loopStallsSuppressed{}, false)
	check(999, 120, loopStallsSuppressed{}, false)
	check(1000, 110, loopStallsSuppressed{2, ms(400)}, true)
	check(1500, 100, loopStallsSuppressed{}, false)
	check(2000, 100, loopStallsSuppressed{1, ms(100)}, true)
}
func TestTheKernelReportsThisThreadsCpuAndReadsAgainFromTheStart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux scheduler statistics")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	sched := openSchedstat()
	if sched == nil {
		t.Fatal("open /proc/thread-self/schedstat")
	}
	first := sched.read()
	if first == nil {
		t.Fatal("parse schedstat")
	}
	deadline := time.Now().Add(10 * time.Second)
	second := first
	for second.since(*first).cpu < 5*time.Millisecond && time.Now().Before(deadline) {
		second = sched.read()
		if second == nil {
			t.Fatal("parse schedstat again")
		}
	}
	if second.since(*first).cpu < 5*time.Millisecond {
		t.Error("CPU time did not advance 5ms")
	}
	if second.runqueue < first.runqueue {
		t.Error("runqueue time decreased")
	}
}
