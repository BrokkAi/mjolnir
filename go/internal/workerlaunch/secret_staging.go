package workerlaunch

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CheckStagingChildren separates unused staging from entries still named
// by a child. Check arguments after checking ownership so a live owner
// can't start a child between the two observations.
func CheckStagingChildren(executor core.CommandExecutor, paths []string) (unused, busy []string, err error) {
	if len(paths) == 0 {
		return nil, nil, nil
	}
	running, ok := RunningProcessArguments(executor)
	if !ok {
		return nil, nil, errors.New("cannot check running processes for private staging")
	}
	for _, path := range paths {
		// The spelling of the data directory may differ (e.g. through a link).
		name := filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path))
		if slices.ContainsFunc(running, func(arguments string) bool { return strings.Contains(arguments, name) }) {
			busy = append(busy, path)
		} else {
			unused = append(unused, path)
		}
	}
	return unused, busy, nil
}
