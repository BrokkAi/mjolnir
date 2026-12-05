use super::*;
use base64::Engine as _;
use mj_core::archive::{NativeArtifact, NativeArtifactData, archive_path_text};
use mj_core::relay::{
    GitCapture, KnownFile, RepositoryGitCapture, SyncFile, SyncRepository, SyncType,
    SyncWorkerFields,
};
use std::io::{Read, Seek, SeekFrom};
use std::sync::atomic::{AtomicU64, Ordering};

static NEXT_PREPARE: AtomicU64 = AtomicU64::new(1);

pub(super) struct PreparedSync {
    id: String,
    directory: PathBuf,
    paths: BTreeMap<String, PathBuf>,
    _permit: tokio::sync::OwnedMutexGuard<()>,
}

impl Drop for PreparedSync {
    fn drop(&mut self) {
        if let Err(error) = std::fs::remove_dir_all(&self.directory)
            && error.kind() != std::io::ErrorKind::NotFound
        {
            tracing::warn!(%error, path = %self.directory.display(), "remove live sync staging");
        }
    }
}

pub(super) fn prepare(
    root: &Path,
    known: Vec<KnownFile>,
    repositories: Vec<SyncRepository>,
    report_directories: Option<Vec<PathBuf>>,
    fields: SyncWorkerFields,
    native_id: Option<String>,
    permit: tokio::sync::OwnedMutexGuard<()>,
) -> Result<(PreparedSync, RelayResponsePayload)> {
    let id = format!(
        "{}-{}",
        std::process::id(),
        NEXT_PREPARE.fetch_add(1, Ordering::Relaxed)
    );
    let directory = root.join("sync-staging").join(&id);
    std::fs::create_dir_all(&directory)?;
    let mut prepared = PreparedSync {
        id: id.clone(),
        directory,
        paths: BTreeMap::new(),
        _permit: permit,
    };
    let mut launch = WorkerLaunchConfig::read(&root.join("launch.json"))?;
    super::initialize_launch_environment(&mut launch, &std::env::current_dir()?);
    launch.harness_home = super::super::credential_endpoint(&launch)
        .map_err(anyhow::Error::msg)?
        .home;
    let mut files = Vec::new();
    let ordinal = fields.ordinal;
    let fields_path = prepared.directory.join("fields-source.json");
    std::fs::write(&fields_path, serde_json::to_vec(&fields)?)?;
    add_file(
        &mut prepared,
        &mut files,
        &known,
        "fields.json".into(),
        &fields_path,
        SyncType::WholeFile,
    )?;
    let derived = prepared.directory.join("derived");
    std::fs::create_dir_all(&derived)?;
    if let Some(native_id) = native_id {
        let selected = mj_checkpoint::checkpoint::collect_native_sync_artifacts(
            launch.harness,
            &launch.harness_home,
            &native_id,
            true,
            &derived,
        )?;
        for item in selected {
            add_artifact(
                &mut prepared,
                &mut files,
                &known,
                item.artifact,
                item.sync_type,
                item.derived,
            )?;
        }
        if launch.harness == HarnessKind::Codex
            && let Some(goal) =
                crate::checkpoint::codex_goal::collect(&launch.harness_home, &native_id)?
        {
            add_artifact(
                &mut prepared,
                &mut files,
                &known,
                goal,
                SyncType::WholeFile,
                true,
            )?;
        }
    }
    let (supplemental, _omissions) =
        mj_checkpoint::checkpoint::collect_checkpoint_supplemental_artifacts(
            root,
            &launch.harness_home,
            &launch.cwd,
            report_directories.as_deref(),
        )?;
    for artifact in supplemental {
        let path = format!(
            "{}{}",
            mj_core::relay::LIVE_SYNC_NATIVE_PREFIX,
            archive_path_text(&artifact.relative_path)?
        );
        if !prepared.paths.contains_key(&path) {
            add_artifact(
                &mut prepared,
                &mut files,
                &known,
                artifact,
                SyncType::WholeFile,
                true,
            )?;
        }
    }
    let mut git = Vec::new();
    for repository in repositories {
        let id = repository.id;
        anyhow::ensure!(
            id.is_empty()
                || (Path::new(&id).components().count() == 1
                    && matches!(
                        Path::new(&id).components().next(),
                        Some(std::path::Component::Normal(_))
                    )),
            "invalid repository id"
        );
        let prefix = if id.is_empty() {
            "git".to_owned()
        } else {
            format!("git/{id}")
        };
        let capture = if launch.is_managed_subagent() {
            GitCapture::Borrowed
        } else {
            let base = prepared.directory.join(format!("capture-{}", git.len()));
            let checkout_path =
                if repository.primary && launch.cwd.starts_with(&repository.checkout) {
                    &launch.cwd
                } else {
                    &repository.checkout
                };
            let pack = base.with_extension("pack");
            match mj_checkpoint::snapshot::checkout_location(
                &mj_checkpoint::archive::SystemGit,
                checkout_path,
            )
            .and_then(|(checkout, subdirectory)| {
                use mj_core::relay::protocol::AcceptedOrigin;
                let has_origin = || {
                    mj_checkpoint::snapshot::live_checkout_has_origin(
                        &mj_checkpoint::archive::SystemGit,
                        &checkout,
                    )
                };
                let (origin_override, required) = match repository.accepted_origin {
                    AcceptedOrigin::NotAccepted => {
                        if repository.cutoff.is_none()
                            && repository.origin_override.is_none()
                            && !has_origin()?
                        {
                            return Ok((None, subdirectory, checkout));
                        }
                        (repository.origin_override, false)
                    }
                    AcceptedOrigin::Url(origin) => (Some(origin), true),
                    AcceptedOrigin::NoOrigin if repository.cutoff.is_none() => {
                        return Ok((None, subdirectory, checkout));
                    }
                    AcceptedOrigin::NoOrigin => (None, false),
                    AcceptedOrigin::PresentUrlUnknown => {
                        anyhow::ensure!(
                            has_origin()?,
                            "the origin observed at acceptance is no longer configured"
                        );
                        (None, true)
                    }
                };
                let snapshot =
                    mj_checkpoint::snapshot::capture_live_workspace_snapshot_with_cutoff(
                        &mj_checkpoint::archive::SystemGit,
                        &checkout,
                        &pack,
                        origin_override,
                        Some(&launch.session_id),
                        repository.cutoff,
                        required,
                    )?;
                anyhow::ensure!(
                    !required || !snapshot.remote_refs_stale,
                    "the origin observed at acceptance is unreachable"
                );
                Ok((Some(snapshot), subdirectory, checkout))
            }) {
                Ok((None, _, checkout)) => GitCapture::Retained { checkout },
                Ok((Some(snapshot), subdirectory, _)) => {
                    let metadata = base.with_extension("json");
                    std::fs::write(&metadata, serde_json::to_vec(&snapshot.metadata)?)?;
                    add_file(
                        &mut prepared,
                        &mut files,
                        &known,
                        format!("{prefix}/metadata.json"),
                        &metadata,
                        SyncType::WholeFile,
                    )?;
                    let checkout = base.with_extension("checkout.json");
                    std::fs::write(
                        &checkout,
                        serde_json::to_vec(
                            &serde_json::json!({"checkout_subdirectory": subdirectory}),
                        )?,
                    )?;
                    add_file(
                        &mut prepared,
                        &mut files,
                        &known,
                        format!("{prefix}/checkout.json"),
                        &checkout,
                        SyncType::WholeFile,
                    )?;
                    if let Some(pack) = snapshot.pack {
                        add_file(
                            &mut prepared,
                            &mut files,
                            &known,
                            format!("{prefix}/pack"),
                            &pack,
                            SyncType::WholeFile,
                        )?;
                    }
                    GitCapture::Captured
                }
                Err(error) => GitCapture::Failed {
                    error: format!("{error:#}"),
                },
            }
        };
        git.push(RepositoryGitCapture { id, capture });
    }
    mj_core::test_hooks::reach_test_hook("live_sync_worker_prepared")?;
    Ok((
        prepared,
        RelayResponsePayload::SyncPrepared {
            prepare_id: id,
            files,
            worker_fields_ordinal: ordinal,
            git,
        },
    ))
}

fn add_artifact(
    prepared: &mut PreparedSync,
    files: &mut Vec<SyncFile>,
    known: &[KnownFile],
    artifact: NativeArtifact,
    sync_type: SyncType,
    derived: bool,
) -> Result<()> {
    let path = format!(
        "{}{}",
        mj_core::relay::LIVE_SYNC_NATIVE_PREFIX,
        archive_path_text(&artifact.relative_path)?
    );
    let source = match artifact.data {
        NativeArtifactData::File(path) => path,
        NativeArtifactData::Bytes(bytes) => {
            let path = prepared.directory.join(format!("source-{}", files.len()));
            std::fs::write(&path, bytes)?;
            path
        }
    };
    if sync_type == SyncType::SqlitePages && !derived {
        anyhow::ensure!(
            !prepared.paths.contains_key(&path),
            "duplicate live sync path {path}"
        );
        let staged = prepared.directory.join(format!("file-{}", files.len()));
        let file = mj_checkpoint::live_sync::prepare_sqlite_direct(
            path.clone(),
            &source,
            &staged,
            known.iter().find(|k| k.path == path),
        )?;
        prepared.paths.insert(path, file.read_path);
        files.push(file.file);
        Ok(())
    } else {
        add_file(prepared, files, known, path, &source, sync_type)
    }
}

fn add_file(
    prepared: &mut PreparedSync,
    files: &mut Vec<SyncFile>,
    known: &[KnownFile],
    path: String,
    source: &Path,
    sync_type: SyncType,
) -> Result<()> {
    anyhow::ensure!(
        !prepared.paths.contains_key(&path),
        "duplicate live sync path {path}"
    );
    let staged = prepared.directory.join(format!("file-{}", files.len()));
    let file = mj_checkpoint::live_sync::prepare_file(
        path.clone(),
        source,
        &staged,
        sync_type,
        known.iter().find(|k| k.path == path),
    )?;
    prepared.paths.insert(path, file.read_path);
    files.push(file.file);
    Ok(())
}

pub(super) fn read(
    prepared: &PreparedSync,
    id: &str,
    file: &str,
    offset: u64,
    len: u64,
) -> Result<RelayResponsePayload> {
    anyhow::ensure!(prepared.id == id, "unknown prepare id");
    anyhow::ensure!(
        len <= mj_core::relay::RELAY_REPLAY_BYTE_BUDGET as u64,
        "range exceeds relay frame budget"
    );
    let path = prepared.paths.get(file).context("unknown sync file")?;
    let mut input = NativeArtifactData::open_file(path)?;
    let end = offset.checked_add(len).context("range overflow")?;
    anyhow::ensure!(end <= input.metadata()?.len(), "range exceeds file");
    input.seek(SeekFrom::Start(offset))?;
    let mut bytes = vec![0; usize::try_from(len)?];
    input.read_exact(&mut bytes)?;
    Ok(RelayResponsePayload::SyncRange {
        data: base64::engine::general_purpose::STANDARD.encode(bytes),
    })
}

pub(super) fn release(prepared: &PreparedSync, id: &str) -> Result<RelayResponsePayload> {
    anyhow::ensure!(prepared.id == id, "unknown prepare id");
    std::fs::remove_dir_all(&prepared.directory).context("remove live sync staging")?;
    Ok(RelayResponsePayload::SyncReleased)
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::relay::{KnownFileState, SyncFileDelta};
    use sha2::{Digest, Sha256};

    fn git(dir: &Path, args: &[&str]) {
        let output = std::process::Command::new("git")
            .current_dir(dir)
            .args(args)
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "git {args:?}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[tokio::test]
    async fn multi_repo_live_sync_worker_prepare_read_release_real_files() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path().join("worker");
        let home = temp.path().join("home");
        let repo = temp.path().join("repo");
        let origin = temp.path().join("origin.git");
        std::fs::create_dir_all(&root).unwrap();
        std::fs::create_dir_all(&repo).unwrap();
        git(temp.path(), &["init", "--bare", origin.to_str().unwrap()]);
        git(&repo, &["init", "-b", "main"]);
        git(&repo, &["config", "user.email", "test@example.org"]);
        git(&repo, &["config", "user.name", "Test"]);
        git(
            &repo,
            &["remote", "add", "origin", origin.to_str().unwrap()],
        );
        std::fs::write(repo.join("file"), "initial").unwrap();
        git(&repo, &["add", "file"]);
        git(&repo, &["commit", "-m", "initial"]);
        git(&repo, &["push", "origin", "main"]);
        let second_repo = temp.path().join("second-repo");
        git(
            temp.path(),
            &[
                "clone",
                "--branch",
                "main",
                origin.to_str().unwrap(),
                second_repo.to_str().unwrap(),
            ],
        );
        git(&second_repo, &["config", "user.email", "test@example.org"]);
        git(&second_repo, &["config", "user.name", "Test"]);
        std::fs::write(second_repo.join("second"), "new work").unwrap();
        git(&second_repo, &["add", "second"]);
        git(&second_repo, &["commit", "-m", "second"]);
        std::fs::write(repo.join("committed"), "new work").unwrap();
        git(&repo, &["add", "committed"]);
        git(&repo, &["commit", "-m", "primary"]);
        let repositories = vec![
            SyncRepository {
                id: "primary".into(),
                checkout: repo.clone(),
                primary: true,
                origin_override: None,
                accepted_origin: Default::default(),
                cutoff: None,
            },
            SyncRepository {
                id: "second".into(),
                checkout: second_repo,
                primary: false,
                origin_override: None,
                accepted_origin: Default::default(),
                cutoff: None,
            },
        ];
        let subdirectory = repo.join("nested");
        std::fs::create_dir_all(&subdirectory).unwrap();
        std::fs::write(repo.join("file"), "edited outside nested cwd").unwrap();
        let id = "session-a";
        let log = home.join(format!(
            "antigravity-cli/brain/{id}/.system_generated/logs/transcript.jsonl"
        ));
        std::fs::create_dir_all(log.parent().unwrap()).unwrap();
        let original = vec![b'x'; 100_000];
        std::fs::write(&log, &original).unwrap();
        let db = home.join(format!("antigravity-cli/conversations/{id}.db"));
        std::fs::create_dir_all(db.parent().unwrap()).unwrap();
        let conn = rusqlite::Connection::open(&db).unwrap();
        conn.execute_batch("CREATE TABLE steps (idx INTEGER PRIMARY KEY, value TEXT); INSERT INTO steps VALUES (1, 'saved');").unwrap();
        let launch = serde_json::json!({"session_id": id, "harness": "antigravity", "harness_home": home, "bridge_command": "bridge", "bridge_args": [], "environment": {}, "cwd": subdirectory, "execution_policy": "configured_approvals"});
        std::fs::write(
            root.join("launch.json"),
            serde_json::to_vec(&launch).unwrap(),
        )
        .unwrap();
        let relay = DurableRelay::open(&root, id, "fixture").unwrap();
        let fields = relay.live_sync_fields().unwrap();
        let ordinal = fields.ordinal;
        let lock = Arc::new(tokio::sync::Mutex::new(()));
        let (first, reply) = prepare(
            &root,
            vec![],
            repositories.clone(),
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        let RelayResponsePayload::SyncPrepared {
            prepare_id,
            files,
            worker_fields_ordinal,
            git: first_git,
        } = reply
        else {
            panic!()
        };
        assert_eq!(worker_fields_ordinal, ordinal);
        assert!(
            first_git
                .iter()
                .all(|capture| matches!(capture.capture, GitCapture::Captured))
        );
        for id in ["primary", "second"] {
            for name in ["metadata.json", "checkout.json", "pack"] {
                assert!(first.paths.contains_key(&format!("git/{id}/{name}")));
            }
        }
        let checkout: serde_json::Value = serde_json::from_slice(
            &std::fs::read(&first.paths["git/primary/checkout.json"]).unwrap(),
        )
        .unwrap();
        assert_eq!(checkout["checkout_subdirectory"], "nested");
        let metadata: mj_core::archive::WorkspaceSnapshotMetadata = serde_json::from_slice(
            &std::fs::read(&first.paths["git/primary/metadata.json"]).unwrap(),
        )
        .unwrap();
        let state = metadata.working_state.expect("the root edit is captured");
        let output = std::process::Command::new("git")
            .current_dir(&repo)
            .args(["show", &format!("{state}:file")])
            .output()
            .unwrap();
        assert!(output.status.success());
        assert_eq!(output.stdout, b"edited outside nested cwd");
        let fields_data = read(
            &first,
            &prepare_id,
            "fields.json",
            0,
            std::fs::metadata(first.paths.get("fields.json").unwrap())
                .unwrap()
                .len(),
        )
        .unwrap();
        let RelayResponsePayload::SyncRange { data } = fields_data else {
            panic!()
        };
        let captured: SyncWorkerFields = serde_json::from_slice(
            &base64::engine::general_purpose::STANDARD
                .decode(data)
                .unwrap(),
        )
        .unwrap();
        assert_eq!(captured, fields);
        let log_file = files
            .iter()
            .find(|f| f.path.ends_with("transcript.jsonl"))
            .unwrap();
        let RelayResponsePayload::SyncRange { data } = read(
            &first,
            &prepare_id,
            &log_file.path,
            0,
            original.len() as u64,
        )
        .unwrap() else {
            panic!()
        };
        assert_eq!(
            base64::engine::general_purpose::STANDARD
                .decode(data)
                .unwrap(),
            original
        );
        let db_file = files.iter().find(|f| f.path.ends_with(".db")).unwrap();
        let SyncFileDelta::Pages {
            page_size,
            page_count,
            ..
        } = db_file.delta
        else {
            panic!()
        };
        let RelayResponsePayload::SyncRange { data } = read(
            &first,
            &prepare_id,
            &db_file.path,
            0,
            u64::from(page_size) * u64::from(page_count),
        )
        .unwrap() else {
            panic!()
        };
        let restored = temp.path().join("restored.db");
        std::fs::write(
            &restored,
            base64::engine::general_purpose::STANDARD
                .decode(data)
                .unwrap(),
        )
        .unwrap();
        let value: String = rusqlite::Connection::open(restored)
            .unwrap()
            .query_row("SELECT value FROM steps", [], |r| r.get(0))
            .unwrap();
        assert_eq!(value, "saved");
        let known = KnownFile {
            path: log_file.path.clone(),
            sync_type: log_file.sync_type,
            inode: log_file.inode.clone(),
            state: KnownFileState::Append {
                len: original.len() as u64,
                tail_sha256: mj_core::hex::lower_hex(Sha256::digest(
                    &original[original.len() - 65536..],
                )),
            },
        };
        let staging = first.directory.clone();
        assert!(release(&first, &prepare_id).is_ok());
        drop(first);
        assert!(!staging.exists());
        use std::io::Write;
        std::fs::OpenOptions::new()
            .append(true)
            .open(&log)
            .unwrap()
            .write_all(b"new bytes")
            .unwrap();
        let (second, reply) = prepare(
            &root,
            vec![known],
            vec![],
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        let RelayResponsePayload::SyncPrepared {
            prepare_id: second_id,
            files,
            git: second_git,
            ..
        } = reply
        else {
            panic!()
        };
        assert!(second_git.is_empty());
        assert!(files.iter().any(|file| file.path == "fields.json"));
        assert!(files.iter().all(|file| !file.path.starts_with("git/")));
        assert!(read(&second, &prepare_id, "fields.json", 0, 0).is_err());
        let file = files
            .iter()
            .find(|f| f.path.ends_with("transcript.jsonl"))
            .unwrap();
        assert!(matches!(
            file.delta,
            SyncFileDelta::Append {
                from: 100_000,
                to: 100_009,
                ..
            }
        ));
        let RelayResponsePayload::SyncRange { data } =
            read(&second, &second_id, &file.path, 100_000, 9).unwrap()
        else {
            panic!()
        };
        assert_eq!(
            base64::engine::general_purpose::STANDARD
                .decode(data)
                .unwrap(),
            b"new bytes"
        );
        drop(second);
        // A local-only checkout survives Restart in place; no Git part may be
        // sent as if it could reconstruct that checkout elsewhere.
        git(&repositories[1].checkout, &["remote", "remove", "origin"]);
        let (retained, reply) = prepare(
            &root,
            vec![],
            repositories.clone(),
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        let RelayResponsePayload::SyncPrepared {
            git: retained_git, ..
        } = reply
        else {
            panic!()
        };
        assert!(retained_git.iter().any(|entry| entry.id == "second"
            && entry.capture
                == GitCapture::Retained {
                    checkout: repositories[1].checkout.clone()
                }));
        assert!(
            !retained
                .paths
                .keys()
                .any(|path| path.starts_with("git/second/"))
        );
        drop(retained);
        let mut accepted = repositories.clone();
        accepted[1].accepted_origin =
            mj_core::relay::protocol::AcceptedOrigin::Url(origin.to_string_lossy().into_owned());
        let (with_origin, reply) = prepare(
            &root,
            vec![],
            accepted.clone(),
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        assert!(
            matches!(reply, RelayResponsePayload::SyncPrepared { ref git, .. } if git.iter().any(|entry| entry.id == "second" && entry.capture == GitCapture::Captured))
        );
        drop(with_origin);
        git(
            &repositories[1].checkout,
            &["remote", "add", "origin", origin.to_str().unwrap()],
        );
        accepted[1].accepted_origin = mj_core::relay::protocol::AcceptedOrigin::NoOrigin;
        let (without_origin, reply) = prepare(
            &root,
            vec![],
            accepted,
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        assert!(
            matches!(reply, RelayResponsePayload::SyncPrepared { ref git, .. } if git.iter().any(|entry| entry.id == "second" && matches!(entry.capture, GitCapture::Retained { .. })))
        );
        drop(without_origin);
        let mut cutoff = repositories.clone();
        cutoff[1].accepted_origin = mj_core::relay::protocol::AcceptedOrigin::NoOrigin;
        cutoff[1].cutoff = Some(Vec::new());
        let (cutoff_sync, reply) = prepare(
            &root,
            vec![],
            cutoff,
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        assert!(
            matches!(reply, RelayResponsePayload::SyncPrepared { ref git, .. } if git.iter().any(|entry| entry.id == "second" && entry.capture == GitCapture::Captured))
        );
        drop(cutoff_sync);
        git(&repositories[1].checkout, &["remote", "remove", "origin"]);
        let mut unknown = repositories.clone();
        unknown[1].accepted_origin = mj_core::relay::protocol::AcceptedOrigin::PresentUrlUnknown;
        let (failed, reply) = prepare(
            &root,
            vec![],
            unknown,
            None,
            fields.clone(),
            Some(id.into()),
            lock.clone().lock_owned().await,
        )
        .unwrap();
        assert!(
            matches!(reply, RelayResponsePayload::SyncPrepared { ref git, .. } if git.iter().any(|entry| entry.id == "second" && matches!(entry.capture, GitCapture::Failed { .. })))
        );
        drop(failed);
        let mut borrowed = launch;
        borrowed["environment"][mj_core::worker_launch::SESSION_MANAGED_SUBAGENT_ENV] = "1".into();
        borrowed["handback_tool"] = true.into();
        let report = temp.path().join("previous-layout/child-a");
        std::fs::create_dir_all(&report).unwrap();
        std::fs::write(
            report.join("report.txt"),
            "report from the owned environment",
        )
        .unwrap();
        std::fs::write(
            root.join("launch.json"),
            serde_json::to_vec(&borrowed).unwrap(),
        )
        .unwrap();
        let (third, reply) = prepare(
            &root,
            vec![],
            vec![],
            Some(vec![report]),
            fields,
            Some(id.into()),
            lock.lock_owned().await,
        )
        .unwrap();
        assert!(matches!(
            reply,
            RelayResponsePayload::SyncPrepared { ref git, .. } if git.is_empty()
        ));
        assert!(matches!(
            reply,
            RelayResponsePayload::SyncPrepared { ref files, .. }
                if files.iter().any(|file| file.path == "native/mj-agent-reports/child-a/report.txt")
        ));
        let RelayResponsePayload::SyncPrepared { ref prepare_id, .. } = reply else {
            unreachable!()
        };
        let RelayResponsePayload::SyncRange { data } = read(
            &third,
            prepare_id,
            "native/mj-agent-reports/child-a/report.txt",
            0,
            "report from the owned environment".len() as u64,
        )
        .unwrap() else {
            panic!("expected report bytes")
        };
        assert_eq!(
            base64::engine::general_purpose::STANDARD
                .decode(data)
                .unwrap(),
            b"report from the owned environment"
        );
        drop(third);
        let stale = root.join("sync-staging/stale/file");
        std::fs::create_dir_all(stale.parent().unwrap()).unwrap();
        std::fs::write(&stale, "stale").unwrap();
        super::super::clear_sync_staging(&root).unwrap();
        assert!(!stale.exists());
        let relay = Arc::new(RelayCell::new(relay));
        let mut active = None;
        let mut other = None;
        let envelope = |request| RelayRequestEnvelope {
            request_id: "test".into(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request,
        };
        let reply = super::super::live_sync_response(
            &relay,
            envelope(RelayRequest::PrepareSync {
                known: vec![],
                repositories: vec![],
                report_directories: None,
            }),
            &mut active,
        )
        .await;
        let RelayResponseBody::Ok {
            payload: RelayResponsePayload::SyncPrepared { prepare_id, .. },
        } = reply.body
        else {
            panic!("{reply:?}")
        };
        let rejected = super::super::live_sync_response(
            &relay,
            envelope(RelayRequest::PrepareSync {
                known: vec![],
                repositories: vec![],
                report_directories: None,
            }),
            &mut other,
        )
        .await;
        assert!(matches!(rejected.body, RelayResponseBody::Error { .. }));
        let release = super::super::live_sync_response(
            &relay,
            envelope(RelayRequest::ReleaseSync {
                prepare_id: prepare_id.clone(),
            }),
            &mut active,
        )
        .await;
        assert!(matches!(
            release.body,
            RelayResponseBody::Ok {
                payload: RelayResponsePayload::SyncReleased
            }
        ));
        let read = super::super::live_sync_response(
            &relay,
            envelope(RelayRequest::ReadSyncRange {
                prepare_id,
                file: "fields.json".into(),
                offset: 0,
                len: 1,
            }),
            &mut active,
        )
        .await;
        assert!(matches!(read.body, RelayResponseBody::Error { .. }));
    }
}
