//! Controller-side support for repositories configured with `local` sources.

use std::path::{Component, Path, PathBuf};
use std::process::Command;

use anyhow::{Context, Result, bail};
use serde::{Deserialize, Serialize};

use crate::config::ProjectBundle;
use crate::remote_git::{
    NetworkGitSource, display_network_url, display_network_urls, display_url, validate_network_url,
};
use crate::targets::{CommandExecutor, CommandOutput, CommandSpec};

/// What a session's checkout looks like right now: the branch, how far it
/// is from its upstream, and the files that differ from HEAD. Produced by the
/// controller from the target's own `git`, consumed by the session rows and
/// the changed-files overlay.
#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
pub struct SessionGitStatus {
    pub checkout: PathBuf,
    /// The branch name, `detached HEAD`, or a short reason there is none.
    pub branch: String,
    /// Commits ahead of and behind the upstream, when there is one.
    pub ahead: Option<u32>,
    pub behind: Option<u32>,
    pub changed: Vec<ChangedFile>,
}

impl SessionGitStatus {
    /// The compact form a session row carries beside its target:
    /// `⎇ main ↑1 ↓2 ±4`. Empty when the checkout is not a repository.
    pub fn row_text(&self) -> String {
        self.row_text_with(false)
    }

    /// [`Self::row_text`] with plain ASCII markers when `ascii` is set:
    /// `br main +1 -2 ~4`.
    pub fn row_text_with(&self, ascii: bool) -> String {
        if self.branch.is_empty()
            || self.branch.starts_with("not a git")
            || self.branch.starts_with("unavailable")
        {
            return String::new();
        }
        let (branch, ahead, behind, changed) = if ascii {
            ("br", "+", "-", "~")
        } else {
            ("⎇", "↑", "↓", "±")
        };
        let mut text = format!("{branch} {}", self.branch);
        if let Some(count) = self.ahead.filter(|ahead| *ahead > 0) {
            text.push_str(&format!(" {ahead}{count}"));
        }
        if let Some(count) = self.behind.filter(|behind| *behind > 0) {
            text.push_str(&format!(" {behind}{count}"));
        }
        if !self.changed.is_empty() {
            text.push_str(&format!(" {changed}{}", self.changed.len()));
        }
        text
    }

    /// Lines added and removed across every changed file, from what git
    /// could count (binary files count nothing).
    pub fn totals(&self) -> (u32, u32) {
        self.changed.iter().fold((0, 0), |(added, removed), file| {
            (
                added + file.added.unwrap_or(0),
                removed + file.removed.unwrap_or(0),
            )
        })
    }
}

/// One file that differs from HEAD, as `git status --porcelain` names it.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ChangedFile {
    pub path: String,
    /// The two-letter porcelain code: `M ` modified in the index, ` M` in the
    /// worktree, `A ` added, `D ` deleted, `R ` renamed, `??` untracked.
    pub status: String,
    /// Lines added and removed against HEAD; `None` for a binary file or one
    /// git did not count (an untracked file).
    pub added: Option<u32>,
    pub removed: Option<u32>,
}

impl ChangedFile {
    /// One word for the change, for a list a person reads.
    pub fn kind(&self) -> &'static str {
        match self.status.as_str() {
            "??" => "new",
            code if code.starts_with('A') => "added",
            code if code.starts_with('D') || code.ends_with('D') => "deleted",
            code if code.starts_with('R') => "renamed",
            code if code.starts_with('C') => "copied",
            code if code.contains('U') => "conflict",
            _ => "modified",
        }
    }
}

/// The git arguments whose output [`parse_git_status`] reads. Both are `-z`
/// so git prints names as they are, not C-quoted with octal escapes.
pub const NUMSTAT_ARGS: [&str; 5] = ["--no-optional-locks", "diff", "--numstat", "-z", "HEAD"];
pub const STATUS_ARGS: [&str; 5] = [
    "--no-optional-locks",
    "status",
    "--porcelain",
    "-z",
    "--untracked-files=normal",
];

/// Builds a [`SessionGitStatus`] from the raw output of four git commands:
/// `rev-parse --abbrev-ref HEAD`, `rev-list --left-right --count
/// @{upstream}...HEAD` (or `None` when there is no upstream), `diff --numstat -z
/// HEAD`, and `status --porcelain -z`. Pure, so the parsing has tests that need
/// no repository.
pub fn parse_git_status(
    checkout: PathBuf,
    branch: &str,
    ahead_behind: Option<&str>,
    numstat: &str,
    porcelain: &str,
) -> SessionGitStatus {
    let (behind, ahead) = ahead_behind
        .and_then(|text| {
            let mut parts = text.split_whitespace();
            let behind = parts.next()?.parse::<u32>().ok()?;
            let ahead = parts.next()?.parse::<u32>().ok()?;
            Some((behind, ahead))
        })
        .map_or((None, None), |(behind, ahead)| (Some(behind), Some(ahead)));
    // Both listings are NUL-separated (`-z`), so git does not quote names.
    let mut counts = std::collections::BTreeMap::new();
    let mut records = numstat.split('\0').filter(|record| !record.is_empty());
    while let Some(record) = records.next() {
        let mut parts = record.splitn(3, '\t');
        let (Some(added), Some(removed), Some(path)) = (parts.next(), parts.next(), parts.next())
        else {
            continue;
        };
        // A rename has an empty path here, followed by the old and new names.
        let path = if path.is_empty() {
            let _old = records.next();
            records.next().unwrap_or_default()
        } else {
            path
        };
        counts.insert(
            path.to_owned(),
            (added.parse::<u32>().ok(), removed.parse::<u32>().ok()),
        );
    }
    let mut changed = Vec::new();
    let mut records = porcelain.split('\0').filter(|record| !record.is_empty());
    while let Some(record) = records.next() {
        if record.len() < 4 || !record.is_char_boundary(3) {
            continue;
        }
        let status = record[..2].to_owned();
        // With `-z`, a rename or copy lists the new name, then the old one.
        if status.contains(['R', 'C']) {
            let _old = records.next();
        }
        let path = record[3..].to_owned();
        let (added, removed) = counts.get(&path).copied().unwrap_or((None, None));
        changed.push(ChangedFile {
            path,
            status,
            added,
            removed,
        });
    }
    SessionGitStatus {
        checkout,
        branch: branch.trim().to_owned(),
        ahead,
        behind,
        changed,
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DirtyLocalRepository {
    pub id: String,
    pub path: PathBuf,
    pub summary: String,
}

pub fn dirty_local_repositories(bundle: &ProjectBundle) -> Result<Vec<DirtyLocalRepository>> {
    bundle
        .repositories
        .iter()
        .filter_map(|repository| repository.local.as_ref().map(|path| (repository, path)))
        .filter_map(|(repository, path)| match local_status(path) {
            Ok(Some(summary)) => Some(Ok(DirtyLocalRepository {
                id: repository.id.clone(),
                path: path.clone(),
                summary,
            })),
            Ok(None) => None,
            Err(error) => Some(Err(
                error.context(format!("inspect local repository {:?}", repository.id))
            )),
        })
        .collect()
}

pub fn canonical_repository(path: &Path) -> Result<PathBuf> {
    let output = Command::new("git")
        .args(["rev-parse", "--show-toplevel"])
        .current_dir(path)
        .output()
        .with_context(|| format!("start git in {}", path.display()))?;
    if !output.status.success() {
        bail!(
            "{} is not a Git repository with a readable worktree: {}",
            path.display(),
            String::from_utf8_lossy(&output.stderr).trim()
        );
    }
    let root = String::from_utf8(output.stdout).context("decode Git repository root")?;
    main_worktree_root(&canonical_git_output_path(Path::new(root.trim()))?)
}

/// A path on this machine that Git printed, in the one spelling local
/// repository paths are stored and compared in: what `fs::canonicalize`
/// returns. Git for Windows prints `C:/Users/...`, which names the same
/// directory as canonicalize's `\\?\C:\Users\...` but never compares equal.
pub fn canonical_git_output_path(path: &Path) -> Result<PathBuf> {
    std::fs::canonicalize(path)
        .with_context(|| format!("canonicalize local repository path {}", path.display()))
}

/// Map a repository top level to the top level of its main working tree.
///
/// A linked worktree created by `git worktree add` reports its own top level,
/// but Hel treats it as the same repository as the main working tree.
pub fn main_worktree_root(root: &Path) -> Result<PathBuf> {
    let directory = std::fs::canonicalize(root)
        .with_context(|| format!("resolve Git working directory {}", root.display()))?;
    let output = crate::subprocess::run_with_input(
        Command::new("git")
            .args(["rev-parse", "--path-format=absolute", "--git-common-dir"])
            .current_dir(&directory),
        &[],
    )
    .with_context(|| format!("start git in {}", root.display()))?;
    if !output.status.success() {
        bail!(
            "could not read the common Git directory for {}: {}",
            root.display(),
            String::from_utf8_lossy(&output.stderr).trim()
        );
    }
    let common = String::from_utf8(output.stdout).context("decode common Git directory")?;
    let common = resolve_git_path(&directory, &common)?;
    // A bare or otherwise unusual layout has no `.git` parent to fall back to.
    if common.file_name() != Some(std::ffi::OsStr::new(".git")) {
        return Ok(root.to_path_buf());
    }
    let Some(parent) = common.parent().filter(|parent| parent.is_dir()) else {
        return Ok(root.to_path_buf());
    };
    let parent = std::fs::canonicalize(parent)
        .with_context(|| format!("canonicalize main worktree {}", parent.display()))?;
    if parent == root {
        return Ok(root.to_path_buf());
    }
    Ok(parent)
}

/// Validate and normalize a Git path or a relative Git configuration path
/// against its working directory.
pub fn resolve_git_path(directory: &Path, output: &str) -> Result<PathBuf> {
    anyhow::ensure!(
        crate::target_path::is_project_absolute(directory),
        "Git working directory must be absolute"
    );
    let mut lines = output.lines();
    let value = lines.next().context("Git omitted the path")?;
    anyhow::ensure!(
        !value.is_empty() && !value.starts_with("--") && lines.next().is_none(),
        "Git returned an invalid path: {output:?}"
    );
    // A Windows target's Git prints a drive path (`C:/repo/.git`); this
    // controller's `Path` would read it as a relative name, so keep Git's text.
    if crate::target_path::is_windows_absolute(Path::new(value)) {
        return Ok(PathBuf::from(value));
    }
    // Git separates its output with `/`. Parsed on its own rather than joined
    // as text: inside a verbatim `\\?\` directory `/` is a file name character.
    let value = Path::new(value);
    let base = if value.has_root() {
        None
    } else {
        Some(directory.components())
    };
    let mut common = PathBuf::new();
    for component in base.into_iter().flatten().chain(value.components()) {
        match component {
            Component::CurDir => {}
            Component::ParentDir => {
                anyhow::ensure!(common.pop(), "Git path escapes its filesystem root");
            }
            component => common.push(component.as_os_str()),
        }
    }
    anyhow::ensure!(
        crate::target_path::is_project_absolute(&common),
        "Git path must be absolute"
    );
    // `push` separates components with `\` on Windows; a path on a session
    // target keeps POSIX separators.
    if crate::target_path::is_absolute(directory) {
        return Ok(PathBuf::from(crate::target_path::text(&common)));
    }
    Ok(common)
}

fn local_status(path: &Path) -> Result<Option<String>> {
    let root = canonical_repository(path)?;
    let head = Command::new("git")
        .args(["rev-parse", "--verify", "HEAD"])
        .current_dir(&root)
        .output()
        .with_context(|| format!("read HEAD in {}", root.display()))?;
    if !head.status.success() {
        bail!("local repository {} has no commit at HEAD", root.display());
    }
    let output = Command::new("git")
        .args(["status", "--porcelain=v1", "--untracked-files=normal"])
        .current_dir(&root)
        .output()
        .with_context(|| format!("read Git status in {}", root.display()))?;
    if !output.status.success() {
        bail!(
            "git status failed in {}: {}",
            root.display(),
            String::from_utf8_lossy(&output.stderr).trim()
        );
    }
    let status = String::from_utf8(output.stdout).context("decode Git status")?;
    let mut lines = status.lines();
    let Some(first) = lines.next() else {
        return Ok(None);
    };
    let remaining = lines.count();
    let summary = if remaining == 0 {
        first.to_owned()
    } else {
        format!("{first} (and {remaining} more)")
    };
    Ok(Some(summary))
}

/// Resolve the fetch and push endpoints Git would use for a host checkout.
///
/// Git performs URL rewriting while answering `remote get-url`, so the
/// values returned here are the actual network endpoints that should be
/// persisted for the target checkout. The local checkout may be dirty or
/// have commits that are not published; neither affects endpoint selection.
pub fn resolve_local_repository(
    path: &Path,
    executor: &impl CommandExecutor,
) -> Result<NetworkGitSource> {
    resolve_local_repository_with_remote(path, executor, None)
}

/// The default branch's fetch remote identifies the project. Feature-branch
/// tracking and push destinations describe execution, not repository identity.
pub fn identity_fetch_url(path: &Path, executor: &impl CommandExecutor) -> Result<Option<String>> {
    let remotes = parse_lines(
        &git_output(path, ["remote"], executor, "list project remotes")?.stdout,
        "project remotes",
    )?;
    if remotes.is_empty() {
        return Ok(None);
    }
    let initial = default_fetch_remote(&remotes)?;
    let initial_url = remote_url(path, &initial, false, executor)?;
    // A filesystem remote cannot identify a network-backed project.
    if validate_network_url(&initial_url).is_err() {
        return Ok(None);
    }
    let tracking = executor.execute(
        &git_command(path, ["config", "--get-regexp", r"^branch\..*\.remote$"])
            .purpose("read project branch remotes"),
    )?;
    if !matches!(tracking.status, 0 | 1) {
        bail!(
            "could not read project branch remotes (status {})",
            tracking.status
        );
    }
    let tracking = String::from_utf8(tracking.stdout).context("decode project branch remotes")?;
    // Avoid a network probe when every possible branch selects the same
    // remote. This also makes ordinary directory discovery work offline.
    if !tracking.lines().any(|line| {
        line.split_whitespace()
            .nth(1)
            .is_some_and(|remote| remote != initial)
    }) {
        return Ok(Some(initial_url));
    }
    let reference = format!("refs/remotes/{initial}/HEAD");
    let head = executor.execute(
        &git_command(path, ["symbolic-ref", "--quiet", reference.as_str()])
            .purpose("read cached project default branch"),
    )?;
    let default = match head.status {
        0 => String::from_utf8(head.stdout)
            .context("decode project default branch")?
            .trim()
            .strip_prefix(&format!("refs/remotes/{initial}/"))
            .context("project remote HEAD does not name a branch on its remote")?
            .to_owned(),
        1 => crate::remote_git::default_branch(
            &NetworkGitSource {
                fetch_url: initial_url.clone(),
                push_urls: Vec::new(),
            },
            executor,
        )?,
        status => bail!("could not read project default branch (status {status})"),
    };
    let remote =
        git_config(path, &format!("branch.{default}.remote"), executor)?.unwrap_or(initial);
    ensure_remote_name(&remote, "default branch")?;
    if !remotes.contains(&remote) {
        bail!("default branch {default:?} tracks missing Git remote {remote:?}");
    }
    let url = remote_url(path, &remote, false, executor)?;
    validate_network_url(&url).context("default branch needs a network repository remote")?;
    Ok(Some(url))
}

/// A concrete, read-only proposal. Applying it requires a separate user action.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct LocalRemoteRepair {
    pub path: PathBuf,
    pub branch: String,
    pub missing_remote: String,
    pub replacement_remote: String,
    pub fetch_url: String,
    pub push_urls: Vec<String>,
}

impl std::fmt::Display for LocalRemoteRepair {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "{}: branch {:?} tracks missing remote {:?}. Repair tracking to {:?}? Fetch: {}; push: {}",
            self.path.display(),
            self.branch,
            self.missing_remote,
            self.replacement_remote,
            self.fetch_url,
            self.push_urls.join(", ")
        )
    }
}

impl std::error::Error for LocalRemoteRepair {}

/// Inspect every local source without changing host Git configuration.
pub fn repository_remote_repairs(
    bundle: &ProjectBundle,
    executor: &impl CommandExecutor,
) -> Result<Vec<LocalRemoteRepair>> {
    let mut repairs = Vec::new();
    for repository in &bundle.repositories {
        if let Some(path) = &repository.local {
            if !path.is_dir() {
                return Err(crate::refusal::Refusal::precondition(format!(
                    "Project {:?}: the directory {} does not exist.",
                    repository.id,
                    path.display()
                ))
                .into());
            }
            match resolve_local_repository(path, executor) {
                Ok(_) => {}
                Err(error) => match error.downcast_ref::<LocalRemoteRepair>() {
                    Some(repair) => repairs.push(repair.clone()),
                    None => return Err(error.context(format!("repository {:?}", repository.id))),
                },
            }
        }
    }
    Ok(repairs)
}

/// Apply only reviewed proposals belonging to this bundle, after rechecking
/// their branch, stale setting, and destination against the current checkout.
pub fn apply_repository_remote_repairs(
    bundle: &ProjectBundle,
    repairs: &[LocalRemoteRepair],
    executor: &impl CommandExecutor,
) -> Result<()> {
    for repair in repairs {
        anyhow::ensure!(
            bundle
                .repositories
                .iter()
                .any(|repository| repository.local.as_ref() == Some(&repair.path)),
            "remote repair repository is not part of the selected bundle"
        );
        let current = resolve_local_repository(&repair.path, executor);
        anyhow::ensure!(
            current
                .as_ref()
                .err()
                .and_then(|error| error.downcast_ref::<LocalRemoteRepair>())
                == Some(repair),
            "repository configuration changed; check the repository again before repairing tracking"
        );
        git_output(
            &repair.path,
            [
                "config",
                "--local",
                "--replace-all",
                &format!("branch.{}.remote", repair.branch),
                &repair.replacement_remote,
            ],
            executor,
            "repair branch remote tracking",
        )?;
    }
    Ok(())
}

/// What the caller of a new session or resume is told when the project's
/// repository has no remote the target can clone from. It names no path or
/// host, so it may travel to any client.
const NO_NETWORK_REMOTE: &str = "the project's Git repository has no remote; SSH and container targets clone the project from a network remote. Add one, for example `git remote add origin https://github.com/owner/repository.git`";

/// The same, for a remote whose URL is a local path or another transport a
/// target cannot reach.
const LOCAL_REMOTE_URL: &str = "the project's Git remote is not a network URL (it is a local path or an unsupported transport); SSH and container targets need an https://, ssh://, git://, or user@host:path remote";

/// Read the fetch URL for a project discovered from a checkout. Ordinary
/// local-backed projects keep their independent branch and push routing.
pub fn discover_project_source(
    path: &Path,
    executor: &impl CommandExecutor,
) -> Result<(String, bool)> {
    let url = match remote_url(path, "origin", false, executor) {
        Ok(url) => url,
        Err(origin_error) => {
            let listed = git_output(path, ["remote"], executor, "list Git remotes")?;
            let remotes = parse_lines(&listed.stdout, "Git remote names")?;
            match remotes.as_slice() {
                [] => bail!(NO_NETWORK_REMOTE),
                _ if remotes.iter().any(|remote| remote == "origin") => return Err(origin_error),
                [remote] => remote_url(path, remote, false, executor)?,
                _ => bail!("multiple Git remotes and no origin; select a project by URL"),
            }
        }
    };
    let source = crate::remote_git::project_source(&url, crate::remote_git::Shorthand::Rejected)?;
    let stripped = matches!(source, std::borrow::Cow::Owned(_));
    Ok((source.into_owned(), stripped))
}

fn default_fetch_remote(remotes: &[String]) -> Result<String> {
    match remotes {
        [] => Err(crate::refusal::Refusal::unusable(NO_NETWORK_REMOTE).into()),
        [remote] => Ok(remote.clone()),
        _ if remotes.iter().any(|remote| remote == "origin") => Ok("origin".to_owned()),
        _ => bail!(
            "repository has multiple Git remotes but no current-branch remote or `origin` to select"
        ),
    }
}

fn resolve_local_repository_with_remote(
    path: &Path,
    executor: &impl CommandExecutor,
    replacement: Option<&str>,
) -> Result<NetworkGitSource> {
    let branch = git_text(
        path,
        ["branch", "--show-current"],
        executor,
        "read current branch",
    )?;
    let branch = branch.trim();
    let branch = (!branch.is_empty()).then_some(branch);

    let remote_output = git_output(path, ["remote"], executor, "list Git remotes")?;
    let remotes = parse_lines(&remote_output.stdout, "Git remote names")?;
    let branch_remote = branch
        .map(|branch| format!("branch.{branch}.remote"))
        .map(|key| git_config(path, &key, executor));
    let branch_remote = match branch_remote {
        Some(result) => result?,
        None => None,
    };

    let fetch_remote = if let Some(remote) = replacement.map(str::to_owned).or(branch_remote) {
        ensure_remote_name(&remote, "current branch")?;
        if !remotes.iter().any(|name| name == &remote) {
            if let Ok(replacement_remote) = default_fetch_remote(&remotes) {
                let source = resolve_local_repository_with_remote(
                    path,
                    executor,
                    Some(&replacement_remote),
                )?;
                return Err(LocalRemoteRepair {
                    path: path.to_path_buf(),
                    branch: branch
                        .context("missing branch for remote tracking repair")?
                        .to_owned(),
                    missing_remote: remote,
                    replacement_remote,
                    fetch_url: display_network_url(&source.fetch_url),
                    push_urls: display_network_urls(&source.push_urls),
                }
                .into());
            }
            bail!("current branch names Git remote {remote:?}, but that remote is not configured");
        }
        remote
    } else {
        default_fetch_remote(&remotes)?
    };

    let push_remote = if let Some(branch) = branch {
        match git_config(path, &format!("branch.{branch}.pushRemote"), executor)? {
            Some(remote) => remote,
            None => git_config(path, "remote.pushDefault", executor)?
                .unwrap_or_else(|| fetch_remote.clone()),
        }
    } else {
        git_config(path, "remote.pushDefault", executor)?.unwrap_or_else(|| fetch_remote.clone())
    };
    ensure_remote_name(&push_remote, "push")?;
    if !remotes.iter().any(|name| name == &push_remote) {
        bail!(
            "push configuration names Git remote {push_remote:?}, but that remote is not configured"
        );
    }

    let fetch_url = remote_url(path, &fetch_remote, false, executor)?;
    let push_urls = remote_urls(path, &push_remote, true, executor)?;
    validate_network_url(&fetch_url)
        .with_context(|| {
            format!(
                "fetch URL {} for Git remote {fetch_remote:?}",
                display_url(&fetch_url)
            )
        })
        .context(crate::refusal::Refusal::unusable(LOCAL_REMOTE_URL))?;
    for push_url in &push_urls {
        validate_network_url(push_url).with_context(|| {
            format!(
                "push URL {} for Git remote {push_remote:?}",
                display_url(push_url)
            )
        })?;
    }
    Ok(NetworkGitSource {
        fetch_url,
        push_urls,
    })
}

fn git_command(path: &Path, args: impl IntoIterator<Item = impl Into<String>>) -> CommandSpec {
    let mut all = vec!["-C".to_owned(), path.to_string_lossy().into_owned()];
    all.extend(args.into_iter().map(Into::into));
    let mut command = CommandSpec::new("git", all);
    unattended_git_environment(&mut command);
    command
}

/// Environment for a local Git command that may reach a remote with no one
/// present to answer: fail instead of prompting for credentials or host keys,
/// and never fetch missing objects behind the caller's back.
pub fn unattended_git_environment(command: &mut CommandSpec) {
    command
        .env
        .insert("GIT_TERMINAL_PROMPT".to_owned(), "0".to_owned());
    command
        .env
        .insert("GIT_NO_LAZY_FETCH".to_owned(), "1".to_owned());
    if let Some(default) = local_git_ssh_command() {
        command
            .env
            .insert("GIT_SSH_COMMAND".to_owned(), default.to_owned());
    }
}

/// SSH asks about an unknown host key itself, which `GIT_TERMINAL_PROMPT` does
/// not reach, so Git that no one is watching gets a batch-mode command.
pub const NON_INTERACTIVE_GIT_SSH_COMMAND: &str =
    "ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15";

/// How Git that Mjolnir starts on this machine reaches an SSH remote: the
/// operator's `GIT_SSH_COMMAND` when it is set, otherwise
/// [`NON_INTERACTIVE_GIT_SSH_COMMAND`]. `None` means the operator's command
/// applies and the child inherits it byte for byte; `Some` is the default to
/// set. [`remote_git_ssh_command`] is the same decision for Git Mjolnir runs
/// on another machine, and these two are the only places it is made (#1466).
pub fn local_git_ssh_command() -> Option<&'static str> {
    std::env::var_os("GIT_SSH_COMMAND")
        .is_none()
        .then_some(NON_INTERACTIVE_GIT_SSH_COMMAND)
}

/// [`local_git_ssh_command`]'s decision as text, for Git that runs on another
/// machine, such as a clone-cache host or a session's target, where the
/// command must travel in an argument. An operator command that is not UTF-8
/// cannot travel as text and is refused rather than altered; Git on this
/// computer uses [`local_git_ssh_command`] and inherits it instead.
pub fn remote_git_ssh_command() -> anyhow::Result<String> {
    match std::env::var_os("GIT_SSH_COMMAND") {
        None => Ok(NON_INTERACTIVE_GIT_SSH_COMMAND.to_owned()),
        // Git on this computer fails trying to run an empty command. Sent
        // elsewhere, an empty value would read as "use that machine's own",
        // so it is refused here to fail the same way.
        Some(command) if command.is_empty() => Err(anyhow::anyhow!(
            "GIT_SSH_COMMAND is set but empty, and Git cannot run an empty command; \
             unset it or set it to an SSH command"
        )),
        Some(command) => command.into_string().map_err(|_| {
            anyhow::anyhow!(
                "GIT_SSH_COMMAND is not valid UTF-8, so Mjolnir cannot send it to the machine \
                 that runs this Git command; set it to a UTF-8 command"
            )
        }),
    }
}

fn git_output(
    path: &Path,
    args: impl IntoIterator<Item = impl Into<String>>,
    executor: &impl CommandExecutor,
    purpose: &str,
) -> Result<CommandOutput> {
    if executor.cancellation_requested() {
        bail!("operation cancelled while {purpose}");
    }
    let command = git_command(path, args).purpose(purpose);
    let output = executor
        .execute(&command)
        .with_context(|| format!("{purpose} in {}", path.display()))?;
    if executor.cancellation_requested() {
        bail!("operation cancelled while {purpose}");
    }
    if output.status != 0 {
        let detail = String::from_utf8_lossy(&output.stderr);
        let detail = detail.trim();
        if detail.is_empty() {
            bail!(
                "{purpose} in {} failed with status {}",
                path.display(),
                output.status
            );
        }
        bail!("{purpose} in {} failed: {detail}", path.display());
    }
    Ok(output)
}

fn git_text(
    path: &Path,
    args: impl IntoIterator<Item = impl Into<String>>,
    executor: &impl CommandExecutor,
    purpose: &str,
) -> Result<String> {
    let output = git_output(path, args, executor, purpose)?;
    String::from_utf8(output.stdout).with_context(|| format!("decode {purpose} output"))
}

fn git_config(path: &Path, key: &str, executor: &impl CommandExecutor) -> Result<Option<String>> {
    let output = git_command(path, ["config", "--get", key]).purpose("read Git configuration key");
    if executor.cancellation_requested() {
        bail!("operation cancelled while read Git configuration");
    }
    let output = executor
        .execute(&output)
        .with_context(|| format!("read Git configuration key {key:?}"))?;
    if executor.cancellation_requested() {
        bail!("operation cancelled while read Git configuration");
    }
    match output.status {
        0 => Ok(Some(
            String::from_utf8(output.stdout)
                .with_context(|| format!("decode Git configuration key {key:?}"))?
                .trim()
                .to_owned(),
        )),
        1 => Ok(None),
        status => {
            let detail = String::from_utf8_lossy(&output.stderr);
            let detail = detail.trim();
            if detail.is_empty() {
                bail!("read Git configuration key {key:?} failed with status {status}");
            }
            bail!("read Git configuration key {key:?} failed: {detail}");
        }
    }
}

fn parse_lines(bytes: &[u8], kind: &str) -> Result<Vec<String>> {
    let text = String::from_utf8(bytes.to_vec()).with_context(|| format!("decode {kind}"))?;
    text.lines()
        .map(str::trim)
        .filter(|line| !line.is_empty())
        .map(|line| {
            if line.chars().any(char::is_whitespace) {
                bail!("{kind} contains an invalid whitespace-bearing entry");
            }
            Ok(line.to_owned())
        })
        .collect()
}

fn ensure_remote_name(name: &str, role: &str) -> Result<()> {
    if name.is_empty() || name == "." || name.chars().any(char::is_whitespace) {
        bail!("{role} Git remote selection is empty or refers to the local repository");
    }
    Ok(())
}

fn remote_url(
    path: &Path,
    remote: &str,
    push: bool,
    executor: &impl CommandExecutor,
) -> Result<String> {
    let urls = remote_urls(path, remote, push, executor)?;
    urls.into_iter()
        .next()
        .ok_or_else(|| anyhow::anyhow!("Git remote {remote:?} has no configured URL"))
}

fn remote_urls(
    path: &Path,
    remote: &str,
    push: bool,
    executor: &impl CommandExecutor,
) -> Result<Vec<String>> {
    let args = if push {
        vec![
            "remote".to_owned(),
            "get-url".to_owned(),
            "--push".to_owned(),
            "--all".to_owned(),
            remote.to_owned(),
        ]
    } else {
        vec!["remote".to_owned(), "get-url".to_owned(), remote.to_owned()]
    };
    let output = git_output(
        path,
        args,
        executor,
        if push {
            "read Git push URL"
        } else {
            "read Git fetch URL"
        },
    )?;
    let urls = parse_lines(
        &output.stdout,
        if push {
            "Git push URLs"
        } else {
            "Git fetch URL"
        },
    )?;
    if urls.is_empty() {
        bail!(
            "Git remote {remote:?} has no {} URL",
            if push { "push" } else { "fetch" }
        );
    }
    Ok(urls)
}

/// The oldest Git Mjolnir supports: Debian 12's. It has
/// `git merge-tree --write-tree` (Git 2.38), which before-push review needs to
/// start a merged branch's review from the merge of its reviewed work.
pub const MINIMUM_GIT_VERSION: (u32, u32, u32) = (2, 39, 5);

/// The version in `git version` output, such as
/// `git version 2.39.5 (Apple Git-154)` or `git version 2.53.0.windows.1`.
/// A missing patch number reads as 0.
#[must_use]
pub fn parse_git_version(output: &str) -> Option<(u32, u32, u32)> {
    let version = output.trim().strip_prefix("git version ")?;
    let mut parts = version.split(|c: char| !c.is_ascii_digit());
    let major = parts.next()?.parse().ok()?;
    let minor = parts.next()?.parse().ok()?;
    let patch = parts.next().and_then(|part| part.parse().ok()).unwrap_or(0);
    Some((major, minor, patch))
}

#[cfg(test)]
mod tests {
    // Hard-won: 71b0e8d1: Git 2.25 echoed unsupported options with success and could persist a false repository path
    #[test]
    fn git_common_directory_resolves_relative_output_and_rejects_echoed_options() {
        use super::resolve_git_path;
        use std::path::Path;
        for (directory, output, expected) in [
            ("/projects/app", ".git\n", "/projects/app/.git"),
            (
                "/projects/app/src/nested",
                "../../.git\n",
                "/projects/app/.git",
            ),
            (
                "/worktrees/side",
                "/projects/app/.git\n",
                "/projects/app/.git",
            ),
        ] {
            assert_eq!(
                resolve_git_path(Path::new(directory), output).unwrap(),
                Path::new(expected)
            );
        }
        for output in [
            "",
            "\n",
            "--path-format=absolute\n.git\n",
            "--path-format=absolute\n",
            "../../../../.git\n",
        ] {
            assert!(resolve_git_path(Path::new("/projects/app"), output).is_err());
        }
    }
    use super::*;
    use crate::targets::ProcessExecutor;
    use std::fs;

    fn git(path: &Path, args: &[&str]) {
        let output = Command::new("git")
            .args(args)
            .current_dir(path)
            .output()
            .unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
    }

    #[test]
    fn local_status_distinguishes_clean_and_dirty_repositories() {
        let directory = tempfile::tempdir().unwrap();
        git(directory.path(), &["init", "-q", "-b", "main"]);
        git(directory.path(), &["config", "user.name", "Hel Test"]);
        git(
            directory.path(),
            &["config", "user.email", "hel@example.test"],
        );
        fs::write(directory.path().join("tracked"), "clean").unwrap();
        git(directory.path(), &["add", "."]);
        git(directory.path(), &["commit", "-qm", "base"]);
        assert_eq!(local_status(directory.path()).unwrap(), None);
        fs::write(directory.path().join("untracked"), "dirty").unwrap();
        assert!(
            local_status(directory.path())
                .unwrap()
                .unwrap()
                .contains("untracked")
        );
    }

    // Hard-won: ff0e61c8: sessions in linked worktrees created duplicate project bundles
    #[test]
    fn canonical_repository_maps_a_linked_worktree_to_its_main_repository() {
        let directory = tempfile::tempdir().unwrap();
        let main = directory.path().join("main");
        fs::create_dir_all(&main).unwrap();
        git(&main, &["init", "-q", "-b", "main"]);
        git(&main, &["config", "user.name", "Hel Test"]);
        git(&main, &["config", "user.email", "hel@example.test"]);
        fs::write(main.join("tracked"), "clean").unwrap();
        git(&main, &["add", "."]);
        git(&main, &["commit", "-qm", "base"]);
        let worktree = directory.path().join("main2");
        git(
            &main,
            &[
                "worktree",
                "add",
                "-q",
                "-b",
                "side",
                worktree.to_str().unwrap(),
            ],
        );

        let expected = fs::canonicalize(&main).unwrap();
        assert_eq!(canonical_repository(&main).unwrap(), expected);
        assert_eq!(canonical_repository(&worktree).unwrap(), expected);
    }

    fn initialized_repository() -> tempfile::TempDir {
        let directory = tempfile::tempdir().unwrap();
        git(directory.path(), &["init", "-q", "-b", "main"]);
        directory
    }

    #[test]
    fn project_identity_uses_default_branch_tracking_and_keeps_selected_worktree() {
        let directory = initialized_repository();
        let path = directory.path();
        git(path, &["config", "user.name", "Project Test"]);
        git(path, &["config", "user.email", "project@example.test"]);
        fs::write(path.join("tracked"), "base").unwrap();
        git(path, &["add", "tracked"]);
        git(path, &["commit", "-qm", "base"]);
        for (remote, url) in [
            ("origin", "https://github.com/acme/app.git"),
            ("upstream", "git@github.com:acme/canonical.git"),
            ("publish", "https://github.com/me/fork.git"),
        ] {
            git(path, &["remote", "add", remote, url]);
        }
        git(
            path,
            &[
                "symbolic-ref",
                "refs/remotes/origin/HEAD",
                "refs/remotes/origin/main",
            ],
        );
        git(path, &["config", "branch.main.remote", "upstream"]);
        git(path, &["config", "branch.main.pushRemote", "publish"]);
        let expected = Some("git@github.com:acme/canonical.git".to_owned());
        assert_eq!(
            identity_fetch_url(path, &crate::targets::ProcessExecutor).unwrap(),
            expected
        );
        git(path, &["checkout", "-qb", "feature"]);
        git(path, &["config", "branch.feature.remote", "publish"]);
        assert_eq!(
            identity_fetch_url(path, &crate::targets::ProcessExecutor).unwrap(),
            expected
        );
        let selected = directory.path().join("src");
        fs::create_dir(&selected).unwrap();
        assert_eq!(
            crate::repository::local_identity(&selected, &crate::targets::ProcessExecutor).unwrap(),
            crate::repository::RepositoryIdentity::Github("acme".into(), "canonical".into())
        );
        let source = resolve_local_repository(path, &crate::targets::ProcessExecutor).unwrap();
        assert_eq!(source.fetch_url, "https://github.com/me/fork.git");
        assert_eq!(source.push_urls, ["https://github.com/me/fork.git"]);
    }

    #[test]
    fn no_remote_project_identity_is_its_canonical_repository() {
        let directory = initialized_repository();
        let nested = directory.path().join("src");
        fs::create_dir(&nested).unwrap();
        assert_eq!(
            crate::repository::local_identity(&nested, &crate::targets::ProcessExecutor).unwrap(),
            crate::repository::RepositoryIdentity::Local(directory.path().canonicalize().unwrap())
        );
    }

    fn repair_bundle(path: &Path) -> ProjectBundle {
        ProjectBundle {
            primary_repo: "repo".into(),
            repositories: vec![crate::config::ProjectRepository {
                id: "repo".into(),
                local: Some(path.to_path_buf()),
                github: None,
                destination: "repo".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        }
    }

    // Hard-won: d07fc1f0: a configured missing project looked selectable, then failed without an explanation
    #[test]
    fn a_missing_project_directory_is_reported_in_plain_language() {
        let directory = tempfile::tempdir().unwrap();
        let missing = directory.path().join("gone");
        let mut bundle = repair_bundle(&missing);
        bundle.repositories[0].id = "missingpath".into();
        let error = repository_remote_repairs(&bundle, &ProcessExecutor).unwrap_err();
        assert_eq!(
            crate::refusal::Refusal::of(&error).unwrap().message(),
            format!(
                "Project \"missingpath\": the directory {} does not exist.",
                missing.display()
            )
        );
    }

    #[test]
    fn stale_tracking_repair_is_reviewable_and_preserves_fetch_and_push_intent() {
        for remote in ["origin", "sole"] {
            let directory = initialized_repository();
            let path = directory.path();
            git(
                path,
                &["remote", "add", remote, "https://example.com/fetch.git"],
            );
            git(path, &["config", "branch.main.remote", "missing"]);
            git(path, &["config", "branch.main.merge", "refs/heads/main"]);
            git(
                path,
                &[
                    "config",
                    &format!("remote.{remote}.pushurl"),
                    "ssh://git@example.com/push.git",
                ],
            );
            if remote == "origin" {
                git(
                    path,
                    &[
                        "remote",
                        "add",
                        "publish",
                        "https://example.com/publish.git",
                    ],
                );
                git(path, &["config", "branch.main.pushRemote", "publish"]);
            }
            let bundle = repair_bundle(path);
            let repairs = repository_remote_repairs(&bundle, &ProcessExecutor).unwrap();
            assert_eq!(repairs.len(), 1);
            assert_eq!(repairs[0].replacement_remote, remote);
            assert_eq!(repairs[0].fetch_url, "https://example.com/fetch.git");
            let push_url = if remote == "origin" {
                "https://example.com/publish.git"
            } else {
                "ssh://git@example.com/push.git"
            };
            assert_eq!(repairs[0].push_urls, [display_url(push_url)]);
            assert_eq!(
                git_config(path, "branch.main.remote", &ProcessExecutor)
                    .unwrap()
                    .as_deref(),
                Some("missing")
            );
            apply_repository_remote_repairs(&bundle, &repairs, &ProcessExecutor).unwrap();
            assert_eq!(
                git_config(path, "branch.main.remote", &ProcessExecutor)
                    .unwrap()
                    .as_deref(),
                Some(remote)
            );
            assert_eq!(
                git_config(path, "branch.main.merge", &ProcessExecutor)
                    .unwrap()
                    .as_deref(),
                Some("refs/heads/main")
            );
            let source = resolve_local_repository(path, &ProcessExecutor).unwrap();
            assert_eq!(source.fetch_url, repairs[0].fetch_url);
            assert_eq!(source.push_urls, [push_url]);
            assert!(
                repository_remote_repairs(&bundle, &ProcessExecutor)
                    .unwrap()
                    .is_empty()
            );
        }
    }

    #[test]
    fn tracking_repair_rejects_changed_destinations_and_unrelated_repositories() {
        let directory = initialized_repository();
        let path = directory.path();
        git(
            path,
            &["remote", "add", "origin", "https://example.com/fetch.git"],
        );
        git(path, &["config", "branch.main.remote", "missing"]);
        let bundle = repair_bundle(path);
        let repairs = repository_remote_repairs(&bundle, &ProcessExecutor).unwrap();
        let other = initialized_repository();
        assert!(
            apply_repository_remote_repairs(
                &repair_bundle(other.path()),
                &repairs,
                &ProcessExecutor
            )
            .is_err()
        );
        git(
            path,
            &[
                "remote",
                "set-url",
                "origin",
                "https://example.com/changed.git",
            ],
        );
        assert!(apply_repository_remote_repairs(&bundle, &repairs, &ProcessExecutor).is_err());
        assert_eq!(
            git_config(path, "branch.main.remote", &ProcessExecutor)
                .unwrap()
                .as_deref(),
            Some("missing")
        );
    }

    #[test]
    fn tracking_repair_does_not_offer_an_unusable_or_ambiguous_destination() {
        let directory = initialized_repository();
        let path = directory.path();
        git(path, &["config", "branch.main.remote", "missing"]);
        git(path, &["remote", "add", "origin", "../local"]);
        let bundle = repair_bundle(path);
        assert!(repository_remote_repairs(&bundle, &ProcessExecutor).is_err());
        git(path, &["remote", "rename", "origin", "first"]);
        git(
            path,
            &[
                "remote",
                "set-url",
                "first",
                "https://example.com/first.git",
            ],
        );
        git(
            path,
            &["remote", "add", "second", "https://example.com/second.git"],
        );
        assert!(repository_remote_repairs(&bundle, &ProcessExecutor).is_err());
    }

    #[test]
    fn resolver_uses_a_nonorigin_sole_remote_for_fetch_and_push() {
        let directory = initialized_repository();
        git(
            directory.path(),
            &[
                "remote",
                "add",
                "upstream",
                "https://example.com/upstream.git",
            ],
        );

        let source = resolve_local_repository(directory.path(), &ProcessExecutor).unwrap();
        assert_eq!(source.fetch_url, "https://example.com/upstream.git");
        assert_eq!(source.push_urls, ["https://example.com/upstream.git"]);
    }

    #[test]
    fn resolver_honors_branch_push_remote_and_multiple_push_urls() {
        let directory = initialized_repository();
        git(
            directory.path(),
            &["remote", "add", "fetch", "https://example.com/fetch.git"],
        );
        git(
            directory.path(),
            &[
                "remote",
                "add",
                "publish",
                "https://example.com/publish.git",
            ],
        );
        git(directory.path(), &["config", "branch.main.remote", "fetch"]);
        git(
            directory.path(),
            &["config", "branch.main.pushRemote", "publish"],
        );
        git(
            directory.path(),
            &[
                "config",
                "--add",
                "remote.publish.pushurl",
                "ssh://git@example.com/one.git",
            ],
        );
        git(
            directory.path(),
            &[
                "config",
                "--add",
                "remote.publish.pushurl",
                "ssh://git@example.com/two.git",
            ],
        );

        let source = resolve_local_repository(directory.path(), &ProcessExecutor).unwrap();
        assert_eq!(source.fetch_url, "https://example.com/fetch.git");
        assert_eq!(
            source.push_urls,
            [
                "ssh://git@example.com/one.git",
                "ssh://git@example.com/two.git"
            ]
        );
    }

    #[test]
    fn resolver_uses_remote_push_default_when_branch_has_no_push_remote() {
        let directory = initialized_repository();
        git(
            directory.path(),
            &["remote", "add", "fetch", "https://example.com/fetch.git"],
        );
        git(
            directory.path(),
            &[
                "remote",
                "add",
                "publish",
                "https://example.com/publish.git",
            ],
        );
        git(directory.path(), &["config", "branch.main.remote", "fetch"]);
        git(
            directory.path(),
            &["config", "remote.pushDefault", "publish"],
        );

        let source = resolve_local_repository(directory.path(), &ProcessExecutor).unwrap();
        assert_eq!(source.fetch_url, "https://example.com/fetch.git");
        assert_eq!(source.push_urls, ["https://example.com/publish.git"]);
    }

    #[test]
    fn resolver_applies_fetch_and_push_url_rewrites() {
        let directory = initialized_repository();
        git(
            directory.path(),
            &["remote", "add", "fetch", "fetch:org/repo.git"],
        );
        git(
            directory.path(),
            &["remote", "add", "publish", "publish:org/repo.git"],
        );
        git(directory.path(), &["config", "branch.main.remote", "fetch"]);
        git(
            directory.path(),
            &["config", "branch.main.pushRemote", "publish"],
        );
        git(
            directory.path(),
            &["config", "url.https://example.com/.insteadOf", "fetch:"],
        );
        git(
            directory.path(),
            &[
                "config",
                "url.ssh://git@example.com/.pushInsteadOf",
                "publish:",
            ],
        );

        let source = resolve_local_repository(directory.path(), &ProcessExecutor).unwrap();
        assert_eq!(source.fetch_url, "https://example.com/org/repo.git");
        assert_eq!(source.push_urls, ["ssh://git@example.com/org/repo.git"]);
    }

    #[test]
    fn resolver_rejects_local_paths_and_ignores_dirty_or_unpublished_state() {
        let directory = initialized_repository();
        fs::write(directory.path().join("untracked"), "work").unwrap();
        git(
            directory.path(),
            &["remote", "add", "origin", "../another-repository"],
        );
        let error = resolve_local_repository(directory.path(), &ProcessExecutor).unwrap_err();
        assert!(
            format!("{error:#}").contains("local repository path"),
            "{error:#}"
        );
        let refusal = crate::refusal::Refusal::of(&error).expect("a reason the caller may see");
        assert!(refusal.message().contains("not a network URL"));
        assert!(!refusal.message().contains("another-repository"));
    }

    #[test]
    fn resolver_reports_missing_and_ambiguous_remote_selection() {
        let no_remote = initialized_repository();
        let error = resolve_local_repository(no_remote.path(), &ProcessExecutor).unwrap_err();
        let refusal = crate::refusal::Refusal::of(&error)
            .expect("a missing remote is a reason the caller may see, not a log reference");
        assert!(refusal.message().contains("has no remote"), "{error:#}");

        let ambiguous = initialized_repository();
        git(
            ambiguous.path(),
            &["remote", "add", "first", "https://example.com/first.git"],
        );
        git(
            ambiguous.path(),
            &["remote", "add", "second", "https://example.com/second.git"],
        );
        let error = resolve_local_repository(ambiguous.path(), &ProcessExecutor).unwrap_err();
        assert!(error.to_string().contains("multiple Git remotes"));
    }

    // Hard-won: DSH campaign 2026-10-23 (A-6): changed files showed git-quoted octal escapes for non-ASCII names
    #[test]
    fn git_status_names_files_as_they_are_on_disk_for_real_git_output() {
        let directory = initialized_repository();
        let path = directory.path();
        git(path, &["config", "user.name", "Status Test"]);
        git(path, &["config", "user.email", "status@example.test"]);
        fs::write(path.join("before.txt"), "one\ntwo\nthree\nfour\n").unwrap();
        fs::write(path.join("tracked 日本.txt"), "x\n").unwrap();
        git(path, &["add", "."]);
        git(path, &["commit", "-q", "-m", "base"]);
        git(path, &["mv", "before.txt", "after 名前.txt"]);
        fs::write(path.join("my notes 日本.txt"), "hello\n").unwrap();
        // Windows forbids `"` in a file name; the other names still exercise
        // spaces, non-ASCII text, and a rename there.
        #[cfg(not(windows))]
        fs::write(path.join("quo\"te.txt"), "q\n").unwrap();
        fs::write(path.join("tracked 日本.txt"), "x\ny\n").unwrap();
        let read = |args: &[&str]| {
            let output = Command::new("git")
                .args(args)
                .current_dir(path)
                .output()
                .unwrap();
            assert!(output.status.success());
            String::from_utf8(output.stdout).unwrap()
        };
        let status = parse_git_status(
            path.to_owned(),
            "main",
            None,
            &read(&NUMSTAT_ARGS),
            &read(&STATUS_ARGS),
        );
        let mut files: Vec<(&str, &str)> = status
            .changed
            .iter()
            .map(|file| (file.path.as_str(), file.kind()))
            .collect();
        files.sort();
        let mut expected: Vec<(&str, &str)> = vec![
            ("after 名前.txt", "renamed"),
            ("my notes 日本.txt", "new"),
            ("tracked 日本.txt", "modified"),
        ];
        #[cfg(not(windows))]
        expected.push(("quo\"te.txt", "new"));
        expected.sort();
        assert_eq!(files, expected);
        let tracked = status
            .changed
            .iter()
            .find(|file| file.path == "tracked 日本.txt")
            .unwrap();
        assert_eq!((tracked.added, tracked.removed), (Some(1), Some(0)));
    }

    #[test]
    fn git_status_parsing_joins_porcelain_names_with_numstat_counts() {
        let status = parse_git_status(
            PathBuf::from("/work"),
            "feature/x\n",
            Some("2\t1\n"),
            "12\t3\tsrc/main.rs\0-\t-\tlogo.png\x00\t5\t\0old.rs\0new.rs\0",
            " M src/main.rs\0?? notes.md\0R  new.rs\0old.rs\0A  logo.png\0",
        );
        assert_eq!(status.branch, "feature/x");
        assert_eq!((status.behind, status.ahead), (Some(2), Some(1)));
        assert_eq!(status.changed.len(), 4);
        let main = &status.changed[0];
        assert_eq!(
            (main.path.as_str(), main.kind()),
            ("src/main.rs", "modified")
        );
        assert_eq!((main.added, main.removed), (Some(12), Some(3)));
        assert_eq!(status.changed[1].kind(), "new");
        assert_eq!(status.changed[1].added, None);
        assert_eq!(
            (status.changed[2].path.as_str(), status.changed[2].kind()),
            ("new.rs", "renamed")
        );
        assert_eq!(status.changed[3].added, None, "binary files count nothing");
        assert_eq!(status.totals(), (12, 8), "a rename carries its own counts");
        assert_eq!(status.row_text(), "⎇ feature/x ↑1 ↓2 ±4");

        let clean = parse_git_status(PathBuf::from("/work"), "main", None, "", "");
        assert_eq!(clean.row_text(), "⎇ main");
        let none = parse_git_status(PathBuf::from("/work"), "not a git checkout", None, "", "");
        assert_eq!(none.row_text(), "");
    }

    #[test]
    fn parses_git_versions() {
        assert_eq!(parse_git_version("git version 2.53.0\n"), Some((2, 53, 0)));
        assert_eq!(
            parse_git_version("git version 2.39.5 (Apple Git-154)"),
            Some((2, 39, 5))
        );
        assert_eq!(
            parse_git_version("git version 2.53.0.windows.1"),
            Some((2, 53, 0))
        );
        assert_eq!(parse_git_version("git version 2.40"), Some((2, 40, 0)));
        assert_eq!(parse_git_version("not git"), None);
        assert!(parse_git_version("git version 2.34.1").unwrap() < MINIMUM_GIT_VERSION);
        assert!(parse_git_version("git version 2.39.5").unwrap() >= MINIMUM_GIT_VERSION);
    }

    // A Windows host's Git prints drive paths with `/`; they are kept as printed.
    #[test]
    fn a_windows_git_path_is_kept_as_git_printed_it() {
        let directory = Path::new(r"C:\work\repo");
        assert_eq!(
            resolve_git_path(directory, "C:/work/repo/.git").unwrap(),
            Path::new("C:/work/repo/.git")
        );
        assert!(resolve_git_path(Path::new("relative"), "C:/work/repo/.git").is_err());
    }
}
