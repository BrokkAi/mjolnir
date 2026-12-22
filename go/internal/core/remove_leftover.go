package core

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
)

// Leftover says what a temporary file or directory holds, which decides how
// loudly a failure to remove it is reported. Nothing sweeps temporary files
// later, so a failed cleanup leaves the path on disk until a person deletes
// it.
type Leftover int

const (
	// LeftoverScratch holds nothing that grants access: a spool, a staged
	// copy, a build directory. A failure is logged at WARN.
	LeftoverScratch Leftover = iota
	// LeftoverSecret holds credentials or a private key, or a launch file
	// or staged profile that can carry them. A failure is logged at ERROR,
	// because a person has to delete it.
	LeftoverSecret
)

// RemoveLeftover removes a temporary file the caller no longer needs and
// reports a failure; a path that is already gone is not a failure. It is for
// cleanup whose failure must not change the caller's result.
func RemoveLeftover(path string, kind Leftover) {
	reportLeftover(path, kind, os.Remove(path))
}

// RemoveAllLeftover is RemoveLeftover for a directory tree.
func RemoveAllLeftover(path string, kind Leftover) {
	err := os.RemoveAll(path)
	if errors.Is(err, fs.ErrPermission) {
		err = RemoveOwnedDirAllChecked(path)
	}
	reportLeftover(path, kind, err)
}

func reportLeftover(path string, kind Leftover, err error) {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return
	}
	switch kind {
	case LeftoverSecret:
		slog.Error("could not remove a temporary path that may hold credentials; delete it by hand",
			"path", path, "error", err.Error())
	default:
		slog.Warn("could not remove a temporary path; it stays on disk", "path", path, "error", err.Error())
	}
}
