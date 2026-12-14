package cli

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

func TestTelemetryStatusUnsupportedRecognizesOlderDaemons(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want bool
	}{
		{"missing endpoint", fmt.Errorf("open HTTP API: %w", client.ErrMissingAPIEndpoint), true},
		{"missing route", &client.HttpApiError{Status: http.StatusNotFound, Message: "not found"}, true},
		{"other API failure", &client.HttpApiError{Status: http.StatusServiceUnavailable, Message: "busy"}, false},
		{"other error", errors.New("connection refused"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := telemetryStatusUnsupported(test.err); got != test.want {
				t.Fatalf("telemetryStatusUnsupported(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}
