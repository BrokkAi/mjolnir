//! Writing a settings draft to the configuration file. Every surface saves
//! through here, so a save means the same thing wherever it was made.
use anyhow::{Context, Result};
use mj_core::config::{Config, JevConfig, SecretResolver, with_secret_resolver};
use mj_core::state::State;
use serde_json::Value;
use std::collections::BTreeSet;

/// Save the edit from `original` to `updated` into the configuration at
/// `path`. Fields the edit left alone keep whatever the file holds now, so
/// another client's change to them survives; a field both changed is
/// refused.
pub fn save_at(
    path: &std::path::Path,
    original: &str,
    updated: &str,
    state: &State,
) -> Result<Config> {
    save_at_with_capabilities(path, original, updated, state, None)
}

/// Save with a capability publication so profile edits cannot orphan configured selections.
pub fn save_at_with_capabilities(
    path: &std::path::Path,
    original: &str,
    updated: &str,
    state: &State,
    capabilities: Option<&mj_core::profile_capabilities::ProfileCapabilitiesSnapshot>,
) -> Result<Config> {
    // Both sides are read through this build's configuration, so a field
    // the editing client predates arrives on both at the same default, and
    // the merge keeps whatever the file holds for it (#1557).
    let original = serde_json::to_value(serde_json::from_str::<Config>(original)?)?;
    let updated_config: Config = serde_json::from_str(updated)?;
    updated_config.validate()?;
    let updated = serde_json::to_value(&updated_config)?;
    // A profile this edit adds or changes must be usable, so Setup reports a
    // missing key while it is open. Any other profile's readiness is not this
    // save's business: refusing over it would block every unrelated setting.
    for (id, profile) in updated_config.enabled_profiles() {
        if original["profiles"][id] != updated["profiles"][id] {
            profile.ensure_ready(id)?;
        }
    }
    Config::update_to(path, |config| {
        // The editor includes implicit local defaults. Treat those same defaults
        // as the merge base when they have not been written to disk yet.
        let defaults = Config::default().with_local_targets();
        // Compare in the stored shape the editor works in, where a runtime
        // names its machine, rather than in the fused in-memory shape.
        let stored_defaults = serde_json::to_value(&defaults)?;
        let mut implicit = Vec::new();
        for (id, target) in defaults.targets {
            if !config.targets.contains_key(&id)
                && original["targets"][&id] == stored_defaults["targets"][&id]
            {
                implicit.push((id.clone(), target.clone()));
                config.targets.insert(id, target);
            }
        }
        let current = serde_json::to_value(&*config)?;
        let merged = merge_edit(Some(&original), Some(&updated), Some(&current), "Setup")?
            .context("setup cannot remove the configuration")?;
        let mut next: Config = serde_json::from_value(merged)?;
        if next.jev != config.jev
            && (next.jev.enabled || next.jev.fastino_key != config.jev.fastino_key)
        {
            match next.jev.fastino_key.as_ref() {
                Some(mj_core::config::EnvironmentValue::Literal(key)) => {
                    JevConfig::validate_fastino_key(key)?;
                }
                _ => {
                    with_secret_resolver(SecretResolver::beside(path), || {
                        next.jev.resolve_fastino_key()
                    })?;
                }
            }
        }
        state.validate_setup_update(config, &next)?;
        if let Some(capabilities) = capabilities {
            let orphaned = capabilities.orphaned_model_uses(config, &next);
            if !orphaned.is_empty() {
                anyhow::bail!(
                    "{}",
                    mj_core::profile_capabilities::format_orphaned_model_uses_refusal(&orphaned)
                );
            }
        }
        // The defaults were only the merge base. A built-in target the edit
        // left as it was stays out of the file, as `Config::update` does, so
        // an unrelated save does not turn it into one the user configured.
        for (id, target) in implicit {
            // A built-in runtime the edit switched off is written with it.
            if next.targets.get(&id) == Some(&target) && !next.disabled_targets.contains(&id) {
                next.targets.remove(&id);
            }
        }
        *config = next;
        Ok(())
    })
    .map(|(config, ())| config)
}

/// Apply only fields the dialog changed; refuse conflicting concurrent edits.
pub fn merge_edit(
    original: Option<&serde_json::Value>,
    updated: Option<&serde_json::Value>,
    current: Option<&serde_json::Value>,
    path: &str,
) -> Result<Option<serde_json::Value>> {
    if original == updated || updated == current {
        return Ok(current.cloned());
    }
    if original == current {
        return Ok(updated.cloned());
    }
    if updated.is_some_and(Value::is_object)
        && original.is_none_or(Value::is_object)
        && current.is_some_and(Value::is_object)
    {
        let keys = original
            .into_iter()
            .chain(updated)
            .chain(current)
            .flat_map(|value| value.as_object().unwrap().keys())
            .collect::<BTreeSet<_>>();
        let mut merged = serde_json::Map::new();
        for key in keys {
            if let Some(value) = merge_edit(
                original.and_then(|v| v.get(key)),
                updated.and_then(|v| v.get(key)),
                current.and_then(|v| v.get(key)),
                &format!("{path} / {key}"),
            )? {
                merged.insert(key.clone(), value);
            }
        }
        return Ok(Some(Value::Object(merged)));
    }
    Err(EditConflict {
        path: path.to_owned(),
    }
    .into())
}

/// A field this save and another client both changed. Nothing is written.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EditConflict {
    pub path: String,
}

impl std::fmt::Display for EditConflict {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "{} changed in another client. Reopen Settings to edit the latest value.",
            self.path
        )
    }
}

impl std::error::Error for EditConflict {}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn capability_aware_save_refuses_orphans_but_allows_selection_removal_or_another_provider() {
        use mj_core::acp::SessionConfigChoice;
        use mj_core::config::{HarnessKind, HarnessProfile, SubagentChoice};
        use mj_core::profile_capabilities::{
            CapabilityState, ProfileCapabilities, ProfileCapabilitiesSnapshot,
        };
        use mj_core::worker_launch::ProfileConfig;
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        let mut before = Config::default();
        before.profiles.clear();
        before.profiles.insert(
            "grok1".into(),
            HarnessProfile::new(HarnessKind::Grok, directory.path().join("grok1")),
        );
        before.subagents.straightforward = vec![SubagentChoice {
            model: "grok-4.7".into(),
            effort: None,
        }];
        let entry = ProfileCapabilities {
            choices: CapabilityState::Ready(ProfileConfig {
                model: None,
                models: vec![SessionConfigChoice {
                    value: "grok-4.7".into(),
                    name: "Grok".into(),
                    description: None,
                }],
                efforts: vec![],
                observed_at: 0,
            }),
            ..Default::default()
        };
        let mut capabilities = ProfileCapabilitiesSnapshot::default();
        capabilities.profiles.insert(
            before.profiles["grok1"].capabilities_key("grok1"),
            entry.clone(),
        );
        before.save_to(&path).unwrap();
        let original = serde_json::to_string(&before).unwrap();
        let mut after = before.clone();
        after.profiles.get_mut("grok1").unwrap().enabled = false;
        let save = |before: &str, after: &Config, capabilities: &ProfileCapabilitiesSnapshot| {
            save_at_with_capabilities(
                &path,
                before,
                &serde_json::to_string(after).unwrap(),
                &State::default(),
                Some(capabilities),
            )
        };
        let error = save(&original, &after, &capabilities).unwrap_err();
        assert!(
            error
                .to_string()
                .contains("Cannot disable profile \"grok1\""),
            "{error:#}"
        );
        assert!(Config::load_from(&path).unwrap().profiles["grok1"].enabled);
        after.subagents.straightforward.clear();
        save(&original, &after, &capabilities).unwrap();
        let other = HarnessProfile::new(HarnessKind::Grok, directory.path().join("other"));
        capabilities
            .profiles
            .insert(other.capabilities_key("other"), entry);
        before.profiles.insert("other".into(), other);
        before.save_to(&path).unwrap();
        after = before.clone();
        after.profiles.get_mut("grok1").unwrap().enabled = false;
        save(
            &serde_json::to_string(&before).unwrap(),
            &after,
            &capabilities,
        )
        .unwrap();
    }

    #[test]
    fn runtime_ram_budget_round_trips_overrides_and_prunes_defaults() {
        use crate::settings::{draft, edit, view};
        use serde_json::json;

        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        let config: Config = serde_json::from_value(json!({
            "version": mj_core::config::CONFIG_VERSION,
            "machines": {"remote": {"kind": "ssh", "host": "example.test"}},
            "targets": {
                "docker": {"kind": "docker", "machine": "remote"},
                "podman": {"kind": "podman"},
                "apple": {"kind": "apple-container"},
                "nitro": {"kind": "nitro", "machine": "remote", "memory_hard_limit": true},
                "bare": {"kind": "bare"},
            }
        }))
        .unwrap();
        config.save_to(&path).unwrap();
        let runtimes = [("docker", false), ("podman", false), ("apple", true)];
        for use_overrides in [true, false] {
            let (original, mut draft) = draft::open(&Config::load_from(&path).unwrap());
            for (id, default) in runtimes {
                let row = ["targets", id, "memory_hard_limit"].map(str::to_owned);
                let page = view::render_page(&draft, &row[..2]).unwrap();
                let control = &page
                    .groups
                    .iter()
                    .flat_map(|g| &g.rows)
                    .find(|item| item.path == row)
                    .unwrap()
                    .control;
                assert_eq!(
                    *control,
                    view::SettingsControl::Checkbox {
                        checked: if use_overrides { default } else { !default },
                    }
                );
                edit::toggle(&mut draft, &row).unwrap();
            }
            for id in ["nitro", "bare"] {
                let page = view::render_page(&draft, &["targets", id].map(str::to_owned)).unwrap();
                assert!(!page.groups.iter().flat_map(|g| &g.rows).any(|row| {
                    row.path
                        .last()
                        .is_some_and(|key| key == "memory_hard_limit")
                }));
            }
            let updated = draft::config_from_draft(draft).unwrap();
            save_at(
                &path,
                &original.to_string(),
                &serde_json::to_string(&updated).unwrap(),
                &State::default(),
            )
            .unwrap();

            let reloaded = Config::load_from(&path).unwrap();
            for (id, default) in runtimes {
                let target = &reloaded.targets[id];
                assert_eq!(
                    target.container().unwrap().memory_hard_limit,
                    use_overrides.then_some(!default)
                );
                assert_eq!(
                    mj_core::config::container_memory_is_hard_limit(target),
                    default != use_overrides
                );
            }
            assert_eq!(
                std::fs::read_to_string(&path)
                    .unwrap()
                    .matches("memory_hard_limit")
                    .count(),
                if use_overrides { 4 } else { 1 }
            );
        }
    }

    /// A client older than the daemon sends neither side of a settings edit
    /// with the fields it does not know. Those must neither conflict with nor
    /// replace what the file holds.
    // Hard-won: #1557: once older clients could attach, their saves conflicted on fields newer than them
    #[test]
    fn a_save_from_a_client_that_predates_a_field_keeps_the_files_value() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("config.toml");
        let mut current = Config::default();
        current.review.reviewers =
            vec![serde_json::from_value(serde_json::json!({"model": "reviewer-model"})).unwrap()];
        current.save_to(&path).unwrap();
        // `review.reviewers` is always written, so a client that predates it
        // is the only way it can be missing.
        let mut original = serde_json::to_value(&current).unwrap();
        original["review"]
            .as_object_mut()
            .unwrap()
            .remove("reviewers");
        let mut updated = original.clone();
        updated["sessions_side"] = "right".into();
        let saved = save_at(
            &path,
            &original.to_string(),
            &updated.to_string(),
            &State::default(),
        )
        .unwrap();
        assert_eq!(saved.sessions_side, mj_core::config::SessionsSide::Right);
        assert_eq!(
            Config::load_from(&path).unwrap().review.reviewers,
            current.review.reviewers
        );
    }
}
