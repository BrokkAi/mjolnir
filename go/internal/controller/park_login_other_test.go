//go:build !linux

package controller

import "testing"

// Only Linux tests also observe the open with inotify.
func watchParkLogin(*testing.T, string) func() { return nil }
