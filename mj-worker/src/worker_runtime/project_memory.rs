use anyhow::{Context, Result};
use mj_core::project_memory::{
    ProjectMemorySnapshot, ProjectMemoryStore, TreeVersion, is_memory_document,
};
use mj_core::remove_tree::{self, RemoveOutcome};
use mj_core::worker_launch::ProjectMemoryLaunchConfig;
use serde::{Deserialize, Serialize};
use std::io::Write;
use std::path::Path;

const RECORD_FILE: &str = ".hel-memory-record.json";
const RETIRED_SEEDS_DIR: &str = ".retired-memory-seeds";

fn retain_documents(tree: &mut ProjectMemorySnapshot) {
    tree.files.retain(|_, content| is_memory_document(content));
}

fn snapshot_documents(root: &std::path::Path) -> Result<ProjectMemorySnapshot> {
    let mut tree = ProjectMemoryStore::new(root).snapshot()?;
    retain_documents(&mut tree);
    Ok(tree)
}

#[derive(Debug, Clone, Serialize, Deserialize)]
struct Handout {
    id: String,
    tree: ProjectMemorySnapshot,
}

#[derive(Debug, Serialize, Deserialize)]
struct Record {
    base: ProjectMemorySnapshot,
    base_version: Option<TreeVersion>,
    handout: Option<Handout>,
    incoming: Option<ProjectMemorySnapshot>,
}

impl Record {
    fn load(memory: &ProjectMemoryLaunchConfig) -> Result<Self> {
        let path = memory.baseline_root.join(RECORD_FILE);
        match std::fs::read(&path) {
            Ok(bytes) => {
                let mut record: Self =
                    serde_json::from_slice(&bytes).context("decode project memory record")?;
                retain_documents(&mut record.base);
                if let Some(handout) = &mut record.handout {
                    retain_documents(&mut handout.tree);
                }
                if let Some(incoming) = &mut record.incoming {
                    retain_documents(incoming);
                }
                Ok(record)
            }
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                let record = Self {
                    base: snapshot_documents(&memory.baseline_root)?,
                    base_version: None,
                    handout: None,
                    incoming: None,
                };
                record.save(memory)?;
                Ok(record)
            }
            Err(error) => Err(error).context("read project memory record"),
        }
    }

    fn prepare_save(&self, memory: &ProjectMemoryLaunchConfig) -> Result<tempfile::NamedTempFile> {
        std::fs::create_dir_all(&memory.baseline_root)?;
        let mut temporary = tempfile::NamedTempFile::new_in(&memory.baseline_root)?;
        serde_json::to_writer(&mut temporary, self)?;
        temporary.flush()?;
        temporary
            .as_file()
            .sync_all()
            .context("sync project memory record")?;
        Ok(temporary)
    }

    fn save(&self, memory: &ProjectMemoryLaunchConfig) -> Result<()> {
        persist_record(self.prepare_save(memory)?, memory)
    }

    fn finish_incoming(&mut self, memory: &ProjectMemoryLaunchConfig) -> Result<()> {
        if let Some(tree) = self.incoming.clone() {
            let handout = self
                .handout
                .as_ref()
                .context("pending project-memory delivery has no handout")?;
            let handout = mj_core::project_memory::prepare_memory_tree(&handout.tree)?;
            let incoming = mj_core::project_memory::prepare_memory_tree(&tree)?;
            let base = ProjectMemoryStore::new(&memory.root).apply_delivery(
                &handout,
                &incoming,
                mj_core::project_memory::MemoryApplyMode::PreserveEdits,
            )?;
            self.base = verified_base(memory, &tree, base)?;
            self.base_version = None;
            self.handout = None;
            self.incoming = None;
            self.save(memory)?;
        }
        Ok(())
    }
}

fn persist_record(
    temporary: tempfile::NamedTempFile,
    memory: &ProjectMemoryLaunchConfig,
) -> Result<()> {
    temporary
        .persist(memory.baseline_root.join(RECORD_FILE))
        .map_err(|error| error.error)?;
    mj_core::config::sync_directory(&memory.baseline_root)?;
    Ok(())
}

pub(super) fn snapshot(
    memory: &ProjectMemoryLaunchConfig,
    absorbed: Option<&str>,
    head_version: &TreeVersion,
) -> Result<Option<(ProjectMemorySnapshot, String, ProjectMemorySnapshot)>> {
    let mut record = Record::load(memory)?;
    record.finish_incoming(memory)?;
    if record
        .handout
        .as_ref()
        .is_some_and(|handout| Some(handout.id.as_str()) == absorbed)
    {
        record.base = record.handout.take().expect("handout exists").tree;
        record.base_version = None;
        record.save(memory)?;
    }
    if let Some(handout) = &record.handout
        && handout.tree != record.base
    {
        return Ok(Some((
            record.base,
            handout.id.clone(),
            handout.tree.clone(),
        )));
    }
    let replica = snapshot_documents(&memory.root)?;
    if replica == record.base && record.base_version.as_ref() == Some(head_version) {
        return Ok(None);
    }
    let mut nonce = [0u8; 16];
    getrandom::fill(&mut nonce)
        .map_err(|error| anyhow::anyhow!("generate project memory snapshot id: {error}"))?;
    let id = mj_core::hex::lower_hex(nonce);
    record.handout = Some(Handout {
        id: id.clone(),
        tree: replica.clone(),
    });
    record.save(memory)?;
    Ok(Some((record.base, id, replica)))
}

pub(super) fn deliver(
    memory: &ProjectMemoryLaunchConfig,
    id: &str,
    tree: ProjectMemorySnapshot,
    version: TreeVersion,
    tools: &mj_core::activity::ToolsInFlight,
) -> Result<mj_core::relay::ProjectMemoryDeliveryOutcome> {
    deliver_with_apply(
        memory,
        id,
        tree,
        version,
        tools,
        |root, handout, incoming| {
            ProjectMemoryStore::new(root).apply_delivery(
                handout,
                incoming,
                mj_core::project_memory::MemoryApplyMode::Delivery,
            )
        },
    )
}

fn deliver_with_apply(
    memory: &ProjectMemoryLaunchConfig,
    id: &str,
    tree: ProjectMemorySnapshot,
    version: TreeVersion,
    tools: &mj_core::activity::ToolsInFlight,
    apply: impl FnOnce(
        &std::path::Path,
        &mj_core::project_memory::PreparedMemoryTree<'_>,
        &mj_core::project_memory::PreparedMemoryTree<'_>,
    ) -> Result<mj_core::project_memory::MemoryApplyResult>,
) -> Result<mj_core::relay::ProjectMemoryDeliveryOutcome> {
    use mj_core::relay::ProjectMemoryDeliveryOutcome;
    let prepared = mj_core::project_memory::prepare_memory_tree(&tree)?;
    let mut record = Record::load(memory)?;
    if !tools.is_empty() {
        return Ok(ProjectMemoryDeliveryOutcome::Busy);
    }
    record.finish_incoming(memory)?;
    let Some(handout) = record.handout.as_ref().filter(|handout| handout.id == id) else {
        return Ok(ProjectMemoryDeliveryOutcome::Stale);
    };
    let handout_tree = handout.tree.clone();
    let prepared_handout = mj_core::project_memory::prepare_memory_tree(&handout_tree)?;
    record.incoming = Some(tree.clone());
    let pending = record.prepare_save(memory)?;
    if !tools.is_empty() {
        return Ok(ProjectMemoryDeliveryOutcome::Busy);
    }
    if snapshot_documents(&memory.root)? != handout_tree {
        record.base = handout_tree;
        record.base_version = None;
        record.handout = None;
        record.incoming = None;
        record.save(memory)?;
        return Ok(ProjectMemoryDeliveryOutcome::Dirty);
    }
    persist_record(pending, memory)?;
    let applied = apply(&memory.root, &prepared_handout, &prepared)?;
    let base = verified_base(memory, &tree, applied)?;
    record.base_version = (base == tree).then_some(version);
    record.base = base;
    record.handout = None;
    record.incoming = None;
    record.save(memory)?;
    Ok(ProjectMemoryDeliveryOutcome::Delivered)
}

fn verified_base(
    memory: &ProjectMemoryLaunchConfig,
    incoming: &ProjectMemorySnapshot,
    mut applied: mj_core::project_memory::MemoryApplyResult,
) -> Result<ProjectMemorySnapshot> {
    let replica = snapshot_documents(&memory.root)?;
    for path in incoming.files.keys() {
        // A deliberately preserved agent edit keeps the handout as its common
        // three-way base. Every other incoming path uses the snapshot-visible
        // value, so aliases, obstructions and other surprises cannot look like
        // a deletion or claim that an incoming note was written when it wasn't.
        if applied.preserved_edits.contains(path) {
            continue;
        }
        if let Some(content) = replica.files.get(path) {
            applied.base.files.insert(path.clone(), content.clone());
        } else {
            applied.base.files.remove(path);
        }
    }
    Ok(applied.base)
}

/// The worker is the only seeder; a retained or restored replica always wins.
pub(super) fn ensure_project_memory_replica(memory: &ProjectMemoryLaunchConfig) -> Result<()> {
    let seed = mj_core::worker_launch::project_memory_seed_root(&memory.baseline_root);
    if !memory.root.exists() {
        let parent = memory
            .root
            .parent()
            .context("project memory root has no parent")?;
        std::fs::create_dir_all(parent)?;
        let temporary = tempfile::tempdir_in(parent)?;
        if seed.is_dir() {
            if memory.baseline_root.exists() {
                remove_tree::remove_dir_all_checked(&memory.baseline_root).with_context(|| {
                    format!(
                        "remove project memory baseline {}",
                        memory.baseline_root.display()
                    )
                })?;
            }
            let baseline = tempfile::tempdir_in(parent)?;
            super::reload_commit::copy_overlay(&seed, temporary.path())?;
            super::reload_commit::copy_overlay(&seed, baseline.path())?;
            std::fs::rename(baseline.path(), &memory.baseline_root)?;
        } else {
            let record = Record::load(memory)?;
            mj_core::project_memory::render_memory_tree(temporary.path(), &record.base, false)?;
        }
        std::fs::rename(temporary.path(), &memory.root)?;
    } else if !memory.baseline_root.exists() {
        let parent = memory
            .baseline_root
            .parent()
            .context("project memory baseline has no parent")?;
        std::fs::create_dir_all(parent)?;
        let baseline = tempfile::tempdir_in(parent)?;
        let tree = snapshot_documents(&memory.root)?;
        mj_core::project_memory::render_memory_tree(baseline.path(), &tree, false)?;
        std::fs::rename(baseline.path(), &memory.baseline_root)?;
    }
    if seed.exists() {
        retire_seed(&seed)?;
    }
    Ok(())
}

/// Move a seed into a retired directory on the seed's own filesystem before
/// any cleanup. The sibling directory is never read as a seed; startup only
/// seeds from the exact seed path. A failed rename fails closed.
fn retire_seed(seed: &Path) -> Result<()> {
    let parent = seed
        .parent()
        .with_context(|| format!("project memory seed {} has no parent", seed.display()))?;
    let retired_root = parent.join(RETIRED_SEEDS_DIR);
    match std::fs::create_dir(&retired_root) {
        Ok(()) => {}
        Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {}
        Err(error) => {
            return Err(error).with_context(|| {
                format!(
                    "create retired project memory seed directory {}",
                    retired_root.display()
                )
            });
        }
    }
    let nonce = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos();
    let mut sequence = 0_u64;
    loop {
        let retired = format!("seed-{}-{nonce}-{sequence}", std::process::id());
        let destination = retired_root.join(&retired);
        #[cfg(unix)]
        let renamed = {
            let retired_dir = remove_tree::open_dir_nofollow(&retired_root).with_context(|| {
                format!(
                    "open retired project memory seed directory {}",
                    retired_root.display()
                )
            })?;
            rename_into_dir(seed, &retired_dir, std::ffi::OsStr::new(&retired))
        };
        #[cfg(windows)]
        let renamed = {
            let target = retired_root.join(&retired);
            std::fs::rename(seed, &target)
        };
        match renamed {
            Ok(()) => {
                retired_seed_sweeper().request(retired_root);
                return Ok(());
            }
            // Another owner consumed it first.
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(()),
            Err(error)
                if matches!(
                    error.kind(),
                    std::io::ErrorKind::AlreadyExists | std::io::ErrorKind::DirectoryNotEmpty
                ) =>
            {
                // Retry only when the destination really exists; any other
                // error with this shape is a failure for this seed.
                if destination.exists() {
                    sequence = sequence.wrapping_add(1);
                    continue;
                }
                return Err(error)
                    .with_context(|| format!("retire project memory seed {}", seed.display()));
            }
            Err(error) => {
                return Err(error)
                    .with_context(|| format!("retire project memory seed {}", seed.display()));
            }
        }
    }
}

#[cfg(unix)]
fn rename_into_dir(
    source: &Path,
    destination_dir: &remove_tree::Dir,
    destination_name: &std::ffi::OsStr,
) -> std::io::Result<()> {
    use std::os::unix::ffi::OsStrExt;
    use std::os::unix::io::AsRawFd;
    // Resolve the source path with AT_FDCWD. Unlike opening the parent as a
    // readable directory, this needs only write and search permission on the
    // profile directory.
    let source = std::ffi::CString::new(source.as_os_str().as_bytes())
        .map_err(|_| std::io::Error::new(std::io::ErrorKind::InvalidInput, "seed path has NUL"))?;
    let destination = std::ffi::CString::new(destination_name.as_bytes()).map_err(|_| {
        std::io::Error::new(std::io::ErrorKind::InvalidInput, "retired name has NUL")
    })?;
    // SAFETY: the destination is a live directory handle, and both names are
    // valid NUL-terminated strings.
    let result = unsafe {
        libc::renameat(
            libc::AT_FDCWD,
            source.as_ptr(),
            destination_dir.as_raw_fd(),
            destination.as_ptr(),
        )
    };
    if result == 0 {
        Ok(())
    } else {
        Err(std::io::Error::last_os_error())
    }
}

/// Best-effort cleanup of the seed's sibling retired directory. Every entry
/// there was placed by `retire_seed`; the live seed path is never touched. The
/// directory is opened without following a symlink.
fn sweep_retired_memory_seeds(root: &Path) {
    #[cfg(unix)]
    {
        let directory = match remove_tree::open_dir_nofollow(root) {
            Ok(directory) => directory,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return,
            Err(error) => {
                tracing::warn!(
                    path = %root.display(),
                    %error,
                    "could not open retired project memory seeds"
                );
                return;
            }
        };
        // Collect before deleting for the same readdir-offset reason as the
        // candidate sweep.
        let entries = match directory.entries() {
            Ok(entries) => entries,
            Err(error) => {
                tracing::warn!(
                    path = %root.display(),
                    %error,
                    "could not read retired project memory seeds"
                );
                return;
            }
        };
        let mut retired = Vec::new();
        for entry in entries {
            match entry {
                Ok(entry) => retired.push(entry.file_name()),
                Err(error) => {
                    tracing::warn!(%error, "could not read a retired project memory seed entry");
                }
            }
        }
        for name in retired {
            match remove_tree::remove_dir_all_in(&directory, &name) {
                Ok(RemoveOutcome::Removed) => {}
                Ok(RemoveOutcome::Leftovers { path }) => tracing::warn!(
                    path = %path.display(),
                    "could not empty a retired project memory seed; the next start will retry"
                ),
                Err(error) => tracing::warn!(
                    name = %name.to_string_lossy(),
                    %error,
                    "could not remove a retired project memory seed; the next start will retry"
                ),
            }
        }
    }
    #[cfg(windows)]
    {
        let entries = match std::fs::read_dir(root) {
            Ok(entries) => entries,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return,
            Err(error) => {
                tracing::warn!(
                    path = %root.display(),
                    %error,
                    "could not read retired project memory seeds"
                );
                return;
            }
        };
        let mut retired = Vec::new();
        for entry in entries {
            match entry {
                Ok(entry) => retired.push(entry.path()),
                Err(error) => {
                    tracing::warn!(%error, "could not read a retired project memory seed entry");
                }
            }
        }
        for path in retired {
            match remove_tree::remove_dir_all(&path) {
                Ok(RemoveOutcome::Removed) => {}
                Ok(RemoveOutcome::Leftovers { path }) => tracing::warn!(
                    path = %path.display(),
                    "could not empty a retired project memory seed; the next start will retry"
                ),
                Err(error) => tracing::warn!(
                    path = %path.display(),
                    %error,
                    "could not remove a retired project memory seed; the next start will retry"
                ),
            }
        }
    }
}

/// Retired seeds are consumed garbage; a large or stalled tree must not delay
/// startup. The detached thread loses its work at process exit, and the next
/// start tries again.
#[derive(Default)]
struct RetiredSeedSweeper {
    active: std::sync::Mutex<std::collections::HashMap<std::path::PathBuf, bool>>,
}

impl RetiredSeedSweeper {
    fn request(self: &std::sync::Arc<Self>, root: std::path::PathBuf) {
        self.request_with(root, std::sync::Arc::new(sweep_retired_memory_seeds));
    }

    fn request_with(
        self: &std::sync::Arc<Self>,
        root: std::path::PathBuf,
        sweep: std::sync::Arc<dyn Fn(&Path) + Send + Sync>,
    ) {
        let mut active = self.active.lock().expect("retired seed sweeper lock");
        if let Some(dirty) = active.get_mut(&root) {
            *dirty = true;
            return;
        }
        active.insert(root.clone(), false);
        let owner = self.clone();
        let task_root = root.clone();
        if let Err(error) = std::thread::Builder::new()
            .name("retired-memory-seed-gc".into())
            .spawn(move || {
                loop {
                    sweep(&task_root);
                    let mut active = owner.active.lock().expect("retired seed sweeper lock");
                    let dirty = active.get_mut(&task_root).expect("active seed sweep");
                    if *dirty {
                        *dirty = false;
                    } else {
                        active.remove(&task_root);
                        break;
                    }
                }
            })
        {
            active.remove(&root);
            tracing::warn!(%error, "could not start retired project memory seed cleanup; the next start will retry");
        }
    }
}

fn retired_seed_sweeper() -> &'static std::sync::Arc<RetiredSeedSweeper> {
    static SWEEPER: std::sync::OnceLock<std::sync::Arc<RetiredSeedSweeper>> =
        std::sync::OnceLock::new();
    SWEEPER.get_or_init(Default::default)
}

/// Prepare the replica for startup; a failed recovery is retried by Snapshot.
pub(super) fn prepare_project_memory(
    memory: &ProjectMemoryLaunchConfig,
    session_id: &str,
) -> Result<()> {
    let seed = mj_core::worker_launch::project_memory_seed_root(&memory.baseline_root);
    if let Some(parent) = seed.parent() {
        retired_seed_sweeper().request(parent.join(RETIRED_SEEDS_DIR));
    }
    ensure_project_memory_replica(memory)?;
    let span = tracing::info_span!("project_memory_recovery", %session_id);
    span.in_scope(|| {
        if let Err(error) = recover_project_memory(memory) {
            tracing::error!(
                error = format!("{error:#}"),
                "project-memory recovery failed; will retry on snapshot"
            );
        }
    });
    Ok(())
}

/// A pending delivery is recovered before the worker accepts any requests.
pub(super) fn recover_project_memory(memory: &ProjectMemoryLaunchConfig) -> Result<()> {
    Record::load(memory)?.finish_incoming(memory)
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use mj_core::project_memory::{
        SwapOutcome, commit_canonical, merge_trees, read_canonical_state,
    };
    use mj_core::relay::ProjectMemoryDeliveryOutcome;
    use std::path::Path;

    #[test]
    fn retired_seed_sweeps_coalesce_while_a_walker_is_active() {
        use std::sync::{
            Arc, Mutex,
            atomic::{AtomicUsize, Ordering},
            mpsc,
        };
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join(RETIRED_SEEDS_DIR);
        std::fs::create_dir_all(root.join("startup")).unwrap();
        let owner = Arc::new(RetiredSeedSweeper::default());
        let (started_tx, started_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let release_rx = Mutex::new(release_rx);
        let runs = Arc::new(AtomicUsize::new(0));
        let active = Arc::new(AtomicUsize::new(0));
        let callback: Arc<dyn Fn(&Path) + Send + Sync> = {
            let runs = runs.clone();
            let active = active.clone();
            Arc::new(move |path| {
                assert_eq!(active.fetch_add(1, Ordering::SeqCst), 0);
                let run = runs.fetch_add(1, Ordering::SeqCst);
                sweep_retired_memory_seeds(path);
                started_tx.send(run).unwrap();
                if run == 0 {
                    release_rx.lock().unwrap().recv().unwrap();
                }
                assert_eq!(active.fetch_sub(1, Ordering::SeqCst), 1);
            })
        };
        owner.request_with(root.clone(), callback.clone());
        assert_eq!(started_rx.recv().unwrap(), 0);
        std::fs::create_dir_all(root.join("reload")).unwrap();
        for _ in 0..8 {
            owner.request_with(root.clone(), callback.clone());
        }
        release_tx.send(()).unwrap();
        assert_eq!(started_rx.recv().unwrap(), 1);
        assert!(!root.join("reload").exists());
        assert_eq!(runs.load(Ordering::SeqCst), 2);
    }

    fn setup(root: &Path) -> (ProjectMemoryLaunchConfig, std::path::PathBuf) {
        let memory = ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: root.join("replica"),
            baseline_root: root.join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        let canonical = root.join("canonical/memory");
        for dir in [&memory.root, &memory.baseline_root, &canonical] {
            std::fs::create_dir_all(dir).unwrap();
            std::fs::write(dir.join("note.md"), "initial\n").unwrap();
        }
        recover_project_memory(&memory).unwrap();
        (memory, canonical)
    }

    fn handout(
        memory: &ProjectMemoryLaunchConfig,
        canonical: &Path,
    ) -> (ProjectMemorySnapshot, String, ProjectMemorySnapshot) {
        let state = read_canonical_state(canonical).unwrap();
        snapshot(
            memory,
            state.absorbed.get("session").map(String::as_str),
            &state.version,
        )
        .unwrap()
        .unwrap()
    }

    fn commit(
        canonical: &Path,
        base: &ProjectMemorySnapshot,
        id: &str,
        replica: &ProjectMemorySnapshot,
    ) -> ProjectMemorySnapshot {
        let state = read_canonical_state(canonical).unwrap();
        let merged = merge_trees(base, &state.tree, replica).tree;
        if base != replica {
            assert_eq!(
                commit_canonical(canonical, &state, "session", &merged, Some(id)).unwrap(),
                SwapOutcome::Swapped
            );
        }
        merged
    }

    fn apply(
        memory: &ProjectMemoryLaunchConfig,
        id: &str,
        tree: ProjectMemorySnapshot,
    ) -> ProjectMemoryDeliveryOutcome {
        let version = tree.version();
        deliver(memory, id, tree, version, &Default::default()).unwrap()
    }

    // Hard-won: 0d930fcd3: untracked links prevented startup of a legacy replica without a baseline.
    #[test]
    fn legacy_replica_without_baseline_seeds_only_tracked_documents() {
        let temp = tempfile::tempdir().unwrap();
        let memory = ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        std::fs::create_dir_all(&memory.root).unwrap();
        std::fs::write(memory.root.join("note.md"), "tracked").unwrap();
        let outside = temp.path().join("outside");
        std::fs::write(&outside, "outside").unwrap();
        std::os::unix::fs::symlink(&outside, memory.root.join("link.md")).unwrap();
        prepare_project_memory(&memory, "session").unwrap();
        assert_eq!(
            Record::load(&memory).unwrap().base.files,
            [("/note.md".into(), "tracked".into())].into()
        );
        assert_eq!(
            std::fs::read_link(memory.root.join("link.md")).unwrap(),
            outside
        );
        assert!(!memory.baseline_root.join("link.md").exists());
    }

    // Hard-won: 56bbaa82d: a consumed seed prevented restart after the replica was removed.
    #[test]
    fn restart_without_seed_recreates_replica_from_record_base() {
        let temp = tempfile::tempdir().unwrap();
        let memory = ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        let seed = mj_core::worker_launch::project_memory_seed_root(&memory.baseline_root);
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::write(seed.join("note.md"), "seed version").unwrap();
        ensure_project_memory_replica(&memory).unwrap();
        recover_project_memory(&memory).unwrap();
        assert!(!seed.exists());
        let seeded = snapshot_documents(&memory.root).unwrap();
        let (_, id, _) = snapshot(&memory, None, &seeded.version()).unwrap().unwrap();
        let updated = ProjectMemorySnapshot {
            files: [("/note.md".into(), "record version".into())].into(),
        };
        assert_eq!(
            apply(&memory, &id, updated.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        std::fs::remove_dir_all(&memory.root).unwrap();
        ensure_project_memory_replica(&memory).unwrap();
        recover_project_memory(&memory).unwrap();
        assert_eq!(snapshot_documents(&memory.root).unwrap(), updated);
        assert_eq!(Record::load(&memory).unwrap().base, updated);
        assert_eq!(
            std::fs::read_to_string(memory.baseline_root.join("note.md")).unwrap(),
            "seed version"
        );
    }

    #[test]
    fn a_retired_seed_is_swept_on_the_next_start() {
        let temp = tempfile::tempdir().unwrap();
        let memory = ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        let retired: Vec<_> = (0..3)
            .map(|index| {
                temp.path()
                    .join(format!(".retired-memory-seeds/stale-{index}"))
            })
            .collect();
        for path in &retired {
            std::fs::create_dir_all(path).unwrap();
            std::fs::write(path.join("note.md"), "stale").unwrap();
        }
        // A profile entry that merely shares a retired-looking prefix is
        // retained data and must survive.
        let retained = temp.path().join(".hel-memory-seed.retired-backup");
        std::fs::create_dir_all(&retained).unwrap();
        std::fs::write(retained.join("note.md"), "keep").unwrap();
        prepare_project_memory(&memory, "session").unwrap();
        for _ in 0..200 {
            if retired.iter().all(|path| !path.exists()) {
                break;
            }
            std::thread::sleep(std::time::Duration::from_millis(10));
        }
        for path in &retired {
            assert!(!path.exists(), "{} was not swept", path.display());
        }
        assert!(retained.join("note.md").exists());
    }

    #[test]
    fn a_retired_seed_is_never_reused_as_a_seed() {
        let temp = tempfile::tempdir().unwrap();
        let memory = ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        let retired = temp.path().join(".retired-memory-seeds/stale");
        std::fs::create_dir_all(&retired).unwrap();
        std::fs::write(retired.join("note.md"), "retired version").unwrap();
        ensure_project_memory_replica(&memory).unwrap();
        assert!(
            !memory.root.join("note.md").exists(),
            "the sibling retired directory must never be read as a seed"
        );
        assert!(Record::load(&memory).unwrap().base.files.is_empty());
    }

    #[test]
    fn a_consumed_seed_is_moved_out_of_the_seed_path() {
        let temp = tempfile::tempdir().unwrap();
        let seed = temp.path().join(".hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::write(seed.join("note.md"), "seed version").unwrap();
        retire_seed(&seed).unwrap();
        assert!(!seed.exists());
        assert!(temp.path().join(".retired-memory-seeds").is_dir());
    }

    #[cfg(unix)]
    #[test]
    fn a_symlinked_retired_seed_directory_is_not_followed() {
        let temp = tempfile::tempdir().unwrap();
        let memory = ProjectMemoryLaunchConfig {
            project_key: "test".into(),
            root: temp.path().join("replica"),
            baseline_root: temp.path().join("baseline"),
            repository_roots: Default::default(),
            mcp_delivery: Default::default(),
            history_socket: None,
        };
        let outside = temp.path().join("outside");
        std::fs::create_dir_all(&outside).unwrap();
        std::fs::write(outside.join("keep.md"), "keep").unwrap();
        std::os::unix::fs::symlink(&outside, temp.path().join(".retired-memory-seeds")).unwrap();
        prepare_project_memory(&memory, "session").unwrap();
        assert!(outside.join("keep.md").exists());
    }

    #[cfg(unix)]
    #[test]
    fn seed_retirement_does_not_need_to_read_the_profile_directory() {
        use std::os::unix::fs::PermissionsExt;
        // SAFETY: geteuid only reads the caller's effective user.
        if unsafe { libc::geteuid() } == 0 {
            return;
        }
        let temp = tempfile::tempdir().unwrap();
        let profile = temp.path().join("profile");
        std::fs::create_dir_all(&profile).unwrap();
        let seed = profile.join(".hel-memory-seed");
        std::fs::create_dir_all(&seed).unwrap();
        std::fs::write(seed.join("note.md"), "seed version").unwrap();
        std::fs::set_permissions(&profile, std::fs::Permissions::from_mode(0o300)).unwrap();
        let result = retire_seed(&seed);
        std::fs::set_permissions(&profile, std::fs::Permissions::from_mode(0o700)).unwrap();
        result.unwrap();
        assert!(!seed.exists());
    }

    #[test]
    fn missing_replica_without_seed_uses_legacy_baseline_or_empty_record() {
        for legacy in [true, false] {
            let temp = tempfile::tempdir().unwrap();
            let memory = ProjectMemoryLaunchConfig {
                project_key: "test".into(),
                root: temp.path().join("replica"),
                baseline_root: temp.path().join("baseline"),
                repository_roots: Default::default(),
                mcp_delivery: Default::default(),
                history_socket: None,
            };
            if legacy {
                std::fs::create_dir_all(&memory.baseline_root).unwrap();
                std::fs::write(memory.baseline_root.join("legacy.md"), "legacy").unwrap();
            }
            ensure_project_memory_replica(&memory).unwrap();
            recover_project_memory(&memory).unwrap();
            let expected = if legacy {
                ProjectMemorySnapshot {
                    files: [("/legacy.md".into(), "legacy".into())].into(),
                }
            } else {
                ProjectMemorySnapshot::default()
            };
            assert_eq!(snapshot_documents(&memory.root).unwrap(), expected);
            assert_eq!(Record::load(&memory).unwrap().base, expected);
            assert!(memory.baseline_root.join(RECORD_FILE).is_file());
            let mut canonical = expected.clone();
            canonical
                .files
                .insert("/canonical.md".into(), "canonical".into());
            let (base, id, replica) = snapshot(&memory, None, &canonical.version())
                .unwrap()
                .unwrap();
            let merged = mj_core::project_memory::merge_trees(&base, &canonical, &replica).tree;
            assert_eq!(
                apply(&memory, &id, merged.clone()),
                ProjectMemoryDeliveryOutcome::Delivered
            );
            assert_eq!(snapshot_documents(&memory.root).unwrap(), merged);
            assert_eq!(merged.files["/canonical.md"], "canonical");
        }
    }

    // Hard-won: 56bbaa82d: delivery deleted nested hidden files and symlinks outside the snapshot.
    #[test]
    fn delivery_preserves_untracked_nested_files_and_symlinks() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let nested = memory.root.join("nested");
        std::fs::create_dir_all(&nested).unwrap();
        std::fs::write(nested.join("note.md"), "old").unwrap();
        std::fs::write(nested.join("remove.md"), "remove").unwrap();
        std::fs::write(nested.join(".private"), "hidden data").unwrap();
        std::fs::create_dir(nested.join("empty-untracked")).unwrap();
        let outside = temp.path().join("outside");
        std::fs::write(&outside, "outside data").unwrap();
        std::os::unix::fs::symlink(&outside, nested.join("link")).unwrap();
        let (_, id, mut incoming) = handout(&memory, &canonical);
        incoming
            .files
            .insert("/nested/note.md".into(), "new".into());
        incoming
            .files
            .insert("/nested/added.md".into(), "added".into());
        incoming.files.remove("/nested/remove.md");
        assert_eq!(
            apply(&memory, &id, incoming),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        assert_eq!(
            std::fs::read_to_string(nested.join("note.md")).unwrap(),
            "new"
        );
        assert_eq!(
            std::fs::read_to_string(nested.join("added.md")).unwrap(),
            "added"
        );
        assert!(!nested.join("remove.md").exists());
        assert_eq!(
            std::fs::read_to_string(nested.join(".private")).unwrap(),
            "hidden data"
        );
        assert!(nested.join("empty-untracked").is_dir());
        assert_eq!(std::fs::read_link(nested.join("link")).unwrap(), outside);
        assert_eq!(std::fs::read_to_string(&outside).unwrap(), "outside data");
    }

    // Hard-won: 052101acf: a blank file blocked a canonical note indefinitely.
    #[test]
    fn delivery_overwrites_blank_untracked_file_without_recording_a_deletion() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("blank.md"), " \n").unwrap();
        let (_, id, mut incoming) = handout(&memory, &canonical);
        incoming
            .files
            .insert("/blank.md".into(), "canonical note".into());
        assert_eq!(
            apply(&memory, &id, incoming.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        assert_eq!(
            std::fs::read_to_string(memory.root.join("blank.md")).unwrap(),
            "canonical note"
        );
        let state = read_canonical_state(&canonical).unwrap();
        let (base, _, replica) = snapshot(&memory, None, &state.version).unwrap().unwrap();
        assert_eq!(base, incoming);
        assert_eq!(replica, incoming);
        assert_eq!(merge_trees(&base, &incoming, &replica).tree, incoming);
    }

    // Hard-won: 4bbaf2968: an empty directory left by a deleted note blocked a canonical file at that path.
    #[test]
    fn delivery_replaces_an_empty_directory_at_the_incoming_path() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::create_dir(memory.root.join("topic")).unwrap();
        let (_, id, mut incoming) = handout(&memory, &canonical);
        incoming
            .files
            .insert("/topic".into(), "canonical note".into());
        assert_eq!(
            apply(&memory, &id, incoming.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        assert_eq!(
            std::fs::read_to_string(memory.root.join("topic")).unwrap(),
            "canonical note"
        );
        assert_eq!(Record::load(&memory).unwrap().base, incoming);
    }

    // Hard-won: 7fbe96f3c: filesystem aliases let a base claim a note absent from the replica.
    #[test]
    fn delivery_verifies_replica_after_aliasing_writes() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, id, _) = handout(&memory, &canonical);
        let state = read_canonical_state(&canonical).unwrap();
        let mut incoming = state.tree.clone();
        // Distinct names keep this simulated alias portable to case-insensitive filesystems.
        incoming
            .files
            .insert("/dropped-alias.md".into(), "first".into());
        incoming
            .files
            .insert("/surviving-alias.md".into(), "second".into());
        assert_eq!(
            commit_canonical(&canonical, &state, "other", &incoming, None).unwrap(),
            SwapOutcome::Swapped
        );
        let outcome = deliver_with_apply(
            &memory,
            &id,
            incoming.clone(),
            incoming.version(),
            &Default::default(),
            |root, handout, tree| {
                let result = ProjectMemoryStore::new(root).apply_delivery(
                    handout,
                    tree,
                    mj_core::project_memory::MemoryApplyMode::Delivery,
                )?;
                // Simulate a filesystem where both writes address the same file.
                std::fs::remove_file(root.join("dropped-alias.md"))?;
                Ok(result)
            },
        )
        .unwrap();
        assert_eq!(outcome, ProjectMemoryDeliveryOutcome::Delivered);
        let record = Record::load(&memory).unwrap();
        assert!(!record.base.files.contains_key("/dropped-alias.md"));
        assert_eq!(record.base.files["/surviving-alias.md"], "second");
        let (base, next_id, replica) = handout(&memory, &canonical);
        assert!(!replica.files.contains_key("/dropped-alias.md"));
        assert_eq!(commit(&canonical, &base, &next_id, &replica), incoming);
        assert_eq!(read_canonical_state(&canonical).unwrap().tree, incoming);
    }

    // Hard-won: 052101acf: a symlink at an incoming path stopped recovery or deleted canonical memory.
    #[test]
    fn blocked_delivery_keeps_canonical_note_and_startup_recovers() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let target = temp.path().join("outside");
        std::fs::write(&target, "outside").unwrap();
        std::os::unix::fs::symlink(&target, memory.root.join("blocked.md")).unwrap();
        let (_, id, _) = handout(&memory, &canonical);
        let state = read_canonical_state(&canonical).unwrap();
        let mut incoming = state.tree.clone();
        incoming
            .files
            .insert("/blocked.md".into(), "canonical note".into());
        assert_eq!(
            commit_canonical(&canonical, &state, "other", &incoming, None).unwrap(),
            SwapOutcome::Swapped
        );
        assert_eq!(
            apply(&memory, &id, incoming.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        let record = Record::load(&memory).unwrap();
        assert!(!record.base.files.contains_key("/blocked.md"));
        assert!(record.base_version.is_none());
        for _ in 0..2 {
            let (base, next_id, replica) = handout(&memory, &canonical);
            assert!(!base.files.contains_key("/blocked.md"));
            assert!(!replica.files.contains_key("/blocked.md"));
            let merged = commit(&canonical, &base, &next_id, &replica);
            assert_eq!(merged, incoming);
            assert_eq!(
                apply(&memory, &next_id, merged),
                ProjectMemoryDeliveryOutcome::Delivered
            );
        }
        let (_, _, replica) = handout(&memory, &canonical);
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(incoming.clone());
        record.save(&memory).unwrap();
        prepare_project_memory(&memory, "session").unwrap();
        let record = Record::load(&memory).unwrap();
        assert!(record.incoming.is_none());
        assert_eq!(record.base, replica);
        assert_eq!(
            std::fs::read_link(memory.root.join("blocked.md")).unwrap(),
            target
        );
        assert_eq!(std::fs::read_to_string(target).unwrap(), "outside");
        assert_eq!(read_canonical_state(&canonical).unwrap().tree, incoming);
    }

    // Hard-won: 052101acf: replacing a tracked note with a link during recovery deleted canonical memory.
    #[test]
    fn recovery_of_tracked_note_obstructed_by_link_does_not_delete_canonical() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, id, _) = handout(&memory, &canonical);
        let state = read_canonical_state(&canonical).unwrap();
        let mut incoming = state.tree.clone();
        incoming
            .files
            .insert("/note.md".into(), "canonical update".into());
        assert_eq!(
            commit_canonical(&canonical, &state, "other", &incoming, None).unwrap(),
            SwapOutcome::Swapped
        );
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(incoming.clone());
        record.save(&memory).unwrap();
        let target = temp.path().join("outside");
        std::fs::write(&target, "outside").unwrap();
        std::fs::remove_file(memory.root.join("note.md")).unwrap();
        std::os::unix::fs::symlink(&target, memory.root.join("note.md")).unwrap();
        prepare_project_memory(&memory, "session").unwrap();
        let (base, next_id, replica) = handout(&memory, &canonical);
        assert_ne!(next_id, id);
        assert!(!base.files.contains_key("/note.md"));
        assert!(!replica.files.contains_key("/note.md"));
        assert_eq!(commit(&canonical, &base, &next_id, &replica), incoming);
        assert_eq!(read_canonical_state(&canonical).unwrap().tree, incoming);
        assert_eq!(
            std::fs::read_link(memory.root.join("note.md")).unwrap(),
            target
        );
    }

    // Hard-won: 052101acf: an I/O failure during pending delivery prevented worker startup.
    #[test]
    fn startup_continues_after_recovery_io_error_and_snapshot_retries() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, _, mut incoming) = handout(&memory, &canonical);
        incoming
            .files
            .insert("/foreign.md".into(), "foreign".into());
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(incoming.clone());
        record.save(&memory).unwrap();
        std::fs::remove_dir_all(&memory.root).unwrap();
        std::fs::write(&memory.root, "not a directory").unwrap();
        prepare_project_memory(&memory, "session").unwrap();
        assert_eq!(
            Record::load(&memory).unwrap().incoming,
            Some(incoming.clone())
        );
        std::fs::remove_file(&memory.root).unwrap();
        let (base, _, replica) = handout(&memory, &canonical);
        assert_eq!(base, incoming);
        assert_eq!(replica, incoming);
        assert!(Record::load(&memory).unwrap().incoming.is_none());
    }

    #[test]
    fn dirty_delivery_merges_edits_with_foreign_changes_on_next_round() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("local.md"), "first").unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        let mut state = read_canonical_state(&canonical).unwrap();
        let mut foreign = state.tree.clone();
        foreign
            .files
            .insert("/foreign.md".into(), "other session".into());
        assert_eq!(
            commit_canonical(&canonical, &state, "other", &foreign, Some("foreign")).unwrap(),
            SwapOutcome::Swapped
        );
        let merged = commit(&canonical, &base, &id, &replica);
        std::fs::write(memory.root.join("later.md"), "second").unwrap();
        assert_eq!(
            apply(&memory, &id, merged),
            ProjectMemoryDeliveryOutcome::Dirty
        );
        let (base, id, replica) = handout(&memory, &canonical);
        let merged = commit(&canonical, &base, &id, &replica);
        assert_eq!(
            apply(&memory, &id, merged.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        state = read_canonical_state(&canonical).unwrap();
        assert_eq!(state.tree, merged);
        assert_eq!(
            ProjectMemoryStore::new(&memory.root).snapshot().unwrap(),
            merged
        );
        assert!(
            merged.files.contains_key("/local.md")
                && merged.files.contains_key("/later.md")
                && merged.files.contains_key("/foreign.md")
        );
    }

    #[test]
    fn lost_delivery_promotes_the_absorbed_handout() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("note.md"), "edited\n").unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        commit(&canonical, &base, &id, &replica);
        let (new_base, new_id, new_replica) = handout(&memory, &canonical);
        assert_eq!(new_base, replica);
        assert_eq!(new_replica, replica);
        assert_ne!(new_id, id);
        assert_eq!(
            apply(&memory, &new_id, new_replica),
            ProjectMemoryDeliveryOutcome::Delivered
        );
    }

    #[test]
    fn interrupted_canonical_commit_reuses_handout_without_duplicate_edits() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("note.md"), "initial\nnew line\n").unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        let before = read_canonical_state(&canonical).unwrap();
        let abandoned = merge_trees(&base, &before.tree, &replica).tree;
        // A crash before rename leaves the canonical state and handout untouched.
        let (retry_base, retry_id, retry_replica) = handout(&memory, &canonical);
        assert_eq!(retry_id, id);
        let merged = commit(&canonical, &retry_base, &retry_id, &retry_replica);
        assert_eq!(merged, abandoned);
        assert_eq!(merged.files["/note.md"], "initial\nnew line\n");
    }

    #[test]
    fn blank_replica_documents_are_deletions_in_snapshot_and_delivery() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.baseline_root.join("legacy-empty.md"), "  \n").unwrap();
        std::fs::write(memory.root.join("note.md"), " \n\t").unwrap();
        std::fs::write(memory.root.join("new-empty.md"), "").unwrap();
        // Start with a legacy directory baseline so its blank documents are
        // subject to the same rule as files in the live replica.
        std::fs::remove_file(memory.baseline_root.join(RECORD_FILE)).unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        assert!(!base.files.contains_key("/legacy-empty.md"));
        assert!(!replica.files.contains_key("/note.md"));
        assert!(!replica.files.contains_key("/new-empty.md"));
        let merged = commit(&canonical, &base, &id, &replica);
        assert!(
            merged
                .files
                .values()
                .all(|content| is_memory_document(content))
        );
        assert_eq!(
            apply(&memory, &id, merged.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        assert_eq!(snapshot_documents(&memory.root).unwrap(), merged);
        assert_eq!(
            std::fs::read_to_string(memory.root.join("note.md")).unwrap(),
            " \n\t"
        );
        assert_eq!(
            std::fs::read_to_string(memory.root.join("new-empty.md")).unwrap(),
            ""
        );
    }

    #[test]
    fn startup_finishes_interrupted_delivery() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, id, mut replica) = handout(&memory, &canonical);
        replica.files.insert("/new.md".into(), "foreign".into());
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(replica.clone());
        record.save(&memory).unwrap();
        std::fs::remove_file(memory.root.join("note.md")).unwrap();
        recover_project_memory(&memory).unwrap();
        assert_eq!(
            ProjectMemoryStore::new(&memory.root).snapshot().unwrap(),
            replica
        );
        let record = Record::load(&memory).unwrap();
        assert_eq!(record.base, replica);
        assert!(record.handout.is_none() && record.incoming.is_none());
        assert_eq!(
            apply(&memory, &id, record.base),
            ProjectMemoryDeliveryOutcome::Stale
        );
    }

    #[test]
    fn failed_incoming_render_is_retried_before_snapshot() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, _, mut tree) = handout(&memory, &canonical);
        tree.files.insert("/foreign.md".into(), "foreign".into());
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(tree.clone());
        record.save(&memory).unwrap();
        std::fs::remove_dir_all(&memory.root).unwrap();
        std::fs::write(&memory.root, "blocks directory creation").unwrap();
        let state = read_canonical_state(&canonical).unwrap();
        assert!(snapshot(&memory, None, &state.version).is_err());
        assert_eq!(Record::load(&memory).unwrap().incoming, Some(tree.clone()));
        std::fs::remove_file(&memory.root).unwrap();
        let (base, _, replica) = handout(&memory, &canonical);
        assert_eq!(base, tree);
        assert_eq!(replica, tree);
        assert!(Record::load(&memory).unwrap().incoming.is_none());
    }

    // Hard-won: 844612f9f: retrying a failed delivery overwrote subsequent agent edits.
    #[test]
    fn failed_delivery_recovery_preserves_later_agent_edits() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("remaining.md"), "local old").unwrap();
        std::fs::write(memory.root.join("remove.md"), "remove old").unwrap();
        std::fs::write(memory.root.join("to-directory"), "old file").unwrap();
        std::fs::create_dir(memory.root.join("to-file")).unwrap();
        std::fs::write(memory.root.join("to-file/note.md"), "old child").unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        let mut incoming = replica.clone();
        incoming
            .files
            .insert("/note.md".into(), "remote note".into());
        incoming
            .files
            .insert("/remaining.md".into(), "remote remaining".into());
        incoming
            .files
            .insert("/foreign.md".into(), "foreign addition".into());
        incoming.files.remove("/remove.md");
        incoming.files.remove("/to-directory");
        incoming
            .files
            .insert("/to-directory/note.md".into(), "new child".into());
        incoming.files.remove("/to-file/note.md");
        incoming.files.insert("/to-file".into(), "new file".into());
        let state = read_canonical_state(&canonical).unwrap();
        assert_eq!(
            commit_canonical(&canonical, &state, "session", &incoming, Some(&id)).unwrap(),
            SwapOutcome::Swapped
        );
        let tools = Default::default();
        let failed = deliver_with_apply(
            &memory,
            &id,
            incoming.clone(),
            incoming.version(),
            &tools,
            |root, _handout, _incoming| {
                std::fs::write(root.join("note.md"), "remote note")?;
                std::fs::remove_file(root.join("remaining.md"))?;
                std::fs::remove_file(root.join("remove.md"))?;
                std::fs::remove_file(root.join("to-directory"))?;
                std::fs::remove_file(root.join("to-file/note.md"))?;
                anyhow::bail!("render failed after partial application")
            },
        );
        assert!(failed.is_err());
        let pending = Record::load(&memory).unwrap();
        assert_eq!(pending.incoming.as_ref(), Some(&incoming));
        assert_eq!(pending.handout.as_ref().unwrap().id, id);
        std::fs::write(memory.root.join("note.md"), "agent edit after failure").unwrap();
        std::fs::write(memory.root.join("agent-added.md"), "agent addition").unwrap();

        let state = read_canonical_state(&canonical).unwrap();
        let (recovered_base, _, recovered_replica) = snapshot(
            &memory,
            state.absorbed.get("session").map(String::as_str),
            &state.version,
        )
        .unwrap()
        .unwrap();
        let mut expected_base = incoming.clone();
        expected_base
            .files
            .insert("/note.md".into(), "initial\n".into());
        assert_eq!(recovered_base, expected_base);
        assert_eq!(
            recovered_replica.files["/note.md"],
            "agent edit after failure"
        );
        assert_eq!(recovered_replica.files["/agent-added.md"], "agent addition");
        assert_eq!(recovered_replica.files["/remaining.md"], "remote remaining");
        assert_eq!(recovered_replica.files["/foreign.md"], "foreign addition");
        assert_eq!(
            recovered_replica.files["/to-directory/note.md"],
            "new child"
        );
        assert_eq!(recovered_replica.files["/to-file"], "new file");
        assert!(!recovered_replica.files.contains_key("/remove.md"));
        let record = Record::load(&memory).unwrap();
        assert!(record.incoming.is_none());
        assert_eq!(record.base, expected_base);
        assert_eq!(record.handout.unwrap().tree, recovered_replica);
        assert_eq!(base.files["/note.md"], "initial\n");
    }

    // Hard-won: 844612f9f: a failed final record save caused recovery to overwrite later edits.
    #[test]
    fn recovery_after_record_save_failure_preserves_later_agent_edits() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::create_dir(memory.root.join("becomes-file")).unwrap();
        std::fs::write(memory.root.join("becomes-file/note.md"), "old child").unwrap();
        std::fs::write(memory.root.join("becomes-directory"), "old file").unwrap();
        let (_, id, mut incoming) = handout(&memory, &canonical);
        incoming.files.insert("/note.md".into(), "delivered".into());
        incoming.files.remove("/becomes-file/note.md");
        incoming
            .files
            .insert("/becomes-file".into(), "new file".into());
        incoming.files.remove("/becomes-directory");
        incoming
            .files
            .insert("/becomes-directory/note.md".into(), "new child".into());
        incoming
            .files
            .insert("/foreign.md".into(), "foreign".into());
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(incoming.clone());
        record.save(&memory).unwrap();
        let handout =
            mj_core::project_memory::prepare_memory_tree(&record.handout.as_ref().unwrap().tree)
                .unwrap();
        let delivered = mj_core::project_memory::prepare_memory_tree(&incoming).unwrap();
        ProjectMemoryStore::new(&memory.root)
            .apply_delivery(
                &handout,
                &delivered,
                mj_core::project_memory::MemoryApplyMode::Delivery,
            )
            .unwrap();
        // The final record save fails: the persisted record still has the
        // handout and incoming, although rendering completed.
        std::fs::write(memory.root.join("note.md"), "later edit").unwrap();
        std::fs::write(memory.root.join("new.md"), "later addition").unwrap();
        let state = read_canonical_state(&canonical).unwrap();
        let (base, _, replica) = snapshot(&memory, Some(&id), &state.version)
            .unwrap()
            .unwrap();
        let mut expected_base = incoming.clone();
        expected_base
            .files
            .insert("/note.md".into(), "initial\n".into());
        assert_eq!(base, expected_base);
        assert_eq!(replica.files["/note.md"], "later edit");
        assert_eq!(replica.files["/new.md"], "later addition");
        assert_eq!(replica.files["/foreign.md"], "foreign");
        assert_eq!(replica.files["/becomes-file"], "new file");
        assert_eq!(replica.files["/becomes-directory/note.md"], "new child");
        assert!(Record::load(&memory).unwrap().incoming.is_none());
    }

    // Hard-won: 844612f9f: Busy was checked before delivery validation and record preparation.
    #[test]
    fn delivery_validates_before_reporting_a_busy_tool() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, id, replica) = handout(&memory, &canonical);
        let tools = mj_core::activity::ToolsInFlight::default();
        let call: agent_client_protocol::v1::schema::SessionUpdate = serde_json::from_value(serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"live", "title":"write", "kind":"execute", "status":"in_progress"})).unwrap();
        tools.observe_for_owner(&call, 1, mj_core::activity::ForegroundOwner::Unowned);
        let invalid = ProjectMemorySnapshot {
            files: [("/invalid/".into(), "content".into())].into(),
        };
        assert!(deliver(&memory, &id, invalid.clone(), invalid.version(), &tools).is_err());
        let record_path = memory.baseline_root.join(RECORD_FILE);
        let record_bytes = std::fs::read(&record_path).unwrap();
        std::fs::write(&record_path, "invalid record").unwrap();
        assert!(deliver(&memory, &id, replica.clone(), replica.version(), &tools).is_err());
        std::fs::write(&record_path, record_bytes).unwrap();
        assert_eq!(
            deliver(&memory, &id, replica.clone(), replica.version(), &tools).unwrap(),
            ProjectMemoryDeliveryOutcome::Busy
        );
        assert_eq!(
            ProjectMemoryStore::new(&memory.root).snapshot().unwrap(),
            replica
        );
        assert!(Record::load(&memory).unwrap().incoming.is_none());
    }

    // Hard-won: 1e7e59c0d: a busy tool's edits were overwritten by pending delivery recovery.
    #[test]
    fn busy_delivery_does_not_finish_pending_incoming() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        let (_, id, mut incoming) = handout(&memory, &canonical);
        incoming.files.insert("/note.md".into(), "incoming".into());
        let mut record = Record::load(&memory).unwrap();
        record.incoming = Some(incoming.clone());
        record.save(&memory).unwrap();
        let tools = mj_core::activity::ToolsInFlight::default();
        let call: agent_client_protocol::v1::schema::SessionUpdate = serde_json::from_value(serde_json::json!({"sessionUpdate":"tool_call", "toolCallId":"live", "title":"write", "kind":"execute", "status":"in_progress"})).unwrap();
        tools.observe_for_owner(&call, 1, mj_core::activity::ForegroundOwner::Unowned);
        assert_eq!(
            deliver(&memory, &id, incoming.clone(), incoming.version(), &tools).unwrap(),
            ProjectMemoryDeliveryOutcome::Busy
        );
        assert_eq!(
            std::fs::read_to_string(memory.root.join("note.md")).unwrap(),
            "initial\n"
        );
        assert_eq!(Record::load(&memory).unwrap().incoming, Some(incoming));
    }

    #[test]
    fn foreign_deletion_does_not_resurrect_a_previously_pushed_edit() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("note.md"), "edited\n").unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        let merged = commit(&canonical, &base, &id, &replica);
        assert_eq!(
            apply(&memory, &id, merged),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        let state = read_canonical_state(&canonical).unwrap();
        let mut deleted = state.tree.clone();
        deleted.files.remove("/note.md");
        assert_eq!(
            commit_canonical(&canonical, &state, "other", &deleted, Some("delete")).unwrap(),
            SwapOutcome::Swapped
        );
        let (base, id, replica) = handout(&memory, &canonical);
        let merged = commit(&canonical, &base, &id, &replica);
        assert_eq!(
            apply(&memory, &id, merged),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        assert!(!memory.root.join("note.md").exists());
    }

    #[tokio::test]
    async fn checkpoint_preempts_turn_sync_and_finishes_its_committed_handout() {
        let temp = tempfile::tempdir().unwrap();
        let (memory, canonical) = setup(temp.path());
        std::fs::write(memory.root.join("note.md"), "edited\n").unwrap();
        let slot = std::sync::Arc::new(mj_core::recovery_gate::ProjectMemorySyncSlot::default());
        let (guard, cancel) = slot.start_turn().unwrap();
        let (ready, started) = tokio::sync::oneshot::channel();
        let turn_memory = memory.clone();
        let turn_canonical = canonical.clone();
        let turn = mj_core::runtime::spawn(async move {
            let _guard = guard;
            let (base, id, replica) = handout(&turn_memory, &turn_canonical);
            commit(&turn_canonical, &base, &id, &replica);
            ready.send(()).unwrap();
            cancel.cancelled().await;
        });
        started.await.unwrap();
        let _checkpoint = slot.checkpoint().await;
        turn.await.unwrap();
        let (base, id, replica) = handout(&memory, &canonical);
        let merged = commit(&canonical, &base, &id, &replica);
        assert_eq!(
            apply(&memory, &id, merged.clone()),
            ProjectMemoryDeliveryOutcome::Delivered
        );
        assert_eq!(read_canonical_state(&canonical).unwrap().tree, merged);
        assert_eq!(
            ProjectMemoryStore::new(&memory.root).snapshot().unwrap(),
            merged
        );
        assert_eq!(Record::load(&memory).unwrap().base, merged);
    }
}
