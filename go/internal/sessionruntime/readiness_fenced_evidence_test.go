package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestReadinessFencedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		hopeless bool
		step     bool
	}{
		{"stale", "new", false, false},
		{"matching", "old", true, false},
		{"unknown", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe workerstaging.WorkerProbe
			if err := json.Unmarshal([]byte(`{"holder":"free","pids":[],"startup":{"launch_id":"old","step":"checkout"},"exit":{"launch_id":"old","reason":"no space left on device"}}`), &probe); err != nil {
				t.Fatal(err)
			}
			probe.KeepLaunchEvidence(tc.id)
			got := verdict(&probe)
			if got.Hopeless != tc.hopeless || (got.Step != nil) != tc.step {
				t.Fatalf("verdict = %+v", got)
			}
		})
	}
}

func TestReadinessFencedStartupStep(t *testing.T) {
	for _, id := range []string{"old", "new"} {
		var probe workerstaging.WorkerProbe
		if err := json.Unmarshal([]byte(`{"pids":[42],"startup":{"launch_id":"old","step":"checkout"}}`), &probe); err != nil {
			t.Fatal(err)
		}
		probe.KeepLaunchEvidence(id)
		got := verdict(&probe)
		if (got.Step != nil) != (id == "old") {
			t.Fatalf("launch %q: verdict = %+v", id, got)
		}
	}
}

type matchingWindowsFencedFailure struct{}

func (matchingWindowsFencedFailure) connectAttempt(context.Context) (string, error) {
	return "", errors.New("not listening")
}
func (matchingWindowsFencedFailure) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	return workerstaging.WorkerProbe{Holder: "free", Pids: []uint32{}, Exit: &workerstaging.WorkerExitRecord{LaunchID: "current", Reason: "harness failed"}}, nil
}
func TestWindowsMatchingFencedFailureReportedPromptly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		started := time.Now()
		_, err := connectToStartingWorker[string](context.Background(), matchingWindowsFencedFailure{}, idleExecutor(), workerStartupConnectTimeout)
		if err == nil || !strings.Contains(err.Error(), "harness failed") {
			t.Fatalf("error = %v", err)
		}
		if time.Since(started) >= workerStartupConnectTimeout {
			t.Fatalf("matching failure waited for timeout: %v", time.Since(started))
		}
	})
}
