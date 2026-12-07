// Port of mj-daemon/src/daemon/state.rs.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Consecutive failed delivery rounds before a startup step is given up.
const startupStepAttempts uint32 = 5

type startupQueueChanged struct{}

// Rust: `Display::fmt`.
func (s *startupQueueChanged) Error() string {
	panic("unported: mj-daemon/src/daemon/state.rs StartupQueueChanged::fmt")
}

type sessionMessageHold int

const (
	// The harness should deliver the message.
	sessionMessageHoldProceed sessionMessageHold = iota
	// The step is finished: delivered, or the sender was told it was not.
	sessionMessageHoldSettled
)

// A session in one of these states can still take a queued message. Anything
// else will not start, so a held peer message has to be returned.
func sessionMessageTerminalReason(state *core.SessionState) (string, bool) {
	panic("unported: mj-daemon/src/daemon/state.rs session_message_terminal_reason")
}

// Rust: `RuntimeState::new`.
func newRuntimeState(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, workspaces []core.WorkspaceRecord) *RuntimeState {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::new")
}

func (r *RuntimeState) shutdownRoleSync(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::shutdown_role_sync")
}

// Rust: `RuntimeState::new_with_controller_loader`.
func runtimeStateNewWithControllerLoader(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, workspaces []core.WorkspaceRecord, controllerLoader func() (controller.Controller, error)) *RuntimeState {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::new_with_controller_loader")
}

func (r *RuntimeState) setPreferredProfileSync(profileID string, preferred bool) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::set_preferred_profile_sync")
}

func (r *RuntimeState) setPreferredProfile(ctx context.Context, profileID string, preferred bool) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::set_preferred_profile")
}

func (r *RuntimeState) surfacedWeeklyAtFloor(profileID string) bool {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::surfaced_weekly_at_floor")
}

// Expire `profile_id`'s preference only if it is still preferred and its
// currently published surfaced report is still clean and at or below the
// weekly reserve floor. Serialized with manual toggles under
// `preferred_profile_lock` so a delayed expiry never clears a pin restored
// after a weekly reset.
func (r *RuntimeState) expirePreferredProfileSync(profileID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::expire_preferred_profile_sync")
}

func (r *RuntimeState) reloadPreferredProfilesFromStore() {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::reload_preferred_profiles_from_store")
}

func (r *RuntimeState) projects() *mjimport.Catalog {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::projects")
}

func (r *RuntimeState) borrowerRegistrationGate(sessionID string) *controller.RwLock[struct{}] {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::borrower_registration_gate")
}

func (r *RuntimeState) stopViewerBackgroundTask(ctx context.Context, sessionID string, backgroundTaskID string) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::stop_viewer_background_task")
}

func (r *RuntimeState) ProjectCatalog(ctx context.Context, refresh bool, retry bool) (core.ProjectCatalogView, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::project_catalog")
}

// The review host, for the surfaces that project and resolve reviews.
func (r *RuntimeState) ReviewHost() *reviewhost.TurnReviewHost {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::review_host")
}

// Whether `child_id` is still waiting for its review's verdict, so its
// ended turn or recorded handback is not final. Delegation completion,
// parent report reconciliation and the handback tool all ask here. The
// review host owns the answer. A sub-agent no longer requests review, but
// a child launched before that change can still have one open, and it
// must survive a daemon handoff.
//
// While the host is still restoring reviews, or the daemon is stopping,
// a later answer will exist, so the answer is `Unknown` and each caller
// decides how to wait. When the host's startup recovery failed, or its
// task ended while the daemon keeps running, no verdict can arrive in
// this daemon run, and waiting would block the child forever, so the
// review counts as closed.
func (r *RuntimeState) childReview(ctx context.Context, childID string) childReview {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::child_review")
}

// The SessionWiki indexer, for the surfaces and jobs that trigger a sync.
func (r *RuntimeState) Wiki() *sessionwiki.WikiIndexer {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::wiki")
}

// Search the user's SessionWiki index, with this daemon's own live
// sessions marked so a surface can resume them instead of restoring them.
func (r *RuntimeState) WikiSearch(ctx context.Context, query string, limit int) (client.WikiSearchPage, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::wiki_search")
}

// Search the live sessions from the index as it stands.
func (r *RuntimeState) SessionTextSearch(ctx context.Context, query string) (client.SessionTextSearchPage, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::session_text_search")
}

// The markdown briefing for one indexed session, or `None` when the index
// holds no session with that id.
func (r *RuntimeState) WikiBrief(ctx context.Context, wikiID string, maxChars int) (string, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::wiki_brief")
}

// The passages of one indexed session that match a query, or `None` when
// the index holds no session with that id.
func (r *RuntimeState) WikiHits(ctx context.Context, wikiID string, query string, contextMessages int, perMessageChars int) (client.WikiHitTranscript, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::wiki_hits")
}

// What one indexed session is, and what continuing it would mean, or
// `None` when the index holds no session with that id.
func (r *RuntimeState) WikiSession(ctx context.Context, wikiID string) (client.WikiSessionInfo, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::wiki_session")
}

// Start a new session carrying a hand-off compacted from an archived one.
//
// The session starts like any other; the hand-off is installed in the
// background once the harness is ready, because building it can take
// several summarizer requests and the caller should not hold a socket
// open for them.
// `None` means the index holds no session with that id.
func (r *RuntimeState) RestoreWikiSession(ctx context.Context, request client.WikiRestoreRequest, cancellation context.Context) (client.RegisteredSession, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::restore_wiki_session")
}

// Every session record, shared with the owner rather than copied.
func (r *RuntimeState) sessionRecords() core.SnapshotMap[string, core.SessionRecord] {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::session_records")
}

func (r *RuntimeState) liveSessionIDs() map[string]struct{} {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::live_session_ids")
}

// Compact an archived transcript and hand it to the new session's harness
// as hidden context for its first prompt, which is what the cross-harness
// resume does with a checkpoint.
func (r *RuntimeState) prepareArchiveHandoff(ctx context.Context, sessionID string, snapshot *core.CanonicalSessionSnapshot) (string, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::prepare_archive_handoff")
}

func (r *RuntimeState) startupDeliveryGate(sessionID string) *controller.Mutex[struct{}] {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::startup_delivery_gate")
}

// The lifecycle owner decides admission. The gate orders an admitted submit
// against Move execution, including a Move admitted immediately afterward.
func (r *RuntimeState) startupCanSubmit(sessionID string, moveOrigin *string, operational *core.RelayOperationalState) (bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::startup_can_submit")
}

// Hold the delivery reservation until worker acceptance, never across the
// wait for a destination to appear. Each attempt uses the current actor.
func (r *RuntimeState) waitForReadySession(ctx context.Context, sessionID string, commandID string, moveOrigin *string) (sessionruntime.ManagedSessionHandle, *controller.Mutex[struct{}], error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::wait_for_ready_session")
}

// Nested in `wait_for_ready_session` in Rust.
const waitForReadySessionPoll time.Duration = 250 * time.Millisecond

// React to the durable outcome of one lifecycle operation.
//
// A session that has just reached `Stopped` is checkpointed and torn
// down, so its transcript is complete and ready to index. This is the one
// place the daemon sees every operation's reloaded durable state.
// Apply a failed create or resume to a record the operation left in
// `Provisioning`.
//
// Both of those operations roll their own record back when they return an
// error, but a task that panics, or one dropped with its runtime, never
// reaches that rollback. The stored result is then the only evidence the
// operation ended, and nothing else owns a `Provisioning` record, so the
// session waits for a provision that will never resume. The operation's
// owner applies the failure here instead.
func (r *RuntimeState) failUnfinishedProvisioning(ctx context.Context, sessionID string, errorArg string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::fail_unfinished_provisioning")
}

func (r *RuntimeState) recordLifecycleFailure(ctx context.Context, sessionID string, reference string, failure *lifecycleFailure, prefix string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::record_lifecycle_failure")
}

// Retire the public lifecycle failure observed when a new turn started.
// A later failure must survive a delayed background clear.
func (r *RuntimeState) ClearRecordedLifecycleFailure(ctx context.Context, sessionID string, recordedError string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::clear_recorded_lifecycle_failure")
}

func (r *RuntimeState) noteLifecycleOutcome(sessionID string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::note_lifecycle_outcome")
}

func (r *RuntimeState) publishRevision() uint64 {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::publish_revision")
}

func (r *RuntimeState) attachments() *map[string]attachment {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::attachments")
}

func (r *RuntimeState) pruneDeadClients() {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::prune_dead_clients")
}

func (r *RuntimeState) workspaceHasActiveResume(workspaceID string) bool {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::workspace_has_active_resume")
}

func (r *RuntimeState) PublishWebAccess(access client.WebViewerAccess) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::publish_web_access")
}

func (r *RuntimeState) setPhoneStatus(status client.WebViewerStatus) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::set_phone_status")
}

func (r *RuntimeState) phoneStatus() client.WebViewerStatus {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::phone_status")
}

func (r *RuntimeState) workspaces() *sessionruntime.WatchReceiver[[]core.WorkspaceRecord] {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::workspaces")
}

func (r *RuntimeState) Revisions() *sessionruntime.WatchReceiver[uint64] {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::revisions")
}

// Read the config the daemon serves right now. A task on a schedule reads
// it again on every tick, so a reload reaches it without a restart.
func (r *RuntimeState) WithConfig(read func(*core.Config) any) any {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::with_config")
}

func (r *RuntimeState) WithController(read func(*controller.Controller) any) any {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::with_controller")
}

// Create a bundle under the daemon's config-mutation coordinator. The
// controller helper also takes the cross-process config lock, so a TUI
// transaction cannot race this one while the daemon's other config
// writers are excluded by this mutex.
func (r *RuntimeState) CreateQuickBundle(ctx context.Context, source string) (controller.QuickBundleCreation, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::create_quick_bundle")
}

// Persist exactly the picker-selected repository set under the same
// config-mutation coordinator as legacy quick-bundle creation.
func (r *RuntimeState) CreateBundleFromSources(ctx context.Context, sources []string, discovered bool) (controller.QuickBundleCreation, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::create_bundle_from_sources")
}

// Remove a saved project under the daemon's config-mutation coordinator,
// then publish the exact config returned by the persisted mutation.
func (r *RuntimeState) RemoveProject(ctx context.Context, bundleID string) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::remove_project")
}

// Hand a changed workspace list to the terminal clients and the web viewer.
func (r *RuntimeState) publishWorkspaces(workspaces []core.WorkspaceRecord) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::publish_workspaces")
}

func (r *RuntimeState) refreshWorkspaces(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::refresh_workspaces")
}

func (r *RuntimeState) queueStartupStepsWithIDs(ctx context.Context, sessionID string, steps []struct {
	V0 string
	V1 store.StartupStep
}, groupID *string, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::queue_startup_steps_with_ids")
}

// Caller holds startup_enqueue across durable insertion and drain registration.
func (r *RuntimeState) queueStartupStepsAdmitted(ctx context.Context, sessionID string, steps []struct {
	V0 string
	V1 store.StartupStep
}, groupID *string, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::queue_startup_steps_admitted")
}

// Take a queued prompt back before delivery starts. The caller becomes
// its only owner. Once the drain has claimed the step, the prompt is on
// its way to the session and this returns false.
func (r *RuntimeState) withdrawStartupPrompt(ctx context.Context, sessionID string, commandID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::withdraw_startup_prompt")
}

func (r *RuntimeState) restoreStartupDeliveries(ctx context.Context, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::restore_startup_deliveries")
}

func (r *RuntimeState) startPersistedStartupDelivery(delivery store.StartupDelivery, cancellation context.Context) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::start_persisted_startup_delivery")
}

func (r *RuntimeState) retireStartupDrain(sessionID string, identity struct{}) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::retire_startup_drain")
}

// Wait for the session's harness, then carry out its queued steps in
// order. Failure leaves the durable queue intact; accepted commands use
// retained worker receipts so restart can safely reconcile lost replies.
func (r *RuntimeState) drainStartupQueue(ctx context.Context, sessionID string, cancel context.Context) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::drain_startup_queue")
}

// Observe the worker-owned initial queue without resubmitting its input.
// Receipts remain available after a completed child parks or a daemon
// restarts, so bookkeeping never requires restarting that child.
func (r *RuntimeState) observeWorkerStartupStep(ctx context.Context, sessionID string, step store.StartupStep, commandID string) (uint64, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::observe_worker_startup_step")
}

func (r *RuntimeState) startupConfigurationContext(sessionID string, key string, value string) string {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::startup_configuration_context")
}

func (r *RuntimeState) runStartupStep(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, step store.StartupStep, commandID string) (uint64, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::run_startup_step")
}

// A peer message held for startup. `Settled` means the row is no longer
// unfinished: it was delivered already, or the sender was told it will
// not be. `Proceed` means the drain should deliver it once the harness
// is ready.
func (r *RuntimeState) settleIfSessionMessageCannotDeliver(ctx context.Context, sessionID string, step *store.StartupDelivery, decoded store.StartupStep) (sessionMessageHold, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::settle_if_session_message_cannot_deliver")
}

func (r *RuntimeState) sessionMessageReceiptExists(ctx context.Context, sessionID string, commandID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::session_message_receipt_exists")
}

// Why this held message must not be delivered. A session that can still
// start returns `None`. A startup group fails the message only when this
// message queued behind that group.
func (r *RuntimeState) sessionMessageBlockReason(ctx context.Context, sessionID string, step store.StartupStep) (string, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::session_message_block_reason")
}

func (r *RuntimeState) finishSessionMessageStep(ctx context.Context, commandID string) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::finish_session_message_step")
}

func (r *RuntimeState) reportUndeliveredSessionMessage(ctx context.Context, targetID string, step store.StartupStep, commandID string, reason string) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::report_undelivered_session_message")
}

// Deliver one held peer message. A protocol-36 worker takes the same
// mailbox event a live session would; an older or unpublished worker
// takes the rendered text as the next turn.
func (r *RuntimeState) deliverQueuedSessionMessage(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, step store.StartupStep, commandID string) (uint64, bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::deliver_queued_session_message")
}

func (r *RuntimeState) submitHumanPrompt(ctx context.Context, sessionID string, handle *client.SessionHandle, commandID string, prompt []schema.ContentBlock, historyText *string) (uint64, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::submit_human_prompt")
}

// Submit one queued prompt and give it the history and draft handling a
// prompt submitted from a live composer gets.
func (r *RuntimeState) submitStartupPrompt(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, text string, prompt *[]schema.ContentBlock, inheritedDraft *string, commandID string) (uint64, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::submit_startup_prompt")
}

func (r *RuntimeState) clearStartupPromptDraft(ctx context.Context, sessionID string, inheritedDraft *string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::clear_startup_prompt_draft")
}

func (r *RuntimeState) isSeededChildStartup(sessionID string, step *store.StartupDelivery) bool {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::is_seeded_child_startup")
}

// A step that failed `STARTUP_STEP_ATTEMPTS` rounds in a row is given
// up: an API group fails so its client's wait answers, a user's prompt
// goes back to the draft, and anything else is marked failed. The drain
// then continues with the next step.
func (r *RuntimeState) abandonStartupStep(ctx context.Context, sessionID string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::abandon_startup_step")
}

func (r *RuntimeState) isReviewerChild(sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::is_reviewer_child")
}

func (r *RuntimeState) rejectStartup(ctx context.Context, sessionID string, groupID string, reason string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::reject_startup")
}

func (r *RuntimeState) reportReviewerStartupRejection(sessionID string, reason string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::report_reviewer_startup_rejection")
}

// A prompt the worker will not take is the user's text again, not a
// row that retries forever.
func (r *RuntimeState) returnStartupPromptToDraft(ctx context.Context, sessionID string, commandID string, text string, reason string) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::return_startup_prompt_to_draft")
}

// Stop this drain without turning uncertain accepted input into a new draft.
func (r *RuntimeState) failStartupQueue(ctx context.Context, sessionID string, reason string) {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::fail_startup_queue")
}

// Stop every startup queue and wait for its drain to report, so the text
// it holds reaches the database while the writer is still running.
func (r *RuntimeState) cancelAndJoinStartupPrompts(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/state.rs RuntimeState::cancel_and_join_startup_prompts")
}

// Whether a child's review is open, as the review host answers it.
type childReview int

const (
	childReviewOpen childReview = iota
	childReviewClosed
	// The host is restoring reviews or the daemon is stopping; ask again.
	childReviewUnknown
)

// Whether the child's finish must wait: an open review, or one the host
// cannot rule out yet.
func (c childReview) holds() bool {
	panic("unported: mj-daemon/src/daemon/state.rs ChildReview::holds")
}

func spawnRoleSync(path string, owner *controller.Mutex[runtimeStateOwner]) (*core.Unbounded[roleSyncRequest], *core.JoinHandle[struct{}]) {
	panic("unported: mj-daemon/src/daemon/state.rs spawn_role_sync")
}
