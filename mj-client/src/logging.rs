//! Durable, non-blocking diagnostics for controller-facing Mjolnir processes.

use mj_core::logging::LOG_TIMESTAMP_FORMAT as LOG_TIMESTAMP;
use mj_core::logging::ResilientWriter;
use std::collections::{HashMap, HashSet};
use std::ffi::OsString;
use std::fs::{self, File, OpenOptions};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::OnceLock;
use std::sync::mpsc::{self, Sender, SyncSender};
use std::thread;
use std::time::Duration;

use anyhow::{Context, Result};
use chrono::Utc;
use tracing_subscriber::EnvFilter;
use tracing_subscriber::fmt::MakeWriter;

const RETAINED_LOGS: usize = 10;
/// Logs started within this window are kept beyond [`RETAINED_LOGS`], up to
/// [`RECENT_LOG_LIMIT`] of a kind. Scripts and agents start a CLI command every
/// second or so; a newest-ten window then lost the log of a command that ran a
/// minute ago, such as the one whose slow daemon upgrade needed explaining.
const RECENT_LOG_WINDOW: chrono::TimeDelta = chrono::TimeDelta::hours(1);
const RECENT_LOG_LIMIT: usize = 1000;
/// Give a queued burst time to drain under contention without allowing a stuck
/// writer to hold process shutdown indefinitely.
const LOG_FLUSH_TIMEOUT: Duration = Duration::from_secs(10);

/// The kind of process writing a Mjolnir log, recorded in the log filename so
/// retention can keep the newest logs of each kind separately. A short-lived
/// `mj sessions` or `mj wait` invocation must never crowd the long-running
/// daemon's own log out of a single shared newest-N window.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum ProcessKind {
    /// The persistent per-user daemon (`mj daemon-run`).
    Daemon,
    /// An interactive dashboard or other terminal-owning surface (no
    /// subcommand, `go`, `workspaces`, `app`).
    Tui,
    /// A one-shot CLI invocation (everything else).
    Cli,
    /// A daemon log kept because that daemon crashed (see
    /// [`mj_core::logging::crashed_log_name`]). Never the kind of a new log.
    CrashedDaemon,
}

impl ProcessKind {
    fn label(&self) -> &'static str {
        match self {
            ProcessKind::Daemon => "daemon",
            ProcessKind::Tui => "tui",
            ProcessKind::Cli => "cli",
            ProcessKind::CrashedDaemon => "daemon",
        }
    }
}

pub struct ControllerLog {
    _writer_guard: ReliableWorkerGuard,
    path: PathBuf,
}

/// A non-blocking logger with reliable delivery to its writer thread. The
/// `tracing_appender` default is bounded and lossy, which can discard a fatal
/// error when a controller emits a burst of diagnostics. An unbounded standard
/// channel keeps the UI call site free of filesystem I/O while retaining every
/// record until the worker writes it or the process exits.
#[derive(Clone)]
struct ReliableWriter {
    sender: Sender<LogMessage>,
}

enum LogMessage {
    Line(Vec<u8>),
    Flush(SyncSender<std::io::Result<()>>),
}

struct ReliableWorkerGuard {
    sender: Option<Sender<LogMessage>>,
}

impl Write for ReliableWriter {
    fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
        let length = bytes.len();
        if self.sender.send(LogMessage::Line(bytes.to_vec())).is_err() {
            mj_core::diagnostic_stderr!(
                "Mjolnir log worker stopped; dropped diagnostic: {}",
                String::from_utf8_lossy(bytes)
            );
        }
        Ok(length)
    }

    fn flush(&mut self) -> std::io::Result<()> {
        if let Err(error) = self.flush_checked() {
            mj_core::diagnostic_stderr!("Mjolnir log writer could not flush: {error}");
        }
        Ok(())
    }
}

impl ReliableWriter {
    fn flush_checked(&mut self) -> std::io::Result<()> {
        let (flushed_tx, flushed_rx) = mpsc::sync_channel(1);
        self.sender
            .send(LogMessage::Flush(flushed_tx))
            .map_err(|_| {
                std::io::Error::new(std::io::ErrorKind::BrokenPipe, "log worker stopped")
            })?;
        flushed_rx
            .recv_timeout(LOG_FLUSH_TIMEOUT)
            .map_err(|error| {
                let kind = match error {
                    mpsc::RecvTimeoutError::Timeout => std::io::ErrorKind::TimedOut,
                    mpsc::RecvTimeoutError::Disconnected => std::io::ErrorKind::BrokenPipe,
                };
                std::io::Error::new(kind, format!("log worker did not flush: {error}"))
            })?
    }
}

impl<'a> MakeWriter<'a> for ReliableWriter {
    type Writer = ReliableWriter;

    fn make_writer(&'a self) -> Self::Writer {
        self.clone()
    }
}

impl Drop for ReliableWorkerGuard {
    fn drop(&mut self) {
        let Some(sender) = self.sender.take() else {
            return;
        };
        let mut writer = ReliableWriter { sender };
        if let Err(error) = writer.flush_checked() {
            mj_core::diagnostic_stderr!("Mjolnir log writer failed to drain before exit: {error}");
        }
        // The global tracing subscriber owns another sender for the rest of
        // the process. Keep its worker valid after this flush so detached
        // runtime work cannot turn a late diagnostic into terminal output.
        // The operating system stops the detached writer at process exit.
    }
}

fn reliable_non_blocking<W: Write + Send + 'static>(
    file: ResilientWriter<W>,
) -> Result<(ReliableWriter, ReliableWorkerGuard)> {
    let (sender, receiver) = mpsc::channel();
    thread::Builder::new()
        .name("mj-log-writer".into())
        .spawn(move || {
            let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                write_log_messages(file, receiver);
            }));
            if let Err(error) = result {
                mj_core::diagnostic_stderr!("Mjolnir log writer panicked: {error:?}");
            }
        })
        .context("spawn Mjolnir log writer")?;
    let writer = ReliableWriter {
        sender: sender.clone(),
    };
    let guard = ReliableWorkerGuard {
        sender: Some(sender),
    };
    Ok((writer, guard))
}

fn write_log_messages<W: Write>(
    mut file: ResilientWriter<W>,
    receiver: mpsc::Receiver<LogMessage>,
) {
    while let Ok(message) = receiver.recv() {
        match message {
            LogMessage::Line(line) => {
                let _ = file.write_all(&line);
            }
            LogMessage::Flush(flushed) => {
                let result = file.flush();
                if flushed.send(result).is_err() {
                    mj_core::diagnostic_stderr!(
                        "Mjolnir log writer flush completion could not be reported"
                    );
                }
            }
        }
    }
    let _ = file.flush();
}

// Panic messages bypass the queue: process exit cannot discard them while the
// asynchronous writer has not yet run. This is diagnostic I/O, not UI work.
static PANIC_LOG: OnceLock<ResilientWriter<DeferredLogFile>> = OnceLock::new();

pub fn panic_log(reason: &str) {
    mj_core::diagnostic_stderr!("{reason}");
    if let Some(writer) = PANIC_LOG.get() {
        let _ = writer
            .clone()
            .write_all(format!("{} {reason}\n", Utc::now().to_rfc3339()).as_bytes());
    }
}

/// Startup can also run out of space. Keep trying to create the log on later
/// lines instead of making a diagnostic file a prerequisite for daemon startup.
struct DeferredLogFile {
    path: PathBuf,
    file: Option<File>,
}

impl Write for DeferredLogFile {
    fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
        if self.file.is_none() {
            if let Some(parent) = self.path.parent() {
                fs::create_dir_all(parent)?;
            }
            let mut options = OpenOptions::new();
            options.create_new(true).write(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                options.mode(0o600);
            }
            self.file = Some(options.open(&self.path)?);
        }
        // The descriptor remains valid after ENOSPC and must not be replaced.
        self.file
            .as_mut()
            .expect("opened diagnostic file")
            .write(bytes)
    }
    fn flush(&mut self) -> std::io::Result<()> {
        match &mut self.file {
            Some(file) => file.flush(),
            None => Ok(()),
        }
    }
}

impl ControllerLog {
    pub fn file_name(&self) -> Option<String> {
        self.path.file_name()?.to_str().map(str::to_owned)
    }

    pub fn start(command: &'static str, kind: ProcessKind) -> Result<Self> {
        let layout = mj_core::config::DataLayout::current();
        let directory = layout.logs_dir();
        if let Err(error) =
            mj_core::config::create_owner_only_directory(&directory).and_then(|()| {
                prune_logs(
                    &directory,
                    RETAINED_LOGS.saturating_sub(1),
                    current_daemon_pid(layout.root()),
                )
                .with_context(|| format!("prune diagnostic logs in {}", directory.display()))
            })
        {
            mj_core::diagnostic_stderr!("Mjolnir could not prepare diagnostic logs: {error}");
        }
        let path = directory.join(log_filename(kind));
        let file = ResilientWriter::new(DeferredLogFile {
            path: path.clone(),
            file: None,
        });
        let _ = PANIC_LOG.set(file.clone());
        let (writer, writer_guard) = reliable_non_blocking(file)?;
        let (filter, filter_error) = env_filter("info");
        tracing_subscriber::fmt()
            .with_ansi(false)
            .with_env_filter(filter)
            .with_writer(writer)
            .try_init()
            .map_err(|error| anyhow::anyhow!("install Mjolnir log subscriber: {error}"))?;

        // Preserve existing RUST_LOG filters after moving this module to mj-client.
        tracing::info!(
            target: "mj::logging",
            version = env!("CARGO_PKG_VERSION"),
            process_id = std::process::id(),
            command,
            log = %path.display(),
            "Mjolnir started"
        );
        if let Some(error) = filter_error {
            tracing::warn!(target: "mj::logging", %error, "ignored invalid RUST_LOG filter");
        }
        Ok(Self {
            _writer_guard: writer_guard,
            path,
        })
    }
}

fn env_filter(default: &str) -> (EnvFilter, Option<String>) {
    match std::env::var("RUST_LOG") {
        Ok(value) => match EnvFilter::try_new(value) {
            Ok(filter) => (filter, None),
            Err(error) => (EnvFilter::new(default), Some(error.to_string())),
        },
        Err(std::env::VarError::NotPresent) => (EnvFilter::new(default), None),
        Err(error @ std::env::VarError::NotUnicode(_)) => {
            (EnvFilter::new(default), Some(error.to_string()))
        }
    }
}

fn log_filename(kind: ProcessKind) -> String {
    format!(
        "mj-{}-{}-{}.log",
        kind.label(),
        Utc::now().format(LOG_TIMESTAMP),
        std::process::id()
    )
}

/// Reads the PID of the daemon currently recorded in `<data_dir>/daemon.json`,
/// if any. A missing or unparseable file means "no protected PID" rather than
/// an error: absence just means no daemon has started under this data
/// directory yet, or its metadata predates this process.
fn current_daemon_pid(data_dir: &Path) -> Option<u32> {
    let path = mj_core::config::DataLayout::at(data_dir).daemon_json();
    let body = fs::read(path).ok()?;
    let metadata: crate::daemon::DaemonMetadata = serde_json::from_slice(&body).ok()?;
    Some(metadata.pid)
}

/// Parses a managed Mjolnir log filename (already known to start with `mj-`
/// and end with `.log`) into its process kind and PID. The current format is
/// `mj-<kind>-<timestamp>-<pid>.log`; the pre-existing format
/// `mj-<timestamp>-<pid>.log` (no kind, three `-`-separated parts) is treated
/// as kind `cli` so its retention matches today's short CLI invocations. The
/// PID is `None` when it cannot be parsed, which keeps the file eligible for
/// pruning as before this change.
fn parse_log_filename(name: &str) -> Option<(ProcessKind, Option<u32>)> {
    let name = mj_core::logging::parse_log_name(name)?;
    let kind = match (name.kind.as_deref(), name.crashed) {
        (Some("daemon"), true) => ProcessKind::CrashedDaemon,
        (Some("daemon"), false) => ProcessKind::Daemon,
        (_, true) => return None,
        (Some("tui"), false) => ProcessKind::Tui,
        (Some("cli") | None, false) => ProcessKind::Cli,
        (Some(_), false) => return None,
    };
    Some((kind, name.pid))
}

/// The start timestamp in a managed log filename, in either format.
fn log_timestamp(name: &str) -> Option<String> {
    mj_core::logging::parse_log_name(name).map(|name| name.started)
}

pub fn daemon_log_path(data_dir: &Path, pid: u32) -> Result<Option<PathBuf>> {
    daemon_log_path_since(data_dir, pid, None, &HashSet::new())
}

/// Resolve a recorded log basename without permitting paths or crash markers.
pub fn named_daemon_log(data_dir: &Path, name: &str) -> Option<PathBuf> {
    let parsed = mj_core::logging::parse_daemon_log_name(name)?;
    if Path::new(name).file_name()? != std::ffi::OsStr::new(name)
        || name.contains(['/', '\\'])
        || parsed.crashed
        || parsed.pid.is_none()
    {
        return None;
    }
    let path = mj_core::config::DataLayout::at(data_dir)
        .logs_dir()
        .join(name);
    path.is_file().then_some(path)
}

/// Snapshot names already present before starting a daemon.
pub fn existing_daemon_log_names(data_dir: &Path) -> HashSet<OsString> {
    let directory = mj_core::config::DataLayout::at(data_dir).logs_dir();
    fs::read_dir(directory)
        .ok()
        .into_iter()
        .flatten()
        .flatten()
        .filter_map(|entry| {
            let name = entry.file_name();
            let parsed = mj_core::logging::parse_daemon_log_name(name.to_str()?)?;
            (!parsed.crashed).then_some(name)
        })
        .collect()
}

fn daemon_log_started(started: &str) -> Option<chrono::DateTime<Utc>> {
    ["%Y%m%dT%H%M%S%.fZ", "%Y%m%dT%H%M%SZ"]
        .into_iter()
        .find_map(|format| {
            chrono::NaiveDateTime::parse_from_str(started, format)
                .ok()
                .map(|time| time.and_utc())
        })
}

/// Find a daemon log created for this launch, excluding earlier filenames.
pub fn daemon_log_path_since(
    data_dir: &Path,
    pid: u32,
    started_at: Option<chrono::DateTime<Utc>>,
    excluded_names: &HashSet<OsString>,
) -> Result<Option<PathBuf>> {
    let directory = mj_core::config::DataLayout::at(data_dir).logs_dir();
    let entries = match fs::read_dir(&directory) {
        Ok(entries) => entries,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(error) => return Err(error).context("find the launched daemon's diagnostic log"),
    };
    let min_started = started_at.map(|time| {
        chrono::DateTime::from_timestamp_millis(time.timestamp_millis()).unwrap_or(time)
    });
    let mut latest = None;
    for entry in entries {
        let entry = entry.context("read daemon diagnostic log entry")?;
        let name = entry.file_name();
        if excluded_names.contains(&name) {
            continue;
        }
        let Some(parsed) = name
            .to_str()
            .and_then(mj_core::logging::parse_daemon_log_name)
        else {
            continue;
        };
        if parsed.crashed || parsed.pid != Some(pid) {
            continue;
        }
        let timestamp = daemon_log_started(&parsed.started);
        if min_started.is_some_and(|minimum| !timestamp.is_some_and(|time| time >= minimum)) {
            continue;
        }
        let candidate = (timestamp, entry.path());
        if latest.as_ref().is_none_or(|previous| candidate > *previous) {
            latest = Some(candidate);
        }
    }
    Ok(latest.map(|(_, path)| path))
}

fn prune_logs(directory: &Path, retain: usize, protected_pid: Option<u32>) -> Result<()> {
    let recent = (Utc::now() - RECENT_LOG_WINDOW)
        .format(LOG_TIMESTAMP)
        .to_string();
    prune_logs_since(directory, retain, protected_pid, &recent)
}

/// Prune each kind to its newest `retain` logs, keeping as well those whose
/// filename timestamp is at or after `recent` (up to [`RECENT_LOG_LIMIT`]) and
/// those of processes still running, which may still be writing.
fn prune_logs_since(
    directory: &Path,
    retain: usize,
    protected_pid: Option<u32>,
    recent: &str,
) -> Result<()> {
    let mut logs_by_kind: HashMap<ProcessKind, Vec<PathBuf>> = HashMap::new();
    for entry in fs::read_dir(directory)
        .with_context(|| format!("read Mjolnir log directory {}", directory.display()))?
    {
        let entry = entry.with_context(|| format!("read entry in {}", directory.display()))?;
        let name = entry.file_name();
        let Some(name) = name.to_str() else {
            continue;
        };
        if !(name.starts_with("mj-") && name.ends_with(".log")) {
            continue;
        }
        // A file whose kind cannot be parsed falls back to `cli`, the same
        // group a malformed-but-managed name would have landed in before
        // filenames carried a kind.
        let (kind, pid) = parse_log_filename(name).unwrap_or((ProcessKind::Cli, None));
        // An archived log belongs to a process that has already exited. A live
        // process with the same PID is a different launch, so it must not keep
        // the archived log alive through either check below.
        let archived = kind == ProcessKind::CrashedDaemon;
        if !archived && pid.is_some() && pid == protected_pid {
            // Never prune the current daemon's own log, regardless of kind
            // or age; it may still be writing to it.
            continue;
        }
        if !archived && pid.is_some_and(crate::daemon::process_is_alive) {
            // A process that is still running may still be writing its log.
            continue;
        }
        logs_by_kind.entry(kind).or_default().push(entry.path());
    }
    for mut logs in logs_by_kind.into_values() {
        logs.sort_unstable();
        let started_recently = logs
            .iter()
            .filter(|path| {
                path.file_name()
                    .and_then(|name| name.to_str())
                    .and_then(log_timestamp)
                    .is_some_and(|started| started.as_str() >= recent)
            })
            .count();
        let keep = retain.max(started_recently.min(RECENT_LOG_LIMIT));
        let remove = logs.len().saturating_sub(keep);
        for path in logs.into_iter().take(remove) {
            remove_expired_log(&path)?;
        }
    }
    Ok(())
}

fn remove_expired_log(path: &Path) -> Result<()> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        // Another Mjolnir process may have pruned this file after the scan.
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => {
            Err(error).with_context(|| format!("remove expired Mjolnir log {}", path.display()))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn recorded_daemon_log_rejects_paths_and_crash_markers() {
        let directory = tempfile::tempdir().unwrap();
        let logs = directory.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let name = "mj-daemon-20261106T163501.626Z-42.log";
        fs::write(logs.join(name), "log").unwrap();
        assert_eq!(
            named_daemon_log(directory.path(), name),
            Some(logs.join(name))
        );
        assert_eq!(
            named_daemon_log(directory.path(), &format!("../{name}")),
            None
        );
        assert_eq!(
            named_daemon_log(directory.path(), &format!("dir\\{name}")),
            None
        );
        assert_eq!(
            named_daemon_log(
                directory.path(),
                "mj-daemon-20261106T163501.626Z-42.crashed.log"
            ),
            None
        );
        let launch_keyed = format!("mj-daemon-20261106T163501.626Z-{}.log", "a".repeat(64));
        fs::write(logs.join(&launch_keyed), "log").unwrap();
        assert_eq!(named_daemon_log(directory.path(), &launch_keyed), None);
    }

    #[test]
    fn launch_log_selection_excludes_previous_names_and_orders_timestamp_formats() {
        let dir = tempfile::tempdir().unwrap();
        let logs = dir.path().join("logs");
        fs::create_dir(&logs).unwrap();
        let started = chrono::DateTime::parse_from_rfc3339("2026-09-30T00:00:00.123456Z")
            .unwrap()
            .with_timezone(&Utc);
        let old = "mj-daemon-20260930T000000.122Z-42.log";
        let same = "mj-daemon-20260930T000000.123Z-42.log";
        let future = "mj-daemon-20260930T000005.000Z-42.log";
        for name in [old, same, future] {
            fs::write(logs.join(name), "old").unwrap();
        }
        let excluded = existing_daemon_log_names(dir.path());
        assert_eq!(
            daemon_log_path_since(dir.path(), 42, Some(started), &excluded).unwrap(),
            None
        );
        let mut excluded = excluded;
        excluded.remove(std::ffi::OsStr::new(same));
        assert_eq!(
            daemon_log_path_since(dir.path(), 42, Some(started), &excluded).unwrap(),
            Some(logs.join(same))
        );
        fs::remove_file(logs.join(same)).unwrap();
        assert_eq!(
            daemon_log_path_since(dir.path(), 42, Some(started), &excluded).unwrap(),
            None
        );
        let whole = "mj-daemon-20260930T000001Z-42.log";
        let fraction = "mj-daemon-20260930T000001.500Z-42.log";
        for name in [whole, fraction] {
            fs::write(logs.join(name), "new").unwrap();
        }
        assert_eq!(
            daemon_log_path_since(dir.path(), 42, Some(started), &excluded).unwrap(),
            Some(logs.join(fraction))
        );
    }

    #[test]
    fn reliable_writer_queues_every_line_without_dropping_a_burst() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("burst.log");
        let file = File::create(&path).unwrap();
        let (mut writer, guard) = reliable_non_blocking(ResilientWriter::new(file)).unwrap();
        for line in 0..10_000 {
            writer
                .write_all(format!("error {line}\n").as_bytes())
                .unwrap();
        }
        drop(writer);
        drop(guard);

        let contents = fs::read_to_string(path).unwrap();
        assert_eq!(contents.lines().count(), 10_000);
        assert!(contents.ends_with("error 9999\n"));
    }

    #[test]
    fn reliable_writer_remains_valid_after_guard_flushes() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("late.log");
        let file = File::create(&path).unwrap();
        let (mut writer, guard) = reliable_non_blocking(ResilientWriter::new(file)).unwrap();
        writer.write_all(b"before guard drop\n").unwrap();

        drop(guard);
        writer.write_all(b"after guard drop\n").unwrap();
        writer.flush().unwrap();

        let contents = fs::read_to_string(path).unwrap();
        assert_eq!(contents, "before guard drop\nafter guard drop\n");
    }

    // Hard-won: d7ca109e4: a real disk write error must not disconnect the daemon log channel.
    // /dev/full exists only on Linux; macOS has no equivalent full device, so the
    // fake-writer test below covers this on the other Unix hosts.
    #[cfg(target_os = "linux")]
    #[test]
    fn dev_full_keeps_the_daemon_log_thread_connected() {
        let sink = ResilientWriter::new(DeferredLogFile {
            path: "/dev/full".into(),
            file: Some(OpenOptions::new().write(true).open("/dev/full").unwrap()),
        });
        let (mut writer, guard) = reliable_non_blocking(sink.clone()).unwrap();
        for _ in 0..1000 {
            writer.write_all(b"daemon diagnostic\n").unwrap();
        }
        writer.flush_checked().unwrap();
        assert_eq!(sink.dropped_lines().unwrap().count, 1000);
        assert!(
            sink.dropped_lines()
                .unwrap()
                .error
                .contains("No space left on device")
        );
        drop(guard);
        writer.write_all(b"still connected\n").unwrap();
        writer.flush_checked().unwrap();
        assert_eq!(sink.dropped_lines().unwrap().count, 1001);
    }

    // Hard-won: d7ca109e4: daemon logging stopped permanently after the first ENOSPC.
    #[test]
    fn log_thread_survives_full_disk_and_flush_then_reports_recovery() {
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::sync::{Arc, Mutex};
        struct Disk {
            full: Arc<AtomicBool>,
            output: Arc<Mutex<Vec<u8>>>,
        }
        impl Write for Disk {
            fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
                if self.full.load(Ordering::SeqCst) {
                    return Err(std::io::Error::from_raw_os_error(libc::ENOSPC));
                }
                self.output.lock().unwrap().extend_from_slice(bytes);
                Ok(bytes.len())
            }
            fn flush(&mut self) -> std::io::Result<()> {
                if self.full.load(Ordering::SeqCst) {
                    Err(std::io::Error::from_raw_os_error(libc::ENOSPC))
                } else {
                    Ok(())
                }
            }
        }
        let full = Arc::new(AtomicBool::new(true));
        let output = Arc::new(Mutex::new(Vec::new()));
        let sink = ResilientWriter::new(Disk {
            full: full.clone(),
            output: output.clone(),
        });
        let (mut writer, guard) = reliable_non_blocking(sink.clone()).unwrap();
        for _ in 0..1000 {
            writer.write_all(b"lost line\n").unwrap();
        }
        writer.flush_checked().unwrap();
        assert_eq!(sink.dropped_lines().unwrap().count, 1000);
        full.store(false, Ordering::SeqCst);
        writer.write_all(b"recovered line\n").unwrap();
        writer.flush_checked().unwrap();
        drop(guard);
        let text = String::from_utf8(output.lock().unwrap().clone()).unwrap();
        assert_eq!(text.matches("dropped 1000 log lines between").count(), 1);
        assert!(text.ends_with("recovered line\n"));
    }

    /// An arbitrary PID used for logs that are never the protected daemon
    /// PID in a given test.
    const OTHER_PID: u32 = 999_999_999;

    // Hard-won: 1d6a27cb6a: A short-lived CLI could prune the older log still being written by the live daemon; the test protects the daemon PID log beyond the normal retention count.
    #[test]
    fn prune_logs_never_removes_the_current_daemons_log() {
        let data_dir = tempfile::tempdir().unwrap();
        let daemon_pid = 4_242_424u32;
        let metadata = serde_json::json!({
            "protocol_version": 1,
            "pid": daemon_pid,
            "address": "127.0.0.1:0",
            "token": "t",
            "started_at": "2026-01-01T00:00:00Z",
            "build_version": "0.0.0",
        });
        fs::write(data_dir.path().join("daemon.json"), metadata.to_string()).unwrap();
        let logs_dir = data_dir.path().join("logs");
        fs::create_dir_all(&logs_dir).unwrap();

        // The current daemon's own log is the oldest by filename, so a naive
        // newest-N prune would delete it first.
        let protected_name = format!("mj-daemon-20260101T000000.000Z-{daemon_pid}.log");
        fs::write(logs_dir.join(&protected_name), "daemon").unwrap();
        let other_names: Vec<String> = (0..12)
            .map(|index| format!("mj-daemon-202602{index:02}T000000.000Z-{OTHER_PID}.log"))
            .collect();
        for name in &other_names {
            fs::write(logs_dir.join(name), "daemon").unwrap();
        }

        let resolved_pid = current_daemon_pid(data_dir.path());
        assert_eq!(resolved_pid, Some(daemon_pid));
        prune_logs(&logs_dir, RETAINED_LOGS - 1, resolved_pid).unwrap();

        assert!(
            logs_dir.join(&protected_name).exists(),
            "the current daemon's own log must survive pruning even when it is the oldest"
        );
        let remaining_others = other_names
            .iter()
            .filter(|name| logs_dir.join(name).exists())
            .count();
        assert_eq!(
            remaining_others,
            RETAINED_LOGS - 1,
            "other daemon-kind logs beyond the retained window are still pruned"
        );
    }

    /// An archived log belongs to a process that already exited. Reusing its
    /// old PID as the current daemon's PID must not protect it from pruning.
    #[test]
    fn prune_logs_does_not_protect_an_archived_log_through_a_reused_pid() {
        let directory = tempfile::tempdir().unwrap();
        let reused_pid = 4_242_424u32;
        let legacy = format!("mj-daemon-20250101T000000.000Z-{reused_pid}.crashed.log");
        let launch_keyed = format!(
            "mj-daemon-20250101T000000.000Z-{}.crashed.log",
            "a".repeat(64)
        );
        for name in [&legacy, &launch_keyed] {
            fs::write(directory.path().join(name), "crashed").unwrap();
        }

        prune_logs_since(
            directory.path(),
            0,
            Some(reused_pid),
            "20260101T000000.000Z",
        )
        .unwrap();

        for name in [&legacy, &launch_keyed] {
            assert!(
                !directory.path().join(name).exists(),
                "{name} survived pruning"
            );
        }
    }

    /// Under a script that runs a command every second, the newest ten logs
    /// cover ten seconds. A command still running, or one that ran within the
    /// hour, keeps its log.
    // Hard-won: 4ce833574f: A live replacement report disappeared from logs within seconds; this checks recent files and active-process logs survive pruning.
    #[test]
    fn prune_logs_keeps_recent_logs_and_logs_of_running_processes() {
        let directory = tempfile::tempdir().unwrap();
        let running = format!("mj-cli-20260101T000000.000Z-{}.log", std::process::id());
        fs::write(directory.path().join(&running), "running").unwrap();
        for index in 0..30 {
            let name = format!("mj-cli-20260105T0000{index:02}.000Z-{OTHER_PID}.log");
            fs::write(directory.path().join(&name), "recent").unwrap();
        }
        let old = format!("mj-cli-20260102T000000.000Z-{OTHER_PID}.log");
        fs::write(directory.path().join(&old), "old").unwrap();

        prune_logs_since(directory.path(), 2, None, "20260105T000000.000Z").unwrap();

        assert!(directory.path().join(&running).exists());
        assert!(!directory.path().join(&old).exists());
        let recent = fs::read_dir(directory.path())
            .unwrap()
            .filter_map(|entry| entry.ok())
            .filter(|entry| {
                entry
                    .file_name()
                    .to_str()
                    .is_some_and(|name| name.contains("20260105"))
            })
            .count();
        assert_eq!(recent, 30, "every log started in the window is kept");
    }

    // Hard-won: 1d6a27cb: A burst of short-lived CLI logs could prune the older live daemon log.
    #[test]
    fn prune_logs_retains_per_kind() {
        let directory = tempfile::tempdir().unwrap();
        for index in 0..12 {
            let name = format!("mj-cli-202601{index:02}T000000.000Z-{OTHER_PID}.log");
            fs::write(directory.path().join(&name), "cli").unwrap();
        }
        let daemon_name = format!("mj-daemon-20260101T000000.000Z-{OTHER_PID}.log");
        fs::write(directory.path().join(&daemon_name), "daemon").unwrap();

        prune_logs(directory.path(), RETAINED_LOGS - 1, None).unwrap();

        assert!(
            directory.path().join(&daemon_name).exists(),
            "the single daemon log must survive even though 12 cli logs are newer by name"
        );
        let remaining_cli = fs::read_dir(directory.path())
            .unwrap()
            .filter_map(|entry| entry.ok())
            .filter(|entry| {
                entry
                    .file_name()
                    .to_str()
                    .is_some_and(|name| name.starts_with("mj-cli-"))
            })
            .count();
        assert_eq!(remaining_cli, RETAINED_LOGS - 1);

        // A crashed daemon's log is a kind of its own: a stream of newer
        // ordinary daemon logs prunes only the ordinary ones.
        let crashed_names: Vec<String> = (0..2)
            .map(|index| format!("mj-daemon-2025010{index}T000000.000Z-{OTHER_PID}.crashed.log"))
            .collect();
        for name in &crashed_names {
            fs::write(directory.path().join(name), "crashed").unwrap();
        }
        for index in 0..12 {
            let name = format!("mj-daemon-202602{index:02}T000000.000Z-{OTHER_PID}.log");
            fs::write(directory.path().join(&name), "daemon").unwrap();
        }
        prune_logs(directory.path(), RETAINED_LOGS - 1, None).unwrap();
        for name in &crashed_names {
            assert!(directory.path().join(name).exists(), "{name} was pruned");
        }
        let remaining_daemon = fs::read_dir(directory.path())
            .unwrap()
            .filter_map(|entry| entry.ok())
            .filter(|entry| {
                entry.file_name().to_str().is_some_and(|name| {
                    name.starts_with("mj-daemon-") && !name.ends_with(".crashed.log")
                })
            })
            .count();
        assert_eq!(remaining_daemon, RETAINED_LOGS - 1);
    }

    // Hard-won: 1d6a27cb: Legacy CLI log names could still crowd out the live daemon log after filename versioning.
    #[test]
    fn prune_logs_treats_legacy_filenames_as_cli() {
        let directory = tempfile::tempdir().unwrap();
        let legacy_names: Vec<String> = (0..12)
            .map(|index| format!("mj-202601{index:02}T000000.000Z-{OTHER_PID}.log"))
            .collect();
        for name in &legacy_names {
            fs::write(directory.path().join(name), "legacy").unwrap();
        }
        let daemon_name = format!("mj-daemon-20260101T000000.000Z-{OTHER_PID}.log");
        fs::write(directory.path().join(&daemon_name), "daemon").unwrap();

        prune_logs(directory.path(), RETAINED_LOGS - 1, None).unwrap();

        assert!(
            directory.path().join(&daemon_name).exists(),
            "legacy cli-shaped logs must not crowd out the daemon's retained window"
        );
        let remaining_legacy = legacy_names
            .iter()
            .filter(|name| directory.path().join(name).exists())
            .count();
        assert_eq!(
            remaining_legacy,
            RETAINED_LOGS - 1,
            "legacy filenames are pruned in the same group as mj-cli-* files"
        );
    }

    #[test]
    fn remove_expired_log_ignores_a_candidate_removed_by_another_process() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj-cli-20260824T000000.000Z-1.log");
        fs::write(&path, "expired").unwrap();

        // This is the state observed when another process wins the race
        // between prune_logs' directory scan and its remove_file call.
        fs::remove_file(&path).unwrap();

        remove_expired_log(&path).unwrap();
    }

    #[test]
    fn remove_expired_log_reports_non_missing_errors() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj-20260824T000000.000Z-1.log");
        fs::create_dir(&path).unwrap();

        let error = remove_expired_log(&path).unwrap_err();

        assert!(error.to_string().contains("remove expired Mjolnir log"));
    }
}
