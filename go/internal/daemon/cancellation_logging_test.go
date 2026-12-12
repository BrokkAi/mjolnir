package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCancellationLoggingForAdoptionAndPush(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, tc := range []struct {
		name  string
		err   error
		level string
	}{
		{"cancelled", fmt.Errorf("stopped: %w", core.ErrOperationCancelled), "DEBUG"},
		{"failed", errors.New("broken adoption"), "ERROR"},
	} {
		t.Run("adoption/"+tc.name, func(t *testing.T) {
			logs.Reset()
			task := spawnAdoptionOperation(func(context.Context) (struct{}, error) { return struct{}{}, tc.err })
			result, err := task.Join(context.Background())
			if err != nil || !errors.Is(result.Err, tc.err) {
				t.Fatalf("result %v, join %v", result.Err, err)
			}
			if got := logs.String(); !strings.Contains(got, "level="+tc.level+" msg=\"adoption controller task failed\"") {
				t.Fatalf("unexpected log: %s", got)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		err   error
		level string
	}{
		{"cancelled", fmt.Errorf("stopped: %w", context.Canceled), "DEBUG"},
		{"failed", errors.New("push failed"), "ERROR"},
	} {
		t.Run("push/"+tc.name, func(t *testing.T) {
			logs.Reset()
			joinPush(core.Spawn(func() error { return tc.err }))
			if got := logs.String(); !strings.Contains(got, "level="+tc.level+" msg=\"Web Push service stopped\"") {
				t.Fatalf("unexpected log: %s", got)
			}
		})
	}
}

func TestTimedOutCapacityProbeCancellationLogging(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := collectLocalCapacityWith(ctx, func() (core.DeploymentCapacityUsage, error) {
				<-release
				return core.DeploymentCapacityUsage{}, nil
			})
			done <- err
		}()
		time.Sleep(resourcePollTimeout + time.Second)
		cancel()
		if err := <-done; err == nil {
			t.Fatal("timed-out capacity probe returned no error")
		}
		close(release)
		synctest.Wait()
	})
	if got := logs.String(); !strings.Contains(got, "level=DEBUG msg=\"timed-out capacity probe task failed\"") {
		t.Fatalf("unexpected log: %s", got)
	}
}
