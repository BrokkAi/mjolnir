//go:build linux

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func hostMemory() (string, uint64, error) {
	b, err := os.ReadFile("/proc/self/smaps_rollup")
	if err != nil {
		return "", 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "Anonymous:" {
			n, err := strconv.ParseUint(fields[1], 10, 64)
			return "host_anon_added_at_load_mib", n * 1024, err
		}
	}
	return "", 0, fmt.Errorf("Anonymous missing from smaps_rollup")
}
