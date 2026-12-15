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

// RemoveSubagentReports removes child reports beneath the recorded placement.
func RemoveSubagentReports(root, expectedRoot string, ids []string) error {
	targetOS := SshHostOsPosix
	if runtime.GOOS == "windows" {
		targetOS = SshHostOsWindows
	}
	if err := ValidateSubagentReportRoot(targetOS, root); err != nil {
		return err
	}
	if expectedRoot == "" {
		expectedRoot = root
	}
	if err := ValidateSubagentReportRoot(targetOS, expectedRoot); err != nil {
		return err
	}
	if err := ValidateSubagentReportIDs(ids); err != nil {
		return err
	}
	anchor, path := reportRootLayout(filepath.Clean(root))
	expectedAnchor, expectedPath := reportRootLayout(filepath.Clean(expectedRoot))
	if !slices.Equal(path, expectedPath) {
		return errors.New("report root layout does not match its placement")
	}
	trusted, err := os.OpenRoot(expectedAnchor)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer trusted.Close() //nolint:errcheck // read-only directory handle
	actual, err := os.OpenRoot(anchor)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer actual.Close() //nolint:errcheck // read-only directory handle
	trustedInfo, err := trusted.Stat(".")
	if err != nil {
		return err
	}
	actualInfo, err := actual.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(trustedInfo, actualInfo) {
		return errors.New("report root does not match its placement")
	}
	parent := trusted
	var intermediate *os.Root
	if len(path) == 2 {
		intermediate, err = checkedReportDirectory(parent, path[0])
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer intermediate.Close() //nolint:errcheck // read-only directory handle
		parent = intermediate
	}
	name := path[len(path)-1]
	report, err := checkedReportDirectory(parent, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	empty, removalErr := removeOpenSubagentReports(report, ids)
	if empty {
		if err := removeEmptyReportDirectory(parent, report, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removalErr = errors.Join(removalErr, err)
		}
	}
	if err := report.Close(); err != nil {
		removalErr = errors.Join(removalErr, err)
	}
	return removalErr
}

// removeEmptyReportDirectory checks the name again while the verified directory
// stays open. Root.Remove with a trailing separator rejects an ordinary file;
// Go has no atomic same-directory-only removal relative to an os.Root.
func removeEmptyReportDirectory(parent, report *os.Root, name string) error {
	info, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if ModeIsLink(info.Mode()) || !info.IsDir() {
		return fmt.Errorf("report path %q changed during removal", name)
	}
	opened, err := report.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("report path %q changed during removal", name)
	}
	return parent.Remove(name + string(filepath.Separator))
}

// reportRootLayout is called only after validating the whole suffix.
func reportRootLayout(root string) (string, []string) {
	if filepath.Base(root) == ReportRootDir {
		return filepath.Dir(root), []string{ReportRootDir}
	}
	return filepath.Dir(filepath.Dir(root)), []string{".mj", "agents"}
}

// checkedReportDirectory binds a non-link directory's name to its opened handle.
func checkedReportDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	return openCheckedReportDirectory(parent, name, info)
}

// openCheckedReportDirectory compares the earlier check with the opened object.
func openCheckedReportDirectory(parent *os.Root, name string, info os.FileInfo) (*os.Root, error) {
	if ModeIsLink(info.Mode()) || !info.IsDir() {
		return nil, fmt.Errorf("refusing redirected or non-directory report path %q", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := child.Stat(".")
	if err != nil {
		_ = child.Close()
		return nil, err
	}
	if !os.SameFile(info, opened) {
		_ = child.Close()
		return nil, fmt.Errorf("report path %q changed during removal", name)
	}
	return child, nil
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
