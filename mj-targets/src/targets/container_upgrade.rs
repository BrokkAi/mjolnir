//! Container replacement has no storage-destruction capability. In particular,
//! none of these commands use provisioning traps, close plans, or `rm -v`.
use super::*;
use mj_core::targets::SshTrafficClass;
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RetainedContainer {
    pub locator: TargetLocator,
    pub source_id: String,
    pub name: String,
    pub backup_name: String,
    pub current_image: String,
    current_image_id: String,
    pub target_image: String,
    pub prepared_image: Option<String>,
    pub image_pin_reserved: bool,
    selected_image_id: Option<String>,
    control_state: Option<ControlState>,
    pub control_state_restored: bool,
    pub operation_id: String,
    mounts: Vec<RetainedMount>,
    user: String,
    environment: Vec<String>,
    working_directory: String,
    #[serde(default)]
    gpus: Option<mj_core::config::ContainerGpus>,
    #[serde(default)]
    shm_size: i64,
    memory: i64,
    nano_cpus: i64,
    pids_limit: i64,
    network_mode: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
struct ControlState {
    root: String,
    staging_directory: String,
    excludes: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
struct RetainedMount {
    kind: String,
    source: String,
    destination: String,
    writable: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Inspection {
    #[serde(alias = "ID")]
    id: String,
    name: String,
    image: String,
    #[serde(default)]
    image_name: String,
    config: InspectConfig,
    host_config: InspectHost,
    mounts: Vec<InspectMount>,
    state: InspectState,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct InspectConfig {
    image: String,
    #[serde(default)]
    labels: BTreeMap<String, String>,
    #[serde(default)]
    user: String,
    #[serde(default)]
    env: Vec<String>,
    #[serde(default)]
    working_dir: String,
    #[serde(default)]
    create_command: Vec<String>,
    cmd: Option<Vec<String>>,
    entrypoint: Option<Vec<String>>,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "PascalCase", default)]
struct InspectHost {
    auto_remove: bool,
    memory: i64,
    nano_cpus: i64,
    pids_limit: Option<i64>,
    network_mode: String,
    privileged: bool,
    readonly_rootfs: bool,
    devices: Option<serde_json::Value>,
    device_requests: Option<serde_json::Value>,
    shm_size: i64,
    port_bindings: Option<serde_json::Value>,
    userns_mode: String,
    security_opt: Option<Vec<String>>,
    cap_add: Option<Vec<String>>,
    cap_drop: Option<Vec<String>>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct InspectMount {
    #[serde(rename = "Type")]
    kind: String,
    #[serde(default)]
    name: String,
    source: String,
    destination: String,
    #[serde(rename = "RW")]
    writable: bool,
    #[serde(default)]
    options: Vec<String>,
    #[serde(default)]
    propagation: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct InspectState {
    running: bool,
}

fn is_nvidia_gpu_device_path(path: &str) -> bool {
    path.starts_with("nvidia.com/gpu=")
        || path == "/dev/dxg"
        || (!path.contains("..")
            && (path.starts_with("/dev/nvidia")
                || ["/dev/dri/card", "/dev/dri/renderD"].iter().any(|prefix| {
                    path.strip_prefix(prefix)
                        .is_some_and(|n| !n.is_empty() && n.bytes().all(|b| b.is_ascii_digit()))
                })))
}

// The engine env-file parser has a 64 KiB line buffer. A total environment
// may exceed that, but an individual assignment must fit before acceptance.
fn validate_retained_environment(assignment: &str) -> Result<()> {
    let (name, value) = assignment
        .split_once('=')
        .context("container environment is not an assignment")?;
    validate_inherited_environment_name(name)?;
    ensure!(
        !value.contains(['\n', '\r']) && assignment.len() < 64 * 1024 - 1,
        "this container has a multiline or oversized environment entry that the engine env-file format cannot preserve; the existing container is unchanged"
    );
    Ok(())
}

fn host_and_name(locator: &TargetLocator) -> Result<(ImageHost, &str)> {
    ensure!(
        !is_borrowed(locator),
        "a borrowed container must be upgraded through its owning session"
    );
    Ok(match locator {
        TargetLocator::LocalPodman { container_id, .. } => (ImageHost::LocalPodman, container_id),
        TargetLocator::LocalDocker { container_id, .. } => (ImageHost::LocalDocker, container_id),
        TargetLocator::SshPodman {
            ssh, container_id, ..
        } => (ImageHost::SshPodman(ssh.clone()), container_id),
        TargetLocator::SshDocker {
            ssh, container_id, ..
        } => (ImageHost::SshDocker(ssh.clone()), container_id),
        TargetLocator::SshNitro {
            ssh, container_id, ..
        } => (ImageHost::SshNitro(ssh.clone()), container_id),
        _ => bail!(
            "storage-preserving container upgrades support owned Podman, Docker and Nitro sandbox containers; this target is unsupported"
        ),
    })
}

fn inspect(
    host: &ImageHost,
    name: &str,
    executor: &impl CommandExecutor,
) -> Result<Option<Inspection>> {
    // `container exists` is Podman-specific. Both engines use inspect's exit 1
    // for absence; any other failure remains an error rather than a fallback.
    let output = executor.execute(&host.command(
        vec![
            host.engine().into(),
            "container".into(),
            "inspect".into(),
            name.into(),
        ],
        "inspect retained session container".into(),
    ))?;
    let missing = String::from_utf8_lossy(&output.stderr).to_ascii_lowercase();
    if output.status != 0
        && (missing.contains("no such container")
            || missing.contains("no such object")
            || missing.contains("no container with name or id"))
    {
        return Ok(None);
    }
    ensure!(
        output.status == 0,
        "inspect retained container {name}: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    let mut records: Vec<Inspection> =
        serde_json::from_slice(&output.stdout).context("decode container inspection")?;
    ensure!(
        records.len() == 1,
        "container inspection did not identify exactly one container"
    );
    Ok(records.pop())
}

fn owned(record: &Inspection, session_id: &str) -> Result<()> {
    ensure!(
        record
            .config
            .labels
            .get("dev.mj.managed")
            .map(String::as_str)
            == Some("true")
            && record
                .config
                .labels
                .get("dev.mj.session")
                .map(String::as_str)
                == Some(session_id),
        "refusing to replace a foreign container"
    );
    Ok(())
}

fn storage_unavailable(message: impl Into<String>) -> mj_core::refusal::Refusal {
    mj_core::refusal::Refusal::precondition(message).with_code("container-storage-not-preserved")
}

/// `referenced_environment` names the variables whose values the session
/// delivers through `launch.json` from a secret reference. A container created
/// before that may still carry a copy in its environment; the replacement
/// sheds it rather than preserving a stale secret in the engine's metadata.
#[allow(clippy::too_many_arguments)]
pub fn inspect_retained_container(
    locator: &TargetLocator,
    session_id: &str,
    target_image: &str,
    operation_id: &str,
    workspace: &Path,
    worker_root: &Path,
    referenced_environment: &std::collections::BTreeSet<String>,
    executor: &impl CommandExecutor,
) -> Result<RetainedContainer> {
    let (host, name) = host_and_name(locator)?;
    let record = inspect(&host, name, executor)?.context(
        "the existing container is missing; Restart and upgrade cannot reconstruct its filesystem",
    )?;
    owned(&record, session_id)?;
    let entrypoint = record.config.entrypoint.as_deref().unwrap_or(&[]);
    let command = record.config.cmd.as_deref().unwrap_or(&[]);
    ensure!(
        (entrypoint.is_empty()
            && (command == ["sh", "-c", container::KEEPALIVE_SCRIPT]
                || command == ["sleep", "infinity"]))
            || (entrypoint == ["sh"] && command == ["-c", container::KEEPALIVE_SCRIPT]),
        storage_unavailable(
            "container upgrade cannot safely restart this custom container entrypoint; retain the current environment"
        )
    );
    let nonempty = |value: &Option<serde_json::Value>| {
        value.as_ref().is_some_and(|value| match value {
            serde_json::Value::Null => false,
            serde_json::Value::Array(v) => !v.is_empty(),
            serde_json::Value::Object(v) => !v.is_empty(),
            _ => true,
        })
    };
    let devices = &record.host_config.devices;
    let requests = &record.host_config.device_requests;
    let invalid_gpu = || {
        storage_unavailable(
            "storage-preserving upgrades do not support this container's device, privilege, port, or namespace overrides; the existing container is unchanged",
        )
    };
    let label = || -> Result<mj_core::config::ContainerGpus> {
        let value = record
            .config
            .labels
            .get(container::CONTAINER_GPUS_LABEL)
            .ok_or_else(invalid_gpu)?;
        mj_core::config::parse_container_gpus(value).map_err(|_| invalid_gpu().into())
    };
    let gpus = match host.engine() {
        "docker" => {
            ensure!(!nonempty(devices), invalid_gpu());
            if !nonempty(requests) {
                None
            } else {
                let gpus = label()?;
                let valid = requests
                    .as_ref()
                    .and_then(|v| v.as_array())
                    .is_some_and(|entries| {
                        if entries.len() != 1 {
                            return false;
                        }
                        let entry = &entries[0];
                        let driver = entry.is_object()
                            && entry.get("Driver").is_none_or(|v| {
                                v.is_null()
                                    || v.as_str().is_some_and(|s| s.is_empty() || s == "nvidia")
                            });
                        let capabilities = entry
                            .get("Capabilities")
                            .and_then(|v| v.as_array())
                            .is_some_and(|groups| {
                                !groups.is_empty()
                                    && groups.iter().all(|group| {
                                        group.as_array().is_some_and(|items| {
                                            items.iter().any(|v| v.as_str() == Some("gpu"))
                                        })
                                    })
                            });
                        let ids = entry.get("DeviceIDs");
                        let count = entry.get("Count");
                        let matches = match &gpus {
                            mj_core::config::ContainerGpus::All => {
                                count.and_then(|v| v.as_i64()) == Some(-1)
                                    && ids.is_none_or(|v| {
                                        v.is_null() || v.as_array().is_some_and(Vec::is_empty)
                                    })
                            }
                            mj_core::config::ContainerGpus::Devices(expected) => {
                                count.is_none_or(|v| v.is_null() || v.as_i64() == Some(0))
                                    && ids.and_then(|v| v.as_array()).is_some_and(|values| {
                                        values.len() == expected.len()
                                            && values
                                                .iter()
                                                .zip(expected)
                                                .all(|(v, expected)| v.as_str() == Some(expected))
                                    })
                            }
                        };
                        driver && capabilities && matches
                    });
                ensure!(valid, invalid_gpu());
                Some(gpus)
            }
        }
        "podman" => {
            ensure!(!nonempty(requests), invalid_gpu());
            let mut create_devices = Vec::new();
            let mut args = record.config.create_command.iter();
            while let Some(arg) = args.next() {
                if arg == "--" {
                    break;
                }
                if arg == "--device" {
                    create_devices.push(args.next().ok_or_else(invalid_gpu)?.clone());
                } else if let Some(value) = arg.strip_prefix("--device=") {
                    create_devices.push(value.to_owned());
                }
            }
            if !nonempty(devices) && create_devices.is_empty() {
                None
            } else {
                let gpus = label()?;
                if nonempty(devices) {
                    let valid =
                        devices
                            .as_ref()
                            .and_then(|v| v.as_array())
                            .is_some_and(|entries| {
                                entries.iter().all(|entry| {
                                    entry
                                        .as_str()
                                        .or_else(|| {
                                            entry.get("PathOnHost").and_then(|v| v.as_str())
                                        })
                                        .is_some_and(is_nvidia_gpu_device_path)
                                })
                            });
                    ensure!(valid, invalid_gpu());
                }
                if !record.config.create_command.is_empty() {
                    let expected: Vec<String> = match &gpus {
                        mj_core::config::ContainerGpus::All => vec!["nvidia.com/gpu=all".into()],
                        mj_core::config::ContainerGpus::Devices(devices) => devices
                            .iter()
                            .map(|device| format!("nvidia.com/gpu={device}"))
                            .collect(),
                    };
                    ensure!(create_devices == expected, invalid_gpu());
                }
                Some(gpus)
            }
        }
        _ => {
            ensure!(!nonempty(devices) && !nonempty(requests), invalid_gpu());
            None
        }
    };
    ensure!(
        !record.host_config.privileged
            && !record.host_config.readonly_rootfs
            && !nonempty(&record.host_config.port_bindings)
            && record.host_config.userns_mode.is_empty()
            && record
                .host_config
                .cap_add
                .as_ref()
                .is_none_or(|capabilities| {
                    capabilities.iter().all(|capability| {
                        container::container_capabilities(host.engine())
                            .contains(&capability.strip_prefix("CAP_").unwrap_or(capability))
                    })
                })
            && record
                .host_config
                .cap_drop
                .as_ref()
                .is_none_or(Vec::is_empty)
            && record
                .host_config
                .security_opt
                .as_ref()
                .is_none_or(|options| {
                    options.iter().all(|option| {
                        container::container_security_opts(host.engine()).contains(&option.as_str())
                    })
                })
            && !record.host_config.network_mode.starts_with("container:"),
        storage_unavailable(
            "storage-preserving upgrades do not support this container's device, privilege, port, or namespace overrides; the existing container is unchanged"
        )
    );
    let environment = record
        .config
        .env
        .into_iter()
        .filter(|assignment| {
            assignment
                .split_once('=')
                .is_none_or(|(name, _)| !referenced_environment.contains(name))
        })
        .collect::<Vec<_>>();
    for assignment in &environment {
        validate_retained_environment(assignment)?;
    }
    ensure!(
        !record.host_config.auto_remove,
        storage_unavailable("cannot preserve storage of an auto-remove container")
    );
    ensure!(
        record.name.trim_start_matches('/') == name,
        "container locator must name its managed container"
    );
    let mut mounts = record
        .mounts
        .into_iter()
        .map(|mount| {
            ensure!(
                matches!(mount.kind.as_str(), "volume" | "bind")
                    && !mount.options.iter().any(|o| matches!(
                        o.as_str(),
                        "O" | "z" | "Z" | "noexec"
                    ) || o.contains("overlay")
                        || o.contains("idmap"))
                    && matches!(mount.propagation.as_str(), "" | "private" | "rprivate"),
                storage_unavailable(format!(
                    "cannot preserve transient or unsupported mount at {} ({})",
                    mount.destination, mount.kind
                ))
            );
            let source = if mount.kind == "volume" {
                mount.name
            } else {
                mount.source
            };
            ensure!(
                !source.is_empty()
                    && !source.contains([',', '\n'])
                    && !mount.destination.contains([',', '\n']),
                "mount at {} cannot be represented safely for replacement",
                mount.destination
            );
            Ok(RetainedMount {
                kind: mount.kind,
                source,
                destination: mount.destination,
                writable: mount.writable,
            })
        })
        .collect::<Result<Vec<_>>>()?;
    mounts.sort_by(|left, right| left.destination.cmp(&right.destination));
    let retained_path = |path: &Path| {
        mounts
            .iter()
            .any(|m| m.writable && path.starts_with(Path::new(&m.destination)))
    };
    ensure!(
        retained_path(workspace),
        storage_unavailable(format!(
            "cannot preserve workspace: {} lives in the container writable layer; use independent workspace storage before upgrading",
            workspace.display()
        ))
    );
    let control_root = Path::new("/var/lib/hel");
    let control_state = if retained_path(worker_root)
        && retained_path(mj_core::target_path::join(control_root, Path::new("profiles")).as_path())
    {
        None
    } else {
        ensure!(
            worker_root.starts_with(control_root),
            "cannot transfer this worker's unsupported control-state layout"
        );
        let base = if retained_path(Path::new("/tmp")) {
            Path::new("/tmp")
        } else {
            workspace
        };
        Some(ControlState {
            root: control_root.to_string_lossy().into_owned(),
            staging_directory: mj_core::target_path::text(&mj_core::target_path::join(
                base,
                Path::new(&format!(".mj-container-upgrade-{operation_id}")),
            )),
            excludes: mounts
                .iter()
                .filter_map(|mount| {
                    Path::new(&mount.destination)
                        .strip_prefix(control_root)
                        .ok()
                })
                .filter(|path| !path.as_os_str().is_empty())
                .map(|path| format!("./{}", mj_core::target_path::text(path)))
                .collect(),
        })
    };
    if control_state.is_some() {
        let probe = executor.execute(
            &locator_command(
                SshTrafficClass::Control,
                locator,
                vec!["sh".into(), "-c".into(), "tar --help 2>&1".into()],
            )
            .purpose("verify control-state transfer support"),
        )?;
        let help = String::from_utf8_lossy(&probe.stdout);
        ensure!(
            probe.status == 0
                && [
                    "--one-file-system",
                    "--unlink-first",
                    "--strip-components",
                    "--no-recursion",
                    "--occurrence"
                ]
                .iter()
                .all(|option| help.contains(option)),
            storage_unavailable(
                "this container lacks the tar support needed to preserve worker state; the source is unchanged"
            )
        );
    }
    let cached = executor.execute(&host.command(
        vec![
            host.engine().into(),
            "image".into(),
            "inspect".into(),
            "--format".into(),
            "{{.Id}}".into(),
            target_image.into(),
        ],
        "inspect selected upgrade image".into(),
    ))?;
    let prepared_image = if cached.status == 0 {
        Some(String::from_utf8(cached.stdout)?.trim().to_owned())
    } else {
        let error = String::from_utf8_lossy(&cached.stderr).to_lowercase();
        ensure!(
            error.contains("no such image")
                || error.contains("image not known")
                || error.contains("image not found"),
            "cannot inspect selected image: {error}"
        );
        None
    };
    Ok(RetainedContainer {
        locator: locator.clone(),
        source_id: record.id,
        name: name.into(),
        backup_name: format!("{name}-upgrade-{operation_id}"),
        current_image_id: record.image,
        current_image: if let Some(selected) = record.config.labels.get("dev.mj.container-image") {
            selected.clone()
        } else if record.image_name.is_empty() {
            record.config.image
        } else {
            record.image_name
        },
        target_image: target_image.into(),
        control_state,
        control_state_restored: false,
        selected_image_id: prepared_image.clone(),
        prepared_image,
        image_pin_reserved: false,
        operation_id: operation_id.into(),
        mounts,
        user: record.config.user,
        environment,
        working_directory: record.config.working_dir,
        gpus,
        shm_size: record.host_config.shm_size,
        memory: record.host_config.memory,
        nano_cpus: record.host_config.nano_cpus,
        pids_limit: record.host_config.pids_limit.unwrap_or(0),
        network_mode: record.host_config.network_mode,
    })
}

fn mount_conflict(destination: &Path, retained: &str) -> mj_core::refusal::Refusal {
    mj_core::refusal::Refusal::precondition(format!(
        "attachment {} overlaps {retained}",
        destination.display()
    ))
    .with_code("container-mount-conflict")
}

impl RetainedContainer {
    /// Explicit image upgrades only accept a different immutable image.
    pub fn replaces_settings(&self) -> bool {
        self.selected_image_id.as_deref().is_some_and(|id| {
            id.trim_start_matches("sha256:") == self.current_image_id.trim_start_matches("sha256:")
        })
    }

    pub fn apply_settings(
        &mut self,
        applied: &[AdditionalMount],
        change: &mj_core::state::ContainerSettingsChange,
        workspace: &Path,
        template: &mj_core::config::ContainerTemplate,
    ) -> Result<()> {
        let overlaps = |a: &Path, b: &Path| a.starts_with(b) || b.starts_with(a);
        let protect = |destination: &Path| -> Result<()> {
            for path in [workspace, Path::new("/var/lib/hel")] {
                ensure!(
                    !overlaps(destination, path),
                    mount_conflict(destination, &path.to_string_lossy())
                );
            }
            Ok(())
        };
        for mount in applied
            .iter()
            .filter(|mount| !change.mounts.contains(mount))
        {
            if let Some(index) = self.mounts.iter().position(|retained| {
                retained.destination == mj_core::target_path::text(&mount.destination)
                    && retained.kind == "bind"
                    && retained.source == mj_core::target_path::text(&mount.source)
                    && retained.writable == (mount.access == MountAccess::Rw)
            }) {
                protect(&mount.destination)?;
                if let Some(control) = &self.control_state {
                    ensure!(
                        !Path::new(&control.staging_directory).starts_with(&mount.destination),
                        mount_conflict(&mount.destination, "the worker staging directory")
                    );
                }
                self.mounts.remove(index);
            } else {
                bail!(
                    "the attached directory at {} no longer matches the running container",
                    mount.destination.display()
                );
            }
        }
        for mount in change
            .mounts
            .iter()
            .filter(|mount| !applied.contains(mount))
        {
            protect(&mount.destination)?;
            for retained in &self.mounts {
                ensure!(
                    !overlaps(&mount.destination, Path::new(&retained.destination)),
                    mount_conflict(&mount.destination, &retained.destination)
                );
            }
            let source = mj_core::target_path::text(&mount.source);
            let destination = mj_core::target_path::text(&mount.destination);
            ensure!(
                !source.contains([',', '\n']) && !destination.contains([',', '\n']),
                "mount at {destination} cannot be represented safely for replacement"
            );
            self.mounts.push(RetainedMount {
                kind: "bind".into(),
                source,
                destination,
                writable: mount.access == MountAccess::Rw,
            });
        }
        if let Some(allocation) = &change.resource_allocation {
            self.memory = i64::try_from(mj_core::state::allocation_memory(allocation))?;
            self.nano_cpus = i64::try_from(mj_core::state::allocation_cpus(allocation))?
                .checked_mul(1_000_000_000)
                .context("container CPU limit is too large")?;
        } else {
            self.memory = template
                .memory
                .as_deref()
                .map(mj_core::config::container_memory_limit)
                .transpose()?
                .unwrap_or_default();
            self.nano_cpus = if let Some(cpus) = &template.cpus {
                let nanos = cpus.parse::<f64>()? * 1e9;
                ensure!(
                    (0.0..i64::MAX as f64).contains(&nanos),
                    "invalid container CPU limit {cpus:?}"
                );
                nanos.round() as i64
            } else {
                0
            };
        }
        self.prepared_image = Some(self.current_image_id.clone());
        self.selected_image_id = self.prepared_image.clone();
        self.target_image.clone_from(&self.current_image);
        Ok(())
    }

    pub fn settings_preview(
        &self,
        session_id: &str,
        settings: mj_core::state::ContainerSettingsChange,
    ) -> mj_core::state::ContainerUpgradePreview {
        mj_core::state::ContainerUpgradePreview {
            settings: Some(Box::new(settings)),
            available: true,
            ..self.preview(session_id)
        }
    }

    pub fn preview(&self, session_id: &str) -> mj_core::state::ContainerUpgradePreview {
        mj_core::state::ContainerUpgradePreview {
            warning: mj_core::state::CONTAINER_UPGRADE_WARNING.into(),
            settings: None,
            session_id: session_id.into(),
            source_container_id: self.source_id.clone(),
            current_image: self.current_image.clone(),
            target_image: self.target_image.clone(),
            current_image_id: self.current_image_id.clone(),
            target_image_id: self.selected_image_id.clone(),
            available: self.prepared_image.as_ref().map_or(
                self.current_image != self.target_image,
                |target| {
                    target.trim_start_matches("sha256:")
                        != self.current_image_id.trim_start_matches("sha256:")
                },
            ),
            retained_mounts: self.mounts.iter().map(|m| m.destination.clone()).collect(),
        }
    }

    /// Only the stopped worker's private control tree is copied. Every
    /// independent mount beneath it is excluded, including build caches.
    pub fn capture_control_state(&self, executor: &impl CommandExecutor) -> Result<()> {
        let Some(state) = &self.control_state else {
            return Ok(());
        };
        let next = format!(
            "{}/state.tar.{}",
            state.staging_directory,
            mj_core::relay::new_command_id("capture")?
        );
        let mut args = vec![
            "sh".into(),
            "-c".into(),
            "set -eu; mkdir -p -- \"$1\"; chmod -- 700 \"$1\"; shift; exec \"$@\"".into(),
            "mj-container-control-state".into(),
            state.staging_directory.clone(),
            "tar".into(),
            "--one-file-system".into(),
        ];
        for path in &state.excludes {
            args.extend(["--exclude".into(), path.clone()]);
        }
        args.extend([
            "-C".into(),
            state.root.clone(),
            "-cf".into(),
            next.clone(),
            ".".into(),
        ]);
        let output = executor.execute(
            &locator_command(SshTrafficClass::Bulk, &self.locator, args)
                .purpose("capture stopped worker journal and harness state"),
        )?;
        ensure!(
            output.status == 0,
            "cannot transfer worker control state; source and storage retained: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        let output = executor.execute(
            &locator_command(
                SshTrafficClass::Bulk,
                &self.locator,
                vec![
                    "mv".into(),
                    "--".into(),
                    next,
                    format!("{}/state.tar", state.staging_directory),
                ],
            )
            .purpose("seal private control-state transfer"),
        )?;
        ensure!(
            output.status == 0,
            "cannot seal worker control-state transfer; source retained"
        );
        Ok(())
    }

    pub fn restore_control_state(&self, executor: &impl CommandExecutor) -> Result<()> {
        let Some(state) = &self.control_state else {
            return Ok(());
        };
        // A disconnected engine client may leave its extractor alive. The
        // lock and durable completion marker make every later extractor wait
        // and then skip, even after the new worker starts accepted work.
        // Capture prefixes every member with './'. Strip that component so
        // --unlink-first never tries to unlink the root '.' directory, then
        // restore just that directory's metadata without extracting files.
        let script = "set -eu; state=$1; root=$2; exec flock -x \"$state/restore.lock\" sh -c 'set -eu; [ ! -f \"$1/restore-complete\" ] || exit 0; mkdir -p -- \"$2\"; tar --unlink-first --strip-components=1 -C \"$2\" -xf \"$1/state.tar\"; tar --no-recursion --occurrence=1 -C \"$2\" -xf \"$1/state.tar\" .; touch \"$1/restore-complete\"' mj-control-restore \"$state\" \"$root\"";
        let output = executor.execute(
            &locator_command(
                SshTrafficClass::Bulk,
                &self.locator,
                vec![
                    "sh".into(),
                    "-c".into(),
                    script.into(),
                    "mj-container-control-state".into(),
                    state.staging_directory.clone(),
                    state.root.clone(),
                ],
            )
            .purpose("transfer preserved worker journal and harness state"),
        )?;
        ensure!(
            output.status == 0,
            "cannot restore private worker state; source and all mounts retained: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        Ok(())
    }

    pub fn source_is_current(&self, executor: &impl CommandExecutor) -> Result<bool> {
        let (host, _) = host_and_name(&self.locator)?;
        Ok(inspect(&host, &self.name, executor)?.is_some_and(|record| record.id == self.source_id))
    }

    fn image_pin(&self) -> String {
        format!(
            "localhost/mj-container-upgrade/{}:{}",
            self.name, self.operation_id
        )
    }

    pub fn release_image_pin(&self, executor: &impl CommandExecutor) -> Result<()> {
        if !self.image_pin_reserved {
            return Ok(());
        }
        let (host, _) = host_and_name(&self.locator)?;
        if matches!(host, ImageHost::SshNitro(_)) {
            return self.nitro_release(&host, executor);
        }
        let pin = self.image_pin();
        let inspected = executor.execute(&host.command(
            vec![
                host.engine().into(),
                "image".into(),
                "inspect".into(),
                "--format".into(),
                "{{.Id}}".into(),
                pin.clone(),
            ],
            "inspect private upgrade image pin".into(),
        ))?;
        if inspected.status != 0 {
            let message = String::from_utf8_lossy(&inspected.stderr).to_ascii_lowercase();
            ensure!(
                message.contains("no such image")
                    || message.contains("image not known")
                    || message.contains("image not found"),
                "cannot inspect private upgrade image pin: {message}"
            );
            return Ok(());
        }
        let image = String::from_utf8(inspected.stdout)?.trim().to_owned();
        if let Some(expected) = &self.prepared_image {
            ensure!(
                image.trim_start_matches("sha256:") == expected.trim_start_matches("sha256:"),
                "private upgrade image pin changed ownership"
            );
        }
        let args = if host.engine() == "podman" {
            vec!["untag".into(), image, pin]
        } else {
            vec![
                "image".into(),
                "rm".into(),
                "--force".into(),
                "--no-prune".into(),
                pin,
            ]
        };
        checked(&host, args, executor)?;
        Ok(())
    }

    pub fn prepare(&mut self, executor: &impl CommandExecutor) -> Result<()> {
        let (host, _) = host_and_name(&self.locator)?;
        if self.prepared_image.is_none() {
            let lock = crate::image_pull_gate::image_pull_mutex(&host, &self.target_image);
            let _pull = crate::image_pull_gate::hold_image_pull(
                &lock,
                || executor.cancellation_requested(),
                || {},
            )?;
            checked(
                &host,
                vec!["pull".into(), self.target_image.clone()],
                executor,
            )?;
            let output = checked(
                &host,
                vec![
                    "image".into(),
                    "inspect".into(),
                    "--format".into(),
                    "{{.Id}}".into(),
                    self.target_image.clone(),
                ],
                executor,
            )?;
            let id = String::from_utf8(output.stdout)?.trim().to_owned();
            ensure!(
                !id.is_empty(),
                "image preparation returned no immutable image identity"
            );
            self.prepared_image = Some(id);
        }
        if matches!(host, ImageHost::SshNitro(_)) {
            return self.nitro_stage(&host, executor);
        }
        checked(
            &host,
            vec![
                "image".into(),
                "tag".into(),
                self.prepared_image.as_ref().unwrap().clone(),
                self.image_pin(),
            ],
            executor,
        )?;
        if self.control_state.is_some() {
            checked(
                &host,
                vec![
                    "run".into(),
                    "--rm".into(),
                    "--entrypoint".into(),
                    "sh".into(),
                    "--user".into(),
                    if self.user.is_empty() { "0".into() } else { self.user.clone() },
                    self.prepared_image.as_ref().unwrap().clone(),
                    "-c".into(),
                    "command -v tar >/dev/null && command -v flock >/dev/null && mkdir -p /var/lib/hel && test -w /var/lib/hel".into(),
                ],
                executor,
            )?;
        }
        Ok(())
    }

    /// Idempotent after the durable replacement boundary. The stopped source
    /// remains a rollback resource until the new worker is ready.
    pub fn replace(
        &self,
        session_id: &str,
        instance: &str,
        executor: &impl CommandExecutor,
    ) -> Result<()> {
        let (host, _) = host_and_name(&self.locator)?;
        let image = self
            .prepared_image
            .as_ref()
            .context("container image has not been prepared")?;
        if matches!(host, ImageHost::SshNitro(_)) {
            self.nitro_replace(&host, session_id, executor)?;
            return initialize_container_home(&self.locator, executor);
        }
        if let Some(current) = inspect(&host, &self.name, executor)? {
            owned(&current, session_id)?;
            if current.config.labels.get("dev.mj.container-upgrade") == Some(&self.operation_id) {
                if !current.state.running {
                    checked(&host, vec!["start".into(), self.name.clone()], executor)?;
                }
                return initialize_container_home(&self.locator, executor);
            }
            ensure!(
                current.id == self.source_id,
                "container identity changed since upgrade confirmation; refusing replacement"
            );
            if current.state.running {
                checked_container_state_change(
                    &host,
                    "kill",
                    &self.source_id,
                    ContainerStateGoal::NotRunning,
                    executor,
                )?;
            }
            checked(
                &host,
                vec![
                    "rename".into(),
                    self.source_id.clone(),
                    self.backup_name.clone(),
                ],
                executor,
            )?;
        }
        ensure!(
            !self.control_state_restored,
            "replacement container is missing after its worker state was restored; retaining the source and refusing to replay older work"
        );
        let backup = inspect(&host, &self.backup_name, executor)?
            .context("retained source container disappeared; refusing to create another worker")?;
        owned(&backup, session_id)?;
        ensure!(
            backup.id == self.source_id && !backup.state.running,
            "retained source identity or stopped state changed"
        );
        mj_core::test_hooks::reach_test_hook(
            "container_upgrade_source_retained_before_replacement",
        )?;
        for mount in &self.mounts {
            if mount.kind == "volume" {
                checked(
                    &host,
                    vec!["volume".into(), "inspect".into(), mount.source.clone()],
                    executor,
                )?;
            }
        }
        let mut args = vec![
            "run".into(),
            "--detach".into(),
            "--name".into(),
            self.name.clone(),
            "--pull=never".into(),
            "--init".into(),
            "--stop-signal=KILL".into(),
        ];
        args.extend(
            container::container_capabilities(host.engine())
                .iter()
                .map(|capability| format!("--cap-add={capability}")),
        );
        for option in container::container_security_opts(host.engine()) {
            args.extend(["--security-opt".to_owned(), (*option).to_owned()]);
        }
        args.extend(managed_resource_identity_args(
            ManagedResourceKind::Container,
            session_id,
            instance,
        ));
        args.extend([
            "--label".into(),
            format!("dev.mj.container-upgrade={}", self.operation_id),
            "--label".into(),
            format!("dev.mj.container-image={}", self.target_image),
        ]);
        if !self.user.is_empty() {
            args.extend(["--user".into(), self.user.clone()]);
        }
        if !self.working_directory.is_empty() {
            args.extend(["--workdir".into(), self.working_directory.clone()]);
        }
        // The CLI reads environment files on its own host, without changing
        // HOME or putting values in argv. SSH hosts read their forwarded stdin.
        let mut input = Vec::new();
        for assignment in &self.environment {
            validate_retained_environment(assignment)?;
            input.extend_from_slice(assignment.as_bytes());
            input.push(b'\n');
        }
        let environment_file = match &host {
            ImageHost::SshPodman(_) | ImageHost::SshDocker(_) => None,
            _ => {
                use std::io::Write as _;
                let mut file = tempfile::NamedTempFile::new()
                    .context("create private container environment file")?;
                file.write_all(&input)
                    .context("write private container environment")?;
                Some(file)
            }
        };
        args.extend([
            "--env-file".into(),
            environment_file.as_ref().map_or_else(
                || "/dev/stdin".into(),
                |file| file.path().to_string_lossy().into_owned(),
            ),
        ]);
        if !self.network_mode.is_empty() {
            args.extend(["--network".into(), self.network_mode.clone()]);
        }
        // The source's limits were enforceable when it was created; the host
        // may have stopped delegating their controllers since.
        let dropped = unenforceable_container_limits(
            &host,
            None,
            |limit| match limit {
                CgroupLimit::Memory => self.memory > 0,
                CgroupLimit::Cpu => self.nano_cpus > 0,
            },
            executor,
        );
        if let Some(gpus) = &self.gpus {
            args.extend(container::container_gpu_args(host.engine(), gpus)?);
        }
        if self.shm_size > 0 {
            args.extend(container::container_shm_size_args(
                host.engine(),
                self.shm_size,
            )?);
        }
        if self.memory > 0 && !dropped.contains(&CgroupLimit::Memory) {
            args.extend(["--memory".into(), self.memory.to_string()]);
        }
        if self.nano_cpus > 0 && !dropped.contains(&CgroupLimit::Cpu) {
            args.extend(["--cpus".into(), (self.nano_cpus as f64 / 1e9).to_string()]);
        }
        args.extend(["--pids-limit".into(), self.pids_limit.to_string()]);
        for mount in &self.mounts {
            args.extend([
                "--mount".into(),
                format!(
                    "type={},source={},target={}{}",
                    mount.kind,
                    mount.source,
                    mount.destination,
                    if mount.writable { "" } else { ",readonly" }
                ),
            ]);
        }
        args.extend([
            "--entrypoint".into(),
            "sh".into(),
            image.clone(),
            "-c".into(),
            container::KEEPALIVE_SCRIPT.into(),
        ]);
        args.insert(0, host.engine().into());
        let mut command = host.command(args, "start replacement on retained storage".into());
        if environment_file.is_none() {
            command = command.with_sensitive_stdin(input);
        }
        let result = executor.execute(&command)?;
        drop(environment_file);
        if result.status != 0 {
            let detail = String::from_utf8_lossy(&result.stderr);
            let failure = anyhow::anyhow!(
                "replacement start failed; source and all storage retained: {}{}",
                detail.trim_end(),
                mj_core::targets::cdi_gpu_remediation_hint(&detail)
            );
            if let Some(mount) = self.mounts.iter().find(|mount| {
                mount.kind == "bind"
                    && (detail.contains(&format!(
                        "statfs {}: no such file or directory",
                        mount.source
                    )) || detail.contains(&format!(
                        "bind source path does not exist: {}",
                        mount.source
                    )))
            }) {
                return Err(failure.context(mj_core::refusal::Refusal::precondition(format!(
                    "The bind source for {} is missing. Recreate the source to retry this replacement, or remove the mount before the next container creation.",
                    mount.destination
                ))));
            }
            return Err(failure);
        }
        initialize_container_home(&self.locator, executor)?;
        Ok(())
    }

    pub fn retire_backup_for_destroy(
        &self,
        session_id: &str,
        executor: &impl CommandExecutor,
    ) -> Result<()> {
        let (host, _) = host_and_name(&self.locator)?;
        if matches!(host, ImageHost::SshNitro(_)) {
            // The previous root disk is part of the VM, which Destroy removes.
            return Ok(());
        }
        if let Some(backup) = inspect(&host, &self.backup_name, executor)? {
            owned(&backup, session_id)?;
            ensure!(
                backup.id == self.source_id && !backup.state.running,
                "refusing to retire a changed or running backup"
            );
            checked_container_state_change(
                &host,
                "rm",
                &self.source_id,
                ContainerStateGoal::Absent,
                executor,
            )?;
        }
        Ok(())
    }

    pub fn finish(&self, session_id: &str, executor: &impl CommandExecutor) -> Result<()> {
        let (host, _) = host_and_name(&self.locator)?;
        let replacement =
            inspect(&host, &self.name, executor)?.context("replacement container disappeared")?;
        owned(&replacement, session_id)?;
        ensure!(
            replacement.config.labels.get("dev.mj.container-upgrade") == Some(&self.operation_id),
            "replacement ownership changed"
        );
        if matches!(host, ImageHost::SshNitro(_)) {
            self.nitro_release(&host, executor)?;
        } else if let Some(backup) = inspect(&host, &self.backup_name, executor)? {
            owned(&backup, session_id)?;
            ensure!(
                backup.id == self.source_id && !backup.state.running,
                "refusing to retire a changed or running source"
            );
            checked_container_state_change(
                &host,
                "rm",
                &self.source_id,
                ContainerStateGoal::Absent,
                executor,
            )?;
        }
        if let Some(state) = &self.control_state {
            let output = executor.execute(&locator_command(SshTrafficClass::Control, &self.locator, vec!["sh".into(), "-c".into(), "set -eu; [ -f \"$1/restore-complete\" ] || exit 0; rm -f -- \"$1/state.tar\" \"$1\"/state.tar.capture-*".into(), "mj-control-transfer-cleanup".into(), state.staging_directory.clone()]).purpose("retire completed private control-state transfer"))?;
            ensure!(
                output.status == 0,
                "cannot retire completed private control-state transfer"
            );
        }
        Ok(())
    }
}

/// The Nitro engine replaces the root disk of the one VM in place. Two VMs
/// may not list a volume (two kernels would corrupt its ext4 image), so the
/// Podman sequence of renaming the source and creating a second container on
/// its volumes has no engine equivalent. The engine's `replace-root` verbs keep
/// the same guarantees: the old root disk stays beside the new one until
/// `release`, the staged image is pinned against `image prune`, every step is
/// repeatable, and the VM's id changes at the swap, so `source_is_current` and
/// the label check in `replace` tell source from replacement as they do for
/// Podman.
impl RetainedContainer {
    fn nitro_verb(&self, verb: &str, extra: Vec<String>) -> Vec<String> {
        let mut args = vec![
            "container".into(),
            "replace-root".into(),
            verb.into(),
            "--operation".into(),
            self.operation_id.clone(),
        ];
        args.extend(extra);
        args.push(self.name.clone());
        args
    }

    /// Pin the prepared image in the VM's record. Unlike the Podman tag, the
    /// pin cannot outlive the VM. The engine also checks the image's root
    /// filesystem for what the control-state transfer needs (the Podman
    /// preflight's `run --rm` probe) and refuses before anything is stopped.
    fn nitro_stage(&self, host: &ImageHost, executor: &impl CommandExecutor) -> Result<()> {
        let image = self
            .prepared_image
            .as_ref()
            .context("container image has not been prepared")?;
        let mut extra = Vec::new();
        for label in [
            format!("dev.mj.container-upgrade={}", self.operation_id),
            format!("dev.mj.container-image={}", self.target_image),
        ] {
            extra.extend(["--label".into(), label]);
        }
        let mut args = self.nitro_verb("stage", extra);
        args.push(image.trim_start_matches("sha256:").to_owned());
        checked(host, args, executor)?;
        Ok(())
    }

    /// Ends the operation: drops the previous root disk once the replacement
    /// is swapped in, or just the pin when it never was. Repeating it is safe.
    fn nitro_release(&self, host: &ImageHost, executor: &impl CommandExecutor) -> Result<()> {
        checked(host, self.nitro_verb("release", Vec::new()), executor)?;
        Ok(())
    }

    fn nitro_replace(
        &self,
        host: &ImageHost,
        session_id: &str,
        executor: &impl CommandExecutor,
    ) -> Result<()> {
        let current = inspect(host, &self.name, executor)?.context(
            "the session's sandbox is missing; refusing to create another worker over its volumes",
        )?;
        owned(&current, session_id)?;
        if current.config.labels.get("dev.mj.container-upgrade") == Some(&self.operation_id) {
            if !current.state.running {
                checked(host, vec!["start".into(), self.name.clone()], executor)?;
            }
            return Ok(());
        }
        ensure!(
            current.id == self.source_id,
            "container identity changed since upgrade confirmation; refusing replacement"
        );
        ensure!(
            !self.control_state_restored,
            "replacement container is missing after its worker state was restored; retaining the source and refusing to replay older work"
        );
        if current.state.running {
            // The worker is already stopped. A stop gives the guest the chance
            // to flush the volumes, which hold the captured control state.
            checked(
                host,
                vec![
                    "stop".into(),
                    "--time".into(),
                    "0".into(),
                    self.name.clone(),
                ],
                executor,
            )?;
        }
        mj_core::test_hooks::reach_test_hook(
            "container_upgrade_source_retained_before_replacement",
        )?;
        checked(host, self.nitro_verb("apply", Vec::new()), executor)?;
        checked(host, vec!["start".into(), self.name.clone()], executor)?;
        Ok(())
    }
}

#[derive(Copy, Clone)]
enum ContainerStateGoal {
    NotRunning,
    Absent,
}

fn checked_container_state_change(
    host: &ImageHost,
    verb: &str,
    container_id: &str,
    goal: ContainerStateGoal,
    executor: &impl CommandExecutor,
) -> Result<()> {
    // Podman exits nonzero when a dead exec session's conmon never wrote its
    // exit file, even though the container did stop; the state decides.
    let output = executor.execute(&host.command(
        vec![host.engine().into(), verb.into(), container_id.to_owned()],
        "upgrade container while retaining storage".into(),
    ))?;
    let inspected = inspect(host, container_id, executor)?;
    let achieved = match goal {
        ContainerStateGoal::NotRunning => inspected.is_none_or(|c| !c.state.running),
        ContainerStateGoal::Absent => inspected.is_none(),
    };
    if achieved {
        let stderr = String::from_utf8_lossy(&output.stderr);
        let warning = stderr.trim();
        if output.status != 0 || !warning.is_empty() {
            tracing::warn!(
                container_id,
                verb,
                status = output.status,
                stderr = %warning,
                "container state-change command succeeded by post-command state"
            );
        }
        return Ok(());
    }
    bail!(
        "container upgrade failed; storage retained: {}",
        String::from_utf8_lossy(&output.stderr)
    )
}

fn checked(
    host: &ImageHost,
    mut args: Vec<String>,
    executor: &impl CommandExecutor,
) -> Result<CommandOutput> {
    args.insert(0, host.engine().into());
    let output = executor
        .execute(&host.command(args, "upgrade container while retaining storage".into()))?;
    ensure!(
        output.status == 0,
        "container upgrade failed; storage retained: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    Ok(output)
}

#[doc(hidden)]
pub fn container_upgrade_test_plan(session_id: &str) -> RetainedContainer {
    let name = resource_name(session_id).unwrap();
    RetainedContainer {
        locator: TargetLocator::LocalPodman {
            container_id: name.clone(),
            workspace_storage: PodmanWorkspaceLocator::Volume {
                name: format!("{name}-workspace"),
            },
            borrowed_from: None,
        },
        source_id: "source-container".into(),
        name: name.clone(),
        backup_name: format!("{name}-upgrade-upgrade-test"),
        current_image: "session-base:2.51.0".into(),
        current_image_id: "sha256:source".into(),
        target_image: "session-base:2.52.0".into(),
        prepared_image: Some("sha256:target".into()),
        image_pin_reserved: false,
        selected_image_id: Some("sha256:target".into()),
        control_state: Some(ControlState {
            root: "/var/lib/hel".into(),
            staging_directory: "/tmp/.mj-container-upgrade-test".into(),
            excludes: Vec::new(),
        }),
        control_state_restored: false,
        operation_id: "upgrade-test".into(),
        mounts: vec![RetainedMount {
            kind: "volume".into(),
            source: format!("{name}-workspace"),
            destination: "/workspace".into(),
            writable: true,
        }],
        user: "0:0".into(),
        environment: Vec::new(),
        working_directory: "/workspace".into(),
        gpus: None,
        shm_size: 0,
        memory: 0,
        nano_cpus: 0,
        pids_limit: 16384,
        network_mode: "bridge".into(),
    }
}

/// Prove absence before creating, and ownership before reattaching. Engine
/// failure never turns surviving workspace data into a checkpoint restore.
fn retained_volume_exists(
    host: &ImageHost,
    name: &str,
    session: &str,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let query = || {
        executor.execute(&host.command(
            vec![
                host.engine().into(),
                "volume".into(),
                "inspect".into(),
                name.into(),
            ],
            "inspect retained legacy volume".into(),
        ))
    };
    let output = query()?;
    if output.status != 0 {
        let message = String::from_utf8_lossy(&output.stderr).to_ascii_lowercase();
        ensure!(
            message.contains("no such volume") || message.contains("no volume with name"),
            "cannot establish retained volume absence: {message}; checkpoint and storage retained"
        );
        return Ok(false);
    }
    ensure!(
        output.status == 0,
        "cannot verify retained legacy volume ownership"
    );
    let records: Vec<serde_json::Value> = serde_json::from_slice(&output.stdout)?;
    let record = records.first().context("volume inspection is empty")?;
    ensure!(
        record["Name"].as_str() == Some(name)
            && record["Labels"]["dev.mj.managed"].as_str() == Some("true")
            && record["Labels"]["dev.mj.session"].as_str() == Some(session),
        "legacy volume ownership changed; refusing checkpoint restore over retained storage"
    );
    Ok(true)
}

fn retain_legacy_volume(
    host: &ImageHost,
    name: &str,
    session: &str,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let existed = retained_volume_exists(host, name, session, executor)?;
    if !existed {
        checked(
            host,
            vec![
                "volume".into(),
                "create".into(),
                "--label=dev.mj.managed=true".into(),
                format!("--label=dev.mj.session={session}"),
                name.into(),
            ],
            executor,
        )?;
        ensure!(
            retained_volume_exists(host, name, session, executor)?,
            "cannot verify created volume ownership"
        );
    }
    Ok(existed)
}

/// Read-only evidence for Resume; the replacement uses this same volume owner.
pub fn retained_workspace_volume_exists(
    locator: &TargetLocator,
    session: &str,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    match locator {
        TargetLocator::LocalPodman {
            workspace_storage: PodmanWorkspaceLocator::Volume { name },
            ..
        }
        | TargetLocator::SshPodman {
            workspace_storage: PodmanWorkspaceLocator::Volume { name },
            ..
        } => {
            let (host, _) = host_and_name(locator)?;
            retained_volume_exists(&host, name, session, executor)
        }
        _ => Ok(false),
    }
}

/// Recovery only for a shipped recreation that already removed its source.
/// Existing workspace storage wins over the archive, even if it contains
/// files the archive never covered. No failure cleanup removes any storage.
// Each argument is an independent input of one container's creation; the
// owning instance's identity is one more of them.
#[allow(clippy::too_many_arguments)]
pub fn recover_removed_container(
    locator: &TargetLocator,
    template: &ContainerTemplate,
    session_id: &str,
    instance: &str,
    mounts: &[AdditionalMount],
    workspace: &str,
    require_existing_workspace: bool,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let (host, name) = host_and_name(locator)?;
    ensure!(
        inspect(&host, name, executor)?.is_none(),
        "legacy recovery target already exists"
    );
    let storage = match locator {
        TargetLocator::LocalPodman {
            workspace_storage, ..
        }
        | TargetLocator::SshPodman {
            workspace_storage, ..
        } => Some(workspace_storage),
        _ => None,
    };
    let restore_repositories = match storage {
        Some(PodmanWorkspaceLocator::Volume { name }) => {
            if require_existing_workspace {
                ensure!(
                    retained_volume_exists(&host, name, session_id, executor)?,
                    "retained workspace disappeared before replacement; no storage was created or removed; retry Resume"
                );
                false
            } else {
                !retain_legacy_volume(&host, name, session_id, executor)?
            }
        }
        Some(PodmanWorkspaceLocator::HostPath { path, .. }) => {
            let result = executor.execute(&host.command(
                vec![
                    "sh".into(),
                    "-c".into(),
                    "test -d \"$1\"".into(),
                    "mj-retained-workspace".into(),
                    path.clone(),
                ],
                "find surviving helper workspace".into(),
            ))?;
            ensure!(
                result.status == 0,
                "legacy helper workspace is absent or inaccessible; checkpoint retained; restore the helper resource before retrying"
            );
            false
        }
        _ => {
            let workspace = Path::new(workspace);
            if let Some(mount) = mounts
                .iter()
                .filter(|mount| {
                    workspace.starts_with(&mount.destination)
                        || mount.destination.starts_with(workspace)
                })
                .max_by_key(|mount| mount.destination.components().count())
            {
                ensure!(
                    mount.access == MountAccess::Rw,
                    "legacy workspace uses an unsupported read-only or transient attachment; checkpoint retained"
                );
                // A surviving repository mounted inside the workspace also
                // forbids a whole-workspace archive restore.
                let source = if workspace.starts_with(&mount.destination) {
                    mj_core::target_path::join(
                        &mount.source,
                        workspace.strip_prefix(&mount.destination)?,
                    )
                } else {
                    mount.source.clone()
                };
                let result = executor.execute(&host.command(
                    vec![
                        "test".into(),
                        "-d".into(),
                        source.to_string_lossy().into_owned(),
                    ],
                    "verify surviving legacy workspace attachment".into(),
                ))?;
                ensure!(
                    result.status == 0,
                    "retained legacy workspace attachment is inaccessible; refusing checkpoint restore over its storage"
                );
                false
            } else {
                true
            }
        }
    };
    let temporary = container::container_temporary_volume_name(name);
    retain_legacy_volume(&host, &temporary, session_id, executor)?;
    // Captured historical mounts are retained; provisioning's destructive
    // error traps and repository clone plan are deliberately absent.
    let args = container::container_run_args(
        host.engine(),
        template,
        name,
        session_id,
        instance,
        mounts,
        storage,
        workspace,
        false,
    )?;
    checked(&host, args, executor)?;
    Ok(restore_repositories)
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    // Runs the Linux container's tar/flock protocol on a real filesystem.
    #[cfg(target_os = "linux")]
    #[test]
    fn control_state_archive_stores_hard_link_bytes_and_restore_never_writes_through_links() {
        use std::os::unix::fs::{MetadataExt, PermissionsExt};
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path().join("control");
        let stage = directory.path().join("stage");
        std::fs::create_dir(&root).unwrap();
        let old_store = directory.path().join("old-store");
        let new_store = directory.path().join("new-store");
        let old = vec![b'o'; 256 * 1024];
        let new = vec![b'n'; 256 * 1024];
        std::fs::write(&old_store, &old).unwrap();
        std::fs::write(&new_store, &new).unwrap();
        std::fs::hard_link(&old_store, root.join("hel")).unwrap();
        std::fs::hard_link(&old_store, root.join("second-hel")).unwrap();
        let mut plan = container_upgrade_test_plan("55555555555555555555555555555555");
        plan.locator = TargetLocator::LocalBare {
            worker_root: root.to_string_lossy().into_owned(),
        };
        plan.control_state = Some(ControlState {
            root: root.to_string_lossy().into_owned(),
            staging_directory: stage.to_string_lossy().into_owned(),
            excludes: Vec::new(),
        });
        std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o700)).unwrap();
        plan.capture_control_state(&ProcessExecutor).unwrap();
        std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o755)).unwrap();
        std::fs::remove_file(root.join("hel")).unwrap();
        std::fs::hard_link(&new_store, root.join("hel")).unwrap();
        plan.restore_control_state(&ProcessExecutor).unwrap();
        assert_eq!(std::fs::read(root.join("hel")).unwrap(), old);
        assert_eq!(std::fs::read(&new_store).unwrap(), new);
        assert_eq!(std::fs::read(&old_store).unwrap(), old);
        assert_eq!(root.metadata().unwrap().permissions().mode() & 0o777, 0o700);
        assert_eq!(
            root.join("hel").metadata().unwrap().ino(),
            root.join("second-hel").metadata().unwrap().ino()
        );
    }

    struct Resources {
        containers: Vec<String>,
        volumes: Vec<String>,
    }
    impl Drop for Resources {
        fn drop(&mut self) {
            for (resource, names) in [("container", &self.containers), ("volume", &self.volumes)] {
                for name in names {
                    let command = CommandSpec::new("podman", [resource, "rm", "--force", name]);
                    if let Err(error) = ProcessExecutor.execute_cleanup(&command) {
                        tracing::warn!(%error, %name, "isolated container upgrade test cleanup failed");
                    }
                }
            }
        }
    }

    struct FailReplacementRun;
    impl CommandExecutor for FailReplacementRun {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            if command.purpose == "start replacement on retained storage" {
                bail!("injected engine failure after retaining the stopped source");
            }
            ProcessExecutor.execute(command)
        }
    }

    struct RetainedInspectionExecutor {
        inspection: String,
    }

    impl CommandExecutor for RetainedInspectionExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            match command.purpose.as_str() {
                "inspect retained session container" => Ok(CommandOutput {
                    status: 0,
                    stdout: self.inspection.as_bytes().to_vec(),
                    stderr: Vec::new(),
                }),
                "inspect selected upgrade image" => Ok(CommandOutput {
                    status: 0,
                    stdout: b"sha256:prepared\n".to_vec(),
                    stderr: Vec::new(),
                }),
                purpose => bail!("unexpected fixture command {purpose}"),
            }
        }
    }

    fn retained_inspection(security_opt: &[&str]) -> String {
        serde_json::json!([{
            "Id": "source-id",
            "Name": "/container-name",
            "Image": "sha256:source-image",
            "Config": {
                "Image": "example/image:old",
                "Labels": {
                    "dev.mj.managed": "true",
                    "dev.mj.session": "session-fixture",
                },
                "User": "",
                "Env": [],
                "WorkingDir": "",
                "Cmd": ["sh", "-c", container::KEEPALIVE_SCRIPT],
                "Entrypoint": null,
            },
            "HostConfig": {
                "Memory": 0,
                "NanoCpus": 0,
                "PidsLimit": null,
                "NetworkMode": "default",
                "Privileged": false,
                "ReadonlyRootfs": false,
                "Devices": null,
                "PortBindings": null,
                "UsernsMode": "",
                "SecurityOpt": security_opt,
                "CapAdd": ["PERFMON"],
                "CapDrop": [],
            },
            "Mounts": [{
                "Type": "bind",
                "Source": "/tmp",
                "Destination": "/",
                "RW": true,
                "Propagation": "rprivate",
                "Options": [],
            }],
            "State": { "Running": true },
        }])
        .to_string()
    }

    fn inspect_fixture(
        locator: &TargetLocator,
        security_opt: &[&str],
    ) -> Result<RetainedContainer> {
        inspect_retained_container(
            locator,
            "session-fixture",
            "example/image:new",
            "operation-fixture",
            Path::new("/workspace/session-fixture"),
            Path::new("/var/lib/hel/workers/session-fixture"),
            &Default::default(),
            &RetainedInspectionExecutor {
                inspection: retained_inspection(security_opt),
            },
        )
    }

    #[test]
    fn retained_gpu_overrides_require_a_label_and_only_allow_gpu_devices() {
        for docker in [false, true] {
            let locator = if docker {
                TargetLocator::LocalDocker {
                    container_id: "container-name".into(),
                    borrowed_from: None,
                }
            } else {
                TargetLocator::LocalPodman {
                    container_id: "container-name".into(),
                    workspace_storage: Default::default(),
                    borrowed_from: None,
                }
            };
            let mut inspection: serde_json::Value =
                serde_json::from_str(&retained_inspection(&[])).unwrap();
            inspection[0]["Config"]["Labels"][container::CONTAINER_GPUS_LABEL] = "0,2".into();
            inspection[0]["HostConfig"]["ShmSize"] = 1073741824.into();
            if docker {
                inspection[0]["HostConfig"]["CapAdd"] = serde_json::json!([]);
                inspection[0]["HostConfig"]["DeviceRequests"] = serde_json::json!([{"Driver":"nvidia", "Capabilities":[["gpu"]], "Count":0, "DeviceIDs":["0", "2"]}]);
            } else {
                inspection[0]["HostConfig"]["Devices"] = serde_json::json!([{"PathOnHost":"/dev/nvidia0"}, "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-modeset", "/dev/dri/card1", "/dev/dri/renderD128"]);
                inspection[0]["Config"]["CreateCommand"] = serde_json::json!([
                    "podman",
                    "run",
                    "--device",
                    "nvidia.com/gpu=0",
                    "--device=nvidia.com/gpu=2",
                    "--",
                    "image"
                ]);
            }
            let inspect = |value: &serde_json::Value| {
                inspect_retained_container(
                    &locator,
                    "session-fixture",
                    "example/image:new",
                    "operation-fixture",
                    Path::new("/workspace/session-fixture"),
                    Path::new("/var/lib/hel/workers/session-fixture"),
                    &Default::default(),
                    &RetainedInspectionExecutor {
                        inspection: value.to_string(),
                    },
                )
            };
            if !docker {
                let mut wsl = inspection.clone();
                wsl[0]["Config"]["Labels"][container::CONTAINER_GPUS_LABEL] = "all".into();
                wsl[0]["Config"]["CreateCommand"] = serde_json::json!([
                    "podman",
                    "run",
                    "--device",
                    "nvidia.com/gpu=all",
                    "--",
                    "image"
                ]);
                wsl[0]["HostConfig"]["Devices"] = serde_json::json!([{"PathOnHost": "/dev/dxg"}]);
                assert_eq!(
                    inspect(&wsl).unwrap().gpus,
                    Some(mj_core::config::ContainerGpus::All)
                );
            }
            let retained = inspect(&inspection).unwrap();
            assert_eq!(retained.gpus.unwrap().as_config_value(), "0,2");
            assert_eq!(retained.shm_size, 1073741824);
            let mut inherited = inspection.clone();
            inherited[0]["Config"]["Labels"][container::CONTAINER_GPUS_LABEL] = "all".into();
            inherited[0]["HostConfig"][if docker { "DeviceRequests" } else { "Devices" }] =
                serde_json::json!([]);
            if !docker {
                inherited[0]["Config"]["CreateCommand"] =
                    serde_json::json!(["podman", "run", "--detach", "image"]);
            }
            assert!(inspect(&inherited).unwrap().gpus.is_none());
            if !docker {
                let mut omitted_nodes = inspection.clone();
                omitted_nodes[0]["HostConfig"]["Devices"] = serde_json::json!([]);
                assert_eq!(
                    inspect(&omitted_nodes)
                        .unwrap()
                        .gpus
                        .unwrap()
                        .as_config_value(),
                    "0,2"
                );
            }
            let mut mismatch = inspection.clone();
            mismatch[0]["Config"]["Labels"][container::CONTAINER_GPUS_LABEL] = "all".into();
            assert!(inspect(&mismatch).is_err());
            if docker {
                let mut all = mismatch.clone();
                all[0]["HostConfig"]["DeviceRequests"] =
                    serde_json::json!([{"Capabilities":[["gpu"]], "Count":-1, "DeviceIDs":null}]);
                assert_eq!(
                    inspect(&all).unwrap().gpus,
                    Some(mj_core::config::ContainerGpus::All)
                );
            } else {
                for bad in ["/dev/sda", "/dev/dri/card1/../sda", "/dev/dri/controlD64"] {
                    let mut invalid = inspection.clone();
                    invalid[0]["HostConfig"]["Devices"] = serde_json::json!([bad]);
                    assert!(inspect(&invalid).is_err(), "{bad}");
                }
            }
            let mut unlabeled = inspection.clone();
            unlabeled[0]["Config"]["Labels"]
                .as_object_mut()
                .unwrap()
                .remove(container::CONTAINER_GPUS_LABEL);
            assert!(inspect(&unlabeled).is_err());
            if docker {
                inspection[0]["HostConfig"]["DeviceRequests"] =
                    serde_json::json!([{"Capabilities":[["tpu"]]}]);
            } else {
                inspection[0]["HostConfig"]["Devices"] =
                    serde_json::json!([{"PathOnHost":"/dev/sda"}]);
            }
            assert!(inspect(&inspection).is_err());
        }
    }

    #[test]
    fn retained_podman_container_may_carry_the_managed_security_option() {
        let locator = TargetLocator::LocalPodman {
            container_id: "container-name".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        };
        let retained = inspect_fixture(&locator, &["label=disable"]).unwrap();
        assert_eq!(retained.name, "container-name");
    }

    #[test]
    fn upgrade_sheds_environment_the_session_now_delivers_from_a_secret_reference() {
        let locator = TargetLocator::LocalPodman {
            container_id: "container-name".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        };
        let mut inspection: serde_json::Value =
            serde_json::from_str(&retained_inspection(&[])).unwrap();
        inspection[0]["Config"]["Env"] =
            serde_json::json!(["API_KEY=sk-secret-value", "MODE=fast", "PATH=/usr/bin"]);
        let retained = inspect_retained_container(
            &locator,
            "session-fixture",
            "example/image:new",
            "operation-fixture",
            Path::new("/workspace/session-fixture"),
            Path::new("/var/lib/hel/workers/session-fixture"),
            &std::collections::BTreeSet::from(["API_KEY".to_owned()]),
            &RetainedInspectionExecutor {
                inspection: inspection.to_string(),
            },
        )
        .unwrap();
        assert_eq!(retained.environment, ["MODE=fast", "PATH=/usr/bin"]);
    }

    #[test]
    fn retained_container_rejects_a_security_option_the_replacement_would_drop() {
        let podman = TargetLocator::LocalPodman {
            container_id: "container-name".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        };
        let error = inspect_fixture(&podman, &["seccomp=unconfined"]).unwrap_err();
        assert!(
            error
                .to_string()
                .contains("storage-preserving upgrades do not support"),
            "{error:#}"
        );

        let docker = TargetLocator::LocalDocker {
            container_id: "container-name".into(),
            borrowed_from: None,
        };
        let error = inspect_fixture(&docker, &["label=disable"]).unwrap_err();
        assert!(
            error
                .to_string()
                .contains("storage-preserving upgrades do not support"),
            "{error:#}"
        );
    }

    #[test]
    fn replacement_drops_only_the_limits_the_destination_cannot_enforce() {
        use super::super::tests::{PodmanPreflightExecutor, podman_output};

        let session_id = "55555555555555555555555555555555";
        for (engine, info, dropped, kept) in [
            (
                "podman",
                r#"{"cgroupVersion":"v2","cgroupControllers":["pids","cpu"]}"#,
                "--memory",
                "--cpus",
            ),
            (
                "docker",
                r#"{"ServerVersion":"27.5.1","OSType":"linux","SecurityOptions":["name=rootless"],"CgroupVersion":"2","CgroupDriver":"systemd","CpuCfsQuota":false,"MemoryLimit":true}"#,
                "--cpus",
                "--memory",
            ),
        ] {
            let mut plan = container_upgrade_test_plan(session_id);
            plan.source_id = "source-id".into();
            plan.mounts.clear();
            plan.memory = 8 * 1024 * 1024 * 1024;
            plan.nano_cpus = 4_000_000_000;
            if engine == "docker" {
                plan.locator = TargetLocator::LocalDocker {
                    container_id: plan.name.clone(),
                    borrowed_from: None,
                };
            }
            let mut backup: serde_json::Value =
                serde_json::from_str(&retained_inspection(&[])).unwrap();
            backup[0]["Config"]["Labels"]["dev.mj.session"] = session_id.into();
            backup[0]["State"]["Running"] = false.into();
            let failure = |message: &str| CommandOutput {
                status: 1,
                stdout: vec![],
                stderr: message.as_bytes().to_vec(),
            };
            let executor = PodmanPreflightExecutor::with_outputs([
                failure("no such container"),
                podman_output(backup.to_string()),
                podman_output(info),
                failure("fixture stops after capturing the run command"),
            ]);
            let error = plan
                .replace(session_id, "test-instance", &executor)
                .unwrap_err();
            assert!(error.to_string().contains("fixture stops"), "{error:#}");
            let commands = executor.seen.borrow();
            assert_eq!(commands[2].program, engine);
            assert_eq!(commands[2].args[0], "info");
            let run = &commands[3];
            assert_eq!(run.args[0], "run");
            assert!(!run.args.iter().any(|arg| arg == dropped), "{run:?}");
            assert!(run.args.iter().any(|arg| arg == kept), "{run:?}");
            assert!(run.args.iter().any(|arg| arg == "--pids-limit"), "{run:?}");
        }
    }

    // Hard-won: #1326: automatic recreation deleted uncheckpointed workspace and cache storage.
    #[test]
    #[ignore = "requires rootless Podman, cached 2.51.0/2.52.0 images, and MJ_INSTANCE=container-upgrade-regression"]
    fn replacement_recovery_reattaches_the_same_storage_without_a_checkpoint() {
        assert_eq!(
            mj_core::config::instance_name().as_deref(),
            Some("container-upgrade-regression")
        );
        let session = mj_core::state::new_session_id().unwrap();
        let name = resource_name(&session).unwrap();
        let cache = format!("{name}-test-cache");
        let workspace = format!("/workspace/{session}");
        let large_environment = (0..20)
            .map(|index| format!("MJ_UPGRADE_ENV_{index}={}", "e".repeat(4096)))
            .collect::<Vec<_>>();
        let mut template = ContainerTemplate {
            gpus: None,
            shm_size: None,
            image: "ghcr.io/brokkai/mjolnir/session-base:2.51.0".into(),
            pull_policy: ImagePullPolicy::Never,
            extra_run_args: vec![
                "--mount".into(),
                format!("type=volume,source={cache},target=/cache"),
            ],
            workspace_storage: PodmanWorkspaceStorage::PodmanVolume,
            build_cache: None,
        };
        let storage = podman_workspace_locator_named(&template, &name).unwrap();
        let PodmanWorkspaceLocator::Volume { name: volume } = &storage else {
            unreachable!()
        };
        // Drop the containers before this retained host directory.
        let directory = tempfile::tempdir().unwrap();
        let _resources = Resources {
            containers: vec![name.clone(), format!("{name}-upgrade-test-operation")],
            volumes: vec![
                cache.clone(),
                volume.clone(),
                container::container_temporary_volume_name(&name),
            ],
        };
        let host = ImageHost::LocalPodman;
        checked(
            &host,
            vec!["volume".into(), "create".into(), cache.clone()],
            &ProcessExecutor,
        )
        .unwrap();
        for assignment in &large_environment {
            template
                .extra_run_args
                .extend(["--env".into(), assignment.clone()]);
        }
        let locator = TargetLocator::LocalPodman {
            container_id: name.clone(),
            workspace_storage: storage,
            borrowed_from: None,
        };
        let root = worker_root(&locator, &session).unwrap();
        // A source can carry a value too long for env-file transport. Refuse
        // it before stopping anything, rather than discovering the limit on
        // the far side of replacement.
        let mut unsupported = template.clone();
        unsupported.extra_run_args.truncate(2);
        unsupported.extra_run_args.extend([
            "--env".into(),
            format!("MJ_UPGRADE_TOO_LONG={}", "e".repeat(70 * 1024)),
        ]);
        let started = ProcessExecutor
            .execute(
                &container::podman_container_run(
                    &unsupported,
                    &name,
                    &session,
                    "test-instance",
                    &[],
                    None,
                    &workspace,
                )
                .unwrap(),
            )
            .unwrap();
        assert_eq!(
            started.status,
            0,
            "{}",
            String::from_utf8_lossy(&started.stderr)
        );
        let source = inspect(&host, &name, &ProcessExecutor).unwrap().unwrap();
        assert!(
            source
                .host_config
                .cap_add
                .as_ref()
                .unwrap()
                .iter()
                .any(|capability| capability.trim_start_matches("CAP_") == "PERFMON")
        );
        let error = inspect_retained_container(
            &locator,
            &session,
            "ghcr.io/brokkai/mjolnir/session-base:2.52.0",
            "unsupported",
            Path::new(&workspace),
            Path::new(&root),
            &Default::default(),
            &ProcessExecutor,
        )
        .unwrap_err();
        assert!(
            error.to_string().contains("oversized environment"),
            "{error:#}"
        );
        let unchanged = inspect(&host, &name, &ProcessExecutor).unwrap().unwrap();
        assert_eq!(unchanged.id, source.id);
        assert!(unchanged.state.running);
        checked(
            &host,
            vec!["rm".into(), "--force".into(), name.clone()],
            &ProcessExecutor,
        )
        .unwrap();
        let start = container::podman_container_run(
            &template,
            &name,
            &session,
            "test-instance",
            &[],
            None,
            &workspace,
        )
        .unwrap();
        let started = ProcessExecutor.execute(&start).unwrap();
        assert_eq!(
            started.status,
            0,
            "{}",
            String::from_utf8_lossy(&started.stderr)
        );
        // Exercise the SSH-side env-file transport through the real engine,
        // with more than a pipe buffer so input/output ordering matters.
        let output = ProcessExecutor
            .execute(
                &host
                    .command(
                        vec![
                            "podman".into(),
                            "run".into(),
                            "--rm".into(),
                            "--pull=never".into(),
                            "--env-file".into(),
                            "/dev/stdin".into(),
                            "--entrypoint".into(),
                            "sh".into(),
                            template.image.clone(),
                            "-c".into(),
                            "test \"${#MJ_UPGRADE_ENV_0}\" -eq 4096 && test \"${#MJ_UPGRADE_ENV_19}\" -eq 4096".into(),
                        ],
                        "verify engine stdin environment transport".into(),
                    )
                    .with_sensitive_stdin(
                        format!("{}\n", large_environment.join("\n")).into_bytes(),
                    ),
            )
            .unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let script = format!(
            "set -eu; mkdir -p '{workspace}/uncheckpointed-cache' '{root}'; printf workspace >'{workspace}/uncheckpointed-cache/marker'; printf cache >/cache/marker; printf journal >'{root}/journal-marker'; printf manual >/manual-layer-marker"
        );
        checked(
            &host,
            vec![
                "exec".into(),
                name.clone(),
                "sh".into(),
                "-c".into(),
                script,
            ],
            &ProcessExecutor,
        )
        .unwrap();
        let mut plan = inspect_retained_container(
            &locator,
            &session,
            "ghcr.io/brokkai/mjolnir/session-base:2.52.0",
            "test-operation",
            Path::new(&workspace),
            Path::new(&root),
            &Default::default(),
            &ProcessExecutor,
        )
        .unwrap();
        // Use the cached immutable target, keeping this isolated test offline.
        let image = checked(
            &host,
            vec![
                "image".into(),
                "inspect".into(),
                "--format".into(),
                "{{.Id}}".into(),
                plan.target_image.clone(),
            ],
            &ProcessExecutor,
        )
        .unwrap();
        plan.prepared_image = Some(String::from_utf8(image.stdout).unwrap().trim().into());
        let retained = plan.mounts.clone();
        plan.capture_control_state(&ProcessExecutor).unwrap();
        assert!(
            plan.replace(&session, "test-instance", &FailReplacementRun)
                .is_err()
        );
        let backup = inspect(&host, &plan.backup_name, &ProcessExecutor)
            .unwrap()
            .unwrap();
        assert_eq!(backup.id, plan.source_id);
        assert!(!backup.state.running);
        // Simulate a daemon replacement after the engine failed. Recovery gets
        // only the serialized plan; no checkpoint exists anywhere in this test.
        let recovered: RetainedContainer =
            serde_json::from_slice(&serde_json::to_vec(&plan).unwrap()).unwrap();
        recovered
            .replace(&session, "test-instance", &ProcessExecutor)
            .unwrap();
        recovered.restore_control_state(&ProcessExecutor).unwrap();
        recovered
            .replace(&session, "test-instance", &ProcessExecutor)
            .unwrap();
        let upgraded = inspect(&host, &name, &ProcessExecutor).unwrap().unwrap();
        assert_eq!(upgraded.host_config.cap_add, source.host_config.cap_add);
        let replacement = inspect_retained_container(
            &locator,
            &session,
            &plan.target_image,
            "observation",
            Path::new(&workspace),
            Path::new(&root),
            &Default::default(),
            &ProcessExecutor,
        )
        .unwrap();
        assert_ne!(replacement.source_id, plan.source_id);
        assert_eq!(replacement.mounts, retained);
        let script = format!(
            "set -eu; test \"$(cat '{workspace}/uncheckpointed-cache/marker')\" = workspace; test \"$(cat /cache/marker)\" = cache; test \"$(cat '{root}/journal-marker')\" = journal; test ! -e /manual-layer-marker; test \"${{#MJ_UPGRADE_ENV_0}}\" -eq 4096; test \"${{#MJ_UPGRADE_ENV_19}}\" -eq 4096"
        );
        checked(
            &host,
            vec!["exec".into(), name, "sh".into(), "-c".into(), script],
            &ProcessExecutor,
        )
        .unwrap();
        recovered.finish(&session, &ProcessExecutor).unwrap();
        recovered.finish(&session, &ProcessExecutor).unwrap();
        assert!(
            inspect(&host, &plan.backup_name, &ProcessExecutor)
                .unwrap()
                .is_none()
        );
        // A layout we cannot preserve must fail before any container mutation.
        assert!(
            inspect_retained_container(
                &locator,
                &session,
                &plan.target_image,
                "unsupported",
                Path::new("/layer-only-workspace"),
                Path::new(&root),
                &Default::default(),
                &ProcessExecutor
            )
            .is_err()
        );
        assert_eq!(
            inspect(&host, &plan.name, &ProcessExecutor)
                .unwrap()
                .unwrap()
                .id,
            replacement.source_id
        );

        // Docker-style workspaces can be ordinary recorded bind attachments.
        // Historical recovery must recognize their data instead of replaying
        // repository checkpoint contents over them, even without a Podman
        // workspace-volume locator.
        checked(
            &host,
            vec!["rm".into(), "--force".into(), plan.name.clone()],
            &ProcessExecutor,
        )
        .unwrap();
        std::fs::write(
            directory.path().join("uncheckpointed"),
            b"retained attachment",
        )
        .unwrap();
        let legacy = TargetLocator::LocalPodman {
            container_id: plan.name.clone(),
            workspace_storage: PodmanWorkspaceLocator::ContainerLayer,
            borrowed_from: None,
        };
        let mounts = [AdditionalMount {
            source: directory.path().into(),
            destination: workspace.clone().into(),
            access: MountAccess::Rw,
        }];
        assert!(
            !recover_removed_container(
                &legacy,
                &template,
                &session,
                "test-instance",
                &mounts,
                &workspace,
                false,
                &ProcessExecutor
            )
            .unwrap()
        );
        checked(
            &host,
            vec![
                "exec".into(),
                plan.name.clone(),
                "test".into(),
                "-f".into(),
                format!("{workspace}/uncheckpointed"),
            ],
            &ProcessExecutor,
        )
        .unwrap();
    }

    /// The engine's rules for one VM, as the controller sees them: one VM
    /// owns the volumes, so the replacement is the same VM with another root
    /// disk and another id, and `start` is admitted only when no other VM of
    /// this session runs.
    #[derive(Default)]
    struct FakeNitroEngine {
        vm: std::cell::RefCell<FakeVm>,
        log: std::cell::RefCell<Vec<String>>,
        /// Fail the next command whose verb starts with this text.
        fail: std::cell::RefCell<Option<&'static str>>,
    }

    #[derive(Default)]
    struct FakeVm {
        id: String,
        running: bool,
        labels: BTreeMap<String, String>,
        staged: Option<String>,
        applied: bool,
        has_previous_root: bool,
        pinned_image: Option<String>,
    }

    impl FakeNitroEngine {
        fn new(session: &str) -> Self {
            let engine = Self::default();
            *engine.vm.borrow_mut() = FakeVm {
                id: "source-id".into(),
                running: true,
                labels: BTreeMap::from([
                    ("dev.mj.managed".into(), "true".into()),
                    ("dev.mj.session".into(), session.into()),
                ]),
                ..FakeVm::default()
            };
            engine
        }

        fn inspection(&self) -> String {
            let vm = self.vm.borrow();
            serde_json::json!([{
                "Id": vm.id,
                "Name": "nitro-name",
                "Image": "sha256:source-image",
                "ImageName": "example/image:old",
                "Config": {
                    "Image": "example/image:old",
                    "Labels": vm.labels,
                    "User": "0:0",
                    "Env": ["HOME=/home/hel"],
                    "WorkingDir": "",
                    "Cmd": ["sh", "-c", container::KEEPALIVE_SCRIPT],
                    "Entrypoint": [],
                },
                "HostConfig": { "Memory": 4294967296u64, "NanoCpus": 2000000000u64, "NetworkMode": "nitro" },
                "Mounts": [
                    {"Type": "volume", "Name": "nitro-name-tmp", "Source": "/v/tmp", "Destination": "/tmp", "RW": true},
                    {"Type": "volume", "Name": "nitro-name-workspace", "Source": "/v/ws", "Destination": "/workspace/session-fixture", "RW": true},
                ],
                "State": { "Status": if vm.running { "running" } else { "exited" }, "Running": vm.running },
            }])
            .to_string()
        }
    }

    impl CommandExecutor for FakeNitroEngine {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            let ok = |stdout: &str| {
                Ok(CommandOutput {
                    status: 0,
                    stdout: stdout.as_bytes().to_vec(),
                    stderr: Vec::new(),
                })
            };
            // ssh sends the remote command as one quoted line.
            let remote = command.args.last().cloned().unwrap_or_default();
            if command.purpose == "initialize session container home" {
                // HOME initialization is a shell transaction of engine execs,
                // after the replacement VM has started.
                assert!(remote.contains(&engine_shell_words(MICROVM_ENGINE)));
                assert!(self.vm.borrow().running);
                self.log.borrow_mut().push("exec initialize-home".into());
                return ok("");
            }
            let Some(position) = remote.find("mj-microvm") else {
                bail!("unexpected command that does not go through the engine: {remote}");
            };
            let words: Vec<String> = remote[position + "mj-microvm".len()..]
                .split_whitespace()
                .map(|word| word.trim_matches('\'').to_owned())
                .filter(|word| !word.is_empty())
                .collect();
            let words = &words;
            let verb = words.join(" ");
            let failing = *self.fail.borrow();
            if let Some(prefix) = failing
                && verb.starts_with(prefix)
            {
                self.fail.borrow_mut().take();
                bail!("injected failure of `{verb}`");
            }
            self.log.borrow_mut().push(verb.clone());
            let mut vm = self.vm.borrow_mut();
            match words[0].as_str() {
                "container" if words[1] == "inspect" => {
                    drop(vm);
                    ok(&self.inspection())
                }
                "image" => ok("sha256:target-image\n"),
                // Guest commands: the tar probe, capture and restore.
                "exec" => ok(
                    "--one-file-system --unlink-first --strip-components --no-recursion --occurrence",
                ),
                "container" if words[1] == "replace-root" => {
                    let operation =
                        words[words.iter().position(|w| w == "--operation").unwrap() + 1].clone();
                    match words[2].as_str() {
                        "stage" => {
                            vm.staged = Some(operation);
                            vm.pinned_image = Some(words.last().unwrap().clone());
                        }
                        "apply" => {
                            assert!(!vm.running, "the engine refuses to swap a running VM");
                            assert_eq!(vm.staged.as_deref(), Some(operation.as_str()));
                            if !vm.applied {
                                vm.applied = true;
                                vm.has_previous_root = true;
                                vm.id = "replacement-id".into();
                                vm.labels
                                    .insert("dev.mj.container-upgrade".into(), operation);
                            }
                        }
                        "release" => {
                            vm.staged = None;
                            vm.pinned_image = None;
                            vm.has_previous_root = false;
                        }
                        other => bail!("unexpected replace-root {other}"),
                    }
                    ok("")
                }
                "stop" => {
                    vm.running = false;
                    ok("")
                }
                "start" => {
                    vm.running = true;
                    ok("")
                }
                other => bail!("unexpected engine verb {other}"),
            }
        }
    }

    // No VM may run beside its replacement (two kernels on one ext4 volume),
    // and a failure between any two engine calls must resume.
    #[test]
    fn nitro_replacement_swaps_the_root_of_the_stopped_vm_and_resumes_after_each_failure() {
        let session = "session-fixture";
        let locator = TargetLocator::SshNitro {
            ssh: mj_core::targets::SshTarget {
                destination: "host".into(),
                ssh_args: Vec::new(),
                os: Default::default(),
            },
            container_id: "nitro-name".into(),
            borrowed_from: None,
        };
        for failing in [
            None,
            Some("stop"),
            Some("container replace-root apply"),
            Some("start"),
        ] {
            let engine = FakeNitroEngine::new(session);
            let mut plan = inspect_retained_container(
                &locator,
                session,
                "example/image:new",
                "op1",
                Path::new("/workspace/session-fixture"),
                Path::new("/var/lib/hel/workers/session-fixture"),
                &Default::default(),
                &engine,
            )
            .unwrap();
            assert!(
                plan.control_state.is_some(),
                "the worker root is on the replaced disk"
            );
            plan.image_pin_reserved = true;
            plan.prepare(&engine).unwrap();
            assert_eq!(
                engine.vm.borrow().pinned_image.as_deref(),
                Some("target-image")
            );
            assert!(plan.source_is_current(&engine).unwrap());
            *engine.fail.borrow_mut() = failing;
            if failing.is_some() {
                assert!(
                    plan.replace(session, "test-instance", &engine).is_err(),
                    "{failing:?}"
                );
            }
            plan.replace(session, "test-instance", &engine).unwrap();
            plan.replace(session, "test-instance", &engine).unwrap();
            let verbs = engine.log.borrow().clone();
            let applied = verbs
                .iter()
                .filter(|v| v.starts_with("container replace-root apply"))
                .count();
            assert!((1..=2).contains(&applied), "{failing:?}: {verbs:?}");
            // The source stops before the swap and the VM starts only after it.
            let position =
                |prefix: &str| verbs.iter().rposition(|v| v.starts_with(prefix)).unwrap();
            assert!(position("stop") < position("container replace-root apply"));
            assert!(position("container replace-root apply") < position("start"));
            assert!(engine.vm.borrow().running);
            assert!(!plan.source_is_current(&engine).unwrap());

            plan.finish(session, &engine).unwrap();
            let vm = engine.vm.borrow();
            assert!(!vm.has_previous_root && vm.pinned_image.is_none() && vm.staged.is_none());
            assert_eq!(vm.labels["dev.mj.container-upgrade"], "op1");
        }
    }
}
