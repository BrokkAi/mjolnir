//go:build unix

package core

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// A Git that computes without writing anything must report activity before it
// exits: on Linux through /proc, elsewhere through ps (#1870).
func TestSubprocessActivitySilentBusyGroupReportsWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activity := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := RunWithInputActivity(ctx, exec.Command("sh", "-c", `while :; do :; done`), nil, nil, func() {
			select {
			case activity <- struct{}{}:
			default:
			}
		})
		done <- err
	}()
	select {
	case <-activity:
	case err := <-done:
		t.Fatalf("busy child exited before activity: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		err := <-done
		t.Fatalf("busy child did not report activity: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel busy child: %v", err)
	}
}

// A child that exits takes its CPU and I/O counters with it. Work by the
// next child must still count before it exceeds the departed child's total
// (#1870).
func TestSubprocessActivityCountsWorkAfterABusyChildExits(t *testing.T) {
	start := time.Now()
	var mu sync.Mutex
	var reports []time.Duration
	// Two silent spinning children in turn, three seconds each.
	command := exec.Command("sh", "-c", `phase() { sh -c 'while :; do :; done' & p=$!; sleep 3; kill $p; wait $p; }; phase; phase`)
	if _, err := RunWithInputActivity(context.Background(), command, nil, nil, func() {
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, time.Since(start))
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// The first second of the second phase is the departed child's share of
	// the group total; a report inside the second phase before its end shows
	// the next child's work counted on its own.
	for _, at := range reports {
		if at > 4500*time.Millisecond && at < 5800*time.Millisecond {
			return
		}
	}
	t.Fatalf("no activity while the second child worked: %v", reports)
}
