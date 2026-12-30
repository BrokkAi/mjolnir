package core

import (
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// IsExpectedOperationError recognizes refusals (including handoff), cancelled
// work and scheduled retries. Keep these out of error logs and telemetry.
func IsExpectedOperationError(err error) bool {
	_, refused := RefusalOf(err)
	return refused || CancellationOnlyError(err) || IsPreparationCancelled(err) ||
		IsRuntimeShuttingDown(err) || errors.Is(err, async.ErrAborted) || errors.Is(err, ErrRetryScheduled)
}

// FailureLog reports each distinct failure of one operation once until the
// operation succeeds. A dead host can alternate between two errors, such as
// SSH's own timeout and the probe's, so the last error alone is not enough.
//
// A nil FailureLog reports every failure: its caller does not retry.
type FailureLog struct {
	mu       sync.Mutex
	reported map[string]struct{}
}

// Level is WARN for a failure not yet reported, and DEBUG for a repeat.
func (l *FailureLog) Level(err error) slog.Level {
	if l == nil {
		return slog.LevelWarn
	}
	text := FailureCause(err)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, known := l.reported[text]; known {
		return slog.LevelDebug
	}
	if l.reported == nil {
		l.reported = map[string]struct{}{}
	}
	l.reported[text] = struct{}{}
	return slog.LevelWarn
}

// Succeeded forgets the reported failures, and says whether there were any.
func (l *FailureLog) Succeeded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	failed := l.reported != nil
	l.reported = nil
	return failed
}

// FailureCause keeps the error chain's context while giving repeated failures
// a stable log key. The AWS SDK includes a request ID in Error(), and EC2
// may include a different encoded authorization message on each denial.
func FailureCause(err error) string {
	text := strings.Join(ErrorChain(err), ": ")
	var carried interface {
		error
		FailureCause() string
	}
	if errors.As(err, &carried) {
		// An empty text would match at the start of any chain.
		if own := carried.Error(); own != "" {
			return strings.Replace(text, own, carried.FailureCause(), 1)
		}
		if text == "" {
			return carried.FailureCause()
		}
		return text
	}
	var op *smithy.OperationError
	if !errors.As(err, &op) {
		return text
	}
	stable := op.ServiceID + " " + op.OperationName + " "
	var api smithy.APIError
	var response *smithyhttp.ResponseError
	switch {
	case errors.As(op.Err, &api) && api.ErrorCode() != "":
		stable += "api error " + api.ErrorCode()
	case errors.As(op.Err, &response):
		stable += "StatusCode " + strconv.Itoa(response.HTTPStatusCode())
	default:
		return text
	}
	return strings.Replace(text, op.Error(), stable, 1)
}
