package githubrelevance

import (
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func webGPUAvailable() error {
	version, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return fmt.Errorf("read macOS version: %w", err)
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return fmt.Errorf("invalid macOS version %q", version)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return fmt.Errorf("invalid macOS version %q", version)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 || major < 14 {
		return fmt.Errorf("unsupported macOS version %q", version)
	}
	return nil
}
