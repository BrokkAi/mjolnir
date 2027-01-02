// Wire types for the Mjolnir viewer API.
//
// Every shape below was read from the Rust serde definitions (see
// .mj/agents/e4596e0b…/wire-schemas.md and the source files named beside each
// group). Notation: a field is optional (`?`) where Rust uses
// `skip_serializing_if`; nullable (`| null`) where Rust serializes `None` as
// `null`. Types that are opaque to the browser (ACP content, mailbox events,
// relay cursors) are `unknown` or `JsonObject` on purpose: the browser echoes
// them and never reads inside.

import { visiblePath } from '../visibleText';

export type JsonValue = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue };
export type JsonObject = { [key: string]: JsonValue };

/* -------------------------------------------------------------------------- */
/* Shared small enums                                                         */
/* -------------------------------------------------------------------------- */

export type SessionAttention =
  | 'needs_input'
  | 'important'
  | 'unread'
  | 'failed'
  | 'unreachable'
  | 'working'
  | 'idle'
  | 'inactive'
  | 'unknown';

export type NotificationKind = 'needs_input' | 'important';
export type ReviewTrigger = 'off' | 'push';
export type PublicationState = 'published' | 'unpublished' | 'unknown';
export type ManagedCheckoutKind = 'worktree' | 'clone';
export type ViewerLifecycleCategory = 'live' | 'starting' | 'suspending' | 'suspended' | 'failed';
export type ViewerChatPhase = 'idle' | 'running' | 'closing' | 'closed';
export type SessionTransitionKind =
  | 'starting'
  | 'resuming'
  | 'moving'
  | 'suspending'
  | 'destroying'
  | 'stopping';
/** `go/internal/wiretypes/runtime_feed.go` `SessionOffer`. */
export type SessionOffer =
  | 'hidden'
  | 'ready'
  | 'move_queue_held'
  | 'transitioning'
  | 'transition_failed'
  | 'operation_in_progress'
  | 'no_recovery_copy'
  | 'no_other_workspace'
  | 'active'
  | 'move_environment_retained'
  | 'plain_directory'
  | 'no_reviewers'
  | 'worker_unavailable'
  | 'worker_too_old'
  | 'no_live_checkout';
export type ResumeQueueDisposition = 'start' | 'discard';
export type MountAccess = 'ro' | 'cow' | 'rw';
export type ResourceAllocationKind = 'fixed' | 'container' | 'aws-ec2';
export type StorageCondition = 'ok' | 'low' | 'full';
export type ResetCountdownStyle = 'long' | 'five_hour';
export type LaunchAvailability = 'ready' | 'stale' | 'unavailable' | 'unknown';
export type WikiIndexState = 'ready' | 'indexing' | 'version_mismatch';
export type WikiSessionStatus = 'mine' | 'archived' | 'native';
export type TransferRoute = 'same_host' | 'direct_push' | 'direct_pull' | 'daemon_stream';
/** `go/internal/core/state_session_move.go` `RoutePreview`. */
export type RoutePreview = 'same_host' | 'direct_or_daemon_stream';
/** `go/internal/core/state_session_move.go` `DestinationChecks`. */
export type DestinationChecks = 'checked' | 'after_provisioning';
export type PermissionMode = string;

/* -------------------------------------------------------------------------- */
/* Policies and choices                                                       */
/* -------------------------------------------------------------------------- */

export interface SubagentChoice {
  harness?: string;
  model: string;
  effort?: string;
}

/** Internally tagged on `mode`. */
export type SubagentPolicy =
  | { mode: 'native' }
  | { mode: 'mjolnir'; straightforward?: SubagentChoice; subtle?: SubagentChoice; orchestrators?: boolean; no_workers?: boolean; no_oracle?: boolean }
  | { mode: 'none' };

/** Viewer `review` field on `new`: `deserialize_session_review`. */
export type SessionReview =
  | { mode: 'inherit'; reviewers?: SubagentChoice[] }
  | { mode: 'off' }
  | { mode: 'push'; reviewers?: SubagentChoice[] };

export interface AvailabilityNote {
  text: string;
  full: string;
  routine: boolean;
}

export type AvailabilityVerdict =
  | { status: 'available' }
  | { status: 'missing'; reason: string }
  | { status: 'unknown' };

/* -------------------------------------------------------------------------- */
/* Mounts and resources                                                       */
/* -------------------------------------------------------------------------- */

/**
 * In-browser mount. `access` is always explicit; the wire form is produced by
 * `serializeAdditionalMount` because Rust uses `deny_unknown_fields` and a
 * legacy `read_only` flag with an optional `access`.
 */
export interface AdditionalMount {
  source: string;
  destination: string;
  access: MountAccess;
}

/** `AdditionalMountRepr` as it appears on the wire. */
export interface AdditionalMountWire {
  source: string;
  destination: string;
  read_only?: boolean;
  access?: MountAccess;
}

export interface HostContainerSize {
  cpus: number;
  memory_bytes: number;
}

/** The setting a default container size came from. */
export type ContainerSizeSource = 'bundle' | 'target' | 'remembered' | 'baseline';

export interface HostContainerCapacity {
  total: HostContainerSize;
  reserved: HostContainerSize;
  committed: HostContainerSize;
  remaining: HostContainerSize;
  complete: boolean;
}

/** Internally tagged on `kind`. */
export type SessionResourceAllocation =
  | { kind: 'container'; cpus: number; memory_bytes: number }
  | { kind: 'aws-ec2'; instance_type: string; vcpus: number; memory_bytes: number };

/* -------------------------------------------------------------------------- */
/* Session pieces                                                             */
/* -------------------------------------------------------------------------- */

export interface ViewerSessionCapabilities {
  start_review?: boolean;
  push_branch?: boolean;
  open: boolean;
  prompt: boolean;
  run_shell: boolean;
  interrupt_turn: boolean;
  cancel_operation: boolean;
  suspend: boolean;
  destroy: boolean;
  rename: boolean;
  resume: boolean;
  set_config: boolean;
  set_plan_mode: boolean;
  // `#[serde(default)]` on the Rust side; always serialized by the server.
  clear_context?: boolean;
  read_history?: boolean;
  dismiss_notification?: boolean;
  move_session?: boolean;
  change_workspace?: boolean;
  container_settings?: boolean;
  /** A committed container upgrade can be retried although no worker runs. */
  retry_container_upgrade?: boolean;
  restart?: boolean;
  interrupt_all?: boolean;
}

export interface WorkCompleteNotice {
  can_ignore?: boolean;
  reply_id?: string;
  episode_id: string;
  completed_ordinal: number;
  completed_at_ms: number;
  idle_since_ms: number;
}

export type ContainerUpgradeDisposition = 'committed' | 'held';

export interface SessionVerdict {
  waiting_for?: string;
  subtree_idle?: boolean;
  /** A sub-agent or native agent under this session is disconnected. */
  descendants_disconnected?: boolean;
  work_complete?: WorkCompleteNotice | null;
  transition?: SessionTransitionKind | null;
  transition_failure?: SessionTransitionKind | null;
  live_dashboard: boolean;
  needs_person: boolean;
  move_queue_held: boolean;
  idle: boolean;
  working: boolean;
  review_working?: boolean;
  active_work: boolean;
  unfinished: boolean;
  interrupt: boolean;
  interrupt_shell?: boolean;
  interrupt_member: boolean;
  interrupt_all: boolean;
  interrupt_count: number;
  start_review?: SessionOffer;
  push_branch?: SessionOffer;
  stop: SessionOffer;
  restart: SessionOffer;
  move_session: SessionOffer;
  /** The offered Move retries an interrupted operation. */
  move_retry?: boolean;
  change_workspace: SessionOffer;
  container_settings: SessionOffer;
  /**
   * What a recorded container upgrade leaves a person able to do; omitted when
   * none. `held`: cleanup began with the upgrade kept, so only Destroy can go
   * on. `committed`: the upgrade stopped after it committed, so retry it or
   * destroy the session.
   */
  container_upgrade?: ContainerUpgradeDisposition;
  /** Destroy has begun without a retained upgrade. The transition shows whether it is still running. */
  failed_destroy?: boolean;
  /** Whether the committed upgrade can be retried now; omitted when hidden. */
  container_upgrade_retry?: SessionOffer;
  resume: SessionOffer;
  working_children: number;
  working_descendants?: number;
  unfinished_children: number;
}

export interface FailureIdentity {
  generation: number;
  state: string;
  last_error?: string | null;
}

export interface InferredQuestion {
  turn_id: string;
  completed_ordinal: number;
}

/** Externally tagged, snake_case. */
export type NotificationDismissal =
  | { answer: { completed_ordinal: number } }
  | { work_complete: { episode_id: string } }
  | { failure: FailureIdentity }
  | { question: InferredQuestion }
  | { read_through: number }
  | { stack: { revision: number } };

/** Externally tagged, snake_case, no `tag` attribute. */
export type EntryMessage = 'locating' | { found: string } | 'none';

export interface NotificationStackEntry {
  message_revision?: number;
  relevance?: { answer: boolean; importance: number };
  completed_ordinal: number;
  completed_at_ms?: number;
  kind: NotificationKind;
  message: EntryMessage;
}

export type CardFormSource = 'unknown' | 'elicitation' | 'native' | 'review_findings';

export interface CardForm {
  source?: CardFormSource;
  raised_at_ms?: number;
  request_id: string;
  message: string;
}

export interface NotificationCard {
  since_ms?: number;
  badge: NotificationKind;
  has_decision_form?: boolean;
  /** Oldest first. */
  entries: NotificationStackEntry[];
  dismissal: NotificationDismissal | null;
  holder: string | null;
  form: CardForm | null;
}

export interface ViewerQueuedPrompt {
  id: string;
  /** Omitted when the command is a plain prompt. */
  kind?: QueuedCommandKind;
  text: string;
  created_at: string;
}

export interface ViewerUserShell {
  id: string;
  command: string;
  started_at_ms: number | null;
}

export interface ViewerBackgroundTask {
  id: string;
  command: string;
  started_at_ms: number;
  can_stop: boolean;
}

/** A wakeup or cron job the agent scheduled: a future event, not running work. */
export interface ViewerScheduledWake {
  id: string;
  description: string;
  next_fire_at_ms: number;
}

export interface ViewerOperationStage {
  label: string;
  started_at_epoch_seconds: number;
}

export type ViewerOperationKind =
  | 'create'
  | 'resume'
  | 'move'
  | 'suspend'
  | 'destroy'
  | 'stop'
  | 'cleanup'
  | 'checkpoint';

export interface ViewerOperation {
  id: string;
  session_id: string;
  kind: ViewerOperationKind;
  started_at_epoch_seconds: number;
  stages?: ViewerOperationStage[];
  notice?: string;
  cancellable: boolean;
}

export interface ViewerConfigChoice {
  value: string;
  name: string;
  description?: string;
}

export interface ViewerConfigOption {
  key: string;
  label: string;
  current?: string;
  choices: ViewerConfigChoice[];
}

export interface ViewerReviewRole {
  label: string;
  state: string;
  child_session_id?: string;
}

export interface ViewerReviewVerdict {
  kind: string;
  text: string;
}

export interface ViewerTurnReview {
  child_session_id?: string;
  status: string;
  roles?: ViewerReviewRole[];
  verdict?: ViewerReviewVerdict;
}

export interface ViewerMjCommand {
  name: string;
  description: string;
  source: 'mj' | 'agent';
  argument?: string;
}

/** `go/internal/core/storage.go` `ApiActivityDetails` (re-exported as `ViewerActivityDetails`). */
export interface ViewerActivityDetails {
  kind: 'turn' | 'step' | 'background' | 'idle' | 'lifecycle';
  turn_started_at_ms?: number;
  step_started_at_ms?: number;
  background_started_at_ms?: number;
  idle_since_ms?: number;
  last_activity_at_ms?: number;
  label?: string;
}

/** `go/internal/core/activity.go` `ActivityState`; internally tagged on `state`. */
export type ActivityState =
  | { state: 'unknown'; last_known: ActivityState; since_ms?: number }
  | { state: 'closed' }
  | { state: 'closing' }
  | { state: 'turn'; started_at_ms?: number; last_activity_at_ms?: number }
  | { state: 'tool'; tool_call_id: string; started_at_ms: number; last_activity_at_ms?: number }
  | { state: 'background'; started_at_ms?: number }
  | { state: 'expecting'; since_ms: number }
  | { state: 'goal' }
  | { state: 'checking-continuation' }
  | { state: 'retry' }
  | { state: 'idle'; since_ms?: number };

/** `go/internal/core/relay_capacity.go` `CapacityRetry`. `submitted` is internal but serialized. */
export interface CapacityRetry {
  attempt: number;
  retry_at_ms: number;
  command_id: string;
  submitted?: boolean;
}

/** `go/internal/core/continuation.go` `QuotaRecovery`. */
export interface QuotaRecovery {
  user_command_id: string;
  completed_command_id: string;
  profile_id: string;
  reset_at_ms: number | null;
  retry_at_ms: number | null;
  notice: string;
  submitted: boolean;
}

export type SteeringStatus = 'pending' | 'unconfirmed' | 'failed' | 'applied' | 'resolved';

/** `go/internal/core/relay_snapshot.go` `SteeringOperation`. */
export interface SteeringOperation {
  command_id: string;
  active_prompt_id: string;
  queued_prompt_id: string;
  status: SteeringStatus;
  message: string | null;
}

export type TurnControlStatus = 'ready' | 'pending' | 'unconfirmed' | 'unavailable';
export type TurnControlKind = 'steer' | 'apply_queued' | 'interrupt';

export type TurnInterruptTarget =
  | { kind: 'active_prompt'; command_id: string }
  | { kind: 'queued_restart'; command_id: string }
  | { kind: 'autonomous'; start_ordinal: number }
  | { kind: 'goal_resume'; command_id: string }
  | { kind: 'capacity_retry'; command_id: string }
  | { kind: 'quota_recovery'; completed_command_id: string };

/** Opaque ACP/relay values the browser forwards but does not inspect. */
export type RelayCursor = JsonObject;
export type ContentBlock = JsonObject;

/**
 * `go/internal/core/relay_snapshot.go` `RelayCommand`: adjacently tagged
 * (`type` + `data`, snake_case). Unit variants have no `data`.
 */
export type RelayCommand =
  | { type: 'install_prompt_context'; data: { text: string } }
  | { type: 'seed_assessment_context'; data: { expected: RelayCursor; context: JsonObject } }
  | { type: 'dismiss_question'; data: { question: InferredQuestion } }
  | { type: 'clear_notifications'; data: { revision: number } }
  | { type: 'notifications_read'; data: { through: number } }
  | { type: 'clear_context' }
  | { type: 'prompt'; data: { prompt: ContentBlock[] } }
  | { type: 'set_subagent_wait'; data: { active_prompt_id: string; waiting: boolean } }
  | {
      type: 'handback_reminder';
      data: { completed_command_id: string; completed_ordinal: number; running?: string[] };
    }
  | {
      type: 'hold_follow_up';
      data: { completed_command_id: string; completed_ordinal: number; kind: string; running: string[] };
    }
  | { type: 'park_question'; data: { min_idle_ms: number } }
  | { type: 'deliver_mailbox_event'; data: { event: JsonObject } }
  | { type: 'mailbox_wake'; data: { events: JsonObject[] } }
  | {
      type: 'continue_authorized_work';
      data: {
        expected: RelayCursor;
        user_command_id: string;
        completed_command_id: string;
        attempt: number;
      };
    }
  | { type: 'set_quota_recovery'; data: { expected: RelayCursor; recovery: QuotaRecovery | null } }
  | { type: 'resume_after_quota'; data: { expected: RelayCursor; completed_command_id: string } }
  | { type: 'run_user_shell'; data: { command: string } }
  | { type: 'cancel_user_shell'; data: { shell_command_id: string } }
  | { type: 'remove_queued_prompt'; data: { queued_command_id: string } }
  | { type: 'clear_queued_prompts' }
  | { type: 'set_config'; data: { key: string; value: string } }
  | { type: 'restore_execution_mode' }
  | { type: 'goal_control'; data: { action: JsonValue } }
  | { type: 'set_session_mode'; data: { mode_id: string } }
  | { type: 'cancel_turn' }
  | { type: 'steer'; data: { active_prompt_id: string; queued_prompt_id: string } }
  | { type: 'cancel_turn_for'; data: { active_prompt_id: string } }
  | { type: 'cancel_turn_target'; data: { target: TurnInterruptTarget } }
  | { type: 'apply_queued_for'; data: { active_prompt_id: string; queued_command_id: string } }
  | { type: 'resolve_steering'; data: { steering_id: string } }
  | { type: 'close'; data: { barrier_command_id: string; expected: RelayCursor } }
  | { type: 'begin_checkpoint'; data: { reason: string | null } }
  | { type: 'complete_checkpoint'; data: { barrier_command_id: string } }
  | { type: 'release_checkpoint'; data: { barrier_command_id: string } }
  | { type: 'advance_recovery_floor'; data: { through: RelayCursor } }
  | { type: 'record_notice'; data: { text: string } };

export interface TurnControlAction {
  kind: TurnControlKind;
  command: RelayCommand;
}

/** `go/internal/core/relay_snapshot_turn_control.go` `TurnControls`. */
export interface TurnControls {
  status: TurnControlStatus;
  primary: TurnControlAction | null;
  interrupt: RelayCommand | null;
  message: string | null;
}

export type NativeAgentAvailability = 'available' | 'unknown' | 'unavailable';
export type NativeAgentState = 'running' | 'completed' | 'failed' | 'cancelled' | 'disconnected';

export interface NativeAgentCapabilities {
  cancel: boolean;
  close: boolean;
}

/** `go/internal/core/native_agent.go` `NativeAgent`; `task` is stripped on the browser wire. */
export interface NativeAgent {
  availability: NativeAgentAvailability;
  availability_reason?: string;
  stable_id?: string;
  owner_session_id: string;
  session_id: string;
  parent_session_id: string | null;
  name: string;
  capabilities: NativeAgentCapabilities;
  state: NativeAgentState;
}

/** `go/internal/sessiontypes/viewer_move_recovery.go` `ViewerMoveRecovery`. */
export interface ViewerMoveRecovery {
  destination_locked?: boolean;
  delegation_locked?: boolean;
  selection: MoveSelection;
  failure_notice?: string;
  oracle_choice?: SubagentChoice;
  operation_id: string;
  source_profile_id: string;
  source_target_template_id: string;
  destination_profile_id: string;
  destination_target_template_id: string;
  phase: string;
  queue: string;
  clear_resource_allocation: boolean;
  source_additional_mounts: AdditionalMountWire[];
  source_resource_allocation: SessionResourceAllocation | null;
  destination_additional_mounts: AdditionalMountWire[];
  destination_resource_allocation: SessionResourceAllocation | null;
  checkpoint_retained: boolean;
  environment_retained: boolean;
  destination_ready: boolean;
  queue_admission_started: boolean;
  queue_admission_finished: boolean;
}

/* -------------------------------------------------------------------------- */
/* Elicitation                                                                */
/* -------------------------------------------------------------------------- */

export interface ElicitationOption {
  value: string;
  title: string;
  description?: string;
  preview?: string;
}

interface ElicitationFieldBase {
  id: string;
  title: string;
  description?: string;
  required: boolean;
  secret?: boolean;
  custom_answer_for?: string;
  /** Absent: Alternative. `ALONGSIDE_OPTION`: Alongside. Otherwise: Detail. */
  custom_answer_option?: string;
}

export type ElicitationField = ElicitationFieldBase &
  (
    | {
        kind: 'text';
        default?: string;
        min_length?: number;
        max_length?: number;
        pattern?: string;
        format?: string;
      }
    | { kind: 'single_select'; options: ElicitationOption[]; default?: string }
    | {
        kind: 'multi_select';
        options: ElicitationOption[];
        default?: string[];
        min_items?: number;
        max_items?: number;
      }
    | { kind: 'boolean'; default?: boolean }
    | { kind: 'integer'; default?: number; minimum?: number; maximum?: number }
    | { kind: 'number'; default?: number; minimum?: number; maximum?: number }
  );

/** U+001F + "alongside". */
export const ALONGSIDE_OPTION = '\u001falongside';

export interface ToolPermissionForm {
  tool_call_id?: string;
  skip: boolean;
}

export interface ElicitationRequest {
  id: string;
  message: string;
  title?: string;
  description?: string;
  fields: ElicitationField[];
  tool_permission?: ToolPermissionForm;
}

/** Untagged in Rust: string, integer, float, boolean, string[]. */
export type ElicitationValue = string | number | boolean | string[];

export type ElicitationResponse =
  | { action: 'accept'; content?: Record<string, ElicitationValue> }
  | { action: 'decline' }
  | { action: 'cancel' };

/* -------------------------------------------------------------------------- */
/* ViewerSession                                                              */
/* -------------------------------------------------------------------------- */

/** The five fields the server interns by content hash. */
export const INTERNED_FIELDS = [
  'available_commands',
  'capabilities',
  'config_options',
  'compatible_resume_targets',
  'incompatible_resume_targets',
] as const;
export type InternedField = (typeof INTERNED_FIELDS)[number];

/** The size and attached directories of the environment a sub-agent's Move keeps. */
export interface KeptEnvironment {
  resource_allocation?: SessionResourceAllocation;
  additional_mounts?: AdditionalMountWire[];
}

/** Full detail row (`ViewerSession`, `deny_unknown_fields`). */
export interface ViewerSession {
  attention: SessionAttention;
  unread_frontier?: number;
  notification_dismissal: NotificationDismissal | null;
  notification_card: NotificationCard | null;
  form_holder?: string;
  notifications_ignored?: boolean;
  work_complete_ignored?: boolean;
  oracle_choice?: SubagentChoice;
  review_trigger: ReviewTrigger;
  review_count: number;
  review_unavailable?: string;
  push_unavailable?: string;
  container_upgrade_supported?: boolean;
  subagents: SubagentPolicy;
  at?: string;
  branch?: string;
  base?: string;
  no_later_history?: boolean;
  targeted_turn_control_supported: boolean;
  turn_controls?: TurnControls;
  native_subagents?: NativeAgent[];
  native_subagent_attention?: Record<string, SessionAttention>;
  steering?: SteeringOperation;
  active_prompt_id?: string;
  cancelling_prompt_id?: string;
  capacity_retry?: CapacityRetry;
  retry_assessment_pending: boolean;
  quota_recovery?: QuotaRecovery;
  id: string;
  publication_state?: PublicationState;
  managed_checkout_kind?: ManagedCheckoutKind;
  workspace_id?: string;
  title: string;
  display_title?: string;
  given_title?: string;
  subagent_parent_id?: string;
  subagent_task_name?: string;
  subagent_orchestrator?: boolean;
  borrowed_workspace?: boolean;
  /**
   * Present when a Move must keep this sub-agent on its target, size and
   * attached directories (`state.MoveKeepsTarget`). Holds the ones its
   * environment runs with, which can differ from `resource_allocation` and
   * `additional_mounts`, the settings saved for a later container.
   */
  move_keeps_target?: KeptEnvironment;
  subagent_session_ids?: string[];
  reviewer_session_ids?: string[];
  harness_kind: string;
  profile_id: string;
  bundle_id: string;
  target_id: string;
  /** A string: `SessionState` kebab-case values or `"launching"`. */
  state: string;
  active: boolean;
  created_at: string;
  updated_at: string;
  has_error: boolean;
  has_checkpoint: boolean;
  failed_launch_retry?: boolean;
  configuration_issue?: string;
  launch_error?: string;
  storage_problem?: string;
  preview?: string[];
  queued_prompts?: ViewerQueuedPrompt[];
  active_user_shells?: ViewerUserShell[];
  background_tasks?: ViewerBackgroundTask[];
  scheduled_wakes?: ViewerScheduledWake[];
  pending_elicitations?: ElicitationRequest[];
  conversation_available: boolean;
  prompt_images_supported: boolean;
  incompatible_resume_targets?: string[];
  compatible_resume_targets?: string[];
  move_excluded_harnesses?: string[];
  project_label?: string;
  project_key?: string;
  display_location: string;
  additional_mounts?: AdditionalMountWire[];
  resource_allocation?: SessionResourceAllocation;
  lifecycle: ViewerLifecycleCategory;
  transitioning: boolean;
  waking?: boolean;
  verdict: SessionVerdict;
  latest_event_ordinal: number;
  last_activity_at_ms?: number;
  last_message_at_ms?: number;
  activity_details?: ViewerActivityDetails;
  operation?: ViewerOperation;
  move_recovery?: ViewerMoveRecovery;
  chat_phase: ViewerChatPhase;
  is_idle: boolean;
  activity_state?: ActivityState;
  question_message?: string;
  activity?: string;
  config_options?: ViewerConfigOption[];
  policy_config_keys?: string[];
  plan_mode_active?: boolean;
  turn_review?: ViewerTurnReview;
  available_commands?: ViewerMjCommand[];
  capabilities: ViewerSessionCapabilities;
  /** Absent on a detail row. */
  detail?: undefined;
}

/** The server's `summaryFields` allow-list (go/internal/server/server_viewer_wire.go). */
export type SummaryField =
  | 'attention'
  | 'notification_dismissal'
  | 'notification_card'
  | 'form_holder'
  | 'notifications_ignored'
  | 'work_complete_ignored'
  | 'unread_frontier'
  | 'id'
  | 'workspace_id'
  | 'bundle_id'
  | 'title'
  | 'display_title'
  | 'given_title'
  | 'subagent_parent_id'
  | 'subagent_session_ids'
  | 'reviewer_session_ids'
  | 'publication_state'
  | 'profile_id'
  | 'target_id'
  | 'state'
  | 'container_upgrade_supported'
  | 'resource_allocation'
  | 'created_at'
  | 'updated_at'
  | 'has_error'
  | 'configuration_issue'
  | 'launch_error'
  | 'storage_problem'
  | 'review_unavailable'
  | 'push_unavailable'
  | 'project_label'
  | 'display_location'
  | 'lifecycle'
  | 'transitioning'
  | 'verdict'
  | 'last_activity_at_ms'
  | 'last_message_at_ms'
  | 'capacity_retry'
  | 'retry_assessment_pending'
  | 'question_message'
  | 'quota_recovery'
  | 'operation'
  | 'waking'
  | 'move_recovery'
  | 'chat_phase'
  | 'is_idle'
  | 'active'
  | 'activity_details'
  | 'activity'
  | 'capabilities';

/** Row for a non-live/suspended session: only the allow-list plus counts. */
export type SessionSummary = Pick<ViewerSession, SummaryField> & {
  detail: false;
  queued_prompt_count: number;
  pending_elicitation_count: number;
  pending_elicitation_ids: string[];
};

export type SessionRow = ViewerSession | SessionSummary;

export function sessionTitle(row: SessionRow | undefined, fallback = row?.id ?? ''): string {
  return (row?.display_title ?? row?.title) || fallback;
}

/** Whether recovery keeps this session from resuming. */
export function hasRecoveryHold(row: Pick<SessionRow, 'verdict'>): boolean {
  return row.verdict?.failed_destroy === true || row.verdict?.container_upgrade !== undefined;
}

// Mirrors viewerSuspendedRow / viewerStoppedRoot in go/internal/server/server_viewer_wire.go.
export function isSuspendedCatalogRow(row: SessionRow): boolean {
  return !row.subagent_parent_id && (
    row.lifecycle === 'suspended' ||
    row.capabilities.resume === true ||
    (row.state === 'lost' && row.verdict?.failed_destroy === true) ||
    (row.state === 'error' && hasRecoveryHold(row))
  );
}

export function isStoppedCatalogRow(row: SessionRow): boolean {
  return isSuspendedCatalogRow(row) || (!row.subagent_parent_id && (
    row.state === 'suspended' || row.state === 'lost' || row.state === 'destroyed-with-data-loss'
  ));
}

export function isParkedRoot(session: SessionRow): boolean {
  return session.state === 'parked' && !session.subagent_parent_id;
}

export function isSummaryRow(row: SessionRow): row is SessionSummary {
  return row.detail === false;
}

/** A row as sent: interned fields may be `*_ref` keys into the `interned` table. */
export type WireSessionRow = (ViewerSession | SessionSummary) & {
  available_commands_ref?: string;
  capabilities_ref?: string;
  config_options_ref?: string;
  compatible_resume_targets_ref?: string;
  incompatible_resume_targets_ref?: string;
};

export type InternedTable = Record<string, JsonValue>;

/* -------------------------------------------------------------------------- */
/* Snapshot and SSE frames                                                    */
/* -------------------------------------------------------------------------- */

export interface ViewerWorkspace {
  id: string;
  name: string;
  last_opened_at: string;
}

export interface ViewerQuotaWindow {
  label: string;
  pool?: string;
  resets_at_epoch_seconds?: number;
  reset_countdown_style: ResetCountdownStyle;
  banked_resets?: number;
  percent_used?: number;
  fable_remaining_percent?: number;
  resets_at?: string;
  projects_exhaustion_before_reset: boolean;
}

export interface ViewerQuota {
  summary: string;
  windows?: ViewerQuotaWindow[];
  resets_at?: string;
  stale: boolean;
  refreshed_at_epoch_seconds: number;
  rate_limited_until_epoch_seconds?: number;
  next_check_at_epoch_seconds?: number;
  has_error: boolean;
  /** Daemon-validated Google link, present only while verification is pending. */
  account_verification_url?: string;
  /** Opaque key shared by profiles that read the same account quota. */
  account_identity_hash?: string;
  /**
   * Present only while sessions wait on this profile's confirmed expired
   * login. `login_command` is the full command that signs in again; the daemon
   * supplies it because it knows the instance the command must name.
   */
  expired_login?: { blocked_sessions: number; login_command: string };
}

export type QuotaProvider = 'Anthropic' | 'OpenAI' | 'Google' | 'XAI' | 'Moonshot' | 'DeepSeek' | 'Zai' | 'Meta' | { Other: string };

export type MoveContainerSettings = Pick<MoveSelection,
  'additional_mounts' | 'resource_allocation' | 'clear_resource_allocation'>;

export interface ProviderProfileSelectionRequest extends MoveContainerSettings {
  no_github_credentials?: boolean;
  bundle_id?: string;
  has_additional_mounts?: boolean;
  move_session_id?: string;
  provider: QuotaProvider;
  profile_id: string | null;
  target_template_id: string | null;
}

export interface ViewerProfile {
  id: string;
  availability: AvailabilityVerdict;
  capabilities_key: string;
  harness_kind: string;
  delegation_unavailable?: boolean;
  quota_pools?: string[];
  quota?: ViewerQuota;
}

export interface ViewerTarget {
  id: string;
  kind: string;
  /** The machine the target runs on (`local` for this computer). */
  machine?: string;
  permission_mode?: PermissionMode;
  yolo: boolean;
  subagents_configured: boolean;
  oracle_configured: boolean;
  resource_allocation_kind: ResourceAllocationKind;
  /** Whether launch forms offer attaching host directories on this target. */
  offers_attached_directories: boolean;
  requires_project_directory: boolean;
  remembered_container_size?: HostContainerSize;
  container_host_limits?: HostContainerSize;
  container_capacity?: HostContainerCapacity;
  container_memory_hard_limit_reason?: string;
  default_resource_allocation?: SessionResourceAllocation;
  /** Where `default_resource_allocation` came from. */
  default_container_size_source?: ContainerSizeSource;
  runtime_missing?: boolean;
  default_candidate?: boolean;
  availability: AvailabilityVerdict;
  recent_project_directories: string[];
}

export interface ViewerTargetStorage {
  machine?: string;
  mount: string;
  available_bytes: number;
  reserved_bytes: number;
  condition: StorageCondition;
  detail?: string;
}

export interface ViewerTargetCapacity {
  id: string;
  label: string;
  target_ids: string[];
  cpu_percent?: number;
  memory_used_bytes?: number;
  memory_total_bytes?: number;
  logical_cores?: number;
  container_capacity?: HostContainerCapacity;
  disk_total_bytes?: number;
  virtual_machines?: number;
  sampled_at_epoch_seconds?: number;
  refreshing: boolean;
  stale: boolean;
  has_error: boolean;
  storage?: ViewerTargetStorage[];
}

export interface ViewerRepository {
  id: string;
  /** Always serialized; `null` when absent. */
  github: string | null;
  destination: string;
}

export interface ViewerBundle {
  id: string;
  primary_repository: string;
  repositories: ViewerRepository[];
  default_container_size?: HostContainerSize;
}

export interface ViewerReviewConfig {
  trigger: ReviewTrigger;
  reviewers?: SubagentChoice[];
}

export interface ViewerLaunchFailure {
  created_at_ms?: number;
  id: string;
  workspace_id: string;
  session_id?: string;
  error?: string;
}

/** `go/internal/wiretypes/daemon_types.go` `RuntimeNotice`. */
export interface RuntimeNotice {
  id: number;
  session_id: string;
  text: string;
}

export interface SessionConfigChoice {
  value: string;
  name: string;
  /** Always serialized; `null` when absent. */
  description: string | null;
}

/** `go/internal/core/worker_launch.go` `ProfileConfig`. */
export interface ProfileConfig {
  model: string | null;
  models: SessionConfigChoice[];
  efforts: SessionConfigChoice[];
  observed_at: number;
}

/** Adjacently tagged: `status` + `value`. */
export type CapabilityState<T> =
  | { status: 'pending' }
  | { status: 'ready'; value: T }
  | { status: 'failed'; value: string };

export interface ProfileCapabilities {
  choices: CapabilityState<ProfileConfig>;
  efforts: Record<string, CapabilityState<SessionConfigChoice[]>>;
}

export interface ProfileCapabilitiesSnapshot {
  profiles: Record<string, ProfileCapabilities>;
}

export interface RuntimeCursor {
  alert_sequence?: number;
  incarnation: string;
  sequence: number;
  subagent_parents?: string[];
}

export type DecisionCardStatus = 'open' | 'answered' | 'withdrawn';
export type DecisionResponseKind = 'option' | 'note' | 'dismiss';
export interface DecisionOption { id: string; label: string; consequence?: string; recommended?: boolean }
export interface DecisionQA { id: string; question: string; answer: string; citation?: string }
export interface DecisionEvidenceTable { type: 'table'; title?: string; headers: string[]; rows: string[][]; note?: string }
export interface DecisionEvidenceMarkdown { type: 'markdown'; title?: string; text: string }
export interface DecisionImageRef { path: string; label?: string; artifact_id?: string }
export interface DecisionEvidenceImage { type: 'image'; title?: string; path: string; label?: string; artifact_id?: string }
export interface DecisionEvidenceImagePair { type: 'image_pair'; title?: string; left: DecisionImageRef; right: DecisionImageRef }
export interface DecisionArtifact { artifact_id: string; status: 'pending' | 'ready' | 'failed'; mime_type?: string; width?: number; height?: number; error?: string }
export type DecisionEvidenceBlock = DecisionEvidenceTable | DecisionEvidenceMarkdown | DecisionEvidenceImage | DecisionEvidenceImagePair;
export interface DecisionCard {
  decision_id: string; session_id: string; status: DecisionCardStatus;
  created_at_ms: number; updated_at_ms: number; resolved_at_ms?: number;
  response_kind?: DecisionResponseKind; chosen_option_id?: string; response_note?: string;
  headline: string; recommendation?: string; summary?: string; options: DecisionOption[];
  evidence?: DecisionEvidenceBlock[]; artifacts?: DecisionArtifact[]; context_qa?: DecisionQA[];
  /** A review check-in cannot be dismissed. */
  kind?: 'review_checkin'; review_root?: string; review_root_name?: string; review_round?: number; review_id?: string;
  user_questions?: { question: string; asked_at_ms: number }[];
}

export interface ActivityResponseContent {
  choice?: string;
  note?: string;
  dismissed?: boolean;
}

export type PriorityItemKind = 'decision' | 'elicitation' | 'native' | 'follow_up' | 'update' | 'form' | 'response' | 'failure' | 'launch';
export type PriorityReason = 'answer' | 'work_complete' | 'review_checkin';
export interface PriorityActions {
  quick_reply?: boolean;
  suspend?: boolean;
  dismiss?: boolean;
  ignore_follow_ups?: boolean;
  ack_work_on_open?: boolean;
  skip?: boolean;
  open_session?: boolean;
  open_in_notifications?: boolean;
}
export interface PriorityMessageRef {
  message_id?: string;
  through_ordinal?: number;
  revision?: number;
}
export interface PriorityFormRef {
  holder: string;
  request_id: string;
  raised_at_ms: number;
  native?: boolean;
  message: string;
}
export interface PriorityLaunchRef {
  launch_id: string;
  workspace_id?: string;
  error?: string;
}
export interface PriorityItem {
  id: string;
  seq?: number;
  unread_seq?: number;
  session_id: string;
  target_session_id?: string;
  kind: PriorityItemKind;
  reasons?: PriorityReason[];
  group_tier?: number;
  created_at_ms: number;
  historical?: boolean;
  importance?: number;
  headline?: string;
  failure_attention?: SessionAttention;
  decision_id?: string;
  episode_id?: string;
  review_checkin?: boolean;
  response?: ActivityResponseContent;
  message?: PriorityMessageRef;
  form?: PriorityFormRef;
  launch?: PriorityLaunchRef;
  actions: PriorityActions;
}
export interface PriorityNotifications {
  incarnation: string;
  revision: number;
  items: PriorityItem[];
  count: number;
  waiting_session_ids: string[];
  /** Items that still wait while their session cannot show them; `count` and `waiting_session_ids` leave them out. */
  unlisted_items?: PriorityItem[];
}
export interface PriorityActivity {
  incarnation: string;
  revision: number;
  read_through_seq: number;
  high_water_seq: number;
  unread_count: number;
  items: PriorityItem[];
}
export type PriorityActionKind = 'dismiss' | 'acknowledge_work';
export interface PriorityActionRequest {
  session_id: string;
  item_id: string;
  action: PriorityActionKind;
  episode_id?: string;
}
export interface PriorityActionResult {
  incarnation: string;
  notifications_revision: number;
  activity_revision: number;
}

/** Everything in `GET /api/v1/snapshot` except `sessions`, `cursor`, `interned`. */
export interface SnapshotMetadata {
  priority_notifications?: PriorityNotifications;
  priority_activity?: PriorityActivity;
  decision_cards?: DecisionCard[];
  operator_away: boolean;
  /** Counts presence changes; absent from daemons older than this field. */
  operator_away_revision?: number;
  auto_afk_minutes: number;
  /** `grouped` folds finished calls; `inline` shows each call with output. */
  tool_output?: 'grouped' | 'inline' | (string & {});
  /** Inline output rows per call, including the omission marker; zero hides output. */
  tool_output_lines?: number;
  /**
   * The configured interface language: `auto` or a language's tag
   * (`config.toml`'s `language`). Absent from daemons older than this field,
   * which the viewer treats as `auto`.
   */
  language?: string;
  profile_capabilities: ProfileCapabilitiesSnapshot;
  last_subagent_policies: Record<string, SubagentPolicy>;
  oracle_configured: boolean;
  orchestrators_configured: boolean;
  subagents_configured: boolean;
  revision: number;
  generated_at: string;
  server_time_ms: number;
  server_version?: string;
  /** Total sessions stored on the daemon, including stopped rows omitted from the live feed. */
  total_sessions?: number;
  workspaces?: ViewerWorkspace[];
  profiles: ViewerProfile[];
  targets: ViewerTarget[];
  target_availability_notes?: AvailabilityNote[];
  /** This computer has local container runtimes and none of their engines is installed. */
  no_container_engine?: boolean;
  bundles: ViewerBundle[];
  review_config: ViewerReviewConfig;
  capacity?: ViewerTargetCapacity[];
  launch_failures?: ViewerLaunchFailure[];
  notices?: RuntimeNotice[];
  /** Localized by the daemon. An empty string clears the warning in a delta. */
  staging_warning?: string;
}

export interface ViewerSnapshotWire extends SnapshotMetadata {
  sessions: WireSessionRow[];
  cursor: RuntimeCursor;
  interned: InternedTable;
}

/** What changed in a transcript: new rows move `latest_seq`, regrouping moves `presentation_key`. */
export interface ConversationVersion {
  latest_seq: number;
  presentation_key: string;
}

/**
 * `go/internal/server/server_viewer_feed.go` `viewerFrame`. `conversation_versions`
 * is additive: older servers omit it.
 */
export type ViewerFrame =
  | { kind: 'decision_cards_reset' }
  | { kind: 'decision_cards_batch' }
  | { kind: 'decision_card'; card: DecisionCard }
  | { kind: 'decision_cards_synced' }
  | { kind: 'decision_card_removed'; decision_id: string }
  | {
      kind: 'snapshot';
      cursor: RuntimeCursor;
      snapshot: ViewerSnapshotWire;
      conversation_versions?: Record<string, ConversationVersion>;
    }
  | {
      kind: 'delta';
      decision_cards_changed?: boolean;
      suspended_sessions_changed?: boolean;
      children_changed_parents?: string[];
      from: RuntimeCursor;
      cursor: RuntimeCursor;
      /** Empty in a delta that only moves `conversation_versions`. */
      metadata: Partial<SnapshotMetadata>;
      sessions: [string, WireSessionRow | null][];
      detail_changed: string[];
      interned: InternedTable;
      conversation_versions?: Record<string, ConversationVersion>;
    }
  | { kind: 'reset_required' };

/** `GET /api/v1/sessions/{id}/row`. Interned fields are already inlined. */
export interface SessionRowResponse {
  revision: number;
  row: ViewerSession;
}

/* -------------------------------------------------------------------------- */
/* Conversations and history                                                  */
/* -------------------------------------------------------------------------- */

export interface TranscriptDisclosure {
  summary: string[];
  body: string[];
}

export interface BrowserDiffStat {
  path: string;
  insertions: number;
  deletions: number;
}

/** `RoleTag` in go/internal/client/transcript.go. */
export type BrowserRole =
  | 'user'
  | 'message'
  | 'agent'
  | 'thought'
  | 'tool'
  | 'plan'
  | 'plan-proposal'
  | 'system';

/** `go/internal/client/web.go` `BrowserTranscriptEntry`. */
export interface BrowserTranscriptEntry {
  command_id?: string;
  stable_id?: string;
  tool_detail_trimmed?: boolean;
  id: number;
  updated_seq: number;
  role: BrowserRole | (string & {});
  label: string;
  recorded_at_ms: number | null;
  tool_ended_at_ms?: number;
  generated?: boolean;
  lines: string[];
  disclosures?: TranscriptDisclosure[];
  glyph: string;
  /** `entry_tone`: a semantic colour name, never a colour. */
  tone: string;
  /** Only on tool rows: `running` | `done` | `failed`. */
  tool_status?: 'running' | 'done' | 'failed' | (string & {});
  /** Full call title on an inline tool row. */
  tool_title?: string;
  /** Clipped output shown under an inline tool row before it opens. */
  tool_preview?: BrowserToolPreview;
  diffstats?: BrowserDiffStat[];
}

export interface ToolPreviewLine {
  text?: string;
  error?: string;
}

export interface BrowserToolPreview {
  head: ToolPreviewLine[];
  omitted?: number;
  tail: ToolPreviewLine[];
}

/** `GET /api/v1/conversations/{id}`. */
export interface BrowserTranscript {
  latest_seq: number;
  presentation_key: string;
  window_start_seq: number;
  reset: boolean;
  entries: BrowserTranscriptEntry[];
}

export interface TranscriptCursor {
  position: number;
  stable_id: string;
}

/** `go/internal/client/transcript.go` `HistoryEntry`. */
export interface HistoryEntry {
  tool?: BrowserTranscriptEntry;
  stable_id: string;
  position: number;
  role: string;
  tool_detail_trimmed?: boolean;
  text: string;
  label?: string;
  recorded_at_ms?: number;
}

/** `GET /api/v1/sessions/{id}/history`. */
export interface HistoryPage {
  items: HistoryEntry[];
  before: TranscriptCursor | null;
  frontier: number;
}

/** `GET …/native-agents/{child}/history` without `full`. */
export interface NativeHistoryItem {
  stable_id: string;
  tool_detail_trimmed: boolean;
  position: number;
  role: string;
  text: string;
}

export interface NativeHistoryPage {
  generation: number;
  items: NativeHistoryItem[];
  has_more: boolean;
}

/** `go/internal/core/transcript.go` `TranscriptBody`; internally tagged on `kind`. Payloads are ACP JSON. */
export type TranscriptBody =
  | { kind: 'message'; event: JsonObject }
  | { kind: 'user'; content: JsonObject[] }
  | { kind: 'agent'; chunks: JsonObject[]; streaming: boolean }
  | { kind: 'thought'; chunks: JsonObject[]; streaming: boolean }
  | {
      kind: 'tool';
      call: JsonObject;
      terminal_outputs?: TerminalOutputRecord[];
      terminal_refs?: string[];
      presentation?: JsonObject;
    }
  | {
      kind: 'terminal_output';
      record: TerminalOutputRecord;
      output_line_count?: number;
      first_error_line?: string;
      detail_trimmed?: boolean;
    }
  | { kind: 'plan'; plan: JsonObject }
  | { kind: 'plan_proposal'; proposal_id: string; plan: string }
  | { kind: 'system'; text: string };

/** `PackedText` serializes as a plain string. */
export interface TerminalOutputRecord {
  terminal_id: string;
  output: string;
  truncated?: boolean;
  exit_code?: number;
  signal?: string;
}

/** `go/internal/core/diff.go` `DiffPatch` (camelCase on the wire). */
export interface DiffPatch {
  text: string;
  insertions: number;
  deletions: number;
  created?: boolean;
  truncated?: boolean;
}

/** `go/internal/core/transcript.go` `ChatEntry` as serialized in a tool-detail response. */
export interface ChatEntry {
  start_seq: number;
  seq: number;
  /** `ChatRole` PascalCase: User, Agent, Message, Thought, Tool, Plan, PlanProposal, System. */
  role: string;
  text: string;
  recorded_at_ms: number | null;
  tool_ended_at_ms?: number;
  revision: number;
  message_id: string | null;
  incoming_message?: JsonObject;
  stable_id?: string;
  tool_detail_trimmed?: boolean;
  tool_call_id: string | null;
  tool_status: 'Pending' | 'Running' | 'Completed' | 'Failed' | null;
  tool_summary?: string;
  tool_presentation?: JsonObject;
  tool_input?: JsonValue;
  tool_error?: string;
  tool_content: string[];
  tool_diffstats: string[];
  tool_locations: string[];
  plan: { text: string; status: 'Pending' | 'Running' | 'Completed' | string }[];
  leading_omitted?: boolean;
  raw_only?: boolean;
  ended_after_interrupt?: boolean;
  awaiting_approval?: boolean;
}

/** `GET …/items/{stable_id}/detail`; internally tagged on `status`. */
export type ToolCallDetailResponse =
  | {
      status: 'full';
      stable_id: string;
      entry: ChatEntry;
      body: TranscriptBody;
      call: JsonValue;
      diffs: DiffPatch[];
      terminal_outputs: TerminalOutputRecord[];
    }
  | {
      status: 'unavailable';
      stable_id: string;
      summary: TranscriptBody | null;
      unavailable_reason: string;
    };

export interface DiffStatFile {
  path: string;
  insertions?: number;
  deletions?: number;
  binary: boolean;
}

/** `GET /sessions/{id}/diff?json=true`. */
export interface SessionDiff {
  diff: string;
  base: string;
  head: string;
  head_descends_from_base: boolean | null;
  tracked_files?: DiffStatFile[];
  untracked_files?: string[];
  untracked_total?: number;
}

/** One line of the stream (`server.SessionTerminalFrame`). */
export interface SessionTerminalFrame {
  /** Where `data` begins in everything the shell has printed. */
  offset: number;
  /** Base64 of the output. */
  data: string;
  /** Output before `offset` was not kept: clear the screen first. */
  reset?: boolean;
  /** The shell's exit status; the last frame. */
  exited?: number;
  /** The shell named in the request no longer exists; the last frame. */
  gone?: boolean;
  /** On the first frame: how much the shell had printed when this page attached. Output before it is history. */
  live_from?: number;
}

export interface ViewerClientState {
  draft: string;
  through_event_ordinal: number;
}

export interface PromptHistory {
  /** The matching prompts as written, which picking one puts back. */
  entries: string[];
  /** Each of `entries` as a reader sees it, which the list shows. */
  drawn: string[];
  truncated: boolean;
}

export type PromptHistoryScope = 'session' | 'project' | 'all';

export interface NotificationMessage {
  session_id: string;
  text: string;
}

/** Exactly one selector. */
export type NotificationMessageSelector =
  | { message_id: string }
  | { through: number }
  | { holder: string; request_id: string; raised_at_ms: number };

export interface ViewerPromptImage {
  data_base64?: string;
  mime_type: string;
  width: number;
  height: number;
  attachment?: JsonObject;
}

export interface FileAttachmentRef {
  sha256: string;
  filename: string;
  mime_type: string;
  size: number;
}

/** Untagged: an image or `{ file }`. */
export type UploadedAttachment = ViewerPromptImage | { file: FileAttachmentRef };

/* -------------------------------------------------------------------------- */
/* Consent and suspend                                                        */
/* -------------------------------------------------------------------------- */

export interface CheckoutKey {
  repository_id: string;
  checkout_path: string;
}

/** Match Go's CheckoutKey.ScopedPath before quoting the complete path. */
export function checkoutPath({ repository_id, checkout_path }: CheckoutKey, path = ''): string {
  return [repository_id, checkout_path, path].filter(Boolean).join(':');
}

/** Go's CheckoutKey.DisplayLabel: the label is already visible. */
export function checkoutLabel(checkout: CheckoutKey, label: string): string {
  const name = checkoutPath(checkout);
  return name ? `${visiblePath(name)}: ${label}` : label;
}

export type GitOperationKind = 'Merge' | 'Rebase' | 'CherryPick' | 'Revert' | 'Am' | 'Bisect';

export interface GitOperation {
  checkout: CheckoutKey;
  kind: GitOperationKind;
}

export type UntrackedConsent = 'None' | 'Any';
export type OperationConsent = 'None' | 'Any';

/** `go/internal/core/suspend_consent.go` `SuspendConsent`. */
export interface SuspendConsent {
  interrupt?: boolean;
  discard_untracked?: UntrackedConsent;
  abort_operations?: OperationConsent;
  without_checkpoint?: boolean;
  confirm_no_checkpoint?: boolean;
  history_only?: boolean;
}

export interface UntrackedPath {
  checkout: CheckoutKey;
  path: string;
}

export interface SuspendUntrackedStash {
  checkout: CheckoutKey;
  commit: string;
  message: string;
}

export interface KeepDir {
  session_id?: string;
  checkout: CheckoutKey;
  path: string;
  /** The exact path, percent-encoded, when `path` cannot hold it. */
  encoded_path?: string;
  title: string;
}

export interface SuspendBlocker {
  kind: string;
  paths: string[];
  remedy: string;
}

export interface ExistingCheckpointSummary {
  verified: boolean;
  created_at?: string;
  age_seconds?: number;
}

export interface DryRunEstimate {
  git_delta_bytes?: number;
  git_delta_unavailable_reason?: string;
  session_state_bytes?: number;
  keep_dir_bytes: number;
  transfer_route?: string;
}

export interface ListedEntry {
  name: string;
  /** The entry's exact path, percent-encoded, when text cannot hold it. */
  encoded_path?: string;
  kind: 'file' | 'directory' | 'symlink' | 'other';
  size: number;
  modified: string | null;
  target?: string;
}

export interface SessionListing {
  path: string;
  entries: ListedEntry[];
  total?: number;
}

export interface SuspendPreflight {
  session_id: string;
  untracked: UntrackedPath[];
  nested_repositories: UntrackedPath[];
  untracked_stashes: SuspendUntrackedStash[];
  keep_dirs: KeepDir[];
  keep_dir_bytes?: number;
  /** Part of `.mj/keep` could not be read, so `keep_dir_bytes` is a minimum. */
  keep_dir_bytes_incomplete?: boolean;
  /** The paths in a Move's `skip_keep_sizes` whose size is a minimum. */
  incomplete_skip_keep_paths?: string[];
  operations: GitOperation[];
  raw: boolean;
  interrupting: boolean;
  children_not_handed_back: string[];
  owning_children_to_suspend?: number;
  blockers: SuspendBlocker[];
  existing_checkpoint?: ExistingCheckpointSummary;
  dry_run?: DryRunEstimate;
}

export interface SuspendPreflightQuery {
  dry_run?: boolean;
  without_checkpoint?: boolean;
  history_only?: boolean;
}

/* -------------------------------------------------------------------------- */
/* Containers, moves, resume                                                  */
/* -------------------------------------------------------------------------- */

export interface ContainerSettingsChange {
  resource_allocation: SessionResourceAllocation | null;
  mounts: AdditionalMountWire[];
  forgotten_mount_sources?: string[];
}

export interface ContainerUpgradePreview {
  session_id: string;
  source_container_id: string;
  current_image: string;
  current_image_id: string;
  target_image: string;
  target_image_id: string | null;
  available: boolean;
  retained_mounts: string[];
  warning: string;
  settings?: ContainerSettingsChange;
}

export interface ContainerUpgradeRequest {
  selection: ContainerUpgradePreview;
  acknowledge_writable_layer_loss: boolean;
}

export interface MaterializedQueuedPrompt {
  command_id: string;
  kind?: QueuedCommandKind;
  content: JsonObject[];
  queued_at_ms: number;
  accepted_ordinal?: number;
}

export interface RawConversionPreview {
  checkout: string;
  destination: string;
  branch: string | null;
  fetch_url: string;
  push_urls: string[];
  default_branch: string;
  unpushed_commits: number;
  staged_files: number;
  unstaged_files: number;
  untracked_files: number;
  untracked_bytes: number;
  host_checkout_retained: boolean;
  capture_description?: string;
}

export interface MoveSelection {
  consent?: SuspendConsent;
  skip_keep_paths?: string[];
  clear_resource_allocation?: boolean;
  /** Consumed during Move preparation. */
  inherit_worker_choices?: boolean;
  session_id: string;
  profile_id?: string | null;
  target_template_id?: string | null;
  additional_mounts?: AdditionalMountWire[] | null;
  resource_allocation?: SessionResourceAllocation | null;
  subagents?: SubagentPolicy;
  oracle_choice?: SubagentChoice | null;
}

export interface MovePreparation {
  container_resize?: boolean;
  recovery_hint?: string | null;
  container_upgrade?: ContainerUpgradePreview;
  destination_checks?: DestinationChecks;
  route_preview?: RoutePreview;
  suspend_preflight?: SuspendPreflight;
  suspend_preflight_failure?: { detail?: string };
  /** `[path, bytes]` pairs. */
  skip_keep_sizes?: [string, number][];
  source_unavailable?: boolean;
  source_recovery?: { created_at: string; live_checkpoint: boolean };
  in_place?: boolean;
  stops_subagents?: boolean;
  conversion?: RawConversionPreview;
  selection: MoveSelection;
  sized_by_destination_default?: boolean;
  /** What a bare destination drops from the saved session, worded for the request's language. */
  dropped_settings?: string;
  source_profile_id: string;
  source_target_template_id: string;
  cross_harness: boolean;
  active: boolean;
  queued_commands: MaterializedQueuedPrompt[];
  /** Work the agent never received; always sent after the move, whatever the queue choice. */
  carried_commands?: MaterializedQueuedPrompt[];
  locked_queue?: ResumeQueueDisposition;
  fingerprint: string;
  operation_id: string;
}

export interface MoveSessionRequest {
  expected_provider?: QuotaProvider;
  preparation: MovePreparation;
  queue?: ResumeQueueDisposition | null;
  acknowledge_interruption: boolean;
}

/** `POST /api/v1/preflight/resume` request. */
export interface PreflightResumeRequest {
  profile_id?: string;
  session_id: string;
  target_id: string;
}

/** Internally tagged on `kind`, kebab-case. */
export type PreflightResume =
  | { kind: 'ready' }
  | { kind: 'converting-raw-checkout'; preview: RawConversionPreview }
  | {
      /** An attached session whose recorded working directory is confirmed gone on a bare target. */
      kind: 'missing-directory';
      original_directory: string;
      target_id: string;
      /** Omitted when false. */
      has_saved_uncommitted_edits?: boolean;
    }
  | { kind: 'unavailable'; detail: string };

/* -------------------------------------------------------------------------- */
/* Launch, projects, preflight                                                */
/* -------------------------------------------------------------------------- */

export interface LaunchProfile {
  id: string;
  harness: string;
}

export interface LaunchRepository {
  id: string;
  github?: string;
  destination: string;
}

export interface LaunchBundle {
  id: string;
  primary_repository: string;
  repositories: LaunchRepository[];
}

export interface LaunchHost {
  id: string;
  label: string;
  targets: string[];
  stale: boolean;
  refreshing: boolean;
  has_error: boolean;
}

export interface LaunchTarget {
  id: string;
  kind: string;
  offers_attached_directories: boolean;
  requires_project_directory: boolean;
  availability: LaunchAvailability;
  unavailable_reason?: string;
  runtime_missing?: boolean;
  default_candidate?: boolean;
  host?: string;
}

/** `go/internal/server/server_api_types.go` `LaunchDefault`. */
export interface LaunchDefault {
  bundle_id?: string;
  profile_id: string;
  target_id: string;
}

export interface RecentBundle {
  bundle_id: string;
  last_activity_at_ms: number;
}

export interface LaunchOptions {
  revision: number;
  primary_configured?: boolean;
  profiles: LaunchProfile[];
  targets: LaunchTarget[];
  bundles: LaunchBundle[];
  recent_bundles?: RecentBundle[];
  hosts?: LaunchHost[];
  default?: LaunchDefault;
}

/** `RepositoryIdentity`: externally tagged, snake_case. */
export type RepositoryIdentity =
  | { github: [string, string] }
  | { network: string }
  | { local: string }
  | { remote_directory: { host: string; root: string } };

export interface ProjectRepository {
  id: string;
  github?: string;
  mbx_namespace?: string;
  local?: string;
  destination: string;
  git_ref?: string;
}

export interface ProjectBundle {
  primary_repo: string;
  repositories: ProjectRepository[];
}

export interface ProjectBundleSnapshot {
  bundle: ProjectBundle;
  identities: Record<string, RepositoryIdentity>;
  /** Network clone sources; opaque to the browser. */
  network_sources?: Record<string, JsonValue>;
  plain_directories?: string[];
}

export interface SavedProject {
  bundle_id: string;
  name: string;
  project: ProjectBundleSnapshot;
}

export interface ProjectLocation {
  host: string;
  directory: string;
  checkout_root: string;
  repository_root: string;
  identity: RepositoryIdentity;
  seen_at: string;
}

/** Internally tagged on `state`. */
export type ProjectCatalogStatus =
  | { state: 'ready' }
  | { state: 'refreshing' }
  | { state: 'failed'; errors: string[] };

export interface ProjectCatalogView {
  projects: SavedProject[];
  locations: ProjectLocation[];
  status: ProjectCatalogStatus;
}

/**
 * `POST /api/v1/projects/create` body. `target_id` and `directory` come
 * together, for a target that runs in a folder on a machine.
 */
export interface CreateProjectRequest {
  repository: string;
  public?: boolean;
  use_existing?: boolean;
  target_id?: string;
  directory?: string;
}

export interface CreatedProject {
  /** `owner/name`. */
  repository: string;
  project?: SavedProject | null;
  directory?: string | null;
}

/** The refusal code for a repository that is already on GitHub. */
export const GITHUB_REPOSITORY_EXISTS = 'github_repository_exists';

/** `POST /api/v1/projects/discover` body; internally tagged on `kind`. */
export type ProjectDiscoveryRequest =
  | { kind: 'github'; query: string }
  | { kind: 'directory'; path: string; filter?: string };

export interface ProjectEntry {
  name: string;
  source: string;
  description: string;
  kind: 'repository' | 'directory';
}

export interface ProjectDiscovery {
  entries: ProjectEntry[];
  directory: string | null;
  parent: string | null;
  truncated: boolean;
}

export type CompletionKind = 'directories' | 'any';

export interface CompletePathRequest {
  target_id?: string;
  prefix: string;
  kind?: CompletionKind;
}

export interface PathCompletion {
  candidates: string[];
  insert?: string;
  truncated: boolean;
}

export type CreateBundleRequest =
  | { source: string; sources?: undefined }
  | { sources: string[]; source?: undefined };

/** The answer to a request with `include_project: true`, which
 * `createBundle` always sends. */
export interface CreateBundleResponse {
  notice?: string;
  bundle_id: string;
  project: SavedProject;
}

/** `go/internal/core/state.go` `ManagedWorktreeOptions`. */
export interface ManagedWorktreeOptions {
  available: boolean;
  default_create: boolean;
}

/** `go/internal/core/local_git.go` `LocalRemoteRepair`. */
export interface LocalRemoteRepair {
  path: string;
  branch: string;
  missing_remote: string;
  replacement_remote: string;
  fetch_url: string;
  push_urls: string[];
}

/** `go/internal/client/daemon.go` `PreflightRepository`. */
export interface PreflightRepository {
  id: string;
  fetch_url: string;
  default_branch: string;
  push_urls: string[];
}

export interface NewSessionPreflightRequest {
  additional_mounts?: AdditionalMountWire[];
  remote_repairs?: LocalRemoteRepair[];
  workspace_id?: string;
  profile_id: string;
  bundle_id: string;
  target_id: string;
  project_directory?: string | null;
}

export interface PreflightNew {
  project_directory?: string;
  /** Why a bare-target directory is not a committed Git checkout; omitted or empty when it is one. */
  plain_directory?: string;
  managed_worktree: ManagedWorktreeOptions;
  remote_repairs: LocalRemoteRepair[];
  dirty_repositories: string[];
  remote_repositories: PreflightRepository[];
  local_changes_excluded: boolean;
  review_notice?: string;
}

export interface ModelOption extends SessionConfigChoice {
  harness?: string;
  harness_name?: string;
}

export interface SubagentOptions {
  models: ModelOption[];
  pending?: string[];
  failed?: string[];
  efforts: SessionConfigChoice[];
  unavailable: string[];
}

/* -------------------------------------------------------------------------- */
/* Wiki                                                                       */
/* -------------------------------------------------------------------------- */

export interface WikiRow {
  id: string;
  tool: string;
  project: string;
  title: string;
  started: string | null;
  ended?: string | null;
  msgs: number;
  preview: string | null;
  archived: boolean;
  native_id: string | null;
  snippet: string | null;
  hel_session_id: string | null;
  target?: string | null;
  profile?: string | null;
  harness?: string | null;
}

export interface WikiStatus {
  state: WikiIndexState;
  error?: string;
}

export interface WikiSearchPage {
  rows: WikiRow[];
  status: WikiStatus;
}

export type WikiSyncOutcome = 'succeeded' | { failed: string };

export interface WikiSyncProgress {
  phase: string;
  tool: string;
  adapter: number;
  adapters: number;
  done: number;
  total: number | null;
}

export interface WikiSyncStatus {
  epoch: string;
  version: number;
  requested: number;
  started: number;
  finished: number;
  successful: number;
  outcome: WikiSyncOutcome | null;
  running: WikiSyncProgress | null;
  target: number | null;
}

export interface WikiSessionInfo {
  wiki_id: string;
  tool: string;
  path: string;
  status: WikiSessionStatus;
  mjolnir_session_id?: string | null;
  profile_id?: string | null;
  target_template_id?: string | null;
  harness?: string | null;
  title: string;
  project: string;
  nothing_to_restore?: boolean;
}

export interface WikiBrief {
  markdown: string;
}

export interface WikiHitBlock {
  role: 'user' | 'assistant' | 'tool' | (string & {});
  text: string;
  hits: [number, number][];
  omitted_before: number;
  truncated: boolean;
}

export interface WikiHitTranscript {
  blocks: WikiHitBlock[];
  omitted_after: number;
}

export interface WikiRestoreBody {
  workspace_id?: string;
  profile_id: string;
  target_id: string;
  project_directory?: string;
  model?: string;
  effort?: string;
  additional_mounts?: AdditionalMountWire[];
  resource_allocation?: SessionResourceAllocation;
  include_registration?: boolean;
}

export interface WikiRestoreResponse {
  session_id: string;
  notice?: string;
  registered?: JsonObject;
}

/* -------------------------------------------------------------------------- */
/* Settings, git identity, push                                               */
/* -------------------------------------------------------------------------- */

export interface GuardianGpuDevice {
  index: number;
  name: string;
}

export interface GuardianProviderStats {
  harness: string;
  display_name: string;
  total_reviews: number;
  local_reviews: number;
  stage2_reviews: number;
  local_scored: number;
  avg_local_latency_ms?: number | null;
  p50_local_latency_ms?: number | null;
}

export interface GuardianStats {
  providers: GuardianProviderStats[];
  total_reviews: number;
  local_reviews: number;
  stage2_reviews: number;
  local_scored: number;
  avg_local_latency_ms?: number | null;
  p50_local_latency_ms?: number | null;
}

export interface GuardianStatsResponse {
  stats: GuardianStats;
  available_gpus: GuardianGpuDevice[];
}

export type SettingsControl =
  | { control: 'page'; summary: string }
  | { control: 'checkbox'; checked: boolean }
  | { control: 'choice'; value: JsonValue; choices: { value: JsonValue; label: string }[] }
  | { control: 'text'; value: string; placeholder: string; number: boolean }
  | { control: 'hidden' }
  | { control: 'read_only'; text: string };

export type SettingsRow = { path: string[]; label: string; help?: string } & SettingsControl;

export interface SettingsGroup {
  heading?: string;
  rows: SettingsRow[];
}

export interface SettingsAction {
  id: string;
  label: string;
  disabled_reason?: string;
}

export interface SettingsAddEntry {
  label: string;
  named: boolean;
  prompt?: string;
}

export interface ManagedHarnessChoice {
  kind: string;
  name: string;
  description: string;
  key_variable?: string;
  login: boolean;
}

export interface SettingsPage {
  path: string[];
  breadcrumb: string[];
  help: string;
  groups: SettingsGroup[];
  actions?: SettingsAction[];
  add?: SettingsAddEntry | null;
  managed_setup?: ManagedHarnessChoice[];
  removable: boolean;
  notices?: string[];
}

export interface SettingsDocument {
  warnings?: string[];
  original: JsonValue;
  draft: JsonValue;
  page: SettingsPage;
}

export interface SettingsPageResponse {
  page: SettingsPage;
  subagent_options: JsonValue;
  reviewer_options: JsonValue;
}

export interface ManagedProfileResponse extends SettingsDocument {
  profile_id: string;
  sign_in: boolean;
}

export type ProfileLoginStatus =
  | 'SignedIn'
  | 'Expired'
  | 'SignedOut'
  | { NotRequired: string }
  | { Unknown: string };

export type ProfileLoginStatuses = Record<string, ProfileLoginStatus>;

export type SettingsEdit =
  | { kind: 'set'; path: string[]; text?: string; choice?: JsonValue }
  | { kind: 'toggle'; path: string[] }
  | { kind: 'add'; path: string[]; name?: string }
  | { kind: 'remove'; path: string[] }
  | { kind: 'action'; id: string };

export interface SettingsEditResponse {
  draft: JsonValue;
  page: SettingsPage;
  notice?: string;
  warning?: string;
  error?: string;
}

export interface GitIdentity {
  name: string | null;
  email: string | null;
  per_directory: boolean;
}

export interface PushSubscriptionJson {
  endpoint: string;
  keys: { p256dh: string; auth: string };
  expirationTime?: number | null;
}

export interface PushKey {
  public_key: string;
}

/** `mj-store` `push_device_status`. */
export interface PushDeviceStatus {
  subscribed: boolean;
  error: string | null;
}

export interface AuthSessionStatus {
  signed_in: boolean;
}

/* -------------------------------------------------------------------------- */
/* ControllerAction (POST /api/v1/actions)                                    */
/* -------------------------------------------------------------------------- */

export interface NewSessionAction {
  action: 'new';
  remember_container_size?: boolean;
  create_managed_worktree?: boolean | null;
  at?: string;
  branch?: string;
  base?: string;
  no_later_history?: boolean;
  subagents?: SubagentPolicy | null;
  oracle_choice?: SubagentChoice;
  review?: SessionReview | null;
  no_project_memory?: boolean;
  no_github_events?: boolean;
  no_github_credentials?: boolean;
  notifications_ignored?: boolean;
  workspace_id?: string;
  profile_id?: string;
  bundle_id: string;
  target_id: string;
  additional_mounts?: AdditionalMountWire[];
  resource_allocation?: SessionResourceAllocation;
  title?: string | null;
  project_directory?: string | null;
  dirty_ack?: string[];
}

/** `destroy` is deliberately absent: it is `#[serde(skip)]`; use `destroySession`. */
export type ControllerAction =
  | { action: 'ask-decision-question'; session_id: string; decision_id: string; request_id: string; question: string }
  | { action: 'respond-decision'; session_id: string; decision_id: string; kind: DecisionResponseKind; option_id?: string; note?: string }
  | { action: 'push-subscribe'; subscription: PushSubscriptionJson }
  | { action: 'push-renew'; old_endpoint: string; subscription: PushSubscriptionJson }
  | { action: 'push-unsubscribe'; endpoint: string }
  | { action: 'push-test'; endpoint: string }
  | { action: 'priority-action'; priority_action: PriorityActionRequest }
  | { action: 'dismiss-notification'; session_id: string; target: NotificationDismissal }
  | { action: 'dismiss-launch-failure'; id: string }
  | { action: 'set-session-notifications-ignored'; work_complete_only?: boolean; session_id: string; ignored: boolean }
  | { action: 'record-operator-activity' }
  | { action: 'set-operator-away'; away: boolean }
  | { action: 'turn-control'; session_id: string; command: RelayCommand }
  | NewSessionAction
  | { action: 'rename'; session_id: string; title: string }
  | { action: 'interrupt-turn'; session_id: string }
  | { action: 'set-config'; session_id: string; key: string; value: string }
  | { action: 'set-plan-mode'; session_id: string; active: boolean }
  | { action: 'change-workspace'; session_id: string; workspace_id: string }
  | {
      action: 'set-container-settings';
      session_id: string;
      resource_allocation?: SessionResourceAllocation | null;
      mounts?: AdditionalMountWire[];
    }
  | { action: 'restart'; session_id: string; acknowledge_container_recreation?: boolean }
  | { action: 'upgrade-container'; request: ContainerUpgradeRequest }
  | { action: 'interrupt-all'; session_id: string }
  | { action: 'refresh-quota'; profile_id: string }
  | { action: 'check-availability' }
  | { action: 'refresh-capacity'; target_id: string }
  | {
      action: 'resume';
      session_id: string;
      workspace_id: string;
      profile_id: string;
      target_id: string;
      queue: ResumeQueueDisposition;
      additional_mounts?: AdditionalMountWire[] | null;
      resource_allocation?: SessionResourceAllocation | null;
      /** A replacement for a confirmed-missing working directory; the validated, canonical path. */
      project_directory?: string;
      /** Sent only when the person opted in. */
      restore_uncommitted_edits?: boolean;
    }
  | { action: 'move'; request: MoveSessionRequest }
  | { action: 'open'; session_id: string }
  | {
      action: 'prompt';
      command_id?: string;
      dismiss_priority_item?: string;
      session_id: string;
      text: string;
      images?: ViewerPromptImage[];
      files?: FileAttachmentRef[];
    }
  | { action: 'run-shell'; command_id?: string; session_id: string; command: string }
  | { action: 'cancel-shell'; session_id: string; shell_command_id: string }
  | {
      action: 'suspend';
      session_id: string;
      interrupt?: boolean;
      discard_untracked?: UntrackedConsent;
      abort_operations?: OperationConsent;
      without_checkpoint?: boolean;
      confirm_no_checkpoint?: boolean;
      history_only?: boolean;
    }
  | { action: 'cancel'; session_id: string }
  | { action: 'cancel-container-upgrade'; session_id: string }
  | { action: 'start-review'; session_id: string }
  | { action: 'remove-queued-prompt'; session_id: string; queue_id: string }
  | {
      action: 'respond-elicitation';
      session_id: string;
      elicitation_id: string;
      response: ElicitationResponse;
    };

/** Accepted actions can carry a notice or a container preview. */
export interface ActionResult {
  accepted: true;
  notice?: string;
  preview?: ContainerUpgradePreview;
  priority_action?: PriorityActionResult;
}

/* -------------------------------------------------------------------------- */
/* Mount normalization                                                        */
/* -------------------------------------------------------------------------- */

/**
 * Read a mount from the wire: `access ?? (read_only ? 'ro' : 'cow')`
 * (`go/internal/core/targets.go` `AdditionalMountRepr`).
 */
export function normalizeMountAccess(mount: AdditionalMountWire | AdditionalMount): AdditionalMount {
  const access: MountAccess =
    mount.access ?? ((mount as AdditionalMountWire).read_only ? 'ro' : 'cow');
  return { source: mount.source, destination: mount.destination, access };
}

/**
 * Write a mount in the exact wire form. Rust's `AdditionalMountRepr` denies
 * unknown fields and reads `read_only` as the legacy flag, so `ro` and `cow`
 * stay in the legacy shape older daemons understand and only `rw` adds
 * `access`.
 */
export function serializeAdditionalMount(mount: AdditionalMount | AdditionalMountWire): AdditionalMountWire {
  const { source, destination, access } = normalizeMountAccess(mount);
  switch (access) {
    case 'ro':
      return { source, destination, read_only: true };
    case 'cow':
      return { source, destination, read_only: false };
    case 'rw':
      return { source, destination, read_only: false, access: 'rw' };
  }
}

/* -------------------------------------------------------------------------- */
/* Interning                                                                  */
/* -------------------------------------------------------------------------- */

export class UnknownInternedReferenceError extends Error {
  readonly field: string;
  constructor(field: string) {
    super(`Unknown runtime interned reference for ${field}`);
    this.name = 'UnknownInternedReferenceError';
    this.field = field;
  }
}

/**
 * Expand the five `*_ref` fields of a wire row from the interned table.
 * A missing key means the stream is out of step and a fresh snapshot is
 * required, which callers detect by the error class.
 */
export function resolveSessionInterned(
  row: WireSessionRow,
  interned: InternedTable | ReadonlyMap<string, JsonValue>,
): SessionRow {
  const lookup = (key: string): JsonValue | undefined =>
    interned instanceof Map ? interned.get(key) : (interned as InternedTable)[key];
  const resolved: Record<string, unknown> = { ...row };
  for (const field of INTERNED_FIELDS) {
    const refField = `${field}_ref`;
    if (!Object.hasOwn(resolved, refField)) continue;
    const key = resolved[refField];
    const value = typeof key === 'string' ? lookup(key) : undefined;
    if (value === undefined) throw new UnknownInternedReferenceError(field);
    if (Object.hasOwn(resolved, field)) {
      throw new Error(`Runtime row contains both ${field} and ${refField}`);
    }
    resolved[field] = value;
    delete resolved[refField];
  }
  return resolved as unknown as SessionRow;
}

export type CostUsdTicks = { Ok: number } | { Err: null };
export interface UsageReportQuery { provider?: string; profile?: string; hour_start_ms?: number; hour_starts_ms?: number[]; include_suspended?: boolean }
export interface UsageCoverage { recorded_turns: number; full_turn_reports: number; last_request_reports: number; unspecified_reports: number; missing_reports: number; unfinished_turns?: number; provider_cost_turns?: number; estimated_cost_turns?: number; missing_cost_turns?: number }
export interface ModelUsageEstimate { model: string | null; totals: Record<string, { tokens: number; reported_turns: number }>; unreported_turns?: number; cost_usd_ticks: CostUsdTicks }
export interface ProfileRoleUsageEstimate { profile: string | null; role: string; models: ModelUsageEstimate[]; cost_usd_ticks: CostUsdTicks }
export interface InternalInferenceUsageEstimate { profile: string; purpose: string; calls: number; models: ModelUsageEstimate[]; cost_usd_ticks: CostUsdTicks }
export interface SessionUsageReport {
  since_ms: number; until_ms: number;
  hours: { start_ms: number; known_cost_usd_ticks: number; has_unknown_cost: boolean }[];
  profiles: string[];
  profile_providers?: Record<string, string>;
  sessions: { session_id: string; title: string; profile: string; suspended: boolean; subagent_count: number; models: ModelUsageEstimate[]; coverage: UsageCoverage; cost_usd_ticks: CostUsdTicks }[];
  agent_usage?: { role: string; models: ModelUsageEstimate[]; cost_usd_ticks: CostUsdTicks }[];
  profile_usage?: { profile: string | null; coverage: UsageCoverage; cost_usd_ticks: CostUsdTicks }[];
  profile_role_usage?: ProfileRoleUsageEstimate[];
  role_changes?: { id: number; changed_at_ms: number; summary: string }[];
  internal_usage?: InternalInferenceUsageEstimate[];
  quota_usage?: { profile: string; no_allowance?: boolean; consumed_basis_points: number | null; covered_seconds?: number; partial: boolean; monthly_price_usd: number | null; plan_weights?: { price_basis_points: number; price_seconds: number } }[];
  live_quota_usage?: Record<string, NonNullable<SessionUsageReport['quota_usage']>[number]>;
  quota_projections?: { profile_id: string; window_label: string; is_short_window?: boolean; is_weekly_window?: boolean; remaining_percent: number; resets_at_epoch_seconds: number | null; observed_pct_per_hour: number | null; sustainable_pct_per_hour: number | null; pace_ratio: number | null; projected_exhaustion_epoch_seconds: number | null }[];
  cost_usd_ticks: CostUsdTicks;
}

/* -------------------------------------------------------------------------- */
/* Phone access and dictation (signed-in viewers only)                        */
/* -------------------------------------------------------------------------- */

/**
 * How another device reaches this daemon's Web UI (`client.WebViewerAccess`,
 * externally tagged). `Ready.qr_login_url` signs a device in by itself and is
 * present only when the Web UI is served over HTTPS; `viewer_code` is the
 * six-digit code the sign-in page asks for.
 */
export type WebViewerAccess =
  | 'Starting'
  | {
      Ready: {
        viewer_url: string;
        viewer_code: string;
        qr_login_url: string | null;
        /** Why the Web UI is not reachable from other devices, when it is not. */
        fallback_reason: string | null;
      };
    }
  | { Failed: { address: string; message: string; port_conflict: boolean } }
  | { Unavailable: string };

/**
 * What the daemon would transcribe a recording with (`client.TranscriptionStatus`):
 * a Codex profile's ChatGPT login, a Codex profile's OpenAI API key, or the
 * speech engine it runs on its own machine, which it downloads the first time.
 */
export interface TranscriptionStatus {
  backend: 'chatgpt' | 'openai_api_key' | 'local' | 'none';
  /** For the local backend; empty otherwise. `missing` means the next transcription downloads it. */
  local_engine: 'installed' | 'installing' | 'missing' | '';
  /** Size of that download, while the local engine is not installed. */
  download_bytes: number;
  /** Why nothing can transcribe, for the backend `none`. */
  reason: string;
}

export interface ViewerSessionsQuery {
  scope: 'suspended' | 'stopped' | 'search' | 'children';
  workspace_id?: string;
  parent_id?: string;
  child_kind?: 'subagent' | 'reviewer';
  q?: string;
  limit?: number;
  cursor?: string;
}
export interface ViewerSessionsResponse {
  sessions: WireSessionRow[];
  interned?: InternedTable;
  total: number;
  has_more: boolean;
  next_cursor?: string;
}
export interface ViewerSessionsPage extends Omit<ViewerSessionsResponse, 'sessions' | 'interned'> {
  sessions: SessionRow[];
}

type QueuedCommandKind =
  | 'prompt'
  | { set_config: { key: string; value: string } }
  | { set_session_mode: { mode_id: string } }
  | 'restore_execution_mode';
