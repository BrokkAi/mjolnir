use super::*;
use mj_core::subagent::{SubagentOptions, SubagentPolicy};

#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct SubagentDiscovery {
    pub result: Option<Result<SubagentOptions, String>>,
}

/// The delegation choice on a review step: the policy being drafted, its
/// open combo box, and global configuration availability. Move initializes it
/// from the session record.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct SubagentDraft {
    pub(crate) oracle: bool,
    pub(crate) oracle_choice: Option<mj_core::config::SubagentChoice>,
    oracle_configured: bool,
    orchestrators_configured: bool,
    /// The drafted intent. A harness without sub-agents of its own shows and
    /// submits Native as None; see [`Self::selected`].
    pub(crate) policy: SubagentPolicy,
    chosen_policy: Option<Box<SubagentPolicy>>,
    has_remembered_policy: bool,
    last_mjolnir_policy: Option<Box<SubagentPolicy>>,
    pub(crate) combo: ComboBoxState<WizardControl>,
    pub(crate) discovery: Option<SubagentDiscovery>,
    /// The harness of the profile the choice is for, once known.
    harness: Option<mj_core::config::HarnessKind>,
    /// The profile and provider whose remembered settings initialized this draft.
    profile_id: Option<String>,
    provider_key: Option<String>,
    oracle_edited: bool,
}

/// One entry of the delegation combo box.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum DelegationMode {
    Native,
    Mjolnir,
    None,
}

impl DelegationMode {
    /// The name the combo box and launch notices give this mode.
    fn label(self) -> &'static str {
        match self {
            Self::Native => "Native",
            Self::Mjolnir => "Mjolnir",
            Self::None => "None",
        }
    }

    fn of(policy: &SubagentPolicy) -> Self {
        match policy {
            SubagentPolicy::Native => Self::Native,
            SubagentPolicy::Mjolnir { .. } => Self::Mjolnir,
            SubagentPolicy::None => Self::None,
        }
    }
}

impl SubagentDraft {
    pub(crate) fn oracle_available(&self) -> bool {
        self.oracle_configured || self.oracle_choice.is_some()
    }
    fn auto_primary(&self) -> bool {
        self.profile_id.as_deref() == Some("")
    }

    pub(crate) fn oracle_options(&self) -> &[&str] {
        if self.auto_primary() {
            &["enabled", "disabled", "use the selected provider's default"]
        } else {
            &["enabled", "disabled"]
        }
    }

    pub(crate) fn oracle_index(&self) -> usize {
        if self.auto_primary() && !self.oracle_edited {
            2
        } else {
            usize::from(!self.oracle)
        }
    }

    pub(crate) fn create_oracle(&self) -> Option<bool> {
        (self.oracle_available() && (!self.auto_primary() || self.oracle_edited))
            .then_some(self.oracle)
    }

    pub(crate) fn orchestrators_available(&self) -> bool {
        self.policy.uses_mjolnir() && self.orchestrators_configured
    }
    pub(crate) fn new(policy: SubagentPolicy) -> Self {
        Self {
            oracle: true,
            last_mjolnir_policy: policy.uses_mjolnir().then(|| Box::new(policy.clone())),
            policy,
            ..Self::default()
        }
    }

    pub(crate) fn with_oracle(
        mut self,
        enabled: bool,
        choice: Option<mj_core::config::SubagentChoice>,
    ) -> Self {
        self.oracle = enabled;
        self.oracle_choice = choice;
        self
    }

    /// The entries the combo box lists. Native is hidden for a harness
    /// without sub-agents of its own, where it would do nothing.
    fn modes(&self) -> &'static [DelegationMode] {
        if self
            .harness
            .is_some_and(|harness| !harness.has_native_subagents())
        {
            &[DelegationMode::Mjolnir, DelegationMode::None]
        } else {
            &[
                DelegationMode::Native,
                DelegationMode::Mjolnir,
                DelegationMode::None,
            ]
        }
    }
    /// `policy` as this choice shows it for the profile's harness.
    pub(crate) fn shown(&self, policy: &SubagentPolicy) -> SubagentPolicy {
        match self.harness {
            Some(harness) => policy.as_choice_for(harness),
            None => policy.clone(),
        }
    }
    /// The policy the draft shows.
    pub(crate) fn selected(&self) -> SubagentPolicy {
        self.shown(&self.policy)
    }
    /// Admission resolves an untouched Create default against current capabilities.
    pub(crate) fn create_selection(&self) -> Option<SubagentPolicy> {
        (self.chosen_policy.is_some()
            || (self.has_remembered_policy
                && self
                    .profile_id
                    .as_ref()
                    .is_some_and(|profile| !profile.is_empty())))
        .then(|| self.selected())
    }
    /// Whether the combo box entry at `index` is Mjolnir.
    pub(crate) fn is_mjolnir_index(&self, index: usize) -> bool {
        self.modes().get(index) == Some(&DelegationMode::Mjolnir)
    }
    pub(crate) fn policies(&self) -> Vec<String> {
        let remembered = self.last_mjolnir_policy.as_deref().unwrap_or(&self.policy);
        let label = |name: &str, choice: Option<&mj_core::config::SubagentChoice>| {
            choice.map(|choice| {
                let effort = choice
                    .effort
                    .as_deref()
                    .map(|effort| format!(", {effort}"))
                    .unwrap_or_default();
                format!("{name}: {}{effort}", choice.model)
            })
        };
        let overrides = [
            label(
                "straightforward",
                remembered.override_choice(mj_core::subagent::SubagentTaskType::Straightforward),
            ),
            label(
                "subtle",
                remembered.override_choice(mj_core::subagent::SubagentTaskType::Subtle),
            ),
        ]
        .into_iter()
        .flatten()
        .collect::<Vec<_>>()
        .join("; ");
        let mjolnir = if overrides.is_empty() {
            "Mjolnir".into()
        } else {
            format!("Mjolnir ({overrides})")
        };
        self.modes()
            .iter()
            .map(|mode| match mode {
                DelegationMode::Mjolnir => mjolnir.clone(),
                other => other.label().to_owned(),
            })
            .collect()
    }
    /// The combo box's name for the mode of `policy`, as shown for the
    /// profile's harness.
    pub(crate) fn policy_label(&self, policy: &SubagentPolicy) -> &'static str {
        DelegationMode::of(&self.shown(policy)).label()
    }
    pub(crate) fn policy_index(&self) -> usize {
        let mode = DelegationMode::of(&self.selected());
        self.modes()
            .iter()
            .position(|offered| *offered == mode)
            .unwrap_or(0)
    }
    pub(crate) fn enabled_policies(&self) -> Vec<bool> {
        self.modes()
            .iter()
            .map(|mode| *mode != DelegationMode::Mjolnir || self.unavailable_reason().is_none())
            .collect()
    }
    pub(crate) fn unavailable_reason(&self) -> Option<&str> {
        self.discovery
            .as_ref()?
            .result
            .as_ref()?
            .as_ref()
            .err()
            .map(String::as_str)
    }
    pub(crate) fn error(&self) -> Option<String> {
        self.policy
            .uses_mjolnir()
            .then(|| {
                self.discovery
                    .as_ref()?
                    .result
                    .as_ref()?
                    .as_ref()
                    .err()
                    .cloned()
            })
            .flatten()
    }
    pub(crate) fn select_policy(&mut self, index: usize) -> bool {
        let Some(mode) = self.modes().get(index).copied() else {
            return false;
        };
        if mode == DelegationMode::Mjolnir && self.unavailable_reason().is_some() {
            return false;
        }
        let policy =
            match mode {
                DelegationMode::Native => SubagentPolicy::Native,
                DelegationMode::Mjolnir => self.last_mjolnir_policy.as_deref().cloned().unwrap_or(
                    SubagentPolicy::Mjolnir {
                        orchestrators: false,
                        straightforward: None,
                        subtle: None,
                    },
                ),
                DelegationMode::None => SubagentPolicy::None,
            };
        let changed = self.selected() != self.shown(&policy);
        self.chosen_policy = Some(Box::new(policy.clone()));
        if policy.uses_mjolnir() {
            self.last_mjolnir_policy = Some(Box::new(policy.clone()));
        }
        self.policy = policy;
        changed
    }
    pub(crate) fn activate(&mut self, id: WizardControl) -> bool {
        if id == WizardControl::Oracle && self.oracle_available() {
            self.combo.open(id, self.oracle_index());
            return true;
        }
        if id != WizardControl::Subagents {
            return false;
        }
        self.combo.open(id, self.policy_index());
        true
    }
    pub(crate) fn apply(&mut self, interaction: &Interaction<WizardControl>) -> Option<bool> {
        match interaction {
            Interaction::ComboBoxCommit(WizardControl::Subagents, selected) => {
                Some(self.select_policy(*selected))
            }
            Interaction::ComboBoxCommit(WizardControl::Oracle, selected)
                if self.oracle_available() =>
            {
                let previous = self.oracle_index();
                if self.auto_primary() && *selected == 2 {
                    self.oracle_edited = false;
                } else {
                    self.oracle = *selected == 0;
                    self.oracle_edited = true;
                }
                Some(previous != self.oracle_index())
            }
            Interaction::Toggle(WizardControl::Orchestrators) if self.orchestrators_available() => {
                let SubagentPolicy::Mjolnir { orchestrators, .. } = &mut self.policy else {
                    return None;
                };
                *orchestrators = !*orchestrators;
                self.chosen_policy = Some(Box::new(self.policy.clone()));
                self.last_mjolnir_policy = self.chosen_policy.clone();
                Some(true)
            }
            _ => None,
        }
    }
    pub(crate) fn declare(&self, form: &mut Dialog<WizardControl>) {
        form.declare_with_enabled(
            WizardControl::Subagents,
            ControlKind::ComboBox {
                len: self.policies().len(),
                selected: self
                    .combo
                    .selection(WizardControl::Subagents, self.policy_index()),
                expanded: self.combo.is_open(WizardControl::Subagents),
            },
            true,
        );
        form.set_row_enabled(WizardControl::Subagents, self.enabled_policies());
        if self.oracle_available() {
            form.declare_with_enabled(
                WizardControl::Oracle,
                ControlKind::ComboBox {
                    len: self.oracle_options().len(),
                    selected: self
                        .combo
                        .selection(WizardControl::Oracle, self.oracle_index()),
                    expanded: self.combo.is_open(WizardControl::Oracle),
                },
                true,
            );
        }
        if self.orchestrators_available() {
            form.declare_with_enabled(WizardControl::Orchestrators, ControlKind::Checkbox, true);
        }
    }
    pub(crate) fn refresh_create_from_state(
        &mut self,
        profile: &str,
        provider: Option<QuotaProvider>,
        config: &Config,
        state: &mj_core::state::State,
    ) {
        let key = provider.and_then(|provider| provider.launch_preference_key());
        let policy = state.remembered_subagent_policy_for(profile, key.as_deref());
        let oracle = state.last_oracle_choice_for(profile, key.as_deref());
        self.refresh_create(profile, key, config, policy.as_ref(), oracle);
    }

    pub(crate) fn refresh_create(
        &mut self,
        profile: &str,
        provider_key: Option<String>,
        config: &Config,
        remembered: Option<&SubagentPolicy>,
        remembered_oracle: bool,
    ) {
        if self.profile_id.as_deref() != Some(profile)
            || (self.provider_key.is_some() && self.provider_key != provider_key)
        {
            self.oracle_edited = false;
            self.profile_id = Some(profile.to_owned());
            self.chosen_policy = None;
            self.last_mjolnir_policy = None;
            self.policy = remembered.cloned().unwrap_or_default();
            self.combo = ComboBoxState::default();
        }
        self.provider_key = provider_key;
        if !self.oracle_edited {
            self.oracle = remembered_oracle;
        }
        // Keep the user's intent separate from the available displayed policy.
        let desired = self
            .chosen_policy
            .as_deref()
            .or(remembered)
            .cloned()
            .unwrap_or(SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None,
            });
        if desired.uses_mjolnir() {
            self.last_mjolnir_policy = Some(Box::new(desired.clone()));
        }
        self.update_choices(profile, config);
        let policy = if desired.uses_mjolnir() && self.unavailable_reason().is_some() {
            SubagentPolicy::Native
        } else {
            desired
        };
        // When the saved policy cannot be applied on this account, let the
        // daemon resolve the fallback without replacing the provider choice.
        self.has_remembered_policy = remembered.is_some_and(|saved| saved == &self.shown(&policy));
        if self.policy != policy {
            self.policy = policy;
            self.combo = ComboBoxState::default();
        }
    }

    pub(crate) fn update_choices(&mut self, profile: &str, config: &Config) {
        let auto_primary = profile.is_empty();
        self.harness = if auto_primary {
            None
        } else {
            config.profiles.get(profile).map(|profile| profile.kind)
        };
        self.oracle_configured = config.subagents.oracle_configured();
        self.orchestrators_configured = config.orchestrators_configured();
        self.discovery = Some(SubagentDiscovery {
            result: Some(
                if !auto_primary
                    && !config
                        .profiles
                        .get(profile)
                        .is_some_and(|p| p.kind.supports_delegation_tools())
                {
                    Err("Mjolnir sub-agents need a Claude, Codex, DSH, or OpenCode profile".into())
                } else if !config
                    .subagents
                    .effective_choices(
                        self.last_mjolnir_policy.as_deref().unwrap_or(&self.policy),
                        mj_core::subagent::SubagentTaskType::Straightforward,
                    )
                    .is_empty()
                {
                    // Subtle and Oracle are optional; straightforward alone enables Mjolnir.
                    Ok(SubagentOptions::default())
                } else {
                    Err("Set up Mjolnir sub-agents in Settings -> Sub-agents".into())
                },
            ),
        });
    }
}

impl DashboardState {
    /// The Move review step's delegation draft and destination profile.
    fn review_subagent_draft(&mut self) -> Option<(&mut SubagentDraft, String)> {
        let Mode::Resume(wizard) = &self.mode else {
            return None;
        };
        if wizard.step != WizardStep::Review || !wizard.subagent_choice_applies(self) {
            return None;
        }
        let profile = wizard.destination_profile(self);
        let Mode::Resume(wizard) = &mut self.mode else {
            unreachable!();
        };
        Some((&mut wizard.subagents, profile))
    }

    pub(crate) fn take_subagent_discovery(&mut self) -> Option<DashboardAction> {
        if let Mode::New(wizard) = &self.mode {
            let profile = wizard.selected_profile_id(self)?;
            let provider = wizard
                .resolved_profile
                .as_ref()
                .map(|(_, provider)| provider.clone())
                .or_else(|| NewWizard::provider_for_profile(self, &profile));
            let Mode::New(wizard) = &mut self.mode else {
                unreachable!();
            };
            wizard.subagents.refresh_create_from_state(
                &profile,
                provider,
                &self.config,
                &self.state,
            );
        } else {
            let is_subagent = matches!(&self.mode, Mode::Resume(wizard)
                if self.state.subagents.contains_key(&wizard.session_id));
            let config = self.config.clone();
            let (draft, profile) = self.review_subagent_draft()?;
            draft.update_choices(&profile, &config);
            // Depth-one orchestrators may delegate workers, but cannot add another level.
            if is_subagent {
                draft.orchestrators_configured = false;
            }
        }
        None
    }
}

impl ResumeWizard {
    /// The displayed effective policy for comparison with a prepared Move.
    pub(crate) fn subagent_selection(&self, dashboard: &DashboardState) -> Option<SubagentPolicy> {
        self.subagent_choice_applies(dashboard)
            .then(|| self.subagents.selected())
    }

    /// Move shows delegation for primary sessions and orchestrators.
    /// A plain resume keeps the session's own policy.
    pub(crate) fn subagent_choice_applies(&self, dashboard: &DashboardState) -> bool {
        self.moving
            && !dashboard
                .state
                .subagents
                .get(&self.session_id)
                .is_some_and(|child| !child.orchestrator)
    }

    /// The policy a Move request carries: `None` keeps the session's own, so
    /// an untouched choice changes nothing. A stored Native that the
    /// destination shows as None is untouched, and keeps working there.
    pub(crate) fn subagent_change(&self, dashboard: &DashboardState) -> Option<SubagentPolicy> {
        let stored = dashboard
            .session_record(&self.session_id)
            .and_then(|session| session.subagents.clone())
            .unwrap_or_default();
        let selected = self.subagents.selected();
        (self.subagent_choice_applies(dashboard) && selected != self.subagents.shown(&stored))
            .then_some(selected)
    }
}
