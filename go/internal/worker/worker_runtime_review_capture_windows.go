// Port of mj-worker/src/worker_runtime/review_capture_windows.rs.

//go:build windows

package worker

import (
	"context"
	"errors"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// reviewCapture is the review capture a Windows worker refuses: the fields
// exist so the launch's wiring is the same as on Unix.
type reviewCapture struct {
	SessionID             string
	Cwd                   string
	AdditionalDirectories []string
	PrimaryRelay          *RelayCell
	Operation             sync.Mutex
}

// Handle refuses: review capture is not yet supported on Windows workers.
func (c *reviewCapture) Handle(context.Context, core.ReviewerRequest) (core.RelayResponseBody, error) {
	return nil, errors.New("review capture is not yet supported on Windows workers")
}
