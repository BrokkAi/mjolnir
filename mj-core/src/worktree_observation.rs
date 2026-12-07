//! Shared Git observation for spawn-time provenance and turn-end work facts.
use crate::work_facts::{ChangedPath, HeadCommit, Observed, SHOWN_PATHS, WorktreeFacts};
use std::path::Path;
use std::sync::Arc;
/// One recorded subprocess of the observer, removed from the registry when it
/// is dropped (the read ended, or its request went away).
struct RegisteredChild {
    children: ObserverChildren,
    pid: u32,
}

impl Drop for RegisteredChild {
    fn drop(&mut self) {
        // The registry's lock may be held by a scan, and dropping cannot wait.
        let children = self.children.clone();
        let pid = self.pid;
        if let Ok(runtime) = tokio::runtime::Handle::try_current() {
            runtime.spawn(async move {
                children.0.lock().await.remove(&pid);
            });
        }
    }
}

/// The registry of the observer's own subprocesses. A scan holds it for the
/// whole scan and a spawn holds it from before the spawn until the new
/// process is recorded, so a scan sees every such process that exists, or none
/// that is not yet recorded.
#[derive(Clone, Debug, Default)]
pub struct ObserverChildren(pub Arc<tokio::sync::Mutex<std::collections::BTreeSet<u32>>>);

/// Read HEAD, branch and dirty paths together from Git's porcelain status.
pub async fn read_worktree(
    children: &ObserverChildren,
    git: &std::ffi::OsStr,
    directory: &Path,
) -> Observed<WorktreeFacts> {
    let status = run_git(
        children,
        git,
        directory,
        &[
            "status",
            "--porcelain=v2",
            "-z",
            "--branch",
            // Whatever `status.showUntrackedFiles` says, and with untracked
            // directories expanded to their files: a configured `no` would
            // report a tree with new files as clean.
            "--untracked-files=all",
            // A submodule's configured ignore mode must not hide its local work.
            "--ignore-submodules=none",
        ],
    )
    .await;
    let status = match status {
        Ok(output) => output,
        Err(reason) => return Observed::unavailable(reason),
    };
    Observed::Known(parse_status(&String::from_utf8_lossy(&status), directory))
}

/// Run Git as a child the observation owns: in a process group of its own,
/// killed and reaped when this future is dropped (the requester disconnected,
/// or the worker is stopping), so a stalled Git never outlives its question and
/// repeated requests cannot pile scans up. While the caller stays connected it
/// waits with no deadline and no limit on the output, because neither has a
/// source: a `git status` takes as long as the tree needs.
async fn run_git(
    children: &ObserverChildren,
    git: &std::ffi::OsStr,
    directory: &Path,
    args: &[&str],
) -> std::result::Result<Vec<u8>, String> {
    let mut command = tokio::process::Command::new(git);
    // `GIT_OPTIONAL_LOCKS=0` keeps this read from taking the index lock a
    // concurrent `git commit` of the agent's would need.
    command
        .arg("-C")
        .arg(directory)
        .args(args)
        .env("GIT_OPTIONAL_LOCKS", "0")
        .env("GIT_TERMINAL_PROMPT", "0");
    // Recorded as the child starts, under the registry's lock, which a scan
    // holds for its whole duration: a scan sees a Git read that exists, or the
    // read waits to be recorded. Removed when the read ends, however it ends,
    // including when this future is dropped on a disconnect.
    let gate = children.0.clone().lock_owned().await;
    let mut registered = None;
    // Pipe-draining futures own their buffers. Keep those off the caller's
    // stack when several Git reads are joined (including small worker stacks).
    let output = Box::pin(crate::subprocess::run_bounded_observed(
        &mut command,
        usize::MAX,
        std::time::Duration::MAX,
        {
            let registered = &mut registered;
            let children = children.clone();
            move |pid| {
                let mut gate = gate;
                if let Some(pid) = pid {
                    gate.insert(pid);
                    *registered = Some(RegisteredChild { children, pid });
                }
            }
        },
    ))
    .await;
    let output = match output {
        Ok(output) => output,
        Err(error) => return Err(format!("could not run git: {error:#}")),
    };
    if output.status.success() {
        return Ok(output.stdout);
    }
    let stderr = String::from_utf8_lossy(&output.stderr);
    let detail = stderr.lines().next().unwrap_or("").trim();
    Err(if detail.is_empty() {
        format!("git failed with {}", output.status)
    } else {
        detail.to_owned()
    })
}

/// Parse `git status --porcelain=v2 -z --branch`: header records beginning
/// `# `, then NUL-separated change records. A rename record is followed by one
/// more field, the original path.
fn parse_status(text: &str, directory: &Path) -> WorktreeFacts {
    let mut head_sha = None;
    let mut branch = None;
    let (mut changed, mut modified, mut untracked) = (0_u32, 0_u32, 0_u32);
    let mut shown = Vec::new();
    let mut fields = text.split('\0');
    while let Some(field) = fields.next() {
        if let Some(header) = field.strip_prefix("# ") {
            match header.split_once(' ') {
                Some(("branch.oid", oid)) if oid != "(initial)" => head_sha = Some(oid.to_owned()),
                Some(("branch.head", name)) if name != "(detached)" => {
                    branch = Some(name.to_owned());
                }
                _ => {}
            }
            continue;
        }
        let (status, path) = match field.split_at_checked(2) {
            Some(("? ", path)) => ("?".to_owned(), path),
            // `1 XY sub mH mI mW hH hI path`, `2 XY ... score path` and
            // `u XY ... path` put the path after the eighth, ninth and tenth
            // space-separated fields; paths may contain spaces.
            Some(("1 ", rest)) => change_record(rest, 8),
            Some(("2 ", rest)) => {
                // The original path of a rename is its own field.
                fields.next();
                change_record(rest, 9)
            }
            Some(("u ", rest)) => change_record(rest, 10),
            _ => continue,
        };
        changed = changed.saturating_add(1);
        match status.as_str() {
            "?" => untracked = untracked.saturating_add(1),
            "M" => modified = modified.saturating_add(1),
            _ => {}
        }
        if shown.len() < SHOWN_PATHS {
            shown.push(ChangedPath {
                status,
                // Exactly as Git reported it; the rendering sanitizes and cuts.
                path: path.to_owned(),
            });
        }
    }
    let shown_count = u32::try_from(shown.len()).unwrap_or(u32::MAX);
    WorktreeFacts {
        directory: directory.display().to_string(),
        head: head_sha.map(HeadCommit::new),
        branch,
        changed,
        modified,
        untracked,
        omitted: changed.saturating_sub(shown_count),
        shown,
    }
}

/// The status letter and path of a `1`, `2` or `u` record whose text after the
/// record type is `rest`; `leading` fields precede the path.
fn change_record(rest: &str, leading: usize) -> (String, &str) {
    let mut parts = rest.splitn(leading, ' ');
    let xy = parts.next().unwrap_or("..");
    let path = parts.last().unwrap_or("");
    let mut letters = xy.chars();
    let (index, tree) = (letters.next().unwrap_or('.'), letters.next().unwrap_or('.'));
    let letter = if index == 'U' || tree == 'U' {
        'U'
    } else if index != '.' {
        index
    } else {
        tree
    };
    (letter.to_string(), path)
}

/// Immutable provenance captured on the parent's target before submitting spawn.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct SpawnWorktree {
    pub observed_at_ms: i64,
    pub worktree: Observed<WorktreeFacts>,
    pub repository: Observed<RepositoryFacts>,
}

#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct RepositoryFacts {
    pub top_level: std::path::PathBuf,
    pub linked_worktree: bool,
}

impl SpawnWorktree {
    pub fn unavailable(reason: impl Into<String>) -> Self {
        let reason = reason.into();
        Self {
            observed_at_ms: crate::clock::epoch_millis(),
            worktree: Observed::unavailable(reason.clone()),
            repository: Observed::unavailable(reason),
        }
    }
}

/// The MCP server is synchronous and has no Tokio runtime. Give its bounded
/// observation a private runtime on a scoped thread, also safe when called by
/// a runtime's blocking pool in tests or embedded servers.
pub fn capture_spawn_blocking(directory: &Path) -> SpawnWorktree {
    crate::runtime::off_async_worker(|| {
        std::thread::scope(|scope| {
            scope
                .spawn(|| {
                    match tokio::runtime::Builder::new_current_thread()
                        .enable_all()
                        .build()
                    {
                        Ok(runtime) => runtime.block_on(capture_spawn(directory)),
                        Err(error) => SpawnWorktree::unavailable(format!(
                            "could not start Git capture: {error}"
                        )),
                    }
                })
                .join()
                .unwrap_or_else(|_| SpawnWorktree::unavailable("Git capture thread panicked"))
        })
    })
}

/// Spawn's observation has a two-second latency budget, as spawn must continue
/// even on a stalled filesystem (#1745). Dropping the reads kills their process
/// groups through the shared subprocess helper; no detached scan remains.
pub async fn capture_spawn(directory: &Path) -> SpawnWorktree {
    capture_spawn_with_git(
        directory,
        std::ffi::OsStr::new("git"),
        std::time::Duration::from_secs(2),
    )
    .await
}

async fn capture_spawn_with_git(
    directory: &Path,
    git: &std::ffi::OsStr,
    budget: std::time::Duration,
) -> SpawnWorktree {
    let children = ObserverChildren::default();
    let read = async {
        let repository = async {
            let (root, git_dir, common) = tokio::join!(
                read_repository_path(&children, git, directory, "--show-toplevel"),
                read_repository_path(&children, git, directory, "--absolute-git-dir"),
                read_repository_path(&children, git, directory, "--git-common-dir"),
            );
            match (root, git_dir, common) {
                (Ok(top_level), Ok(git_dir), Ok(common)) => Observed::Known(RepositoryFacts {
                    top_level,
                    linked_worktree: git_dir != common,
                }),
                (Err(reason), _, _) | (_, Err(reason), _) | (_, _, Err(reason)) => {
                    Observed::unavailable(reason)
                }
            }
        };
        let (worktree, repository) =
            tokio::join!(read_worktree(&children, git, directory), repository);
        SpawnWorktree {
            observed_at_ms: crate::clock::epoch_millis(),
            worktree,
            repository,
        }
    };
    tokio::time::timeout(budget, read)
        .await
        .unwrap_or_else(|_| SpawnWorktree::unavailable("spawn-time Git capture timed out"))
}

/// A path is one complete Git result, not a line: Unix paths may contain
/// newlines. Remove only Git's final separator and refuse lossy serialization.
async fn read_repository_path(
    children: &ObserverChildren,
    git: &std::ffi::OsStr,
    directory: &Path,
    option: &str,
) -> Result<std::path::PathBuf, String> {
    let mut output = run_git(
        children,
        git,
        directory,
        &["rev-parse", "--path-format=absolute", option],
    )
    .await?;
    if output.last() == Some(&b'\n') {
        output.pop();
    }
    String::from_utf8(output).map(Into::into).map_err(|_| {
        format!("Git repository path from {option} is not UTF-8 and cannot be serialized")
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn git(directory: &Path, args: &[&str]) -> String {
        let output = crate::subprocess::run_capturing_stdout(
            std::process::Command::new("git")
                .arg("-C")
                .arg(directory)
                .args([
                    "-c",
                    "user.name=Test",
                    "-c",
                    "user.email=test@example.com",
                    "-c",
                    "commit.gpgsign=false",
                ])
                .args(args),
        )
        .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8(output.stdout).unwrap().trim().to_owned()
    }

    #[tokio::test]
    async fn spawn_capture_reads_the_requested_checkout_and_its_linked_worktree() {
        let temp = tempfile::tempdir().unwrap();
        let repo = temp.path().join(if cfg!(unix) {
            "repo\n東京"
        } else {
            "repo 東京"
        });
        std::fs::create_dir(&repo).unwrap();
        git(&repo, &["init", "-q", "-b", "main"]);
        std::fs::write(repo.join("tracked"), "original").unwrap();
        git(&repo, &["add", "."]);
        git(&repo, &["commit", "-qm", "Starting commit"]);
        let sha = git(&repo, &["rev-parse", "HEAD"]);
        let before = crate::clock::epoch_millis();
        let capture = capture_spawn(&repo).await;
        assert!(capture.observed_at_ms >= before);
        let tree = capture.worktree.known().unwrap();
        assert_eq!(tree.head.as_ref().unwrap().sha, sha);
        assert_eq!(tree.branch.as_deref(), Some("main"));
        assert_eq!((tree.changed, tree.modified, tree.untracked), (0, 0, 0));
        let repository = capture.repository.known().unwrap();
        assert_eq!(
            repository.top_level.canonicalize().unwrap(),
            repo.canonicalize().unwrap()
        );
        assert!(!repository.linked_worktree);

        // Preserve old serialized bytes because relay event digests cover them.
        let old_head = format!(
            r#"{{"sha":"{}","subject":{{"status":"known","value":"Old subject"}}}}"#,
            sha
        );
        let decoded: HeadCommit = serde_json::from_str(&old_head).unwrap();
        assert_eq!(decoded.sha, sha);
        assert_eq!(serde_json::to_string(&decoded).unwrap(), old_head);
        let mut historical = serde_json::to_value(tree).unwrap();
        historical["head"] = serde_json::to_value(decoded).unwrap();
        let historical: WorktreeFacts = serde_json::from_value(historical).unwrap();
        assert!(
            !crate::work_facts::render_worktree_part(&Observed::Known(historical))
                .join("\n")
                .contains("Old subject")
        );
        // The deployed older parent's HEAD decoder requires this field. A
        // fixed unavailable marker keeps completion delivery compatible.
        #[derive(serde::Deserialize)]
        struct LegacyHeadCommit {
            sha: String,
            subject: Observed<String>,
        }
        let old_parent: LegacyHeadCommit =
            serde_json::from_value(serde_json::to_value(tree.head.as_ref().unwrap()).unwrap())
                .unwrap();
        assert_eq!(old_parent.sha, sha);
        assert!(
            matches!(old_parent.subject, Observed::Unavailable { reason } if reason.contains("not collected"))
        );

        // A real oversized subject used to overflow the spawn socket frame.
        // HEAD now comes solely from status, so subject size cannot affect it.
        let message = temp.path().join("commit-message");
        std::fs::write(
            &message,
            vec![b'x'; crate::relay::RELAY_COMMAND_BYTE_BUDGET + 1],
        )
        .unwrap();
        git(
            &repo,
            &[
                "commit",
                "--allow-empty",
                "-q",
                "-F",
                message.to_str().unwrap(),
            ],
        );
        let large_subject = capture_spawn(&repo).await;
        assert_eq!(
            large_subject
                .worktree
                .known()
                .unwrap()
                .head
                .as_ref()
                .unwrap()
                .sha,
            git(&repo, &["rev-parse", "HEAD"])
        );
        assert!(
            serde_json::to_vec(&large_subject).unwrap().len()
                < crate::relay::RELAY_COMMAND_BYTE_BUDGET
        );

        let linked = temp.path().join(if cfg!(unix) {
            "linked checkout\n"
        } else {
            "linked checkout"
        });
        git(
            &repo,
            &[
                "worktree",
                "add",
                "-q",
                "-b",
                "child",
                linked.to_str().unwrap(),
            ],
        );
        git(&linked, &["commit", "--allow-empty", "-qm", "Child commit"]);
        std::fs::write(linked.join("tracked"), "changed").unwrap();
        std::fs::create_dir(linked.join("nested")).unwrap();
        std::fs::write(linked.join("nested/new"), "untracked").unwrap();
        let capture = capture_spawn(&linked.join("nested")).await;
        let tree = capture.worktree.known().unwrap();
        assert_ne!(tree.head.as_ref().unwrap().sha, sha);
        assert_eq!(tree.branch.as_deref(), Some("child"));
        assert_eq!((tree.changed, tree.modified, tree.untracked), (2, 1, 1));
        let repository = capture.repository.known().unwrap();
        assert_eq!(
            repository.top_level.canonicalize().unwrap(),
            linked.canonicalize().unwrap()
        );
        assert!(repository.linked_worktree);
        git(&linked, &["checkout", "--detach", "-q"]);
        assert!(
            capture_spawn(&linked)
                .await
                .worktree
                .known()
                .unwrap()
                .branch
                .is_none()
        );

        // macOS filesystems reject invalid UTF-8 names with EILSEQ.
        #[cfg(all(unix, not(target_os = "macos")))]
        {
            use std::os::unix::ffi::OsStrExt;
            let non_utf8 = temp.path().join(std::ffi::OsStr::from_bytes(b"repo-\xff"));
            std::fs::create_dir(&non_utf8).unwrap();
            git(&non_utf8, &["init", "-q"]);
            assert!(matches!(capture_spawn(&non_utf8).await.repository,
                Observed::Unavailable { reason } if reason.contains("not UTF-8")));
        }
        let outside = capture_spawn(temp.path()).await;
        assert!(
            matches!(outside.worktree, Observed::Unavailable { reason } if reason.contains("not a git repository"))
        );
        assert!(matches!(outside.repository, Observed::Unavailable { .. }));
    }

    #[tokio::test]
    async fn worktree_status_includes_dirty_submodules_configured_to_be_ignored() {
        let temp = tempfile::tempdir().unwrap();
        let parent = temp.path().join("parent");
        let child = temp.path().join("child");
        std::fs::create_dir(&parent).unwrap();
        std::fs::create_dir(&child).unwrap();

        git(&child, &["init", "-q", "-b", "main"]);
        std::fs::write(child.join("tracked"), "original").unwrap();
        git(&child, &["add", "."]);
        git(&child, &["commit", "-qm", "Child baseline"]);

        git(&parent, &["init", "-q", "-b", "main"]);
        git(
            &parent,
            &[
                "-c",
                "protocol.file.allow=always",
                "submodule",
                "add",
                "-q",
                child.to_str().unwrap(),
                "sub",
            ],
        );
        git(&parent, &["config", "submodule.sub.ignore", "all"]);
        git(&parent, &["add", "."]);
        git(&parent, &["commit", "-qm", "Parent baseline"]);

        let observe =
            || async { read_worktree(&ObserverChildren::default(), "git".as_ref(), &parent).await };
        let clean = observe().await.known().unwrap().clone();
        assert_eq!((clean.changed, clean.modified, clean.untracked), (0, 0, 0));

        std::fs::write(parent.join("sub/tracked"), "modified").unwrap();
        let modified = observe().await.known().unwrap().clone();
        assert_eq!(
            (modified.changed, modified.modified, modified.untracked),
            (1, 1, 0)
        );
        assert_eq!(modified.shown[0].status, "M");
        assert_eq!(modified.shown[0].path, "sub");

        git(&parent.join("sub"), &["checkout", "--", "tracked"]);
        std::fs::write(parent.join("sub/untracked"), "new").unwrap();
        let untracked = observe().await.known().unwrap().clone();
        assert_eq!(
            (untracked.changed, untracked.modified, untracked.untracked),
            (1, 1, 0)
        );
        assert_eq!(untracked.shown[0].status, "M");
        assert_eq!(untracked.shown[0].path, "sub");

        std::fs::remove_file(parent.join("sub/untracked")).unwrap();
        git(
            &parent.join("sub"),
            &["commit", "--allow-empty", "-qm", "New child HEAD"],
        );
        let new_head = observe().await.known().unwrap().clone();
        assert_eq!(
            (new_head.changed, new_head.modified, new_head.untracked),
            (1, 1, 0)
        );
        assert_eq!(new_head.shown[0].status, "M");
        assert_eq!(new_head.shown[0].path, "sub");
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn spawn_capture_timeout_terminates_its_git_processes() {
        let temp = tempfile::tempdir().unwrap();
        let fake = temp.path().join("git");
        crate::test_hooks::install_script_only_fake(
            temp.path(),
            "git",
            &format!(
                "#!/bin/sh\necho $$ > '{}/'pid-$$\nexec sleep 60\n",
                temp.path().display()
            ),
        );
        let result = capture_spawn_with_git(
            temp.path(),
            fake.as_os_str(),
            std::time::Duration::from_millis(200),
        )
        .await;
        assert!(
            matches!(result.worktree, Observed::Unavailable { reason } if reason.contains("timed out"))
        );
        assert!(
            matches!(result.repository, Observed::Unavailable { reason } if reason.contains("timed out"))
        );
        let pids: Vec<i32> = std::fs::read_dir(temp.path())
            .unwrap()
            .filter_map(|entry| {
                let entry = entry.unwrap();
                entry
                    .file_name()
                    .to_str()?
                    .strip_prefix("pid-")?
                    .parse()
                    .ok()
            })
            .collect();
        assert!(
            !pids.is_empty(),
            "the fake Git must run before cancellation"
        );
        tokio::time::timeout(std::time::Duration::from_secs(5), async {
            loop {
                if pids.iter().all(|pid| unsafe { libc::kill(*pid, 0) } != 0) {
                    break;
                }
                tokio::time::sleep(std::time::Duration::from_millis(10)).await;
            }
        })
        .await
        .expect("timed-out Git processes survived cancellation");
    }
}
