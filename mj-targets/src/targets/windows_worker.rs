//! Commands that start, control, probe and remove a worker on a Windows SSH
//! host (`os = "windows"` on a bare runtime).
//!
//! Every command here is built by an explicit Windows builder of
//! `mj_core::targets`, never by the POSIX ones, which refuse a Windows host.
//! The worker binary is `<worker-root>\hel.exe`; the control, launch and
//! proxy subcommands are run directly, and anything that must look at files
//! runs in PowerShell.

use super::*;
use mj_core::target_path::{join_for_ssh, text_for_ssh};
use mj_core::targets::{
    SshHostOs, SshTrafficClass, powershell_literal, ssh_windows_direct_command,
    ssh_windows_powershell_command,
};

/// PowerShell that resolves a path relative to the login home. .NET and
/// native programs started from PowerShell use the process directory, which
/// for an SSH session is not guaranteed to be the home, so every relative
/// target path is anchored explicitly.
pub const POWERSHELL_HOME_PATH: &str =
    "function P($p) { if ([IO.Path]::IsPathRooted($p)) { $p } else { Join-Path $HOME $p } }; ";

/// How often cleanup retries a path a dying process still holds, and how many
/// times: 20 attempts 250 ms apart. A live `hel.exe worker proxy` of the
/// closing session can hold files in the root for a moment after the worker
/// is stopped; a path still held after the last attempt fails visibly.
pub const WINDOWS_CLEANUP_ATTEMPTS: u32 = 20;
pub const WINDOWS_CLEANUP_RETRY_MS: u32 = 250;

/// `<worker-root>\hel.exe`, the worker binary of a Windows host.
pub fn windows_worker_binary(worker_root: &str) -> String {
    text_for_ssh(
        SshHostOs::Windows,
        &join_for_ssh(
            SshHostOs::Windows,
            std::path::Path::new(worker_root),
            std::path::Path::new("hel.exe"),
        ),
    )
}

/// A file of the worker root, spelled for a Windows host.
pub fn windows_worker_file(worker_root: &str, name: &str) -> String {
    text_for_ssh(
        SshHostOs::Windows,
        &join_for_ssh(
            SshHostOs::Windows,
            std::path::Path::new(worker_root),
            std::path::Path::new(name),
        ),
    )
}

/// `hel.exe worker <arguments>` run directly on the host.
pub fn windows_worker_command(
    class: SshTrafficClass,
    ssh: &SshTarget,
    worker_root: &str,
    arguments: &[&str],
) -> CommandSpec {
    let mut argv = vec![windows_worker_binary(worker_root), "worker".to_owned()];
    argv.extend(arguments.iter().map(|argument| (*argument).to_owned()));
    ssh_windows_direct_command(class, ssh, &argv)
}

/// The detached start: `hel.exe worker launch` starts the worker outside the
/// SSH session's job and returns at once.
pub fn windows_worker_launch_command(ssh: &SshTarget, worker_root: &str) -> CommandSpec {
    windows_worker_command(
        SshTrafficClass::Control,
        ssh,
        worker_root,
        &[
            "launch",
            "--root",
            worker_root,
            "--config",
            &windows_worker_file(worker_root, "launch.json"),
        ],
    )
    .purpose("start detached Mjolnir worker")
    .stage(ProvisionStage::Starting)
}

/// One control subcommand of a worker: `liveness`, `holder`, `stop` or
/// `stop --kill`.
pub fn windows_worker_control_command(
    ssh: &SshTarget,
    worker_root: &str,
    subcommand: &str,
    kill: bool,
) -> CommandSpec {
    let mut arguments = vec![subcommand];
    if kill {
        arguments.push("--kill");
    }
    arguments.extend(["--root", worker_root]);
    windows_worker_command(SshTrafficClass::Control, ssh, worker_root, &arguments)
}

/// The relay stdio proxy on one of the two SSH lanes.
pub fn windows_worker_proxy_command(
    class: SshTrafficClass,
    ssh: &SshTarget,
    worker_root: &str,
) -> CommandSpec {
    windows_worker_command(class, ssh, worker_root, &["proxy", "--root", worker_root])
}

/// The worker's startup record, exit record and lock holder as the one JSON
/// document the readiness probe parses (see `worker_probe_script`): the
/// records are inserted as the worker wrote them, and `pids` holds the lock
/// holder `hel.exe worker holder` reports, or nothing.
pub fn windows_worker_probe_command(ssh: &SshTarget, worker_root: &str) -> CommandSpec {
    let script = (|| -> Result<String> {
        let root = powershell_literal(worker_root)?;
        let startup = powershell_literal(mj_core::relay::WORKER_STARTUP_FILE)?;
        let exit = powershell_literal(mj_core::relay::WORKER_EXIT_FILE)?;
        Ok(format!(
            "{POWERSHELL_HOME_PATH}$r = P {root}; \
             function ReadRecord($n) {{ $f = Join-Path $r $n; if ((Test-Path -LiteralPath $f -PathType Leaf) -and (Get-Item -LiteralPath $f).Length -gt 0) {{ [IO.File]::ReadAllText($f) }} else {{ 'null' }} }}; \
             $h = Join-Path $r 'hel.exe'; $holder = ''; \
             if (Test-Path -LiteralPath $h -PathType Leaf) {{ $holder = (& $h worker holder --root $r | Out-String).Trim(); if ($LASTEXITCODE -ne 0) {{ exit $LASTEXITCODE }} }}; \
             [Console]::Out.Write('{{\"startup\":' + (ReadRecord {startup}) + ',\"exit\":' + (ReadRecord {exit}) + ',\"pids\":[' + $holder + ']}}')"
        ))
    })();
    ssh_windows_powershell_command(SshTrafficClass::Control, ssh, script)
        .purpose("probe worker state")
}

/// Stop the worker and remove the directories a session owns on a Windows
/// host: its private workspace, worker root and profile home. The user's
/// attached repository is never among them.
///
/// The worker is stopped first (`worker stop --kill` ends its whole job and
/// waits until the root is unlocked), unless the caller holds proof that it
/// already stopped. Removal retries for [`WINDOWS_CLEANUP_ATTEMPTS`] attempts,
/// because a closing `worker proxy` or a harness child can hold a file for a
/// moment, and fails non-zero naming the exact path and the .NET error when a
/// path is still held after the last one. Nothing is silenced: a missing path
/// is skipped by an explicit `Test-Path`, and every other failure is reported.
pub fn windows_cleanup_command(
    ssh: &SshTarget,
    worker_root: &str,
    directories: &[&str],
    stop_worker: bool,
) -> CommandSpec {
    let script = (|| -> Result<String> {
        let root = powershell_literal(worker_root)?;
        let mut script = format!("{POWERSHELL_HOME_PATH}$r = P {root}; ");
        if stop_worker {
            script.push_str(
                "$h = Join-Path $r 'hel.exe'; \
                 if (Test-Path -LiteralPath $h -PathType Leaf) { & $h worker stop --kill --root $r; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE } }; ",
            );
        }
        let literals = directories
            .iter()
            .map(|directory| powershell_literal(directory))
            .collect::<Result<Vec<_>>>()?
            .join(", ");
        script.push_str(&format!(
            "foreach ($d in @({literals})) {{ $p = P $d; \
             for ($i = 1; $i -le {WINDOWS_CLEANUP_ATTEMPTS}; $i++) {{ \
             if (-not (Test-Path -LiteralPath $p)) {{ break }}; \
             try {{ Remove-Item -LiteralPath $p -Recurse -Force; break }} \
             catch {{ if ($i -eq {WINDOWS_CLEANUP_ATTEMPTS}) {{ [Console]::Error.WriteLine('cannot remove ' + $p + ': ' + $_.Exception.Message); exit 1 }}; Start-Sleep -Milliseconds {WINDOWS_CLEANUP_RETRY_MS} }} }} }}"
        ));
        Ok(script)
    })();
    ssh_windows_powershell_command(SshTrafficClass::Control, ssh, script).purpose(if stop_worker {
        "stop the Windows Mjolnir worker and remove exact Windows session state"
    } else {
        "remove exact stopped Windows session state"
    })
}

/// The worker's exit record, or JSON `null` when it left none. Reads only.
pub fn windows_worker_exit_record_command(ssh: &SshTarget, worker_root: &str) -> CommandSpec {
    let script = (|| -> Result<String> {
        let root = powershell_literal(worker_root)?;
        let exit = powershell_literal(mj_core::relay::WORKER_EXIT_FILE)?;
        Ok(format!(
            "{POWERSHELL_HOME_PATH}$f = Join-Path (P {root}) {exit}; \
             if (Test-Path -LiteralPath $f -PathType Leaf) {{ [Console]::Out.Write([IO.File]::ReadAllText($f)) }} else {{ [Console]::Out.Write('null') }}"
        ))
    })();
    ssh_windows_powershell_command(SshTrafficClass::Control, ssh, script)
        .purpose("read the Mjolnir worker's exit record")
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::targets::decode_powershell_command;

    const SESSION: &str = "0123456789abcdef";

    fn windows_locator() -> TargetLocator {
        TargetLocator::SshBare {
            ssh: SshTarget {
                destination: "dev@win.test".into(),
                ssh_args: vec!["-p".into(), "2222".into()],
                os: SshHostOs::Windows,
            },
            workspace: format!(r".local\share\hel\workspaces\{SESSION}"),
            worker_id: None,
        }
    }

    fn remote_line(command: &CommandSpec) -> &str {
        command.args.last().unwrap()
    }

    #[test]
    fn a_windows_worker_is_started_controlled_and_reached_by_running_hel_exe_directly() {
        let locator = windows_locator();
        let root = worker_root(&locator, SESSION).unwrap();
        assert_eq!(root, format!(r".local\share\hel\workers\{SESSION}"));
        let TargetLocator::SshBare { ssh, .. } = &locator else {
            unreachable!()
        };
        // The configuration is passed explicitly: `worker launch` has no default.
        assert_eq!(
            remote_line(&windows_worker_launch_command(ssh, &root)),
            format!(
                r#"".local\share\hel\workers\{SESSION}\hel.exe" "worker" "launch" "--root" ".local\share\hel\workers\{SESSION}" "--config" ".local\share\hel\workers\{SESSION}\launch.json""#
            )
        );
        let control = |script: ControlScript| {
            script
                .into_locator_command(SshTrafficClass::Control, &locator, "control")
                .unstaged_command()
        };
        for (script, subcommand) in [
            (
                worker_daemon_liveness_script(&root),
                r#""liveness" "--root""#,
            ),
            (worker_daemon_holder_script(&root), r#""holder" "--root""#),
            (stop_worker_daemon_script(&root), r#""stop" "--root""#),
        ] {
            let command = control(script);
            assert!(
                remote_line(&command).contains(&format!(r#""worker" {subcommand} ".local"#)),
                "{}",
                remote_line(&command)
            );
            assert!(command.refuse_unsupported_host(SshHostOs::Windows).is_ok());
        }
        // A retiring kill runs `hel.exe` only where it exists: a failed create
        // never received its worker.
        let kill = control(kill_worker_daemon_script(&root));
        let script = decode_powershell_command(remote_line(&kill)).unwrap();
        assert!(
            script.contains("Test-Path -LiteralPath $h -PathType Leaf")
                && script.contains("worker stop --kill --root $r"),
            "{script}"
        );
        assert!(kill.refuse_unsupported_host(SshHostOs::Windows).is_ok());
        // Both relay lanes run the same proxy, on their own SSH connection.
        let control_lane = reconnect_plan(&locator, SESSION)
            .unwrap()
            .commands
            .remove(0);
        let bulk_lane = bulk_relay_command(&locator, SESSION).unwrap();
        assert_eq!(remote_line(&control_lane), remote_line(&bulk_lane));
        assert!(remote_line(&bulk_lane).contains(r#""worker" "proxy" "--root""#));
        assert_eq!(
            [&control_lane, &bulk_lane].map(|command| command.ssh_session.as_ref().unwrap().class),
            [SshTrafficClass::Control, SshTrafficClass::Bulk]
        );
        // What has no Windows form says so before it builds anything.
        for refused in [
            clear_relay_state_plan(&locator, SESSION).map(drop),
            in_place_worker_reset_plan(&locator, SESSION, "profile").map(drop),
            borrowed_worker_cleanup_plan(&locator, SESSION).map(drop),
        ] {
            assert!(
                refused
                    .unwrap_err()
                    .to_string()
                    .ends_with("is not yet supported on Windows targets")
            );
        }
    }

    #[test]
    fn closing_a_windows_session_stops_its_worker_then_removes_only_its_own_directories() {
        struct Stopped(TargetLocator, String);
        impl StoppedWorkerProof for Stopped {
            fn session_id(&self) -> &str {
                SESSION
            }
            fn target(&self) -> &TargetLocator {
                &self.0
            }
            fn root(&self) -> &str {
                &self.1
            }
        }
        let locator = windows_locator();
        let root = worker_root(&locator, SESSION).unwrap();
        let script_of = |plan: &WorkerControlPlan| {
            let command = &plan.commands_without_staging().unwrap()[0];
            decode_powershell_command(remote_line(command)).unwrap()
        };
        let stopping = script_of(&close_plan(&locator, SESSION).unwrap());
        let stopped = script_of(
            &close_stopped_target_plan(Stopped(locator.clone(), root.clone()))
                .unwrap()
                .plan,
        );
        // Without proof the worker is stopped first, and only when it was installed.
        assert!(stopping.contains("& $h worker stop --kill --root $r"));
        assert!(!stopped.contains("worker stop"));
        for script in [&stopping, &stopped] {
            // The private workspace, worker root and profile home, never the
            // attached repository, each guarded by `Test-Path` and retried 20
            // times 250 ms apart; a failure reports the path and exits.
            for directory in [
                format!(r"'.local\share\hel\workspaces\{SESSION}'"),
                format!(r"'.local\share\hel\workers\{SESSION}'"),
                format!(r"'.local\share\hel\profiles\{SESSION}'"),
            ] {
                assert!(script.contains(&directory), "{directory}");
            }
            assert!(script.contains("if (-not (Test-Path -LiteralPath $p)) { break }"));
            assert!(script.contains("Remove-Item -LiteralPath $p -Recurse -Force"));
            assert!(
                script.contains("$i -le 20") && script.contains("Start-Sleep -Milliseconds 250")
            );
            assert!(script.contains("cannot remove ") && script.contains("exit 1"));
            assert!(!script.contains("-ErrorAction"));
        }
    }

    #[test]
    fn a_windows_host_reports_the_worker_probe_document_the_readiness_wait_parses() {
        let TargetLocator::SshBare { ssh, .. } = windows_locator() else {
            unreachable!()
        };
        let probe = windows_worker_probe_command(&ssh, ".local\\share\\hel\\workers\\it's");
        let script = decode_powershell_command(remote_line(&probe)).unwrap();
        // `'` in a root is doubled, the records are inserted as written, and
        // the lock holder comes from `hel.exe worker holder`.
        assert!(script.contains(r"P '.local\share\hel\workers\it''s'"));
        assert!(script.contains(mj_core::relay::WORKER_STARTUP_FILE));
        assert!(script.contains(mj_core::relay::WORKER_EXIT_FILE));
        assert!(script.contains("& $h worker holder --root $r"));
        assert!(script.contains(r#"'{"startup":'"#) && script.contains(r#"',"pids":['"#));
    }

    #[test]
    fn a_windows_target_has_no_managed_clone_and_keeps_windows_project_paths() {
        let template = |os| TargetTemplate::SshBare {
            ssh: SshTarget {
                destination: "dev@win.test".into(),
                ssh_args: Vec::new(),
                os,
            },
            workspace_prefix: ".local/share/hel/workspaces".into(),
        };
        let windows = template(SshHostOs::Windows);
        let bundle = ProjectBundleSpec {
            primary: "app".to_owned(),
            repositories: vec![RepositorySpec {
                url: Some("https://github.com/example/app.git".to_owned()),
                push_urls: Vec::new(),
                destination: "app".to_owned(),
                git_ref: None,
                reference: None,
                history_cutoff: None,
            }],
        };
        let error = provision_plan(&windows, SESSION, "mj-test", &bundle, &[], None);
        assert!(
            error.is_err_and(|error| error.to_string().contains("#1791")),
            "a managed clone is refused"
        );
        assert!(
            provision_bare_project_plan(&windows, SESSION, r"C:\Users\dev\repo")
                .unwrap()
                .commands
                .is_empty()
        );
        for (template, project) in [
            (&windows, "/home/dev/repo"),
            (&windows, r"C:\Users\dev\..\other"),
            (&template(SshHostOs::Posix), r"C:\Users\dev\repo"),
        ] {
            assert!(provision_bare_project_plan(template, SESSION, project).is_err());
        }
        assert_eq!(
            workspace_for(&windows, SESSION).unwrap(),
            format!(r".local\share\hel\workspaces\{SESSION}")
        );
    }
}
