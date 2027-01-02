// Port of mj-store/src/database.rs.

// Normalized controller state and composer history stored in SQLite.
//
// Rust's database module root also re-exports its submodules; in Go they are
// the database_*.go files of this package.

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

const mirrorSealRevision int64 = 173
const spawnWorktreeRevision int64 = 176
const historyOnlyIntentRevision int64 = 178
const mailboxAttemptRevision int64 = 179
const lifecycleMirrorIntentRevision int64 = 180
const ProjectionGenerationRevision int64 = 181
const turnSelectionStartRevision int64 = 182
const nativeConversationLogRevision int64 = 183
const interruptConsentRevision int64 = 184
const commandResultsRevision int64 = 185
const closeKindRevision int64 = 186
const windowsSSHTargetRevision int64 = 187
const githubQueryRevision int64 = 188
const decisionCardsRevision int64 = 189
const reviewCheckinCardsRevision int64 = 190
const subagentReportMarksRevision int64 = 191
const agentTextWatermarkRevision int64 = 192
const finishedPinRevision int64 = 193
const sessionNoticeWordsRevision int64 = 194
const sessionFailureFactsRevision int64 = 195
const sessionFailureWordsRevision int64 = 196
const ec2HostReplacementsRevision int64 = 197
const oraclePoolRevision int64 = 198
const phoneEligibleRevision int64 = 199
const acceptedCommandsRevision int64 = phoneEligibleRevision + 1
const harnessScopedChoicesRevision int64 = acceptedCommandsRevision + 1
const startupStepsMetadataIndexRevision int64 = harnessScopedChoicesRevision + 1
const sessionKeepS3Revision int64 = startupStepsMetadataIndexRevision + 1
const descendantInterruptsRevision int64 = sessionKeepS3Revision + 1
const workCompleteRevision int64 = descendantInterruptsRevision + 1
const reviewRunsRevision int64 = workCompleteRevision + 1
const decisionCardQuestionsRevision int64 = reviewRunsRevision + 1
const workCompleteIgnoredRevision int64 = decisionCardQuestionsRevision + 1
const activityFrontierRevision int64 = workCompleteIgnoredRevision + 1
const internalInferenceUsageRevision int64 = activityFrontierRevision + 1
const historyStoreRevision int64 = internalInferenceUsageRevision + 1
const activityLegacyRevision int64 = historyStoreRevision + 1
const activityResponsesRevision int64 = activityLegacyRevision + 1
const toolDetailPendingRevision int64 = activityResponsesRevision + 1
const mirrorManifestRevision int64 = toolDetailPendingRevision + 1
const priorityRedesignRevision int64 = mirrorManifestRevision + 1
const activityDismissedRepliesRevision int64 = priorityRedesignRevision + 1

// Revisions 218 to 220 stay taken. Builds gave each of them to different
// changes, first 218 to a column that was withdrawn, so a store that recorded
// one of them does not show which changes it has.
const ambiguousRevision int64 = activityDismissedRepliesRevision + 3

const quietTurnUsageRevision int64 = ambiguousRevision + 1
const unfinishedTurnsRevision int64 = quietTurnUsageRevision + 1
const parkedSourceRevision int64 = unfinishedTurnsRevision + 1
const elicitationWordsRevision int64 = parkedSourceRevision + 1
const pendingTreeRemovalsRevision int64 = elicitationWordsRevision + 1
const notificationWordsRevision int64 = pendingTreeRemovalsRevision + 1
const ec2TerminatedOperationsRevision int64 = notificationWordsRevision + 1
const adoptedWorkspaceGuessRevision int64 = ec2TerminatedOperationsRevision + 1
const ec2ReplacementFencedRevision int64 = adoptedWorkspaceGuessRevision + 1
const archiveRecoveryFailureRevision int64 = ec2ReplacementFencedRevision + 1
const startupRefusalWordsRevision int64 = archiveRecoveryFailureRevision + 1
const unplacedWorkersIndexRevision int64 = startupRefusalWordsRevision + 1
const projectOriginCredentialsRevision int64 = unplacedWorkersIndexRevision + 1
const moveRefusalRevision int64 = projectOriginCredentialsRevision + 1
const promptHistoryDrawnRevision int64 = moveRefusalRevision + 1
const placementLossRevision int64 = promptHistoryDrawnRevision + 1
const lostPlacementLossRevision int64 = placementLossRevision + 1
const acceptedCommandKindRevision int64 = lostPlacementLossRevision + 1
const harnessTouchRevision int64 = acceptedCommandKindRevision + 1
const mirrorCaptureRevision int64 = harnessTouchRevision + 1
const writerGenerationRevision int64 = mirrorCaptureRevision + 1
const launchedAwsProviderRevision int64 = writerGenerationRevision + 1
const destroyStartedRevision int64 = launchedAwsProviderRevision + 1
const closingCancelRevision int64 = destroyStartedRevision + 1
const unconfirmedResizeRevision int64 = closingCancelRevision + 1
const ec2DestroyRequestsRevision int64 = unconfirmedResizeRevision + 1
const decisionArtifactsRevision int64 = ec2DestroyRequestsRevision + 1
const pendingFormRevision int64 = decisionArtifactsRevision + 1
const finishReportIndexRevision int64 = pendingFormRevision + 1
const rollbackReasonRevision int64 = finishReportIndexRevision + 1
const sourceStateRevision int64 = rollbackReasonRevision + 1
const resumeIntentRevision int64 = sourceStateRevision + 1
const configResultWordsRevision int64 = resumeIntentRevision + 1
const carriedCommandsRevision int64 = configResultWordsRevision + 1
const loginRecoveryMoveRevision int64 = carriedCommandsRevision + 1
const snapshotMachineRevision int64 = loginRecoveryMoveRevision + 1
const createCommandRevision int64 = snapshotMachineRevision + 1
const exportedCreateCommandRevision int64 = createCommandRevision + 1
const schemaVersion int64 = exportedCreateCommandRevision

// closeKindColumnMayBeMissing makes LoadStateWith check for sessions.close_kind
// before reading it: migration fixtures load historical schemas that lack it.
// Only tests set it (Rust's cfg(test) branch).
var closeKindColumnMayBeMissing bool

// StoreSchemaVersion is the schema revision this build reads and writes,
// for migration peers to compare.
const StoreSchemaVersion int64 = schemaVersion

// TestSession is a fully populated stopped session record for tests.
func TestSession(id, bundle string) core.SessionRecord {
	nativeSessionID := "native-1"
	acpSessionTitle := "Agent title"
	lastCheckpointError := "temporary recovery failure"
	return core.SessionRecord{
		WorkspaceID:        core.DefaultWorkspaceID,
		ID:                 id,
		Title:              "test session",
		HarnessKind:        core.HarnessKindCodex,
		LastProfile:        "codex",
		BundleID:           bundle,
		TargetTemplateID:   "local",
		ResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 32 * 1024 * 1024 * 1024},
		AdditionalMounts: []core.AdditionalMount{{
			Source:      "/host/cache",
			Destination: "/mnt/cache",
			Access:      core.MountAccessCow,
		}},
		State: core.SessionStateStopped,
		Target: core.TargetLocatorLocalPodman{
			ContainerID:      "container-1",
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		},
		NativeSessionID:           &nativeSessionID,
		ACPSessionTitle:           &acpSessionTitle,
		CreatedAt:                 "2026-08-12T00:00:00Z",
		UpdatedAt:                 "2026-08-12T01:00:00Z",
		ViewedThroughEventOrdinal: 7,
		LastCheckpointError:       &lastCheckpointError,
		Checkpoint: &core.CheckpointMetadata{
			ArchivePath:   filepath.Join(os.TempDir(), "fixture", "sessions", "test.hel.zip"),
			Sha256:        strings.Repeat("a", 64),
			CreatedAt:     "2026-08-12T01:00:00Z",
			EventFrontier: 6,
		},
	}
}

// IsLocalFailure reports whether err comes from a failed access to this
// process's own store. That says nothing about a session or its worker, nor
// whether a command was sent to one: a submission's delivery stays uncertain
// beside it. A missing row, a stored value that cannot be decoded, a refusal
// and a broken constraint are answers, and an interrupted statement is a
// cancellation.
//
// Any SQLite error counts, so code that opens another program's database
// returns its errors as text.
func IsLocalFailure(err error) bool {
	var carried *LocalFailure
	if errors.As(err, &carried) {
		return true
	}
	var failure *sqlite.Error
	if !errors.As(err, &failure) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// The low byte is the primary code of an extended one.
	switch failure.Code() & 0xff {
	case sqlite3.SQLITE_INTERRUPT, sqlite3.SQLITE_CONSTRAINT:
		return false
	}
	return true
}

// LocalFailure carries what IsLocalFailure found to a reader that gets the
// error only as text.
type LocalFailure struct{ Cause error }

func (e *LocalFailure) Error() string { return e.Cause.Error() }
func (e *LocalFailure) Unwrap() error { return e.Cause }

// databaseMarshalJSON is serde_json::to_vec: core.SerdeJSON, so stored JSON
// also gets serde's nil-collection normalization and minimal string escaping
// (no HTML escapes, no \u2028/\u2029), matching what Rust writes byte for byte.
func databaseMarshalJSON(v any) ([]byte, error) {
	return core.SerdeJSON(v)
}

// databaseCheckFields is the part of serde's derived decoding that
// encoding/json lacks: a missing required member is an error and, with deny
// (serde's deny_unknown_fields), so is a member that is not in known.
func databaseCheckFields(data []byte, deny bool, known, required []string) error {
	members, isObject, err := serdejson.ReadObject(data, func(name string) error {
		if deny && !slices.Contains(known, name) {
			return serdejson.Unknown(name, known)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !isObject {
		_, err := serdejson.Check(data, nil, serdejson.Options{Required: required})
		return err
	}
	return serdejson.CheckMembers(members, nil, serdejson.Options{Required: required})
}
