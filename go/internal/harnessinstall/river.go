package harnessinstall

import (
	"errors"
	"path/filepath"
	"runtime"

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
