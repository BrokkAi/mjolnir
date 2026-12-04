use super::*;

/// The answer to a second restore of an archive whose first has not
/// reported back.
pub(super) const ARCHIVE_RESTORE_IN_FLIGHT: &str = "Restore already started.";

/// The answer to a second Resume press while the first press's check is
/// still running.
const RESUME_IN_FLIGHT: &str = "Resume already started.";

impl DashboardState {
    pub(in crate::wizards) fn advance_resume_wizard(
        &mut self,
        mut wizard: ResumeWizard,
    ) -> DashboardAction {
        let profiles = self.resume_wizard_profiles(&wizard);
        match wizard.step {
            WizardStep::Profile => {
                if wizard.moving && self.state.subagents.contains_key(&wizard.session_id) {
                    let target = self.session_record(&wizard.session_id).and_then(|session| {
                        self.config
                            .targets
                            .keys()
                            .position(|id| id == &session.target_template_id)
                    });
                    let Some(target) = target else {
                        self.notices
                            .set("The sub-agent's current target is no longer configured.");
                        self.mode = Mode::Resume(wizard);
                        return DashboardAction::None;
                    };
                    wizard.target = target;
                    wizard.target_step_skipped = true;
                    wizard.step = WizardStep::Review;
                    wizard.form.get_mut().focus(WizardControl::Submit);
                    let profile_id = profiles
                        .get(wizard.profile)
                        .map(|(id, _)| (*id).clone())
                        .expect("move wizard has a compatible profile");
                    return self.request_move_preparation_for_review(wizard, profile_id);
                }
                wizard.step = WizardStep::Target;
                if self.skip_target_step(&mut wizard) {
                    return self.advance_resume_wizard(wizard);
                }
                wizard.form.get_mut().focus(step_initial(wizard.step));
                let action = self.initialize_wizard_resources(&mut wizard);
                self.mode = Mode::Resume(wizard);
                action
            }
            WizardStep::Target => {
                let target_id = nth_key(&self.config.targets, wizard.target);
                if let Some(reason) = self.resume_target_rejection(&wizard.session_id, &target_id) {
                    self.notices.set(reason);
                    self.mode = Mode::Resume(wizard);
                    return DashboardAction::None;
                }
                if target_is_sized(&self.config.targets[&target_id])
                    && wizard.resource_allocation.is_none()
                {
                    self.notices.set(
                        wizard
                            .sizing_error
                            .clone()
                            .unwrap_or_else(|| "Resource sizing is not ready.".into()),
                    );
                    self.mode = Mode::Resume(wizard);
                    return DashboardAction::None;
                }
                wizard.mounts.history_selection = 0;
                wizard.mounts.history = mount_history_host(&self.config.targets[&target_id])
                    .and_then(|host| self.state.mount_history.get(host))
                    .cloned()
                    .unwrap_or_default();
                wizard.mounts.selected_mount = 0;
                wizard.step = if wizard.skips_review() {
                    WizardStep::Launching
                } else {
                    WizardStep::Review
                };
                wizard.form.get_mut().focus(WizardControl::Submit);
                if wizard.moving {
                    let profile_id = profiles
                        .get(wizard.profile)
                        .map(|(id, _)| (*id).clone())
                        .expect("move wizard is only opened with a compatible profile");
                    return self.request_move_preparation_for_review(wizard, profile_id);
                }
                if wizard.skips_review() {
                    let profile = wizard.destination_profile(self);
                    return self.preflight_resume_session_action(wizard, profile);
                }
                self.mode = Mode::Resume(wizard);
                DashboardAction::None
            }
            WizardStep::Bundle => unreachable!("resume does not select a bundle"),
            WizardStep::Review | WizardStep::Launching => {
                unreachable!("review input is handled before picker navigation")
            }
            WizardStep::Mounts => unreachable!("mount input is handled before picker navigation"),
            WizardStep::NewBundle => unreachable!("resume does not create bundles"),
            WizardStep::ProjectDirectory => {
                unreachable!("resume does not select a project directory")
            }
        }
    }

    pub(in crate::wizards) fn start_move_preparation(
        &mut self,
        mut wizard: ResumeWizard,
        profile_id: String,
    ) -> DashboardAction {
        if wizard.subagent_change(self).is_some() && wizard.subagents.error().is_some() {
            self.mode = Mode::Resume(wizard);
            return DashboardAction::None;
        }
        let target_template_id = nth_key(&self.config.targets, wizard.target);
        let mounts = wizard.mounts.mounts.clone();
        let clear_resource_allocation = !self.state.subagents.contains_key(&wizard.session_id)
            && matches!(
                self.config.targets.get(&target_template_id),
                Some(TargetTemplate::LocalBare | TargetTemplate::SshBare { .. })
            );
        self.next_move_preparation_request_id =
            self.next_move_preparation_request_id.wrapping_add(1);
        let request_id = self.next_move_preparation_request_id;
        wizard.preparation_request_id = Some(request_id);
        wizard.preparing = true;
        wizard.preparation_error = None;
        let subagents = wizard.subagent_change(self);
        let action = DashboardAction::MoveSession {
            subagents,
            oracle: (wizard.subagent_choice_applies(self) && wizard.subagents.oracle_available())
                .then(|| self.session_record(&wizard.session_id))
                .flatten()
                .and_then(|record| {
                    (record.oracle != wizard.subagents.oracle).then_some(wizard.subagents.oracle)
                }),
            oracle_choice: None,
            consent: mj_core::suspend_consent::SuspendConsent::default(),
            skip_keep_paths: Vec::new(),
            session_id: wizard.session_id.clone(),
            profile_id,
            target_template_id,
            additional_mounts: mounts,
            resource_allocation: wizard.resource_allocation.clone(),
            clear_resource_allocation,
            preparation_request_id: Some(request_id),
            queue: Some(if wizard.discard_queue {
                ResumeQueueDisposition::Discard
            } else {
                ResumeQueueDisposition::Start
            }),
        };
        self.mode = Mode::Resume(wizard);
        action
    }

    /// Prepares a Move again once an edit on its review discarded the old
    /// preparation, such as a new delegation choice. A failed preparation
    /// waits for the explicit retry instead.
    pub(in crate::wizards) fn take_stale_move_preparation(&mut self) -> Option<DashboardAction> {
        let Mode::Resume(wizard) = &self.mode else {
            return None;
        };
        if !wizard.moving
            || !matches!(wizard.step, WizardStep::Review | WizardStep::Launching)
            || (wizard.subagent_change(self).is_some() && wizard.subagents.error().is_some())
            || wizard.preparing
            || wizard.preparation.is_some()
            || wizard.preparation_error.is_some()
        {
            return None;
        }
        let profile_id = wizard.destination_profile(self);
        let Mode::Resume(wizard) = std::mem::replace(&mut self.mode, Mode::Dashboard) else {
            unreachable!("checked above");
        };
        Some(self.start_move_preparation(wizard, profile_id))
    }

    pub(in crate::wizards) fn request_move_preparation_for_review(
        &mut self,
        wizard: ResumeWizard,
        profile_id: String,
    ) -> DashboardAction {
        if !wizard.moving || wizard.preparing || wizard.preparation.is_some() {
            self.mode = Mode::Resume(wizard);
            return DashboardAction::None;
        }
        self.start_move_preparation(wizard, profile_id)
    }

    pub(in crate::wizards) fn preflight_resume_session_action(
        &mut self,
        mut wizard: ResumeWizard,
        profile_id: String,
    ) -> DashboardAction {
        let target_template_id = nth_key(&self.config.targets, wizard.target);
        let mounts = wizard.mounts.mounts.clone();
        if wizard.moving {
            if wizard.preparing {
                self.mode = Mode::Resume(wizard);
                return DashboardAction::None;
            }
            if wizard.preparation.is_none() {
                return self.start_move_preparation(wizard, profile_id);
            }
            let selection = &wizard.preparation.as_ref().unwrap().selection;
            if let Some(drafted) = wizard.subagent_selection(self) {
                let prepared = selection.subagents.clone().unwrap_or_else(|| {
                    self.session_record(&wizard.session_id)
                        .and_then(|session| session.subagents.clone())
                        .unwrap_or_default()
                });
                if wizard.subagents.shown(&prepared) != drafted {
                    wizard.preparation = None;
                    return self.start_move_preparation(wizard, profile_id);
                }
            }
            let action = DashboardAction::MoveSession {
                subagents: selection.subagents.clone(),
                oracle: selection.oracle,
                oracle_choice: selection.oracle_choice.clone(),
                consent: selection.consent.clone(),
                skip_keep_paths: selection.skip_keep_paths.clone(),
                session_id: selection.session_id.clone(),
                profile_id: selection.profile_id.clone().unwrap(),
                target_template_id: selection.target_template_id.clone().unwrap(),
                additional_mounts: selection
                    .additional_mounts
                    .clone()
                    .unwrap_or_else(|| wizard.mounts.mounts.clone()),
                resource_allocation: selection.resource_allocation.clone(),
                clear_resource_allocation: selection.clear_resource_allocation,
                preparation_request_id: None,
                queue: Some(if wizard.discard_queue {
                    ResumeQueueDisposition::Discard
                } else {
                    ResumeQueueDisposition::Start
                }),
            };
            wizard.form.get_mut().set_submission_pending(true);
            self.mode = Mode::Resume(wizard);
            return action;
        }
        if wizard.source == ResumeSource::Archive {
            if !self.claim_archive_restore(&wizard.session_id) {
                self.mode = Mode::Resume(wizard);
                return DashboardAction::None;
            }
            // A restored archive has no checkpoint and no repositories to
            // preflight: it starts as a new session and the summary follows.
            // With nothing left to check, the wizard closes now, as a live
            // resume's does once its launch starts. The dashboard loop shows
            // "Launching …" when the session registers. A failure opens the
            // launch-failure dialog, whose Retry sends this restore again.
            let action = DashboardAction::RestoreArchivedSession {
                workspace_id: wizard.workspace_id.clone(),
                wiki_id: wizard.session_id.clone(),
                profile_id,
                target_template_id,
            };
            self.cancel_modal();
            return action;
        }
        // The wizard stays open while the attached directories and the
        // checkpoint's repositories are checked, so Resume can be pressed
        // again before the check reports back. A second check would race
        // the first to open the same dialog or start the same launch.
        if self.resume_preflight_in_flight() {
            self.notices.set(RESUME_IN_FLIGHT);
            self.mode = Mode::Resume(wizard);
            return DashboardAction::None;
        }
        wizard.preflight_error = None;
        self.resume_preflight_generation = Some(self.session_preflight_generation());
        let launch = DashboardAction::ResumeSession {
            workspace_id: wizard.workspace_id.clone(),
            session_id: wizard.session_id.clone(),
            profile_id,
            target_template_id: target_template_id.clone(),
            additional_mounts: mounts.clone(),
            resource_allocation: wizard.resource_allocation.clone(),
            discard_queue: wizard.discard_queue,
        };
        self.mode = Mode::Resume(wizard);
        let preflight = DashboardAction::PreflightResumeRepositories {
            launch: Box::new(launch),
        };
        if mounts.is_empty() {
            preflight
        } else {
            DashboardAction::ValidateSessionMounts {
                target_template_id,
                mounts,
                launch: Box::new(preflight),
            }
        }
    }

    /// Marks the restore of the archived transcript `wiki_id` as started.
    /// Answers false, with a notice, when one already is: each restore makes
    /// a new session, so a second one would be a duplicate.
    pub(crate) fn claim_archive_restore(&mut self, wiki_id: &str) -> bool {
        if self.archive_restores_in_flight.insert(wiki_id.to_owned()) {
            return true;
        }
        self.notices.set(ARCHIVE_RESTORE_IN_FLIGHT);
        false
    }

    /// Whether a restore of `wiki_id` has been sent and not reported back.
    pub(crate) fn archive_restore_in_flight(&self, wiki_id: &str) -> bool {
        self.archive_restores_in_flight.contains(wiki_id)
    }

    /// Ends the restore that `launch` sent, once the daemon has registered
    /// its session or refused it. Any other launch is left alone.
    pub fn finish_archive_restore(&mut self, launch: &DashboardAction) {
        if let DashboardAction::RestoreArchivedSession { wiki_id, .. } = launch {
            self.archive_restores_in_flight.remove(wiki_id);
        }
    }

    /// Whether a live resume's check has been sent and has not reported
    /// back.
    pub(crate) fn resume_preflight_in_flight(&self) -> bool {
        self.resume_preflight_generation == Some(self.session_preflight_generation())
    }

    /// Keep a failed check visible until the user explicitly retries it.
    pub fn fail_resume_preflight(&mut self, error: String) {
        if let Mode::Resume(wizard) = &mut self.mode {
            wizard.preflight_error = Some(error.clone());
            wizard.form.get_mut().focus(WizardControl::Submit);
            wizard.form.get_mut().set_submission_pending(false);
        }
        self.notices.set(error);
        self.end_resume_preflight();
    }

    /// Ends a live resume's check that has failed, so Resume can start
    /// another, and moves the generation on so that any other result sent
    /// under the same generation is dropped. The other results end the
    /// check the same way: Ready closes the wizard, and the conversion and
    /// origin dialogs move the generation on when they open. Does nothing
    /// when no resume check is in flight, so a new-session check that shares
    /// the failure path is left alone.
    pub fn end_resume_preflight(&mut self) {
        if self.resume_preflight_in_flight() {
            self.invalidate_session_preflight();
        }
    }

    pub fn apply_move_preparation(
        &mut self,
        request_id: u64,
        preparation: mj_core::state::MovePreparation,
    ) -> bool {
        let session_id = preparation.selection.session_id.clone();
        let Mode::Resume(wizard) = &mut self.mode else {
            return false;
        };
        if !wizard.moving
            || wizard.session_id != session_id
            || !matches!(wizard.step, WizardStep::Review | WizardStep::Launching)
            || !wizard.preparing
            || wizard.preparation_request_id != Some(request_id)
        {
            return false;
        }
        if let Some(hint) = preparation.recovery_hint() {
            wizard.preparing = false;
            wizard.preparation = None;
            wizard.preparation_error = Some(PreparationIssue::RecoveryHint(hint));
            return true;
        }
        if let Some(preview) = preparation.container_upgrade {
            self.show_container_upgrade_preview(*preview, true);
            return true;
        }
        if (preparation.selection.clear_resource_allocation
            || preparation.selection.resource_allocation.is_some())
            && wizard.resource_allocation != preparation.selection.resource_allocation
        {
            wizard.resource_allocation = preparation.selection.resource_allocation.clone();
            wizard
                .resource_editor
                .reset(wizard.resource_allocation.as_ref());
        }
        wizard.preparation = Some(preparation);
        wizard.preparing = false;
        wizard.preparation_error = None;
        true
    }

    pub fn set_move_preparation_failed(
        &mut self,
        session_id: &str,
        request_id: u64,
        error: String,
    ) -> bool {
        let Mode::Resume(wizard) = &mut self.mode else {
            return false;
        };
        if !wizard.moving
            || wizard.session_id != session_id
            || !matches!(wizard.step, WizardStep::Review | WizardStep::Launching)
            || !wizard.preparing
            || wizard.preparation_request_id != Some(request_id)
        {
            return false;
        }
        wizard.preparing = false;
        wizard.preparation = None;
        wizard.preparation_request_id = None;
        wizard.preparation_error = Some(PreparationIssue::Failed(error));
        wizard.form.get_mut().focus(WizardControl::Submit);
        true
    }

    pub fn take_move_preparation(
        &mut self,
        session_id: &str,
    ) -> Option<mj_core::state::MovePreparation> {
        let preparation = match &mut self.mode {
            Mode::Resume(wizard) if wizard.moving && wizard.session_id == session_id => {
                wizard.preparation.take()
            }
            _ => None,
        };
        if preparation.is_some() {
            self.cancel_modal();
        }
        preparation
    }

    pub fn apply_session_mount_preflight_failure(&mut self, source: &str, error: String) {
        match &mut self.mode {
            Mode::New(wizard) => {
                if let Some(index) = wizard
                    .mounts
                    .mounts
                    .iter()
                    .position(|mount| mount.source == std::path::Path::new(source))
                {
                    wizard.mounts.selected_mount = index;
                    if prepare_selected_mount_editor(&mut wizard.mounts) {
                        wizard.step = WizardStep::Mounts;
                    }
                }
                // The check has ended. Keeping its failure on the review means
                // leaving the editor does not start the same failing check again.
                wizard.remote_preflight_in_flight = false;
                wizard.remote_preflight_error = Some(error.clone());
                wizard.mounts.error = Some(error);
            }
            Mode::Resume(wizard) => {
                if let Some(index) = wizard
                    .mounts
                    .mounts
                    .iter()
                    .position(|mount| mount.source == std::path::Path::new(source))
                {
                    wizard.mounts.selected_mount = index;
                    if prepare_selected_mount_editor(&mut wizard.mounts) {
                        wizard.step = WizardStep::Mounts;
                    }
                }
                wizard.mounts.error = Some(error);
            }
            _ => {}
        }
        self.end_resume_preflight();
    }

    pub fn finish_session_mount_preflight(&mut self) {
        self.cancel_modal();
    }

    /// Mark the new-session review as waiting for its network clone plan.
    /// The modal stays open so the result can be reviewed before creation.
    pub fn begin_remote_session_preflight(&mut self, generation: u64) {
        if generation != self.session_preflight_generation() {
            return;
        }
        if let Mode::New(wizard) = &mut self.mode {
            wizard.remote_preflight_in_flight = true;
            wizard.remote_preflight_error = None;
            wizard.remote_repositories = None;
        }
    }

    /// Apply a completed network clone plan, retaining an error in the modal
    /// when the configured bundle cannot be used as an isolated source.
    pub fn apply_remote_session_preflight(
        &mut self,
        generation: u64,
        result: Result<Vec<crate::RemoteRepositoryPreview>, String>,
    ) {
        if generation != self.session_preflight_generation() {
            return;
        }
        let Mode::New(wizard) = &mut self.mode else {
            return;
        };
        wizard.remote_preflight_in_flight = false;
        match result {
            Ok(repositories) => {
                wizard.remote_repositories = Some(repositories);
                wizard.remote_preflight_error = None;
                wizard.form.get_mut().focus(WizardControl::Submit);
            }
            Err(error) => {
                wizard.remote_repositories = None;
                wizard.remote_preflight_error = Some(error);
                wizard.form.get_mut().focus(WizardControl::Submit);
            }
        }
    }
}
