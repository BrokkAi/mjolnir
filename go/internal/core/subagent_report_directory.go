package core

import (
	"fmt"
	"os"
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
