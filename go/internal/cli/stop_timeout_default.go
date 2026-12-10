//go:build !mjtesthooks

package cli

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

func testStopTimeout() time.Duration { return client.StopTimeout }
