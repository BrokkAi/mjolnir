// Port of mj-tui/src/lib.rs.

// Package tui is the state and input handling for Hel's combined terminal
// surface, the Go port of the mj-tui crate.
//
// One screen holds the Sessions pane, the conversation, the Prompt composer,
// and the Targets and Quota summaries; RenderCombined draws it. This package
// owns what that surface knows and what a key press means to it.
//
// It deliberately has no provisioning or persistence side effects. Input is
// reduced to DashboardAction values for the controller to run.
//
// The crate's modules are files of this one package, named as the port brief
// describes (wizards/picker.rs is wizards_picker.go). The terminal surfaces
// draw with Charm's libraries in place of ratatui and crossterm: Bubble Tea v2
// messages stand for terminal events (tea.Msg for crossterm's Event,
// tea.KeyMsg for KeyEvent, tea.MouseMsg for MouseEvent), an ultraviolet cell
// buffer for ratatui's Buffer and Rect (uv.Rectangle; terminal coordinates are
// int), and the widget, style and layout helpers of package chat for
// ratatui's widgets.
//
// Porting conventions shared by every file of this package:
//
//   - A Rust enum with data is a sealed interface whose variants are value
//     structs (DashboardActionOpen{SessionID: id}). Mode's variants embed a
//     pointer to the open dialog (ModeNew{NewWizard: wizard}), so a type
//     switch can edit the dialog in place.
//   - Rust tuples are wiretypes.DaemonPair values, except terminal coordinates,
//     which are uv.Position, and the few named structs declared beside the
//     fields that hold them.
//   - BTreeSet<String> is map[string]struct{}; BTreeMap<String, T> is
//     map[string]T, sorted where iteration order matters.
//   - RefCell and Cell fields are plain fields: Go has no borrow checker.
//   - A DashboardState field whose Go name would equal a method's Go name
//     takes the suffix Field (sessionFactsField behind sessionFacts()).
//   - Golden files copied unchanged from mj-tui/tests/golden live under
//     testdata/tests/golden, fixtures under testdata/tests/fixtures.
package tui

import (
	"maps"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// noColorOverrideForTests is the Rust test build's thread-local
// NO_COLOR_OVERRIDE_FOR_TESTS: golden renders pin it so they do not depend on
// the host's NO_COLOR. Nil uses the host value.
var noColorOverrideForTests *bool

// noColorRequested uses the host value in production and a scoped fixed value
// in golden renders.
func noColorRequested() bool {
	if override := noColorOverrideForTests; override != nil {
		return *override
	}
	return chat.NoColorRequested()
}

// withNoColorOverrideForTest runs run with noColorRequested pinned to
// noColor, restoring the previous override afterwards.
func withNoColorOverrideForTest[R any](noColor bool, run func() R) R {
	previous := noColorOverrideForTests
	noColorOverrideForTests = &noColor
	defer func() { noColorOverrideForTests = previous }()
	return run()
}

// pinNoColorOverrideForTest pins noColorRequested to noColor for the rest of
// the test binary's run.
func pinNoColorOverrideForTest(noColor bool) {
	noColorOverrideForTests = &noColor
}

// Re-exports of the crate root (pub use) from other crates. The crate's own
// re-exports (CommandId, RenderCombined, ...) are package-level names already.
type (
	PaneSize           = core.PaneSize
	PaneSizes          = core.PaneSizes
	WebListenerProcess = client.WebListenerProcess
	WebViewerAccess    = client.WebViewerAccess
	WebViewerRecovery  = client.WebViewerRecovery
)

// SessionsRow is one drawn row of the Sessions pane.
//
//sumtype:decl
type SessionsRow interface {
	isSessionsRow()
}

// SessionsRowProjectHeading is a project name with its 1-9 toggle number.
// Focused mode only.
type SessionsRowProjectHeading struct {
	Key   string
	Label string
	// Number is nil when the project has no toggle number.
	Number *int
}

// SessionsRowSession is a live session, by index into orderedSessions().
// Expanded picks the four-row form over the one-line form.
type SessionsRowSession struct {
	Index    int
	Expanded bool
}

// SessionsRowPriority is the Priority row pinned above every project and
// session. It stands for the Priority view, not for a session record: it is
// always first, whatever the filter, project groups or workspace, and it is
// drawn outside the scrolling table.
type SessionsRowPriority struct{}

func (SessionsRowProjectHeading) isSessionsRow() {}
func (SessionsRowSession) isSessionsRow()        {}
func (SessionsRowPriority) isSessionsRow()       {}

// SessionsFilter is the Sessions pane's filter: free text and an optional
// attention state.
//
// Editing means typed characters go into Query; otherwise the pane's plain
// keys keep their meaning and the filter merely stays in force.
type SessionsFilter struct {
	Query chat.TextInput
	// State is nil for every attention state.
	State   *SessionStateFilter
	Editing bool
}

// SessionStateFilter is an attention state the Sessions pane can be narrowed
// to, with the letters that pick them (the same letters as herdr's
// navigator).
type SessionStateFilter uint8

const (
	// SessionStateFilterBlocked is `b`: waiting for input or failed.
	SessionStateFilterBlocked SessionStateFilter = iota
	// SessionStateFilterWorking is `w`: a turn or background work in
	// progress.
	SessionStateFilterWorking
	// SessionStateFilterIdle is `i`: idle with nothing unread.
	SessionStateFilterIdle
	// SessionStateFilterDone is `d`: finished with an unread answer.
	SessionStateFilterDone
	// SessionStateFilterNotIdle is `I`: anything other than idle with
	// nothing unread.
	SessionStateFilterNotIdle
)

// sessionStateFilterFromLetter is the filter a letter picks. ok is false for
// a letter that picks nothing; filter is nil for `a`, every state.
func sessionStateFilterFromLetter(letter rune) (filter *SessionStateFilter, ok bool) {
	var picked SessionStateFilter
	switch letter {
	case 'a':
		return nil, true
	case 'b':
		picked = SessionStateFilterBlocked
	case 'w':
		picked = SessionStateFilterWorking
	case 'i':
		picked = SessionStateFilterIdle
	case 'd':
		picked = SessionStateFilterDone
	case 'I':
		picked = SessionStateFilterNotIdle
	default:
		return nil, false
	}
	return &picked, true
}

func (f SessionStateFilter) label() string {
	switch f {
	case SessionStateFilterBlocked:
		return l10n.Tc("session filter", "blocked")
	case SessionStateFilterWorking:
		return l10n.Tc("session filter", "working")
	case SessionStateFilterIdle:
		return l10n.Tc("session filter", "idle")
	case SessionStateFilterDone:
		return l10n.Tc("session filter", "done")
	default:
		return l10n.Tc("session filter", "not idle")
	}
}

func (f SessionStateFilter) admits(level AttentionLevel) bool {
	switch f {
	case SessionStateFilterBlocked:
		return level == AttentionLevelWaiting || level == AttentionLevelUnreachable ||
			level == AttentionLevelFailed
	case SessionStateFilterWorking:
		return level == AttentionLevelWorking
	case SessionStateFilterIdle:
		return level == AttentionLevelIdle || level == AttentionLevelInactive
	case SessionStateFilterDone:
		return level == AttentionLevelUnread
	default:
		return !SessionStateFilterIdle.admits(level)
	}
}

// dashboardPaneCount is the full-height session sidebar, targets, and quotas.
const dashboardPaneCount = 3

// testVersionLabel stands in for the build on the workspace pane in tests and
// the committed documentation screenshots, so goldens and captures do not
// change with every release and nobody reads them as a claim about the
// running version.
const testVersionLabel = "vX.Y.Z"

// CarriedLaunchSettings are settings a launch copies from an existing session
// because the wizard has no step for them: "New session with these settings"
// sets them, and so does the wizard it opens when the copy cannot be built.
// Every other wizard launch leaves them at their defaults.
type CarriedLaunchSettings struct {
	NoProjectMemory     bool
	NoGithubEvents      bool
	NoGithubCredentials bool
	// Note is what the launch notices add, in sentences: what the copy
	// changed because a setting could not apply now, or what the wizard
	// opened in its place keeps from the copied session. Nil when there is
	// nothing to say.
	Note *string
}

// carriedLaunchSettingsOf is what a launch copies from source that the
// wizard cannot set.
func carriedLaunchSettingsOf(source *core.SessionRecord) CarriedLaunchSettings {
	return CarriedLaunchSettings{
		NoProjectMemory:     source.NoProjectMemory,
		NoGithubEvents:      source.NoGithubEvents,
		NoGithubCredentials: source.NoGithubCredentials,
	}
}

// keptSentences says, one sentence for each, which settings the launch
// keeps from the copied session; none when all are at their defaults.
func (c CarriedLaunchSettings) keptSentences() []string {
	var kept []string
	if c.NoProjectMemory {
		kept = append(kept, l10n.T("Like the copied session, the new session starts with no project memory."))
	}
	if c.NoGithubEvents {
		kept = append(kept, l10n.T("Like the copied session, the new session receives no GitHub events."))
	}
	if c.NoGithubCredentials {
		kept = append(kept, l10n.T("Like the copied session, the new session gets no GitHub credentials."))
	}
	return kept
}

// Annotate is notice followed by the note, when there is one.
func (c CarriedLaunchSettings) Annotate(notice string) string {
	if c.Note != nil {
		return notice + " " + *c.Note
	}
	return notice
}

// DashboardActionAnnotateLaunchNotice is Rust's
// DashboardAction::annotate_launch_notice: notice for a launch, followed by
// what a copied launch changed. Any other action leaves it as it is.
func DashboardActionAnnotateLaunchNotice(action DashboardAction, notice string) string {
	if create, ok := action.(DashboardActionCreateSession); ok {
		if create.ProviderOfProfile != "" {
			notice = l10n.F("%s Choosing a profile from %s's provider.", notice, create.ProviderOfProfile)
		}
		return create.Carried.Annotate(notice)
	}
	return notice
}

// NotificationCard is the daemon-published identity of the card on which an
// action began.
type NotificationCard struct {
	SessionID string
	// Target is nil when the card has no dismissal target.
	Target core.NotificationDismissal
}

// DashboardAction is the work one input asks the controller to run.
//
//sumtype:decl
type DashboardAction interface {
	isDashboardAction()
}

type DashboardActionSetOperatorAway struct {
	Away bool
}

type DashboardActionNone struct{}

// DashboardActionCheckGitIdentity reads the host's global Git author identity
// before the first new session; the result goes to
// DashboardState.ApplyGitIdentityCheck.
type DashboardActionCheckGitIdentity struct{}

// DashboardActionSaveGitIdentity writes the host's global Git author
// identity; the result goes to DashboardState.ApplyGitIdentitySave.
type DashboardActionSaveGitIdentity struct {
	Name  string
	Email string
}

// DashboardActionGoLaunch starts a session from a fast-start recipe. The
// workspace, folder and simple marker are those of the mode the launch began
// in, fixed then: the dashboard can switch workspaces before the launch is
// prepared, or while the Git identity check holds it.
type DashboardActionGoLaunch struct {
	WorkspaceID string
	Directory   string
	Simple      bool
	Recipe      core.GoRecipe
}

type DashboardActionOpen struct {
	SessionID string
}

type DashboardActionNotificationReply struct {
	Card      NotificationCard
	SessionID string
	Prompt    chat.StartupPrompt
}

type DashboardActionNotificationSkip struct {
	Card NotificationCard
}

type DashboardActionAskDecisionQuestion struct {
	SessionID, DecisionID, CommandID, RequestID, Question string
}

func (DashboardActionAskDecisionQuestion) isDashboardAction() {}

// DashboardActionRespondDecision answers one Decision Card through the
// daemon's respond endpoint. It is deliberately not a notification reply:
// a card answer is not a prompt, and submitting it as one would leave the
// card open. CommandID only matches the completion to this submission.
type DashboardActionRespondDecision struct {
	SessionID  string
	DecisionID string
	CommandID  string
	Kind       core.DecisionResponseKind
	OptionID   string
	Note       string
}

type DashboardActionPreviewContainerUpgrade struct {
	SessionID   string
	UpgradeOnly bool
}

type DashboardActionUpgradeContainer struct {
	Request core.ContainerUpgradeRequest
}

type DashboardActionRestartSession struct {
	SessionID                      string
	AcknowledgeContainerRecreation bool
}

// DashboardActionDraftProfileCapabilities asks the daemon for draft keys and discovery.
type DashboardActionDraftProfileCapabilities struct {
	Config     string
	Generation uint64
}

type DashboardActionSelectProviderProfile struct {
	Request    client.ProviderProfileSelectionRequest
	Generation uint64
}

// DashboardActionProbeGitStatus reads the session checkout's branch and
// changed files on its target. The host runs it off the loop and answers
// with SetGitStatus.
type DashboardActionProbeGitStatus struct {
	SessionID string
}

// DashboardActionQueueStartupPrompt is a prompt typed into a standby
// composer while its session was still starting. The host asks the daemon to
// deliver it once the session is live; the dashboard only shows it as a
// queued preview.
type DashboardActionQueueStartupPrompt struct {
	SessionID string
	Prompt    chat.StartupPrompt
}

// DashboardActionWithdrawStartupPrompt reports that the person recalled a
// queued startup prompt into the standby composer to edit it. The host asks
// the daemon to withdraw it, so the composer is the prompt's only owner.
type DashboardActionWithdrawStartupPrompt struct {
	SessionID string
	Prompt    chat.StartupPrompt
}

type DashboardActionCreateSession struct {
	RememberContainerSize bool
	// CreateManagedWorktree is nil when unset.
	CreateManagedWorktree *bool
	Subagents             *core.SubagentPolicy
	Oracle                *bool
	OracleChoice          *core.SubagentChoice
	// Review is the session's automatic turn-review choice. Nil follows the
	// global [review] settings.
	Review *core.SessionReview
	// WorkspaceID is the workspace selected when the creation request was
	// submitted. The dashboard may switch tabs while validation or
	// dirty-repository confirmation is still in flight, so the request keeps
	// its origin.
	WorkspaceID string
	ProfileID   string
	// ProviderOfProfile asks the daemon to resolve placement from this profile.
	ProviderOfProfile string
	// Provider is the provider placement; a nonempty ProfileID pins its
	// selected profile.
	Provider         *core.QuotaProvider
	BundleID         string
	ProjectDirectory *string
	TargetTemplateID string
	AdditionalMounts []core.AdditionalMount
	// ResourceAllocation is nil when unset.
	ResourceAllocation core.SessionResourceAllocation
	// Carried holds choices the wizard does not offer, copied from another
	// session.
	Carried CarriedLaunchSettings
	// ManagedWorktreeWhenAvailable asks for a managed worktree when the
	// folder can have one (simple mode); CreateManagedWorktree is then nil.
	ManagedWorktreeWhenAvailable bool
}

// DashboardActionPreflightCreateSession resolves all network sources for an
// isolated session and leaves the creation wizard open until the person
// reviews that plan.
type DashboardActionPreflightCreateSession struct {
	Launch DashboardAction
}

type DashboardActionRepairRepositoryRemotes struct {
	BundleID string
	Repairs  []core.LocalRemoteRepair
	Retry    DashboardAction
}

// DashboardActionDiscoverProjects asks the host that owns a path field for
// its completion candidates.
type DashboardActionDiscoverProjects struct {
	Context string
	Request core.ProjectDiscoveryRequest
}

type DashboardActionCompletePath struct {
	Host   core.CompletionHost
	Kind   core.CompletionKind
	Prefix string
}

type DashboardActionValidateMountSource struct {
	TargetTemplateID string
	Source           string
}

type DashboardActionValidateSessionMounts struct {
	TargetTemplateID string
	Mounts           []core.AdditionalMount
	Launch           DashboardAction
}

// DashboardActionLoadContainerHistory reads the stored metadata for the
// container editor that waits for LoadID (DashboardState.ContainerHistoryLoaded).
type DashboardActionLoadContainerHistory struct{ LoadID uint64 }

type DashboardActionResolveContainerPath struct {
	TargetTemplateID string
	Source           string
}

type DashboardActionResolveSetupPath struct {
	Generation uint64
	Draft      any
	Path       []string
	Value      string
	// Machine is the machine the path belongs to, which is what owns a home
	// directory to expand `~` against.
	Machine core.Machine
}

// DashboardActionPreviewBuildCache resolves the automatic build cache values
// for a machine so the settings page can show them. Key identifies the
// settings resolved.
type DashboardActionPreviewBuildCache struct {
	Generation uint64
	Key        any
	Machine    core.Machine
}

// DashboardActionInstallMbx installs the controller-pinned mbx release on a
// machine's container host.
type DashboardActionInstallMbx struct {
	Generation uint64
	Key        any
	MachineID  string
	Machine    core.Machine
}

// DashboardActionPreviewArchiveSpace measures how much disk Mjolnir's session
// copies use, and how much an `archive_after_days` value would free, for the
// history index settings page. OlderThanDays is the value being shown or typed.
type DashboardActionPreviewArchiveSpace struct {
	Generation    uint64
	OlderThanDays *uint32
}

type DashboardActionValidateProjectDirectory struct {
	TargetTemplateID string
	Directory        string
}

type DashboardActionResumeSession struct {
	// WorkspaceID is the workspace selected when resume was submitted.
	// Nested mount and repository preflight actions carry this launch
	// unchanged.
	WorkspaceID      string
	SessionID        string
	ProfileID        string
	TargetTemplateID string
	// AdditionalMounts is nil to leave the session's saved directories to the
	// daemon, which starts without them where the target takes none.
	AdditionalMounts   *[]core.AdditionalMount
	ResourceAllocation core.SessionResourceAllocation
	DiscardQueue       bool
	// ProjectDirectory is the existing directory a person chose to resume an
	// attached session in when its recorded directory is gone. Nil for every
	// other Resume.
	ProjectDirectory *string
	// RestoreUncommittedEdits asks Resume to apply the saved tracked edits to
	// ProjectDirectory. A person opts in; it is never the default.
	RestoreUncommittedEdits bool
}

// DashboardActionMoveSession moves a live session through one daemon-owned
// stop/resume operation. The workspace is intentionally absent: it is fixed
// by the session record and never offered as a move selector.
type DashboardActionMoveSession struct {
	core.MoveSelection
	// ExpectedProvider pins an automatic provider choice for preparation and confirmation.
	ExpectedProvider core.QuotaProvider
	// PreparationRequestID set requests asynchronous preparation; nil
	// executes the preparation retained by the wizard.
	PreparationRequestID *uint64
	// PreparedMove binds a deferred confirmation to the reviewed preparation.
	PreparedMove *core.MovePreparation
	Queue        *core.ResumeQueueDisposition
}

// DashboardActionRetryMove retries a retained Move checkpoint, using the
// exact failed destination and queue disposition recorded by the daemon.
type DashboardActionRetryMove struct {
	Operation core.MoveOperation
}

// DashboardActionResumeMove resumes a retained Move checkpoint with the
// source settings recorded before interruption.
type DashboardActionResumeMove struct {
	Operation core.MoveOperation
}

// DashboardActionCancelMove cancels a dormant in-place Move whose lifecycle
// is no longer running.
type DashboardActionCancelMove struct {
	SessionID   string
	OperationID string
}

type DashboardActionPreflightResumeRepositories struct {
	Launch DashboardAction
}

// DashboardActionConfirmRawConversion reports that a person confirmed moving
// a local checkout into an isolated workspace. The receipt travels with the
// confirmation so the launch does not have to run the preflight again.
type DashboardActionConfirmRawConversion struct {
	Launch  DashboardAction
	Receipt core.ResumeRepositorySourceReceipt
}

// DashboardActionConfirmMissingDirectoryResume reports that a person chose a
// replacement for a missing working directory. Launch already names the
// directory and whether to restore saved edits; the receipt travels with it so
// the launch does not run the preflight again.
type DashboardActionConfirmMissingDirectoryResume struct {
	Launch  DashboardActionResumeSession
	Receipt core.ResumeRepositorySourceReceipt
}

// DashboardActionValidateReplacementDirectory checks the directory a person
// typed to replace a missing working directory. The answer goes to the dialog
// that asked, and only while that dialog still shows the same text.
type DashboardActionValidateReplacementDirectory struct {
	TargetTemplateID string
	Directory        string
}

type DashboardActionReplaceResumeRepositoryOrigin struct {
	SessionID    string
	RepositoryID string
	Replacement  string
	Launch       DashboardAction
}

type DashboardActionCancelOperation struct {
	SessionID string
	Kind      SessionOperationKind
}

// DashboardActionCreateProject creates a GitHub repository for the draft.
// RequestID here and in the two actions below goes back with the answer, which
// only the wizard that asked may take.
type DashboardActionCreateProject struct {
	Request   core.CreateProjectRequest
	RequestID uint64
}

type DashboardActionCreateBundle struct {
	Sources   []string
	RequestID uint64
}

type DashboardActionRemoveBundle struct {
	BundleID  string
	RequestID uint64
}

type DashboardActionResolveSuspendBlockers struct {
	SessionID string
	RequestID uint64
}

type DashboardActionPromptSession struct {
	SessionID string
	Text      string
}

type DashboardActionSuspendPreflight struct {
	SessionID string
	RequestID uint64
}

type DashboardActionSuspend struct {
	SessionID string
	Consent   core.SuspendConsent
}

type DashboardActionDestroyStopped struct {
	SessionID string
}

type DashboardActionForceDestroy struct {
	SessionID string
}

type DashboardActionRenameSession struct {
	SessionID string
	Title     string
}

// DashboardActionChangeWorkspace moves a session, and its sub-agents, to
// another workspace.
type DashboardActionChangeWorkspace struct {
	SessionID     string
	WorkspaceID   string
	WorkspaceName string
}

// DashboardActionRefreshAll re-probes every target's capacity and asks every
// profile for its quota again. One key does both, so there is one action
// rather than two.
type DashboardActionRefreshAll struct{}

type DashboardActionRenameProfile struct {
	OldID string
	NewID string
}

type DashboardActionRenameTarget struct {
	OldID string
	NewID string
}

type DashboardActionTestTarget struct {
	Run      uint64
	TargetID string
}

type DashboardActionCancelTargetTest struct{ Run uint64 }

// DashboardActionCheckAvailability asks the daemon to check launch
// availability and publish it on the feed.
type DashboardActionCheckAvailability struct{}

// DashboardActionCheckProjectDirectories finds out, off the render loop,
// which of these configured project directories exist; answers return
// through DashboardState.ApplyProjectDirectoryCheck.
type DashboardActionCheckProjectDirectories struct {
	Paths []string
}

// DashboardActionLoadMountHistory reads the stored mount and
// project-directory history on a worker and hands it back through
// DashboardState.ApplyMountHistory.
type DashboardActionLoadMountHistory struct{}

type DashboardActionRefreshProjects struct {
	Retry bool
}

type DashboardActionLoadWebAccess struct{}

// DashboardActionRestartDaemon stops the running daemon and starts one from
// the build this surface is running, then reports which build came up. The
// keep-alive never starts a daemon, so this is how a surface gets one back.
type DashboardActionRestartDaemon struct{}

type DashboardActionRecoverWebViewer struct {
	Recovery WebViewerRecovery
}

type DashboardActionInspectWebListener struct{}

type DashboardActionCancelWebAccess struct{}

// DashboardActionPasteFromClipboard reads the system clipboard on a worker
// before applying its contents. Clipboard providers may perform IPC and must
// never run on the TUI loop.
type DashboardActionPasteFromClipboard struct{}

type DashboardActionCopyNativeSessionId struct {
	NativeSessionID string
}

// DashboardActionCopySessionId copies a Mjolnir session's full ID to the
// clipboard, from the session action menu or the palette.
type DashboardActionCopySessionId struct {
	SessionID string
}

// DashboardActionVerifyAccount opens the page where a provider verifies a
// profile's account.
type DashboardActionVerifyAccount struct {
	URL string
}

type DashboardActionMarkAllRead struct {
	// Receipts are (session id, read-through sequence) pairs.
	Receipts []wiretypes.DaemonPair[string, uint64]
}

type DashboardActionDismissNotification struct {
	OpenSession DashboardAction // Go to Session also acknowledges this work episode.
	SessionID   string
	Target      core.NotificationDismissal
}

// DashboardActionPriorityAction runs a daemon Priority action
// (/api/v1/priority/action) off the render loop. OpenSession, when non-nil,
// navigates immediately while acknowledge_work runs asynchronously.
type DashboardActionPriorityAction struct {
	Incarnation string
	FlightID    uint64
	Request     core.PriorityActionRequest
	OpenSession DashboardAction
}

// DashboardActionSetSessionNotificationsIgnored toggles whether the session
// raises bell, desktop, and push notifications.
type DashboardActionSetSessionNotificationsIgnored struct {
	SessionID string
	core.NotificationIgnoreChange
}

// DashboardActionProbeQuotaProfile probes one profile's quota now, even a
// disabled profile's.
type DashboardActionProbeQuotaProfile struct {
	ProfileID string
}

// DashboardActionSetQuotaPreferredProfile pins or unpins a profile as
// preferred for load balancing until weekly quota hits the floor.
type DashboardActionSetQuotaPreferredProfile struct {
	ProfileID string
	Preferred bool
}

type DashboardActionOpenResumeDialog struct{}

type DashboardActionOpenFilteredResumeDialog struct {
	Query string
	State *SessionStateFilter
}

type DashboardActionImportSession struct {
	ProfileID       string
	NativeSessionID string
	DisplayTitle    string
}

// DashboardActionSearchArchivedSessions searches the history index for
// the resume dialog. Answers can arrive out of order, so the request id
// decides which one the dialog keeps.
type DashboardActionSearchArchivedSessions struct {
	RequestID  uint64
	Query      string
	UserOnly   bool
	MostRecent bool
	Tab        client.WikiSearchTab
}

// DashboardActionLoadResumeRecord fetches the whole record of the Mjolnir row
// picked in the resume dialog, which lists rows rather than records, to open
// the resume wizard on it.
type DashboardActionLoadResumeRecord struct {
	SessionID string
}

// DashboardActionLoadArchivedBrief fetches the briefing shown under the
// resume dialog's list.
type DashboardActionLoadArchivedBrief struct {
	WikiID string
}

// DashboardActionLoadArchivedHits fetches the passages of one archived
// transcript that match the resume dialog's query, which the preview pane
// shows in place of the briefing.
type DashboardActionLoadArchivedHits struct {
	WikiID   string
	Query    string
	UserOnly bool
}

// DashboardActionRestoreArchivedSession starts a new session carrying a
// summary of an archived transcript.
type DashboardActionRestoreArchivedSession struct {
	WorkspaceID      string
	WikiID           string
	ProfileID        string
	TargetTemplateID string
	AdditionalMounts []core.AdditionalMount
	// ResourceAllocation is nil when no size was typed: the daemon then
	// resolves the default.
	ResourceAllocation core.SessionResourceAllocation
}

type DashboardActionCancelImport struct{}

type DashboardActionConfirmImportBundle struct {
	ProjectRoot           string
	CreateManagedWorktree *bool
	Accepted              bool
}

type DashboardActionOpenConfig struct{}

type DashboardActionDiscoverSetup struct {
	Generation uint64
	Scope      DetectScope
	// Machines are the SSH and EC2 machines in the Settings draft, whose
	// runtimes a runtime detection probes as well as this machine's.
	Machines []wiretypes.DaemonPair[core.MachineID, core.Machine]
}

type DashboardActionSaveSetup struct {
	Generation uint64
	Original   string
	Updated    string
	// Secrets are written to the secrets file before the configuration.
	Secrets map[string]string
}

// DashboardActionSaveSetupAndLogin saves a managed profile and then opens
// its sign-in modal.
type DashboardActionSaveSetupAndLogin struct {
	Generation uint64
	Original   string
	Updated    string
	ProfileID  string
	Secrets    map[string]string
}

// DashboardActionOpenManagedSetup opens the guided chooser for a harness
// Mjolnir installs itself.
type DashboardActionOpenManagedSetup struct{}

// DashboardActionSetupLogin opens the selected profile's sign-in flow in a
// dashboard modal. The generation anchors the result to the open dialog.
type DashboardActionSetupLogin struct {
	Generation uint64
	ProfileID  string
}

// DashboardActionSaveSpinnerStyle persists the client-side activity
// animation without replacing other settings.
type DashboardActionSaveSpinnerStyle struct {
	Style core.SpinnerStyle
}

// DashboardActionSaveContainerSettings saves per-session container
// provisioning inputs, taking effect the next time the container is created.
type DashboardActionSaveContainerSettings struct {
	// SaveID names this save, for its answer to find the editor that waits
	// for it. No two saves have the same one.
	SaveID                uint64
	SessionID             string
	ResourceAllocation    core.SessionResourceAllocation
	AdditionalMounts      []core.AdditionalMount
	ForgottenMountSources []string
}

// DashboardActionSelectWorkspace selects a workspace in the dashboard's local
// tab strip. The controller captures any chat/composer draft before applying
// the selection.
type DashboardActionSelectWorkspace struct {
	WorkspaceID string
}

type DashboardActionExitSubagentWorkspace struct{}

// DashboardActionInterruptTurn interrupts the running turn of this session's
// open conversation, as Esc in its composer does.
type DashboardActionInterruptTurn struct {
	SessionID string
}

// DashboardActionInterruptAll ends every turn Interrupt all found under one
// session: each Mjolnir session's turn through the daemon, and each
// harness-native sub-agent through its owner.
type DashboardActionInterruptAll struct {
	SessionID string
}

// DashboardActionOpenSubagents shows a session's sub-agents in their own
// workspace. The controller saves the composer draft first, as the prompt
// border's click does.
type DashboardActionOpenSubagents struct {
	ParentID string
}

type DashboardActionLoadNativeAgentHistory struct {
	Owner string
	Child string
	// Before is the (position, stable id) of the oldest item already held;
	// nil loads the newest page.
	Before *wiretypes.DaemonPair[uint64, string]
}

type DashboardActionStopNativeAgent struct {
	Owner string
	Child string
}

// DashboardActionLoadWorkspaceManagement loads the workspace list and
// detached drafts for the workspace manager.
type DashboardActionLoadWorkspaceManagement struct {
	Generation uint64
}

type DashboardActionCreateWorkspace struct {
	Generation uint64
	Name       string
}

type DashboardActionRenameWorkspace struct {
	Generation  uint64
	WorkspaceID string
	Name        string
}

type DashboardActionCloseWorkspace struct {
	Generation  uint64
	WorkspaceID string
}

type DashboardActionRecoverWorkspaceDraft struct {
	Generation uint64
	DraftID    string
	SessionID  *string
}

type DashboardActionDiscardWorkspaceDrafts struct {
	Generation  uint64
	WorkspaceID string
	DraftID     *string
}

// DashboardActionToggleTranscriptRendering switches the visible conversation
// between rendered Markdown and raw text.
type DashboardActionToggleTranscriptRendering struct{}

// DashboardActionToggleDictation starts or stops dictating into the visible
// conversation's composer.
type DashboardActionToggleDictation struct{}

type DashboardActionQuitDetach struct{}

func (DashboardActionSetOperatorAway) isDashboardAction()                {}
func (DashboardActionNone) isDashboardAction()                           {}
func (DashboardActionCheckGitIdentity) isDashboardAction()               {}
func (DashboardActionSaveGitIdentity) isDashboardAction()                {}
func (DashboardActionGoLaunch) isDashboardAction()                       {}
func (DashboardActionOpen) isDashboardAction()                           {}
func (DashboardActionNotificationReply) isDashboardAction()              {}
func (DashboardActionNotificationSkip) isDashboardAction()               {}
func (DashboardActionRespondDecision) isDashboardAction()                {}
func (DashboardActionPreviewContainerUpgrade) isDashboardAction()        {}
func (DashboardActionUpgradeContainer) isDashboardAction()               {}
func (DashboardActionRestartSession) isDashboardAction()                 {}
func (DashboardActionDraftProfileCapabilities) isDashboardAction()       {}
func (DashboardActionSelectProviderProfile) isDashboardAction()          {}
func (DashboardActionProbeGitStatus) isDashboardAction()                 {}
func (DashboardActionQueueStartupPrompt) isDashboardAction()             {}
func (DashboardActionWithdrawStartupPrompt) isDashboardAction()          {}
func (DashboardActionCreateSession) isDashboardAction()                  {}
func (DashboardActionPreflightCreateSession) isDashboardAction()         {}
func (DashboardActionRepairRepositoryRemotes) isDashboardAction()        {}
func (DashboardActionDiscoverProjects) isDashboardAction()               {}
func (DashboardActionCompletePath) isDashboardAction()                   {}
func (DashboardActionValidateMountSource) isDashboardAction()            {}
func (DashboardActionValidateSessionMounts) isDashboardAction()          {}
func (DashboardActionLoadContainerHistory) isDashboardAction()           {}
func (DashboardActionResolveContainerPath) isDashboardAction()           {}
func (DashboardActionResolveSetupPath) isDashboardAction()               {}
func (DashboardActionPreviewBuildCache) isDashboardAction()              {}
func (DashboardActionInstallMbx) isDashboardAction()                     {}
func (DashboardActionPreviewArchiveSpace) isDashboardAction()            {}
func (DashboardActionValidateProjectDirectory) isDashboardAction()       {}
func (DashboardActionResumeSession) isDashboardAction()                  {}
func (DashboardActionMoveSession) isDashboardAction()                    {}
func (DashboardActionRetryMove) isDashboardAction()                      {}
func (DashboardActionResumeMove) isDashboardAction()                     {}
func (DashboardActionCancelMove) isDashboardAction()                     {}
func (DashboardActionPreflightResumeRepositories) isDashboardAction()    {}
func (DashboardActionConfirmRawConversion) isDashboardAction()           {}
func (DashboardActionReplaceResumeRepositoryOrigin) isDashboardAction()  {}
func (DashboardActionConfirmMissingDirectoryResume) isDashboardAction()  {}
func (DashboardActionValidateReplacementDirectory) isDashboardAction()   {}
func (DashboardActionCancelOperation) isDashboardAction()                {}
func (DashboardActionCreateBundle) isDashboardAction()                   {}
func (DashboardActionCreateProject) isDashboardAction()                  {}
func (DashboardActionRemoveBundle) isDashboardAction()                   {}
func (DashboardActionResolveSuspendBlockers) isDashboardAction()         {}
func (DashboardActionPromptSession) isDashboardAction()                  {}
func (DashboardActionSuspendPreflight) isDashboardAction()               {}
func (DashboardActionSuspend) isDashboardAction()                        {}
func (DashboardActionDestroyStopped) isDashboardAction()                 {}
func (DashboardActionForceDestroy) isDashboardAction()                   {}
func (DashboardActionRenameSession) isDashboardAction()                  {}
func (DashboardActionChangeWorkspace) isDashboardAction()                {}
func (DashboardActionRefreshAll) isDashboardAction()                     {}
func (DashboardActionRenameProfile) isDashboardAction()                  {}
func (DashboardActionRenameTarget) isDashboardAction()                   {}
func (DashboardActionTestTarget) isDashboardAction()                     {}
func (DashboardActionCancelTargetTest) isDashboardAction()               {}
func (DashboardActionCheckAvailability) isDashboardAction()              {}
func (DashboardActionCheckProjectDirectories) isDashboardAction()        {}
func (DashboardActionLoadMountHistory) isDashboardAction()               {}
func (DashboardActionRefreshProjects) isDashboardAction()                {}
func (DashboardActionLoadWebAccess) isDashboardAction()                  {}
func (DashboardActionRestartDaemon) isDashboardAction()                  {}
func (DashboardActionRecoverWebViewer) isDashboardAction()               {}
func (DashboardActionInspectWebListener) isDashboardAction()             {}
func (DashboardActionCancelWebAccess) isDashboardAction()                {}
func (DashboardActionPasteFromClipboard) isDashboardAction()             {}
func (DashboardActionCopyNativeSessionId) isDashboardAction()            {}
func (DashboardActionCopySessionId) isDashboardAction()                  {}
func (DashboardActionVerifyAccount) isDashboardAction()                  {}
func (DashboardActionMarkAllRead) isDashboardAction()                    {}
func (DashboardActionDismissNotification) isDashboardAction()            {}
func (DashboardActionPriorityAction) isDashboardAction()                 {}
func (DashboardActionSetSessionNotificationsIgnored) isDashboardAction() {}
func (DashboardActionProbeQuotaProfile) isDashboardAction()              {}
func (DashboardActionSetQuotaPreferredProfile) isDashboardAction()       {}
func (DashboardActionOpenResumeDialog) isDashboardAction()               {}
func (DashboardActionOpenFilteredResumeDialog) isDashboardAction()       {}
func (DashboardActionImportSession) isDashboardAction()                  {}
func (DashboardActionSearchArchivedSessions) isDashboardAction()         {}
func (DashboardActionLoadResumeRecord) isDashboardAction()               {}
func (DashboardActionLoadArchivedBrief) isDashboardAction()              {}
func (DashboardActionLoadArchivedHits) isDashboardAction()               {}
func (DashboardActionRestoreArchivedSession) isDashboardAction()         {}
func (DashboardActionCancelImport) isDashboardAction()                   {}
func (DashboardActionConfirmImportBundle) isDashboardAction()            {}
func (DashboardActionOpenConfig) isDashboardAction()                     {}
func (DashboardActionDiscoverSetup) isDashboardAction()                  {}
func (DashboardActionSaveSetup) isDashboardAction()                      {}
func (DashboardActionSaveSetupAndLogin) isDashboardAction()              {}
func (DashboardActionOpenManagedSetup) isDashboardAction()               {}
func (DashboardActionSetupLogin) isDashboardAction()                     {}
func (DashboardActionSaveSpinnerStyle) isDashboardAction()               {}
func (DashboardActionSaveContainerSettings) isDashboardAction()          {}
func (DashboardActionSelectWorkspace) isDashboardAction()                {}
func (DashboardActionExitSubagentWorkspace) isDashboardAction()          {}
func (DashboardActionInterruptTurn) isDashboardAction()                  {}
func (DashboardActionInterruptAll) isDashboardAction()                   {}
func (DashboardActionOpenSubagents) isDashboardAction()                  {}
func (DashboardActionLoadNativeAgentHistory) isDashboardAction()         {}
func (DashboardActionStopNativeAgent) isDashboardAction()                {}
func (DashboardActionLoadWorkspaceManagement) isDashboardAction()        {}
func (DashboardActionCreateWorkspace) isDashboardAction()                {}
func (DashboardActionRenameWorkspace) isDashboardAction()                {}
func (DashboardActionCloseWorkspace) isDashboardAction()                 {}
func (DashboardActionRecoverWorkspaceDraft) isDashboardAction()          {}
func (DashboardActionDiscardWorkspaceDrafts) isDashboardAction()         {}
func (DashboardActionToggleTranscriptRendering) isDashboardAction()      {}
func (DashboardActionToggleDictation) isDashboardAction()                {}
func (DashboardActionQuitDetach) isDashboardAction()                     {}

// RemoteRepositoryPreview is the network plan shown before an isolated
// session is created. URLs have already been sanitized at the resolver
// boundary, so this type is safe to render in either the terminal or the
// phone viewer.
type RemoteRepositoryPreview struct {
	RepositoryID  string
	FetchURL      string
	DefaultBranch string
	PushURLs      []string
}

// SessionOperationKind is a lifecycle operation the dashboard shows in
// progress.
type SessionOperationKind uint8

const (
	SessionOperationKindLaunching SessionOperationKind = iota
	SessionOperationKindResuming
	SessionOperationKindMoving
	SessionOperationKindSuspending
	SessionOperationKindDestroying
	// SessionOperationKindStopping is a sub-agent stopped because its parent
	// is being suspended.
	SessionOperationKindStopping
	SessionOperationKindConnecting
	SessionOperationKindImporting
)

func (k SessionOperationKind) Label() string {
	switch k {
	case SessionOperationKindLaunching:
		return l10n.Tc("session operation", "Launch")
	case SessionOperationKindResuming:
		return l10n.T("Resuming")
	case SessionOperationKindMoving:
		return l10n.T("Moving")
	case SessionOperationKindSuspending:
		return l10n.T("Suspending")
	case SessionOperationKindDestroying:
		return l10n.T("Destroying")
	case SessionOperationKindStopping:
		return l10n.T("Stopping")
	case SessionOperationKindConnecting:
		return l10n.T("Connecting")
	default:
		return l10n.T("Importing")
	}
}

// TransitionKind is the transition an operation temporarily owns in the user
// interface. Connecting and importing an already-stopped record are
// background activities, not conversation-replacing lifecycle transitions,
// so they return nil.
func (k SessionOperationKind) TransitionKind() *core.SessionTransitionKind {
	var kind core.SessionTransitionKind
	switch k {
	case SessionOperationKindLaunching:
		kind = core.SessionTransitionKindStarting
	case SessionOperationKindResuming:
		kind = core.SessionTransitionKindResuming
	case SessionOperationKindMoving:
		kind = core.SessionTransitionKindMoving
	case SessionOperationKindSuspending:
		kind = core.SessionTransitionKindSuspending
	case SessionOperationKindDestroying:
		kind = core.SessionTransitionKindDestroying
	case SessionOperationKindStopping:
		kind = core.SessionTransitionKindStopping
	default:
		return nil
	}
	return &kind
}

// Focus is which part of the combined surface owns the keyboard.
//
// Workspaces, the support panes, and the main viewport's stops (the Priority
// deck, or the transcript and composer) share a Tab ring. The transcript is a
// stop so it can be read and scrolled without the pointer, and while it has
// focus the composer keeps its draft untouched.
type Focus uint8

const (
	FocusWorkspaces Focus = iota
	FocusSessions
	FocusQuota
	FocusTargets
	FocusNotifications
	FocusTranscript
	FocusPrompt
	FocusSessionDecisions
	FocusDecisionReply
	FocusDecisionButton
	FocusPriorityButton
)

// Priority edits the active card directly. In conversation the card
// has a separate navigation focus. Neither button focus owns text.
func (f Focus) quickReplyField() bool {
	return f == FocusNotifications || f == FocusDecisionReply
}

// Decision controls live inside their pane's place in the dashboard
// Tab ring. Re-entering the pane never re-arms a reply button.
func (f Focus) tabStop() Focus {
	if f == FocusDecisionReply || f == FocusDecisionButton {
		return FocusSessionDecisions
	}
	if f == FocusPriorityButton {
		return FocusNotifications
	}
	return f
}

// SupportPane is a dashboard pane whose height the user can control.
type SupportPane uint8

const (
	SupportPaneSessions SupportPane = iota
	SupportPaneTargets
	SupportPaneQuota
)

func (p SupportPane) Focus() Focus {
	switch p {
	case SupportPaneSessions:
		return FocusSessions
	case SupportPaneTargets:
		return FocusTargets
	default:
		return FocusQuota
	}
}

// SupportPane is the support pane this focus stands for; ok is false for
// Workspaces, the transcript and Prompt.
func (f Focus) SupportPane() (pane SupportPane, ok bool) {
	switch f {
	case FocusSessions:
		return SupportPaneSessions, true
	case FocusTargets:
		return SupportPaneTargets, true
	case FocusQuota:
		return SupportPaneQuota, true
	default:
		return 0, false
	}
}

// focusOrder is the Tab order: Tab visits Workspaces, Sessions, the
// transcript, session decisions, Notifications, the composer, Targets and Profiles; the
// Notifications stop is the Priority deck and exists only while Priority is
// the main viewport, as the transcript and composer exist only while a
// conversation is. Shift-Tab reverses it.
var focusOrder = [...]Focus{
	FocusWorkspaces,
	FocusSessions,
	FocusTranscript,
	FocusSessionDecisions,
	FocusNotifications,
	FocusPrompt,
	FocusTargets,
	FocusQuota,
}

// Mode is the dialog, wizard or overlay that owns the dashboard, or
// ModeDashboard when none does. Every variant but ModeDashboard embeds a
// pointer to its dialog, so `if m, ok := d.mode.(ModeNew); ok {
// m.NewWizard... }` edits the open dialog in place.
//
//sumtype:decl
type Mode interface {
	isMode()
}

type ModeDashboard struct{}

type ModeNew struct{ *NewWizard }

type ModeResume struct{ *ResumeWizard }

// ModeResumeDialog is the unified picker for every session that is not live.
type ModeResumeDialog struct{ *ResumeDialog }

type ModeRepositoryOrigin struct{ *RepositoryOriginDialog }

// ModeMissingDirectory asks for the directory a Resume continues in when the
// session's own working directory is gone.
type ModeMissingDirectory struct{ *MissingDirectoryDialog }

type ModeConfigId struct{ *ConfigIdEditor }

type ModeTargetActions struct{ *TargetActionsDialog }

type ModeWeb struct{ *WebDialog }

type ModeWorkspaceManager struct{ *WorkspaceManager }

type ModeRename struct{ *RenameEditor }

// ModeChangedFiles is the selected session's changed files, branch, and
// upstream distance.
type ModeChangedFiles struct{ *ChangedFilesDialog }

// ModeNoticeLog is the last notices the footer showed, newest first.
type ModeNoticeLog struct{ *NoticeLogDialog }

type ModeSessionCpuReport struct{ *SessionCpuReportDialog }

type ModeSessionUsageReport struct{ *SessionUsageDialog }

type ModeEditContainer struct{ *ContainerEditor }

// ModeGitIdentity asks for the host's missing Git author identity before a
// new session.
type ModeGitIdentity struct{ *GitIdentityDialog }

type ModeImporting struct{ *ImportProgress }

type ModeConfirmImportBundle struct{ *ImportBundleConfirmation }

type ModeConfirm struct{ *ConfirmDialog }

// ModePalette is the searchable command palette: every command that applies
// right now.
type ModePalette struct{ *CommandPalette }

type ModeSetup struct{ *SetupDialog }

type ModeWelcome struct{ *WelcomeDialog }

func (ModeDashboard) isMode()           {}
func (ModeNew) isMode()                 {}
func (ModeResume) isMode()              {}
func (ModeResumeDialog) isMode()        {}
func (ModeRepositoryOrigin) isMode()    {}
func (ModeMissingDirectory) isMode()    {}
func (ModeConfigId) isMode()            {}
func (ModeTargetActions) isMode()       {}
func (ModeWeb) isMode()                 {}
func (ModeWorkspaceManager) isMode()    {}
func (ModeRename) isMode()              {}
func (ModeChangedFiles) isMode()        {}
func (ModeNoticeLog) isMode()           {}
func (ModeSessionCpuReport) isMode()    {}
func (ModeSessionUsageReport) isMode()  {}
func (ModeEditContainer) isMode()       {}
func (ModeGitIdentity) isMode()         {}
func (ModeImporting) isMode()           {}
func (ModeConfirmImportBundle) isMode() {}
func (ModeConfirm) isMode()             {}
func (ModePalette) isMode()             {}
func (ModeSetup) isMode()               {}
func (ModeWelcome) isMode()             {}

// modeDiscriminant is Rust's std::mem::discriminant of a Mode: which variant
// it is, ignoring the dialog it holds.
func modeDiscriminant(mode Mode) reflect.Type {
	return reflect.TypeOf(mode)
}

// cycleControl is the control after current in order, or before it when
// reverse, wrapping at both ends. A current not in order counts as the first.
func cycleControl[T comparable](current T, order []T, reverse bool) T {
	index := max(slices.Index(order, current), 0)
	var next int
	if reverse {
		next = index - 1
		if next < 0 {
			next = len(order) - 1
		}
	} else {
		next = (index + 1) % len(order)
	}
	return order[next]
}

// DashboardPasteTarget is the identity of the dashboard input which requested
// a background text paste.
type DashboardPasteTarget struct {
	itemID     string
	decisionID string
	revision   uint64
	mode       reflect.Type
	session    *string
	pane       PaneId
	focus      Focus
	// takesText is whether a text field of the open dialog could take the
	// text. Text asked for while a dialog was busy does not land in a field
	// that takes text again when it arrives.
	takesText bool
}

// quotaRenderedSelection is the selected quota row and the first and last
// line it was drawn on.
type quotaRenderedSelection struct {
	row   QuotaRow
	first int
	last  int
}

// conversationPaneArea is where one conversation pane's transcript and
// composer sat on the last frame.
type conversationPaneArea struct {
	pane       PaneId
	transcript uv.Rectangle
	prompt     uv.Rectangle
}

// paneSizeControlArea is the click target of one size control in a support
// pane's title.
type paneSizeControlArea struct {
	pane SupportPane
	size PaneSize
	area uv.Rectangle
}

// rowClick is the session and time of a left click on a Sessions-pane row.
type rowClick struct {
	// sessionID is the clicked row's session; empty for the Priority row,
	// which is no session.
	sessionID string
	at        time.Time
}

// modalClickTransition is the cell and time of the click that opened or
// closed a modal.
type modalClickTransition struct {
	position uv.Position
	at       time.Time
}

// workspaceScrollSelection is the selected workspace tab's id and row, the
// tab strip's width and the pane's inner height, as of the last frame.
type workspaceScrollSelection struct {
	workspaceID string
	row         int
	tabsWidth   int
	height      int
}

// DashboardState is the stateful, renderable projection of controller
// configuration and state.
//
// The fields wrapped in Tracked are the inputs the session facts and the
// Sessions pane's order are derived from (see session_view.go).
type DashboardState struct {
	wakingSessions         wiretypes.SortedStringSet
	notificationCards      *core.SnapshotMap[string, wiretypes.NotificationCard]
	formHolders            core.SnapshotMap[string, string]
	unreadFrontiers        core.SnapshotMap[string, uint64]
	notificationDismissals Tracked[core.SnapshotMap[string, core.NotificationDismissal]]
	sessionVerdicts        Tracked[core.SnapshotMap[string, wiretypes.SessionVerdict]]
	servedAttention        Tracked[core.SnapshotMap[string, core.SessionAttention]]
	pasteRevision          uint64
	// questionPress is a press on a question's answer control: both the
	// form's pending click and a selection candidate; see
	// RouteQuestionPress.
	questionPress    *uv.Position
	pendingWelcome   *WelcomeDialog
	operatorPresence OperatorPresence
	// reconciliationVisits counts reconciliation passes for tests.
	reconciliationVisits  int
	rowIndex              RowIndex
	sessionNamesField     chat.SessionNames
	sessionNamesRevision  uint64
	presentedRecords      core.SnapshotMap[string, core.SessionRecord]
	durableRecords        core.SnapshotMap[string, core.SessionRecord]
	nativeRunningByParent map[string]map[string]struct{}
	nativeByParent        Tracked[map[string]map[string]struct{}]
	nativeByOwner         map[string]map[string]struct{}
	sessionFactsField     SessionFacts
	cpuRollupsField       CpuRollups
	sessionOrderField     SessionOrder
	projectNamesField     ProjectNames
	config                Tracked[core.Config]
	profileCapabilities   core.ProfileCapabilitiesSnapshot
	liveCapabilityConfig  *core.Config
	liveCapabilityKeys    map[string]string
	// profileLoginStatuses is the sign-in status of saved profiles, read off
	// the loop when Settings opens and after a login. Missing entries are
	// drafts or not yet read.
	profileLoginStatuses map[string]core.LoginStatus
	// profileLoginRefresh is set when a surface that shows sign-in status
	// opened, or a login finished. The dashboard loop reads the statuses off
	// the loop when it takes this.
	profileLoginRefresh bool
	// profileLoginGeneration orders status reads so a slow earlier read
	// cannot replace a newer one.
	profileLoginGeneration uint64
	// pendingSetupLogin is a managed profile (generation, profile id) saved
	// from setup whose login starts after the save result and updated
	// configuration have been applied.
	pendingSetupLogin          *wiretypes.DaemonPair[uint64, string]
	draftCapabilityKeys        map[string]string
	draftCapabilityConfig      *core.Config
	pendingCapabilityConfig    *core.Config
	profileHydrationGeneration uint64
	profileHydrationPending    bool
	// profileHydrationSent is the capability demand last sent for a Settings
	// draft, so each draft selection is warmed once rather than after every
	// background reply.
	profileHydrationSent *string
	// A failed demand waits for a snapshot, config frame, or reconnect.
	profileHydrationFailedDemand *string
	profileHydrationReported     map[profileHydrationFailure]struct{}
	// keybinds are the resolved `[keys]` bindings, refreshed whenever
	// configuration is replaced so a `config.toml` edit takes effect without
	// a restart.
	keybinds core.Keybinds
	// prefixPending is whether the prefix key has been pressed and the next
	// key completes a chord. Cleared by that key, by Esc, and by any mouse
	// press.
	prefixPending   bool
	state           Tracked[core.StateState]
	quotas          map[string]wiretypes.ProfileQuota
	quotaRefreshing map[string]struct{}
	QuotaPreferred  map[string]struct{}
	sessionDetails  Tracked[map[string]*SessionDetail]
	// sessionReviewsField is the controller's complete review projection,
	// keyed by session. Review state is an overlay on the primary session
	// lifecycle and is replaced as a whole whenever a runtime snapshot
	// arrives, so removals clear stale row badges as well as closing the
	// review pane.
	sessionReviewsField    Tracked[map[string][]wiretypes.RuntimeReviewView]
	projectSources         Tracked[core.SnapshotMap[string, core.ProjectSourceIdentity]]
	checkpointArchiveSizes core.SharedSnapshot[map[string]*uint64]
	// stoppedRecords are stopped records loaded one at a time: the row
	// picked in the resume dialog, the session `mj go` starts in, and a
	// session just imported. The runtime feed carries only live sessions;
	// read both through DashboardState.sessionRecord.
	stoppedRecords core.SnapshotMap[string, client.SessionRecordWithVerdict]
	// launchRecency is what new-session defaults are chosen from. The feed
	// carries only live sessions, so this summary of every session arrives
	// beside them.
	launchRecency []wiretypes.LaunchRecency
	recentLaunch  *core.RecentLaunch
	// containerUpgradeSessions is the daemon's verdict, delivered with its
	// records in the same runtime frame.
	containerUpgradeSessions map[string]struct{}
	failedLaunchRetries      map[string]struct{}
	sessionOperations        Tracked[core.SnapshotMap[string, SessionOperationDisplay]]
	// standbyPrompts are the real composers parked in front of sessions that
	// are not attached yet: a Starting/Resuming transition or an in-flight
	// attach. Keyed per session so each draft stays with its row; the
	// controller hands the draft to the real composer when the chat opens.
	standbyPrompts map[string]*chat.ChatState
	// moveOperations are durable move intents retained by the daemon,
	// including failed and cancelled operations that still have an explicit
	// recovery action.
	moveOperations  core.SnapshotMap[string, core.MoveOperation]
	capacityDetails map[string]wiretypes.RuntimeHostCapacity
	// containerCapacities is the daemon's hard container budget, including
	// in-flight resume and move reservations. Raw host utilization remains
	// in capacityDetails.
	containerCapacities map[string]wiretypes.RuntimeContainerCapacity
	// targetStorage is the daemon storage owner's verdict per target host.
	// The daemon is the only judge of a full disk; this surface shows what
	// it says.
	targetStorage []core.TargetStorageView
	// versionLabel is the build stamped on the workspace pane, as `v2.11.0 go`.
	// Tests render testVersionLabel instead.
	versionLabel string
	// daemonStamps is how the Workspaces pane names the daemon this
	// dashboard is using, longest first; the pane draws the longest that
	// fits. Empty while no daemon answers. See SetDaemonBuild.
	daemonStamps []string
	// availability is the one answer to which profiles and runtimes are
	// there.
	availability AvailabilityAvailability
	// projectDirectoryChecks says whether the local directories of
	// configured projects exist, so the project picker can mark the ones
	// that are gone without touching the filesystem while it draws.
	projectDirectoryChecks map[string]ProjectDirectoryCheck
	// mountHistoryRefreshPending is set when the New wizard opened and the
	// stored mount and project history should be read again, since sessions
	// created after startup add to it.
	mountHistoryRefreshPending bool
	gitIdentityGate            GitIdentityGate
	// gitIdentityFollowup is the new-session action a settled Git identity
	// check let through; nil when there is none.
	gitIdentityFollowup DashboardAction
	// awaitedMachines are machines Settings just added whose first check
	// has not answered yet, each with whether the configuration has been
	// seen to hold it (awaitAddedMachines, reportAwaitedMachines). They only
	// decide a notice: nothing waits on them.
	awaitedMachines map[string]bool
	// reopeningWizard is true only while TakeWizardReturn opens the wizard
	// again, so the wizard keeps the target step it was left from.
	reopeningWizard bool
	// wizardReturn is the session wizard to open again when Settings
	// closes, set by the wizard's own Add machine… (TakeWizardReturn).
	wizardReturn *wizardReturn
	// heldUIRequests are dashboard requests (`mj ui`) waiting for the open
	// dialog to close, oldest first.
	heldUIRequests         []wiretypes.UiRequest
	commandSessionOverride *string
	// sessionsScroll, targetsScroll and quotaScroll are persisted scroll
	// offsets for the three list panes, so each scrolls only far enough to
	// keep its selection visible instead of jumping back to the top every
	// frame. Written by the renderer after it lets the table settle.
	sessionsScroll int
	targetsScroll  int
	quotaScroll    int
	// quotaViewport is the height of the quota viewport at the previous
	// render, in lines.
	quotaViewport int
	// quotaRenderedSelection is the selection and line range from the
	// previous quota render, before refresh reordering.
	quotaRenderedSelection *quotaRenderedSelection
	// recenterOnSelection makes the next render keep one row beyond the
	// selection visible in the direction of the latest keyboard or wheel
	// navigation, when it fits. This is consumed by that pane's renderer
	// after the movement.
	recenterOnSelection *Focus
	// sessionsWheelScrolledFrom is the selected session the user scrolled
	// the Sessions list away from with the wheel. While that session stays
	// selected, the renderer keeps the wheel's offset instead of scrolling
	// the selection back into view.
	sessionsWheelScrolledFrom *string
	capacityIndex             int
	quotaSelection            QuotaRow
	// quotaExpanded is the set of expanded groups, in Rust's BTreeSet order.
	quotaExpanded []QuotaGroup
	// newWizardExpandedProviders are the provider groups retained across
	// openings of the new-session picker.
	newWizardExpandedProviders map[core.QuotaProvider]struct{}
	quotaProviders             ProviderDiscovery
	// quotaRowAreas are the last rendered Quota row bounds, by profile id,
	// for the row's right-click menu.
	quotaRowAreas  []wiretypes.DaemonPair[string, uv.Rectangle]
	quotaPoolAreas []wiretypes.DaemonPair[QuotaRow, uv.Rectangle]
	focus          Focus
	// paneSizes are the independently selected sizes of Sessions, Targets,
	// and Quota.
	paneSizes     PaneSizes
	notifications NotificationsPane
	// frameSnapshot shares one frame's Priority decks and counts between
	// every reader that frame; nil outside a frame, where each reader computes
	// its own. See prioritySnapshot.
	frameSnapshot *prioritySnapshot
	activity      activityQueue
	// navigation is the active pane and its assignment, the sole session
	// selection.
	navigation        ConversationNavigation
	pendingNavigation *PendingNavigation
	// navigationSubagentParent is set when a workspace switch was requested
	// for a child: open its parent's Sub-agents view before restoring
	// pendingNavigation.
	navigationSubagentParent *string
	paneMenu                 *PaneMenu
	// mainView is what the single main viewport shows: Priority or the
	// selected session. Nothing else records it.
	mainView MainView
	// openingSession is the session an attach is running for, while it is
	// still in flight. The conversation band draws as empty for as long as
	// this is set to a session other than the one on screen, so the
	// transcript never belongs to a different row than the highlight.
	openingSession    *string
	paneAreas         *[dashboardPaneCount]uv.Rectangle
	notificationsArea *uv.Rectangle
	// narrowLayout is whether the last frame was too narrow for a sidebar,
	// so the Sessions list was stacked above the conversation in its compact
	// form. Read by the renderer's size checks; set once per frame.
	narrowLayout bool
	// tooSmall is the size the last frame needed when "Terminal too small"
	// replaced the dashboard, and nil when it drew the dashboard. The renderer
	// decides it once per frame; see OnlyTooSmallShown.
	tooSmall TerminalSizeRequirement
	// conversationPaneAreas is where each conversation pane's transcript and
	// composer sat on the last frame, so the controller can route a mouse
	// event by what the pointer is over rather than by what has focus, and
	// to the pane it is over.
	conversationPaneAreas []conversationPaneArea
	// conversationAreaField is the whole conversation band from the last
	// frame: the rectangle the tiled panes are laid out in. Splits and
	// directional pane focus are computed against it.
	conversationAreaField *uv.Rectangle
	resumeSessionsArea    *uv.Rectangle
	// frameSurfaces are the selectable surfaces, rebuilt by every frame in
	// render order so the selection engine can hit-test the screen the user
	// is looking at.
	frameSurfaces chat.FrameSurfaces
	surfaceForm   chat.Form[SurfaceControl]
	// sessionActionFocus is the optional action row selection inside
	// Sessions. A focused action temporarily owns Up/Down/Left/Right/Enter
	// while the pane itself keeps the selected session anchored to the
	// conversation.
	sessionActionFocus *CommandId
	// sessionsFilter is the Sessions pane's search and state filter, when one
	// is open.
	sessionsFilter Tracked[*SessionsFilter]
	// sessionsFiltersByScope are filters retained independently for the
	// top-level list and each nested sub-agent workspace. The active filter
	// remains the single authority. The zero ChildWorkspace (no parent id)
	// stands for the top-level list, Rust's None key.
	sessionsFiltersByScope map[ChildWorkspace]*SessionsFilter
	// sessionsText is what the daemon said about the Sessions filter's text
	// in conversations.
	sessionsText Tracked[SessionsTextSearch]
	// recentCommands are the commands run lately, newest first, for the
	// palette's Recent group.
	recentCommands []CommandId
	// resumeRowsField are the rows the open resume dialog shows, derived from
	// the records, the scans, and the dialog's own search. Rebuilt where
	// those change, in the background; empty when no dialog is open.
	resumeRowsField  []ResumeRow
	resumeImportable []client.WikiNativeKey
	// resumeRowsIdentity is the list identity of resumeRowsField, computed
	// by the build that produced the rows.
	resumeRowsIdentity string
	// resumeFactsInputs are the session-facts revisions the last build read,
	// so derived attention and activity changes without their own
	// invalidation still rebuild.
	resumeFactsInputs *[8]uint64
	// resumeBuildGeneration is bumped by every invalidation. One build is in
	// flight at most (resumeBuildInFlight is its generation), and the dirty
	// flag asks for exactly one more when the inputs changed since it took
	// them.
	resumeBuildGeneration uint64
	resumeBuildInFlight   *uint64
	resumeBuildDirty      bool
	// resumeBuildAuto makes a test's rebuild finish at once, as Rust's
	// #[cfg(test)] field of the same name does.
	resumeBuildAuto bool
	// resumeHitCounts is how many rows the current query matched on each
	// tab, indexed by ResumeTab.index (Rust's [usize; ResumeTab::COUNT]).
	// All zero when nothing is typed. The Live count is the Live list's own
	// length, metadata and conversation matches. Rebuilt beside
	// resumeRowsField, from the same merge, so the tabs a person is not
	// looking at can still say where their hits are.
	resumeHitCounts []int
	// sessionRowAreas are the last frame's row hitboxes for the Sessions
	// pane, keyed by the session each row drew, so a pointer event acts on
	// that session even when the list has changed since. Each rect spans the
	// summary line and every visible preview line beneath it, so a click
	// anywhere on the row selects it.
	sessionRowAreas     []wiretypes.DaemonPair[string, uv.Rectangle]
	projectHeadingAreas []wiretypes.DaemonPair[string, uv.Rectangle]
	// priorityRowArea is the pinned Priority row's hitbox; nil when the
	// Sessions list is not on screen.
	priorityRowArea *uv.Rectangle
	// paneSizeControlAreas are click targets for the visible size controls
	// in each support-pane title.
	paneSizeControlAreas []paneSizeControlArea
	// paneMaximizeEnabledField says whether the current frame gives each
	// pane a larger allocation when its size changes from Standard to the
	// exclusive Maximized state.
	paneMaximizeEnabledField [dashboardPaneCount]bool
	// collapsedProjectKeys are projects the user has collapsed in the
	// focused Sessions pane. Absent means expanded, so a project that
	// appears later starts expanded without any extra bookkeeping.
	collapsedProjectKeys      Tracked[map[string]struct{}]
	alertSequence             *uint64
	pendingAlerts             []PendingAlert
	attentionNavigation       *AttentionNavigation
	renderedFailureDismissals map[string]struct{}
	// decisionCards are the daemon's open Decision Cards (see
	// decision_cards.go). Tracked because the Sessions `?` badge derives from
	// them.
	decisionCards   Tracked[publishedDecisions]
	inlineDecisions inlineDecisionPane
	// lastRowClick is the session and time of the most recent left click on
	// a Sessions-pane row, so the next click can be recognized as a double
	// click.
	lastRowClick           *rowClick
	mode                   Mode
	usageRequestGeneration uint64
	targetTestRun          uint64
	// containerSaveID is the id of the last save of container settings. It is
	// kept outside the editor, so a late answer cannot match one opened later.
	containerSaveID uint64
	// containerLoadID is the id of the last read the container editor asked
	// for, kept outside the editor for the same reason.
	containerLoadID uint64
	// goMode is Rust's `go` field (a Go keyword).
	goMode     *GoMode
	simpleMode bool
	// launchProjectDirectory is the Git repository `mj` was started in,
	// found before the dashboard opened. The new-session wizard offers it as
	// the local project.
	launchProjectDirectory *string
	goWorkspaces           map[string]GoMode
	// goContexts holds each workspace's (project directory, branch) or the
	// error reading it.
	goContexts map[string]client.DaemonResult[wiretypes.DaemonPair[string, string]]
	// gitStatus is what each session's checkout looked like when last read,
	// for the branch on its row and the changed-files overlay.
	gitStatus map[string]client.DaemonResult[core.SessionGitStatus]
	// gitProbeAt is when each session's checkout was last asked about, so
	// the host reads a visible session's status about once a minute and no
	// more.
	gitProbeAt map[string]time.Time
	// unreachableNotices is the unreachable-worker notice last shown for
	// each session, so the notice can be withdrawn once the worker answers
	// again.
	unreachableNotices map[string]chat.NoticeID
	// feedFailure is what keeps this dashboard from following the daemon, and
	// storeFailureSessions are the sessions that the daemon cannot keep current
	// because its own store fails; storeFailure is the one text for all of them.
	// showContinuingFailure decides which failure is shown.
	feedFailure                   *string
	storeFailureSessions          map[string]struct{}
	storeFailure                  string
	modalClickTransition          *modalClickTransition
	suppressModalRelease          bool
	spinnerSavePending            bool
	sessionPreflightGeneration    uint64
	nextSuspendPreflightRequestID uint64
	wikiSearchGeneration          uint64
	// nextMovePreparationRequestID is the monotonic identity for move
	// preparation requests. This lives outside the wizard so a late reply
	// cannot match a newly opened wizard.
	nextMovePreparationRequestID uint64
	// nextProjectRequestID is the same for creating and removing projects.
	nextProjectRequestID uint64
	// pathChecks counts the path checks asked for. PathInputContext carries it,
	// so an answer cannot match a later check of the same text.
	pathChecks uint64
	// archiveRestoresInFlight are archived transcripts, by wiki id, whose
	// restore has been sent and has not reported back yet. The restore
	// wizard closes as soon as it sends the restore, so this, not the
	// wizard, is what keeps a second press or a reopened wizard from
	// restoring the same transcript twice.
	archiveRestoresInFlight map[string]struct{}
	// resumePreflightGeneration is the sessionPreflightGeneration a
	// resume's check was sent under. The check is in flight while that
	// generation is current: every result of the check, and closing the
	// wizard or changing its draft, moves the generation on. A restore uses
	// it too while its attached directories are checked; once the restore is
	// sent, its hold is the set above instead.
	resumePreflightGeneration *uint64
	notices                   chat.Notices
	// openReport is the notice about the conversation opened last.
	openReport openReport
	// profileSelection is the provider selection asked for last and its notice.
	// It outlives the draft that asked, so the reply can withdraw the notice.
	profileSelection profileSelectionNotice
	// workspaceName is the attached workspace name, used by the first-run
	// screen.
	workspaceName  string
	workspaceNames map[string]string
	// workspaceOrder is the stable tab order. Runtime snapshots may arrive in
	// a different map order, so existing ids retain their position and new
	// ids append.
	workspaceOrder []string
	// activeWorkspaceID is the local filter applied to the one global live
	// session feed.
	activeWorkspaceID Tracked[*string]
	// childWorkspace is the parent whose direct children temporarily replace
	// the ordinary workspace tabs.
	childWorkspace Tracked[*ChildWorkspace]
	nativeAgents   Tracked[map[string]*NativeAgentPane]
	sessionCPU     Tracked[core.SnapshotMap[string, wiretypes.SessionCpuView]]
	nativeSources  core.SnapshotMap[string, core.NativeAgentView]
	// stoppedSubagents are stored conversations of Mjolnir sub-agents that
	// have stopped, drawn read-only because there is no worker to attach to.
	stoppedSubagents map[string]*StoppedSubagentPane
	// stoppedBySuspend are sub-agents whose records left because their
	// parent's suspend stopped them, for the host to let their
	// conversations go.
	stoppedBySuspend StoppedBySuspend
	// workspaceViews is dashboard-only state retained while the user
	// switches tabs.
	workspaceViews map[string]WorkspaceViewState
	// workspacePaneSizesModified: a pane-size update from the controller may
	// not overwrite a local edit made in this client, even when it arrives
	// after the edit.
	workspacePaneSizesModified map[string]struct{}
	// workspaceLayoutsModified is the same rule for the conversation pane
	// layout: a controller update may not overwrite an arrangement this
	// client has already changed.
	workspaceLayoutsModified   map[string]struct{}
	workspaceTabAreas          []wiretypes.DaemonPair[string, uv.Rectangle]
	subagentWorkspaceCloseArea *uv.Rectangle
	workspacePaneArea          *uv.Rectangle
	workspaceScroll            int
	workspaceScrollSelected    *workspaceScrollSelection
	// workspaceScrollGeometry is (tab rows, visible rows) from the last
	// frame.
	workspaceScrollGeometry *wiretypes.DaemonPair[int, int]
	workspaceScrollbar      chat.ScrollbarDrag
	workspaceDropdownArea   *uv.Rectangle
	// workspaceHamburgerArea is the hamburger's exact three-cell rectangle
	// from the last frame. Rebuilt with the tabs so stale geometry cannot
	// activate an invisible manager control after the pane disappears.
	workspaceHamburgerArea *uv.Rectangle
	// workspaceControlFocus is transient focus inside the workspace pane.
	// The pane remains the persisted top-level focus; this only
	// distinguishes its tabs from the pinned manager button.
	workspaceControlFocus         WorkspaceControlFocus
	workspaceManagementGeneration uint64
	workspaceManagementRevision   uint64
	// workspaceManager is the manager for workspaceManagementGeneration. It
	// stays reachable while another modal displaces the manager so a mutation
	// already in flight still receives its result and refresh.
	workspaceManager     *WorkspaceManager
	renderChangeSnapshot RenderChangeSnapshot
	// lastEventConsumed is whether a handler took responsibility for the
	// event being dispatched.
	lastEventConsumed bool
	// nowFunc overrides time.Now for Priority age rendering, for every click
	// window and for the dashboard's own notifications bar when tests need
	// deterministic time.
	nowFunc func() time.Time
}

func (d *DashboardState) now() time.Time {
	if d.nowFunc != nil {
		return d.nowFunc()
	}
	return time.Now()
}

// WorkspaceViewState is dashboard-only state retained while the user
// switches workspace tabs.
type WorkspaceViewState struct {
	sessionsScroll            int
	sessionsWheelScrolledFrom *string
	targetsScroll             int
	quotaScroll               int
	capacityIndex             int
	quotaSelection            QuotaRow
	paneSizes                 PaneSizes
	conversationLayout        core.ConversationLayout
	collapsedProjectKeys      map[string]struct{}
	focus                     Focus
}

func workspaceViewStateFromDashboard(dashboard *DashboardState) WorkspaceViewState {
	var wheelScrolledFrom *string
	if dashboard.sessionsWheelScrolledFrom != nil {
		from := *dashboard.sessionsWheelScrolledFrom
		wheelScrolledFrom = &from
	}
	return WorkspaceViewState{
		sessionsScroll:            dashboard.sessionsScroll,
		sessionsWheelScrolledFrom: wheelScrolledFrom,
		targetsScroll:             dashboard.targetsScroll,
		quotaScroll:               dashboard.quotaScroll,
		capacityIndex:             dashboard.capacityIndex,
		quotaSelection:            dashboard.quotaSelection,
		paneSizes:                 dashboard.paneSizes,
		conversationLayout:        dashboard.ExportConversationLayout(),
		collapsedProjectKeys:      maps.Clone(*dashboard.collapsedProjectKeys.Get()),
		focus:                     dashboard.focus,
	}
}

func (d *DashboardState) FinishSpinnerStyleSave() {
	d.spinnerSavePending = false
}

// NewDashboardState is Rust's DashboardState::new.
func NewDashboardState(config core.Config, state core.StateState, quotas map[string]wiretypes.ProfileQuota) *DashboardState {
	operatorPresence := state.OperatorPresence
	launchRecency := wiretypes.LaunchRecencyOf(state.Sessions)
	sidebarSize := config.SidebarSize
	// The dashboard is a client: the stamp names its own version.
	// `mj daemon status` names the daemon's.
	versionLabel := "v" + core.PackageVersion
	if testing.Testing() {
		versionLabel = testVersionLabel
	}
	// Rust moves the map into the dashboard; clone so a caller's map never
	// aliases the dashboard's quotas, which ApplyQuota mutates.
	quotas = maps.Clone(quotas)
	if quotas == nil {
		quotas = map[string]wiretypes.ProfileQuota{}
	}
	paneSizes := core.NewPaneSizes()
	paneSizes.Sessions = sidebarSize
	defaultWorkspace := core.DefaultWorkspaceID
	var paneMaximizeEnabled [dashboardPaneCount]bool
	for index := range paneMaximizeEnabled {
		paneMaximizeEnabled[index] = true
	}
	dashboard := &DashboardState{
		presentedRecords:           state.Sessions,
		durableRecords:             state.Sessions,
		nativeRunningByParent:      map[string]map[string]struct{}{},
		nativeByParent:             NewTracked(map[string]map[string]struct{}{}),
		nativeByOwner:              map[string]map[string]struct{}{},
		keybinds:                   config.Keybinds(),
		profileLoginStatuses:       map[string]core.LoginStatus{},
		quotaProviders:             providerDiscoveryStart(&config),
		config:                     NewTracked(config),
		state:                      NewTracked(state),
		quotas:                     quotas,
		quotaRefreshing:            map[string]struct{}{},
		QuotaPreferred:             map[string]struct{}{},
		sessionDetails:             NewTracked(map[string]*SessionDetail{}),
		sessionReviewsField:        NewTracked(map[string][]wiretypes.RuntimeReviewView{}),
		projectSources:             NewTracked(core.NewSnapshotMap[string, core.ProjectSourceIdentity]()),
		checkpointArchiveSizes:     core.NewSharedSnapshot(map[string]*uint64{}),
		notificationDismissals:     NewTracked(core.NewSnapshotMap[string, core.NotificationDismissal]()),
		sessionVerdicts:            NewTracked(core.NewSnapshotMap[string, wiretypes.SessionVerdict]()),
		servedAttention:            NewTracked(core.NewSnapshotMap[string, core.SessionAttention]()),
		launchRecency:              launchRecency,
		containerUpgradeSessions:   map[string]struct{}{},
		failedLaunchRetries:        map[string]struct{}{},
		goWorkspaces:               map[string]GoMode{},
		goContexts:                 map[string]client.DaemonResult[wiretypes.DaemonPair[string, string]]{},
		gitStatus:                  map[string]client.DaemonResult[core.SessionGitStatus]{},
		gitProbeAt:                 map[string]time.Time{},
		unreachableNotices:         map[string]chat.NoticeID{},
		storeFailureSessions:       map[string]struct{}{},
		sessionOperations:          NewTracked(core.NewSnapshotMap[string, SessionOperationDisplay]()),
		standbyPrompts:             map[string]*chat.ChatState{},
		capacityDetails:            map[string]wiretypes.RuntimeHostCapacity{},
		containerCapacities:        map[string]wiretypes.RuntimeContainerCapacity{},
		versionLabel:               versionLabel,
		availability:               newAvailabilityAvailability(),
		projectDirectoryChecks:     map[string]ProjectDirectoryCheck{},
		focus:                      FocusSessions,
		paneSizes:                  paneSizes,
		notifications:              newNotificationsPane(),
		navigation:                 newConversationNavigation(),
		frameSurfaces:              chat.NewFrameSurfaces(),
		surfaceForm:                chat.NewForm[SurfaceControl](),
		sessionsFilter:             NewTracked[*SessionsFilter](nil),
		sessionsFiltersByScope:     map[ChildWorkspace]*SessionsFilter{},
		sessionsText:               NewTracked(SessionsTextSearch{}),
		resumeHitCounts:            make([]int, resumeTabCount),
		resumeRowsIdentity:         "[]",
		resumeBuildAuto:            testing.Testing(),
		paneMaximizeEnabledField:   paneMaximizeEnabled,
		collapsedProjectKeys:       NewTracked(map[string]struct{}{}),
		renderedFailureDismissals:  map[string]struct{}{},
		mode:                       ModeDashboard{},
		operatorPresence:           defaultOperatorPresence(),
		archiveRestoresInFlight:    map[string]struct{}{},
		workspaceNames:             map[string]string{},
		workspaceOrder:             []string{core.DefaultWorkspaceID},
		activeWorkspaceID:          NewTracked(&defaultWorkspace),
		childWorkspace:             NewTracked[*ChildWorkspace](nil),
		nativeAgents:               NewTracked(map[string]*NativeAgentPane{}),
		sessionCPU:                 NewTracked(core.NewSnapshotMap[string, wiretypes.SessionCpuView]()),
		stoppedSubagents:           map[string]*StoppedSubagentPane{},
		workspaceViews:             map[string]WorkspaceViewState{},
		workspacePaneSizesModified: map[string]struct{}{},
		workspaceLayoutsModified:   map[string]struct{}{},
		workspaceControlFocus:      WorkspaceControlFocusTabs,
	}
	dashboard.notices = chat.NewNoticesWithClock(dashboard.now)
	details := dashboard.sessionDetails.Mut()
	for id := range dashboard.state.Get().Sessions.Keys() {
		(*details)[id] = &SessionDetail{}
	}
	dashboard.clampSelections()
	dashboard.SetOperatorPresence(operatorPresence)
	return dashboard
}

func rectContains(area uv.Rectangle, column, row int) bool {
	return column >= area.Min.X && column < area.Max.X && row >= area.Min.Y && row < area.Max.Y
}

// moveIndex moves index by delta: a move up saturates at 0, a move down at
// len-1. A move up leaves an index already past the end where it lands, as
// Rust's does.
func moveIndex(index *int, length int, delta int) {
	if length == 0 {
		*index = 0
		return
	}
	if delta < 0 {
		*index = max(*index+delta, 0)
		return
	}
	*index = min(*index+delta, length-1)
}

func isPasteShortcut(key tea.KeyMsg) bool {
	pressed := key.Key()
	return pressed.Code == 'v' && pressed.Mod&(tea.ModCtrl|tea.ModSuper) != 0
}

// standbyPromptKey turns macOS's Super accelerator into Control for the
// standby composer, whose readline controls are Control chords.
func standbyPromptKey(key tea.KeyMsg) tea.KeyMsg {
	if runtime.GOOS != "darwin" {
		return key
	}
	pressed := key.Key()
	if !pressed.Mod.Contains(tea.ModSuper) || pressed.Mod.Contains(tea.ModAlt) {
		return key
	}
	pressed.Mod = pressed.Mod&^tea.ModSuper | tea.ModCtrl
	if _, release := key.(tea.KeyReleaseMsg); release {
		return tea.KeyReleaseMsg(pressed)
	}
	return tea.KeyPressMsg(pressed)
}

// dashboardAccelerator is the platform's primary accelerator: Super on
// macOS, Control elsewhere.
func dashboardAccelerator(modifiers tea.KeyMod) bool {
	if runtime.GOOS == "darwin" {
		return modifiers.Contains(tea.ModSuper)
	}
	return modifiers.Contains(tea.ModCtrl)
}
