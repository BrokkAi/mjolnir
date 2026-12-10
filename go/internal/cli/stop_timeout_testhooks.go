//go:build mjtesthooks

package cli

import (
	"os"
	"strconv"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

func testStopTimeout() time.Duration {
	if ms, err := strconv.Atoi(os.Getenv("MJ_TEST_STOP_TIMEOUT_MS")); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return client.StopTimeout
}
