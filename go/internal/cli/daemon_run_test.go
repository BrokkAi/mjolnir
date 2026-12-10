package cli

import (
	"runtime"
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
