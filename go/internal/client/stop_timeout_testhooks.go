//go:build mjtesthooks

package client

import (
	"os"
	"strconv"
	"time"
)

func stopTimeout() time.Duration {
	if ms, err := strconv.Atoi(os.Getenv("MJ_TEST_STOP_TIMEOUT_MS")); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return StopTimeout
}
