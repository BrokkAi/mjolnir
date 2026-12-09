//! The settings draft: the stored shape of a configuration with every
//! optional field filled in, and the paths that address it.
use mj_core::config::Config;
use serde_json::{Value, json};

/// Where a page path is stored. The Interface page is synthetic: it gathers
/// root settings, and its prefix key lives under `keys`.
pub fn storage_path(path: &[String]) -> Vec<String> {
    match path {
        [section, key] if section == "interface" && key == "prefix" => {
            vec!["keys".to_owned(), "prefix".to_owned()]
        }
        [section, rest @ ..] if section == "interface" => rest.to_vec(),
        _ => path.to_vec(),
    }
}

/// The page path of a setting named the way the file stores it. The Interface
/// page's settings live at the root (`theme`) or under `keys` (`keys.prefix`);
/// every other setting's stored path is its page path.
pub fn page_path(path: &[String]) -> Vec<String> {
    match path {
        [key] if matches!(key.as_str(), "theme" | "spinner" | "sessions_side") => {
            vec!["interface".to_owned(), key.clone()]
        }
        [section, key] if section == "keys" && key == "prefix" => {
            vec!["interface".to_owned(), "prefix".to_owned()]
        }
        _ => path.to_vec(),
    }
}

pub fn pointer(path: &[String]) -> String {
    storage_path(path)
        .iter()
        .map(|key| format!("/{}", key.replace('~', "~0").replace('/', "~1")))
        .collect()
}

pub fn only_unset_fields(value: &Value) -> bool {
    match value {
        Value::Null => true,
        Value::Object(fields) => fields.values().all(only_unset_fields),
        _ => false,
    }
}

/// The value an edit starts from and the draft it edits.
///
/// `original` is the stored shape exactly as the configuration serializes,
/// which is the base a save merges against. The draft adds this machine and
/// every optional field, so each page can show what is unset.
pub fn open(config: &Config) -> (Value, Value) {
    let original = serde_json::to_value(config).expect("configuration serializes");
    let mut draft = original.clone();
    ensure_local_machine(&mut draft);
    super::schema::expand(&mut draft, &mut Vec::new());
    (original, draft)
}

pub fn config_from_draft(mut draft: Value) -> Result<Config, serde_json::Error> {
    if let Some(root) = draft.as_object_mut() {
        for key in [
            "__guardian_gpus",
            "_subagent_options",
            "_reviewer_options",
            "_review_action_reason",
        ] {
            root.remove(key);
        }
        if let Some(subagents) = root.get_mut("subagents").and_then(Value::as_object_mut) {
            for task in ["primary", "straightforward", "subtle", "oracle"] {
                if let Some(entries) = subagents.get_mut(task).and_then(Value::as_array_mut) {
                    entries.retain(|entry| {
                        entry["model"]
                            .as_str()
                            .is_some_and(|m| !m.trim().is_empty())
                    });
                }
            }
        }
    }
    // The Machines page always shows this machine. Until it carries a setting
    // of its own it is the implied machine, not an entry, so it does not turn
    // an untouched draft into a change.
    if let Some(machines) = draft.get_mut("machines").and_then(Value::as_object_mut)
        && machines
            .get(mj_core::config::LOCAL_MACHINE_ID)
            .and_then(|local| local["build_cache"].as_object())
            .is_some_and(|cache| cache.values().all(only_unset_fields))
    {
        machines.remove(mj_core::config::LOCAL_MACHINE_ID);
    }
    // A cleared number that has a default of its own is left out, so the
    // configuration's default applies instead of a null it cannot read.
    for (section, key) in [("notify", "delay_seconds"), ("subagents", "max_concurrent")] {
        if let Some(entries) = draft.get_mut(section).and_then(Value::as_object_mut)
            && entries.get(key).is_some_and(Value::is_null)
        {
            entries.remove(key);
        }
    }
    if let Some(targets) = draft.get_mut("targets").and_then(Value::as_object_mut) {
        for target in targets.values_mut() {
            let default = target["kind"]
                .as_str()
                .and_then(super::schema::target_memory_hard_limit_default);
            if let Some(default) = default
                && let Some(fields) = target.as_object_mut()
                && fields.get("memory_hard_limit").and_then(Value::as_bool) == Some(default)
            {
                fields.remove("memory_hard_limit");
            }
        }
    }
    // UI projections inspect sources only. Saving/warming serializes those
    // sources for credential resolution in the background request.
    mj_core::config::with_environment_sources_only(|| serde_json::from_value(draft))
}

/// A configuration with no machines of its own still has this machine, so the
/// Machines page always has an entry to open. The key is placed where the file
/// keeps it, before the runtimes that name it, so the page list reads in the
/// same order as the file.
pub fn ensure_local_machine(draft: &mut Value) {
    let root = draft.as_object_mut().expect("a configuration is an object");
    if !root.contains_key("machines") {
        let mut rebuilt = serde_json::Map::new();
        for (key, value) in std::mem::take(root) {
            if key == "targets" {
                rebuilt.insert("machines".to_owned(), json!({}));
            }
            rebuilt.insert(key, value);
        }
        rebuilt.entry("machines").or_insert_with(|| json!({}));
        *root = rebuilt;
    }
    root["machines"]
        .as_object_mut()
        .expect("machines is an object")
        .entry(mj_core::config::LOCAL_MACHINE_ID)
        .or_insert_with(|| json!({"kind": "local"}));
}
