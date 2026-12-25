// `mj update`: install the latest release of this install's channel, or the
// release `--to` names.
//
// The startup update check asks before it changes anything, and needs a
// terminal to ask on. This command is the same update for a caller without
// one, such as a script. The desktop app runs `mj update --to <its own
// version> --json` when it starts, so the `mj` it drives is the release the
// person chose by updating the app. It replaces files only. The running
// daemon is replaced by the next `mj` command that connects to it, as after
// any other update.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

// updateArgs are the arguments of `mj update`.
type updateArgs struct {
	// to is the release to install instead of the latest.
	to *string
	// json prints one JSON object that says what happened, for a program.
	json bool
}

// bind declares the command on cmd.
func (args *updateArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("to", "Install this release instead of the latest. An mj that is already that release or a later one is left as it is", storeOptional(&args.to), withValueName("VERSION"))
	meta.flag(&args.json, "json", "Print one JSON object that says what happened, for a program")
	leaf(cmd, run)
}

// updateReport is what `mj update --json` prints. The desktop app reads it
// (`parseUpdate` in desktop/electron/daemon.ts), so a field keeps its name
// and its meaning.
type updateReport struct {
	// Outcome is `up_to_date`, `updated`, `manual` or `development_build`.
	Outcome string `json:"outcome"`
	// Current is the version of the `mj` that ran the command.
	Current string `json:"current"`
	// Latest is the newer version: installed when Outcome is `updated`,
	// waiting for the person when it is `manual`.
	Latest string `json:"latest,omitempty"`
	// Command is what the person runs to move to Latest, when only they can.
	Command string `json:"command,omitempty"`
}

func updateReportOf(outcome controller.UpdateOutcome, current string) updateReport {
	switch outcome := outcome.(type) {
	case controller.UpdateOutcomeUpToDate:
		return updateReport{Outcome: "up_to_date", Current: current}
	case controller.UpdateOutcomeUpdated:
		return updateReport{Outcome: "updated", Current: current, Latest: outcome.Latest}
	case controller.UpdateOutcomeManual:
		return updateReport{Outcome: "manual", Current: current, Latest: outcome.Latest, Command: outcome.Command}
	case controller.UpdateOutcomeDevelopmentBuild:
		return updateReport{Outcome: "development_build", Current: current}
	}
	panic(fmt.Sprintf("unknown update outcome %T", outcome))
}

// updateSummary says what happened to a person.
func updateSummary(outcome controller.UpdateOutcome, current string) string {
	switch outcome := outcome.(type) {
	case controller.UpdateOutcomeUpToDate:
		return l10n.F("mj %s is up to date.", current)
	case controller.UpdateOutcomeUpdated:
		return l10n.F("Updated mj from %s to %s.", current, outcome.Latest)
	case controller.UpdateOutcomeManual:
		return l10n.F("mj %s is available; this is %s. Run: %s", outcome.Latest, current, outcome.Command)
	case controller.UpdateOutcomeDevelopmentBuild:
		return l10n.F("mj %s is a development build. Build it again to update it.", current)
	}
	panic(fmt.Sprintf("unknown update outcome %T", outcome))
}

func runUpdate(ctx context.Context, args updateArgs) error {
	current := core.PackageVersion
	if args.json {
		// The report, and an error beside it, are for a program.
		speakEnglish()
		// Standard output carries the report alone; what the download or the
		// package manager prints goes to standard error.
		outcome, err := controller.UpdateNow(ctx, args.to, os.Stderr)
		if err != nil {
			return err
		}
		body, err := json.Marshal(updateReportOf(outcome, current))
		if err != nil {
			return err
		}
		fmt.Println(string(body))
		return nil
	}
	outcome, err := controller.UpdateNow(ctx, args.to, os.Stdout)
	if err != nil {
		return err
	}
	printReportLine(updateSummary(outcome, current))
	if updated, ok := outcome.(controller.UpdateOutcomeUpdated); ok {
		if host, remote := controller.SSHDaemonHost(); remote {
			printReportLine(l10n.F("Your daemon runs over SSH on %s, which must also be updated to %s to connect.", host, updated.Latest))
		}
	}
	return nil
}
