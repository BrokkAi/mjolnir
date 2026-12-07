//! Read-only publications from the daemon's single capability cache.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};

use crate::acp::SessionConfigChoice;
use crate::config::Config;
use crate::model_catalog;
use crate::subagent::SubagentOptions;
use crate::worker_launch::ProfileConfig;

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "status", content = "value", rename_all = "snake_case")]
pub enum CapabilityState<T> {
    #[default]
    Pending,
    Ready(T),
    Failed(String),
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ProfileCapabilities {
    pub choices: CapabilityState<ProfileConfig>,
    pub efforts: BTreeMap<String, CapabilityState<Vec<SessionConfigChoice>>>,
}

/// Entries are keyed by opaque configured-installation identities. This also
/// lets unsaved drafts share entries without changing the live profile list.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ProfileCapabilitiesSnapshot {
    pub profiles: BTreeMap<String, ProfileCapabilities>,
}

/// The profile edit that withdrew a configured model or effort.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ProfileChangeKind {
    Disabled,
    Removed,
    Restricted,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct OrphanedModelUse {
    pub profiles: Vec<(String, ProfileChangeKind)>,
    pub section: &'static str,
    pub model: String,
    pub effort: Option<String>,
}

impl OrphanedModelUse {
    fn selection(&self) -> String {
        match &self.effort {
            Some(effort) => format!("\"{}\" (effort \"{effort}\")", self.model),
            None => format!("\"{}\"", self.model),
        }
    }
}

/// Explain which profile edits must be accompanied by model selection edits.
pub fn format_orphaned_model_uses_refusal(orphaned: &[OrphanedModelUse]) -> String {
    let mut profiles = BTreeMap::new();
    for use_ in orphaned {
        profiles.extend(use_.profiles.iter().cloned());
    }
    let changes = profiles
        .into_iter()
        .map(|(id, kind)| {
            let verb = match kind {
                ProfileChangeKind::Disabled => "disable",
                ProfileChangeKind::Removed => "remove",
                ProfileChangeKind::Restricted => "restrict models on",
            };
            format!("{verb} profile \"{id}\"")
        })
        .collect::<Vec<_>>()
        .join(" and ");
    let uses = orphaned
        .iter()
        .map(|use_| {
            let unavailable = if use_.effort.is_some() {
                "that effort"
            } else {
                "it"
            };
            format!(
                "model {} is still used by {} and no other enabled profile offers {unavailable}",
                use_.selection(),
                use_.section
            )
        })
        .collect::<Vec<_>>()
        .join("; ");
    let remedy = if orphaned.len() == 1 && orphaned[0].effort.is_none() {
        "Remove it there or keep a profile offering it enabled."
    } else {
        "Update these selections or keep profiles offering them enabled."
    };
    format!("Cannot {changes}: {uses}. {remedy}")
}

/// Short, actionable warning while a Settings draft is still being edited.
pub fn format_orphaned_model_uses_notice(orphaned: &[OrphanedModelUse]) -> Option<String> {
    if orphaned.is_empty() {
        return None;
    }
    let uses = orphaned
        .iter()
        .map(|use_| format!("{} from {}", use_.selection(), use_.section))
        .collect::<Vec<_>>()
        .join("; ");
    Some(format!("Remove {uses} before saving."))
}

fn offer_broadened(before: &crate::config::ModelOffer, after: &crate::config::ModelOffer) -> bool {
    (!before.models.is_empty()
        && (after.models.is_empty()
            || after
                .models
                .iter()
                .any(|model| !before.models.contains(model))))
        || before
            .excluded_scopes
            .iter()
            .any(|scope| !after.excluded_scopes.contains(scope))
}

impl ProfileCapabilitiesSnapshot {
    /// Prove that a profile edit withdraws a configured selection. Unknown
    /// discovery never proves absence, and unrelated edits never run this check.
    pub fn orphaned_model_uses(&self, before: &Config, after: &Config) -> Vec<OrphanedModelUse> {
        let mut changed = before
            .enabled_profiles()
            .filter_map(|(id, profile)| {
                let kind = match after.profiles.get(id) {
                    None => ProfileChangeKind::Removed,
                    Some(next) if !next.enabled => ProfileChangeKind::Disabled,
                    Some(next) if next.model_offer() != profile.model_offer() => {
                        ProfileChangeKind::Restricted
                    }
                    _ => return None,
                };
                Some((id, profile, kind))
            })
            .collect::<Vec<_>>();
        if changed.is_empty() {
            return Vec::new();
        }
        changed.sort_by(|a, b| a.0.cmp(b.0));
        // Offers can change without changing the discovery key. Apply the
        // draft's offer to ready entries, retaining efforts by launch value.
        let remaining = after
            .enabled_profiles()
            .map(|(id, profile)| {
                if let Some(previous) = before.enabled_profile(id)
                    && offer_broadened(&previous.model_offer(), &profile.model_offer())
                {
                    // Cached discovery was filtered by the previous offer.
                    return None;
                }
                let mut entry = self
                    .profiles
                    .get(&profile.capabilities_key(id))
                    .cloned()
                    .or_else(|| {
                        let previous = before.enabled_profile(id)?;
                        (previous.models != profile.models)
                            .then(|| self.profiles.get(&previous.capabilities_key(id)).cloned())
                            .flatten()
                    })?;
                if let CapabilityState::Ready(choices) = entry.choices {
                    entry.choices =
                        CapabilityState::Ready(choices.restricted_to(&profile.model_offer()));
                }
                Some(entry)
            })
            .collect::<Vec<_>>();
        let pending = remaining.iter().any(|entry| {
            matches!(
                entry,
                None | Some(ProfileCapabilities {
                    choices: CapabilityState::Pending,
                    ..
                })
            )
        });
        let ready = remaining
            .iter()
            .filter_map(|entry| {
                let entry = entry.as_ref()?;
                match &entry.choices {
                    CapabilityState::Ready(choices) => Some((choices, &entry.efforts)),
                    _ => None,
                }
            })
            .collect::<Vec<_>>();
        let before_models = before
            .enabled_profiles()
            .filter_map(|(id, profile)| {
                match &self.profiles.get(&profile.capabilities_key(id))?.choices {
                    CapabilityState::Ready(choices) => Some(
                        choices
                            .clone()
                            .restricted_to(&profile.model_offer())
                            .models
                            .into_iter(),
                    ),
                    _ => None,
                }
            })
            .flatten()
            .collect::<Vec<_>>();
        let after_models = ready
            .iter()
            .flat_map(|(choices, _)| choices.models.iter().cloned())
            .collect::<Vec<_>>();
        let mut uses = Vec::new();
        for (section, choices) in [
            ("Sub-agents › Primary", &after.subagents.primary),
            (
                "Sub-agents › Straightforward",
                &after.subagents.straightforward,
            ),
            ("Sub-agents › Subtle", &after.subagents.subtle),
            ("Sub-agents › Oracle", &after.subagents.oracle),
            ("Code Review › Reviewers", &after.review.reviewers),
        ] {
            uses.extend(choices.iter().cloned().map(|choice| (section, choice)));
        }
        if let Some(choice) = after
            .review
            .brief_writer
            .as_ref()
            .and_then(crate::config::BriefWriterConfig::choice)
        {
            uses.push(("Code Review › Brief writer", choice));
        }
        let mut orphaned = Vec::new();
        for (section, choice) in uses {
            if choice.model.trim().is_empty() {
                continue;
            }
            let after_identity = model_catalog::model_id(&after_models, &choice.model);
            let matching = ready
                .iter()
                .filter_map(|(choices, efforts)| {
                    model_catalog::offer(&choices.models, &after_identity, &choice.model)
                        .map(|offer| (offer, efforts))
                })
                .collect::<Vec<_>>();
            let effort = if matching.is_empty() {
                None
            } else {
                let Some(req) = choice
                    .effort
                    .as_ref()
                    .filter(|req| req.as_str() != "adaptive")
                else {
                    continue;
                };
                if matching.iter().any(|(offer, efforts)| {
                    !matches!(efforts.get(&offer.value), Some(CapabilityState::Ready(values)) if !values.iter().any(|value| &value.value == req))
                }) {
                    continue;
                }
                Some(req.clone())
            };
            if pending {
                continue;
            }
            let before_identity = model_catalog::model_id(&before_models, &choice.model);
            let profiles = changed.iter().filter_map(|(id, profile, kind)| {
                let entry = self.profiles.get(&profile.capabilities_key(id))?;
                let CapabilityState::Ready(choices) = &entry.choices else { return None; };
                let before_choices = choices.clone().restricted_to(&profile.model_offer());
                let offer = model_catalog::offer(&before_choices.models, &before_identity, &choice.model)?;
                if let Some(req) = &effort
                    && !matches!(entry.efforts.get(&offer.value), Some(CapabilityState::Ready(values)) if values.iter().any(|value| &value.value == req)) {
                    return None;
                }
                if *kind == ProfileChangeKind::Restricted {
                    let restricted = choices.clone().restricted_to(&after.profiles[*id].model_offer());
                    // Allow-lists remove models, not individual efforts.
                    if model_catalog::offer(&restricted.models, &after_identity, &choice.model).is_some() {
                        return None;
                    }
                }
                Some(((*id).to_owned(), *kind))
            }).collect::<Vec<_>>();
            if profiles.is_empty() {
                continue;
            }
            let use_ = OrphanedModelUse {
                profiles,
                section,
                model: choice.model,
                effort,
            };
            if !orphaned.iter().any(|previous: &OrphanedModelUse| {
                previous.section == use_.section
                    && previous.model == use_.model
                    && previous.effort == use_.effort
            }) {
                orphaned.push(use_);
            }
        }
        orphaned
    }

    /// Completed profiles contribute choices while pending profiles remain
    /// unknown. None means no profile has completed discovery yet.
    pub fn options(&self, config: &Config, model: Option<&str>) -> Option<SubagentOptions> {
        let identity = model.map(|model| self.model_id(config, model));
        let mut options = SubagentOptions::default();
        let mut completed = false;
        for (id, profile) in config.enabled_profiles() {
            let Some(entry) = self.profiles.get(&profile.capabilities_key(id)) else {
                options.unavailable.push(format!("{id}: discovery pending"));
                continue;
            };
            match &entry.choices {
                CapabilityState::Pending => {
                    options.unavailable.push(format!("{id}: discovery pending"))
                }
                CapabilityState::Failed(error) => {
                    completed = true;
                    options.unavailable.push(format!("{id}: {error}"))
                }
                CapabilityState::Ready(choices) => {
                    completed = true;
                    options.models.extend(choices.models.iter().cloned());
                    if let Some(offer) = identity.as_deref().and_then(|identity| {
                        model_catalog::offer(&choices.models, identity, model.unwrap_or(identity))
                    }) {
                        match entry.efforts.get(&offer.value) {
                            None | Some(CapabilityState::Pending) => options
                                .unavailable
                                .push(format!("{id}: effort discovery pending")),
                            Some(CapabilityState::Ready(efforts)) => {
                                merge_efforts(&mut options.efforts, efforts)
                            }
                            Some(CapabilityState::Failed(error)) => {
                                options.unavailable.push(format!("{id}: {error}"))
                            }
                        }
                    }
                }
            }
        }
        options.models = model_catalog::merged_choices(options.models);
        completed.then_some(options)
    }

    /// The models completed enabled profiles offer, one offer per value, with
    /// `usage_priced` saying which profiles are billed per use.
    pub fn model_offers(
        &self,
        config: &Config,
        usage_priced: impl Fn(&str) -> bool,
    ) -> Vec<crate::review::autoconfigure::ModelOffer> {
        let ready = config
            .enabled_profiles()
            .filter_map(|(id, profile)| {
                match &self.profiles.get(&profile.capabilities_key(id))?.choices {
                    CapabilityState::Ready(choices) => {
                        Some((choices.models.as_slice(), usage_priced(id)))
                    }
                    _ => None,
                }
            })
            .collect::<Vec<_>>();
        crate::review::autoconfigure::model_offers(ready)
    }

    /// Why `model`'s efforts are not fully known: a profile that has not
    /// finished discovery (it may offer the model), or one that offers the
    /// model whose effort discovery is pending or failed. A profile whose own
    /// discovery failed is not listed: nothing shows that it offers the model.
    pub fn effort_blockers(&self, config: &Config, model: &str) -> Vec<String> {
        let identity = self.model_id(config, model);
        let mut blockers = Vec::new();
        for (id, profile) in config.enabled_profiles() {
            let Some(entry) = self.profiles.get(&profile.capabilities_key(id)) else {
                blockers.push(format!("{id}: discovery pending"));
                continue;
            };
            match &entry.choices {
                CapabilityState::Pending => blockers.push(format!("{id}: discovery pending")),
                CapabilityState::Failed(_) => {}
                CapabilityState::Ready(choices) => {
                    if let Some(offer) = model_catalog::offer(&choices.models, &identity, model) {
                        match entry.efforts.get(&offer.value) {
                            None | Some(CapabilityState::Pending) => {
                                blockers.push(format!("{id}: effort discovery pending"))
                            }
                            Some(CapabilityState::Ready(_)) => {}
                            Some(CapabilityState::Failed(error)) => {
                                blockers.push(format!("{id}: {error}"))
                            }
                        }
                    }
                }
            }
        }
        blockers
    }

    /// Resolve once over the ready enabled profiles in this publication.
    pub fn model_id(&self, config: &Config, wanted: &str) -> String {
        let models = config
            .enabled_profiles()
            .filter_map(|(id, profile)| {
                match &self.profiles.get(&profile.capabilities_key(id))?.choices {
                    CapabilityState::Ready(choices) => Some(choices.models.iter().cloned()),
                    _ => None,
                }
            })
            .flatten()
            .collect::<Vec<_>>();
        model_catalog::model_id(&models, wanted)
    }

    /// Limit a public projection to saved enabled profiles. Draft identities
    /// are controller-private; environment sources are never published.
    pub fn for_config(&self, config: &Config) -> Self {
        Self {
            profiles: config
                .enabled_profiles()
                .filter_map(|(id, profile)| {
                    let key = profile.capabilities_key(id);
                    self.profiles.get(&key).cloned().map(|entry| (key, entry))
                })
                .collect(),
        }
    }

    /// Whether every enabled profile in `config` has ready model choices and
    /// every model `config` selects on it has ready effort choices.
    pub fn covers(&self, config: &Config) -> bool {
        config.enabled_profiles().all(|(id, profile)| {
            let Some(entry) = self.profiles.get(&profile.capabilities_key(id)) else {
                return false;
            };
            let CapabilityState::Ready(choices) = &entry.choices else {
                return false;
            };
            config.selected_models(id).into_iter().all(|wanted| {
                let Some(offer) = model_catalog::resolve(&choices.models, &wanted) else {
                    return true;
                };
                matches!(
                    entry.efforts.get(&offer.value),
                    Some(CapabilityState::Ready(_))
                )
            })
        })
    }
}

fn merge_efforts(into: &mut Vec<SessionConfigChoice>, choices: &[SessionConfigChoice]) {
    for choice in choices {
        if !into.iter().any(|existing| existing.value == choice.value) {
            into.push(choice.clone());
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::{HarnessKind, HarnessProfile};

    fn model_choice(value: &str) -> SessionConfigChoice {
        SessionConfigChoice {
            value: value.into(),
            name: value.into(),
            description: None,
        }
    }

    fn orphan_fixture() -> (Config, ProfileCapabilitiesSnapshot) {
        let mut config = Config::default();
        config.profiles.clear();
        config.profiles.insert(
            "grok1".into(),
            HarnessProfile::new(HarnessKind::Grok, "/profiles/grok1"),
        );
        config.subagents.straightforward = vec![crate::config::SubagentChoice {
            model: "grok-4.7".into(),
            effort: None,
        }];
        let entry = ProfileCapabilities {
            choices: CapabilityState::Ready(ProfileConfig {
                model: None,
                models: vec![model_choice("grok-4.7"), model_choice("other")],
                efforts: vec![],
                observed_at: 0,
            }),
            efforts: BTreeMap::from([(
                "grok-4.7".into(),
                CapabilityState::Ready(vec![model_choice("xhigh")]),
            )]),
        };
        let snapshot = ProfileCapabilitiesSnapshot {
            profiles: BTreeMap::from([(config.profiles["grok1"].capabilities_key("grok1"), entry)]),
        };
        (config, snapshot)
    }

    #[test]
    fn profile_edits_only_refuse_known_losses_still_selected_in_the_draft() {
        let (before, mut snapshot) = orphan_fixture();
        let mut after = before.clone();
        after.profiles.get_mut("grok1").unwrap().enabled = false;
        let lost = snapshot.orphaned_model_uses(&before, &after);
        assert_eq!(
            lost,
            vec![OrphanedModelUse {
                profiles: vec![("grok1".into(), ProfileChangeKind::Disabled)],
                section: "Sub-agents › Straightforward",
                model: "grok-4.7".into(),
                effort: None,
            }]
        );
        assert_eq!(
            format_orphaned_model_uses_refusal(&lost),
            "Cannot disable profile \"grok1\": model \"grok-4.7\" is still used by Sub-agents › Straightforward and no other enabled profile offers it. Remove it there or keep a profile offering it enabled."
        );
        after.subagents.straightforward.clear();
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
        after.subagents = before.subagents.clone();
        let other = HarnessProfile::new(HarnessKind::Grok, "/profiles/other");
        let key = other.capabilities_key("other");
        after.profiles.insert("other".into(), other);
        let original_entry =
            snapshot.profiles[&before.profiles["grok1"].capabilities_key("grok1")].clone();
        for state in [CapabilityState::Pending, original_entry.choices.clone()] {
            snapshot.profiles.insert(
                key.clone(),
                ProfileCapabilities {
                    choices: state,
                    ..original_entry.clone()
                },
            );
            assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
        }
        snapshot.profiles.remove(&key);
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
        snapshot.profiles.insert(
            key,
            ProfileCapabilities {
                choices: CapabilityState::Failed("offline".into()),
                ..Default::default()
            },
        );
        assert_eq!(snapshot.orphaned_model_uses(&before, &after), lost);
        let mut stale = before.clone();
        stale.subagents.straightforward[0].model = "stale".into();
        assert!(snapshot.orphaned_model_uses(&before, &stale).is_empty());
        stale.profiles.get_mut("grok1").unwrap().enabled = false;
        assert!(snapshot.orphaned_model_uses(&before, &stale).is_empty());
    }

    #[test]
    fn removed_profiles_cover_every_model_selection_section_and_deduplicate() {
        let (mut before, snapshot) = orphan_fixture();
        let choice = before.subagents.straightforward[0].clone();
        before.subagents.primary = vec![choice.clone()];
        before.subagents.subtle = vec![choice.clone()];
        before.subagents.oracle = vec![choice.clone()];
        before.review.reviewers = vec![choice.clone(), choice.clone()];
        before.review.brief_writer = Some(crate::config::BriefWriterConfig {
            mcp_servers: Default::default(),
            enabled: true,
            model: choice.model,
            effort: None,
        });
        let mut after = before.clone();
        after.profiles.clear();
        let lost = snapshot.orphaned_model_uses(&before, &after);
        assert_eq!(
            lost.iter().map(|use_| use_.section).collect::<Vec<_>>(),
            [
                "Sub-agents › Primary",
                "Sub-agents › Straightforward",
                "Sub-agents › Subtle",
                "Sub-agents › Oracle",
                "Code Review › Reviewers",
                "Code Review › Brief writer",
            ]
        );
        assert!(
            lost.iter()
                .all(|use_| use_.profiles == [("grok1".into(), ProfileChangeKind::Removed)])
        );
        assert!(format_orphaned_model_uses_refusal(&lost).starts_with("Cannot remove profile"));
    }

    #[test]
    fn unsaved_allow_list_restrictions_reuse_discovery_and_preserve_efforts() {
        let (before, snapshot) = orphan_fixture();
        let mut after = before.clone();
        after.profiles.get_mut("grok1").unwrap().models = vec!["other".into()];
        let lost = snapshot.orphaned_model_uses(&before, &after);
        assert_eq!(
            lost[0].profiles,
            [("grok1".into(), ProfileChangeKind::Restricted)]
        );
        after.profiles.get_mut("grok1").unwrap().models = vec!["grok-4.7".into()];
        after.subagents.straightforward[0].effort = Some("xhigh".into());
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
    }

    #[test]
    fn broadening_another_profiles_allow_list_in_same_edit_is_not_refused() {
        let (mut before, mut snapshot) = orphan_fixture();
        let mut other = HarnessProfile::new(HarnessKind::Grok, "/profiles/grok2");
        other.models = vec!["other".into()];
        snapshot.profiles.insert(
            other.capabilities_key("grok2"),
            ProfileCapabilities {
                choices: CapabilityState::Ready(ProfileConfig {
                    model: None,
                    models: vec![model_choice("other")],
                    efforts: vec![],
                    observed_at: 0,
                }),
                ..Default::default()
            },
        );
        before.profiles.insert("grok2".into(), other);
        for models in [vec!["other".into(), "grok-4.7".into()], vec![]] {
            let mut after = before.clone();
            after.profiles.get_mut("grok1").unwrap().enabled = false;
            after.profiles.get_mut("grok2").unwrap().models = models;
            assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
        }

        let mut antigravity =
            HarnessProfile::new(HarnessKind::Antigravity, "/profiles/antigravity");
        antigravity.third_party_models = false;
        snapshot.profiles.insert(
            antigravity.capabilities_key("antigravity"),
            ProfileCapabilities {
                choices: CapabilityState::Ready(ProfileConfig {
                    model: None,
                    models: vec![model_choice("gemini-4-carbon")],
                    efforts: vec![],
                    observed_at: 0,
                }),
                ..Default::default()
            },
        );
        before.profiles.remove("grok2");
        before.profiles.insert("antigravity".into(), antigravity);
        before.subagents.straightforward[0].model = "claude-sonnet-5-5".into();
        let key = before.profiles["grok1"].capabilities_key("grok1");
        if let CapabilityState::Ready(choices) =
            &mut snapshot.profiles.get_mut(&key).unwrap().choices
        {
            choices.models = vec![model_choice("claude-sonnet-5-5")];
        }
        let mut after = before.clone();
        after.profiles.get_mut("grok1").unwrap().enabled = false;
        // Without broadening, complete discovery proves the model was lost.
        assert_eq!(snapshot.orphaned_model_uses(&before, &after).len(), 1);
        after
            .profiles
            .get_mut("antigravity")
            .unwrap()
            .third_party_models = true;
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
    }

    #[test]
    fn disabled_newer_alias_provider_allows_moving_alias_but_refuses_explicit_version_pin() {
        let mut before = Config::default();
        before.profiles.clear();
        let mut snapshot = ProfileCapabilitiesSnapshot::default();
        for (id, name) in [("claude-new", "Sonnet 5.5"), ("claude-old", "Sonnet 5")] {
            let profile = HarnessProfile::new(HarnessKind::Claude, format!("/profiles/{id}"));
            snapshot.profiles.insert(
                profile.capabilities_key(id),
                ProfileCapabilities {
                    choices: CapabilityState::Ready(ProfileConfig {
                        model: None,
                        models: vec![SessionConfigChoice {
                            value: "sonnet".into(),
                            name: name.into(),
                            description: None,
                        }],
                        efforts: vec![],
                        observed_at: 0,
                    }),
                    ..Default::default()
                },
            );
            before.profiles.insert(id.into(), profile);
        }
        for (model, orphaned) in [("sonnet", false), ("claude-sonnet-5-5", true)] {
            before.subagents.straightforward = vec![crate::config::SubagentChoice {
                model: model.into(),
                effort: None,
            }];
            let mut after = before.clone();
            after.profiles.get_mut("claude-new").unwrap().enabled = false;
            let lost = snapshot.orphaned_model_uses(&before, &after);
            assert_eq!(!lost.is_empty(), orphaned, "{model}");
            if orphaned {
                assert_eq!(lost[0].model, model);
                assert_eq!(
                    lost[0].profiles,
                    [("claude-new".into(), ProfileChangeKind::Disabled)]
                );
            }
        }
    }

    #[test]
    fn effort_loss_requires_known_previous_support_and_complete_remaining_discovery() {
        let (mut before, mut snapshot) = orphan_fixture();
        before.subagents.straightforward[0].effort = Some("xhigh".into());
        let other = HarnessProfile::new(HarnessKind::Grok, "/profiles/other");
        let key = other.capabilities_key("other");
        before.profiles.insert("other".into(), other);
        let mut entry =
            snapshot.profiles[&before.profiles["grok1"].capabilities_key("grok1")].clone();
        entry.efforts.insert(
            "grok-4.7".into(),
            CapabilityState::Ready(vec![model_choice("high")]),
        );
        snapshot.profiles.insert(key.clone(), entry);
        let mut after = before.clone();
        after.profiles.get_mut("grok1").unwrap().enabled = false;
        let lost = snapshot.orphaned_model_uses(&before, &after);
        assert_eq!(lost[0].effort.as_deref(), Some("xhigh"));
        assert_eq!(
            format_orphaned_model_uses_notice(&lost).as_deref(),
            Some(
                "Remove \"grok-4.7\" (effort \"xhigh\") from Sub-agents › Straightforward before saving."
            )
        );
        for state in [
            CapabilityState::Pending,
            CapabilityState::Failed("offline".into()),
        ] {
            snapshot
                .profiles
                .get_mut(&key)
                .unwrap()
                .efforts
                .insert("grok-4.7".into(), state);
            assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
        }
        snapshot.profiles.get_mut(&key).unwrap().efforts.clear();
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
        after.subagents.straightforward[0].effort = Some("adaptive".into());
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
    }

    #[test]
    fn combined_profile_changes_are_attributed_in_profile_id_order() {
        let (mut before, mut snapshot) = orphan_fixture();
        let profile = before.profiles["grok1"].clone();
        let entry = snapshot.profiles[&profile.capabilities_key("grok1")].clone();
        before.profiles.insert("another".into(), profile.clone());
        snapshot
            .profiles
            .insert(profile.capabilities_key("another"), entry);
        let mut after = before.clone();
        after.profiles.get_mut("grok1").unwrap().enabled = false;
        after.profiles.get_mut("another").unwrap().models = vec!["other".into()];
        let lost = snapshot.orphaned_model_uses(&before, &after);
        assert_eq!(lost.len(), 1);
        assert_eq!(
            lost[0].profiles,
            [
                ("another".into(), ProfileChangeKind::Restricted),
                ("grok1".into(), ProfileChangeKind::Disabled),
            ]
        );
        assert!(format_orphaned_model_uses_refusal(&lost).starts_with(
            "Cannot restrict models on profile \"another\" and disable profile \"grok1\":"
        ));
    }

    #[test]
    fn remaining_alias_provider_keeps_a_configured_model_available() {
        let recorded: BTreeMap<String, Vec<SessionConfigChoice>> = serde_json::from_str(
            include_str!("../tests/fixtures/claude-antigravity-models.json"),
        )
        .unwrap();
        let mut before = Config::default();
        before.profiles.clear();
        let mut snapshot = ProfileCapabilitiesSnapshot::default();
        for (id, kind) in [
            ("claude", HarnessKind::Claude),
            ("antigravity", HarnessKind::Antigravity),
        ] {
            let profile = HarnessProfile::new(kind, format!("/profiles/{id}"));
            snapshot.profiles.insert(
                profile.capabilities_key(id),
                ProfileCapabilities {
                    choices: CapabilityState::Ready(ProfileConfig {
                        model: None,
                        models: recorded[id].clone(),
                        efforts: vec![],
                        observed_at: 0,
                    }),
                    efforts: BTreeMap::new(),
                },
            );
            before.profiles.insert(id.into(), profile);
        }
        before.subagents.straightforward = vec![crate::config::SubagentChoice {
            model: "sonnet".into(),
            effort: None,
        }];
        let mut after = before.clone();
        after.profiles.remove("claude");
        assert!(snapshot.orphaned_model_uses(&before, &after).is_empty());
    }

    // Hard-won: #1534: settings ignored equivalent harness IDs when collecting efforts.
    #[test]
    fn alias_efforts_use_profile_launch_keys_and_exclude_stale_versions() {
        let recorded: BTreeMap<String, Vec<SessionConfigChoice>> = serde_json::from_str(
            include_str!("../tests/fixtures/claude-antigravity-models.json"),
        )
        .unwrap();
        let mut config = Config::default();
        let mut snapshot = ProfileCapabilitiesSnapshot::default();
        for (id, kind, mut models, launch, state) in [
            (
                "claude",
                HarnessKind::Claude,
                recorded["claude"].clone(),
                "sonnet",
                CapabilityState::Pending,
            ),
            (
                "gemini",
                HarnessKind::Antigravity,
                recorded["antigravity"].clone(),
                "claude-sonnet-5-5",
                CapabilityState::Ready(vec![SessionConfigChoice {
                    value: "high".into(),
                    name: "High".into(),
                    description: None,
                }]),
            ),
            (
                "a-stale",
                HarnessKind::Claude,
                recorded["claude"].clone(),
                "sonnet",
                CapabilityState::Pending,
            ),
        ] {
            if id == "a-stale" {
                models[1].name = "Sonnet 5".into();
            }
            let profile = HarnessProfile::new(kind, format!("/profiles/{id}"));
            snapshot.profiles.insert(
                profile.capabilities_key(id),
                ProfileCapabilities {
                    choices: CapabilityState::Ready(ProfileConfig {
                        model: None,
                        models,
                        efforts: vec![],
                        observed_at: 0,
                    }),
                    efforts: BTreeMap::from([(launch.into(), state)]),
                },
            );
            config.profiles.insert(id.into(), profile);
        }
        assert_eq!(snapshot.model_id(&config, "sonnet"), "claude-sonnet-5-5");
        let options = snapshot.options(&config, Some("sonnet")).unwrap();
        options
            .validate(&crate::config::SubagentChoice {
                model: "sonnet".into(),
                effort: Some("high".into()),
            })
            .unwrap();
        assert_eq!(
            snapshot.effort_blockers(&config, "sonnet"),
            ["claude: effort discovery pending"]
        );
        config.profiles.get_mut("claude").unwrap().enabled = false;
        config.profiles.get_mut("a-stale").unwrap().enabled = false;
        let options = snapshot.options(&config, Some("sonnet")).unwrap();
        options
            .validate(&crate::config::SubagentChoice {
                model: "sonnet".into(),
                effort: Some("high".into()),
            })
            .unwrap();
        // The older alias sorts first; without identity-preserving merging
        // it would hide the newer profile when Gemini is disabled.
        config.profiles.get_mut("claude").unwrap().enabled = true;
        config.profiles.get_mut("a-stale").unwrap().enabled = true;
        config.profiles.get_mut("gemini").unwrap().enabled = false;
        let options = snapshot
            .options(&config, Some("claude-sonnet-5-5"))
            .unwrap();
        options
            .validate(&crate::config::SubagentChoice {
                model: "claude-sonnet-5-5".into(),
                effort: None,
            })
            .unwrap();
        assert_eq!(
            model_catalog::model_id(&options.models, "sonnet"),
            "claude-sonnet-5-5"
        );
    }

    fn fixture() -> (Config, ProfileCapabilitiesSnapshot) {
        let profile = HarnessProfile {
            ..HarnessProfile::new(HarnessKind::Codex, "/profiles/parent")
        };
        let choice = |value: &str| SessionConfigChoice {
            value: value.into(),
            name: value.into(),
            description: None,
        };
        let key = profile.capabilities_key("parent");
        let config = Config {
            profiles: BTreeMap::from([("parent".into(), profile)]),
            ..Default::default()
        };
        let snapshot = ProfileCapabilitiesSnapshot {
            profiles: BTreeMap::from([(
                key,
                ProfileCapabilities {
                    choices: CapabilityState::Ready(ProfileConfig {
                        model: Some("a".into()),
                        models: vec![choice("a"), choice("b")],
                        efforts: vec![],
                        observed_at: 1,
                    }),
                    efforts: BTreeMap::from([
                        ("a".into(), CapabilityState::Ready(vec![])),
                        ("b".into(), CapabilityState::Pending),
                    ]),
                },
            )]),
        };
        (config, snapshot)
    }

    #[test]
    fn defaults_and_eligibility_change_views_without_changing_profile_identity() {
        let (mut config, snapshot) = fixture();
        let original = config.profiles_discovery_key();

        config.subagents.max_concurrent = 99;
        config
            .profiles
            .get_mut("parent")
            .unwrap()
            .context_window_bytes = Some(42);
        assert_eq!(config.profiles_discovery_key(), original);
        assert!(snapshot.options(&config, Some("a")).is_some());
        config.profiles.get_mut("parent").unwrap().home = "/another/home".into();
        assert_ne!(config.profiles_discovery_key(), original);
        assert!(snapshot.options(&config, None).is_none());
    }

    #[test]
    fn completed_profile_remains_usable_while_another_profile_is_pending() {
        let (mut config, snapshot) = fixture();
        let second = config.profiles["parent"].clone();
        config.profiles.insert("other".into(), second);
        let models = snapshot.options(&config, None).unwrap();
        assert!(models.models.iter().any(|choice| choice.value == "a"));
        assert!(
            models
                .unavailable
                .iter()
                .any(|reason| reason.contains("other: discovery pending"))
        );
        let efforts = snapshot.options(&config, Some("a")).unwrap();
        assert!(
            efforts
                .unavailable
                .iter()
                .any(|reason| reason.contains("other: discovery pending"))
        );
    }
}
