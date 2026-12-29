package targets

import (
	"math"
	"testing"
	"unsafe"
)

func TestWindowsCPUPercentAcrossProcessorGroups(t *testing.T) {
	if size := unsafe.Sizeof(windowsProcessorPerformance{}); size != 48 {
		t.Fatalf("SYSTEM_PROCESSOR_PERFORMANCE_INFORMATION size = %d, want 48", size)
	}
	busy := windowsProcessorPerformance{KernelTime: 30, UserTime: 70}
	idle := windowsProcessorPerformance{KernelTime: 100, IdleTime: 100}
	for _, tc := range []struct {
		name  string
		group []windowsProcessorPerformance
		other windowsProcessorPerformance
		want  uint8
	}{
		{"one busy group", []windowsProcessorPerformance{busy}, idle, 50},
		{"unequal groups", []windowsProcessorPerformance{idle, idle}, busy, 33},
		{"all busy", []windowsProcessorPerformance{busy}, busy, 100},
		{"all idle", []windowsProcessorPerformance{idle}, idle, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := windowsSystemTimes{idle: 20, kernel: 30, user: 50, cores: uint64(len(tc.group) + 1)}
			second := windowsSystemTimes{idle: first.idle, kernel: first.kernel, user: first.user}
			if err := second.addGroup(tc.group); err != nil {
				t.Fatal(err)
			}
			if err := second.addGroup([]windowsProcessorPerformance{tc.other}); err != nil {
				t.Fatal(err)
			}
			if got, err := windowsCPUPercent(first, second); err != nil || got != tc.want {
				t.Fatalf("CPU percent = %d, %v, want %d", got, err, tc.want)
			}
		})
	}
}

func TestWindowsCPURejectsInvalidCounters(t *testing.T) {
	for _, group := range [][]windowsProcessorPerformance{
		{{UserTime: -1}},
		{{KernelTime: math.MaxInt64}, {KernelTime: 1}},
	} {
		var sample windowsSystemTimes
		if err := sample.addGroup(group); err == nil {
			t.Fatalf("accepted invalid processor times %+v", group)
		}
	}
	first := windowsSystemTimes{kernel: 10, user: 5, cores: 1}
	for _, second := range []windowsSystemTimes{
		{kernel: 9, user: 10, cores: 1},
		{kernel: 20, user: 10, cores: 2},
	} {
		if _, err := windowsCPUPercent(first, second); err == nil {
			t.Fatalf("accepted incompatible samples %+v and %+v", first, second)
		}
	}
}
