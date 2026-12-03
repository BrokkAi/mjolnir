use super::*;
use crate::image_pull_gate::{IMAGE_MISSING_MARKER, IMAGE_MISSING_STATUS, LaunchImageGate};
use mj_core::targets::SshTrafficClass;

pub(super) const CONTAINER_GPUS_LABEL: &str = "dev.mj.container-gpus";

pub(super) fn container_gpu_args(
    engine: &str,
    gpus: &mj_core::config::ContainerGpus,
) -> Result<Vec<String>> {
    use mj_core::config::ContainerGpus;
    let mut args = Vec::new();
    match (engine, gpus) {
        ("podman", ContainerGpus::All) => {
            args.extend(["--device".into(), "nvidia.com/gpu=all".into()])
        }
        ("podman", ContainerGpus::Devices(devices)) => {
            for device in devices {
                args.extend(["--device".into(), format!("nvidia.com/gpu={device}")]);
            }
        }
        ("docker", ContainerGpus::All) => args.extend(["--gpus".into(), "all".into()]),
        ("docker", ContainerGpus::Devices(devices)) => {
            args.extend(["--gpus".into(), format!("\"device={}\"", devices.join(","))])
        }
        _ => bail!("GPU passthrough is unsupported by container engine {engine:?}"),
    }
    args.extend([
        "--label".into(),
        format!("{CONTAINER_GPUS_LABEL}={}", gpus.as_config_value()),
    ]);
    Ok(args)
}

pub(super) fn container_shm_size_args(engine: &str, bytes: i64) -> Result<Vec<String>> {
    ensure!(
        matches!(engine, "podman" | "docker"),
        "shm_size is unsupported by container engine {engine:?}"
    );
    ensure!(bytes > 0, "container shm_size must be positive");
    Ok(vec!["--shm-size".into(), bytes.to_string()])
}

pub(super) fn cdi_gpu_remediation_hint(stderr: &str) -> &'static str {
    let stderr = stderr.to_ascii_lowercase();
    if stderr.contains("cdi") && stderr.contains("nvidia.com/gpu") {
        "\nHint: generate the NVIDIA CDI specification on the container host with: sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml"
    } else {
        ""
    }
}

pub fn container_temporary_volume_name(container: &str) -> String {
    format!("{container}-tmp")
}

#[derive(Debug)]
pub struct ContainerStorage {
    pub managed_temporary_volume: bool,
    pub attachments: Vec<AdditionalMount>,
}

/// What the creation command of an SSH Podman container reported about the
/// container it made: the mounts the engine gave it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CreationObservation {
    mounts: Vec<u8>,
}

/// The observation in the output of a creation command, or `None` when the
/// command did not report one. A creation script reports it only after the
/// container is running and its HOME exists (see [`ssh_podman_started_hook`]),
/// so its presence also says the HOME step is done.
pub fn creation_observation(output: &CommandOutput) -> Option<CreationObservation> {
    String::from_utf8_lossy(&output.stdout)
        .lines()
        .find_map(|line| line.strip_prefix(CONTAINER_MOUNTS_PREFIX))
        .map(|mounts| CreationObservation {
            mounts: mounts.as_bytes().to_vec(),
        })
}

pub fn inspect_container_storage(
    locator: &TargetLocator,
    attachments: &[AdditionalMount],
    executor: &impl CommandExecutor,
) -> Result<ContainerStorage> {
    inspect_container_storage_observed(locator, attachments, None, executor)
}

/// [`inspect_container_storage`] that reads the mounts from `observed`, which
/// the creation of this same container reported, instead of asking the engine.
pub fn inspect_container_storage_observed(
    locator: &TargetLocator,
    attachments: &[AdditionalMount],
    observed: Option<&CreationObservation>,
    executor: &impl CommandExecutor,
) -> Result<ContainerStorage> {
    // The engine's full `container inspect` JSON carries the mounts too, so a
    // sandbox is read from that instead of a `--format` template.
    if let TargetLocator::SshNitro {
        ssh, container_id, ..
    } = locator
    {
        // The session may still record attachments the user chose; a launch
        // dropped them (with a notice), so the sandbox has none to verify.
        let command = nitro_inspect_command(ssh, container_id);
        let output = executor.execute(&command)?;
        ensure!(
            output.status == 0,
            "inspect session container storage failed: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        #[derive(serde::Deserialize)]
        #[serde(rename_all = "PascalCase")]
        struct Inspected {
            #[serde(default)]
            mounts: Vec<InspectedMount>,
        }
        #[derive(serde::Deserialize)]
        #[serde(rename_all = "PascalCase")]
        struct InspectedMount {
            #[serde(default)]
            name: String,
            destination: PathBuf,
        }
        let inspected: Vec<Inspected> = serde_json::from_slice(&output.stdout)
            .context("decode session container inspection")?;
        let [inspected] = inspected.as_slice() else {
            bail!(
                "container inspection returned {} sandboxes instead of one",
                inspected.len()
            );
        };
        return Ok(ContainerStorage {
            managed_temporary_volume: inspected.mounts.iter().any(|mount| {
                mount.destination == Path::new("/tmp")
                    && mount.name == container_temporary_volume_name(container_id)
            }),
            attachments: Vec::new(),
        });
    }
    let (engine, container, ssh) = match locator {
        TargetLocator::LocalPodman { container_id, .. } => ("podman", container_id, None),
        TargetLocator::LocalDocker { container_id, .. } => ("docker", container_id, None),
        TargetLocator::SshPodman {
            container_id, ssh, ..
        } => ("podman", container_id, Some(ssh)),
        TargetLocator::SshDocker {
            container_id, ssh, ..
        } => ("docker", container_id, Some(ssh)),
        _ => {
            return Ok(ContainerStorage {
                managed_temporary_volume: false,
                attachments: if locator.container_engine() == Some("container") {
                    attachments
                        .iter()
                        .cloned()
                        .map(|mut mount| {
                            mount.access = mount.access.without_overlay();
                            mount
                        })
                        .collect()
                } else {
                    Vec::new()
                },
            });
        }
    };
    let output = match observed {
        Some(observed) => CommandOutput {
            status: 0,
            stdout: observed.mounts.clone(),
            stderr: Vec::new(),
        },
        None => {
            let command = CommandSpec::new(
                engine,
                [
                    "container",
                    "inspect",
                    "--format",
                    "{{json .Mounts}}",
                    container,
                ],
            )
            .purpose("inspect session container storage");
            let command = match ssh {
                Some(ssh) => command_over_ssh(SshTrafficClass::Control, command, ssh),
                None => command,
            };
            executor.execute(&command)?
        }
    };
    ensure!(
        output.status == 0,
        "inspect session container storage failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct Mount {
        #[serde(default)]
        name: String,
        destination: PathBuf,
        #[serde(rename = "RW")]
        writable: bool,
    }
    let mounts: Vec<Mount> =
        serde_json::from_slice(&output.stdout).context("decode session container mounts")?;
    let attachments = attachments
        .iter()
        .map(|attachment| {
            let actual = mounts
                .iter()
                .find(|mount| mount.destination == attachment.destination)
                .with_context(|| {
                    format!(
                        "external attachment {} is missing from container {container}",
                        attachment.destination.display()
                    )
                })?;
            let mut attachment = attachment.clone();
            // The engine owns the effective permissions: provisioning can
            // downgrade a requested overlay without changing the saved choice.
            if !actual.writable {
                attachment.access = MountAccess::Ro;
            }
            Ok(attachment)
        })
        .collect::<Result<Vec<_>>>()?;
    Ok(ContainerStorage {
        managed_temporary_volume: mounts.iter().any(|mount| {
            mount.destination == Path::new("/tmp")
                && mount.name == container_temporary_volume_name(container)
        }),
        attachments,
    })
}

// Podman exec leaves `--user` unset, so each container's stored configured user
// controls initialization as well as later worker commands.
// Shared by all Podman workspace policies and Docker attachment launches.
// Storage is released only after its owning container has been removed.
pub(super) const TEMPORARY_VOLUME_FUNCTIONS: &str = r#"
prepare_temporary_volume() {
    [ -n "$temporary_volume" ] || return 0
    if ! identity=$("$engine" volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$temporary_volume" 2>/dev/null); then
        "$engine" volume create --driver local --label "dev.mj.managed=true" --label "dev.mj.session=$session" "$temporary_volume" >/dev/null
        # Another process may have created the name between the two commands;
        # the engine then succeeds without applying these labels.
        identity=$("$engine" volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$temporary_volume")
    fi
    [ "$identity" = "true|$session" ] || {
        echo "refusing foreign $engine temporary volume $temporary_volume" >&2
        return 1
    }
}
remove_temporary_volume() {
    [ -n "$temporary_volume" ] || return 0
    if identity=$("$engine" volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$temporary_volume" 2>/dev/null); then
        [ "$identity" = "true|$session" ] || {
            echo "refusing to remove foreign $engine temporary volume $temporary_volume" >&2
            return 1
        }
        "$engine" volume rm --force "$temporary_volume" >/dev/null
    else
        "$engine" info >/dev/null
    fi
}
remove_failed_container() {
    if identity=$("$engine" container inspect --format '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}' "$container" 2>/dev/null); then
        [ "$identity" = "true|$session" ] || {
            echo "refusing to remove foreign $engine container $container" >&2
            return 1
        }
        "$engine" rm --force "$container" >/dev/null
    else
        "$engine" info >/dev/null
    fi
}
after_container_started() { :; }
start_container() {
    "$@"
    if [ -n "$temporary_volume" ]; then
        if [ -n "$exec_user" ]; then
            "$engine" exec --user "$exec_user" "$container" sh -c 'set -eu; chown 0:0 /tmp; chmod 1777 /tmp'
        else
            "$engine" exec "$container" sh -c 'set -eu; chown 0:0 /tmp; chmod 1777 /tmp'
        fi
    fi
    after_container_started
}
"#;

/// What the creation script of an SSH Podman container prints on stdout after
/// the container id: the container's mounts, as the one line
/// `MJ_CONTAINER_MOUNTS=<json>`. The script reads them in the same SSH command
/// that creates the container, because the launch needs them before it starts
/// the worker.
pub const CONTAINER_MOUNTS_PREFIX: &str = "MJ_CONTAINER_MOUNTS=";

/// Steps an SSH Podman creation runs once the container is up, in the same
/// script and under the same rollback: the user's HOME is made to exist
/// ([`CONTAINER_HOME_INIT_STEPS`]), then the container's mounts are reported.
/// A failure of either removes the container and its new volumes, as a
/// failure of the start itself does.
fn ssh_podman_started_hook() -> String {
    format!(
        r#"mj_home_engine() {{ "$engine" "$@"; }}
after_container_started() {{
{CONTAINER_HOME_INIT_STEPS}mounts=$("$engine" container inspect --format '{{{{json .Mounts}}}}' "$container")
printf '{CONTAINER_MOUNTS_PREFIX}%s\n' "$mounts"
}}
"#
    )
}

fn container_launch_script(engine: &str, script: &str) -> String {
    launch_script(engine, script, "")
}

/// [`container_launch_script`] with `before_script` between the shared
/// functions and `script`: shell text that redefines those functions or checks
/// the launch's preconditions before anything is created.
fn launch_script(engine: &str, script: &str, before_script: &str) -> String {
    let exec_user = if engine == "docker" { "0" } else { "" };
    format!(
        "set -eu\nengine={engine}\nexec_user={exec_user}\n{TEMPORARY_VOLUME_FUNCTIONS}\n{before_script}\n{script}"
    )
}

fn temporary_volume_argument(name: &str, mounts: &[AdditionalMount]) -> String {
    if mounts
        .iter()
        .any(|mount| mount.destination == Path::new("/tmp"))
    {
        String::new()
    } else {
        container_temporary_volume_name(name)
    }
}

/// Shared by provisioning and replacements on retained storage.
pub(super) fn container_capabilities(engine: &str) -> &'static [&'static str] {
    match engine {
        "podman" => &["PERFMON"],
        _ => &[],
    }
}

/// Security options Mjolnir itself puts on a session container. The retained
/// container guard and the replacement builder both read this list so a
/// storage-preserving upgrade cannot silently drop an option the new container
/// needs.
pub(super) fn container_security_opts(engine: &str) -> &'static [&'static str] {
    match engine {
        // Host bind mounts carry the host's SELinux label (`cache_home_t` or
        // `user_home_t`), which a `container_t` process is denied. Relabeling
        // the shared mbx cache on every start would walk every object in it,
        // and Docker targets already run without that separation; keep the
        // rootless user namespace and drop only the SELinux layer that cannot
        // see these mounts.
        "podman" => &["label=disable"],
        _ => &[],
    }
}

pub(super) fn container_run(
    engine: &str,
    template: &ContainerTemplate,
    name: &str,
    session_id: &str,
    instance: &str,
    additional_mounts: &[AdditionalMount],
    workspace_root: &str,
) -> Result<CommandSpec> {
    Ok(CommandSpec::new(
        engine,
        container_run_args(
            engine,
            template,
            name,
            session_id,
            instance,
            additional_mounts,
            None,
            workspace_root,
            true,
        )?,
    )
    .purpose("start session container")
    .stage(ProvisionStage::Provisioning)
    .creates_target())
}

pub(super) const PODMAN_VOLUME_RUN_SCRIPT: &str = r#"set -eu
session=$1
container=$2
volume=$3
temporary_volume=$4
shift 4
cleanup() {
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" -ne 0 ]; then
        if remove_failed_container; then
            remove_temporary_volume || echo "Podman temporary storage cleanup failed for session $session" >&2
            if [ -n "$volume" ] && identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$volume" 2>/dev/null) && [ "$identity" = "true|$session" ]; then
                podman volume rm --force "$volume" >/dev/null || echo "Podman workspace cleanup failed for session $session" >&2
            fi
        else
            echo "Podman container cleanup failed; retained storage for session $session" >&2
        fi
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
prepare_temporary_volume
if [ -z "$volume" ]; then
    start_container "$@"
    exit 0
elif identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$volume" 2>/dev/null); then
    [ "$identity" = "true|$session" ] || {
        echo "refusing foreign Podman volume $volume" >&2
        exit 1
    }
else
    podman volume create --label "dev.mj.managed=true" --label "dev.mj.session=$session" "$volume" >/dev/null
    # Another process may have created the name between the two commands; the
    # engine then succeeds without applying these labels.
    identity=$(podman volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$volume")
    [ "$identity" = "true|$session" ] || {
        echo "Podman volume $volume does not carry the expected Mjolnir identity" >&2
        exit 1
    }
fi
start_container "$@"
"#;

pub(super) fn podman_host_helper_run_script(helper: &[String]) -> String {
    let helper = join_remote_command(helper);
    format!(
        r#"set -eu
session=$1
container=$2
resource=$3
temporary_volume=$4
shift 4
cleanup() {{
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" -ne 0 ]; then
        if remove_failed_container; then
            remove_temporary_volume || echo "Podman temporary storage cleanup failed for session $session" >&2
            {helper} destroy "$resource" >/dev/null || echo "Podman workspace cleanup failed for session $session" >&2
        else
            echo "Podman container cleanup failed; retained storage for session $session" >&2
        fi
    fi
    exit "$status"
}}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
prepare_temporary_volume
state=$({helper} status "$resource")
case $state in
    absent) {helper} create "$resource" ;;
    present) ;;
    *) echo "workspace helper returned invalid status $state for $resource" >&2; exit 1 ;;
esac
[ "$({helper} status "$resource")" = present ] || {{
    echo "workspace helper did not create $resource" >&2
    exit 1
}}
start_container "$@"
"#
    )
}

pub(super) fn podman_container_run(
    template: &ContainerTemplate,
    name: &str,
    session_id: &str,
    instance: &str,
    additional_mounts: &[AdditionalMount],
    ssh: Option<&SshTarget>,
    workspace_root: &str,
) -> Result<CommandSpec> {
    podman_container_run_gated(
        template,
        name,
        session_id,
        instance,
        additional_mounts,
        ssh,
        workspace_root,
        LaunchImageGate::Exclusive,
    )
}

/// The shell text that makes a creation report an absent image instead of
/// downloading it: status [`IMAGE_MISSING_STATUS`] and
/// [`IMAGE_MISSING_MARKER`] on stderr, before anything is created. Only an
/// exit status of 1 from `image exists` means absent; any other failure is the
/// engine's own and is reported as such.
fn image_presence_check(image: &str) -> String {
    format!(
        r#"mj_image={}
if "$engine" image exists "$mj_image"; then :; else
    status=$?
    if [ "$status" -eq 1 ]; then
        echo '{IMAGE_MISSING_MARKER}' >&2
        exit {IMAGE_MISSING_STATUS}
    fi
    exit "$status"
fi
"#,
        mj_core::targets::posix_quote(image)
    )
}

/// [`podman_container_run`] for a creation that holds the image lock as `gate`
/// says. [`LaunchImageGate::SharedPullOnMiss`] never lets `podman run`
/// download the image: the script reports an absent image, and the launch
/// downloads it under the exclusive lock and runs the script again. On an
/// SSH host the script also finishes what a launch needs from the new container
/// (see [`ssh_podman_started_hook`]).
// Each argument is an independent input of one container's creation; the
// owning instance's identity is one more of them.
#[allow(clippy::too_many_arguments)]
pub(super) fn podman_container_run_gated(
    template: &ContainerTemplate,
    name: &str,
    session_id: &str,
    instance: &str,
    additional_mounts: &[AdditionalMount],
    ssh: Option<&SshTarget>,
    workspace_root: &str,
    gate: LaunchImageGate,
) -> Result<CommandSpec> {
    let workspace = podman_workspace_locator_named(template, name)?;
    let mut run_args = container_run_args(
        "podman",
        template,
        name,
        session_id,
        instance,
        additional_mounts,
        Some(&workspace),
        workspace_root,
        true,
    )?;
    let mut before_script = String::new();
    if gate == LaunchImageGate::SharedPullOnMiss {
        // The default policy is the one that downloads a missing image, and
        // it adds no flag of its own.
        ensure!(
            !run_args.iter().any(|arg| arg.starts_with("--pull")),
            "a creation that may not download its image must not choose a pull policy"
        );
        let detach = run_args
            .iter()
            .position(|arg| arg == "--detach")
            .context("the Podman run arguments have no --detach")?;
        run_args.insert(detach, "--pull=never".to_owned());
        before_script.push_str(&image_presence_check(&template.image));
    }
    if ssh.is_some() {
        before_script.push_str(&ssh_podman_started_hook());
    }
    let mut wrapped = match &workspace {
        PodmanWorkspaceLocator::ContainerLayer | PodmanWorkspaceLocator::Volume { .. } => {
            let volume = match &workspace {
                PodmanWorkspaceLocator::Volume { name } => name.clone(),
                _ => String::new(),
            };
            let mut command = vec![
                "sh".to_owned(),
                "-c".to_owned(),
                launch_script("podman", PODMAN_VOLUME_RUN_SCRIPT, &before_script),
                "mj-podman-run".to_owned(),
                session_id.to_owned(),
                name.to_owned(),
                volume,
                temporary_volume_argument(name, additional_mounts),
                "podman".to_owned(),
            ];
            command.extend(run_args);
            command
        }
        PodmanWorkspaceLocator::HostPath {
            helper, resource, ..
        } => {
            let mut command = vec![
                "sh".to_owned(),
                "-c".to_owned(),
                launch_script(
                    "podman",
                    &podman_host_helper_run_script(helper),
                    &before_script,
                ),
                "mj-podman-run".to_owned(),
                session_id.to_owned(),
                name.to_owned(),
                resource.clone(),
                temporary_volume_argument(name, additional_mounts),
                "podman".to_owned(),
            ];
            command.extend(run_args);
            command
        }
    };
    let command = match ssh {
        Some(ssh) => ssh_command_owned(SshTrafficClass::Control, ssh, wrapped),
        None => {
            let program = wrapped.remove(0);
            CommandSpec::new(program, wrapped)
        }
    };
    let purpose = match (&workspace, ssh) {
        (PodmanWorkspaceLocator::ContainerLayer, Some(_)) => "start remote Podman container",
        (PodmanWorkspaceLocator::ContainerLayer, None) => "start session container",
        (_, Some(_)) => "start remote Podman container with isolated workspace storage",
        (_, None) => "start Podman container with isolated workspace storage",
    };
    Ok(command
        .purpose(purpose)
        .stage(ProvisionStage::Provisioning)
        .creates_target())
}

pub(super) const DOCKER_OVERLAY_RUN_SCRIPT: &str = r#"set -eu
session=$1
container=$2
image=$3
pull=$4
temporary_volume=$5
shift 5
helper="$container-mount-init"
volumes=
backings=
remove_helper() {
    if identity=$(docker container inspect --format '{{index .Config.Labels "dev.mj.attachment-helper"}}|{{index .Config.Labels "dev.mj.session"}}' "$helper" 2>/dev/null); then
        [ "$identity" = "true|$session" ] || {
            echo "refusing foreign Docker attachment helper $helper" >&2
            return 1
        }
        docker rm --force "$helper" >/dev/null
    else
        docker info >/dev/null
    fi
}
cleanup() {
    status=$?
    trap - EXIT HUP INT TERM
    if [ "$status" -ne 0 ]; then
        released=true
        remove_helper || released=false
        remove_failed_container || released=false
        if [ "$released" = true ]; then
            remove_temporary_volume || released=false
        fi
        if [ "$released" = true ]; then
            for volume in $volumes; do
                docker volume rm --force "$volume" >/dev/null || released=false
            done
        fi
        if [ "$released" = true ]; then
            for backing in $backings; do
                docker volume rm --force "$backing" >/dev/null || released=false
            done
        fi
        if [ "$released" != true ]; then
            echo "Docker attachment cleanup failed; retained backing storage for session $session" >&2
        fi
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
prepare_temporary_volume
owned_volume() {
    identity=$(docker volume inspect --format '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}' "$1")
    [ "$identity" = "true|$session" ] || {
        echo "refusing foreign Docker volume $1" >&2
        return 1
    }
}
remove_helper
while [ "$1" != -- ]; do
    ordinal=$1
    source=$2
    volume=$3
    shift 3
    backing="$volume-backing"
    if docker volume inspect "$volume" >/dev/null 2>&1; then
        owned_volume "$volume"
        owned_volume "$backing"
        volumes="$volumes $volume"
        backings="$backings $backing"
        continue
    fi
    if ! docker volume inspect "$backing" >/dev/null 2>&1; then
        docker volume create --driver local \
            --label "dev.mj.managed=true" --label "dev.mj.session=$session" \
            --label "dev.mj.attachment-backing=true" "$backing" >/dev/null
    fi
    owned_volume "$backing"
    backings="$backings $backing"
    docker run --name "$helper" --pull="$pull" --network none --user 0 \
        --label "dev.mj.attachment-helper=true" --label "dev.mj.session=$session" \
        --volume "$backing:/mj-attachment" \
        --mount "type=bind,source=$source,target=/mj-source,readonly" \
        --entrypoint sh "$image" -c '
            set -eu
            mkdir -p /mj-attachment/upper /mj-attachment/work
            chown "$(stat -c %u:%g /mj-source)" /mj-attachment/upper
            chmod "$(stat -c %a /mj-source)" /mj-attachment/upper
        ' >/dev/null
    remove_helper
    root=$(docker volume inspect --format '{{.Mountpoint}}' "$backing")
    case $root in /*) ;; *) echo "invalid Docker backing volume mountpoint: $root" >&2; exit 1 ;; esac
    upper="$root/upper"
    work="$root/work"
    docker volume create \
        --driver local \
        --label "dev.mj.managed=true" \
        --label "dev.mj.session=$session" \
        --opt type=overlay \
        --opt device=overlay \
        --opt "o=lowerdir=$source,upperdir=$upper,workdir=$work" \
        "$volume" >/dev/null
    owned_volume "$volume"
    volumes="$volumes $volume"
done
shift
start_container "$@"
"#;

pub(super) fn docker_overlay_volume_name(container_name: &str, ordinal: usize) -> String {
    format!("{container_name}-mount-{ordinal}")
}

pub(super) fn docker_pull_policy(template: &ContainerTemplate) -> &'static str {
    match template.pull_policy.at_launch(&template.image) {
        ImagePullPolicy::Auto => unreachable!("at_launch resolves auto"),
        ImagePullPolicy::Always | ImagePullPolicy::Newer => "always",
        ImagePullPolicy::Missing => "missing",
        ImagePullPolicy::Never => "never",
    }
}

pub(super) fn docker_container_run(
    template: &ContainerTemplate,
    name: &str,
    session_id: &str,
    instance: &str,
    additional_mounts: &[AdditionalMount],
    workspace_root: &str,
) -> Result<CommandSpec> {
    let run_args = container_run_args(
        "docker",
        template,
        name,
        session_id,
        instance,
        additional_mounts,
        None,
        workspace_root,
        true,
    )?;
    let overlaid = additional_mounts
        .iter()
        .enumerate()
        .filter(|(_, mount)| mount.access == MountAccess::Cow)
        .collect::<Vec<_>>();
    let mut args = vec![
        "-c".to_owned(),
        container_launch_script("docker", DOCKER_OVERLAY_RUN_SCRIPT),
        "hel-docker-run".to_owned(),
        session_id.to_owned(),
        name.to_owned(),
        template.image.clone(),
        docker_pull_policy(template).to_owned(),
        temporary_volume_argument(name, additional_mounts),
    ];
    for (ordinal, mount) in overlaid {
        args.extend([
            ordinal.to_string(),
            mount.source.to_string_lossy().into_owned(),
            docker_overlay_volume_name(name, ordinal),
        ]);
    }
    args.extend(["--".to_owned(), "docker".to_owned()]);
    args.extend(run_args);
    let purpose = if additional_mounts
        .iter()
        .any(|mount| mount.access == MountAccess::Cow)
    {
        "start Docker session container with isolated attachments"
    } else {
        "start session container"
    };
    Ok(CommandSpec::new("sh", args)
        .purpose(purpose)
        .stage(ProvisionStage::Provisioning)
        .creates_target())
}

/// Podman's `--pull` flag for this template, or `None` when the resolved
/// policy is Podman's own default. Every `podman run` Hel issues for a
/// template uses this one answer.
pub(super) fn podman_pull_argument(template: &ContainerTemplate) -> Option<String> {
    let pull_policy = template.pull_policy.at_launch(&template.image);
    (pull_policy != ImagePullPolicy::Missing)
        .then(|| format!("--pull={}", pull_policy.podman_value()))
}

/// Processes and threads a Mjolnir session container may hold.
///
/// Podman and Docker default to 2048, which was never a choice Mjolnir made
/// and is far too small for what it puts in one container. Measured on a
/// local Podman target: one session's tree is about 700 threads, because its
/// worker, its ACP supervisor and the harness's own Node process each hold a
/// thread pool sized to the host's CPU count. Two sessions in a container had
/// already taken 1521 of the 2048, and a parent may hold six sub-agent
/// children by default, which needs roughly 4,900.
///
/// Past the limit every `fork` fails with EAGAIN, which reached users as
/// "sh: 1: Cannot fork", as "Resource temporarily unavailable" launching the
/// ACP bridge, and as sub-agent starts that simply never reported a harness
/// inside their 300-second wait. A limit is not a reservation, so this costs
/// nothing until the container actually needs the room.
const CONTAINER_PIDS_LIMIT: u32 = 8192;

/// The pids-limit flag for a Mjolnir-created container, unless the template
/// already sets one: an operator who chose a number keeps it.
fn container_pids_limit_args(engine: &str, template: &ContainerTemplate) -> Vec<String> {
    if !matches!(engine, "podman" | "docker") {
        return Vec::new();
    }
    if template
        .extra_run_args
        .iter()
        .any(|argument| argument.starts_with("--pids-limit"))
    {
        return Vec::new();
    }
    vec![format!("--pids-limit={CONTAINER_PIDS_LIMIT}")]
}

/// The command that keeps a Podman or Docker session container alive.
///
/// With `--init`, PID 1 is the engine's init and its only child is this
/// `sleep`. The init forwards SIGTERM and similar signals to that child, and
/// the child's exit stops the container and the worker with it. An agent that
/// walks a build's parent chain (`ps -o ppid=`) and kills what it finds reaches
/// PID 1 this way. So `sleep` starts with every catchable signal whose default
/// action ends or stops it set to ignore, and an ignored signal stays ignored
/// across `exec`. The numbers are Linux's: HUP INT QUIT ILL TRAP ABRT BUS FPE
/// USR1 SEGV USR2 PIPE ALRM TERM STKFLT TSTP TTIN TTOU XCPU XFSZ VTALRM PROF
/// IO PWR SYS. The kernel already drops SIGKILL and SIGSTOP that a process in
/// the container sends to PID 1. The run arguments set `--stop-signal KILL`
/// so that stopping or removing the container does not wait out the grace
/// period for a signal that is now ignored.
pub(super) const KEEPALIVE_SCRIPT: &str = "trap '' 1 2 3 4 5 6 7 8 10 11 12 13 14 15 16 20 21 22 24 25 26 27 29 30 31; exec sleep infinity";

// Every argument is an independent input the engine needs: the template, the
// resource identity, the mounts, and the workspace the session runs in.
#[allow(clippy::too_many_arguments)]
pub(super) fn container_run_args(
    engine: &str,
    template: &ContainerTemplate,
    name: &str,
    session_id: &str,
    instance: &str,
    additional_mounts: &[AdditionalMount],
    podman_workspace: Option<&PodmanWorkspaceLocator>,
    workspace_root: &str,
    initialize_workspace: bool,
) -> Result<Vec<String>> {
    validate_additional_mounts(additional_mounts)?;
    let mut args = vec!["run".to_owned()];
    if let Some(gpus) = &template.gpus {
        args.extend(container_gpu_args(
            engine,
            &mj_core::config::parse_container_gpus(gpus)?,
        )?);
    }
    if let Some(size) = &template.shm_size {
        args.extend(container_shm_size_args(
            engine,
            mj_core::config::container_shm_size(size)?,
        )?);
    }
    if engine == "podman" {
        args.extend(podman_pull_argument(template));
        // PID 1 is `sleep infinity`, which reaps nothing, so every exec that
        // outlives its parent leaves a zombie behind. Apple's `container`
        // engine is left alone: its support for `--init` and `--stop-signal`
        // is unverified, and its PID 1 is `sleep` itself, which the kernel
        // shields from signals sent from inside the container.
        args.push("--init".to_owned());
        args.extend(["--stop-signal".to_owned(), "KILL".to_owned()]);
    } else if engine == "docker" {
        let pull = docker_pull_policy(template);
        args.push(format!("--pull={pull}"));
        args.push("--init".to_owned());
        args.extend(["--stop-signal".to_owned(), "KILL".to_owned()]);
    }
    args.extend(container_pids_limit_args(engine, template));
    args.extend(["--detach".to_owned(), "--name".to_owned(), name.to_owned()]);
    args.extend(managed_resource_identity_args(
        ManagedResourceKind::Container,
        session_id,
        instance,
    ));
    args.extend(template.extra_run_args.clone());
    args.extend(
        container_capabilities(engine)
            .iter()
            .map(|capability| format!("--cap-add={capability}")),
    );
    if engine == "podman" {
        // Rootless Podman maps container uid 0 to the host user. Keeping the
        // image user's uid mapping would force Podman to chown every image
        // layer on storage drivers that cannot shift ids. Keep these after
        // custom args so the session identity and HOME remain deliberate.
        args.extend([
            "--user".to_owned(),
            "0:0".to_owned(),
            "--env".to_owned(),
            "HOME=/home/hel".to_owned(),
        ]);
        for option in container_security_opts(engine) {
            args.extend(["--security-opt".to_owned(), (*option).to_owned()]);
        }
    }
    let temporary_volume = temporary_volume_argument(name, additional_mounts);
    if !temporary_volume.is_empty() {
        match engine {
            // No `nocopy`: Podman passes it to the OCI runtime as bind-mount
            // data, which runc rejects. The volume is new, so copy-up is
            // harmless, and `start_container` resets /tmp ownership and mode.
            "podman" => args.extend(["--volume".to_owned(), format!("{temporary_volume}:/tmp:rw")]),
            "docker" => args.extend([
                "--mount".to_owned(),
                format!("type=volume,source={temporary_volume},target=/tmp,volume-nocopy"),
            ]),
            _ => {}
        }
    }
    if engine == "podman" {
        match podman_workspace.unwrap_or(&PodmanWorkspaceLocator::ContainerLayer) {
            PodmanWorkspaceLocator::ContainerLayer => {}
            // `:U` chowns the volume to container root, which maps to the host
            // user in rootless Podman's default namespace.
            PodmanWorkspaceLocator::Volume { name } => args.extend([
                "--volume".to_owned(),
                format!(
                    "{name}:{workspace_root}:rw{}",
                    if initialize_workspace { ",U" } else { "" }
                ),
            ]),
            // The host directory belongs to the host user, which rootless
            // Podman's default namespace maps to container uid 0.
            PodmanWorkspaceLocator::HostPath { path, .. } => {
                args.extend(["--volume".to_owned(), format!("{path}:{workspace_root}:rw")])
            }
        }
    }
    for (ordinal, mount) in additional_mounts.iter().enumerate() {
        let source = mount.source.to_string_lossy();
        let destination = mount.destination.to_string_lossy();
        match engine {
            "podman" => {
                let mode = match mount.access {
                    MountAccess::Ro => "ro",
                    MountAccess::Cow => "O",
                    MountAccess::Rw => "rw",
                };
                args.extend([
                    "--volume".to_owned(),
                    format!("{source}:{destination}:{mode}"),
                ]);
            }
            "docker" => {
                let source = if mount.access == MountAccess::Cow {
                    docker_overlay_volume_name(name, ordinal)
                } else {
                    source.into_owned()
                };
                let suffix = if mount.access == MountAccess::Ro {
                    ":ro"
                } else {
                    ""
                };
                args.extend([
                    "--volume".to_owned(),
                    format!("{source}:{destination}{suffix}"),
                ]);
            }
            // Apple's runtime has no copy-on-write overlay, so those mounts
            // stay read-only rather than silently writing through.
            "container" => args.extend([
                "--mount".to_owned(),
                if mount.access == MountAccess::Rw {
                    format!("type=bind,source={source},target={destination}")
                } else {
                    format!("type=bind,source={source},target={destination},readonly")
                },
            ]),
            _ => bail!("additional mounts are unsupported for container engine {engine:?}"),
        }
    }
    args.push(template.image.clone());
    if matches!(engine, "podman" | "docker") {
        args.extend([
            "sh".to_owned(),
            "-c".to_owned(),
            KEEPALIVE_SCRIPT.to_owned(),
        ]);
    } else {
        args.extend(["sleep".to_owned(), "infinity".to_owned()]);
    }
    Ok(args)
}

pub(super) fn apple_image_prepare_commands(template: &ContainerTemplate) -> Vec<CommandSpec> {
    let command = match template.pull_policy.resolve(&template.image) {
        ImagePullPolicy::Always | ImagePullPolicy::Newer => {
            CommandSpec::new("container", ["image", "pull", template.image.as_str()])
                .purpose(format!("refresh container image {}", template.image))
        }
        ImagePullPolicy::Never => {
            CommandSpec::new("container", ["image", "inspect", template.image.as_str()])
                .purpose(format!("find pinned container image {}", template.image))
        }
        ImagePullPolicy::Missing => return Vec::new(),
        ImagePullPolicy::Auto => unreachable!("auto pull policy must resolve"),
    };
    vec![command.stage(ProvisionStage::Provisioning)]
}

pub(super) fn at_boundary(
    class: SshTrafficClass,
    boundary: ExecutionBoundary<'_>,
    args: Vec<String>,
) -> CommandSpec {
    match boundary {
        ExecutionBoundary::Direct => CommandSpec::new(args[0].clone(), args[1..].iter().cloned()),
        ExecutionBoundary::Container {
            engine,
            container_id,
        } => container_exec(engine, container_id, args),
        ExecutionBoundary::Ssh(ssh) => ssh_command_owned(class, ssh, args),
        ExecutionBoundary::SshContainer {
            engine,
            ssh,
            container_id,
        } => {
            let mut remote = engine_argv(engine);
            remote.extend(["exec".to_owned(), "-i".to_owned(), container_id.to_owned()]);
            remote.extend(args);
            ssh_command_owned(class, ssh, remote)
        }
    }
}

#[cfg(test)]
mod pids_limit_tests {
    use super::*;

    /// A session container holds a parent and its sub-agent children, each with a
    /// worker, an ACP supervisor and a harness process that all size their thread
    /// pools to the host. The engine default of 2048 fits about two sessions, so
    /// Mjolnir asks for room for the concurrency it allows (#1065).
    // Hard-won: #1065: Concurrent child launches must have more than the engine’s default process slots.
    #[test]
    fn a_session_container_asks_for_more_processes_than_the_engine_default() {
        for engine in ["podman", "docker"] {
            let args = container_run_args(
                engine,
                &pids_limit_template(Vec::new()),
                "mj-test",
                "0123456789abcdef0123456789abcdef",
                "test-instance",
                &[],
                None,
                "/workspace",
                true,
            )
            .unwrap();
            assert!(
                args.iter().any(|argument| argument == "--pids-limit=8192"),
                "{engine} run args must raise the process limit: {args:?}"
            );
        }
    }

    /// An operator who chose a number keeps it.
    #[test]
    fn a_configured_process_limit_is_left_alone() {
        let args = container_run_args(
            "podman",
            &pids_limit_template(vec!["--pids-limit=256".to_owned()]),
            "mj-test",
            "0123456789abcdef0123456789abcdef",
            "test-instance",
            &[],
            None,
            "/workspace",
            true,
        )
        .unwrap();

        assert!(args.iter().any(|argument| argument == "--pids-limit=256"));
        assert_eq!(
            args.iter()
                .filter(|argument| argument.starts_with("--pids-limit"))
                .count(),
            1,
            "{args:?}"
        );
    }

    fn pids_limit_template(extra_run_args: Vec<String>) -> ContainerTemplate {
        ContainerTemplate {
            gpus: None,
            shm_size: None,
            build_cache: None,
            image: "example.invalid/agent:latest".into(),
            pull_policy: Default::default(),
            workspace_storage: Default::default(),
            extra_run_args,
        }
    }
}
