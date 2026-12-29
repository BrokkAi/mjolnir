//go:build !windows

package worker

import "os"

// notifyExternalStop does nothing where a stop sends SIGTERM itself.
func notifyExternalStop(chan<- os.Signal) (func(), error) { return func() {}, nil }
