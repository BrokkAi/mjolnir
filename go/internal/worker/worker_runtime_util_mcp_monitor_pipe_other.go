//go:build !linux

package worker

import "os"

// monitorPipeCapacity is the most a pipe holds: the largest macOS makes one,
// and more than Windows gives one by default. Neither lets a command enlarge
// a pipe it inherits.
func monitorPipeCapacity(*os.File) int { return 64 * 1024 }
