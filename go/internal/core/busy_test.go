package core

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestRetryWhileBusyEndsWithTheHoldTheLimitOrTheContext(t *testing.T) {
	refused := errors.New("held by another process")
	broken := errors.New("broken")
	always := func(int) error { return refused }
	for _, test := range []struct {
		name        string
		cancelAfter time.Duration
		result      func(attempt int) error
		attempts    int // 0 for any number above one
		elapsed     time.Duration
		want        []error
	}{
		{name: "released", result: func(attempt int) error {
			if attempt < 3 {
				return refused
			}
			return nil
		}, attempts: 3, elapsed: 3 * time.Millisecond},
		{name: "another failure", result: func(int) error { return broken }, attempts: 1, want: []error{broken}},
		// The attempts are at 227 ms and 327 ms, so this ends a wait early.
		{name: "cancelled while waiting", cancelAfter: 300 * time.Millisecond, result: always, elapsed: 300 * time.Millisecond, want: []error{context.Canceled, refused}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if test.cancelAfter > 0 {
					time.AfterFunc(test.cancelAfter, cancel)
				}
				attempts := 0
				started := time.Now()
				err := retryWhile(ctx, func(err error) bool { return errors.Is(err, refused) }, func() error {
					attempts++
					return test.result(attempts)
				})
				if elapsed := time.Since(started); elapsed != test.elapsed {
					t.Errorf("returned after %s, want %s", elapsed, test.elapsed)
				}
				if attempts != test.attempts && (test.attempts != 0 || attempts < 2) {
					t.Errorf("attempts = %d, want %d", attempts, test.attempts)
				}
				if len(test.want) == 0 && err != nil {
					t.Errorf("error = %v, want none", err)
				}
				for _, want := range test.want {
					if !errors.Is(err, want) {
						t.Errorf("error = %v, want it to wrap %v", err, want)
					}
				}
			})
		})
	}

	t.Run("held past the limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			err := retryWhile(t.Context(), func(error) bool { return true }, func() error { return refused })
			if err != refused { //nolint:errorlint // the refusal itself comes back, not wrapped
				t.Errorf("error = %v, want the refusal", err)
			}
			if elapsed := time.Since(started); elapsed < busyRetryLimit || elapsed > busyRetryLimit+100*time.Millisecond {
				t.Errorf("gave up after %s, want one wait past %s at most", elapsed, busyRetryLimit)
			}
		})
	})

	t.Run("already cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := retryWhile(ctx, func(error) bool { return true }, func() error {
			t.Error("the operation ran")
			return nil
		}); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want cancelled", err)
		}
	})
}
