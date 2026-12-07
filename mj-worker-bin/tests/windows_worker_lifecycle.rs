#![cfg(windows)]

use std::io::Read;
use std::process::{Command, Stdio};
use std::time::Duration;

mj_core::enable_test_fixtures_on_startup!();

struct ReapChild(std::process::Child);

impl Drop for ReapChild {
    fn drop(&mut self) {
        if self.0.try_wait().ok().flatten().is_none() {
            let _ = self.0.kill();
            let _ = self.0.wait();
        }
    }
}

fn wait_with_deadline(
    child: &mut ReapChild,
    timeout: Duration,
    label: &str,
) -> std::process::ExitStatus {
    let deadline = std::time::Instant::now() + timeout;
    loop {
        if let Some(status) = child.0.try_wait().unwrap() {
            return status;
        }
        assert!(std::time::Instant::now() < deadline, "{label} did not exit");
        std::thread::sleep(Duration::from_millis(25));
    }
}

#[test]
fn failed_worker_writes_exit_record_and_returns_nonzero() {
    let root = tempfile::tempdir().unwrap();
    std::fs::write(
        root.path().join(mj_core::relay::WORKER_EXIT_FILE),
        b"stale exit",
    )
    .unwrap();
    std::fs::write(
        root.path().join(mj_core::relay::WORKER_STARTUP_FILE),
        b"stale startup",
    )
    .unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "run", "--root"])
        .arg(root.path())
        .arg("--config")
        .arg(root.path().join("missing.json"));
    command
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null());
    let mut child = ReapChild(mj_core::subprocess::spawn_child(&mut command).unwrap());
    let status = wait_with_deadline(&mut child, Duration::from_secs(20), "worker");
    assert!(
        !status.success(),
        "missing launch config unexpectedly succeeded"
    );
    let exit = std::fs::read(root.path().join(mj_core::relay::WORKER_EXIT_FILE)).unwrap();
    assert_ne!(exit, b"stale exit");
    let startup = std::fs::read(root.path().join(mj_core::relay::WORKER_STARTUP_FILE)).unwrap();
    assert_ne!(startup, b"stale startup");
}

fn supervised_bridge(script: &str) -> (std::process::ExitStatus, Vec<u8>) {
    let root = tempfile::tempdir().unwrap();
    let spec = root.path().join("spec.json");
    std::fs::write(
        &spec,
        serde_json::to_vec(&serde_json::json!({
            "command": "powershell.exe",
            "args": ["-NoProfile", "-NonInteractive", "-Command", script],
            "environment": {},
            "cwd": root.path()
        }))
        .unwrap(),
    )
    .unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "acp-supervisor", "--spec"])
        .arg(&spec)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit());
    let mut child = ReapChild(mj_core::subprocess::spawn_child(&mut command).unwrap());
    let _stdin = child.0.stdin.take().unwrap();
    let mut stdout = child.0.stdout.take().unwrap();
    let (tx, rx) = std::sync::mpsc::channel();
    let reader = std::thread::spawn(move || {
        let mut bytes = Vec::new();
        let result = stdout.read_to_end(&mut bytes).map(|_| bytes);
        let _ = tx.send(result);
    });
    let bytes = rx
        .recv_timeout(Duration::from_secs(20))
        .expect("supervisor output timed out")
        .unwrap();
    let status = wait_with_deadline(&mut child, Duration::from_secs(20), "supervisor");
    reader.join().unwrap();
    (status, bytes)
}

#[test]
fn acp_supervisor_drains_large_reply_after_bridge_exits() {
    let (status, output) = supervised_bridge(concat!(
        "$bytes = New-Object byte[] 262144; ",
        "for ($i=0; $i -lt $bytes.Length; $i++) { $bytes[$i] = $i % 251 }; ",
        "$s=[Console]::OpenStandardOutput(); ",
        "$s.Write($bytes,0,$bytes.Length); $s.Flush(); exit 0",
    ));
    assert!(status.success(), "supervisor failed: {status}");
    assert_eq!(output.len(), 256 * 1024);
    assert!(
        output
            .iter()
            .enumerate()
            .all(|(i, byte)| *byte == (i % 251) as u8)
    );
}

#[test]
fn acp_supervisor_reports_nonzero_bridge_exit() {
    let (status, output) = supervised_bridge(concat!(
        "$bytes = New-Object byte[] 32768; ",
        "for ($i=0; $i -lt $bytes.Length; $i++) { $bytes[$i] = $i % 251 }; ",
        "$s=[Console]::OpenStandardOutput(); ",
        "$s.Write($bytes,0,$bytes.Length); $s.Flush(); exit 42",
    ));
    assert!(!status.success());
    assert_eq!(output.len(), 32 * 1024);
    assert!(
        output
            .iter()
            .enumerate()
            .all(|(i, byte)| *byte == (i % 251) as u8)
    );
}

#[test]
fn acp_supervisor_terminates_grandchild_before_draining_output() {
    let root = tempfile::tempdir().unwrap();
    let marker = root.path().join("holder.pid");
    let release = root.path().join("release-bridge");
    let spec = root.path().join("spec.json");
    let script = concat!(
        "$p=Start-Process powershell.exe -NoNewWindow -PassThru ",
        "-ArgumentList '-NoProfile','-Command','Start-Sleep -Seconds 60'; ",
        "[IO.File]::WriteAllText($env:MJ_HOLDER_PID, [string]$p.Id); ",
        "while (-not [IO.File]::Exists($env:MJ_RELEASE_BRIDGE)) { Start-Sleep -Milliseconds 10 }; ",
        "[Console]::Out.Write('marker'); [Console]::Out.Flush(); exit 0",
    );
    std::fs::write(
        &spec,
        serde_json::to_vec(&serde_json::json!({
            "command": "powershell.exe",
            "args": ["-NoProfile", "-NonInteractive", "-Command", script],
            "environment": {"MJ_HOLDER_PID": marker, "MJ_RELEASE_BRIDGE": release},
            "cwd": root.path()
        }))
        .unwrap(),
    )
    .unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "acp-supervisor", "--spec"])
        .arg(&spec)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::inherit());
    let mut child = ReapChild(mj_core::subprocess::spawn_child(&mut command).unwrap());
    let _stdin = child.0.stdin.take().unwrap();
    let mut stdout = child.0.stdout.take().unwrap();
    let (tx, rx) = std::sync::mpsc::channel();
    let reader = std::thread::spawn(move || {
        let mut bytes = Vec::new();
        let result = stdout.read_to_end(&mut bytes).map(|_| bytes);
        let _ = tx.send(result);
    });
    let deadline = std::time::Instant::now() + Duration::from_secs(10);
    let pid = loop {
        if let Ok(value) = std::fs::read_to_string(&marker)
            && let Ok(pid) = value.trim().parse::<u32>()
        {
            break pid;
        }
        assert!(
            std::time::Instant::now() < deadline,
            "grandchild did not start"
        );
        std::thread::sleep(Duration::from_millis(25));
    };
    let birth = mj_core::subprocess::process_birth_identity(pid).unwrap();
    std::fs::write(release, b"release").unwrap();
    let status = wait_with_deadline(&mut child, Duration::from_secs(20), "supervisor");
    assert!(
        status.success(),
        "supervisor failed after terminating stdout holder"
    );
    let output = rx.recv_timeout(Duration::from_secs(5)).unwrap().unwrap();
    reader.join().unwrap();
    assert!(output.windows(6).any(|window| window == b"marker"));
    mj_core::subprocess::wait_for_process_exit_by_birth(pid, &birth, Duration::ZERO).unwrap();
}

#[test]
fn acp_supervisor_strips_github_credentials_case_insensitively() {
    let root = tempfile::tempdir().unwrap();
    for no_github_credentials in [false, true] {
        let config: mj_core::worker_launch::WorkerLaunchConfig = serde_json::from_value(
            serde_json::json!({
                "session_id": "test-session",
                "harness": "codex",
                "bridge_command": "powershell.exe",
                "bridge_args": ["-NoProfile", "-NonInteractive", "-Command", concat!(
                    "$keys=@('GH_TOKEN','GITHUB_TOKEN','GH_ENTERPRISE_TOKEN',",
                    "'GITHUB_ENTERPRISE_TOKEN'); ",
                    "$values=$keys | ForEach-Object { ",
                    "if ([Environment]::GetEnvironmentVariable($_)) {'present'} else {'unset'} }; ",
                    "[Console]::Out.Write(($values -join '|'))"
                )],
                "environment": {"Gh_Token": "spec-secret"},
                "excluded_environment": if no_github_credentials { vec!["gh_enterprise_token"] } else { vec![] },
                "no_github_credentials": no_github_credentials,
                "cwd": root.path(),
                "execution_policy": "configured_approvals"
            }),
        ).unwrap();
        let spec = mj_worker::worker_runtime::AcpSupervisorSpec::from(&config);
        if no_github_credentials {
            assert_eq!(
                spec.excluded_environment
                    .iter()
                    .filter(|name| name.eq_ignore_ascii_case("gh_enterprise_token"))
                    .count(),
                1
            );
        }
        let spec_path = root.path().join("credential-spec.json");
        std::fs::write(&spec_path, serde_json::to_vec(&spec).unwrap()).unwrap();
        let output_path = root.path().join("credential-output.txt");
        let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
        command
            .args(["worker", "acp-supervisor", "--spec"])
            .arg(&spec_path)
            .stdin(Stdio::piped())
            .stdout(std::fs::File::create(&output_path).unwrap())
            .stderr(Stdio::inherit())
            .env("GH_TOKEN", "inherited-secret")
            .env("github_token", "inherited-secret")
            .env("gh_enterprise_token", "inherited-secret")
            .env("github_enterprise_token", "inherited-secret");
        let mut child = ReapChild(mj_core::subprocess::spawn_child(&mut command).unwrap());
        let _stdin = child.0.stdin.take().unwrap();
        let status = wait_with_deadline(&mut child, Duration::from_secs(20), "supervisor");
        assert!(status.success(), "supervisor failed: {status}");
        let expected = if no_github_credentials {
            "unset|unset|unset|unset"
        } else {
            "unset|unset|present|present"
        };
        assert_eq!(std::fs::read_to_string(output_path).unwrap(), expected);
    }
}

#[test]
fn job_setup_failure_clears_stale_records_and_writes_exit_record() {
    use std::os::windows::io::{AsRawHandle, FromRawHandle, OwnedHandle};
    use std::os::windows::process::CommandExt;
    use windows_sys::Win32::{
        Foundation::INVALID_HANDLE_VALUE,
        System::{
            Diagnostics::ToolHelp::{
                CreateToolhelp32Snapshot, TH32CS_SNAPTHREAD, THREADENTRY32, Thread32First,
                Thread32Next,
            },
            Threading::{
                CREATE_SUSPENDED, CreateEventW, OpenThread, ResumeThread, THREAD_SUSPEND_RESUME,
            },
        },
    };
    let root = tempfile::tempdir().unwrap();
    let startup = root.path().join(mj_core::relay::WORKER_STARTUP_FILE);
    let exit = root.path().join(mj_core::relay::WORKER_EXIT_FILE);
    std::fs::write(&startup, b"stale startup").unwrap();
    std::fs::write(&exit, b"stale exit").unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "run", "--root"])
        .arg(root.path())
        .arg("--config")
        .arg(root.path().join("missing.json"))
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .creation_flags(CREATE_SUSPENDED);
    let mut child = ReapChild(mj_core::subprocess::spawn_child(&mut command).unwrap());
    let pid = child.0.id();
    let birth = mj_core::subprocess::process_birth_identity(pid).unwrap();
    let name: Vec<u16> = mj_core::subprocess::worker_job_name(pid, &birth)
        .encode_utf16()
        .chain(Some(0))
        .collect();
    // SAFETY: name is NUL-terminated and null security attributes do not inherit.
    let event = unsafe { CreateEventW(std::ptr::null(), 0, 0, name.as_ptr()) };
    assert!(!event.is_null(), "create competing named event");
    // SAFETY: the event handle is newly created and owned by this test.
    let _event = unsafe { OwnedHandle::from_raw_handle(event as _) };
    // A different kernel object with the future job name makes CreateJobObjectW fail.
    // SAFETY: this call accepts only numeric flags and returns an owned snapshot.
    let snapshot = unsafe { CreateToolhelp32Snapshot(TH32CS_SNAPTHREAD, 0) };
    assert_ne!(snapshot, INVALID_HANDLE_VALUE);
    // SAFETY: the snapshot handle is valid and owned by this test.
    let snapshot = unsafe { OwnedHandle::from_raw_handle(snapshot as _) };
    let mut entry = THREADENTRY32 {
        dwSize: std::mem::size_of::<THREADENTRY32>() as u32,
        ..Default::default()
    };
    // SAFETY: snapshot and entry are valid for thread enumeration.
    let mut found = unsafe { Thread32First(snapshot.as_raw_handle() as _, &mut entry) } != 0;
    let mut resumed = false;
    while found {
        if entry.th32OwnerProcessID == pid {
            // SAFETY: thread ID comes from the process snapshot.
            let thread = unsafe { OpenThread(THREAD_SUSPEND_RESUME, 0, entry.th32ThreadID) };
            assert!(!thread.is_null());
            // SAFETY: thread is a newly opened owned handle.
            let thread = unsafe { OwnedHandle::from_raw_handle(thread as _) };
            // SAFETY: the handle has suspend/resume access.
            assert_ne!(
                unsafe { ResumeThread(thread.as_raw_handle() as _) },
                u32::MAX
            );
            resumed = true;
            break;
        }
        // SAFETY: snapshot and entry remain valid for enumeration.
        found = unsafe { Thread32Next(snapshot.as_raw_handle() as _, &mut entry) } != 0;
    }
    assert!(resumed, "worker primary thread not found");
    let status = wait_with_deadline(&mut child, Duration::from_secs(20), "worker");
    assert!(!status.success());
    assert!(
        !startup.exists(),
        "job setup must precede the startup record"
    );
    let record = std::fs::read_to_string(exit).unwrap();
    assert!(!record.contains("stale exit"));
    assert!(record.contains("create worker job"), "{record}");
}

#[test]
fn acp_supervisor_rejects_bridge_that_closes_stdout_without_exiting() {
    let root = tempfile::tempdir().unwrap();
    let marker = root.path().join("bridge.pid");
    let release = root.path().join("release");
    let spec = root.path().join("spec.json");
    let script = concat!(
        "import os, time\n",
        "open(os.environ['MJ_BRIDGE_PID'], 'w').write(str(os.getpid()))\n",
        "while not os.path.exists(os.environ['MJ_BRIDGE_RELEASE']): time.sleep(0.01)\n",
        "os.close(1)\n",
        "time.sleep(60)\n",
    );
    std::fs::write(&spec, serde_json::to_vec(&serde_json::json!({
        "command": "python.exe", "args": ["-c", script],
        "environment": {"MJ_BRIDGE_PID": marker, "MJ_BRIDGE_RELEASE": release}, "cwd": root.path()
    })).unwrap()).unwrap();
    let mut command = Command::new(env!("CARGO_BIN_EXE_mj-worker"));
    command
        .args(["worker", "acp-supervisor", "--spec"])
        .arg(spec)
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::inherit());
    let mut supervisor = ReapChild(mj_core::subprocess::spawn_child(&mut command).unwrap());
    let _stdin = supervisor.0.stdin.take().unwrap();
    let deadline = std::time::Instant::now() + Duration::from_secs(10);
    let pid = loop {
        if let Ok(value) = std::fs::read_to_string(&marker)
            && let Ok(pid) = value.trim().parse::<u32>()
        {
            break pid;
        }
        assert!(std::time::Instant::now() < deadline, "bridge did not start");
        std::thread::sleep(Duration::from_millis(25));
    };
    let birth = mj_core::subprocess::process_birth_identity(pid).unwrap();
    std::fs::write(release, b"release").unwrap();
    let status = wait_with_deadline(&mut supervisor, Duration::from_secs(20), "supervisor");
    assert!(!status.success(), "bridge with closed stdout must fail");
    mj_core::subprocess::wait_for_process_exit_by_birth(pid, &birth, Duration::ZERO).unwrap();
}
