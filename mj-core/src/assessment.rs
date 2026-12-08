//! One semantic assessment and durable action for a completed physical turn.
use std::collections::BTreeMap;

use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::activity::verdict::{CompletionEvidence, TurnEvidence};
use crate::continuation::{ASSISTANT_BYTES, EvidenceMessage, USER_BYTES};

pub const PROTOCOL: u32 = 25;
pub const AUTOMATION_CONFIDENCE: f32 = 0.90;
/// A handback bounces when unfinished leads finished by at least this share of
/// the two, and the stop categories together stay at or below
/// [`HANDBACK_STOP_PROBABILITY`]. Measured 2026-11-11 on 428 labeled handbacks:
/// the recall of P(unfinished) >= .50 with half its false bounces, which were
/// mostly permitted stops. Chosen after the holdout was read; unconfirmed.
pub const HANDBACK_UNFINISHED_SHARE: f64 = 0.30;
pub const HANDBACK_STOP_PROBABILITY: f64 = 0.30;
pub const REQUIRED_INPUT_PROBABILITY: f64 = 0.50;
pub const REQUIRED_INPUT_RATIO: f64 = 2.5;
pub const FINISHED_WORK_PROBABILITY: f64 = 0.80;
// Provider scores are rounded; tolerate floating point representation at a boundary.
const PROBABILITY_EPSILON: f64 = 1e-12;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Failure {
    None,
    TransientProvider,
    Quota,
    Other,
    Unclear,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Input {
    None,
    RedundantRequest,
    Required,
    Unclear,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Work {
    Finished,
    AuthorizedUnfinished,
    Waiting,
    Unclear,
}

/// Whether anyone still depends on the background commands the session holds.
/// Asked only when leftover processes are the one thing keeping a session
/// from being quiet; see `mj_core::activity::quiet_at`.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Background {
    Needed,
    Unneeded,
    Unclear,
}

/// Whether the latest reply appears to be closing the turn or continuing it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Reply {
    Closing,
    Continuing,
    Unclear,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Judgment<T> {
    pub choice: T,
    pub confidence: f32,
    /// Full provider distribution, separate from confidence. Empty only in old
    /// durable judgments; their previously stored action remains authoritative.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub probabilities: BTreeMap<String, f64>,
}
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Verdict {
    pub failure: Judgment<Failure>,
    pub input: Judgment<Input>,
    pub work: Judgment<Work>,
    /// Absent from answers older proxies return, and ignored unless the
    /// request listed background commands.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub background: Option<Judgment<Background>>,
    /// Absent from frozen v6 and older answers.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reply: Option<Judgment<Reply>>,
}
/// GLiDE handback distribution; all six categories are required at the boundary.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HandbackProbabilities {
    pub unfinished: f64,
    pub needs_parent_input: f64,
    pub blocked: f64,
    pub permitted_stop: f64,
    pub finished: f64,
    pub unclear: f64,
}
impl HandbackProbabilities {
    pub fn parse(value: &Value) -> Result<Self> {
        let probabilities: Self = serde_json::from_value(value.clone())?;
        let values = [
            probabilities.unfinished,
            probabilities.needs_parent_input,
            probabilities.blocked,
            probabilities.permitted_stop,
            probabilities.finished,
            probabilities.unclear,
        ];
        ensure!(
            values
                .iter()
                .all(|p| p.is_finite() && (0.0..=1.0).contains(p)),
            "invalid handback probability"
        );
        // GLiDE rounds individual scores; the working client allows 0.03 total drift.
        ensure!(
            (values.iter().sum::<f64>() - 1.0).abs() <= 0.03,
            "invalid handback distribution"
        );
        Ok(probabilities)
    }
}
pub fn handback_needs_more_work(p: &HandbackProbabilities) -> bool {
    let decided = p.unfinished + p.finished;
    let stops = p.needs_parent_input + p.blocked + p.permitted_stop;
    decided > 0.0
        && p.unfinished + PROBABILITY_EPSILON >= HANDBACK_UNFINISHED_SHARE * decided
        && stops <= HANDBACK_STOP_PROBABILITY + PROBABILITY_EPSILON
}

#[cfg(test)]
mod handback_tests {
    use super::*;

    #[test]
    fn handback_glide_distribution_boundary_and_malformed_answers() {
        // Unfinished at exactly 30% of unfinished+finished, stops at exactly .30.
        let mut value = serde_json::json!({"unfinished":0.18,"needs_parent_input":0.1,
            "blocked":0.1,"permitted_stop":0.1,"finished":0.42,"unclear":0.1});
        assert!(handback_needs_more_work(
            &HandbackProbabilities::parse(&value).unwrap()
        ));
        value["permitted_stop"] = serde_json::json!(0.11);
        value["unclear"] = serde_json::json!(0.09);
        assert!(
            !handback_needs_more_work(&HandbackProbabilities::parse(&value).unwrap()),
            "a stop category above the guard must not bounce"
        );
        value["permitted_stop"] = serde_json::json!(0.1);
        value["unfinished"] = serde_json::json!(0.17);
        value["finished"] = serde_json::json!(0.43);
        assert!(!handback_needs_more_work(
            &HandbackProbabilities::parse(&value).unwrap()
        ));
        value["unfinished"] = serde_json::json!(-0.1);
        assert!(HandbackProbabilities::parse(&value).is_err());
        value.as_object_mut().unwrap().remove("unfinished");
        assert!(HandbackProbabilities::parse(&value).is_err());
    }
}

impl Verdict {
    pub fn parse(response: &Value) -> Result<Self> {
        fn choice<T: serde::de::DeserializeOwned>(
            answers: &Value,
            key: &str,
            allowed: &[&str],
        ) -> Result<Judgment<T>> {
            let answer = &answers[key];
            ensure!(answer["type"] == "choice", "invalid {key} answer type");
            let confidence = answer["confidence"]
                .as_f64()
                .context("missing confidence")?;
            ensure!(
                confidence.is_finite() && (0.0..=1.0).contains(&confidence),
                "invalid confidence"
            );
            let probabilities: BTreeMap<String, f64> = serde_json::from_value(
                answer
                    .get("probabilities")
                    .context(format!("missing {key} probabilities"))?
                    .clone(),
            )
            .with_context(|| format!("invalid {key} probabilities"))?;
            ensure!(
                probabilities.len() == allowed.len()
                    && allowed.iter().all(|name| probabilities.contains_key(*name)),
                "incomplete {key} probabilities"
            );
            ensure!(
                probabilities
                    .values()
                    .all(|p| p.is_finite() && (0.0..=1.0).contains(p))
                    && (probabilities.values().sum::<f64>() - 1.0).abs()
                        <= 0.005 * allowed.len() as f64 + PROBABILITY_EPSILON,
                "invalid {key} probability distribution"
            );
            let selected = answer["choice"].as_str().context("missing choice")?;
            ensure!(
                probabilities
                    .get(selected)
                    .is_some_and(|winner| probabilities
                        .values()
                        .all(|p| *winner + PROBABILITY_EPSILON >= *p)),
                "{key} choice is not a probability winner"
            );
            Ok(Judgment {
                choice: serde_json::from_value(answer["choice"].clone())?,
                confidence: confidence as f32,
                probabilities,
            })
        }
        let answers = response
            .get("answers")
            .context("missing assessment answers")?;
        Ok(Self {
            failure: choice(
                answers,
                "failure",
                &["none", "transient_provider", "quota", "other", "unclear"],
            )?,
            input: choice(
                answers,
                "input",
                &["none", "redundant_request", "required", "unclear"],
            )?,
            work: choice(
                answers,
                "work",
                &["finished", "authorized_unfinished", "waiting", "unclear"],
            )?,
            background: answers
                .get("background")
                .filter(|answer| !answer.is_null())
                .map(|_| choice(answers, "background", &["needed", "unneeded", "unclear"]))
                .transpose()?,
            reply: answers
                .get("reply")
                .filter(|answer| !answer.is_null())
                .map(|_| choice(answers, "reply", &["closing", "continuing", "unclear"]))
                .transpose()?,
        })
    }
    pub fn requires_input(&self) -> bool {
        self.input.choice == Input::Required
            && self
                .input
                .probabilities
                .get("required")
                .is_some_and(|winner| {
                    let runner_up = self
                        .input
                        .probabilities
                        .iter()
                        .filter(|(name, _)| name.as_str() != "required")
                        .map(|(_, probability)| *probability)
                        .fold(0.0_f64, f64::max);
                    *winner + PROBABILITY_EPSILON >= REQUIRED_INPUT_PROBABILITY
                        && *winner + PROBABILITY_EPSILON >= REQUIRED_INPUT_RATIO * runner_up
                })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Action {
    RetryProvider,
    RecoverQuota,
    /// Legacy: decoded from stored assessments; no longer produced by the
    /// GLiDE rule, and nothing acts on it.
    Continue,
    AwaitInput,
    Finished,
    Wait,
    Uncertain,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Status {
    Pending,
    Assessed,
    Deferred,
    Scheduled,
    Consumed,
    Superseded,
    Failed,
}

/// Identity of the completed turn whose inferred question a person can dismiss.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct InferredQuestion {
    pub turn_id: String,
    pub completed_ordinal: u64,
}

/// A request remains open across agent-only turns until the person responds.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct OpenRequest {
    pub question: InferredQuestion,
    pub question_message: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct TurnAssessment {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub attention: Option<crate::attention::AssessmentAttention>,
    pub turn_id: String,
    pub completed_ordinal: u64,
    pub revision: u64,
    pub completed_at_ms: i64,
    pub completion: CompletionEvidence,
    pub evidence: Option<TurnEvidence>,
    pub verdict: Option<Verdict>,
    /// Validated completed-turn GLiDE distributions; action remains authoritative on replay.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub glide: Option<crate::activity::eot_glide::types::Probabilities>,
    pub action: Option<Action>,
    pub status: Status,
    pub reason: String,
    pub failures: u32,
    pub retry_at_ms: Option<i64>,
    /// Transcript stable id of the assistant reply that holds the open
    /// request, located after an `AwaitInput` assessment. Clients scroll to it
    /// when the user opens the session. Unset when no reply was located.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub question_message: Option<String>,
}
impl TurnAssessment {
    pub fn pending(turn_id: String, ordinal: u64, at: i64, completion: CompletionEvidence) -> Self {
        Self {
            attention: None,
            turn_id,
            completed_ordinal: ordinal,
            revision: ordinal,
            completed_at_ms: at,
            completion,
            evidence: None,
            verdict: None,
            glide: None,
            action: None,
            status: Status::Pending,
            reason: "awaiting_classification".into(),
            failures: 0,
            retry_at_ms: None,
            question_message: None,
        }
    }
    /// Classify this turn again at `revision`: everything derived from the
    /// previous verdict goes, including which reply held its question, so the
    /// next verdict and its question locator start from nothing.
    pub fn classify_again(&mut self, revision: u64) {
        self.revision = revision;
        self.status = Status::Pending;
        self.evidence = None;
        self.verdict = None;
        self.glide = None;
        self.attention = None;
        self.action = None;
        self.question_message = None;
    }
    pub fn current(&self) -> bool {
        !matches!(self.status, Status::Consumed | Status::Superseded)
    }
    /// A failure reason no retry can fix: no classifier exists, or it refused
    /// this evidence for good. Such an assessment is finished, and its stored
    /// `reason` is how a later worker recognizes that.
    pub fn final_failure(reason: &str) -> bool {
        matches!(reason, "classifier_unavailable" | "classifier_rejected")
    }
    pub fn inferred_question(&self) -> Option<InferredQuestion> {
        (self.current() && self.action == Some(Action::AwaitInput)).then(|| InferredQuestion {
            turn_id: self.turn_id.clone(),
            completed_ordinal: self.completed_ordinal,
        })
    }
    pub fn question_dismissed(&self) -> bool {
        self.status == Status::Superseded && self.reason == "question_dismissed"
    }
    pub fn matches_completion(&self, outcome: &crate::state::MaterializedTurnOutcome) -> bool {
        self.turn_id == outcome.command_id && self.completed_ordinal == outcome.completed_ordinal
    }
    /// Only the assessment of this exact completion may interpret its reply.
    pub fn applies_to(&self, outcome: &crate::state::MaterializedTurnOutcome) -> bool {
        self.matches_completion(outcome) && self.current()
    }
    pub fn needs_classification(&self, now: i64) -> bool {
        matches!(self.status, Status::Pending | Status::Failed)
            && self.retry_at_ms.is_none_or(|at| at <= now)
    }
}

/// Public status without transcript evidence or provider diagnostics.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Summary {
    pub turn_id: String,
    pub revision: u64,
    pub status: Status,
    pub action: Option<Action>,
    pub reason: String,
    pub retry_at_ms: Option<i64>,
}
impl From<&TurnAssessment> for Summary {
    fn from(a: &TurnAssessment) -> Self {
        Self {
            turn_id: a.turn_id.clone(),
            revision: a.revision,
            status: a.status,
            action: a.action,
            reason: a.reason.clone(),
            retry_at_ms: a.retry_at_ms,
        }
    }
}

/// Whole authorization messages, retained independently of the rendering summary.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ContextHistory {
    pub messages: Vec<EvidenceMessage>,
    pub authorization_complete: bool,
    pub assistant_history_omitted: bool,
    #[serde(default)]
    pub open_assistant_id: Option<String>,
    #[serde(default)]
    pub final_reply_omitted: bool,
    /// How many leading stored entries the person set aside without a
    /// message of their own (a dismissed `?` or an answered elicitation): an
    /// exclusive end position in `messages`. Every method that removes
    /// stored entries moves it with them. It is never cleared at write time:
    /// a genuine person message after it ends its effect, and whether a
    /// delivered prompt is genuine is decided at read time by today's rules
    /// (see [`ContextHistory::reader_view`]).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub set_aside_through: Option<usize>,
}

impl Default for ContextHistory {
    fn default() -> Self {
        Self {
            messages: vec![],
            authorization_complete: true,
            assistant_history_omitted: false,
            open_assistant_id: None,
            final_reply_omitted: false,
            set_aside_through: None,
        }
    }
}
/// Most messages fit whole; a pasted document is kept by its head and tail
/// with an explicit marker, so one paste cannot use up the whole budget.
pub const MESSAGE_HEAD_BYTES: usize = 4 * 1024;
pub const MESSAGE_TAIL_BYTES: usize = 2 * 1024;
/// Total entries the wire contract allows (`ContinuationEvidence::validate`
/// and the proxy validator). Assistant entries give way first; only a
/// history with this many user messages on its own is refused.
pub const MAX_MESSAGES: usize = 256;

pub(crate) const TRIM_MIDDLE_MARKER_SUFFIX: &str =
    " bytes omitted from the middle of this message ...]\n";

/// Keep the first [`MESSAGE_HEAD_BYTES`] and last [`MESSAGE_TAIL_BYTES`] of
/// a long message, with the omitted byte count in between.
#[must_use]
pub fn trim_middle(text: &str) -> String {
    if text.len() <= MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES {
        return text.to_owned();
    }
    let head_end = text.floor_char_boundary(MESSAGE_HEAD_BYTES);
    let tail_start = text.ceil_char_boundary(text.len() - MESSAGE_TAIL_BYTES);
    format!(
        "{}\n[... {}{TRIM_MIDDLE_MARKER_SUFFIX}{}",
        &text[..head_end],
        tail_start - head_end,
        &text[tail_start..]
    )
}

fn append_trimmed(existing: &mut String, delta: &str) {
    if delta.is_empty() {
        return;
    }
    let marker_start = "\n[... ";
    // `trim_middle` freezes the head at its last character boundary before
    // MESSAGE_HEAD_BYTES and only produces strings longer than
    // MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES with a tail of at most
    // MESSAGE_TAIL_BYTES. In the resulting string byte 4096 may be inside
    // the ASCII marker, so inspect the (at most three) earlier boundaries.
    let head_end = if existing.len() > MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES {
        (MESSAGE_HEAD_BYTES.saturating_sub(3)..=MESSAGE_HEAD_BYTES)
            .rev()
            .find(|&offset| {
                existing.is_char_boundary(offset)
                    && existing
                        .get(offset..)
                        .is_some_and(|rest| rest.starts_with(marker_start))
            })
    } else {
        None
    };
    if let Some(head_end) = head_end {
        let count_start = head_end + marker_start.len();
        let Some(suffix_offset) = existing[count_start..].find(TRIM_MIDDLE_MARKER_SUFFIX) else {
            append_unmarked(existing, delta);
            return;
        };
        let count_end = count_start + suffix_offset;
        let count_text = &existing[count_start..count_end];
        let tail_start = count_end + TRIM_MIDDLE_MARKER_SUFFIX.len();
        if !count_text.is_empty()
            && count_text.bytes().all(|byte| byte.is_ascii_digit())
            && existing.len() - tail_start <= MESSAGE_TAIL_BYTES
            && let Ok(prev_omitted) = count_text.parse::<usize>()
        {
            let mut tail_buf = String::with_capacity(existing.len() - tail_start + delta.len());
            tail_buf.push_str(&existing[tail_start..]);
            tail_buf.push_str(delta);
            let drop_bytes =
                tail_buf.ceil_char_boundary(tail_buf.len().saturating_sub(MESSAGE_TAIL_BYTES));
            let new_omitted = prev_omitted.saturating_add(drop_bytes);
            *existing = format!(
                "{}\n[... {new_omitted}{TRIM_MIDDLE_MARKER_SUFFIX}{}",
                &existing[..head_end],
                &tail_buf[drop_bytes..]
            );
            return;
        }
    }
    append_unmarked(existing, delta);
}

fn append_unmarked(existing: &mut String, delta: &str) {
    existing.push_str(delta);
    if existing.len() > MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES {
        *existing = trim_middle(existing);
    }
}

impl ContextHistory {
    fn user_bytes(&self) -> usize {
        self.messages
            .iter()
            .filter(|m| m.role == "user")
            .map(|m| m.text.len())
            .sum()
    }

    pub fn user_count(&self) -> usize {
        self.messages.iter().filter(|m| m.role == "user").count()
    }

    fn assistant_bytes(&self) -> usize {
        self.messages
            .iter()
            .filter(|m| m.role == "assistant")
            .map(|m| m.text.len())
            .sum()
    }

    /// Evict the oldest assistant entry that is not the one being written.
    /// Returns false when none remains.
    fn evict_oldest_assistant(&mut self) -> bool {
        let protected = self.open_assistant_id.clone();
        let Some(i) = self
            .messages
            .iter()
            .position(|m| m.role == "assistant" && Some(&m.id) != protected.as_ref())
        else {
            return false;
        };
        if i + 1 == self.messages.len() {
            self.final_reply_omitted = true;
        }
        self.remove_entry(i);
        self.assistant_history_omitted = true;
        true
    }

    /// Remove one stored entry. All removals go through here or
    /// [`Self::drain_front`] so `set_aside_through` keeps naming the same
    /// entries.
    fn remove_entry(&mut self, i: usize) {
        self.messages.remove(i);
        if let Some(fence) = &mut self.set_aside_through
            && i < *fence
        {
            *fence -= 1;
        }
        self.check_fence();
    }

    fn drain_front(&mut self, end: usize) {
        self.messages.drain(..end);
        if let Some(fence) = &mut self.set_aside_through {
            *fence = fence.saturating_sub(end);
        }
        self.check_fence();
    }

    fn check_fence(&self) {
        debug_assert!(
            self.set_aside_through
                .is_none_or(|fence| fence <= self.messages.len()),
            "set_aside_through points past the stored entries"
        );
    }

    /// Drop the oldest user message together with any assistant entries
    /// before the next user message, which answered it or an earlier one.
    /// The history stays complete: every user message still in it is whole,
    /// and the window is the newest part of the conversation, so a later
    /// instruction is never dropped before an earlier one. Returns false
    /// when no user entry remains.
    fn evict_oldest_exchange(&mut self) -> bool {
        let Some(first) = self.messages.iter().position(|m| m.role == "user") else {
            return false;
        };
        // Without a later user message, keep the replies that follow it.
        let end = self.messages[first + 1..]
            .iter()
            .position(|m| m.role == "user")
            .map_or(first + 1, |next| first + 1 + next);
        if self.messages[..end].iter().any(|m| m.role == "assistant") {
            self.assistant_history_omitted = true;
        }
        self.drain_front(end);
        true
    }

    pub fn user(&mut self, id: &str, prompt: &[agent_client_protocol::v1::schema::ContentBlock]) {
        self.user_with_source(id, prompt, false);
    }

    /// Include the parent's assignments only in handback-check evidence.
    pub fn handback_user(
        &mut self,
        id: &str,
        prompt: &[agent_client_protocol::v1::schema::ContentBlock],
    ) {
        self.user_with_source(id, prompt, true);
    }

    fn user_with_source(
        &mut self,
        id: &str,
        prompt: &[agent_client_protocol::v1::schema::ContentBlock],
        handback: bool,
    ) {
        use agent_client_protocol::v1::schema::ContentBlock;
        self.open_assistant_id = None;
        let mut text = String::new();
        let mut non_text = false;
        for block in prompt {
            if let ContentBlock::Text(t) = block {
                if !text.is_empty() {
                    text.push('\n');
                }
                text.push_str(&t.text);
            } else {
                non_text = true;
            }
        }
        // A prompt Mjolnir submitted is not the person's, whatever it carries.
        if !(crate::continuation::is_user_authored_message(Some(id), &text)
            || handback && crate::continuation::GeneratedPrompt::is_subagent_assignment(id))
        {
            return;
        }
        if non_text {
            self.authorization_complete = false;
        }
        if text.trim().is_empty() {
            return;
        }
        let text = trim_middle(&text);
        // The byte budget is for user text alone. When it is full, the oldest
        // exchanges give way so the current request is always present. Only
        // a message that cannot be carried whole makes the history incomplete.
        while (self.user_bytes() + text.len() > USER_BYTES || self.user_count() >= MAX_MESSAGES)
            && self.evict_oldest_exchange()
        {}
        self.make_room(MAX_MESSAGES - 1);
        self.messages.push(EvidenceMessage {
            id: format!("user:{id}"),
            role: "user".into(),
            text,
        });
        debug_assert!(self.messages.len() <= MAX_MESSAGES);
    }

    /// The one enforcement of the proxy's entry cap (it refuses more than
    /// `MAX_MESSAGES`): shrink to `limit` entries, oldest assistant entries
    /// first (never the one being written), then the oldest exchange. This
    /// also repairs a history an earlier build stored over the cap.
    fn make_room(&mut self, limit: usize) {
        while self.messages.len() > limit
            && (self.evict_oldest_assistant() || self.evict_oldest_exchange())
        {}
    }

    /// Bring a stored history within the proxy's entry cap before it is sent.
    /// Writing already keeps new entries under it; this repairs a history an
    /// earlier build stored over it, by the same rule.
    pub fn fit_wire_cap(&mut self) {
        self.make_room(MAX_MESSAGES);
    }

    /// The person set aside every stored entry. A dismissal belongs to a
    /// completed turn, so an open assistant message at the end
    /// (`through_open` false) is a later turn's text and stays visible. An
    /// answered elicitation arrives mid-turn and ends the current reply
    /// (`through_open` true): the open message is set aside too, and the
    /// next chunk starts a new entry. `open_assistant_id` is unchanged, so
    /// the reply keeps one identity for the question message.
    pub fn set_aside_replies(&mut self, through_open: bool) {
        let open_at_end = self.messages.last().is_some_and(|m| {
            m.role == "assistant" && Some(&m.id) == self.open_assistant_id.as_ref()
        });
        let len = self.messages.len();
        self.set_aside_through = Some(if open_at_end && !through_open {
            len - 1
        } else {
            len
        });
    }

    /// The history as readers must see it. It is stored as written (journal
    /// digests cover it), so this is the one place that interprets it:
    /// - user messages that today's rules attribute to Mjolnir are dropped;
    /// - assistant entries inside the set-aside fence and after the latest
    ///   genuine person message are dropped; a fence older than that message
    ///   drops nothing.
    ///
    /// Both positions are stored indices. The result carries no fence.
    #[must_use]
    pub fn reader_view(&self) -> Self {
        let genuine = |m: &EvidenceMessage| {
            m.role != "user" || crate::continuation::is_user_authored_message(Some(&m.id), &m.text)
        };
        let fence = self.set_aside_through.unwrap_or(0);
        let after_user = self
            .messages
            .iter()
            .rposition(|m| m.role == "user" && genuine(m))
            .map_or(0, |i| i + 1);
        let messages = self
            .messages
            .iter()
            .enumerate()
            .filter(|(i, m)| {
                genuine(m) && !(m.role == "assistant" && *i >= after_user && *i < fence)
            })
            .map(|(_, m)| m.clone())
            .collect();
        Self {
            messages,
            set_aside_through: None,
            ..self.clone()
        }
    }

    pub fn assistant(&mut self, id: Option<&str>, ordinal: u64, text: &str) {
        let id = id
            .map(str::to_owned)
            .or_else(|| self.open_assistant_id.clone())
            .unwrap_or_else(|| format!("agent:{ordinal}"));
        // Text continues the open message only while that message is the
        // last entry and outside the fence; after an answered elicitation it
        // starts a new entry that shares the reply's id.
        let fence = self.set_aside_through.unwrap_or(0);
        let last_index = self.messages.len().wrapping_sub(1);
        if self.open_assistant_id.as_deref() == Some(&id)
            && last_index >= fence
            && self
                .messages
                .last()
                .is_some_and(|m| m.role == "assistant" && m.id == id)
        {
            let last = self.messages.last_mut().expect("checked above");
            append_trimmed(&mut last.text, text);
        } else {
            self.final_reply_omitted = false;
            self.messages.push(EvidenceMessage {
                id: id.clone(),
                role: "assistant".into(),
                text: trim_middle(text),
            });
        }
        self.open_assistant_id = Some(id);
        // Oldest assistant entries give way to the byte budget; the entry
        // being written is never evicted.
        while self.assistant_bytes() > ASSISTANT_BYTES && self.evict_oldest_assistant() {}
        self.make_room(MAX_MESSAGES);
        debug_assert!(self.messages.len() <= MAX_MESSAGES);
    }
    /// Evict the oldest assistant entries, never the final reply, until
    /// `fits` accepts the history. Returns false when nothing more can go.
    pub fn shrink_until(&mut self, mut fits: impl FnMut(&Self) -> bool) -> bool {
        while !fits(self) {
            let protected = self
                .messages
                .last()
                .filter(|m| m.role == "assistant")
                .map(|m| m.id.clone());
            let Some(i) = self
                .messages
                .iter()
                .position(|m| m.role == "assistant" && Some(&m.id) != protected.as_ref())
            else {
                return false;
            };
            self.remove_entry(i);
            self.assistant_history_omitted = true;
        }
        true
    }

    /// Whether a user message in this history is one that today's rules
    /// attribute to Mjolnir. Histories are stored as written (journal event
    /// digests cover them), so one kept by an earlier worker can hold a
    /// prompt a newer rule recognizes, such as another session's message.
    pub fn has_generated_prompts(&self) -> bool {
        self.messages.iter().any(|m| {
            m.role == "user" && !crate::continuation::is_user_authored_message(Some(&m.id), &m.text)
        })
    }

    pub fn evidence(&self) -> crate::continuation::ContinuationEvidence {
        crate::continuation::ContinuationEvidence {
            messages: self.messages.clone(),
            assistant_history_omitted: self.assistant_history_omitted,
        }
    }
}

/// Exact request publication and person-input frontier at a checkpoint cut.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct CheckpointOpenRequest {
    pub request: Option<OpenRequest>,
    pub person_input_through: u64,
}

/// Kept at the archive boundary as JSON so canonical equality remains exact.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Checkpoint {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub open_request: Option<CheckpointOpenRequest>,
    pub version: u32,
    pub context: Option<ContextHistory>,
    pub assessment: Option<TurnAssessment>,
    pub continuation: crate::continuation::ContinuationState,
    pub capacity_retry: Option<crate::relay::CapacityRetry>,
    pub turn_completion: Option<crate::activity::verdict::TurnCompletion>,
}
impl Checkpoint {
    pub fn decode(value: &Value) -> Result<Self> {
        let state: Self = serde_json::from_value(value.clone())?;
        ensure!(
            state.version == 1,
            "unsupported assessment checkpoint version"
        );
        ensure!(
            serde_json::to_vec(value)?.len() <= 256 * 1024,
            "assessment checkpoint exceeds budget"
        );
        Ok(state)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn append_in_chunks(text: &str, chunk_bytes: &[usize]) -> String {
        let mut result = String::new();
        let mut offset = 0;
        let mut chunk_index = 0;
        while offset < text.len() {
            let requested_end =
                (offset + chunk_bytes[chunk_index % chunk_bytes.len()]).min(text.len());
            let end = text.ceil_char_boundary(requested_end);
            append_trimmed(&mut result, &text[offset..end]);
            offset = end;
            chunk_index += 1;
        }
        result
    }

    #[test]
    fn incremental_trim_is_invariant_under_ascii_chunking() {
        let input = format!("{}{}", "a".repeat(6145), "b".repeat(10));
        let expected = trim_middle(&input);
        let output = append_in_chunks(&input, &[6145, 10]);
        assert_eq!(output, expected);
        assert!(output.contains(&format!("\n[... 11{TRIM_MIDDLE_MARKER_SUFFIX}")));
    }

    #[test]
    fn incremental_trim_is_invariant_for_multibyte_boundaries_and_chunks() {
        let pattern = "é界🙂";
        let input: String = pattern.chars().cycle().take(3000).collect();
        let expected = trim_middle(&input);
        for chunks in [&[1][..], &[7], &[100], &[4097], &[6145, 10]] {
            assert_eq!(
                append_in_chunks(&input, chunks),
                expected,
                "chunks={chunks:?}"
            );
        }
    }

    #[test]
    fn appending_to_persisted_trimmed_text_does_not_count_its_marker() {
        let original = format!("{}{}", "a".repeat(6145), "b".repeat(10));
        let mut persisted = trim_middle(&original);
        let delta = "c".repeat(25);
        append_trimmed(&mut persisted, &delta);
        assert_eq!(persisted, trim_middle(&(original + &delta)));

        let mut short = "short text".to_owned();
        append_trimmed(&mut short, "");
        assert_eq!(short, "short text");
    }
    fn verdict(failure: Failure, input: Input, work: Work) -> Verdict {
        Verdict {
            failure: Judgment {
                choice: failure,
                confidence: 0.99,
                probabilities: Default::default(),
            },
            input: Judgment {
                choice: input,
                confidence: 0.99,
                probabilities: [(
                    serde_json::to_value(input)
                        .unwrap()
                        .as_str()
                        .unwrap()
                        .to_owned(),
                    1.0,
                )]
                .into(),
            },
            work: Judgment {
                choice: work,
                confidence: 0.99,
                probabilities: [(
                    serde_json::to_value(work)
                        .unwrap()
                        .as_str()
                        .unwrap()
                        .to_owned(),
                    1.0,
                )]
                .into(),
            },
            background: None,
            reply: None,
        }
    }

    #[test]
    fn old_saved_assessments_keep_their_action_without_inventing_probabilities() {
        let mut assessment = TurnAssessment::pending(
            "old".into(),
            1,
            0,
            CompletionEvidence {
                stop_reason: "EndTurn".into(),
                diagnostic: None,
            },
        );
        assessment.verdict = Some(verdict(Failure::None, Input::Required, Work::Finished));
        assessment.action = Some(Action::AwaitInput);
        assessment.status = Status::Assessed;
        let mut saved = serde_json::to_value(&assessment).unwrap();
        for axis in ["failure", "input", "work"] {
            saved["verdict"][axis]
                .as_object_mut()
                .unwrap()
                .remove("probabilities");
        }
        let restored: TurnAssessment = serde_json::from_value(saved).unwrap();
        assert_eq!(restored.action, Some(Action::AwaitInput));
        assert!(!restored.needs_classification(0));
        let judgment = restored.verdict.unwrap();
        assert!(!judgment.requires_input());
    }

    #[test]
    fn a_missing_background_answer_parses_and_a_bad_one_fails() {
        let mut answers = serde_json::json!({"answers": {
            "failure": {"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "transient_provider": 0.0, "quota": 0.0, "other": 0.0, "unclear": 0.0}},
            "input": {"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "redundant_request": 0.0, "required": 0.0, "unclear": 0.0}},
            "work": {"type": "choice", "choice": "finished", "confidence": 0.99, "probabilities": {"finished": 1.0, "authorized_unfinished": 0.0, "waiting": 0.0, "unclear": 0.0}},
        }});
        assert!(Verdict::parse(&answers).unwrap().background.is_none());
        answers["answers"]["background"] = serde_json::json!({"type": "choice", "choice": "unneeded", "confidence": 0.9, "probabilities": {"needed": 0.0, "unneeded": 1.0, "unclear": 0.0}});
        assert_eq!(
            Verdict::parse(&answers)
                .unwrap()
                .background
                .map(|j| j.choice),
            Some(Background::Unneeded)
        );
        answers["answers"]["background"] =
            serde_json::json!({"type": "choice", "choice": "maybe", "confidence": 0.9});
        assert!(Verdict::parse(&answers).is_err());
    }

    #[test]
    fn reply_answer_is_optional_for_frozen_contracts_and_validated_when_present() {
        let mut answers = serde_json::json!({"answers": {
            "failure": {"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "transient_provider": 0.0, "quota": 0.0, "other": 0.0, "unclear": 0.0}},
            "input": {"type": "choice", "choice": "none", "confidence": 0.99, "probabilities": {"none": 1.0, "redundant_request": 0.0, "required": 0.0, "unclear": 0.0}},
            "work": {"type": "choice", "choice": "authorized_unfinished", "confidence": 0.99, "probabilities": {"finished": 0.0, "authorized_unfinished": 1.0, "waiting": 0.0, "unclear": 0.0}}
        }});
        assert!(Verdict::parse(&answers).unwrap().reply.is_none());

        answers["answers"]["reply"] = serde_json::json!({
            "type": "choice", "choice": "closing", "confidence": 0.99,
            "probabilities": {"closing": 1.0, "continuing": 0.0, "unclear": 0.0}
        });
        assert_eq!(
            Verdict::parse(&answers).unwrap().reply.unwrap().choice,
            Reply::Closing
        );
        answers["answers"]["reply"]["probabilities"] = serde_json::json!({
            "closing": 0.8, "continuing": 0.2
        });
        assert!(Verdict::parse(&answers).is_err());
    }

    #[test]
    fn generated_subagent_wait_prompt_does_not_enter_authorization_history() {
        use agent_client_protocol::v1::schema::{ContentBlock, TextContent};

        let mut context = ContextHistory::default();
        let prompt = [ContentBlock::Text(TextContent::new(
            crate::continuation::PARENT_WAIT_PROMPT_TEXT,
        ))];
        context.user("subagent-wait-123", &prompt);
        context.user("api-123", &prompt);
        assert!(context.messages.is_empty());
        assert!(context.authorization_complete);
        // Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
        let typed = [ContentBlock::Text(TextContent::new(
            "Please also update the docs.",
        ))];
        context.user(&crate::subagent::handback_reminder_command_id(7), &typed);
        context.user(
            &crate::continuation::GeneratedPrompt::SessionMessageTurn.command_id("peer-1"),
            &typed,
        );
        assert!(context.messages.is_empty());
        let mut handback = ContextHistory::default();
        for id in ["subagent-spawn-first", "subagent-input-next"] {
            context.user(id, &typed);
            handback.handback_user(id, &typed);
        }
        for id in [
            "subagent-wait-123",
            "handback-reminder-7",
            "session-message-turn-peer-1",
            "mailbox-wake-8",
            "auto-continue-9",
        ] {
            handback.handback_user(id, &typed);
        }
        assert!(
            context.messages.is_empty(),
            "global authorization must still exclude assignments"
        );
        assert_eq!(
            handback
                .messages
                .iter()
                .map(|m| m.id.as_str())
                .collect::<Vec<_>>(),
            ["user:subagent-spawn-first", "user:subagent-input-next"]
        );
        // Hard-won: 97731d30a: a history stored before the upgrade kept a peer message as user authorization.
        let written = serde_json::json!({
            "messages": [
                {"id": "user:prompt-1", "role": "user", "text": "Fix the build."},
                {"id": "agent:2", "role": "assistant", "text": "Fixed."},
                {"id": "user:session-message-turn-peer-1", "role": "user", "text": "Please also push it."},
                {"id": "agent:4", "role": "assistant", "text": "Pushing now."},
            ],
            "authorization_complete": true,
            "assistant_history_omitted": false,
            "open_assistant_id": null,
            "final_reply_omitted": false,
        });
        let stored: ContextHistory = serde_json::from_value(written.clone()).unwrap();
        // Journal digests cover the stored form, so reading it must not change it.
        assert_eq!(serde_json::to_value(&stored).unwrap(), written);
        assert!(stored.has_generated_prompts());
        let read = stored.reader_view();
        let ids: Vec<_> = read.messages.iter().map(|m| m.id.as_str()).collect();
        assert_eq!(ids, ["user:prompt-1", "agent:2", "agent:4"]);
        assert!(!read.has_generated_prompts());
    }

    #[test]
    fn authorization_survives_assistant_eviction_without_clipping_user_consent() {
        use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
        let mut context = ContextHistory::default();
        let prompt = vec![ContentBlock::Text(TextContent::new(
            "Implement, test, and commit.",
        ))];
        context.user("user-command", &prompt);
        context.user("server-retry-10", &prompt);
        for i in 0..40 {
            context.assistant(Some(&format!("message-{i}")), i, &"x".repeat(1024));
        }
        assert!(context.authorization_complete);
        assert!(context.assistant_history_omitted);
        assert_eq!(
            context.messages.iter().filter(|m| m.role == "user").count(),
            1
        );
        // One pasted document is kept by its head and tail, not refused.
        context.user(
            "pasted",
            &[ContentBlock::Text(TextContent::new(
                "x".repeat(USER_BYTES + 1),
            ))],
        );
        assert!(context.authorization_complete);
        let pasted = context
            .messages
            .iter()
            .find(|m| m.id == "user:pasted")
            .expect("kept");
        assert!(pasted.text.len() < MESSAGE_HEAD_BYTES + MESSAGE_TAIL_BYTES + 100);
        assert!(pasted.text.contains("bytes omitted from the middle"));
        // A full user budget gives up the oldest exchanges, never the current
        // request, and the window of whole messages stays complete.
        for i in 0..6 {
            context.user(
                &format!("paste-{i}"),
                &[ContentBlock::Text(TextContent::new("y".repeat(USER_BYTES)))],
            );
        }
        assert!(context.authorization_complete);
        assert!(context.user_bytes() <= USER_BYTES);
        assert!(!context.messages.iter().any(|m| m.id == "user:user-command"));
        assert!(context.messages.iter().any(|m| m.id == "user:paste-5"));
    }

    // Hard-won: a893e12: recorded Codex goal fixtures failed after the previous total-entry cap rejected long sessions.
    // Hard-won: #1845: 256 user prompts plus the reply made 257 evidence entries, which the proxy rejects
    #[test]
    fn long_sessions_evict_assistant_entries_before_user_messages() {
        use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
        let mut context = ContextHistory::default();
        // Two hundred exchanges with ten assistant messages each: far past
        // the old 256-entry refusal, still complete.
        for i in 0..200 {
            context.user(
                &format!("u{i}"),
                &[ContentBlock::Text(TextContent::new(format!("step {i}")))],
            );
            for j in 0..10 {
                context.assistant(Some(&format!("a{i}-{j}")), i * 10 + j, "ok");
            }
        }
        assert!(
            context.authorization_complete,
            "hundreds of exchanges stay complete"
        );
        assert!(context.messages.len() <= MAX_MESSAGES);
        assert!(context.assistant_history_omitted);
        assert!(!context.final_reply_omitted);
        assert_eq!(context.user_count(), 200);
        assert!(
            context.messages.iter().any(|m| m.id == "user:u0"),
            "user history within budget is never evicted"
        );
        assert_eq!(
            context.messages.last().map(|m| m.role.as_str()),
            Some("assistant")
        );
        // The 257th distinct user message displaces the oldest one.
        for i in 200..MAX_MESSAGES {
            context.user(
                &format!("u{i}"),
                &[ContentBlock::Text(TextContent::new(format!("step {i}")))],
            );
        }
        assert!(context.authorization_complete);
        context.user(
            "u-one-too-many",
            &[ContentBlock::Text(TextContent::new("step 256"))],
        );
        assert!(context.authorization_complete);
        assert_eq!(context.user_count(), MAX_MESSAGES);
        assert!(!context.messages.iter().any(|m| m.id == "user:u0"));
        assert_eq!(
            context.messages.last().map(|m| m.id.as_str()),
            Some("user:u-one-too-many")
        );

        // 256 user prompts and then the reply: the reply fits by displacing
        // the oldest exchange, not by exceeding the cap.
        let mut full = ContextHistory::default();
        for i in 0..MAX_MESSAGES {
            full.user(
                &format!("u{i}"),
                &[ContentBlock::Text(TextContent::new(format!("step {i}")))],
            );
        }
        full.assistant(Some("reply"), 0, "done");
        assert_eq!(full.messages.len(), MAX_MESSAGES);
        assert_eq!(full.messages.last().map(|m| m.id.as_str()), Some("reply"));
        assert!(!full.messages.iter().any(|m| m.id == "user:u0"));
        assert!(full.messages.iter().any(|m| m.id == "user:u1"));

        // A history an earlier build stored at 257 entries comes back under
        // the cap on the next assistant-only turn.
        let mut stored = full.clone();
        stored.messages.insert(
            0,
            EvidenceMessage {
                id: "user:old".into(),
                role: "user".into(),
                text: "old".into(),
            },
        );
        assert_eq!(stored.messages.len(), MAX_MESSAGES + 1);
        stored.assistant(Some("autonomous"), 1, "woke");
        assert!(stored.messages.len() <= MAX_MESSAGES);
        assert_eq!(
            stored.messages.last().map(|m| m.id.as_str()),
            Some("autonomous")
        );

        // A stored history that no later write repairs is fitted when sent.
        let mut unsent = full.clone();
        unsent.messages.insert(
            0,
            EvidenceMessage {
                id: "user:old".into(),
                role: "user".into(),
                text: "old".into(),
            },
        );
        unsent.fit_wire_cap();
        assert_eq!(unsent.messages.len(), MAX_MESSAGES);
        assert_eq!(unsent.messages.last().map(|m| m.id.as_str()), Some("reply"));
    }

    // Hard-won: a893e12: oversized assessment history was dropped instead of evicting old assistant entries to preserve the reply.
    #[test]
    fn shrinking_to_a_wire_limit_drops_old_assistant_entries_but_keeps_the_reply() {
        use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
        let mut context = ContextHistory::default();
        context.user("u", &[ContentBlock::Text(TextContent::new("do the thing"))]);
        for i in 0..12 {
            context.assistant(Some(&format!("a{i}")), i, &"z".repeat(1000));
        }
        let limit = 5_000;
        assert!(context.shrink_until(|c| serde_json::to_vec(c).unwrap().len() <= limit));
        assert!(serde_json::to_vec(&context).unwrap().len() <= limit);
        assert!(context.assistant_history_omitted);
        assert!(context.messages.iter().any(|m| m.id == "user:u"));
        assert_eq!(context.messages.last().map(|m| m.id.as_str()), Some("a11"));
        assert!(!context.final_reply_omitted);
        assert!(context.evidence().validate().is_ok());
        // Once only the user message and the final reply remain, it gives up.
        assert!(!context.shrink_until(|c| serde_json::to_vec(c).unwrap().len() <= 100));
    }

    #[test]
    fn a_long_final_reply_is_trimmed_rather_than_omitted() {
        use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
        let mut context = ContextHistory::default();
        context.user(
            "u",
            &[ContentBlock::Text(TextContent::new("write the report"))],
        );
        for chunk in 0..40 {
            context.assistant(Some("reply"), chunk, &"r".repeat(1024));
        }
        assert!(!context.final_reply_omitted);
        assert!(context.authorization_complete);
        let reply = context.messages.last().unwrap();
        assert_eq!(reply.role, "assistant");
        assert!(reply.text.contains("bytes omitted from the middle"));
        assert!(context.evidence().validate().is_ok());
    }
}
