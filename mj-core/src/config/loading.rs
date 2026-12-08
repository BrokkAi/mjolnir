//! Instance names, configuration directories and atomic file writes.

use std::collections::BTreeMap;
#[cfg(unix)]
use std::fs::File;
use std::fs::{self, OpenOptions};
use std::io::Write;
use std::path::{Component, Path, PathBuf};

use anyhow::{Context, Result, anyhow, bail};

use super::{CONFIG_VERSION, ConfigLayout, DataLayout, PRODUCT_DIR};

/// Configuration load context with metadata safe to report without TOML input.
#[derive(Debug)]
pub enum ConfigLoadError {
    Toml {
        path: PathBuf,
        location: Option<(usize, usize)>,
    },
    Schema {
        path: PathBuf,
        location: Option<(usize, usize)>,
    },
    NewerSchema {
        path: PathBuf,
        version: u32,
    },
}

impl std::fmt::Display for ConfigLoadError {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Toml { path, .. } | Self::Schema { path, .. } => {
                write!(formatter, "parse Mjolnir config {}", path.display())
            }
            Self::NewerSchema { path, version } => write!(
                formatter,
                "{} was written by a newer Mjolnir (config version {version}; this build supports \
                 {CONFIG_VERSION}). Update Mjolnir",
                path.display()
            ),
        }
    }
}

impl std::error::Error for ConfigLoadError {}

impl ConfigLoadError {
    pub fn location(&self) -> Option<(usize, usize)> {
        match self {
            Self::Toml { location, .. } | Self::Schema { location, .. } => *location,
            Self::NewerSchema { .. } => None,
        }
    }
}

fn toml_location(contents: &str, error: &toml::de::Error) -> Option<(usize, usize)> {
    error.span().map(|span| {
        let offset = contents.floor_char_boundary(span.start.min(contents.len()));
        let prefix = &contents[..offset];
        let line = prefix.bytes().filter(|byte| *byte == b'\n').count() + 1;
        let column = prefix
            .rsplit('\n')
            .next()
            .unwrap_or_default()
            .chars()
            .count()
            + 1;
        (line, column)
    })
}

pub(super) fn config_toml_error(
    path: &Path,
    contents: &str,
    error: toml::de::Error,
) -> anyhow::Error {
    let location = toml_location(contents, &error);
    anyhow::Error::new(error).context(ConfigLoadError::Toml {
        path: path.to_owned(),
        location,
    })
}

pub(super) fn config_schema_error(
    path: &Path,
    source_for_location: Option<&str>,
    error: toml::de::Error,
) -> anyhow::Error {
    let location = source_for_location.and_then(|source| toml_location(source, &error));
    anyhow::Error::new(error).context(ConfigLoadError::Schema {
        path: path.to_owned(),
        location,
    })
}

/// The config version in `document` when it is above this build's.
pub(super) fn newer_version(document: &toml::Value) -> Option<u32> {
    let version = document.get("version")?.as_integer()?;
    (version > i64::from(CONFIG_VERSION)).then(|| u32::try_from(version).unwrap_or(u32::MAX))
}

/// The config version at `path` when it is above this build's. Read
/// tolerantly: a missing or unreadable file never blocks a save.
pub fn newer_version_on_disk(path: &Path) -> Option<u32> {
    let contents = fs::read_to_string(path).ok()?;
    newer_version(&contents.parse::<toml::Value>().ok()?)
}

pub(super) fn reject_removed_profile_overrides(document: &toml::Value) -> Result<()> {
    let Some(profiles) = document.get("profiles").and_then(toml::Value::as_table) else {
        return Ok(());
    };
    for (id, profile) in profiles {
        let Some(profile) = profile.as_table() else {
            continue;
        };
        for key in ["model", "reasoning_effort"] {
            if profile.contains_key(key) {
                bail!(
                    "profile {id:?}: `{key}` is no longer supported; configure it in the harness home or change it per session with `/config`"
                );
            }
        }
    }
    Ok(())
}

/// Harness kinds an earlier release accepted in a profile's `kind`.
const REMOVED_HARNESS_KINDS: [&str; 1] = ["mimo"];

/// Whether `profile`, a `[profiles.<id>]` table, names a removed harness.
pub(super) fn is_removed_harness_profile(profile: &toml::Value) -> bool {
    profile
        .get("kind")
        .and_then(toml::Value::as_str)
        .is_some_and(|kind| REMOVED_HARNESS_KINDS.contains(&kind))
}

/// Take out every profile whose harness this build no longer supports, and a
/// legacy `[review]` profile pin naming one, returning the removed profile ids.
/// Such a profile cannot start a session, so the file still loads without it
/// and the next save leaves it out.
pub(super) fn drop_removed_harness_profiles(document: &mut toml::Value) -> Vec<String> {
    let Some(profiles) = document
        .get_mut("profiles")
        .and_then(toml::Value::as_table_mut)
    else {
        return Vec::new();
    };
    let removed: Vec<String> = profiles
        .iter()
        .filter(|(_, profile)| is_removed_harness_profile(profile))
        .map(|(id, _)| id.clone())
        .collect();
    for id in &removed {
        profiles.remove(id);
    }
    if let Some(review) = document
        .get_mut("review")
        .and_then(toml::Value::as_table_mut)
        && review
            .get("profile")
            .and_then(toml::Value::as_str)
            .is_some_and(|profile| removed.iter().any(|id| id == profile))
    {
        // Reviewers are load-balanced across enabled profiles, so an old
        // model and effort stay usable without the profile pin.
        review.remove("profile");
    }
    removed
}

/// Whether `document` carried non-empty legacy `[subagents.yolo.*]` choices
/// that this build drops on load.
pub(super) fn has_legacy_subagent_yolo_choices(document: &toml::Value) -> bool {
    let Some(yolo) = document
        .get("subagents")
        .and_then(toml::Value::as_table)
        .and_then(|subagents| subagents.get("yolo"))
        .and_then(toml::Value::as_table)
    else {
        return false;
    };
    ["primary", "straightforward", "subtle", "oracle"]
        .into_iter()
        .any(|key| match yolo.get(key) {
            Some(toml::Value::Table(table)) => !table.is_empty(),
            Some(toml::Value::Array(array)) => !array.is_empty(),
            _ => false,
        })
}

/// Read a configuration override under its `MJ_` name. Mjolnir shares no
/// state or environment with hel installs; there is no legacy fallback.
pub fn env_override_os(name: &str) -> Option<std::ffi::OsString> {
    std::env::var_os(format!("MJ_{name}"))
}

/// String form of [`env_override_os`] for overrides parsed as UTF-8.
pub fn env_override(name: &str) -> Option<String> {
    std::env::var(format!("MJ_{name}")).ok()
}

/// Environment variable selecting an isolated Mjolnir instance. An instance
/// keeps its own configuration, database, daemon, and logs, so `MJ_INSTANCE=dev`
/// never shares state with the default setup.
pub const INSTANCE_ENV: &str = "MJ_INSTANCE";

/// Directory under the default configuration and data roots holding one
/// isolated instance's files (`<root>/mjolnir/instances/<name>`).
pub(super) const INSTANCE_DIR: &str = "instances";

/// Instance name from [`INSTANCE_ENV`], trimmed. Empty means no instance.
pub fn instance_name() -> Option<String> {
    let name = env_override("INSTANCE")?;
    let trimmed = name.trim();
    (!trimmed.is_empty()).then(|| trimmed.to_owned())
}

/// Whether `name` is safe to use as a single path segment under [`INSTANCE_DIR`].
pub fn is_valid_instance_name(name: &str) -> bool {
    validate_id("instance", name).is_ok()
}

/// Fail when [`INSTANCE_ENV`] names something that cannot be an instance.
/// Every shipped binary calls this during startup so a typo fails closed
/// instead of silently using the default directories.
pub fn validate_instance_env() -> Result<()> {
    if let Some(name) = instance_name() {
        validate_id("instance", &name)?;
    }
    Ok(())
}

/// Record a `--instance` flag value for this process and the daemon and
/// workers it spawns. The explicit flag wins over [`INSTANCE_ENV`].
pub fn apply_instance_flag(value: Option<&str>) -> Result<()> {
    if let Some(raw) = value {
        let name = raw.trim();
        validate_id("instance", name)?;
        // SAFETY: every caller runs this during single-threaded process startup,
        // before the Tokio runtime or any other thread exists, so no other
        // thread can observe the environment while it is being mutated.
        unsafe {
            std::env::set_var(INSTANCE_ENV, name);
        }
    }
    validate_instance_env()?;
    // The data directory is settled by now, which is what the session index
    // location follows.
    if let Some(directory) = session_index_dir_for(
        std::env::var_os(SESSION_INDEX_ENV).as_deref(),
        env_override_os("DATA_DIR").as_deref(),
        &with_instance_dir(default_data_dir(), instance_name().as_deref()),
    ) {
        // SAFETY: as above. This is the same single-threaded startup step.
        unsafe {
            std::env::set_var(SESSION_INDEX_ENV, directory);
        }
    }
    SESSION_INDEX_RESOLVED.store(true, std::sync::atomic::Ordering::Release);
    Ok(())
}

/// Environment variable naming the directory holding SessionWiki's index.
/// SessionWiki reads it itself; Mjolnir only decides what it should say.
pub const SESSION_INDEX_ENV: &str = "SESSIONWIKI_DATA";

static SESSION_INDEX_RESOLVED: std::sync::atomic::AtomicBool =
    std::sync::atomic::AtomicBool::new(false);

/// Where this process's session index belongs, or `None` to leave the choice
/// alone.
///
/// Session indexing is always on, so a process running against an overridden
/// data directory — every end-to-end test daemon — must not walk the user's
/// real session stores or write the user's real index. Such a process gets its
/// own index beside its own data. A named instance without a data-directory
/// override keeps sharing the user's one index, and so does an override that
/// names the directory this process would use anyway. An explicit
/// `SESSIONWIKI_DATA` is always obeyed.
pub(crate) fn session_index_dir_for(
    existing: Option<&std::ffi::OsStr>,
    data_dir_override: Option<&std::ffi::OsStr>,
    default_data_dir: &std::path::Path,
) -> Option<PathBuf> {
    if existing.is_some() {
        return None;
    }
    data_dir_override
        .map(PathBuf::from)
        .filter(|data| data != default_data_dir)
        .map(|data| DataLayout::at(data).sessionwiki_dir())
}

/// Resolve the SessionWiki database without creating or migrating its directory.
pub fn session_index_db_path() -> anyhow::Result<PathBuf> {
    let explicit = std::env::var_os(SESSION_INDEX_ENV);
    let override_data = env_override_os("DATA_DIR");
    let default = with_instance_dir(default_data_dir(), instance_name().as_deref());
    let directory = explicit
        .map(PathBuf::from)
        .or_else(|| session_index_dir_for(None, override_data.as_deref(), &default))
        .or_else(|| dirs::data_dir().map(|root| root.join("sessionwiki")))
        .ok_or_else(|| anyhow::anyhow!("cannot determine SessionWiki data directory"))?;
    Ok(directory.join("index.db"))
}

/// Whether process startup has chosen where the session index lives.
///
/// Only [`apply_instance_flag`] sets this, and only a real Mjolnir binary runs
/// it. A unit test that builds a daemon runtime directly therefore never
/// reaches an index at all, which is what keeps always-on indexing out of the
/// user's real data.
pub fn session_index_is_resolved() -> bool {
    SESSION_INDEX_RESOLVED.load(std::sync::atomic::Ordering::Acquire)
}

/// Nest `base` under [`INSTANCE_DIR`] when an instance is selected. A name that
/// fails validation falls back to `base`; startup validation rejects it first,
/// so this only guards against future callers that skip that check.
pub(super) fn with_instance_dir(base: PathBuf, instance: Option<&str>) -> PathBuf {
    match instance {
        Some(name) if is_valid_instance_name(name) => base.join(INSTANCE_DIR).join(name),
        _ => base,
    }
}

pub fn config_dir() -> PathBuf {
    if let Some(path) = env_override_os("CONFIG_DIR") {
        return PathBuf::from(path);
    }
    with_instance_dir(
        dirs::config_dir()
            .unwrap_or_else(|| PathBuf::from(".config"))
            .join(PRODUCT_DIR),
        instance_name().as_deref(),
    )
}

pub fn config_path() -> PathBuf {
    ConfigLayout::current().config_toml()
}

pub fn data_dir() -> PathBuf {
    if let Some(path) = env_override_os("DATA_DIR") {
        return PathBuf::from(path);
    }
    with_instance_dir(default_data_dir(), instance_name().as_deref())
}

/// The default instance's data directory: no instance, no override.
fn default_data_dir() -> PathBuf {
    dirs::data_local_dir()
        .or_else(dirs::data_dir)
        .unwrap_or_else(|| PathBuf::from(".local/share"))
        .join(PRODUCT_DIR)
}

/// Refuse to let a development build own the default instance's store.
///
/// This is the one decision behind every step that would take the default
/// instance over: starting its daemon, replacing or stopping a running one,
/// and opening its database as the writer, which migrates it. A development
/// build may still read the default instance through its running daemon.
/// Development builds are the ones run from a Cargo target directory; an
/// installed `mj` lives elsewhere. `action` names the refused step.
pub fn ensure_may_control_store(store: &Path, action: &str) -> Result<()> {
    let Ok(executable) = std::env::current_exe() else {
        return Ok(());
    };
    match development_build_controlling_default_store(&executable, store, &default_data_dir()) {
        Some(profile_dir) => bail!(
            "refusing to {action}: this is a development build from {} and {} is the \
             default Mjolnir instance, which holds live sessions. Development builds may \
             read the default instance but never start, replace, stop, or migrate it. \
             Test this build in an isolated instance with `--instance <name>`.",
            profile_dir.display(),
            store.display(),
        ),
        None => Ok(()),
    }
}

/// The Cargo profile directory `executable` was built into, when `store` is
/// the default instance's data directory. Pure form of
/// [`ensure_may_control_store`].
pub(super) fn development_build_controlling_default_store<'a>(
    executable: &'a Path,
    store: &Path,
    default_store: &Path,
) -> Option<&'a Path> {
    let same_store = match (fs::canonicalize(store), fs::canonicalize(default_store)) {
        (Ok(store), Ok(default_store)) => store == default_store,
        _ => store == default_store,
    };
    if !same_store {
        return None;
    }
    cargo_profile_dir(executable)
}

/// The Cargo profile directory (`target/<profile>` or
/// `target/<triple>/<profile>`) holding `executable`, directly or in `deps/`.
/// Cargo keeps its `.fingerprint` directory there. A path that no longer
/// names a file, such as a Linux `/proc/self/exe` target ending in
/// ` (deleted)` after a rebuild, is judged by its directory.
fn cargo_profile_dir(executable: &Path) -> Option<&Path> {
    executable
        .ancestors()
        .skip(1)
        .take(2)
        .find(|directory| directory.join(".fingerprint").is_dir())
}

/// Identity stamped on every worker and container this store's daemon
/// creates, so a recovery scan can tell a worker it does not own. It is read
/// from `<data_dir>/instance-identity` once, by [`ensure_instance_identity_at`],
/// while the daemon holds the controller lock, and handed from there to the
/// code that stamps or filters ownership.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct InstanceIdentity(String);

impl InstanceIdentity {
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl std::fmt::Display for InstanceIdentity {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl AsRef<str> for InstanceIdentity {
    fn as_ref(&self) -> &str {
        &self.0
    }
}

impl PartialEq<str> for InstanceIdentity {
    fn eq(&self, other: &str) -> bool {
        self.0 == other
    }
}

impl PartialEq<&str> for InstanceIdentity {
    fn eq(&self, other: &&str) -> bool {
        self.0 == *other
    }
}

/// The ownership identity an existing store used before it kept one in
/// `instance-identity`: a valid `--instance` name, else the first 16 hex
/// characters of SHA-256 of the data directory path. It seeds the file for a
/// store that already has workers, so those workers stay owned, and names the
/// host-local ControlMaster directory, which must not follow a moved store.
pub fn legacy_instance_identity_for(instance: Option<&str>, data_dir: &Path) -> String {
    if let Some(name) = instance
        && is_valid_instance_name(name)
    {
        return name.to_owned();
    }
    use sha2::Digest;
    let digest = sha2::Sha256::digest(data_dir.to_string_lossy().as_bytes());
    crate::hex::lower_hex(digest)[..16].to_owned()
}

/// Read the ownership identity stored in `data_dir`, creating it on first use.
///
/// The caller holds the controller lock, so nothing else writes the file. An
/// existing file must hold a valid identifier; a corrupt or unreadable one is
/// an error naming the file, because a silent replacement would orphan every
/// worker stamped with the old value. When the file is absent the seed is the
/// instance name if one is set; otherwise [`legacy_instance_identity_for`] if
/// `mj.sqlite3` or `workers/` already exists (an existing store upgrading in
/// place keeps its workers owned); otherwise 16 random lowercase hex
/// characters.
///
/// Existing container-native stores keep the identity they share today
/// because they are seeded with the old hash of the in-container data path.
/// A copied data directory carries the same identity; the store fence is what
/// keeps two daemons with one identity from running at once.
pub fn ensure_instance_identity_at(
    instance: Option<&str>,
    data_dir: &Path,
) -> Result<InstanceIdentity> {
    let layout = DataLayout::at(data_dir.to_path_buf());
    let path = layout.instance_identity();
    match fs::read(&path) {
        Ok(bytes) => {
            let text = std::str::from_utf8(&bytes)
                .ok()
                .map(str::trim)
                .filter(|text| validate_id("instance identity", text).is_ok())
                .with_context(|| {
                    format!(
                        "{} does not hold a valid instance identity; \
                         restore it from a copy of this store or delete it only if no workers \
                         were started under this data directory",
                        path.display()
                    )
                })?;
            return Ok(InstanceIdentity(text.to_owned()));
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
        Err(error) => {
            return Err(error).with_context(|| format!("read {}", path.display()));
        }
    }
    let seed = match instance.filter(|name| is_valid_instance_name(name)) {
        Some(name) => name.to_owned(),
        None if layout.database().exists() || layout.workers_dir().exists() => {
            legacy_instance_identity_for(None, data_dir)
        }
        None => {
            let mut random = [0_u8; 8];
            getrandom::fill(&mut random)
                .map_err(|error| anyhow!("generate instance identity: {error}"))?;
            crate::hex::lower_hex(random)
        }
    };
    atomic_write(&path, seed.as_bytes()).with_context(|| format!("write {}", path.display()))?;
    Ok(InstanceIdentity(seed))
}

/// The first available configuration identifier, retaining a readable base.
pub fn unique_config_id<K: Ord + std::borrow::Borrow<str>, T>(
    entries: &BTreeMap<K, T>,
    base: &str,
) -> String {
    if !entries.contains_key(base) {
        return base.to_owned();
    }
    for number in 2.. {
        let suffix = format!("-{number}");
        // Configuration identifiers are ASCII and limited to 64 bytes.
        let prefix = base.chars().take(64 - suffix.len()).collect::<String>();
        let candidate = format!("{prefix}{suffix}");
        if !entries.contains_key(candidate.as_str()) {
            return candidate;
        }
    }
    unreachable!("configuration identifier space exhausted")
}

pub fn validate_id(kind: &str, id: &str) -> Result<()> {
    if id.is_empty()
        || id.len() > 64
        || !id
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_' | b'.'))
        || matches!(id, "." | "..")
    {
        bail!("invalid {kind} id {id:?}; use 1-64 ASCII letters, digits, '.', '-' or '_'");
    }
    Ok(())
}

pub fn validate_relative_destination(path: &Path) -> Result<()> {
    if path.as_os_str().is_empty() || path.is_absolute() {
        bail!("destination must be a non-empty relative path");
    }
    for component in path.components() {
        match component {
            Component::Normal(_) => {}
            Component::CurDir => bail!("destination must not contain '.'"),
            Component::ParentDir => bail!("destination must not contain '..'"),
            Component::Prefix(_) | Component::RootDir => {
                bail!("destination must not be absolute")
            }
        }
    }
    Ok(())
}

/// Replace `path` without exposing a partially-written configuration/state file.
pub fn atomic_write(path: &Path, body: &[u8]) -> Result<()> {
    atomic_write_with_parent(path, body, ParentDirectory::Create)
}

/// Replace `path` only while its directory still exists.
///
/// Worker state lives inside a directory that session teardown deletes out
/// from under the running daemon. Recreating it here would resurrect a closed
/// session's relay state, so a vanished parent must be an error instead.
pub fn atomic_write_existing(path: &Path, body: &[u8]) -> Result<()> {
    atomic_write_with_parent(path, body, ParentDirectory::Require)
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum ParentDirectory {
    Create,
    Require,
}

/// Make a rename or new entry in `path` durable. Directory fsync is only
/// available on Unix; Windows cannot open a directory handle this way.
pub fn sync_directory(path: &Path) -> Result<()> {
    #[cfg(unix)]
    open_directory(path)
        .and_then(|directory| directory.sync_all())
        .with_context(|| format!("sync directory {}", path.display()))?;
    #[cfg(not(unix))]
    let _ = path;
    Ok(())
}

/// Open `path` for a directory sync, only if it is a directory. `O_DIRECTORY`
/// makes the kernel refuse anything else, and `O_NONBLOCK` keeps a FIFO swapped
/// in for the directory from blocking the open, so a sync can never wait on a
/// writer that does not come.
#[cfg(unix)]
fn open_directory(path: &Path) -> std::io::Result<File> {
    use std::os::unix::fs::OpenOptionsExt;
    OpenOptions::new()
        .read(true)
        .custom_flags(libc::O_DIRECTORY | libc::O_NONBLOCK)
        .open(path)
}

/// Create `directory` and any missing parents reachable only by their owner.
/// Session transcripts, credentials, and logs live in these directories, so on
/// Unix they must never be group- or world-traversable.
pub fn create_owner_only_directory(directory: &Path) -> Result<()> {
    let mut builder = fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        builder.mode(0o700);
    }
    builder
        .create(directory)
        .with_context(|| format!("create {}", directory.display()))
}

/// Create `directory` and every missing parent, and make the whole path
/// durable: each directory and its entry in its parent, so a crash cannot leave
/// a credential written below them with no way to reach it. `owner_only`
/// creates them as [`create_owner_only_directory`] does. Used for the
/// directories a credential write goes into.
///
/// Every directory on the path is synced on every call, not only the ones this
/// call created: another writer may have created one a moment ago and not
/// synced it yet, and a retry after a failed sync must sync again. These writes
/// are rare, so the extra directory syncs cost nothing that matters. The walk
/// stops at an ancestor this process may not open: it can always read the
/// directories it creates, so such a directory was not created by it.
pub fn create_directories_durably(directory: &Path, owner_only: bool) -> Result<()> {
    if owner_only {
        create_owner_only_directory(directory)?;
    } else {
        fs::create_dir_all(directory).with_context(|| format!("create {}", directory.display()))?;
    }
    make_path_durable(directory)
}

/// Sync `directory`, which must exist, and every ancestor's entry for it, as
/// [`create_directories_durably`] does after creating them. For a caller that
/// must change the directory (its mode, say) between creating and syncing it.
pub fn make_path_durable(directory: &Path) -> Result<()> {
    #[cfg(unix)]
    {
        let mut at = Some(directory);
        while let Some(current) = at {
            // A relative path's last parent is the empty path: the working
            // directory, as `atomic_write_with_parent` treats it.
            let current = if current.as_os_str().is_empty() {
                Path::new(".")
            } else {
                current
            };
            match open_directory(current) {
                Ok(handle) => handle
                    .sync_all()
                    .with_context(|| format!("sync directory {}", current.display()))?,
                Err(error)
                    if current != directory
                        && error.kind() == std::io::ErrorKind::PermissionDenied =>
                {
                    break;
                }
                Err(error) => {
                    return Err(error)
                        .with_context(|| format!("sync directory {}", current.display()));
                }
            }
            if current == Path::new(".") {
                break;
            }
            at = current.parent();
        }
    }
    Ok(())
}

fn atomic_write_with_parent(
    path: &Path,
    body: &[u8],
    parent_directory: ParentDirectory,
) -> Result<()> {
    let parent = path
        .parent()
        .filter(|parent| !parent.as_os_str().is_empty())
        .unwrap_or_else(|| Path::new("."));
    match parent_directory {
        ParentDirectory::Create => {
            fs::create_dir_all(parent).with_context(|| format!("create {}", parent.display()))?;
        }
        ParentDirectory::Require => {
            if !parent.is_dir() {
                bail!("directory {} is missing", parent.display());
            }
        }
    }

    let mut random = [0u8; 8];
    getrandom::fill(&mut random)
        .map_err(|error| anyhow!("generate temporary filename: {error}"))?;
    let suffix = u64::from_le_bytes(random);
    let file_name = path
        .file_name()
        .and_then(|name| name.to_str())
        .unwrap_or("hel");
    let temporary = parent.join(format!(
        ".{file_name}.{}.{suffix:016x}.tmp",
        std::process::id()
    ));

    let result = (|| -> Result<()> {
        let mut file = OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&temporary)
            .with_context(|| format!("create {}", temporary.display()))?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            file.set_permissions(fs::Permissions::from_mode(0o600))?;
        }
        file.write_all(body)
            .with_context(|| format!("write {}", temporary.display()))?;
        file.sync_all()
            .with_context(|| format!("sync {}", temporary.display()))?;
        drop(file);
        fs::rename(&temporary, path)
            .with_context(|| format!("replace {} with {}", path.display(), temporary.display()))?;
        sync_directory(parent)
    })();
    if result.is_err() {
        let _ = fs::remove_file(&temporary);
    }
    result
}
