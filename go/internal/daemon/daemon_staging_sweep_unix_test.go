//go:build unix

package daemon

import (
	"strings"
	"testing"
)

func TestStagingLogsProcessFailureOnceUntilRecovery(t *testing.T) {
	path := deadStagingEntry(t)
	var sweep stagingSweep
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	for cycle := 1; cycle <= 2; cycle++ {
		for range 2 {
			state.publishStagingWarning(sweep.scan(statusExecutor{status: 17}))
		}
		if state.stagingWarning.Load() == nil || strings.Count(logs.String(), "level=WARN") != cycle || !strings.Contains(logs.String(), "status 17") {
			t.Fatalf("expected a standing warning and one ps failure per outage, got %s", logs)
		}
		// A successful listing sees a child still using the same directory.
		state.publishStagingWarning(sweep.scan(statusExecutor{stdout: []byte(path)}))
		if state.stagingWarning.Load() != nil {
			t.Fatal("warning survived a successful listing")
		}
	}
}
