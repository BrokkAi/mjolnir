//! Machines (the hosts sessions run on) and the stored form of the runtimes
//! that run on them.
//!
//! The configuration file keeps these apart. `[machines.<id>]` describes a
//! host: this computer (always present, always called `local`), an SSH host,
//! or an EC2 launch template. Each machine owns its SSH connection details,
//! the remote directory bare runtimes keep workspaces in, and the mbx build
//! cache every runtime on that machine shares. `[targets.<id>]` describes a
//! runtime -- `bare`, `podman`, `docker`, `apple-container` or `nitro` -- and names the
//! machine it runs on.
//!
//! In memory nothing is split: every consumer still matches on the fused
//! [`TargetTemplate`], which pairs a host with a runtime. This module is the
//! only place that joins a stored runtime to its machine ([`resolve_target`])
//! and takes a fused target back apart ([`stored_target`]).

use std::collections::BTreeMap;
use std::path::PathBuf;

use anyhow::{Result, bail};
use serde::{Deserialize, Serialize};

use super::{
    AwsAddressSource, ContainerTemplate, PermissionMode, SshConnection, TargetBuildCache,
    TargetTemplate, default_named_machine_prefix, deserialize_target_build_cache,
    is_default_target_build_cache, unique_config_id, validate_id, validate_workspace_prefix,
};

/// The id of the machine Mjolnir itself runs on. It always exists, whether or
/// not the file has a `[machines.local]` table.
pub const LOCAL_MACHINE_ID: &str = "local";

/// The id of a machine: the key of a `[machines.<id>]` table, the `machine`
/// a runtime names, and the `machine_id` a stored placement records.
///
/// Holding one proves the text passed [`validate_id`], so a machine id read
/// from the file, the database or the API is checked once, where it enters.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(try_from = "String", into = "String")]
pub struct MachineId(String);

impl MachineId {
    /// A machine id, or an error naming why `id` is not one.
    pub fn new(id: impl Into<String>) -> Result<Self> {
        let id = id.into();
        validate_id("machine", &id)?;
        Ok(Self(id))
    }

    /// The machine Mjolnir itself runs on.
    #[must_use]
    pub fn local() -> Self {
        Self(LOCAL_MACHINE_ID.to_owned())
    }

    #[must_use]
    pub fn is_local(&self) -> bool {
        self.0 == LOCAL_MACHINE_ID
    }

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl From<MachineId> for String {
    fn from(id: MachineId) -> Self {
        id.0
    }
}

impl TryFrom<String> for MachineId {
    type Error = anyhow::Error;

    fn try_from(id: String) -> Result<Self> {
        Self::new(id)
    }
}

impl std::str::FromStr for MachineId {
    type Err = anyhow::Error;

    fn from_str(id: &str) -> Result<Self> {
        Self::new(id)
    }
}

impl std::fmt::Display for MachineId {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::ops::Deref for MachineId {
    type Target = str;

    fn deref(&self) -> &str {
        &self.0
    }
}

impl std::borrow::Borrow<str> for MachineId {
    fn borrow(&self) -> &str {
        &self.0
    }
}

impl PartialEq<str> for MachineId {
    fn eq(&self, other: &str) -> bool {
        self.0 == other
    }
}

impl PartialEq<&str> for MachineId {
    fn eq(&self, other: &&str) -> bool {
        self.0 == *other
    }
}

fn local_machine_id() -> MachineId {
    MachineId::local()
}

fn is_local_machine_id(id: &MachineId) -> bool {
    id.is_local()
}

/// One host that runtimes run on.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "kebab-case")]
pub enum Machine {
    /// This computer. Only the id `local` may hold it.
    Local {
        #[serde(
            default,
            skip_serializing_if = "is_default_target_build_cache",
            deserialize_with = "deserialize_target_build_cache"
        )]
        build_cache: Option<TargetBuildCache>,
    },
    Ssh {
        #[serde(flatten)]
        ssh: SshConnection,
        /// Where bare runtimes on this machine keep their workspaces,
        /// relative to the login home.
        #[serde(default = "default_named_machine_prefix")]
        workspace_prefix: PathBuf,
        #[serde(
            default,
            skip_serializing_if = "is_default_target_build_cache",
            deserialize_with = "deserialize_target_build_cache"
        )]
        build_cache: Option<TargetBuildCache>,
    },
    /// An EC2 launch template. Instances from it run a bare harness only.
    AwsEc2 {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        aws_profile: Option<String>,
        region: String,
        launch_template: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        launch_template_version: Option<String>,
        ssh_user: String,
        #[serde(default)]
        address_source: AwsAddressSource,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        identity_file: Option<PathBuf>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        ssh_args: Vec<String>,
    },
}

impl Machine {
    /// The `kind` spelling used in the configuration file.
    #[must_use]
    pub const fn kind_name(&self) -> &'static str {
        match self {
            Self::Local { .. } => "local",
            Self::Ssh { .. } => "ssh",
            Self::AwsEc2 { .. } => "aws-ec2",
        }
    }

    /// The build cache every runtime on this machine shares, when it has
    /// overrides of its own.
    #[must_use]
    pub const fn build_cache(&self) -> Option<&TargetBuildCache> {
        match self {
            Self::Local { build_cache } | Self::Ssh { build_cache, .. } => build_cache.as_ref(),
            // An EC2 instance is created per session, so it shares no cache.
            Self::AwsEc2 { .. } => None,
        }
    }

    fn set_build_cache(&mut self, value: Option<TargetBuildCache>) {
        match self {
            Self::Local { build_cache } | Self::Ssh { build_cache, .. } => *build_cache = value,
            Self::AwsEc2 { .. } => {}
        }
    }

    pub(super) fn validate(&self, id: &MachineId) -> Result<()> {
        match self {
            Self::Local { build_cache } => {
                if !id.is_local() {
                    bail!(
                        "machine {id:?} is this machine, which is always called {LOCAL_MACHINE_ID:?}"
                    );
                }
                if let Some(build_cache) = build_cache {
                    build_cache.validate(id)?;
                }
                Ok(())
            }
            Self::Ssh {
                ssh,
                workspace_prefix,
                build_cache,
            } => {
                if id.is_local() {
                    bail!("machine {LOCAL_MACHINE_ID:?} is reserved for this machine");
                }
                ssh.validate(id)?;
                validate_workspace_prefix(&format!("machine {id}"), workspace_prefix)?;
                if let Some(build_cache) = build_cache {
                    build_cache.validate(id)?;
                }
                Ok(())
            }
            Self::AwsEc2 {
                aws_profile,
                region,
                launch_template,
                launch_template_version,
                ssh_user,
                ..
            } => {
                if id.is_local() {
                    bail!("machine {LOCAL_MACHINE_ID:?} is reserved for this machine");
                }
                if region.trim().is_empty()
                    || launch_template.trim().is_empty()
                    || ssh_user.trim().is_empty()
                {
                    bail!("AWS machine {id:?} requires region, launch_template, and ssh_user");
                }
                if aws_profile.as_deref().is_some_and(str::is_empty)
                    || launch_template_version
                        .as_deref()
                        .is_some_and(str::is_empty)
                {
                    bail!("AWS machine {id:?} contains an empty optional value");
                }
                Ok(())
            }
        }
    }
}

/// Every machine in `machines`, validated, plus the checks that only make
/// sense across the whole collection.
pub(super) fn validate_machines(machines: &BTreeMap<MachineId, Machine>) -> Result<()> {
    for (id, machine) in machines {
        machine.validate(id)?;
    }
    let ssh: Vec<(&MachineId, &SshConnection)> = machines
        .iter()
        .filter_map(|(id, machine)| match machine {
            Machine::Ssh { ssh, .. } => Some((id, ssh)),
            _ => None,
        })
        .collect();
    for (index, (id, connection)) in ssh.iter().enumerate() {
        if let Some((other, _)) = ssh[..index]
            .iter()
            .find(|(_, candidate)| *candidate == *connection)
        {
            bail!("machines {other:?} and {id:?} describe the same host");
        }
    }
    Ok(())
}

/// One runtime as the configuration file stores it: a kind, the machine it
/// runs on, and the settings that belong to the runtime rather than the host.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "kebab-case")]
pub enum StoredTarget {
    Bare {
        #[serde(
            default = "local_machine_id",
            skip_serializing_if = "is_local_machine_id"
        )]
        machine: MachineId,
        /// Only meaningful on an SSH machine; a bare runtime on this machine
        /// always uses the configured approvals.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        permissions: Option<PermissionMode>,
    },
    Podman {
        #[serde(
            default = "local_machine_id",
            skip_serializing_if = "is_local_machine_id"
        )]
        machine: MachineId,
        #[serde(flatten)]
        container: ContainerTemplate,
    },
    Docker {
        #[serde(
            default = "local_machine_id",
            skip_serializing_if = "is_local_machine_id"
        )]
        machine: MachineId,
        #[serde(flatten)]
        container: ContainerTemplate,
    },
    AppleContainer {
        #[serde(
            default = "local_machine_id",
            skip_serializing_if = "is_local_machine_id"
        )]
        machine: MachineId,
        #[serde(flatten)]
        container: ContainerTemplate,
    },
    /// An AWS Nitro Sandbox: a microVM per session on an EC2 host reached
    /// over SSH. Only an SSH machine can hold it, so the machine is required.
    Nitro {
        machine: MachineId,
        #[serde(flatten)]
        container: ContainerTemplate,
    },
}

/// The five runtime kinds a version 11 configuration may name.
pub(super) const STORED_TARGET_KINDS: [&str; 5] =
    ["bare", "podman", "docker", "apple-container", "nitro"];

impl StoredTarget {
    /// The machine this runtime runs on.
    #[must_use]
    pub fn machine(&self) -> &MachineId {
        match self {
            Self::Bare { machine, .. }
            | Self::Podman { machine, .. }
            | Self::Docker { machine, .. }
            | Self::AppleContainer { machine, .. }
            | Self::Nitro { machine, .. } => machine,
        }
    }

    fn container(&self) -> Option<&ContainerTemplate> {
        match self {
            Self::Bare { .. } => None,
            Self::Podman { container, .. }
            | Self::Docker { container, .. }
            | Self::AppleContainer { container, .. }
            | Self::Nitro { container, .. } => Some(container),
        }
    }
}

/// The machine a runtime names, with `local` supplied even when the file has
/// no `[machines.local]` table.
fn machine_for(
    id: &str,
    machine_id: &MachineId,
    machines: &BTreeMap<MachineId, Machine>,
) -> Result<Machine> {
    if let Some(machine) = machines.get(machine_id) {
        return Ok(machine.clone());
    }
    if machine_id.is_local() {
        return Ok(Machine::Local { build_cache: None });
    }
    bail!("target {id:?} names machine {machine_id:?}, which is not defined")
}

/// Join a stored runtime to its machine, producing the fused target every
/// other part of Mjolnir works with.
pub fn resolve_target(
    id: &str,
    target: &StoredTarget,
    machines: &BTreeMap<MachineId, Machine>,
) -> Result<TargetTemplate> {
    let machine_id = target.machine();
    let machine = machine_for(id, machine_id, machines)?;
    if target
        .container()
        .is_some_and(|container| !is_default_target_build_cache(&container.build_cache))
    {
        bail!("target {id:?} sets build_cache, which now belongs to [machines.{machine_id}]");
    }
    let with_cache = |container: &ContainerTemplate| {
        let mut container = container.clone();
        container.build_cache = machine.build_cache().cloned();
        container
    };
    match target {
        StoredTarget::Bare { permissions, .. } => match &machine {
            Machine::Local { .. } => {
                if permissions.is_some() {
                    bail!(
                        "target {id:?} sets permissions, which only applies to a bare runtime on an SSH machine"
                    );
                }
                Ok(TargetTemplate::LocalBare)
            }
            Machine::Ssh {
                ssh,
                workspace_prefix,
                ..
            } => Ok(TargetTemplate::SshBare {
                ssh: ssh.clone(),
                permissions: permissions.unwrap_or(PermissionMode::Guardian),
                workspace_prefix: workspace_prefix.clone(),
            }),
            Machine::AwsEc2 {
                aws_profile,
                region,
                launch_template,
                launch_template_version,
                ssh_user,
                address_source,
                identity_file,
                ssh_args,
            } => {
                if permissions.is_some() {
                    bail!(
                        "target {id:?} sets permissions, which only applies to a bare runtime on an SSH machine"
                    );
                }
                Ok(TargetTemplate::AwsEc2 {
                    aws_profile: aws_profile.clone(),
                    region: region.clone(),
                    launch_template: launch_template.clone(),
                    launch_template_version: launch_template_version.clone(),
                    ssh_user: ssh_user.clone(),
                    address_source: address_source.clone(),
                    identity_file: identity_file.clone(),
                    ssh_args: ssh_args.clone(),
                })
            }
        },
        StoredTarget::Podman { container, .. } => match &machine {
            Machine::Local { .. } => Ok(TargetTemplate::LocalPodman {
                container: with_cache(container),
            }),
            Machine::Ssh { ssh, .. } if ssh.os.is_windows() => {
                bail!("target {id:?}: a Windows SSH machine runs a bare harness only")
            }
            Machine::Ssh { ssh, .. } => Ok(TargetTemplate::SshPodman {
                ssh: ssh.clone(),
                container: with_cache(container),
            }),
            Machine::AwsEc2 { .. } => {
                bail!("target {id:?}: an EC2 machine runs a bare harness only")
            }
        },
        StoredTarget::Docker { container, .. } => match &machine {
            Machine::Local { .. } => Ok(TargetTemplate::LocalDocker {
                container: with_cache(container),
            }),
            Machine::Ssh { ssh, .. } if ssh.os.is_windows() => {
                bail!("target {id:?}: a Windows SSH machine runs a bare harness only")
            }
            Machine::Ssh { ssh, .. } => Ok(TargetTemplate::SshDocker {
                ssh: ssh.clone(),
                container: with_cache(container),
            }),
            Machine::AwsEc2 { .. } => {
                bail!("target {id:?}: an EC2 machine runs a bare harness only")
            }
        },
        StoredTarget::AppleContainer { container, .. } => match &machine {
            Machine::Local { .. } => Ok(TargetTemplate::AppleContainer {
                container: with_cache(container),
            }),
            Machine::Ssh { ssh, .. } if ssh.os.is_windows() => {
                bail!("target {id:?}: a Windows SSH machine runs a bare harness only")
            }
            Machine::Ssh { ssh, .. } => Ok(TargetTemplate::SshAppleContainer {
                ssh: ssh.clone(),
                container: with_cache(container),
            }),
            Machine::AwsEc2 { .. } => {
                bail!("target {id:?}: an EC2 machine runs a bare harness only")
            }
        },
        StoredTarget::Nitro { container, .. } => match &machine {
            Machine::Local { .. } => {
                bail!("target {id:?}: a Nitro sandbox runs on an SSH machine, not on this machine")
            }
            Machine::Ssh { ssh, .. } if ssh.os.is_windows() => {
                bail!("target {id:?}: a Windows SSH machine runs a bare harness only")
            }
            Machine::Ssh { ssh, .. } => Ok(TargetTemplate::SshNitro {
                ssh: ssh.clone(),
                container: with_cache(container),
            }),
            Machine::AwsEc2 { .. } => {
                bail!("target {id:?}: an EC2 machine runs a bare harness only")
            }
        },
    }
}

/// The id of the machine in `machines` equal to `wanted`, inserting it under a
/// collision-free id derived from `base` when it is not there yet.
fn machine_id_for(
    machines: &mut BTreeMap<MachineId, Machine>,
    wanted: Machine,
    base: &str,
) -> MachineId {
    if let Some((id, _)) = machines.iter().find(|(_, candidate)| **candidate == wanted) {
        return id.clone();
    }
    let id = generated_machine_id(machines, base);
    machines.insert(id.clone(), wanted);
    id
}

/// A machine id derived from `base` that no machine in `machines` holds yet.
/// A `base` that is not a valid id falls back to `machine`.
fn generated_machine_id(machines: &BTreeMap<MachineId, Machine>, base: &str) -> MachineId {
    let base = if validate_id("machine", base).is_ok() {
        base
    } else {
        "machine"
    };
    MachineId::new(unique_config_id(machines, base))
        .expect("a derived machine id is a valid configuration id")
}

/// The id of this machine, making sure `machines` holds it and that it owns
/// the build cache settings a local container runtime carried.
fn local_machine_for(
    machines: &mut BTreeMap<MachineId, Machine>,
    build_cache: Option<&TargetBuildCache>,
    target_id: &str,
) -> MachineId {
    let entry = machines
        .entry(MachineId::local())
        .or_insert(Machine::Local { build_cache: None });
    fold_build_cache(entry, build_cache, LOCAL_MACHINE_ID, target_id);
    MachineId::local()
}

/// The id of the SSH machine in `machines` reaching `ssh`, creating it when
/// absent. At most one machine may hold a given connection, so the connection
/// alone identifies it.
fn ssh_machine_id(
    machines: &mut BTreeMap<MachineId, Machine>,
    ssh: &SshConnection,
    workspace_prefix: Option<&PathBuf>,
    build_cache: Option<&TargetBuildCache>,
    target_id: &str,
) -> MachineId {
    let id = match find_ssh_machine(machines, ssh) {
        Some(id) => id.clone(),
        None => {
            let base = if validate_id("machine", &ssh.host).is_ok() {
                ssh.host.clone()
            } else {
                target_id.to_owned()
            };
            let id = generated_machine_id(machines, &base);
            machines.insert(
                id.clone(),
                Machine::Ssh {
                    ssh: ssh.clone(),
                    workspace_prefix: workspace_prefix
                        .cloned()
                        .unwrap_or_else(default_named_machine_prefix),
                    build_cache: None,
                },
            );
            id
        }
    };
    let machine = machines.get_mut(&id).expect("machine just resolved");
    if let (
        Some(prefix),
        Machine::Ssh {
            workspace_prefix: current,
            ..
        },
    ) = (workspace_prefix, &mut *machine)
        && current != prefix
    {
        tracing::warn!(
            machine = %id,
            target = target_id,
            "keeping the workspace directory already set for this machine and ignoring the one on this runtime"
        );
    }
    fold_build_cache(machine, build_cache, &id, target_id);
    id
}

/// Move a container runtime's build cache overrides onto its machine, which
/// owns them now. The first non-default setting for a machine wins.
fn fold_build_cache(
    machine: &mut Machine,
    build_cache: Option<&TargetBuildCache>,
    machine_id: &str,
    target_id: &str,
) {
    let Some(build_cache) = build_cache.filter(|cache| !cache.is_default()) else {
        return;
    };
    match machine.build_cache() {
        Some(existing) if existing != build_cache => tracing::warn!(
            machine = machine_id,
            target = target_id,
            "keeping the build cache settings already set for this machine and ignoring the ones on this runtime"
        ),
        Some(_) => {}
        None => machine.set_build_cache(Some(build_cache.clone())),
    }
}

/// Take a fused target apart: return the runtime as the file stores it, and
/// make sure `machines` holds the host it runs on.
///
/// This is both what saving does and how a configuration written before
/// version 11 is migrated, because a legacy `[targets.<id>]` table parses into
/// exactly the same fused [`TargetTemplate`].
pub fn stored_target(
    id: &str,
    target: &TargetTemplate,
    machines: &mut BTreeMap<MachineId, Machine>,
) -> StoredTarget {
    let without_cache = |container: &ContainerTemplate| {
        let mut container = container.clone();
        container.build_cache = None;
        container
    };
    match target {
        TargetTemplate::LocalBare => StoredTarget::Bare {
            machine: MachineId::local(),
            permissions: None,
        },
        TargetTemplate::LocalPodman { container } => StoredTarget::Podman {
            machine: local_machine_for(machines, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::LocalDocker { container } => StoredTarget::Docker {
            machine: local_machine_for(machines, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::AppleContainer { container } => StoredTarget::AppleContainer {
            machine: local_machine_for(machines, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::SshBare {
            ssh,
            permissions,
            workspace_prefix,
        } => StoredTarget::Bare {
            machine: ssh_machine_id(machines, ssh, Some(workspace_prefix), None, id),
            permissions: Some(*permissions),
        },
        TargetTemplate::SshPodman { ssh, container } => StoredTarget::Podman {
            machine: ssh_machine_id(machines, ssh, None, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::SshDocker { ssh, container } => StoredTarget::Docker {
            machine: ssh_machine_id(machines, ssh, None, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::SshAppleContainer { ssh, container } => StoredTarget::AppleContainer {
            machine: ssh_machine_id(machines, ssh, None, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::SshNitro { ssh, container } => StoredTarget::Nitro {
            machine: ssh_machine_id(machines, ssh, None, container.build_cache.as_ref(), id),
            container: without_cache(container),
        },
        TargetTemplate::AwsEc2 { .. } => StoredTarget::Bare {
            machine: machine_id_for(
                machines,
                aws_machine(target).expect("an EC2 target has an EC2 machine"),
                id,
            ),
            permissions: None,
        },
    }
}

/// The EC2 machine an EC2 target launches from. Two EC2 targets are on the
/// same machine exactly when every launch setting matches.
fn aws_machine(target: &TargetTemplate) -> Option<Machine> {
    let TargetTemplate::AwsEc2 {
        aws_profile,
        region,
        launch_template,
        launch_template_version,
        ssh_user,
        address_source,
        identity_file,
        ssh_args,
    } = target
    else {
        return None;
    };
    Some(Machine::AwsEc2 {
        aws_profile: aws_profile.clone(),
        region: region.clone(),
        launch_template: launch_template.clone(),
        launch_template_version: launch_template_version.clone(),
        ssh_user: ssh_user.clone(),
        address_source: address_source.clone(),
        identity_file: identity_file.clone(),
        ssh_args: ssh_args.clone(),
    })
}

/// The id of the SSH machine reaching `ssh`. At most one machine may hold a
/// given connection, so the connection alone identifies it.
fn find_ssh_machine<'a>(
    machines: &'a BTreeMap<MachineId, Machine>,
    ssh: &SshConnection,
) -> Option<&'a MachineId> {
    machines
        .iter()
        .find(|(_, machine)| matches!(machine, Machine::Ssh { ssh: other, .. } if other == ssh))
        .map(|(id, _)| id)
}

/// The id of the machine in `machines` a fused target runs on, matched the
/// way saving matches it, or `None` when no machine there holds it yet.
/// Every local runtime runs on `local`, which exists whether or not
/// `machines` names it.
pub fn target_machine_id(
    target: &TargetTemplate,
    machines: &BTreeMap<MachineId, Machine>,
) -> Option<MachineId> {
    match target {
        TargetTemplate::LocalBare
        | TargetTemplate::LocalPodman { .. }
        | TargetTemplate::LocalDocker { .. }
        | TargetTemplate::AppleContainer { .. } => Some(MachineId::local()),
        TargetTemplate::SshBare { ssh, .. }
        | TargetTemplate::SshPodman { ssh, .. }
        | TargetTemplate::SshDocker { ssh, .. }
        | TargetTemplate::SshAppleContainer { ssh, .. }
        | TargetTemplate::SshNitro { ssh, .. } => find_ssh_machine(machines, ssh).cloned(),
        TargetTemplate::AwsEc2 { .. } => {
            let wanted = aws_machine(target)?;
            machines
                .iter()
                .find(|(_, machine)| **machine == wanted)
                .map(|(id, _)| id.clone())
        }
    }
}

/// The runtime half of a fused target: `bare`, `podman`, `docker`,
/// `apple-container` or `nitro`, as `[targets.<id>]` spells its `kind`.
#[must_use]
pub const fn runtime_kind_name(target: &TargetTemplate) -> &'static str {
    match target {
        TargetTemplate::LocalBare
        | TargetTemplate::SshBare { .. }
        | TargetTemplate::AwsEc2 { .. } => "bare",
        TargetTemplate::LocalPodman { .. } | TargetTemplate::SshPodman { .. } => "podman",
        TargetTemplate::LocalDocker { .. } | TargetTemplate::SshDocker { .. } => "docker",
        TargetTemplate::AppleContainer { .. } | TargetTemplate::SshAppleContainer { .. } => {
            "apple-container"
        }
        TargetTemplate::SshNitro { .. } => "nitro",
    }
}

/// The version 11 spelling a configuration written before the split should
/// use, named in the error a version 11 file gets for an old `kind`.
pub(super) fn legacy_kind_advice(kind: &str) -> Option<(&'static str, &'static str)> {
    match kind {
        "local-bare" => Some(("bare", LOCAL_MACHINE_ID)),
        "local-podman" => Some(("podman", LOCAL_MACHINE_ID)),
        "local-docker" => Some(("docker", LOCAL_MACHINE_ID)),
        "ssh-bare" => Some((
            "bare",
            "the id of an [machines.<id>] entry with kind = \"ssh\"",
        )),
        "ssh-podman" => Some((
            "podman",
            "the id of an [machines.<id>] entry with kind = \"ssh\"",
        )),
        "ssh-docker" => Some((
            "docker",
            "the id of an [machines.<id>] entry with kind = \"ssh\"",
        )),
        "aws-ec2" => Some((
            "bare",
            "the id of an [machines.<id>] entry with kind = \"aws-ec2\"",
        )),
        _ => None,
    }
}
