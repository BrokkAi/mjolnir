// Port of mj-server/src/server/api.rs.
//
// The documented HTTP API an orchestrating agent drives sessions with.
//
// The web viewer and other API clients share the `/api/v1` router. Clients
// authenticate with a bearer token from an owner-readable file or a signed
// viewer cookie. Settings routes require the viewer cookie. Responses carry a
// version header so clients can identify the contract they reached.
//
// Session operations reach live actors and SQLite through SubagentBackend and
// controller request channels implemented by the daemon runtime.
//
// # The artifact routes are contract
//
// A caller that runs work somewhere other than this machine cannot read the
// working tree to decide whether a change is safe to publish, so four routes
// are part of the stable contract rather than conveniences. Changing any of
// their media types, response bodies, or status meanings is a change to this
// API:
//
//   - `GET /sessions/{session_id}/diff` answers a diffstat or a unified patch
//     for selected paths as `text/x-diff; charset=utf-8`, comparing from the
//     revision named in `base` when it names one. With `json=true` it answers
//     `application/json` carrying `checkpoint.SessionDiff` instead, a type
//     that lives in the checkpoint package, so changing its fields is also a
//     change here.
//   - `POST /sessions/{session_id}/export` answers the work in the form the
//     caller asks for: `kind: "patch"` as `text/x-diff`, `kind: "branch"` as
//     `{"branch", "remote"}`, and `kind: "bundle"` as
//     `application/octet-stream` with the bundle named in an attachment
//     filename.
//   - `GET` and `PUT /sessions/{session_id}/files` read one file as
//     `application/octet-stream` and inject one, answering `{"path",
//     "bytes"}`. Injection requires a live, idle session, because a write
//     into a running turn has no meaning.
//   - `GET /sessions/{session_id}/transcript` answers a page of the
//     transcript, with `next_after_seq` as the cursor to continue from and
//     `latest_seq` to tell whether the page reached the end.
//
// Where a route can refuse because of the session's own state (an export with
// nothing to export, an injection into a session that is neither live nor
// idle) it answers 409 with a sentence the caller can act on. A failure that is
// not the caller's to fix is a 5xx. Keeping those apart is part of the
// contract, because one is a decision for a person and the other is not.

package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// APIVersionHeader is the response header naming the contract version this
// server speaks. A client that understands only version 1 can refuse
// anything else without parsing a body it may not recognize.
const APIVersionHeader = "mj-api-version"

// APIVersion is the major version of the `/api/v1` contract.
const APIVersion = "1"

// DefaultWaitSecs is how long a wait blocks when the caller names no
// timeout, and MaxWaitSecs the ceiling it may ask for. Both are generous: a
// turn routinely runs for minutes, and the caller is a program that
// reconnects rather than a person holding a page.
const (
	DefaultWaitSecs uint64 = 600
	MaxWaitSecs     uint64 = 3_600
)

// stoppedPollInterval is how often a wait re-reads durable state for a
// session with no live actor.
const stoppedPollInterval = 500 * time.Millisecond

const apiTokenBytes = 32

// runAdmittedMutation keeps the admission with the task so disconnecting
// after acceptance cannot interrupt a mutation between its durable write and
// its publication: it enters the upgrade gate unless draining (refusing with
// ApiFailureHandoff), then runs work on a goroutine that holds the admission
// and is not cancelled by the request's context.
func runAdmittedMutation[T any](ctx context.Context, state *serverState, label string, work func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	admission, err := state.upgradeGate.EnterUnlessDraining(label)
	if err != nil {
		return zero, ApiFailureHandoff()
	}
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	// The work outlives the request: it keeps the request's values, not its
	// cancellation.
	workCtx := context.WithoutCancel(ctx)
	go func() {
		defer admission.Release()
		var result outcome
		defer func() {
			// A panicking task is the join error Rust's `.context(label)`
			// reports, not a crashed daemon.
			if recovered := recover(); recovered != nil {
				slog.Error("daemon HTTP mutation panicked", "label", label, "panic", recovered)
				result = outcome{err: fmt.Errorf("%s: task panicked: %v", label, recovered)}
			}
			done <- result
		}()
		result.value, result.err = work(workCtx)
		if result.err != nil {
			slog.Debug("daemon HTTP mutation failed", "label", label, "error", result.err)
			// Rust's admitted task runs in the request's span and logs an
			// internal failure itself, so it is logged even when the caller
			// has disconnected. The failure goes back marked as logged.
			if failure := ApiFailureFromError(result.err); failure.internal {
				logInternalFailure(workCtx, failure)
				failure.logged = true
				result.err = failure
			}
		}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func requireTerminal(state *serverState, headers http.Header) error {
	if loopbackAuthenticated(state, headers) {
		return nil
	}
	return NewApiFailure(http.StatusForbidden, "terminal authentication is required")
}
