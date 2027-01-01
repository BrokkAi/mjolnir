// Port of mj-cli/src/import.rs: the arguments of `mj import`, adopting a
// native coding-agent session from the command line as a stopped Mjolnir
// session, and the dashboard's background import (spawnDashboardImport; its
// helpers are in import_dashboard.go).
//
// One implementation serves every harness: the `mj import <harness>`
// subcommands differ only in which agent home they read and what they call
// the session file, and the dashboard's background import runs the same steps
// with progress reporting and cancellation.

package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

const importCancelledMessage l10n.Text = "Import cancelled; no Mjolnir files were changed."

const dirtyImportWarning l10n.Text = "These Git checkouts have uncommitted changes:"

// leftOutCheckoutsWarning heads the edited checkouts an import leaves out.
const leftOutCheckoutsWarning l10n.Text = "Only one checkout of each repository is imported. These other checkouts the session changed stay outside the import:"

// leftOutCheckoutLine names a left-out checkout and the checkout of its
// repository the import reads instead.
func leftOutCheckoutLine(checkout [2]string) string {
	return l10n.F("%s — the import uses %s", checkout[0], checkout[1])
}

// A history-only scan has no harness subcommand or workspace.
type importArgs struct {
	historyOnly bool
	harness     core.HarnessKind
	args        nativeImportArgs
}

// workspace is the workspace named with the command.
func (args *importArgs) workspace() workspaceName { return args.args.workspace }

// nativeImportArgs are the arguments every `mj import <harness>` subcommand
// takes. The harness is the subcommand name, so the remaining options are
// shared. One of session and latest is required (the group
// `import-session-selection`).
type nativeImportArgs struct {
	// session is the native session UUID to import.
	session *string
	// latest imports the most recently modified session.
	latest bool
	// profile is the daemon profile to associate with the session. Needed
	// when several enabled profiles run this harness.
	profile *string
	// bundle is an existing configured bundle to associate with the imported
	// session.
	bundle *string
	// path is the project directory on the daemon host (defaults to the
	// recorded directory).
	path *string
	// title is the title displayed in Mjolnir's dashboard.
	title *string
	// allowDirtyLocal proceeds after acknowledging dirty detected Git roots
	// (`--allow-dirty`, alias `--allow-dirty-local`).
	allowDirtyLocal bool
	// allowOmittedNonGit proceeds after acknowledging edited non-Git or
	// scratch directories will be omitted.
	allowOmittedNonGit bool
	// reviewers is each reviewer model and optional effort (`--reviewer
	// MODEL[:EFFORT]`); a final colon suffix is effort only for known
	// efforts (minimal, low, medium, high, xhigh, max); a trailing colon
	// escapes it. Repeat up to three times.
	reviewers []string
	// review is whether the imported session is reviewed before push
	// (`push`) or not (`off`). Omitted follows `[review]`: review runs when
	// reviewers are configured.
	review    *string
	workspace workspaceName
}

// bind declares the import subcommands on cmd; run runs the parsed command.
func (args *importArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	var all bool
	meta.flag(&all, "all", "Scan all enabled profiles on the daemon host once (requires --history-only)", requires("history_only"))
	meta.flag(&args.historyOnly, "history_only", "Index native sessions for search without creating managed sessions (requires --all)", requires("all"))
	for _, harness := range []struct {
		name    string
		about   l10n.Text
		kind    core.HarnessKind
		aliases []string
	}{
		{"claude", "Import a session created by vanilla Claude Code", core.HarnessKindClaude, nil},
		{"codex", "Import a session created by vanilla Codex", core.HarnessKindCodex, nil},
		{"kimi", "Import a session created by vanilla Kimi Code", core.HarnessKindKimi, nil},
		{"grok", "Import a session created by vanilla Grok Build", core.HarnessKindGrok, nil},
		{"muse", "Import a session created by Muse Code", core.HarnessKindMuse, nil},
		{"antigravity", "Import a session from Antigravity CLI", core.HarnessKindAntigravity, []string{"agy"}},
		{"opencode", "Import a session from OpenCode", core.HarnessKindOpenCode, nil},
		{"dsh", "Import a session from dsh-acp", core.HarnessKindDsh, nil},
	} {
		var native nativeImportArgs
		harnessCmd := subcommand(harness.name, harness.about)
		harnessCmd.Aliases = harness.aliases
		meta.subcommand(harnessCmd)
		native.bind(harnessCmd)
		leaf(harnessCmd, func() error {
			if args.historyOnly {
				return &UsageError{
					Kind: ErrorKindArgumentConflict, Command: cmd,
					Message: l10n.F("the argument '%s' cannot be used with '%s'", "--all --history-only", harness.name),
				}
			}
			args.harness, args.args = harness.kind, native
			return run()
		})
	}
	group(cmd, false, func() error {
		if !args.historyOnly {
			return &helpRequested{command: cmd}
		}
		return run()
	})
}

func indexNativeHistory(ctx context.Context, api *client.HttpDaemonClient) error {
	fmt.Fprintln(os.Stderr, l10n.T("Scanning native sessions…"))
	status, err := api.IndexNativeHistory(ctx)
	if err != nil {
		return err
	}
	if failed, ok := status.Outcome.(client.WikiSyncOutcomeFailed); ok {
		return l10n.Errorf("Index sync failed: %s", failed.Reason)
	}
	if status.Target == nil || status.Successful != *status.Target {
		return l10n.Errorf("Native session indexing did not finish successfully.")
	}
	fmt.Println(l10n.T("Native session history indexed."))
	return nil
}

// bind declares the shared import options on cmd.
func (args *nativeImportArgs) bind(cmd *cobra.Command) {
	meta := clapOf(cmd)
	meta.option("session", "Native session UUID to import", storeOptional(&args.session))
	meta.flag(&args.latest, "latest", "Import the most recently modified session")
	meta.option("profile", "Daemon profile to associate with the session. Needed when several enabled profiles run this harness", storeOptional(&args.profile))
	meta.option("bundle", "Existing configured bundle to associate with the imported session", storeOptional(&args.bundle))
	meta.option("path", "Project directory on the daemon host (defaults to the recorded directory)", storeOptional(&args.path), pathValue())
	meta.option("title", "Title displayed in Mjolnir's dashboard", storeOptional(&args.title))
	meta.flag(&args.allowDirtyLocal, "allow_dirty_local", "Proceed after acknowledging dirty detected Git roots", withLong("allow-dirty"), visibleAlias("allow-dirty-local"))
	meta.flag(&args.allowOmittedNonGit, "allow_omitted_non_git", "Proceed after acknowledging edited non-Git directories, scratch repositories and other checkouts of an imported repository will be omitted")
	meta.option("reviewers", "Reviewer model and optional effort; final colon suffix is effort only for known efforts (minimal, low, medium, high, xhigh, max); trailing colon escapes it. Repeat up to three times", appendString(&args.reviewers),
		withLong("reviewer"), withValueName("[HARNESS:]MODEL[:EFFORT]"), multiple())
	meta.option("review", "Whether the imported session is reviewed before push (`push`) or not (`off`). Omitted follows `[review]`: review runs when reviewers are configured", storeOptional(&args.review), withValueName("off|push"))
	args.workspace.bind(cmd)
	meta.group("import-session-selection", true, false, "session", "latest")
}

// importCommand is `mj import`: the harness the subcommand names, and the
// arguments it took.
func importCommand(args importArgs, workspaceID string) error {
	config, err := daemonConfig(context.Background())
	if err != nil {
		return err
	}
	source, err := importSource(&config, args.harness, args.args.profile)
	if err != nil {
		return err
	}
	_, err = importNative(args.harness, args.args, &source, workspaceID, &config)
	return err
}

// daemonConfig reads the configuration from the daemon that owns it. Import
// runs on a blocking task, so this can wait for the daemon.
func daemonConfig(ctx context.Context) (core.Config, error) {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return core.Config{}, err
	}
	defer daemon.Close()
	return daemon.Config(ctx)
}

// importSourceChoice is where one import reads its session from.
type importSourceChoice struct {
	// profileID is the daemon profile used for registration, when one is.
	profileID *string
	home      string
}

// importSource selects the default client home and registration profile;
// local profile homes are added by clientNativeHomes.
func importSource(config *core.Config, harness core.HarnessKind, requested *string) (importSourceChoice, error) {
	if requested != nil {
		profile, err := config.NamedProfile(*requested)
		if err != nil {
			return importSourceChoice{}, err
		}
		if profile.Kind != harness {
			return importSourceChoice{}, l10n.Errorf("profile %s runs %s, not %s",
				core.RustDebugString(*requested), profile.Kind.DisplayName(), harness.DisplayName())
		}
		home, err := harnessConfigHome(harness)
		if err != nil {
			return importSourceChoice{}, err
		}
		profileID := *requested
		return importSourceChoice{profileID: &profileID, home: home}, nil
	}
	// The configured profiles are in id order, as Rust's BTreeMap is.
	var candidates []string
	for _, profileID := range slices.Sorted(maps.Keys(config.Profiles)) {
		profile := config.Profiles[profileID]
		if profile.Enabled && profile.Kind == harness {
			candidates = append(candidates, profileID)
		}
	}
	switch len(candidates) {
	case 0:
		home, err := harnessConfigHome(harness)
		if err != nil {
			return importSourceChoice{}, err
		}
		return importSourceChoice{home: home}, nil
	case 1:
		home, err := harnessConfigHome(harness)
		if err != nil {
			return importSourceChoice{}, err
		}
		return importSourceChoice{profileID: &candidates[0], home: home}, nil
	}
	return importSourceChoice{}, l10n.Errorf("several profiles run %s; select the registration profile with --profile: %s",
		harness.DisplayName(), strings.Join(candidates, ", "))
}

// indexedImportSource resolves the indexed source when its home is available
// on this machine.
func indexedImportSource(config *core.Config, harness core.HarnessKind, indexedPath string, defaultHome string, sharesMachine bool) importSourceChoice {
	source := importSourceChoice{home: defaultHome}
	if !sharesMachine {
		return source
	}
	file := mjimport.NativeSourceFile(harness, indexedPath)
	for id, profile := range config.EnabledProfiles() {
		if profile.Kind != harness {
			continue
		}
		root, nested := harness.NestedDataDir(profile.Home)
		if !nested {
			root = profile.Home
		}
		contains := core.PathStartsWith(file, root)
		if !contains {
			if canonical, err := core.Canonicalize(root); err == nil {
				contains = core.PathStartsWith(file, canonical)
			}
		}
		if contains {
			profileID := id
			return importSourceChoice{profileID: &profileID, home: profile.Home}
		}
	}
	if harness == core.HarnessKindDsh && mjimport.NativeSourceImportIssue(harness, file) == nil {
		if parent, ok := mjimport.PathParent(file); ok {
			if dataDir, ok := mjimport.PathParent(parent); ok && dataDir != "" {
				source.home = dataDir
			}
		}
	}
	return source
}

// importNamedNativeSession adopts one named native session, answering with
// the Mjolnir session id the import produced, or nil when the person
// declined the safety prompt.
func importNamedNativeSession(harness core.HarnessKind, nativeSessionID string, indexedPath string, workspaceID string) (*string, error) {
	config, err := daemonConfig(context.Background())
	if err != nil {
		return nil, err
	}
	home, err := harnessConfigHome(harness)
	if err != nil {
		return nil, err
	}
	shares, err := daemonSharesThisMachine(context.Background())
	if err != nil {
		return nil, err
	}
	source := indexedImportSource(&config, harness, indexedPath, home, shares)
	return importNative(harness, nativeImportArgs{session: &nativeSessionID}, &source, workspaceID, &config)
}

// importLabel is how the CLI names a harness while it reports what it
// selected.
func importLabel(harness core.HarnessKind) string {
	switch harness {
	case core.HarnessKindClaude:
		return "Claude"
	case core.HarnessKindCodex:
		return "Codex"
	case core.HarnessKindKimi:
		return "Kimi"
	case core.HarnessKindGrok:
		return "Grok Build"
	case core.HarnessKindMuse:
		return "Muse Code"
	case core.HarnessKindMuseNative:
		return "Muse Code (native)"
	case core.HarnessKindOpenCode:
		return "OpenCode"
	case core.HarnessKindDsh:
		return "DSH"
	case core.HarnessKindAntigravity:
		return "Antigravity"
	case core.HarnessKindMcode:
		return "MiniMax Code"
	case core.HarnessKindRiver:
		return harness.DisplayName()
	case core.HarnessKindVibe:
		return "Mistral Vibe"
	case core.HarnessKindCopilot:
		return "Copilot CLI"
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

// importNative adopts one native session from the command line. Every harness
// takes these same steps; only the locator and the importer differ.
func importNative(harness core.HarnessKind, args nativeImportArgs, source *importSourceChoice, workspaceID string, config *core.Config) (*string, error) {
	review, err := sessionReview(args.review, args.reviewers)
	if err != nil {
		return nil, err
	}
	importConfig := cloneImportConfig(config)
	var selection mjimport.ClaudeSessionSelection = mjimport.ClaudeSessionSelectionLatest{}
	if args.session != nil {
		selection = mjimport.ClaudeSessionSelectionNativeSessionID(*args.session)
	}
	var profileHome *string
	if source.profileID != nil {
		if profile, ok := importConfig.Profiles[*source.profileID]; ok {
			profileHome = &profile.Home
		}
	}
	shares, err := daemonSharesThisMachine(context.Background())
	if err != nil {
		return nil, err
	}
	homes, err := clientNativeHomes(harness, profileHome, shares)
	if err != nil {
		return nil, err
	}
	homes[0] = source.home
	home, located, err := locateClientNativeSession(harness, homes, selection)
	if err != nil {
		return nil, err
	}
	// Printed before anything is read or written, so a `--latest` that picked
	// the wrong session is seen before it is imported.
	sourceFile := mjimport.NativeSourceFile(harness, located.SourcePath)
	if source.profileID != nil {
		printReportLine(l10n.F("Selected %s session %s at %s (profile %s)",
			importLabel(harness), located.NativeSessionID, sourceFile, *source.profileID))
	} else {
		printReportLine(l10n.F("Selected %s session %s at %s", importLabel(harness), located.NativeSessionID, sourceFile))
	}
	transcript, err := mjimport.ReadNativeTranscript(harness, located.SourcePath)
	if err != nil {
		return nil, err
	}
	printReportLine(l10n.F("Original cwd: %s", transcript.Cwd))

	// Import only adds its session; the daemon persists it. The store is the
	// daemon's alone.
	state := core.NewStateState()
	targets, err := mjimport.SessionEditTargetsFor(&transcript, home)
	if err != nil {
		return nil, err
	}
	// Resolve the bundle against the daemon's configuration. The daemon
	// writes a synthesized one with the session, so the client never edits
	// the configuration file. The bundle decides which checkouts the import
	// reads, so it is resolved before the safety warnings name them.
	bundleID, synthesized, err := resolveImportBundle(&importConfig, &targets, args.bundle)
	if err != nil {
		return nil, err
	}
	resolvedBundle := importConfig.Bundles[bundleID]
	proceed, err := confirmImportSafety(&targets, &resolvedBundle, args.allowDirtyLocal, args.allowOmittedNonGit)
	if err != nil {
		return nil, err
	}
	if !proceed {
		fmt.Println(importCancelledMessage.T())
		return nil, nil
	}
	archiveDirectory, err := os.MkdirTemp("", "")
	if err != nil {
		return nil, l10n.Errorf("create import staging directory: %w", err)
	}
	// Dropping Rust's TempDir removes the staged archive on every exit.
	defer func() { _ = os.RemoveAll(archiveDirectory) }()
	var projectRoot *string
	if args.path != nil {
		root := *args.path
		projectRoot = &root
	}
	imported, err := mjimport.ImportNativeSession(&importConfig, &state, mjimport.NativeImportRequest{
		DaemonProjectRoot: projectRoot,
		Harness:           harness,
		HarnessHome:       home,
		NativeSessionID:   located.NativeSessionID,
		SourcePath:        located.SourcePath,
		Transcript:        &transcript,
		BundleID:          bundleID,
		ProfileID:         source.profileID,
		Title:             args.title,
		ArchiveDirectory:  archiveDirectory,
	}, nil)
	if err != nil {
		return nil, err
	}
	session := state.Sessions.GetMut(imported.SessionID)
	if session == nil {
		return nil, errors.New("import did not add its session to controller state") //l10n:ignore internal invariant: the importer always adds the session it returns
	}
	session.WorkspaceID = workspaceID
	review, notice := importReview(&importConfig, review)
	session.Review = nil
	if review != nil {
		session.Review = &review
	}
	if err := persistImportedSession(*session, importedBundleMetadata(&imported, synthesized)); err != nil {
		return nil, err
	}
	printReportLine(importSuccessMessage(&imported))
	if len(imported.UnverifiedSources) > 0 {
		fmt.Fprintln(os.Stderr, core.VisibleReport(importWarning(imported.UnverifiedSources)))
	}
	if notice != nil {
		if err := writeStartNotice(os.Stderr, *notice); err != nil {
			return nil, err
		}
	}
	sessionID := imported.SessionID
	return &sessionID, nil
}

// importReview stores the choice as requested; the automatic rules apply at
// every launch, and this reports what they do to this one.
func importReview(config *core.Config, review core.SessionReview) (core.SessionReview, *string) {
	off, ok := core.AutomaticReviewOffFor(&config.Review, review, false)
	if !ok {
		return review, nil
	}
	notice := off.Notice("").In(l10n.Current())
	return review, &notice
}

func importWarning(sources []mjimport.UnverifiedImportSource) string {
	named := make([]string, 0, len(sources))
	for _, source := range sources {
		named = append(named, source.RepositoryID+" ("+source.Source+")")
	}
	return l10n.F("Could not verify %s. The import used local remote-tracking refs. Resuming in a workspace may fail if a branch was deleted or rewritten on the server.", strings.Join(named, ", "))
}

// importedNotice is the dashboard's one notice for a finished import. The
// bar is one line, so the caveat leads and the repository list ends it.
func importedNotice(harness string, nativeSessionID string, sources []mjimport.UnverifiedImportSource) string {
	if len(sources) == 0 {
		return l10n.F("Imported %s session %s.", harness, nativeSessionID)
	}
	repositories := make([]string, 0, len(sources))
	for _, source := range sources {
		repositories = append(repositories, source.RepositoryID)
	}
	return l10n.F("Resuming in a workspace may fail because the import could not check its sources. Imported %s session %s; unchecked repositories: %s.", harness, nativeSessionID, strings.Join(repositories, ", "))
}

// importedUnopenedNotice is importedNotice for an import whose session the
// dashboard could not open: err says why, and Sessions lists the session.
func importedUnopenedNotice(harness string, nativeSessionID string, sources []mjimport.UnverifiedImportSource, err error) string {
	if len(sources) == 0 {
		return l10n.F("Imported %s session %s, but could not open it: %s. Open it from Sessions.", harness, nativeSessionID, client.FailureText(err))
	}
	repositories := make([]string, 0, len(sources))
	for _, source := range sources {
		repositories = append(repositories, source.RepositoryID)
	}
	return l10n.F("Resuming in a workspace may fail because the import could not check its sources. Imported %s session %s, but could not open it: %s. Open it from Sessions. Unchecked repositories: %s.", harness, nativeSessionID, client.FailureText(err), strings.Join(repositories, ", "))
}

func importSuccessMessage(imported *mjimport.ImportedClaudeSession) string {
	return l10n.F("Imported %s as Mjolnir session %s (bundle %s)", imported.NativeSessionID, imported.SessionID, imported.BundleID)
}

// resolveImportBundle chooses the project an import records its session
// under. A project the import synthesized is added to config and returned;
// it is nil when config already has the project.
func resolveImportBundle(config *core.Config, targets *mjimport.SessionEditTargets, requestedBundle *string) (string, *core.ProjectBundle, error) {
	resolution, err := mjimport.ResolveBundle(config, targets, requestedBundle)
	if err != nil {
		return "", nil, err
	}
	switch resolved := resolution.(type) {
	case mjimport.BundleResolutionExisting:
		return string(resolved), nil, nil
	case mjimport.BundleResolutionSynthesized:
		config.ReplaceBundle(resolved.ID, resolved.Bundle)
		bundle := resolved.Bundle
		return resolved.ID, &bundle, nil
	}
	panic(fmt.Sprintf("unknown bundle resolution %T", resolution))
}

// importedBundleMetadata is the project the daemon saves with an imported
// session: the one the import remapped or synthesized. It is nil for a
// project the import found configured, which the daemon must still have, so
// a removal that commits first refuses the import instead of being undone.
func importedBundleMetadata(imported *mjimport.ImportedClaudeSession, synthesized *core.ProjectBundle) *client.ImportedBundle {
	switch {
	case imported.RemappedBundle != nil:
		return &client.ImportedBundle{BundleID: imported.BundleID, Bundle: *imported.RemappedBundle}
	case synthesized != nil:
		return &client.ImportedBundle{BundleID: imported.BundleID, Bundle: *synthesized}
	}
	return nil
}

func confirmImportSafety(targets *mjimport.SessionEditTargets, bundle *core.ProjectBundle, allowDirty bool, allowOmittedNonGit bool) (bool, error) {
	issues, err := mjimport.ImportSafetyIssuesFor(targets, bundle)
	if err != nil {
		return false, err
	}
	needsDirty := len(issues.DirtyGitRoots) > 0 && !allowDirty
	needsOmitted := len(issues.OmittedNonGitDirs) > 0 && !allowOmittedNonGit
	needsScratch := len(issues.ScratchGitRoots) > 0 && !allowOmittedNonGit
	needsLeftOut := len(issues.LeftOutCheckouts) > 0 && !allowOmittedNonGit
	if !needsDirty && !needsOmitted && !needsScratch && !needsLeftOut {
		return true, nil
	}
	if needsDirty {
		fmt.Fprintln(os.Stderr, dirtyImportWarning.T())
		for _, dirty := range issues.DirtyGitRoots {
			fmt.Fprintln(os.Stderr, core.VisibleReport(fmt.Sprintf("  %s — %s", dirty[0], dirty[1])))
		}
	}
	if needsOmitted {
		fmt.Fprintln(os.Stderr, l10n.T("These edited directories are outside Git and cannot be included:"))
		for _, directory := range issues.OmittedNonGitDirs {
			fmt.Fprintln(os.Stderr, core.VisibleReport("  "+directory))
		}
	}
	if needsScratch {
		fmt.Fprintln(os.Stderr, l10n.T("The session wrote to scratch repositories under temporary directories; they will not be part of the session's workspace on resume:"))
		for _, root := range issues.ScratchGitRoots {
			fmt.Fprintln(os.Stderr, core.VisibleReport("  "+root))
		}
	}
	if needsLeftOut {
		fmt.Fprintln(os.Stderr, leftOutCheckoutsWarning.T())
		for _, checkout := range issues.LeftOutCheckouts {
			fmt.Fprintln(os.Stderr, core.VisibleReport("  "+leftOutCheckoutLine(checkout)))
		}
	}
	needsOmittedAny := needsOmitted || needsScratch || needsLeftOut
	if !term.IsTerminal(os.Stdin.Fd()) {
		switch {
		case needsDirty && needsOmittedAny:
			return false, l10n.Errorf("pass --allow-dirty and --allow-omitted-non-git to acknowledge import safety warnings")
		case needsDirty:
			return false, l10n.Errorf("pass --allow-dirty to acknowledge import safety warnings")
		case needsOmittedAny:
			return false, l10n.Errorf("pass --allow-omitted-non-git to acknowledge import safety warnings")
		}
		panic("unreachable: a safety warning needs a flag")
	}
	reader := controller.DefaultLineReader()
	answer, _, err := reader.ReadLine(l10n.T("Proceed? [y/N]: "))
	if err != nil {
		return false, err
	}
	switch core.ASCIILowercase(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// persistImportedSession hands an imported session to the daemon, which
// persists it.
func persistImportedSession(session core.SessionRecord, bundle *client.ImportedBundle) error {
	_, err := persistImportedSessionCancellable(session, bundle, nil, nil)
	return err
}

// The dashboard's import of a native session.

// pendingDashboardImport is the native session the dashboard was asked to
// import.
type pendingDashboardImport struct {
	profileID       string
	nativeSessionID string
	displayTitle    string
}

// dashboardImportSafety is what the person settled about the import's
// checkout before it starts.
type dashboardImportSafety struct {
	createManagedWorktree *bool
	accepted              bool
	projectRoot           *string
}

// importBundlePrompt asks how to bundle a project the import found.
type importBundlePrompt struct {
	recordedRoot      string
	managedWorktree   core.ManagedWorktreeOptions
	dirtyGitRoots     []string
	omittedNonGitDirs []string
	scratchGitRoots   []string
	// leftOutCheckouts are drawn lines, each a left-out checkout and the
	// checkout the import uses instead.
	leftOutCheckouts []string
}

// dashboardImportSuccess is a finished import.
type dashboardImportSuccess struct {
	unverifiedSources []mjimport.UnverifiedImportSource
	harness           string
	// archiveDirectory is the temporary directory the archive was staged
	// in, removed once the archive is handed to the daemon.
	archiveDirectory string
	sessionID        string
	controller       controller.Controller
	// bundle is what importedBundleMetadata sends with the session.
	bundle *client.ImportedBundle
}

// dashboardImportTaskResult is how an import task ended.
//
//sumtype:decl
type dashboardImportTaskResult interface{ isDashboardImportTaskResult() }

type dashboardImportTaskResultNeedsBundle struct{ prompt importBundlePrompt }

type dashboardImportTaskResultImported struct{ success *dashboardImportSuccess }

type dashboardImportTaskResultCancelled struct{}

func (dashboardImportTaskResultNeedsBundle) isDashboardImportTaskResult() {}
func (dashboardImportTaskResultImported) isDashboardImportTaskResult()    {}
func (dashboardImportTaskResultCancelled) isDashboardImportTaskResult()   {}

// dashboardImportUpdate is one report from a running import task.
//
//sumtype:decl
type dashboardImportUpdate interface{ isDashboardImportUpdate() }

type dashboardImportUpdateUploading struct{ taskID uint64 }

type dashboardImportUpdateRegistering struct{ taskID uint64 }

type dashboardImportUpdateProgress struct {
	taskID  uint64
	step    int
	total   *int
	message string
}

// dashboardImportUpdateFinished carries the task's result, or err when it
// failed (Rust's Box<Result<DashboardImportTaskResult>>).
type dashboardImportUpdateFinished struct {
	taskID  uint64
	pending pendingDashboardImport
	result  dashboardImportTaskResult
	err     error
}

func (dashboardImportUpdateUploading) isDashboardImportUpdate()   {}
func (dashboardImportUpdateRegistering) isDashboardImportUpdate() {}
func (dashboardImportUpdateProgress) isDashboardImportUpdate()    {}
func (dashboardImportUpdateFinished) isDashboardImportUpdate()    {}

// dashboardImportRequest is one import the dashboard starts.
type dashboardImportRequest struct {
	workspaceID string
	pending     pendingDashboardImport
	safety      dashboardImportSafety
	taskID      uint64
	cancelled   *atomic.Bool
}

// spawnDashboardImport runs request off the loop, reporting on updates.
func spawnDashboardImport(source *controller.Controller, request dashboardImportRequest, updates chan<- dashboardImportUpdate, tracker client.CriticalOperationTracker) {
	cancelled := request.cancelled
	taskID := request.taskID
	guard := tracker.BeginCancellable("importing session", cancelled)
	workerController := cloneImportController(source)
	core.SpawnBlocking(func() struct{} {
		defer guard.Release()
		var detailMu sync.Mutex
		lastDetailUpdate := time.Now().Add(-time.Second)
		report := func(step int, total *int, message string, force bool) {
			if cancelled.Load() {
				return
			}
			update := dashboardImportUpdateProgress{taskID: taskID, step: step, total: total, message: message}
			if force {
				updates <- update
				return
			}
			detailMu.Lock()
			defer detailMu.Unlock()
			now := time.Now()
			if now.Sub(lastDetailUpdate) < 250*time.Millisecond {
				return
			}
			select {
			case updates <- update:
				lastDetailUpdate = now
			default:
			}
		}
		sharesMachine, sharesMachineErr := daemonSharesThisMachine(context.Background())
		result, err := importSessionFromProfile(&workerController, &request.pending, request.safety, sharesMachine, sharesMachineErr, cancelled, report)
		if imported, ok := result.(dashboardImportTaskResultImported); ok && err == nil {
			success := imported.success
			if session := success.controller.State.Sessions.GetMut(success.sessionID); session != nil {
				session.WorkspaceID = request.workspaceID
			}
			session := success.controller.State.Sessions.GetMut(success.sessionID)
			if session == nil {
				panic("imported record")
			}
			persisted, persistErr := persistImportedSessionCancellable(*session, success.bundle, cancelled, &importRegistering{taskID: taskID, updates: updates})
			// The daemon has its own copy of an archive it accepted, and
			// nothing needs one it refused.
			if success.archiveDirectory != "" {
				core.RemoveAllLeftover(success.archiveDirectory, core.LeftoverScratch)
			}
			switch {
			case persistErr != nil:
				result, err = nil, persistErr
			case !persisted:
				result = dashboardImportTaskResultCancelled{}
			}
		} else if cancelled.Load() {
			result, err = dashboardImportTaskResultCancelled{}, nil
		}
		updates <- dashboardImportUpdateFinished{taskID: taskID, pending: request.pending, result: result, err: err}
		return struct{}{}
	})
}
