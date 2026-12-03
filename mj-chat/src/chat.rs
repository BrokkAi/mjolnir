//! Minimal full-screen chat for one persistent Hel worker.
//!
//! The view state lives here; the concerns around it are split into
//! submodules: [`input`] edits the composer, [`history`] recalls earlier
//! prompts, [`autocomplete`] parses and completes slash commands,
//! [`transcript`] projects and draws the conversation, [`remote`] runs the
//! relay operations a key press asks for, and [`active`] wires a live session
//! to all of them.

mod active;
mod attachments;
mod autocomplete;
mod composer;
mod config_picker;
pub use composer::{LiveComposer, StartupPrompt};
mod earlier;
mod elicitation;
mod feedback;
mod history;
mod input;
mod pasted_paths;
mod remote;
pub(crate) mod rendering;
mod submissions;
pub(crate) mod transcript;
mod turn_review;

#[cfg(test)]
mod test_support;

use std::cell::RefCell;
use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::sync::Arc;

use agent_client_protocol::v1::schema::{
    AvailableCommand, ContentBlock, SessionConfigOption, SessionModeState, SessionUpdate,
};
use crossterm::event::{
    Event, KeyCode, KeyEvent, KeyEventKind, KeyEventState, KeyModifiers, MouseButton, MouseEvent,
    MouseEventKind,
};
use ratatui::Frame;
use ratatui::layout::{Position, Rect};
use ratatui::style::Color;
use ratatui::text::Line;

use crate::clipboard::{ClipboardContent, ClipboardImage};
use crate::components::{ControlKind, Form, Interaction};
use crate::selection::{FrameSurfaces, SelectionRange};
use crate::text_input;
pub use mj_core::acp::PlanControl;
use mj_core::acp::SessionConfigChoice;
use mj_core::acp::surface::{AcpSessionSurface, PlanControlError};
use mj_core::acp::{RuntimeEvent, plan_review_carries_native_feedback};
use mj_core::attachment::MAX_IMAGES;
use mj_core::clock::epoch_seconds;
use mj_core::config::{Config, HarnessKind};
use mj_core::elicitation::ElicitationValue;
use mj_core::elicitation::{ElicitationRequest, ElicitationResponse};
use mj_core::state::{
    MaterializedExecutionState, MaterializedQueuedPrompt, MaterializedSession, QueuedCommandKind,
    SessionRecord, TranscriptBody, TranscriptItem,
};

use mj_core::relay::{
    ActiveAgentTerminal, SequencedEvent, WorkerEvent, WorkerPhase, WorkerSnapshot,
};
#[cfg(test)]
use mj_core::transcript::PlanStatus;
use mj_transcript::transcript::{
    ChatEntry, ChatRole, apply_runtime_event_to_entries, apply_session_update_to_entries,
};

use autocomplete::{
    Autocomplete, CommandChoice, LocalCommand, builtin_command_choices, parse_local_command,
    prompt_invokes_command,
};
use config_picker::ConfigPicker;
use elicitation::ElicitationDialog;
pub use elicitation::{ElicitationDraft, ElicitationSurface};
use history::HistorySearch;
#[cfg(test)]
use rendering::voice_button_area;
use rendering::{TranscriptRenderMode, sanitize_terminal_text};
pub use rendering::{truncate_line_to_width, wrap_styled_line};
use transcript::{
    ToolDiffstatRequest, TranscriptAnchor, TranscriptClickTarget, TranscriptLinkFrame,
    TranscriptRenderCache, TranscriptScrollbarState, TranscriptSelectionSpace,
    materialized_chat_entries_reusing,
};
use turn_review::{TurnReview, TurnReviewIntent};

const MOUSE_SCROLL_ROWS: usize = 3;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum VoiceControl {
    Microphone,
}

/// Controls owned by the background-task dialog. The index is only a
/// frame-local form identity; the task's opaque id is what crosses the remote
/// boundary and is retained in pending state.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum BackgroundTaskControl {
    Stop(usize),
}

fn voice_form() -> Form<VoiceControl> {
    let mut form = Form::new();
    form.declare(VoiceControl::Microphone, ControlKind::Button);
    form.end_frame(VoiceControl::Microphone);
    form
}

/// Nonblocking host bridge shared by all Prompt editor requests.
pub type ChatDaemonSender = tokio::sync::mpsc::UnboundedSender<ChatDaemonRequest>;

pub use active::{ActiveChat, ChatDaemonRequest, ChatInstance, PreparedChat};
pub use transcript::{
    TAIL_SEED_ITEMS, ToolDisplay, TranscriptPosition, TranscriptSnapshot, format_event_time,
    render_agent_message_head, render_agent_message_tail,
};
pub use turn_review::TurnReviewIntent as TurnReviewRequest;

pub use attachments::{AttachedFile, CHAT_DRAFT_PREFIX, PromptFile, PromptImage, PromptPayload};

/// What `/review status` reports, on every surface.
///
/// It answers the two questions a person actually has: does review run before
/// push, and is one being reviewed right now.
#[must_use]
pub fn review_status_line(review: &mj_core::config::ReviewConfig, open: bool) -> String {
    let armed = match review.trigger() {
        mj_core::config::ReviewTrigger::Push => "Review trigger is before push",
        mj_core::config::ReviewTrigger::Off => "Automatic review is off; /review reviews commits",
    };
    let count = review.reviewers.len();
    let armed = if count == 0 {
        format!("{armed}; no reviewers")
    } else {
        format!(
            "{armed}; {count} reviewer{}",
            if count == 1 { "" } else { "s" }
        )
    };
    if open {
        format!("{armed}. A review is open now.")
    } else {
        armed
    }
}

/// Where a host surface has told the chat to draw itself.
///
/// `transcript` and `prompt` are the *outer* rectangles including each block's
/// border. While busy, the transcript's last row holds activity above the
/// prompt. `footer` is `Some` only when the host wants the chat to own the
/// footer row, which it does while the composer has focus. `overlay` is the
/// rectangle this conversation owns: dialogs and the autocomplete popup are
/// centred and clamped inside it rather than inside the bands above.
/// `title_controls` is how many columns the host draws its own chips into at
/// the right of the transcript's title row, which the title must stop short
/// of. `pane_focused` says the host has given this pane the keyboard and wants
/// the transcript's border drawn in the focused style; a host with a single
/// pane leaves it clear.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ChatRegions<'a> {
    pub transcript: Rect,
    pub prompt: Rect,
    pub footer: Option<ChatFooter<'a>>,
    pub overlay: Rect,
    pub title_controls: u16,
    /// How many columns the host draws its own label into at the left of the
    /// transcript's title row. The title starts after them, so the label does
    /// not cover the title's first words.
    pub title_lead: u16,
    pub pane_focused: bool,
}

/// The footer area and global hints supplied by the host's command registry.
///
/// `banner` replaces the groups entirely while the host is in the middle of
/// something the row has to report instead, such as a pending prefix chord.
/// It is borrowed so the whole structure stays `Copy`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ChatFooter<'a> {
    pub area: Rect,
    pub chords: &'a [&'a str],
    /// The words that lead the chord group — `ctrl+b then `. The renderer
    /// puts them on the first chord that fits, so a narrow row never shows
    /// chord keys as if they were plain keys.
    pub chord_prefix: &'a str,
    pub functions: &'a [&'a str],
    pub banner: Option<&'a Line<'static>>,
}

/// The local form state saved while the dashboard attaches another session.
/// The reviewer metadata is part of the identity because reviewer answers are
/// delivered to a different harness than primary-agent answers.
#[derive(Debug, Clone, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct ChatElicitationDraft {
    form: ElicitationDraft,
    reviewer: bool,
    reviewer_role: Option<String>,
}

/// A logical form target, independent of presentation and editable values.
#[derive(Debug, Clone, PartialEq)]
struct ElicitationIdentity {
    request: ElicitationRequest,
    reviewer: bool,
    reviewer_role: Option<String>,
}

impl ChatElicitationDraft {
    fn identity(&self) -> ElicitationIdentity {
        ElicitationIdentity {
            request: self.request().clone(),
            reviewer: self.reviewer,
            reviewer_role: self.reviewer_role.clone(),
        }
    }
    #[must_use]
    pub fn matches(&self, request: &ElicitationRequest) -> bool {
        self.form.matches(request)
    }

    pub(super) fn request(&self) -> &ElicitationRequest {
        // This accessor stays crate-private; hosts only need `matches` while
        // ChatState uses it to reconcile delayed reviewer streams.
        self.form.request()
    }

    #[must_use]
    pub fn reviewer(&self) -> bool {
        self.reviewer
    }

    #[must_use]
    pub fn reviewer_role(&self) -> Option<&str> {
        self.reviewer_role.as_deref()
    }
}

/// What one terminal event asked the chat to do.
///
/// `None` means the event only changed local state, which lets the caller keep
/// draining a paste burst before it redraws. Every exit reports the ordinal the
/// user has now seen, which becomes the session's read receipt.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ChatEventOutcome {
    None,
    Handled,
    /// Tab or Shift-Tab from the composer. The host surface owns focus, so
    /// the chat only reports which way to walk.
    CycleFocus {
        reverse: bool,
    },
    OpenSubagents,
    OpenReviewers,
    /// The host decides whether the durable startup queue or the worker owns this ID.
    RecallQueuedPrompt {
        session_id: String,
        id: String,
        text: String,
        kind: QueuedCommandKind,
    },
    /// Put `text` on the clipboard and then show `notice`. The host owns the
    /// clipboard, including the terminal clipboard used over SSH.
    CopyText {
        text: String,
        notice: String,
    },
    QuitDetach {
        last_seen_event_ordinal: u64,
    },
}

#[derive(Debug, Clone, PartialEq)]
pub enum ChatAction {
    TurnControl(mj_core::relay::RelayCommand),
    None,
    OpenSubagents,
    OpenReviewers,
    Prompt(String),
    ResendSubmission {
        command_id: String,
    },
    DismissSubmission {
        command_id: String,
    },
    RunShell(String),
    RemoveQueuedPrompt {
        id: String,
        text: String,
        kind: QueuedCommandKind,
    },
    /// Stop one provider-owned background task without ending the session or
    /// cancelling its foreground turn.
    StopBackgroundTask {
        id: String,
    },
    GoalControl {
        action: mj_core::goal::GoalControlAction,
    },
    SetConfig {
        key: String,
        value: String,
    },
    PlanCommand {
        original: String,
        control: PlanControl,
        requested_active: bool,
        prompt: Option<String>,
    },
    Cancel,
    RespondElicitation {
        request: ElicitationRequest,
        response: ElicitationResponse,
    },
    /// Review the turn that just finished, on the user's explicit request.
    /// Auto-review starts the same path without a key press.
    StartTurnReview,
    /// Work the turn-review view asked the session to perform.
    TurnReview(TurnReviewIntent),
    /// An answer to a form a reviewing harness is waiting on. It is routed to
    /// the role that asked, never to the primary: a turn review can have
    /// several harnesses waiting at once.
    RespondReviewerElicitation {
        draft: ChatElicitationDraft,
        response: ElicitationResponse,
    },
    PasteFromClipboard,
    /// Open an http(s) link the user clicked in the transcript in the
    /// system's default browser.
    OpenLink(String),
    /// Copy a clicked transcript link that does not open in a browser.
    CopyLink(String),
    Attach {
        path: pasted_paths::PastedPath,
        command: String,
    },
    /// A paste made only of file paths: attach each path in `paths` and
    /// keep the rest of `text`, the whitespace between them, as typed.
    AttachPaste {
        text: String,
        paths: Vec<pasted_paths::PastedFilePath>,
    },
    ToggleVoice,
    /// Tab or Shift-Tab with no completion popup open.
    CycleFocus {
        reverse: bool,
    },
    QuitDetach,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct QueuedPrompt {
    id: String,
    text: String,
    kind: QueuedCommandKind,
    images: Vec<PromptImage>,
    files: Vec<PromptFile>,
    /// The durable queue contained an image we cannot safely materialize for
    /// terminal editing. Keep the entry visible and refuse an edit instead of
    /// silently dropping that content.
    attachments_unsupported: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum TurnControlIntent {
    Cancel,
    Steer,
    ApplyQueued,
}

impl TurnControlIntent {
    fn escape_hint(self) -> &'static str {
        match self {
            Self::Cancel => "Esc interrupts",
            Self::Steer => "Esc steers next",
            Self::ApplyQueued => "Esc applies queued · Ctrl-Esc interrupts",
        }
    }

    fn failure_notice(self, error: &str) -> String {
        let action = match self {
            Self::Cancel => "Cancellation",
            Self::Steer => "Steering request",
            Self::ApplyQueued => "Applying queued input",
        };
        format!("{action} failed: {error}")
    }
}

/// Drafts saved by older builds may also carry `unsent` and `unanswered`
/// fields. Serde ignores them, so those drafts still restore the composer and
/// pending rows.
#[derive(serde::Serialize, serde::Deserialize)]
struct SavedChatDraft {
    #[serde(flatten)]
    composer: PromptPayload,
    #[serde(default)]
    pending: Vec<submissions::PendingSubmission>,
}

/// Whether a submit is a prompt or a shell command. Both can carry the same
/// text, and a shell command is shown and restored with its `!` prefix.
#[derive(Debug, Clone, Copy, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
enum SubmissionKind {
    Prompt,
    Shell,
}

impl SubmissionKind {
    /// The start of the conversation notice for a submit the relay refused.
    fn not_sent_headline(self) -> &'static str {
        match self {
            Self::Prompt => "Prompt was not sent",
            Self::Shell => "Shell command was not sent",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct PlanReviewFollowup {
    desired_active: bool,
    control: Option<PlanControl>,
    prompt: Option<String>,
}

impl QueuedPrompt {
    /// The label shown above the composer. A queued configuration change is
    /// marked so it is never mistaken for a prompt waiting to be sent.
    fn queue_label(&self) -> &'static str {
        if self.kind.is_prompt() && self.attachments_unsupported {
            "queued attachments"
        } else if self.kind.is_prompt() && !self.files.is_empty() {
            "queued file"
        } else if self.kind.is_prompt() && !self.images.is_empty() {
            "queued image"
        } else if self.kind.is_prompt() {
            "queued"
        } else {
            "queued config"
        }
    }
}

/// Reviewer history membership and the open sessions displayed on its control.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ReviewerCounts {
    /// All reviewer children, including retained history, for navigation.
    pub total: usize,
    /// Reviewer sessions still open, displayed on the navigation control.
    pub open: usize,
}

/// The stable columns the conversation's title shows, snapshotted when the
/// chat opens.
#[derive(Debug, Clone, Default)]
pub struct SessionHeaderIdentity {
    /// Session-list target label, including the project suffix for bare
    /// targets.
    pub target: String,
    /// Profile column from the session list's live-session summary.
    pub profile: String,
    /// Display title from the session list, including any user override.
    pub title: String,
    /// Harness the session runs, so the chat can answer harness-specific
    /// questions (like whether Codex exposes plan mode) without a recovery
    /// context, which the daemon now owns.
    pub harness_kind: Option<HarnessKind>,
    /// Direct children owned by this parent session.
    pub subagent_count: usize,
    /// Reviewer children, kept separate from ordinary subagents.
    pub reviewers: ReviewerCounts,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PromptControl {
    Tasks,
    Subagents,
    Reviewers,
}

/// The session facts the chat needs to run reviewers and keep per-workspace
/// review settings: the config's harness profiles and targets, and this
/// session's record (workspace, target, identity). Snapshotted when the chat
/// opens and refreshed by the surface when the daemon publishes newer state;
/// the recovery observer that used to travel with these stayed in the daemon.
#[derive(Debug, Clone)]
pub struct ChatSessionContext {
    pub config: Config,
    pub session: SessionRecord,
}

pub struct ChatState {
    pub(crate) clear_context_supported: bool,
    pub(crate) prompt_images_supported: bool,
    session_id: String,
    bundle_id: Option<String>,
    phase: WorkerPhase,
    latest_seq: u64,
    last_compaction_seq: u64,
    entries: Vec<ChatEntry>,
    earlier: Option<earlier::EarlierMessages>,
    earlier_generation: u64,
    pending_diffstats: VecDeque<ToolDiffstatRequest>,
    scheduled_diffstats: BTreeSet<(String, u64)>,
    /// Leading transcript items that are not converted to entries yet, because
    /// a large session opens on its tail and converts the rest off the event
    /// loop. Zero whenever the projection is complete.
    unconverted_prefix: usize,
    /// Explicitly loaded history stays available when the live tail slides.
    /// The last unconverted transcript item: the projection item a pending
    /// prefix has to end at to be spliced in front of the tail. `None`
    /// whenever the projection is complete.
    prefix_seam: Option<Arc<TranscriptItem>>,
    /// The session actor has not produced its first relay projection yet.
    /// Empty transcripts render a loading marker until that connection attempt
    /// either yields a snapshot or fails.
    transcript_loading: bool,
    /// A composer parked in front of a session that is not attached yet: a
    /// Starting/Resuming transition or an in-flight attach. It is the real
    /// composer — same key handling, same rendering — but nothing can be sent
    /// while no session is live, and no command completion is offered because
    /// no session can answer commands.
    standby: bool,
    composer_forward: Option<tokio::sync::mpsc::UnboundedSender<composer::ComposerIoUpdate>>,
    composer_runtime: composer::ComposerRuntime,
    input: String,
    input_cursor: usize,
    /// Image bytes belong to tracked marker ranges in the composer text.
    input_images: Vec<PromptImage>,
    input_files: Vec<PromptFile>,
    next_image_number: u64,
    next_file_number: u64,
    /// Moved out of `input_images` while the remote submit is in flight, so a
    /// failed submission can restore the images alongside their text.
    submitting_images: Vec<PromptImage>,
    submitting_files: Vec<PromptFile>,
    /// Sequence numbers map background jobs to their tracked marker. If the
    /// user removes a pending marker, the late result has nowhere to land.
    pending_attachment_markers: BTreeMap<u64, composer::PendingMarker>,
    /// Changes whenever the composer text or tracked images change. Clipboard
    /// reads capture this value so a slow native read cannot paste into a new
    /// draft after the user has continued editing.
    input_generation: u64,
    /// Stored prompts from this session, oldest-first.
    session_history: Vec<String>,
    session_history_error: Option<String>,
    /// The latest session-history listing requested; an older answer that
    /// arrives after a newer request is dropped.
    session_history_generation: u64,
    prompt_history: Vec<String>,
    history_index: Option<usize>,
    history_draft: String,
    history_draft_images: Vec<PromptImage>,
    history_draft_files: Vec<PromptFile>,
    kill_buffer: String,
    kill_images: Vec<PromptImage>,
    kill_files: Vec<PromptFile>,
    /// Set by Ctrl-K so the next Ctrl-K appends instead of replacing.
    chain_kill: bool,
    preferred_column: Option<usize>,
    history_search: Option<HistorySearch>,
    next_history_search_generation: u64,
    composer_requests: VecDeque<history::ComposerRequest>,
    queued_prompts: VecDeque<QueuedPrompt>,
    pending_submissions: Vec<submissions::PendingSubmission>,
    submission_renders: Vec<(String, std::time::Instant)>,
    /// Queue entries optimistically moved back into the composer. A relay
    /// snapshot can still contain one until its removal command is projected,
    /// so keep its identity hidden across those stale snapshots.
    pending_queue_removals: BTreeSet<String>,
    /// Images peeled back from queued prompts while their removal command is
    /// still in flight. Keeping them by queue id makes a failed removal exact.
    pending_queue_images: BTreeMap<String, Vec<PromptImage>>,
    pending_queue_files: BTreeMap<String, Vec<PromptFile>>,
    active_user_shells: Vec<String>,
    active_agent_terminals: Vec<ActiveAgentTerminal>,
    claimed_agent_terminals: BTreeMap<String, i64>,
    elicitation: Option<ElicitationDialog>,
    /// The latest primary pending forms, retained while a reviewer form owns
    /// the display so the primary can surface immediately when that review
    /// request is answered or withdrawn.
    pending_elicitations: Vec<ElicitationRequest>,
    /// The daemon-owned review projected into prompt status and actions.
    turn_reviews: Vec<TurnReview>,
    // None becomes authoritative only after the host supplies its first projection.
    review_projection_known: bool,
    /// What `[review]` says, mirrored from the config the TUI already drains,
    /// so `/review status` and the composer title can report it.
    review_config: mj_core::config::ReviewConfig,
    /// This session's own review choice, applied over `review_config`.
    session_review: Option<mj_core::config::SessionReview>,
    /// Why review cannot run for this session, which `/review status` says
    /// instead of describing `[review]`.
    review_unavailable: Option<&'static str>,
    /// Whether the dialog on screen belongs to the reviewer rather than the
    /// primary, so its answer is routed to the harness that asked.
    elicitation_is_reviewers: bool,
    /// Which reviewing role asked the form on screen, when one did.
    elicitation_role: Option<String>,
    goal_state: mj_core::goal::GoalState,
    goal_prompt_active: bool,
    acp_surface: AcpSessionSurface,
    plan_command_pending: bool,
    command_choices: Vec<CommandChoice>,
    model_values: Vec<SessionConfigChoice>,
    effort_values: Vec<SessionConfigChoice>,
    /// Config keys owned by this session's execution policy.
    policy_config_keys: Vec<String>,
    autocomplete: Option<Autocomplete>,
    /// The `/model` / `/effort` value selector, when one is open. It owns the
    /// keyboard while it is up, though an arriving elicitation still wins.
    config_picker: Option<ConfigPicker>,
    anchor: TranscriptAnchor,
    /// On entry, reveal the response advertised by the session list when later
    /// tool activity would otherwise push it above the first viewport.
    reveal_latest_agent_on_draw: bool,
    /// The revealed reply's `start_seq` and the newest entry's `start_seq`
    /// when the reveal happened, while the view still rests there. Newer
    /// content then returns the view to the tail.
    revealed_anchor: Option<(u64, u64)>,
    last_viewport_height: usize,
    render_mode: TranscriptRenderMode,
    tool_display: ToolDisplay,
    render_cache: TranscriptRenderCache,
    transcript_scrollbar: TranscriptScrollbarState,
    /// Completed tool calls the user has opened in the Rich transcript.
    /// Presentation state is local to this chat and keyed by durable entry.
    expanded_tool_calls: BTreeSet<u64>,
    tool_detail_generation: u64,
    pending_tool_detail_requests: Vec<ChatEntry>,
    /// Open transcript disclosures, keyed by durable identity.
    expanded_disclosures: BTreeSet<transcript::TranscriptDisclosureId>,
    /// Screen-coordinate targets rebuilt with every transcript frame.
    transcript_click_targets: Vec<TranscriptClickTarget>,
    /// Where the last transcript frame drew its rows, for resolving a click
    /// on a link against the rows that frame painted.
    transcript_link_frame: Option<TranscriptLinkFrame>,
    notices: Notices,
    feedback: Notices,
    connection_feedback: Option<String>,
    operation_feedback: BTreeMap<String, String>,
    deferred_form_results: Vec<remote::ChatRemoteResult>,
    conversation_notices: Vec<feedback::ConversationNotice>,
    /// Whether Codex OAuth credentials and the voice helper are available. The runtime
    /// owns discovering this asynchronously; the chat starts disabled until
    /// the host reports a successful probe.
    voice_available: bool,
    voice_active: bool,
    /// The last frame's microphone button, which sits on the prompt's
    /// upper-left border rather than inside its selectable text surface.
    voice_button_area: Option<Rect>,
    voice_form: Form<VoiceControl>,
    /// The last frame's model and effort chips on the prompt's top border.
    /// Each entry pairs the config key its click opens with its hitbox.
    config_chip_areas: Vec<(&'static str, Rect)>,
    /// The embedded background-task control and its dialog.
    prompt_control_focus: Option<PromptControl>,
    task_dialog_open: bool,
    task_dialog_scroll: usize,
    task_dialog_max_scroll: usize,
    task_dialog_form: Form<BackgroundTaskControl>,
    task_control_area: Option<Rect>,
    subagent_count: usize,
    subagent_working_count: usize,
    reviewers: ReviewerCounts,
    reviewer_control_area: Option<Rect>,
    subagent_control_area: Option<Rect>,
    task_dialog_area: Option<Rect>,
    /// The opaque ids represented by the last frame's visible Stop controls.
    /// Keeping this separate from row indices prevents a snapshot reorder
    /// between mouse-down and mouse-up from stopping a different task.
    task_dialog_control_ids: Vec<(BackgroundTaskControl, String)>,
    /// Task ids for which a stop request has been submitted. A successful
    /// provider acknowledgement deliberately leaves the id here until the
    /// next operational snapshot removes the task.
    pending_background_stops: BTreeSet<String>,
    prompt_content_width: usize,
    /// Session-list identity snapshotted when the chat opened.
    header_target: String,
    header_profile: String,
    header_title: String,
    spinner_style: mj_core::config::SpinnerStyle,
    turn_started_at_epoch_seconds: Option<u64>,
    detailed_activity_clocks: bool,
    activity_reachable: bool,
    /// Whether a prompt of ours is in flight. `phase` also goes Running for a
    /// turn the harness started on its own, so cancellation and the
    /// composer's cancel hint key on this and on `harness_turn_stoppable`.
    prompt_in_flight: bool,
    steering_supported: Option<bool>,
    targeted_turn_control_supported: bool,
    publishes_interrupt_targets: bool,
    turn_controls: Option<mj_core::relay::TurnControls>,
    active_prompt_id: Option<String>,
    steering: Option<mj_core::relay::SteeringOperation>,
    cancelling_prompt_id: Option<String>,
    turn_control_submitting: bool,
    turn_control_error: Option<String>,
    turn_control_target: Option<String>,
    turn_control_awaiting_state: Option<(String, Option<mj_core::relay::TurnInterruptTarget>)>,
    turn_control_dialog_open: bool,
    turn_control_dialog: crate::components::Dialog<turn_control::Control>,
    /// What the session is doing beyond `phase`: the turn the harness started
    /// on its own, and the commands the agent left running.
    session_activity: mj_client::usage_format::SessionActivity,
    /// When the step the agent is on began, so the pane title can age it.
    current_step_started_at_ms: Option<u64>,
    /// Selectable surfaces, rebuilt by every frame in render order so the
    /// selection engine can hit-test the screen the user is looking at.
    pub(super) frame_surfaces: FrameSurfaces,
    /// Visible host shortcuts, indexed through chords followed by function keys.
    footer_command_areas: RefCell<Vec<(usize, Rect, String)>>,
    /// The row space transcript selections are measured in, re-pinned by every
    /// frame the engine is not holding a transcript selection through.
    transcript_selection: Option<TranscriptSelectionSpace>,
    /// The frozen row space stopped describing the rows on screen. Read and
    /// cleared after each draw; the caller drops the selection.
    transcript_selection_invalid: bool,
    /// Bumped whenever the cached rows are dropped wholesale, so a frozen row
    /// space can tell that the rows it was pinned against are gone.
    render_cache_generation: u64,
    last_clock_text: Option<String>,
    last_animation_frame: Option<Line<'static>>,
}

mod events;
mod input_state;
mod keys;
mod pointer;
mod status;
mod turn_control;

impl ChatState {
    pub fn new(snapshot: &WorkerSnapshot, events: &[SequencedEvent]) -> Self {
        let mut state = Self {
            clear_context_supported: false,
            prompt_images_supported: false,
            session_id: snapshot.session_id.clone(),
            bundle_id: None,
            phase: snapshot.phase,
            latest_seq: 0,
            last_compaction_seq: 0,
            entries: Vec::new(),
            earlier: None,
            earlier_generation: 0,
            pending_diffstats: VecDeque::new(),
            scheduled_diffstats: BTreeSet::new(),
            unconverted_prefix: 0,
            prefix_seam: None,
            transcript_loading: false,
            standby: false,
            composer_forward: None,
            composer_runtime: composer::ComposerRuntime::default(),
            input: String::new(),
            input_cursor: 0,
            input_images: Vec::new(),
            input_files: Vec::new(),
            next_image_number: 1,
            next_file_number: 1,
            submitting_images: Vec::new(),
            submitting_files: Vec::new(),
            pending_attachment_markers: BTreeMap::new(),
            input_generation: 0,
            session_history: Vec::new(),
            session_history_error: None,
            session_history_generation: 0,
            prompt_history: Vec::new(),
            history_index: None,
            history_draft: String::new(),
            history_draft_images: Vec::new(),
            history_draft_files: Vec::new(),
            kill_buffer: String::new(),
            kill_images: Vec::new(),
            kill_files: Vec::new(),
            chain_kill: false,
            preferred_column: None,
            history_search: None,
            next_history_search_generation: 0,
            composer_requests: VecDeque::new(),
            queued_prompts: VecDeque::new(),
            pending_submissions: Vec::new(),
            submission_renders: Vec::new(),
            pending_queue_removals: BTreeSet::new(),
            pending_queue_images: BTreeMap::new(),
            pending_queue_files: BTreeMap::new(),
            active_user_shells: Vec::new(),
            active_agent_terminals: Vec::new(),
            claimed_agent_terminals: BTreeMap::new(),
            elicitation: None,
            pending_elicitations: Vec::new(),
            turn_reviews: Vec::new(),
            review_projection_known: false,
            review_config: mj_core::config::ReviewConfig::default(),
            session_review: None,
            review_unavailable: None,
            elicitation_is_reviewers: false,
            elicitation_role: None,
            goal_state: mj_core::goal::GoalState::from_configuration(&snapshot.config)
                .unwrap_or_else(|error| {
                    tracing::warn!(%error, "invalid projected goal state");
                    Default::default()
                }),
            goal_prompt_active: snapshot
                .active_prompt
                .as_ref()
                .is_some_and(|prompt| prompt_invokes_command(&prompt.text, "goal")),
            acp_surface: AcpSessionSurface::from_configuration(&snapshot.config),
            plan_command_pending: false,
            command_choices: builtin_command_choices(),
            model_values: Vec::new(),
            effort_values: Vec::new(),
            policy_config_keys: Vec::new(),
            autocomplete: None,
            config_picker: None,
            anchor: TranscriptAnchor::Bottom,
            reveal_latest_agent_on_draw: true,
            revealed_anchor: None,
            last_viewport_height: 0,
            render_mode: TranscriptRenderMode::Rich,
            tool_display: ToolDisplay::default(),
            render_cache: TranscriptRenderCache::default(),
            transcript_scrollbar: TranscriptScrollbarState::default(),
            expanded_tool_calls: BTreeSet::new(),
            tool_detail_generation: 0,
            pending_tool_detail_requests: Vec::new(),
            expanded_disclosures: BTreeSet::new(),
            transcript_click_targets: Vec::new(),
            transcript_link_frame: None,
            notices: Notices::default(),
            feedback: Notices::default(),
            connection_feedback: None,
            operation_feedback: BTreeMap::new(),
            deferred_form_results: Vec::new(),
            conversation_notices: Vec::new(),
            voice_available: false,
            voice_active: false,
            voice_button_area: None,
            voice_form: voice_form(),
            config_chip_areas: Vec::new(),
            prompt_control_focus: None,
            task_dialog_open: false,
            task_dialog_scroll: 0,
            task_dialog_max_scroll: 0,
            task_dialog_form: Form::new(),
            task_control_area: None,
            subagent_count: 0,
            subagent_working_count: 0,
            reviewers: ReviewerCounts::default(),
            reviewer_control_area: None,
            subagent_control_area: None,
            task_dialog_area: None,
            task_dialog_control_ids: Vec::new(),
            pending_background_stops: BTreeSet::new(),
            prompt_content_width: 1,
            header_target: String::new(),
            header_profile: String::new(),
            header_title: String::new(),
            spinner_style: mj_core::config::SpinnerStyle::default(),
            turn_started_at_epoch_seconds: None,
            detailed_activity_clocks: false,
            activity_reachable: true,
            prompt_in_flight: snapshot.active_prompt.is_some(),
            session_activity: mj_client::usage_format::SessionActivity {
                pursuing_goal: Default::default(),
                prompt_in_flight: snapshot.active_prompt.is_some(),
                ..mj_client::usage_format::SessionActivity::default()
            },
            steering_supported: None,
            targeted_turn_control_supported: false,
            publishes_interrupt_targets: false,
            turn_controls: None,
            active_prompt_id: None,
            steering: None,
            cancelling_prompt_id: None,
            turn_control_submitting: false,
            turn_control_error: None,
            turn_control_target: None,
            turn_control_awaiting_state: None,
            turn_control_dialog_open: false,
            turn_control_dialog: turn_control::dialog(),
            current_step_started_at_ms: None,
            frame_surfaces: FrameSurfaces::new(),
            footer_command_areas: RefCell::new(Vec::new()),
            transcript_selection: None,
            transcript_selection_invalid: false,
            render_cache_generation: 0,
            last_clock_text: None,
            last_animation_frame: None,
        };
        state.apply_events(events);
        // Bootstrap replays the full canonical log for transcript projection,
        // while the snapshot is authoritative for the queue at that frontier.
        state.queued_prompts = snapshot
            .queued_prompts
            .iter()
            .map(|prompt| QueuedPrompt {
                id: prompt.id.clone(),
                text: prompt.text.clone(),
                kind: QueuedCommandKind::Prompt,
                images: Vec::new(),
                files: Vec::new(),
                attachments_unsupported: false,
            })
            .collect();
        state.latest_seq = state.latest_seq.max(snapshot.latest_seq);
        state
    }

    /// The real composer for a session that is not attached yet: parked
    /// behind a Starting/Resuming transition or an in-flight attach. It edits
    /// exactly like the attached composer — the whole readline chord set —
    /// and `Enter` on a plain prompt clears the input, shows the text as a
    /// queued preview, and returns `ChatAction::Prompt` so the host can have
    /// the daemon deliver it once the session is live. A command keeps the
    /// draft and explains, because no session can answer it yet, and command
    /// completion stays off for the same reason. The draft survives until the
    /// host carries it into the attached chat.
    pub fn standby(
        session_id: &str,
        config: &Config,
        header: SessionHeaderIdentity,
        notices: Notices,
    ) -> Self {
        let snapshot = WorkerSnapshot::summary(session_id.to_owned(), WorkerPhase::Idle, 0);
        let mut state = Self::new(&snapshot, &[]);
        state.notices = notices;
        state.standby = true;
        state.bind_composer_session(Some(session_id));
        state.set_subagent_count(header.subagent_count);
        state.set_reviewer_counts(header.reviewers);
        state.set_header_summary(header.target, header.profile, header.title);
        if let Some(harness_kind) = header.harness_kind {
            state.set_harness_kind(harness_kind);
        }
        state.set_review_config(config.review.clone());
        state.set_spinner_style(config.spinner);
        state.set_detailed_activity_clocks(config.advanced.detailed_activity_clocks);
        state.set_tool_display(ToolDisplay::from_config(&config.advanced));
        state
    }

    /// Replaces the draft with `draft`, cursor at the end. An empty draft
    /// leaves the composer alone.
    pub fn set_draft(&mut self, draft: String) {
        self.restore_draft(draft);
    }

    /// The composer's current draft, including any embedded image markers.
    pub fn draft(&self) -> String {
        self.encoded_draft()
    }

    /// Rows the composer wants at `width`: the wrapped input, up to three
    /// queued-prompt previews with a separating row, and the block's borders.
    /// It never asks for fewer than three text rows, so a short draft still
    /// leaves an easy mouse target.
    pub fn desired_prompt_height(&self, width: u16) -> u16 {
        let content_width = active::prompt_content_width(width);
        let input_rows =
            u16::try_from(input::input_visual_rows(&self.input, content_width)).unwrap_or(u16::MAX);
        let queued = u16::try_from(self.queued_prompts.len().min(3)).unwrap_or(3);
        input_rows
            .saturating_add(queued)
            .saturating_add(u16::from(queued > 0))
            .saturating_add(2)
            .max(5)
    }

    /// Draws only the composer band into `area`, for hosts that show the real
    /// prompt while the session is not attached. Clears and re-registers this
    /// band's chat surfaces; the host merges them into its own frame
    /// surfaces. `note` adds a left-aligned line to the bottom border.
    pub fn draw_prompt_band(
        &mut self,
        frame: &mut Frame,
        area: Rect,
        prompt_focused: bool,
        note: Option<Line<'static>>,
    ) {
        self.frame_surfaces.clear();
        self.footer_command_areas.borrow_mut().clear();
        self.config_chip_areas.clear();
        active::render_composer_band(frame, area, self, prompt_focused, note);
    }

    pub fn from_tail(
        session_id: String,
        phase: WorkerPhase,
        latest_seq: u64,
        entries: Vec<ChatEntry>,
    ) -> Self {
        let snapshot = WorkerSnapshot::summary(session_id, phase, latest_seq);
        let mut state = Self::new(&snapshot, &[]);
        state.entries = entries;
        state
    }

    pub fn from_materialized(
        session: &MaterializedSession,
        config_options: &[SessionConfigOption],
        available_commands: &[AvailableCommand],
    ) -> Self {
        Self::from_materialized_with_prefix(session, config_options, available_commands, 0)
    }

    /// Like `from_materialized`, but a session longer than `TAIL_SEED_ITEMS`
    /// converts only its tail here. The caller converts the recorded prefix off
    /// the event loop and hands it back to `splice_transcript_prefix`, so
    /// opening a long conversation costs the tail rather than the history.
    pub fn from_materialized_tail(
        session: &MaterializedSession,
        config_options: &[SessionConfigOption],
        available_commands: &[AvailableCommand],
    ) -> Self {
        let prefix = session.transcript.len().saturating_sub(TAIL_SEED_ITEMS);
        Self::from_materialized_with_prefix(session, config_options, available_commands, prefix)
    }

    fn from_materialized_with_prefix(
        session: &MaterializedSession,
        config_options: &[SessionConfigOption],
        available_commands: &[AvailableCommand],
        unconverted_prefix: usize,
    ) -> Self {
        let phase = match session.execution {
            MaterializedExecutionState::Idle => WorkerPhase::Idle,
            MaterializedExecutionState::Running { .. } => WorkerPhase::Running,
            MaterializedExecutionState::Closing => WorkerPhase::Closing,
            MaterializedExecutionState::Closed => WorkerPhase::Closed,
        };
        let snapshot = WorkerSnapshot::summary(
            session.session_id.clone(),
            phase,
            session.applied_event_ordinal,
        );
        let mut state = Self::new(&snapshot, &[]);
        state.latest_seq = u64::MAX;
        state.unconverted_prefix = unconverted_prefix;
        state.apply_materialized(session, config_options, available_commands);
        state
    }

    pub fn apply_materialized(
        &mut self,
        session: &MaterializedSession,
        config_options: &[SessionConfigOption],
        available_commands: &[AvailableCommand],
    ) {
        self.apply_materialized_with_goal(
            session,
            config_options,
            available_commands,
            session
                .configuration
                .goal
                .as_deref()
                .unwrap_or(&Default::default()),
        );
    }

    fn apply_materialized_with_goal(
        &mut self,
        session: &MaterializedSession,
        config_options: &[SessionConfigOption],
        available_commands: &[AvailableCommand],
        goal: &mj_core::goal::GoalState,
    ) {
        let switched_session = self.session_id != session.session_id;
        if switched_session {
            self.adopt_session_id(&session.session_id);
        }
        self.goal_state.clone_from(goal);
        let started = std::time::Instant::now();
        self.reconcile_submissions(session);
        self.reconcile_notices(session);
        let rebuild_projection = switched_session
            || session.applied_event_ordinal != self.latest_seq
            || session.pending_elicitations != self.pending_elicitations;
        let phase = match session.execution {
            MaterializedExecutionState::Idle => WorkerPhase::Idle,
            MaterializedExecutionState::Running { .. } => WorkerPhase::Running,
            MaterializedExecutionState::Closing => WorkerPhase::Closing,
            MaterializedExecutionState::Closed => WorkerPhase::Closed,
        };
        if self.phase != phase {
            self.phase = phase;
        }
        let turn_started_at = turn_started_at_epoch_seconds(session.execution);
        if self.turn_started_at_epoch_seconds != turn_started_at {
            self.turn_started_at_epoch_seconds = turn_started_at;
        }
        self.latest_seq = session.applied_event_ordinal;
        self.sync_elicitation(&session.pending_elicitations);
        if rebuild_projection {
            // Entries can move when the canonical window slides or history is
            // rewritten. Preserve identity, including a deferred restoration.
            // Bottom needs no remapping and keeps its pending opening reveal.
            let position =
                (self.anchor != TranscriptAnchor::Bottom).then(|| self.transcript_position());
            // While a prefix conversion is in flight the entries stand for the
            // tail only, so the rebuild has to line up with the same tail.
            // Compaction can shrink the transcript under the recorded prefix;
            // reseat it on the current tail rather than rebuilding the whole
            // history here. The pending prefix then fails its alignment check
            // and is rebuilt off the loop.
            if self.unconverted_prefix > session.transcript.len() {
                self.unconverted_prefix = session.transcript.len().saturating_sub(TAIL_SEED_ITEMS);
                self.entries.clear();
                self.invalidate_render_cache();
            }
            self.entries = materialized_chat_entries_reusing(
                session,
                self.unconverted_prefix,
                std::mem::take(&mut self.entries),
            );
            if self.has_inline_submissions() {
                self.sync_inline_submissions();
            }
            self.refresh_expanded_tool_details();
            // Reusing entry rows is safe only after the collapse topology is
            // recomputed. A tool can become completed without changing the
            // transcript length, joining or splitting a collapsed streak.
            self.invalidate_render_cache();
            if let Some(position) = position {
                self.restore_transcript_position(position);
            }
            // Re-read the seam from the projection that produced this tail, so
            // a prefix converted against replaced history is refused.
            self.prefix_seam = self
                .unconverted_prefix
                .checked_sub(1)
                .and_then(|index| session.transcript.get(index))
                .cloned();
            for item in session.transcript.iter().skip(self.unconverted_prefix) {
                let Some(request) = ToolDiffstatRequest::from_item(item) else {
                    continue;
                };
                let key = (request.tool_call_id.clone(), request.revision);
                if self.scheduled_diffstats.insert(key) {
                    self.pending_diffstats.push_back(request);
                }
            }
        }
        // Queue persistence can reach the materialized view independently of
        // transcript projection. Keep the small queue authoritative even when
        // the transcript frontier has not moved and its expensive rebuild is
        // correctly skipped.
        let projected_queue_ids = session
            .queued_prompts
            .iter()
            .map(|prompt| prompt.command_id.as_str())
            .collect::<BTreeSet<_>>();
        self.pending_queue_removals
            .retain(|id| projected_queue_ids.contains(id.as_str()));
        self.pending_queue_images
            .retain(|id, _| projected_queue_ids.contains(id.as_str()));
        self.pending_queue_files
            .retain(|id, _| projected_queue_ids.contains(id.as_str()));
        let queued_prompts = session
            .queued_prompts
            .iter()
            .filter(|prompt| !self.pending_queue_removals.contains(&prompt.command_id))
            .map(|prompt| {
                let (payload, attachments_unsupported) =
                    materialized_content_prompt(&prompt.content);
                QueuedPrompt {
                    id: prompt.command_id.clone(),
                    text: payload.text,
                    kind: prompt.kind.clone(),
                    images: payload.images,
                    files: payload.files,
                    attachments_unsupported,
                }
            })
            .collect();
        if self.queued_prompts != queued_prompts {
            self.queued_prompts = queued_prompts;
        }
        tracing::debug!(target: "mj_chat::latency", ordinal = session.applied_event_ordinal, elapsed_ms = started.elapsed().as_secs_f64() * 1000.0, "terminal projection applied");
        self.set_config_options(config_options);
        self.acp_surface
            .apply_projected_configuration(&session.configuration.values);
        self.acp_surface
            .set_agent_commands(available_commands.to_vec());
        self.rebuild_command_choices();
    }

    fn take_diffstat_requests(&mut self, maximum: usize) -> Vec<ToolDiffstatRequest> {
        let count = maximum.min(self.pending_diffstats.len());
        self.pending_diffstats.drain(..count).collect()
    }

    fn queue_diffstat_requests(&mut self, requests: Vec<ToolDiffstatRequest>) {
        for request in requests {
            let key = (request.tool_call_id.clone(), request.revision);
            if self.scheduled_diffstats.insert(key) {
                self.pending_diffstats.push_back(request);
            }
        }
    }

    pub(super) fn apply_diffstats(
        &mut self,
        tool_call_id: &str,
        revision: u64,
        result: std::result::Result<Vec<String>, String>,
    ) {
        let key = (tool_call_id.to_owned(), revision);
        let Some(entry) = self.entries.iter_mut().rev().find(|entry| {
            entry.tool_call_id.as_deref() == Some(tool_call_id) && entry.revision == revision
        }) else {
            self.scheduled_diffstats.remove(&key);
            return;
        };
        match result {
            Ok(diffstats) => {
                entry.tool_diffstats = diffstats;
                self.invalidate_render_cache();
            }
            Err(error) => {
                self.scheduled_diffstats.remove(&key);
                tracing::warn!(
                    tool_call_id,
                    revision,
                    %error,
                    "could not calculate a tool diff summary"
                );
                self.set_notice(format!("Could not calculate diff summary: {error}"));
            }
        }
    }

    fn sync_elicitation(&mut self, pending: &[ElicitationRequest]) {
        if self.pending_elicitations != pending {
            self.pending_elicitations = pending.to_vec();
        }
        // A reviewer's form is not in the primary's pending list, so the
        // primary's projection must not take it down.
        if self.elicitation_is_reviewers {
            return;
        }
        if let Some(dialog) = self.elicitation.as_ref() {
            if pending.iter().any(|request| request == dialog.request()) {
                return;
            }
            // An answer or cancellation removed the request. Drop the local
            // form immediately so no later relay snapshot can resurrect it.
            self.elicitation = None;
        }
        let next = pending.first().cloned().map(ElicitationDialog::new);
        if next.is_some() != self.elicitation.is_some() {
            self.elicitation = next;
        }
    }

    /// Reconcile the reviewer form against the sidecar's latest pending
    /// requests. The primary projection intentionally cannot do this because
    /// reviewer requests are kept in a different stream.
    pub(super) fn reconcile_reviewer_elicitation(
        &mut self,
        pending: &[(Option<String>, ElicitationRequest)],
    ) {
        if !self.reviewer_elicitation_open() {
            return;
        }
        let matches = self.elicitation.as_ref().is_some_and(|dialog| {
            pending.iter().any(|(role, request)| {
                role.as_deref() == self.elicitation_role.as_deref() && request == dialog.request()
            })
        });
        if !matches {
            self.elicitation = None;
            self.elicitation_is_reviewers = false;
            self.elicitation_role = None;
            self.elicitation = self
                .pending_elicitations
                .first()
                .cloned()
                .map(ElicitationDialog::new);
        }
    }

    /// Puts a form the reviewer is waiting on in front of the user.
    ///
    /// The primary's own dialog wins the screen: an answer the planning
    /// harness is blocked on matters more than one its reviewer is.
    /// Puts the reviewer's form on screen, remembering its role when present.
    /// Turn review has one reviewer role; `None` identifies the plan reviewer.
    pub(super) fn show_review_role_elicitation(
        &mut self,
        role: Option<String>,
        request: ElicitationRequest,
    ) -> bool {
        if self.elicitation.is_some() {
            return false;
        }
        self.elicitation_is_reviewers = true;
        self.elicitation_role = role;
        self.elicitation = Some(ElicitationDialog::new(request));
        true
    }

    /// Whether a reviewer's form is currently on screen.
    pub(super) fn reviewer_elicitation_open(&self) -> bool {
        self.elicitation_is_reviewers && self.elicitation.is_some()
    }

    fn elicitation_identity(&self) -> Option<ElicitationIdentity> {
        Some(ElicitationIdentity {
            request: self.elicitation.as_ref()?.request().clone(),
            reviewer: self.elicitation_is_reviewers,
            reviewer_role: self.elicitation_role.clone(),
        })
    }

    pub(super) fn elicitation_source(&self) -> (bool, Option<&str>) {
        (
            self.elicitation_is_reviewers,
            self.elicitation_role.as_deref(),
        )
    }

    pub(super) fn pending_reviewer_matches(&self, draft: &ChatElicitationDraft) -> bool {
        if !draft.reviewer {
            return false;
        }
        self.turn_reviews().iter().any(|review| {
            review
                .pending_elicitations()
                .into_iter()
                .any(|(role, request)| {
                    draft.reviewer_role() == Some(role.as_str()) && request == *draft.request()
                })
        })
    }

    /// Take a process-local snapshot before this chat is replaced by another
    /// session. The snapshot carries reviewer routing metadata as well as the
    /// form values, because those answers do not all go to the primary agent.
    /// Form recovery snapshots owned by this composer, including parked results.
    pub fn elicitation_drafts(&self) -> Vec<ChatElicitationDraft> {
        let mut drafts = self.elicitation_draft().into_iter().collect::<Vec<_>>();
        drafts.extend(self.deferred_form_result_drafts());
        drafts
    }

    pub(super) fn elicitation_draft(&self) -> Option<ChatElicitationDraft> {
        let dialog = self.elicitation.as_ref()?;
        Some(ChatElicitationDraft {
            form: dialog.draft(),
            reviewer: self.elicitation_is_reviewers,
            reviewer_role: self.elicitation_role.clone(),
        })
    }

    /// Restore a matching snapshot onto the currently pending request. A
    /// request must already be present in the newly attached projection; this
    /// prevents a late attach or an externally answered form from reviving a
    /// stale draft.
    pub(super) fn restore_elicitation_draft(&mut self, draft: ChatElicitationDraft) -> bool {
        let Some(request) = self
            .elicitation
            .as_ref()
            .map(|dialog| dialog.request().clone())
        else {
            return false;
        };
        if self.elicitation_source() != (draft.reviewer, draft.reviewer_role.as_deref()) {
            return false;
        }
        let Some(dialog) = ElicitationDialog::from_draft(request, draft.form) else {
            return false;
        };
        self.elicitation = Some(dialog);
        self.elicitation_is_reviewers = draft.reviewer;
        self.elicitation_role = draft.reviewer_role;
        true
    }

    fn restore_failed_reviewer_elicitation(
        &mut self,
        draft: ChatElicitationDraft,
        error: String,
    ) -> bool {
        if !self.pending_reviewer_matches(&draft) {
            return true;
        }
        let matches = self.elicitation_identity() == Some(draft.identity());
        if self.elicitation.is_some() && !matches {
            // Another form owns focus. Keep the whole result with its draft,
            // rather than losing it or replacing the visible question.
            self.deferred_form_results
                .push(remote::ChatRemoteResult::ReviewerAnswer {
                    draft: Some(Box::new(draft)),
                    result: Err(error),
                });
            return false;
        }
        if self.elicitation.is_none() {
            self.show_review_role_elicitation(draft.reviewer_role.clone(), draft.request().clone());
        }
        self.restore_elicitation_draft(draft);
        if let Some(dialog) = self.elicitation.as_mut() {
            dialog.set_response_error(format!("Answer was not sent: {error}"));
        }
        true
    }

    fn restore_failed_elicitation(&mut self, request: ElicitationRequest, error: String) {
        if !self.pending_elicitations.contains(&request) {
            return;
        }
        self.restore_elicitation(request.clone());
        if self.elicitation_source() == (false, None)
            && let Some(dialog) = self.elicitation.as_mut()
            && dialog.request() == &request
        {
            dialog.set_response_error(error);
        }
    }

    fn restore_elicitation(&mut self, request: ElicitationRequest) {
        if self.elicitation.is_none() {
            self.elicitation = Some(ElicitationDialog::new(request));
        }
    }

    #[cfg(test)]
    pub(crate) fn bounded_entries(
        &self,
        maximum_entries: usize,
        maximum_bytes: usize,
    ) -> Vec<ChatEntry> {
        let start = self.entries.len().saturating_sub(maximum_entries);
        let mut entries = self.entries[start..]
            .iter()
            .cloned()
            .map(ChatEntry::bounded_for_dashboard)
            .collect::<Vec<_>>();
        while entries.len() > 1
            && serde_json::to_vec(&entries).is_ok_and(|body| body.len() > maximum_bytes)
        {
            entries.remove(0);
        }
        entries
    }
}

fn plan_control_error_message(error: PlanControlError) -> &'static str {
    match error {
        PlanControlError::CodexIncompatible => {
            "This Codex ACP version does not expose collaboration_mode with plan/default values."
        }
        PlanControlError::GrokIncompatible => {
            "This Grok Build version does not expose compatible plan/default modes."
        }
        PlanControlError::Incompatible => {
            "This ACP harness does not expose compatible plan/default modes."
        }
    }
}

fn is_compaction_artifact(payload: &serde_json::Value) -> bool {
    let update = payload.get("update").unwrap_or(payload);
    matches!(
        update
            .get("sessionUpdate")
            .and_then(serde_json::Value::as_str),
        Some("compaction" | "context_compaction" | "compaction_summary")
    ) || update.get("encrypted_content").is_some()
        || update.get("encryptedContent").is_some()
}

fn normalize_key(code: KeyCode, mut modifiers: KeyModifiers) -> (KeyCode, KeyModifiers) {
    let KeyCode::Char(character) = code else {
        return (code, modifiers);
    };
    if modifiers.is_empty() {
        let value = u32::from(character);
        if (1..=26).contains(&value)
            && let Some(control) = char::from_u32(value - 1 + u32::from('a'))
        {
            modifiers.insert(KeyModifiers::CONTROL);
            return (KeyCode::Char(control), modifiers);
        }
    }
    if character.is_ascii_uppercase() {
        modifiers.insert(KeyModifiers::SHIFT);
        if modifiers.intersects(KeyModifiers::CONTROL | KeyModifiers::ALT | KeyModifiers::SUPER) {
            return (KeyCode::Char(character.to_ascii_lowercase()), modifiers);
        }
    }
    (code, modifiers)
}

fn queued_prompt_preview(prompt: &str) -> String {
    const WIDTH: usize = 72;
    let collapsed = prompt.split_whitespace().collect::<Vec<_>>().join(" ");
    if collapsed.chars().count() <= WIDTH {
        return collapsed;
    }
    let mut preview = collapsed.chars().take(WIDTH - 1).collect::<String>();
    preview.push('…');
    preview
}

fn materialized_content_prompt(content: &[serde_json::Value]) -> (PromptPayload, bool) {
    let mut payload = PromptPayload::text("");
    let mut unsupported = false;
    for value in content {
        match serde_json::from_value::<ContentBlock>(value.clone()) {
            Ok(ContentBlock::Image(content)) => {
                let image = match mj_core::attachment::image_reference(&content) {
                    Ok(Some(reference)) => ClipboardImage::from_reference(reference),
                    Ok(None) => ClipboardImage::from_base64(content.data, content.mime_type),
                    Err(error) => Err(error),
                };
                match image {
                    Ok(image) => {
                        let number = payload.images.len() as u64 + 1;
                        let end = payload.text.len();
                        attachments::insert_image(
                            &mut payload.text,
                            &mut payload.images,
                            &mut payload.files,
                            end,
                            number,
                            image,
                        );
                    }
                    Err(_) => unsupported = true,
                }
            }
            Ok(ContentBlock::ResourceLink(link)) => {
                match mj_core::attachment::file_reference(&link)
                    .and_then(|reference| reference.map(AttachedFile::from_reference).transpose())
                {
                    Ok(Some(file)) => {
                        let number = payload.files.len() as u64 + 1;
                        let end = payload.text.len();
                        attachments::insert_file(
                            &mut payload.text,
                            &mut payload.images,
                            &mut payload.files,
                            end,
                            number,
                            file,
                        );
                    }
                    _ => unsupported = true,
                }
            }
            Ok(ContentBlock::Text(content)) => payload.text.push_str(&content.text),
            _ if value.is_string() => payload.text.push_str(value.as_str().unwrap()),
            _ => unsupported = true,
        }
    }
    (payload, unsupported)
}

fn prompt_content_blocks(
    text: &str,
    images: &[PromptImage],
    files: &[PromptFile],
) -> Vec<serde_json::Value> {
    PromptPayload {
        text: text.to_owned(),
        images: images.to_vec(),
        files: files.to_vec(),
    }
    .content_blocks()
    .into_iter()
    .map(|block| serde_json::to_value(block).expect("ACP content serializes"))
    .collect()
}

/// How long a notice is guaranteed on screen before an unrelated key press
/// may dismiss it. Background failures report through this bar and nowhere
/// else, so a keystroke that races one must not wipe it unread.
pub const NOTICE_MINIMUM_DISPLAY: std::time::Duration = std::time::Duration::from_secs(4);

#[derive(Debug)]
struct Notice {
    text: String,
    set_at: std::time::Instant,
    protected: bool,
}

/// How many past notices the log keeps.
pub const NOTICE_HISTORY: usize = 30;

/// One notice as the log remembers it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct NoticeRecord {
    pub text: String,
    pub at: std::time::Instant,
    /// Whether it was a failure, which the log draws in the warning color.
    pub failure: bool,
}

#[derive(Debug, Default)]
struct NoticeSlot {
    notice: Option<Notice>,
    persistent_failure: Option<String>,
    /// Bumped when the displayed text changes, so a dirty-gated renderer can
    /// tell that the bar moved without keeping a copy of its text.
    generation: u64,
    /// The last [`NOTICE_HISTORY`] notices, oldest first, so a burst of
    /// background failures that overwrote each other can still be read.
    history: std::collections::VecDeque<NoticeRecord>,
    /// Failures that arrived while an earlier failure was still protected on
    /// the bar; the bar names their count until it is cleared or dismissed.
    stacked_failures: usize,
}

impl NoticeSlot {
    fn write(&mut self, notice: Option<Notice>) {
        if let Some(notice) = &notice
            && self
                .history
                .back()
                .is_none_or(|last| last.text != notice.text)
        {
            self.history.push_back(NoticeRecord {
                text: notice.text.clone(),
                at: notice.set_at,
                failure: notice.protected,
            });
            while self.history.len() > NOTICE_HISTORY {
                self.history.pop_front();
            }
        }
        if notice.is_none() {
            self.stacked_failures = 0;
        }
        let displayed_text_changed = self.notice.as_ref().map(|current| current.text.as_str())
            != notice.as_ref().map(|next| next.text.as_str());
        self.notice = notice;
        if displayed_text_changed {
            self.generation = self.generation.wrapping_add(1);
        }
    }
}

/// The one-line notifications bar shared by every view. Cloning shares the
/// same underlying slot; the latest notice wins and a clear in one view
/// clears it for all.
///
/// Each notice carries the time it was set. That is what lets an incidental
/// key press dismiss a notice the user has had a chance to read while leaving
/// a fresh one standing.
#[derive(Debug, Clone, Default)]
pub struct Notices(std::sync::Arc<std::sync::Mutex<NoticeSlot>>);

impl Notices {
    /// Sets the notice, replacing whatever is showing. Sanitizes the text so
    /// escape sequences or stray carriage returns from background work
    /// cannot corrupt the footer row.
    pub fn set(&self, notice: impl Into<String>) {
        let text = mj_core::transcript::sanitize_terminal_line(&notice.into());
        let mut slot = self.lock();
        if slot.notice.as_ref().is_some_and(|current| {
            current.protected && current.set_at.elapsed() < NOTICE_MINIMUM_DISPLAY
        }) {
            return;
        }
        slot.write(Some(Notice {
            text,
            set_at: std::time::Instant::now(),
            protected: false,
        }));
    }

    /// Sets a failure notice that routine background updates cannot replace
    /// before it has been readable for [`NOTICE_MINIMUM_DISPLAY`]. A newer
    /// failure still replaces it immediately.
    pub fn set_failure(&self, notice: impl Into<String>) {
        let text = mj_core::transcript::sanitize_terminal_line(&notice.into());
        let mut slot = self.lock();
        // A failure landing on a failure the person has not had time to
        // read: keep the newest visible and say how many there were.
        let stacking = slot.notice.as_ref().is_some_and(|current| {
            current.protected
                && current.set_at.elapsed() < NOTICE_MINIMUM_DISPLAY
                && current.text != text
        });
        slot.stacked_failures = if stacking {
            slot.stacked_failures.max(1) + 1
        } else {
            1
        };
        let stacked = slot.stacked_failures;
        slot.write(Some(Notice {
            text: text.clone(),
            set_at: std::time::Instant::now(),
            protected: true,
        }));
        if stacked > 1 {
            // The log keeps the plain text; only the bar carries the count.
            if let Some(current) = slot.notice.as_mut() {
                current.text = format!("{stacked} failures · latest: {text}");
                slot.generation = slot.generation.wrapping_add(1);
            }
        }
    }

    /// The notices seen so far, newest first, for the log overlay.
    pub fn history(&self) -> Vec<NoticeRecord> {
        self.lock().history.iter().rev().cloned().collect()
    }

    /// Replaces the notice only if it still reads `expected`, so a
    /// background task can upgrade its own "in progress" notice to a result
    /// without clobbering whatever replaced it in the meantime. Returns
    /// whether the replacement happened. The replacement is a new report, so
    /// it starts its own display period.
    pub fn replace_if(&self, expected: &str, replacement: impl Into<String>) -> bool {
        let mut slot = self.lock();
        if slot.notice.as_ref().map(|notice| notice.text.as_str())
            != Some(mj_core::transcript::sanitize_terminal_line(expected).as_str())
        {
            return false;
        }
        let text = mj_core::transcript::sanitize_terminal_line(&replacement.into());
        slot.write(Some(Notice {
            text,
            set_at: std::time::Instant::now(),
            protected: false,
        }));
        true
    }

    /// Clears the notice everywhere it is shown, however recent it is. This
    /// is for callers that know the notice no longer applies; a key press
    /// that merely happened to arrive uses [`Notices::dismiss`].
    pub fn clear(&self) {
        let mut slot = self.lock();
        if slot.notice.is_some() {
            slot.write(None);
        }
    }

    /// Clears the notice if it has been showing for at least
    /// [`NOTICE_MINIMUM_DISPLAY`] at `now`. Returns whether the bar is clear
    /// afterwards, so a caller can tell a survivor from a dismissal.
    pub fn dismiss(&self, now: std::time::Instant) -> bool {
        let mut slot = self.lock();
        if slot.persistent_failure.is_some() {
            return false;
        }
        match slot.notice.as_ref() {
            None => true,
            Some(notice) => {
                if now.saturating_duration_since(notice.set_at) < NOTICE_MINIMUM_DISPLAY {
                    return false;
                }
                slot.write(None);
                true
            }
        }
    }

    /// The current notice, if any.
    pub fn current(&self) -> Option<String> {
        let slot = self.lock();
        slot.persistent_failure
            .clone()
            .or_else(|| slot.notice.as_ref().map(|notice| notice.text.clone()))
    }

    /// A continuing feed failure stays visible until its owner reports recovery.
    /// Transient notices remain available after recovery and in the notice log.
    pub fn set_persistent_failure(&self, error: Option<String>) {
        let error = error.map(|text| mj_core::transcript::sanitize_terminal_line(&text));
        let mut slot = self.lock();
        if slot.persistent_failure == error {
            return;
        }
        if let Some(text) = &error {
            slot.history.push_back(NoticeRecord {
                text: text.clone(),
                at: std::time::Instant::now(),
                failure: true,
            });
            while slot.history.len() > NOTICE_HISTORY {
                slot.history.pop_front();
            }
        }
        slot.persistent_failure = error;
        slot.generation = slot.generation.wrapping_add(1);
    }

    /// Counts displayed-text changes to the shared slot. A renderer that
    /// records this with each frame can tell that the bar changed since it
    /// last drew, which is what keeps a notice set by background work from
    /// being missed by a dirty-gated draw.
    pub fn generation(&self) -> u64 {
        self.lock().generation
    }

    fn lock(&self) -> std::sync::MutexGuard<'_, NoticeSlot> {
        self.0.lock().expect("notices lock poisoned")
    }
}

/// Active work and ready sessions share the terminal's semantic palette.
pub fn turn_band_color(turn_in_flight: bool) -> Color {
    if turn_in_flight {
        crate::theme::palette().accent
    } else {
        crate::theme::palette().success
    }
}

/// When the session's current turn started, in epoch seconds. `None` means no
/// turn is in flight.
fn turn_started_at_epoch_seconds(execution: MaterializedExecutionState) -> Option<u64> {
    match execution {
        MaterializedExecutionState::Running { started_at_ms } => {
            u64::try_from(started_at_ms).ok().map(|value| value / 1_000)
        }
        MaterializedExecutionState::Idle
        | MaterializedExecutionState::Closing
        | MaterializedExecutionState::Closed => None,
    }
}

#[cfg(test)]
mod tests;
