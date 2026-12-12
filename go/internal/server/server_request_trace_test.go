package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestRequestTraceExcludesExpectedWait(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	trace := &requestTrace{method: "POST", path: "/wait"}
	ctx := context.WithValue(context.Background(), requestTraceKey{}, trace)
	RecordRequestWait(ctx, 900*time.Millisecond)
	logRequest(trace, 500, time.Second)
	if got := output.String(); !strings.Contains(got, "msg=\"HTTP API request\"") || !strings.Contains(got, "duration_ms=100") || !strings.Contains(got, "wall_duration_ms=1000") {
		t.Fatalf("expected fast active work after a failed wait, got %s", got)
	}
	output.Reset()
	logRequest(trace, 200, 1200*time.Millisecond)
	if got := output.String(); !strings.Contains(got, "msg=\"slow HTTP API request\"") || !strings.Contains(got, "duration_ms=300") {
		t.Fatalf("expected slow active work, got %s", got)
	}
}
