// Port of mj-server/src/server/api/terminal_operations/test_profile_backend.rs
// (`#[cfg(test)]`).
//
// The fake the route tests hand the server for the terminal, machine, setup,
// repository, stream and dashboard operations. It records the cancelled moves
// and the preferred-profile calls and answers the provider listing and the
// profile selection; every other operation is `unimplemented!()` in Rust, which
// panics, and panics here.

package server

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

// recordedCancelMoves is a copy of the recorded cancelled moves.
func (b *profileBackend) recordedCancelMoves() []profileBackendCancelMove {
	b.cancelMovesMu.Lock()
	defer b.cancelMovesMu.Unlock()
	return append([]profileBackendCancelMove(nil), b.cancelMoves...)
}

// recordedPreferredProfiles is a copy of the recorded quota preferences.
func (b *profileBackend) recordedPreferredProfiles() []profileBackendPreferredProfile {
	b.preferredProfilesMu.Lock()
	defer b.preferredProfilesMu.Unlock()
	return append([]profileBackendPreferredProfile(nil), b.preferredProfiles...)
}

func (b *profileBackend) TerminalTranscriptionStatus(ctx context.Context, preferredProfile string) (client.TranscriptionStatus, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytes []byte) (string, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalRefreshImportedSession(ctx context.Context) {
	panic("not implemented")
}

func (b *profileBackend) TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalWithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]wiretypes.StartupPromptOutcome, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalSyncSession(ctx context.Context, sessionID string) error {
	return errors.New("sync fixture failed")
}

func (b *profileBackend) TerminalRespondElicitation(ctx context.Context, sessionID, elicitationID string, request core.ElicitationResponse) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalRecordAbandonedPrompt(ctx context.Context, sessionID string, request client.AbandonedPromptRequest) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalStartSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error) {
	if client.SessionLifecycleRequestSessionID(request) == "refused" {
		return client.LifecycleReceipt{}, core.RefusalPrecondition("suspend refused")
	}
	return client.LifecycleReceipt{}, fmt.Errorf("list structural Git state: %w", errors.New("not a directory"))
}

func (b *profileBackend) TerminalWaitSessionLifecycle(ctx context.Context, request client.LifecycleReceipt) (client.LifecycleCompletion, error) {
	return nil, fmt.Errorf("list structural Git state: %w", errors.New("not a directory"))
}

func (b *profileBackend) TerminalSuspendPreflight(ctx context.Context, sessionID string, request client.SuspendPreflightRequest) (core.SuspendPreflight, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalSuspendSessionWithConsent(ctx context.Context, sessionID string, request core.SuspendConsent) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalRestartSessionWithAck(ctx context.Context, sessionID string, request client.RestartSessionRequest) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalStartCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalWaitCreateSession(ctx context.Context, sessionID string) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalResumeSession(ctx context.Context, request client.ResumeSessionRequest) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalMoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalMoveSources(ctx context.Context, sessionID string, request client.MoveSourcesRequest) ([]core.RetainedMoveSource, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalDestroyStoppedSession(ctx context.Context, sessionID string) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalForceDestroySession(ctx context.Context, sessionID string) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalCancelLifecycle(ctx context.Context, sessionID string) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalCancelMove(ctx context.Context, sessionID string, operationID *string) error {
	b.cancelMovesMu.Lock()
	defer b.cancelMovesMu.Unlock()
	b.cancelMoves = append(b.cancelMoves, profileBackendCancelMove{sessionID: sessionID, operationID: operationID})
	return nil
}

func (b *profileBackend) MachinePreviewBuildCache(ctx context.Context, request client.PreviewBuildCacheRequest) (client.BuildCacheAvailability, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineInstallMbx(ctx context.Context, request client.InstallMbxRequest) (string, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineValidateProjectDirectory(ctx context.Context, request client.ValidateProjectDirectoryRequest) (client.PreflightNew, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineCheckpointArchiveSizes(ctx context.Context, request client.CheckpointArchiveSizesRequest) (client.ArchiveSizes, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineTestTarget(ctx context.Context, request client.TestTargetRequest) ([]l10n.Message, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineProfileLoginStatuses(ctx context.Context) (client.ProfileLoginStatuses, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineDiscoverSetup(ctx context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]wiretypes.DaemonPair[string, bool], error) {
	panic("not implemented")
}

func (b *profileBackend) MachineResolveContainerPath(ctx context.Context, request client.ResolveContainerPathRequest) (string, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineResolveSetupPath(ctx context.Context, request client.ResolveSetupPathRequest) (string, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineValidateMountSource(ctx context.Context, request client.ValidateMountSourceRequest) (client.MountValidation, error) {
	panic("not implemented")
}

func (b *profileBackend) MachineValidateSessionMounts(ctx context.Context, request client.ValidateSessionMountsRequest) (*wiretypes.DaemonPair[string, l10n.Message], error) {
	panic("not implemented")
}

func (b *profileBackend) Config(ctx context.Context) (core.Config, error) {
	panic("not implemented")
}

func (b *profileBackend) FirstRunSetupDue(ctx context.Context) (bool, error) {
	panic("not implemented")
}

func (b *profileBackend) RunFirstRunSetup(ctx context.Context, request client.RunFirstRunSetupRequest, shutdown context.Context) (*client.FirstRunSetupReport, error) {
	panic("not implemented")
}

func (b *profileBackend) RunDoctor(ctx context.Context) ([]string, error) {
	panic("not implemented")
}

func (b *profileBackend) SaveSetup(ctx context.Context, request client.SaveSetupRequest) (client.SetupSaveResult, error) {
	panic("not implemented")
}

func (b *profileBackend) APICredential(ctx context.Context) (string, error) {
	panic("not implemented")
}

func (b *profileBackend) WebAccess(ctx context.Context) (client.WebViewerAccess, error) {
	panic("not implemented")
}

func (b *profileBackend) RecoverWebViewer(ctx context.Context, request client.RecoverWebViewerRequest) error {
	panic("not implemented")
}

func (b *profileBackend) InspectWebListener(ctx context.Context) ([]client.WebListenerProcess, error) {
	panic("not implemented")
}

func (b *profileBackend) SaveSpinnerStyle(ctx context.Context, request client.SaveSpinnerStyleRequest) error {
	panic("not implemented")
}

func (b *profileBackend) CheckAvailability(ctx context.Context) error {
	panic("not implemented")
}

func (b *profileBackend) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	panic("not implemented")
}

func (b *profileBackend) RefreshCapacity(ctx context.Context) error {
	panic("not implemented")
}

func (b *profileBackend) RefreshQuota(ctx context.Context, requestID string) (*client.QuotaRefreshReceipt, error) {
	panic("not implemented")
}

func (b *profileBackend) SetQuotaPreferred(ctx context.Context, request client.SetQuotaPreferredRequest) error {
	b.preferredProfilesMu.Lock()
	defer b.preferredProfilesMu.Unlock()
	b.preferredProfiles = append(b.preferredProfiles, profileBackendPreferredProfile{profile: request.ProfileID, preferred: request.Preferred})
	return nil
}

func (b *profileBackend) ProbeQuotaProfiles(ctx context.Context, request client.ProbeQuotaProfilesRequest) error {
	panic("not implemented")
}

func (b *profileBackend) SubagentOptions(ctx context.Context, request client.SubagentOptionsRequest) (core.SubagentOptions, error) {
	panic("not implemented")
}

func (b *profileBackend) SetupWarmProfileCapabilities(ctx context.Context, request client.WarmProfileCapabilitiesRequest) error {
	panic("not implemented")
}

func (b *profileBackend) RenameProfile(ctx context.Context, request client.RenameProfileRequest) error {
	panic("not implemented")
}

func (b *profileBackend) RenameTarget(ctx context.Context, request client.RenameTargetRequest) error {
	panic("not implemented")
}

func (b *profileBackend) NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error) {
	panic("not implemented")
}

func (b *profileBackend) RepairRepositoryRemotes(ctx context.Context, request client.RepairRepositoryRemotesRequest) error {
	panic("not implemented")
}

func (b *profileBackend) SessionProjectSource(ctx context.Context, request client.SessionProjectSourceRequest) (core.ProjectSourceIdentity, error) {
	panic("not implemented")
}

func (b *profileBackend) ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (controller.OrphanScan, error) {
	panic("not implemented")
}

func (b *profileBackend) DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) (core.RecoveryDestroyOutcome, error) {
	panic("not implemented")
}

func (b *profileBackend) ResumeRepositoryPreflight(ctx context.Context, request client.ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	panic("not implemented")
}

func (b *profileBackend) ReplaceResumeRepositoryOrigin(ctx context.Context, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error) {
	panic("not implemented")
}

func (b *profileBackend) ArchiveSpacePreview(ctx context.Context, request client.ArchiveSpacePreviewRequest) (core.ArchiveSpacePreview, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalRuntimeChanges(ctx context.Context, request client.RuntimeChangesRequest) (wiretypes.RuntimeFrame, error) {
	panic("not implemented")
}

func (b *profileBackend) TerminalAdoptRecovery(request client.RecoveryAdoptionRequest, localizer l10n.Localizer, shutdown context.Context, upgradeGate *core.Gate) TerminalStream {
	panic("not implemented")
}

func (b *profileBackend) TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, TerminalStream, error) {
	panic("not implemented")
}

func (b *profileBackend) ViewerAttachSessionTerminal(ctx context.Context, sessionID string, attach SessionTerminalAttach, shutdown context.Context) (string, TerminalStream, error) {
	panic("not implemented")
}

func (b *profileBackend) ViewerSessionTerminalInput(ctx context.Context, sessionID, terminalID string, input client.TerminalInput, identity SessionTerminalInputIdentity) error {
	panic("not implemented")
}

func (b *profileBackend) ViewerEndSessionTerminal(ctx context.Context, sessionID, terminalID string) error {
	panic("not implemented")
}

func (b *profileBackend) TerminalSendLoginInput(ctx context.Context, id string, input client.TerminalInput) error {
	panic("not implemented")
}

func (b *profileBackend) ProfileProviders(ctx context.Context) (map[string]core.QuotaProvider, error) {
	return map[string]core.QuotaProvider{"codex-1": core.QuotaProviderOpenAI{}}, nil
}

func (b *profileBackend) SelectProviderProfile(ctx context.Context, request client.ProviderProfileSelectionRequest) (string, error) {
	return "codex-1", nil
}

func (b *profileBackend) DashboardStartup(ctx context.Context, clientID, workspaceID string) (client.DashboardStartup, error) {
	panic("not implemented")
}

func (b *profileBackend) WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (client.WorkspaceLayouts, error) {
	panic("not implemented")
}

func (b *profileBackend) StoredSessionMetadata(ctx context.Context) (client.StoredSessionMetadata, error) {
	panic("not implemented")
}

func (b *profileBackend) StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error) {
	panic("not implemented")
}

func (b *profileBackend) StoredTranscriptItem(ctx context.Context, sessionID, stableID string) (*core.TranscriptItem, error) {
	panic("not implemented")
}

func (b *profileBackend) StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (*core.TranscriptItem, error) {
	panic("not implemented")
}

func (b *profileBackend) StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error) {
	panic("not implemented")
}

func (b *profileBackend) SessionTail(ctx context.Context, sessionID string, cursor wiretypes.RuntimeCursor) (wiretypes.SessionTailReply, error) {
	panic("not implemented")
}

func (b *profileBackend) DecisionCardsAt(ctx context.Context, from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor) (wiretypes.KeyChanges[core.DecisionCard], bool, error) {
	panic("not implemented")
}

func (b *profileBackend) ResumeCandidates(ctx context.Context) (client.ResumeCandidates, error) {
	panic("not implemented")
}

func (b *profileBackend) SessionRecordWithVerdict(ctx context.Context, sessionID string) (*client.SessionRecordWithVerdict, error) {
	panic("not implemented")
}

func (b *profileBackend) GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	panic("not implemented")
}

func (b *profileBackend) SessionTextSearch(ctx context.Context, q string, userOnly bool) (client.SessionTextSearchPage, error) {
	panic("not implemented")
}

func (b *profileBackend) DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	panic("not implemented")
}

func (b *profileBackend) RecordOperatorActivity(ctx context.Context) error {
	panic("not implemented")
}

func (b *profileBackend) SetOperatorAway(ctx context.Context, away bool) error {
	panic("not implemented")
}

func (b *profileBackend) Attach(ctx context.Context, clientID string) error {
	panic("not implemented")
}

func (b *profileBackend) Detach(ctx context.Context, clientID string) error {
	panic("not implemented")
}

func (b *profileBackend) SaveSidebarSize(ctx context.Context, size core.PaneSize) error {
	panic("not implemented")
}

func (b *profileBackend) SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
	panic("not implemented")
}

func (b *profileBackend) SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
	panic("not implemented")
}

func (b *profileBackend) SetSessionTitle(ctx context.Context, sessionID, title string) (string, error) {
	panic("not implemented")
}

func (b *profileBackend) SetSessionNotificationsIgnored(ctx context.Context, sessionID string, change core.NotificationIgnoreChange) error {
	panic("not implemented")
}

func (b *profileBackend) SetSessionWorkspace(ctx context.Context, sessionID, workspaceID string) error {
	panic("not implemented")
}

func (b *profileBackend) SetSessionContainerSettings(ctx context.Context, sessionID string, settings client.ContainerSettingsRequest) (client.ContainerSettingsResponse, error) {
	panic("not implemented")
}

func (*profileBackend) AskDecisionQuestion(context.Context, store.AskDecisionQuestionInput) (store.AskDecisionQuestionOutcome, error) {
	panic("unexpected AskDecisionQuestion")
}
func (*profileBackend) DecisionArtifact(context.Context, string, string, string) ([]byte, string, error) {
	panic("unexpected DecisionArtifact")
}
func (*profileBackend) RespondDecision(context.Context, store.RespondDecisionInput) (store.RespondDecisionOutcome, error) {
	panic("unexpected RespondDecision")
}

func (b *profileBackend) MarkActivityRead(ctx context.Context, through uint64, incarnation string) (client.ActivityRead, error) {
	panic("not implemented")
}

func (*profileBackend) PriorityAction(context.Context, core.PriorityActionRequest) (core.PriorityActionResult, error) {
	return core.PriorityActionResult{Incarnation: "test", NotificationsRevision: 2, ActivityRevision: 3}, nil
}
