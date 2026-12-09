//go:build unix

package main

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// processExistsOnOtherPlatform is processExists where there is no /proc: the
// process answers signal 0, and `ps` does not report it as a zombie.
func processExistsOnOtherPlatform(pid uint32) bool {
	if err := syscall.Kill(int(pid), 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	output, err := core.RunWithInput(exec.Command("ps", "-o", "stat=", "-p", strconv.FormatUint(uint64(pid), 10)), nil)
	if err != nil || !output.Status.Success() {
		return false
	}
	return !strings.HasPrefix(strings.TrimSpace(string(output.Stdout)), "Z")
}
