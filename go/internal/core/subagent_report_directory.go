package core

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

// ValidateWorkerRootFileName rejects names outside a worker root.
func ValidateWorkerRootFileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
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

// ValidateSubagentReportRoot checks the report-root suffix and traversal components using target rules.
func ValidateSubagentReportRoot(targetOS SshHostOs, root string) error {
	parts := ComponentsForSSH(targetOS, root)
	for _, part := range parts {
		if part == "." || part == ".." {
			return fmt.Errorf("sub-agent report root contains traversal: %s", RustDebugString(root))
		}
	}
	project := ComponentsForSSH(SshHostOsPosix, ProjectReportRootDir)
	if !(len(parts) > 0 && parts[len(parts)-1] == ReportRootDir) && !(len(parts) >= len(project) && slices.Equal(parts[len(parts)-len(project):], project)) {
		return fmt.Errorf("invalid sub-agent report root %s", RustDebugString(root))
	}
	return nil
}

// ValidateSubagentReportIDs permits only hexadecimal child identifiers.
func ValidateSubagentReportIDs(ids []string) error {
	for _, id := range ids {
		if id == "" {
			return fmt.Errorf("invalid sub-agent report child id %s", RustDebugString(id))
		}
		for _, c := range id {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return fmt.Errorf("invalid sub-agent report child id %s", RustDebugString(id))
			}
		}
	}
	return nil
}

// RemoveSubagentReports removes only the named child reports on this machine.
func RemoveSubagentReports(root string, ids []string) error {
	targetOS := SshHostOsPosix
	if runtime.GOOS == "windows" {
		targetOS = SshHostOsWindows
	}
	if err := ValidateSubagentReportRoot(targetOS, root); err != nil {
		return err
	}
	if err := ValidateSubagentReportIDs(ids); err != nil {
		return err
	}
	root = filepath.Clean(root)
	parts := ComponentsForSSH(targetOS, root)
	if len(parts) >= 2 && parts[len(parts)-2] == ".mj" && parts[len(parts)-1] == "agents" {
		info, err := os.Lstat(filepath.Dir(root))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err == nil && ModeIsLink(info.Mode()) {
			return errors.New("refusing a symlinked report root")
		}
	}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if ModeIsLink(info.Mode()) {
		return errors.New("refusing a symlinked report root")
	}
	if !info.IsDir() {
		return fmt.Errorf("report root is not a directory: %s", root)
	}
	parent, err := os.OpenRoot(filepath.Dir(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close() //nolint:errcheck // read-only directory handle
	report, err := parent.OpenRoot(filepath.Base(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	empty, removalErr := removeOpenSubagentReports(report, ids)
	if err := report.Close(); err != nil {
		removalErr = errors.Join(removalErr, err)
	}
	if empty {
		if err := parent.Remove(filepath.Base(root)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removalErr = errors.Join(removalErr, err)
		}
	}
	return removalErr
}

// removeOpenSubagentReports operates relative to the checked report root.
func removeOpenSubagentReports(root *os.Root, ids []string) (bool, error) {
	var removalErr error
	for _, id := range ids {
		if err := root.RemoveAll(id); err != nil {
			removalErr = errors.Join(removalErr, fmt.Errorf("remove reports for %s: %w", id, err))
		}
	}
	dir, err := root.Open(".")
	if err != nil {
		return false, errors.Join(removalErr, err)
	}
	defer dir.Close() //nolint:errcheck // read-only directory handle
	_, err = dir.ReadDir(1)
	if errors.Is(err, io.EOF) {
		return true, removalErr
	}
	if err != nil {
		return false, errors.Join(removalErr, err)
	}
	return false, removalErr
}
