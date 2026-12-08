//go:build !windows

package controller

import (
	"fmt"
	"os"
	"syscall"
)

// pathDevice is the device number of the filesystem that holds path (Rust:
// `std::os::unix::fs::MetadataExt::dev`).
func pathDevice(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("no device number for %s", path)
	}
	return uint64(stat.Dev), nil
}
