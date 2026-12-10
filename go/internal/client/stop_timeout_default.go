//go:build !mjtesthooks

package client

import "time"

func stopTimeout() time.Duration { return StopTimeout }
