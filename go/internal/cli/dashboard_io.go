// Port of mj-cli/src/dashboard/io.rs.
//
// One-shot background jobs the dashboard starts and the updates they report.
//
// Network jobs run as goroutines; synchronous work runs on its own goroutine
// too. Both answer over the dashboard's single dashboardIoUpdate channel,
// keeping work off the render loop and reporting failures as errors in the
// update.
//
// Rust's `Result<T, String>` payloads are a value field and an `err error`
// (nil for Ok) here, which is what the tui setters take; the GoContext and
// GitStatus handlers make the client.DaemonResult that tui.DashboardState's
// SetGoContext and SetGitStatus store. Rust's Box around a payload is
// dropped: Go values need no boxing.

package cli

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// dashboardIoUpdate is everything the dashboard learns from a background
// job.
//
//sumtype:decl
type dashboardIoUpdate interface{ isDashboardIoUpdate() }

// dashboardIoUpdateResumeRows is one finished session search build, reported
// under the generation it was taken at. The dashboard keeps only the newest.
type dashboardIoUpdateResumeRows struct {
	generation uint64
	answer     tui.ResumeRowsAnswer
	err        error
}

// dashboardIoUpdateGuardianStats is the daemon's Guardian review stats, or
// why they could not be read, for the Guardian settings page's request
// generation.
type dashboardIoUpdateGuardianStats struct {
	generation uint64
	response   core.GuardianStatsResponse
	err        error
}

// progressNotice is the footer notice that says an operation runs, zero for
// none. The update that ends the operation embeds it, and
// applyDashboardIoUpdate takes the notice down before it looks at the answer.
// So no answer can leave the notice up: not one that opens a dialog, and not
// one that is dropped because its wizard has closed.
type progressNotice struct{ notice chat.NoticeID }

func (p progressNotice) endedNotice() chat.NoticeID { return p.notice }

type dashboardIoUpdateProviderProfileSelection struct {
	generation uint64
	profileID  string
	err        error
}

type dashboardIoUpdateRuntimeConfirmationMissing struct {
	projectRequestID uint64 // Zero for a session launch.
	message          string
}

// dashboardIoUpdateMoveCancellationRequested is a dormant in-place Move
// cancellation the dashboard asked the daemon to start or settle.
type dashboardIoUpdateMoveCancellationRequested struct {
	sessionID string
	err       error
}

type dashboardIoUpdateOperatorAway struct {
	away     bool
	revision uint64
	err      error
}

type dashboardIoUpdateProfileHydration struct {
	generation uint64
	keys       map[string]string
	err        error
}

type dashboardIoUpdateSessionUsageFinished struct {
	generation uint64
	report     core.SessionUsageReport
	err        error
}

type dashboardIoUpdateRepositoryRemotesRepaired struct {
	// notice is this repair's progress notice.
	notice     chat.NoticeID
	generation *uint64
	retry      tui.DashboardAction
	err        error
}

// dashboardIoUpdateWorkspaceManagement is a workspace manager snapshot
// loaded away from the event loop, or a recovered draft.
type dashboardIoUpdateWorkspaceManagement struct {
	generation uint64
	result     workspaceManagementResult
	err        error
}

// dashboardIoUpdateWorkspaceMutation is a workspace manager mutation's
// confirmed result. Its read-only list refresh runs separately so a refresh
// failure cannot turn a committed mutation into a reported failure.
type dashboardIoUpdateWorkspaceMutation struct {
	generation uint64
	result     workspaceMutationResult
	err        error
}

// dashboardIoUpdateWorkspaceRefresh is the read-only list refresh that
// follows a confirmed workspace mutation.
type dashboardIoUpdateWorkspaceRefresh struct {
	generation uint64
	revision   uint64
	after      tui.WorkspaceMutation
	entries    []tui.WorkspaceManagementEntry
	err        error
}

type dashboardIoUpdateWorkspacePaneSizes struct {
	sizes map[string]core.PaneSizes
	err   error
}

type dashboardIoUpdateWorkspaceLayouts struct {
	layouts map[string]core.ConversationLayout
	err     error
}

type dashboardIoUpdateMaterializedSessionProjection struct {
	sessionID string
	detail    *tui.PreparedMaterializedSessionDetail
	err       error
}

type dashboardIoUpdateNotificationDismissed struct {
	sessionID string
	target    core.NotificationDismissal
	ordinal   uint64
	err       error
}

type dashboardIoUpdatePriorityActionFinished struct {
	incarnation string
	flightID    uint64
	request     core.PriorityActionRequest
	result      core.PriorityActionResult
	err         error
}

// dashboardIoUpdateTranscriptTailSeed is a bounded tail of a resumed
// session's stored transcript, loaded off the event loop so the
// conversation is not blank while the poller catches up.
type dashboardIoUpdateTranscriptTailSeed struct {
	materialized *core.MaterializedSession
}

type dashboardIoUpdateNotificationMessageRead struct {
	request    tui.NotificationReadRequest
	generation uint64
	// text is nil when the message had no text to show.
	text *string
	err  error
}

type dashboardIoUpdateStoredSessionSummary struct {
	sessionID  string
	generation uint64
	summary    tui.PreparedMaterializedSessionSummary
	err        error
}

// dashboardIoUpdateStoppedSubagentTranscript is the stored tail of a
// stopped sub-agent's conversation, which is read rather than attached to.
type dashboardIoUpdateStoppedSubagentTranscript struct {
	sessionID string
	// session is nil when nothing is stored.
	session *core.MaterializedSession
	err     error
}

type dashboardIoUpdateProjectSource struct {
	sessionID string
	source    core.ProjectSourceIdentity
	err       error
}

type dashboardIoUpdateChatOpened struct {
	generation uint64
	sessionID  string
	prepared   *chat.PreparedChat
	err        error
}

type dashboardIoUpdateNativeAgentHistory struct {
	owner string
	child string
	page  core.NativeAgentHistoryPage
	err   error
}

type dashboardIoUpdateNativeAgentStopped struct {
	owner string
	child string
	err   error
}

// dashboardIoUpdateInterruptAllFinished: Interrupt all finished sending.
// Each failure names the session or native sub-agent view it was for.
type dashboardIoUpdateInterruptAllFinished struct {
	result client.InterruptAllResult
	err    error
}

// dashboardIoUpdateReviewRefused: the daemon refused a review action. The
// message is a sentence for the person who pressed the key, so it goes back
// to the chat that sent it. (Rust attaches this comment to
// NativeAgentHistory.)
type dashboardIoUpdateReviewRefused struct {
	sessionID string
	message   string
}

type dashboardIoUpdateCreateSession struct {
	update dashboardCreateSessionUpdate
}

// dashboardIoUpdateDaemonRestarted: an explicit daemon restart finished.
// The sentence is what the surface shows: which build came up, or (as err)
// why no daemon of this build did.
type dashboardIoUpdateDaemonRestarted struct {
	sentence string
	err      error
}

type dashboardIoUpdateGoSelectionSaved struct{ err error }

// dashboardIoUpdateGoContext is the answer of a read of a session's
// checkout directory and branch: the pair, or the read's failure, which the
// handler logs.
type dashboardIoUpdateGoContext struct {
	sessionID string
	working   wiretypes.DaemonPair[string, string]
	err       error
}

// dashboardIoUpdateGitStatus is the answer of a read of a session's git
// status, or the read's failure, which the handler logs.
type dashboardIoUpdateGitStatus struct {
	sessionID string
	status    core.SessionGitStatus
	err       error
}

type dashboardIoUpdateGoPrepared struct {
	launch tui.DashboardActionGoLaunch
	recipe core.GoRecipe
	err    error
}

type dashboardIoUpdateRemotePreflight struct {
	generation uint64
	launch     tui.DashboardAction
	outcome    remotePreflightOutcome
	err        error
}

type dashboardIoUpdateRenameSession struct {
	sessionID string
	// title is the title the daemon stored, or the attempted one on failure.
	title string
	err   error
}

type dashboardIoUpdateNotificationsIgnored struct {
	ignored bool
	err     error
}

type dashboardIoUpdateChangeWorkspace struct {
	sessionID     string
	workspaceName string
	err           error
}

type dashboardIoUpdateMoveOriginPrepared struct {
	sessionID       string
	moveOperationID string
	operation       *atomic.Bool
}

type dashboardIoUpdateStartupPromptOutcomes struct {
	sessionID string
	outcomes  map[string]wiretypes.StartupPromptOutcome
	err       error
}

// dashboardIoUpdateStartupPromptQueued is a prompt typed into a standby
// composer and handed to the daemon for delivery once the session is live.
// (Rust attaches this comment to MoveOriginPrepared.)
type dashboardIoUpdateStartupPromptQueued struct {
	sessionID            string
	prompt               chat.StartupPrompt
	err                  error
	definitelyUnaccepted bool
}

// dashboardIoUpdateStartupPromptWithdrawn is the daemon's answer to taking
// a recalled prompt back: withdrawn true when it is withdrawn, false when it
// had already been sent.
type dashboardIoUpdateStartupPromptWithdrawn struct {
	sessionID string
	prompt    chat.StartupPrompt
	withdrawn bool
	err       error
}

// dashboardIoUpdateContainerSettings is the daemon's answer to a container
// settings change: saved, or upgradePreview when the change needs an upgrade
// first.
type dashboardIoUpdateContainerSettings struct {
	progressNotice
	resizeNotice string
	// resizeName is the name resizeNotice uses, kept apart from its text.
	resizeName     chat.SessionName
	saveID         uint64
	sessionID      string
	upgradePreview *core.ContainerUpgradePreview
	err            error
}

// dashboardIoUpdateProjectDirectory is whether a configured project's local
// directory exists; nil when the check could not tell.
type dashboardIoUpdateProjectDirectory struct {
	path   string
	exists *bool
}

type dashboardIoUpdateProjectCatalog struct {
	progressNotice
	context *string
	catalog core.ProjectCatalogView
	err     error
}

// dashboardIoUpdateMountHistory is a project refresh's read of the recent
// project directories. Only a read that succeeded is sent: a failed one ends
// the refresh with its failure (dashboardIoUpdateProjectCatalog).
type dashboardIoUpdateMountHistory struct {
	context  *string
	metadata client.StoredSessionMetadata
}

type dashboardIoUpdateTargetTest struct {
	warnings []string
	run      uint64
	err      error
}

type dashboardIoUpdateConfigRename struct {
	what string
	err  error
}

// dashboardIoUpdateContainerSettingsReloaded is the stored metadata read
// again after the daemon saved container settings saveID; the save is
// reported once the read has ended.
type dashboardIoUpdateContainerSettingsReloaded struct {
	read         storedMetadataRead
	saveID       uint64
	sessionID    string
	resizeNotice string
	resizeName   chat.SessionName
}

// dashboardIoUpdateContainerHistory is the stored metadata the container
// editor read when it opened, for the editor that waits for loadID.
type dashboardIoUpdateContainerHistory struct {
	read   storedMetadataRead
	loadID uint64
}

// dashboardIoUpdateQuotaRefreshRequested is the daemon's answer to a
// Refresh: it accepted the request, refused it, or could not be reached
// (daemonAnswered).
type dashboardIoUpdateQuotaRefreshRequested struct {
	request *manualQuotaRequest
	// requestID is what the daemon was asked under.
	requestID string
	// receipt is the daemon's receipt for an accepted request; nil when it
	// sent none.
	receipt *client.QuotaRefreshReceipt
	err     error
}

type dashboardIoUpdateCapacityRefreshRequested struct{ err error }

// dashboardIoUpdateQuotaProbeRequested is the daemon's answer to a single
// profile's Refresh: it accepted the probe, refused it, or could not be
// reached (daemonAnswered).
type dashboardIoUpdateQuotaProbeRequested struct {
	progressNotice
	profileID string
	request   *quotaProbeRequest
	err       error
}

// dashboardIoUpdateGitIdentityChecked is the host's global Git author
// identity, read before the first new session of this run.
type dashboardIoUpdateGitIdentityChecked struct {
	identity client.GitIdentity
	err      error
}

// dashboardIoUpdateGitIdentitySaved is the host's global Git author
// identity after the dialog saved it.
type dashboardIoUpdateGitIdentitySaved struct {
	identity client.GitIdentity
	err      error
}

type dashboardIoUpdateWebAccess struct {
	generation uint64
	access     tui.WebViewerAccess
}

// dashboardIoUpdateResumeCandidates is the resume dialog's stopped
// sessions. The discovery id is the dialog's; an answer for one that has
// closed is dropped there.
type dashboardIoUpdateResumeCandidates struct {
	discoveryID uint64
	candidates  client.ResumeCandidates
	err         error
}

// dashboardIoUpdateResumeRecord is the record of the row picked in the
// resume dialog; nil when the daemon has none.
type dashboardIoUpdateResumeRecord struct {
	sessionID string
	record    *client.SessionRecordWithVerdict
	err       error
}

// dashboardIoUpdateWikiSync is one SessionWiki sync status. The episode is
// the dialog's; an answer for an older one is dropped there.
type dashboardIoUpdateWikiSync struct {
	dialog  bool
	episode uint64
	status  client.WikiSyncStatus
	err     error
}

// dashboardIoUpdateWikiRows is one session history search result. The request
// id is the dialog's; an answer for an older one is dropped there.
type dashboardIoUpdateWikiRows struct {
	requestID uint64
	page      client.WikiSearchPage
	err       error
}

type dashboardIoUpdateResumeTextMatches struct {
	requestID uint64
	page      client.SessionTextSearchPage
	err       error
}

// dashboardIoUpdateSessionTextMatches is the daemon's answer to a Sessions
// filter search of conversation text. The request id is the dashboard's; an
// answer for an older one is dropped there.
type dashboardIoUpdateSessionTextMatches struct {
	requestID uint64
	page      client.SessionTextSearchPage
	err       error
}

// dashboardIoUpdateWikiBrief is one archived session's briefing, for the
// resume dialog's preview.
type dashboardIoUpdateWikiBrief struct {
	wikiID string
	brief  string
	err    error
}

// dashboardIoUpdateWikiHits is one archived session's matching passages,
// for the resume dialog's preview while a query is active; nil when none.
type dashboardIoUpdateWikiHits struct {
	wikiID   string
	query    string
	userOnly bool
	hits     *client.WikiHitTranscript
	err      error
}

type dashboardIoUpdateWebListeners struct {
	generation uint64
	processes  []tui.WebListenerProcess
	err        error
}

type dashboardIoUpdateWebAccessError struct {
	generation uint64
	message    string
}

type dashboardIoUpdateFirstRunStarted struct{}

type dashboardIoUpdateFirstRunConfigured struct {
	report client.FirstRunSetupReport
}

// dashboardIoUpdateFirstRunChecked carries Rust's
// `Result<Option<Vec<String>>, String>`: checked is false when setup was not
// due (None), and problems are the prerequisite failures otherwise.
type dashboardIoUpdateFirstRunChecked struct {
	checked  bool
	problems []string
	err      error
}

type dashboardIoUpdateSetupSaved struct {
	receipt      *client.SetupSaveReceipt
	generation   uint64
	config       core.Config
	err          error
	loginProfile *string
}

type dashboardIoUpdateSetupDiscovered struct {
	generation uint64
	detection  tui.SetupDetection
	err        error
}

// dashboardIoUpdateProfileLoginStatuses is saved-profile sign-in statuses
// read before Settings draws them.
type dashboardIoUpdateProfileLoginStatuses struct {
	generation uint64
	statuses   map[string]core.LoginStatus
	err        error
}

type dashboardIoUpdateAvailabilityCheckRequested struct{ err error }

// dashboardIoUpdateBuildCachePreviewed: key is the serde_json::Value the
// tui hands out (tui.DashboardState.BuildCachePreviewed takes it as any).
type dashboardIoUpdateBuildCachePreviewed struct {
	generation          uint64
	key                 any
	preview             *core.BuildCachePreview
	err                 error
	installMbxAvailable bool
}

type dashboardIoUpdateMbxInstalled struct {
	generation uint64
	key        any
	machineID  string
	// installed and err are Rust's `result`; preview and previewErr its
	// `preview`.
	installed           string
	err                 error
	preview             *core.BuildCachePreview
	previewErr          error
	installMbxAvailable bool
}

type dashboardIoUpdateArchiveSpacePreviewed struct {
	generation    uint64
	olderThanDays *uint32
	preview       core.ArchiveSpacePreview
	err           error
}

type dashboardIoUpdateQuotaPreferredSaved struct {
	err error
}

type dashboardIoUpdateSpinnerStyleSaved struct {
	style core.SpinnerStyle
	err   error
}

type dashboardIoUpdateTerminalDraft struct {
	sessionID string
	revision  uint64
	err       error
}

type dashboardIoUpdateActivityRead struct {
	sent    *uint64
	through uint64
	err     error
}

func (dashboardIoUpdateActivityRead) isDashboardIoUpdate() {}

type dashboardIoUpdateReadReceipt struct {
	sessionID string
	through   uint64
	err       error
}

// dashboardIoUpdateCreatedProject is a new repository (owner/name) and the
// folder it was cloned into, or why the project could not be created. A
// project without a folder arrives as a dashboardIoUpdateCreatedBundle.
// requestID here and in the two updates below is the action's.
type dashboardIoUpdateCreatedProject struct {
	progressNotice
	requestID  uint64
	repository string
	directory  string
	err        error
}

type dashboardIoUpdateCreatedBundle struct {
	progressNotice
	requestID uint64
	created   createdBundleUpdate
	err       error
}

type dashboardIoUpdateRemovedBundle struct {
	requestID uint64
	bundleID  string
	err       error
}

// dashboardIoUpdateImportedSessionApplied is the read of a saved import's
// record. err is set when the session could not be opened; applied still
// names the import then.
type dashboardIoUpdateImportedSessionApplied struct {
	applied importedDashboardSessionApply
	err     error
}

type dashboardIoUpdateLifecycleReloaded struct {
	reloaded *lifecycleReloaded
}

type dashboardIoUpdateLifecycleCancellation struct {
	progressNotice
	sessionID string
	err       error
}

type dashboardIoUpdateContainerUpgradePreview struct {
	progressNotice
	sessionID   string
	upgradeOnly bool
	preview     core.ContainerUpgradePreview
	err         error
}

type dashboardIoUpdateKeepListing struct {
	request *tui.DashboardActionListKeep
	page    wiretypes.SessionListing
	err     error
}

func (dashboardIoUpdateKeepListing) isDashboardIoUpdate() {}

type dashboardIoUpdateSuspendPreflight struct {
	sessionID string
	requestID uint64
	preflight core.SuspendPreflight
	err       error
}

type dashboardIoUpdateSuspendBlockersResolved struct {
	sessionID string
	requestID uint64
	result    core.ResolveSuspendBlockersResponse
	err       error
}

type dashboardIoUpdateBlockerPromptSent struct {
	sessionID string
	err       error
}

type dashboardIoUpdateContainerUpgradeQueued struct{ err error }

type dashboardIoUpdateMovePrepared struct {
	sessionID   string
	requestID   uint64
	preparation core.MovePreparation
	err         error
}

// dashboardIoUpdateCheckpointArchiveSizes: sizes carries Rust's
// `BTreeMap<String, Result<Option<u64>, String>>` as the daemon's
// CheckpointArchiveSizes reply does.
type dashboardIoUpdateCheckpointArchiveSizes struct {
	generation uint64
	targets    map[string]string
	sizes      map[string]client.DaemonResult[*uint64]
}

type dashboardIoUpdateWorkerDiagnosis struct {
	sessionID string
	episodeID uint64
	// diagnosis is nil when the worker had nothing to add.
	diagnosis *string
	err       error
}

type dashboardIoUpdateProjectDiscovery struct {
	// job is the discovery that answers, and holds the picker context it was
	// asked for.
	job       *pathInputJob
	discovery core.ProjectDiscovery
	err       error
}

type dashboardIoUpdatePathCompletions struct {
	// job is the request that answers, and holds the draft it was asked for.
	job        *pathInputJob
	prefix     string
	completion core.PathCompletion
	err        error
}

type dashboardIoUpdateMountValidation struct {
	progressNotice
	context  string
	source   string
	resolved string
	forced   *string
	err      error
}

// dashboardIoUpdateSessionMountValidation: failure is Rust's
// `Option<(String, String)>`, the mount source (First) and why it failed
// (Second); nil when every mount passed.
type dashboardIoUpdateSessionMountValidation struct {
	progressNotice
	generation uint64
	launch     tui.DashboardAction
	failure    *wiretypes.DaemonPair[string, string]
	err        error
}

type dashboardIoUpdateResumeRepositoryPreflight struct {
	progressNotice
	generation            uint64
	launch                tui.DashboardAction
	submittedRepositoryID *string
	apply                 resumeRepositoryPreflightApply
	err                   error
}

type dashboardIoUpdateContainerPathResolved struct {
	context string
	path    string
	err     error
}

type dashboardIoUpdateSetupPathResolved struct {
	generation uint64
	draft      any
	path       []string
	value      string
	resolved   string
	err        error
}

// dashboardIoUpdateProjectValidation carries Rust's `Result<(PathBuf,
// ManagedWorktreeOptions, bool), String>` as
// tui.DashboardState.ApplyResolvedProjectDirectory takes it.
type dashboardIoUpdateProjectValidation struct {
	progressNotice
	context      string
	directory    string
	resolved     string
	options      core.ManagedWorktreeOptions
	reviewNotice *string
	err          error
}

// dashboardIoUpdateReplacementDirectoryValidation is the answer about the
// directory the missing-directory dialog asked for. The context names the
// dialog and its text when it asked; the dashboard drops the answer when
// either has changed.
type dashboardIoUpdateReplacementDirectoryValidation struct {
	progressNotice
	context  string
	resolved string
	plain    core.PlainDirectoryReason
	err      error
}

// dashboardIoUpdateClipboardText: clipboard providers may use a blocking
// desktop IPC call. The result is delivered here after that work finishes
// off the loop.
type dashboardIoUpdateClipboardText struct {
	progressNotice
	target tui.DashboardPasteTarget
	text   string
	err    error
}

// dashboardIoUpdateClipboardWritten: a copied selection reached the desktop
// clipboard, or did not. Only a failure needs reporting: the notice for a
// successful copy is already on screen.
type dashboardIoUpdateClipboardWritten struct{ err error }

type dashboardIoUpdateImage struct {
	req    tui.DecisionImageRequest
	pixels image.Image
	err    error
}

func (dashboardIoUpdateImage) isDashboardIoUpdate() {}

type dashboardIoUpdateBrowserOpened struct {
	copied string
	url    string
	err    error
}

func (dashboardIoUpdateResumeRows) isDashboardIoUpdate()                     {}
func (dashboardIoUpdateGuardianStats) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateProviderProfileSelection) isDashboardIoUpdate()       {}
func (dashboardIoUpdateRuntimeConfirmationMissing) isDashboardIoUpdate()     {}
func (dashboardIoUpdateMoveCancellationRequested) isDashboardIoUpdate()      {}
func (dashboardIoUpdateOperatorAway) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateProfileHydration) isDashboardIoUpdate()               {}
func (dashboardIoUpdateSessionUsageFinished) isDashboardIoUpdate()           {}
func (dashboardIoUpdateRepositoryRemotesRepaired) isDashboardIoUpdate()      {}
func (dashboardIoUpdateWorkspaceManagement) isDashboardIoUpdate()            {}
func (dashboardIoUpdateWorkspaceMutation) isDashboardIoUpdate()              {}
func (dashboardIoUpdateWorkspaceRefresh) isDashboardIoUpdate()               {}
func (dashboardIoUpdateWorkspacePaneSizes) isDashboardIoUpdate()             {}
func (dashboardIoUpdateWorkspaceLayouts) isDashboardIoUpdate()               {}
func (dashboardIoUpdateMaterializedSessionProjection) isDashboardIoUpdate()  {}
func (dashboardIoUpdateNotificationDismissed) isDashboardIoUpdate()          {}
func (dashboardIoUpdatePriorityActionFinished) isDashboardIoUpdate()         {}
func (dashboardIoUpdateTranscriptTailSeed) isDashboardIoUpdate()             {}
func (dashboardIoUpdateNotificationMessageRead) isDashboardIoUpdate()        {}
func (dashboardIoUpdateStoredSessionSummary) isDashboardIoUpdate()           {}
func (dashboardIoUpdateStoppedSubagentTranscript) isDashboardIoUpdate()      {}
func (dashboardIoUpdateProjectSource) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateChatOpened) isDashboardIoUpdate()                     {}
func (dashboardIoUpdateNativeAgentHistory) isDashboardIoUpdate()             {}
func (dashboardIoUpdateNativeAgentStopped) isDashboardIoUpdate()             {}
func (dashboardIoUpdateInterruptAllFinished) isDashboardIoUpdate()           {}
func (dashboardIoUpdateReviewRefused) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateCreateSession) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateDaemonRestarted) isDashboardIoUpdate()                {}
func (dashboardIoUpdateGoSelectionSaved) isDashboardIoUpdate()               {}
func (dashboardIoUpdateGoContext) isDashboardIoUpdate()                      {}
func (dashboardIoUpdateGitStatus) isDashboardIoUpdate()                      {}
func (dashboardIoUpdateGoPrepared) isDashboardIoUpdate()                     {}
func (dashboardIoUpdateRemotePreflight) isDashboardIoUpdate()                {}
func (dashboardIoUpdateRenameSession) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateNotificationsIgnored) isDashboardIoUpdate()           {}
func (dashboardIoUpdateChangeWorkspace) isDashboardIoUpdate()                {}
func (dashboardIoUpdateMoveOriginPrepared) isDashboardIoUpdate()             {}
func (dashboardIoUpdateStartupPromptOutcomes) isDashboardIoUpdate()          {}
func (dashboardIoUpdateStartupPromptQueued) isDashboardIoUpdate()            {}
func (dashboardIoUpdateStartupPromptWithdrawn) isDashboardIoUpdate()         {}
func (dashboardIoUpdateContainerSettings) isDashboardIoUpdate()              {}
func (dashboardIoUpdateProjectDirectory) isDashboardIoUpdate()               {}
func (dashboardIoUpdateProjectCatalog) isDashboardIoUpdate()                 {}
func (dashboardIoUpdateMountHistory) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateTargetTest) isDashboardIoUpdate()                     {}
func (dashboardIoUpdateConfigRename) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateContainerSettingsReloaded) isDashboardIoUpdate()      {}
func (dashboardIoUpdateContainerHistory) isDashboardIoUpdate()               {}
func (dashboardIoUpdateQuotaRefreshRequested) isDashboardIoUpdate()          {}
func (dashboardIoUpdateCapacityRefreshRequested) isDashboardIoUpdate()       {}
func (dashboardIoUpdateQuotaProbeRequested) isDashboardIoUpdate()            {}
func (dashboardIoUpdateGitIdentityChecked) isDashboardIoUpdate()             {}
func (dashboardIoUpdateGitIdentitySaved) isDashboardIoUpdate()               {}
func (dashboardIoUpdateWebAccess) isDashboardIoUpdate()                      {}
func (dashboardIoUpdateResumeCandidates) isDashboardIoUpdate()               {}
func (dashboardIoUpdateResumeRecord) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateWikiSync) isDashboardIoUpdate()                       {}
func (dashboardIoUpdateWikiRows) isDashboardIoUpdate()                       {}
func (dashboardIoUpdateResumeTextMatches) isDashboardIoUpdate()              {}
func (dashboardIoUpdateSessionTextMatches) isDashboardIoUpdate()             {}
func (dashboardIoUpdateWikiBrief) isDashboardIoUpdate()                      {}
func (dashboardIoUpdateWikiHits) isDashboardIoUpdate()                       {}
func (dashboardIoUpdateWebListeners) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateWebAccessError) isDashboardIoUpdate()                 {}
func (dashboardIoUpdateFirstRunStarted) isDashboardIoUpdate()                {}
func (dashboardIoUpdateFirstRunConfigured) isDashboardIoUpdate()             {}
func (dashboardIoUpdateFirstRunChecked) isDashboardIoUpdate()                {}
func (dashboardIoUpdateSetupSaved) isDashboardIoUpdate()                     {}
func (dashboardIoUpdateSetupDiscovered) isDashboardIoUpdate()                {}
func (dashboardIoUpdateProfileLoginStatuses) isDashboardIoUpdate()           {}
func (dashboardIoUpdateAvailabilityCheckRequested) isDashboardIoUpdate()     {}
func (dashboardIoUpdateBuildCachePreviewed) isDashboardIoUpdate()            {}
func (dashboardIoUpdateMbxInstalled) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateArchiveSpacePreviewed) isDashboardIoUpdate()          {}
func (dashboardIoUpdateQuotaPreferredSaved) isDashboardIoUpdate()            {}
func (dashboardIoUpdateSpinnerStyleSaved) isDashboardIoUpdate()              {}
func (dashboardIoUpdateTerminalDraft) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateReadReceipt) isDashboardIoUpdate()                    {}
func (dashboardIoUpdateCreatedBundle) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateCreatedProject) isDashboardIoUpdate()                 {}
func (dashboardIoUpdateRemovedBundle) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateImportedSessionApplied) isDashboardIoUpdate()         {}
func (dashboardIoUpdateLifecycleReloaded) isDashboardIoUpdate()              {}
func (dashboardIoUpdateLifecycleCancellation) isDashboardIoUpdate()          {}
func (dashboardIoUpdateContainerUpgradePreview) isDashboardIoUpdate()        {}
func (dashboardIoUpdateSuspendPreflight) isDashboardIoUpdate()               {}
func (dashboardIoUpdateSuspendBlockersResolved) isDashboardIoUpdate()        {}
func (dashboardIoUpdateBlockerPromptSent) isDashboardIoUpdate()              {}
func (dashboardIoUpdateContainerUpgradeQueued) isDashboardIoUpdate()         {}
func (dashboardIoUpdateMovePrepared) isDashboardIoUpdate()                   {}
func (dashboardIoUpdateCheckpointArchiveSizes) isDashboardIoUpdate()         {}
func (dashboardIoUpdateWorkerDiagnosis) isDashboardIoUpdate()                {}
func (dashboardIoUpdateProjectDiscovery) isDashboardIoUpdate()               {}
func (dashboardIoUpdatePathCompletions) isDashboardIoUpdate()                {}
func (dashboardIoUpdateMountValidation) isDashboardIoUpdate()                {}
func (dashboardIoUpdateSessionMountValidation) isDashboardIoUpdate()         {}
func (dashboardIoUpdateResumeRepositoryPreflight) isDashboardIoUpdate()      {}
func (dashboardIoUpdateContainerPathResolved) isDashboardIoUpdate()          {}
func (dashboardIoUpdateSetupPathResolved) isDashboardIoUpdate()              {}
func (dashboardIoUpdateProjectValidation) isDashboardIoUpdate()              {}
func (dashboardIoUpdateReplacementDirectoryValidation) isDashboardIoUpdate() {}
func (dashboardIoUpdateClipboardText) isDashboardIoUpdate()                  {}
func (dashboardIoUpdateClipboardWritten) isDashboardIoUpdate()               {}
func (dashboardIoUpdateBrowserOpened) isDashboardIoUpdate()                  {}

// activeLifecycleOperation is a lifecycle operation this dashboard started
// and is still waiting on.
type activeLifecycleOperation struct {
	moveSource *core.SessionRecord
	moveChoice *tui.ProfileChoice
	retirement *chatRetirement
	cancelled  *atomic.Bool
	kind       tui.SessionOperationKind
	// suspendConsent is the consent a suspend operation was submitted with;
	// nil for every other operation.
	suspendConsent *core.SuspendConsent
	// noticeName is how notices named the session when the operation
	// began. The completion notice falls back to it when the record is
	// already gone.
	noticeName chat.SessionName
	// notice is the progress the operation's end takes down: its own, or that
	// of its cancellation. Zero for an operation whose every end sets another
	// notice.
	notice chat.NoticeID
}

type workspaceManagementResult struct {
	// entries is nil for a result that only reports a recovered draft.
	entries *[]tui.WorkspaceManagementEntry
	// recoveredDraft is the draft a recovery claimed; nil for other results.
	recoveredDraft *recoveredWorkspaceDraft
	// detailsPending: the entries carry the workspace list ahead of their
	// drafts: the dialog shows them at once and keeps mutations off until
	// the details answer.
	detailsPending bool
}

type workspaceMutationResult struct {
	mutation    tui.WorkspaceMutationResult
	draftNotice *string
}

// recoveredWorkspaceDraft is Rust's `(source, session_id, text)`.
type recoveredWorkspaceDraft struct {
	source    core.RetiredDetachedDraft
	sessionID string
	text      string
}

// registeredDashboardSession is a launch the daemon registered. Its
// registration and the create wait's answer both carry it, on separate
// channels, and either can be applied first.
type registeredDashboardSession struct {
	retryLaunch tui.DashboardAction
	session     core.SessionRecord
	cancelled   *atomic.Bool
	// ended is set when the dashboard loop takes the create wait's answer.
	// Only the loop reads or writes it. A registration applied after the
	// answer neither waits for the feed nor shows "Launching …".
	ended bool
	// archiveClaimReleased is set when this launch released its archive
	// restore's claim, at its registration or its answer, whichever the loop
	// applies first. Only the loop reads or writes it. Claims are kept by
	// archive, so the launch's other event must not release the claim a
	// later restore of the same archive took in between.
	archiveClaimReleased bool
}

// releaseLaunchArchiveRestore releases the archive claim of the restore
// that launch follows, once; nothing for a create.
func (c *dashboardContext) releaseLaunchArchiveRestore(launch *registeredDashboardSession) {
	if launch.archiveClaimReleased {
		return
	}
	launch.archiveClaimReleased = true
	c.dashboard.FinishArchiveRestore(launch.retryLaunch)
}

//sumtype:decl
type dashboardCreateSessionUpdate interface {
	isDashboardCreateSessionUpdate()
}

type dashboardCreateSessionUpdateRemoteRepair struct {
	// notice is the launch's progress notice.
	notice   chat.NoticeID
	bundleID string
	repairs  []core.LocalRemoteRepair
	retry    tui.DashboardAction
}

type dashboardCreateSessionUpdateRegistered struct {
	registered *registeredDashboardSession
}

type dashboardCreateSessionUpdateFailed struct {
	message     string
	retryLaunch tui.DashboardAction
	// final is whether the daemon refused the launch finally
	// (client.IsFinalRefusal), so the dialog offers no Retry launch.
	final bool
}

func (dashboardCreateSessionUpdateRemoteRepair) isDashboardCreateSessionUpdate() {}
func (dashboardCreateSessionUpdateRegistered) isDashboardCreateSessionUpdate()   {}
func (dashboardCreateSessionUpdateFailed) isDashboardCreateSessionUpdate()       {}

//sumtype:decl
type remotePreflightOutcome interface{ isRemotePreflightOutcome() }

type remotePreflightOutcomeReady struct {
	bundleSize   *core.HostContainerSize
	repositories []tui.RemoteRepositoryPreview
}

type remotePreflightOutcomeRepair struct {
	repairs []core.LocalRemoteRepair
}

func (remotePreflightOutcomeReady) isRemotePreflightOutcome()  {}
func (remotePreflightOutcomeRepair) isRemotePreflightOutcome() {}

type importedDashboardSessionApply struct {
	unverifiedSources []mjimport.UnverifiedImportSource
	verdict           wiretypes.SessionVerdict
	harness           string
	nativeSessionID   string
	session           core.SessionRecord
	bundle            core.ProjectBundle
}

type createdBundleUpdate struct {
	notice   *string
	bundleID string
	bundle   core.ProjectBundle
}

type resumeRepositoryPreflightApply struct {
	preflight core.ResumeRepositorySourcePreflight
}

type lifecycleReload struct {
	update dashboardLifecycleUpdate
	// operation is nil when no local operation was waiting.
	operation *activeLifecycleOperation
}

type lifecycleReloaded struct {
	reload lifecycleReload
	read   storedMetadataRead
}

// storedMetadataRead is the answer to one read of the stored metadata
// (spawnStoredMetadataRead).
type storedMetadataRead struct {
	metadata client.StoredSessionMetadata
	err      error
}

// remotePreflightOutcomeFrom is Rust's `From<PreflightNew> for
// RemotePreflightOutcome`.
func remotePreflightOutcomeFrom(result client.PreflightNew) remotePreflightOutcome {
	if len(result.RemoteRepairs) != 0 {
		return remotePreflightOutcomeRepair{repairs: result.RemoteRepairs}
	}
	repositories := make([]tui.RemoteRepositoryPreview, 0, len(result.RemoteRepositories))
	for _, repository := range result.RemoteRepositories {
		repositories = append(repositories, tui.RemoteRepositoryPreview{
			RepositoryID:  repository.ID,
			FetchURL:      repository.FetchURL,
			DefaultBranch: repository.DefaultBranch,
			PushURLs:      repository.PushURLs,
		})
	}
	return remotePreflightOutcomeReady{bundleSize: result.BundleSize, repositories: repositories}
}

func storedSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error) {
	return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.StoredSessionMetadata, error) {
		return api.StoredSessionMetadata(ctx)
	})
}

// pendingRuntimeUpdate: completed mutations wait for their referenced
// objects in the runtime feed. They never install the independent snapshots
// used to perform the mutation.
type pendingRuntimeUpdate struct {
	// notice says that the update waits.
	notice   chat.NoticeID
	update   dashboardIoUpdate
	deadline time.Time
}

// runtimeConfirmationMissing is the notice when a wait expires and the
// reason an imported session could not be opened.
const runtimeConfirmationMissing = "The operation was saved, but the runtime feed has not confirmed it. Reconnect to refresh the view before retrying"

// confirmedSetupConfig reads the same watch frame that will be installed.
// The watch may have advanced its revision without a config change or wakeup.
func (c *dashboardContext) confirmedSetupConfig(receipt *client.SetupSaveReceipt) (daemonfeed.RuntimeLaunchConfig, bool) {
	if receipt == nil || receipt.Incarnation == "" || receipt.Revision == 0 {
		return daemonfeed.RuntimeLaunchConfig{}, false
	}
	frame := c.runtimeConfig.Latest()
	return frame, frame.Incarnation == receipt.Incarnation && frame.Revision >= receipt.Revision
}

func (c *dashboardContext) savingWizard(update dashboardIoUpdateSetupSaved) bool {
	generation, open := c.dashboard.SavingOverWizard()
	return open && generation == update.generation
}

// A launch check may continue only after a confirmed publication or a
// definite refusal. An admitted save can outlive a lost HTTP response.
func (c *dashboardContext) resolveWizardSave(update dashboardIoUpdateSetupSaved) bool {
	if update.err != nil {
		var response *client.HttpApiError
		return client.IsConfirmedRefusal(update.err) || errors.As(update.err, &response) && response.IsHandoff()
	}
	frame, confirmed := c.confirmedSetupConfig(update.receipt)
	if confirmed {
		c.installRuntimeConfig(frame)
	}
	return confirmed
}

// awaitingRuntime reports whether the operation needs a change to the
// runtime view before the dashboard can act on its result.
func (c *dashboardContext) awaitingRuntime(update dashboardIoUpdate) bool {
	config := &c.controller.Config
	switch update := update.(type) {
	case dashboardIoUpdateSetupSaved:
		if update.err != nil || update.receipt == nil || !c.savingWizard(update) {
			return false
		}
		_, confirmed := c.confirmedSetupConfig(update.receipt)
		return !confirmed
	case dashboardIoUpdateCreatedBundle:
		if update.err != nil {
			return false
		}
		bundle, ok := config.Bundles[update.created.bundleID]
		return !ok || !projectBundleEqual(bundle, update.created.bundle)
	case dashboardIoUpdateRemovedBundle:
		_, present := config.Bundles[update.bundleID]
		return update.err == nil && present
	// An imported session is stopped, and the feed carries only live
	// sessions; only the project it may have added arrives there.
	case dashboardIoUpdateImportedSessionApplied:
		if update.err != nil {
			return false
		}
		bundle, ok := config.Bundles[update.applied.session.BundleID]
		return !ok || !projectBundleEqual(bundle, update.applied.bundle)
	case dashboardIoUpdateCreateSession:
		// An ended launch has nothing left to show in the session list, and
		// a session whose launch failed may never reach the feed.
		registered, ok := update.update.(dashboardCreateSessionUpdateRegistered)
		return ok && !registered.registered.ended && !c.controller.State.Sessions.ContainsKey(registered.registered.session.ID)
	default:
		return false
	}
}

// projectBundleEqual is ProjectBundle's derived PartialEq: every field,
// optional ones by value.
func projectBundleEqual(a, b core.ProjectBundle) bool {
	return a.PrimaryRepo == b.PrimaryRepo &&
		slices.EqualFunc(a.Repositories, b.Repositories, func(left, right core.ProjectRepository) bool {
			return left.ID == right.ID &&
				optionalStringEqual(left.Github, right.Github) &&
				optionalStringEqual(left.MbxNamespace, right.MbxNamespace) &&
				optionalStringEqual(left.Local, right.Local) &&
				left.Destination == right.Destination &&
				optionalStringEqual(left.GitRef, right.GitRef)
		})
}

// optionalStringEqual is Option<String>'s PartialEq.
func optionalStringEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// runtimeWaitExpired reports a saved change the feed has yet to confirm.
func runtimeWaitExpired(update dashboardIoUpdate) dashboardIoUpdate {
	switch update := update.(type) {
	case dashboardIoUpdateSetupSaved:
		update.receipt = nil
		return update
	case dashboardIoUpdateCreatedBundle:
		return dashboardIoUpdateRuntimeConfirmationMissing{projectRequestID: update.requestID, message: l10n.T(runtimeConfirmationMissing)}
	case dashboardIoUpdateRemovedBundle:
		return dashboardIoUpdateRuntimeConfirmationMissing{projectRequestID: update.requestID, message: l10n.T(runtimeConfirmationMissing)}
	case dashboardIoUpdateImportedSessionApplied:
		return dashboardIoUpdateImportedSessionApplied{applied: update.applied, err: l10n.Errorf(runtimeConfirmationMissing)}
	case dashboardIoUpdateCreateSession:
		return dashboardIoUpdateRuntimeConfirmationMissing{message: l10n.T(runtimeConfirmationMissing)}
	default:
		// Rust's `_ => unreachable!`. The message is built first so the
		// default is not a bare panic, which the sumtype check rejects.
		message := fmt.Sprintf("only reference-dependent results wait for runtime state, got %T", update)
		panic(message)
	}
}

// sessionNoticeName is how a notice names a session: the title the session
// list shows, or the short id when the session has no title or its record
// is gone (launch findings B-3 and R5-5).
func (c *dashboardContext) sessionNoticeName(sessionID string) string {
	return c.sessionNoticeLabel(sessionID).String()
}

// sessionNoticeLabel is sessionNoticeName with the short ID kept apart from
// the title. A notice passes it along with its text, so the bar cuts the
// title before the ID when the sentence does not fit.
func (c *dashboardContext) sessionNoticeLabel(sessionID string) chat.SessionName {
	return c.currentNoticeNames().NoticeLabel(sessionID)
}

// Only the store can order overlapping snapshots. Legacy daemons send no
// revision, so keep arrival order until the first versioned answer. From
// then on a delayed legacy reply cannot replace the new daemon's history.
// Container sizes come exclusively from the runtime feed.
func (c *dashboardContext) applyStoredMetadataRead(read storedMetadataRead) {
	if read.err != nil || !c.acceptsMetadata(read.metadata.Revision) {
		return
	}
	c.storeRevision = read.metadata.Revision
	c.controller.State.MountHistory = read.metadata.MountHistory
	c.dashboard.ApplyMountHistory(mountHistoryMap(read.metadata.MountHistory))
}

func (c *dashboardContext) acceptsMetadata(next client.StoreRevision) bool {
	current := c.storeRevision
	return current.Generation == 0 || next.Generation > current.Generation ||
		next.Generation == current.Generation && next.Sequence > current.Sequence
}

// failResumeRepositoryPreflight reports a Resume whose repository check did
// not answer Ready: the daemon's refusal as it wrote it, which tells the
// person what to change, or a check that failed.
func failResumeRepositoryPreflight(c *dashboardContext, err error) {
	if refusal, refused := client.RefusalText(err); refused {
		c.dashboard.FailResumePreflight(refusal)
		return
	}
	c.dashboard.FailResumePreflight(l10n.F("Could not check checkpoint repositories: %s", err.Error()))
}

// applyDashboardIoUpdate folds one finished background job into dashboard
// and controller state.
func (c *dashboardContext) applyDashboardIoUpdate(update dashboardIoUpdate) {
	if ended, ok := update.(interface{ endedNotice() chat.NoticeID }); ok {
		c.dashboard.ClearNotice(ended.endedNotice())
	}
	// These results can launch immediately. Keep their original generations
	// until the save has settled and the feed has reconciled the draft.
	switch update.(type) {
	case dashboardIoUpdateSessionMountValidation, dashboardIoUpdateResumeRepositoryPreflight:
		if _, saving := c.dashboard.SavingOverWizard(); saving {
			c.heldLaunchChecks = append(c.heldLaunchChecks, update)
			return
		}
	default:
	}
	var projectContext *string
	isProjectUpdate := false
	switch update := update.(type) {
	case dashboardIoUpdateProjectCatalog:
		projectContext, isProjectUpdate = update.context, true
	case dashboardIoUpdateMountHistory:
		projectContext, isProjectUpdate = update.context, true
	default:
	}
	if isProjectUpdate {
		current, hasCurrent := c.dashboard.ProjectCatalogContext()
		if projectContext == nil && hasCurrent || projectContext != nil && (!hasCurrent || *projectContext != current) {
			return
		}
	}
	if c.awaitingRuntime(update) {
		c.pendingRuntimeUpdates = append(c.pendingRuntimeUpdates, pendingRuntimeUpdate{
			notice:   c.dashboard.SetNotice(l10n.T("Saved; waiting for the runtime view…")),
			update:   update,
			deadline: time.Now().Add(saveAckTimeout),
		})
		return
	}
	switch update := update.(type) {
	case dashboardIoUpdateResumeRows:
		before := c.dashboard.ResumeImportable()
		c.dashboard.ApplyResumeRowsBuild(update.generation, update.answer, update.err)
		if requestID, query, userOnly, mostRecent, ok := c.dashboard.RefreshWikiSearchForImportChange(before); ok {
			previous := c.wikiSearchTask
			c.wikiSearchTask = &generationTask{generation: requestID, cancel: spawnWikiSearch(requestID, query, userOnly, mostRecent, c.dashboard.ResumeWikiSearchTab(), c.dashboard.ResumeImportable(), 0, c.dashboardIoTx)}
			if previous != nil {
				previous.cancel()
			}
		}
	case dashboardIoUpdateGuardianStats:
		c.dashboard.GuardianStatsFinished(update.generation, update.response, update.err)
	case dashboardIoUpdateOperatorAway:
		c.dashboard.OperatorAwayRequestFinished(update.away, update.revision, update.err)
	case dashboardIoUpdateRuntimeConfirmationMissing:
		c.dashboard.ReleaseProjectRequest(update.projectRequestID)
		// The change was saved; a late feed is not a failure.
		c.dashboard.SetNotice(update.message)
	case dashboardIoUpdateMoveCancellationRequested:
		name := c.sessionNoticeLabel(update.sessionID)
		if update.err == nil {
			c.dashboard.SetNotice(l10n.F("Move cancellation requested for %s.", name), name)
		} else {
			c.dashboard.SetFailureNotice(l10n.F("Could not cancel the Move for %s: %s", name, client.FailureText(update.err)), name)
		}
	case dashboardIoUpdateSessionUsageFinished:
		c.dashboard.ApplySessionUsageResult(update.generation, update.report, update.err)
	case dashboardIoUpdateWorkspacePaneSizes:
		if update.err != nil {
			c.dashboard.SetNotice(l10n.F("Could not load workspace pane sizes: %s", client.FailureText(update.err)))
			return
		}
		for _, workspaceID := range slices.Sorted(maps.Keys(update.sizes)) {
			if _, known := c.knownWorkspaceLayouts[workspaceID]; !known {
				continue
			}
			sizes := update.sizes[workspaceID]
			c.dashboard.CacheWorkspacePaneSizes(workspaceID, sizes)
			c.paneSizePersistence.remember(workspaceID, sizes)
		}
	case dashboardIoUpdateWorkspaceLayouts:
		if update.err != nil {
			c.dashboard.SetNotice(l10n.F("Could not load workspace layouts: %s", client.FailureText(update.err)))
			return
		}
		for _, workspaceID := range slices.Sorted(maps.Keys(update.layouts)) {
			if _, known := c.knownWorkspaceLayouts[workspaceID]; !known {
				continue
			}
			layout := update.layouts[workspaceID]
			c.workspaceLayouts[workspaceID] = layout
			c.dashboard.CacheWorkspaceLayout(workspaceID, layout)
			c.layoutPersistence.remember(workspaceID, layout)
		}
	case dashboardIoUpdateWorkspaceManagement:
		if update.err != nil {
			if !c.dashboard.FinishWorkspaceManagement(update.generation, nil, update.err, false).Foreground {
				c.dashboard.SetNotice(l10n.F("Workspace operation failed: %s", client.FailureText(update.err)))
			}
			return
		}
		result := update.result
		if draft := result.recoveredDraft; draft != nil {
			c.applyWorkspaceDraftRecovery(update.generation, draft.source, draft.sessionID, draft.text)
		}
		if result.entries == nil {
			return
		}
		c.applyWorkspaceManagementSnapshot(update.generation, *result.entries, result.detailsPending)
	case dashboardIoUpdateWorkspaceMutation:
		if update.err != nil {
			if !c.dashboard.FinishWorkspaceManagement(update.generation, nil, update.err, false).Foreground {
				c.dashboard.SetNotice(l10n.F("Workspace operation failed: %s", client.FailureText(update.err)))
			}
			return
		}
		result := update.result
		if result.draftNotice != nil {
			c.dashboard.WorkspaceDraftNotice(update.generation, *result.draftNotice)
		}
		outcome := c.dashboard.FinishWorkspaceMutation(update.generation, result.mutation)
		if result.mutation.Kind == tui.WorkspaceMutationClose {
			// The runtime feed alone owns tab names, layouts, the active tab
			// and composer disposal for every workspace, including the legacy
			// default whose deletion is carried by the feed's snapshot fact.
			workspaceID := result.mutation.WorkspaceID
			c.dashboard.SetNotice(l10n.T("Workspace deleted."))
			if pending := c.pendingWorkspaceSelection; pending != nil && *pending == workspaceID {
				c.pendingWorkspaceSelection = nil
			}
		}
		if result.mutation.Kind == tui.WorkspaceMutationCreate && outcome.Foreground && result.mutation.Created != nil {
			// The TUI owns the modal generation guard. It returns whether this
			// result still belongs to the visible manager, so a late create
			// cannot switch another tab.
			workspaceID := result.mutation.Created.ID
			c.dashboard.CancelModal()
			if _, known := c.knownWorkspaceLayouts[workspaceID]; known {
				c.selectWorkspace(&workspaceID)
			} else {
				// The tab opens with the feed frame that adds it.
				c.pendingWorkspaceSelection = &workspaceID
			}
		}
		if closing, ok := outcome.Action.(tui.DashboardActionCloseWorkspace); ok {
			spawnWorkspaceClose(closing.Generation, closing.WorkspaceID, c.dashboardIoTx, c.criticalOperations)
		}
		if c.dashboard.WorkspaceManagementIsCurrent(update.generation) && c.dashboardIoTx != nil {
			revision := c.dashboard.WorkspaceManagementRevision()
			spawnWorkspaceRefresh(update.generation, revision, result.mutation.Kind, c.dashboardIoTx)
		}
	case dashboardIoUpdateWorkspaceRefresh:
		if !c.dashboard.WorkspaceManagementAcceptsRefresh(update.generation, update.revision) {
			return
		}
		if update.err != nil {
			c.dashboard.SetNotice(workspaceRefreshFailureNotice(update.after))
			return
		}
		c.applyWorkspaceManagementSnapshot(update.generation, update.entries, false)
	case dashboardIoUpdateNativeAgentHistory:
		c.dashboard.NativeAgentHistoryLoaded(update.owner, update.child, update.page, update.err)
	case dashboardIoUpdateNativeAgentStopped:
		c.dashboard.NativeAgentStopFinished(update.owner, update.child, update.err)
	case dashboardIoUpdateInterruptAllFinished:
		if update.err != nil {
			c.dashboard.SetNotice(l10n.F("Could not interrupt all: %s", client.FailureText(update.err)))
			return
		}
		failures := make([]tui.InterruptFailure, 0, len(update.result.Failures))
		for _, failure := range update.result.Failures {
			failures = append(failures, tui.InterruptFailure{SessionID: failure.First, Error: failure.Second})
		}
		c.dashboard.InterruptAllFinished(int(update.result.Requested), failures)
	case dashboardIoUpdateReviewRefused:
		if conversation, ok := c.chats[update.sessionID]; ok {
			conversation.ReportReviewRefusal(update.message)
		} else {
			// The chat moved on; the refusal still belongs on screen.
			c.dashboard.SetNotice(update.message)
		}
	case dashboardIoUpdateMaterializedSessionProjection:
		c.finishMaterializedProjection(update.sessionID, update.detail, update.err)
	case dashboardIoUpdateNotificationDismissed:
		c.dashboard.NotificationDismissalFinished(update.sessionID, update.target, update.ordinal, update.err)
	case dashboardIoUpdatePriorityActionFinished:
		c.dashboard.ApplyPriorityActionResult(update.incarnation, update.flightID, update.request, update.result, update.err)
	case dashboardIoUpdateTranscriptTailSeed:
		var viewedThroughEventOrdinal uint64
		if session := c.controller.State.Sessions.GetShared(update.materialized.SessionID); session != nil {
			viewedThroughEventOrdinal = session.ViewedThroughEventOrdinal
		}
		c.requestMaterializedProjection(materializedProjectionFromSession(*update.materialized), viewedThroughEventOrdinal)
	case dashboardIoUpdateStoppedSubagentTranscript:
		c.dashboard.SetStoppedSubagentTranscript(update.sessionID, update.session, update.err)
	case dashboardIoUpdateNotificationMessageRead:
		if !c.summaryReads.finishItem(update.request, update.generation) {
			return
		}
		var text *string
		if update.err == nil {
			text = update.text
		}
		if c.dashboard.NotificationMessageReadFinished(&update.request, text) && update.err != nil {
			c.dashboard.SetNotice(l10n.F("Could not read notification message: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateStoredSessionSummary:
		if !c.summaryReads.finish(update.sessionID, update.generation) {
			return
		}
		if update.err == nil {
			c.dashboard.ApplyPreparedMaterializedSessionSummary(update.summary)
		}
		// Either way this session has answered, so the startup pick is one
		// summary closer to being able to choose.
		c.finishStartupSummary(update.sessionID)
	case dashboardIoUpdateProjectSource:
		delete(c.projectSourcesInFlight, update.sessionID)
		c.rememberSessionReadFailure(sessionRead{operation: projectSourceLabel, sessionID: update.sessionID}, attemptFailure(update.err))
		if update.err == nil {
			c.dashboard.SetProjectSource(update.sessionID, update.source)
		}
	case dashboardIoUpdateChatOpened:
		c.applyChatOpened(update)
	case dashboardIoUpdateDaemonRestarted:
		if update.err == nil {
			c.dashboard.SetNotice(update.sentence)
		} else {
			c.dashboard.SetFailureNotice(update.err.Error())
		}
	case dashboardIoUpdateGoSelectionSaved:
		c.goSelectionInFlight = false
		if update.err != nil {
			c.dashboard.SetFailureNotice(l10n.F("Could not remember this conversation: %s", update.err.Error()))
		}
	case dashboardIoUpdateGitStatus:
		delete(c.gitProbesInFlight, update.sessionID)
		c.rememberSessionReadFailure(sessionRead{operation: gitStatusLabel, sessionID: update.sessionID}, attemptFailure(update.err))
		c.dashboard.SetGitStatus(update.sessionID, daemonResult(update.status, update.err))
	case dashboardIoUpdateGoContext:
		c.goContextInFlight = false
		c.rememberSessionReadFailure(sessionRead{operation: goContextLabel, sessionID: update.sessionID}, attemptFailure(update.err))
		c.dashboard.SetGoContext(update.sessionID, daemonResult(update.working, update.err))
	case dashboardIoUpdateGoPrepared:
		launch := update.launch
		if update.err == nil {
			launch.Recipe = update.recipe
			action := c.dashboard.GoLaunchAction(launch)
			startSessionLaunch(c, action)
			return
		}
		if active, ok := c.dashboard.ActiveWorkspaceID(); ok && active == launch.WorkspaceID {
			c.dashboard.ShowLaunchFailure(client.FailureText(update.err), launch)
		} else {
			c.dashboard.SetFailureNotice(l10n.F(
				"Session preparation failed in workspace %s: %s. Return to that workspace to retry.",
				launch.WorkspaceID, client.FailureText(update.err),
			))
		}
	case dashboardIoUpdateProviderProfileSelection:
		action := c.dashboard.ApplyProviderProfileSelection(update.generation, update.profileID, update.err)
		c.uiRequestActions = append(c.uiRequestActions, action)
	case dashboardIoUpdateCreateSession:
		c.applyCreateSessionUpdate(update.update)
	case dashboardIoUpdateRemotePreflight:
		if !c.dashboard.LaunchCheckCurrent(update.generation) {
			return
		}
		if update.err != nil {
			failure := tui.PrerequisiteFailure(update.err)
			c.dashboard.ApplyRemoteSessionPreflight(update.generation, nil, nil, &failure)
			return
		}
		switch outcome := update.outcome.(type) {
		case remotePreflightOutcomeRepair:
			failure := tui.PrerequisiteFailure(l10n.Errorf("Git tracking needs repair"))
			c.dashboard.ApplyRemoteSessionPreflight(update.generation, nil, nil, &failure)
			if create, ok := update.launch.(tui.DashboardActionCreateSession); ok {
				c.dashboard.ShowRemoteRepairConfirmation(
					create.BundleID,
					outcome.repairs,
					tui.DashboardActionPreflightCreateSession{Launch: update.launch},
				)
			}
		case remotePreflightOutcomeReady:
			c.dashboard.ApplyRemoteSessionPreflight(update.generation, outcome.repositories, outcome.bundleSize, nil)
		}
	case dashboardIoUpdateRepositoryRemotesRepaired:
		if update.generation != nil && !c.dashboard.LaunchCheckCurrent(*update.generation) {
			// The wizard is gone, but the repair the person asked for still ran.
			if update.err != nil {
				c.dashboard.SetFailureNotice(l10n.F("Could not repair Git tracking: %s", client.FailureText(update.err)))
			} else {
				c.dashboard.ReplaceNotice(update.notice, l10n.T("Git tracking repaired."))
			}
			return
		}
		c.dashboard.ClearNotice(update.notice)
		if update.err != nil {
			if update.generation != nil {
				failure := tui.PrerequisiteFailure(update.err)
				c.dashboard.ApplyRemoteSessionPreflight(*update.generation, nil, nil, &failure)
			}
			c.dashboard.ShowLaunchFailure(client.FailureText(update.err), update.retry)
			return
		}
		if preflight, ok := update.retry.(tui.DashboardActionPreflightCreateSession); ok {
			startCreateSessionPreflight(c, preflight.Launch)
		} else {
			startSessionLaunch(c, update.retry)
		}
	case dashboardIoUpdateMoveOriginPrepared:
		if current, ok := c.lifecycleOperations[update.sessionID]; ok && current.cancelled == update.operation {
			moveOperationID := update.moveOperationID
			c.startupPrompts.prepareMove(update.sessionID, &moveOperationID)
			var origin *chat.ComposerMoveOrigin
			if generation, id, ok := c.startupPrompts.moveOrigin(update.sessionID); ok {
				origin = &chat.ComposerMoveOrigin{Generation: generation, ID: id}
			}
			c.dashboard.SetStandbyMoveOrigin(update.sessionID, origin)
		}
	case dashboardIoUpdateStartupPromptOutcomes:
		c.startupPrompts.outcomes(update.sessionID, update.err)
		if update.err != nil {
			return
		}
		c.startupPrompts.applyOutcomes(update.sessionID, update.outcomes, c.dashboard, c.chats)
	case dashboardIoUpdateStartupPromptQueued:
		sessionID, commandID := update.sessionID, update.prompt.CommandID
		waiting := c.startupPrompts.undecided(sessionID, commandID)
		if waiting == nil || update.err == nil {
			return
		}
		failure := client.FailureText(update.err)
		if update.definitelyUnaccepted {
			// The daemon did not take the prompt, so it has no record of it.
			c.startupPrompts.refuse(sessionID, waiting, failure, c.dashboard, c.chats)
			if c.shutdownRequestedAt != nil {
				// The receipt saved for a waiting prompt would queue it again.
				c.startupPrompts.retainUnconfirmed(c.dashboard, c.chats)
			}
			return
		}
		// Admission is uncertain: never create a resendable duplicate.
		waiting.admissionError = &failure
		if c.dashboard.NotificationReplyUnconfirmed(sessionID, commandID, failure) {
			return
		}
		c.dashboard.SetFailureNotice(l10n.F("Could not confirm whether the prompt was queued: %s; checking its status.", failure))
	case dashboardIoUpdateStartupPromptWithdrawn:
		sessionID, prompt := update.sessionID, update.prompt
		if c.startupPrompts.withdrawalNeedsReceipt(sessionID, prompt.CommandID) {
			return
		}
		alreadySent := update.err == nil && !update.withdrawn
		var (
			dropped bool
			err     error
		)
		if conversation, ok := c.chats[sessionID]; ok && !c.dashboard.HasStandbyComposer(sessionID) {
			dropped, err = conversation.StartupPromptWithdrawn(prompt, update.withdrawn, update.err)
		} else {
			dropped, err = c.dashboard.StartupPromptWithdrawn(sessionID, prompt, update.withdrawn, update.err)
		}
		switch {
		case err != nil:
			c.dashboard.SetFailureNotice(l10n.F("Could not take the prompt back (%s); it is still queued.", client.FailureText(err)))
		case alreadySent && dropped:
			c.dashboard.SetNotice(l10n.T("That prompt had already been sent, so its unchanged copy was removed from the composer."))
		case alreadySent:
			c.dashboard.SetNotice(l10n.T("That prompt had already been sent; Enter sends your edited draft as a new prompt."))
		}
	case dashboardIoUpdateRenameSession:
		// The reply can beat the feed. Compare the new title with its
		// peers on a copy, preserving the session's lifecycle state.
		record, _ := c.controller.State.Sessions.Get(update.sessionID)
		record.ID = update.sessionID
		record.SessionTitleOverride = &update.title
		name := c.currentNoticeNames().NoticeLabelForRecord(&record)
		if update.err == nil {
			c.dashboard.SetNotice(l10n.F("Renamed session to %s", name), name)
		} else {
			c.dashboard.SetNotice(l10n.F("Rename failed for %s: %s", name, client.FailureText(update.err)), name)
		}
	case dashboardIoUpdateDecisionResponse:
		c.applyDecisionResponse(update)
	case dashboardIoUpdateNotificationsIgnored:
		if update.err != nil {
			if update.ignored {
				c.dashboard.SetNotice(l10n.F("Could not ignore notifications: %s", client.FailureText(update.err)))
			} else {
				c.dashboard.SetNotice(l10n.F("Could not unignore notifications: %s", client.FailureText(update.err)))
			}
		}
	case dashboardIoUpdateChangeWorkspace:
		workspaceName := tui.FitSessionName(update.workspaceName, chat.NoticeNameCells)
		name := c.sessionNoticeLabel(update.sessionID)
		if update.err == nil {
			c.dashboard.SetNotice(l10n.F("Moved %s to workspace \"%s\".", name, workspaceName), name)
		} else {
			c.dashboard.SetFailureNotice(l10n.F(
				"Could not move %s to workspace \"%s\": %s",
				name, workspaceName, client.FailureText(update.err),
			), name)
		}
	case dashboardIoUpdateContainerSettings:
		switch {
		case update.err != nil:
			if !c.dashboard.ContainerSettingsFailed(update.saveID, update.err) {
				name := c.sessionNoticeLabel(update.sessionID)
				c.dashboard.SetNotice(l10n.F(
					"Container settings failed for %s: %s",
					name, client.FailureText(update.err),
				), name)
			}
		case update.upgradePreview != nil:
			c.dashboard.ContainerSettingsNeedRecreation(update.saveID, *update.upgradePreview)
		default:
			// The editor waits for the read, so a wizard opened once it
			// closes copies the history the save left. The editor itself
			// reads its own when it opens (dashboardIoUpdateContainerHistory).
			saveID, sessionID, notice, noticeName := update.saveID, update.sessionID, update.resizeNotice, update.resizeName
			c.spawnStoredMetadataRead("reload stored metadata after saving container settings", func(read storedMetadataRead) dashboardIoUpdate {
				return dashboardIoUpdateContainerSettingsReloaded{read: read, saveID: saveID, sessionID: sessionID, resizeNotice: notice, resizeName: noticeName}
			})
		}
	case dashboardIoUpdateProjectCatalog:
		if update.err != nil {
			c.dashboard.ApplyProjectCatalogStatus(core.ProjectCatalogStatus{
				State:  core.ProjectCatalogStateFailed,
				Errors: []string{client.FailureText(update.err)},
			})
			c.dashboard.SetNotice(l10n.F("Project discovery failed: %s", client.FailureText(update.err)))
			return
		}
		history := c.controller.State.MountHistory
		for _, location := range update.catalog.Locations {
			key := fmt.Sprintf("project:%s", location.Host)
			paths, _ := history.Get(key)
			if !slices.ContainsFunc(paths, func(path string) bool { return core.PathEqual(path, location.CheckoutRoot) }) {
				history.Insert(key, append(slices.Clone(paths), location.CheckoutRoot))
			}
		}
		c.controller.State.MountHistory = history
		c.dashboard.ApplyMountHistory(mountHistoryMap(history))
		c.dashboard.ApplyProjectCatalogStatus(update.catalog.Status)
		if summary := update.catalog.Status.FailureSummary(l10n.Current()); summary != nil {
			c.dashboard.SetNotice(*summary)
		} else {
			c.dashboard.SetNotice(l10n.T("Recent projects refreshed."))
		}
	case dashboardIoUpdateMountHistory:
		c.applyStoredMetadataRead(storedMetadataRead{metadata: update.metadata})
	case dashboardIoUpdateProjectDirectory:
		c.dashboard.ApplyProjectDirectoryCheck(update.path, update.exists)
	case dashboardIoUpdateTargetTest:
		if handle := c.targetTestCancel; handle != nil && handle.run == update.run {
			c.targetTestCancel = nil
		}
		c.dashboard.ApplyTargetTest(update.run, update.warnings, update.err)
	case dashboardIoUpdateConfigRename:
		if update.err != nil {
			c.dashboard.SetNotice(l10n.F("Could not rename %s: %s", update.what, client.FailureText(update.err)))
			return
		}
		// Mount history and container sizes are filed by host, not by
		// profile or target, so a rename leaves the stored metadata as it was.
		c.dashboard.SetConfig(c.controller.Config)
		c.dashboard.SetState(c.controller.State)
		c.refreshChatContext()
		// The daemon renamed the profile, saw the profile set change and
		// probes the new id once; nothing to ask here.
		c.dashboard.SetNotice(l10n.F("Renamed %s.", update.what))
	case dashboardIoUpdateContainerSettingsReloaded:
		c.applyStoredMetadataRead(update.read)
		// The read does not decide the save's result: the daemon confirmed
		// it, whether the read succeeded or failed.
		c.dashboard.ContainerSettingsSaved(update.saveID)
		c.dashboard.SetConfig(c.controller.Config)
		c.refreshChatContext()
		notice, name := update.resizeNotice, update.resizeName
		if notice == "" {
			name = c.sessionNoticeLabel(update.sessionID)
			notice = l10n.F("Container settings saved for %s.", name)
		}
		c.dashboard.SetNotice(notice, name)
	case dashboardIoUpdateContainerHistory:
		// The editor owns this read. A newer successful snapshot may have
		// arrived while it waited, but a failed read must still report its error.
		history := update.read.metadata.MountHistory
		if revision := update.read.metadata.Revision; update.read.err == nil && revision != c.storeRevision && !c.acceptsMetadata(revision) {
			history = c.controller.State.MountHistory
		}
		c.dashboard.ContainerHistoryLoaded(update.loadID, history, update.read.err)
	case dashboardIoUpdateGitIdentityChecked:
		c.dashboard.ApplyGitIdentityCheck(update.identity, update.err)
	case dashboardIoUpdateGitIdentitySaved:
		c.dashboard.ApplyGitIdentitySave(update.identity, update.err)
	case dashboardIoUpdateCapacityRefreshRequested:
		if update.err != nil {
			logRefreshFailure(update.err)
			c.dashboard.SetNotice(l10n.F("Could not refresh target capacity: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateQuotaRefreshRequested:
		switch {
		case update.request != c.manualQuotaRefresh:
			// A request ends only after its own answer, so a later request
			// replaced this one. The answer to that one decides.
			slog.Debug("ignored the answer to a replaced quota refresh request", "request_id", update.requestID, "error", update.err)
		case update.err != nil:
			logRefreshFailure(update.err)
			c.dashboard.SetNotice(l10n.F("Could not refresh quota: %s", client.FailureText(update.err)))
			if daemonAnswered(update.err) {
				c.manualQuotaRefresh = nil
				break
			}
			// The daemon that was asked is gone or going. The failure takes
			// the progress notice down, but the request stays: the daemon
			// that takes over is asked again, also when it has already
			// published.
			c.manualQuotaRefresh.answered = true
			c.advanceQuotaRefresh()
		default:
			c.manualQuotaRefresh.accept(update.receipt)
			c.advanceQuotaRefresh()
		}
	case dashboardIoUpdateQuotaProbeRequested:
		switch {
		case update.request != c.quotaProbes[update.profileID]:
			// A later request for the profile replaced this one. The answer
			// to that one decides.
			slog.Debug("ignored the answer to a replaced quota probe request", "profile_id", update.profileID, "error", update.err)
		case update.err == nil:
			delete(c.quotaProbes, update.profileID)
		default:
			logRefreshFailure(update.err)
			c.dashboard.SetNotice(l10n.F("Could not refresh %s's quota: %s", update.profileID, client.FailureText(update.err)))
			if daemonAnswered(update.err) {
				delete(c.quotaProbes, update.profileID)
				break
			}
			// The daemon that was asked is gone or going. The request stays
			// for the daemon that takes over, also when it has already
			// published.
			update.request.unanswered = true
			c.advanceQuotaProbes()
		}
	case dashboardIoUpdateImage:
		c.dashboard.ApplyDecisionImage(update.req, update.pixels, update.err)
	case dashboardIoUpdateWebAccess:
		if update.generation == c.webRequestGeneration {
			if link := c.dashboard.ApplyWebAccess(update.access); link != "" {
				c.openOrCopy(link, "open the image in the web viewer", l10n.T("Copied image link"), l10n.T("Opening image in browser…"))
			}
		}
	case dashboardIoUpdateResumeCandidates:
		if c.dashboard.ApplyResumeCandidates(update.discoveryID, update.candidates, update.err) {
			// Checkpoint sizes follow the stopped records.
			c.controllerChanged = true
		}
	case dashboardIoUpdateResumeRecord:
		action := c.dashboard.ApplyResumeRecord(update.sessionID, update.record, update.err)
		c.uiRequestActions = append(c.uiRequestActions, action)
	case dashboardIoUpdateWikiSync:
		if c.shutdownRequestedAt != nil || !c.dashboard.ApplyWikiSync(update.dialog, update.episode, update.status, update.err) {
			return
		}
		if update.dialog {
			if requestID, query, userOnly, mostRecent, ok := c.dashboard.RefreshWikiSearch(); ok {
				previous := c.wikiSearchTask
				c.wikiSearchTask = &generationTask{
					generation: requestID,
					cancel:     spawnWikiSearch(requestID, query, userOnly, mostRecent, c.dashboard.ResumeWikiSearchTab(), c.dashboard.ResumeImportable(), 0, c.dashboardIoTx),
				}
				// Rust drops the replaced guard, which cancels its task.
				if previous != nil {
					previous.cancel()
				}
			}
		} else if requestID, query, ok := c.dashboard.RefreshSessionsTextSearch(); ok {
			previous := c.sessionsTextTask
			c.sessionsTextTask = spawnSessionsTextSearch(requestID, query, c.dashboardIoTx)
			if previous != nil {
				previous()
			}
		}
	case dashboardIoUpdateWikiRows:
		c.dashboard.ApplyWikiSearchResult(update.requestID, update.page, update.err)
	case dashboardIoUpdateResumeTextMatches:
		var matches []client.SessionTextMatch
		if update.err == nil {
			matches = update.page.Matches
		}
		c.dashboard.ApplyResumeTextSearchResult(update.requestID, matches, update.err)
	case dashboardIoUpdateSessionTextMatches:
		var matches []client.SessionTextMatch
		if update.err == nil {
			matches = update.page.Matches
		}
		c.dashboard.ApplySessionsText(update.requestID, matches, update.err)
	case dashboardIoUpdateWikiBrief:
		if update.err == nil {
			c.dashboard.ApplyWikiBrief(update.wikiID, update.brief)
		} else {
			c.dashboard.ApplyWikiBrief(update.wikiID, l10n.F("Could not load the transcript: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateWikiHits:
		if update.err == nil {
			c.dashboard.ApplyWikiHits(update.wikiID, update.query, update.userOnly, update.hits)
		} else {
			// Shown in the pane the same way a failed briefing is, so the
			// reason sits where the passages were promised.
			c.dashboard.ApplyWikiHits(update.wikiID, update.query, update.userOnly, &client.WikiHitTranscript{
				Blocks: []client.WikiHitBlock{{
					Text: l10n.F("Could not load the matching passages: %s", client.FailureText(update.err)),
				}},
				OmittedAfter: 0,
			})
		}
	case dashboardIoUpdateWebListeners:
		if update.generation == c.webRequestGeneration {
			c.dashboard.ApplyWebListeners(update.processes, update.err)
		}
	case dashboardIoUpdateWebAccessError:
		if update.generation == c.webRequestGeneration {
			c.dashboard.ApplyWebError(update.message)
		}
	case dashboardIoUpdateBuildCachePreviewed:
		c.dashboard.BuildCachePreviewed(update.generation, update.key, update.preview, update.err, update.installMbxAvailable)
	case dashboardIoUpdateMbxInstalled:
		c.dashboard.MbxInstallFinished(
			update.generation,
			update.key,
			update.machineID,
			update.installed,
			update.err,
			update.preview,
			update.previewErr,
			update.installMbxAvailable,
		)
	case dashboardIoUpdateArchiveSpacePreviewed:
		c.dashboard.ArchiveSpacePreviewed(update.generation, update.olderThanDays, update.preview, update.err)
	case dashboardIoUpdateSetupDiscovered:
		c.dashboard.SetupDiscovered(update.generation, update.detection, update.err)
	case dashboardIoUpdateProfileLoginStatuses:
		if update.err != nil {
			return
		}
		c.dashboard.SetProfileLoginStatuses(update.generation, update.statuses)
	case dashboardIoUpdateAvailabilityCheckRequested:
		if update.err != nil {
			c.dashboard.SetFailureNotice(l10n.F("Could not request an availability check: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateFirstRunStarted:
		c.dashboard.BeginWelcome()
	case dashboardIoUpdateFirstRunConfigured:
		c.dashboard.WelcomeConfigured(update.report.Summary(), len(update.report.Agents) != 0)
	case dashboardIoUpdateFirstRunChecked:
		c.dashboard.ReleaseAvailabilityCheck()
		switch {
		case update.err != nil:
			c.dashboard.WelcomeChecked([]string{l10n.F(
				"Setup could not finish: %s. Run `%s` to check the installation, and restart `%s` to retry.",
				client.FailureText(update.err), core.MjCommand("doctor"), core.MjCommand(""),
			)})
		case update.checked:
			c.dashboard.WelcomeChecked(update.problems)
		default:
			c.dashboard.WelcomeNotNeeded()
		}
	case dashboardIoUpdateSetupSaved:
		saved := update.err == nil
		unconfirmed := c.savingWizard(update) && !c.resolveWizardSave(update)
		if unconfirmed {
			c.dashboard.RetireWizardLaunchChecks()
			c.heldLaunchChecks = nil
		}
		c.dashboard.SetupSaved(update.generation, c.controller.Config, saved && update.config.ReviewWithoutOracle(), update.err)
		if saved && unconfirmed {
			c.dashboard.SetNotice(l10n.T(runtimeConfirmationMissing))
		}
		if saved && update.loginProfile != nil {
			c.dashboard.QueueSetupLogin(update.generation, *update.loginProfile)
		}
		held := c.heldLaunchChecks
		c.heldLaunchChecks = nil
		for _, check := range held {
			c.applyDashboardIoUpdate(check)
		}
	case dashboardIoUpdateQuotaPreferredSaved:
		if update.err != nil {
			c.dashboard.SetNotice(l10n.F("Could not update load-balancing preference: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateSpinnerStyleSaved:
		c.dashboard.FinishSpinnerStyleSave()
		if update.err != nil {
			c.dashboard.SetFailureNotice(l10n.F("Could not save spinner style: %s", client.FailureText(update.err)))
			return
		}
		if key, ok := c.dashboard.FirstKeyLabel(tui.CommandIdPalette); ok {
			c.dashboard.SetNotice(l10n.F("Spinner: %s. %s → Next spinner style to change it.", update.style, key))
		} else {
			c.dashboard.SetNotice(l10n.F("Spinner: %s. Next spinner style to change it.", update.style))
		}
	case dashboardIoUpdateClipboardWritten:
		if update.err != nil {
			c.dashboard.SetFailureNotice(l10n.F("Copy to the system clipboard failed: %s", update.err.Error()))
		}
	case dashboardIoUpdateBrowserOpened:
		if update.err == nil {
			return
		}
		if err := c.copyText(update.url, update.copied); err != nil {
			slog.Warn("copying the browser link failed", "error", err.Error())
		}
	case dashboardIoUpdateClipboardText:
		c.clipboardReadInFlight = false
		if update.err != nil {
			c.dashboard.SetNotice(l10n.F("Paste failed: %s", update.err.Error()))
			return
		}
		target := update.target
		c.dashboard.ApplyClipboardText(&target, update.text)
	case dashboardIoUpdateTerminalDraft:
		c.composerDrafts.complete(update.sessionID, update.revision, update.err == nil)
		if update.err == nil {
			delete(c.draftSaveFailures, update.sessionID)
		} else {
			name := c.sessionNoticeLabel(update.sessionID)
			message := l10n.F("Could not confirm saved draft for %s: %s", name, client.FailureText(update.err))
			c.draftSaveFailures[update.sessionID] = message
			c.dashboard.SetNotice(message, name)
		}
		c.finishWorkspaceDraftSaves(update.sessionID, update.revision, update.err)
		c.flushComposerDraft(update.sessionID, false)
	case dashboardIoUpdateActivityRead:
		c.finishActivityRead(update)
	case dashboardIoUpdateReadReceipt:
		c.finishReadReceipt(update.sessionID, update.through, update.err)
	case dashboardIoUpdateCreatedBundle:
		if update.err != nil {
			c.dashboard.FailBundleCreation(update.requestID, client.FailureText(update.err))
			return
		}
		c.dashboard.ApplyCreatedBundle(update.requestID, c.controller.Config, update.created.bundleID, update.created.notice)
	case dashboardIoUpdateCreatedProject:
		if update.err != nil {
			reason, exists := update.err.Error(), false
			var failure *client.HttpApiError
			if errors.As(update.err, &failure) {
				reason = failure.Message
				exists = failure.Code != nil && *failure.Code == core.GithubRepositoryExistsCode
			}
			c.dashboard.FailProjectCreation(update.requestID, reason, exists)
			return
		}
		c.dashboard.ApplyCreatedProjectDirectory(update.requestID, update.repository, update.directory)
	case dashboardIoUpdateRemovedBundle:
		if update.err != nil {
			c.dashboard.FailBundleRemoval(update.requestID, client.FailureText(update.err))
			return
		}
		c.dashboard.ApplyRemovedBundle(update.requestID, c.controller.Config, update.bundleID)
	case dashboardIoUpdateImportedSessionApplied:
		applied := update.applied
		if update.err != nil {
			// The session is imported; only opening it failed, and
			// Sessions lists it (#3255). A failed read was logged where
			// it ended.
			c.dashboard.SetFailureNotice(importedUnopenedNotice(applied.harness, applied.nativeSessionID, applied.unverifiedSources, update.err))
			return
		}
		sessionID := applied.session.ID
		// The import's own answer carries the stopped record the resume
		// wizard opens on.
		c.dashboard.RememberStoppedRecord(client.SessionRecordWithVerdict{Record: applied.session, Verdict: applied.verdict})
		c.resolveProjectSources()
		c.dashboard.SetNotice(importedNotice(applied.harness, applied.nativeSessionID, applied.unverifiedSources))
		// Import completion can arrive after a tab switch. Keep the imported
		// record globally visible, but only open the resume modal in the
		// workspace that owns it.
		if c.sessionInActiveWorkspace(sessionID) {
			c.uiRequestActions = append(c.uiRequestActions, c.dashboard.BeginResumeImported(sessionID))
		}
	case dashboardIoUpdateLifecycleReloaded:
		c.applyLifecycleReloaded(update.reloaded)
		// The operation is over: a session that still runs has an actor again.
		c.syncChatRetirement()
	case dashboardIoUpdateLifecycleCancellation:
		if update.err != nil {
			name := c.sessionNoticeLabel(update.sessionID)
			c.dashboard.SetFailureNotice(l10n.F(
				"Could not cancel operation for %s: %s",
				name, client.FailureText(update.err),
			), name)
		}
	case dashboardIoUpdateContainerUpgradePreview:
		switch {
		case update.err == nil:
			c.dashboard.ShowContainerUpgradePreview(update.preview, update.upgradeOnly)
		case update.upgradeOnly:
			c.dashboard.SetFailureNotice(l10n.F("Container upgrade unavailable: %s", client.FailureText(update.err)))
		default:
			c.dashboard.ShowNormalRestart(update.sessionID)
		}
	case dashboardIoUpdateBlockerPromptSent:
		if update.err == nil {
			name := c.sessionNoticeLabel(update.sessionID)
			c.dashboard.SetNotice(l10n.F("Sent suspend-blocker cleanup request to %s.", name), name)
		} else {
			c.dashboard.SetFailureNotice(l10n.F("Could not send cleanup request: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateKeepListing:
		c.dashboard.ApplyKeepListing(update.request, update.page, update.err)
	case dashboardIoUpdateSuspendBlockersResolved:
		if update.err == nil {
			c.dashboard.SetNotice(update.result.Summary())
			c.applySuspendPreflight(update.requestID, update.result.Preflight)
		} else {
			c.dashboard.DismissSuspendPreflight(update.sessionID, update.requestID)
			c.dashboard.SetFailureNotice(l10n.F("Could not fix safe blockers: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateSuspendPreflight:
		if update.err != nil {
			if c.dashboard.DismissSuspendPreflight(update.sessionID, update.requestID) {
				if refusal, refused := client.RefusalText(update.err); refused {
					c.dashboard.SetFailureNotice(refusal)
				} else {
					name := c.sessionNoticeLabel(update.sessionID)
					c.dashboard.SetFailureNotice(l10n.F(
						"Could not check workspace for %s: %s",
						name, update.err.Error(),
					), name)
				}
			}
			return
		}
		c.applySuspendPreflight(update.requestID, update.preflight)
	case dashboardIoUpdateContainerUpgradeQueued:
		if update.err == nil {
			c.dashboard.SetNotice(l10n.T("Container upgrade pending; waiting for accepted work. Cancel through the session operation."))
		} else {
			c.dashboard.SetFailureNotice(l10n.F("Container upgrade was not accepted: %s", client.FailureText(update.err)))
		}
	case dashboardIoUpdateMovePrepared:
		if update.err == nil {
			c.dashboard.ApplyMovePreparation(update.requestID, update.preparation)
		} else {
			c.dashboard.SetMovePreparationFailed(update.sessionID, update.requestID, update.err)
		}
	case dashboardIoUpdateCheckpointArchiveSizes:
		answered := map[string]*uint64{}
		var failures []string
		for _, id := range slices.Sorted(maps.Keys(update.sizes)) {
			result := update.sizes[id]
			pending, isPending := c.checkpointArchivePending[id]
			target, hasTarget := update.targets[id]
			record, hasRecord := c.checkpointArchiveRecords.Get(id)
			if !isPending || pending != update.generation || hasTarget != hasRecord ||
				(hasTarget && !core.PathEqual(target, record)) {
				continue
			}
			delete(c.checkpointArchivePending, id)
			if result.Err != nil {
				failures = append(failures, fmt.Sprintf("%s: %s", id, *result.Err))
				continue
			}
			if hasTarget {
				c.checkpointArchiveTargetsSeen[id] = target
			}
			answered[id] = result.Ok
		}
		c.dashboard.PatchCheckpointArchiveSizes(answered)
		if len(failures) != 0 {
			c.dashboard.SetNotice(l10n.F(
				"Could not read checkpoint archive sizes: %s. Use Refresh to retry.",
				strings.Join(failures, "; "),
			))
		}
	case dashboardIoUpdateWorkerDiagnosis:
		c.applyWorkerDiagnosis(update.sessionID, update.episodeID, update.diagnosis, update.err)
	case dashboardIoUpdateProfileHydration:
		c.dashboard.ApplyProfileHydration(update.generation, update.keys, update.err)
	case dashboardIoUpdateProjectDiscovery:
		if update.job == nil || update.job != c.discoveryJob {
			// A newer discovery, a picker that moved on, or the quit
			// cancelled this one, perhaps after its answer was queued.
			slog.Debug("ignored the answer to a cancelled project discovery", "error", update.err)
			return
		}
		c.discoveryJob = nil
		c.dashboard.ApplyProjectDiscovery(update.job.draft, update.discovery, update.err)
	case dashboardIoUpdatePathCompletions:
		if !c.completions.finish(update.job) {
			// A newer request or a changed draft cancelled this one, perhaps
			// after its answer was queued.
			slog.Debug("ignored the answer to a cancelled path completion", "error", update.err)
			return
		}
		c.dashboard.ApplyPathCompletions(update.job.draft, update.prefix, update.completion, update.err)
	case dashboardIoUpdateMountValidation:
		action := c.dashboard.ApplyResolvedMountSource(update.context, update.source, update.resolved, update.forced, update.err)
		startMovePreparation(c, action)
	case dashboardIoUpdateSessionMountValidation:
		if !c.dashboard.LaunchCheckCurrent(update.generation) {
			// The check was replaced or abandoned. The job that ran it has
			// logged any failure.
			return
		}
		switch {
		case update.err != nil:
			failure, refused := client.RefusalText(update.err)
			if !refused {
				failure = l10n.F("Could not check attached directories: %s", update.err.Error())
			}
			c.dashboard.ApplyRemoteSessionPreflight(update.generation, nil, nil, &failure)
			c.dashboard.FailResumePreflight(failure)
		case update.failure != nil:
			c.dashboard.ApplySessionMountPreflightFailure(update.failure.First, update.failure.Second)
		default:
			if resume, ok := update.launch.(tui.DashboardActionPreflightResumeRepositories); ok {
				if err := startResumeRepositoryPreflight(c, resume.Launch); err != nil {
					failResumeRepositoryPreflight(c, err)
				}
				return
			}
			if restore, ok := update.launch.(tui.DashboardActionRestoreArchivedSession); ok {
				if c.dashboard.StartArchiveRestore(restore) {
					startArchiveRestore(c, restore)
				}
				return
			}
			if _, ok := update.launch.(tui.DashboardActionCreateSession); ok {
				startCreateSessionPreflight(c, update.launch)
			} else {
				c.dashboard.FinishLaunchCheck()
				startSessionLaunch(c, update.launch)
			}
		}
	case dashboardIoUpdateResumeRepositoryPreflight:
		if !c.dashboard.LaunchCheckCurrent(update.generation) {
			// The check was replaced or abandoned. The job that ran it has
			// logged any failure.
			return
		}
		if update.err != nil {
			if update.submittedRepositoryID != nil {
				failure, refused := client.RefusalText(update.err)
				if !refused {
					failure = update.err.Error()
				}
				c.dashboard.ApplyRepositoryOriginFailure(*update.submittedRepositoryID, failure)
			} else {
				failResumeRepositoryPreflight(c, update.err)
			}
			return
		}
		switch preflight := update.apply.preflight.(type) {
		case core.ResumeRepositorySourcePreflightReady:
			c.dashboard.FinishLaunchCheck()
			startPreflightedSessionLaunch(c, update.launch, preflight.Value)
		case core.ResumeRepositorySourcePreflightConvertingRawCheckout:
			c.dashboard.ShowRawConversionConfirmation(update.launch, preflight.Receipt, *preflight.Preview)
		case core.ResumeRepositorySourcePreflightMissingDirectory:
			resume, ok := update.launch.(tui.DashboardActionResumeSession)
			if !ok {
				failResumeRepositoryPreflight(c, errors.New("missing-directory preflight did not receive a resume launch")) //l10n:ignore internal invariant that never reaches a person
				return
			}
			c.dashboard.ShowMissingDirectoryDialog(resume, preflight)
		case core.ResumeRepositorySourcePreflightRepositoryMoved:
			mismatch := preflight.Value
			if update.submittedRepositoryID != nil && *update.submittedRepositoryID == mismatch.RepositoryID {
				c.dashboard.ApplyRepositoryOriginFailure(
					mismatch.RepositoryID,
					l10n.F("That origin does not contain checkpoint base %s.", mismatch.MissingCommit),
				)
			} else {
				c.dashboard.ShowRepositoryOriginDialog(
					mismatch.SessionID,
					mismatch.RepositoryID,
					mismatch.MissingCommit,
					mismatch.ArchivedOrigin,
					mismatch.ConfiguredOrigin,
					update.launch,
				)
			}
		}
	case dashboardIoUpdateContainerPathResolved:
		c.dashboard.ContainerPathResolved(update.context, update.path, update.err)
	case dashboardIoUpdateSetupPathResolved:
		c.dashboard.SetupPathResolved(update.generation, update.draft, update.path, update.value, update.resolved, update.err)
	case dashboardIoUpdateProjectValidation:
		c.dashboard.ApplyResolvedProjectDirectory(update.context, update.directory, update.resolved, update.options, update.reviewNotice, update.err)
	case dashboardIoUpdateReplacementDirectoryValidation:
		c.dashboard.ApplyReplacementDirectoryValidation(update.context, update.resolved, update.plain, update.err)
	}
}

// mountHistoryMap is a mount history as the dashboard takes it (Rust's
// `BTreeMap<String, Vec<PathBuf>>` made from the persistent map).
func mountHistoryMap(history core.SnapshotMap[string, []string]) map[string][]string {
	result := make(map[string][]string, history.Len())
	for key, paths := range history.All() {
		result[key] = slices.Clone(*paths)
	}
	return result
}

// applyChatOpened is the ChatOpened arm of applyDashboardIoUpdate, kept
// apart because it is long.
func (c *dashboardContext) applyChatOpened(update dashboardIoUpdateChatOpened) {
	sessionID := update.sessionID
	// Ignore a late result after the pane that asked for it moved on (or the
	// dashboard has shut down).
	attachment, ok := c.attachments[sessionID]
	if !ok || !attachment.acceptsSurfaceResult(update.generation, c.dashboard, sessionID) {
		if ok && attachment.accepts(update.generation, &sessionID) {
			attachment.deferAttach()
			c.forgetOpening(sessionID)
			c.syncOpeningSession()
		}
		return
	}
	conversationOpening := attachment.hasConversationInterest(c.dashboard, sessionID)
	attachment.finish()
	c.forgetOpening(sessionID)
	if _, wanted := c.wantedChatSessions()[sessionID]; !wanted {
		return
	}
	c.syncOpeningSession()
	// The attach may have crossed a lifecycle boundary while it was
	// preparing. Keep the warm chat/draft untouched and drop the late result
	// instead of reviving a retiring conversation.
	if c.dashboard.TransitionKind(sessionID) != nil || c.dashboard.TransitionFailureKind(sessionID) != nil {
		attachment.deferAttach()
		return
	}
	if update.err != nil {
		slog.Warn("could not open session", "session_id", sessionID, "error", update.err.Error())
		message := client.FailureText(update.err)
		c.dashboard.ReportChatAttachmentResult(sessionID, &message, conversationOpening)
		return
	}
	prepared := *update.prepared
	// A chat already warm for this session continued receiving feed updates
	// while the attach was in flight. Capture and persist its latest local
	// composer just before replacing it.
	c.recordChatDetach(sessionID)
	c.saveQuestionDraft(sessionID)
	// Whatever the user typed into the standby composer while this attach ran
	// is the newest draft, so it wins over the copy captured when the open
	// started.
	composer := c.dashboard.TakeStandbyComposer(sessionID)
	if composer == nil {
		if warm, ok := c.chats[sessionID]; ok {
			composer = warm.TakeLiveComposer()
		}
	}
	if composer == nil {
		if draft, ok := c.composerDrafts.get(sessionID); ok {
			prepared = prepared.WithDraft(draft.Text)
		}
	}
	var opened *chat.ActiveChat
	if composer != nil {
		opened = prepared.OpenWithComposer(*composer)
	} else {
		opened = prepared.Open()
	}
	applyPolicyConfigKey(opened, c.runtimeSessions)
	// Only a newly opened chat may receive a locator jump. A warm chat
	// retains the reader's current position.
	var position *chat.TranscriptPosition
	if _, warm := c.chats[sessionID]; !warm {
		if target, ok := c.dashboard.QuestionMessage(sessionID); ok {
			seen, ok := c.questionTargetsSeen[sessionID]
			if !ok {
				seen = map[string]struct{}{}
				c.questionTargetsSeen[sessionID] = seen
			}
			if _, already := seen[target]; !already {
				seen[target] = struct{}{}
				jump := chat.TranscriptPositionAtStableID(target)
				position = &jump
			}
		}
	}
	if position == nil {
		if stored, ok := c.transcriptPositions[sessionID]; ok {
			position = &stored
		}
	}
	if position != nil {
		opened.RestoreTranscriptPosition(*position)
	}
	c.restoreQuestionDraft(sessionID, opened)
	for _, retry := range opened.StartupRetryPrompts() {
		c.startupPrompts.resume(
			namedSession{name: c.sessionNoticeLabel(sessionID), id: sessionID},
			retry.Prompt,
			retry.InheritedDraft,
			c.dashboardIoTx,
			c.criticalOperations,
		)
	}
	opened.ShareElicitationSubmissions(c.dashboard.ElicitationSubmissions())
	c.dropChat(sessionID)
	c.chats[sessionID] = opened
	// The context travelled with the attach, which is asynchronous; anything
	// the surface learned while it was in flight is handed over now.
	c.refreshChatContext()
	c.syncChatRetirement()
	c.applyRuntimeReviewToChat(sessionID)
	c.dashboard.ReportChatAttachmentResult(sessionID, nil, conversationOpening)
	c.acknowledgeVisibleChats()
}

// forgetOpening is Rust's `opening_chat_sessions.retain(|_, session| session
// != &session_id)`.
func (c *dashboardContext) forgetOpening(sessionID string) {
	for pane, opening := range c.openingChatSessions {
		if opening == sessionID {
			delete(c.openingChatSessions, pane)
		}
	}
}

func (c *dashboardContext) loadResumePreview() {
	switch action := c.dashboard.NextWikiPreview().(type) {
	case tui.DashboardActionLoadArchivedBrief:
		spawnWikiBrief(action.WikiID, c.dashboardIoTx)
	case tui.DashboardActionLoadArchivedHits:
		spawnWikiHits(action.WikiID, action.Query, action.UserOnly, c.dashboardIoTx)
	default:
	}
}

// reportedCreationNotice is the notice the daemon marked as what creation
// changed for sessionID (RuntimeMetadata.CreationNoticeIDs), once the
// dashboard has shown it, with the daemon incarnation that published it.
// Other notices about the session, such as "Waiting for …", never qualify.
func (c *dashboardContext) reportedCreationNotice(sessionID string) (string, wiretypes.RuntimeNotice, bool) {
	if c.runtimeNotices == nil {
		return "", wiretypes.RuntimeNotice{}, false
	}
	published := c.runtimeNotices.Latest()
	notices := published.Notices
	for index := len(notices) - 1; index >= 0; index-- {
		notice := notices[index]
		if notice.SessionID == sessionID && slices.Contains(published.CreationNoticeIDs, notice.ID) && c.reportedNotices.Reported(published.Incarnation, notice) {
			return published.Incarnation, notice, true
		}
	}
	return "", wiretypes.RuntimeNotice{}, false
}

// showRuntimeNotice shows a notice that incarnation published, under the
// key that keeps it one entry in Recent messages however often it is shown.
func (c *dashboardContext) showRuntimeNotice(incarnation string, notice wiretypes.RuntimeNotice) {
	c.dashboard.SetSessionNotice(notice.SessionID, notice.Text, chat.NoticeKey{Incarnation: incarnation, ID: notice.ID})
}

// showLaunchStatus is what the footer says as a launch registers or
// finishes: what the daemon reported creation changed for sessionID (a
// profile fallback, a folder edited directly), else status. The change
// replaces the status instead of leading it, because the one-row footer
// cuts an overflowing notice short to point to Recent messages, and that
// would cut the change. The session row still shows the launch's progress,
// and Recent messages names the session the change is about.
func (c *dashboardContext) showLaunchStatus(sessionID, status string, names ...chat.SessionName) {
	if incarnation, changed, ok := c.reportedCreationNotice(sessionID); ok {
		c.showRuntimeNotice(incarnation, changed)
		return
	}
	c.dashboard.SetNotice(status, names...)
}

func (c *dashboardContext) applyCreateSessionUpdate(update dashboardCreateSessionUpdate) {
	switch update := update.(type) {
	case dashboardCreateSessionUpdateRemoteRepair:
		c.dashboard.ClearNotice(update.notice)
		c.dashboard.ShowRemoteRepairConfirmation(update.bundleID, update.repairs, update.retry)
	case dashboardCreateSessionUpdateRegistered:
		registered := update.registered
		sessionID := registered.session.ID
		// A restore has its session now; the archive may be restored again
		// from here on.
		c.releaseLaunchArchiveRestore(registered)
		c.resolveProjectSources()
		// The create wait's answer was applied first and has shown how the
		// launch ended; "Launching …" would replace it.
		if registered.ended {
			return
		}
		// The daemon owns the launch from here: the feed's create lifecycle
		// draws its progress and offers its cancellation, as for a launch
		// another client started. The dashboard only waits for its answer.
		noticeName := c.sessionNoticeLabel(sessionID)
		action := registered.retryLaunch
		if create, ok := action.(tui.DashboardActionCreateSession); ok {
			// Placement already ran, so drop the pre-registration "Choosing a
			// profile..." annotation on this display copy (keeping retryLaunch intact).
			create.ProviderOfProfile = ""
			action = create
		}
		c.showLaunchStatus(sessionID,
			tui.DashboardActionAnnotateLaunchNotice(action, l10n.F("Launching %s…", noticeName)), noticeName)
	case dashboardCreateSessionUpdateFailed:
		c.dashboard.FinishArchiveRestore(update.retryLaunch)
		if update.final {
			c.dashboard.ShowFinalLaunchFailure(update.message)
		} else {
			c.dashboard.ShowLaunchFailure(update.message, update.retryLaunch)
		}
	}
}

func (c *dashboardContext) applyLifecycleReloaded(reloaded *lifecycleReloaded) {
	update, operation := reloaded.reload.update, reloaded.reload.operation
	sessionID := update.sessionID
	if operation != nil {
		c.dashboard.ClearNotice(operation.notice)
	}
	if current, ok := c.lifecycleOperations[sessionID]; ok && current.cancelled != update.operation {
		if update.failure != nil {
			slog.Warn("superseded lifecycle reload failed", "session_id", sessionID, "error", update.failure.Error())
		}
		return
	}
	// Taken before the reload: a destroy removes the record, and the runtime
	// snapshot may already have dropped it.
	name := reloaded.reload.noticeName(c)
	// A replaced operation returned above without applying its read, which
	// may predate metadata the dashboard took since.
	c.applyStoredMetadataRead(reloaded.read)
	if failure := update.failure; failure != nil &&
		(failure.kind == dashboardLifecycleObservationUnavailable || failure.kind == dashboardLifecycleAdmissionUnconfirmed) {
		c.resolveProjectSources()
		switch {
		case failure.kind == dashboardLifecycleAdmissionUnconfirmed:
			c.dashboard.SetNotice(l10n.F("Could not confirm daemon acceptance for %s; check session status before retrying", name), name)
		case update.launch != nil:
			// The cause says what is known: the session is gone, or the
			// daemon could not be reached or read.
			c.dashboard.SetFailureNotice(l10n.F("Could not confirm how the launch of %s ended: %s", name, failure.message), name)
		default:
			c.dashboard.SetNotice(l10n.F("The daemon accepted the operation for %s; check session status for its result", name), name)
		}
		return
	}
	if operation != nil && operation.kind == tui.SessionOperationKindMoving {
		var completed *string
		if moved, ok := update.success.(daemonfeed.LifecycleSuccessMoved); ok && update.failure == nil &&
			moved.Outcome.Outcome != "failed" && moved.Outcome.Outcome != "cancelled" {
			operationID := moved.Outcome.OperationID
			completed = &operationID
		}
		c.startupPrompts.finishMove(sessionID, completed)
		if update.failure != nil {
			c.dashboard.KeepStandbySubmissionAsDraft(sessionID)
		}
	}
	c.resolveProjectSources()
	// Navigation owns pane assignments. Completion retires the old
	// attachment; reconciliation reconnects only panes still showing it.
	if update.failure == nil && operation != nil && operation.retirement != nil {
		c.dropWarmChatFor(operation.retirement)
	}
	if failure := update.failure; failure != nil {
		message := failure.Error()
		if failure.code == core.MoveProviderChangedCode && operation != nil && operation.moveSource != nil && operation.moveChoice != nil && c.dashboard.ReopenMoveAfterProviderChange(*operation.moveSource, *operation.moveChoice) {
			return
		}
		switch {
		case operation != nil && operation.kind == tui.SessionOperationKindSuspending:
			showSuspensionFailure(c.dashboard, sessionID, message, failure.code, operation)
		case update.launch != nil:
			// launchEnded admits as a failure only the daemon's answer that
			// the failed session is kept, to retry or remove; the feed may
			// not show that session yet.
			if failure.final {
				c.dashboard.ShowFinalSessionLaunchFailure(message)
			} else {
				c.dashboard.ShowLaunchFailure(message, nil)
			}
		default:
			label := l10n.T("Operation")
			if operation != nil {
				label = operation.kind.Label()
			}
			c.dashboard.SetFailureNotice(l10n.F("%s failed: %s", label, message))
		}
		return
	}
	switch success := update.success.(type) {
	case daemonfeed.LifecycleSuccessCreated:
		c.showLaunchStatus(sessionID, l10n.F("Session %s is ready", name), name)
		// No quota probe here. Creating, resuming or moving a session reads
		// the quota already held; only the explicit Refresh and the
		// scheduled poll ask the usage endpoint.
	case daemonfeed.LifecycleSuccessResumed:
		// Seed the conversation from the tail rather than from a transcript
		// shipped back through the daemon reply.
		if _, shown := c.dashboard.PaneForSession(sessionID); shown {
			c.requestTranscriptTailSeed(sessionID)
		}
		c.dashboard.SetNotice(l10n.F("Resumed %s with %s on %s", name, success.ProfileID, success.TargetID), name)
	case daemonfeed.LifecycleSuccessMoved:
		if _, shown := c.dashboard.PaneForSession(sessionID); shown {
			c.requestTranscriptTailSeed(sessionID)
		}
		outcome := success.Outcome
		destination := fmt.Sprintf("%s/%s", outcome.ProfileID, outcome.TargetTemplateID)
		if outcome.Outcome == "unchanged" {
			c.dashboard.SetNotice(l10n.F("Move of %s unchanged on %s (operation %s)", name, destination, outcome.OperationID), name)
		} else {
			c.dashboard.SetNotice(l10n.F("Moved %s to %s (operation %s)", name, destination, outcome.OperationID), name)
		}
	case daemonfeed.LifecycleSuccessClosed:
		c.dashboard.SetNotice(l10n.F("Suspended %s", name), name)
	case daemonfeed.LifecycleSuccessDestroyedStopped:
		c.dashboard.SetNotice(l10n.F("Permanently destroyed suspended session %s", name), name)
	case daemonfeed.LifecycleSuccessForceDestroyed:
		c.dashboard.SetNotice(l10n.F("Permanently destroyed session %s", name), name)
	}
}

func (c *dashboardContext) applyWorkerDiagnosis(sessionID string, episodeID uint64, diagnosis *string, err error) {
	record := c.controller.State.Sessions.GetShared(sessionID)
	if record == nil || !sessionruntime.SessionTargetIsPollable(record) {
		c.workerDiagnoses.Observe(sessionID, true, nil)
		c.workerDiagnoses.Finish(sessionID, episodeID)
		c.dashboard.ClearSessionUnreachable(sessionID)
		if err != nil {
			slog.Warn("retired worker diagnosis task failed", "error", err, "session_id", sessionID)
		}
		return
	}
	completion := c.workerDiagnoses.Finish(sessionID, episodeID)
	if completion.DisplayError != nil {
		message := fmt.Sprintf("relay unreachable: %s", *completion.DisplayError)
		switch {
		case err != nil:
			message += "; worker diagnostics failed: " + err.Error()
		case diagnosis != nil:
			message += "; " + *diagnosis
		}
		slog.Warn("relay unreachable", "detail", message, "session_id", sessionID)
	} else if err != nil {
		slog.Warn("stale worker diagnosis task failed", "error", err, "session_id", sessionID)
	}
	if restart := completion.RestartEpisode; restart != nil {
		spawnWorkerDiagnosis(&c.controller, sessionID, *restart, c.dashboardIoTx, c.criticalOperations)
	}
}

// spawnWorkerDiagnosis is Rust's `pollers::spawn_worker_diagnosis`: it
// probes an unreachable session's worker off the loop and reports what it
// found for episodeID. The probe holds quit, which cancels it. (mj-cli's
// pollers.rs has no other Go port of this function; it is declared here
// because apply_worker_diagnosis is its only caller.)
func spawnWorkerDiagnosis(
	ctrl *controller.Controller,
	sessionID string,
	episodeID uint64,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	cancelled := new(atomic.Bool)
	guard := tracker.BeginCancellable(l10n.F("diagnosing session %s", core.ShortID(sessionID)), cancelled)
	// Rust clones the controller's config and state for the probe.
	diagnostic := controller.Controller{Config: ctrl.Config, State: ctrl.State}
	core.Spawn(func() struct{} {
		defer guard.Release()
		joined := core.SpawnBlocking(func() *string {
			executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(workerDiagnosisTimeout)
			if diagnosis, ok := diagnostic.DiagnoseWorkerControlled(sessionID, executor); ok {
				return &diagnosis
			}
			return nil
		})
		diagnosis, err := joined.Join(context.Background())
		if err != nil {
			err = fmt.Errorf("worker diagnosis task failed: %w", err) //l10n:ignore only logged
		}
		report[dashboardIoUpdate](updates, dashboardIoUpdateWorkerDiagnosis{
			sessionID: sessionID,
			episodeID: episodeID,
			diagnosis: diagnosis,
			err:       err,
		})
		return struct{}{}
	})
}

func (c *dashboardContext) applyWorkspaceManagementSnapshot(generation uint64, entries []tui.WorkspaceManagementEntry, detailsPending bool) tui.WorkspaceManagementOutcome {
	outcome := c.dashboard.FinishWorkspaceManagement(generation, entries, nil, detailsPending)
	if closing, ok := outcome.Action.(tui.DashboardActionCloseWorkspace); ok {
		spawnWorkspaceClose(closing.Generation, closing.WorkspaceID, c.dashboardIoTx, c.criticalOperations)
	}
	return outcome
}

func workspaceRefreshFailureNotice(after tui.WorkspaceMutation) string {
	switch after {
	case tui.WorkspaceMutationCreate:
		return l10n.T("The workspace was created, but the list could not be refreshed.")
	case tui.WorkspaceMutationRename:
		return l10n.T("The workspace was renamed, but the list could not be refreshed.")
	case tui.WorkspaceMutationClose:
		return l10n.T("The workspace was deleted, but the list could not be refreshed.")
	case tui.WorkspaceMutationDiscard, tui.WorkspaceMutationDiscardAll:
		return l10n.T("The drafts were discarded, but the list could not be refreshed.")
	default:
		return l10n.T("The list could not be refreshed.")
	}
}

// A refusal can arrive either at admission or after the worker stops.
func showSuspensionFailure(dashboard *tui.DashboardState, sessionID string, err string, code string, operation *activeLifecycleOperation) {
	var consent core.SuspendConsent
	if operation != nil && operation.suspendConsent != nil {
		consent = *operation.suspendConsent
	}
	switch {
	case !consent.Interrupt && code == core.InterruptSuspendRefusalCode:
		dashboard.ShowSuspendInterruptConfirmation(sessionID, err, consent)
	case !consent.HistoryOnly && code == core.SuspendBlockerMissingManagedCheckout:
		dashboard.ShowSuspendBlocker(sessionID, core.SuspendBlocker{Kind: code, Remedy: err}, consent.Interrupt)
	default:
		dashboard.ShowCloseFailure(sessionID, err)
	}
}

// Controller updates can precede dashboard.SetState. Follow the controller
// incrementally so notices during that interval see the latest names.
func (c *dashboardContext) currentNoticeNames() *chat.SessionNames {
	c.noticeNames.Update(&c.controller.State)
	return &c.noticeNames
}

// The runtime snapshot can drop the record before a lifecycle reload
// lands. Keep the name captured at submission or the registered launch
// title when that happens (launch finding R5-4).
func (r *lifecycleReload) noticeName(c *dashboardContext) chat.SessionName {
	id := r.update.sessionID
	if !c.controller.State.Sessions.ContainsKey(id) {
		if r.operation != nil {
			return r.operation.noticeName
		}
		if r.update.launch != nil {
			return c.currentNoticeNames().NoticeLabelForRecord(&r.update.launch.session)
		}
	}
	return c.sessionNoticeLabel(id)
}

func (c *dashboardContext) applySuspendPreflight(id uint64, p core.SuspendPreflight) {
	switch a := c.dashboard.ApplySuspendPreflight(id, p).(type) {
	case tui.DashboardActionSuspend:
		startSuspension(c, a.SessionID, a.Consent)
	case *tui.DashboardActionListKeep:
		spawnKeepListing(c, a)
	default:
	}
}
