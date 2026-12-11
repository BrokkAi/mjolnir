package core

import (
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// RequireChildReportTarget holds Windows report-bearing child creation and
// parked-child wake until report cleanup and helper preparation are ready (#2051).
func RequireChildReportTarget(os SshHostOs) error {
	if os.IsWindows() {
		return errors.New(l10n.T("Creating Windows sub-agents with report folders and waking parked Windows sub-agents are temporarily unavailable."))
	}
	return nil
}
