//! Pure target and resume compatibility contracts shared by control surfaces.

use anyhow::{Result, bail};
use mj_core::config::{Config, TargetTemplate, is_bare_project_target};
use mj_core::state::{Checkout, ManagedWorktreeTarget, SessionRecord};

// Session tools and harnesses are installed after cloning the project.
pub use mj_core::config::DEFAULT_SESSION_IMAGE as DEFAULT_IMAGE;

/// Convert a configured bare target to the durable target identity stored on
/// managed worktrees.
pub fn managed_worktree_target(template: &TargetTemplate) -> Result<ManagedWorktreeTarget> {
    match template {
        TargetTemplate::LocalBare => Ok(ManagedWorktreeTarget::Local),
        TargetTemplate::SshBare { ssh, .. } => {
            let destination = match &ssh.user {
                Some(user) => format!("{user}@{}", ssh.host),
                None => ssh.host.clone(),
            };
            // The same arguments the controller's SSH backend uses. Only the
            // location they name (see `ManagedWorktreeTarget::same_location`)
            // decides whether a resume stays put.
            let ssh_args = mj_core::targets::ssh_args_with_identity(
                &ssh.extra_args,
                ssh.identity_file.as_deref(),
            );
            Ok(ManagedWorktreeTarget::Ssh {
                destination,
                ssh_args,
            })
        }
        _ => bail!("managed raw worktrees require a bare target"),
    }
}

/// What a resume has to do to the session record before it provisions.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ResumePlan {
    /// Keep the session in the representation it already has.
    InPlace,
    /// Move a raw checkout session into a workspace target as a bundle
    /// session. Only a whole checkout on this machine reaches this plan; the
    /// conversion still requires that checkout to have a network Git remote,
    /// which only Git can answer.
    RawToWorkspace,
    /// A remote raw checkout has a recovery copy; the daemon must classify its host.
    NeedsDaemonDecision,
    /// Move a bundle session out of its workspace into a raw local worktree.
    WorkspaceToRaw,
}

/// Whether `session` may resume on `target_id`, and what the resume must do to
/// the session record. The error is shown to the person choosing the target, so
/// it says where the session is tied down and what to pick instead.
///
/// This decides representation only. It performs no I/O, so it can run on every
/// row of a target picker.
pub fn resume_compatibility(
    session: &SessionRecord,
    config: &Config,
    target_id: &str,
) -> Result<ResumePlan, String> {
    let checkout = session.checkout();
    resume_compatibility_with_checkout(session, &checkout, config, target_id)
}

/// The same compatibility decision using a checkout resolved by State when
/// the caller has the session's sub-agent relationship available.
pub fn resume_compatibility_with_checkout(
    session: &SessionRecord,
    checkout: &Checkout<'_>,
    config: &Config,
    target_id: &str,
) -> Result<ResumePlan, String> {
    let Some(target) = config.targets.get(target_id) else {
        return Err(format!("target {target_id} is no longer configured"));
    };
    let project_directory = checkout.project_directory();
    let Some(project_directory) = project_directory else {
        if matches!(target, TargetTemplate::LocalBare) {
            return workspace_to_raw_compatibility(session, config);
        }
        return Ok(ResumePlan::InPlace);
    };
    let directory = project_directory.display();
    let worktree = match checkout {
        Checkout::ManagedWorktree { worktree, .. } => Some(*worktree),
        Checkout::Attached { .. } | Checkout::Borrowed { .. } => None,
        Checkout::ManagedWorkspace => None,
    };
    let Some(worktree) = worktree else {
        if matches!(checkout, Checkout::Attached { .. })
            && !is_bare_project_target(target)
            && !session
                .project
                .as_ref()
                .is_some_and(|project| project.primary_is_plain_directory())
            && (session.published_mirror_at_ms.is_some()
                || session.checkpoint.is_some()
                    && matches!(
                        session.state,
                        mj_core::state::SessionState::Stopped
                            | mj_core::state::SessionState::Error
                            | mj_core::state::SessionState::Disconnected
                    ))
            && ((session.state == mj_core::state::SessionState::Stopped
                && session.target.is_none()
                && (session.machine_id.as_ref().is_some_and(|id| !id.is_local())
                    || !config.targets.contains_key(&session.target_template_id)))
                || matches!(
                    session.target.as_deref(),
                    Some(
                        mj_core::state::TargetLocator::SshBare { .. }
                            | mj_core::state::TargetLocator::SshHostBare { .. }
                    )
                )
                || matches!(
                    config.targets.get(&session.target_template_id),
                    Some(TargetTemplate::SshBare { .. })
                ))
        {
            return Ok(ResumePlan::NeedsDaemonDecision);
        }
        let Some(previous) = config.targets.get(&session.target_template_id) else {
            return Err(
                "the bare target this session last used is no longer configured".to_owned(),
            );
        };
        if is_bare_project_target(target) {
            if matches!(previous, TargetTemplate::LocalBare)
                == matches!(target, TargetTemplate::LocalBare)
            {
                return Ok(ResumePlan::InPlace);
            }
            return Err(format!(
                "this session opens {directory} directly on its host; resume it on the same kind of bare target"
            ));
        }
        if session
            .project
            .as_ref()
            .is_some_and(|project| project.primary_is_plain_directory())
        {
            return Err(format!(
                "{directory} is a directory project without a committed Git checkout; resume it on a local bare target"
            ));
        }
        // A checkout on this machine can become an isolated workspace: the
        // resume re-snapshots it against its own network remote. Whether the
        // recorded directory really is a whole checkout with such a remote
        // needs Git, so the conversion plan decides that, not the picker.
        if matches!(previous, TargetTemplate::LocalBare) {
            return Ok(ResumePlan::RawToWorkspace);
        }
        return Err(format!(
            "this session opens {directory} on an SSH host; resume it on a bare target there"
        ));
    };
    match managed_worktree_target(target) {
        Ok(resume_target) if resume_target.same_location(&worktree.target) => {
            Ok(ResumePlan::InPlace)
        }
        Ok(_) => Err(format!(
            "this session's working tree lives on {}; resume it there",
            managed_worktree_location(&worktree.target)
        )),
        Err(_) if worktree.target != ManagedWorktreeTarget::Local => Err(format!(
            "this session works directly in {directory} on {}; resume it on a bare target there",
            managed_worktree_location(&worktree.target)
        )),
        // A whole managed worktree on this machine converts: the resume
        // re-snapshots it against the owning checkout's network remote.
        Err(_) if worktree.worktree_root == project_directory => Ok(ResumePlan::RawToWorkspace),
        Err(_) => Err(format!(
            "this session opens {directory}, a subdirectory of its checkout; resume it on a bare target"
        )),
    }
}

/// Why a bundle session cannot resume on a local bare target. A bare target has
/// no managed workspace to restore the bundle into.
const BUNDLE_ON_LOCAL_BARE: &str = "this session was created from a project bundle; a local bare target only hosts raw project sessions — resume it on a container, SSH, or EC2 target";

/// Whether a bundle session can leave its workspace for a checkout on this
/// machine. Only a single repository already on this machine can become one.
fn workspace_to_raw_compatibility(
    session: &SessionRecord,
    config: &Config,
) -> Result<ResumePlan, String> {
    // A host checkout can share or clone later history. Keep cutoff sessions
    // in their independent bundle workspace, just as they started at launch.
    if session
        .checkout
        .as_ref()
        .is_some_and(|checkout| checkout.no_later_history)
    {
        return Ok(ResumePlan::InPlace);
    }
    let Some(bundle) = session.project_bundle(config) else {
        return Err(BUNDLE_ON_LOCAL_BARE.to_owned());
    };
    let [repository] = bundle.repositories.as_slice() else {
        return Err(format!(
            "this session's project has {} repositories; a local bare target holds one checkout — resume it on a container, SSH, or EC2 target",
            bundle.repositories.len()
        ));
    };
    if repository.local.is_none() {
        return Err(
            "this session's project came from GitHub; resume it on a container, SSH, or EC2 target"
                .to_owned(),
        );
    }
    Ok(ResumePlan::WorkspaceToRaw)
}

/// Where a managed worktree's checkout physically lives, in words a user
/// reads.
fn managed_worktree_location(target: &ManagedWorktreeTarget) -> String {
    match target {
        ManagedWorktreeTarget::Local => "this machine".to_owned(),
        ManagedWorktreeTarget::Ssh { destination, .. } => destination.clone(),
    }
}
