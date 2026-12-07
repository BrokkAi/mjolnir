//! Normalized session controls exposed by an ACP agent.
//!
//! ACP agents can advertise the same user-facing control through configuration
//! options, legacy session modes, or provider extensions.  This module is the
//! single place where Hel turns those protocol surfaces into chat semantics.

use std::collections::BTreeMap;

use agent_client_protocol::v1::schema::{
    AvailableCommand, SessionConfigKind, SessionConfigOption, SessionModeState,
};
use serde_json::Value;

use crate::config::HarnessKind;

use super::{dialect::grok, find_session_config_option, select_contains};

const FAST_MODE_CONFIG_ID: &str = "fast-mode";
const FAST_MODE_ON: &str = "on";
const FAST_MODE_OFF: &str = "off";

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PlanControl {
    SetConfig {
        key: String,
        value: String,
    },
    SetSessionMode {
        mode_id: String,
    },
    /// The worker restores the mode that was active before Plan began.
    RestoreExecutionMode,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PlanControlError {
    CodexIncompatible,
    GrokIncompatible,
    Incompatible,
}

/// ACP controls and commands available to one live session.
#[derive(Debug, Clone, Default)]
pub struct AcpSessionSurface {
    harness_kind: Option<HarnessKind>,
    config_options: Vec<SessionConfigOption>,
    session_modes: Option<SessionModeState>,
    current_mode: Option<String>,
    agent_commands: Vec<AvailableCommand>,
    current_model: Option<String>,
    current_effort: Option<String>,
    plan_mode_change_pending: bool,
}

impl AcpSessionSurface {
    pub fn from_configuration(configuration: &BTreeMap<String, Value>) -> Self {
        Self {
            current_mode: configuration
                .get("collaboration_mode")
                .or_else(|| configuration.get("mode"))
                .and_then(Value::as_str)
                .map(str::to_owned),
            current_model: configuration
                .get("model")
                .and_then(Value::as_str)
                .map(str::to_owned),
            current_effort: configuration
                .get("effort")
                .and_then(Value::as_str)
                .map(str::to_owned),
            ..Self::default()
        }
    }

    pub fn harness_kind(&self) -> Option<HarnessKind> {
        self.harness_kind
    }

    pub fn set_harness_kind(&mut self, harness_kind: HarnessKind) {
        self.harness_kind = Some(harness_kind);
        self.sync_plan_mode();
    }

    pub fn set_config_options(&mut self, options: &[SessionConfigOption]) {
        self.config_options = options.to_vec();
        self.current_model = config_current_value(options, "model");
        self.current_effort = config_current_value(options, "effort");
        self.sync_plan_mode();
    }

    pub fn config_options(&self) -> &[SessionConfigOption] {
        &self.config_options
    }

    pub(crate) fn set_effective_selectors(
        &mut self,
        model: Option<String>,
        effort: Option<String>,
    ) {
        self.current_model = model;
        self.current_effort = effort;
    }

    pub fn set_session_modes(&mut self, modes: Option<SessionModeState>) {
        self.session_modes = modes;
        self.sync_plan_mode();
    }

    pub fn apply_current_mode_update(&mut self, mode: String) {
        if self.mode_config_key() == "collaboration_mode" {
            return;
        }
        if let Some(modes) = self.session_modes.as_mut() {
            modes.current_mode_id = mode.clone().into();
        }
        if self.plan_mode_change_pending {
            return;
        }
        if config_current_value(&self.config_options, self.mode_config_key()).is_some() {
            // Claude can publish a mode change before its matching config-option
            // update. Keep the selector authoritative when it exists.
            self.sync_plan_mode();
        } else {
            self.current_mode = Some(mode);
        }
    }

    pub fn apply_projected_configuration(&mut self, configuration: &BTreeMap<String, Value>) {
        if let Some(mode) = configuration
            .get(self.mode_config_key())
            .and_then(Value::as_str)
        {
            self.current_mode = Some(mode.to_owned());
        }
        self.current_model = configuration
            .get("model")
            .and_then(Value::as_str)
            .map(str::to_owned)
            .or_else(|| config_current_value(&self.config_options, "model"));
        self.current_effort = configuration
            .get("effort")
            .and_then(Value::as_str)
            .map(str::to_owned)
            .or_else(|| config_current_value(&self.config_options, "effort"));
    }

    pub fn set_agent_commands(&mut self, commands: Vec<AvailableCommand>) {
        self.agent_commands = commands;
    }

    pub fn agent_commands(&self) -> &[AvailableCommand] {
        &self.agent_commands
    }

    pub fn advertises_command(&self, name: &str) -> bool {
        self.agent_commands
            .iter()
            .any(|command| command.name == name)
    }

    /// Whether `/plan` goes to Muse as prompt text, for its `plan` skill.
    ///
    /// muse-acp 0.10 offers Plan on its `mode` selector, and `/plan` then
    /// controls that mode like any other harness's. Container images built
    /// before it carry an adapter without Plan; there `/plan` stays Muse's
    /// own skill, which is "planning guidance, not a host-enforced mode", so
    /// none of mj's plan-mode state engages. The native `muse acp` adapter
    /// advertises the same skill and no Plan mode, so it forwards too.
    pub fn forwards_plan_command(&self) -> bool {
        self.harness_kind.is_some_and(HarnessKind::is_muse)
            && self.advertises_command("plan")
            && !self.supports_plan_mode()
    }

    pub fn current_model(&self) -> Option<&str> {
        self.current_model.as_deref()
    }

    pub fn current_effort(&self) -> Option<&str> {
        self.current_effort.as_deref()
    }

    pub fn supports_fast_mode(&self) -> bool {
        self.config_options.iter().any(|option| {
            option.id.to_string() == FAST_MODE_CONFIG_ID
                && select_contains(&option.kind, FAST_MODE_ON)
                && select_contains(&option.kind, FAST_MODE_OFF)
        })
    }

    pub fn fast_mode_active(&self) -> bool {
        self.supports_fast_mode()
            && config_current_value(&self.config_options, FAST_MODE_CONFIG_ID).as_deref()
                == Some(FAST_MODE_ON)
    }

    pub fn current_mode(&self) -> Option<&str> {
        self.current_mode.as_deref()
    }

    pub fn begin_plan_mode_change(&mut self, active: bool) {
        self.plan_mode_change_pending = true;
        self.current_mode = Some(
            if active {
                "plan"
            } else {
                self.execution_mode_id()
            }
            .into(),
        );
    }

    pub fn finish_plan_mode_change(&mut self, active: bool) {
        self.plan_mode_change_pending = false;
        self.current_mode = Some(
            if active {
                "plan"
            } else {
                self.execution_mode_id()
            }
            .into(),
        );
        // Claude and Kimi carry their execution mode on the same selector as
        // Plan, so leaving Plan is the worker's to decide: it restores the
        // target policy's mode (or the harness default when the policy sets
        // none) rather than a mode named here.
        if matches!(
            self.harness_kind,
            Some(HarnessKind::Claude | HarnessKind::Kimi | HarnessKind::Antigravity)
        ) && !active
        {
            self.sync_plan_mode();
        }
    }

    /// The mode a harness returns to when Plan mode ends. OpenCode names its
    /// normal mode `build` and dsh-acp names it `agent`;
    /// every other harness Hel drives with a plan pair names it `default`.
    fn execution_mode_id(&self) -> &'static str {
        match self.harness_kind {
            Some(HarnessKind::OpenCode) => "build",
            Some(HarnessKind::Dsh) => "agent",
            _ => "default",
        }
    }

    pub fn supports_plan_mode(&self) -> bool {
        self.plan_control(true).is_ok()
    }

    pub fn plan_mode_active(&self) -> bool {
        self.supports_plan_mode() && self.current_mode() == Some("plan")
    }

    pub fn plan_control(&self, active: bool) -> Result<PlanControl, PlanControlError> {
        // Claude and Kimi carry their execution mode on the same selector as
        // Plan, so leaving Plan is the worker's to decide: it restores the
        // target policy's mode (or the harness default when the policy sets
        // none) rather than a mode named here.
        if matches!(
            self.harness_kind,
            Some(HarnessKind::Claude | HarnessKind::Kimi | HarnessKind::Antigravity)
        ) && !active
        {
            return self
                .supports_plan_mode()
                .then_some(PlanControl::RestoreExecutionMode)
                .ok_or(PlanControlError::Incompatible);
        }
        let value = if active { "plan" } else { "default" };
        match self.harness_kind {
            // muse-acp 0.10 runs Plan read-only, and leaving it keeps the
            // separate `approval_mode`; see `forwards_plan_command`.
            Some(HarnessKind::Muse) => self
                .exact_config_has_plan_pair("mode")
                .then(|| PlanControl::SetConfig {
                    key: "mode".into(),
                    value: value.into(),
                })
                .ok_or(PlanControlError::Incompatible),
            // OpenCode and dsh-acp advertise their modes as a
            // `mode` select whose normal value is not `default`, so Hel's
            // plan toggle maps onto that value instead.
            Some(HarnessKind::OpenCode | HarnessKind::Dsh) => {
                let execution = self.execution_mode_id();
                self.exact_config_has_pair("mode", execution)
                    .then(|| PlanControl::SetConfig {
                        key: "mode".into(),
                        value: if active { "plan" } else { execution }.into(),
                    })
                    .ok_or(PlanControlError::Incompatible)
            }
            Some(HarnessKind::Codex) => self
                .exact_config_has_plan_pair("collaboration_mode")
                .then(|| PlanControl::SetConfig {
                    key: "collaboration_mode".into(),
                    value: value.into(),
                })
                .ok_or(PlanControlError::CodexIncompatible),
            Some(HarnessKind::Claude | HarnessKind::Kimi | HarnessKind::Antigravity) => {
                if self.exact_config_has_plan_pair("mode") {
                    Ok(PlanControl::SetConfig {
                        key: "mode".into(),
                        value: value.into(),
                    })
                } else if self.advertised_plan_modes() {
                    Ok(PlanControl::SetSessionMode {
                        mode_id: value.into(),
                    })
                } else {
                    Err(PlanControlError::Incompatible)
                }
            }
            Some(harness @ HarnessKind::Grok)
                if grok::permits_unadvertised_plan_mode(harness, value) =>
            {
                Ok(PlanControl::SetSessionMode {
                    mode_id: value.into(),
                })
            }
            Some(HarnessKind::Grok) => Err(PlanControlError::GrokIncompatible),
            Some(HarnessKind::Mcode | HarnessKind::MuseNative) => {
                Err(PlanControlError::Incompatible)
            }
            None => {
                if self.config_has_plan_pair("mode") {
                    Ok(PlanControl::SetConfig {
                        key: "mode".into(),
                        value: value.into(),
                    })
                } else if self.advertised_plan_modes() {
                    Ok(PlanControl::SetSessionMode {
                        mode_id: value.into(),
                    })
                } else {
                    Err(PlanControlError::Incompatible)
                }
            }
        }
    }

    fn sync_plan_mode(&mut self) {
        if self.plan_mode_change_pending {
            return;
        }
        if let Some(value) = config_current_value(&self.config_options, self.mode_config_key()) {
            self.current_mode = Some(value);
        } else if self.harness_kind != Some(HarnessKind::Codex) {
            self.current_mode = self
                .session_modes
                .as_ref()
                .map(|modes| modes.current_mode_id.to_string());
        }
    }

    fn mode_config_key(&self) -> &'static str {
        match self.harness_kind {
            Some(HarnessKind::Codex) => "collaboration_mode",
            _ => "mode",
        }
    }

    fn advertised_plan_modes(&self) -> bool {
        self.session_modes.as_ref().is_some_and(|modes| {
            ["plan", "default"].into_iter().all(|desired| {
                modes
                    .available_modes
                    .iter()
                    .any(|mode| mode.id.to_string() == desired)
            })
        })
    }

    fn config_has_plan_pair(&self, key: &str) -> bool {
        find_session_config_option(&self.config_options, key).is_some_and(|option| {
            select_contains(&option.kind, "plan") && select_contains(&option.kind, "default")
        })
    }

    fn exact_config_has_plan_pair(&self, key: &str) -> bool {
        self.exact_config_has_pair(key, "default")
    }

    fn exact_config_has_pair(&self, key: &str, other: &str) -> bool {
        self.config_options.iter().any(|option| {
            option.id.to_string() == key
                && select_contains(&option.kind, "plan")
                && select_contains(&option.kind, other)
        })
    }
}

pub fn config_current_value(options: &[SessionConfigOption], key: &str) -> Option<String> {
    let option = find_session_config_option(options, key)?;
    let SessionConfigKind::Select(select) = &option.kind else {
        return None;
    };
    Some(select.current_value.to_string())
}

#[cfg(test)]
mod tests {
    use agent_client_protocol::v1::schema::{
        SessionConfigId, SessionConfigSelect, SessionConfigSelectOption,
        SessionConfigSelectOptions, SessionConfigValueId, SessionMode, SessionModeState,
    };

    use super::*;

    fn mode_option(key: &str, current: &str) -> SessionConfigOption {
        SessionConfigOption::new(
            SessionConfigId::new(key),
            "Mode",
            SessionConfigKind::Select(SessionConfigSelect::new(
                SessionConfigValueId::new(current),
                SessionConfigSelectOptions::Ungrouped(vec![
                    SessionConfigSelectOption::new("default", "Default"),
                    SessionConfigSelectOption::new("plan", "Plan"),
                    SessionConfigSelectOption::new("bypassPermissions", "Bypass permissions"),
                ]),
            )),
        )
    }

    #[test]
    fn native_muse_forwards_its_plan_skill_without_a_plan_mode() {
        let mut surface = AcpSessionSurface::default();
        surface.set_harness_kind(HarnessKind::MuseNative);
        surface.set_agent_commands(vec![AvailableCommand::new("plan", "Plan")]);
        assert!(surface.forwards_plan_command());
        assert!(!surface.supports_plan_mode());
        assert!(matches!(
            surface.plan_control(true),
            Err(PlanControlError::Incompatible)
        ));
    }

    #[test]
    fn config_churn_does_not_revert_an_in_flight_plan_change() {
        let mut surface = AcpSessionSurface::default();
        surface.set_harness_kind(HarnessKind::Claude);
        surface.set_config_options(&[mode_option("mode", "default")]);
        surface.begin_plan_mode_change(true);

        let mut churned = mode_option("mode", "default");
        churned.description = Some("metadata changed".into());
        surface.set_config_options(&[churned]);

        assert_eq!(surface.current_mode(), Some("plan"));
        surface.finish_plan_mode_change(true);
        assert_eq!(surface.current_mode(), Some("plan"));
    }

    // Hard-won: f8bb425: a late Claude mode update reverted the user-confirmed Plan selector to permission mode.
    #[test]
    fn claude_mode_update_does_not_revert_plan_config_to_permission_mode() {
        let mut surface = AcpSessionSurface::default();
        surface.set_harness_kind(HarnessKind::Claude);
        surface.set_config_options(&[mode_option("mode", "bypassPermissions")]);
        surface.set_session_modes(Some(SessionModeState::new(
            "bypassPermissions",
            vec![
                SessionMode::new("default", "Default"),
                SessionMode::new("plan", "Plan"),
                SessionMode::new("bypassPermissions", "Bypass permissions"),
            ],
        )));

        surface.begin_plan_mode_change(true);
        surface.set_config_options(&[mode_option("mode", "plan")]);
        surface.finish_plan_mode_change(true);

        // A delayed mode notification must not override the selector state.
        surface.apply_current_mode_update("bypassPermissions".into());

        assert_eq!(surface.current_mode(), Some("plan"));
        assert!(surface.plan_mode_active());
    }

    #[test]
    fn claude_mode_update_remains_authoritative_without_a_config_selector() {
        let mut surface = AcpSessionSurface::default();
        surface.set_harness_kind(HarnessKind::Claude);
        surface.set_session_modes(Some(SessionModeState::new(
            "bypassPermissions",
            vec![
                SessionMode::new("default", "Default"),
                SessionMode::new("plan", "Plan"),
                SessionMode::new("bypassPermissions", "Bypass permissions"),
            ],
        )));

        surface.apply_current_mode_update("plan".into());

        assert_eq!(surface.current_mode(), Some("plan"));
    }

    // Hard-won: 60145fd: leaving Claude Plan mode discarded the prior worker policy and confirmed user mode.
    #[test]
    fn claude_plan_exit_restores_worker_policy_and_keeps_the_confirmed_mode() {
        for restored in ["auto", "bypassPermissions"] {
            let mut surface = AcpSessionSurface::default();
            surface.set_harness_kind(HarnessKind::Claude);
            surface.set_config_options(&[mode_option("mode", "plan")]);
            assert_eq!(
                surface.plan_control(false),
                Ok(PlanControl::RestoreExecutionMode)
            );
            surface.begin_plan_mode_change(false);
            surface.set_config_options(&[mode_option("mode", restored)]);
            surface.finish_plan_mode_change(false);
            assert_eq!(surface.current_mode(), Some(restored));
            assert!(!surface.plan_mode_active());
        }
    }

    #[test]
    fn codex_uses_one_mode_key_for_snapshots_options_and_projection() {
        let mut surface = AcpSessionSurface::from_configuration(&BTreeMap::from([
            ("mode".into(), Value::String("default".into())),
            ("collaboration_mode".into(), Value::String("plan".into())),
        ]));
        surface.set_harness_kind(HarnessKind::Codex);
        assert_eq!(surface.current_mode(), Some("plan"));

        surface.set_config_options(&[mode_option("collaboration_mode", "default")]);
        assert_eq!(surface.current_mode(), Some("default"));
        surface.apply_projected_configuration(&BTreeMap::from([(
            "collaboration_mode".into(),
            Value::String("plan".into()),
        )]));
        assert_eq!(surface.current_mode(), Some("plan"));
    }

    /// Leaving Plan selects the normal mode each harness's `mode` select
    /// offers: OpenCode's `build` and dsh-acp's `agent`.
    #[test]
    fn plan_exit_selects_each_harness_own_normal_mode() {
        for (harness, normal) in [
            (HarnessKind::OpenCode, "build"),
            (HarnessKind::Dsh, "agent"),
        ] {
            let mut surface = AcpSessionSurface::default();
            surface.set_harness_kind(harness);
            surface.set_config_options(&[SessionConfigOption::new(
                SessionConfigId::new("mode"),
                "Mode",
                SessionConfigKind::Select(SessionConfigSelect::new(
                    SessionConfigValueId::new(normal),
                    SessionConfigSelectOptions::Ungrouped(vec![
                        SessionConfigSelectOption::new(normal, "Normal"),
                        SessionConfigSelectOption::new("plan", "Plan"),
                    ]),
                )),
            )]);

            for (active, value) in [(true, "plan"), (false, normal)] {
                assert_eq!(
                    surface.plan_control(active),
                    Ok(PlanControl::SetConfig {
                        key: "mode".into(),
                        value: value.into(),
                    }),
                    "{harness:?} active={active}"
                );
            }
        }
    }
}
