package core

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

// Leftover says what a temporary file or directory holds, which decides how
// loudly a failure to remove it is reported. Only the directories of
// CreateSecretStaging are swept later; elsewhere a failed cleanup leaves the
// path on disk until a person deletes it.
type Leftover int

const (
	// LeftoverScratch holds nothing that grants access: a spool, a staged
	// copy, a build directory. A failure is logged at WARN.
	LeftoverScratch Leftover = iota
	// LeftoverSecret holds credentials or a private key, a launch file or
	// staged profile that can carry them, or a recording of a person's
	// voice. A failure is logged at ERROR, because a person has to delete it.
	LeftoverSecret
)

// SecretStagingDir is the absolute path of the directory that holds this data
// directory's staging directories: a program that is given one can run in
// another working directory.
func SecretStagingDir() (string, error) {
	return filepath.Abs(CurrentDataLayout().StagingDir())
}

// CreateSecretStaging creates a private directory for files that can carry
// credentials or a person's voice while the daemon uses them. Only the daemon may call it: the
// caller removes the directory with RemoveAllLeftover, and the next daemon of
// this data directory removes what a daemon that died left behind. It leaves a
// directory alone while the arguments of a running process name it, so a
// program that uses the directory must have the path in its arguments, or run in
// it under CaptureUntilOwnerExits, whose guard has.
func CreateSecretStaging() (string, error) {
	if err := EnsureMayControlStore(CurrentDataLayout().Root(), "stage private files in this data directory"); err != nil {
		return "", err
	}
	parent, err := SecretStagingDir()
	if err != nil {
		return "", err
	}
	if err := CreateOwnerOnlyDirectory(parent); err != nil {
		return "", err
	}
	return os.MkdirTemp(parent, "")
}

// RemoveLeftover removes a temporary file the caller no longer needs and
// reports a failure; a path that is already gone is not a failure. It is for
// cleanup whose failure must not change the caller's result.
func RemoveLeftover(path string, kind Leftover) {
	reportLeftover(path, kind, os.Remove(path))
}

// RemoveAllLeftover is RemoveLeftover for a directory tree. It returns whether
// the tree is gone.
func RemoveAllLeftover(path string, kind Leftover) bool {
	err := os.RemoveAll(path)
	if errors.Is(err, fs.ErrPermission) {
		err = RemoveOwnedDirAllChecked(path)
	}
	return reportLeftover(path, kind, err)
}

// reportLeftover returns whether path is gone, and logs err when it is not.
func reportLeftover(path string, kind Leftover, err error) bool {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return true
	}
	switch kind {
	case LeftoverSecret:
		slog.Error("could not remove a temporary path that may hold private data; delete it by hand",
			"path", path, "error", err.Error())
	default:
		slog.Warn("could not remove a temporary path; it stays on disk", "path", path, "error", err.Error())
	}
	return false
}
