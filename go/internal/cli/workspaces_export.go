package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

type workspaceExportArgs struct {
	workspace, destInstance, destDataDir *string
	remove, json                         bool
}

func (args *workspaceExportArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.positional("workspace", "Workspace name or ID to export; defaults to the sole workspace", storeOptional(&args.workspace))
	meta.option("dest_instance", "Destination instance name", storeOptional(&args.destInstance))
	meta.option("dest_data_dir", "Override the destination data directory", storeOptional(&args.destDataDir), pathValue())
	meta.flag(&args.remove, "remove", "Remove exported sessions, history, and files from the source instance after export succeeds")
	meta.flag(&args.json, "json", jsonHelp)
	meta.group("destination", true, false, "dest_instance", "dest_data_dir")
	leaf(cmd, run)
}

func workspacesExport(ctx context.Context, args workspaceExportArgs, requestedWorkspace *string) error {
	if args.json {
		speakEnglish()
	}
	opts := controller.WorkspaceExportOptions{DestInstance: args.destInstance, DestDataDir: args.destDataDir, Remove: args.remove}
	for _, arg := range []*string{args.workspace, requestedWorkspace} {
		if arg == nil {
			continue
		}
		name := strings.TrimSpace(*arg)
		if name == "" {
			return l10n.Errorf("workspace name or ID cannot be empty")
		}
		if opts.Workspace != nil && *opts.Workspace != name {
			return l10n.Errorf("conflicting workspace arguments %q and %q", *opts.Workspace, name)
		}
		opts.Workspace = &name
	}
	if !args.json {
		opts.OnStoppingDaemon = func() {
			fmt.Fprintln(os.Stderr, l10n.T("Stopping source daemon briefly to export workspace; running workers in other workspaces continue."))
		}
	}
	result, err := controller.ExportWorkspace(ctx, opts, cliDaemon{})
	// Publication can succeed even when removal or restart fails.
	if result == nil {
		return err
	}
	if args.json {
		return errors.Join(err, printJSON(result))
	}
	printReportLine(l10n.F("Exported workspace %s (%s) to %s.", result.WorkspaceName, result.WorkspaceID, result.DestDataDir))
	if result.DestInstance != nil {
		printReportLine(l10n.F("Destination instance: %s", *result.DestInstance))
		if result.DataDirOverrideActive {
			printReportLine(l10n.F("MJ_DATA_DIR is set. Open the destination with env -u MJ_DATA_DIR -u MJ_CONFIG_DIR %s", core.MjCommandForInstance(*result.DestInstance, "")))
		}
	}
	printReportLine(l10n.F("Database: %s", result.DestDatabasePath))
	printReportLine(l10n.F("Operational sessions: %d. History-only sessions: %d.", result.OperationalSessions, result.HistoryOnlySessions))
	printReportLine(l10n.F("Tool detail files: %d. Checkpoint archives: %d.", result.ToolDetailFiles, result.CheckpointArchives))
	printReportLine(l10n.F("Sessions with attachments: %d. Sessions with mirrors: %d.", result.AttachmentSessions, result.MirrorSessions))
	if result.RemovedFromSource {
		if result.WorkspaceRemoved {
			printReportLine(l10n.T("Removed the workspace and its sessions from the source instance."))
		} else {
			printReportLine(l10n.T("Removed the sessions from the source instance and kept the default workspace."))
		}
	}
	for _, warning := range result.CleanupWarnings {
		fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Cleanup warning: %s", warning)))
	}
	return err
}
