//! Physical teardown belongs to an environment, never to a session's UI row.
use super::Controller;
use anyhow::{Context, Result, bail, ensure};
use mj_core::config::Config;
use mj_core::state::{ManagedWorktree, SessionRecord};
use mj_core::targets::SshTrafficClass;
use std::path::PathBuf;

use super::backend::recorded_backend_locator;
use super::lifecycle::BranchDisposition;
use crate::database::{self, EnvironmentPhase, EnvironmentRecord, EnvironmentWorker};
use crate::targets::{self, CommandExecutor};
use crate::worker_lifecycle::WorkerPermit;

/// Issued after retirement closes admission and every managed Stop completes.
/// Ancestor-first child admissions prevent accepted mutations from
/// racing Stop or physical removal. Fields are private: callers cannot invent proof.
pub(super) struct Reclamation {
    environment: EnvironmentRecord,
    workers: Vec<(EnvironmentWorker, targets::TargetLocator)>,
    permits: Vec<WorkerPermit>,
    removed_placement: bool,
}

/// Exact worker whose managed Stop completed under retained launch permits.
pub(crate) struct StoppedWorker<'a> {
    permit: &'a WorkerPermit,
    target: &'a targets::TargetLocator,
    root: String,
}
impl targets::StoppedWorkerProof for StoppedWorker<'_> {
    fn session_id(&self) -> &str {
        self.permit.session_id()
    }
    fn target(&self) -> &targets::TargetLocator {
        self.target
    }
    fn root(&self) -> &str {
        &self.root
    }
}
impl<'a> StoppedWorker<'a> {
    fn new(permit: &'a WorkerPermit, target: &'a targets::TargetLocator, root: String) -> Self {
        Self {
            permit,
            target,
            root,
        }
    }
}
impl Reclamation {
    fn stopped_worker<'a>(
        &'a self,
        worker: &'a EnvironmentWorker,
        target: &'a targets::TargetLocator,
    ) -> Result<StoppedWorker<'a>> {
        ensure!(
            self.workers
                .iter()
                .any(|(entry, location)| std::ptr::eq(entry, worker) && location == target),
            "retirement does not cover worker placement"
        );
        let permit = self
            .permits
            .iter()
            .find(|permit| permit.session_id() == worker.session_id)
            .context("retirement does not hold worker permit")?;
        Ok(StoppedWorker::new(
            permit,
            target,
            targets::worker_root(target, &worker.session_id)?,
        ))
    }
}

fn backend(worker: &EnvironmentWorker, config: &Config) -> Result<targets::TargetLocator> {
    recorded_backend_locator(
        &worker.target,
        &worker.session_id,
        &worker.target_template_id,
        worker.machine_id.as_ref(),
        worker.runtime.as_ref(),
        config,
    )
}

fn worker_shares_placement(
    placement: &database::EnvironmentPlacement,
    worker: &EnvironmentWorker,
) -> bool {
    placement
        .target
        .as_ref()
        .is_some_and(|target| target.same_resource(&worker.target))
        || placement
            .machine_id
            .as_ref()
            .is_some_and(|machine| worker.machine_id.as_ref() == Some(machine))
}

/// Workers whose stops would be skipped if this environment's placement is lost.
pub fn loss_affected_workers(session_id: &str) -> Result<Vec<String>> {
    let mut ids = std::collections::BTreeSet::from([session_id.to_owned()]);
    let Some(session) = database::read_durable_session_record(session_id)? else {
        return Ok(ids.into_iter().collect());
    };
    for environment in database::worker_environments(session_id)? {
        let placement = &environment.placement;
        if environment.owner_session_id != session_id
            || placement.target.as_ref() != session.target.as_deref()
            || placement.machine_id != session.machine_id
            || placement.target_template_id != session.target_template_id
        {
            continue;
        }
        for worker in database::environment_workers(&environment.id)? {
            if worker_shares_placement(placement, &worker) {
                ids.insert(worker.session_id);
            }
        }
    }
    Ok(ids.into_iter().collect())
}

impl Reclamation {
    pub fn acquire(
        admission: &crate::recovery_gate::SessionAdmission,
        environment: EnvironmentRecord,
        config: &Config,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<Self> {
        Self::acquire_with_loss(admission, environment, config, executor, None)
    }

    fn acquire_with_loss(
        admission: &crate::recovery_gate::SessionAdmission,
        environment: EnvironmentRecord,
        config: &Config,
        executor: &(impl CommandExecutor + Sync),
        loss: Option<&ConfirmedTargetLoss>,
    ) -> Result<Self> {
        // The physical owner is always first, including environments with no
        // workers yet. All entry points share this ordering with lifecycle.
        let mut permits = vec![WorkerPermit::acquire(
            &environment.owner_session_id,
            admission,
        )?];
        let gate = admission.gate_and_session().0;
        let (environment, workers) = database::begin_environment_retirement(&environment.id)?;
        let placement = &environment.placement;
        let removed_placement = loss.is_some_and(|loss| {
            placement.target.as_ref() == Some(&loss.target)
                && placement.machine_id == loss.machine_id
                && placement.target_template_id == loss.target_template_id
        });
        let worker_removed = |worker: &EnvironmentWorker| {
            removed_placement && worker_shares_placement(placement, worker)
        };
        if removed_placement {
            tracing::warn!(session_id = %environment.owner_session_id, target = ?placement.target, "retiring placement confirmed gone");
        }
        // Reviewers can nest under workers. Suspend/ForceDestroy acquire
        // parent then child, so retirement must take ancestors first too.
        // Keep every capability through Stop and removal; releasing one in
        // between would admit a checkpoint or a delivery into the target.
        let mut admitted = std::collections::BTreeSet::from([environment.owner_session_id.clone()]);
        for worker in &workers {
            let id = &worker.session_id;
            if admitted.insert(id.clone()) {
                let child = futures::executor::block_on(gate.enter_foreground(
                    id,
                    "environment retirement",
                    crate::recovery_gate::LifecycleOrigin::Automatic,
                    &std::sync::atomic::AtomicBool::new(false),
                    executor,
                ))?;
                permits.push(WorkerPermit::acquire(id, &child)?);
            }
        }
        for worker in &workers {
            if worker_removed(worker)
                && let Some(intent) = database::load_worker_restart(&worker.session_id)?
                && intent.target.same_resource(&worker.target)
            {
                database::finish_worker_restart(&worker.session_id, &intent.operation_id)?;
            }
        }
        let workers = workers
            .into_iter()
            .filter(|worker| {
                let removed = worker_removed(worker);
                if removed && !(removed_placement && worker.session_id == environment.owner_session_id) {
                    tracing::warn!(session_id = %worker.session_id, target = ?worker.target, "retiring worker placement removed from configuration");
                }
                !removed
            })
            .map(|worker| {
                let target = backend(&worker, config)
                    .with_context(|| format!("resolve environment worker {}", worker.session_id))?;
                Ok((worker, target))
            })
            .collect::<Result<Vec<_>>>()?;
        let mut quiesced = Vec::new();
        for (worker, target) in &workers {
            if !targets::is_borrowed(target)
                && let Some(plan) = targets::stop_container_plan(target, &worker.session_id)?
            {
                plan.execute(executor)
                    .with_context(|| format!("stop environment worker {}", worker.session_id))?;
                quiesced.push(&worker.target);
            }
        }
        let results = std::thread::scope(|scope| {
            let handles = workers
                .iter()
                .filter(|(worker, _)| {
                    !quiesced
                        .iter()
                        .any(|stopped| stopped.same_resource(&worker.target))
                })
                .map(|(worker, target)| {
                    let permit = permits
                        .iter()
                        .find(|permit| permit.session_id() == worker.session_id)
                        .expect("environment worker permit disappeared");
                    scope.spawn(move || {
                        permit.scope_blocking(|| -> Result<()> {
                            let root = targets::worker_root(target, &worker.session_id)?;
                            // Retirement removes the root next, so the worker
                            // gets no TERM grace: nothing in it needs flushing.
                            if let Err(error) = super::worker_binary::kill_retired_worker(
                                permit, executor, target, &root,
                            ) {
                                if !targets::is_borrowed(target)
                                    && targets::cleanup_target_is_confirmed_absent(
                                        target,
                                        &worker.session_id,
                                        executor,
                                    )?
                                {
                                    return Ok(());
                                }
                                return Err(error);
                            }
                            Ok(())
                        })
                    })
                })
                .collect::<Vec<_>>();
            handles
                .into_iter()
                .map(|handle| {
                    handle.join().unwrap_or_else(|panic| {
                        Err(anyhow::anyhow!(
                            "worker stop thread panicked: {}",
                            targets::command_thread_panic_message(panic.as_ref())
                        ))
                    })
                })
                .collect::<Vec<_>>()
        });
        let errors = workers
            .iter()
            .filter(|(worker, _)| {
                !quiesced
                    .iter()
                    .any(|stopped| stopped.same_resource(&worker.target))
            })
            .zip(results)
            .filter_map(|((worker, _), result)| {
                result.err().map(|error| {
                    format!(
                        "stop environment worker {} before removing shared files: {error:#}",
                        worker.session_id
                    )
                })
            })
            .collect::<Vec<_>>();
        ensure!(errors.is_empty(), "{}", errors.join("; "));
        Ok(Self {
            environment,
            workers,
            permits,
            removed_placement,
        })
    }

    /// Remove private child roots before their enclosing target disappears.
    fn remove_targets(&self, executor: &impl CommandExecutor) -> Result<()> {
        if let Some(prepared) = &self.environment.placement.prepared_destination {
            super::move_session::destroy_prepared_environment(
                self,
                &self.environment.owner_session_id,
                &prepared.destination,
                executor,
            )?;
        }
        if !self.removed_placement
            && let Some(target) = &self.environment.placement.target
            && matches!(
                target,
                mj_core::state::TargetLocator::LocalBare { .. }
                    | mj_core::state::TargetLocator::SshBare { .. }
                    | mj_core::state::TargetLocator::SshHostBare { .. }
            )
        {
            let backend = &self
                .workers
                .iter()
                .find(|(worker, _)| {
                    worker.session_id == self.environment.owner_session_id
                        && worker.target.same_resource(target)
                })
                .context("environment owner has no recorded worker placement")?
                .1;
            super::subagents::cleanup_owned_reports(
                self,
                backend,
                &self.environment.owner_session_id,
                &database::environment_reports(&self.environment.id)?,
                executor,
            )?;
        }
        for (worker, target) in &self.workers {
            if worker.session_id != self.environment.owner_session_id {
                // Container retirement removes the child roots with it.
                if matches!(
                    target,
                    targets::TargetLocator::LocalBare { .. }
                        | targets::TargetLocator::SshBare { .. }
                        | targets::TargetLocator::SshHostBare { .. }
                ) {
                    targets::stopped_borrowed_worker_cleanup_plan(
                        self.stopped_worker(worker, target)?,
                    )?
                    .execute(executor, &crate::controller::ControlWorker)?;
                }
            }
        }
        for (worker, target) in &self.workers {
            if worker.session_id == self.environment.owner_session_id {
                execute_owned_target_cleanup(self, target, worker, executor)?;
            }
        }
        // An environment may have a checkout before its first worker target.
        Ok(())
    }

    pub(super) fn record_prepared_instance(&self, instance_id: &str) -> Result<()> {
        database::record_prepared_environment_instance(&self.environment.id, instance_id)
    }

    pub fn finish(self) -> Result<()> {
        if self.environment.phase != EnvironmentPhase::Reclaimed {
            database::finish_environment_retirement(&self.environment.id)?;
        }
        Ok(())
    }
}

fn execute_owned_target_cleanup(
    authority: &Reclamation,
    target: &targets::TargetLocator,
    worker: &EnvironmentWorker,
    executor: &impl CommandExecutor,
) -> Result<()> {
    let session_id = &worker.session_id;
    // Session caches can outlive one workspace generation during a Move.
    // Their owner decides from the durable inventory, not a caller's flag.
    let shared = database::worker_environments(&authority.environment.owner_session_id)?
        .into_iter()
        .any(|other| {
            other.id != authority.environment.id && other.phase != EnvironmentPhase::Reclaimed
        });
    let plan = if shared {
        targets::retire_stopped_move_target_plan(authority.stopped_worker(worker, target)?)?
    } else {
        targets::close_stopped_target_plan(authority.stopped_worker(worker, target)?)?
    };
    if let Err(error) = plan.execute(executor, &crate::controller::ControlWorker) {
        if !targets::cleanup_target_is_confirmed_absent(target, session_id, executor)? {
            return Err(error);
        }
        tracing::warn!(session_id,error=%error,"target cleanup failed but exact absence was confirmed");
    }
    if let Some(intent) = database::load_worker_restart(session_id)?
        && intent.target.same_resource(&worker.target)
    {
        database::finish_worker_restart(session_id, &intent.operation_id)?;
    }
    Ok(())
}

/// Stop each borrowed worker and remove its private roots. Keep the lease
/// inventory until the entire environment is reclaimed, including after Destroy.
pub(super) fn stop_borrower(
    session_id: &str,
    config: &Config,
    executor: &impl CommandExecutor,
) -> Result<()> {
    let environments = database::worker_environments(session_id)?;
    stop_workers_in_environments(
        session_id,
        config,
        executor,
        environments
            .iter()
            .filter(|environment| environment.owner_session_id != session_id),
    )
}

pub(super) fn stop_workers_in_environments<'a>(
    session_id: &str,
    config: &Config,
    executor: &impl CommandExecutor,
    environments: impl IntoIterator<Item = &'a EnvironmentRecord>,
) -> Result<()> {
    let permit = crate::worker_lifecycle::require(session_id)?;
    for environment in environments
        .into_iter()
        .filter(|environment| environment.phase != EnvironmentPhase::Reclaimed)
    {
        for worker in database::environment_workers(&environment.id)?
            .into_iter()
            .filter(|worker| worker.session_id == session_id)
        {
            let target = backend(&worker, config)?;
            let root = targets::worker_root(&target, session_id)?;
            super::worker_binary::stop_worker(&permit, executor, &target, &root)?;
            if environment.owner_session_id != session_id {
                targets::stopped_borrowed_worker_cleanup_plan(StoppedWorker::new(
                    &permit, &target, root,
                ))?
                .execute(executor, &super::ControlWorker)?;
            }
        }
    }
    Ok(())
}

#[cfg(test)]
pub(super) fn retire_session_environment(
    session: &SessionRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
) -> Result<()> {
    retire_session_environment_with_clone_prerequisite(
        session,
        config,
        executor,
        branch,
        super::worktree::CloneRetirementPrerequisite::None,
    )
}

pub(super) fn retire_session_environment_with_clone_prerequisite(
    session: &SessionRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
    clone_prerequisite: super::worktree::CloneRetirementPrerequisite,
) -> Result<()> {
    let environment = database::session_environment(&session.id)?
        .context("session has no durable environment ownership")?;
    ensure!(
        environment.owner_session_id == session.id,
        "borrowed workspace must be retired by its owner"
    );
    if let Some(target) = &session.target {
        ensure!(
            environment
                .placement
                .target
                .as_ref()
                .is_some_and(|stored| stored.same_resource(target)),
            "session placement changed before environment cleanup"
        );
    }
    retire_owned_environment_with_clone_prerequisite(
        environment,
        config,
        executor,
        branch,
        super::lifecycle::CheckoutDisposition::Remove,
        clone_prerequisite,
    )
    .map(|_| ())
}

pub(super) fn retire_owned_environment(
    environment: EnvironmentRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
    checkout: super::lifecycle::CheckoutDisposition,
) -> Result<Option<std::path::PathBuf>> {
    retire_owned_environment_with_clone_prerequisite(
        environment,
        config,
        executor,
        branch,
        checkout,
        super::worktree::CloneRetirementPrerequisite::None,
    )
}

pub(super) fn retire_owned_environment_with_clone_prerequisite(
    environment: EnvironmentRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
    checkout: super::lifecycle::CheckoutDisposition,
    clone_prerequisite: super::worktree::CloneRetirementPrerequisite,
) -> Result<Option<std::path::PathBuf>> {
    retire_owned_environment_with_loss(
        environment,
        config,
        executor,
        branch,
        checkout,
        clone_prerequisite,
        None,
    )
}

pub(super) fn retire_owned_environment_with_loss(
    environment: EnvironmentRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
    checkout: super::lifecycle::CheckoutDisposition,
    clone_prerequisite: super::worktree::CloneRetirementPrerequisite,
    loss: Option<&ConfirmedTargetLoss>,
) -> Result<Option<std::path::PathBuf>> {
    let session_id = environment.owner_session_id.clone();
    let mut retained = None;
    let authority = Reclamation::acquire_with_loss(
        crate::worker_lifecycle::require(&environment.owner_session_id)
            .context("retire_owned_environment requires its caller's worker permit")?
            .admission(),
        environment,
        config,
        executor,
        loss,
    )?;
    if authority.environment.phase == EnvironmentPhase::Reclaimed {
        if !authority.removed_placement
            && let Some(worktree) = &authority.environment.placement.managed_worktree
        {
            super::worktree::cleanup_managed_worktree_branch(executor, worktree, branch)?;
        }
        return Ok(None);
    }
    authority.remove_targets(executor)?;
    if !authority.removed_placement
        && let Some(worktree) = &authority.environment.placement.managed_worktree
    {
        let keep = checkout == super::lifecycle::CheckoutDisposition::KeepWhenDirty
            && (worktree.kind == mj_core::state::ManagedCheckoutKind::Clone
                || super::worktree::managed_worktree_checkout_is_dirty(executor, worktree)?);
        if keep {
            retained = Some(worktree.worktree_root.clone());
        } else {
            if branch == BranchDisposition::Keep {
                super::worktree::retire_managed_worktree(
                    &authority.checkout_removal()?,
                    executor,
                    worktree,
                    clone_prerequisite,
                )?;
            } else {
                super::worktree::cleanup_managed_worktree(
                    &authority.checkout_removal()?,
                    executor,
                    worktree,
                    branch,
                )?;
            }
        }
    }
    if !authority.removed_placement
        && let Some(target) = &authority.environment.placement.target
    {
        let placement = &authority.environment.placement;
        let target = recorded_backend_locator(
            target,
            &session_id,
            &placement.target_template_id,
            placement.machine_id.as_ref(),
            placement.runtime.as_ref(),
            config,
        )?;
        if let Some(release) = super::mbx::release::BuildStateRelease::for_environment(
            &session_id,
            placement,
            &target,
            config,
        ) {
            let live = database::read_durable_session_record(&session_id)?;
            let replacement = live.as_ref().filter(|live| {
                live.target.as_ref().is_some_and(|current| {
                    !current.same_resource(placement.target.as_ref().unwrap())
                })
            });
            let replacement_backend = replacement.and_then(|live| {
                match super::backend::backend_locator(live.target.as_ref().unwrap(),live,config) {
                    Ok(target) => Some((live,target)),
                    Err(error) => { tracing::warn!(session_id,error=%error,"replacement placement could not be resolved; retaining build state"); None }
                }
            });
            if (replacement.is_none() || replacement_backend.is_some())
                && let Some(release) = release.excluding(
                    replacement_backend
                        .as_ref()
                        .map(|(live, target)| (*live, target)),
                )
            {
                release.run(executor);
            }
        }
    }
    authority.finish()?;
    Ok(retained)
}

/// Suspend can move large Podman storage cleanup to its existing supervised
/// task. Admission is closed and managed Stops complete before it returns.
pub(super) fn quiesce_session_environment(
    session: &SessionRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
) -> Result<()> {
    let environment =
        database::session_environment(&session.id)?.context("session has no environment")?;
    let authority = Reclamation::acquire(
        crate::worker_lifecycle::require(&environment.owner_session_id)
            .context("quiesce_session_environment requires its caller's worker permit")?
            .admission(),
        environment,
        config,
        executor,
    )?;
    if let Some(worktree) = &authority.environment.placement.managed_worktree {
        super::worktree::cleanup_managed_worktree(
            &authority.checkout_removal()?,
            executor,
            worktree,
            BranchDisposition::Keep,
        )?;
    }
    Ok(())
}

/// A deletion capability is scoped to one exact checkout and to the lifetime
/// of the retirement holding all worker launch permits, or to a just-created checkout
/// which has never been handed to a worker.
pub(super) struct CheckoutRemoval<'a> {
    checkout: &'a ManagedWorktree,
    _retirement: Option<&'a Reclamation>,
}
impl CheckoutRemoval<'_> {
    pub fn covers(&self, checkout: &ManagedWorktree) -> Result<()> {
        ensure!(
            self.checkout == checkout,
            "checkout deletion capability does not cover this checkout"
        );
        Ok(())
    }
}
impl Reclamation {
    fn checkout_removal(&self) -> Result<CheckoutRemoval<'_>> {
        ensure!(
            self.environment.phase == EnvironmentPhase::Retiring,
            "environment no longer owns checkout retirement"
        );
        Ok(CheckoutRemoval {
            checkout: self
                .environment
                .placement
                .managed_worktree
                .as_ref()
                .context("environment owns no checkout")?,
            _retirement: Some(self),
        })
    }
}

/// Roll back a checkout created during preparation, before any worker could
/// receive it. This explicit authority is only for that construction path.
#[cfg(test)]
pub(super) fn cleanup_unstarted_checkout(
    executor: &impl CommandExecutor,
    checkout: &ManagedWorktree,
    branch: BranchDisposition,
) -> Result<()> {
    let authority = CheckoutRemoval {
        checkout,
        _retirement: None,
    };
    super::worktree::cleanup_managed_worktree(&authority, executor, checkout, branch)
}

#[cfg(test)]
pub(super) fn retire_checkout_for_test(
    executor: &impl CommandExecutor,
    checkout: &ManagedWorktree,
    prerequisite: super::worktree::CloneRetirementPrerequisite,
) -> Result<()> {
    let authority = CheckoutRemoval {
        checkout,
        _retirement: None,
    };
    super::worktree::retire_managed_worktree(&authority, executor, checkout, prerequisite)
}

/// Replace execution while retaining the owned workspace and its identity.
/// Failed removal leaves admission closed; successful removal retires the old
/// leases before reopening, under the same owner permit used by reclamation.
pub(super) fn remove_runtime_preserving_workspace(
    session: &SessionRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
) -> Result<()> {
    let environment =
        database::session_environment(&session.id)?.context("session has no environment")?;
    if environment.phase == EnvironmentPhase::Reclaimed {
        return Ok(());
    }
    ensure!(
        environment.placement.target == session.target.clone().map(|v| *v),
        "runtime placement changed before replacement"
    );
    let authority = Reclamation::acquire(
        crate::worker_lifecycle::require(&environment.owner_session_id)
            .context("remove_runtime_preserving_workspace requires its caller's worker permit")?
            .admission(),
        environment,
        config,
        executor,
    )?;
    authority.remove_targets(executor)?;
    if authority.environment.placement.managed_worktree.is_none()
        && authority.environment.placement.project_directory.is_none()
    {
        // This target owned the workspace which removal just reclaimed. A
        // later restoration creates a fresh environment instead of reopening it.
        authority.finish()
    } else {
        database::finish_environment_runtime_removal(&authority.environment.id)
    }
}

/// Destroy relinquishes every environment the logical owner left behind,
/// including an interrupted Move. Failure of one never hides the others.
pub(super) fn destroy_session_environments(
    session: &SessionRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
) -> Result<()> {
    let environments = database::worker_environments(&session.id)?;
    let mut errors = Vec::new();
    for environment in environments
        .into_iter()
        .filter(|environment| environment.owner_session_id == session.id)
    {
        if let Err(error) = retire_owned_environment(
            environment,
            config,
            executor,
            branch,
            super::CheckoutDisposition::Remove,
        ) {
            errors.push(format!("{error:#}"));
        }
    }
    ensure!(errors.is_empty(), "{}", errors.join("; "));
    Ok(())
}

/// Automatic permanent deletion must settle every old placement too; a failed
/// stop retains the logical record and all outstanding physical ownership.
pub(super) fn retire_inactive_environments(
    session: &SessionRecord,
    config: &Config,
    executor: &(impl CommandExecutor + Sync),
    branch: BranchDisposition,
    checkout: super::CheckoutDisposition,
    loss: Option<&ConfirmedTargetLoss>,
) -> Result<Option<std::path::PathBuf>> {
    let mut retained = None;
    let mut errors = Vec::new();
    for environment in database::worker_environments(&session.id)?
        .into_iter()
        .filter(|environment| environment.owner_session_id == session.id)
    {
        match retire_owned_environment_with_loss(
            environment,
            config,
            executor,
            branch,
            checkout,
            super::worktree::CloneRetirementPrerequisite::None,
            loss,
        ) {
            Ok(Some(path)) => retained = Some(path),
            Ok(None) => {}
            Err(error) => errors.push(format!("{error:#}")),
        }
    }
    ensure!(errors.is_empty(), "{}", errors.join("; "));
    Ok(retained)
}

pub use targets::TargetAvailability;

/// Whether a recorded placement is on a remote machine.
pub fn recorded_placement_is_remote(locator: Option<&mj_core::state::TargetLocator>) -> bool {
    use mj_core::state::TargetLocator;
    matches!(
        locator,
        Some(
            TargetLocator::AwsEc2 { .. }
                | TargetLocator::SshHostBare { .. }
                | TargetLocator::SshBare { .. }
                | TargetLocator::SshPodman { .. }
                | TargetLocator::SshDocker { .. }
                | TargetLocator::SshAppleContainer { .. }
                | TargetLocator::SshNitro { .. }
        )
    )
}

/// Configuration evidence that a recorded remote placement was removed.
/// A legacy placement without a machine identity cannot prove removal.
pub fn placement_no_longer_configured(
    locator: Option<&mj_core::state::TargetLocator>,
    _target_template_id: &str,
    machine_id: Option<&mj_core::config::MachineId>,
    config: &Config,
) -> bool {
    let Some(machine) = machine_id.filter(|id| !id.is_local()) else {
        return false;
    };
    if !recorded_placement_is_remote(locator) {
        return false;
    }
    if config.machines.contains_key(machine) {
        return false;
    }
    // SSH locators retain the host, but not the connection's user or port.
    // A matching host may be a renamed machine, so do not infer its loss.
    let host = match locator {
        Some(
            mj_core::state::TargetLocator::SshHostBare { host, .. }
            | mj_core::state::TargetLocator::SshBare { host, .. }
            | mj_core::state::TargetLocator::SshPodman { host, .. }
            | mj_core::state::TargetLocator::SshDocker { host, .. }
            | mj_core::state::TargetLocator::SshAppleContainer { host, .. }
            | mj_core::state::TargetLocator::SshNitro { host, .. },
        ) => Some(host),
        _ => None,
    };
    match host {
        Some(host) => !config.machines.values().any(|candidate| {
            matches!(candidate, mj_core::config::Machine::Ssh { ssh, .. } if &ssh.host == host)
        }),
        None => !config.machines.contains_key(machine),
    }
}

pub fn target_availability(
    controller: &Controller,
    session_id: &str,
    executor: &impl CommandExecutor,
) -> Result<TargetAvailability> {
    target_availability_with_start(controller, session_id, executor, true)
}

fn target_availability_with_start(
    controller: &Controller,
    session_id: &str,
    executor: &impl CommandExecutor,
    start: bool,
) -> Result<TargetAvailability> {
    let record = controller
        .state
        .sessions
        .get(session_id)
        .with_context(|| format!("unknown session {session_id}"))?;
    target_availability_for_record(controller, record, executor, start)
}

fn target_availability_for_record(
    controller: &Controller,
    record: &SessionRecord,
    executor: &impl CommandExecutor,
    start: bool,
) -> Result<TargetAvailability> {
    let session_id = record.id.as_str();
    let Some(locator) = record.target.as_ref() else {
        return Ok(TargetAvailability::Missing);
    };
    let locator = crate::controller::backend_locator(locator, record, &controller.config)?;

    if let Some(plan) = crate::targets::target_recovery_plan(&locator, session_id)? {
        let output = executor
            .execute(&plan.exists)
            .context("check retained target before Restart")?;
        match output.status {
            0 if !start => Ok(TargetAvailability::Reachable),
            0 => match crate::targets::ensure_recovery_target_running(executor, Some(&plan))? {
                crate::targets::TargetRecoveryOutcome::Missing => Ok(TargetAvailability::Missing),
                crate::targets::TargetRecoveryOutcome::AlreadyRunning
                | crate::targets::TargetRecoveryOutcome::Started
                | crate::targets::TargetRecoveryOutcome::NotRequired => {
                    Ok(TargetAvailability::Reachable)
                }
            },
            1 => Ok(TargetAvailability::Missing),
            125 => Ok(TargetAvailability::Unreachable),
            255 if locator_is_remote(&locator) => Ok(TargetAvailability::Unreachable),
            status => bail!(
                "could not confirm retained target availability before Restart (status {status}): {}",
                String::from_utf8_lossy(&output.stderr).trim()
            ),
        }
    } else if let Some(endpoint) = locator
        .container_endpoint()
        .filter(|endpoint| endpoint.engine == "container")
    {
        targets::apple_container_availability(endpoint, executor, start)
    } else {
        let probe = crate::targets::command_on_locator(
            SshTrafficClass::Control,
            &locator,
            session_id,
            vec!["true".into()],
            "probe retained target before Restart",
        )?;
        let output = executor
            .execute(&probe)
            .context("probe retained target before Restart")?;
        match output.status {
            0 => Ok(TargetAvailability::Reachable),
            255 if locator_is_remote(&locator) => Ok(TargetAvailability::Unreachable),
            status => bail!(
                "could not confirm retained target availability before Restart (status {status}); refusing destructive fallback: {}",
                String::from_utf8_lossy(&output.stderr).trim()
            ),
        }
    }
}

fn locator_is_remote(locator: &mj_core::targets::TargetLocator) -> bool {
    matches!(
        locator,
        mj_core::targets::TargetLocator::AwsEc2 { .. }
            | mj_core::targets::TargetLocator::SshBare { .. }
            | mj_core::targets::TargetLocator::SshHostBare { .. }
            | mj_core::targets::TargetLocator::SshPodman { .. }
            | mj_core::targets::TargetLocator::SshDocker { .. }
            | mj_core::targets::TargetLocator::SshAppleContainer { .. }
            | mj_core::targets::TargetLocator::SshNitro { .. }
    )
}

/// Directory evidence shared by advisory preflight and the lifecycle decision.
pub(super) fn directory_available(
    backend: &targets::TargetLocator,
    directory: &str,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let output = executor.execute(&super::worker_binary::directory_presence_command(
        backend, directory,
    ))?;
    ensure!(
        output.status == 0,
        "cannot inspect retained directory {directory:?}: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    match String::from_utf8_lossy(&output.stdout).trim() {
        "present" => Ok(true),
        "absent" => Ok(false),
        value => bail!("unexpected directory presence response {value:?}"),
    }
}

fn retained_container_checkout_available(
    controller: &Controller,
    session_id: &str,
    backend: &targets::TargetLocator,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    if targets::retained_workspace_volume_exists(backend, session_id, executor)? {
        return Ok(true);
    }
    let record = &controller.state.sessions[session_id];
    let workspace = PathBuf::from(super::network_git::workspace_root(
        backend,
        record.container_workspace.as_deref(),
        session_id,
    ));
    let checkouts = resume_checkout_directories(controller, session_id, backend)?;
    let mut paths = std::collections::BTreeSet::new();
    match backend {
        targets::TargetLocator::LocalPodman {
            workspace_storage: targets::PodmanWorkspaceLocator::HostPath { path, .. },
            ..
        }
        | targets::TargetLocator::SshPodman {
            workspace_storage: targets::PodmanWorkspaceLocator::HostPath { path, .. },
            ..
        } => {
            paths.insert(PathBuf::from(path));
        }
        _ => {}
    }
    for mount in mj_core::state::applied_container_settings(record).additional_mounts {
        for directory in checkouts.iter().chain(std::iter::once(&workspace)) {
            if let Ok(relative) = directory.strip_prefix(&mount.destination) {
                paths.insert(mount.source.join(relative));
            }
        }
        if mount.destination.starts_with(&workspace) {
            paths.insert(mount.source.clone());
        }
    }
    let host = match backend {
        targets::TargetLocator::SshHostBare { ssh, .. }
        | targets::TargetLocator::SshPodman { ssh, .. }
        | targets::TargetLocator::SshDocker { ssh, .. }
        | targets::TargetLocator::SshAppleContainer { ssh, .. }
        | targets::TargetLocator::SshNitro { ssh, .. } => targets::TargetLocator::SshBare {
            ssh: ssh.clone(),
            workspace: String::new(),
            worker_id: None,
        },
        _ => targets::TargetLocator::LocalBare {
            worker_root: String::new(),
        },
    };
    let mut present = false;
    let mut unknown = None;
    for path in paths {
        match directory_available(&host, &path.to_string_lossy(), executor) {
            Ok(found) => present |= found,
            Err(error) => unknown = Some(error),
        }
    }
    if present {
        Ok(true)
    } else if let Some(error) = unknown {
        Err(error)
    } else {
        Ok(false)
    }
}

pub(super) fn resume_checkout_available(
    controller: &Controller,
    session_id: &str,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let (backend, _) = controller.worker_placement(session_id)?;
    match target_availability_with_start(controller, session_id, executor, false)? {
        TargetAvailability::Unreachable => bail!("target engine is unreachable"),
        TargetAvailability::Missing => {
            return retained_container_checkout_available(
                controller, session_id, &backend, executor,
            );
        }
        TargetAvailability::Reachable => {}
    }
    let (_, root) = controller.worker_placement(session_id)?;
    let pending = executor.execute(&super::worker_binary::worker_recovery_command(
        &backend, &root,
    ))?;
    ensure!(
        pending.status == 0,
        "cannot inspect pending checkout recovery"
    );
    if String::from_utf8_lossy(&pending.stdout).trim() == "checkout-partial" {
        return Ok(false);
    }
    resume_checkouts_present(controller, session_id, &backend, executor)
}

pub(super) fn resume_checkout_directories(
    controller: &Controller,
    session_id: &str,
    backend: &targets::TargetLocator,
) -> Result<Vec<PathBuf>> {
    if matches!(
        controller.state.checkout(session_id)?.effective(),
        mj_core::state::Checkout::ManagedWorkspace
    ) {
        let record = &controller.state.sessions[session_id];
        if let Some(bundle) = record.project_bundle(&controller.config) {
            let workspace = PathBuf::from(super::network_git::workspace_root(
                backend,
                record.container_workspace.as_deref(),
                session_id,
            ));
            return Ok(bundle
                .repositories
                .iter()
                .map(|repo| workspace.join(&repo.destination))
                .collect());
        }
    }
    Ok(vec![PathBuf::from(resume_checkout_directory(
        controller, session_id, backend,
    )?)])
}

fn resume_checkouts_present(
    controller: &Controller,
    session_id: &str,
    backend: &targets::TargetLocator,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let mut present = true;
    for directory in resume_checkout_directories(controller, session_id, backend)? {
        present &= directory_available(backend, &directory.to_string_lossy(), executor)?;
    }
    Ok(present)
}

pub(super) fn resume_checkout_directory(
    controller: &Controller,
    session_id: &str,
    backend: &targets::TargetLocator,
) -> Result<String> {
    let session = &controller.state.sessions[session_id];
    if let Some(path) = controller.state.checkout(session_id)?.project_directory() {
        return Ok(path.to_string_lossy().into_owned());
    }
    let root = PathBuf::from(super::network_git::workspace_root(
        backend,
        session.container_workspace.as_deref(),
        session_id,
    ));
    Ok(session
        .project_bundle(&controller.config)
        .and_then(|bundle| bundle.primary())
        .map(|primary| root.join(&primary.destination))
        .unwrap_or(root)
        .to_string_lossy()
        .into_owned())
}

/// Evidence for Resume, obtained while its worker lifecycle permit is held.
pub(super) enum ResumeEnvironment {
    LiveWorker,
    WorkerMissing,
    ParentDataMissing,
    RetainedContainerMissing,
    CheckoutMissing,
    Absent,
    Unknown(anyhow::Error),
}

/// Evidence about one recorded placement, bound to its configured EC2 identity.
#[derive(Clone, Debug)]
pub struct ConfirmedTargetLoss {
    target: mj_core::state::TargetLocator,
    machine_id: Option<mj_core::config::MachineId>,
    target_template_id: String,
    ec2: Option<mj_core::ec2_records::Ec2InstanceRef>,
    machine: Option<mj_core::config::Machine>,
    template: Option<mj_core::config::TargetTemplate>,
}

/// The stopped raw checkout outlives its worker placement. Its reclaimed
/// environment is the durable owner of the host identity after target is cleared.
pub(super) fn loss_placement(
    session: &SessionRecord,
) -> Result<
    Option<(
        mj_core::state::TargetLocator,
        Option<mj_core::config::MachineId>,
    )>,
> {
    if let Some(target) = session.target.as_deref() {
        return Ok(Some((target.clone(), session.machine_id.clone())));
    }
    if session.state != mj_core::state::SessionState::Stopped
        || session.project_directory.is_none()
        || session.managed_worktree.is_some()
    {
        return Ok(None);
    }
    let Some(environment) = database::session_environment(&session.id)? else {
        return Ok(None);
    };
    if environment.owner_session_id != session.id
        || environment.placement.project_directory != session.project_directory
        || environment.placement.target_template_id != session.target_template_id
        || session
            .machine_id
            .as_ref()
            .is_some_and(|machine| environment.placement.machine_id.as_ref() != Some(machine))
    {
        return Ok(None);
    }
    Ok(environment
        .placement
        .target
        .map(|target| (target, environment.placement.machine_id)))
}

impl ConfirmedTargetLoss {
    pub fn still_matches(&self, session: &SessionRecord, config: &Config) -> bool {
        if !loss_placement(session)
            .ok()
            .flatten()
            .is_some_and(|(target, machine)| target == self.target && machine == self.machine_id)
            || session.target_template_id != self.target_template_id
        {
            return false;
        }
        match &self.ec2 {
            None => placement_no_longer_configured(
                Some(&self.target),
                &session.target_template_id,
                self.machine_id.as_ref(),
                config,
            ),
            Some(expected) => {
                self.machine.as_ref()
                    == self
                        .machine_id
                        .as_ref()
                        .and_then(|id| config.machines.get(id))
                    && self.template.as_ref() == config.targets.get(&self.target_template_id)
                    && super::backend_locator(&self.target, session, config)
                        .ok()
                        .and_then(|backend| {
                            mj_core::ec2_records::lookup_ec2_host_for_locator(&backend)
                        })
                        .as_ref()
                        == Some(expected)
            }
        }
    }
}

/// Serialize loss while holding the same configuration lock used by host edits.
pub fn commit_confirmed_target_loss(
    session: &SessionRecord,
    loss: &ConfirmedTargetLoss,
) -> Result<mj_core::state::SessionState> {
    let (config, _guard) = Config::load_locked()?;
    let current = database::read_durable_session_record(&session.id)?
        .context("session disappeared during target classification")?;
    ensure!(
        loss.still_matches(&current, &config),
        "Session target changed during classification; run the command again"
    );
    if current.state == mj_core::state::SessionState::Stopped {
        ensure!(
            current.updated_at == session.updated_at,
            "Session changed during target classification; run the command again"
        );
        return Ok(current.state);
    }
    let write = if session.state == mj_core::state::SessionState::Error {
        database::reconfirm_session_target_missing_if_current
    } else {
        database::mark_session_target_missing_if_current
    };
    write(
        &session.id,
        "Session target is confirmed gone",
        &chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Nanos, true),
        &session.updated_at,
    )?
    .context("Session changed during target classification; run the command again")
}

/// Build removal evidence while the caller holds configuration and lifecycle admission.
pub fn removed_placement_loss(
    session: &SessionRecord,
    config: &Config,
) -> Option<ConfirmedTargetLoss> {
    if !placement_no_longer_configured(
        session.target.as_deref(),
        &session.target_template_id,
        session.machine_id.as_ref(),
        config,
    ) {
        return None;
    }
    Some(ConfirmedTargetLoss {
        target: session.target.as_deref()?.clone(),
        machine_id: session.machine_id.clone(),
        target_template_id: session.target_template_id.clone(),
        ec2: None,
        machine: None,
        template: config.targets.get(&session.target_template_id).cloned(),
    })
}

#[derive(Debug)]
pub enum TargetLossClassification {
    Reachable,
    Missing,
    Lost(Box<ConfirmedTargetLoss>),
}

/// Classify loss only for an explicit user operation; network failure alone is unknown.
pub fn classify_target_loss(
    controller: &Controller,
    session_id: &str,
    executor: &impl CommandExecutor,
) -> Result<TargetLossClassification> {
    let session = controller
        .state
        .sessions
        .get(session_id)
        .context("unknown session")?;
    let (target, machine_id) =
        loss_placement(session)?.context("session has no recorded target")?;
    let mut effective = session.clone();
    effective.target = Some(Box::new(target.clone()));
    effective.machine_id = machine_id.clone();
    let mut evidence = ConfirmedTargetLoss {
        target,
        machine_id: machine_id.clone(),
        target_template_id: session.target_template_id.clone(),
        ec2: None,
        machine: effective
            .machine_id
            .as_ref()
            .and_then(|id| controller.config.machines.get(id))
            .cloned(),
        template: controller
            .config
            .targets
            .get(&session.target_template_id)
            .cloned(),
    };
    if placement_no_longer_configured(
        effective.target.as_deref(),
        &session.target_template_id,
        effective.machine_id.as_ref(),
        &controller.config,
    ) {
        return Ok(TargetLossClassification::Lost(Box::new(evidence)));
    }
    let host = effective
        .machine_id
        .as_ref()
        .map(ToString::to_string)
        .unwrap_or_else(|| session.target_template_id.clone());
    let backend = super::backend_locator(
        effective.target.as_deref().unwrap(),
        &effective,
        &controller.config,
    )?;
    let availability = target_availability_for_record(controller, &effective, executor, false);
    match availability {
        Ok(TargetAvailability::Reachable) => Ok(TargetLossClassification::Reachable),
        Ok(TargetAvailability::Missing) => Ok(TargetLossClassification::Missing),
        _ => {
            let Some(instance) = mj_core::ec2_records::lookup_ec2_host_for_locator(&backend) else {
                if let Err(error) = availability {
                    return Err(error.context(format!("SSH host {host} is unreachable and not confirmed gone. Restore access, then run the command again")));
                }
                bail!(
                    "SSH host {host} is unreachable and not confirmed gone. Restore access, then run the command again"
                );
            };
            let gone = ec2_instance_gone(&instance, executor).with_context(|| format!("EC2 host {host}: the instance state could not be checked. Fix AWS access for region {} and profile {}, then run the command again", instance.region, instance.aws_profile.as_deref().unwrap_or("default")))?;
            if !gone {
                let recovery = super::resume::move_recovery_source(controller, session_id)
                    .ok()
                    .map(|source| {
                        let kind = if source.notice.live_checkpoint {
                            "live checkpoint"
                        } else {
                            "checkpoint archive"
                        };
                        format!(
                            " to restore from the {kind} taken at {}",
                            source.notice.created_at
                        )
                    })
                    .unwrap_or_default();
                bail!(
                    "EC2 host {host} is not terminated but is unreachable. Restore access or terminate it in AWS if it is no longer needed, then run the command again{recovery}"
                );
            }
            evidence.ec2 = Some(instance);
            Ok(TargetLossClassification::Lost(Box::new(evidence)))
        }
    }
}

fn ec2_instance_gone(
    instance: &mj_core::ec2_records::Ec2InstanceRef,
    executor: &impl CommandExecutor,
) -> Result<bool> {
    let mut args = vec![
        "--no-cli-pager".into(),
        "--region".into(),
        instance.region.clone(),
    ];
    if let Some(profile) = &instance.aws_profile {
        args.extend(["--profile".into(), profile.clone()]);
    }
    args.extend([
        "ec2".into(),
        "describe-instances".into(),
        "--instance-ids".into(),
        instance.instance_id.clone(),
        "--output".into(),
        "json".into(),
    ]);
    let command =
        targets::CommandSpec::new("aws", args).purpose("classify EC2 instance for Resume");
    let output = executor
        .execute(&command)
        .context("query EC2 instance state")?;
    let stderr = String::from_utf8_lossy(&output.stderr);
    if output.status != 0 && stderr.contains("An error occurred (InvalidInstanceID.NotFound) when calling the DescribeInstances operation") {
        let account = instance.account.as_deref().filter(|account| !account.is_empty())
            .context("EC2 host record has no account; instance absence is unconfirmed")?;
        let mut args = vec!["--no-cli-pager".into(), "--region".into(), instance.region.clone()];
        if let Some(profile) = &instance.aws_profile {
            args.extend(["--profile".into(), profile.clone()]);
        }
        args.extend(["sts".into(), "get-caller-identity".into(), "--output".into(), "json".into()]);
        let identity = executor.execute(&targets::CommandSpec::new("aws", args)
            .purpose("verify EC2 account for Resume"))?;
        ensure!(identity.status == 0, "AWS caller identity query failed");
        let identity: serde_json::Value = serde_json::from_slice(&identity.stdout)
            .context("decode AWS caller identity")?;
        ensure!(identity["Account"].as_str() == Some(account), "AWS caller account does not match EC2 host record");
        return Ok(true);
    }
    ensure!(
        output.status == 0,
        "EC2 instance state query failed: {}",
        stderr.trim()
    );
    let response: serde_json::Value =
        serde_json::from_slice(&output.stdout).context("decode EC2 instance state")?;
    let instances = response["Reservations"]
        .as_array()
        .context("EC2 response missing reservations")?
        .iter()
        .flat_map(|r| r["Instances"].as_array().into_iter().flatten())
        .collect::<Vec<_>>();
    ensure!(
        instances.len() == 1
            && instances[0]["InstanceId"].as_str() == Some(instance.instance_id.as_str()),
        "EC2 response does not identify the requested instance"
    );
    let state = instances[0]["State"]["Name"]
        .as_str()
        .context("EC2 response missing instance state")?;
    ensure!(
        state != "shutting-down",
        "the EC2 instance is still shutting down; retry shortly"
    );
    Ok(state == "terminated")
}

pub(super) fn classify_resume_environment(
    controller: &Controller,
    session_id: &str,
    executor: &impl CommandExecutor,
) -> ResumeEnvironment {
    classify_resume_environment_with_ec2_lookup(
        controller,
        session_id,
        executor,
        mj_core::ec2_records::lookup_ec2_host_for_locator,
    )
}

fn classify_resume_environment_with_ec2_lookup(
    controller: &Controller,
    session_id: &str,
    executor: &impl CommandExecutor,
    lookup: impl Fn(&targets::TargetLocator) -> Option<mj_core::ec2_records::Ec2InstanceRef>,
) -> ResumeEnvironment {
    let probe = || -> Result<ResumeEnvironment> {
        let (backend, root) = controller.worker_placement(session_id)?;
        match target_availability(controller, session_id, executor)? {
            TargetAvailability::Missing => {
                return Ok(
                    if retained_container_checkout_available(
                        controller, session_id, &backend, executor,
                    )? {
                        ResumeEnvironment::RetainedContainerMissing
                    } else {
                        ResumeEnvironment::Absent
                    },
                );
            }
            TargetAvailability::Unreachable => {
                if let Some(instance) = lookup(&backend)
                    && ec2_instance_gone(&instance, executor)?
                {
                    return Ok(ResumeEnvironment::Absent);
                }
                bail!("the target engine is unreachable");
            }
            TargetAvailability::Reachable => {}
        }
        let output =
            super::worker_binary::probe_worker_liveness(executor, &backend, session_id, &root)?;
        ensure!(
            output.status == 0,
            "worker liveness probe failed: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        let live = match String::from_utf8_lossy(&output.stdout).trim() {
            "alive" | "starting" => true,
            "dead" => false,
            value => bail!("unexpected worker liveness response {value:?}"),
        };
        let checkout = resume_checkouts_present(controller, session_id, &backend, executor)?;
        let output = executor.execute(&super::worker_binary::worker_recovery_command(
            &backend, &root,
        ))?;
        ensure!(
            output.status == 0,
            "cannot inspect retained parent runtime: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        let recovery = String::from_utf8_lossy(&output.stdout);
        if live && recovery.trim() != "checkout-partial" {
            return Ok(if checkout {
                ResumeEnvironment::LiveWorker
            } else {
                ResumeEnvironment::CheckoutMissing
            });
        }
        let runtime = match recovery.trim() {
            "partial" => {
                return Ok(if checkout {
                    ResumeEnvironment::ParentDataMissing
                } else {
                    ResumeEnvironment::CheckoutMissing
                });
            }
            "checkout-partial" => return Ok(ResumeEnvironment::CheckoutMissing),
            "recoverable" => true,
            "nothing" | "absent" => false,
            value => bail!("unexpected parent runtime response {value:?}"),
        };
        let profile = controller
            .config
            .named_profile(&controller.state.sessions[session_id].last_profile)?;
        let native = directory_available(
            &backend,
            &super::target_profile_home(&backend, session_id, profile),
            executor,
        )?;
        Ok(
            if !checkout && !runtime && !native && backend.container_engine().is_none() {
                ResumeEnvironment::Absent
            } else if !checkout {
                ResumeEnvironment::CheckoutMissing
            } else if (!runtime || !native)
                && controller.state.sessions[session_id]
                    .native_session_id
                    .is_some()
            {
                ResumeEnvironment::ParentDataMissing
            } else {
                ResumeEnvironment::WorkerMissing
            },
        )
    };
    probe().unwrap_or_else(ResumeEnvironment::Unknown)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::controller::test_support::{IsolatedTest, checkpoint_test_session, test_name};
    use crate::targets::{CommandOutput, CommandSpec};
    use std::sync::{Arc, Mutex, mpsc};

    #[test]
    fn removed_host_config_controls_resume_classification() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        std::fs::write(&path, "version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n").unwrap();
        let config = Config::load_from(&path).unwrap();
        let mut session = checkpoint_test_session("11111111111111111111111111111111");
        session.target_template_id = "box".into();
        session.machine_id = Some(mj_core::config::MachineId::new("box").unwrap());
        session.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
            host: "box.example.test".into(),
            workspace: format!("/workspace/{}", session.id).into(),
            worker_id: None,
        }));
        let mut controller = Controller {
            config,
            state: Default::default(),
        };
        controller
            .state
            .sessions
            .insert(session.id.clone(), session.clone());
        let (waiting, _) = mpsc::channel();
        let executor = ControlledExecutor {
            waiting,
            operations: Mutex::default(),
            stop_barrier: None,
            fail_stops: false.into(),
        };
        assert!(!placement_no_longer_configured(
            session.target.as_deref(),
            &session.target_template_id,
            session.machine_id.as_ref(),
            &controller.config
        ));
        if let mj_core::config::Machine::Ssh { ssh, .. } = controller
            .config
            .machines
            .get_mut(session.machine_id.as_ref().unwrap())
            .unwrap()
        {
            ssh.host = "new.example.test".into();
        } else {
            panic!("expected SSH machine");
        }
        assert!(!placement_no_longer_configured(
            session.target.as_deref(),
            &session.target_template_id,
            session.machine_id.as_ref(),
            &controller.config
        ));
        if let mj_core::config::Machine::Ssh { ssh, .. } = controller
            .config
            .machines
            .get_mut(session.machine_id.as_ref().unwrap())
            .unwrap()
        {
            ssh.host = "box.example.test".into();
        }
        controller.config.targets.clear();
        assert!(!placement_no_longer_configured(
            session.target.as_deref(),
            &session.target_template_id,
            session.machine_id.as_ref(),
            &controller.config,
        ));
        executor
            .fail_stops
            .store(true, std::sync::atomic::Ordering::SeqCst);
        assert!(matches!(
            classify_resume_environment(&controller, &session.id, &executor),
            ResumeEnvironment::Unknown(_)
        ));
        executor.operations.lock().unwrap().clear();
        let machine = controller
            .config
            .machines
            .remove(&session.machine_id.clone().unwrap())
            .unwrap();
        controller
            .config
            .machines
            .insert(mj_core::config::MachineId::new("renamed").unwrap(), machine);
        assert!(!placement_no_longer_configured(
            session.target.as_deref(),
            &session.target_template_id,
            session.machine_id.as_ref(),
            &controller.config,
        ));
        controller.config.machines.clear();
        controller.config.targets.clear();
        let ec2 = mj_core::state::TargetLocator::AwsEc2 {
            instance_id: "i-0123456789abcdef0".into(),
            address: None,
        };
        assert!(placement_no_longer_configured(
            Some(&ec2),
            "box",
            session.machine_id.as_ref(),
            &controller.config
        ));
        session.machine_id = None;
        assert!(!placement_no_longer_configured(
            session.target.as_deref(),
            &session.target_template_id,
            session.machine_id.as_ref(),
            &controller.config
        ));
        std::fs::write(&path, "invalid = [").unwrap();
        assert!(Config::load_from(&path).is_err());
    }

    #[test]
    fn unreachable_ec2_resume_uses_aws_final_state_and_preserves_unknown() {
        struct AwsFake {
            response: Option<&'static str>,
        }
        impl CommandExecutor for AwsFake {
            fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
                if command.program == "aws" {
                    if command.args.iter().any(|arg| arg == "get-caller-identity") {
                        return Ok(CommandOutput {
                            status: 0,
                            stdout: if self.response == Some("wrong-account") {
                                br#"{"Account":"999"}"#.to_vec()
                            } else {
                                br#"{"Account":"123"}"#.to_vec()
                            },
                            stderr: vec![],
                        });
                    }
                    let state = self.response.context("injected AWS failure")?;
                    if matches!(state, "aged-out" | "wrong-account") {
                        return Ok(CommandOutput { status: 254, stdout: vec![], stderr: b"An error occurred (InvalidInstanceID.NotFound) when calling the DescribeInstances operation: not found".to_vec() });
                    }
                    return Ok(CommandOutput { status: 0, stdout: format!(r#"{{"Reservations":[{{"Instances":[{{"InstanceId":"i-test","State":{{"Name":"{state}"}}}}]}}]}}"#).into_bytes(), stderr: vec![] });
                }
                Ok(CommandOutput {
                    status: 255,
                    stdout: vec![],
                    stderr: vec![],
                })
            }
            fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
                self.execute(command)
            }
            fn execute_with_stdin_without_deadline(
                &self,
                command: &CommandSpec,
                _: &mut (dyn std::io::Read + Send),
            ) -> Result<CommandOutput> {
                self.execute(command)
            }
            fn cancellation_requested_without_deadline(&self) -> bool {
                false
            }
            fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                mj_core::targets::DeadlinePause::none()
            }
        }
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("config.toml");
        std::fs::write(&path, "version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n").unwrap();
        let mut session = checkpoint_test_session("11111111111111111111111111111111");
        session.target_template_id = "box".into();
        session.machine_id = Some(mj_core::config::MachineId::new("box").unwrap());
        session.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
            host: "box.example.test".into(),
            workspace: format!("/workspace/{}", session.id).into(),
            worker_id: None,
        }));
        let mut controller = Controller {
            config: Config::load_from(&path).unwrap(),
            state: Default::default(),
        };
        controller
            .state
            .sessions
            .insert(session.id.clone(), session.clone());
        let lookup = |_: &targets::TargetLocator| {
            Some(mj_core::ec2_records::Ec2InstanceRef {
                instance_id: "i-test".into(),
                region: "us-east-1".into(),
                account: Some("123".into()),
                aws_profile: None,
            })
        };
        for state in ["terminated", "aged-out"] {
            let result = classify_resume_environment_with_ec2_lookup(
                &controller,
                &session.id,
                &AwsFake {
                    response: Some(state),
                },
                lookup,
            );
            if let ResumeEnvironment::Unknown(error) = &result {
                panic!("{error:#}");
            }
            assert!(matches!(result, ResumeEnvironment::Absent));
        }
        let shutting_down = classify_resume_environment_with_ec2_lookup(
            &controller,
            &session.id,
            &AwsFake {
                response: Some("shutting-down"),
            },
            lookup,
        );
        assert!(
            matches!(shutting_down, ResumeEnvironment::Unknown(ref error)
            if format!("{error:#}").contains("still shutting down; retry shortly"))
        );
        for state in [
            None,
            Some("running"),
            Some("stopped"),
            Some("wrong-account"),
        ] {
            assert!(matches!(
                classify_resume_environment_with_ec2_lookup(
                    &controller,
                    &session.id,
                    &AwsFake { response: state },
                    lookup
                ),
                ResumeEnvironment::Unknown(_)
            ));
        }
    }

    #[test]
    fn move_preparation_wire_omits_recovery_field_for_older_clients() {
        #[derive(serde::Deserialize)]
        #[serde(deny_unknown_fields)]
        #[allow(dead_code)]
        struct OlderMovePreparation {
            container_upgrade: Option<serde_json::Value>,
            destination_checks: Option<serde_json::Value>,
            route_preview: Option<serde_json::Value>,
            suspend_preflight: Option<serde_json::Value>,
            skip_keep_sizes: Option<serde_json::Value>,
            source_unavailable: Option<serde_json::Value>,
            in_place: Option<serde_json::Value>,
            stops_subagents: Option<serde_json::Value>,
            conversion: Option<serde_json::Value>,
            selection: serde_json::Value,
            sized_by_destination_default: Option<serde_json::Value>,
            source_profile_id: String,
            source_target_template_id: String,
            cross_harness: bool,
            active: bool,
            queued_commands: serde_json::Value,
            locked_queue: Option<serde_json::Value>,
            fingerprint: String,
            operation_id: String,
        }
        let ordinary: mj_core::state::MovePreparation = serde_json::from_value(serde_json::json!({
            "selection": {"session_id":"session-1", "profile_id":"p1", "target_template_id":"t1", "additional_mounts":null, "resource_allocation":null},
            "source_profile_id":"p1", "source_target_template_id":"t1", "cross_harness":false,
            "active":false, "queued_commands":[], "fingerprint":"f", "operation_id":"m"
        })).unwrap();
        let old_wire = serde_json::to_value(&ordinary).unwrap();
        assert!(serde_json::from_value::<OlderMovePreparation>(old_wire.clone()).is_ok());
        assert_eq!(
            serde_json::from_value::<mj_core::state::MovePreparation>(old_wire).unwrap(),
            ordinary
        );
        let mut recovery = ordinary;
        recovery.source_recovery = Some(mj_core::state::MoveRecoveryNotice {
            created_at: "2026-12-04T12:00:00Z".into(),
            live_checkpoint: true,
        });
        let recovery_wire = serde_json::to_value(&recovery).unwrap();
        assert!(serde_json::from_value::<OlderMovePreparation>(recovery_wire.clone()).is_err());
        assert_eq!(
            serde_json::from_value::<mj_core::state::MovePreparation>(recovery_wire).unwrap(),
            recovery
        );
    }

    struct ControlledExecutor {
        waiting: mpsc::Sender<()>,
        operations: Mutex<Vec<String>>,
        stop_barrier: Option<std::sync::Barrier>,
        fail_stops: std::sync::atomic::AtomicBool,
    }
    impl CommandExecutor for ControlledExecutor {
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
            self.operations
                .lock()
                .unwrap()
                .push(command.purpose.clone());
            if command.purpose == "probe retained target before Restart"
                && self.fail_stops.load(std::sync::atomic::Ordering::SeqCst)
            {
                return Ok(CommandOutput {
                    status: 255,
                    stdout: Vec::new(),
                    stderr: Vec::new(),
                });
            }
            if command.purpose == "kill retired Mjolnir worker daemon" {
                if let Some(barrier) = &self.stop_barrier {
                    barrier.wait();
                }
                if self.fail_stops.load(std::sync::atomic::Ordering::SeqCst) {
                    anyhow::bail!("injected stop failure");
                }
            } else if command.purpose.contains("remove exact") {
                assert!(
                    !command
                        .args
                        .iter()
                        .any(|arg| arg.contains("worker stop --root")),
                    "reclamation must not repeat worker stopping"
                );
            }
            Ok(CommandOutput {
                status: 0,
                stdout: Vec::new(),
                stderr: Vec::new(),
            })
        }
        fn notify_notice(&self, notice: &str) {
            if notice.starts_with("Waiting for ") {
                self.waiting.send(()).unwrap();
            }
        }
    }

    #[test]
    fn running_missing_container_is_distinct_from_a_disconnected_worker() {
        let session_id = "0123456789abcdef0123456789abcdef";
        let mut controller =
            crate::controller::lifecycle::test_fixtures::stopped_podman_cleanup_controller(
                session_id,
            );
        controller.state.sessions.get_mut(session_id).unwrap().state =
            mj_core::state::SessionState::Running;
        let missing = crate::controller::lifecycle::test_fixtures::DeferredCleanupExecutor {
            statuses: std::sync::Mutex::new(vec![1]),
        };
        assert!(matches!(
            classify_target_loss(&controller, session_id, &missing).unwrap(),
            TargetLossClassification::Missing
        ));
        let reachable = crate::controller::lifecycle::test_fixtures::DeferredCleanupExecutor {
            statuses: std::sync::Mutex::new(vec![0]),
        };
        assert!(matches!(
            classify_target_loss(&controller, session_id, &reachable).unwrap(),
            TargetLossClassification::Reachable
        ));
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn removed_host_retirement_does_not_contact_host() {
        const TEST: &str = "removed_host_retirement_does_not_contact_host";
        const CHILD: &str = "MJ_TEST_REMOVED_HOST_RETIREMENT";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), TEST))
                .isolated_store(directory.path())
                .env(CHILD, "1")
                .run();
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let mut session = checkpoint_test_session("11111111111111111111111111111111");
        session.target_template_id = "removed".into();
        session.machine_id = Some(mj_core::config::MachineId::new("removed").unwrap());
        session.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
            host: "removed.example.test".into(),
            workspace: format!("/workspace/{}", session.id).into(),
            worker_id: None,
        }));
        database::save_session(&session).unwrap();
        let environment = database::session_environment(&session.id).unwrap().unwrap();
        let (waiting, _) = mpsc::channel();
        let executor = ControlledExecutor {
            waiting,
            operations: Mutex::default(),
            stop_barrier: None,
            fail_stops: false.into(),
        };
        let permit = crate::controller::test_support::worker_test_permit(&session.id, TEST)
            .unwrap()
            .unwrap();
        permit
            .scope_blocking(|| {
                crate::controller::test_support::worker_test_run_blocking(
                    &session.id,
                    TEST,
                    &executor,
                    || {
                        let loss = ConfirmedTargetLoss {
                            target: *session.target.clone().unwrap(),
                            machine_id: session.machine_id.clone(),
                            target_template_id: session.target_template_id.clone(),
                            ec2: None,
                            machine: None,
                            template: None,
                        };
                        retire_owned_environment_with_loss(
                            environment,
                            &Config::default(),
                            &executor,
                            BranchDisposition::Keep,
                            super::super::lifecycle::CheckoutDisposition::KeepWhenDirty,
                            super::super::worktree::CloneRetirementPrerequisite::None,
                            Some(&loss),
                        )?;
                        Ok(())
                    },
                )
            })
            .unwrap();
        assert!(executor.operations.lock().unwrap().is_empty());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn interrupted_ec2_retirement_requeries_before_skipping_cleanup() {
        const TEST: &str = "interrupted_ec2_retirement_requeries_before_skipping_cleanup";
        const CHILD: &str = "MJ_TEST_REQUERY_EC2_RETIREMENT";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), TEST))
                .isolated_store(directory.path())
                .env(CHILD, "1")
                .run();
            return;
        }
        struct Fake {
            terminated: bool,
            calls: std::sync::atomic::AtomicUsize,
        }
        impl CommandExecutor for Fake {
            fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
                if command.program == "aws" {
                    self.calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                    if self.terminated {
                        return Ok(CommandOutput { status: 0, stdout: br#"{"Reservations":[{"Instances":[{"InstanceId":"i-test","State":{"Name":"terminated"}}]}]}"#.to_vec(), stderr: vec![] });
                    }
                    anyhow::bail!("injected AWS failure");
                }
                Ok(CommandOutput {
                    status: 255,
                    stdout: vec![],
                    stderr: b"injected SSH failure".to_vec(),
                })
            }
            fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
                self.execute(command)
            }
            fn execute_with_stdin_without_deadline(
                &self,
                command: &CommandSpec,
                _: &mut (dyn std::io::Read + Send),
            ) -> Result<CommandOutput> {
                self.execute(command)
            }
            fn cancellation_requested_without_deadline(&self) -> bool {
                false
            }
            fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                mj_core::targets::DeadlinePause::none()
            }
        }
        let _writer = database::install_isolated_test_writer();
        let records = mj_core::ec2_records::ec2_records_dir();
        let operation = records.join("test-operation");
        std::fs::create_dir_all(&operation).unwrap();
        std::fs::write(operation.join("resources.json"), r#"{"operation":"test-operation","region":"us-east-1","instance_id":"i-test","state":"active"}"#).unwrap();
        let config_path = records.parent().unwrap().join("config.toml");
        std::fs::write(&config_path, format!("version = 1\n[machines.box]\nkind = \"ssh\"\nhost = \"box.example.test\"\nidentity_file = {}\n[targets.box]\nkind = \"bare\"\nmachine = \"box\"\n", toml::Value::String(operation.join("id_ed25519").to_string_lossy().into_owned()))).unwrap();
        let config = Config::load_from(&config_path).unwrap();
        let mut session = checkpoint_test_session("11111111111111111111111111111111");
        session.target_template_id = "box".into();
        session.machine_id = Some(mj_core::config::MachineId::new("box").unwrap());
        session.target = Some(Box::new(mj_core::state::TargetLocator::SshBare {
            host: "box.example.test".into(),
            workspace: format!("/workspace/{}", session.id).into(),
            worker_id: None,
        }));
        session.state = mj_core::state::SessionState::Running;
        database::save_session(&session).unwrap();
        database::publish_generation(&session.id, 1, 0, "test-generation", "{}", false).unwrap();
        let mut controller = Controller {
            config: config.clone(),
            state: Default::default(),
        };
        controller
            .state
            .sessions
            .insert(session.id.clone(), session.clone());
        let failing = Fake {
            terminated: false,
            calls: std::sync::atomic::AtomicUsize::new(0),
        };
        let error = classify_target_loss(&controller, &session.id, &failing).unwrap_err();
        assert!(format!("{error:#}").contains("Fix AWS access"));
        assert_eq!(
            database::read_durable_session_record(&session.id)
                .unwrap()
                .unwrap()
                .state,
            mj_core::state::SessionState::Running
        );
        let terminated = Fake {
            terminated: true,
            calls: std::sync::atomic::AtomicUsize::new(0),
        };
        let TargetLossClassification::Lost(loss) =
            classify_target_loss(&controller, &session.id, &terminated).unwrap()
        else {
            panic!("expected loss")
        };
        let original_config = std::fs::read_to_string(&config_path).unwrap();
        std::fs::write(
            &config_path,
            original_config.replace("box.example.test", "changed.example.test"),
        )
        .unwrap();
        assert!(commit_confirmed_target_loss(&session, &loss).is_err());
        assert_eq!(
            database::read_durable_session_record(&session.id)
                .unwrap()
                .unwrap()
                .state,
            mj_core::state::SessionState::Running
        );
        std::fs::write(&config_path, original_config).unwrap();
        assert_eq!(
            commit_confirmed_target_loss(&session, &loss).unwrap(),
            mj_core::state::SessionState::Error
        );
        let error_session = database::read_durable_session_record(&session.id)
            .unwrap()
            .unwrap();
        let current_config = std::fs::read_to_string(&config_path).unwrap();
        std::fs::write(
            &config_path,
            current_config.replace("box.example.test", "changed.example.test"),
        )
        .unwrap();
        assert!(commit_confirmed_target_loss(&error_session, &loss).is_err());
        std::fs::write(&config_path, current_config).unwrap();
        assert_eq!(
            commit_confirmed_target_loss(&error_session, &loss).unwrap(),
            mj_core::state::SessionState::Error
        );
        let environment = database::session_environment(&session.id).unwrap().unwrap();
        database::begin_environment_retirement(&environment.id).unwrap();
        let environment = database::session_environment(&session.id).unwrap().unwrap();
        assert_eq!(environment.phase, EnvironmentPhase::Retiring);
        let permit = crate::controller::test_support::worker_test_permit(&session.id, TEST)
            .unwrap()
            .unwrap();
        for terminated in [false, true] {
            let executor = Fake {
                terminated,
                calls: std::sync::atomic::AtomicUsize::new(0),
            };
            let result = permit.scope_blocking(|| {
                crate::controller::test_support::worker_test_run_blocking(
                    &session.id,
                    TEST,
                    &executor,
                    || {
                        retire_owned_environment(
                            environment.clone(),
                            &config,
                            &executor,
                            BranchDisposition::Keep,
                            super::super::lifecycle::CheckoutDisposition::Remove,
                        )
                        .map(|_| ())
                    },
                )
            });
            assert_eq!(executor.calls.load(std::sync::atomic::Ordering::SeqCst), 0);
            assert!(
                result.is_err(),
                "retirement without fresh evidence must attempt the worker stop"
            );
        }
    }

    // Hard-won: old-placement cleanup cleared the replacement worker's restart intent.
    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    #[cfg_attr(
        windows,
        ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
    )]
    async fn retiring_a_move_source_preserves_the_destination_restart_intent() {
        const TEST: &str = "retiring_a_move_source_preserves_the_destination_restart_intent";
        const CHILD: &str = "MJ_TEST_MOVE_SOURCE_RETIREMENT";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), TEST))
                .isolated_store(directory.path())
                .env(CHILD, "1")
                .run();
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let directory = tempfile::tempdir().unwrap();
        let mut session = checkpoint_test_session("11111111111111111111111111111111");
        session.target_template_id = "local".into();
        session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: directory.path().join("source").join(&session.id),
        }));
        database::save_session(&session).unwrap();
        let source = database::session_environment(&session.id).unwrap().unwrap();
        session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: directory.path().join("destination").join(&session.id),
        }));
        database::save_session(&session).unwrap();
        let (waiting, _) = mpsc::channel();
        let executor = ControlledExecutor {
            waiting,
            operations: Mutex::default(),
            stop_barrier: None,
            fail_stops: std::sync::atomic::AtomicBool::new(false),
        };
        let intent = database::WorkerRestartIntent {
            operation_id: "replacement".into(),
            target: *session.target.clone().unwrap(),
            desired_build: "test-build".into(),
        };
        let owner = crate::controller::test_support::worker_test_permit(
            &session.id,
            "Move destination launch",
        )
        .unwrap()
        .unwrap();
        owner
            .scope_blocking(|| {
                crate::controller::test_support::worker_test_run_blocking(
                    &session.id,
                    "Move destination launch",
                    &executor,
                    || {
                        database::begin_worker_restart(&session.id, &intent)?;
                        let authority = Reclamation::acquire(
                            crate::worker_lifecycle::require(&session.id)
                                .unwrap()
                                .admission(),
                            source,
                            &Config::default(),
                            &executor,
                        )
                        .unwrap();
                        authority.remove_targets(&executor).unwrap();
                        authority.finish()?;
                        Ok(())
                    },
                )
            })
            .unwrap();
        assert_eq!(
            database::load_worker_restart(&session.id).unwrap(),
            Some(intent)
        );
        database::admit_environment_worker(&session.id, session.target.as_ref().unwrap()).unwrap();
    }

    // Hard-won: #1506: retirement serialized historical workers and stopped each twice.
    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    #[cfg_attr(
        windows,
        ignore = "#1291: local bare fixture; a Windows controller runs no local bare sessions"
    )]
    async fn retirement_drains_an_admitted_child_and_refuses_later_launch_and_registration() {
        const TEST: &str =
            "retirement_drains_an_admitted_child_and_refuses_later_launch_and_registration";
        const CHILD: &str = "MJ_TEST_ENVIRONMENT_ADMISSION";
        if std::env::var_os(CHILD).is_none() {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), TEST))
                .isolated_store(directory.path())
                .env(CHILD, "1")
                .run();
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let directory = tempfile::tempdir().unwrap();
        let mut parent = checkpoint_test_session("11111111111111111111111111111111");
        parent.state = mj_core::state::SessionState::Running;
        parent.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: directory.path().join(&parent.id),
        }));
        database::save_session(&parent).unwrap();
        let mut child = parent.clone();
        child.id = "22222222222222222222222222222222".into();
        child.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: directory.path().join(&child.id),
        }));
        let relation = mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: child.id.clone(),
            parent_session_id: parent.id.clone(),
            task_name: "ownership race".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: Default::default(),
            initial_prompt: "work".into(),
            request_key: "ownership-race".into(),
            created_at: parent.created_at.clone(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        };
        database::save_subagent_session(&child, &relation).unwrap();
        let mut grandchild = child.clone();
        grandchild.id = "01010101010101010101010101010101".into();
        grandchild.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
            worker_root: directory.path().join(&grandchild.id),
        }));
        let mut grandchild_relation = relation.clone();
        grandchild_relation.kind = mj_core::subagent::SubagentKind::Reviewer;
        grandchild_relation.child_session_id = grandchild.id.clone();
        grandchild_relation.parent_session_id = child.id.clone();
        grandchild_relation.request_key = "grandchild-ownership-race".into();
        database::save_subagent_session(&grandchild, &grandchild_relation).unwrap();
        let (waiting_tx, waiting_rx) = mpsc::channel();
        let executor = Arc::new(ControlledExecutor {
            waiting: waiting_tx,
            operations: Mutex::default(),
            stop_barrier: Some(std::sync::Barrier::new(3)),
            fail_stops: std::sync::atomic::AtomicBool::new(true),
        });
        let gate = crate::controller::test_support::worker_test_gate();
        let child_admission = gate
            .enter_foreground(
                &child.id,
                "accepted child launch",
                crate::recovery_gate::LifecycleOrigin::Person,
                &std::sync::atomic::AtomicBool::new(false),
                executor.as_ref(),
            )
            .await
            .unwrap();
        let admitted = WorkerPermit::acquire(&child.id, &child_admission).unwrap();
        drop(child_admission);
        assert!(
            gate.try_start(
                &child.id,
                crate::recovery_gate::BackgroundWork::WorkerReplacement
            )
            .is_err()
        );
        database::admit_environment_worker(&child.id, child.target.as_ref().unwrap()).unwrap();
        let environment = database::session_environment(&parent.id).unwrap().unwrap();
        assert_eq!(
            database::begin_session_destroy(&parent.id).unwrap(),
            vec![child.id.clone()]
        );
        assert!(
            database::admit_environment_worker(&child.id, child.target.as_ref().unwrap()).is_err()
        );
        let mut later = child.clone();
        later.id = "33333333333333333333333333333333".into();
        let mut later_relation = relation;
        later_relation.child_session_id = later.id.clone();
        assert!(database::save_subagent_session(&later, &later_relation).is_err());
        let parent_admission = gate
            .enter_foreground(
                &parent.id,
                "environment retirement",
                crate::recovery_gate::LifecycleOrigin::Person,
                &std::sync::atomic::AtomicBool::new(false),
                executor.as_ref(),
            )
            .await
            .unwrap();
        let parent_admission = crate::recovery_gate::SessionAdmission::Foreground(parent_admission);
        let runtime = tokio::runtime::Handle::try_current().ok();
        let retiring = std::thread::spawn({
            let executor = executor.clone();
            let admission = parent_admission.clone();
            move || {
                let _entered = runtime.as_ref().map(tokio::runtime::Handle::enter);
                Reclamation::acquire(
                    &admission,
                    environment,
                    &Config::default(),
                    executor.as_ref(),
                )
            }
        });
        waiting_rx
            .recv_timeout(std::time::Duration::from_secs(5))
            .unwrap();
        assert!(
            executor.operations.lock().unwrap().is_empty(),
            "no writer may be stopped or files removed before the accepted launch settles"
        );
        // A lower-ID grandchild must remain available to the child owner.
        // ID-only retirement ordering would hold it while waiting on child,
        // deadlocking the ordinary parent-to-descendant teardown order.
        let nested = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            gate.enter_foreground(
                &grandchild.id,
                "nested child teardown",
                crate::recovery_gate::LifecycleOrigin::Person,
                &std::sync::atomic::AtomicBool::new(false),
                executor.as_ref(),
            ),
        )
        .await
        .expect("retirement cannot take a descendant before its ancestor")
        .unwrap();
        drop(nested);
        drop(admitted);
        let error = match retiring.join().unwrap() {
            Ok(_) => panic!("stop failures must refuse reclamation"),
            Err(error) => error,
        };
        let message = format!("{error:#}");
        assert!(
            message.contains(&parent.id) && message.contains(&child.id),
            "{message}"
        );
        assert_eq!(
            executor.operations.lock().unwrap().len(),
            3,
            "no deletion after a stop failure"
        );
        executor.operations.lock().unwrap().clear();
        executor
            .fail_stops
            .store(false, std::sync::atomic::Ordering::SeqCst);
        let environment = database::session_environment(&parent.id).unwrap().unwrap();
        let authority = Reclamation::acquire(
            &parent_admission,
            environment,
            &Config::default(),
            executor.as_ref(),
        )
        .unwrap();
        // The three workers stop concurrently: one kill per worker.
        let operations = executor.operations.lock().unwrap().clone();
        assert_eq!(
            operations,
            vec!["kill retired Mjolnir worker daemon"; 3],
            "{operations:?}"
        );
        authority.remove_targets(executor.as_ref()).unwrap();
        authority.finish().unwrap();
        assert!(
            database::admit_environment_worker(&child.id, child.target.as_ref().unwrap()).is_err()
        );
        assert!(
            !database::load_state()
                .unwrap()
                .sessions
                .contains_key(&later.id)
        );
    }
}
