package reviewhost

import (
	"context"
	"testing"
	"time"
)

// An initializer that panics leaves the cell empty and wakes its waiters, as
// tokio's OnceCell does when the initializing future is dropped; before, the
// cell stayed claimed and every later caller waited for ever.
func TestOnceCellStaysUsableAfterItsInitializerPanics(t *testing.T) {
	var cell OnceCell[string]
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	entered := make(chan struct{})
	release := make(chan struct{})
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		cell.GetOrInit(ctx, func(context.Context) (string, bool) {
			close(entered)
			<-release
			panic("initializer failed")
		})
	}()
	<-entered

	// A second caller waits on the doomed initializer, or arrives just after it.
	waiter := make(chan string, 1)
	go func() {
		value, ok := cell.GetOrInit(ctx, func(context.Context) (string, bool) { return "second", true })
		if !ok {
			value = "not initialized"
		}
		waiter <- value
	}()
	close(release)

	if got := <-panicked; got != "initializer failed" {
		t.Fatalf("recovered %v, want the initializer's panic", got)
	}
	select {
	case got := <-waiter:
		if got != "second" {
			t.Fatalf("waiter got %q, want it to run its own initializer", got)
		}
	case <-ctx.Done():
		t.Fatal("a waiter is still blocked after the initializer panicked")
	}
	if value, ok := cell.GetOrInit(ctx, func(context.Context) (string, bool) { return "unused", true }); !ok || value != "second" {
		t.Fatalf("cell = %q, %v, want the waiter's value", value, ok)
	}
}
