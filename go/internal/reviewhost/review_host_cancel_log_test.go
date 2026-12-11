package reviewhost

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestSupervisorCheckinCancelledJoinLogsDebug(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := blockingResult(ctx, "review state save stopped", func() (struct{}, error) {
			close(started)
			<-release
			return struct{}{}, nil
		})
		result <- err
	}()
	<-started
	cancel()
	err := <-result
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("join error = %v, want cancellation", err)
	}

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	state := &HostState{PendingRootCheckins: map[string][]HostEvent{}}
	state.dispatch(context.Background(), HostEventRootCheckinSaved{SessionID: "session", Supervisor: true, Err: err})
	if got := logs.String(); !strings.Contains(got, "level=DEBUG") || strings.Contains(got, "level=ERROR") {
		t.Fatalf("cancelled join log = %q", got)
	}
	logs.Reset()
	state.dispatch(context.Background(), HostEventRootCheckinSaved{SessionID: "session", Supervisor: true, Err: errors.New("disk failure")})
	if got := logs.String(); !strings.Contains(got, "level=ERROR") {
		t.Fatalf("failed save log = %q", got)
	}
}
