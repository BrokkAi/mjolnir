//go:build !unix

package cli

// The Windows console has no Unix job control.
func stopIfBackground(uintptr) {}
