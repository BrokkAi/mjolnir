package core

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type carriedFailure string

func (e carriedFailure) Error() string        { return string(e) }
func (e carriedFailure) FailureCause() string { return "stable" }

func TestFailureLogCause(t *testing.T) {
	failure := func(id, code string) error {
		status := http.StatusForbidden
		var err error = &smithy.GenericAPIError{Code: code, Message: "encoded " + id}
		if code == "" {
			status = http.StatusServiceUnavailable
			err = errors.New("unavailable")
		}
		return &smithy.OperationError{ServiceID: "EC2", OperationName: "TerminateInstances", Err: &awshttp.ResponseError{RequestID: id, ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: err,
		}}}
	}
	a, b := failure("req-1", "UnauthorizedOperation"), failure("req-2", "UnauthorizedOperation")
	for _, tc := range []struct {
		name                 string
		first, repeat, other error
	}{
		{"API", a, b, failure("req-3", "AuthFailure")},
		{"HTTP", failure("req-1", ""), failure("req-2", ""), a},
		{"plain", errors.New("a"), errors.New("a"), errors.New("b")},
		{"context", fmt.Errorf("one: %w", a), fmt.Errorf("one: %w", b), fmt.Errorf("two: %w", b)},
		{"joined", errors.Join(errors.New("a"), errors.New("b")), errors.Join(errors.New("a"), errors.New("b")), errors.Join(errors.New("a"), errors.New("c"))},
		{"carried", fmt.Errorf("one: %w", carriedFailure("a")), fmt.Errorf("one: %w", carriedFailure("b")), fmt.Errorf("two: %w", carriedFailure("b"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log FailureLog
			if log.Level(tc.first) != slog.LevelWarn || log.Level(tc.repeat) != slog.LevelDebug || len(log.reported) != 1 {
				t.Fatalf("expected one cause: %v", log.reported)
			}
			if log.Level(tc.other) != slog.LevelWarn {
				t.Fatal("distinct failure suppressed")
			}
			if !log.Succeeded() || log.Level(tc.first) != slog.LevelWarn {
				t.Fatal("recurrence suppressed")
			}
		})
	}
}
