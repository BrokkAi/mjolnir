//! Shared relay messages, deterministic state and framing. Durable execution lives in mj-worker.
/// Fixed worker admission outcomes safe to show to a person.
pub mod public_refusal {
    pub const QUESTION_INACTIVE: &str = "The prose question is no longer active";
    pub const UNCERTAIN_STEERING: &str =
        "Resolve uncertain steering delivery before checkpointing or moving this session";
    pub const TURN_CHANGED: &str = "Turn or queue changed; refresh the available controls";
    pub const CANCEL_PENDING: &str = "Cancellation is already pending";
    pub const STEERING_CHANGED: &str = "The steering operation changed";
    pub const WAIT_ORIGINAL_TURN: &str =
        "Wait for the original turn to settle before retrying uncertain input";
    pub const WAIT_REMOVE_PROMPT: &str = "Wait for steering to settle before removing its prompt";
    pub const WAIT_CLEAR_QUEUE: &str = "Wait for steering to settle before clearing the queue";
    pub const TURN_CHANGED_BEFORE_DELIVERY: &str = "Turn or queue changed before control delivery";

    pub fn is_public(message: &str) -> bool {
        matches!(
            message,
            QUESTION_INACTIVE
                | UNCERTAIN_STEERING
                | TURN_CHANGED
                | CANCEL_PENDING
                | STEERING_CHANGED
                | WAIT_ORIGINAL_TURN
                | WAIT_REMOVE_PROMPT
                | WAIT_CLEAR_QUEUE
                | TURN_CHANGED_BEFORE_DELIVERY
        )
    }
}
pub mod capacity;
pub mod dispatch_machine;
#[doc(hidden)]
pub mod legacy_apply;
pub mod protocol;
pub mod snapshot;
mod types;
use crate::archive::CanonicalQueuedPrompt;
use crate::clock::epoch_millis;
use anyhow::{Context, Result, bail};
pub use capacity::*;
pub use protocol::*;
use serde::{Deserialize, Serialize};
pub use snapshot::*;
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicI64, Ordering};
pub use types::*;

/// Observed harness startup allowance: first launches can take minutes.
/// The worker owns expiry; controller request waits use the same allowance.
pub const NATIVE_SESSION_STARTUP_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(300);

pub const MAX_FRAME_BYTES: usize = 8 * 1024 * 1024;
/// Serialized bytes of observations allowed in one attach response, well under
/// `MAX_FRAME_BYTES` to leave room for the envelope.
pub const RELAY_REPLAY_BYTE_BUDGET: usize = 4 * 1024 * 1024;
/// A single durable command must remain comfortably smaller than a relay
/// frame. Commands are repeated in the event journal and private dispatch
/// state, so admitting a frame-sized command would make later attaches
/// impossible to encode.
pub const RELAY_COMMAND_BYTE_BUDGET: usize = 1024 * 1024;
/// Pending mailbox contents must fit in one relay frame after rendering and
/// JSON framing, so a single hook can claim the full mailbox atomically.
pub const RELAY_MAILBOX_BYTE_BUDGET: usize = RELAY_COMMAND_BYTE_BUDGET;
/// Every event must fit by itself in a replay page.
pub const RELAY_EVENT_BYTE_BUDGET: usize = 2 * 1024 * 1024;
/// The public operational state shares an attach frame with a replay page.
pub const RELAY_STATE_BYTE_BUDGET: usize = 2 * 1024 * 1024;
/// Bytes of terminal output one journal entry keeps. The agent read the whole
/// stream over `terminal/output`; the journal copy is for the person reading
/// the transcript, so it keeps the tail and stays far below the event budget.
pub const TERMINAL_JOURNAL_OUTPUT_BYTES: usize = 256 * 1024;
/// Headroom left for an event's envelope — ordinals, digests, timestamp and
/// command id — when clamping an observation to `RELAY_EVENT_BYTE_BUDGET`.
pub const RELAY_EVENT_ENVELOPE_RESERVE: usize = 8 * 1024;
/// Clamping never shortens a string below this. Identifiers, type tags and
/// paths stay whole; only genuinely large payloads are candidates.
pub const RELAY_TRUNCATION_FLOOR: usize = 4 * 1024;
/// Completed command IDs and delivered mailbox keys retained for lost-ACK retries.
pub const RELAY_RETRY_ID_RETENTION: usize = 512;
/// Current durable ACP relay protocol. A worker serves only this version.
///
/// A controller still connects to a worker that speaks an older version in
/// [`RELAY_MIN_PROTOCOL_VERSION`]..=this range, so that it can read the
/// session and replace the worker with the current build once it is quiet.
/// Until then, a request the older worker cannot decode is refused on the
/// controller side. Protocol 0 is the retired pre-relay worker protocol.
///
/// 30 removed the reviewer's change-analysis request and added per-file line
/// counts to a review capture. 31 added delivery status to sub-agent results
/// (older completion responses mean delivered) and compare-and-replace for
/// project memory trees. 32 added worker-owned sub-agent mutation admission.
/// 33 adds durable mailbox events, their leased hook drain/ack requests, and
/// parent mailbox messages in the sub-agent request queue. 34 carries
/// structured mailbox bodies; controllers keep the old text representation
/// when they submit to a protocol-33 worker.
/// 35 records rendered elicitation replies in resolution events.
/// 36 adds typed peer-message senders, which older workers receive as
/// queued turns. 37 records a Claude steer as part of its acknowledged
/// PostToolBatch lease, which older controllers cannot project as a turn.
pub const RELAY_LEGACY_MAILBOX_PROTOCOL: u32 = 33;
pub const RELAY_STRUCTURED_MAILBOX_PROTOCOL: u32 = 34;
pub const RELAY_SESSION_MESSAGE_PROTOCOL: u32 = 36;
pub const RELAY_CLAUDE_HOOK_STEERING_PROTOCOL: u32 = 37;
/// 38 replaces delegation-history snapshots with acknowledged queue changes.
pub const RELAY_SUBAGENT_FEED_PROTOCOL: u32 = 38;
/// 39 adds explicit, durable parent waits that leave child workers running.
pub const RELAY_SUBAGENT_WAIT_PROTOCOL: u32 = 39;
/// 40 publishes worker-owned controls and binds Apply queued to a queue head.
pub const RELAY_TURN_CONTROLS_PROTOCOL: u32 = 40;
/// 41 adds structured child reports and always installs mailbox drain hooks.
pub const RELAY_SUBAGENT_FINISHED_PROTOCOL: u32 = 41;
/// 42 says in a review capture why the worker could not tell the turn's
/// commits from other history, which a protocol-41 controller cannot decode.
pub const RELAY_REVIEW_ATTRIBUTION_PROTOCOL: u32 = 42;
/// 43 adds push-scoped review capture, reviewed-tree recording and verdict mailboxes.
pub const RELAY_PUSH_REVIEW_PROTOCOL: u32 = 43;
/// 44 compresses project-memory trees with gzip, retaining plain-tree decoding.
pub const RELAY_COMPRESSED_PROJECT_MEMORY_PROTOCOL: u32 = 44;
/// 45 adds operator-away mode: SetOperatorAway and the OperatorAway mailbox body.
pub const RELAY_OPERATOR_AWAY_PROTOCOL: u32 = 45;
/// 46 adds connection-only AWS credential provisioning and renewal.
pub const RELAY_AWS_CREDENTIALS_PROTOCOL: u32 = 46;
/// 47 adds connection-only sync of the host's slopcop login.
pub const RELAY_SLOPCOP_LOGIN_PROTOCOL: u32 = 47;
/// 48 adds durable dismissal of an inferred question for an exact completed turn.
pub const RELAY_DISMISS_QUESTION_PROTOCOL: u32 = 48;
/// 49 adds repository-scoped review capture for linked worktrees.
pub const RELAY_WORKTREE_REVIEW_PROTOCOL: u32 = 49;
/// 50 carries a warning when merged-work review is skipped on old Git.
pub const RELAY_MERGED_REVIEW_WARNING_PROTOCOL: u32 = 50;
/// Settlements identify autonomous turns and their stop reasons.
pub const RELAY_AUTONOMOUS_TURN_OUTCOME_PROTOCOL: u32 = 51;
/// 52 adds RecordOverridden and SetReviewBase: an override that allows a push
/// without moving the review base, and an explicit move of that base.
pub const RELAY_REVIEW_BASE_PROTOCOL: u32 = 52;
/// 53 removes per-turn capture and baseline advancement; push review remains.
pub const RELAY_TURN_CAPTURE_REMOVED_PROTOCOL: u32 = 53;
/// 54 renders a child report that is not a finish (a message to a working
/// child failed) under its own heading, and says when a child whose turn
/// failed can still take a message. Older workers get the report as text.
pub const RELAY_SUBAGENT_REPORT_STATE_PROTOCOL: u32 = 54;
/// 55 adds RemoveAwsCredentials and AwsCredentialsScope, and a scope on
/// InstallAwsCredentials: the controller withdraws a session's AWS credentials
/// when the profile requires role-scoped credentials and none can be issued,
/// and recognises credentials it issued from what the worker recorded. The
/// scope reply also names the AWS profile the session was staged with, which
/// the controller keeps using for the session's life.
pub const RELAY_AWS_CREDENTIALS_REMOVAL_PROTOCOL: u32 = 55;
/// 56 adds the observed facts of a sub-agent's finished turn (its processes and
/// working tree, captured by its worker before the outcome is published) to the
/// prompt outcome record, and the finish-report facts that carry them. Older
/// readers ignore the field; older workers get the report as text.
pub const RELAY_FINISH_FACTS_PROTOCOL: u32 = 56;
/// 57 lets an attach name the digest of the operational state the controller
/// already holds. The worker then answers `AttachedWithKnownState` instead of
/// sending an identical state again, and `Attached` carries the digest of the
/// state it does send. Older workers reject the unknown field, so controllers
/// send it only to workers that negotiated 57.
pub const RELAY_STATE_DIGEST_PROTOCOL: u32 = 57;
/// 58 adds `WaitForChange`: the worker holds the request until its events,
/// its operational state, or this connection's sub-agent queue differ from
/// what the controller names, so the controller syncs on change instead of on
/// a timer.
pub const RELAY_CHANGE_WAIT_PROTOCOL: u32 = 58;
/// 59 adds paged, connection-only project-memory snapshot and replacement
/// transfers so complete trees need not fit in one relay frame.
pub const RELAY_PROJECT_MEMORY_TRANSFER_PROTOCOL: u32 = 59;
/// 60 makes ReserveIdle treat a saved goal as intent, while still refusing
/// running goals, turns, and other work. Older workers need an observed-idle
/// checkpoint barrier to bootstrap their replacement without changing goals.
pub const RELAY_IDLE_GOAL_INTENT_PROTOCOL: u32 = 60;
/// 61 journals single-attempt handback checks and parent assignment evidence.
pub const RELAY_HANDBACK_CHECK_PROTOCOL: u32 = 61;
/// Additive typed GLiDE completed-turn assessment; old readers retain stored action.
pub const RELAY_GLIDE_TURN_PROTOCOL: u32 = 62;
/// Optional assessment attention hint, independent of scheduling action.
pub const RELAY_ATTENTION_PROTOCOL: u32 = 63;
/// Worker-owned unanswered prose requests.
pub const RELAY_OPEN_REQUEST_PROTOCOL: u32 = 64;
/// Structured lifecycle notices for sessions following a pull request.
pub const RELAY_FOLLOWED_LIFECYCLE_PROTOCOL: u32 = 65;
/// 66 gives harness startup expiry to the worker. Older workers require the
/// daemon's legacy deadline; workers at this version have exactly one owner.
pub const RELAY_WORKER_STARTUP_DEADLINE_PROTOCOL: u32 = 66;
/// 67 lets a worker publish whether a finished child turn's work processes are
/// still alive (`work_liveness`) and adds `HoldFollowUp` and the process list on
/// `HandbackReminder`. Older workers publish no liveness, so the daemon neither
/// holds nor delays the park of their children.
pub const RELAY_WORK_LIVENESS_PROTOCOL: u32 = 67;
/// 68 carries a managed child's work facts on the settlement of a turn the
/// harness started on its own, and sets `work_liveness` from them as it does
/// for a prompted turn. The settlement's bytes change, so an older reader would
/// fail the event's digest.
pub const RELAY_HARNESS_TURN_FACTS_PROTOCOL: u32 = 68;
/// The worker publishes the fingerprint of its held harness login.
pub const RELAY_HELD_LOGIN_PROTOCOL: u32 = 69;
/// The worker publishes the failed login it still owes a retry for
/// (`authentication_retry_intent`), separate from whether it can submit now.
/// It no longer sets `authentication_retry_waiting`.
pub const RELAY_AUTHENTICATION_RETRY_INTENT_PROTOCOL: u32 = 70;
/// 71 reports the notification stack and accepts exact Clear and read pruning.
pub const RELAY_NOTIFICATION_STACK_PROTOCOL: u32 = 71;
/// 72 atomically transfers an interrupted prompt into restart recovery. The
/// continuation ID is digest-covered, so older readers must not consume it.
pub const RELAY_RESTART_RECOVERY_PROTOCOL: u32 = 72;

/// Operation-owned command retention and acknowledgement-only journal GC.
pub const RELAY_COMMAND_RETENTION_PROTOCOL: u32 = 73;
/// 74 reserves the next quiescent boundary for cancellable adoption cuts.
pub const RELAY_LIVE_BASELINE_PROTOCOL: u32 = 74;
/// 75 reports the mail the relay holds at a ready checkpoint cut.
pub const RELAY_CHECKPOINT_MAILBOX_PROTOCOL: u32 = 75;
/// 76 names the tool call in permission forms, which older readers reject.
pub const RELAY_PERMISSION_TOOL_CALL_PROTOCOL: u32 = 76;
/// 77 adds `ResolveRepositories`, which names the repository roots a path
/// selects without capturing anything. A session's worker at this version or
/// newer also takes part in concurrent reviews: the review host lets a session
/// open several reviews of disjoint repositories only when it can resolve a
/// path to a root with no side effect.
pub const RELAY_CONCURRENT_REVIEW_PROTOCOL: u32 = 77;
/// 78 supports `CheckpointRepositoryCapture::OriginDeltaRaw` for raw Git checkouts.
pub const RELAY_RAW_ORIGIN_DELTA_PROTOCOL: u32 = 78;
/// 79 supports `CheckpointRepositoryCapture::OriginDeltaCutoff` for history-cutoff sessions.
pub const RELAY_CUTOFF_ORIGIN_DELTA_PROTOCOL: u32 = 79;
/// 80 reports the worker's native-session-use evidence at a ready checkpoint cut.
pub const RELAY_NATIVE_USE_EVIDENCE_PROTOCOL: u32 = 80;
/// 81 supports same-target in-place moves: `store_id`-bound durable dispatch
/// holds, `SubmitFront`, and harness-only launch-configuration restarts.
pub const RELAY_IN_PLACE_MOVE_PROTOCOL: u32 = 81;
/// 82 adds connection-only guardian review requests.
pub const RELAY_GUARDIAN_REVIEW_PROTOCOL: u32 = 82;
/// 83 includes optional repository instructions in guardian review requests.
pub const RELAY_GUARDIAN_PROJECT_INSTRUCTIONS_PROTOCOL: u32 = 83;
/// 84 adds worker-local Antigravity Stop-hook observations (`AntigravityStop`).
pub const RELAY_ANTIGRAVITY_STOP_HOOK_PROTOCOL: u32 = 84;
/// 85 carried `ReadCheckpointQueuedPrompt` in 6f084d479, withdrawn before any
/// release: a checkpoint reads a queued wake with `ReadQueuedCommand` instead.
/// The version stays at 85 so it never goes back down, but no request is gated
/// on it; the next capability takes 86, never 85.
pub const RELAY_RETIRED_CHECKPOINT_QUEUED_PROMPT_PROTOCOL: u32 = 85;
/// 86 adds exact targets for worker-published interruption.
pub const RELAY_CANCEL_TURN_TARGET_PROTOCOL: u32 = 86;
/// 87 includes trusted user inputs, prior reviews, and retry context in guardian requests.
pub const RELAY_GUARDIAN_CONTEXT_ALIGNMENT_PROTOCOL: u32 = 87;
/// 88 records typed manual permission decisions in Guardian inputs and relay events.
pub const RELAY_GUARDIAN_PERMISSION_DECISION_PROTOCOL: u32 = 88;
/// 89 includes verified delegated parent instructions in guardian requests.
pub const RELAY_GUARDIAN_PARENT_INSTRUCTIONS_PROTOCOL: u32 = 89;
/// 90 adds file attachment transfers and prompt references.
pub const RELAY_FILE_ATTACHMENT_PROTOCOL: u32 = 90;
pub const RELAY_STAGED_IN_PLACE_RELOAD_PROTOCOL: u32 = 91;
/// 92 adds the unified `search_history` history query.
pub const RELAY_SEARCH_HISTORY_PROTOCOL: u32 = 92;
/// 93 preserves retired copied logins and obeys planned native-session identity.
pub const RELAY_RETIRED_LOGIN_AND_CONTINUITY_PROTOCOL: u32 = 93;
/// 94 adds `read_session` backward paging (`tail`/`before`), `max_message_chars`,
/// `"self"`, and `role="dialogue"`.
pub const RELAY_READ_SESSION_V2_PROTOCOL: u32 = 94;
/// The cut-checked checkpoint native-use reply also carries pending prompt context.
pub const RELAY_CHECKPOINT_PROMPT_CONTEXT_PROTOCOL: u32 = 95;
/// 96 pages retained quota and steered input at a checkpoint cut.
pub const RELAY_CHECKPOINT_QUOTA_INPUT_PROTOCOL: u32 = 96;
/// 97 pages the whole checkpoint mailbox, queued wake prompts included, from
/// one serialization of the cut.
pub const RELAY_CHECKPOINT_MAILBOX_PAGES_PROTOCOL: u32 = 97;
/// 98 installs the project-memory seed in the worker on launch and reload.
pub const RELAY_PROJECT_MEMORY_SEED_PROTOCOL: u32 = 98;
/// 99 adds interruption-safe project-memory snapshots and delivery.
pub const RELAY_PROJECT_MEMORY_TURN_SYNC_PROTOCOL: u32 = 99;
/// Structured comment/review/review-comment notices for non-creator watched items.
pub const RELAY_PARTICIPANT_COMMENT_PROTOCOL: u32 = 100;
pub const RELAY_COLOCATED_P2P_PROTOCOL: u32 = 101;
/// 102 admits ordinal child quota retries ahead of held Move input and
/// atomically withdraws queued retries when their turn is handed back.
pub const RELAY_HELD_QUOTA_RETRY_PROTOCOL: u32 = 102;
/// Checkpoint requests can preserve uncertain steering at the cut.
pub const RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL: u32 = 103;
/// Live checkpoint sync requests and reports.
pub const RELAY_LIVE_SYNC_PROTOCOL: u32 = 104;
pub const RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL: u32 = 105;
/// `SyncRepository.managed` enables in-place external linked worktree capture (#1762).
pub const RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL: u32 = RELAY_ATOMIC_SUSPEND_PROTOCOL;
pub const RELAY_ATOMIC_SUSPEND_PROTOCOL: u32 = 106;
pub const RELAY_CUT_CHECKED_QUIESCE_PROTOCOL: u32 = 107;
/// Stacked push-review bases and scoped review receipts.
pub const RELAY_STACKED_REVIEW_PROTOCOL: u32 = 108;
pub const RELAY_PEER_DELIVERY_EVIDENCE_PROTOCOL: u32 = 109;
/// 110 adds the `GithubQueryMatch` mailbox body. Older workers get the match as
/// text rendered by the daemon.
pub const RELAY_GITHUB_QUERY_MATCH_PROTOCOL: u32 = 110;
/// 111 syncs project-memory turns by per-file digest manifests and only the
/// file contents a merge reads, instead of whole trees.
pub const RELAY_PROJECT_MEMORY_DELTA_PROTOCOL: u32 = 111;
pub const RELAY_PROTOCOL_VERSION: u32 = RELAY_PROJECT_MEMORY_DELTA_PROTOCOL;
/// Connection-only worker CPU measurements.
pub const RELAY_CPU_USAGE_PROTOCOL: u32 = 29;

pub const RELAY_MIN_PROTOCOL_VERSION: u32 = 1;
/// The first protocol whose workers read a gzip-compressed skills archive
/// (`HELSKIL2`). A controller sends an older worker the uncompressed
/// `HELSKIL1` format, collected with that format's raw-size limits.
pub const RELAY_GZIP_SKILLS_PROTOCOL: u32 = 23;
/// The first protocol whose workers support conditional whole-tree replacement
/// of session project memory, including deletion of omitted files.
pub const RELAY_PROJECT_MEMORY_REPLACE_PROTOCOL: u32 = 31;
/// Completion replies at this version distinguish a live caller from a late result.
pub const RELAY_SUBAGENT_DELIVERY_PROTOCOL: u32 = 31;
/// Digest for the empty relay event prefix (ordinal zero).
pub const RELAY_EVENT_GENESIS_DIGEST: &str = crate::archive::EVENT_FRONTIER_GENESIS_DIGEST;
/// Domain separator for a v1 (chained) relay event digest. v1 records fold
/// `previous_digest` into the hash, forming a linked chain.
pub const RELAY_EVENT_DIGEST_DOMAIN: &[u8] = b"hel-relay-event-v1\0";
/// Domain separator for a v2 (self-describing) relay event digest. v2 records
/// carry no `previous_digest`; the digest depends only on the record's own
/// content, so a corrupt record can never invalidate its neighbours.
pub const RELAY_EVENT_DIGEST_DOMAIN_V2: &[u8] = b"hel-relay-event-v2\0";
/// Snapshots at or below this schema are readable; a newer schema is rejected.
/// A v1 snapshot is upgraded in place to the current schema on open (its stored
/// frontier digests stay valid, since each is recomputed with the formula that
/// matches the record's format).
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
// Revision 25 is breaking: older readers reject it. Upgrading seeds `withdrawn_ordinal` from the legacy flag.
// Revision 26 is breaking: an older writer drops `set_aside_through`, so a dismissed ask would count again.
// Revision 27 is breaking: older writers cannot preserve notification entries or replay their commands.
// Revision 28 is breaking: older writers lose command pins and native-use evidence.
// Revision 29 is breaking: older writers drop an active in-place move dispatch hold.
// Revision 30 is breaking: the dispatch is the only stored live command payload.
// Revision 31 is breaking: older readers cannot replay CancelTurnTarget commands.
// Revision 32 is breaking: older readers cannot preserve delegated authorization
// or replay a PostToolUse lease that claims the non-parent partition.
// Revision 33 is breaking: older readers reject `accepted_launch`, and older
// writers would drop it, so a later start could restore another harness's model.
// Revision 34 is breaking: older workers cannot preserve quota-interrupted or injected steer input.
// Revision 35 is breaking: older workers discard local peer reporting state.
// Revision 36 is breaking: older readers reject direct hook deliveries with steering.
pub const RELAY_STATE_VERSION: u32 = 36;
/// The relay snapshot inside a worker root. Teardown and restore name it from
/// here rather than repeating the literal.
pub const RELAY_STATE_FILE: &str = "relay-state.json";
/// The relay's durable event journal inside a worker root.
pub const RELAY_JOURNAL_DIR: &str = "relay-journal";
/// The seed a checkpoint restore leaves in a worker root for the relay that
/// opens next. It carries only what a fresh relay cannot derive on its own.
pub const RESTORED_RELAY_SEED_FILE: &str = "relay-seed.json";
/// SQLite relay and its possible transaction sidecars.
pub const RELAY_DB_FILE: &str = "relay.db";
pub const RELAY_DB_WAL_FILE: &str = "relay.db-wal";
pub const RELAY_DB_SHM_FILE: &str = "relay.db-shm";
pub const RELAY_DB_JOURNAL_FILE: &str = "relay.db-journal";
/// Durable relay files, excluding the seed which may be replaced on restore.
pub const RELAY_ROOT_DURABLE_ARTIFACTS: &[&str] = &[
    RELAY_STATE_FILE,
    RELAY_JOURNAL_DIR,
    RELAY_DB_FILE,
    RELAY_DB_WAL_FILE,
    RELAY_DB_SHM_FILE,
    RELAY_DB_JOURNAL_FILE,
];
/// All relay-owned root artifacts, including the restore seed.
pub const RELAY_ROOT_ARTIFACTS: &[&str] = &[
    RELAY_STATE_FILE,
    RELAY_JOURNAL_DIR,
    RESTORED_RELAY_SEED_FILE,
    RELAY_DB_FILE,
    RELAY_DB_WAL_FILE,
    RELAY_DB_SHM_FILE,
    RELAY_DB_JOURNAL_FILE,
];
/// File in which a running worker daemon records its own PID, inside its
/// worker root. Session teardown reads it to stop that daemon before the root
/// it writes to is removed.
pub const WORKER_PID_FILE: &str = "worker.pid";
/// File in which a starting worker daemon records the step it is on, inside
/// its worker root. It exists from the first moment of the process, before the
/// control socket, so a controller waiting for that socket can tell a worker
/// that is still making progress from one that died without a word.
pub const WORKER_STARTUP_FILE: &str = "worker-startup.json";
/// The startup step a worker records while it reads the account's login-shell
/// environment. That probe carries its own deadline
/// (`mj_harness_install::login_environment::LOGIN_ENVIRONMENT_PROBE_TIMEOUT`), so the
/// controller watching a starting worker defers to the probe's deadline for
/// this step instead of applying its stall detection to it.
pub const WORKER_STARTUP_STEP_LOGIN_ENVIRONMENT: &str = "login-environment";
/// File a dying worker daemon writes with the reason it stopped.
pub const WORKER_EXIT_FILE: &str = "worker-exit.json";

/// A startup failure before this worker first recorded a configured session.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct WorkerHarnessStartupFailure {
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<WorkerHarnessStartupFailureKind>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum WorkerHarnessStartupFailureKind {
    WorkingDirectoryUnavailable,
}

impl std::fmt::Display for WorkerHarnessStartupFailure {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.message)
    }
}

impl std::error::Error for WorkerHarnessStartupFailure {}
/// File in which a worker records which untracked paths each repository held
/// when its review baseline was taken, so a restart measures new files against
/// the same point the baseline belongs to.
pub const REVIEW_UNTRACKED_FILE: &str = "review-untracked.json";
pub const RELAY_ACTIVE_SEGMENT: &str = "active.jsonl";
pub const RELAY_SEGMENT_BYTE_LIMIT: u64 = 1024 * 1024;
/// Journal bytes a restart may have to replay before the snapshot is rewritten.
/// Transcript observations are reconstructed by that replay, so they are
/// journaled without their own snapshot write until this much has accumulated.
pub const RELAY_SNAPSHOT_LAG_BYTE_LIMIT: usize = 1024 * 1024;
pub const RELAY_HOT_EVENT_CAPACITY: usize = 32;
pub const RELAY_REPLAY_CURSOR_CAPACITY: usize = 32;
pub const NATIVE_SESSION_IDENTITY_FILE: &str = "native-session.json";

/// The URI of the embedded resource that carries controller-only context to a
/// bridge that receives it that way (Codex). codex-acp gives the model such a
/// block as `{uri}\n<context ref="{uri}">\n{text}\n</context>`, and Codex
/// keeps that text in its own history of the prompt.
pub const HIDDEN_PROMPT_CONTEXT_URI: &str = "mj://prompt-context";

/// Remove controller-only context that an ACP harness copied into a user-facing
/// prompt or title. Hidden context is prepended as reserved XML-like blocks,
/// mailbox events among them, or as codex-acp's wrapping of the
/// [`HIDDEN_PROMPT_CONTEXT_URI`] resource; an unterminated reserved block is
/// treated as a truncated hidden value, not as text safe to display.
pub fn strip_hidden_prompt_context(mut text: &str) -> &str {
    loop {
        text = text.trim_start();
        if let Some(after_uri) = text.strip_prefix(HIDDEN_PROMPT_CONTEXT_URI) {
            match after_hidden_context_resource(after_uri) {
                Some(rest) => {
                    text = rest;
                    continue;
                }
                None => return text,
            }
        }
        let Some(after_open) = text.strip_prefix('<') else {
            return text;
        };
        let Some(open_end) = after_open.find('>') else {
            return if reserved_hidden_context_prefix(after_open) {
                ""
            } else {
                text
            };
        };
        let tag = &after_open[..open_end];
        if !reserved_hidden_context_tag(tag) {
            return text;
        }
        let close = format!("</{tag}>");
        let after_open = &after_open[open_end + 1..];
        let Some(close_start) = after_open.rfind(&close) else {
            return "";
        };
        text = &after_open[close_start + close.len()..];
    }
}

/// What follows codex-acp's wrapping of the hidden context resource, given the
/// text after its leading URI: empty when the wrapping is cut short, and
/// `None` when the URI does not open one.
fn after_hidden_context_resource(text: &str) -> Option<&str> {
    const CLOSE: &str = "</context>";
    let open = format!("<context ref=\"{HIDDEN_PROMPT_CONTEXT_URI}\">");
    let text = text.trim_start();
    let Some(inner) = text.strip_prefix(open.as_str()) else {
        return open.starts_with(text).then_some("");
    };
    // The context is a run of reserved blocks (project memory, shell
    // results), or a plain hand-off, so the wrapping closes after the reserved
    // blocks or at the first close tag of the hand-off.
    let inner = strip_hidden_prompt_context(inner);
    Some(
        inner
            .find(CLOSE)
            .map_or("", |close| &inner[close + CLOSE.len()..]),
    )
}

fn reserved_hidden_context_prefix(text: &str) -> bool {
    text.starts_with("hel-")
        || text.starts_with("mj-")
        || text.starts_with("user_shell_command")
        || text.starts_with(crate::mailbox::UNTRUSTED_MAILBOX_EVENTS_TAG)
}

fn reserved_hidden_context_tag(tag: &str) -> bool {
    ((tag.starts_with("hel-") || tag.starts_with("mj-"))
        && tag
            .bytes()
            .all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'-'))
        || tag == "user_shell_command"
        || tag == crate::mailbox::UNTRUSTED_MAILBOX_EVENTS_TAG
}
/// Process-local clock for inbound ACP traffic. It deliberately stays out of
/// the durable relay journal: this is render timing, not recoverable session
/// history.
#[derive(Debug, Clone, Default)]
pub struct AcpActivityClock(Arc<AtomicI64>);

impl AcpActivityClock {
    pub fn mark(&self) {
        self.0.store(epoch_millis(), Ordering::Release);
    }

    pub fn last_at_ms(&self) -> Option<i64> {
        let value = self.0.load(Ordering::Acquire);
        (value > 0).then_some(value)
    }
}

/// What a restored relay needs from the checkpoint it continues.
///
/// A restore used to leave the whole canonical session here, but the relay only
/// ever read three fields from it. On a large session the unread transcript was
/// tens of megabytes written on the target and parsed again at worker start.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RestoredRelaySeed {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub uncertain_steering: Option<crate::archive::CanonicalUncertainSteering>,
    /// Ignored. Archives written by protocol 26 workers carried a command
    /// receipt ledger here; it is accepted so those archives still restore.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command_ledger: Option<serde_json::Value>,
    /// Versioned worker assessment state, validated by assessment::Checkpoint.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assessment_state: Option<serde_json::Value>,
    /// Worker-owned state outside the bounded assessment record.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub notification_stack: Option<crate::attention::NotificationStack>,
    pub event_frontier: u64,
    pub event_frontier_digest: String,
    /// Commands the archived session still had queued, already filtered by the
    /// restore spec's queue disposition.
    #[serde(default)]
    pub queued_prompts: Vec<CanonicalQueuedPrompt>,
    /// The model and effort the archived session had accepted, when the
    /// restore continues its native conversation. The restored worker pins
    /// them on its first bridge start, as it does after any restart, so a
    /// resume keeps the session's model instead of the harness default.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub accepted_config: BTreeMap<String, String>,
    /// The archived conversation shows that the native session this restore
    /// continues never received a prompt, so its harness wrote no history for
    /// it. The restored worker may then replace that session when the
    /// harness cannot find it, exactly as it may for a session its own journal
    /// opened and never used. Seeds from older releases omit the field, which
    /// reads as `false`: the imported identity counts as used.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub native_session_unused: bool,
    /// The archived worker's mail, already selected by the restore spec's
    /// queue policy: pending events are absent when the controller admits them
    /// after readiness, and claimed prompt mail is absent when the queue is
    /// dropped. Seeds from older releases omit it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mailbox: Option<crate::archive::CanonicalMailbox>,
    /// Worker-owned proof of whether the archived native session was used.
    /// Preserves `Unknown` vs `Used` vs `Unused` across suspend/resume.
    /// Seeds from older releases omit it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub native_use_evidence: Option<NativeSessionUseEvidence>,
    /// Context awaiting the first prompt, whether or not native history continues.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pending_prompt_context: Option<String>,
}

impl RestoredRelaySeed {
    /// The same frontier checks a canonical session snapshot carries, so a
    /// malformed seed is refused before it can become relay state.
    pub fn validate(&self) -> Result<()> {
        if let Some(steering) = &self.uncertain_steering {
            anyhow::ensure!(
                self.queued_prompts
                    .iter()
                    .any(|p| p.command_id == steering.queued_prompt_id
                        && matches!(p.kind, crate::archive::CanonicalQueuedCommandKind::Prompt)),
                "uncertain steering prompt is not in the restored queue"
            );
        }
        if let Some(stack) = &self.notification_stack {
            stack.validate_at(self.event_frontier)?;
        }
        if let Some(value) = &self.assessment_state {
            crate::assessment::Checkpoint::decode(value)?;
        }
        if let Some(mailbox) = &self.mailbox {
            mailbox.validate()?;
        }
        if let Some(evidence) = &self.native_use_evidence {
            crate::archive::validate_native_use_evidence(evidence, self.event_frontier)?;
        }
        validate_relay_digest(
            &self.event_frontier_digest,
            "restored relay event frontier digest",
        )?;
        if (self.event_frontier == 0) != (self.event_frontier_digest == RELAY_EVENT_GENESIS_DIGEST)
        {
            bail!("restored relay event frontier and genesis digest disagree");
        }
        Ok(())
    }
}

pub fn restored_relay_seed_path(relay_root: &Path) -> PathBuf {
    relay_root.join(RESTORED_RELAY_SEED_FILE)
}

pub fn clear_native_session_identity(root: &Path) -> Result<()> {
    let path = root.join(NATIVE_SESSION_IDENTITY_FILE);
    match std::fs::remove_file(&path) {
        Ok(()) => {
            #[cfg(unix)]
            std::fs::File::open(root)?.sync_all()?;
            Ok(())
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => Err(error).with_context(|| format!("remove {}", path.display())),
    }
}

mod live_baseline;
pub use live_baseline::*;

/// Generates a command identifier with a caller supplied namespace.
pub fn new_command_id(prefix: &str) -> anyhow::Result<String> {
    anyhow::ensure!(!prefix.trim().is_empty(), "command ID prefix is required");
    let mut random = [0_u8; 16];
    getrandom::fill(&mut random)
        .map_err(|error| anyhow::anyhow!("generate command ID: {error}"))?;
    Ok(format!("{prefix}-{}", crate::hex::lower_hex(random)))
}
