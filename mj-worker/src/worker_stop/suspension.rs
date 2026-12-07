//! Process quiescence for the live worker's cooperative stop and for the
//! checkpoint-only worker before it opens the journal.

use std::io;
#[cfg(target_os = "linux")]
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, ensure};
use mj_core::refusal::Refusal;
use mj_core::worker_suspend::{
    self as wire, SuspendCapture, SuspendReceipt, SuspendRequest, WorkerIdentity,
};
use tokio::signal::unix::{Signal, SignalKind};

use super::process_table::{ProcessEntry, lookup, table};
#[cfg(target_os = "linux")]
use crate::work_facts::Marker;

#[cfg(any(target_os = "macos", test))]
mod darwin_environment;

pub struct SuspendSignal {
    root: PathBuf,
    worker: WorkerIdentity,
    signal: Signal,
    last_rejected: Option<SuspendRequest>,
}

impl SuspendSignal {
    pub fn install(root: &Path) -> Result<Option<Self>> {
        #[cfg(target_os = "linux")]
        if !mj_core::subprocess::orphans::active() {
            return Ok(None);
        }
        let signal = tokio::signal::unix::signal(SignalKind::user_defined1())?;
        let pid = std::process::id();
        let start = lookup(pid)?
            .context("read this worker's process identity")?
            .start;
        let worker = WorkerIdentity { pid, start };
        wire::write(root, wire::CAPABILITY, &worker)?;
        Ok(Some(Self {
            root: root.to_path_buf(),
            worker,
            signal,
            last_rejected: None,
        }))
    }

    fn poll_request(&mut self) -> Result<Option<SuspendRequest>> {
        let Some(request) = wire::read::<SuspendRequest>(&self.root, wire::REQUEST)? else {
            self.last_rejected = None;
            return Ok(None);
        };
        if request.worker != self.worker {
            self.last_rejected = None;
            return Ok(None);
        }
        match wire::validate_accepted_scope(
            &self.root,
            &request.operation,
            &request.checkout,
            &request.child_sessions,
            false,
        ) {
            Ok(()) => {
                self.last_rejected = None;
                Ok(Some(request))
            }
            Err(error) => {
                if self.last_rejected.as_ref() != Some(&request) {
                    tracing::warn!(
                        operation = %request.operation,
                        %error,
                        "ignoring persisted suspend request whose scope does not match acceptance"
                    );
                    self.last_rejected = Some(request);
                }
                Ok(None)
            }
        }
    }

    pub async fn wait(&mut self) -> Result<SuspendRequest> {
        loop {
            if let Some(request) = self.poll_request()? {
                return Ok(request);
            }
            // The request is durable before the sender wakes us. Poll its
            // record too so a killed sender cannot leave the worker waiting.
            tokio::select! {
                _ = self.signal.recv() => {},
                () = tokio::time::sleep(std::time::Duration::from_secs(1)) => {},
            }
        }
    }
}

/// Start (or redeliver) a request for this exact worker process. The worker's
/// capability is published only after installing the signal receiver.
pub fn request(
    root: &Path,
    operation: &str,
    checkout: &Path,
    child_sessions: Vec<String>,
) -> Result<()> {
    request_with_gate(
        root,
        operation,
        checkout,
        child_sessions,
        false,
        true,
        |_| {},
    )
    .map(|_| ())
}

pub(crate) fn request_with_gate(
    root: &Path,
    operation: &str,
    checkout: &Path,
    child_sessions: Vec<String>,
    require_accepted_scope: bool,
    wake: bool,
    mut set_quiesced: impl FnMut(bool),
) -> Result<Option<SuspendRequest>> {
    let expected = SuspendCapture {
        operation: operation.to_owned(),
        checkout: checkout.to_path_buf(),
        child_sessions,
    };
    wire::validate_accepted_scope(
        root,
        &expected.operation,
        &expected.checkout,
        &expected.child_sessions,
        require_accepted_scope,
    )?;
    if wire::read::<SuspendReceipt>(root, wire::RECEIPT)?
        .is_some_and(|receipt| receipt.operation == expected.operation)
    {
        return Ok(None);
    }
    let identity = wire::read::<WorkerIdentity>(root, wire::CAPABILITY)?
        .context("this worker does not support managed checkout quiescence")?;
    let Some(worker) = lookup(identity.pid)? else {
        anyhow::bail!("worker exited before confirming checkout quiescence")
    };
    ensure!(
        worker.start == identity.start && !worker.zombie,
        "worker exited before confirming checkout quiescence"
    );
    ensure!(
        super::holder(root)? == Some(worker.pid),
        "worker no longer owns the requested checkout"
    );
    let existing = wire::read::<SuspendRequest>(root, wire::REQUEST)?
        .filter(|request| request.operation == expected.operation && request.worker == identity);
    let request = if let Some(existing) = existing {
        // Fail closed rather than overwriting a conflicting same-worker request.
        ensure!(
            existing.matches_capture(&expected),
            "persisted suspend request scope does not match accepted suspend"
        );
        set_quiesced(true);
        if wake {
            wake_worker(&worker);
        }
        existing
    } else {
        let request = SuspendRequest {
            operation: expected.operation,
            worker: identity,
            checkout: expected.checkout,
            child_sessions: expected.child_sessions,
        };
        publish_and_wake(
            root,
            &request,
            &mut set_quiesced,
            |root, request| {
                wire::write(root, wire::REQUEST, request)?;
                #[cfg(test)]
                if root.join("test-fail-after-suspend-publication").exists() {
                    anyhow::bail!("injected post-publication failure");
                }
                Ok(())
            },
            || {
                if wake {
                    wake_worker(&worker);
                }
            },
        )?;
        request
    };
    Ok(Some(request))
}

fn wake_worker(worker: &ProcessEntry) {
    if let Err(error) = signal_verified(worker, libc::SIGUSR1, |_| true) {
        tracing::warn!(%error, "could not wake worker for its durable suspend request");
    }
}

pub(crate) fn publish_and_wake(
    root: &Path,
    request: &SuspendRequest,
    set_quiesced: &mut impl FnMut(bool),
    write: impl FnOnce(&Path, &SuspendRequest) -> Result<()>,
    wake: impl FnOnce(),
) -> Result<()> {
    let mut fenced = false;
    let mut durable_request = None;
    let result = publish_request(
        root,
        request,
        &mut durable_request,
        &mut |closed| {
            fenced = closed;
            set_quiesced(closed);
        },
        write,
    );
    if fenced {
        wake();
    }
    result.map_err(|error| {
        if let Some(durable) = durable_request {
            error.context(FencedSuspendRequest(durable))
        } else {
            error
        }
    })
}

#[derive(Debug)]
pub(crate) struct FencedSuspendRequest(pub(crate) SuspendRequest);

impl std::fmt::Display for FencedSuspendRequest {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("suspend request may have been published")
    }
}

impl std::error::Error for FencedSuspendRequest {}

fn publish_request(
    root: &Path,
    request: &SuspendRequest,
    durable_request: &mut Option<SuspendRequest>,
    set_quiesced: &mut impl FnMut(bool),
    write: impl FnOnce(&Path, &SuspendRequest) -> Result<()>,
) -> Result<()> {
    set_quiesced(true);
    if let Err(error) = write(root, request) {
        match wire::read::<SuspendRequest>(root, wire::REQUEST) {
            Ok(None) => set_quiesced(false),
            Ok(Some(other)) if other.worker != request.worker => set_quiesced(false),
            Ok(Some(durable)) => {
                let scope = SuspendCapture {
                    operation: durable.operation.clone(),
                    checkout: durable.checkout.clone(),
                    child_sessions: durable.child_sessions.clone(),
                };
                if durable.operation == request.operation
                    && scope.matches_scope(&request.checkout, &request.child_sessions)
                {
                    *durable_request = Some(durable);
                }
            }
            Err(_) => {}
        }
        return Err(error);
    }
    Ok(())
}

#[cfg(target_os = "linux")]
fn signal_verified(
    expected: &ProcessEntry,
    signal_number: i32,
    still_owned: impl FnOnce(&ProcessEntry) -> bool,
) -> io::Result<()> {
    // First pin the kernel process identity. The subsequent stat and ownership
    // reads can reject a recycled PID, and signalling never uses the number.
    let descriptor = unsafe { libc::syscall(libc::SYS_pidfd_open, expected.pid, 0) };
    if descriptor < 0 {
        return disappeared(io::Error::last_os_error());
    }
    // SAFETY: successful pidfd_open transferred a new descriptor.
    let descriptor = unsafe { OwnedFd::from_raw_fd(descriptor as i32) };
    if lookup(expected.pid)?
        .is_some_and(|entry| entry.is_live_instance_of(expected) && still_owned(&entry))
    {
        // SAFETY: pidfd_send_signal uses a live descriptor and an optional siginfo pointer.
        let result = unsafe {
            libc::syscall(
                libc::SYS_pidfd_send_signal,
                descriptor.as_raw_fd(),
                signal_number,
                std::ptr::null::<libc::siginfo_t>(),
                0,
            )
        };
        if result < 0 {
            return disappeared(io::Error::last_os_error());
        }
    }
    Ok(())
}

#[cfg(target_os = "macos")]
fn signal_verified(
    expected: &ProcessEntry,
    signal_number: i32,
    still_owned: impl FnOnce(&ProcessEntry) -> bool,
) -> io::Result<()> {
    // macOS has no pidfd. Recheck ownership and birth immediately before kill.
    if lookup(expected.pid)?.is_some_and(|entry| entry.is_live_instance_of(expected) && still_owned(&entry))
        && lookup(expected.pid)?.is_some_and(|entry| entry.is_live_instance_of(expected))
        // SAFETY: kill takes integer arguments and does not dereference anything.
        && unsafe { libc::kill(expected.pid as libc::pid_t, signal_number) } != 0
    {
        return disappeared(io::Error::last_os_error());
    }
    Ok(())
}

fn disappeared(error: io::Error) -> io::Result<()> {
    if error.raw_os_error() == Some(libc::ESRCH) {
        Ok(())
    } else {
        Err(error)
    }
}

#[cfg(target_os = "linux")]
fn checkout_holders(checkout: &Path) -> Result<Vec<String>> {
    let checkout = checkout.canonicalize()?;
    let mut holders = Vec::new();
    for process in table()? {
        if process.zombie {
            continue;
        }
        let pid = process.pid;
        let directory = PathBuf::from(format!("/proc/{pid}"));
        let inside = |path: PathBuf| {
            std::fs::read_link(path).is_ok_and(|target| target.starts_with(&checkout))
        };
        let holds_files = inside(directory.join("cwd"))
            || inside(directory.join("root"))
            || std::fs::read_dir(directory.join("fd")).is_ok_and(|entries| {
                entries
                    .filter_map(std::result::Result::ok)
                    .any(|entry| inside(entry.path()))
            });
        if holds_files && lookup(pid)?.is_some_and(|current| current.is_live_instance_of(&process))
        {
            // The short command name, never the arguments: an unrelated
            // process's command line can carry credentials, and this text
            // reaches the user's refusal.
            let name = std::fs::read(directory.join("comm")).unwrap_or_default();
            holders.push(format!("{pid} {}", String::from_utf8_lossy(&name).trim()));
        }
    }
    Ok(holders)
}

#[cfg(target_os = "macos")]
fn checkout_holders(checkout: &Path) -> Result<Vec<String>> {
    let checkout = checkout.canonicalize()?;
    let output = mj_core::subprocess::run_with_input(
        std::process::Command::new("/usr/sbin/lsof")
            .args(["-nP", "-Fpc", "+D"])
            .arg(&checkout),
        &[],
    )?;
    if output.status.code() == Some(1) && output.stdout.is_empty() && output.stderr.is_empty() {
        return Ok(Vec::new());
    }
    ensure!(
        output.status.success(),
        "cannot check open files in {}: {}",
        checkout.display(),
        String::from_utf8_lossy(&output.stderr).trim()
    );
    Ok(String::from_utf8(output.stdout)?
        .lines()
        .map(str::to_owned)
        .collect())
}

#[cfg(target_os = "linux")]
fn marked_process(pid: u32, session_id: &str) -> bool {
    crate::work_facts::linux::session_marker(pid, format!("MJ_SESSION_ID={session_id}").as_bytes())
        == Marker::Present
}

#[cfg(target_os = "macos")]
fn marked_process(pid: u32, session_id: &str) -> bool {
    darwin_environment::has_marker(pid, format!("MJ_SESSION_ID={session_id}").as_bytes())
}

pub(crate) fn terminate_session_processes(
    root: &Path,
    session_id: &str,
    capture: &SuspendCapture,
    cooperative: bool,
) -> Result<()> {
    if !cooperative {
        wire::validate_capture_acceptance(root, capture)?;
    }
    #[cfg(target_os = "linux")]
    use mj_core::subprocess::orphans::{has_children, reap_adopted_children};

    let worker_pid = std::process::id();
    let mut excluded = vec![worker_pid];
    if !cooperative {
        // A launcher can pass its session marker to the capture worker.
        // Protect its ancestry from signals, but still check checkout holders.
        let mut pid = worker_pid;
        while let Some(entry) = lookup(pid)? {
            if entry.ppid == 0 || excluded.contains(&entry.ppid) {
                break;
            }
            pid = entry.ppid;
            excluded.push(pid);
        }
    }
    let session_ids = std::iter::once(session_id)
        .chain(capture.child_sessions.iter().map(String::as_str))
        .collect::<Vec<_>>();
    let tree_contains = |process: &ProcessEntry| {
        // Walk to this worker while validating each live parent. A descendant
        // reparented mid-scan is found on the next pass.
        let mut parent = process.ppid;
        while parent > 1 {
            if parent == worker_pid {
                return true;
            }
            let Ok(Some(entry)) = lookup(parent) else {
                return false;
            };
            if entry.start > process.start || entry.ppid == parent {
                return false;
            }
            parent = entry.ppid;
        }
        false
    };
    let owns = |entry: &ProcessEntry| {
        session_ids.iter().any(|id| marked_process(entry.pid, id))
            || (cooperative && tree_contains(entry))
    };

    let mut waiting_for = Vec::new();
    loop {
        #[cfg(target_os = "linux")]
        let no_children = if cooperative {
            reap_adopted_children()?;
            !has_children()?
        } else {
            true
        };
        #[cfg(target_os = "macos")]
        let no_children = true;
        let mut survivors = Vec::new();
        for entry in table()? {
            if excluded.contains(&entry.pid) || entry.zombie || !owns(&entry) {
                continue;
            }
            signal_verified(&entry, libc::SIGKILL, owns)
                .with_context(|| format!("terminate session process {}", entry.pid))?;
            survivors.push(entry.pid);
        }
        if no_children && survivors.is_empty() {
            break;
        }
        survivors.sort_unstable();
        if cooperative && waiting_for != survivors {
            let progress = wire::SuspendProgress {
                operation: capture.operation.clone(),
                remaining_pids: survivors,
            };
            wire::write(root, wire::PROGRESS, &progress)?;
            waiting_for = progress.remaining_pids;
        }
        std::thread::sleep(super::POLL_INTERVAL);
    }
    let holders = checkout_holders(&capture.checkout)?;
    if !holders.is_empty() {
        return Err(Refusal::precondition(format!(
            "Mjolnir cannot prove these processes belong to this session; stop them, then retry: {}",
            holders.join("; ")
        ))
        .into());
    }
    Ok(())
}

pub async fn wait(signal: &mut Option<SuspendSignal>) -> Result<SuspendRequest> {
    match signal {
        Some(signal) => signal.wait().await,
        None => std::future::pending().await,
    }
}

pub async fn finish(
    root: PathBuf,
    session_id: String,
    request: SuspendRequest,
    relay_flush_error: Option<String>,
) -> Result<()> {
    #[cfg(target_os = "linux")]
    mj_core::subprocess::orphans::seal_spawns();
    mj_core::runtime::spawn_blocking(move || {
        let capture = SuspendCapture {
            operation: request.operation,
            checkout: request.checkout,
            child_sessions: request.child_sessions,
        };
        let accepted_scope = wire::validate_accepted_scope(
            &root,
            &capture.operation,
            &capture.checkout,
            &capture.child_sessions,
            false,
        );
        let outcome = accepted_scope
            .and_then(|()| terminate_session_processes(&root, &session_id, &capture, true));
        let error = match (
            relay_flush_error,
            outcome.err().map(|error| format!("{error:#}")),
        ) {
            (Some(flush), Some(terminate)) => Some(format!("{flush}; {terminate}")),
            (Some(flush), None) => Some(flush),
            (None, terminate) => terminate,
        };
        let receipt = SuspendReceipt {
            operation: capture.operation,
            error,
        };
        wire::write(&root, wire::RECEIPT, &receipt)
    })
    .await
    .context("join worker quiescence")?
}

#[cfg(test)]
mod publication_tests {
    use super::*;
    use crate::acp::RuntimeEvent;
    use crate::runtime_event_channel::channel;

    #[tokio::test]
    async fn quiescence_fences_a_visible_request_even_when_publication_fails() {
        for visible in [false, true] {
            let root = tempfile::tempdir().unwrap();
            let (sender, receiver) = channel(1);
            let gate = receiver.gate.as_ref().unwrap();
            let request = SuspendRequest {
                operation: "operation".into(),
                worker: WorkerIdentity { pid: 42, start: 1 },
                checkout: root.path().into(),
                child_sessions: vec![],
            };
            {
                let mut state = gate.state.lock().unwrap();
                let woke = std::cell::Cell::new(false);
                let result = publish_and_wake(
                    root.path(),
                    &request,
                    &mut |closed| state.quiesced = closed,
                    |root, request| {
                        if visible {
                            wire::write(root, wire::REQUEST, request)?;
                        }
                        anyhow::bail!("injected publication failure")
                    },
                    || woke.set(true),
                );
                assert!(result.is_err());
                assert_eq!(state.quiesced, visible);
                assert_eq!(woke.get(), visible);
            }
            assert_eq!(
                sender
                    .send(RuntimeEvent::Warning {
                        message: "event".into()
                    })
                    .await
                    .is_err(),
                visible
            );
        }
    }

    #[test]
    fn quiescence_publication_error_uses_only_the_readable_durable_request() {
        for scenario in [
            "attempted",
            "different",
            "checkout",
            "children",
            "unreadable",
            "absent",
        ] {
            let root = tempfile::tempdir().unwrap();
            let request = SuspendRequest {
                operation: "attempted".into(),
                worker: WorkerIdentity { pid: 42, start: 1 },
                checkout: root.path().into(),
                child_sessions: vec![],
            };
            let mut fenced = false;
            let mut woke = false;
            let result = publish_and_wake(
                root.path(),
                &request,
                &mut |value| fenced = value,
                |root, request| {
                    match scenario {
                        "attempted" => wire::write(root, wire::REQUEST, request)?,
                        "different" => {
                            let mut other = request.clone();
                            other.operation = "other".into();
                            wire::write(root, wire::REQUEST, &other)?;
                        }
                        "checkout" => {
                            let mut other = request.clone();
                            other.checkout = root.join("different");
                            wire::write(root, wire::REQUEST, &other)?;
                        }
                        "children" => {
                            let mut other = request.clone();
                            other.child_sessions.push("different".into());
                            wire::write(root, wire::REQUEST, &other)?;
                        }
                        "unreadable" => std::fs::write(root.join(wire::REQUEST), b"not json")?,
                        "absent" => {}
                        _ => unreachable!(),
                    }
                    anyhow::bail!("injected write error")
                },
                || woke = true,
            );
            let error = result.unwrap_err();
            let durable = error.downcast_ref::<FencedSuspendRequest>();
            assert_eq!(fenced, scenario != "absent");
            assert_eq!(woke, fenced);
            assert_eq!(
                durable.map(|value| value.0.operation.as_str()),
                match scenario {
                    "attempted" => Some("attempted"),
                    _ => None,
                }
            );
        }
    }

    #[test]
    fn suspension_completed_receipt_requires_the_accepted_scope() {
        let root = tempfile::tempdir().unwrap();
        let scope = SuspendCapture {
            operation: "op".into(),
            checkout: root.path().into(),
            child_sessions: vec!["child".into()],
        };
        wire::write(
            root.path(),
            wire::RECEIPT,
            &SuspendReceipt {
                operation: "op".into(),
                error: None,
            },
        )
        .unwrap();
        let call = |checkout: &Path, children: Vec<String>, required| {
            request_with_gate(
                root.path(),
                "op",
                checkout,
                children,
                required,
                false,
                |_| panic!("receipt must not fence"),
            )
        };
        wire::write(root.path(), wire::ACCEPTED, &scope).unwrap();
        assert!(
            call(root.path(), vec!["child".into()], true)
                .unwrap()
                .is_none()
        );
        assert!(call(&root.path().join("wrong"), vec!["child".into()], true).is_err());
        assert!(call(root.path(), vec!["wrong".into()], true).is_err());
        std::fs::remove_file(root.path().join(wire::ACCEPTED)).unwrap();
        assert!(call(root.path(), vec![], true).is_err());
        assert!(call(root.path(), vec![], false).is_err());
        wire::write(root.path(), wire::ACCEPTED, &"op").unwrap();
        assert!(call(root.path(), vec![], true).is_err());
        assert!(call(root.path(), vec![], false).unwrap().is_none());
    }

    #[test]
    fn quiescence_precondition_failure_does_not_fence_events() {
        let root = tempfile::tempdir().unwrap();
        let (_, receiver) = channel(1);
        let mut state = receiver.gate.as_ref().unwrap().state.lock().unwrap();
        assert!(
            request_with_gate(
                root.path(),
                "operation",
                root.path(),
                vec![],
                false,
                true,
                |closed| { state.quiesced = closed }
            )
            .is_err()
        );
        assert!(!state.quiesced);
    }
}

#[cfg(test)]
mod accepted_scope_tests {
    use super::*;

    #[cfg(target_os = "linux")]
    fn spawn_marked_child(session_id: &str) -> std::process::Child {
        use std::io::Read;
        use std::process::Stdio;

        let mut child = std::process::Command::new("sh")
            .args(["-c", "printf x; read x"])
            .env("MJ_SESSION_ID", session_id)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        let mut ready = [0];
        child
            .stdout
            .as_mut()
            .unwrap()
            .read_exact(&mut ready)
            .unwrap();
        assert_eq!(ready, [b'x']);
        child
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn mismatched_capture_refusal_keeps_unrelated_marked_process_alive() {
        let root = tempfile::tempdir().unwrap();
        let unrelated = mj_core::state::new_session_id().unwrap();
        let accepted = SuspendCapture {
            operation: "op".into(),
            checkout: root.path().into(),
            child_sessions: vec!["accepted-child".into()],
        };
        wire::write(root.path(), wire::ACCEPTED, &accepted).unwrap();
        let mut child = spawn_marked_child(&unrelated);
        let marked = marked_process(child.id(), &unrelated);
        let mut wrong = accepted;
        wrong.child_sessions = vec![unrelated];
        let result = terminate_session_processes(root.path(), "test-parent", &wrong, false);
        let alive = child.try_wait().unwrap().is_none();
        if alive {
            child.kill().unwrap();
        }
        child.wait().unwrap();
        assert!(marked, "test child must carry its session marker");
        assert!(result.is_err());
        assert!(
            alive,
            "mismatched capture must not kill the unrelated process"
        );
    }

    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn finish_refuses_mismatched_scope_and_preserves_child() {
        const CHILD: &str = "MJ_TEST_ACCEPTED_SCOPE_FINISH";
        if std::env::var_os(CHILD).is_none() {
            let mut command = std::process::Command::new(std::env::current_exe().unwrap());
            command
                .args([
                    "--exact",
                    "worker_stop::suspension::accepted_scope_tests::finish_refuses_mismatched_scope_and_preserves_child",
                    "--nocapture",
                ])
                .env(CHILD, "1");
            let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stderr)
            );
            return;
        }
        let root = tempfile::tempdir().unwrap();
        let unrelated = mj_core::state::new_session_id().unwrap();
        let accepted = SuspendCapture {
            operation: "operation".into(),
            checkout: root.path().into(),
            child_sessions: vec!["accepted-child".into()],
        };
        wire::write(root.path(), wire::ACCEPTED, &accepted).unwrap();
        let mut child = spawn_marked_child(&unrelated);
        let marked = marked_process(child.id(), &unrelated);
        let request = SuspendRequest {
            operation: "operation".into(),
            worker: WorkerIdentity {
                pid: std::process::id(),
                start: 1,
            },
            checkout: root.path().into(),
            child_sessions: vec![unrelated],
        };
        let result = finish(
            root.path().into(),
            "test-parent".into(),
            request,
            Some("flush failed".into()),
        )
        .await;
        let alive = child.try_wait().unwrap().is_none();
        if alive {
            child.kill().unwrap();
        }
        child.wait().unwrap();
        result.unwrap();
        let receipt: SuspendReceipt = wire::read(root.path(), wire::RECEIPT).unwrap().unwrap();
        let error = receipt.error.unwrap();
        assert!(
            marked && alive,
            "scope refusal must preserve the marked child"
        );
        assert!(
            error.contains("flush failed")
                && error.contains("suspend scope does not match acceptance"),
            "{error}"
        );
    }

    #[tokio::test]
    async fn suspend_signal_wait_ignores_mismatched_request_until_scope_matches() {
        let root = tempfile::tempdir().unwrap();
        let worker = WorkerIdentity {
            pid: 4242,
            start: 7,
        };
        let mut signal = SuspendSignal {
            root: root.path().to_path_buf(),
            worker,
            signal: tokio::signal::unix::signal(SignalKind::user_defined1()).unwrap(),
            last_rejected: None,
        };
        let base = SuspendRequest {
            operation: "op".into(),
            worker,
            checkout: root.path().into(),
            child_sessions: vec!["child-b".into(), "child-a".into()],
        };
        // Missing acceptance must never wake cooperative shutdown.
        wire::write(root.path(), wire::REQUEST, &base).unwrap();
        assert!(
            tokio::time::timeout(std::time::Duration::from_millis(50), signal.wait())
                .await
                .is_err(),
            "missing acceptance must not wake shutdown"
        );

        let accepted = SuspendCapture {
            operation: "op".into(),
            checkout: root.path().into(),
            child_sessions: vec!["child-a".into(), "child-b".into()],
        };
        wire::write(root.path(), wire::ACCEPTED, &accepted).unwrap();

        for field in ["operation", "checkout", "children"] {
            let mut bad = base.clone();
            match field {
                "operation" => bad.operation = "other".into(),
                "checkout" => bad.checkout = root.path().join("other"),
                _ => bad.child_sessions = vec!["child-a".into()],
            }
            wire::write(root.path(), wire::REQUEST, &bad).unwrap();
            assert!(
                tokio::time::timeout(std::time::Duration::from_millis(50), signal.wait())
                    .await
                    .is_err(),
                "mismatched {field} must not wake shutdown"
            );
        }

        // Scoped acceptance matches unordered child_sessions and wakes shutdown.
        wire::write(root.path(), wire::REQUEST, &base).unwrap();
        let matched = tokio::time::timeout(std::time::Duration::from_millis(50), signal.wait())
            .await
            .expect("matching scoped request must wake shutdown")
            .unwrap();
        assert_eq!(matched, base);

        // Legacy string acceptance remains readable at the worker boundary.
        wire::write(root.path(), wire::ACCEPTED, &"op").unwrap();
        let legacy = tokio::time::timeout(std::time::Duration::from_millis(50), signal.wait())
            .await
            .expect("legacy string acceptance must remain compatible")
            .unwrap();
        assert_eq!(legacy, base);
    }

    #[tokio::test]
    async fn request_refuses_mismatched_persisted_request_for_live_worker() {
        let root = tempfile::tempdir().unwrap();
        let _owner = crate::worker_runtime::WorkerRootOwner::acquire(root.path()).unwrap();
        crate::worker_runtime::record_startup_step(root.path(), "ready");
        let pid = std::process::id();
        let start = lookup(pid).unwrap().unwrap().start;
        let worker = WorkerIdentity { pid, start };
        wire::write(root.path(), wire::CAPABILITY, &worker).unwrap();
        let accepted = SuspendCapture {
            operation: "op".into(),
            checkout: root.path().into(),
            child_sessions: vec!["child-a".into(), "child-b".into()],
        };
        wire::write(root.path(), wire::ACCEPTED, &accepted).unwrap();
        let mismatched = SuspendRequest {
            operation: "op".into(),
            worker,
            checkout: root.path().into(),
            child_sessions: vec!["child-a".into()],
        };
        wire::write(root.path(), wire::REQUEST, &mismatched).unwrap();
        let error = request(
            root.path(),
            "op",
            root.path(),
            vec!["child-a".into(), "child-b".into()],
        )
        .unwrap_err();
        assert!(
            error
                .to_string()
                .contains("persisted suspend request scope does not match accepted suspend"),
            "{error:#}"
        );
        assert_eq!(
            wire::read::<SuspendRequest>(root.path(), wire::REQUEST).unwrap(),
            Some(mismatched)
        );
    }

    #[test]
    fn request_checks_scope_before_reusing_a_receipt() {
        let root = tempfile::tempdir().unwrap();
        wire::write(
            root.path(),
            wire::RECEIPT,
            &SuspendReceipt {
                operation: "op".into(),
                error: None,
            },
        )
        .unwrap();
        assert!(request(root.path(), "op", root.path(), vec!["child".into()]).is_err());
        let accepted = SuspendCapture {
            operation: "op".into(),
            checkout: root.path().into(),
            child_sessions: vec!["child".into()],
        };
        wire::write(root.path(), wire::ACCEPTED, &accepted).unwrap();
        assert!(
            request(
                root.path(),
                "op",
                &root.path().join("wrong"),
                vec!["child".into()]
            )
            .is_err()
        );
        assert!(request(root.path(), "op", root.path(), vec!["other".into()]).is_err());
        request(root.path(), "op", root.path(), vec!["child".into()]).unwrap();
    }
}
