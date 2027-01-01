// Port of mj-core/src/relay.rs.
//
// Shared relay messages, deterministic state and framing. Durable execution
// lives in mj-worker.
//
// Rust enums that carry data are sealed interfaces here, one struct per
// variant named <Type><Variant>. Each variant writes its own serde-tagged JSON
// (MarshalJSON), and Unmarshal<Type>JSON decodes the tagged form; structs
// holding such a field decode it through that function in their own
// UnmarshalJSON. Rust methods on those enums are free functions named
// <Type><Method> that take the value.

package core

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// InterruptTurnChanged is the notice for an accepted stop whose target
// ended before the worker could act on it.
const InterruptTurnChanged = "The turn changed before it could be stopped. To stop the current turn, try again."

// InterruptPromptTurnChanged is that notice when the prompt that started the
// ended turn is still open, so an interrupt still names it.
const InterruptPromptTurnChanged = "The turn changed before it could be stopped. Wait for the previous prompt to finish, then interrupt again."

// TurnChanged is the worker's refusal of a stop whose target no longer runs.
// Readers decide by the type.
type TurnChanged struct {
	// PromptOpen: the target's prompt has not finished, and the harness runs
	// another turn in the meantime.
	PromptOpen bool
}

func (e TurnChanged) Error() string { return e.Words().English() }

// Words is the refusal for a person.
func (e TurnChanged) Words() l10n.Message {
	if e.PromptOpen {
		return l10n.Msg(InterruptPromptTurnChanged)
	}
	return l10n.Msg(InterruptTurnChanged)
}

// Fixed worker admission outcomes safe to show to a person (Rust's
// `relay::public_refusal` module).
const (
	PublicRefusalQuestionInactive          = "The prose question is no longer active"
	PublicRefusalUncertainSteering         = "Resolve uncertain steering delivery before checkpointing or moving this session"
	PublicRefusalTurnChanged               = "Turn or queue changed; refresh the available controls"
	PublicRefusalCancelPending             = "Cancellation is already pending"
	PublicRefusalSteeringChanged           = "The steering operation changed"
	PublicRefusalWaitOriginalTurn          = "Wait for the original turn to settle before retrying uncertain input"
	PublicRefusalWaitRemovePrompt          = "Wait for steering to settle before removing its prompt"
	PublicRefusalWaitClearQueue            = "Wait for steering to settle before clearing the queue"
	PublicRefusalTurnChangedBeforeDelivery = "Turn or queue changed before control delivery"
)

// IsPublicRefusal is whether message is one of the fixed public refusals,
// the only relay rejections the daemon shows as a refusal.
func IsPublicRefusal(message string) bool {
	switch message {
	case PublicRefusalQuestionInactive,
		PublicRefusalUncertainSteering,
		PublicRefusalTurnChanged,
		PublicRefusalCancelPending,
		PublicRefusalSteeringChanged,
		PublicRefusalWaitOriginalTurn,
		PublicRefusalWaitRemovePrompt,
		PublicRefusalWaitClearQueue,
		PublicRefusalTurnChangedBeforeDelivery:
		return true
	}
	return false
}

// NativeSessionStartupTimeout is the observed harness startup allowance:
// first launches can take minutes. The worker owns expiry; controller request
// waits use the same allowance.
const NativeSessionStartupTimeout = 300 * time.Second

const MaxFrameBytes = 8 * 1024 * 1024

// RelayReplayByteBudget is the serialized bytes of observations allowed in
// one attach response, well under MaxFrameBytes to leave room for the
// envelope.
const RelayReplayByteBudget = 4 * 1024 * 1024

// RelayCommandByteBudget: a single durable command must remain comfortably
// smaller than a relay frame. Commands are repeated in the event journal and
// private dispatch state, so admitting a frame-sized command would make later
// attaches impossible to encode.
const RelayCommandByteBudget = 1024 * 1024

// RelayMailboxByteBudget: pending mailbox contents must fit in one relay frame
// after rendering and JSON framing, so a single hook can claim the full
// mailbox atomically.
const RelayMailboxByteBudget = RelayCommandByteBudget

// RelayMailboxKeyByteBudget is the longest event key the relay accepts.
const RelayMailboxKeyByteBudget = 1024

// RelayEventByteBudget: every event must fit by itself in a replay page.
const RelayEventByteBudget = 2 * 1024 * 1024

// RelayStateByteBudget: the public operational state shares an attach frame
// with a replay page.
const RelayStateByteBudget = 2 * 1024 * 1024

// TerminalJournalOutputBytes is the bytes of terminal output one journal
// entry keeps. The agent read the whole stream over terminal/output; the
// journal copy is for the person reading the transcript, so it keeps the tail
// and stays far below the event budget.
const TerminalJournalOutputBytes = 256 * 1024

// RelayEventEnvelopeReserve is the headroom left for an event's envelope —
// ordinals, digests, timestamp and command id — when clamping an observation
// to RelayEventByteBudget.
const RelayEventEnvelopeReserve = 8 * 1024

// RelayTruncationFloor: clamping never shortens a string below this.
// Identifiers, type tags and paths stay whole; only genuinely large payloads
// are candidates.
const RelayTruncationFloor = 4 * 1024

// RelayRetryIDRetention is the number of completed command IDs and delivered
// mailbox keys retained for lost-ACK retries.
const RelayRetryIDRetention = 512

// Current durable ACP relay protocol. A worker serves only this version.
//
// A controller still connects to a worker that speaks an older version in
// RelayMinProtocolVersion..=this range, so that it can read the session and
// replace the worker with the current build once it is quiet. Until then, a
// request the older worker cannot decode is refused on the controller side.
// Protocol 0 is the retired pre-relay worker protocol.
//
// 30 removed the reviewer's change-analysis request and added per-file line
// counts to a review capture. 31 added delivery status to sub-agent results
// (older completion responses mean delivered) and compare-and-replace for
// project memory trees. 32 added worker-owned sub-agent mutation admission.
// 33 adds durable mailbox events, their leased hook drain/ack requests, and
// parent mailbox messages in the sub-agent request queue. 34 carries
// structured mailbox bodies; controllers keep the old text representation
// when they submit to a protocol-33 worker.
// 35 records rendered elicitation replies in resolution events.
// 36 adds typed peer-message senders, which older workers receive as
// queued turns. 37 records a Claude steer as part of its acknowledged
// PostToolBatch lease, which older controllers cannot project as a turn.
const (
	RelayLegacyMailboxProtocol           uint32 = 33
	RelayStructuredMailboxProtocol       uint32 = 34
	RelaySessionMessageProtocol          uint32 = 36
	RelayClaudeHookSteeringProtocol      uint32 = 37
	RelaySubagentFeedProtocol            uint32 = 38 // 38 replaces delegation-history snapshots with acknowledged queue changes.
	RelaySubagentWaitProtocol            uint32 = 39 // 39 adds explicit, durable parent waits that leave child workers running.
	RelayTurnControlsProtocol            uint32 = 40 // 40 publishes worker-owned controls and binds Apply queued to a queue head.
	RelaySubagentFinishedProtocol        uint32 = 41 // 41 adds structured child reports and always installs mailbox drain hooks.
	RelayReviewAttributionProtocol       uint32 = 42 // 42 says in a review capture why the worker could not tell the turn's commits from other history, which a protocol-41 controller cannot decode.
	RelayPushReviewProtocol              uint32 = 43 // 43 adds push-scoped review capture, reviewed-tree recording and verdict mailboxes.
	RelayCompressedProjectMemoryProtocol uint32 = 44 // 44 compresses project-memory trees with gzip, retaining plain-tree decoding.
	RelayOperatorAwayProtocol            uint32 = 45 // 45 adds operator-away mode: SetOperatorAway and the OperatorAway mailbox body.
	RelayAwsCredentialsProtocol          uint32 = 46 // 46 adds connection-only AWS credential provisioning and renewal.
	RelaySlopcopLoginProtocol            uint32 = 47 // 47 adds connection-only sync of the host's slopcop login.
	RelayDismissQuestionProtocol         uint32 = 48 // 48 adds durable dismissal of an inferred question for an exact completed turn.
	RelayWorktreeReviewProtocol          uint32 = 49 // 49 adds repository-scoped review capture for linked worktrees.
	RelayMergedReviewWarningProtocol     uint32 = 50 // 50 carries a warning when merged-work review is skipped on old Git.
	// Settlements identify autonomous turns and their stop reasons.
	RelayAutonomousTurnOutcomeProtocol uint32 = 51
	// 52 adds RecordOverridden and SetReviewBase: an override that allows a
	// push without moving the review base, and an explicit move of that base.
	RelayReviewBaseProtocol uint32 = 52
	// 53 removes per-turn capture and baseline advancement; push review remains.
	RelayTurnCaptureRemovedProtocol uint32 = 53
	// 54 renders a child report that is not a finish (a message to a working
	// child failed) under its own heading, and says when a child whose turn
	// failed can still take a message. Older workers get the report as text.
	RelaySubagentReportStateProtocol uint32 = 54
	// 55 adds RemoveAwsCredentials and AwsCredentialsScope, and a scope on
	// InstallAwsCredentials: the controller withdraws a session's AWS
	// credentials when the profile requires role-scoped credentials and none
	// can be issued, and recognises credentials it issued from what the
	// worker recorded. The scope reply also names the AWS profile the session
	// was staged with, which the controller keeps using for the session's life.
	RelayAwsCredentialsRemovalProtocol uint32 = 55
	// 56 adds the observed facts of a sub-agent's finished turn (its processes
	// and working tree, captured by its worker before the outcome is
	// published) to the prompt outcome record, and the finish-report facts
	// that carry them. Older readers ignore the field; older workers get the
	// report as text.
	RelayFinishFactsProtocol uint32 = 56
	// 57 lets an attach name the digest of the operational state the
	// controller already holds. The worker then answers
	// AttachedWithKnownState instead of sending an identical state again, and
	// Attached carries the digest of the state it does send. Older workers
	// reject the unknown field, so controllers send it only to workers that
	// negotiated 57.
	RelayStateDigestProtocol uint32 = 57
	// 58 adds WaitForChange: the worker holds the request until its events,
	// its operational state, or this connection's sub-agent queue differ from
	// what the controller names, so the controller syncs on change instead of
	// on a timer.
	RelayChangeWaitProtocol uint32 = 58
	// 59 adds paged, connection-only project-memory snapshot and replacement
	// transfers so complete trees need not fit in one relay frame.
	RelayProjectMemoryTransferProtocol uint32 = 59
	// 60 makes ReserveIdle treat a saved goal as intent, while still refusing
	// running goals, turns, and other work. Older workers need an
	// observed-idle checkpoint barrier to bootstrap their replacement without
	// changing goals.
	RelayIdleGoalIntentProtocol uint32 = 60
	// 61 journals single-attempt handback checks and parent assignment evidence.
	RelayHandbackCheckProtocol uint32 = 61
	// Additive typed GLiDE completed-turn assessment; old readers retain stored action.
	RelayGlideTurnProtocol uint32 = 62
	// Optional assessment attention hint, independent of scheduling action.
	RelayAttentionProtocol uint32 = 63
	// Worker-owned unanswered prose requests.
	RelayOpenRequestProtocol uint32 = 64
	// Structured lifecycle notices for sessions following a pull request.
	RelayFollowedLifecycleProtocol uint32 = 65
	// 66 gives harness startup expiry to the worker. Older workers require the
	// daemon's legacy deadline; workers at this version have exactly one owner.
	RelayWorkerStartupDeadlineProtocol uint32 = 66
	// 67 lets a worker publish whether a finished child turn's work processes
	// are still alive (work_liveness) and adds HoldFollowUp and the process
	// list on HandbackReminder. Older workers publish no liveness, so the
	// daemon neither holds nor delays the park of their children.
	RelayWorkLivenessProtocol uint32 = 67
	// 68 carries a managed child's work facts on the settlement of a turn the
	// harness started on its own, and sets work_liveness from them as it does
	// for a prompted turn. The settlement's bytes change, so an older reader
	// would fail the event's digest.
	RelayHarnessTurnFactsProtocol uint32 = 68
	// The worker publishes the fingerprint of its held harness login.
	RelayHeldLoginProtocol uint32 = 69
	// The worker publishes the failed login it still owes a retry for
	// (authentication_retry_intent), separate from whether it can submit now.
	// It no longer sets authentication_retry_waiting.
	RelayAuthenticationRetryIntentProtocol uint32 = 70
	// 71 reports the notification stack and accepts exact Clear and read pruning.
	RelayNotificationStackProtocol uint32 = 71
	// 72 atomically transfers an interrupted prompt into restart recovery. The
	// continuation ID is digest-covered, so older readers must not consume it.
	RelayRestartRecoveryProtocol uint32 = 72
	// Operation-owned command retention and acknowledgement-only journal GC.
	RelayCommandRetentionProtocol uint32 = 73
	// 74 reserves the next quiescent boundary for cancellable adoption cuts.
	RelayLiveBaselineProtocol uint32 = 74
	// 75 reports the mail the relay holds at a ready checkpoint cut.
	RelayCheckpointMailboxProtocol uint32 = 75
	// 76 names the tool call in permission forms, which older readers reject.
	RelayPermissionToolCallProtocol uint32 = 76
	// 77 adds ReviewerRequestResolveRepositories, which names the repository
	// roots a path selects without capturing anything. A session's worker at
	// this version or newer also takes part in concurrent reviews: the review
	// host lets a session open several reviews of disjoint repositories only
	// when it can resolve a path to a root with no side effect.
	RelayConcurrentReviewProtocol uint32 = 77
	// 78 supports CheckpointRepositoryCapture OriginDeltaRaw for raw Git
	// checkouts.
	RelayRawOriginDeltaProtocol uint32 = 78
	// 79 supports CheckpointRepositoryCapture OriginDeltaCutoff for
	// history-cutoff sessions.
	RelayCutoffOriginDeltaProtocol uint32 = 79
	// 80 reports the worker's native-session-use evidence at a ready
	// checkpoint cut.
	RelayNativeUseEvidenceProtocol uint32 = 80
	// 81 supports same-target in-place moves: store_id-bound durable
	// dispatch holds, SubmitFront, and harness-only launch-configuration
	// restarts.
	RelayInPlaceMoveProtocol uint32 = 81
	// 82 adds connection-only guardian review requests.
	RelayGuardianReviewProtocol uint32 = 82
	// 83 includes optional repository instructions in guardian review
	// requests.
	RelayGuardianProjectInstructionsProtocol uint32 = 83
	// 84 adds worker-local Antigravity Stop-hook observations
	// (RelayRequestAntigravityStop).
	RelayAntigravityStopHookProtocol uint32 = 84
	// 85 carried ReadCheckpointQueuedPrompt in 6f084d479, withdrawn before
	// any release: a checkpoint reads a queued wake with ReadQueuedCommand
	// instead. The version stays at 85 so it never goes back down, but no
	// request is gated on it; the next capability takes 86, never 85.
	RelayRetiredCheckpointQueuedPromptProtocol uint32 = 85
	// 86 adds exact targets for worker-published interruption.
	RelayCancelTurnTargetProtocol uint32 = 86
	// 87 includes trusted user inputs, prior reviews, and retry context in
	// guardian requests.
	RelayGuardianContextAlignmentProtocol uint32 = 87
	// 88 records typed manual permission decisions in Guardian inputs and
	// relay events.
	RelayGuardianPermissionDecisionProtocol uint32 = 88
	// 89 includes verified delegated parent instructions in guardian
	// requests.
	RelayGuardianParentInstructionsProtocol uint32 = 89
	// 90 adds file attachment transfers and prompt references.
	RelayFileAttachmentProtocol      uint32 = 90
	RelayStagedInPlaceReloadProtocol uint32 = 91
	// 92 adds the unified `search_history` history query.
	RelaySearchHistoryProtocol uint32 = 92
	// 93 preserves retired copied logins and obeys planned native-session
	// identity.
	RelayRetiredLoginAndContinuityProtocol uint32 = 93
	// 94 adds read_session backward paging (tail/before),
	// max_message_chars, "self", and role="dialogue".
	RelayReadSessionV2Protocol uint32 = 94
	// The cut-checked checkpoint native-use reply also carries pending prompt
	// context.
	RelayCheckpointPromptContextProtocol uint32 = 95
	// 96 pages retained quota and steered input at a checkpoint cut.
	RelayCheckpointQuotaInputProtocol uint32 = 96
	// 97 pages the whole checkpoint mailbox, queued wake prompts included,
	// from one serialization of the cut.
	RelayCheckpointMailboxPagesProtocol uint32 = 97
	// 98 installs the project-memory seed in the worker on launch and
	// reload.
	RelayProjectMemorySeedProtocol uint32 = 98
	// 99 adds interruption-safe project-memory snapshots and delivery.
	RelayProjectMemoryTurnSyncProtocol uint32 = 99
	// RelayParticipantCommentProtocol: structured comment/review/review-comment
	// notices for non-creator watched items.
	RelayParticipantCommentProtocol uint32 = 100
	RelayColocatedP2PProtocol       uint32 = 101
	// RelayHeldQuotaRetryProtocol: 102 admits ordinal child quota retries
	// ahead of held Move input and atomically withdraws queued retries when
	// their turn is handed back.
	RelayHeldQuotaRetryProtocol uint32 = 102
	// RelayCheckpointUncertainSteeringProtocol: checkpoint requests can
	// preserve uncertain steering at the cut.
	RelayCheckpointUncertainSteeringProtocol uint32 = 103
	// RelayLiveSyncProtocol: live checkpoint sync requests and reports.
	RelayLiveSyncProtocol              uint32 = 104
	RelaySyncReportDirectoriesProtocol uint32 = 105
	// RelayManagedWorktreeSyncProtocol: SyncRepository.managed enables
	// in-place external linked worktree capture (#1762).
	RelayManagedWorktreeSyncProtocol uint32 = RelayAtomicSuspendProtocol
	RelayAtomicSuspendProtocol       uint32 = 106
	RelayCutCheckedQuiesceProtocol   uint32 = 107
	// RelayStackedReviewProtocol: stacked push-review bases and scoped
	// review receipts.
	RelayStackedReviewProtocol        uint32 = 108
	RelayPeerDeliveryEvidenceProtocol uint32 = 109
	// RelayGithubQueryMatchProtocol: 110 adds the `GithubQueryMatch` mailbox
	// body. Older workers get the match as text rendered by the daemon.
	RelayGithubQueryMatchProtocol uint32 = 110
	// RelayProjectMemoryDeltaProtocol: 111 syncs project-memory turns by
	// per-file digest manifests and only the file contents a merge reads,
	// instead of whole trees.
	RelayProjectMemoryDeltaProtocol    uint32 = 111
	RelayOperatorAwayOpenCardsProtocol uint32 = 112
	// RelayReviewLandingProtocol: a review capture carries the head commit of
	// each review chain the controller tracks, and reports the roots whose
	// reviewed commit has landed on the remote default branch so the next
	// review resets those chains and their declined findings.
	RelayReviewLandingProtocol uint32 = 113
	// RelaySyncRepositoryBorrowedProtocol: SyncRepository.borrowed carries
	// the daemon's owns-environment decision per repository (#1873).
	RelaySyncRepositoryBorrowedProtocol uint32 = 114
	// RelaySessionTerminalProtocol: the worker hosts the session terminal, a
	// shell a viewer holds open in the session's working directory.
	RelaySessionTerminalProtocol uint32 = 115
	// RelayReviewCheckinCardProtocol adds the card check-in target; older workers receive daemon-rendered verdict text.
	RelayReviewCheckinCardProtocol uint32 = 116
	// RelayRetireFinishedKeysProtocol pins finish report keys until durable settlement.
	RelayRetireFinishedKeysProtocol uint32 = 117
	// RelayNoticeWordsProtocol: 118 lets a recorded notice carry its words (the
	// English format and arguments) beside its text, so each reader words the
	// conversation line in its own language. Older workers are sent the text
	// alone.
	RelayNoticeWordsProtocol  uint32 = 118
	RelayCrashReportsProtocol uint32 = 119
	RelayKeepS3Protocol       uint32 = 120
	// Idle Suspend uses cut-checked quiescence and honors the accepted holder policy.
	RelaySkipCheckoutHoldersProtocol uint32 = 121
	// Override capture reads committed trees even with tracked edits.
	RelayOverrideTreesProtocol uint32 = 122
	// RelaySessionTerminalInputProtocol carries a viewer attachment identity
	// and sequence on terminal writes so a retried write is applied once.
	RelaySessionTerminalInputProtocol uint32 = 123
	RelayHistoryV3Protocol            uint32 = 124
	// The worker checks activity before an uninterrupted Move stops or reloads it.
	RelayIdleMoveProtocol uint32 = 125
	// Canonical history coordinates and separate listing and summary queries.
	RelayHistoryV4Protocol uint32 = 126
	// A handback-enabled child can consult Oracle without spawning workers.
	RelayChildOracleProtocol uint32 = 127
	RelayLastReplyIDProtocol uint32 = 128
	// RelayIdleParkProtocol: ReserveIdle takes park terms. The worker then
	// also looks at its processes and at whether its agent waits for
	// anything (ParkInquiry), and a refusal says why. The same worker takes
	// RelayCommandParkQuestion.
	RelayIdleParkProtocol uint32 = 130
	// RelayOperationEditsProtocol: a live sync keeps the uncommitted changes to
	// tracked files of a checkout with a Git operation in progress.
	RelayOperationEditsProtocol uint32 = 131
	// RelayParkCommitProtocol: request_quiesce with Park is the last step of
	// every park. The worker refuses it because work arrived, or accepts no
	// new work from then on. An older worker is stopped without being asked.
	RelayParkCommitProtocol uint32 = 132
	// RelayMergeAutostashProtocol: a live sync keeps edits Git set aside for
	// `git merge --squash --autostash` (#2695).
	RelayMergeAutostashProtocol uint32 = 133
	// RelayWorkerLogReportsProtocol adds probes, pages and acknowledgements for worker errors.
	RelayWorkerLogReportsProtocol uint32 = 134
	// A bulk connection can report work completed before its final sync reply.
	RelayLiveSyncProgressProtocol uint32 = 135
	// RelayUnrequestedProcessCheckProtocol adds atomic process checks for
	// unrequested reservations and conditional background task stops.
	RelayUnrequestedProcessCheckProtocol uint32 = 136
	// 137 adds the login_recovery Move purpose: an in-place Move that carries
	// the worker's owed authentication retry to another profile.
	RelayLoginRecoveryMoveProtocol uint32 = 137
	// 138 names a Codex ChatGPT login by its access token in held_login_fingerprint.
	RelayCodexTokenIdentityProtocol uint32 = 138
	// From 139 a Codex worker owes a retry after an authentication failure.
	RelayCodexLoginRetryProtocol uint32 = 139
	RelayProtocolVersion                = RelayCodexLoginRetryProtocol
	// Connection-only worker CPU measurements.
	RelayCpuUsageProtocol uint32 = 29

	RelayMinProtocolVersion uint32 = 1
	// The first protocol whose workers read a gzip-compressed skills archive
	// (HELSKIL2). A controller sends an older worker the uncompressed
	// HELSKIL1 format, collected with that format's raw-size limits.
	RelayGzipSkillsProtocol uint32 = 23
	// The first protocol whose workers support conditional whole-tree
	// replacement of session project memory, including deletion of omitted
	// files.
	RelayProjectMemoryReplaceProtocol uint32 = 31
	// Completion replies at this version distinguish a live caller from a late result.
	RelaySubagentDeliveryProtocol uint32 = 31
)

// RelayEventGenesisDigest is the digest for the empty relay event prefix
// (ordinal zero).
const RelayEventGenesisDigest = EventFrontierGenesisDigest

// RelayEventDigestDomain is the domain separator for a v1 (chained) relay
// event digest. v1 records fold previous_digest into the hash, forming a
// linked chain.
var RelayEventDigestDomain = []byte("hel-relay-event-v1\x00")

// RelayEventDigestDomainV2 is the domain separator for a v2 (self-describing)
// relay event digest. v2 records carry no previous_digest; the digest depends
// only on the record's own content, so a corrupt record can never invalidate
// its neighbours.
var RelayEventDigestDomainV2 = []byte("hel-relay-event-v2\x00")

// RelayStateVersion: snapshots at or below this schema are readable; a newer
// schema is rejected. A v1 snapshot is upgraded in place to the current
// schema on open (its stored frontier digests stay valid, since each is
// recomputed with the formula that matches the record's format).
//
// Revision 15 is breaking: unified assessment state and events must not be lost by an older writer.
// Revision 16 is breaking: mailbox state and journal events must not be lost by an older writer.
// Revision 17 is breaking: revision-16 readers require mailbox text fields and cannot preserve structured bodies.
// Revision 18 is breaking: revision-17 readers cannot preserve session-message sender bodies.
// Revision 19 is breaking: revision-18 readers cannot replay a hook lease carrying a Claude steer.
// Revision 20 is breaking: terminal receipts no longer carry execution payloads.
// Revision 21 is breaking: older readers cannot preserve DismissQuestion commands.
// Revision 22 is breaking: older writers cannot preserve handback check admission.
// Revision 23 is breaking: older writers lose requests and the person-input frontier,
// and cannot replay child ownership or question-target observations.
// Revision 24 is breaking: open turns own their autonomous fact; older readers reject the new field.
// Revision 25 is breaking: older readers reject it. Upgrading seeds withdrawn_ordinal from the legacy flag.
// Revision 26 is breaking: an older writer drops set_aside_through, so a dismissed ask would count again.
// Revision 27 is breaking: older writers cannot preserve notification entries or replay their commands.
// Revision 28 is breaking: older writers lose command pins and native-use evidence.
// Revision 29 is breaking: older writers drop an active in-place move dispatch hold.
// Revision 30 is breaking: the dispatch is the only stored live command payload.
// Revision 31 is breaking: older readers cannot replay CancelTurnTarget commands.
// Revision 32 is breaking: older readers cannot preserve delegated authorization
// or replay a PostToolUse lease that claims the non-parent partition.
// Revision 33 is breaking: older readers reject `accepted_launch`, and older
// writers would drop it, so a later start could restore another harness's
// model.
// Revision 34 is breaking: older workers cannot preserve quota-interrupted or
// injected steer input.
// Revision 35 is breaking: older workers discard local peer reporting state.
// Revision 36 is breaking: older readers reject direct hook deliveries with steering.
const RelayStateVersion uint32 = 36

// RelayStateFile is the relay snapshot inside a worker root. Teardown and
// restore name it from here rather than repeating the literal.
const RelayStateFile = "relay-state.json"

// RelayJournalDir is the relay's durable event journal inside a worker root.
const RelayJournalDir = "relay-journal"

// RestoredRelaySeedFile is the seed a checkpoint restore leaves in a worker
// root for the relay that opens next. It carries only what a fresh relay
// cannot derive on its own.
const RestoredRelaySeedFile = "relay-seed.json"

// The SQLite relay and its possible transaction sidecars.
const (
	RelayDBFile        = "relay.db"
	RelayDBWALFile     = "relay.db-wal"
	RelayDBSHMFile     = "relay.db-shm"
	RelayDBJournalFile = "relay.db-journal"
)

// RelayRootDurableArtifacts are the durable relay files, excluding the seed,
// which may be replaced on restore.
var RelayRootDurableArtifacts = []string{
	RelayStateFile,
	RelayJournalDir,
	RelayDBFile,
	RelayDBWALFile,
	RelayDBSHMFile,
	RelayDBJournalFile,
}

// RelayRootArtifacts are all relay-owned root artifacts, including the
// restore seed.
var RelayRootArtifacts = []string{
	RelayStateFile,
	RelayJournalDir,
	RestoredRelaySeedFile,
	RelayDBFile,
	RelayDBWALFile,
	RelayDBSHMFile,
	RelayDBJournalFile,
}

// WorkerPIDFile is the file in which a running worker daemon records its own
// PID, inside its worker root. Session teardown reads it to stop that daemon
// before the root it writes to is removed.
const WorkerPIDFile = "worker.pid"

// Only fenced workers write these distinct evidence files.
const FencedWorkerStartupFile = "worker-fenced-startup.json"
const FencedWorkerExitFile = "worker-fenced-exit.json"

// WorkerStartupFile is the file in which a starting worker daemon records the
// step it is on, inside its worker root. It exists from the first moment of
// the process, before the control socket, so a controller waiting for that
// socket can tell a worker that is still making progress from one that died
// without a word.
const WorkerStartupFile = "worker-startup.json"

// WorkerStartupStepLoginEnvironment is the startup step a worker records
// while it reads the account's login-shell environment. That probe carries
// its own deadline (harnessinstall.LoginEnvironmentProbeTimeout), so the
// controller watching a starting worker defers to the probe's deadline for
// this step instead of applying its stall detection to it.
const WorkerStartupStepLoginEnvironment = "login-environment"

// WorkerExitFile is the file a dying worker daemon writes with the reason it
// stopped.
const WorkerExitFile = "worker-exit.json"

// WorkerHarnessStartupFailure is a startup failure before this worker first
// recorded a configured session.
type WorkerHarnessStartupFailure struct {
	Message string                           `json:"message"`
	Kind    *WorkerHarnessStartupFailureKind `json:"kind,omitempty"`
	// Absent on older workers and when only a diagnostic was recorded.
	NoSpace *bool `json:"no_space,omitempty"`
}

// WorkingDirectoryUnavailable is a permanent verdict. The same startup
// step can time out or fail transiently without this marker.
func (f *WorkerHarnessStartupFailure) WorkingDirectoryUnavailable() bool {
	return f != nil && f.Kind != nil && *f.Kind == WorkerHarnessStartupFailureKindWorkingDirectoryUnavailable
}

// IsNoSpace uses the worker's verdict before consulting a legacy message.
func (f WorkerHarnessStartupFailure) IsNoSpace() bool {
	if f.NoSpace != nil {
		return *f.NoSpace
	}
	return ReportsNoSpace(f.Message)
}

type WorkerHarnessStartupFailureKind string

const WorkerHarnessStartupFailureKindWorkingDirectoryUnavailable WorkerHarnessStartupFailureKind = "working_directory_unavailable"

// UnmarshalJSON accepts only the snake_case variants, as serde's derived
// Deserialize does.
func (k *WorkerHarnessStartupFailureKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	if kind := WorkerHarnessStartupFailureKind(text); kind == WorkerHarnessStartupFailureKindWorkingDirectoryUnavailable {
		*k = kind
		return nil
	}
	return transcriptUnknownVariant(text, string(WorkerHarnessStartupFailureKindWorkingDirectoryUnavailable))
}

func (f WorkerHarnessStartupFailure) Error() string { return f.Message }

// ReviewUntrackedFile is the file in which a worker records which untracked
// paths each repository held when its review baseline was taken, so a restart
// measures new files against the same point the baseline belongs to.
const ReviewUntrackedFile = "review-untracked.json"

const RelayActiveSegment = "active.jsonl"

const RelaySegmentByteLimit uint64 = 1024 * 1024

// RelaySnapshotLagByteLimit is the journal bytes a restart may have to replay
// before the snapshot is rewritten. Transcript observations are reconstructed
// by that replay, so they are journaled without their own snapshot write
// until this much has accumulated.
const RelaySnapshotLagByteLimit = 1024 * 1024

const RelayHotEventCapacity = 32

const RelayReplayCursorCapacity = 32

const NativeSessionIdentityFile = "native-session.json"

// HiddenPromptContextURI is the URI of the embedded resource that carries
// controller-only context to a bridge that receives it that way (Codex).
// codex-acp gives the model such a block as
// `{uri}\n<context ref="{uri}">\n{text}\n</context>`, and Codex keeps that
// text in its own history of the prompt.
const HiddenPromptContextURI = "mj://prompt-context"

// HiddenPromptContextBlock embeds context separately from user text.
func HiddenPromptContextBlock(text string) schema.ContentBlock {
	return schema.ContentBlock{
		Kind: schema.ContentBlockKindResource,
		Resource: &schema.EmbeddedResource{
			Resource: schema.EmbeddedResourceResource{
				TextResourceContents: &schema.TextResourceContents{Text: text, URI: HiddenPromptContextURI},
			},
		},
	}
}

// StripHiddenPromptContext removes controller-only context that an ACP
// harness copied into a user-facing prompt or title. Hidden context is
// prepended as reserved XML-like blocks, mailbox events among them, or as
// codex-acp's wrapping of the HiddenPromptContextURI resource; an
// unterminated reserved block is treated as a truncated hidden value, not as
// text safe to display.
func StripHiddenPromptContext(text string) string {
	for {
		text = strings.TrimLeftFunc(text, unicode.IsSpace)
		if afterURI, ok := strings.CutPrefix(text, HiddenPromptContextURI); ok {
			if rest, ok := afterHiddenContextResource(afterURI); ok {
				text = rest
				continue
			}
			return text
		}
		afterOpen, ok := strings.CutPrefix(text, "<")
		if !ok {
			return text
		}
		openEnd := strings.IndexByte(afterOpen, '>')
		if openEnd < 0 {
			if reservedHiddenContextPrefix(afterOpen) {
				return ""
			}
			return text
		}
		tag := afterOpen[:openEnd]
		if !reservedHiddenContextTag(tag) {
			return text
		}
		closeTag := "</" + tag + ">"
		afterOpen = afterOpen[openEnd+1:]
		closeStart := strings.LastIndex(afterOpen, closeTag)
		if closeStart < 0 {
			return ""
		}
		text = afterOpen[closeStart+len(closeTag):]
	}
}

// afterHiddenContextResource is what follows codex-acp's wrapping of the
// hidden context resource, given the text after its leading URI: empty when
// the wrapping is cut short, and false when the URI does not open one.
func afterHiddenContextResource(text string) (string, bool) {
	const closeTag = "</context>"
	open := `<context ref="` + HiddenPromptContextURI + `">`
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	inner, ok := strings.CutPrefix(text, open)
	if !ok {
		return "", strings.HasPrefix(open, text)
	}
	// The context is a run of reserved blocks (project memory, shell
	// results), or a plain hand-off, so the wrapping closes after the reserved
	// blocks or at the first close tag of the hand-off.
	inner = StripHiddenPromptContext(inner)
	if index := strings.Index(inner, closeTag); index >= 0 {
		return inner[index+len(closeTag):], true
	}
	return "", true
}

func reservedHiddenContextPrefix(text string) bool {
	return strings.HasPrefix(text, "hel-") ||
		strings.HasPrefix(text, "mj-") ||
		strings.HasPrefix(text, "user_shell_command") ||
		strings.HasPrefix(text, UntrustedMailboxEventsTag)
}

func reservedHiddenContextTag(tag string) bool {
	if strings.HasPrefix(tag, "hel-") || strings.HasPrefix(tag, "mj-") {
		reserved := true
		for i := 0; i < len(tag); i++ {
			b := tag[i]
			if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
				reserved = false
				break
			}
		}
		if reserved {
			return true
		}
	}
	return tag == "user_shell_command" || tag == UntrustedMailboxEventsTag
}

// AcpActivityClock is the process-local clock for inbound ACP traffic. It
// deliberately stays out of the durable relay journal: this is render timing,
// not recoverable session history. Copies share one clock, as Rust's Arc did.
type AcpActivityClock struct {
	millis *atomic.Int64
}

// NewAcpActivityClock returns a clock that has not yet seen ACP traffic.
func NewAcpActivityClock() AcpActivityClock {
	return AcpActivityClock{millis: new(atomic.Int64)}
}

func (c AcpActivityClock) Mark() { c.millis.Store(EpochMillis()) }

// LastAtMs is the last time ACP traffic arrived, if any did.
func (c AcpActivityClock) LastAtMs() (int64, bool) {
	value := c.millis.Load()
	return value, value > 0
}

// RestoredRelaySeed is what a restored relay needs from the checkpoint it
// continues.
//
// A restore used to leave the whole canonical session here, but the relay
// only ever read three fields from it. On a large session the unread
// transcript was tens of megabytes written on the target and parsed again at
// worker start. Unknown fields are refused (serde deny_unknown_fields).
type RestoredRelaySeed struct {
	UncertainSteering *CanonicalUncertainSteering `json:"uncertain_steering,omitempty"`
	// Ignored. Archives written by protocol 26 workers carried a command
	// receipt ledger here; it is accepted so those archives still restore.
	CommandLedger json.RawMessage `json:"command_ledger,omitempty"`
	// Versioned worker assessment state, validated by assessment Checkpoint.
	AssessmentState json.RawMessage `json:"assessment_state,omitempty"`
	// Worker-owned state outside the bounded assessment record.
	NotificationStack   *NotificationStack `json:"notification_stack,omitempty"`
	EventFrontier       uint64             `json:"event_frontier"`
	EventFrontierDigest string             `json:"event_frontier_digest"`
	// Commands the archived session still had queued, already filtered by the
	// restore spec's queue disposition.
	QueuedPrompts []CanonicalQueuedPrompt `json:"queued_prompts"`
	// The model and effort the archived session had accepted, when the
	// restore continues its native conversation. The restored worker pins
	// them on its first bridge start, as it does after any restart, so a
	// resume keeps the session's model instead of the harness default.
	AcceptedConfig map[string]string `json:"accepted_config,omitempty"`
	// The archived conversation shows that the native session this restore
	// continues never received a prompt, so its harness wrote no history for
	// it. The restored worker may then replace that session when the
	// harness cannot find it, exactly as it may for a session its own journal
	// opened and never used. Seeds from older releases omit the field, which
	// reads as false: the imported identity counts as used.
	NativeSessionUnused bool `json:"native_session_unused,omitempty"`
	// The archived worker's mail, already selected by the restore spec's
	// queue policy: pending events are absent when the controller admits
	// them after readiness, and claimed prompt mail is absent when the queue
	// is dropped. Seeds from older releases omit it.
	Mailbox *CanonicalMailbox `json:"mailbox,omitempty"`
	// Worker-owned proof of whether the archived native session was used.
	// Preserves Unknown vs Used vs Unused across suspend/resume. Seeds from
	// older releases omit it.
	NativeUseEvidence *NativeSessionUseEvidence `json:"native_use_evidence,omitempty"`
	// Context awaiting the first prompt, whether or not native history
	// continues.
	PendingPromptContext *string `json:"pending_prompt_context,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does.
func (s *RestoredRelaySeed) UnmarshalJSON(data []byte) error {
	type plain RestoredRelaySeed
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(s))
}

// MarshalJSON writes absent queued prompts as [], as serde writes the Vec;
// a Rust worker refuses a null queue.
func (s RestoredRelaySeed) MarshalJSON() ([]byte, error) {
	type plain RestoredRelaySeed
	v := plain(s)
	if v.QueuedPrompts == nil {
		v.QueuedPrompts = []CanonicalQueuedPrompt{}
	}
	return transcriptMarshal(v)
}

// Validate applies the same frontier checks a canonical session snapshot
// carries, so a malformed seed is refused before it can become relay state.
func (s *RestoredRelaySeed) Validate() error {
	if steering := s.UncertainSteering; steering != nil {
		if !slices.ContainsFunc(s.QueuedPrompts, func(p CanonicalQueuedPrompt) bool {
			return p.CommandID == steering.QueuedPromptID && p.Kind.IsPrompt()
		}) {
			return errors.New("uncertain steering prompt is not in the restored queue")
		}
	}
	if s.NotificationStack != nil {
		if err := s.NotificationStack.validateAt(s.EventFrontier); err != nil {
			return err
		}
	}
	if len(s.AssessmentState) > 0 && string(s.AssessmentState) != "null" {
		// jsonvalue keeps integers exact, as serde_json::Value does; a
		// float64 round trip re-encodes them as "N.0", which the checkpoint's
		// integer fields refuse.
		value, err := jsonvalue.Parse(s.AssessmentState)
		if err != nil {
			return err
		}
		if _, err := CheckpointDecode(value); err != nil {
			return err
		}
	}
	if s.Mailbox != nil {
		if err := s.Mailbox.Validate(); err != nil {
			return err
		}
	}
	if s.NativeUseEvidence != nil {
		if err := ValidateNativeUseEvidence(s.NativeUseEvidence, s.EventFrontier); err != nil {
			return err
		}
	}
	if err := ValidateRelayDigest(s.EventFrontierDigest, "restored relay event frontier digest"); err != nil {
		return err
	}
	if (s.EventFrontier == 0) != (s.EventFrontierDigest == RelayEventGenesisDigest) {
		return errors.New("restored relay event frontier and genesis digest disagree")
	}
	return nil
}

func RestoredRelaySeedPath(relayRoot string) string {
	return filepath.Join(relayRoot, RestoredRelaySeedFile)
}

func ClearNativeSessionIdentity(root string) error {
	path := filepath.Join(root, NativeSessionIdentityFile)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return SyncDirectory(root)
}

// NewCommandID generates a command identifier with a caller supplied
// namespace: prefix, a dash, and 32 random hex digits.
func NewCommandID(prefix string) (string, error) {
	if strings.TrimSpace(prefix) == "" {
		return "", errors.New("command ID prefix is required")
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate command ID: %w", err)
	}
	return prefix + "-" + LowerHex(random), nil
}

// --- serde enum encoding shared by the relay modules ---

// relayMarshalJSON encodes v as serde_json does (SerdeJSON). Relay digests
// hash these bytes, and the Rust side recomputes them from serde's encoding,
// so they must match it byte for byte.
func relayMarshalJSON(v any) ([]byte, error) {
	return SerdeJSON(v)
}

// SerdeJSON encodes v as serde_json::to_vec does, for every format a Rust
// build reads or hashes: no trailing newline, collections as
// SerdeCollections writes them, and strings with serde_json's minimal
// escaping. encoding/json escapes U+2028 and U+2029 in every string, and a
// type whose MarshalJSON calls json.Marshal escapes <, > and &; serde_json
// escapes only the quote, the backslash and control characters. The options
// below write each string that way, raw JSON included, and leave numbers,
// member order and everything else as encoding/json writes it.
//
// A type that nests other values should implement MarshalJSONTo rather than
// MarshalJSON: encoding/json scans what MarshalJSON returns again at every
// level above it, and scans nothing that MarshalJSONTo writes.
func SerdeJSON(v any) ([]byte, error) {
	return jsonv2.Marshal(SerdeCollections(v), json.DefaultOptionsV1(),
		jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false), jsontext.PreserveRawStrings(false))
}

type countingWriter int

func (w *countingWriter) Write(p []byte) (int, error) {
	*w += countingWriter(len(p))
	return len(p), nil
}

// SerdeJSONSize counts SerdeJSON bytes without retaining the output.
func SerdeJSONSize(v any) (int, error) {
	var w countingWriter
	err := jsonv2.MarshalWrite(&w, SerdeCollections(v), json.DefaultOptionsV1(),
		jsontext.EscapeForHTML(false), jsontext.EscapeForJS(false), jsontext.PreserveRawStrings(false))
	return int(w), err
}

// SerdeStringLiteralError is why serde_json refuses to decode the JSON
// string literal raw (quotes included) as a Rust String, where
// encoding/json accepts it: invalid UTF-8, or a \u escape naming an unpaired
// UTF-16 surrogate. encoding/json replaces both with U+FFFD. It is nil when
// serde accepts the string, and for anything that is not a string literal,
// which the caller's own decoding reports. serde_json only skips an ignored
// string, so call this only for strings serde decodes: values, and member
// names of structs.
func SerdeStringLiteralError(raw []byte) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil
	}
	body := raw[1 : len(raw)-1]
	if !utf8.Valid(body) {
		return errors.New("invalid unicode code point")
	}
	hex := func(at int) (uint32, bool) {
		if at+4 > len(body) {
			return 0, false
		}
		var value uint32
		for _, digit := range body[at : at+4] {
			switch {
			case digit >= '0' && digit <= '9':
				value = value<<4 | uint32(digit-'0')
			case digit >= 'a' && digit <= 'f':
				value = value<<4 | uint32(digit-'a'+10)
			case digit >= 'A' && digit <= 'F':
				value = value<<4 | uint32(digit-'A'+10)
			default:
				return 0, false
			}
		}
		return value, true
	}
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		i++
		if i >= len(body) || body[i] != 'u' {
			continue
		}
		code, ok := hex(i + 1)
		if !ok {
			// A malformed escape is the caller's decoding error.
			return nil
		}
		i += 4
		switch {
		case code >= 0xDC00 && code <= 0xDFFF:
			return errors.New("lone leading surrogate in hex escape")
		case code >= 0xD800 && code <= 0xDBFF:
			if i+2 >= len(body) || body[i+1] != '\\' || body[i+2] != 'u' {
				return errors.New("unexpected end of hex escape")
			}
			trailing, ok := hex(i + 3)
			if !ok {
				return nil
			}
			if trailing < 0xDC00 || trailing > 0xDFFF {
				return errors.New("lone leading surrogate in hex escape")
			}
			i += 6
		}
	}
	return nil
}

// SerdeJSONPretty encodes v as serde_json::to_vec_pretty does: SerdeJSON's
// bytes indented by two spaces.
func SerdeJSONPretty(v any) ([]byte, error) {
	compact, err := SerdeJSON(v)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := json.Indent(&b, compact, "", "  "); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// SerdeCollections is v with every nil slice and map that serde would write
// as [] or {} made empty, at any depth, so encoding/json writes what serde
// writes. serde always writes a Vec, set or map, and refuses null for one when
// it reads; encoding/json writes a nil slice or map as null. A Rust Option of
// a collection is a pointer here, so nil still writes null. A field tagged
// omitempty or omitzero is one serde skips when empty, so it is left alone.
// Byte slices, and values whose type encodes itself (json.Marshaler,
// encoding.TextMarshaler), keep their own encoding: such a type's MarshalJSON
// owns its form, and the relay ones end in relayMarshalJSON.
//
// v itself is never modified; SerdeCollections copies only what it changes.
func SerdeCollections(v any) any {
	if v == nil {
		return nil
	}
	normalized, changed := serdeCollectionsValue(reflect.ValueOf(v))
	if !changed {
		return v
	}
	return normalized.Interface()
}

var (
	serdeJSONMarshalerType = reflect.TypeFor[json.Marshaler]()
	serdeMarshalerToType   = reflect.TypeFor[jsonv2.MarshalerTo]()
	serdeTextMarshalerType = reflect.TypeFor[interface{ MarshalText() ([]byte, error) }]()
)

// serdeEncodesItself is whether encoding/json may hand a value of this type
// to its own MarshalJSON or MarshalText.
func serdeEncodesItself(typ reflect.Type) bool {
	if typ.Kind() != reflect.Pointer && typ.Kind() != reflect.Interface {
		typ = reflect.PointerTo(typ) // its method set includes typ's own
	}
	return typ.Implements(serdeJSONMarshalerType) || typ.Implements(serdeMarshalerToType) || typ.Implements(serdeTextMarshalerType)
}

// serdeEmptyCollection is an empty value for a nil slice or map that serde
// writes as [] or {}, or invalid when value is not one.
func serdeEmptyCollection(value reflect.Value) reflect.Value {
	switch value.Kind() {
	case reflect.Slice:
		if value.IsNil() && value.Type().Elem().Kind() != reflect.Uint8 && !serdeEncodesItself(value.Type()) {
			return reflect.MakeSlice(value.Type(), 0, 0)
		}
	case reflect.Map:
		if value.IsNil() && !serdeEncodesItself(value.Type()) {
			return reflect.MakeMap(value.Type())
		}
	default:
	}
	return reflect.Value{}
}

func serdeCollectionsValue(value reflect.Value) (reflect.Value, bool) {
	if !value.IsValid() || serdeEncodesItself(value.Type()) {
		return value, false
	}
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			return value, false
		}
		inner, changed := serdeCollectionsValue(value.Elem())
		if !changed {
			return value, false
		}
		var normalized reflect.Value
		if value.Kind() == reflect.Pointer {
			normalized = reflect.New(value.Type().Elem())
			normalized.Elem().Set(inner)
		} else {
			normalized = reflect.New(value.Type()).Elem()
			normalized.Set(inner)
		}
		return normalized, true
	case reflect.Struct:
		return serdeCollectionsStruct(value)
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice && value.Type().Elem().Kind() == reflect.Uint8 {
			return value, false
		}
		var normalized reflect.Value
		for i := range value.Len() {
			element := value.Index(i)
			replacement := serdeEmptyCollection(element)
			if !replacement.IsValid() {
				var changed bool
				if replacement, changed = serdeCollectionsValue(element); !changed {
					continue
				}
			}
			if !normalized.IsValid() {
				if value.Kind() == reflect.Slice {
					normalized = reflect.MakeSlice(value.Type(), value.Len(), value.Len())
					reflect.Copy(normalized, value)
				} else {
					// reflect.Copy reads the array through the value's data
					// word, which holds the element itself for an array of one
					// pointer-shaped element (a pointer or a map), and panics.
					normalized = reflect.New(value.Type()).Elem()
					for j := range value.Len() {
						normalized.Index(j).Set(value.Index(j))
					}
				}
			}
			normalized.Index(i).Set(replacement)
		}
		if !normalized.IsValid() {
			return value, false
		}
		return normalized, true
	case reflect.Map:
		var normalized reflect.Value
		iterator := value.MapRange()
		for iterator.Next() {
			element := iterator.Value()
			replacement := serdeEmptyCollection(element)
			if !replacement.IsValid() {
				var changed bool
				if replacement, changed = serdeCollectionsValue(element); !changed {
					continue
				}
			}
			if !normalized.IsValid() {
				normalized = reflect.MakeMapWithSize(value.Type(), value.Len())
				copier := value.MapRange()
				for copier.Next() {
					normalized.SetMapIndex(copier.Key(), copier.Value())
				}
			}
			normalized.SetMapIndex(iterator.Key(), replacement)
		}
		if !normalized.IsValid() {
			return value, false
		}
		return normalized, true
	default:
		return value, false
	}
}

func serdeCollectionsStruct(value reflect.Value) (reflect.Value, bool) {
	structType := value.Type()
	var normalized reflect.Value
	for i := range structType.NumField() {
		field := structType.Field(i)
		// encoding/json writes exported fields, and the exported fields of
		// an embedded struct; an unexported field cannot be replaced.
		if !field.IsExported() {
			continue
		}
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "-" && options == "" {
			continue
		}
		fieldValue := value.Field(i)
		var replacement reflect.Value
		if !serdeTagHasOption(options, "omitempty") && !serdeTagHasOption(options, "omitzero") {
			replacement = serdeEmptyCollection(fieldValue)
		}
		if !replacement.IsValid() {
			var changed bool
			if replacement, changed = serdeCollectionsValue(fieldValue); !changed {
				continue
			}
		}
		if !normalized.IsValid() {
			normalized = reflect.New(structType).Elem()
			normalized.Set(value)
		}
		normalized.Field(i).Set(replacement)
	}
	if !normalized.IsValid() {
		return value, false
	}
	return normalized, true
}

func serdeTagHasOption(options, option string) bool {
	for options != "" {
		var current string
		current, options, _ = strings.Cut(options, ",")
		if current == option {
			return true
		}
	}
	return false
}

func relayEncode(enc *jsontext.Encoder, v any) error { return SerdeEncode(enc, v) }

// SerdeEncode writes v into enc as SerdeJSON writes it, except that enc's own
// options decide which characters are escaped beyond what JSON requires.
func SerdeEncode(enc *jsontext.Encoder, v any) error {
	return jsonv2.MarshalEncode(enc, SerdeCollections(v), jsontext.PreserveRawStrings(false))
}

// relayWriteAdjacent writes a serde adjacently tagged variant:
// {"<tag>":"<name>","<content>":<fields>}, or {"<tag>":"<name>"} for a unit
// variant (fields nil). It writes into the encoder of the value that holds
// the variant, so a payload is encoded once however deeply variants nest.
func relayWriteAdjacent(enc *jsontext.Encoder, tag, content, name string, fields any) error {
	if fields == nil {
		return relayWriteObject(enc, relayMember{tag, name})
	}
	return relayWriteObject(enc, relayMember{tag, name}, relayMember{content, fields})
}

type relayMember struct {
	name  string
	value any
}

func relayWriteObject(enc *jsontext.Encoder, members ...relayMember) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for _, member := range members {
		if err := enc.WriteToken(jsontext.String(member.name)); err != nil {
			return err
		}
		if err := relayEncode(enc, member.value); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

// relayInternalJSON writes a serde internally tagged variant: the tag first,
// then the variant's own fields.
func relayInternalJSON(tag, name string, fields any) ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	relayWriteKey(&b, tag)
	relayWriteString(&b, name)
	if fields != nil {
		encoded, err := relayMarshalJSON(fields)
		if err != nil {
			return nil, err
		}
		inner := bytes.TrimSpace(encoded)
		if len(inner) < 2 || inner[0] != '{' {
			return nil, fmt.Errorf("internally tagged variant %q is not an object", name)
		}
		if body := bytes.TrimSpace(inner[1 : len(inner)-1]); len(body) > 0 {
			b.WriteByte(',')
			b.Write(body)
		}
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func relayWriteKey(b *bytes.Buffer, key string) {
	relayWriteString(b, key)
	b.WriteByte(':')
}

func relayWriteString(b *bytes.Buffer, text string) {
	encoded, _ := relayMarshalJSON(text)
	b.Write(encoded)
}

// The unexported relay decoders, and the relay types' UnmarshalJSON methods,
// take data that is already known to be valid JSON, as encoding/json passes it
// to UnmarshalJSON. The outermost decode checks a frame once; the levels under
// it only split it (serdejson.Members), and each value is read where it is
// stored.

// relayChecked checks data for an exported relay decoder, then decodes it, so
// that no caller can have malformed JSON accepted.
func relayChecked[T any](data []byte, decode func([]byte) (T, error)) (T, error) {
	if !json.Valid(data) {
		var zero T
		err := json.Unmarshal(data, new(json.RawMessage)) // words what is wrong
		return zero, fmt.Errorf("decode %s: %w", reflect.TypeFor[T]().Name(), err)
	}
	return decode(data)
}

// relayMembers returns the members of a JSON object, the last of a repeated
// one, as decoding into a map of raw values does. The values share data.
func relayMembers(data []byte) (map[string]json.RawMessage, error) {
	members, isObject, err := serdejson.Members(data)
	object := make(map[string]json.RawMessage, len(members))
	if err != nil || !isObject {
		return object, json.Unmarshal(data, &object) // null, or words the error
	}
	for _, member := range members {
		object[member.Name] = member.Value
	}
	return object, nil
}

// relayUnmarshal is json.Unmarshal without a second check of data for a
// target that decodes itself.
func relayUnmarshal(data []byte, target any) error {
	if unmarshaler, ok := target.(json.Unmarshaler); ok {
		return unmarshaler.UnmarshalJSON(data)
	}
	return json.Unmarshal(data, target)
}

// relayUnmarshalRaw is json.Unmarshal for a pointer to a struct that keeps
// some members raw to decode them by their variant: it points the struct's own
// json.RawMessage fields at their members' bytes in data without reading them,
// and decodes the other members. A caller that keeps a raw field past its own
// return must copy it.
func relayUnmarshalRaw(data []byte, target any) error {
	members, isObject, err := serdejson.Members(data)
	if err != nil || !isObject {
		return json.Unmarshal(data, target) // null, or words the error
	}
	value := reflect.ValueOf(target).Elem()
	raw := map[string]reflect.Value{}
	var names []string
	for i := range value.NumField() {
		if field := value.Type().Field(i); field.Type == reflect.TypeFor[json.RawMessage]() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			raw[name] = value.Field(i)
			names = append(names, name)
		}
	}
	rest := []byte{'{'}
	for _, member := range members {
		if field, ok := raw[member.Name]; ok {
			field.SetBytes(member.Value)
			continue
		}
		// encoding/json also accepts a name that differs in case.
		if name := slices.IndexFunc(names, func(name string) bool { return strings.EqualFold(name, member.Name) }); name >= 0 {
			raw[names[name]].SetBytes(member.Value)
			continue
		}
		if len(rest) > 1 {
			rest = append(rest, ',')
		}
		rest = append(append(append(rest, member.Literal...), ':'), member.Value...)
	}
	return json.Unmarshal(append(rest, '}'), target)
}

// relaySplitAdjacent reads the tag and content of a serde adjacently tagged
// value. strict refuses keys other than the two (deny_unknown_fields).
func relaySplitAdjacent(data []byte, tag, content string, strict bool) (string, json.RawMessage, error) {
	object, err := relayMembers(data)
	if err != nil {
		return "", nil, err
	}
	rawName, ok := object[tag]
	if !ok {
		return "", nil, fmt.Errorf("missing field %q", tag)
	}
	var name string
	if err := json.Unmarshal(rawName, &name); err != nil {
		return "", nil, fmt.Errorf("field %q: %w", tag, err)
	}
	if strict {
		for key := range object {
			if key != tag && key != content {
				return "", nil, fmt.Errorf("unknown field %q, expected %q or %q", key, tag, content)
			}
		}
	}
	return name, object[content], nil
}

// relaySplitInternal reads the tag of a serde internally tagged value.
func relaySplitInternal(data []byte, tag string) (string, error) {
	object, err := relayMembers(data)
	if err != nil {
		return "", err
	}
	rawName, ok := object[tag]
	if !ok {
		return "", fmt.Errorf("missing field %q", tag)
	}
	var name string
	if err := json.Unmarshal(rawName, &name); err != nil {
		return "", fmt.Errorf("field %q: %w", tag, err)
	}
	return name, nil
}

// relayVariant decodes the content of one adjacently tagged variant into T.
func relayVariant[T any, I any](strict bool) func(json.RawMessage) (I, error) {
	return func(body json.RawMessage) (I, error) {
		var value T
		if len(body) > 0 && string(body) != "null" {
			if strict {
				if err := relayRejectUnknownFields(body, reflect.TypeFor[T](), ""); err != nil {
					var zero I
					return zero, err
				}
			}
			if err := relayUnmarshal(body, &value); err != nil {
				var zero I
				return zero, err
			}
		}
		return any(value).(I), nil
	}
}

// relayRequiredVariant is relayVariant(true) that also refuses a body missing
// a required field, as serde does for every field that is not an Option: a
// field is required unless it is a pointer or tagged omitempty. It reads the
// body once.
func relayRequiredVariant[T any, I any]() func(json.RawMessage) (I, error) {
	return func(body json.RawMessage) (I, error) {
		var value T
		if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || string(trimmed) == "null" {
			if len(serdejson.Of(reflect.TypeFor[T]()).Required) > 0 {
				var zero I
				return zero, missingField("params")
			}
			return any(value).(I), nil
		}
		if _, err := serdejson.Check(body, reflect.TypeFor[T](), serdejson.Options{Valid: true, Deny: true}); err != nil {
			var zero I
			return zero, err
		}
		if err := relayUnmarshal(body, &value); err != nil {
			var zero I
			return zero, err
		}
		return any(value).(I), nil
	}
}

// relayRequireFields refuses an object (or an absent body, nil or null) that
// lacks a field structType requires.
func relayRequireFields(data []byte, structType reflect.Type) error {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || string(trimmed) == "null" {
		if len(serdejson.Of(structType).Required) > 0 {
			return missingField("params")
		}
		return nil
	}
	_, err := serdejson.Check(data, structType, serdejson.Options{Valid: true})
	return err
}

// relayRequireVariantContent refuses what serde refuses in the content of an
// adjacently tagged struct variant of structType: absent or null content
// (serde's error names the content key), a null for a field that is not an
// Option (a pointer), or content missing a field that is neither an Option
// nor #[serde(default)] (tagged omitempty). Unit variants (structs without
// fields) need no content. Callers check it after decoding, as serde reports
// an unknown or mistyped field before a missing one.
func relayRequireVariantContent(body json.RawMessage, structType reflect.Type, content string) error {
	if structType.NumField() == 0 {
		return nil
	}
	if len(body) == 0 || string(body) == "null" {
		return missingField(content)
	}
	_, err := serdejson.Check(body, structType, serdejson.Options{Valid: true, RejectNull: true})
	return err
}

// relayRequireKeys refuses what serde refuses in a struct of structType
// whose required fields (neither an Option nor #[serde(default)]) are
// names: a null object, a null for a required field or for any other field
// that is not an Option (a pointer or, unless named, an interface), and an
// object that lacks a required field. Give the names in the Rust
// declaration order, so the first missing one is the one serde names.
func relayRequireKeys(data []byte, structType reflect.Type, names ...string) error {
	if names == nil {
		names = []string{} // nil would mean the struct's own required fields
	}
	_, err := serdejson.Check(data, structType, serdejson.Options{Valid: true, Required: names, RejectNull: true, Noun: "struct"})
	return err
}

// relayDecodeVariantName reads a serde unit-variant enum value, refusing
// null and a name outside variants with serde's errors.
func relayDecodeVariantName[T ~string](data []byte, variants ...T) (T, error) {
	if string(bytes.TrimSpace(data)) == "null" {
		return "", errors.New("invalid type: null, expected variant identifier")
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return "", err
	}
	names := make([]string, len(variants))
	for i, variant := range variants {
		if string(variant) == text {
			return variant, nil
		}
		names[i] = string(variant)
	}
	return "", serdeUnknownVariant(text, names...)
}

// relayInternalVariant decodes one internally tagged variant into T; the tag
// key is the only field T does not declare.
func relayInternalVariant[T any, I any](tag string, strict bool) func(json.RawMessage) (I, error) {
	return func(body json.RawMessage) (I, error) {
		var value T
		if strict {
			if err := relayRejectUnknownFields(body, reflect.TypeFor[T](), tag); err != nil {
				var zero I
				return zero, err
			}
		}
		if err := relayUnmarshal(body, &value); err != nil {
			var zero I
			return zero, err
		}
		return any(value).(I), nil
	}
}

// relayRejectUnknownFields refuses object keys that the struct type does not
// declare in its json tags (serde deny_unknown_fields), and a value that is
// not an object. extra is one more permitted key, such as an internal tag;
// empty for none. It checks no field for absence.
func relayRejectUnknownFields(data []byte, structType reflect.Type, extra string) error {
	var extras []string
	if extra != "" {
		extras = []string{extra}
	}
	_, err := serdejson.Check(data, structType, serdejson.Options{
		Valid: true, Deny: true, Extra: extras, Required: []string{}, Noun: "struct",
	})
	return err
}
