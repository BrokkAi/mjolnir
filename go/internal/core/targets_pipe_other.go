// Port of the non-Windows `readable` of mj-core/src/targets.rs's
// pollable_pipe.

//go:build !windows

package core

import (
	"os"
	"time"
)

// pipeReadable is true: Unix pipes take read deadlines, so the reader polls
// with those, and without either a read blocks until the pipe closes.
func pipeReadable(_ *os.File, _ time.Duration) bool {
	return true
}
