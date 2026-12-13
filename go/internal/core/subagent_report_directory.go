package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// PrepareSubagentReportDirectory creates and resolves a report directory on
// this machine, keeping a bare project's reports out of Git status.
func PrepareSubagentReportDirectory(directory string, excludeIn *string) (string, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	if excludeIn != nil {
		if err := AppendGitInfoExclude(*excludeIn, "/"+ProjectReportRootDir+"/"); err != nil {
			return "", fmt.Errorf("exclude sub-agent reports from Git status: %w", err)
		}
	}
	return Canonicalize(directory)
}

// ValidateWorkerRootFileName rejects names outside a worker root, and names
// that Windows would resolve to another file: it drops a trailing period or
// space, and a colon names an alternate data stream.
func ValidateWorkerRootFileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:`) ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("invalid worker root file name %q", name)
	}
	return nil
}

// RemoveWorkerRootFile removes one file in a stopped worker root.
func RemoveWorkerRootFile(root, name string) error {
	if err := ValidateWorkerRootFileName(name); err != nil {
		return err
	}
	path := filepath.Join(root, name)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("worker root file %q is a directory", name)
	}
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
