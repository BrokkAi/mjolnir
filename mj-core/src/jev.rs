//! Bounded, local Jev diagnostics. No transcript or activity state is mutated here.
use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::{BTreeMap, HashMap};
use std::io::{BufRead, Write};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock, Weak, mpsc};

/// The body of a Jev classification request: the one place classifier
/// evidence is prepared to leave the machine. The hosted proxy receives the
/// evidence alone and adds the questions itself; TypeSafe, called directly,
/// receives the evidence beside `direct_questions`. Either way every evidence
/// string has its token-like runs redacted: prompts, replies, command lines
/// and provider errors can carry API keys, and the classifier has no use for
/// them. The questions are Mjolnir's own text and are sent as written.
pub fn request_body(evidence: &impl Serialize, direct_questions: Option<Value>) -> Value {
    let mut state = serde_json::to_value(evidence).expect("classifier evidence serializes");
    crate::redact::redact_json_strings(&mut state);
    match direct_questions {
        Some(questions) => {
            serde_json::json!({"model": "jev-latest", "state": state, "questions": questions})
        }
        None => state,
    }
}

/// Set to `1` in a worker's launch environment when `[jev] enabled = false`.
/// Workers re-exec with a cleared environment and may run on another
/// machine, so the switch travels in the launch configuration.
pub const DISABLED_ENVIRONMENT: &str = "MJ_JEV_DISABLED";
pub const FASTINO_KEY_ENVIRONMENT: &str = "MJ_JEV_FASTINO_KEY";

/// Add a key only to hosted Jev requests. Mark the header sensitive for diagnostics.
pub fn fastino_header(key: &str) -> Result<http::HeaderValue> {
    let mut header = http::HeaderValue::from_str(key).context("invalid Fastino key header")?;
    header.set_sensitive(true);
    Ok(header)
}

pub const FASTINO_KEY_HEADER: &str = "x-fastino-key";

/// Whether this process was launched with Jev turned off.
pub fn disabled_by_environment() -> bool {
    std::env::var(DISABLED_ENVIRONMENT).is_ok_and(|value| value == "1")
}

/// Rate-limit responses that can affect hosted Jev checks.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RateLimitKind {
    SharedProxy,
    Fastino,
}

type RateLimit = (
    RateLimitKind,
    std::time::Instant,
    Option<std::time::Duration>,
);

static RATE_LIMIT: std::sync::LazyLock<tokio::sync::watch::Sender<Option<RateLimit>>> =
    std::sync::LazyLock::new(|| tokio::sync::watch::Sender::new(None));

pub fn rate_limit_changes() -> tokio::sync::watch::Receiver<Option<RateLimit>> {
    RATE_LIMIT.subscribe()
}

pub fn current_rate_limit() -> Option<RateLimitKind> {
    RATE_LIMIT
        .borrow()
        .and_then(|(kind, received_at, retry_after)| {
            retry_after
                .is_none_or(|duration| received_at.elapsed() < duration)
                .then_some(kind)
        })
}

/// Observe a successful HTTP response at the headers. Refusals include the
/// body because the proxy identifies its own limit with the JSON error code.
pub fn observe_response(
    status: http::StatusCode,
    retry_after: Option<&http::HeaderValue>,
    refusal: &[u8],
) {
    if status.is_success() {
        RATE_LIMIT.send_if_modified(|limit| limit.take().is_some());
    } else if status == http::StatusCode::TOO_MANY_REQUESTS {
        use std::time::{Duration, Instant, SystemTime};

        let kind = if serde_json::from_slice::<Value>(refusal)
            .is_ok_and(|body| body["error"] == "rate_limited")
        {
            RateLimitKind::SharedProxy
        } else {
            RateLimitKind::Fastino
        };
        let retry_after = retry_after
            .and_then(|value| value.to_str().ok())
            .and_then(|value| {
                let value = value.trim();
                value
                    .parse::<u64>()
                    .ok()
                    .map(Duration::from_secs)
                    .or_else(|| {
                        let deadline = httpdate::parse_http_date(value).ok()?;
                        Some(
                            deadline
                                .duration_since(SystemTime::now())
                                .unwrap_or_default(),
                        )
                    })
            })
            // The shared proxy limit has a 60-second window (services/jev-proxy/wrangler.jsonc).
            .or_else(|| (kind == RateLimitKind::SharedProxy).then(|| Duration::from_secs(60)));
        RATE_LIMIT.send_replace(Some((kind, Instant::now(), retry_after)));
    }
}

const SEGMENT_BYTES: u64 = 8 * 1024 * 1024;
const SEGMENTS: usize = 4;

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Decision {
    pub version: u32,
    pub id: String,
    pub session_id: String,
    pub kind: String,
    pub started_at_ms: i64,
    pub updated_at_ms: i64,
    pub status: String,
    pub checked: String,
    pub answer: String,
    pub action: String,
    pub scope: String,
    pub owner: String,
    #[serde(skip_serializing_if = "Option::is_none", default)]
    pub technical: Option<Value>,
}

#[derive(Debug, Default, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DecisionPage {
    pub decisions: Vec<Decision>,
    pub warnings: Vec<String>,
}

impl DecisionPage {
    pub fn merge(&mut self, other: Self) {
        self.decisions.extend(other.decisions);
        self.warnings.extend(other.warnings);
        self.decisions
            .sort_by_key(|d| std::cmp::Reverse((d.started_at_ms, d.id.clone())));
        self.decisions.truncate(100);
    }
}

enum Message {
    Append(Box<Decision>),
    Read(String, Option<String>, mpsc::Sender<Result<DecisionPage>>),
    Drain(u64),
    #[cfg(test)]
    Barrier(mpsc::Sender<()>, Arc<Mutex<mpsc::Receiver<()>>>),
    #[cfg(test)]
    Observed(mpsc::Sender<()>),
}

#[derive(Debug)]
struct Writer {
    tx: mpsc::Sender<Message>,
    handles: std::sync::atomic::AtomicUsize,
    drain_sequence: std::sync::atomic::AtomicU64,
}

#[derive(Debug)]
pub struct DecisionLog(Arc<Writer>);

impl Clone for DecisionLog {
    fn clone(&self) -> Self {
        self.0
            .handles
            .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        Self(Arc::clone(&self.0))
    }
}

impl Drop for DecisionLog {
    fn drop(&mut self) {
        let _registry = registry().lock().unwrap_or_else(|p| p.into_inner());
        if self
            .0
            .handles
            .fetch_sub(1, std::sync::atomic::Ordering::AcqRel)
            == 1
        {
            let sequence = self
                .0
                .drain_sequence
                .fetch_add(1, std::sync::atomic::Ordering::Relaxed)
                .wrapping_add(1);
            let _ = self.0.tx.send(Message::Drain(sequence));
        }
    }
}

type Registry = Mutex<HashMap<PathBuf, Weak<Writer>>>;
fn registry() -> &'static Registry {
    static REGISTRY: OnceLock<Registry> = OnceLock::new();
    REGISTRY.get_or_init(Default::default)
}
fn owner() -> &'static str {
    static OWNER: OnceLock<String> = OnceLock::new();
    OWNER.get_or_init(|| format!("{}-{}", std::process::id(), crate::clock::epoch_millis()))
}

pub fn controller_log_dir() -> PathBuf {
    crate::config::DataLayout::current().jev_decisions_dir()
}

impl DecisionLog {
    /// Starts a dedicated writer. Directory creation and all file I/O happen there.
    pub fn open(directory: PathBuf) -> Result<Self> {
        let mut entries = registry().lock().unwrap_or_else(|p| p.into_inner());
        if let Some(writer) = entries.get(&directory).and_then(Weak::upgrade) {
            writer
                .handles
                .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
            return Ok(Self(writer));
        }
        let (tx, rx) = mpsc::channel();
        let writer = Arc::new(Writer {
            tx,
            handles: std::sync::atomic::AtomicUsize::new(1),
            drain_sequence: std::sync::atomic::AtomicU64::new(0),
        });
        let thread_writer = Arc::clone(&writer);
        let path = directory.clone();
        std::thread::Builder::new()
            .name("jev-diagnostics".into())
            .spawn(move || {
                let mut failure = None;
                while let Ok(message) = rx.recv() {
                    match message {
                        Message::Drain(sequence) => {
                            let mut registry = registry().lock().unwrap_or_else(|p| p.into_inner());
                            // Under the reopen lock, recheck both the live
                            // handles and sequence: a reopened handle may have
                            // queued work behind an older Drain and dropped.
                            if thread_writer
                                .handles
                                .load(std::sync::atomic::Ordering::Acquire)
                                == 0
                                && thread_writer
                                    .drain_sequence
                                    .load(std::sync::atomic::Ordering::Relaxed)
                                    == sequence
                            {
                                registry.remove(&path);
                                break;
                            }
                        }
                        #[cfg(test)]
                        Message::Barrier(entered, release) => {
                            let _ = entered.send(());
                            let _ = release.lock().unwrap().recv();
                        }
                        #[cfg(test)]
                        Message::Observed(done) => {
                            let _ = done.send(());
                        }
                        Message::Append(record) => {
                            if let Err(error) = append(&path, &record, SEGMENT_BYTES) {
                                tracing::warn!(%error, "Jev diagnostic write failed");
                                failure = Some(format!("Jev diagnostic write failed: {error:#}"));
                            }
                        }
                        Message::Read(session, id, reply) => {
                            let result =
                                read_files(&path, &session, id.as_deref()).map(|mut page| {
                                    if let Some(error) = &failure {
                                        page.warnings.push(error.clone());
                                    }
                                    page
                                });
                            // A closed inspector may have cancelled its read.
                            let _ = reply.send(result);
                        }
                    }
                }
            })
            .context("start Jev diagnostic writer")?;
        entries.insert(directory, Arc::downgrade(&writer));
        Ok(Self(writer))
    }

    fn append(&self, decision: &Decision) {
        if self
            .0
            .tx
            .send(Message::Append(Box::new(decision.clone())))
            .is_err()
        {
            tracing::warn!(decision_id = %decision.id, "Jev diagnostic writer stopped");
        }
    }

    pub fn start(&self, session: &str, kind: &str, checked: &str, scope: &str) -> Attempt {
        use std::sync::atomic::{AtomicU64, Ordering};
        static NEXT: AtomicU64 = AtomicU64::new(1);
        self.start_with_id(
            session,
            kind,
            checked,
            scope,
            format!("{}-{:020}", owner(), NEXT.fetch_add(1, Ordering::Relaxed)),
        )
    }

    /// Publish the owner's durable state, including later admission or supersession.
    /// Request tasks must not overwrite this record with their process-local outcome.
    pub fn record_assessment(&self, session: &str, assessment: &crate::assessment::TurnAssessment) {
        let technical = if assessment.glide.is_some() {
            let questions: Value = serde_json::from_str(crate::activity::eot_glide::QUESTIONS)
                .expect("bundled GLiDE turn questions are valid JSON");
            serde_json::json!({
                "contract": "glide-turn-v1",
                "assessment": assessment,
                "questions": questions,
            })
        } else {
            serde_json::json!({
                "contract": "turn-verdict-v7",
                "assessment": assessment,
                "automation_threshold": crate::assessment::AUTOMATION_CONFIDENCE,
                "required_input_probability": crate::assessment::REQUIRED_INPUT_PROBABILITY,
                "required_input_ratio": crate::assessment::REQUIRED_INPUT_RATIO,
                "finished_work_probability": crate::assessment::FINISHED_WORK_PROBABILITY,
            })
        };
        self.append(&Decision {
            version: 1,
            id: format!("assessment-{session}-{}", assessment.revision),
            session_id: session.into(),
            kind: "assessment".into(),
            started_at_ms: assessment.completed_at_ms,
            updated_at_ms: crate::clock::epoch_millis(),
            status: serde_json::to_value(assessment.status).expect("assessment status").as_str().unwrap().into(),
            checked: "What failed, is input required, and what authorized work remains?".into(),
            answer: if assessment.glide.is_some() { format!("GLiDE: {:?}.", assessment.action) } else { assessment.verdict.as_ref().map_or_else(|| "No usable Jev answer yet.".into(), |v| format!("Failure: {:?}; input: {:?}; work: {:?}.", v.failure.choice, v.input.choice, v.work.choice)) },
            action: assessment.reason.replace('_', " "),
            scope: "Whole retained authorization messages and current completion evidence; omitted context is explicit.".into(),
            owner: owner().into(),
            technical: Some(technical),
        });
    }

    fn start_with_id(
        &self,
        session: &str,
        kind: &str,
        checked: &str,
        scope: &str,
        id: String,
    ) -> Attempt {
        let now = crate::clock::epoch_millis();
        let record = Decision {
            version: 1,
            id,
            session_id: session.into(),
            kind: kind.into(),
            started_at_ms: now,
            updated_at_ms: now,
            status: "pending".into(),
            checked: checked.into(),
            scope: scope.into(),
            answer: "Waiting for Jev.".into(),
            action: "No action yet.".into(),
            owner: owner().into(),
            technical: Some(serde_json::json!({})),
        };
        self.append(&record);
        Attempt(Arc::new(Mutex::new(AttemptState {
            log: self.clone(),
            record,
            finished: false,
        })))
    }
}

/// Shared across classification and application; the last owner records cancellation.
#[derive(Clone, Debug)]
pub struct Attempt(Arc<Mutex<AttemptState>>);
#[derive(Debug)]
struct AttemptState {
    log: DecisionLog,
    record: Decision,
    finished: bool,
}
impl Drop for AttemptState {
    fn drop(&mut self) {
        if !self.finished {
            self.record.status = "cancelled".into();
            self.record.action = "Check cancelled before its outcome was confirmed.".into();
            self.record.updated_at_ms = crate::clock::epoch_millis();
            self.log.append(&self.record);
        }
    }
}
impl Attempt {
    pub fn id(&self) -> String {
        self.0
            .lock()
            .unwrap_or_else(|p| p.into_inner())
            .record
            .id
            .clone()
    }
    pub fn update(&self, answer: Option<&str>, technical: Value) {
        let mut state = self.0.lock().unwrap_or_else(|p| p.into_inner());
        if state.finished {
            return;
        }
        if let Some(answer) = answer {
            state.record.answer = answer.into();
        }
        if let (Some(existing), Some(fields)) = (
            state
                .record
                .technical
                .as_mut()
                .and_then(Value::as_object_mut),
            technical.as_object(),
        ) {
            existing.extend(fields.clone());
        }
        state.record.updated_at_ms = crate::clock::epoch_millis();
        state.log.append(&state.record);
    }
    pub fn finish(&self, status: &str, action: &str) {
        let mut state = self.0.lock().unwrap_or_else(|p| p.into_inner());
        if state.finished {
            return;
        }
        state.finished = true;
        state.record.status = status.into();
        state.record.action = action.into();
        state.record.updated_at_ms = crate::clock::epoch_millis();
        state.log.append(&state.record);
    }
}

fn segment(directory: &Path, n: usize) -> PathBuf {
    directory.join(format!("decisions.{n}.jsonl"))
}
fn append(directory: &Path, record: &Decision, limit: u64) -> Result<()> {
    std::fs::create_dir_all(directory)?;
    let mut bytes = serde_json::to_vec(record)?;
    bytes.push(b'\n');
    let current = segment(directory, 0);
    if std::fs::metadata(&current).map(|m| m.len()).unwrap_or(0) + bytes.len() as u64 > limit {
        for n in (1..SEGMENTS).rev() {
            let previous = segment(directory, n - 1);
            let dest = segment(directory, n);
            if dest.exists() {
                std::fs::remove_file(&dest)?;
            }
            if previous.exists() {
                std::fs::rename(previous, dest)?;
            }
        }
    }
    let mut options = std::fs::OpenOptions::new();
    options.create(true).append(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    options.open(current)?.write_all(&bytes)?;
    Ok(())
}

/// Blocking read; callers must use a background task. Live reads are ordered after writes.
pub fn read(directory: &Path, session: &str, id: Option<&str>) -> Result<DecisionPage> {
    let log = {
        let registry = registry().lock().unwrap_or_else(|p| p.into_inner());
        registry
            .get(directory)
            .and_then(Weak::upgrade)
            .map(|writer| {
                writer
                    .handles
                    .fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                DecisionLog(writer)
            })
    };
    if let Some(log) = log {
        let (tx, rx) = mpsc::channel();
        log.0
            .tx
            .send(Message::Read(session.into(), id.map(str::to_owned), tx))
            .context("Jev diagnostic writer stopped")?;
        return rx.recv().context("Jev diagnostic reader stopped")?;
    }
    read_files(directory, session, id)
}
fn read_files(directory: &Path, session: &str, id: Option<&str>) -> Result<DecisionPage> {
    let mut records = BTreeMap::new();
    let mut page = DecisionPage::default();
    for n in (0..SEGMENTS).rev() {
        let file = match std::fs::File::open(segment(directory, n)) {
            Ok(file) => file,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => continue,
            Err(e) => return Err(e).context("read Jev diagnostics"),
        };
        let mut reader = std::io::BufReader::new(file.take(SEGMENT_BYTES + 1024 * 1024));
        let mut line = String::new();
        loop {
            line.clear();
            if reader.read_line(&mut line)? == 0 {
                break;
            }
            if !line.ends_with('\n') {
                page.warnings
                    .push("An incomplete diagnostic write was skipped.".into());
                break;
            }
            match serde_json::from_str::<Decision>(&line) {
                Ok(mut record)
                    if record.version == 1
                        && record.session_id == session
                        && id.is_none_or(|id| record.id == id) =>
                {
                    if record.status == "pending" && record.owner != owner() {
                        record.status = "interrupted".into();
                        record.action =
                            "The previous process ended before recording an outcome.".into();
                    }
                    if id.is_none() {
                        record.technical = None;
                    }
                    records.insert(record.id.clone(), record);
                }
                Ok(_) => {}
                Err(_) => {
                    if !page
                        .warnings
                        .iter()
                        .any(|w| w == "An unreadable diagnostic record was skipped.")
                    {
                        page.warnings
                            .push("An unreadable diagnostic record was skipped.".into());
                    }
                }
            }
        }
    }
    page.decisions = records.into_values().collect();
    page.decisions
        .sort_by_key(|d| std::cmp::Reverse((d.started_at_ms, d.id.clone())));
    page.decisions.truncate(100);
    Ok(page)
}
use std::io::Read;

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn latest_jev_http_response_controls_rate_limit_observation() {
        use http::{HeaderValue, StatusCode};

        observe_response(
            StatusCode::TOO_MANY_REQUESTS,
            None,
            br#"{"error":"rate_limited"}"#,
        );
        assert_eq!(current_rate_limit(), Some(RateLimitKind::SharedProxy));
        observe_response(StatusCode::TOO_MANY_REQUESTS, None, b"");
        assert_eq!(current_rate_limit(), Some(RateLimitKind::Fastino));
        observe_response(StatusCode::SERVICE_UNAVAILABLE, None, b"");
        assert_eq!(current_rate_limit(), Some(RateLimitKind::Fastino));
        observe_response(
            StatusCode::TOO_MANY_REQUESTS,
            Some(&HeaderValue::from_static("Thu, 01 Jan 1970 00:00:00 GMT")),
            b"",
        );
        assert_eq!(current_rate_limit(), None);
        observe_response(StatusCode::TOO_MANY_REQUESTS, None, b"");
        observe_response(StatusCode::NO_CONTENT, None, b"");
        assert_eq!(current_rate_limit(), None);
    }

    #[test]
    fn reopen_and_drop_before_drain_keeps_queued_record() {
        let dir = tempfile::tempdir().unwrap();
        let old = DecisionLog::open(dir.path().into()).unwrap();
        let (entered_tx, entered_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let (done_tx, done_rx) = mpsc::channel();
        assert!(
            old.0
                .tx
                .send(Message::Barrier(
                    entered_tx,
                    Arc::new(Mutex::new(release_rx))
                ))
                .is_ok()
        );
        entered_rx.recv().unwrap();
        drop(old); // Queue Drain#1 while the writer is blocked.

        let reopened = DecisionLog::open(dir.path().into()).unwrap();
        reopened.append(&Decision {
            version: 1,
            id: "same".into(),
            session_id: "s".into(),
            kind: "assessment".into(),
            started_at_ms: 0,
            updated_at_ms: 0,
            status: "consumed".into(),
            checked: String::new(),
            answer: String::new(),
            action: String::new(),
            scope: String::new(),
            owner: owner().into(),
            technical: None,
        });
        assert!(reopened.0.tx.send(Message::Observed(done_tx)).is_ok());
        drop(reopened); // Queue Drain#2 after the record.
        release_tx.send(()).unwrap();
        let _ = done_rx.recv(); // Err means the writer retired before the record.
        let page = read(dir.path(), "s", Some("same")).unwrap();
        assert_eq!(
            page.decisions.first().map(|d| d.status.as_str()),
            Some("consumed")
        );
    }

    #[test]
    fn reopening_while_writer_drains_preserves_record_order() {
        let dir = tempfile::tempdir().unwrap();
        let old = DecisionLog::open(dir.path().into()).unwrap();
        let old_writer = Arc::downgrade(&old.0);
        let (entered_tx, entered_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let (done_tx, done_rx) = mpsc::channel();
        assert!(
            old.0
                .tx
                .send(Message::Barrier(
                    entered_tx,
                    Arc::new(Mutex::new(release_rx))
                ))
                .is_ok()
        );
        entered_rx.recv().unwrap();
        let mut record = Decision {
            version: 1,
            id: "same".into(),
            session_id: "s".into(),
            kind: "assessment".into(),
            started_at_ms: 0,
            updated_at_ms: 0,
            status: "scheduled".into(),
            checked: String::new(),
            answer: String::new(),
            action: String::new(),
            scope: String::new(),
            owner: owner().into(),
            technical: None,
        };
        old.append(&record);
        assert!(old.0.tx.send(Message::Observed(done_tx)).is_ok());
        drop(old);
        let reopened = DecisionLog::open(dir.path().into()).unwrap();
        let same_writer = old_writer
            .upgrade()
            .is_some_and(|old| Arc::ptr_eq(&old, &reopened.0));
        record.status = "consumed".into();
        reopened.append(&record);
        if !same_writer {
            // Flush the second writer before the first may append its old record.
            assert_eq!(
                read(dir.path(), "s", Some("same")).unwrap().decisions[0].status,
                "consumed"
            );
        }
        release_tx.send(()).unwrap();
        done_rx.recv().unwrap();
        let page = read(dir.path(), "s", Some("same")).unwrap();
        assert_eq!(page.decisions[0].status, "consumed");
    }

    #[test]
    fn exact_input_and_final_action_are_correlated_without_exposing_inputs_in_lists() {
        let dir = tempfile::tempdir().unwrap();
        let log = DecisionLog::open(dir.path().into()).unwrap();
        let attempt = log.start(
            "s",
            "activity",
            "Who needs to act?",
            "Current conversation and live facts",
        );
        let input =
            serde_json::json!({"text":"résumé 🛠", "tools_in_flight":["shell"], "omitted":true});
        attempt.update(Some("Finished"), serde_json::json!({"request":input}));
        attempt.finish("stale", "New output arrived; mj kept the runtime status.");
        let list = read(dir.path(), "s", None).unwrap();
        assert_eq!(list.decisions.len(), 1);
        assert!(list.decisions[0].technical.is_none());
        let detail = read(dir.path(), "s", Some(&attempt.id())).unwrap();
        assert_eq!(
            detail.decisions[0].technical.as_ref().unwrap()["request"],
            input
        );
        assert_eq!(detail.decisions[0].status, "stale");
        assert!(
            read(dir.path(), "other", None)
                .unwrap()
                .decisions
                .is_empty()
        );
    }
    #[test]
    fn cancellation_rotation_restart_and_partial_writes_are_honest() {
        let dir = tempfile::tempdir().unwrap();
        let log = DecisionLog::open(dir.path().into()).unwrap();
        let attempt = log.start("s", "continuation", "Work left?", "Earlier instructions");
        let id = attempt.id();
        drop(attempt);
        let mut record = read(dir.path(), "s", Some(&id))
            .unwrap()
            .decisions
            .remove(0);
        assert_eq!(record.status, "cancelled");
        drop(log);
        // Each record occupies its own segment with this deliberately small limit.
        for i in 0..8 {
            record.id = i.to_string();
            append(dir.path(), &record, 1).unwrap();
        }
        assert_eq!(
            read_files(dir.path(), "s", None).unwrap().decisions.len(),
            4
        );
        assert!(
            read_files(dir.path(), "s", Some(&id))
                .unwrap()
                .decisions
                .is_empty()
        );
        record.status = "pending".into();
        record.owner = "previous-process".into();
        append(dir.path(), &record, SEGMENT_BYTES).unwrap();
        std::fs::OpenOptions::new()
            .append(true)
            .open(segment(dir.path(), 0))
            .unwrap()
            .write_all(b"{broken")
            .unwrap();
        let page = read_files(dir.path(), "s", Some(&record.id)).unwrap();
        assert_eq!(page.decisions[0].status, "interrupted");
        assert_eq!(page.warnings.len(), 1);
    }
}
