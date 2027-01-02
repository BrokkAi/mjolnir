package harnessinstall

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RiverAdapter locates the separately installed native adapter. RIVER_ACP_BINARY
// is the adapter's own override for the River Pilot daemon.
func RiverAdapter(environment map[string]string) (string, error) {
	if runtime.GOOS != "linux" {
		return "", errors.New(core.RiverTargetError)
	}
	command := environment["MJ_RIVER_ACP"]
	if command == "" {
		command = core.HarnessKindRiver.CLIBinaryName()
	} else if !filepath.IsAbs(command) {
		return "", errors.New("MJ_RIVER_ACP must be an absolute path to river-acp")
	}
	path, ok, err := FindCommandPath(command, environment)
	if err != nil {
		return "", err
	}
	if !ok || !filepath.IsAbs(path) {
		return "", errors.New("install river-acp on PATH or set MJ_RIVER_ACP to its absolute path in the profile environment")
	}
	return path, nil
}

// An in-place profile switch or a borrowed container must never create a
// second, ephemeral profile in the writable layer.
func checkRiverMount(home string) error {
	root := filepath.Dir(home)
	if !strings.HasPrefix(root, "/mnt/mj-river-") || home != root+"/home" {
		return errors.New(core.RiverTargetError)
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(mounts), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 5 && fields[4] == root && strings.HasPrefix(fields[5], "rw,") {
			return nil
		}
	}
	return errors.New("the selected River volume is missing or read-only in this container; suspend and resume on the profile's target")
}
