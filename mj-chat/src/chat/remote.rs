//! The chat's background command channel: every relay operation the view can
//! ask for, the task that runs them, and how their results land back in state.

use agent_client_protocol::v1::schema::{ContentBlock, TextContent};

use mj_core::elicitation::{ElicitationRequest, ElicitationResponse};
use mj_core::state::{QueuedCommandKind, config_command_text};

use mj_client::session::{
    SessionControl as SessionManagerControl, SessionHandle as ManagedSessionHandle,
};
use mj_core::relay::RelayCommand;

use super::{
    ChatElicitationDraft, ChatState, PlanControl, PlanReviewFollowup, PromptPayload,
    SubmissionKind, TurnControlIntent, queued_prompt_preview,
};
use super::{PromptFile, PromptImage};
#[cfg(test)]
use crate::clipboard::ClipboardImage;

// Feedback keys are constructed here; harness request IDs remain opaque.
fn reviewer_answer_key(role: Option<&str>, request: &ElicitationRequest) -> String {
    format!("reviewer-answer:{}", serde_json::json!([role, request.id]))
}

impl ChatState {
    pub(super) fn deferred_form_result_drafts(&self) -> Vec<ChatElicitationDraft> {
        self.deferred_form_results
            .iter()
            .filter_map(|result| {
                let ChatRemoteResult::ReviewerAnswer {
                    draft: Some(draft),
                    result: Err(error),
                } = result
                else {
                    return None;
                };
                if error.contains("is no longer pending") {
                    return None;
                }
                let mut draft = (**draft).clone();
                draft
                    .form
                    .set_response_error(format!("Answer was not sent: {error}"));
                Some(draft)
            })
            .collect()
    }

    pub(super) fn apply_deferred_form_results(&mut self) {
        // One pass: a result waiting for another visible form is requeued.
        for result in std::mem::take(&mut self.deferred_form_results) {
            apply_chat_remote_result(self, result);
        }
    }

    pub(super) fn has_pending_elicitation_answers(&self) -> bool {
        self.operation_feedback
            .keys()
            .any(|key| key.starts_with("reviewer-answer:") || key.starts_with("answer:"))
    }

    pub(super) fn reviewer_answer_pending(
        &self,
        role: Option<&str>,
        request: &ElicitationRequest,
    ) -> bool {
        self.operation_feedback
            .contains_key(&reviewer_answer_key(role, request))
    }

    pub(super) fn report_review_refusal(&mut self, message: String) {
        self.report_turn_review_failure(message);
    }
}

fn finish_reviewer_answer(
    chat: &mut ChatState,
    draft: Option<Box<ChatElicitationDraft>>,
    result: std::result::Result<(), String>,
) {
    let Err(error) = result else {
        return;
    };
    if error.contains("is no longer pending") {
        if draft.is_some() {
            chat.conversation_notice("The reviewer's request had already ended (answered elsewhere, withdrawn, or expired), so this answer was not delivered.");
        }
        return;
    }
    if let Some(draft) = draft
        && !chat.restore_failed_reviewer_elicitation(*draft, error.clone())
    {
        return;
    }
    tracing::warn!(session_id = %chat.session_id, %error, "reviewer answer failed and was shown in the UI");
    chat.report_review_refusal(error);
}

const CHAT_REMOTE_QUEUE_CAPACITY: usize = 32;
const SESSION_ACTOR_REPLACEMENT_WAIT: std::time::Duration = std::time::Duration::from_secs(5);

#[derive(Debug)]
pub(super) enum ChatRemoteOperation {
    Sync,
    RecordNotice {
        id: String,
        text: String,
    },
    Prompt {
        command_id: String,
        text: String,
        images: Vec<PromptImage>,
        files: Vec<PromptFile>,
    },
    RunShell {
        command_id: String,
        command: String,
    },
    RemoveQueuedPrompt {
        command_id: String,
        id: String,
        text: String,
        kind: QueuedCommandKind,
    },
    StopBackgroundTask {
        id: String,
    },
    GoalControl {
        command_id: String,
        action: mj_core::goal::GoalControlAction,
    },
    SetConfig {
        command_id: String,
        key: String,
        value: String,
    },
    PlanCommand {
        command_id: String,
        original: String,
        control: PlanControl,
        requested_active: bool,
        prompt: Option<String>,
    },
    Cancel {
        command_id: String,
        intent: TurnControlIntent,
        cancel_agent: bool,
        command: Option<RelayCommand>,
        shell_command_ids: Vec<String>,
    },
    ReviewerAnswer {
        role: String,
        request_id: String,
        response: ElicitationResponse,
        draft: Option<Box<ChatElicitationDraft>>,
    },
    RespondElicitation {
        request: ElicitationRequest,
        response: ElicitationResponse,
        plan_followup: Option<PlanReviewFollowup>,
    },
}

impl ChatRemoteOperation {
    fn feedback(&self) -> Option<(String, String)> {
        match self {
            Self::RemoveQueuedPrompt { id, .. } => {
                Some((format!("remove:{id}"), "Removing queued prompt…".into()))
            }
            Self::GoalControl { action, .. } => {
                Some((format!("goal:{}", action.as_str()), "Updating goal…".into()))
            }
            Self::SetConfig { key, .. } => {
                Some((format!("config:{key}"), format!("Changing {key}…")))
            }
            Self::PlanCommand { command_id, .. } => {
                Some((format!("plan:{command_id}"), "Changing plan mode…".into()))
            }
            Self::Cancel { intent, .. } => Some((
                "turn-control".into(),
                match intent {
                    TurnControlIntent::Cancel => "Interrupting turn…",
                    TurnControlIntent::Steer => "Steering turn…",
                    TurnControlIntent::ApplyQueued => "Applying queued input…",
                }
                .into(),
            )),
            Self::ReviewerAnswer {
                draft: Some(draft), ..
            } => Some((
                reviewer_answer_key(draft.reviewer_role(), draft.request()),
                "Sending reviewer answer…".into(),
            )),
            Self::RespondElicitation { request, .. } => {
                Some((format!("answer:{}", request.id), "Sending answer…".into()))
            }
            _ => None,
        }
    }
}

#[derive(Debug)]
pub(super) enum ChatRemoteResult {
    Sync(std::result::Result<(), String>),
    NoticeRecorded {
        id: String,
        result: std::result::Result<(), String>,
    },
    Prompt {
        command_id: String,
        text: String,
        images: Vec<PromptImage>,
        files: Vec<PromptFile>,
        result: std::result::Result<u64, String>,
    },
    RunShell {
        command_id: String,
        command: String,
        result: std::result::Result<u64, String>,
    },
    RemoveQueuedPrompt {
        id: String,
        text: String,
        kind: QueuedCommandKind,
        result: std::result::Result<(), String>,
    },
    StopBackgroundTask {
        id: String,
        result: std::result::Result<(), String>,
    },
    GoalControl {
        action: mj_core::goal::GoalControlAction,
        result: std::result::Result<(), String>,
    },
    SetConfig {
        key: String,
        value: String,
        result: std::result::Result<(), String>,
    },
    PlanCommand {
        command_id: String,
        original: String,
        requested_active: bool,
        control_applied: bool,
        result: std::result::Result<Option<u64>, String>,
    },
    Cancel {
        intent: TurnControlIntent,
        result: std::result::Result<(), String>,
    },
    ReviewerAnswer {
        draft: Option<Box<ChatElicitationDraft>>,
        result: std::result::Result<(), String>,
    },
    RespondElicitation {
        request: ElicitationRequest,
        desired_plan_active: Option<bool>,
        answered: bool,
        result: std::result::Result<(), String>,
    },
    DeliveryUnconfirmed {
        command_id: String,
        error: String,
    },
    FollowupUnconfirmed {
        command_id: String,
        feedback_key: String,
        desired_plan_active: Option<bool>,
        plan_command: bool,
        error: String,
    },
    WorkerFailed(String),
}

impl ChatRemoteResult {
    fn feedback_key(&self) -> Option<String> {
        match self {
            Self::FollowupUnconfirmed { feedback_key, .. } => Some(feedback_key.clone()),
            Self::RemoveQueuedPrompt { id, .. } => Some(format!("remove:{id}")),
            Self::GoalControl { action, .. } => Some(format!("goal:{}", action.as_str())),
            Self::SetConfig { key, .. } => Some(format!("config:{key}")),
            Self::PlanCommand { command_id, .. } => Some(format!("plan:{command_id}")),
            Self::Cancel { .. } => Some("turn-control".into()),
            Self::ReviewerAnswer {
                draft: Some(draft), ..
            } => Some(reviewer_answer_key(draft.reviewer_role(), draft.request())),
            Self::RespondElicitation { request, .. } => Some(format!("answer:{}", request.id)),
            _ => None,
        }
    }

    fn failure_message(&self) -> Option<&str> {
        match self {
            Self::Sync(Err(error))
            | Self::NoticeRecorded {
                result: Err(error), ..
            }
            | Self::Prompt {
                result: Err(error), ..
            }
            | Self::RunShell {
                result: Err(error), ..
            }
            | Self::RemoveQueuedPrompt {
                result: Err(error), ..
            }
            | Self::StopBackgroundTask {
                result: Err(error), ..
            }
            | Self::GoalControl {
                result: Err(error), ..
            }
            | Self::SetConfig {
                result: Err(error), ..
            }
            | Self::PlanCommand {
                result: Err(error), ..
            }
            | Self::Cancel {
                result: Err(error), ..
            }
            | Self::ReviewerAnswer {
                result: Err(error), ..
            }
            | Self::RespondElicitation {
                result: Err(error), ..
            }
            | Self::FollowupUnconfirmed { error, .. }
            | Self::DeliveryUnconfirmed { error, .. }
            | Self::WorkerFailed(error) => Some(error),
            _ => None,
        }
    }
}

fn publish_chat_remote_result(
    results: &tokio::sync::mpsc::UnboundedSender<ChatRemoteResult>,
    attached: &std::sync::Arc<std::sync::atomic::AtomicBool>,
    result: ChatRemoteResult,
) {
    if !attached.load(std::sync::atomic::Ordering::Acquire) {
        if let Some(error) = result.failure_message() {
            tracing::error!(%error, "detached chat operation failed");
        }
        return;
    }
    if let Err(error) = results.send(result)
        && let Some(error) = error.0.failure_message()
    {
        tracing::error!(%error, "chat operation failed after its UI closed");
    }
}

struct RemoteResults {
    receiver: tokio::sync::mpsc::UnboundedReceiver<ChatRemoteResult>,
    attached: std::sync::Arc<std::sync::atomic::AtomicBool>,
}
impl Drop for RemoteResults {
    fn drop(&mut self) {
        self.attached
            .store(false, std::sync::atomic::Ordering::Release);
        self.receiver.close();
        while let Ok(result) = self.receiver.try_recv() {
            if let Some(error) = result.failure_message() {
                tracing::error!(%error, "chat operation failed while detaching");
            }
        }
    }
}

pub(super) struct ChatRemoteSupervisor {
    operations: Option<tokio::sync::mpsc::Sender<ChatRemoteOperation>>,
    results: Option<RemoteResults>,
    results_tx: tokio::sync::mpsc::UnboundedSender<ChatRemoteResult>,
    attached: std::sync::Arc<std::sync::atomic::AtomicBool>,
    worker: Option<mj_core::runtime::JoinHandle<()>>,
}

impl ChatRemoteSupervisor {
    pub(super) fn spawn(
        session: ManagedSessionHandle,
        session_manager: SessionManagerControl,
    ) -> Self {
        let (operations_tx, operations_rx) = tokio::sync::mpsc::channel(CHAT_REMOTE_QUEUE_CAPACITY);
        let (results_tx, results_rx) = tokio::sync::mpsc::unbounded_channel();
        let attached = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(true));
        let worker_attached = attached.clone();
        let worker = mj_core::runtime::spawn(run_chat_remote_worker(
            session,
            session_manager,
            operations_rx,
            results_tx.clone(),
            worker_attached,
        ));
        Self {
            operations: Some(operations_tx),
            results: Some(RemoteResults {
                receiver: results_rx,
                attached: attached.clone(),
            }),
            results_tx,
            attached,
            worker: Some(worker),
        }
    }

    pub(super) fn operations(&self) -> &tokio::sync::mpsc::Sender<ChatRemoteOperation> {
        self.operations
            .as_ref()
            .expect("chat remote supervisor is attached")
    }

    pub(super) fn try_recv(
        &mut self,
    ) -> std::result::Result<ChatRemoteResult, tokio::sync::mpsc::error::TryRecvError> {
        self.results.as_mut().map_or(
            Err(tokio::sync::mpsc::error::TryRecvError::Empty),
            |results| results.receiver.try_recv(),
        )
    }

    /// Waits for the next result. `None` means the worker is gone and no
    /// further result can arrive, so the caller must stop awaiting this feed.
    /// Cancel safe: an unfinished `recv` takes no message.
    pub(super) async fn recv(&mut self) -> Option<ChatRemoteResult> {
        match &mut self.results {
            Some(results) => results.receiver.recv().await,
            None => std::future::pending().await,
        }
    }

    /// The receiver follows accepted work, even when the worker-facing view is dropped.
    pub(super) fn transfer_results(
        &mut self,
        updates: tokio::sync::mpsc::UnboundedSender<super::composer::ComposerIoUpdate>,
    ) -> Option<super::composer::RemoteResultForwarder> {
        let mut results = self.results.take()?;
        Some(super::composer::RemoteResultForwarder(Some(
            mj_core::runtime::spawn(async move {
                while let Some(result) = results.receiver.recv().await {
                    if let Err(error) =
                        updates.send(super::composer::ComposerIoUpdate::Remote(result))
                    {
                        if let super::composer::ComposerIoUpdate::Remote(result) = error.0
                            && let Some(error) = result.failure_message()
                        {
                            tracing::error!(%error, "chat operation failed after its composer closed");
                        }
                        break;
                    }
                }
            }),
        )))
    }

    pub(super) async fn take_finished(
        &mut self,
    ) -> Option<std::result::Result<(), tokio::task::JoinError>> {
        if !self
            .worker
            .as_ref()
            .is_some_and(mj_core::runtime::JoinHandle::is_finished)
        {
            return None;
        }
        Some(
            self.worker
                .take()
                .expect("finished chat worker exists")
                .await,
        )
    }
}

impl Drop for ChatRemoteSupervisor {
    fn drop(&mut self) {
        drop(self.results.take());
        drop(self.operations.take());
        let Some(worker) = self.worker.take() else {
            return;
        };
        match tokio::runtime::Handle::try_current() {
            Ok(runtime) => {
                let results = self.results_tx.clone();
                let attached = self.attached.clone();
                runtime.spawn(async move {
                    if let Err(error) = worker.await {
                        publish_chat_remote_result(
                            &results,
                            &attached,
                            ChatRemoteResult::WorkerFailed(format!(
                                "detached chat background worker failed: {error}"
                            )),
                        );
                    }
                });
            }
            Err(error) => {
                worker.abort();
                tracing::error!(%error, "could not supervise detached chat background worker");
            }
        }
    }
}

async fn run_chat_remote_worker(
    mut session: ManagedSessionHandle,
    session_manager: SessionManagerControl,
    mut operations: tokio::sync::mpsc::Receiver<ChatRemoteOperation>,
    results: tokio::sync::mpsc::UnboundedSender<ChatRemoteResult>,
    attached: std::sync::Arc<std::sync::atomic::AtomicBool>,
) {
    let mut pending = tokio::task::JoinSet::new();
    let mut accepting = true;
    loop {
        if !accepting && pending.is_empty() {
            break;
        }
        tokio::select! {
            operation = operations.recv(), if accepting => {
                let Some(operation) = operation else {
                    accepting = false;
                    continue;
                };
                if session.is_stopped() {
                    let session_id = session.session_id().to_owned();
                    match session_manager
                        .wait_for_session(&session_id, SESSION_ACTOR_REPLACEMENT_WAIT)
                        .await
                    {
                        Ok(replacement) => session = replacement,
                        Err(error) => tracing::warn!(
                            %session_id,
                            error = format!("{error:#}"),
                            "could not reacquire replacement session actor before dispatch"
                        ),
                    }
                }
                enqueue_chat_remote_operation(
                    &session,
                    &session_manager,
                    operation,
                    &mut pending,
                    &results,
                    &attached,
                ).await;
            }
            joined = pending.join_next(), if !pending.is_empty() => {
                if let Some(Err(error)) = joined {
                    publish_chat_remote_result(
                        &results,
                        &attached,
                        ChatRemoteResult::WorkerFailed(format!(
                            "chat background operation failed: {error}"
                        )),
                    );
                }
            }
        }
    }
}

async fn enqueue_chat_remote_operation(
    session: &ManagedSessionHandle,
    session_manager: &SessionManagerControl,
    operation: ChatRemoteOperation,
    pending: &mut tokio::task::JoinSet<()>,
    results: &tokio::sync::mpsc::UnboundedSender<ChatRemoteResult>,
    attached: &std::sync::Arc<std::sync::atomic::AtomicBool>,
) {
    match operation {
        ChatRemoteOperation::ReviewerAnswer {
            role,
            request_id,
            response,
            draft,
        } => {
            let control = session_manager.clone();
            let results = results.clone();
            let attached = attached.clone();
            pending.spawn(async move {
                let result = match control.session(role).await {
                    Ok(handle) => handle.respond_elicitation(request_id, response).await,
                    Err(error) => Err(error),
                }
                .map_err(|error| format!("{error:#}"));
                publish_chat_remote_result(
                    &results,
                    &attached,
                    ChatRemoteResult::ReviewerAnswer { draft, result },
                );
            });
        }
        ChatRemoteOperation::RecordNotice { id, text } => {
            let session = session.clone();
            let results = results.clone();
            let attached = attached.clone();
            pending.spawn(async move {
                let result = session
                    .submit(id.clone(), RelayCommand::RecordNotice { text })
                    .await
                    .map(|_| ())
                    .map_err(|error| format!("{error:#}"));
                publish_chat_remote_result(
                    &results,
                    &attached,
                    ChatRemoteResult::NoticeRecorded { id, result },
                );
            });
        }

        ChatRemoteOperation::Sync => match session.enqueue_sync().await {
            Ok(response) => {
                let results = results.clone();
                let attached = attached.clone();
                pending.spawn(async move {
                    let result = response.wait().await.map_err(|error| format!("{error:#}"));
                    publish_chat_remote_result(&results, &attached, ChatRemoteResult::Sync(result));
                });
            }
            Err(error) => {
                publish_chat_remote_result(
                    results,
                    attached,
                    ChatRemoteResult::Sync(Err(format!("{error:#}"))),
                );
            }
        },
        ChatRemoteOperation::Prompt {
            command_id,
            text,
            images,
            files,
        } => {
            if images.iter().any(|image| image.image.reference.is_none())
                || files.iter().any(|file| file.file.reference.is_none())
            {
                publish_chat_remote_result(
                    results,
                    attached,
                    ChatRemoteResult::Prompt {
                        command_id,
                        text,
                        images,
                        files,
                        result: Err("Prompt attachment is not ready".into()),
                    },
                );
                return;
            }
            let normalized = images;
            let prompt = PromptPayload {
                text: text.clone(),
                images: normalized.clone(),
                files: files.clone(),
            }
            .content_blocks();
            let command = RelayCommand::Prompt { prompt };
            if serde_json::to_vec(&command)
                .is_ok_and(|bytes| bytes.len() > mj_core::relay::RELAY_COMMAND_BYTE_BUDGET)
            {
                publish_chat_remote_result(
                    results,
                    attached,
                    ChatRemoteResult::Prompt {
                        command_id,
                        text,
                        images: normalized.clone(),
                        files: files.clone(),
                        result: Err(
                            "Prompt exceeds the relay command budget; shorten the text".into()
                        ),
                    },
                );
                return;
            }
            if !normalized.is_empty()
                && !session
                    .view()
                    .snapshot
                    .is_some_and(|snapshot| snapshot.operational.accepts_prompt_images())
            {
                publish_chat_remote_result(
                    results,
                    attached,
                    ChatRemoteResult::Prompt {
                        command_id,
                        text,
                        images: normalized,
                        files,
                        result: Err(super::input_state::IMAGE_CAPABILITY_NOTICE.into()),
                    },
                );
                return;
            }
            let response = session.enqueue_submit(command_id.clone(), command).await;
            match response {
                Ok(response) => {
                    let results = results.clone();
                    let attached = attached.clone();
                    pending.spawn(async move {
                        let ordinal = match response.wait().await {
                            Ok(ordinal) => ordinal,
                            Err(error) => {
                                if error.is::<mj_client::session::DeliveryUnconfirmed>() {
                                    publish_chat_remote_result(
                                        &results,
                                        &attached,
                                        ChatRemoteResult::DeliveryUnconfirmed {
                                            command_id,
                                            error: format!("{error:#}"),
                                        },
                                    );
                                    return;
                                }
                                publish_chat_remote_result(
                                    &results,
                                    &attached,
                                    ChatRemoteResult::Prompt {
                                        command_id,
                                        text,
                                        images: normalized.clone(),
                                        files: files.clone(),
                                        result: Err(format!("{error:#}")),
                                    },
                                );
                                return;
                            }
                        };
                        publish_chat_remote_result(
                            &results,
                            &attached,
                            ChatRemoteResult::Prompt {
                                command_id,
                                text: text.clone(),
                                images: normalized.clone(),
                                files: files.clone(),
                                result: Ok(ordinal),
                            },
                        );
                    });
                }
                Err(error) => {
                    publish_chat_remote_result(
                        results,
                        attached,
                        ChatRemoteResult::Prompt {
                            command_id,
                            text,
                            images: normalized,
                            files,
                            result: Err(format!("{error:#}")),
                        },
                    );
                }
            }
        }
        ChatRemoteOperation::RunShell {
            command_id,
            command,
        } => {
            let response = session
                .enqueue_submit(
                    command_id.clone(),
                    RelayCommand::RunUserShell {
                        command: command.clone(),
                    },
                )
                .await;
            match response {
                Ok(response) => {
                    let results = results.clone();
                    let attached = attached.clone();
                    pending.spawn(async move {
                        let result = response.wait().await;
                        if let Err(error) = &result
                            && error.is::<mj_client::session::DeliveryUnconfirmed>()
                        {
                            publish_chat_remote_result(
                                &results,
                                &attached,
                                ChatRemoteResult::DeliveryUnconfirmed {
                                    command_id,
                                    error: format!("{error:#}"),
                                },
                            );
                            return;
                        }
                        let result = result.map_err(|error| format!("{error:#}"));
                        publish_chat_remote_result(
                            &results,
                            &attached,
                            ChatRemoteResult::RunShell {
                                command_id,
                                command,
                                result,
                            },
                        );
                    });
                }
                Err(error) => publish_chat_remote_result(
                    results,
                    attached,
                    ChatRemoteResult::RunShell {
                        command_id,
                        command,
                        result: Err(format!("{error:#}")),
                    },
                ),
            }
        }
        ChatRemoteOperation::RemoveQueuedPrompt {
            command_id,
            id,
            text,
            kind,
        } => {
            let response = session
                .enqueue_submit(
                    command_id,
                    RelayCommand::RemoveQueuedPrompt {
                        queued_command_id: id.clone(),
                    },
                )
                .await;
            match response {
                Ok(response) => {
                    let results = results.clone();
                    let attached = attached.clone();
                    pending.spawn(async move {
                        let result = response
                            .wait()
                            .await
                            .map(|_| ())
                            .map_err(|error| format!("{error:#}"));
                        publish_chat_remote_result(
                            &results,
                            &attached,
                            ChatRemoteResult::RemoveQueuedPrompt {
                                id,
                                text,
                                kind,
                                result,
                            },
                        );
                    });
                }
                Err(error) => {
                    publish_chat_remote_result(
                        results,
                        attached,
                        ChatRemoteResult::RemoveQueuedPrompt {
                            id,
                            text,
                            kind,
                            result: Err(format!("{error:#}")),
                        },
                    );
                }
            }
        }
        ChatRemoteOperation::StopBackgroundTask { id } => {
            let session = session.clone();
            let results = results.clone();
            let attached = attached.clone();
            pending.spawn(async move {
                let result = async {
                    mj_client::daemon::connect_existing()
                        .await?
                        .http()
                        .await?
                        .stop_background_task(session.session_id(), id.clone())
                        .await
                }
                .await
                .map_err(|error| format!("{error:#}"));
                publish_chat_remote_result(
                    &results,
                    &attached,
                    ChatRemoteResult::StopBackgroundTask { id, result },
                );
            });
        }
        ChatRemoteOperation::GoalControl { command_id, action } => {
            let response = session
                .enqueue_submit(command_id, RelayCommand::GoalControl { action })
                .await;
            match response {
                Ok(response) => {
                    let results = results.clone();
                    let attached = attached.clone();
                    pending.spawn(async move {
                        let result = response
                            .wait()
                            .await
                            .map(|_| ())
                            .map_err(|error| format!("{error:#}"));
                        publish_chat_remote_result(
                            &results,
                            &attached,
                            ChatRemoteResult::GoalControl { action, result },
                        );
                    });
                }
                Err(error) => publish_chat_remote_result(
                    results,
                    attached,
                    ChatRemoteResult::GoalControl {
                        action,
                        result: Err(format!("{error:#}")),
                    },
                ),
            }
        }
        ChatRemoteOperation::SetConfig {
            command_id,
            key,
            value,
        } => {
            let response = session
                .enqueue_submit(
                    command_id,
                    RelayCommand::SetConfig {
                        key: key.clone(),
                        value: value.clone(),
                    },
                )
                .await;
            match response {
                Ok(response) => {
                    let results = results.clone();
                    let attached = attached.clone();
                    pending.spawn(async move {
                        let result = response
                            .wait()
                            .await
                            .map(|_| ())
                            .map_err(|error| format!("{error:#}"));
                        publish_chat_remote_result(
                            &results,
                            &attached,
                            ChatRemoteResult::SetConfig { key, value, result },
                        );
                    });
                }
                Err(error) => {
                    publish_chat_remote_result(
                        results,
                        attached,
                        ChatRemoteResult::SetConfig {
                            key,
                            value,
                            result: Err(format!("{error:#}")),
                        },
                    );
                }
            }
        }
        ChatRemoteOperation::PlanCommand {
            command_id,
            original,
            control,
            requested_active,
            prompt,
        } => {
            let session = session.clone();
            let results = results.clone();
            let attached = attached.clone();
            pending.spawn(async move {
                let mut control_applied = false;
                let mut unconfirmed = false;
                let result = async {
                    session
                        .apply_plan_control(command_id.clone(), control)
                        .await
                        .map_err(|error| format!("{error:#}"))?;
                    control_applied = true;
                    let Some(text) = prompt else {
                        return Ok(None);
                    };
                    let ordinal = session
                        .enqueue_submit(
                            format!("{command_id}-prompt"),
                            RelayCommand::Prompt {
                                prompt: vec![ContentBlock::Text(TextContent::new(text.clone()))],
                            },
                        )
                        .await
                        .map_err(|error| {
                            format!("mode changed, but prompt was not queued: {error:#}")
                        })?
                        .wait()
                        .await
                        .map_err(|error| {
                            unconfirmed = error.is::<mj_client::session::DeliveryUnconfirmed>();
                            format!("mode changed, but prompt failed: {error:#}")
                        })?;
                    Ok(Some(ordinal))
                }
                .await;
                publish_chat_remote_result(
                    &results,
                    &attached,
                    if unconfirmed {
                        ChatRemoteResult::FollowupUnconfirmed {
                            command_id: format!("{command_id}-prompt"),
                            feedback_key: format!("plan:{command_id}"),
                            desired_plan_active: Some(requested_active),
                            plan_command: true,
                            error: result.expect_err("unconfirmed delivery failed"),
                        }
                    } else {
                        ChatRemoteResult::PlanCommand {
                            command_id,
                            original,
                            requested_active,
                            control_applied,
                            result,
                        }
                    },
                );
            });
        }
        ChatRemoteOperation::Cancel {
            command_id,
            intent,
            cancel_agent,
            command,
            shell_command_ids,
        } => {
            let session = session.clone();
            let results = results.clone();
            let attached = attached.clone();
            pending.spawn(async move {
                let mut failures = Vec::new();
                if cancel_agent
                    && let Err(error) = session
                        .submit(
                            command_id.clone(),
                            command.unwrap_or(RelayCommand::CancelTurn),
                        )
                        .await
                {
                    failures.push(format!("agent: {error:#}"));
                }
                for (index, shell_command_id) in shell_command_ids.into_iter().enumerate() {
                    if let Err(error) = session
                        .submit(
                            format!("{command_id}-shell-{index}"),
                            RelayCommand::CancelUserShell { shell_command_id },
                        )
                        .await
                    {
                        failures.push(format!("shell: {error:#}"));
                    }
                }
                publish_chat_remote_result(
                    &results,
                    &attached,
                    ChatRemoteResult::Cancel {
                        intent,
                        result: if failures.is_empty() {
                            Ok(())
                        } else {
                            Err(failures.join("; "))
                        },
                    },
                );
            });
        }
        ChatRemoteOperation::RespondElicitation {
            request,
            response,
            plan_followup,
        } => {
            let session = session.clone();
            let results = results.clone();
            let attached = attached.clone();
            pending.spawn(async move {
                let mut answered = false;
                let mut unconfirmed = false;
                let desired_plan_active = plan_followup
                    .as_ref()
                    .map(|followup| followup.desired_active);
                let result = async {
                    session
                        .respond_elicitation(request.id.clone(), response)
                        .await
                        .map_err(|error| format!("{error:#}"))?;
                    answered = true;
                    let Some(followup) = plan_followup else {
                        return Ok(());
                    };
                    if let Some(control) = followup.control {
                        session
                            .apply_plan_control(format!("plan-review-{}-mode", request.id), control)
                            .await
                            .map_err(|error| {
                                format!("review answered, but plan mode was not changed: {error:#}")
                            })?;
                    }
                    if let Some(prompt) = followup.prompt {
                        session
                            .submit(
                                format!("plan-review-{}-feedback", request.id),
                                RelayCommand::Prompt {
                                    prompt: vec![ContentBlock::Text(TextContent::new(
                                        prompt.clone(),
                                    ))],
                                },
                            )
                            .await
                            .map_err(|error| {
                                unconfirmed = error.is::<mj_client::session::DeliveryUnconfirmed>();
                                format!("review answered, but revision feedback failed: {error:#}")
                            })?;
                    }
                    Ok(())
                }
                .await;
                publish_chat_remote_result(
                    &results,
                    &attached,
                    if unconfirmed {
                        ChatRemoteResult::FollowupUnconfirmed {
                            command_id: format!("plan-review-{}-feedback", request.id),
                            feedback_key: format!("answer:{}", request.id),
                            desired_plan_active,
                            plan_command: false,
                            error: result.expect_err("unconfirmed delivery failed"),
                        }
                    } else {
                        ChatRemoteResult::RespondElicitation {
                            request,
                            desired_plan_active,
                            answered,
                            result,
                        }
                    },
                );
            });
        }
    }
}

pub(super) fn restore_unsent_input(chat: &mut ChatState, input: &str) {
    restore_unsent_prompt(chat, PromptPayload::text(input));
}

pub(super) fn restore_unsent_prompt(chat: &mut ChatState, mut payload: PromptPayload) {
    if chat.draft_payload() == payload {
        return;
    }
    if !chat.input.is_empty() {
        payload.text.push_str("\n\n");
    }
    chat.replace_input_range(0..0, &payload);
}

/// Report a submit the relay refused as a dated notice in the conversation.
/// The composer already holds the text for a retry; the notice names it for
/// someone who was away when it failed, since its echoed row is gone.
fn report_refused_submission(chat: &mut ChatState, kind: SubmissionKind, text: &str, error: &str) {
    let mut notice = format!("{}: {error}", kind.not_sent_headline());
    let preview = queued_prompt_preview(text);
    if !preview.is_empty() {
        notice.push('\n');
        notice.push_str(&preview);
    }
    chat.conversation_notice(notice);
}

/// The command word of a one-line slash command such as `/clear`.
fn refused_slash_command<'a>(text: &'a str, images: &[PromptImage]) -> Option<&'a str> {
    let text = text.trim();
    if !images.is_empty() || text.contains('\n') || !text.starts_with('/') {
        return None;
    }
    text.split_whitespace().next()
}

pub(super) fn apply_chat_remote_result(chat: &mut ChatState, result: ChatRemoteResult) {
    // A parked composer owns delivery, but not the session/review projection.
    // Keep projection-dependent results intact until a live view owns both.
    if (chat.standby
        && matches!(
            &result,
            ChatRemoteResult::RespondElicitation { .. } | ChatRemoteResult::ReviewerAnswer { .. }
        ))
        || (!chat.review_projection_known
            && matches!(&result, ChatRemoteResult::ReviewerAnswer { .. }))
    {
        chat.deferred_form_results.push(result);
        return;
    }
    if let Some(key) = result.feedback_key()
        && !matches!(result, ChatRemoteResult::Cancel { result: Ok(()), .. })
    {
        chat.operation_feedback.remove(&key);
    }
    // Keep diagnostics in the process log as well as in recoverable rows.
    // Publishing a conversation notice must never recursively publish failure.
    if let Some(error) = result.failure_message()
        && !matches!(&result, ChatRemoteResult::ReviewerAnswer { .. })
    {
        // Reviewer recovery can wait for another form; it logs only when
        // applied, rather than on each attempt to surface the saved result.
        tracing::warn!(
            session_id = %chat.session_id,
            %error,
            "chat operation failed and was shown in the UI"
        );
    }
    match result {
        // The local row remains until projection confirms publication. A
        // failure is logged without publishing another notice about it.
        ChatRemoteResult::NoticeRecorded { result: Ok(()), .. } => {}
        ChatRemoteResult::NoticeRecorded { id, result: Err(_) } => chat.refuse_notice(&id),

        ChatRemoteResult::Sync(Ok(())) => {
            chat.connection_feedback = None;
            chat.set_transcript_loading(false);
        }
        ChatRemoteResult::Sync(Err(error)) => {
            chat.set_transcript_loading(false);
            chat.set_connection_notice(format!("Connection failed: {error}"))
        }
        ChatRemoteResult::Prompt {
            command_id,
            result: Ok(_),
            ..
        } => {
            chat.finish_submission(&command_id, true);
        }
        ChatRemoteResult::Prompt {
            command_id,
            text,
            images,
            files,
            result: Err(error),
        } => {
            if !chat.finish_submission(&command_id, false) {
                return;
            }
            let command = files
                .is_empty()
                .then(|| refused_slash_command(&text, &images))
                .flatten();
            restore_unsent_prompt(
                chat,
                PromptPayload {
                    text: text.clone(),
                    images,
                    files,
                },
            );
            // A refusal is an event in the conversation, and the draft already
            // holds the text for a retry. It becomes a dated notice in time
            // order instead of a row pinned below every later turn (I1-12).
            if let Some(command) = command {
                chat.conversation_notice(format!("{command} was not run: {error}"));
                return;
            }
            report_refused_submission(chat, SubmissionKind::Prompt, &text, &error);
        }
        ChatRemoteResult::RunShell {
            command_id,
            result: Ok(_),
            ..
        } => {
            chat.finish_submission(&command_id, true);
        }
        ChatRemoteResult::RunShell {
            command_id,
            command,
            result: Err(error),
        } => {
            if !chat.finish_submission(&command_id, false) {
                return;
            }
            restore_unsent_input(chat, &format!("!{command}"));
            report_refused_submission(chat, SubmissionKind::Shell, &command, &error);
        }
        ChatRemoteResult::RemoveQueuedPrompt { result: Ok(()), .. } => {}
        ChatRemoteResult::RemoveQueuedPrompt {
            id,
            text,
            kind,
            result: Err(error),
        } => {
            chat.fail_queued_prompt_removal(id, text, kind);
            chat.conversation_notice(format!("Queued prompt was not removed: {error}"));
        }
        ChatRemoteResult::StopBackgroundTask { result: Ok(()), .. } => {
            // The provider's acknowledgement only means it accepted the stop
            // request. The next activity snapshot remains authoritative for
            // removing the row and its pending label.
        }
        ChatRemoteResult::StopBackgroundTask {
            id,
            result: Err(error),
        } => chat.fail_background_stop(&id, &error),
        ChatRemoteResult::GoalControl { action, result } => match result {
            Ok(()) => {}
            Err(error) => {
                restore_unsent_input(chat, &format!("/goal {}", action.as_str()));
                chat.conversation_notice(format!("/goal {} failed: {error}", action.as_str()));
            }
        },
        ChatRemoteResult::SetConfig { result: Ok(()), .. } => {}
        ChatRemoteResult::SetConfig {
            key,
            value,
            result: Err(error),
        } => {
            restore_unsent_input(chat, &config_command_text(&key, &value));
            chat.conversation_notice(format!("Configuration was not changed: {error}"));
        }
        ChatRemoteResult::PlanCommand {
            command_id,
            requested_active,
            result: Ok(_),
            ..
        } => {
            chat.plan_command_pending = false;
            chat.finish_plan_mode_change(requested_active);
            chat.finish_submission(&format!("{command_id}-prompt"), true);
        }
        ChatRemoteResult::PlanCommand {
            command_id,
            original,
            requested_active,
            control_applied,
            result: Err(error),
        } => {
            let unsent = chat.finish_submission(&format!("{command_id}-prompt"), false);
            chat.plan_command_pending = false;
            chat.finish_plan_mode_change(control_applied == requested_active);
            if unsent {
                restore_unsent_input(chat, &original);
            }
            chat.conversation_notice(format!("Plan command was not completed: {error}"));
        }
        ChatRemoteResult::Cancel { intent, result } => {
            chat.turn_control_submitting = false;
            if result.is_err() {
                chat.turn_control_awaiting_state = None;
            }
            if chat.turn_control_awaiting_state.is_none()
                && chat.cancelling_prompt_id.is_none()
                && !chat.steering.as_ref().is_some_and(|s| s.holds_queue())
            {
                chat.operation_feedback.remove("turn-control");
            }
            if let Err(error) = result {
                chat.turn_control_error = Some(intent.failure_notice(&error));
                chat.turn_control_dialog_open = intent != TurnControlIntent::Cancel;
                chat.conversation_notice(intent.failure_notice(&error));
            }
        }
        ChatRemoteResult::ReviewerAnswer { draft, result } => {
            finish_reviewer_answer(chat, draft, result)
        }
        ChatRemoteResult::RespondElicitation {
            request,
            desired_plan_active,
            result: Ok(()),
            ..
        } => {
            if let Some(active) = desired_plan_active {
                chat.finish_plan_mode_change(active);
            }
            chat.finish_submission(&format!("plan-review-{}-feedback", request.id), true);
        }
        ChatRemoteResult::RespondElicitation {
            request,
            answered,
            result: Err(error),
            ..
        } => {
            chat.finish_submission(&format!("plan-review-{}-feedback", request.id), false);
            if !answered {
                chat.restore_failed_elicitation(request, format!("Answer was not sent: {error}"));
            }
            chat.conversation_notice(if answered {
                format!("Answer sent; follow-up failed: {error}")
            } else {
                format!("Answer was not sent: {error}")
            });
        }
        ChatRemoteResult::FollowupUnconfirmed {
            command_id,
            desired_plan_active,
            plan_command,
            error,
            ..
        } => {
            if plan_command {
                chat.plan_command_pending = false;
            }
            if let Some(active) = desired_plan_active {
                chat.finish_plan_mode_change(active);
            }
            chat.unconfirm_submission(&command_id, &error);
        }
        ChatRemoteResult::DeliveryUnconfirmed { command_id, error } => {
            chat.unconfirm_submission(&command_id, &error)
        }
        ChatRemoteResult::WorkerFailed(error) => {
            chat.unconfirm_all_submissions(&error);
            chat.operation_feedback.clear();
            if chat.fail_all_background_stops() {
                chat.conversation_notice(format!("Background task could not be stopped: {error}"));
            } else {
                chat.conversation_notice(error);
            }
        }
    }
}

pub(super) fn queue_chat_remote_operation(
    operations: &tokio::sync::mpsc::Sender<ChatRemoteOperation>,
    operation: ChatRemoteOperation,
    chat: &mut ChatState,
) {
    // Reserve admission before replacing an unconfirmed receipt. If the
    // local queue refuses the retry, the original identity remains recoverable.
    let permit = operations.try_reserve();
    let retrying = match &operation {
        ChatRemoteOperation::Prompt { command_id, .. }
        | ChatRemoteOperation::RunShell { command_id, .. } => {
            chat.recoverable_submission_id() == Some(command_id.as_str())
        }
        _ => false,
    };
    if retrying && permit.is_err() {
        chat.set_notice("The session command queue could not accept the resend; try again");
        return;
    }
    let feedback_key = operation.feedback().map(|(key, text)| {
        chat.operation_feedback.insert(key.clone(), text);
        key
    });
    match &operation {
        ChatRemoteOperation::Prompt {
            command_id,
            text,
            images,
            files,
        } => chat.begin_submission(
            command_id.clone(),
            SubmissionKind::Prompt,
            PromptPayload {
                text: text.clone(),
                images: images.clone(),
                files: files.clone(),
            },
            "Sending…",
        ),
        ChatRemoteOperation::RunShell {
            command_id,
            command,
        } => chat.begin_submission(
            command_id.clone(),
            SubmissionKind::Shell,
            PromptPayload::text(command.clone()),
            "Sending…",
        ),
        ChatRemoteOperation::PlanCommand {
            command_id,
            prompt: Some(text),
            ..
        } => chat.begin_submission(
            format!("{command_id}-prompt"),
            SubmissionKind::Prompt,
            PromptPayload::text(text.clone()),
            "Changing mode…",
        ),
        ChatRemoteOperation::RespondElicitation {
            request,
            plan_followup: Some(followup),
            ..
        } => {
            if let Some(text) = &followup.prompt {
                chat.begin_submission(
                    format!("plan-review-{}-feedback", request.id),
                    SubmissionKind::Prompt,
                    PromptPayload::text(text.clone()),
                    "Sending answer…",
                );
            }
        }
        _ => {}
    }
    match permit {
        Ok(permit) => {
            permit.send(operation);
        }
        Err(_) => {
            if let Some(key) = feedback_key {
                chat.operation_feedback.remove(&key);
            }
            match operation {
                ChatRemoteOperation::Prompt {
                    command_id,
                    text,
                    images,
                    files,
                } => {
                    chat.finish_submission(&command_id, false);
                    restore_unsent_prompt(
                        chat,
                        PromptPayload {
                            text: text.clone(),
                            images,
                            files,
                        },
                    );
                    report_refused_submission(
                        chat,
                        SubmissionKind::Prompt,
                        &text,
                        "session command queue is full",
                    );
                }
                ChatRemoteOperation::RunShell {
                    command_id,
                    command,
                } => {
                    chat.finish_submission(&command_id, false);
                    report_refused_submission(
                        chat,
                        SubmissionKind::Shell,
                        &command,
                        "session command queue is full",
                    );
                    restore_unsent_input(chat, &format!("!{command}"));
                }
                ChatRemoteOperation::RemoveQueuedPrompt { id, text, kind, .. } => {
                    chat.fail_queued_prompt_removal(id, text, kind);
                }
                ChatRemoteOperation::StopBackgroundTask { id } => {
                    chat.fail_background_stop(&id, "session command queue is full");
                }
                ChatRemoteOperation::GoalControl { action, .. } => {
                    restore_unsent_input(chat, &format!("/goal {}", action.as_str()));
                }
                ChatRemoteOperation::SetConfig { key, value, .. } => {
                    restore_unsent_input(chat, &config_command_text(&key, &value));
                }
                ChatRemoteOperation::PlanCommand {
                    command_id,
                    original,
                    requested_active,
                    ..
                } => {
                    chat.finish_submission(&format!("{command_id}-prompt"), false);
                    chat.plan_command_pending = false;
                    chat.finish_plan_mode_change(!requested_active);
                    restore_unsent_input(chat, &original);
                }
                ChatRemoteOperation::ReviewerAnswer { draft, .. } => {
                    finish_reviewer_answer(chat, draft, Err("session command queue is full".into()))
                }
                ChatRemoteOperation::RespondElicitation { request, .. } => {
                    chat.finish_submission(&format!("plan-review-{}-feedback", request.id), false);
                    chat.restore_failed_elicitation(
                        request,
                        "Answer was not sent: session command queue is full".into(),
                    );
                }
                ChatRemoteOperation::Cancel { intent, .. } => {
                    chat.turn_control_submitting = false;
                    chat.turn_control_awaiting_state = None;
                    chat.turn_control_error =
                        Some(intent.failure_notice("session command queue is full"));
                    chat.turn_control_dialog_open = intent == TurnControlIntent::Steer;
                }
                ChatRemoteOperation::Sync | ChatRemoteOperation::RecordNotice { .. } => {}
            }
            chat.set_notice("The session command queue is full; the command was not sent");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::chat::test_support::{snapshot, transcript_text};
    use base64::Engine as _;
    use mj_core::state::{MaterializedSession, TranscriptBody, TranscriptItem};

    fn valid_image() -> ClipboardImage {
        let mut bytes = Vec::new();
        {
            let mut encoder = png::Encoder::new(&mut bytes, 2, 2);
            encoder.set_color(png::ColorType::Rgba);
            encoder.set_depth(png::BitDepth::Eight);
            let mut writer = encoder.write_header().unwrap();
            writer
                .write_image_data(&[
                    255, 0, 0, 255, 0, 255, 0, 255, 0, 0, 255, 255, 255, 255, 0, 255,
                ])
                .unwrap();
        }
        ClipboardImage::from_png_base64(base64::engine::general_purpose::STANDARD.encode(bytes))
            .unwrap()
    }

    /// Whether any transcript row contains `text`, at a width wide enough that
    /// nothing under test wraps.
    fn transcript_shows(chat: &mut ChatState, text: &str) -> bool {
        transcript_text(chat, 100)
            .iter()
            .any(|line| line.contains(text))
    }

    // Hard-won: 4c23909e0: a late rejected answer labeled the next request with the old request's failure.
    #[test]
    fn rejected_elicitation_does_not_label_a_newer_form() {
        let mut chat = ChatState::new(&snapshot(), &[]);
        let old = ElicitationRequest {
            id: "old".into(),
            message: "Old approval".into(),
            title: None,
            description: None,
            fields: Vec::new(),
            tool_permission: None,
        };
        let mut new = old.clone();
        new.id = "new".into();
        new.message = "New approval".into();
        chat.restore_elicitation(new.clone());
        apply_chat_remote_result(
            &mut chat,
            ChatRemoteResult::RespondElicitation {
                request: old.clone(),
                desired_plan_active: None,
                answered: false,
                result: Err("late rejection".into()),
            },
        );
        assert_eq!(chat.elicitation.as_ref().unwrap().request(), &new);
        let lines = crate::chat::test_support::drawn_transcript(&mut chat, 100, 24);
        let form_start = chat
            .frame_surfaces
            .surface(crate::selection::SurfaceId::ElicitationMessage)
            .unwrap()
            .rect
            .y as usize;
        assert!(
            !lines[form_start..]
                .iter()
                .any(|line| line.contains("Answer was not sent"))
        );
        assert!(transcript_shows(
            &mut chat,
            "Answer was not sent: late rejection"
        ));
        // Hard-won: 57e492d: identical request payloads from two harnesses shared a primary error.
        chat.elicitation = None;
        chat.show_review_role_elicitation(Some("reviewer".into()), new.clone());
        chat.pending_elicitations = vec![new.clone()];
        apply_chat_remote_result(
            &mut chat,
            ChatRemoteResult::RespondElicitation {
                request: new,
                desired_plan_active: None,
                answered: false,
                result: Err("primary-only failure".into()),
            },
        );
        assert!(
            !serde_json::to_string(&chat.elicitation_draft())
                .unwrap()
                .contains("primary-only failure")
        );
        // The following independent scenario has no reviewer surface.
        chat.elicitation = None;
        chat.elicitation_is_reviewers = false;
        chat.elicitation_role = None;
        // Hard-won: 5dc2084: a parked primary rejection revived a request removed by the refreshed projection.
        let config: mj_core::config::Config = serde_json::from_str(r#"{"version":0}"#).unwrap();
        let mut parked = ChatState::standby(
            "parked-primary",
            &config,
            Default::default(),
            Default::default(),
        );
        parked.adopt_live_composer(chat.take_live_composer().unwrap());
        apply_chat_remote_result(
            &mut parked,
            ChatRemoteResult::RespondElicitation {
                request: old,
                desired_plan_active: None,
                answered: false,
                result: Err("ended request".into()),
            },
        );
        chat.apply_materialized(&MaterializedSession::empty("parked-primary"), &[], &[]);
        chat.adopt_live_composer(parked.take_live_composer().unwrap());
        chat.apply_deferred_form_results();
        assert!(chat.elicitation.is_none());
    }

    #[test]
    fn rejected_steering_is_not_reported_as_failed_cancellation() {
        let mut chat = ChatState::new(&snapshot(), &[]);
        apply_chat_remote_result(
            &mut chat,
            ChatRemoteResult::Cancel {
                intent: TurnControlIntent::Steer,
                result: Err("session disconnected".into()),
            },
        );
        assert!(transcript_shows(
            &mut chat,
            "Steering request failed: session disconnected"
        ));
    }

    #[tokio::test]
    async fn prompt_reacquires_replacement_actor_before_dispatch() {
        let fixture = mj_client::session::replacement_session_test_fixture("session-replaced", 73);
        let mut remote = ChatRemoteSupervisor::spawn(fixture.stopped, fixture.control);

        remote
            .operations()
            .send(ChatRemoteOperation::Prompt {
                command_id: "prompt-1".into(),
                text: "keep going".into(),
                images: Vec::new(),
                files: Vec::new(),
            })
            .await
            .unwrap();

        let result = tokio::time::timeout(std::time::Duration::from_secs(1), remote.recv())
            .await
            .expect("replacement dispatch completed")
            .expect("remote worker stayed open");
        assert!(matches!(
            result,
            ChatRemoteResult::Prompt {
                command_id: _,
                text,
                images,
                result: Ok(73),
                ..
            } if text == "keep going" && images.is_empty()
        ));
    }

    /// Installing an image writes the session's attachment store under the
    /// data directory, so the image test runs alone with a directory of its
    /// own. Returns whether this process is that run.
    fn in_isolated_store(test: &str) -> bool {
        const CHILD: &str = "MJ_CHAT_ISOLATED_STORE_CHILD";
        if std::env::var_os(CHILD).is_some() {
            return true;
        }
        let directory = tempfile::tempdir().unwrap();
        let test = format!(
            "{}::{test}",
            module_path!()
                .strip_prefix("mj_chat::")
                .unwrap_or(module_path!())
        );
        let mut command = std::process::Command::new(std::env::current_exe().unwrap());
        command
            .args(["--exact", &test, "--nocapture"])
            .env(CHILD, "1")
            .env("MJ_DATA_DIR", directory.path().join("data"))
            .env("MJ_CONFIG_DIR", directory.path().join("config"));
        let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
        assert!(
            output.status.success(),
            "isolated {test} failed\nstdout:\n{}\nstderr:\n{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
        false
    }

    // Hard-won: #1514: upload blocked chat actions and oversized persisted drafts.
    #[tokio::test]
    async fn image_bytes_reach_the_session_actor_and_oversized_prompts_are_refused_intact() {
        if !in_isolated_store(
            "image_bytes_reach_the_session_actor_and_oversized_prompts_are_refused_intact",
        ) {
            return;
        }
        // The session actor fixture and the control endpoint change independently:
        // require upload acknowledgement before the actor receives a reference.
        use mj_client::daemon::{
            ApiEndpointMetadata, DaemonAction, DaemonIdentity, DaemonMetadata, DaemonPlacement,
            DaemonReply, PROTOCOL_VERSION, RequestEnvelope, ResponseEnvelope, read_frame,
            write_frame,
        };
        use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let http = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let metadata = DaemonMetadata {
            protocol_version: PROTOCOL_VERSION,
            pid: std::process::id(),
            address: listener.local_addr().unwrap(),
            token: "test-upload-token".into(),
            started_at: "now".into(),
            build_version: "test".into(),
            instance_id: "chat-upload".into(),
            placement: DaemonPlacement::Host,
        };
        let metadata_path = mj_client::daemon::metadata_path();
        std::fs::create_dir_all(metadata_path.parent().unwrap()).unwrap();
        std::fs::write(metadata_path, serde_json::to_vec(&metadata).unwrap()).unwrap();
        mj_client::daemon::write_api_endpoint(&ApiEndpointMetadata {
            address: http.local_addr().unwrap(),
            token: "test-http-token".into(),
            pid: metadata.pid,
            instance_id: metadata.instance_id.clone(),
            protocol_version: PROTOCOL_VERSION,
        })
        .unwrap();
        let discovery = mj_core::runtime::spawn(async move {
            for _ in 0..7 {
                let (mut stream, _) = listener.accept().await.unwrap();
                let request: RequestEnvelope = read_frame(&mut stream).await.unwrap();
                assert_eq!(request.token, metadata.token);
                assert!(matches!(request.action, DaemonAction::Identity));
                write_frame(
                    &mut stream,
                    &ResponseEnvelope {
                        protocol_version: PROTOCOL_VERSION,
                        request_id: request.request_id,
                        result: Ok(DaemonReply::Identity(DaemonIdentity {
                            instance_id: metadata.instance_id.clone(),
                            build_version: metadata.build_version.clone(),
                            placement: DaemonPlacement::Host,
                        })),
                    },
                )
                .await
                .unwrap();
            }
        });
        let (upload_started, started) = tokio::sync::oneshot::channel();
        let (legacy_upload_started, legacy_started) = tokio::sync::oneshot::channel();
        let (receipt_upload_started, receipt_started) = tokio::sync::oneshot::channel();
        let uploads = mj_core::runtime::spawn(async move {
            let mut cancellation_checks = [
                (0, upload_started),
                (1, legacy_upload_started),
                (4, receipt_upload_started),
            ]
            .into_iter()
            .peekable();
            for attempt in 0..7 {
                let (stream, _) = http.accept().await.unwrap();
                let mut stream = BufReader::new(stream);
                let mut line = String::new();
                stream.read_line(&mut line).await.unwrap();
                let path = line.split_whitespace().nth(1).unwrap();
                let path = path.to_owned();
                assert!(line.starts_with("POST "));
                let mut length = None;
                let mut authorized = false;
                loop {
                    line.clear();
                    assert_ne!(stream.read_line(&mut line).await.unwrap(), 0);
                    if line == "\r\n" {
                        break;
                    }
                    let (name, value) = line.split_once(':').unwrap();
                    match name.to_ascii_lowercase().as_str() {
                        "content-length" => length = Some(value.trim().parse::<usize>().unwrap()),
                        "authorization" => authorized = value.trim() == "Bearer test-http-token",
                        _ => {}
                    }
                }
                assert!(authorized);
                let mut bytes = vec![0; length.unwrap()];
                stream.read_exact(&mut bytes).await.unwrap();
                if attempt == 6 {
                    assert_eq!(path, "/api/v1/sessions/image-session/background-tasks/stop");
                    let body: mj_client::http::StopBackgroundTaskRequest =
                        serde_json::from_slice(&bytes).unwrap();
                    assert_eq!(body.background_task_id, "terminal:provider-task");
                    stream.write_all(b"HTTP/1.1 202 Accepted\r\nContent-Length: 0\r\nConnection: close\r\n\r\n").await.unwrap();
                    continue;
                }
                let session_id = path
                    .strip_prefix("/api/v1/sessions/")
                    .unwrap()
                    .strip_suffix("/attachments")
                    .unwrap();
                if cancellation_checks
                    .peek()
                    .is_some_and(|(index, _)| *index == attempt)
                {
                    cancellation_checks.next().unwrap().1.send(()).unwrap();
                    assert_eq!(
                        stream.read(&mut [0u8; 1]).await.unwrap(),
                        0,
                        "cancel drops the upload connection"
                    );
                    continue;
                }
                let optimized = mj_client::image::optimize_image(&bytes).unwrap();
                let reference = mj_core::attachment::AttachmentRef::new(
                    &optimized.bytes,
                    optimized.mime_type,
                    optimized.width,
                    optimized.height,
                )
                .unwrap();
                mj_core::attachment::AttachmentStore::controller(session_id)
                    .unwrap()
                    .install(&reference, &optimized.bytes)
                    .unwrap();
                let body = serde_json::json!({"attachment": reference}).to_string();
                stream.write_all(format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                    body.len(),
                ).as_bytes()).await.unwrap();
            }
        });
        let mut fixture = mj_client::session::replacement_session_test_fixture("image-session", 19);
        let materialized = mj_core::state::MaterializedSession::empty("image-session");
        let mut operational =
            mj_core::relay::RelaySnapshot::new("image-session".into()).operational_state();
        operational.agent_capabilities = Some(Box::new(
            serde_json::from_value(serde_json::json!({"promptCapabilities": {"image": true}}))
                .unwrap(),
        ));
        fixture
            .replacement_view
            .send_replace(mj_client::session::ManagedSessionView {
                attention: Default::default(),
                connected: true,
                connection_generation: 1,
                error: None,
                snapshot: Some(mj_core::state::ManagedSessionSnapshot {
                    window: mj_core::state::ProjectionWindow::of(&materialized),
                    materialized,
                    operational: operational.into(),
                    latest_credential_sync_signal: None,
                    worker_build: None,
                    subagent_requests: Default::default(),
                    subagent_completions: Default::default(),
                    subagent_peer_accepted_requests: Default::default(),
                    subagent_queue_error: None,
                }),
            });
        let mut remote = ChatRemoteSupervisor::spawn(fixture.stopped, fixture.control);
        use base64::Engine as _;
        let mut raw = base64::engine::general_purpose::STANDARD
            .decode(valid_image().data_base64.as_bytes())
            .unwrap();
        raw.resize(9 * 1024 * 1024, 0);
        let pasted = ClipboardImage {
            data_base64: base64::engine::general_purpose::STANDARD.encode(raw).into(),
            mime_type: "image/png".into(),
            reference: None,
        };
        let mut composer = crate::chat::test_support::grok_chat();
        composer.set_prompt_images_supported(true);
        composer.bind_composer_session(Some("image-session"));
        assert!(composer.queue_attachment(
            crate::chat::composer::AttachmentSource::Clipboard(pasted.clone()),
            crate::chat::input_state::AttachmentFallback::FailedMarker
        ));
        assert!(composer.draft_payload().encode_draft().len() < 8 * 1024 * 1024);
        started.await.unwrap();
        composer.restore_elicitation(ElicitationRequest {
            id: "during-upload".into(),
            message: "Answer now".into(),
            title: None,
            description: None,
            fields: Vec::new(),
            tool_permission: None,
        });
        assert!(composer.elicitation.is_some());
        composer.elicitation = None;
        composer.clear_input();
        composer.drain_composer();
        // Legacy drafts carry inline bytes and must re-enter preparation.
        composer.restore_draft(PromptPayload::with_image("legacy", valid_image()).encode_draft());
        composer.drain_composer();
        legacy_started.await.unwrap();
        assert!(composer.draft_payload().images[0].image.is_pending());
        let saved = composer.encoded_draft();
        assert_eq!(
            PromptPayload::decode_draft(&saved).unwrap().images[0].image,
            valid_image()
        );
        drop(composer); // Exit with an unacknowledged legacy upload.
        let mut composer = crate::chat::test_support::grok_chat();
        composer.set_prompt_images_supported(true);
        composer.restore_draft(saved);
        assert_eq!(composer.draft_payload().images[0].image, valid_image());
        composer.bind_composer_session(Some("image-session"));
        assert!(composer.draft_payload().encode_draft().len() < 8 * 1024 * 1024);
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            loop {
                composer.drain_composer();
                if composer.draft_payload().images[0].image.reference.is_some() {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert!(
            composer.draft_payload().images[0]
                .image
                .data_base64
                .is_empty()
        );
        assert!(
            PromptPayload::decode_draft(&composer.encoded_draft())
                .unwrap()
                .images[0]
                .image
                .reference
                .is_some()
        );
        composer.clear_input();
        assert!(composer.queue_attachment(
            crate::chat::composer::AttachmentSource::Clipboard(pasted),
            crate::chat::input_state::AttachmentFallback::FailedMarker,
        ));
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            loop {
                composer.drain_composer();
                if composer.draft_payload().images[0].image.reference.is_some() {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        let draft = composer.encoded_draft();
        assert!(draft.len() < 8 * 1024 * 1024);
        let restored = PromptPayload::decode_draft(&draft).unwrap();
        let image = restored.images[0].image.clone();
        assert!(image.data_base64.is_empty());
        let mut normalized_image = None;
        for text in ["", "inspect this"] {
            let payload = PromptPayload::with_image(text, image.clone());
            remote
                .operations()
                .send(ChatRemoteOperation::Prompt {
                    command_id: format!("image-{text}"),
                    text: payload.text.clone(),
                    images: payload.images.clone(),
                    files: payload.files.clone(),
                })
                .await
                .unwrap();
            let command =
                tokio::time::timeout(std::time::Duration::from_secs(2), fixture.submitted.recv())
                    .await
                    .unwrap()
                    .unwrap();
            let RelayCommand::Prompt { prompt } = command else {
                panic!("expected image prompt command");
            };
            let image_block = prompt
                .iter()
                .find_map(|block| match block {
                    ContentBlock::Image(image) => Some(image),
                    ContentBlock::Text(_) => None,
                    _ => None,
                })
                .expect("image prompt contains an image block");
            assert!(image_block.data.is_empty());
            let reference = mj_core::attachment::image_reference(image_block)
                .unwrap()
                .expect("image prompt contains an attachment reference");
            assert_eq!((reference.width, reference.height), (2, 2));

            let Some(ChatRemoteResult::Prompt {
                command_id: _,
                images,
                result: Ok(19),
                ..
            }) = remote.recv().await
            else {
                panic!("expected successful image prompt result");
            };
            assert_eq!(images.len(), 1);
            assert_eq!(images[0].image.reference.as_ref(), Some(&reference));
            normalized_image = Some(images[0].image.clone());
        }
        // The supervisor must consult the latest view, even if the composer
        // queued the image while support was still advertised.
        fixture.replacement_view.send_modify(|view| {
            view.snapshot
                .as_mut()
                .unwrap()
                .operational
                .agent_capabilities = None;
        });
        let revoked = PromptPayload::with_image("keep this draft", image.clone());
        remote
            .operations()
            .send(ChatRemoteOperation::Prompt {
                command_id: "capability-revoked".into(),
                text: revoked.text.clone(),
                images: revoked.images.clone(),
                files: Vec::new(),
            })
            .await
            .unwrap();
        let result = tokio::time::timeout(std::time::Duration::from_secs(2), remote.recv())
            .await
            .unwrap()
            .unwrap();
        assert!(
            matches!(result, ChatRemoteResult::Prompt { text, images, result: Err(error), .. }
            if text == revoked.text && images.len() == 1 && error.contains("advertised image support"))
        );
        assert!(fixture.submitted.try_recv().is_err());

        let huge =
            PromptPayload::with_image("x".repeat(mj_core::relay::RELAY_COMMAND_BYTE_BUDGET), image);
        remote
            .operations()
            .send(ChatRemoteOperation::Prompt {
                command_id: "too-big".into(),
                text: huge.text.clone(),
                images: huge.images.clone(),
                files: Vec::new(),
            })
            .await
            .unwrap();
        let result = tokio::time::timeout(std::time::Duration::from_secs(2), remote.recv())
            .await
            .unwrap()
            .unwrap();
        let mut expected_images = huge.images.clone();
        expected_images[0].image = normalized_image.expect("successful image was normalized");
        assert!(matches!(
            result,
            ChatRemoteResult::Prompt {
                command_id: _,
                text,
                images,
                result: Err(_),
                ..
            } if text == huge.text && images == expected_images
        ));
        assert!(
            fixture.submitted.try_recv().is_err(),
            "oversized input must not reach the actor"
        );
        // Old receipt bytes stay durable during preparation; retry identity and
        // the different visible draft both survive closing the first composer.
        composer.set_input("different visible draft".into());
        composer.begin_submission(
            "old-receipt".into(),
            SubmissionKind::Prompt,
            PromptPayload::with_image("old image", valid_image()),
            "Sending…",
        );
        composer.unconfirm_submission("old-receipt", "lost acknowledgement");
        let saved = composer.encoded_draft();
        composer.restore_draft(saved);
        assert!(composer.prepare_receipt_retry("old-receipt", "image-session"));
        assert!(composer.prepare_receipt_retry("old-receipt", "image-session")); // one job per ID
        receipt_started.await.unwrap();
        let saved = composer.encoded_draft();
        assert!(saved.contains(valid_image().data_base64.as_ref()));
        drop(composer);
        let mut composer = crate::chat::test_support::grok_chat();
        composer.restore_draft(saved);
        assert_eq!(composer.input, "different visible draft");
        assert!(composer.prepare_receipt_retry("old-receipt", "image-session"));
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            loop {
                composer.drain_composer();
                if composer
                    .composer_runtime
                    .prepared_receipt_retries
                    .pop_front()
                    .is_some()
                {
                    break;
                }
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
        assert_eq!(composer.input, "different visible draft");
        assert!(
            !composer
                .encoded_draft()
                .contains(valid_image().data_base64.as_ref())
        );
        let operation = composer.resend_submission("old-receipt").unwrap();
        assert!(
            matches!(&operation, ChatRemoteOperation::Prompt { command_id, images, .. }
            if command_id == "old-receipt" && images[0].image.reference.is_some())
        );
        fixture.replacement_view.send_modify(|view| {
            view.snapshot
                .as_mut()
                .unwrap()
                .operational
                .agent_capabilities = Some(Box::new(
                serde_json::from_value(serde_json::json!({"promptCapabilities": {"image": true}}))
                    .unwrap(),
            ));
        });
        remote.operations().send(operation).await.unwrap();
        assert!(matches!(
            fixture.submitted.recv().await.unwrap(),
            RelayCommand::Prompt { .. }
        ));
        assert!(
            matches!(remote.recv().await.unwrap(), ChatRemoteResult::Prompt { command_id, result: Ok(19), .. } if command_id == "old-receipt")
        );
        assert!(fixture.submitted.try_recv().is_err());
        remote
            .operations()
            .send(ChatRemoteOperation::StopBackgroundTask {
                id: "terminal:provider-task".into(),
            })
            .await
            .unwrap();
        assert!(matches!(
            remote.recv().await.unwrap(),
            ChatRemoteResult::StopBackgroundTask { id, result: Ok(()) }
                if id == "terminal:provider-task"
        ));
        uploads.await.unwrap();
        discovery.await.unwrap();
    }

    #[tokio::test]
    async fn malformed_inline_image_is_refused_before_actor_dispatch() {
        let mut fixture =
            mj_client::session::replacement_session_test_fixture("malformed-image-session", 23);
        let mut remote = ChatRemoteSupervisor::spawn(fixture.stopped, fixture.control);
        let image = ClipboardImage {
            data_base64: "not-base64".into(),
            mime_type: "image/png".into(),
            reference: None,
        };
        let payload = PromptPayload::with_image("inspect", image);

        remote
            .operations()
            .send(ChatRemoteOperation::Prompt {
                command_id: "malformed-image".into(),
                text: payload.text.clone(),
                images: payload.images.clone(),
                files: Vec::new(),
            })
            .await
            .unwrap();

        let result = tokio::time::timeout(std::time::Duration::from_secs(2), remote.recv())
            .await
            .unwrap()
            .unwrap();
        assert!(matches!(
            result,
            ChatRemoteResult::Prompt {
                command_id: _,
                text,
                images,
                result: Err(_),
                ..
            } if text == payload.text && images == payload.images
        ));
        assert!(
            fixture.submitted.try_recv().is_err(),
            "malformed image must not reach the actor"
        );
    }

    #[test]
    fn full_remote_queue_restores_unsent_input_without_blocking() {
        let (operations, _receiver) = tokio::sync::mpsc::channel(1);
        operations.try_send(ChatRemoteOperation::Sync).unwrap();
        let mut chat = ChatState::new(&snapshot(), &[]);
        chat.set_input("new draft".into());

        queue_chat_remote_operation(
            &operations,
            ChatRemoteOperation::Prompt {
                command_id: "prompt-1".into(),
                text: "unsent prompt".into(),
                images: Vec::new(),
                files: Vec::new(),
            },
            &mut chat,
        );

        assert_eq!(chat.input, "unsent prompt\n\nnew draft");
        assert!(
            chat.notice()
                .as_deref()
                .is_some_and(|notice| notice.contains("queue is full"))
        );
    }

    #[test]
    fn failed_plan_control_restores_the_full_command_and_rolls_back_mode() {
        for (control_applied, expected_mode) in [(false, "default"), (true, "plan")] {
            let mut chat = crate::chat::test_support::grok_chat();
            if !control_applied {
                chat.finish_plan_mode_change(true);
            }
            chat.plan_command_pending = true;

            apply_chat_remote_result(
                &mut chat,
                ChatRemoteResult::PlanCommand {
                    command_id: "test-submit".into(),
                    original: "/plan inspect this".into(),
                    requested_active: true,
                    control_applied,
                    result: Err(if control_applied {
                        "mode changed, but prompt failed".into()
                    } else {
                        "rejected".into()
                    }),
                },
            );

            assert_eq!(chat.current_mode(), Some(expected_mode));
            assert_eq!(chat.input, "/plan inspect this");
            assert!(!chat.plan_command_pending);
        }
    }

    #[test]
    fn full_remote_queue_restores_a_shell_command_with_its_prefix() {
        let (operations, _receiver) = tokio::sync::mpsc::channel(1);
        operations.try_send(ChatRemoteOperation::Sync).unwrap();
        let mut chat = ChatState::new(&snapshot(), &[]);

        queue_chat_remote_operation(
            &operations,
            ChatRemoteOperation::RunShell {
                command_id: "shell-1".into(),
                command: "cargo test".into(),
            },
            &mut chat,
        );

        assert_eq!(chat.input, "!cargo test");
    }

    // Hard-won: 81e6e3b: refused prompts vanished on projection rebuild, implying they had been sent
    #[test]
    fn a_refused_prompt_stays_in_the_transcript_after_a_projection_rebuild() {
        let mut chat = ChatState::new(&snapshot(), &[]);
        chat.set_input("later draft".into());

        apply_chat_remote_result(
            &mut chat,
            ChatRemoteResult::Prompt {
                command_id: "test-submit".into(),
                text: "read the journal\nand summarise it".into(),
                images: Vec::new(),
                files: Vec::new(),
                result: Err("relay attach failed".into()),
            },
        );

        // The failure remains in the conversation and preserves the draft.
        assert!(chat.notice().is_none());
        assert_eq!(
            chat.input,
            "read the journal\nand summarise it\n\nlater draft"
        );
        assert!(transcript_shows(
            &mut chat,
            "Prompt was not sent: relay attach failed"
        ));
        assert!(transcript_shows(
            &mut chat,
            "read the journal and summarise it"
        ));
        // The row is timestamped like the rest of the transcript.
        assert!(transcript_shows(&mut chat, "Mjolnir · "));

        // A newer projection rebuilds the entries; the notice is local until
        // the journal has it, so it has to outlive that.
        let mut session = MaterializedSession::empty("1234567890");
        session.applied_event_ordinal = 9;
        chat.apply_materialized(&session, &[], &[]);

        assert!(transcript_shows(
            &mut chat,
            "Prompt was not sent: relay attach failed"
        ));
    }

    /// The screenshot case: a prompt refused while context is being cleared.
    /// The relay refuses the notice too, so it is sent again once the journal
    /// moves on, and then sits above the next prompt instead of below it.
    #[test]
    fn a_prompt_refused_during_a_clear_lands_in_time_order_once_the_clear_ends() {
        // What `ActiveChat::publish_conversation_notices` does for each
        // notice it hands to the relay. Returns how many it sent.
        fn publish(chat: &mut ChatState) -> usize {
            let applied = chat.latest_seq;
            let mut sent = 0;
            for notice in &mut chat.conversation_notices {
                if !notice.submitted {
                    notice.submitted = true;
                    notice.sent_at = applied;
                    sent += 1;
                }
            }
            sent
        }
        fn at(ordinal: u64) -> MaterializedSession {
            let mut session = MaterializedSession::empty("1234567890");
            session.applied_event_ordinal = ordinal;
            session
        }
        fn item(stable_id: String, position: u64, body: TranscriptBody) -> TranscriptItem {
            TranscriptItem {
                stable_id,
                position,
                latest_content_event_ordinal: None,
                created_at_ms: 10,
                last_changed_at_ms: 10,
                body,
            }
        }
        let clearing = "Context is being cleared; wait for the new conversation";
        let mut chat = ChatState::new(&snapshot(), &[]);
        chat.apply_materialized(&at(4), &[], &[]);
        apply_chat_remote_result(
            &mut chat,
            ChatRemoteResult::Prompt {
                command_id: "test-submit".into(),
                text: "tweak the close tool description".into(),
                images: Vec::new(),
                files: Vec::new(),
                result: Err(clearing.into()),
            },
        );
        let id = chat.conversation_notices[0].id.clone();
        let text = chat.conversation_notices[0].text.clone();
        assert_eq!(
            text,
            format!("Prompt was not sent: {clearing}\ntweak the close tool description")
        );
        assert_eq!(publish(&mut chat), 1);
        let refused = |id: &str| ChatRemoteResult::NoticeRecorded {
            id: id.to_owned(),
            result: Err(clearing.into()),
        };

        // Refused, and nothing has happened since: no resend, even when the
        // same projection is applied again.
        apply_chat_remote_result(&mut chat, refused(&id));
        chat.apply_materialized(&at(4), &[], &[]);
        assert_eq!(publish(&mut chat), 0);

        // The journal moves on, so it is sent again.
        chat.apply_materialized(&at(6), &[], &[]);
        assert_eq!(publish(&mut chat), 1);

        // Refused again, but the journal moved before the reply arrived: it
        // is resent at once rather than waiting for yet another event.
        chat.apply_materialized(&at(7), &[], &[]);
        apply_chat_remote_result(&mut chat, refused(&id));
        assert_eq!(publish(&mut chat), 1);

        // Journaled, then a later prompt is sent: the notice appears once,
        // above that prompt, and the chat holds no local copy.
        let mut journaled = at(9);
        journaled.transcript.push(
            item(
                format!("system:notice:{id}"),
                8,
                TranscriptBody::System { text },
            )
            .into(),
        );
        journaled.transcript.push(
            item(
                "user:9".into(),
                9,
                TranscriptBody::User {
                    content: vec![serde_json::json!({"type": "text", "text": "a later prompt"})],
                },
            )
            .into(),
        );
        chat.apply_materialized(&journaled, &[], &[]);
        assert!(chat.conversation_notices.is_empty());
        let screen = transcript_text(&mut chat, 100);
        let notice = screen
            .iter()
            .position(|line| line.contains("Prompt was not sent"));
        let later = screen
            .iter()
            .position(|line| line.contains("a later prompt"));
        assert!(notice.is_some() && notice < later, "{screen:#?}");
        assert_eq!(
            screen
                .iter()
                .filter(|line| line.contains("Prompt was not sent"))
                .count(),
            1
        );
    }

    #[test]
    fn failed_fast_update_restores_the_user_facing_toggle_command() {
        let mut chat = ChatState::new(&snapshot(), &[]);

        apply_chat_remote_result(
            &mut chat,
            ChatRemoteResult::SetConfig {
                key: "fast-mode".into(),
                value: "on".into(),
                result: Err("rejected".into()),
            },
        );

        assert_eq!(chat.input, "/fast");
        assert!(transcript_shows(
            &mut chat,
            "Configuration was not changed: rejected"
        ));
    }
}
