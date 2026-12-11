package cli

import (
	"os"
	"runtime"
	"runtime/debug"
	"testing"
)

func TestLimitDaemonRuntimeThreads(t *testing.T) {
	original := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(original) })
	for _, tc := range []struct {
		name, env     string
		initial, want int
	}{
		{"default capped", "", 16, 8},
		{"default below cap", "", 4, 4},
		{"explicit", "12", 16, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOMAXPROCS", tc.env)
			runtime.GOMAXPROCS(tc.initial)
			limitDaemonRuntimeThreads()
			if got := runtime.GOMAXPROCS(0); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestLimitDaemonGCPercent(t *testing.T) {
	original := debug.SetGCPercent(100)
	debug.SetGCPercent(original)
	t.Cleanup(func() { debug.SetGCPercent(original) })
	for _, tc := range []struct {
		name          string
		unset         bool
		env           string
		initial, want int
	}{
		{"unset uses daemon default", true, "", 100, daemonGCPercent},
		{"blank uses daemon default", false, "   ", 100, daemonGCPercent},
		{"explicit numeric preserved", false, "100", 100, 100},
		{"explicit off preserved", false, "off", -1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOGC", tc.env)
			if tc.unset {
				if err := os.Unsetenv("GOGC"); err != nil {
					t.Fatal(err)
				}
			}
			debug.SetGCPercent(tc.initial)
			limitDaemonGCPercent()
			if got := debug.SetGCPercent(tc.initial); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}
