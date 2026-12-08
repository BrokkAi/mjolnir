//! Shared helper for running a child process that needs both piped stdin and
//! captured stdout/stderr.
//!
//! `Command::spawn()` followed by `write_all(stdin)` and then
//! `wait_with_output()` deadlocks once the child writes enough to stdout or
//! stderr to fill the OS pipe buffer (commonly 64KB) before it has consumed
//! all of stdin: the child blocks writing its output, so it stops reading
//! stdin, so the parent's `write_all` blocks on the full stdin pipe, and
//! neither side can make progress. `run_with_input` avoids this by writing
//! stdin from a dedicated thread while the caller's thread drains stdout and
//! stderr concurrently via `wait_with_output`.
//!
//! This module is the one sanctioned caller of `wait_with_output`; every
//! other call site should go through [`run_with_input`] instead (enforced by
//! the workspace's `disallowed-methods` clippy lint).
#![allow(
    clippy::disallowed_methods,
    reason = "this module exists to wrap wait_with_output safely"
)]

use std::io::{ErrorKind, Write};
use std::path::Path;
use std::process::{Command, ExitStatus, Output, Stdio};

use anyhow::{Context, Result, anyhow};

tokio::task_local! {
    static CANCELLATION: tokio_util::sync::CancellationToken;
}

#[cfg(target_os = "linux")]
pub mod orphans;

pub fn spawn_child(command: &mut Command) -> std::io::Result<std::process::Child> {
    #[cfg(target_os = "linux")]
    return orphans::tracked(|| command.spawn(), |child| Some(child.id()));
    #[cfg(not(target_os = "linux"))]
    command.spawn()
}

pub fn spawn_async_child(
    command: &mut tokio::process::Command,
) -> std::io::Result<tokio::process::Child> {
    #[cfg(target_os = "linux")]
    return orphans::tracked(|| command.spawn(), tokio::process::Child::id);
    #[cfg(not(target_os = "linux"))]
    command.spawn()
}

/// Start a suspended child, assign its job, then resume its initial thread.
#[cfg(windows)]
pub fn spawn_async_child_in_job(
    command: &mut tokio::process::Command,
) -> Result<(tokio::process::Child, OwnedJob)> {
    use windows_sys::Win32::{
        Foundation::{CloseHandle, ERROR_NO_MORE_FILES, GetLastError, INVALID_HANDLE_VALUE},
        System::{
            Diagnostics::ToolHelp::{
                CreateToolhelp32Snapshot, TH32CS_SNAPTHREAD, THREADENTRY32, Thread32First,
                Thread32Next,
            },
            Threading::{CREATE_SUSPENDED, OpenThread, ResumeThread, THREAD_SUSPEND_RESUME},
        },
    };
    struct Handle(windows_sys::Win32::Foundation::HANDLE);
    impl Drop for Handle {
        fn drop(&mut self) {
            // SAFETY: this wrapper owns the valid handle.
            unsafe {
                CloseHandle(self.0);
            }
        }
    }
    command.creation_flags(CREATE_SUSPENDED);
    let mut child = spawn_async_child(command).context("spawn suspended child")?;
    let result = (|| -> Result<OwnedJob> {
        let job = OwnedJob::attach_child(&child)?;
        let pid = child.id().context("suspended child has no process ID")?;
        // SAFETY: the snapshot takes only flags and an unused process ID.
        let snapshot = unsafe { CreateToolhelp32Snapshot(TH32CS_SNAPTHREAD, 0) };
        anyhow::ensure!(
            snapshot != INVALID_HANDLE_VALUE,
            "snapshot child threads: {}",
            std::io::Error::last_os_error()
        );
        let snapshot = Handle(snapshot);
        // SAFETY: THREADENTRY32 is plain data and dwSize is initialized as required.
        let mut entry: THREADENTRY32 = unsafe { std::mem::zeroed() };
        entry.dwSize = std::mem::size_of::<THREADENTRY32>() as u32;
        // SAFETY: snapshot and the output entry are valid.
        let mut found = unsafe { Thread32First(snapshot.0, &mut entry) } != 0;
        let mut resumed = 0;
        while found {
            if entry.th32OwnerProcessID == pid {
                // SAFETY: the thread ID comes from the snapshot; handle is checked.
                let thread = unsafe { OpenThread(THREAD_SUSPEND_RESUME, 0, entry.th32ThreadID) };
                anyhow::ensure!(
                    !thread.is_null(),
                    "open suspended child thread: {}",
                    std::io::Error::last_os_error()
                );
                let thread = Handle(thread);
                // SAFETY: thread is a live owned handle with suspend/resume access.
                let previous = unsafe { ResumeThread(thread.0) };
                anyhow::ensure!(
                    previous != u32::MAX,
                    "resume child thread: {}",
                    std::io::Error::last_os_error()
                );
                if previous > 0 {
                    resumed += 1;
                }
            }
            // SAFETY: snapshot and the output entry are valid.
            found = unsafe { Thread32Next(snapshot.0, &mut entry) } != 0;
        }
        // SAFETY: reads the last error immediately after the failed enumeration call.
        let error = unsafe { GetLastError() };
        anyhow::ensure!(
            error == ERROR_NO_MORE_FILES,
            "enumerate child threads: {}",
            std::io::Error::from_raw_os_error(error as i32)
        );
        anyhow::ensure!(resumed != 0, "suspended child had no thread to resume");
        Ok(job)
    })();
    match result {
        Ok(job) => Ok((child, job)),
        Err(error) => {
            let _ = child.start_kill();
            Err(error)
        }
    }
}

/// Give all preparation commands in this future the same owner. Blocking
/// work receives `preparation_cancellation()` explicitly before being spawned.
pub async fn with_preparation_cancellation<F: std::future::Future>(
    token: tokio_util::sync::CancellationToken,
    future: F,
) -> F::Output {
    let _cancel_on_drop = token.clone().drop_guard();
    CANCELLATION.scope(token, future).await
}

/// A preparation stopped because its cancellation token fired. It is a type,
/// not a message, so callers that treat a failed probe or command as grounds
/// to repair or remove something can tell "the probe said the thing is broken"
/// from "the probe was cut short" and must propagate the latter.
#[derive(Debug)]
pub struct PreparationCancelled;

impl std::fmt::Display for PreparationCancelled {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str("preparation cancelled")
    }
}

impl std::error::Error for PreparationCancelled {}

/// Whether `error`, at any depth of its context chain, is a cancelled
/// preparation.
pub fn is_preparation_cancelled(error: &anyhow::Error) -> bool {
    error
        .chain()
        .any(|cause| cause.is::<PreparationCancelled>())
}

/// Return the current preparation token if the caller is in a preparation scope.
pub fn scoped_preparation_cancellation() -> Option<tokio_util::sync::CancellationToken> {
    CANCELLATION.try_with(Clone::clone).ok()
}

pub fn preparation_cancellation() -> tokio_util::sync::CancellationToken {
    scoped_preparation_cancellation().unwrap_or_default()
}

/// Waits for a spawned child's exit without polling `waitpid`.
///
/// `wait4` on a multithreaded process scans the children of every thread, so
/// a daemon with hundreds of threads paid for that on each 25 ms poll of every
/// running command. On Linux a pidfd becomes readable once the child exits:
/// the loop sleeps in `poll` on it and reaps only after it fires. Without a
/// pidfd (other systems, or a kernel older than 5.3) every check reports a
/// possible exit, so callers reap on each tick as before.
pub struct ExitWatch {
    #[cfg(target_os = "linux")]
    pidfd: Option<std::os::fd::OwnedFd>,
}

impl ExitWatch {
    /// Must be called before the child is reaped, so the pid cannot be reused.
    pub fn new(child: &std::process::Child) -> Self {
        #[cfg(target_os = "linux")]
        {
            use std::os::fd::FromRawFd;
            // SAFETY: pidfd_open takes a pid and flags and returns a new
            // descriptor or -1; the child is ours and not yet reaped.
            let fd = unsafe { libc::syscall(libc::SYS_pidfd_open, child.id() as libc::pid_t, 0) };
            Self {
                // SAFETY: a non-negative result is a descriptor we now own.
                pidfd: (fd >= 0).then(|| unsafe { std::os::fd::OwnedFd::from_raw_fd(fd as i32) }),
            }
        }
        #[cfg(not(target_os = "linux"))]
        {
            let _ = child;
            Self {}
        }
    }

    /// Sleep up to `timeout`, returning early once the child exits. Returns
    /// whether the child may have exited.
    pub fn wait(&self, timeout: std::time::Duration) -> bool {
        #[cfg(target_os = "linux")]
        if let Some(pidfd) = &self.pidfd {
            use std::os::fd::AsRawFd;
            let mut poll = libc::pollfd {
                fd: pidfd.as_raw_fd(),
                events: libc::POLLIN,
                revents: 0,
            };
            let deadline = std::time::Instant::now() + timeout;
            loop {
                let remaining = deadline.saturating_duration_since(std::time::Instant::now());
                let millis = remaining.as_millis().min(i32::MAX as u128) as libc::c_int;
                // SAFETY: one valid pollfd for the duration of the call.
                let ready = unsafe { libc::poll(&mut poll, 1, millis) };
                if ready >= 0 {
                    return ready != 0;
                }
                if std::io::Error::last_os_error().kind() == ErrorKind::Interrupted {
                    // A handled signal: keep waiting for the rest of the time.
                    continue;
                }
                // A poll refused outright (for example by a syscall filter)
                // keeps the plain pace and reports a possible exit, so the
                // caller reaps instead of spinning on a descriptor it cannot use.
                std::thread::sleep(deadline.saturating_duration_since(std::time::Instant::now()));
                return true;
            }
        }
        if !timeout.is_zero() {
            std::thread::sleep(timeout);
        }
        true
    }
}

/// Own a child-created process group through all of its I/O and cleanup.
/// The group can outlive its leader, so reaping the child does not disarm it.
pub struct ProcessGroupGuard {
    pid: Option<i32>,
}

impl ProcessGroupGuard {
    pub fn new(pid: Option<u32>) -> Self {
        Self {
            pid: pid
                .and_then(|pid| i32::try_from(pid).ok())
                .filter(|pid| *pid > 1),
        }
    }

    pub fn kill(&self) {
        #[cfg(unix)]
        if let Some(pid) = self.pid {
            terminate_process_group(pid, libc::SIGKILL);
        }
        #[cfg(not(unix))]
        let _ = self.pid;
    }
}

impl Drop for ProcessGroupGuard {
    fn drop(&mut self) {
        self.kill();
    }
}

#[cfg(windows)]
pub struct OwnedJob(usize);

#[cfg(windows)]
impl OwnedJob {
    fn capture_processes(
        &self,
        processes: &mut std::collections::HashMap<u32, std::os::windows::io::OwnedHandle>,
    ) -> Result<()> {
        use std::os::windows::io::FromRawHandle;
        use windows_sys::Win32::{
            Foundation::{ERROR_INVALID_PARAMETER, ERROR_MORE_DATA},
            System::{
                JobObjects::{
                    IsProcessInJob, JOBOBJECT_BASIC_PROCESS_ID_LIST, JobObjectBasicProcessIdList,
                    QueryInformationJobObject,
                },
                Threading::{OpenProcess, PROCESS_QUERY_LIMITED_INFORMATION, PROCESS_SYNCHRONIZE},
            },
        };
        let offset = std::mem::offset_of!(JOBOBJECT_BASIC_PROCESS_ID_LIST, ProcessIdList);
        let mut words = vec![0usize; 16];
        loop {
            let bytes = u32::try_from(words.len() * std::mem::size_of::<usize>())?;
            // SAFETY: the usize buffer is aligned and large enough for the job information.
            let ok = unsafe {
                QueryInformationJobObject(
                    self.0 as _,
                    JobObjectBasicProcessIdList,
                    words.as_mut_ptr().cast(),
                    bytes,
                    std::ptr::null_mut(),
                )
            };
            if ok == 0 {
                let error = std::io::Error::last_os_error();
                if error.raw_os_error() == Some(ERROR_MORE_DATA as i32) {
                    words.resize(words.len() * 2, 0);
                    continue;
                }
                return Err(error).context("query job process list");
            }
            // SAFETY: the successful call initialized the fixed header in the aligned buffer.
            let list = unsafe { &*(words.as_ptr().cast::<JOBOBJECT_BASIC_PROCESS_ID_LIST>()) };
            if list.NumberOfProcessIdsInList < list.NumberOfAssignedProcesses {
                words.resize(words.len() * 2, 0);
                continue;
            }
            let count = list.NumberOfProcessIdsInList as usize;
            anyhow::ensure!(
                count <= (bytes as usize - offset) / std::mem::size_of::<usize>(),
                "invalid job process list length"
            );
            // SAFETY: the validated count fits in the initialized, aligned output buffer.
            let pids = unsafe {
                std::slice::from_raw_parts(
                    words.as_ptr().cast::<u8>().add(offset).cast::<usize>(),
                    count,
                )
            };
            let mut first_error = None;
            for &pid in pids {
                let pid = match u32::try_from(pid) {
                    Ok(pid) => pid,
                    Err(error) => {
                        first_error.get_or_insert_with(|| error.into());
                        continue;
                    }
                };
                if processes.contains_key(&pid) {
                    continue;
                }
                // SAFETY: OpenProcess takes a numeric PID and returns a new handle.
                let handle = unsafe {
                    OpenProcess(
                        PROCESS_QUERY_LIMITED_INFORMATION | PROCESS_SYNCHRONIZE,
                        0,
                        pid,
                    )
                };
                if handle.is_null() {
                    let error = std::io::Error::last_os_error();
                    if error.raw_os_error() == Some(ERROR_INVALID_PARAMETER as i32) {
                        continue;
                    }
                    first_error.get_or_insert_with(|| {
                        anyhow::anyhow!(error).context(format!("open job process {pid}"))
                    });
                    continue;
                }
                // SAFETY: OpenProcess returned a new owned handle.
                let owned =
                    unsafe { std::os::windows::io::OwnedHandle::from_raw_handle(handle as _) };
                let mut in_job = 0;
                // SAFETY: both handles are valid and in_job is writable.
                if unsafe { IsProcessInJob(handle, self.0 as _, &mut in_job) } == 0 {
                    first_error.get_or_insert_with(|| {
                        anyhow::anyhow!(
                            "check job membership for process {pid}: {}",
                            std::io::Error::last_os_error()
                        )
                    });
                    continue;
                }
                if in_job != 0 {
                    processes.insert(pid, owned);
                }
            }
            return first_error.map_or(Ok(()), Err);
        }
    }

    pub fn attach_child(child: &tokio::process::Child) -> Result<Self> {
        use windows_sys::Win32::System::JobObjects::*;
        // SAFETY: all structures are initialized and handles stay owned here.
        unsafe {
            let handle = CreateJobObjectW(std::ptr::null(), std::ptr::null());
            anyhow::ensure!(
                !handle.is_null(),
                "create child job: {}",
                std::io::Error::last_os_error()
            );
            let job = Self(handle as usize);
            let mut limits: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = std::mem::zeroed();
            limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
            anyhow::ensure!(
                SetInformationJobObject(
                    handle,
                    JobObjectExtendedLimitInformation,
                    &limits as *const _ as *const _,
                    std::mem::size_of_val(&limits) as u32
                ) != 0,
                "configure child job: {}",
                std::io::Error::last_os_error()
            );
            let process = child.raw_handle().context("missing child process handle")?;
            anyhow::ensure!(
                AssignProcessToJobObject(handle, process as _) != 0,
                "assign child job: {}",
                std::io::Error::last_os_error()
            );
            Ok(job)
        }
    }
    pub fn assign_current_process_named(name: &str) -> Result<Self> {
        use windows_sys::Win32::System::{JobObjects::*, Threading::GetCurrentProcess};
        let wide: Vec<u16> = name.encode_utf16().chain(Some(0)).collect();
        // SAFETY: name is NUL-terminated, structures are initialized, and job owns the handle.
        unsafe {
            let handle = CreateJobObjectW(std::ptr::null(), wide.as_ptr());
            anyhow::ensure!(
                !handle.is_null(),
                "create worker job: {}",
                std::io::Error::last_os_error()
            );
            let job = Self(handle as usize);
            let mut limits: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = std::mem::zeroed();
            limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
            anyhow::ensure!(
                SetInformationJobObject(
                    handle,
                    JobObjectExtendedLimitInformation,
                    &limits as *const _ as *const _,
                    std::mem::size_of_val(&limits) as u32
                ) != 0,
                "configure worker job: {}",
                std::io::Error::last_os_error()
            );
            anyhow::ensure!(
                AssignProcessToJobObject(handle, GetCurrentProcess()) != 0,
                "assign worker job: {}",
                std::io::Error::last_os_error()
            );
            Ok(job)
        }
    }
    pub fn terminate_and_wait(&self, exit_code: u32, timeout: std::time::Duration) -> Result<()> {
        use std::os::windows::io::AsRawHandle;
        use windows_sys::Win32::Foundation::{WAIT_OBJECT_0, WAIT_TIMEOUT};
        use windows_sys::Win32::System::JobObjects::*;
        use windows_sys::Win32::System::Threading::WaitForSingleObject;
        let deadline = std::time::Instant::now() + timeout;
        let mut processes = std::collections::HashMap::new();
        let mut capture_error = self.capture_processes(&mut processes).err();
        // SAFETY: self owns a valid job handle.
        anyhow::ensure!(
            unsafe { TerminateJobObject(self.0 as _, exit_code) } != 0,
            "terminate job: {}",
            std::io::Error::last_os_error()
        );
        let mut teardown_error = None;
        loop {
            if let Err(error) = self.capture_processes(&mut processes) {
                capture_error.get_or_insert(error);
            }
            // SAFETY: accounting information is a plain initialized output structure.
            let mut info: JOBOBJECT_BASIC_ACCOUNTING_INFORMATION = unsafe { std::mem::zeroed() };
            // SAFETY: the handle and output buffer are valid for the call.
            if unsafe {
                QueryInformationJobObject(
                    self.0 as _,
                    JobObjectBasicAccountingInformation,
                    &mut info as *mut _ as *mut _,
                    std::mem::size_of_val(&info) as u32,
                    std::ptr::null_mut(),
                )
            } == 0
            {
                teardown_error = Some(anyhow::anyhow!(
                    "query job: {}",
                    std::io::Error::last_os_error()
                ));
                break;
            }
            if info.ActiveProcesses == 0 {
                break;
            }
            if std::time::Instant::now() >= deadline {
                teardown_error = Some(anyhow::anyhow!(
                    "job still has {} active processes",
                    info.ActiveProcesses
                ));
                break;
            }
            std::thread::sleep(
                deadline
                    .saturating_duration_since(std::time::Instant::now())
                    .min(std::time::Duration::from_millis(25)),
            );
        }
        for (pid, handle) in processes {
            let remaining = deadline.saturating_duration_since(std::time::Instant::now());
            let millis = remaining.as_millis().min((u32::MAX - 1) as u128) as u32;
            // SAFETY: the owned process handle remains valid throughout the wait.
            match unsafe { WaitForSingleObject(handle.as_raw_handle() as _, millis) } {
                WAIT_OBJECT_0 => {}
                WAIT_TIMEOUT => {
                    teardown_error.get_or_insert_with(|| {
                        anyhow::anyhow!("job process {pid} did not exit before teardown deadline")
                    });
                }
                _ => {
                    teardown_error.get_or_insert_with(|| {
                        anyhow::anyhow!(
                            "wait for job process {pid}: {}",
                            std::io::Error::last_os_error()
                        )
                    });
                }
            }
        }
        capture_error.or(teardown_error).map_or(Ok(()), Err)
    }
}

#[cfg(windows)]
impl Drop for OwnedJob {
    fn drop(&mut self) {
        // SAFETY: this wrapper exclusively owns the job handle.
        unsafe {
            windows_sys::Win32::Foundation::CloseHandle(self.0 as _);
        }
    }
}

#[cfg(windows)]
pub fn worker_job_name(pid: u32, process_birth: &str) -> String {
    let sanitized: String = process_birth
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || c == '-' || c == '_' {
                c
            } else {
                '-'
            }
        })
        .collect();
    format!("Local\\mj-worker-{pid}-{sanitized}")
}
#[cfg(windows)]
pub fn terminate_and_wait_named_job(name: &str, timeout: std::time::Duration) -> Result<bool> {
    use windows_sys::Win32::{
        Foundation::{ERROR_FILE_NOT_FOUND, GetLastError},
        System::{
            JobObjects::*,
            SystemServices::{JOB_OBJECT_QUERY, JOB_OBJECT_TERMINATE},
        },
    };
    let wide: Vec<u16> = name.encode_utf16().chain(Some(0)).collect();
    // SAFETY: the NUL-terminated name remains valid for the call.
    let handle =
        unsafe { OpenJobObjectW(JOB_OBJECT_TERMINATE | JOB_OBJECT_QUERY, 0, wide.as_ptr()) };
    if handle.is_null() {
        // SAFETY: reads the calling thread's last error immediately after failure.
        if unsafe { GetLastError() } == ERROR_FILE_NOT_FOUND {
            return Ok(false);
        }
        return Err(std::io::Error::last_os_error().into());
    }
    let job = OwnedJob(handle as usize);
    job.terminate_and_wait(1, timeout)?;
    Ok(true)
}

/// A long-lived child whose supervisor owns termination and reaping. Dropping
/// this handle requests cleanup; `terminate` also waits for cleanup to finish.
/// Keep the Tokio runtime alive until cleanup completes.
pub struct SupervisedChild {
    stop: Option<tokio::sync::oneshot::Sender<()>>,
    done: tokio::sync::watch::Receiver<Option<std::result::Result<ExitStatus, String>>>,
    stderr: std::sync::Arc<std::sync::Mutex<Vec<u8>>>,
}

impl SupervisedChild {
    /// Spawn with null stdin/stdout and concurrently captured stderr.
    pub fn spawn(command: &mut tokio::process::Command) -> Result<Self> {
        Ok(Self::spawn_with_stdio(command, false)?.0)
    }

    fn spawn_with_stdio(
        command: &mut tokio::process::Command,
        piped: bool,
    ) -> Result<(
        Self,
        Option<tokio::process::ChildStdin>,
        Option<tokio::process::ChildStdout>,
    )> {
        use tokio::io::AsyncReadExt;
        let (input, output) = if piped {
            (Stdio::piped(), Stdio::piped())
        } else {
            (Stdio::null(), Stdio::null())
        };
        command
            .stdin(input)
            .stdout(output)
            .stderr(Stdio::piped())
            .kill_on_drop(true);
        #[cfg(unix)]
        command.process_group(0);
        #[cfg(windows)]
        command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP);
        let mut child = spawn_async_child(command).context("start supervised subprocess")?;
        #[cfg(windows)]
        let mut job = Some(OwnedJob::attach_child(&child)?);
        let group = ProcessGroupGuard::new(child.id());
        let mut pipe = child.stderr.take().context("missing supervised stderr")?;
        let stdin = child.stdin.take();
        let stdout = child.stdout.take();
        let stderr = std::sync::Arc::new(std::sync::Mutex::new(Vec::new()));
        let captured = stderr.clone();
        let (stop, stopped) = tokio::sync::oneshot::channel();
        let (finished, done) = tokio::sync::watch::channel(None);
        crate::runtime::spawn(async move {
            let reader = crate::runtime::spawn(async move {
                let mut bytes = [0; 8192];
                loop {
                    let count = pipe.read(&mut bytes).await?;
                    if count == 0 {
                        return Ok::<_, std::io::Error>(());
                    }
                    captured
                        .lock()
                        .expect("stderr mutex poisoned")
                        .extend_from_slice(&bytes[..count]);
                }
            });
            let outcome = tokio::select! {
                status = child.wait() => status.context("wait for supervised subprocess"),
                _ = stopped => {
                    group.kill();
                    #[cfg(windows)]
                    drop(job.take());
                    if let Err(error) = child.start_kill() {
                        tracing::debug!(%error, "supervised subprocess already exited during termination");
                    }
                    child.wait().await.context("reap supervised subprocess")
                }
            };
            drop(group);
            #[cfg(windows)]
            drop(job.take());
            let outcome = async {
                reader
                    .await
                    .context("join supervised stderr reader")?
                    .context("read supervised stderr")?;
                outcome
            }
            .await
            .map_err(|error| format!("{error:#}"));
            if let Err(error) = &outcome {
                tracing::warn!(%error, "supervised subprocess failed");
            }
            finished.send_replace(Some(outcome));
        });
        Ok((
            Self {
                stop: Some(stop),
                done,
                stderr,
            },
            stdin,
            stdout,
        ))
    }

    /// Captured diagnostics so far, including output received before exit.
    pub fn stderr(&self) -> Vec<u8> {
        self.stderr.lock().expect("stderr mutex poisoned").clone()
    }

    /// The exit outcome if the supervisor has already reaped the child.
    pub fn try_exited(&self) -> Option<std::result::Result<ExitStatus, String>> {
        self.done.borrow().clone()
    }

    /// Observe exit without cancelling the child if this wait is cancelled.
    pub async fn wait(&mut self) -> Result<ExitStatus> {
        loop {
            if let Some(outcome) = self.done.borrow().clone() {
                return outcome.map_err(anyhow::Error::msg);
            }
            self.done
                .changed()
                .await
                .context("subprocess supervisor stopped")?;
        }
    }

    /// Kill and reap the child before returning.
    pub async fn terminate(&mut self) -> Result<ExitStatus> {
        if let Some(stop) = self.stop.take() {
            let _ = stop.send(());
        }
        self.wait().await
    }
}

impl Drop for SupervisedChild {
    fn drop(&mut self) {
        if let Some(stop) = self.stop.take() {
            let _ = stop.send(());
        }
    }
}

/// A [`SupervisedChild`] with piped stdin and stdout for full-duplex streaming.
/// Stderr is drained concurrently, so a child that writes diagnostics while the
/// caller streams through stdin and stdout cannot stall on a full pipe.
/// Dropping this handle kills the child's process group.
pub struct SupervisedPipeChild {
    child: SupervisedChild,
    stdin: Option<tokio::process::ChildStdin>,
    stdout: Option<tokio::process::ChildStdout>,
}

impl SupervisedPipeChild {
    pub fn spawn(command: &mut tokio::process::Command) -> Result<Self> {
        let (child, stdin, stdout) = SupervisedChild::spawn_with_stdio(command, true)?;
        Ok(Self {
            child,
            stdin,
            stdout,
        })
    }

    pub fn take_stdin(&mut self) -> Option<tokio::process::ChildStdin> {
        self.stdin.take()
    }

    pub fn take_stdout(&mut self) -> Option<tokio::process::ChildStdout> {
        self.stdout.take()
    }

    /// Captured diagnostics so far, including output received before exit.
    pub fn stderr(&self) -> Vec<u8> {
        self.child.stderr()
    }

    /// The exit outcome if the child has already exited and been reaped.
    pub fn try_exited(&self) -> Option<std::result::Result<ExitStatus, String>> {
        self.child.try_exited()
    }

    pub async fn wait(&mut self) -> Result<ExitStatus> {
        self.child.wait().await
    }

    /// Kill the process group and reap the child before returning.
    pub async fn terminate(&mut self) -> Result<ExitStatus> {
        self.stdin = None;
        self.child.terminate().await
    }
}

/// A process birth identity, shared with remote teardown's POSIX shell.
/// Linux uses boot identity and kernel start ticks; other Unix hosts use ps's
/// process start timestamp in UTC and the C locale. Recording and checking
/// must not depend on their callers' environments. A PID alone is not an identity.
pub const PROCESS_BIRTH_SCRIPT: &str = r#"mj_process_birth() {
    if [ -r "/proc/$1/stat" ] && [ -r /proc/sys/kernel/random/boot_id ]; then
        mj_stat=$(cat "/proc/$1/stat") || return 1
        mj_stat=${mj_stat##*) }
        mj_ticks=$(printf '%s\n' "$mj_stat" | awk '{print $20}') || return 1
        [ -n "$mj_ticks" ] || return 1
        mj_boot=$(cat /proc/sys/kernel/random/boot_id) || return 1
        printf '%s:%s\n' "$mj_boot" "$mj_ticks"
    else
        TZ=UTC LC_ALL=C ps -o lstart= -p "$1" | awk '{$1=$1; print}'
    fi
}
"#;

#[cfg(not(windows))]
pub fn process_birth_identity(pid: u32) -> Result<String> {
    let output = run_with_input(
        Command::new("sh").args([
            "-c",
            &format!("{PROCESS_BIRTH_SCRIPT}\nmj_process_birth \"$1\""),
            "mj-process-birth",
            &pid.to_string(),
        ]),
        &[],
    )?;
    let identity = String::from_utf8(output.stdout)?.trim().to_owned();
    anyhow::ensure!(
        output.status.success() && !identity.is_empty(),
        "process birth identity is unavailable for {pid}"
    );
    Ok(identity)
}

#[cfg(windows)]
pub fn process_birth_identity(pid: u32) -> Result<String> {
    use windows_sys::Win32::{
        Foundation::{CloseHandle, FILETIME},
        System::Threading::{GetProcessTimes, OpenProcess, PROCESS_QUERY_LIMITED_INFORMATION},
    };
    struct Handle(usize);
    impl Drop for Handle {
        fn drop(&mut self) {
            // SAFETY: owns this process handle.
            unsafe {
                CloseHandle(self.0 as _);
            }
        }
    }
    // SAFETY: OpenProcess receives a PID and no pointers.
    let handle = unsafe { OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, 0, pid) };
    anyhow::ensure!(
        !handle.is_null(),
        "open process {pid}: {}",
        std::io::Error::last_os_error()
    );
    let handle = Handle(handle as usize);
    let mut creation = FILETIME {
        dwLowDateTime: 0,
        dwHighDateTime: 0,
    };
    let mut exit = creation;
    let mut kernel = creation;
    let mut user = creation;
    // SAFETY: the handle and all output pointers are valid.
    anyhow::ensure!(
        unsafe {
            GetProcessTimes(
                handle.0 as _,
                &mut creation,
                &mut exit,
                &mut kernel,
                &mut user,
            )
        } != 0,
        "get process times: {}",
        std::io::Error::last_os_error()
    );
    Ok(format!(
        "win:{}",
        ((creation.dwHighDateTime as u64) << 32) | creation.dwLowDateTime as u64
    ))
}

#[cfg(windows)]
mod windows_teardown {
    use anyhow::{Context, Result, bail};
    use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
    use std::time::Duration;
    use windows_sys::Win32::{
        Foundation::{
            ERROR_INVALID_PARAMETER, ERROR_NOT_FOUND, FILETIME, WAIT_OBJECT_0, WAIT_TIMEOUT,
        },
        System::Threading::{
            GetProcessTimes, OpenProcess, PROCESS_QUERY_LIMITED_INFORMATION, PROCESS_SYNCHRONIZE,
            WaitForSingleObject,
        },
    };

    pub fn parse_windows_birth_filetime(birth: &str) -> Option<u64> {
        birth.strip_prefix("win:")?.parse().ok()
    }

    fn open_process(pid: u32) -> std::io::Result<Option<OwnedHandle>> {
        // SAFETY: OpenProcess uses a numeric PID and returns an owned handle.
        let handle = unsafe {
            OpenProcess(
                PROCESS_QUERY_LIMITED_INFORMATION | PROCESS_SYNCHRONIZE,
                0,
                pid,
            )
        };
        if handle.is_null() {
            let error = std::io::Error::last_os_error();
            if error.raw_os_error().is_some_and(|code| {
                code == ERROR_INVALID_PARAMETER as i32 || code == ERROR_NOT_FOUND as i32
            }) {
                return Ok(None);
            }
            return Err(error);
        }
        // SAFETY: handle is a newly opened, valid process handle.
        Ok(Some(unsafe { OwnedHandle::from_raw_handle(handle as _) }))
    }

    fn birth(handle: &OwnedHandle) -> Result<u64> {
        let mut creation = FILETIME {
            dwLowDateTime: 0,
            dwHighDateTime: 0,
        };
        let mut exit = creation;
        let mut kernel = creation;
        let mut user = creation;
        // SAFETY: the process handle and output pointers remain valid throughout the call.
        anyhow::ensure!(
            unsafe {
                GetProcessTimes(
                    handle.as_raw_handle() as _,
                    &mut creation,
                    &mut exit,
                    &mut kernel,
                    &mut user,
                )
            } != 0,
            "get process creation time: {}",
            std::io::Error::last_os_error()
        );
        Ok(((creation.dwHighDateTime as u64) << 32) | creation.dwLowDateTime as u64)
    }

    fn wait(handle: &OwnedHandle, timeout: Duration) -> Result<bool> {
        let millis = u32::try_from(timeout.as_millis())
            .unwrap_or(u32::MAX - 1)
            .min(u32::MAX - 1);
        // SAFETY: the owned process handle has synchronize access.
        match unsafe { WaitForSingleObject(handle.as_raw_handle() as _, millis) } {
            WAIT_OBJECT_0 => Ok(true),
            WAIT_TIMEOUT => Ok(false),
            _ => Err(std::io::Error::last_os_error()).context("wait for process exit"),
        }
    }

    pub fn wait_for_process_exit_by_birth(
        pid: u32,
        process_birth: &str,
        timeout: Duration,
    ) -> Result<()> {
        let expected = parse_windows_birth_filetime(process_birth)
            .context("invalid Windows process birth identity")?;
        let Some(process) = open_process(pid).with_context(|| format!("open process {pid}"))?
        else {
            return Ok(());
        };
        if birth(&process)? != expected {
            return Ok(());
        }
        if !wait(&process, timeout)? {
            bail!("process {pid} did not exit before teardown deadline");
        }
        Ok(())
    }
}
#[cfg(windows)]
pub use windows_teardown::wait_for_process_exit_by_birth;

/// How long a bounded command's output may keep arriving after its leader
/// exits. A backgrounded descendant that inherited the pipes would otherwise
/// hold a finished command until the whole-command timeout. The same bound as
/// Codex's `IO_DRAIN_TIMEOUT_MS`. The owned process group is terminated after.
const IO_DRAIN_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(2);

/// Capture a finite command without an application-imposed deadline or size
/// limit. Cancellation kills its process group; output pipes drain concurrently.
pub async fn capture(command: &mut tokio::process::Command) -> Result<Output> {
    use tokio::io::AsyncReadExt;
    command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    #[cfg(windows)]
    command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP);
    let mut child = spawn_async_child(command).context("start captured subprocess")?;
    #[cfg(windows)]
    let _job = OwnedJob::attach_child(&child)?;
    let _group = ProcessGroupGuard::new(child.id());
    let mut stdout = child.stdout.take().context("missing captured stdout")?;
    let mut stderr = child.stderr.take().context("missing captured stderr")?;
    let mut out = Vec::new();
    let mut err = Vec::new();
    let (status, _, _) = tokio::try_join!(
        child.wait(),
        stdout.read_to_end(&mut out),
        stderr.read_to_end(&mut err)
    )
    .context("capture subprocess output")?;
    Ok(Output {
        status,
        stdout: out,
        stderr: err,
    })
}

/// [`capture`] for a child that reads `input` on stdin. The input is written
/// while stdout and stderr drain, so a child that answers before it has read
/// everything cannot deadlock against a full pipe. Stdin is closed once the
/// input is written (or the child stops reading it) so the child sees EOF.
/// There is no deadline or size limit; dropping the future terminates the
/// child's process group.
pub async fn capture_with_input(
    command: &mut tokio::process::Command,
    input: &[u8],
) -> Result<Output> {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    #[cfg(windows)]
    command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP);
    let mut child = spawn_async_child(command).context("start captured subprocess")?;
    #[cfg(windows)]
    let _job = OwnedJob::attach_child(&child)?;
    let _group = ProcessGroupGuard::new(child.id());
    let mut stdin = child.stdin.take().context("missing captured stdin")?;
    let mut stdout = child.stdout.take().context("missing captured stdout")?;
    let mut stderr = child.stderr.take().context("missing captured stderr")?;
    let mut out = Vec::new();
    let mut err = Vec::new();
    let (status, (), _, _) = tokio::try_join!(
        async { child.wait().await.context("wait for captured subprocess") },
        async move {
            // A child that exits or closes stdin early is not a write failure.
            let written = match stdin.write_all(input).await {
                Ok(()) => Ok(()),
                Err(error) => ignore_broken_pipe(error),
            };
            // Dropping the pipe is what sends EOF; `shutdown` does not close it.
            drop(stdin);
            written.context("write captured subprocess stdin")
        },
        async {
            stdout
                .read_to_end(&mut out)
                .await
                .context("read captured stdout")
        },
        async {
            stderr
                .read_to_end(&mut err)
                .await
                .context("read captured stderr")
        }
    )?;
    Ok(Output {
        status,
        stdout: out,
        stderr: err,
    })
}

fn ignore_broken_pipe(error: std::io::Error) -> std::io::Result<()> {
    if error.kind() == std::io::ErrorKind::BrokenPipe {
        Ok(())
    } else {
        Err(error)
    }
}

/// Capture stdout in an unnamed file. Inbox Win32 OpenSSH 9.5p2 can hang at
/// channel EOF in `chan_shutdown_write` while closing a piped stdout handle
/// (PowerShell/Win32-OpenSSH#1748 and #2305). A regular file avoids
/// `FILE_TYPE_PIPE` and leaves no file behind.
pub async fn capture_with_stdout_file(command: &mut tokio::process::Command) -> Result<Output> {
    use std::io::{Read, Seek};
    use tokio::io::AsyncReadExt;

    let mut stdout_file = tempfile::tempfile().context("create subprocess stdout file")?;
    let stdout_writer = stdout_file
        .try_clone()
        .context("clone subprocess stdout file")?;
    command
        .stdin(Stdio::null())
        .stdout(Stdio::from(stdout_writer))
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    #[cfg(windows)]
    command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP);
    let child = spawn_async_child(command);
    // The command retains its copy of the handle after spawning.
    command.stdout(Stdio::piped());
    let mut child = child.context("start captured subprocess")?;
    #[cfg(windows)]
    let _job = OwnedJob::attach_child(&child)?;
    let _group = ProcessGroupGuard::new(child.id());
    let mut stderr = child.stderr.take().context("missing captured stderr")?;
    let mut err = Vec::new();
    let (status, _) = tokio::try_join!(child.wait(), stderr.read_to_end(&mut err))
        .context("capture subprocess stderr and exit status")?;
    let out = crate::runtime::spawn_blocking(move || -> std::io::Result<Vec<u8>> {
        stdout_file.rewind()?;
        let mut out = Vec::new();
        stdout_file.read_to_end(&mut out)?;
        Ok(out)
    })
    .await
    .context("subprocess stdout read task failed")?
    .context("read subprocess stdout file")?;
    Ok(Output {
        status,
        stdout: out,
        stderr: err,
    })
}

/// Forward output while the child runs, spooling redirected stdout to an
/// unnamed file to avoid the Win32 OpenSSH stdout pipe hang.
pub async fn run_forwarded_with_optional_stdout_file(
    command: &mut tokio::process::Command,
    inherit_stdout: bool,
    inherit_stderr: bool,
) -> Result<ExitStatus> {
    use std::io::{self, Seek};
    use tokio::io::AsyncReadExt;

    let stdout_file;
    let stdout = if inherit_stdout {
        stdout_file = None;
        Stdio::inherit()
    } else {
        let file = tempfile::tempfile().context("create subprocess stdout file")?;
        let writer = file.try_clone().context("clone subprocess stdout file")?;
        stdout_file = Some(file);
        Stdio::from(writer)
    };
    let stderr = if inherit_stderr {
        Stdio::inherit()
    } else {
        Stdio::piped()
    };
    command
        .stdin(Stdio::null())
        .stdout(stdout)
        .stderr(stderr)
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    #[cfg(windows)]
    command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP);
    let child = spawn_async_child(command);
    // Release the command's copy of the file handle even if spawning failed.
    command.stdout(Stdio::null());
    let mut child = child.context("start forwarded subprocess")?;
    #[cfg(windows)]
    let _job = OwnedJob::attach_child(&child)?;
    let _group = ProcessGroupGuard::new(child.id());
    let stderr = child.stderr.take();

    let wait = async { child.wait().await.context("wait for forwarded subprocess") };
    let forward_stderr = async {
        if let Some(mut stderr) = stderr {
            let mut buffer = [0; 8192];
            loop {
                let count = stderr
                    .read(&mut buffer)
                    .await
                    .context("read subprocess stderr")?;
                if count == 0 {
                    break;
                }
                let chunk = buffer[..count].to_vec();
                crate::runtime::spawn_blocking(move || -> io::Result<()> {
                    let mut out = io::stderr().lock();
                    out.write_all(&chunk)?;
                    out.flush()
                })
                .await
                .context("subprocess stderr forwarding task failed")?
                .context("forward subprocess stderr")?;
            }
        }
        Ok::<(), anyhow::Error>(())
    };
    let (status, ()) = tokio::try_join!(wait, forward_stderr)?;

    if let Some(mut file) = stdout_file {
        crate::runtime::spawn_blocking(move || -> io::Result<()> {
            file.rewind()?;
            let mut out = io::stdout().lock();
            io::copy(&mut file, &mut out)?;
            out.flush()
        })
        .await
        .context("subprocess stdout forwarding task failed")?
        .context("forward subprocess stdout")?;
    }
    Ok(status)
}

/// Stream combined output straight to a log without a deadline or pipe buffers.
/// Dropping the future kills the process group, including package-manager children.
pub async fn run_to_file_async(
    command: &mut tokio::process::Command,
    output: std::fs::File,
) -> Result<ExitStatus> {
    command
        .stdin(Stdio::null())
        .stderr(Stdio::from(
            output.try_clone().context("clone subprocess log")?,
        ))
        .stdout(Stdio::from(output))
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    #[cfg(windows)]
    command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP);
    let mut child = spawn_async_child(command).context("start logged subprocess")?;
    #[cfg(windows)]
    let _job = OwnedJob::attach_child(&child)?;
    let _group = ProcessGroupGuard::new(child.id());
    child.wait().await.context("wait for logged subprocess")
}

/// Capture a process with byte/time bounds, draining both pipes concurrently.
/// Kill its process group before returning on overflow, timeout, or cancellation.
pub async fn run_bounded(
    command: &mut tokio::process::Command,
    max_bytes: usize,
    timeout: std::time::Duration,
) -> Result<Output> {
    run_bounded_observed(command, max_bytes, timeout, |_| {}).await
}

/// [`run_bounded`] that tells `spawned` the child's process ID as soon as it
/// exists, before anything is read from it. A caller that must know which
/// processes it started (to tell them from the work it observes) records the ID
/// there.
pub async fn run_bounded_observed(
    command: &mut tokio::process::Command,
    max_bytes: usize,
    timeout: std::time::Duration,
    spawned: impl FnOnce(Option<u32>),
) -> Result<Output> {
    use tokio::io::AsyncReadExt;
    let cancellation = preparation_cancellation();
    if cancellation.is_cancelled() {
        return Err(PreparationCancelled.into());
    }
    command
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    let mut child = spawn_async_child(command).context("start bounded subprocess")?;
    spawned(child.id());
    #[cfg(windows)]
    let job = OwnedJob::attach_child(&child)?;
    let group = ProcessGroupGuard::new(child.id());
    // Bytes go to buffers owned here, so output read while draining survives
    // the reader being dropped at the drain deadline.
    async fn read(
        mut pipe: impl tokio::io::AsyncRead + Unpin,
        bytes: &mut Vec<u8>,
        max: usize,
    ) -> Result<()> {
        let mut chunk = [0_u8; 8192];
        loop {
            let count = pipe.read(&mut chunk).await?;
            if count == 0 {
                return Ok(());
            }
            bytes.extend_from_slice(&chunk[..count]);
            anyhow::ensure!(bytes.len() <= max, "subprocess output exceeds {max} bytes");
        }
    }
    let stdout = child.stdout.take().context("missing subprocess stdout")?;
    let stderr = child.stderr.take().context("missing subprocess stderr")?;
    let (mut stdout_bytes, mut stderr_bytes) = (Vec::new(), Vec::new());
    let work = tokio::time::timeout(timeout, async {
        // Owning the pipes here closes our ends when the readers are dropped.
        let mut readers = std::pin::pin!(async {
            tokio::try_join!(
                read(stdout, &mut stdout_bytes, max_bytes),
                read(stderr, &mut stderr_bytes, max_bytes)
            )
            .map(|_| ())
        });
        let status = tokio::select! {
            done = &mut readers => {
                done?;
                child.wait().await?
            }
            status = child.wait() => {
                // The command completes when its leader exits. A descendant
                // that keeps the pipes open only gets the drain bound.
                let status = status?;
                if let Ok(done) = tokio::time::timeout(IO_DRAIN_TIMEOUT, &mut readers).await {
                    done?;
                }
                status
            }
        };
        Ok::<_, anyhow::Error>(status)
    });
    let result = tokio::select! {
        result = work => result,
        _ = cancellation.cancelled() => Ok(Err(anyhow::Error::from(PreparationCancelled))),
    };
    let result = result.map(|status| {
        status.map(|status| Output {
            status,
            stdout: std::mem::take(&mut stdout_bytes),
            stderr: std::mem::take(&mut stderr_bytes),
        })
    });
    match result {
        Ok(Ok(output)) => {
            // Completed pipes do not authorize a background descendant to
            // keep running after this bounded command releases ownership.
            drop(group);
            Ok(output)
        }
        outcome => {
            drop(group);
            #[cfg(windows)]
            drop(job);
            if let Err(error) = child.start_kill() {
                tracing::debug!(%error, "bounded subprocess already exited during termination");
            }
            // The operation deadline stops execution, not cleanup ownership.
            // Callers may remove working files as soon as this returns.
            child
                .wait()
                .await
                .context("reap terminated bounded subprocess")?;
            match outcome {
                Ok(Err(error)) => Err(error),
                _ => anyhow::bail!("subprocess timed out"),
            }
        }
    }
}

/// Capture a process with byte and time bounds while writing its complete
/// stdin concurrently. This preserves path arguments on the platform's native
/// `Command` API and avoids filling either output pipe while a child is still
/// consuming a large input.
pub async fn run_bounded_with_input(
    command: &mut tokio::process::Command,
    input: &[u8],
    max_bytes: usize,
    timeout: std::time::Duration,
) -> Result<Output> {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    let mut child = spawn_async_child(command).context("start bounded subprocess")?;
    let group = ProcessGroupGuard::new(child.id());

    async fn read(
        mut pipe: impl tokio::io::AsyncRead + Unpin,
        bytes: &mut Vec<u8>,
        max: usize,
    ) -> Result<()> {
        let mut chunk = [0_u8; 8192];
        loop {
            let count = pipe.read(&mut chunk).await?;
            if count == 0 {
                return Ok(());
            }
            bytes.extend_from_slice(&chunk[..count]);
            anyhow::ensure!(bytes.len() <= max, "subprocess output exceeds {max} bytes");
        }
    }
    async fn write_input(mut pipe: impl tokio::io::AsyncWrite + Unpin, input: &[u8]) -> Result<()> {
        match pipe.write_all(input).await {
            Ok(()) => Ok(()),
            Err(error) if error.kind() == std::io::ErrorKind::BrokenPipe => Ok(()),
            Err(error) => Err(error.into()),
        }
    }

    let stdin = child.stdin.take().context("missing subprocess stdin")?;
    let stdout = child.stdout.take().context("missing subprocess stdout")?;
    let stderr = child.stderr.take().context("missing subprocess stderr")?;
    let (mut stdout_bytes, mut stderr_bytes) = (Vec::new(), Vec::new());
    let result = tokio::time::timeout(timeout, async {
        let (status, (), ()) = tokio::try_join!(
            async { child.wait().await.map_err(anyhow::Error::from) },
            write_input(stdin, input),
            async {
                tokio::try_join!(
                    read(stdout, &mut stdout_bytes, max_bytes),
                    read(stderr, &mut stderr_bytes, max_bytes)
                )
                .map(|_| ())
            }
        )?;
        Ok::<_, anyhow::Error>(status)
    })
    .await;
    match result {
        Ok(Ok(status)) => {
            drop(group);
            Ok(Output {
                status,
                stdout: stdout_bytes,
                stderr: stderr_bytes,
            })
        }
        outcome => {
            drop(group);
            if let Err(error) = child.start_kill() {
                tracing::debug!(%error, "bounded subprocess already exited during termination");
            }
            child
                .wait()
                .await
                .context("reap terminated bounded subprocess")?;
            match outcome {
                Ok(Err(error)) => Err(error),
                _ => anyhow::bail!("subprocess timed out"),
            }
        }
    }
}

/// Launch a long-lived background process with no inherited terminal streams.
///
/// The process is genuinely detached: on Unix it is a grandchild reparented to
/// init, not a child of the caller. A double fork is the right shape here
/// rather than a background reaper thread, because the caller
/// (`connect_or_start_holding` in `mj-cli`) starts a daemon that outlives the
/// spawner. It uses the PID for liveness checks and confirms readiness over IPC.
/// A reaper thread would make the spawner hold a `Child` for the whole life of a process
/// it explicitly wanted to detach from, and would pin that process's
/// process-table entry under a long-lived spawner until it exits; init reaps a
/// grandchild straight away.
///
/// The returned PID is the real process rather than the intermediate, so
/// callers can still signal or probe it, and that process still leads its own
/// process group, so group termination works exactly as before.
/// On Unix, Rust's close-on-exec status channel reports exec errors from the
/// grandchild before this returns. This is not an application-readiness barrier:
/// Linux can still be updating `/proc/<pid>/comm` after closing that channel.
pub fn spawn_detached(command: &mut Command, log_path: &Path) -> Result<u32> {
    if let Some(parent) = log_path.parent() {
        std::fs::create_dir_all(parent).with_context(|| {
            format!("create detached process log directory {}", parent.display())
        })?;
    }
    let mut options = std::fs::OpenOptions::new();
    options.create(true).append(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let log = options
        .open(log_path)
        .with_context(|| format!("open detached process log {}", log_path.display()))?;
    let stderr = log.try_clone().context("clone detached process log")?;
    command.stdin(Stdio::null()).stdout(log).stderr(stderr);

    #[cfg(unix)]
    {
        spawn_detached_unix(command)
    }
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt as _;
        use windows_sys::Win32::System::Threading::{CREATE_NEW_PROCESS_GROUP, CREATE_NO_WINDOW};
        disinherit_standard_handles();
        // A hidden console and a process group of its own, as `setsid` gives
        // a Unix child its own session: Ctrl-C in the launcher's terminal and
        // closing it do not reach the child, and the console programs it runs
        // open no window.
        command.creation_flags(CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP);
        // Windows has no zombie state: dropping the handle releases it while
        // the process keeps running.
        let child = spawn_child(command).context("spawn detached child process")?;
        Ok(child.id())
    }
}

/// Start `command` detached from this process, its job and its console, with
/// stdin on `NUL` and stdout and stderr appended to `log_path`.
///
/// The child inherits exactly those two handles
/// (`PROC_THREAD_ATTRIBUTE_HANDLE_LIST`) and nothing else this process holds.
/// A launcher run by an SSH server holds inheritable duplicates of the
/// session's pipes, and a child that inherited one would keep the SSH session
/// open for as long as it lives. `Command` cannot express a handle list, so the
/// process is created here; only the program, arguments, working directory and
/// environment changes of `command` are used.
#[cfg(windows)]
pub fn spawn_detached_worker_windows(command: &mut Command, log_path: &Path) -> Result<u32> {
    use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
    use windows_sys::Win32::{
        Foundation::{
            ERROR_ACCESS_DENIED, GENERIC_READ, HANDLE, HANDLE_FLAG_INHERIT, SetHandleInformation,
        },
        Security::SECURITY_ATTRIBUTES,
        Storage::FileSystem::{CreateFileW, FILE_SHARE_READ, FILE_SHARE_WRITE, OPEN_EXISTING},
        System::Threading::{
            CREATE_BREAKAWAY_FROM_JOB, CREATE_NEW_PROCESS_GROUP, CREATE_NO_WINDOW,
            CREATE_UNICODE_ENVIRONMENT, CreateProcessW, EXTENDED_STARTUPINFO_PRESENT,
            PROC_THREAD_ATTRIBUTE_HANDLE_LIST, PROCESS_INFORMATION, STARTF_USESTDHANDLES,
            STARTUPINFOEXW, UpdateProcThreadAttribute,
        },
    };

    if let Some(parent) = log_path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let log = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(log_path)?;
    // SAFETY: the handle is the open log file this function owns.
    if unsafe {
        SetHandleInformation(
            log.as_raw_handle() as HANDLE,
            HANDLE_FLAG_INHERIT,
            HANDLE_FLAG_INHERIT,
        )
    } == 0
    {
        return Err(std::io::Error::last_os_error()).context("make the worker log inheritable");
    }
    let nul_name = wide("NUL");
    let inheritable = SECURITY_ATTRIBUTES {
        nLength: std::mem::size_of::<SECURITY_ATTRIBUTES>() as u32,
        lpSecurityDescriptor: std::ptr::null_mut(),
        bInheritHandle: 1,
    };
    // SAFETY: the name is NUL-terminated and the attributes outlive the call.
    let nul = unsafe {
        CreateFileW(
            nul_name.as_ptr(),
            GENERIC_READ,
            FILE_SHARE_READ | FILE_SHARE_WRITE,
            &inheritable,
            OPEN_EXISTING,
            0,
            std::ptr::null_mut(),
        )
    };
    if nul as isize == -1 {
        return Err(std::io::Error::last_os_error()).context("open NUL for the worker");
    }
    // SAFETY: CreateFileW returned a new handle that nothing else owns.
    let nul = unsafe { OwnedHandle::from_raw_handle(nul as _) };

    let mut command_line = windows_command_line(command)?;
    let environment = windows_environment_block(command);
    let directory = command
        .get_current_dir()
        .map(|dir| wide_os(dir.as_os_str()));

    let mut handles: [HANDLE; 2] = [nul.as_raw_handle() as HANDLE, log.as_raw_handle() as HANDLE];
    let mut attributes = ProcThreadAttributeList::new(1)?;
    // SAFETY: `handles` outlives the process creation below, which is the only
    // use of the attribute list.
    if unsafe {
        UpdateProcThreadAttribute(
            attributes.0.as_mut_ptr().cast(),
            0,
            PROC_THREAD_ATTRIBUTE_HANDLE_LIST as usize,
            handles.as_mut_ptr().cast(),
            std::mem::size_of_val(&handles),
            std::ptr::null_mut(),
            std::ptr::null(),
        )
    } == 0
    {
        return Err(std::io::Error::last_os_error())
            .context("list the handles the worker inherits");
    }
    let mut startup: STARTUPINFOEXW = unsafe { std::mem::zeroed() };
    startup.StartupInfo.cb = std::mem::size_of::<STARTUPINFOEXW>() as u32;
    startup.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
    startup.StartupInfo.hStdInput = handles[0];
    startup.StartupInfo.hStdOutput = handles[1];
    startup.StartupInfo.hStdError = handles[1];
    startup.lpAttributeList = attributes.0.as_mut_ptr().cast();
    let mut flags = EXTENDED_STARTUPINFO_PRESENT
        | CREATE_NO_WINDOW
        | CREATE_NEW_PROCESS_GROUP
        | CREATE_BREAKAWAY_FROM_JOB;
    if environment.is_some() {
        flags |= CREATE_UNICODE_ENVIRONMENT;
    }
    let mut process: PROCESS_INFORMATION = unsafe { std::mem::zeroed() };
    // SAFETY: every pointer is valid for the call: the command line is a
    // mutable NUL-terminated buffer, and the environment block and directory
    // are NUL-terminated (or null).
    let created = unsafe {
        CreateProcessW(
            std::ptr::null(),
            command_line.as_mut_ptr(),
            std::ptr::null(),
            std::ptr::null(),
            1,
            flags,
            environment
                .as_ref()
                .map_or(std::ptr::null(), |block| block.as_ptr().cast()),
            directory
                .as_ref()
                .map_or(std::ptr::null(), |directory| directory.as_ptr()),
            &startup.StartupInfo,
            &mut process,
        )
    };
    if created == 0 {
        let error = std::io::Error::last_os_error();
        return if error.raw_os_error() == Some(ERROR_ACCESS_DENIED as i32) {
            Err(anyhow::anyhow!(
                "enclosing Windows Job Object does not allow CREATE_BREAKAWAY_FROM_JOB: {error}"
            ))
        } else {
            Err(error).context("spawn detached worker")
        };
    }
    // SAFETY: CreateProcessW returned both handles to this process.
    drop(unsafe { OwnedHandle::from_raw_handle(process.hProcess as _) });
    drop(unsafe { OwnedHandle::from_raw_handle(process.hThread as _) });
    Ok(process.dwProcessId)
}

/// Frees a `PROC_THREAD_ATTRIBUTE_LIST` when it goes out of scope.
#[cfg(windows)]
struct ProcThreadAttributeList(Vec<usize>);

#[cfg(windows)]
impl ProcThreadAttributeList {
    fn new(attributes: u32) -> Result<Self> {
        use windows_sys::Win32::System::Threading::InitializeProcThreadAttributeList;
        let mut size = 0usize;
        // SAFETY: a null list asks only for the required size.
        unsafe {
            InitializeProcThreadAttributeList(std::ptr::null_mut(), attributes, 0, &mut size)
        };
        anyhow::ensure!(size > 0, "Windows reported no attribute list size");
        let mut list = vec![0usize; size.div_ceil(std::mem::size_of::<usize>())];
        // SAFETY: the buffer holds at least `size` bytes, aligned to a pointer.
        if unsafe {
            InitializeProcThreadAttributeList(list.as_mut_ptr().cast(), attributes, 0, &mut size)
        } == 0
        {
            return Err(std::io::Error::last_os_error())
                .context("initialize the process attribute list");
        }
        Ok(Self(list))
    }
}

#[cfg(windows)]
impl Drop for ProcThreadAttributeList {
    fn drop(&mut self) {
        // SAFETY: the list was initialized in `new` and is deleted once.
        unsafe {
            windows_sys::Win32::System::Threading::DeleteProcThreadAttributeList(
                self.0.as_mut_ptr().cast(),
            )
        };
    }
}

#[cfg(windows)]
fn wide(text: &str) -> Vec<u16> {
    wide_os(std::ffi::OsStr::new(text))
}

/// `text` as NUL-terminated UTF-16.
#[cfg(windows)]
fn wide_os(text: &std::ffi::OsStr) -> Vec<u16> {
    use std::os::windows::ffi::OsStrExt;
    text.encode_wide().chain(std::iter::once(0)).collect()
}

/// The program and arguments of `command` as one NUL-terminated command line,
/// quoted so `CommandLineToArgvW` (and the MSVC runtime) read the arguments back.
#[cfg(windows)]
fn windows_command_line(command: &Command) -> Result<Vec<u16>> {
    use std::os::windows::ffi::{OsStrExt, OsStringExt};
    let mut line: Vec<u16> = Vec::new();
    for (index, argument) in std::iter::once(command.get_program())
        .chain(command.get_args())
        .enumerate()
    {
        let units: Vec<u16> = argument.encode_wide().collect();
        anyhow::ensure!(
            !units.contains(&0),
            "a command line argument contains a NUL: {:?}",
            std::ffi::OsString::from_wide(&units)
        );
        if index > 0 {
            line.push(u16::from(b' '));
        }
        let plain = !units.is_empty()
            && !units
                .iter()
                .any(|unit| matches!(*unit, 0x20 | 0x09 | 0x0A | 0x0B | 0x22));
        if plain {
            line.extend(units);
            continue;
        }
        line.push(u16::from(b'"'));
        let mut backslashes = 0usize;
        for unit in units {
            if unit == u16::from(b'\\') {
                backslashes += 1;
                continue;
            }
            if unit == u16::from(b'"') {
                // Backslashes before a quote are doubled, and the quote escaped.
                line.extend(std::iter::repeat_n(u16::from(b'\\'), backslashes * 2 + 1));
            } else {
                line.extend(std::iter::repeat_n(u16::from(b'\\'), backslashes));
            }
            backslashes = 0;
            line.push(unit);
        }
        // Backslashes before the closing quote are doubled.
        line.extend(std::iter::repeat_n(u16::from(b'\\'), backslashes * 2));
        line.push(u16::from(b'"'));
    }
    line.push(0);
    Ok(line)
}

/// The child's environment as a Unicode block, or `None` when `command` changes
/// nothing and the child inherits this process's.
#[cfg(windows)]
fn windows_environment_block(command: &Command) -> Option<Vec<u16>> {
    use std::os::windows::ffi::OsStrExt;
    // No change at all: the child inherits this process's environment.
    command.get_envs().next()?;
    // Names compare case-insensitively on Windows; the sorted order the block
    // requires follows from the map.
    let mut variables: std::collections::BTreeMap<
        String,
        (std::ffi::OsString, std::ffi::OsString),
    > = std::env::vars_os()
        .filter_map(|(name, value)| Some((name.to_str()?.to_ascii_uppercase(), (name, value))))
        .collect();
    for (name, value) in command.get_envs() {
        let key = name.to_string_lossy().to_ascii_uppercase();
        match value {
            Some(value) => {
                variables.insert(key, (name.to_owned(), value.to_owned()));
            }
            None => {
                variables.remove(&key);
            }
        }
    }
    let mut block: Vec<u16> = Vec::new();
    for (name, value) in variables.into_values() {
        block.extend(name.encode_wide());
        block.push(u16::from(b'='));
        block.extend(value.encode_wide());
        block.push(0);
    }
    block.push(0);
    if block.len() == 1 {
        block.push(0);
    }
    Some(block)
}

/// Keep this process's standard handles out of every child that is not
/// handed them explicitly. Windows passes a child every inheritable handle,
/// and of a Rust process's handles only the ones it inherited are
/// inheritable: Rust creates its own non-inheritable and gives each child
/// inheritable duplicates of exactly its stdio. A detached child that kept
/// the launcher's stdout pipe would hold it open for its whole life, so a
/// script reading `mj daemon restart` output would wait for the daemon to
/// exit. Children given these handles still get them, as duplicates.
#[cfg(windows)]
fn disinherit_standard_handles() {
    use windows_sys::Win32::Foundation::{
        HANDLE_FLAG_INHERIT, INVALID_HANDLE_VALUE, SetHandleInformation,
    };
    use windows_sys::Win32::System::Console::{
        GetStdHandle, STD_ERROR_HANDLE, STD_INPUT_HANDLE, STD_OUTPUT_HANDLE,
    };
    for id in [STD_INPUT_HANDLE, STD_OUTPUT_HANDLE, STD_ERROR_HANDLE] {
        // SAFETY: GetStdHandle takes no pointers, and SetHandleInformation
        // only clears a flag on a handle this process holds.
        unsafe {
            let handle = GetStdHandle(id);
            if !handle.is_null() && handle != INVALID_HANDLE_VALUE {
                SetHandleInformation(handle, HANDLE_FLAG_INHERIT, 0);
            }
        }
    }
}

/// Double-fork `command` and report the grandchild's PID.
///
/// The intermediate is an ordinary `Command` child that forks once more inside
/// `pre_exec`: the fork's parent (this process's direct child) reports the
/// grandchild's PID down a pipe and `_exit`s at once, while the fork's child
/// takes a session of its own and goes on to exec the real program. The
/// intermediate is waited for here, which returns immediately, so this process
/// has nothing left to reap and the grandchild is reparented to the nearest
/// child subreaper, or to init if there is none.
/// Both descendants inherit Rust's exec-status writer: the intermediate's exit
/// cannot produce EOF while the grandchild still holds it. `Command::spawn`
/// therefore waits for the grandchild's exec or receives its exec error.
///
/// Forking inside `pre_exec` rather than forking this process directly keeps
/// the fork out of a multi-threaded address space: only `fork`, `setsid`,
/// `fcntl` (or `close_range`), `write` and `_exit` run between the fork and
/// the exec, and all of those are async-signal-safe.
#[cfg(unix)]
fn spawn_detached_unix(command: &mut Command) -> Result<u32> {
    use std::io::Read;
    use std::os::fd::AsRawFd;
    use std::os::unix::process::CommandExt;

    let (mut reader, writer) = std::io::pipe().context("create detached spawn pid pipe")?;
    let report_fd = writer.as_raw_fd();

    // The intermediate leads a group of its own, so it never signals the
    // caller's group; the grandchild then takes a session, and with it a group,
    // of its own, which is the group callers terminate by the returned PID.
    command.process_group(0);

    // Computed before the fork: the loop fallback in the child must not
    // allocate or call anything that is not async-signal-safe.
    let descriptor_limit = inherited_descriptor_limit();

    // SAFETY: the closure runs between fork and exec in the child. It calls
    // only async-signal-safe functions and touches no state shared with
    // another thread.
    unsafe {
        // `report_fd` is still open in the child: fork does not honour
        // FD_CLOEXEC, only exec does.
        command.pre_exec(move || match libc::fork() {
            -1 => Err(std::io::Error::last_os_error()),
            0 => {
                // Grandchild: lead a new session, and so a new process group,
                // before carrying on to exec.
                if libc::setsid() == -1 {
                    return Err(std::io::Error::last_os_error());
                }
                // The long-lived process keeps nothing of its launcher beyond
                // the stdio set up above. A descriptor the launcher holds
                // without close-on-exec -- on macOS, a sibling thread's pipe
                // caught between `pipe()` and its `FD_CLOEXEC` call -- would
                // otherwise stay open for the daemon's whole life, and whoever
                // reads that pipe would never see EOF. Marking rather than
                // closing keeps the standard library's exec-error pipe working.
                mark_inherited_descriptors_cloexec(descriptor_limit);
                Ok(())
            }
            grandchild => {
                // Intermediate: report the real PID and leave at once. A short
                // or failed write surfaces as a read failure in the parent, so
                // no error is swallowed here.
                let pid = (grandchild as u32).to_ne_bytes();
                let mut written = 0;
                while written < pid.len() {
                    let count = libc::write(
                        report_fd,
                        pid.as_ptr().add(written).cast(),
                        pid.len() - written,
                    );
                    if count <= 0 {
                        break;
                    }
                    written += count as usize;
                }
                libc::_exit(0)
            }
        });
    }

    let spawned = spawn_child(command).context("spawn detached child process");
    // Close this process's write end, so the read below sees EOF instead of
    // blocking if the intermediate died without reporting a PID.
    drop(writer);
    let mut intermediate = spawned?;

    let mut pid_bytes = [0_u8; 4];
    let reported = reader.read_exact(&mut pid_bytes);
    let status = intermediate
        .wait()
        .context("wait for detached spawn intermediate")?;
    reported.context("read detached child pid from the spawn intermediate")?;
    if !status.success() {
        return Err(anyhow!(
            "detached spawn intermediate exited with {status}, so the child may not have started"
        ));
    }

    Ok(u32::from_ne_bytes(pid_bytes))
}

/// One past the highest descriptor this process can hold, for the last-resort
/// per-fd loop in [`mark_inherited_descriptors_cloexec`].
#[cfg(unix)]
fn inherited_descriptor_limit() -> libc::c_int {
    let mut limit = libc::rlimit {
        rlim_cur: 0,
        rlim_max: 0,
    };
    // SAFETY: `limit` is a valid, writable rlimit.
    let current = if unsafe { libc::getrlimit(libc::RLIMIT_NOFILE, &mut limit) } == 0
        && limit.rlim_cur != libc::RLIM_INFINITY
    {
        limit.rlim_cur as i64
    } else {
        // SAFETY: sysconf only reads a system constant.
        (unsafe { libc::sysconf(libc::_SC_OPEN_MAX) }) as i64
    };
    current.clamp(3, i64::from(libc::c_int::MAX)) as libc::c_int
}

/// Set `FD_CLOEXEC` on every descriptor from 3 upward. Runs between fork and
/// exec, so it uses only async-signal-safe calls.
///
/// The cost must follow the descriptors actually open, not the soft limit:
/// [`raise_open_file_limit`] lifts that limit to a million or more. The kernel
/// shortcut and the descriptor listing both qualify. Only a platform with
/// neither pays for the per-descriptor loop up to `limit`.
#[cfg(unix)]
fn mark_inherited_descriptors_cloexec(limit: libc::c_int) {
    #[cfg(target_os = "linux")]
    if mark_range_cloexec() {
        return;
    }
    if mark_listed_descriptors_cloexec() {
        return;
    }
    for fd in 3..limit {
        // SAFETY: F_SETFD on a closed descriptor fails with EBADF and changes
        // nothing; on an open one it only sets close-on-exec.
        unsafe {
            libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC);
        }
    }
}

/// Linux 5.11+ marks the whole range in one call. It is invoked as a raw
/// syscall so the glibc 2.28 build does not need the newer libc wrapper;
/// older kernels reject it.
#[cfg(target_os = "linux")]
fn mark_range_cloexec() -> bool {
    // SAFETY: close_range with CLOSE_RANGE_CLOEXEC only changes descriptor
    // flags.
    let marked = unsafe {
        libc::syscall(
            libc::SYS_close_range,
            3 as libc::c_uint,
            libc::c_uint::MAX,
            libc::CLOSE_RANGE_CLOEXEC,
        )
    };
    marked == 0
}

/// Mark the descriptors the kernel lists for this process, and only those.
/// Returns false when the listing was unavailable or incomplete, so the caller
/// must scan by number instead.
///
/// The listing is read from the forked child, which has one thread, so it is
/// the exact table the child inherited: a descriptor another thread of the
/// launcher opened before the fork is in it, and nothing can be opened
/// concurrently. Setting `FD_CLOEXEC` does not add or remove entries, so the
/// walk is stable. CPython's `_posixsubprocess` reads `/proc/self/fd` the same
/// way.
#[cfg(target_os = "linux")]
fn mark_listed_descriptors_cloexec() -> bool {
    // Room for many entries per call; the kernel returns what fits and the
    // loop asks again, so the size only sets the number of syscalls.
    #[repr(C, align(8))]
    struct DirentBuffer([u8; 4096]);
    // linux_dirent64: u64 d_ino, i64 d_off, u16 d_reclen, u8 d_type, name.
    const RECLEN_OFFSET: usize = 16;
    const NAME_OFFSET: usize = 19;

    // SAFETY: the path is a NUL-terminated literal; open has no other
    // requirement.
    let directory = unsafe {
        libc::open(
            c"/proc/self/fd".as_ptr(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        )
    };
    if directory < 0 {
        return false;
    }
    let mut buffer = DirentBuffer([0; 4096]);
    let mut complete = true;
    loop {
        // SAFETY: the buffer is writable for its whole length.
        let filled = unsafe {
            libc::syscall(
                libc::SYS_getdents64,
                directory,
                buffer.0.as_mut_ptr(),
                buffer.0.len(),
            )
        };
        if filled < 0 {
            complete = false;
            break;
        }
        if filled == 0 {
            break;
        }
        let filled = filled as usize;
        let mut offset = 0;
        while offset + NAME_OFFSET < filled {
            let reclen = usize::from(u16::from_ne_bytes([
                buffer.0[offset + RECLEN_OFFSET],
                buffer.0[offset + RECLEN_OFFSET + 1],
            ]));
            if reclen == 0 || offset + reclen > filled {
                complete = false;
                break;
            }
            // The name is a decimal descriptor number, or "." and "..".
            let mut fd: libc::c_int = 0;
            let mut digits = 0;
            let mut index = offset + NAME_OFFSET;
            while index < offset + reclen && buffer.0[index] != 0 {
                let byte = buffer.0[index];
                if !byte.is_ascii_digit() {
                    digits = 0;
                    break;
                }
                fd = fd
                    .saturating_mul(10)
                    .saturating_add(libc::c_int::from(byte - b'0'));
                digits += 1;
                index += 1;
            }
            if digits > 0 && fd >= 3 {
                // SAFETY: only sets close-on-exec on a descriptor this
                // process holds. It also reaches `directory`, which is
                // already close-on-exec.
                unsafe {
                    libc::fcntl(fd, libc::F_SETFD, libc::FD_CLOEXEC);
                }
            }
            offset += reclen;
        }
        if !complete {
            break;
        }
    }
    // SAFETY: `directory` is the descriptor opened above.
    unsafe {
        libc::close(directory);
    }
    complete
}

/// macOS has no listing in the filesystem that is safe to read after a fork:
/// `/dev/fd` needs `opendir`, which allocates. `proc_pidinfo(PROC_PIDLISTFDS)`
/// is a plain system call wrapper that fills a caller-supplied buffer, so it
/// is async-signal-safe in practice, and the kernel lists only open
/// descriptors. A table larger than the buffer returns a full buffer; that
/// cannot be told from an exact fit, so it reports incomplete and the caller
/// falls back to the bounded scan.
#[cfg(target_os = "macos")]
fn mark_listed_descriptors_cloexec() -> bool {
    const ENTRIES: usize = 4096;
    let mut entries = [libc::proc_fdinfo {
        proc_fd: 0,
        proc_fdtype: 0,
    }; ENTRIES];
    let capacity = std::mem::size_of_val(&entries) as libc::c_int;
    // SAFETY: `entries` is writable for `capacity` bytes; getpid is
    // async-signal-safe and names the forked child itself.
    let written = unsafe {
        libc::proc_pidinfo(
            libc::getpid(),
            libc::PROC_PIDLISTFDS,
            0,
            entries.as_mut_ptr().cast(),
            capacity,
        )
    };
    if written <= 0 || written >= capacity {
        return false;
    }
    let count = written as usize / std::mem::size_of::<libc::proc_fdinfo>();
    for entry in &entries[..count] {
        if entry.proc_fd >= 3 {
            // SAFETY: only sets close-on-exec on a descriptor this process
            // holds.
            unsafe {
                libc::fcntl(entry.proc_fd, libc::F_SETFD, libc::FD_CLOEXEC);
            }
        }
    }
    true
}

/// Other Unixes take the bounded scan.
#[cfg(all(unix, not(any(target_os = "linux", target_os = "macos"))))]
fn mark_listed_descriptors_cloexec() -> bool {
    false
}

/// Raise this process's soft open-file limit as far as the system allows, so
/// it and every child it starts (children inherit the limit) can hold many
/// descriptors. A launcher's soft limit is often 1024, which a process holding
/// a few descriptors per child exhausts at a few hundred children.
///
/// Call this first in every binary's `main`. A failure is reported on stderr
/// and otherwise ignored: the limit stays what it was and startup continues.
/// Logging is not up yet at the call sites, so this does not use `tracing`.
pub fn raise_open_file_limit() {
    if let Err(error) = raise_open_file_limit_impl() {
        eprintln!("warning: could not raise the open file limit: {error}");
    }
}

#[cfg(unix)]
fn raise_open_file_limit_impl() -> std::io::Result<()> {
    let mut limit = libc::rlimit {
        rlim_cur: 0,
        rlim_max: 0,
    };
    // SAFETY: `limit` is a valid, writable rlimit.
    if unsafe { libc::getrlimit(libc::RLIMIT_NOFILE, &mut limit) } != 0 {
        return Err(std::io::Error::last_os_error());
    }
    let target = open_file_limit_target(limit.rlim_max)?;
    if limit.rlim_cur >= target {
        return Ok(());
    }
    limit.rlim_cur = target;
    // SAFETY: `limit` is a valid rlimit; the hard limit is left unchanged.
    if unsafe { libc::setrlimit(libc::RLIMIT_NOFILE, &limit) } != 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(())
}

/// The soft limit to ask for given the hard limit. macOS reports an unlimited
/// hard limit but refuses a soft limit above `kern.maxfilesperproc`; Go's
/// runtime applies the same ceiling. Linux refuses anything above
/// `fs.nr_open`, which is what an unlimited hard limit really means there.
#[cfg(unix)]
fn open_file_limit_target(hard: libc::rlim_t) -> std::io::Result<libc::rlim_t> {
    #[cfg(target_os = "macos")]
    {
        let mut per_process: libc::c_int = 0;
        let mut size = std::mem::size_of::<libc::c_int>();
        // SAFETY: the name is NUL-terminated and the output is a c_int of the
        // size passed.
        let read = unsafe {
            libc::sysctlbyname(
                c"kern.maxfilesperproc".as_ptr(),
                (&mut per_process as *mut libc::c_int).cast(),
                &mut size,
                std::ptr::null_mut(),
                0,
            )
        };
        if read != 0 {
            return Err(std::io::Error::last_os_error());
        }
        Ok(hard.min(libc::rlim_t::try_from(per_process).unwrap_or(hard)))
    }
    #[cfg(not(target_os = "macos"))]
    {
        if hard != libc::RLIM_INFINITY {
            Ok(hard)
        } else if cfg!(target_os = "linux") {
            std::fs::read_to_string("/proc/sys/fs/nr_open")?
                .trim()
                .parse()
                .map_err(|error| std::io::Error::new(ErrorKind::InvalidData, error))
        } else {
            Ok(hard)
        }
    }
}

/// Windows has no descriptor limit to raise.
#[cfg(not(unix))]
fn raise_open_file_limit_impl() -> std::io::Result<()> {
    Ok(())
}

/// Run `command` with `input` written to its stdin, returning the captured
/// output.
///
/// Sets `command`'s stdin/stdout/stderr to piped, spawns it, writes `input`
/// to stdin from a separate thread (closing stdin when the write finishes or
/// fails), and drains stdout/stderr on the caller's thread via
/// `wait_with_output`. The writer thread is joined before returning, so a
/// write failure is never silently discarded -- except a broken pipe, which
/// just means the child exited (or closed stdin) before consuming all of
/// `input`; in that case the child's real exit status and stderr are more
/// useful to the caller than a generic I/O error, so the output is still
/// returned.
pub fn run_with_input(command: &mut Command, input: &[u8]) -> Result<Output> {
    run_with_input_stdio(command, input, Stdio::piped())
}

/// Run a child with stdin fed concurrently with stderr draining, writing
/// stdout directly to `output` without buffering it in memory. BrokenPipe on
/// stdin is handled the same way as [`run_with_input`].
pub fn run_with_input_to_file(
    command: &mut Command,
    input: &[u8],
    output: std::fs::File,
) -> Result<Output> {
    run_with_input_stdio(command, input, Stdio::from(output))
}

fn run_with_input_stdio(command: &mut Command, input: &[u8], stdout: Stdio) -> Result<Output> {
    command
        .stdin(Stdio::piped())
        .stdout(stdout)
        .stderr(Stdio::piped());
    let mut child = spawn_child(command).context("spawn child process")?;

    let mut stdin = child.stdin.take().context("child stdin is missing")?;
    let input = input.to_vec();
    let writer = std::thread::spawn(move || -> std::io::Result<()> {
        let result = stdin.write_all(&input);
        // Close stdin whether or not the write succeeded, so a child that is
        // blocked reading stdin (e.g. waiting for EOF) can proceed.
        drop(stdin);
        result
    });

    let output = child.wait_with_output().context("wait for child process")?;

    match writer.join() {
        Ok(Ok(())) => {}
        Ok(Err(error)) if error.kind() == ErrorKind::BrokenPipe => {
            // The child exited, or otherwise stopped reading, before we
            // finished writing. Report the child's actual status/stderr
            // instead of this expected write failure.
        }
        Ok(Err(error)) => return Err(error).context("write child process stdin"),
        Err(panic) => {
            return Err(anyhow!(
                "child process stdin writer thread panicked: {panic:?}"
            ));
        }
    }

    Ok(output)
}

#[cfg(unix)]
pub(crate) struct ForegroundGroup {
    tty: std::fs::File,
    previous: libc::pid_t,
}

#[cfg(unix)]
fn foreground_group(fd: std::os::fd::RawFd, group: libc::pid_t) -> std::io::Result<()> {
    // The root is temporarily behind the interactive helper. Block SIGTTOU
    // only around this ioctl, restoring this thread's mask before returning.
    unsafe {
        let mut blocked = std::mem::zeroed();
        let mut previous = std::mem::zeroed();
        libc::sigemptyset(&mut blocked);
        libc::sigaddset(&mut blocked, libc::SIGTTOU);
        let error = libc::pthread_sigmask(libc::SIG_BLOCK, &blocked, &mut previous);
        if error != 0 {
            return Err(std::io::Error::from_raw_os_error(error));
        }
        let result = libc::tcsetpgrp(fd, group);
        let error = std::io::Error::last_os_error();
        libc::pthread_sigmask(libc::SIG_SETMASK, &previous, std::ptr::null_mut());
        if result == 0 { Ok(()) } else { Err(error) }
    }
}

#[cfg(unix)]
impl ForegroundGroup {
    pub(crate) fn prepare(command: &mut std::process::Command) -> Result<Option<Self>> {
        use std::os::fd::AsRawFd;
        use std::os::unix::process::CommandExt;
        let tty = match std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open("/dev/tty")
        {
            Ok(tty) => tty,
            Err(error) if matches!(error.raw_os_error(), Some(libc::ENXIO | libc::ENODEV)) => {
                return Ok(None);
            }
            Err(error) => return Err(error).context("open login terminal"),
        };
        let fd = tty.as_raw_fd();
        let previous = unsafe { libc::tcgetpgrp(fd) };
        anyhow::ensure!(
            previous >= 0,
            "read login terminal foreground group: {}",
            std::io::Error::last_os_error()
        );
        // SAFETY: fd remains owned through spawn; the child only changes its
        // terminal group using async-signal-safe syscalls before exec.
        unsafe {
            command.pre_exec(move || foreground_group(fd, libc::getpgrp()));
        }
        Ok(Some(Self { tty, previous }))
    }
}
#[cfg(unix)]
impl Drop for ForegroundGroup {
    fn drop(&mut self) {
        use std::os::fd::AsRawFd;
        if let Err(error) = foreground_group(self.tty.as_raw_fd(), self.previous) {
            tracing::debug!(%error, "restore login terminal foreground group");
        }
    }
}

/// Capture an interactive answer while retaining cancellation ownership of
/// the command's group. Cancellation finishes cleanup before the caller returns.
pub async fn run_capturing_stdout_cancellable(
    command: &mut tokio::process::Command,
) -> Result<Output> {
    use tokio::io::AsyncReadExt;
    let cancellation = preparation_cancellation();
    if cancellation.is_cancelled() {
        return Err(PreparationCancelled.into());
    }
    command
        .stdin(Stdio::inherit())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit())
        .kill_on_drop(true);
    #[cfg(unix)]
    command.process_group(0);
    #[cfg(unix)]
    let _foreground = ForegroundGroup::prepare(command.as_std_mut())?;
    let mut child = spawn_async_child(command).context("spawn interactive command")?;
    #[cfg(windows)]
    let job = OwnedJob::attach_child(&child)?;
    let group = ProcessGroupGuard::new(child.id());
    let mut stdout = child.stdout.take().context("interactive stdout missing")?;
    let mut bytes = Vec::new();
    let result = tokio::select! {
        result = async {
            let (status, _) = tokio::try_join!(child.wait(), stdout.read_to_end(&mut bytes))?;
            Ok::<_, anyhow::Error>(status)
        } => result,
        _ = cancellation.cancelled() => Err(anyhow::Error::from(PreparationCancelled)),
    };
    drop(group);
    #[cfg(windows)]
    drop(job);
    if result.is_err() {
        child
            .start_kill()
            .context("terminate interactive command")?;
        child.wait().await.context("reap interactive command")?;
    }
    Ok(Output {
        status: result?,
        stdout: bytes,
        stderr: Vec::new(),
    })
}

/// Run a foreground child that talks to the terminal but whose stdout the
/// caller needs to read.
///
/// An interactive login prints its prompts and progress on stderr and its one
/// machine-readable answer on stdout. Inheriting stdin and stderr keeps the
/// prompts and any typed reply on the real terminal, while stdout is captured.
/// Only one pipe exists and this thread drains it, so there is no second
/// stream to deadlock against. Long-running callers must invoke this helper
/// from their supervised blocking-work facility.
pub fn run_capturing_stdout(command: &mut Command) -> Result<Output> {
    command
        .stdin(Stdio::inherit())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit());
    let child = spawn_child(command).context("spawn child process")?;
    child.wait_with_output().context("wait for child process")
}

/// Run a foreground child with no stdin and with its output inherited.
///
/// With no pipe to feed or drain, waiting synchronously cannot hit the pipe
/// deadlock that [`run_with_input`] prevents. Long-running callers must invoke
/// this helper from their supervised blocking-work facility.
pub fn run_inherited(command: &mut Command) -> Result<ExitStatus> {
    command
        .stdin(Stdio::null())
        .stdout(Stdio::inherit())
        .stderr(Stdio::inherit());
    spawn_child(command)?.wait().context("run child process")
}

/// Run a noninteractive child with stdout sent directly to a file. No payload
/// pipe or in-memory output buffer is created. Call from supervised blocking
/// work, whose process group owns cancellation of the child.
pub fn run_to_file(command: &mut Command, output: std::fs::File) -> Result<ExitStatus> {
    command
        .stdin(Stdio::null())
        .stdout(Stdio::from(output))
        .stderr(Stdio::inherit());
    spawn_child(command)?
        .wait()
        .context("run child process with file output")
}

/// Transfer the terminal to a foreground child, including its input. Used
/// for process replacement on platforms without exec; the caller must have
/// released its own terminal event reader before waiting here.
pub fn run_interactive(command: &mut Command) -> Result<ExitStatus> {
    command
        .stdin(Stdio::inherit())
        .stdout(Stdio::inherit())
        .stderr(Stdio::inherit());
    spawn_child(command)?
        .wait()
        .context("run interactive child process")
}

/// Send `signal` to the process group led by `pid`.
///
/// Every caller signals a group it created for its own child, and wants that
/// group gone. `ESRCH` means it already is, so it reports success rather than
/// a failure. Darwin excludes zombies while counting signalable members of a
/// group and returns `EPERM` once that count reaches zero, which for a group
/// we own likewise means only exiting descendants remain. Any other error is
/// a real teardown failure and is returned so the caller can report it.
#[cfg(unix)]
pub fn signal_process_group(pid: i32, signal: i32) -> std::io::Result<()> {
    // SAFETY: the negated pid targets only the process group this process
    // created for its own child.
    if unsafe { libc::kill(-pid, signal) } == 0 {
        return Ok(());
    }
    let error = std::io::Error::last_os_error();
    if group_signal_error_is_ignorable(&error) {
        return Ok(());
    }
    Err(error)
}

/// Signal a whole process group. Terminals reuse this so process-group
/// termination lives in one place. A group that is already gone counts as
/// success; anything else is reported rather than dropped.
#[cfg(unix)]
pub fn terminate_process_group(pid: i32, signal: i32) {
    if let Err(error) = signal_process_group(pid, signal) {
        tracing::warn!(pid, signal, %error, "could not signal process group");
    }
}

#[cfg(unix)]
fn group_signal_error_is_ignorable(error: &std::io::Error) -> bool {
    if error.raw_os_error() == Some(libc::ESRCH) {
        return true;
    }
    #[cfg(target_os = "macos")]
    if error.raw_os_error() == Some(libc::EPERM) {
        return true;
    }
    false
}

#[cfg(test)]
mod tests {

    #[cfg(target_os = "linux")]
    #[test]
    fn exit_watch_wakes_when_the_child_exits_and_not_before() {
        // The child stays alive until its stdin closes, so the first check
        // cannot race its exit.
        let mut child = Command::new("sh")
            .args(["-c", "read line"])
            .stdin(Stdio::piped())
            .spawn()
            .unwrap();
        let watch = ExitWatch::new(&child);
        if watch.pidfd.is_none() {
            // Kernel or seccomp without pidfd_open: the documented fallback
            // reports a possible exit on every check, so nothing to observe.
            drop(child.stdin.take());
            child.wait().unwrap();
            return;
        }
        assert!(
            !watch.wait(std::time::Duration::ZERO),
            "a running child must not look exited"
        );
        drop(child.stdin.take());
        let started = std::time::Instant::now();
        assert!(watch.wait(std::time::Duration::from_secs(10)));
        assert!(
            started.elapsed() < std::time::Duration::from_secs(5),
            "the wait must end at the exit, not at its timeout"
        );
        assert!(child.try_wait().unwrap().is_some());
    }
    #[cfg(unix)]
    #[tokio::test]
    async fn capture_drains_both_pipes_beyond_pipe_capacity() {
        let mut command = tokio::process::Command::new("python3");
        command.args([
            "-c",
            "import os; os.write(1, b'o'*262144); os.write(2, b'e'*262144)",
        ]);
        let output = super::capture(&mut command).await.unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, vec![b'o'; 262144]);
        assert_eq!(output.stderr, vec![b'e'; 262144]);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn capture_with_input_feeds_stdin_while_both_outputs_fill_their_pipes() {
        // The child fills stdout and stderr before it reads any input, so the
        // parent can only finish by draining output while it writes.
        let input = (0..512 * 1024)
            .map(|index| (index % 251) as u8)
            .collect::<Vec<_>>();
        let mut command = tokio::process::Command::new("python3");
        command.args([
            "-c",
            "import os, sys\n\
             os.write(1, b'o'*262144); os.write(2, b'e'*262144)\n\
             data = sys.stdin.buffer.read()\n\
             os.write(1, data)",
        ]);
        let output = super::capture_with_input(&mut command, &input)
            .await
            .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stderr, vec![b'e'; 262144]);
        assert_eq!(output.stdout.len(), 262144 + input.len());
        assert_eq!(&output.stdout[..262144], vec![b'o'; 262144].as_slice());
        assert_eq!(&output.stdout[262144..], input.as_slice());
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn capture_with_input_ignores_a_child_that_never_reads_stdin() {
        let input = vec![b'x'; 512 * 1024];
        let mut command = tokio::process::Command::new("sh");
        command.args(["-c", "echo done"]);
        let output = super::capture_with_input(&mut command, &input)
            .await
            .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, b"done\n");
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn capture_with_input_cancellation_kills_its_process_group() {
        let temp = tempfile::tempdir().unwrap();
        let pid_file = temp.path().join("pids");
        let child_pid_file = pid_file.clone();
        let command = crate::runtime::spawn(async move {
            let mut command = tokio::process::Command::new("sh");
            command
                .args([
                    "-c",
                    "sleep 60 & echo $$ $! > \"$1\"; cat >/dev/null; wait",
                    "capture-input-fixture",
                ])
                .arg(child_pid_file);
            super::capture_with_input(&mut command, &vec![b'x'; 1024]).await
        });
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            let pids: Vec<i32> = loop {
                if let Ok(body) = std::fs::read_to_string(&pid_file) {
                    let pids = body
                        .split_whitespace()
                        .filter_map(|pid| pid.parse().ok())
                        .collect::<Vec<i32>>();
                    if pids.len() == 2 {
                        break pids;
                    }
                }
                tokio::task::yield_now().await;
            };
            command.abort();
            assert!(command.await.unwrap_err().is_cancelled());
            for pid in pids {
                // An orphan in a PID namespace can stay a zombie for a while;
                // it is dead for this purpose.
                while matches!(detached_test_process_state(pid as u32), Some(state) if state != 'Z')
                {
                    tokio::task::yield_now().await;
                }
            }
        })
        .await
        .unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn forwarded_stderr_arrives_before_child_exit_and_spooled_stdout_is_replayed() {
        const STDERR_FILE: &str = "MJ_TEST_FORWARDED_STDERR_FILE";
        if let Some(path) = std::env::var_os(STDERR_FILE) {
            let mut command = tokio::process::Command::new("python3");
            command.args([
                "-c",
                r#"
import os, pathlib, sys, time

progress = b'a' * 131072 + b'b' * 131072
os.write(1, b'\n' + b'o' * 131072 + b'\n')
os.write(2, progress)
stderr_file = pathlib.Path(sys.argv[1])
deadline = time.monotonic() + 10
while stderr_file.stat().st_size < len(progress):
    if time.monotonic() >= deadline:
        sys.exit('stderr did not reach its destination while the child was alive')
    time.sleep(0.01)
sys.exit(23)
"#,
            ]);
            command.arg(path);
            let status = super::run_forwarded_with_optional_stdout_file(&mut command, false, false)
                .await
                .unwrap();
            assert_eq!(status.code(), Some(23));
            return;
        }

        let dir = tempfile::tempdir().unwrap();
        let stderr_file = dir.path().join("stderr");
        let mut launcher = tokio::process::Command::new("sh");
        launcher
            .args(["-c", r#"exec "$1" --exact "$2" --nocapture 2>"$MJ_TEST_FORWARDED_STDERR_FILE""#, "sh"])
            .arg(std::env::current_exe().unwrap())
            .arg("subprocess::tests::forwarded_stderr_arrives_before_child_exit_and_spooled_stdout_is_replayed")
            .env(STDERR_FILE, &stderr_file);
        let output = tokio::time::timeout(
            std::time::Duration::from_secs(20),
            super::capture(&mut launcher),
        )
        .await
        .expect("forwarded subprocess did not finish")
        .unwrap();
        let stderr = std::fs::read(stderr_file).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&stderr[stderr.len().saturating_sub(1024)..])
        );
        assert!(stderr == [vec![b'a'; 131072], vec![b'b'; 131072]].concat());
        let expected = vec![b'o'; 131072];
        assert!(
            output
                .stdout
                .split(|byte| *byte == b'\n')
                .any(|line| line == expected)
        );
    }

    #[cfg(any(unix, windows))]
    #[tokio::test]
    async fn capture_with_stdout_file_reads_large_output_and_exit_status() {
        #[cfg(unix)]
        let mut command = tokio::process::Command::new("python3");
        #[cfg(unix)]
        command.args([
            "-c",
            "import os, sys; os.write(1, b'o'*262144); os.write(2, b'e'*262144); sys.exit(23)",
        ]);
        #[cfg(windows)]
        let mut command = tokio::process::Command::new("powershell.exe");
        #[cfg(windows)]
        command.args([
            "-NoProfile",
            "-NonInteractive",
            "-Command",
            "[Console]::OpenStandardOutput().Write([Text.Encoding]::ASCII.GetBytes('o' * 262144), 0, 262144); \
             [Console]::OpenStandardError().Write([Text.Encoding]::ASCII.GetBytes('e' * 262144), 0, 262144); exit 23",
        ]);
        let output = super::capture_with_stdout_file(&mut command).await.unwrap();
        assert_eq!(output.status.code(), Some(23));
        assert_eq!(output.stdout, vec![b'o'; 262144]);
        assert_eq!(output.stderr, vec![b'e'; 262144]);
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn supervised_child_drains_large_stderr_and_reaps_on_cancel() {
        let mut command = tokio::process::Command::new("sh");
        command.args(["-c", "head -c 131072 /dev/zero >&2; sleep 60 & wait"]);
        let mut child = super::SupervisedChild::spawn(&mut command).unwrap();
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            while child.stderr().len() < 131072 {
                tokio::task::yield_now().await;
            }
            assert!(!child.terminate().await.unwrap().success());
            assert_eq!(child.stderr().len(), 131072);
        })
        .await
        .unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn logged_command_cancellation_kills_its_process_group() {
        let temp = tempfile::tempdir().unwrap();
        let pid_file = temp.path().join("pid");
        let log_path = temp.path().join("log");
        let output = std::fs::File::create(&log_path).unwrap();
        let child_pid_file = pid_file.clone();
        let command = crate::runtime::spawn(async move {
            let mut command = tokio::process::Command::new("sh");
            command.args(["-c", "head -c 131072 /dev/zero; echo diagnostics >&2; echo $$ > \"$1\"; sleep 60 & wait", "logged-fixture"])
                .arg(child_pid_file);
            super::run_to_file_async(&mut command, output).await
        });
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            let pid: i32 = loop {
                if let Ok(body) = std::fs::read_to_string(&pid_file)
                    && let Ok(pid) = body.trim().parse()
                {
                    break pid;
                }
                tokio::task::yield_now().await;
            };
            command.abort();
            assert!(command.await.unwrap_err().is_cancelled());
            while unsafe { libc::kill(pid, 0) } == 0 {
                tokio::task::yield_now().await;
            }
            let log = std::fs::read(&log_path).unwrap();
            assert!(log.len() > 131072);
            assert!(log.ends_with(b"diagnostics\n"));
        })
        .await
        .unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn supervised_child_drop_reaps_process_group() {
        let temp = tempfile::tempdir().unwrap();
        let pid_file = temp.path().join("pid");
        let mut command = tokio::process::Command::new("sh");
        command
            .args(["-c", "echo $$ > \"$1\"; sleep 60 & wait", "fixture"])
            .arg(&pid_file);
        let child = super::SupervisedChild::spawn(&mut command).unwrap();
        tokio::time::timeout(std::time::Duration::from_secs(10), async {
            while !pid_file.exists() {
                tokio::task::yield_now().await;
            }
            let pid: i32 = loop {
                if let Ok(pid) = std::fs::read_to_string(&pid_file).unwrap().trim().parse() {
                    break pid;
                }
                tokio::task::yield_now().await;
            };
            drop(child);
            while unsafe { libc::kill(pid, 0) } == 0 {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn supervised_pipe_child_streams_megabytes_both_ways_without_deadlock() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        let mut command = tokio::process::Command::new("sh");
        // Stderr output before and during echo would stall `cat` if it were not drained.
        command.args(["-c", "head -c 262144 /dev/zero >&2; exec cat"]);
        let mut child = super::SupervisedPipeChild::spawn(&mut command).unwrap();
        let mut stdin = child.take_stdin().unwrap();
        let mut stdout = child.take_stdout().unwrap();
        let payload: Vec<u8> = (0..3 * 1024 * 1024 + 17).map(|i| (i % 251) as u8).collect();
        let expected = payload.clone();
        tokio::time::timeout(std::time::Duration::from_secs(20), async {
            // Write everything before reading anything would deadlock; do both at once.
            let writer = tokio::spawn(async move {
                for chunk in payload.chunks(100_000) {
                    stdin.write_all(chunk).await.unwrap();
                }
                stdin.shutdown().await.unwrap();
            });
            let mut received = Vec::new();
            stdout.read_to_end(&mut received).await.unwrap();
            writer.await.unwrap();
            assert_eq!(received.len(), expected.len());
            assert!(received == expected);
            assert!(child.wait().await.unwrap().success());
            assert_eq!(child.stderr().len(), 262144);
            assert!(child.try_exited().is_some());
        })
        .await
        .unwrap();
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn supervised_pipe_child_terminate_and_drop_reap_process_group() {
        let temp = tempfile::tempdir().unwrap();
        for terminate in [true, false] {
            let pid_file = temp.path().join(format!("pid-{terminate}"));
            let mut command = tokio::process::Command::new("sh");
            command
                .args(["-c", "sleep 60 & echo $! > \"$1\"; wait", "fixture"])
                .arg(&pid_file);
            let mut child = super::SupervisedPipeChild::spawn(&mut command).unwrap();
            tokio::time::timeout(std::time::Duration::from_secs(10), async {
                let pid: i32 = loop {
                    if let Ok(body) = std::fs::read_to_string(&pid_file)
                        && let Ok(pid) = body.trim().parse()
                    {
                        break pid;
                    }
                    tokio::task::yield_now().await;
                };
                assert!(child.try_exited().is_none());
                if terminate {
                    assert!(!child.terminate().await.unwrap().success());
                } else {
                    drop(child);
                }
                while unsafe { libc::kill(pid, 0) } == 0 {
                    tokio::task::yield_now().await;
                }
            })
            .await
            .unwrap();
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn bounded_timeout_reaps_the_child_before_returning() {
        let temp = tempfile::tempdir().unwrap();
        let pid_file = temp.path().join("child.pid");
        let mut command = tokio::process::Command::new("sh");
        command
            .args(["-c", "echo $$ > \"$1\"; sleep 60 & wait", "reap-fixture"])
            .arg(&pid_file);
        let error =
            super::run_bounded(&mut command, 100_000, std::time::Duration::from_millis(200))
                .await
                .unwrap_err();
        assert!(error.to_string().contains("timed out"));
        let pid: i32 = std::fs::read_to_string(pid_file)
            .unwrap()
            .trim()
            .parse()
            .unwrap();
        let mut status = 0;
        assert_eq!(
            unsafe { libc::waitpid(pid, &mut status, libc::WNOHANG) },
            -1
        );
        assert_eq!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::ECHILD),
            "bounded subprocess must already be reaped"
        );
    }

    /// The leader's exit completes a bounded command; a descendant that keeps
    /// the pipes open is stopped after the drain instead of failing the
    /// command at its timeout.
    // Hard-won: c86b2123: A completed command stayed Running until a background descendant closed inherited pipes.
    #[cfg(target_os = "linux")]
    #[tokio::test]
    async fn bounded_capture_completes_at_leader_exit_when_a_descendant_holds_the_pipes() {
        use std::time::{Duration, Instant};
        let temp = tempfile::tempdir().unwrap();
        let pid_file = temp.path().join("descendant");
        let mut command = tokio::process::Command::new("sh");
        command
            .args(["-c", "sleep 300 & echo $! > \"$1\"; echo hi", "held-pipes"])
            .arg(&pid_file);
        let started = Instant::now();
        let output = super::run_bounded(&mut command, 100_000, Duration::from_secs(30))
            .await
            .unwrap();
        assert!(started.elapsed() < Duration::from_secs(5));
        assert_eq!(output.stdout, b"hi\n");
        let pid: i32 = std::fs::read_to_string(pid_file)
            .unwrap()
            .trim()
            .parse()
            .unwrap();
        let deadline = Instant::now() + Duration::from_secs(2);
        while !std::fs::read_to_string(format!("/proc/{pid}/stat"))
            .ok()
            .is_none_or(|state| {
                state
                    .rsplit_once(") ")
                    .is_some_and(|(_, fields)| fields.starts_with('Z'))
            })
        {
            if Instant::now() >= deadline {
                // SAFETY: cleans up this test's own fixture.
                unsafe { libc::kill(pid, libc::SIGKILL) };
                panic!("descendant {pid} survived the completed command");
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn bounded_capture_drains_large_pipes_and_stops_on_overflow_or_timeout() {
        use std::time::Duration;
        let mut command = tokio::process::Command::new("sh");
        command.args([
            "-c",
            "head -c 131072 /dev/zero; head -c 131072 /dev/zero >&2",
        ]);
        let output = super::run_bounded(&mut command, 200_000, Duration::from_secs(10))
            .await
            .unwrap();
        assert_eq!(output.stdout.len(), 131072);
        assert_eq!(output.stderr.len(), 131072);
        let mut command = tokio::process::Command::new("sh");
        command.args(["-c", "head -c 200000 /dev/zero; sleep 30"]);
        let error = super::run_bounded(&mut command, 100_000, Duration::from_secs(10))
            .await
            .unwrap_err();
        assert!(error.to_string().contains("exceeds"));
        let mut command = tokio::process::Command::new("sh");
        command.args(["-c", "sleep 30 & wait"]);
        let error = super::run_bounded(&mut command, 100_000, Duration::from_millis(100))
            .await
            .unwrap_err();
        assert!(error.to_string().contains("timed out"));
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn bounded_input_streams_more_than_one_pipe_buffer_concurrently() {
        use std::time::Duration;
        let input = vec![b'x'; 512 * 1024];
        let mut command = tokio::process::Command::new("sh");
        command.args(["-c", "cat"]);
        let output = super::run_bounded_with_input(
            &mut command,
            &input,
            600 * 1024,
            Duration::from_secs(10),
        )
        .await
        .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, input);
    }
    #[cfg(unix)]
    use super::*;

    // The capture helper moves its child into a separate group without
    // losing interactive terminal input to SIGTTIN.
    #[cfg(unix)]
    #[test]
    fn interactive_capture_keeps_terminal_input_in_its_owned_group() {
        use std::os::fd::{AsRawFd, FromRawFd};
        use std::os::unix::process::CommandExt;
        const CHILD: &str = "MJ_TEST_INTERACTIVE_CAPTURE_CHILD";
        if std::env::var_os(CHILD).is_some() {
            tokio::runtime::Runtime::new().unwrap().block_on(async {
                let mut command = tokio::process::Command::new("/bin/sh");
                command.args([
                    "-c",
                    r#"read -r answer; head -c 131072 /dev/zero; printf '%s' "$answer""#,
                ]);
                let result = super::run_capturing_stdout_cancellable(&mut command)
                    .await
                    .unwrap();
                assert!(result.status.success());
                assert_eq!(result.stdout.len(), 131072 + b"terminal-answer".len());
                assert!(result.stdout[..131072].iter().all(|byte| *byte == 0));
                assert!(result.stdout.ends_with(b"terminal-answer"));
            });
            return;
        }
        let mut master = -1;
        let mut slave = -1;
        // SAFETY: writable descriptors, default terminal mode and size.
        assert_eq!(
            unsafe {
                libc::openpty(
                    &mut master,
                    &mut slave,
                    std::ptr::null_mut(),
                    // macOS declares these `*mut`, Linux `*const`; a null
                    // `*mut` coerces to either.
                    std::ptr::null_mut(),
                    std::ptr::null_mut(),
                )
            },
            0
        );
        let mut master = unsafe { std::fs::File::from_raw_fd(master) };
        let slave = unsafe { std::fs::File::from_raw_fd(slave) };
        let master_fd = master.as_raw_fd();
        let mut command = std::process::Command::new(std::env::current_exe().unwrap());
        command
            .args([
                "--exact",
                "subprocess::tests::interactive_capture_keeps_terminal_input_in_its_owned_group",
                "--nocapture",
            ])
            .env(CHILD, "1")
            .stdin(slave)
            .stdout(Stdio::null())
            .stderr(Stdio::inherit());
        // SAFETY: only session/terminal syscalls between fork and exec. Close
        // the inherited master so only this parent controls terminal hangup.
        unsafe {
            command.pre_exec(move || {
                libc::close(master_fd);
                if libc::setsid() < 0 || libc::ioctl(0, libc::TIOCSCTTY as _, 0) < 0 {
                    return Err(std::io::Error::last_os_error());
                }
                Ok(())
            });
        }
        let mut child = command.spawn().unwrap();
        master.write_all(b"terminal-answer\n").unwrap();
        // Read the terminal's output (the echoed answer) as a real terminal
        // does. macOS makes an exiting session leader wait until its
        // terminal's output drains, so an unread master never lets the child
        // exit; the wait below would then hang.
        let exited = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let terminal = {
            let exited = exited.clone();
            let mut terminal = master.try_clone().unwrap();
            std::thread::spawn(move || {
                let mut buffer = [0_u8; 1024];
                while !exited.load(std::sync::atomic::Ordering::Acquire) {
                    let mut poll = libc::pollfd {
                        fd: terminal.as_raw_fd(),
                        events: libc::POLLIN,
                        revents: 0,
                    };
                    // SAFETY: one valid pollfd for a descriptor this thread owns.
                    match unsafe { libc::poll(&mut poll, 1, 50) } {
                        0 => continue,
                        ready if ready < 0 => {
                            let error = std::io::Error::last_os_error();
                            assert_eq!(
                                error.kind(),
                                std::io::ErrorKind::Interrupted,
                                "poll the terminal: {error}"
                            );
                            continue;
                        }
                        _ => {}
                    }
                    match std::io::Read::read(&mut terminal, &mut buffer) {
                        Ok(0) => return,
                        Ok(_) => {}
                        // Linux reports a terminal whose slave side closed as EIO.
                        Err(error) if error.raw_os_error() == Some(libc::EIO) => return,
                        Err(error) if error.kind() == std::io::ErrorKind::Interrupted => {}
                        Err(error) => panic!("read the terminal: {error}"),
                    }
                }
            })
        };
        let status = child.wait().unwrap();
        exited.store(true, std::sync::atomic::Ordering::Release);
        terminal.join().unwrap();
        assert!(status.success());
    }

    // Hard-won: 6dec78fe: A real large-repository resume deadlocked while stdin and stdout pipes were both full.
    #[cfg(unix)]
    #[test]
    fn run_with_input_completes_when_child_echoes_input_larger_than_pipe_buffer() {
        // `cat` echoes stdin to stdout; feeding it well past the typical 64KB
        // pipe buffer reproduces the old deadlock (parent blocked in
        // write_all while the child blocks writing stdout that nobody is
        // draining yet) unless stdin is fed concurrently with output drain.
        let input = vec![b'x'; 512 * 1024];
        let mut command = Command::new("sh");
        command.arg("-c").arg("cat");

        let output = run_with_input(&mut command, &input)
            .expect("run_with_input should not deadlock or fail");

        assert!(output.status.success());
        assert_eq!(output.stdout, input);
    }

    #[cfg(unix)]
    #[test]
    fn run_with_input_to_file_drains_stderr_while_feeding_stdin() {
        // Feed >64KB on stdin while the child writes >64KB to stderr before
        // reading stdin, ensuring stdin writes and stderr draining run
        // concurrently while stdout streams directly to the file.
        let input = vec![b'x'; 512 * 1024];
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("stdout");
        let file = std::fs::File::create(&path).unwrap();
        let mut command = Command::new("sh");
        command
            .arg("-c")
            .arg("dd if=/dev/zero bs=1024 count=128 2>/dev/null | tr '\\0' 'e' >&2; cat");

        let output = run_with_input_to_file(&mut command, &input, file)
            .expect("run with file stdout while draining stderr");

        assert!(output.status.success());
        assert!(output.stdout.is_empty());
        assert_eq!(output.stderr, vec![b'e'; 128 * 1024]);
        assert_eq!(std::fs::read(path).unwrap(), input);
    }

    #[cfg(unix)]
    #[test]
    fn run_with_input_reports_child_status_when_child_exits_before_reading_all_input() {
        // The child exits immediately without reading stdin, so the writer
        // thread hits a broken pipe partway through writing. That must not
        // surface as a generic write error; the caller should still see the
        // child's real exit status.
        let input = vec![b'x'; 512 * 1024];
        let mut command = Command::new("sh");
        command.arg("-c").arg("exit 3");

        let output = run_with_input(&mut command, &input)
            .expect("a broken pipe from an early exit must not be a hard error");

        assert_eq!(output.status.code(), Some(3));
    }

    #[cfg(unix)]
    #[test]
    fn run_capturing_stdout_collects_more_than_one_pipe_buffer() {
        // The child writes well past the 64KB pipe buffer, so a helper that
        // waited before draining would deadlock here.
        let mut command = Command::new("sh");
        command
            .arg("-c")
            .arg("dd if=/dev/zero bs=1024 count=512 2>/dev/null | tr '\\0' 'x'");

        let output = run_capturing_stdout(&mut command).expect("capture a large stdout");

        assert!(output.status.success());
        assert_eq!(output.stdout.len(), 512 * 1024);
    }

    // Hard-won: cd0af915: Dropped detached children stayed zombies and daemon probes treated them as alive.
    #[cfg(unix)]
    #[test]
    fn spawn_detached_leaves_no_zombie_under_a_spawner_that_keeps_running() {
        // This test process outlives the child, which is exactly the case that
        // used to leave a zombie: nothing reaped it, so its process-table entry
        // survived and every existence probe still called it alive.
        use std::time::{Duration, Instant};

        let log_dir = tempfile::tempdir().expect("create log directory");
        let mut command = Command::new("sh");
        command.arg("-c").arg("exit 0");
        let pid = spawn_detached(&mut command, &log_dir.path().join("child.log"))
            .expect("spawn_detached should start the child");

        // The reported PID is the real process, not the intermediate, and it is
        // not a child of this process, so init reaps it.
        let raw_pid = libc::pid_t::try_from(pid).expect("pid fits pid_t");
        let mut status = 0;
        // SAFETY: `status` is writable and WNOHANG never blocks; waiting on a
        // non-child fails with ECHILD without changing any process state.
        let waited = unsafe { libc::waitpid(raw_pid, &mut status, libc::WNOHANG) };
        assert_eq!(waited, -1, "the detached child must not be our own child");
        assert_eq!(
            std::io::Error::last_os_error().raw_os_error(),
            Some(libc::ECHILD)
        );

        // The grandchild can briefly be a zombie between exit and init's
        // wait. What matters is that its adoptive parent eventually reaps it.
        let deadline = Instant::now() + Duration::from_secs(10);
        loop {
            let state = detached_test_process_state(pid);
            if state.is_none() {
                break;
            }
            assert!(
                Instant::now() < deadline,
                "process {pid} never left the process table (last state: {state:?})"
            );
            std::thread::sleep(Duration::from_millis(20));
        }
    }

    /// The state letter from `/proc/<pid>/stat`, or `None` once the entry is
    /// gone. Other Unixes have no `/proc` in this shape, so there the poll ends
    /// as soon as `kill(pid, 0)` stops finding the process.
    #[cfg(unix)]
    fn detached_test_process_state(pid: u32) -> Option<char> {
        #[cfg(target_os = "linux")]
        {
            let stat = std::fs::read_to_string(format!("/proc/{pid}/stat")).ok()?;
            // The comm field can contain spaces and parentheses, so the state
            // letter is the first non-space character after the last ')'.
            let after_comm = stat.rsplit_once(')')?.1;
            after_comm.split_whitespace().next()?.chars().next()
        }
        #[cfg(not(target_os = "linux"))]
        {
            let raw_pid = libc::pid_t::try_from(pid).ok()?;
            // SAFETY: signal 0 is an existence probe that sends no signal.
            if unsafe { libc::kill(raw_pid, 0) } == 0 {
                Some('?')
            } else {
                None
            }
        }
    }

    // Hard-won: cd0af9150: Linux published the exec'd child's comm after spawn returned.
    #[cfg(target_os = "linux")]
    #[test]
    fn spawn_detached_reports_the_real_child_and_leaves_it_leading_its_own_group() {
        // Callers signal the returned PID's process group to tear the child
        // down, so the PID has to be the exec'd program rather than the
        // short-lived intermediate, and it has to lead that group.
        let log_dir = tempfile::tempdir().expect("create log directory");
        let executable = std::fs::canonicalize("/bin/sleep").expect("resolve sleep executable");
        let mut command = Command::new(&executable);
        command.arg("30");
        let pid = spawn_detached(&mut command, &log_dir.path().join("child.log"))
            .expect("spawn_detached should start the child");

        // Linux installs mm->exe_file before closing the exec-status channel,
        // but updates comm afterwards. Check the executable identity owned by
        // the new address space, not the independently published display name.
        let actual_executable = std::fs::read_link(format!("/proc/{pid}/exe"))
            .expect("the reported pid must name a live process");
        let group_guard = ProcessGroupGuard::new(Some(pid));
        assert_eq!(actual_executable, executable);

        let raw_pid = libc::pid_t::try_from(pid).expect("pid fits pid_t");
        // SAFETY: getpgid only reads the group of an existing process.
        let group = unsafe { libc::getpgid(raw_pid) };
        assert_eq!(group, raw_pid, "the child must lead its own process group");

        drop(group_guard);
    }

    #[cfg(unix)]
    #[test]
    fn spawn_detached_reports_exec_failure_from_the_grandchild() {
        let directory = tempfile::tempdir().expect("create log directory");
        let mut command = Command::new(directory.path().join("missing-executable"));
        let error = spawn_detached(&mut command, &directory.path().join("child.log"))
            .expect_err("the intermediate exiting must not hide the grandchild's exec failure");
        assert_eq!(
            error.downcast_ref::<std::io::Error>().unwrap().kind(),
            ErrorKind::NotFound
        );
    }

    // Hard-won: 99a5e469: An inherited macOS pipe descriptor prevented EOF and hung concurrent daemon upgrades.
    #[cfg(unix)]
    #[test]
    fn spawn_detached_child_keeps_no_descriptor_its_launcher_left_inheritable() {
        // A launcher can hold a descriptor without close-on-exec: on macOS a
        // sibling thread's pipe is briefly in that state. If the detached
        // child kept it, whoever reads that pipe would wait for EOF for the
        // child's whole life.
        use std::io::Read;
        use std::os::fd::AsRawFd;
        use std::time::Duration;

        let (mut reader, writer) = std::io::pipe().expect("create pipe");
        // SAFETY: clears FD_CLOEXEC on a descriptor this test owns.
        let cleared = unsafe { libc::fcntl(writer.as_raw_fd(), libc::F_SETFD, 0) };
        assert_eq!(cleared, 0, "clear FD_CLOEXEC on the write end");

        let log_dir = tempfile::tempdir().expect("create log directory");
        let mut command = Command::new("sleep");
        command.arg("30");
        let spawned = spawn_detached(&mut command, &log_dir.path().join("child.log"));
        drop(writer);
        let pid = spawned.expect("spawn_detached should start the child");

        let (sender, receiver) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let mut rest = Vec::new();
            let _ = sender.send(reader.read_to_end(&mut rest).map(|_| ()));
        });
        let outcome = receiver.recv_timeout(Duration::from_secs(10));

        let raw_pid = libc::pid_t::try_from(pid).expect("pid fits pid_t");
        signal_process_group(raw_pid, libc::SIGKILL).expect("terminate the detached child group");
        outcome
            .expect("the pipe must reach EOF while the detached child is still running")
            .expect("read the pipe to EOF");
    }

    // The descriptor listing is the cloexec path on a kernel without
    // close_range, and on macOS. Exercise a descriptor far above 1024 when
    // the hard limit permits it, and an ordinary descriptor otherwise. Run
    // in the pre-exec child, as it is for `spawn_detached`.
    #[cfg(any(target_os = "linux", target_os = "macos"))]
    #[test]
    fn descriptor_listing_marks_an_inherited_descriptor_cloexec() {
        use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
        use std::os::unix::process::CommandExt as _;

        raise_open_file_limit();
        let mut limit = libc::rlimit {
            rlim_cur: 0,
            rlim_max: 0,
        };
        // SAFETY: `limit` is a valid, writable rlimit.
        assert_eq!(
            unsafe { libc::getrlimit(libc::RLIMIT_NOFILE, &mut limit) },
            0
        );
        let minimum = if limit.rlim_cur > 5000 { 5000 } else { 3 };

        let file = std::fs::File::open("/dev/null").expect("open /dev/null");
        // SAFETY: F_DUPFD chooses an unused descriptor without FD_CLOEXEC,
        // so exec would keep it. It cannot overwrite another test's fd.
        let inherited = unsafe { libc::fcntl(file.as_raw_fd(), libc::F_DUPFD, minimum) };
        assert!(inherited >= minimum, "{}", std::io::Error::last_os_error());
        // SAFETY: this test owns the new descriptor returned above.
        let inherited = unsafe { OwnedFd::from_raw_fd(inherited) };
        let high = inherited.as_raw_fd();
        let mut command = Command::new("sh");
        command.arg("-c").arg(format!("! [ -e /dev/fd/{high} ]"));
        // SAFETY: the closure only calls async-signal-safe functions.
        unsafe {
            command.pre_exec(|| {
                if mark_listed_descriptors_cloexec() {
                    Ok(())
                } else {
                    Err(std::io::Error::other("descriptor listing unavailable"))
                }
            });
        }
        let status = command.status();
        assert!(
            status.expect("spawn sh").success(),
            "descriptor {high} leaked into the child"
        );
    }

    #[cfg(unix)]
    #[test]
    fn signalling_a_group_that_is_already_gone_succeeds() {
        // Cancelling a command whose child already exited is the common case;
        // it must not look like a teardown failure.
        use std::os::unix::process::CommandExt as _;

        let mut command = Command::new("sh");
        command.arg("-c").arg("exit 0");
        command.process_group(0);
        let mut child = command.spawn().expect("spawn short-lived child");
        let pid = child.id() as i32;
        child.wait().expect("reap short-lived child");

        signal_process_group(pid, libc::SIGKILL)
            .expect("signalling an already-exited process group must succeed");
    }

    #[cfg(unix)]
    #[test]
    fn signalling_a_live_group_reports_a_real_failure() {
        // An invalid signal number is a caller bug, not a group that already
        // exited, so it must surface instead of being swallowed.
        use std::os::unix::process::CommandExt as _;

        let mut command = Command::new("sleep");
        command.arg("30");
        command.process_group(0);
        let mut child = command.spawn().expect("spawn long-lived child");
        let pid = child.id() as i32;

        let error =
            signal_process_group(pid, 1234).expect_err("an invalid signal number must be reported");
        assert_eq!(error.raw_os_error(), Some(libc::EINVAL));

        signal_process_group(pid, libc::SIGKILL).expect("terminate the test child");
        child.wait().expect("reap long-lived child");
    }

    #[cfg(unix)]
    #[test]
    fn group_signal_error_only_ignores_a_gone_owned_group() {
        let missing = std::io::Error::from_raw_os_error(libc::ESRCH);
        assert!(group_signal_error_is_ignorable(&missing));

        let invalid = std::io::Error::from_raw_os_error(libc::EINVAL);
        assert!(!group_signal_error_is_ignorable(&invalid));

        let denied = std::io::Error::from_raw_os_error(libc::EPERM);
        #[cfg(target_os = "macos")]
        assert!(group_signal_error_is_ignorable(&denied));
        #[cfg(not(target_os = "macos"))]
        assert!(!group_signal_error_is_ignorable(&denied));
    }

    // Hard-won: #1235: A detached Windows daemon kept its launcher's stdout pipe, so capturing `mj daemon restart` output hung until the daemon exited.
    #[cfg(windows)]
    #[test]
    fn spawn_detached_child_keeps_no_standard_handle_of_its_launcher() {
        // This test binary is its own launcher: run with this variable, the
        // test detaches a long-lived child and exits, as `mj daemon restart`
        // does, while its stdout is a pipe the outer test reads.
        const LAUNCHER_LOG: &str = "MJ_TEST_DETACHED_LAUNCHER_LOG";
        if let Some(log) = std::env::var_os(LAUNCHER_LOG) {
            let mut child = std::process::Command::new("ping");
            child.args(["-n", "60", "127.0.0.1"]);
            let pid = super::spawn_detached(&mut child, std::path::Path::new(&log))
                .expect("detach the long-lived child");
            println!("detached={pid}");
            return;
        }
        use std::io::Read;
        use std::process::Stdio;
        use std::time::Duration;

        let log_dir = tempfile::tempdir().expect("create log directory");
        let mut launcher = std::process::Command::new(std::env::current_exe().unwrap());
        launcher
            .args([
                "--exact",
                "subprocess::tests::spawn_detached_child_keeps_no_standard_handle_of_its_launcher",
                "--nocapture",
            ])
            .env(LAUNCHER_LOG, log_dir.path().join("child.log"))
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::null());
        let mut launcher = launcher.spawn().expect("start the launcher");
        let mut stdout = launcher.stdout.take().expect("take the launcher's stdout");
        let (sender, receiver) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let mut output = String::new();
            let _ = sender.send(stdout.read_to_string(&mut output).map(|_| output));
        });
        // The detached child pings for about a minute; EOF must come first.
        let outcome = receiver.recv_timeout(Duration::from_secs(30));
        launcher.wait().expect("reap the launcher");
        let output = outcome
            .expect("the pipe must reach EOF while the detached child is still running")
            .expect("read the launcher's output");
        let pid = output
            .lines()
            .find_map(|line| line.strip_prefix("detached="))
            .unwrap_or_else(|| panic!("the launcher reports its child: {output}"));
        let mut stop = std::process::Command::new("taskkill");
        stop.args(["/PID", pid, "/F"]);
        super::run_with_input(&mut stop, b"").expect("stop the detached child");
    }

    #[cfg(windows)]
    mod windows_job_tests {
        use super::super::*;

        #[tokio::test]
        async fn terminating_job_waits_for_child_and_grandchild() {
            const ROLE: &str = "MJ_JOB_TREE_TEST_ROLE";
            const READY: &str = "MJ_JOB_TREE_TEST_READY";
            if let Ok(role) = std::env::var(ROLE) {
                if role == "child" {
                    let gate = std::path::PathBuf::from(std::env::var_os(READY).unwrap())
                        .with_extension("gate");
                    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
                    while !gate.exists() {
                        assert!(
                            std::time::Instant::now() < deadline,
                            "job assignment did not complete"
                        );
                        std::thread::sleep(std::time::Duration::from_millis(25));
                    }
                    let mut child = std::process::Command::new(std::env::current_exe().unwrap())
                    .args(["--exact", "subprocess::tests::windows_job_tests::terminating_job_waits_for_child_and_grandchild"])
                    .env(ROLE, "grandchild").spawn().unwrap();
                    std::fs::write(std::env::var_os(READY).unwrap(), child.id().to_string())
                        .unwrap();
                    child.wait().unwrap();
                }
                std::thread::sleep(std::time::Duration::from_secs(60));
                return;
            }
            let dir = tempfile::tempdir().unwrap();
            let ready = dir.path().join("ready");
            let mut command = tokio::process::Command::new(std::env::current_exe().unwrap());
            command
            .args([
                "--exact",
                "subprocess::tests::windows_job_tests::terminating_job_waits_for_child_and_grandchild",
            ])
            .env(ROLE, "child")
            .env(READY, &ready);
            let mut child = command.spawn().unwrap();
            let job = OwnedJob::attach_child(&child).unwrap();
            std::fs::write(ready.with_extension("gate"), b"ready").unwrap();
            let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
            while !ready.exists() {
                assert!(
                    std::time::Instant::now() < deadline,
                    "grandchild did not start"
                );
                tokio::time::sleep(std::time::Duration::from_millis(25)).await;
            }
            let grandchild: u32 = std::fs::read_to_string(ready).unwrap().parse().unwrap();
            use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
            use windows_sys::Win32::{
                Foundation::WAIT_OBJECT_0,
                System::Threading::{OpenProcess, PROCESS_SYNCHRONIZE, WaitForSingleObject},
            };
            // SAFETY: the PID is from the live grandchild and this opens a new handle.
            let handle = unsafe { OpenProcess(PROCESS_SYNCHRONIZE, 0, grandchild) };
            assert!(!handle.is_null());
            // SAFETY: the newly opened process handle is owned by this test.
            let handle = unsafe { OwnedHandle::from_raw_handle(handle as _) };
            job.terminate_and_wait(1, std::time::Duration::from_secs(5))
                .unwrap();
            // SAFETY: handle remains valid and has synchronization access.
            assert_eq!(
                unsafe { WaitForSingleObject(handle.as_raw_handle() as _, 0) },
                WAIT_OBJECT_0
            );
            child.wait().await.unwrap();
        }
        #[tokio::test]
        async fn suspended_cmd_child_captures_immediate_grandchild() {
            let directory = tempfile::tempdir().unwrap();
            let marker = directory.path().join("grandchild.pid");
            let script = directory.path().join("launch.cmd");
            std::fs::write(&script, "@echo off\r\nstart \"\" /b powershell.exe -NoProfile -NonInteractive -Command \"Set-Content -LiteralPath ($env:MJ_JOB_GRANDCHILD_MARKER + '.tmp') -Value $PID; Move-Item -LiteralPath ($env:MJ_JOB_GRANDCHILD_MARKER + '.tmp') -Destination $env:MJ_JOB_GRANDCHILD_MARKER; Start-Sleep -Seconds 60\"\r\nexit /b 0\r\n").unwrap();
            let mut command = tokio::process::Command::new(script);
            command
                .env("MJ_JOB_GRANDCHILD_MARKER", &marker)
                .stdin(Stdio::null())
                .stdout(Stdio::null())
                .stderr(Stdio::null());
            let (mut child, job) = spawn_async_child_in_job(&mut command).unwrap();
            let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
            while !marker.exists() {
                assert!(
                    tokio::time::Instant::now() < deadline,
                    "grandchild did not start"
                );
                tokio::time::sleep(std::time::Duration::from_millis(25)).await;
            }
            let grandchild: u32 = std::fs::read_to_string(marker)
                .unwrap()
                .trim()
                .parse()
                .unwrap();
            tokio::time::timeout(std::time::Duration::from_secs(10), child.wait())
                .await
                .unwrap()
                .unwrap();
            use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
            use windows_sys::Win32::{
                Foundation::WAIT_OBJECT_0,
                System::Threading::{OpenProcess, PROCESS_SYNCHRONIZE, WaitForSingleObject},
            };
            // SAFETY: OpenProcess receives a valid PID and no pointers.
            let handle = unsafe { OpenProcess(PROCESS_SYNCHRONIZE, 0, grandchild) };
            assert!(
                !handle.is_null(),
                "grandchild disappeared before termination"
            );
            // SAFETY: handle is a newly opened owned process handle.
            let process = unsafe { OwnedHandle::from_raw_handle(handle as _) };
            job.terminate_and_wait(1, std::time::Duration::from_secs(5))
                .unwrap();
            // SAFETY: process remains open and wait only reads its signal state.
            assert_eq!(
                unsafe { WaitForSingleObject(process.as_raw_handle() as _, 5_000) },
                WAIT_OBJECT_0
            );
        }

        // A detached worker must not hold an inheritable handle of its launcher:
        // an SSH server's pipe would keep the SSH session open until it exits.
        #[test]
        fn detached_worker_inherits_no_handle_it_is_not_given() {
            use std::io::Read;
            use std::os::windows::io::AsRawHandle;
            use windows_sys::Win32::{
                Foundation::{HANDLE, HANDLE_FLAG_INHERIT, SetHandleInformation, WAIT_TIMEOUT},
                System::{
                    JobObjects::*,
                    Threading::{
                        GetCurrentProcess, OpenProcess, PROCESS_SYNCHRONIZE, PROCESS_TERMINATE,
                        TerminateProcess, WaitForSingleObject,
                    },
                },
            };
            const ROLE: &str = "MJ_INHERIT_TEST_ROLE";
            const TEST: &str = "subprocess::tests::windows_job_tests::detached_worker_inherits_no_handle_it_is_not_given";
            match std::env::var(ROLE).as_deref() {
                Ok("sleeper") => {
                    std::thread::sleep(std::time::Duration::from_secs(60));
                    return;
                }
                Ok("launcher") => {
                    // A job that allows breakaway, as the SSH server's does.
                    // SAFETY: null attributes and name create an owned anonymous job.
                    let job = unsafe { CreateJobObjectW(std::ptr::null(), std::ptr::null()) };
                    assert!(!job.is_null());
                    // SAFETY: the limit structure is plain data and the handle is valid.
                    unsafe {
                        let mut limits: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = std::mem::zeroed();
                        limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_BREAKAWAY_OK;
                        assert_ne!(
                            SetInformationJobObject(
                                job,
                                JobObjectExtendedLimitInformation,
                                &limits as *const _ as *const _,
                                std::mem::size_of_val(&limits) as u32
                            ),
                            0
                        );
                        assert_ne!(AssignProcessToJobObject(job, GetCurrentProcess()), 0);
                    }
                    let (mut reader, writer) = std::io::pipe().unwrap();
                    // SAFETY: the handle is the open write end of the pipe.
                    assert_ne!(
                        unsafe {
                            SetHandleInformation(
                                writer.as_raw_handle() as HANDLE,
                                HANDLE_FLAG_INHERIT,
                                HANDLE_FLAG_INHERIT,
                            )
                        },
                        0
                    );
                    let dir = tempfile::tempdir().unwrap();
                    let mut command = Command::new(std::env::current_exe().unwrap());
                    command
                        .args(["--exact", TEST, "--nocapture"])
                        .env(ROLE, "sleeper");
                    let pid =
                        spawn_detached_worker_windows(&mut command, &dir.path().join("worker.log"))
                            .unwrap();
                    drop(writer);
                    // With the write end closed here, only a child that
                    // inherited it could keep the read end from EOF.
                    let (sender, receiver) = std::sync::mpsc::channel();
                    std::thread::spawn(move || {
                        let mut byte = [0u8; 1];
                        sender
                            .send(reader.read(&mut byte).map_err(|e| e.to_string()))
                            .ok();
                    });
                    let read = receiver
                        .recv_timeout(std::time::Duration::from_secs(2))
                        .expect("the pipe stayed open: the worker inherited its write end");
                    assert_eq!(read, Ok(0));
                    // SAFETY: OpenProcess receives a valid PID and no pointers.
                    let process =
                        unsafe { OpenProcess(PROCESS_SYNCHRONIZE | PROCESS_TERMINATE, 0, pid) };
                    assert!(!process.is_null(), "the worker is gone");
                    // SAFETY: the handle is a newly opened process handle.
                    let alive = unsafe { WaitForSingleObject(process, 0) } == WAIT_TIMEOUT;
                    // SAFETY: as above; the process is ours to stop.
                    unsafe {
                        TerminateProcess(process, 1);
                        windows_sys::Win32::Foundation::CloseHandle(process);
                    }
                    assert!(alive, "the worker exited before the pipe was checked");
                    return;
                }
                _ => {}
            }
            let output = run_with_input(
                Command::new(std::env::current_exe().unwrap())
                    .args(["--exact", TEST, "--nocapture"])
                    .env(ROLE, "launcher"),
                &[],
            )
            .unwrap();
            assert!(
                output.status.success(),
                "launcher: {}{}",
                String::from_utf8_lossy(&output.stdout),
                String::from_utf8_lossy(&output.stderr)
            );
        }

        #[test]
        fn detached_worker_breaks_away_only_when_job_allows_it() {
            use windows_sys::Win32::System::JobObjects::*;
            const ROLE: &str = "MJ_BREAKAWAY_TEST_ROLE";
            const MARKER: &str = "MJ_BREAKAWAY_TEST_MARKER";
            if let Ok(role) = std::env::var(ROLE) {
                if role == "detached" {
                    std::fs::write(std::env::var_os(MARKER).unwrap(), b"started").unwrap();
                    return;
                }
                // SAFETY: null attributes and name create an owned anonymous job.
                let handle = unsafe { CreateJobObjectW(std::ptr::null(), std::ptr::null()) };
                assert!(!handle.is_null());
                let job = OwnedJob(handle as usize);
                // SAFETY: the limit structure is plain data and the handle is valid.
                unsafe {
                    let mut limits: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = std::mem::zeroed();
                    limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
                        | if role == "allowed" {
                            JOB_OBJECT_LIMIT_BREAKAWAY_OK
                        } else {
                            0
                        };
                    assert_ne!(
                        SetInformationJobObject(
                            handle,
                            JobObjectExtendedLimitInformation,
                            &limits as *const _ as *const _,
                            std::mem::size_of_val(&limits) as u32
                        ),
                        0
                    );
                    assert_ne!(
                        AssignProcessToJobObject(
                            handle,
                            windows_sys::Win32::System::Threading::GetCurrentProcess()
                        ),
                        0
                    );
                }
                let marker = std::path::PathBuf::from(std::env::var_os(MARKER).unwrap());
                let mut command = Command::new(std::env::current_exe().unwrap());
                command.args(["--exact", "subprocess::tests::windows_job_tests::detached_worker_breaks_away_only_when_job_allows_it"]).env(ROLE, "detached");
                let result =
                    spawn_detached_worker_windows(&mut command, &marker.with_extension("log"));
                if role == "denied" {
                    assert!(
                        format!("{:#}", result.unwrap_err())
                            .contains("does not allow CREATE_BREAKAWAY_FROM_JOB")
                    );
                } else {
                    result.unwrap();
                    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
                    while !marker.exists() {
                        assert!(
                            std::time::Instant::now() < deadline,
                            "detached worker did not start"
                        );
                        std::thread::sleep(std::time::Duration::from_millis(25));
                    }
                }
                // Closing this job kills the helper itself; retain it until process exit.
                std::mem::forget(job);
                return;
            }
            let dir = tempfile::tempdir().unwrap();
            for role in ["allowed", "denied"] {
                let output = run_with_input(Command::new(std::env::current_exe().unwrap())
                .args(["--exact", "subprocess::tests::windows_job_tests::detached_worker_breaks_away_only_when_job_allows_it", "--nocapture"])
                .env(ROLE, role).env(MARKER, dir.path().join(role)), &[]).unwrap();
                assert!(
                    output.status.success(),
                    "helper {role}: {}",
                    String::from_utf8_lossy(&output.stderr)
                );
            }
        }
    }
}
