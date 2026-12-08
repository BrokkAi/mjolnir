use super::*;
use mj_core::targets::SshTrafficClass;

pub fn close_plan(locator: &TargetLocator, session_id: &str) -> Result<WorkerControlPlan> {
    close_plan_scoped(locator, session_id, true, None)
}

/// A Move can have two generations on one host. Shared session caches remain owned by the destination.
pub fn retire_move_target_plan(
    locator: &TargetLocator,
    session_id: &str,
) -> Result<WorkerControlPlan> {
    close_plan_scoped(locator, session_id, false, None)
}

/// Termination needs the durable AWS identity even before SSH has an address.
pub fn terminate_ec2_instance_command(
    profile: &str,
    region: &str,
    instance_id: &str,
) -> Result<CommandSpec> {
    ensure!(
        valid_ec2_instance_id(instance_id),
        "refusing cleanup: invalid EC2 instance ID"
    );
    // EC2 TerminateInstances is idempotent for an already-terminated instance.
    Ok(CommandSpec::new(
        "aws",
        [
            "--profile",
            profile,
            "--region",
            region,
            "ec2",
            "terminate-instances",
            "--instance-ids",
            instance_id,
        ],
    )
    .purpose("terminate exact EC2 session instance"))
}

fn close_plan_scoped(
    locator: &TargetLocator,
    session_id: &str,
    remove_shared_cache: bool,
    stopped: Option<&dyn StoppedWorkerProof>,
) -> Result<WorkerControlPlan> {
    verify_locator(locator, session_id)?;
    ensure!(
        !is_borrowed(locator),
        "refusing to operate on a target borrowed from another session; act on the owning session instead"
    );
    // The engine stops a sandbox's process before it deletes a disk, so
    // removal needs no more than the sandbox and its two named volumes. A
    // sandbox has no host Git cache snapshot to remove.
    if let TargetLocator::SshNitro {
        ssh, container_id, ..
    } = locator
    {
        return WorkerControlPlan::new(
            format!("clean up stopped Mjolnir session {session_id}"),
            nitro_destroy_commands(ssh, container_id)
                .into_iter()
                .map(Into::into)
                .collect(),
            locator,
            session_id,
        );
    }
    let session_worker_root = worker_root(locator, session_id)?;
    let session_profile_home = format!(".local/share/hel/profiles/{session_id}");
    if matches!(
        locator,
        TargetLocator::LocalPodman { .. } | TargetLocator::SshPodman { .. }
    ) {
        let plan = podman_cleanup_plan(locator, session_id, remove_shared_cache)?;
        return WorkerControlPlan::new(
            plan.description,
            plan.commands.into_iter().map(Into::into).collect(),
            locator,
            session_id,
        );
    }
    let command = match locator {
        TargetLocator::LocalBare { .. } => {
            // The daemon dies before its root does: a survivor's next durable
            // write would recreate the directory this command removes. The
            // session's staged profile home, and with it the project-memory
            // replica and native history inside, goes with the worker root;
            // a harness with a nested home keeps its root under the data
            // directory instead.
            let script = stopped
                .map(|_| ControlScript::without_control(String::new()))
                .unwrap_or_else(|| kill_worker_daemon_script(&session_worker_root))
                .map_script(|kill| {
                    format!(
                        "{kill}\nrm -rf -- {} {}\n",
                        posix_quote(&session_worker_root),
                        posix_quote(&local_nested_profile_root(session_id).to_string_lossy()),
                    )
                });
            script.into_command(|script| {
                CommandSpec::new("sh", ["-c", script.as_str()]).purpose(if stopped.is_some() {
                    "remove exact stopped local Mjolnir worker state"
                } else {
                    "stop the local Mjolnir worker and remove exact local Mjolnir worker state"
                })
            })
        }
        TargetLocator::LocalPodman { .. }
        | TargetLocator::SshPodman { .. }
        | TargetLocator::SshNitro { .. } => unreachable!("handled above"),
        TargetLocator::LocalDocker { container_id, .. }
        | TargetLocator::SshDocker { container_id, .. } => {
            let script = r#"status=0
engine=docker
session=$2
container=$1
temporary_volume=$4
helper="$1-mount-init"
if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.attachment-helper"}}|{{index .Config.Labels "dev.mj.session"}}' "$helper" 2>/dev/null); then
    if [ "$identity" = "true|$2" ]; then
        docker rm --force "$helper" || status=$?
    else
        echo 'refusing to remove a foreign Docker attachment helper' >&2
        status=2
    fi
elif ! docker info >/dev/null 2>&1; then
    echo 'could not determine whether the Docker attachment helper exists' >&2
    status=1
fi
if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$1" 2>/dev/null); then
    if [ "$identity" = "true|$2" ]; then
        docker rm --force "$1" || status=$?
    else
        echo 'refusing to remove a Docker container Mjolnir does not own for this session' >&2
        status=2
    fi
elif ! docker info >/dev/null 2>&1; then
    echo 'could not determine whether the Docker session container exists' >&2
    status=1
fi
if [ "$status" -eq 0 ]; then
    remove_temporary_volume || status=$?
fi
if [ "$status" -eq 0 ]; then
    volumes=$(docker volume ls --quiet --filter "label=dev.mj.managed=true" --filter "label=dev.mj.session=$2" --filter "name=^$1-mount-") || status=$?
    if [ "$status" -eq 0 ]; then
        backings=
        for volume in $volumes; do
            backing=$(docker volume inspect --format '{{index .Labels "dev.mj.attachment-backing"}}' "$volume") || { status=$?; continue; }
            if [ "$backing" = true ]; then
                backings="$backings $volume"
            else
                docker volume rm --force "$volume" || status=$?
            fi
        done
        if [ "$status" -eq 0 ]; then
            for backing in $backings; do docker volume rm --force "$backing" || status=$?; done
        fi
    fi
fi
if [ "$status" -eq 0 ] && [ "$3" = true ]; then
    rm -rf -- "$HOME/.cache/mjolnir/git/sessions/$2" || status=$?
fi
if [ "$status" -eq 0 ]; then
    root="$HOME/.cache/mjolnir/docker-overlays/$1"
    if [ "$(cat "$root/.hel-session" 2>/dev/null || true)" = "$2" ]; then
        case $1 in mj-*|hel-*) rm -rf -- "$root" || status=$? ;; *) status=2 ;; esac
    fi
fi
exit "$status""#;
            let script = format!("{TEMPORARY_VOLUME_FUNCTIONS}\n{script}");
            let temporary_volume = container_temporary_volume_name(container_id);
            let command = CommandSpec::new(
                "sh",
                [
                    "-c",
                    script.as_str(),
                    "mj-close",
                    container_id,
                    session_id,
                    if remove_shared_cache { "true" } else { "false" },
                    &temporary_volume,
                ],
            )
            .purpose("remove local Docker session container, overlay volumes, and cache state");
            locator
                .container_endpoint()
                .expect("Docker locator")
                .host_command(SshTrafficClass::Control, command)
                .into()
        }
        TargetLocator::AppleContainer { container_id, .. }
        | TargetLocator::SshAppleContainer { container_id, .. } => {
            let script = "status=0; container rm --force \"$1\" || status=$?; if [ \"$status\" -eq 0 ] && [ \"$3\" = true ]; then rm -rf -- \"$HOME/.cache/mjolnir/git/sessions/$2\" || status=$?; fi; exit \"$status\"";
            let command = CommandSpec::new(
                "sh",
                [
                    "-c",
                    script,
                    "mj-close",
                    container_id,
                    session_id,
                    if remove_shared_cache { "true" } else { "false" },
                ],
            )
            .purpose("remove Apple session container and Git cache snapshot");
            locator
                .container_endpoint()
                .expect("Apple locator")
                .host_command(SshTrafficClass::Control, command)
                .into()
        }
        TargetLocator::AwsEc2 {
            profile,
            region,
            instance_id,
            ..
        } => terminate_ec2_instance_command(profile, region, instance_id)?.into(),
        TargetLocator::SshHostBare { ssh, data_root } => {
            let script = stopped
                .map(|_| ControlScript::without_control(String::new()))
                .unwrap_or_else(|| kill_worker_daemon_script(&session_worker_root))
                .map_script(|kill| {
                    format!(
                        "{kill}\nrm -rf -- {} {}\n",
                        posix_quote(&session_worker_root),
                        posix_quote(&mj_core::target_path::text(
                            &mj_core::config::DataLayout::at(data_root)
                                .profiles_dir()
                                .join(session_id)
                        ))
                    )
                });
            script.into_command(|script| {
                ssh_command(SshTrafficClass::Control, ssh, ["sh", "-c", script.as_str()])
                    .purpose("stop the remote worker and remove its exact host-bare state")
            })
        }
        TargetLocator::SshBare { ssh, workspace, .. } if ssh.os.is_windows() => {
            // The private workspace, worker root and profile home only: the
            // attached repository of a direct checkout is never named here.
            windows_cleanup_command(
                ssh,
                &session_worker_root,
                &[
                    workspace,
                    &session_worker_root,
                    &super::profile_home::session_profile_root(locator, session_id),
                ],
                stopped.is_none(),
            )
            .into()
        }
        TargetLocator::SshBare { ssh, workspace, .. } => {
            // Same ordering constraint as the local bare target: stop the
            // daemon before deleting the root it keeps writing to.
            let script = stopped
                .map(|_| ControlScript::without_control(String::new()))
                .unwrap_or_else(|| kill_worker_daemon_script(&session_worker_root))
                .map_script(|kill| {
                    format!(
                        "{kill}\nrm -rf -- {} {} {}\n",
                        posix_quote(workspace),
                        posix_quote(&session_worker_root),
                        posix_quote(&session_profile_home),
                    )
                });
            script.into_command(|script| ssh_command(SshTrafficClass::Control, ssh, ["sh", "-c", script.as_str()]).purpose(
                if stopped.is_some() { "remove exact stopped SSH session workspace and runtime state" } else { "stop the remote Mjolnir worker and remove exact SSH session workspace and runtime state" },
            ))
        }
    };
    WorkerControlPlan::new(
        format!("close Mjolnir session {session_id}"),
        vec![command],
        locator,
        session_id,
    )
}

/// Where a session of a harness with an XDG-nested home (Muse, OpenCode) on
/// this machine keeps its per-session profile root, which lies under the data
/// directory rather than the worker root, so closing the session names it
/// separately.
pub fn local_nested_profile_root(session_id: &str) -> PathBuf {
    mj_core::config::DataLayout::current()
        .profiles_dir()
        .join(session_id)
}

/// Stop and remove only a child session's private worker state from a target
/// owned by its parent. This never removes the target or project workspace.
pub fn borrowed_worker_cleanup_plan(
    locator: &TargetLocator,
    child_session_id: &str,
) -> Result<WorkerControlPlan> {
    borrowed_worker_cleanup_plan_scoped(locator, child_session_id, None)
}

fn borrowed_worker_cleanup_plan_scoped(
    locator: &TargetLocator,
    child_session_id: &str,
    stopped: Option<&dyn StoppedWorkerProof>,
) -> Result<WorkerControlPlan> {
    verify_locator(locator, child_session_id)?;
    ensure_not_windows(locator, "cleaning up a sub-agent worker")?;
    let worker_root = worker_root(locator, child_session_id)?;
    let script = stopped
        .map(|_| ControlScript::without_control(String::new()))
        .unwrap_or_else(|| kill_worker_daemon_script(&worker_root))
        .map_script(|script| {
            format!(
                "{script}rm -rf -- {} {}\n",
                posix_quote(&worker_root),
                posix_quote(&super::profile_home::session_profile_root(
                    locator,
                    child_session_id
                )),
            )
        });
    let purpose = if stopped.is_some() {
        "remove a stopped borrowed-target sub-agent's private worker state"
    } else {
        "stop a borrowed-target sub-agent and remove its private worker state"
    };
    let command = script.into_command(|script| {
        locator_command(
            SshTrafficClass::Control,
            locator,
            vec!["sh".into(), "-c".into(), script],
        )
        .purpose(purpose)
    });
    WorkerControlPlan::new(
        format!("clean up sub-agent worker {child_session_id}"),
        vec![command],
        locator,
        child_session_id,
    )
}

// Podman 5.7 returns the same exit status from `exists` for a missing resource
// and for a broken rootless runtime (#1708), and a health check made after the
// fact can pass once the runtime has recovered. Presence and absence therefore
// come from one successful engine listing: the listing's own exit status is the
// proof that the engine could answer. Status 0 means present, 1 means absent
// from a successful listing, and 125 means unknown. A container locator is the
// generated name or an immutable runtime ID (`verify_locator`); an ID matches
// by prefix, as `podman container exists` does.
pub(super) const PODMAN_RESOURCE_EXISTS_SCRIPT: &str = r#"podman_resource_exists() {
    [ -n "$2" ] || return 125
    case $1 in
        container) mj_listing=$(podman container ls --all --no-trunc --format '{{.ID}} {{.Names}}') || return 125 ;;
        volume) mj_listing=$(podman volume ls --format '{{.Name}}') || return 125 ;;
        *) return 125 ;;
    esac
    mj_match=0
    printf '%s\n' "$mj_listing" | awk -v kind="$1" -v want="$2" '
        { gsub(",", " ") }
        kind == "container" && index($1, want) == 1 { found = 1 }
        { for (i = 1; i <= NF; i++) if ($i == want) found = 1 }
        END { exit found ? 0 : 1 }
    ' || mj_match=$?
    case $mj_match in 0 | 1) return "$mj_match" ;; *) return 125 ;; esac
}
"#;

pub(super) const PODMAN_CONTAINER_IDENTITY_SCRIPT: &str = r#"set -eu
container=$1
session=$2
status=0
podman_resource_exists container "$container" || status=$?
case $status in
    0) ;;
    1) exit 0 ;;
    *)
        echo 'could not determine whether the Podman session container exists' >&2
        exit 1
        ;;
esac
identity=$(podman container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$container")
[ "$identity" = "true|$session" ] || {
    echo 'refusing to operate on a Podman container Mjolnir does not own for this session' >&2
    exit 2
}
"#;

// Removes one volume only after a successful listing shows it and its labels
// show this session owns it. The caller sets `set -eu` after defining this.
pub(super) const PODMAN_REMOVE_OWNED_VOLUME_SCRIPT: &str = r#"remove_owned_podman_volume() {
    mj_volume_status=0
    podman_resource_exists volume "$1" || mj_volume_status=$?
    case $mj_volume_status in
        0) ;;
        1) return 0 ;;
        *)
            echo "could not determine whether the $3 exists" >&2
            return 1
            ;;
    esac
    mj_volume_identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$1") || return 1
    [ "$mj_volume_identity" = "true|$2" ] || {
        echo "refusing to remove foreign $3 $1" >&2
        return 2
    }
    podman volume rm --force "$1" >/dev/null
}
"#;

/// Stop a Podman target without deleting its potentially large writable layer.
/// A successful return means the exact owned container is absent or not running.
pub fn quiesce_plan(locator: &TargetLocator, session_id: &str) -> Result<Option<CommandPlan>> {
    verify_locator(locator, session_id)?;
    ensure!(
        !is_borrowed(locator),
        "refusing to operate on a target borrowed from another session; act on the owning session instead"
    );
    if let TargetLocator::SshNitro {
        ssh, container_id, ..
    } = locator
    {
        return Ok(Some(CommandPlan {
            description: format!("quiesce Mjolnir session {session_id}"),
            commands: vec![nitro_quiesce_command(ssh, container_id)],
        }));
    }
    let (ssh, container_id) = match locator {
        TargetLocator::LocalPodman { container_id, .. } => (None, container_id),
        TargetLocator::SshPodman {
            ssh, container_id, ..
        } => (Some(ssh), container_id),
        _ => return Ok(None),
    };
    let script = format!(
        "{PODMAN_RESOURCE_EXISTS_SCRIPT}{PODMAN_CONTAINER_IDENTITY_SCRIPT}stop_err=$(podman stop --time 0 --ignore \"$container\" 2>&1 >/dev/null) || true\n[ -z \"$stop_err\" ] || printf '%s\\n' \"$stop_err\" >&2\n# A second successful listing must still show the container before it is read.\nstatus=0\npodman_resource_exists container \"$container\" || status=$?\ncase $status in\n    0)\n        running=$(podman container inspect --format '{{{{.State.Running}}}}' \"$container\")\n        [ \"$running\" = false ] || {{ echo 'Podman session container is still running' >&2; exit 1; }}\n        ;;\n    1) ;;\n    *)\n        echo 'could not determine whether the Podman session container stopped' >&2\n        exit 1\n        ;;\nesac\n"
    );
    let command = match ssh {
        Some(ssh) => ssh_command(
            SshTrafficClass::Control,
            ssh,
            [
                "sh",
                "-c",
                script.as_str(),
                "mj-quiesce",
                container_id,
                session_id,
            ],
        ),
        None => CommandSpec::new(
            "sh",
            [
                "-c",
                script.as_str(),
                "mj-quiesce",
                container_id,
                session_id,
            ],
        ),
    }
    .purpose("stop exact Podman session container without removing storage")
    .stage(ProvisionStage::StoppingTarget)
    .warn_on_stderr();
    Ok(Some(CommandPlan {
        description: format!("quiesce Mjolnir session {session_id}"),
        commands: vec![command],
    }))
}

/// Stop every writer in an owned container through its engine. Unlike `exec`,
/// this also proves termination when a container exists but is already stopped.
/// Podman retains its existing storage-preserving quiescence implementation.
pub fn stop_container_plan(
    locator: &TargetLocator,
    session_id: &str,
) -> Result<Option<CommandPlan>> {
    if let Some(plan) = quiesce_plan(locator, session_id)? {
        return Ok(Some(plan));
    }
    let Some(endpoint) = locator.container_endpoint() else {
        return Ok(None);
    };
    let script = match endpoint.engine {
        "container" => {
            // Apple's default list contains only running containers; a stopped
            // container remains in `list --all`. Stop only the exact recorded ID.
            // CLI contract: github.com/apple/container/blob/main/docs/command-reference.md
            r#"set -eu
container=$1
running=$(container list --quiet)
for id in $running; do
    if [ "$id" = "$container" ]; then container stop --time 0 "$container" >/dev/null; fi
done
running=$(container list --quiet)
for id in $running; do
    [ "$id" != "$container" ] || { echo 'Apple session container is still running' >&2; exit 1; }
done
"#
        }
        "docker" => {
            r#"set -eu
container=$1
session=$2
if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$container" 2>/dev/null); then
    [ "$identity" = "true|$session" ] || { echo 'refusing to stop a foreign Docker container' >&2; exit 2; }
    running=$(docker container inspect --format '{{.State.Running}}' "$container")
    case $running in
        true) docker stop --time 0 "$container" >/dev/null ;;
        false) ;;
        *) echo 'unknown Docker container execution state' >&2; exit 1 ;;
    esac
    running=$(docker container inspect --format '{{.State.Running}}' "$container")
    [ "$running" = false ] || { echo 'Docker session container is still running' >&2; exit 1; }
else
    docker info >/dev/null 2>&1 || { echo 'could not determine whether the Docker session container exists' >&2; exit 1; }
fi
"#
        }
        _ => return Ok(None),
    };
    let command = CommandSpec::new(
        "sh",
        [
            "-c",
            script,
            "mj-stop-container",
            endpoint.container_id,
            session_id,
        ],
    )
    .purpose("confirm owned container writers stopped through the engine")
    .stage(ProvisionStage::StoppingTarget);
    let command = endpoint.host_command(SshTrafficClass::Control, command);
    Ok(Some(CommandPlan {
        description: format!("stop environment container {session_id}"),
        commands: vec![command],
    }))
}

/// Remove a stopped Podman session's container and storage, in that order.
/// Over SSH the steps run as one script, so a host far from the daemon costs
/// one round trip instead of four; a step that fails stops the script before
/// the next one, and the error names the step. A local engine runs each step as
/// its own command.
pub(super) fn podman_cleanup_plan(
    locator: &TargetLocator,
    session_id: &str,
    remove_shared_cache: bool,
) -> Result<CommandPlan> {
    let (ssh, container_id, workspace_storage) = match locator {
        TargetLocator::LocalPodman {
            container_id,
            workspace_storage,
            ..
        } => (None, container_id, workspace_storage),
        TargetLocator::SshPodman {
            ssh,
            container_id,
            workspace_storage,
            ..
        } => (Some(ssh), container_id, workspace_storage),
        _ => unreachable!("Podman cleanup requires a Podman locator"),
    };
    let remove_container_script = format!(
        "{PODMAN_RESOURCE_EXISTS_SCRIPT}{PODMAN_CONTAINER_IDENTITY_SCRIPT}rm_err=$(podman rm --force --ignore \"$container\" 2>&1 >/dev/null) || true\n[ -z \"$rm_err\" ] || printf '%s\\n' \"$rm_err\" >&2\n# Confirm engine health before accepting absence.\nstatus=0\npodman_resource_exists container \"$container\" || status=$?\ncase $status in\n    1) ;;\n    0) echo 'Podman session container is still present' >&2; exit 1 ;;\n    *) echo 'could not determine whether the Podman session container was removed' >&2; exit 1 ;;\nesac\n"
    );
    let mut steps = vec![PodmanCleanupStep {
        purpose: "remove exact stopped Podman session container",
        stage: ProvisionStage::RemovingContainer,
        argv: vec![
            "sh".to_owned(),
            "-c".to_owned(),
            remove_container_script,
            "mj-remove-container".to_owned(),
            container_id.clone(),
            session_id.to_owned(),
        ],
    }];
    match workspace_storage {
        PodmanWorkspaceLocator::ContainerLayer => {}
        PodmanWorkspaceLocator::Volume { name } => {
            let script = format!(
                "{PODMAN_RESOURCE_EXISTS_SCRIPT}{PODMAN_REMOVE_OWNED_VOLUME_SCRIPT}set -eu\nremove_owned_podman_volume \"$1\" \"$2\" 'Podman workspace volume'\n"
            );
            steps.push(PodmanCleanupStep {
                purpose: "remove exact Podman session workspace volume",
                stage: ProvisionStage::RemovingStorage,
                argv: vec![
                    "sh".to_owned(),
                    "-c".to_owned(),
                    script,
                    "mj-remove-volume".to_owned(),
                    name.clone(),
                    session_id.to_owned(),
                ],
            });
        }
        PodmanWorkspaceLocator::HostPath {
            helper, resource, ..
        } => {
            let helper = join_remote_command(helper);
            let script = format!(
                r#"set -eu
resource=$1
state=$({helper} status "$resource")
case $state in
    present) {helper} destroy "$resource" ;;
    absent) ;;
    *) echo "workspace helper returned invalid status $state for $resource" >&2; exit 1 ;;
esac
[ "$({helper} status "$resource")" = absent ] || {{
    echo "workspace helper did not destroy $resource" >&2
    exit 1
}}
"#
            );
            steps.push(PodmanCleanupStep {
                purpose: "remove exact helper-managed Podman session workspace",
                stage: ProvisionStage::RemovingStorage,
                argv: vec![
                    "sh".to_owned(),
                    "-c".to_owned(),
                    script,
                    "mj-remove-host-workspace".to_owned(),
                    resource.clone(),
                ],
            });
        }
    }
    let temporary_volume = container_temporary_volume_name(container_id);
    let temporary_cleanup = format!(
        "{PODMAN_RESOURCE_EXISTS_SCRIPT}{PODMAN_REMOVE_OWNED_VOLUME_SCRIPT}set -eu\nremove_owned_podman_volume \"$1\" \"$2\" 'Podman temporary volume'\n"
    );
    steps.push(PodmanCleanupStep {
        purpose: "remove exact Podman session temporary volume",
        stage: ProvisionStage::RemovingStorage,
        argv: vec![
            "sh".to_owned(),
            "-c".to_owned(),
            temporary_cleanup,
            "mj-remove-temporary-volume".to_owned(),
            temporary_volume,
            session_id.to_owned(),
        ],
    });
    if remove_shared_cache {
        steps.push(PodmanCleanupStep {
            purpose: "remove Podman session Git cache snapshot",
            stage: ProvisionStage::CleaningCache,
            argv: vec![
                "rm".to_owned(),
                "-rf".to_owned(),
                "--".to_owned(),
                format!(".cache/mjolnir/git/sessions/{session_id}"),
            ],
        });
    }
    let commands = match ssh {
        Some(ssh) => vec![
            ssh_command_owned(
                SshTrafficClass::Control,
                ssh,
                step_script(
                    steps
                        .into_iter()
                        .map(|step| CommandStep::new(step.purpose, step.argv)),
                ),
            )
            .purpose("clean up stopped Podman session container and storage")
            .stage(ProvisionStage::RemovingContainer)
            .warn_on_stderr(),
        ],
        None => steps
            .into_iter()
            .enumerate()
            .map(|(index, step)| {
                let mut argv = step.argv;
                let command = CommandSpec::new(argv.remove(0), argv)
                    .purpose(step.purpose)
                    .stage(step.stage);
                // Only the container's removal reports warnings on success.
                if index == 0 {
                    command.warn_on_stderr()
                } else {
                    command
                }
            })
            .collect(),
    };
    Ok(CommandPlan {
        description: format!("clean up stopped Mjolnir session {session_id}"),
        commands,
    })
}

/// One removal in [`podman_cleanup_plan`], in the order it must run.
struct PodmanCleanupStep {
    purpose: &'static str,
    stage: ProvisionStage,
    argv: Vec<String>,
}

/// Confirm that a container is absent after its exact delete command failed.
/// Other target deletion commands are already idempotent: filesystem removal
/// uses `rm -rf`, Podman uses `--ignore`, and EC2 termination is an idempotent
/// API operation. Apple lists exact container IDs; Docker checks both the exact
/// container name and exact session-labeled volumes while distinguishing an
/// unavailable daemon from absence.
pub fn cleanup_target_is_confirmed_absent(
    locator: &TargetLocator,
    session_id: &str,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    verify_locator(locator, session_id)?;
    ensure!(
        !is_borrowed(locator),
        "refusing to operate on a target borrowed from another session; act on the owning session instead"
    );
    if let Some(endpoint) = locator
        .container_endpoint()
        .filter(|endpoint| endpoint.engine == "container")
    {
        return match apple_container_availability(endpoint, executor, false)? {
            TargetAvailability::Missing => Ok(true),
            TargetAvailability::Reachable => Ok(false),
            TargetAvailability::Unreachable => {
                bail!("could not confirm Apple session container is absent: SSH connection failed")
            }
        };
    }
    let command = match locator {
        TargetLocator::LocalDocker { container_id, .. }
        | TargetLocator::SshDocker { container_id, .. } => {
            let command = CommandSpec::new(
                "sh",
                [
                    "-c",
                    "if docker container inspect \"$1\" >/dev/null 2>&1; then exit 1; fi; docker info >/dev/null 2>&1 || exit 2; test -z \"$(docker volume ls --quiet --filter label=dev.mj.managed=true --filter label=dev.mj.session=$2)\"",
                    "hel-confirm-absent",
                    container_id,
                    session_id,
                ],
            )
            .purpose("confirm exact Docker session resources are absent");
            locator
                .container_endpoint()
                .expect("Docker locator")
                .host_command(SshTrafficClass::Control, command)
        }
        TargetLocator::LocalPodman {
            container_id,
            workspace_storage,
            ..
        } => podman_absence_command(None, container_id, workspace_storage, session_id),
        TargetLocator::SshPodman {
            ssh,
            container_id,
            workspace_storage,
            ..
        } => podman_absence_command(Some(ssh), container_id, workspace_storage, session_id),
        TargetLocator::SshNitro {
            ssh, container_id, ..
        } => nitro_absence_command(ssh, container_id),
        _ => return Ok(false),
    };
    let output = executor.execute(&command)?;
    match output.status {
        0 => Ok(true),
        1 => Ok(false),
        _ => bail!(
            "{} failed with status {}: {}",
            command.purpose,
            output.status,
            String::from_utf8_lossy(&output.stderr)
        ),
    }
}

pub(super) fn podman_absence_command(
    ssh: Option<&SshTarget>,
    container_id: &str,
    workspace_storage: &PodmanWorkspaceLocator,
    session_id: &str,
) -> CommandSpec {
    let storage_check = match workspace_storage {
        PodmanWorkspaceLocator::ContainerLayer => "exit 0".to_owned(),
        PodmanWorkspaceLocator::Volume { .. } => r#"podman_resource_exists volume "$3"
case $? in
    0) exit 1 ;;
    1) exit 0 ;;
    *) exit 2 ;;
esac"#
            .to_owned(),
        PodmanWorkspaceLocator::HostPath { helper, .. } => {
            let helper = join_remote_command(helper);
            format!(
                r#"state=$({helper} status "$3") || exit 2
case $state in
    absent) exit 0 ;;
    present) exit 1 ;;
    *) exit 2 ;;
esac"#
            )
        }
    };
    let script = format!(
        r#"{PODMAN_RESOURCE_EXISTS_SCRIPT}podman_resource_exists container "$1"
case $? in
    0) exit 1 ;;
    1) ;;
    *) exit 2 ;;
esac
podman_resource_exists volume "$4"
case $? in
    0) exit 1 ;;
    1) ;;
    *) exit 2 ;;
esac
{storage_check}"#
    );
    let storage = match workspace_storage {
        PodmanWorkspaceLocator::ContainerLayer => "-",
        PodmanWorkspaceLocator::Volume { name } => name,
        PodmanWorkspaceLocator::HostPath { resource, .. } => resource,
    };
    let args = vec![
        "sh".to_owned(),
        "-c".to_owned(),
        script,
        "mj-confirm-podman-absent".to_owned(),
        container_id.to_owned(),
        session_id.to_owned(),
        storage.to_owned(),
        container_temporary_volume_name(container_id),
    ];
    match ssh {
        Some(ssh) => ssh_command_owned(SshTrafficClass::Control, ssh, args),
        None => CommandSpec::new(args[0].clone(), args[1..].iter().cloned()),
    }
    .purpose("confirm exact Podman session resources are absent")
}

/// Removal follows completed managed Stop and retains the launch permits.
/// This authority does not assert containment of arbitrary detached writers.
pub struct StoppedCleanupPlan<P> {
    _proof: P,
    pub(super) plan: WorkerControlPlan,
}

/// Proof that the managed Stop of one exact worker completed and that its
/// launch permits are still held. The lifecycle code that performs the Stop
/// issues it; nothing in this module can construct one, so a removal plan
/// that skips the worker's own stop cannot be built from a guess.
pub trait StoppedWorkerProof {
    fn session_id(&self) -> &str;
    fn target(&self) -> &TargetLocator;
    fn root(&self) -> &str;
}

impl<P> StoppedCleanupPlan<P> {
    pub fn execute(
        &self,
        executor: &impl CommandExecutor,
        stager: &impl ControlWorkerStager,
    ) -> Result<Vec<CommandOutput>> {
        self.plan.execute(executor, stager)
    }
}

pub fn close_stopped_target_plan<P: StoppedWorkerProof>(proof: P) -> Result<StoppedCleanupPlan<P>> {
    ensure!(
        worker_root(proof.target(), proof.session_id())? == proof.root(),
        "stopped worker root changed"
    );
    let plan = close_plan_scoped(proof.target(), proof.session_id(), true, Some(&proof))?;
    Ok(StoppedCleanupPlan {
        _proof: proof,
        plan,
    })
}
pub fn retire_stopped_move_target_plan<P: StoppedWorkerProof>(
    proof: P,
) -> Result<StoppedCleanupPlan<P>> {
    ensure!(
        worker_root(proof.target(), proof.session_id())? == proof.root(),
        "stopped worker root changed"
    );
    let plan = close_plan_scoped(proof.target(), proof.session_id(), false, Some(&proof))?;
    Ok(StoppedCleanupPlan {
        _proof: proof,
        plan,
    })
}
pub fn stopped_borrowed_worker_cleanup_plan<P: StoppedWorkerProof>(
    proof: P,
) -> Result<StoppedCleanupPlan<P>> {
    ensure!(
        worker_root(proof.target(), proof.session_id())? == proof.root(),
        "stopped worker root changed"
    );
    let plan =
        borrowed_worker_cleanup_plan_scoped(proof.target(), proof.session_id(), Some(&proof))?;
    Ok(StoppedCleanupPlan {
        _proof: proof,
        plan,
    })
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    #[test]
    fn stopped_borrowed_cleanup_cannot_mask_worker_root_removal_failure() {
        struct Proof {
            target: TargetLocator,
            root: String,
        }

        impl StoppedWorkerProof for Proof {
            fn session_id(&self) -> &str {
                "child-123"
            }
            fn target(&self) -> &TargetLocator {
                &self.target
            }
            fn root(&self) -> &str {
                &self.root
            }
        }

        let root = "/tmp/parent's workers/child-123";
        let proof = Proof {
            target: TargetLocator::LocalBare {
                worker_root: root.into(),
            },
            root: root.into(),
        };
        let plan = stopped_borrowed_worker_cleanup_plan(proof).unwrap();
        let script = plan.plan.commands_without_staging().unwrap()[0]
            .args
            .last()
            .unwrap();
        // Emulate rm failing for the worker operand and succeeding everywhere
        // else, while recording every actual operand, including quoting.
        let script = format!(
            "rm() {{ printf '%s\\n' \"$@\"; for arg do [ \"$arg\" != {} ] || return 1; done; }}\n{script}",
            posix_quote(root),
        );
        let output = ProcessExecutor
            .execute(&CommandSpec::new("sh", ["-c", &script]))
            .unwrap();
        assert_ne!(output.status, 0);
        assert_eq!(
            String::from_utf8(output.stdout)
                .unwrap()
                .lines()
                .collect::<Vec<_>>(),
            [
                "-rf",
                "--",
                root,
                local_nested_profile_root("child-123").to_str().unwrap()
            ],
        );
    }
}
