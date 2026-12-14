package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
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
	for _, tc := range []struct {
		name      string
		stop      func() (context.Context, func())
		delay     time.Duration
		stopFirst bool
	}{
		{
			name: "cancelled",
			stop: func() (context.Context, func()) {
				ctx, cancel := context.WithCancel(context.Background())
				return ctx, cancel
			},
			delay:     time.Second,
			stopFirst: true,
		},
		{
			name: "deadline exceeded",
			stop: func() (context.Context, func()) {
				return context.WithDeadline(context.Background(), time.Now().Add(resourcePollTimeout+time.Second))
			},
			delay: 2 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(previous) })
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := tc.stop()
				defer stop()
				release := make(chan struct{})
				done := make(chan error, 1)
				go func() {
					_, err := collectLocalCapacityWith(ctx, func() (core.DeploymentCapacityUsage, error) {
						<-release
						return core.DeploymentCapacityUsage{}, nil
					})
					done <- err
				}()
				time.Sleep(resourcePollTimeout + tc.delay)
				if tc.stopFirst {
					stop()
				}
				if err := <-done; err == nil {
					t.Fatal("timed-out capacity probe returned no error")
				}
				close(release)
				synctest.Wait()
			})
			if got := logs.String(); !strings.Contains(got, "level=DEBUG msg=\"timed-out capacity probe task failed\"") ||
				strings.Contains(got, "level=ERROR") {
				t.Fatalf("unexpected log: %s", got)
			}
		})
	}
}

func TestTimedOutCapacityProbePanicIsHeldUntilRefresh(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	synctest.Test(t, func(t *testing.T) {
		probes := newCapacityProbeState()
		target := capacityTarget("local")
		var calls atomic.Int32
		release := make(chan struct{})
		started := make(chan struct{}, 1)
		collect := func(ctx context.Context, _ core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
			if calls.Add(1) == 1 {
				usage, err := collectLocalCapacityWith(ctx, func() (core.DeploymentCapacityUsage, error) {
					started <- struct{}{}
					<-release
					panic("local capacity probe boom")
				})
				return usage, false, err
			}
			return core.DeploymentCapacityUsage{}, false, nil
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := probes.sample(context.Background(), 0, target, collect)
			done <- err
		}()
		<-started
		time.Sleep(resourcePollTimeout + time.Second)
		close(release)
		err := <-done
		if err == nil || err.Error() != "capacity probe timed out" {
			t.Fatalf("probe error = %v, want timeout", err)
		}
		errorLogs := func() int {
			return strings.Count(logs.String(), "level=ERROR msg=\"timed-out capacity probe task failed\"")
		}
		if got := errorLogs(); got != 1 {
			t.Fatalf("panic logged %d times, want 1: %s", got, logs.String())
		}
		// The held target is not sampled again and the error is reused without
		// running or logging the panicking probe.
		heldErr := make(chan error, 1)
		go func() {
			_, _, err := probes.sample(context.Background(), 0, target, collect)
			heldErr <- err
		}()
		if err := <-heldErr; err == nil || err.Error() != "capacity probe timed out" {
			t.Fatalf("held probe error = %v, want timeout", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("held probe ran %d times, want 1", got)
		}
		if got := errorLogs(); got != 1 {
			t.Fatalf("held probe repeated the panic log: %d", got)
		}
		// A new refresh generation admits a retry.
		retry := make(chan error, 1)
		go func() {
			_, _, err := probes.sample(context.Background(), 1, target, collect)
			retry <- err
		}()
		if err := <-retry; err != nil {
			t.Fatalf("retry after refresh failed: %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls after refresh = %d, want 2", got)
		}
	})
}
