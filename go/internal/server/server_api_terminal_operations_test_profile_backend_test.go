// Port of mj-server/src/server/api/terminal_operations/test_profile_backend.rs
// (`#[cfg(test)]`).
//
// The fake the route tests hand the server for the terminal, machine, setup,
// repository, stream and dashboard operations. It records the cancelled moves
// and the preferred-profile calls; every other operation is a stub that
// answers the zero value in Rust (its `#[allow(unused_variables)]` impls).

package server

import (
	"context"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// profileBackend is Rust's `ProfileBackend`.
type profileBackend struct {
	// cancelMoves records (session id, operation id) of each cancelled move.
	cancelMovesMu sync.Mutex
	cancelMoves   []profileBackendCancelMove
	// preferredProfiles records (profile, preferred) of each quota preference.
	preferredProfilesMu sync.Mutex
	preferredProfiles   []profileBackendPreferredProfile
}

type profileBackendCancelMove struct {
	sessionID   string
	operationID *string
}

type profileBackendPreferredProfile struct {
	profile   string
	preferred bool
}

var _ DashboardBackend = (*profileBackend)(nil)

func (b *profileBackend) TerminalTranscriptionAvailable(ctx context.Context, preferredProfile string) (bool, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalTranscriptionAvailable")
}

func (b *profileBackend) TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytes []byte) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalTranscribeAudio")
}

func (b *profileBackend) TerminalRefreshImportedSession(ctx context.Context) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalRefreshImportedSession")
}

func (b *profileBackend) TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalInterruptAll")
}

func (b *profileBackend) TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalSubmitSessionCommand")
}

func (b *profileBackend) TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest, cancellation context.Context) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalQueueStartupPrompt")
}

func (b *profileBackend) TerminalWithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalWithdrawStartupPrompt")
}

func (b *profileBackend) TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]client.StartupPromptOutcome, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalStartupPromptOutcomes")
}

func (b *profileBackend) TerminalSyncSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalSyncSession")
}

func (b *profileBackend) TerminalRespondElicitation(ctx context.Context, sessionID, elicitationID string, request core.ElicitationResponse) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalRespondElicitation")
}

func (b *profileBackend) TerminalRecordAbandonedPrompt(ctx context.Context, sessionID string, request client.AbandonedPromptRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalRecordAbandonedPrompt")
}

func (b *profileBackend) TerminalStartSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalStartSessionLifecycle")
}

func (b *profileBackend) TerminalWaitSessionLifecycle(ctx context.Context, request client.LifecycleReceipt) (client.LifecycleCompletion, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalWaitSessionLifecycle")
}

func (b *profileBackend) TerminalSuspendPreflight(ctx context.Context, sessionID string, request client.SuspendPreflightRequest) (core.SuspendPreflight, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalSuspendPreflight")
}

func (b *profileBackend) TerminalSuspendSessionWithConsent(ctx context.Context, sessionID string, request core.SuspendConsent) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalSuspendSessionWithConsent")
}

func (b *profileBackend) TerminalRestartSessionWithAck(ctx context.Context, sessionID string, request client.RestartSessionRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalRestartSessionWithAck")
}

func (b *profileBackend) TerminalStartCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalStartCreateSession")
}

func (b *profileBackend) TerminalWaitCreateSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalWaitCreateSession")
}

func (b *profileBackend) TerminalResumeSession(ctx context.Context, request client.ResumeSessionRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalResumeSession")
}

func (b *profileBackend) TerminalMoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalMoveSession")
}

func (b *profileBackend) TerminalMoveSources(ctx context.Context, sessionID string, request client.MoveSourcesRequest) ([]core.RetainedMoveSource, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalMoveSources")
}

func (b *profileBackend) TerminalDestroyStoppedSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalDestroyStoppedSession")
}

func (b *profileBackend) TerminalForceDestroySession(ctx context.Context, sessionID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalForceDestroySession")
}

func (b *profileBackend) TerminalCancelLifecycle(ctx context.Context, sessionID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalCancelLifecycle")
}

func (b *profileBackend) TerminalCancelMove(ctx context.Context, sessionID string, operationID *string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalOperations for ProfileBackend::TerminalCancelMove")
}

func (b *profileBackend) MachinePreviewBuildCache(ctx context.Context, request client.PreviewBuildCacheRequest) (client.BuildCacheAvailability, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachinePreviewBuildCache")
}

func (b *profileBackend) MachineInstallMbx(ctx context.Context, request client.InstallMbxRequest) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineInstallMbx")
}

func (b *profileBackend) MachineValidateProjectDirectory(ctx context.Context, request client.ValidateProjectDirectoryRequest) (client.PreflightNew, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineValidateProjectDirectory")
}

func (b *profileBackend) MachineCheckpointArchiveSizes(ctx context.Context, request client.CheckpointArchiveSizesRequest) (client.ArchiveSizes, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineCheckpointArchiveSizes")
}

func (b *profileBackend) MachineTestTarget(ctx context.Context, request client.TestTargetRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineTestTarget")
}

func (b *profileBackend) MachineProfileLoginStatuses(ctx context.Context) (client.ProfileLoginStatuses, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineProfileLoginStatuses")
}

func (b *profileBackend) MachineDiscoverSetup(ctx context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineDiscoverSetup")
}

func (b *profileBackend) MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]client.DaemonPair[string, bool], error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineCheckProjectDirectories")
}

func (b *profileBackend) MachineResolveContainerPath(ctx context.Context, request client.ResolveContainerPathRequest) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineResolveContainerPath")
}

func (b *profileBackend) MachineResolveSetupPath(ctx context.Context, request client.ResolveSetupPathRequest) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineResolveSetupPath")
}

func (b *profileBackend) MachineValidateMountSource(ctx context.Context, request client.ValidateMountSourceRequest) (client.MountValidation, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineValidateMountSource")
}

func (b *profileBackend) MachineValidateSessionMounts(ctx context.Context, request client.ValidateSessionMountsRequest) (client.SessionMountValidation, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs MachinesOperations for ProfileBackend::MachineValidateSessionMounts")
}

func (b *profileBackend) Config(ctx context.Context) (core.Config, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::Config")
}

func (b *profileBackend) FirstRunSetupDue(ctx context.Context) (bool, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::FirstRunSetupDue")
}

func (b *profileBackend) RunFirstRunSetup(ctx context.Context, request client.RunFirstRunSetupRequest, shutdown context.Context) (*client.FirstRunSetupReport, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RunFirstRunSetup")
}

func (b *profileBackend) RunDoctor(ctx context.Context) ([]string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RunDoctor")
}

func (b *profileBackend) SaveSetup(ctx context.Context, request client.SaveSetupRequest) (core.Config, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::SaveSetup")
}

func (b *profileBackend) APICredential(ctx context.Context) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::APICredential")
}

func (b *profileBackend) WebAccess(ctx context.Context) (client.WebViewerAccess, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::WebAccess")
}

func (b *profileBackend) RecoverWebViewer(ctx context.Context, request client.RecoverWebViewerRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RecoverWebViewer")
}

func (b *profileBackend) InspectWebListener(ctx context.Context) ([]client.WebListenerProcess, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::InspectWebListener")
}

func (b *profileBackend) SaveSpinnerStyle(ctx context.Context, request client.SaveSpinnerStyleRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::SaveSpinnerStyle")
}

func (b *profileBackend) CheckAvailability(ctx context.Context) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::CheckAvailability")
}

func (b *profileBackend) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::HostCapacity")
}

func (b *profileBackend) RefreshCapacity(ctx context.Context) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RefreshCapacity")
}

func (b *profileBackend) RefreshQuota(ctx context.Context) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RefreshQuota")
}

func (b *profileBackend) SetQuotaPreferred(ctx context.Context, request client.SetQuotaPreferredRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::SetQuotaPreferred")
}

func (b *profileBackend) ProbeQuotaProfiles(ctx context.Context, request client.ProbeQuotaProfilesRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::ProbeQuotaProfiles")
}

func (b *profileBackend) SubagentOptions(ctx context.Context, request client.SubagentOptionsRequest) (core.SubagentOptions, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::SubagentOptions")
}

func (b *profileBackend) SetupWarmProfileCapabilities(ctx context.Context, request client.WarmProfileCapabilitiesRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::SetupWarmProfileCapabilities")
}

func (b *profileBackend) RenameProfile(ctx context.Context, request client.RenameProfileRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RenameProfile")
}

func (b *profileBackend) RenameTarget(ctx context.Context, request client.RenameTargetRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs SetupOperations for ProfileBackend::RenameTarget")
}

func (b *profileBackend) NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::NewSessionRemoteRepairs")
}

func (b *profileBackend) RepairRepositoryRemotes(ctx context.Context, request client.RepairRepositoryRemotesRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::RepairRepositoryRemotes")
}

func (b *profileBackend) SessionProjectSource(ctx context.Context, request client.SessionProjectSourceRequest) (core.ProjectSourceIdentity, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::SessionProjectSource")
}

func (b *profileBackend) ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (core.RecoveryScan, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::ScanRecovery")
}

func (b *profileBackend) DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::DestroyRecovery")
}

func (b *profileBackend) ResumeRepositoryPreflight(ctx context.Context, request client.ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::ResumeRepositoryPreflight")
}

func (b *profileBackend) ReplaceResumeRepositoryOrigin(ctx context.Context, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::ReplaceResumeRepositoryOrigin")
}

func (b *profileBackend) ArchiveSpacePreview(ctx context.Context, request client.ArchiveSpacePreviewRequest) (core.ArchiveSpacePreview, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs RepositoriesOperations for ProfileBackend::ArchiveSpacePreview")
}

func (b *profileBackend) TerminalRuntimeChanges(ctx context.Context, request client.RuntimeChangesRequest) (client.RuntimeFrame, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalStreams for ProfileBackend::TerminalRuntimeChanges")
}

func (b *profileBackend) TerminalAdoptRecovery(request client.RecoveryAdoptionRequest, shutdown context.Context, upgradeGate *core.Gate) TerminalStream {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalStreams for ProfileBackend::TerminalAdoptRecovery")
}

func (b *profileBackend) TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, TerminalStream, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalStreams for ProfileBackend::TerminalOpenLogin")
}

func (b *profileBackend) TerminalSendLoginInput(ctx context.Context, id string, input client.TerminalInput) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs TerminalStreams for ProfileBackend::TerminalSendLoginInput")
}

func (b *profileBackend) ProfileProviders(ctx context.Context) (map[string]core.QuotaProvider, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::ProfileProviders")
}

func (b *profileBackend) SelectProviderProfile(ctx context.Context, request client.ProviderProfileSelectionRequest) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SelectProviderProfile")
}

func (b *profileBackend) DashboardStartup(ctx context.Context, clientID, workspaceID string) (client.DashboardStartup, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::DashboardStartup")
}

func (b *profileBackend) WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (client.WorkspaceLayouts, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::WorkspaceLayouts")
}

func (b *profileBackend) StoredSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::StoredSessionMetadata")
}

func (b *profileBackend) StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::StoredProjectionTail")
}

func (b *profileBackend) StoredTranscriptItem(ctx context.Context, sessionID, stableID string) (*core.TranscriptItem, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::StoredTranscriptItem")
}

func (b *profileBackend) StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (*core.TranscriptItem, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::StoredAgentMessageThrough")
}

func (b *profileBackend) StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::StoredSessionSummary")
}

func (b *profileBackend) SessionTail(ctx context.Context, sessionID string, cursor client.RuntimeCursor) (client.SessionTailReply, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SessionTail")
}

func (b *profileBackend) ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::ResumeCandidates")
}

func (b *profileBackend) SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SessionRecordWithVerdict")
}

func (b *profileBackend) GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::GoStartupSession")
}

func (b *profileBackend) SessionTextSearch(ctx context.Context, q string) (client.SessionTextSearchPage, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SessionTextSearch")
}

func (b *profileBackend) DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::DismissNotification")
}

func (b *profileBackend) RecordOperatorActivity(ctx context.Context) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::RecordOperatorActivity")
}

func (b *profileBackend) SetOperatorAway(ctx context.Context, away bool) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SetOperatorAway")
}

func (b *profileBackend) Attach(ctx context.Context, clientID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::Attach")
}

func (b *profileBackend) Detach(ctx context.Context, clientID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::Detach")
}

func (b *profileBackend) SaveSidebarSize(ctx context.Context, size core.PaneSize) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SaveSidebarSize")
}

func (b *profileBackend) SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SaveWorkspacePaneSizes")
}

func (b *profileBackend) SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SaveWorkspaceLayout")
}

func (b *profileBackend) SetSessionTitle(ctx context.Context, sessionID, title string) (string, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SetSessionTitle")
}

func (b *profileBackend) SetSessionNotificationsIgnored(ctx context.Context, sessionID string, ignored bool) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SetSessionNotificationsIgnored")
}

func (b *profileBackend) SetSessionWorkspace(ctx context.Context, sessionID, workspaceID string) error {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SetSessionWorkspace")
}

func (b *profileBackend) SetSessionContainerSettings(ctx context.Context, sessionID string, settings client.ContainerSettingsRequest) (client.ContainerSettingsResponse, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/test_profile_backend.rs DashboardBackend for ProfileBackend::SetSessionContainerSettings")
}
