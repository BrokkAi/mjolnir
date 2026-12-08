//! Worker-owned Git capture for push review.

use anyhow::{Context, Result};
use mj_checkpoint::archive::{
    GitCommand, GitCommandRunner, GitOutput, diff_between_trees, numstat_between_trees,
    session_start_scope,
};
use mj_core::relay::{FileLineChange, RepoDelta};
use mj_review::delta::RawDiffSummary;
use mj_review::{REVIEW_CAPTURE_DIFF_LIMIT, bound_review_section};
use std::collections::{BTreeMap, BTreeSet, HashSet};
use std::path::{Path, PathBuf};
use std::time::Duration;

#[derive(Debug)]
pub struct PushCapture {
    pub delta: RepoDelta,
    pub base: PushBase,
    pub head_commit: String,
    pub stacked: Option<String>,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub enum ReviewBaseMode {
    #[default]
    Auto,
    Default,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum PushBase {
    ReviewPoint {
        commit: String,
    },
    MergeBase {
        default_branch: String,
        commit: String,
    },
    MergedReviewPoint {
        commit: String,
        merge_base: String,
        default_branch: String,
    },
    SessionStart {
        commit: String,
    },
    /// HEAD shares no history with the session start or a default branch,
    /// as on an orphan branch: every commit it holds is reviewed.
    Root,
}

impl PushBase {
    pub fn commit(&self) -> Option<&str> {
        match self {
            Self::ReviewPoint { commit }
            | Self::MergeBase { commit, .. }
            | Self::MergedReviewPoint { commit, .. }
            | Self::SessionStart { commit } => Some(commit),
            Self::Root => None,
        }
    }
}

#[derive(Debug)]
pub enum PushCaptureRefusal {
    DirtyTracked { files: Vec<PathBuf> },
    NoHead,
    Git(anyhow::Error),
}

impl From<anyhow::Error> for PushCaptureRefusal {
    fn from(error: anyhow::Error) -> Self {
        Self::Git(error)
    }
}

impl std::fmt::Display for PushCaptureRefusal {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::DirtyTracked { files } => {
                formatter.write_str("commit or stash these tracked changes first:")?;
                for file in files {
                    write!(formatter, "\n  {}", file.display())?;
                }
                Ok(())
            }
            Self::NoHead => formatter.write_str("the repository has no HEAD commit"),
            Self::Git(error) => write!(formatter, "{error:#}"),
        }
    }
}

impl std::error::Error for PushCaptureRefusal {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Git(error) => Some(error.as_ref()),
            _ => None,
        }
    }
}

/// Captures committed work only, using the last reviewed commit within the
/// branch's current merge-base boundary.
pub fn capture_pushable_commits(
    runner: &dyn GitCommandRunner,
    root: &Path,
    session_start_head: &str,
) -> std::result::Result<PushCapture, PushCaptureRefusal> {
    capture_pushable_commits_with_mode(runner, root, session_start_head, ReviewBaseMode::Auto)
}

pub fn capture_pushable_commits_with_mode(
    runner: &dyn GitCommandRunner,
    root: &Path,
    session_start_head: &str,
    mode: ReviewBaseMode,
) -> std::result::Result<PushCapture, PushCaptureRefusal> {
    let status = checked_git(
        runner,
        root,
        &["status", "--porcelain", "--untracked-files=no", "-z"],
    )?;
    let mut entries = status.split(|byte| *byte == 0);
    let mut files = Vec::new();
    while let Some(entry) = entries.next() {
        if entry.len() < 4 {
            continue;
        }
        files.push(PathBuf::from(
            String::from_utf8_lossy(&entry[3..]).into_owned(),
        ));
        if entry[..2].iter().any(|byte| matches!(byte, b'R' | b'C')) {
            entries.next();
        }
    }
    if !files.is_empty() {
        return Err(PushCaptureRefusal::DirtyTracked { files });
    }
    let head = resolve_head(runner, root)?.ok_or(PushCaptureRefusal::NoHead)?;
    let mut base = if merge_base(runner, root, session_start_head, &head)?.is_some() {
        PushBase::SessionStart {
            commit: session_start_head.to_owned(),
        }
    } else {
        PushBase::Root
    };
    let default = default_branch(runner, root)?;
    let origin_head = origin_head_default(runner, root)?;
    let head_ref = run(runner, root, &["symbolic-ref", "-q", "HEAD"])?;
    if head_ref.status != 0 && head_ref.status != 1 {
        return Err(anyhow::anyhow!(
            "read HEAD branch: {}",
            String::from_utf8_lossy(&head_ref.stderr)
        )
        .into());
    }
    let head_ref_status = head_ref.status;
    let head_ref = std::str::from_utf8(&head_ref.stdout).ok().map(str::trim);
    let branch_utf8 = head_ref.is_some() || head_ref_status == 1;
    let branch = head_ref.and_then(|name| name.strip_prefix("refs/heads/"));
    let default_name = default.as_deref().and_then(|name| {
        name.strip_prefix("refs/remotes/origin/")
            .or_else(|| name.strip_prefix("refs/heads/"))
    });
    let on_default =
        branch.is_some_and(|name| name == "main" || name == "master" || Some(name) == default_name);
    let origin_id = origin_url_id(runner, root)?;
    let allow_stacked = origin_id.is_some()
        && mode == ReviewBaseMode::Auto
        && !on_default
        && origin_head.is_some()
        && branch_utf8;
    let default_mb = match &default {
        Some(default) => merge_base(runner, root, &head, default)?,
        None => None,
    };
    if let (Some(default), Some(mb)) = (&default, &default_mb)
        && mb != &head
    {
        base = PushBase::MergeBase {
            default_branch: default.clone(),
            commit: mb.clone(),
        };
    }
    let mut boundary_is_stacked = false;
    let mut used_stacked_boundary = false;
    let mut boundary_merge = None;
    if allow_stacked
        && let Some((reference, boundary, merge_with)) = stacked_boundary(
            runner,
            root,
            &head,
            branch,
            default.as_deref(),
            default_mb.as_deref(),
            origin_id.as_deref().unwrap(),
        )?
    {
        used_stacked_boundary = true;
        boundary_is_stacked = !has_full_review(runner, root, &boundary)?;
        boundary_merge = merge_with;
        base = PushBase::MergeBase {
            default_branch: reference,
            commit: boundary,
        };
    }
    // Git filters the reviewed refs to HEAD's history within the boundary,
    // then keeps the one that every other candidate leads to.
    let mut filters = vec![format!("--merged={head}")];
    if let Some(boundary) = base.commit() {
        filters.push(format!("--contains={boundary}"));
    }
    let eligible = reviewed_refs(
        runner,
        root,
        &filters,
        if allow_stacked {
            origin_id.as_deref()
        } else {
            None
        },
    )?;
    if let PushBase::MergeBase { commit, .. } = &base
        && eligible.full_commits.contains(commit)
    {
        boundary_is_stacked = false;
    }
    if let Some(commit) = select_reviewed_ancestor(runner, root, &eligible)?
        && boundary_merge.is_none()
        && !matches!(&base, PushBase::MergeBase { commit: mb, .. } if *mb == commit)
    {
        base = PushBase::ReviewPoint { commit };
    }
    // Reviewed work merged with newer default-branch history: diff from Git's
    // merge of the two, so the reviewer sees only resolutions and later edits.
    let mut merged = None;
    let mut merged_full_commits = HashSet::new();
    let mut push_review_warning = None;
    if let PushBase::MergeBase {
        default_branch,
        commit: mb,
    } = &base
    {
        let eligible = reviewed_refs(
            runner,
            root,
            &[format!("--merged={head}"), format!("--no-merged={mb}")],
            if allow_stacked {
                origin_id.as_deref()
            } else {
                None
            },
        )?;
        merged_full_commits = eligible.full_commits.clone();
        let reviewed = if boundary_merge.is_some() {
            Some(mb.clone())
        } else {
            select_reviewed_ancestor(runner, root, &eligible)?
        };
        if let Some(reviewed) = reviewed {
            let reviewed = reviewed.as_str();
            let merge_target = boundary_merge.as_deref().unwrap_or(mb);
            let version = checked_git_text(runner, root, &["version"])?;
            let found = mj_core::local_git::parse_git_version(&version);
            let floor = mj_core::local_git::MINIMUM_GIT_VERSION;
            if found.is_some_and(|found| found >= floor) {
                merged = Some(merged_review_tree(
                    runner,
                    root,
                    reviewed,
                    merge_target,
                    &head,
                )?);
            } else if boundary_merge.is_none() && !used_stacked_boundary {
                push_review_warning = Some(format!(
                    "Pushed without review: Git {} in {} is older than {}.{}.{} or its version could not be read, so Mjolnir could not separate this merge's new changes from reviewed work. Upgrade Git to review merged work.",
                    version
                        .trim()
                        .strip_prefix("git version ")
                        .unwrap_or(version.trim()),
                    root.display(),
                    floor.0,
                    floor.1,
                    floor.2
                ));
            }
            if boundary_merge.is_some() && !found.is_some_and(|found| found >= floor) {
                base = PushBase::MergeBase {
                    default_branch: default
                        .clone()
                        .expect("stacked boundary has a default branch"),
                    commit: merge_target.to_owned(),
                };
                boundary_is_stacked = false;
                boundary_merge = None;
            } else if found.is_some_and(|found| found >= floor) || !used_stacked_boundary {
                base = PushBase::MergedReviewPoint {
                    commit: reviewed.to_owned(),
                    merge_base: merge_target.to_owned(),
                    default_branch: default_branch.clone(),
                };
            }
        }
    }
    let merged_in = match &base {
        PushBase::MergedReviewPoint { merge_base, .. } => vec![merge_base.clone()],
        _ => Vec::new(),
    };
    let current = checked_git_text(
        runner,
        root,
        &["rev-parse", "--verify", &format!("{head}^{{tree}}")],
    )?;
    let baseline = match (merged, base.commit()) {
        (Some(tree), _) => tree,
        (None, _) if push_review_warning.is_some() => current.clone(),
        (None, Some(commit)) => checked_git_text(
            runner,
            root,
            &["rev-parse", "--verify", &format!("{commit}^{{tree}}")],
        )?,
        (None, None) => mj_checkpoint::archive::empty_tree_id(runner, root)?,
    };
    let (patch, files) = capture_diff(runner, root, &baseline, &current)?;
    let mut delta = build_delta(root, Some(baseline), current, patch, files, merged_in, None);
    delta.base_commit = base.commit().map(str::to_owned);
    delta.push_review_warning = push_review_warning;
    delta.head_commit = Some(head.clone());
    let stacked = match &base {
        PushBase::ReviewPoint { commit } => !eligible.full_commits.contains(commit),
        PushBase::MergeBase { .. } => boundary_is_stacked,
        PushBase::MergedReviewPoint { commit, .. } => {
            boundary_is_stacked
                || (boundary_merge.is_none() && !merged_full_commits.contains(commit))
        }
        PushBase::SessionStart { .. } | PushBase::Root => false,
    };
    let stacked = if stacked { origin_id.clone() } else { None };
    delta.stacked = stacked.clone();
    delta.base_kind = Some(match &base {
        PushBase::ReviewPoint { .. } => "review point".into(),
        PushBase::MergeBase { default_branch, .. } => format!("merge base with {default_branch}"),
        PushBase::MergedReviewPoint { default_branch, .. } if boundary_merge.is_some() => {
            format!(
                "merge base with {default_branch} merged with {}",
                default.as_deref().unwrap_or("default branch")
            )
        }
        PushBase::MergedReviewPoint { default_branch, .. } => {
            format!("review point merged with {default_branch}")
        }
        PushBase::SessionStart { .. } => "session start".into(),
        PushBase::Root => "no shared history".into(),
    });
    if stacked.is_some()
        && matches!(
            base,
            PushBase::MergeBase { .. } | PushBase::MergedReviewPoint { .. }
        )
    {
        delta.base_kind.as_mut().unwrap().push_str(" (stacked)");
    }
    Ok(PushCapture {
        stacked,
        delta,
        base,
        head_commit: head,
    })
}

/// The tree Git makes by merging the reviewed point with default-branch work,
/// as the base for reviewing `head`.
///
/// A text conflict leaves markers in that tree, so the diff to `head` shows its
/// resolution. A binary, modify/delete or submodule conflict leaves one side's
/// version instead; when `head` resolved it to that same version, the diff
/// would show nothing. Such paths are removed from the base, so the reviewer
/// sees each in full.
fn merged_review_tree(
    runner: &dyn GitCommandRunner,
    root: &Path,
    reviewed: &str,
    merge_base_commit: &str,
    head: &str,
) -> Result<String> {
    let output = run(
        runner,
        root,
        &[
            "merge-tree",
            "--write-tree",
            "--allow-unrelated-histories",
            "--no-messages",
            "--name-only",
            "-z",
            reviewed,
            merge_base_commit,
        ],
    )?;
    // Status 1 means conflicts; the tree is still written.
    if !matches!(output.status, 0 | 1) {
        anyhow::bail!(
            "git merge-tree failed with status {}: {}",
            output.status,
            String::from_utf8_lossy(&output.stderr)
        );
    }
    // Paths are raw bytes: a file name need not be UTF-8.
    let mut fields = output
        .stdout
        .split(|byte| *byte == 0)
        .filter(|field| !field.is_empty());
    let tree = std::str::from_utf8(fields.next().context("git merge-tree printed no tree id")?)?
        .to_owned();
    let conflicted = fields
        .map(mj_core::path_input::from_git_bytes)
        .collect::<Result<BTreeSet<_>>>()?;
    if conflicted.is_empty() {
        return Ok(tree);
    }
    let merged = tree_entries(runner, root, &tree, &conflicted)?;
    let resolved = tree_entries(runner, root, head, &conflicted)?;
    let hidden: Vec<PathBuf> = conflicted
        .into_iter()
        .filter(|path| merged.get(path) == resolved.get(path))
        .collect();
    if hidden.is_empty() {
        return Ok(tree);
    }
    mj_checkpoint::archive::tree_without_paths(runner, root, &tree, &hidden)
}

/// The mode and object of each of `paths` that `tree_ish` holds.
fn tree_entries(
    runner: &dyn GitCommandRunner,
    root: &Path,
    tree_ish: &str,
    paths: &BTreeSet<PathBuf>,
) -> Result<BTreeMap<PathBuf, Vec<u8>>> {
    let mut arguments: Vec<std::ffi::OsString> =
        ["--literal-pathspecs", "ls-tree", "-r", "-z", tree_ish, "--"]
            .map(Into::into)
            .to_vec();
    arguments.extend(paths.iter().map(|path| path.as_os_str().to_owned()));
    let output = runner.run(
        root,
        &GitCommand {
            arguments,
            stdin: Vec::new(),
            env: Vec::new(),
        },
    )?;
    anyhow::ensure!(
        output.status == 0,
        "git ls-tree failed with status {}: {}",
        output.status,
        String::from_utf8_lossy(&output.stderr)
    );
    let mut entries = BTreeMap::new();
    for record in output.stdout.split(|byte| *byte == 0) {
        if let Some(tab) = record.iter().position(|byte| *byte == b'\t') {
            entries.insert(
                mj_core::path_input::from_git_bytes(&record[tab + 1..])?,
                record[..tab].to_vec(),
            );
        }
    }
    Ok(entries)
}

fn origin_head_default(runner: &dyn GitCommandRunner, root: &Path) -> Result<Option<String>> {
    let output = run(
        runner,
        root,
        &["symbolic-ref", "-q", "refs/remotes/origin/HEAD"],
    )?;
    match output.status {
        0 => {
            let Ok(target) = std::str::from_utf8(&output.stdout) else {
                return Ok(None);
            };
            let target = target.trim().to_owned();
            if target.starts_with("refs/remotes/origin/")
                && resolve_commit(runner, root, &target)?.is_some()
            {
                Ok(Some(target))
            } else {
                Ok(None)
            }
        }
        1 => Ok(None),
        _ => anyhow::bail!(
            "read origin's default branch: {}",
            String::from_utf8_lossy(&output.stderr)
        ),
    }
}

fn default_branch(runner: &dyn GitCommandRunner, root: &Path) -> Result<Option<String>> {
    if let Some(target) = origin_head_default(runner, root)? {
        return Ok(Some(target));
    }
    for branch in [
        "refs/remotes/origin/main",
        "refs/remotes/origin/master",
        "refs/heads/main",
        "refs/heads/master",
    ] {
        if resolve_commit(runner, root, branch)?.is_some() {
            return Ok(Some(branch.to_owned()));
        }
    }
    Ok(None)
}

fn tree_of(runner: &dyn GitCommandRunner, root: &Path, commit: &str) -> Result<String> {
    checked_git_text(
        runner,
        root,
        &["rev-parse", "--verify", &format!("{commit}^{{tree}}")],
    )
}

fn has_full_review(runner: &dyn GitCommandRunner, root: &Path, commit: &str) -> Result<bool> {
    let tree = tree_of(runner, root, commit)?;
    Ok(checked_git_text(
        runner,
        root,
        &[
            "for-each-ref",
            "--format=%(objectname)",
            &format!("refs/mj/reviewed/{tree}"),
        ],
    )?
    .lines()
    .any(|recorded| recorded == commit))
}

fn has_full_or_override(runner: &dyn GitCommandRunner, root: &Path, commit: &str) -> Result<bool> {
    let tree = tree_of(runner, root, commit)?;
    Ok(!checked_git_text(
        runner,
        root,
        &[
            "for-each-ref",
            "--format=%(refname)",
            &format!("refs/mj/reviewed/{tree}"),
            &format!("refs/mj/overridden/{tree}"),
        ],
    )?
    .is_empty())
}

fn is_ancestor(runner: &dyn GitCommandRunner, root: &Path, a: &str, b: &str) -> Result<bool> {
    let result = run(runner, root, &["merge-base", "--is-ancestor", a, b])?;
    match result.status {
        0 => Ok(true),
        1 => Ok(false),
        _ => anyhow::bail!(
            "check ancestry: {}",
            String::from_utf8_lossy(&result.stderr)
        ),
    }
}

fn is_non_relative_remote_url(url: &str) -> bool {
    if url.starts_with("file://") {
        return url.starts_with("file:///");
    }
    if url.starts_with('/') {
        return true;
    }
    let bytes = url.as_bytes();
    if bytes.len() >= 2 && bytes[0].is_ascii_alphabetic() && bytes[1] == b':' {
        return bytes.get(2).is_some_and(|b| matches!(b, b'/' | b'\\'));
    }
    if let Some((scheme, _)) = url.split_once("://") {
        let mut bytes = scheme.bytes();
        if bytes.next().is_some_and(|b| b.is_ascii_alphabetic())
            && bytes.all(|b| b.is_ascii_alphanumeric() || matches!(b, b'+' | b'.' | b'-'))
        {
            return true;
        }
    }
    url.split_once(':').is_some_and(|(host, path)| {
        !host.is_empty() && !path.is_empty() && !host.contains(['/', '\\'])
    })
}

fn origin_url_id(runner: &dyn GitCommandRunner, root: &Path) -> Result<Option<String>> {
    let fetch = run(
        runner,
        root,
        &["remote", "get-url", "--all", "--", "origin"],
    )?;
    let push = run(
        runner,
        root,
        &["remote", "get-url", "--push", "--all", "--", "origin"],
    )?;
    if fetch.status != 0 || push.status != 0 || fetch.stdout != push.stdout {
        return Ok(None);
    }
    let Ok(url) = std::str::from_utf8(&fetch.stdout) else {
        return Ok(None);
    };
    let url = url.trim_end_matches(['\r', '\n']);
    if !is_non_relative_remote_url(url) || url.contains(['\r', '\n']) {
        return Ok(None);
    }
    let output = runner.run(
        root,
        &GitCommand {
            arguments: ["hash-object", "--stdin"].map(Into::into).to_vec(),
            stdin: url.as_bytes().to_vec(),
            env: Vec::new(),
        },
    )?;
    anyhow::ensure!(
        output.status == 0,
        "hash remote URL: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    let id = String::from_utf8(output.stdout)?.trim().to_owned();
    mj_checkpoint::archive::validate_review_remote_id(&id)?;
    Ok(Some(id))
}

fn stacked_boundary(
    runner: &dyn GitCommandRunner,
    root: &Path,
    head: &str,
    branch: Option<&str>,
    default: Option<&str>,
    default_mb: Option<&str>,
    remote_id: &str,
) -> Result<Option<(String, String, Option<String>)>> {
    let overrides = checked_git_text(
        runner,
        root,
        &[
            "for-each-ref",
            &format!("--merged={head}"),
            "--format=%(objectname)",
            "refs/mj/overridden/",
            &format!("refs/mj/overridden-stacked/{remote_id}/"),
        ],
    )?;
    let mut unbaselined = Vec::new();
    for commit in overrides.lines() {
        if let Some(mb) = default_mb
            && is_ancestor(runner, root, commit, mb)?
        {
            continue;
        }
        let tree = tree_of(runner, root, commit)?;
        if checked_git_text(
            runner,
            root,
            &[
                "for-each-ref",
                "--format=%(objectname)",
                &format!("refs/mj/reviewed/{tree}"),
                &format!("refs/mj/reviewed-stacked/{remote_id}/{tree}"),
            ],
        )?
        .lines()
        .all(|recorded| recorded != commit)
        {
            unbaselined.push(commit.to_owned());
        }
    }
    let excluded: HashSet<Vec<u8>> = if unbaselined.is_empty() {
        HashSet::new()
    } else {
        let filters: Vec<_> = unbaselined
            .iter()
            .map(|commit| format!("--contains={commit}"))
            .collect();
        let mut args = vec!["for-each-ref", "--format=%(refname)"];
        args.extend(filters.iter().map(String::as_str));
        args.push("refs/remotes/origin/");
        checked_git(runner, root, &args)?
            .split(|byte| *byte == b'\n')
            .filter(|line| !line.is_empty())
            .map(<[u8]>::to_vec)
            .collect()
    };
    let refs = checked_git(
        runner,
        root,
        &[
            "for-each-ref",
            "--format=%(refname) %(objectname) %(objecttype)",
            "refs/remotes/origin/",
        ],
    )?;
    let mut remote = Vec::new();
    for line in refs.split(|byte| *byte == b'\n') {
        let mut fields = line.split(|byte| *byte == b' ');
        let (Some(name), Some(oid), Some(kind)) = (fields.next(), fields.next(), fields.next())
        else {
            continue;
        };
        if kind != b"commit"
            || name == b"refs/remotes/origin/HEAD"
            || branch.is_some_and(|b| name == format!("refs/remotes/origin/{b}").as_bytes())
        {
            continue;
        }
        if !excluded.contains(name) {
            remote.push((name.to_vec(), std::str::from_utf8(oid)?.to_owned()));
        }
    }
    if remote.is_empty() {
        return Ok(None);
    }
    let input: String = remote.iter().map(|(_, oid)| format!("^{oid}\n")).collect();
    let output = runner.run(
        root,
        &GitCommand {
            arguments: ["rev-list", "--stdin", "--boundary", head]
                .map(Into::into)
                .to_vec(),
            stdin: input.into_bytes(),
            env: Vec::new(),
        },
    )?;
    anyhow::ensure!(
        output.status == 0,
        "find stacked boundary: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    let output = String::from_utf8(output.stdout)?;
    let mut merge_with = None;
    let boundary = if !output.lines().any(|l| !l.starts_with('-')) {
        if let Some(default) = default
            && is_ancestor(runner, root, head, default)?
        {
            return Ok(None);
        }
        head.to_owned()
    } else {
        let boundaries: BTreeSet<_> = output.lines().filter_map(|l| l.strip_prefix('-')).collect();
        if boundaries.is_empty() {
            return Ok(None);
        }
        let mut args = vec!["merge-base", "--independent"];
        args.extend(boundaries);
        let independent_text = checked_git_text(runner, root, &args)?;
        let independent: Vec<_> = independent_text.lines().collect();
        let mut non_default = Vec::new();
        for c in &independent {
            if let Some(default) = default
                && is_ancestor(runner, root, c, default)?
            {
                continue;
            }
            non_default.push(*c);
        }
        if non_default.is_empty() {
            return Ok(None);
        }
        if independent.len() == 1 {
            non_default[0].to_owned()
        } else {
            let mut qualifying = Vec::new();
            for c in &non_default {
                let c = *c;
                let refs = reviewed_refs(
                    runner,
                    root,
                    &[format!("--merged={head}"), format!("--no-merged={c}")],
                    Some(remote_id),
                )?;
                let refs = ReviewedRefs {
                    selected: None,
                    ..refs
                };
                let Some(r) = select_reviewed_ancestor(runner, root, &refs)? else {
                    continue;
                };
                let mut all = true;
                for o in &independent {
                    if *o != c && !is_ancestor(runner, root, o, &r)? {
                        all = false;
                        break;
                    }
                }
                if all {
                    qualifying.push(c);
                }
            }
            if qualifying.len() == 1 {
                qualifying[0].to_owned()
            } else if qualifying.is_empty() && non_default.len() == 1 && default_mb.is_some() {
                let candidate = non_default[0];
                let mb = default_mb.unwrap();
                for other in &independent {
                    if *other != candidate && !is_ancestor(runner, root, other, mb)? {
                        return Ok(None);
                    }
                }
                let refs = reviewed_refs(
                    runner,
                    root,
                    &[format!("--merged={head}"), format!("--no-merged={mb}")],
                    Some(remote_id),
                )?;
                for reviewed in &refs.commits {
                    if reviewed != candidate && is_ancestor(runner, root, candidate, reviewed)? {
                        return Ok(None);
                    }
                }
                merge_with = Some(mb.to_owned());
                candidate.to_owned()
            } else {
                return Ok(None);
            }
        }
    };
    let containing: HashSet<Vec<u8>> = checked_git(
        runner,
        root,
        &[
            "for-each-ref",
            "--format=%(refname)",
            &format!("--contains={boundary}"),
            "refs/remotes/origin/",
        ],
    )?
    .split(|byte| *byte == b'\n')
    .filter(|line| !line.is_empty())
    .map(<[u8]>::to_vec)
    .collect();
    let mut matching: Vec<_> = remote
        .into_iter()
        .filter(|(name, _)| containing.contains(name))
        .map(|(name, oid)| (oid != boundary, name))
        .collect();
    matching.sort();
    Ok(matching.into_iter().next().map(|(_, name)| {
        (
            String::from_utf8_lossy(&name).into_owned(),
            boundary,
            merge_with,
        )
    }))
}

/// The best common ancestor of two commits, or `None` when they share no history.
fn merge_base(
    runner: &dyn GitCommandRunner,
    root: &Path,
    one: &str,
    other: &str,
) -> Result<Option<String>> {
    let output = run(runner, root, &["merge-base", one, other])?;
    match output.status {
        0 => Ok(Some(String::from_utf8(output.stdout)?.trim().to_owned())),
        1 => Ok(None),
        _ => anyhow::bail!(
            "find a merge base: {}",
            String::from_utf8_lossy(&output.stderr)
        ),
    }
}

pub fn checked_git(runner: &dyn GitCommandRunner, root: &Path, args: &[&str]) -> Result<Vec<u8>> {
    let output = run(runner, root, args)?;
    anyhow::ensure!(
        output.status == 0,
        "git {}: {}",
        args.join(" "),
        String::from_utf8_lossy(&output.stderr)
    );
    Ok(output.stdout)
}

/// Makes `revision` the base of the next push review of `root`. The commit's
/// tree must already be recorded as reviewed or overridden, which is what lets
/// the agent move the base only to work a review has seen. Returns the commit
/// and tree.
pub fn set_review_base(
    runner: &dyn GitCommandRunner,
    root: &Path,
    revision: &str,
) -> Result<(String, String)> {
    anyhow::ensure!(
        !revision.is_empty() && !revision.starts_with('-'),
        "{revision:?} is not a commit; pass a commit hash from a review verdict"
    );
    let resolve = |suffix: &str| -> Result<String> {
        checked_git_text(
            runner,
            root,
            &[
                "rev-parse",
                "--verify",
                "--quiet",
                &format!("{revision}{suffix}"),
            ],
        )
        .map_err(|_| {
            anyhow::anyhow!(
                "{revision} is not a commit in {}; pass a commit hash from a review verdict",
                root.display()
            )
        })
    };
    let commit = resolve("^{commit}")?;
    let tree = resolve("^{tree}")?;
    let recorded = checked_git_text(
        runner,
        root,
        &[
            "for-each-ref",
            "--format=%(refname)",
            &format!("refs/mj/reviewed/{tree}"),
            &format!("refs/mj/overridden/{tree}"),
        ],
    )?;
    let mut stacked = None;
    if recorded.is_empty() {
        let remote_id = origin_url_id(runner, root)?;
        if let Some(id) = &remote_id {
            let refs = checked_git_text(
                runner,
                root,
                &[
                    "for-each-ref",
                    "--format=%(refname)",
                    &format!("refs/mj/reviewed-stacked/{id}/{tree}"),
                    &format!("refs/mj/overridden-stacked/{id}/{tree}"),
                ],
            )?;
            if !refs.is_empty() {
                stacked = remote_id;
            }
        }
        if stacked.is_none() {
            let other_refs = checked_git_text(
                runner,
                root,
                &[
                    "for-each-ref",
                    "--format=%(refname)",
                    &format!("refs/mj/reviewed-stacked/*/{tree}"),
                    &format!("refs/mj/overridden-stacked/*/{tree}"),
                ],
            )?;
            if !other_refs.is_empty() {
                anyhow::bail!(
                    "commit {commit} was only reviewed as a stacked baseline for a different remote URL; call request_review with base: \"default\" or restore the matching origin URL"
                );
            }
            anyhow::bail!(
                "commit {commit} was never reviewed or overridden in {}; call request_review first, then call set_baseline once the verdict is clean or you have overridden it",
                root.display()
            );
        }
    }
    record_review_base_with_scope(runner, root, &tree, &commit, stacked.as_deref())?;
    Ok((commit, tree))
}

/// Records a clean review or an accepted explicit baseline in one transaction.
pub fn record_review_base(
    runner: &dyn GitCommandRunner,
    root: &Path,
    tree: &str,
    commit: &str,
) -> Result<()> {
    record_review_base_with_scope(runner, root, tree, commit, None)
}

pub fn record_review_base_with_scope(
    runner: &dyn GitCommandRunner,
    root: &Path,
    tree: &str,
    commit: &str,
    stacked: Option<&str>,
) -> Result<()> {
    let tier = if let Some(id) = stacked {
        mj_checkpoint::archive::validate_review_remote_id(id)?;
        format!("reviewed-stacked/{id}")
    } else {
        "reviewed".to_owned()
    };
    let selected = worktree_review_base_ref(runner, root, stacked)?;
    let output = runner.run(
        root,
        &GitCommand {
            arguments: ["update-ref", "--stdin"].map(Into::into).to_vec(),
            stdin: format!("update refs/mj/{tier}/{tree} {commit}\nupdate {selected} {commit}\n")
                .into_bytes(),
            env: Vec::new(),
        },
    )?;
    anyhow::ensure!(
        output.status == 0,
        "set the review base: {}",
        String::from_utf8_lossy(&output.stderr)
    );
    Ok(())
}

fn worktree_review_base_ref(
    runner: &dyn GitCommandRunner,
    root: &Path,
    remote_id: Option<&str>,
) -> Result<String> {
    let scope = session_start_scope(runner, root)?;
    match remote_id {
        Some(id) => mj_checkpoint::archive::push_review_base_stacked_ref(&scope, id),
        None => Ok(mj_checkpoint::archive::push_review_base_ref(&scope)),
    }
}

struct ReviewedRefs {
    commits: Vec<String>,
    full_commits: HashSet<String>,
    selected: Option<String>,
}

/// Reviewed commits and this worktree's selected bases matching the filters.
fn reviewed_refs(
    runner: &dyn GitCommandRunner,
    root: &Path,
    filters: &[String],
    remote_id: Option<&str>,
) -> Result<ReviewedRefs> {
    let full_selected = worktree_review_base_ref(runner, root, None)?;
    let stacked_selected = remote_id
        .map(|id| worktree_review_base_ref(runner, root, Some(id)))
        .transpose()?;
    let mut args = vec!["for-each-ref", "--format=%(objectname) %(refname)"];
    args.extend(filters.iter().map(String::as_str));
    args.push("refs/mj/reviewed/");
    args.push(&full_selected);
    let stacked_prefix = remote_id.map(|id| format!("refs/mj/reviewed-stacked/{id}/"));
    if let Some(prefix) = &stacked_prefix {
        args.push(prefix);
    }
    if let Some(selected) = &stacked_selected {
        args.push(selected);
    }
    let mut refs = ReviewedRefs {
        commits: Vec::new(),
        full_commits: HashSet::new(),
        selected: None,
    };
    let mut selected = Vec::new();
    for line in checked_git_text(runner, root, &args)?.lines() {
        let (commit, name) = line
            .split_once(' ')
            .context("read the reviewed ref's name")?;
        refs.commits.push(commit.to_owned());
        if name.starts_with("refs/mj/reviewed/") || name == full_selected {
            refs.full_commits.insert(commit.to_owned());
        }
        if name == full_selected || stacked_selected.as_deref() == Some(name) {
            selected.push(commit.to_owned());
        }
    }
    if !selected.is_empty() {
        let mut args = vec!["merge-base", "--independent"];
        args.extend(selected.iter().map(String::as_str));
        let independent = checked_git_text(runner, root, &args)?;
        let mut tips = independent.lines();
        if let (Some(tip), None) = (tips.next(), tips.next()) {
            refs.selected = Some(tip.to_owned());
        }
    }
    Ok(refs)
}

/// Advance when every candidate leads to one reviewed commit. When reviewed
/// histories are incomparable, retain the worktree's eligible selected base.
fn select_reviewed_ancestor(
    runner: &dyn GitCommandRunner,
    root: &Path,
    candidates: &ReviewedRefs,
) -> Result<Option<String>> {
    if candidates.commits.is_empty() {
        return Ok(None);
    }
    let mut args = vec!["merge-base", "--independent"];
    args.extend(candidates.commits.iter().map(String::as_str));
    let tips = checked_git_text(runner, root, &args)?;
    let mut tips = tips.lines();
    if let (Some(tip), None) = (tips.next(), tips.next()) {
        return Ok(Some(tip.to_owned()));
    }
    Ok(candidates.selected.clone())
}

pub fn later_review_base(
    runner: &dyn GitCommandRunner,
    root: &Path,
    revision: &str,
) -> Result<Option<(String, String)>> {
    anyhow::ensure!(
        !revision.is_empty() && !revision.starts_with('-'),
        "invalid review commit"
    );
    let commit = checked_git_text(
        runner,
        root,
        &["rev-parse", "--verify", &format!("{revision}^{{commit}}")],
    )?;
    let head = checked_git_text(runner, root, &["rev-parse", "HEAD"])?;
    let remote_id = origin_url_id(runner, root)?;
    let later = reviewed_refs(
        runner,
        root,
        &[format!("--contains={commit}"), format!("--merged={head}")],
        if has_full_or_override(runner, root, &commit)? {
            None
        } else {
            remote_id.as_deref()
        },
    )?;
    let Some(candidate) =
        select_reviewed_ancestor(runner, root, &later)?.filter(|candidate| *candidate != commit)
    else {
        return Ok(None);
    };
    let tree = checked_git_text(
        runner,
        root,
        &["rev-parse", &format!("{candidate}^{{tree}}")],
    )?;
    Ok(Some((candidate, tree)))
}

fn checked_git_text(runner: &dyn GitCommandRunner, root: &Path, args: &[&str]) -> Result<String> {
    Ok(String::from_utf8(checked_git(runner, root, args)?)?
        .trim()
        .to_owned())
}

fn capture_diff(
    runner: &dyn GitCommandRunner,
    root: &Path,
    baseline: &str,
    current: &str,
) -> Result<(String, Vec<FileLineChange>)> {
    let patch = diff_between_trees(runner, root, Some(baseline), current)
        .with_context(|| format!("diff the captured trees of {}", root.display()))?;
    let numstat = numstat_between_trees(runner, root, baseline, current)
        .with_context(|| format!("count the changed lines of {}", root.display()))?;
    Ok((patch, parse_numstat(&numstat)))
}

fn build_delta(
    root: &Path,
    baseline_tree: Option<String>,
    current_tree: String,
    patch: String,
    files: Vec<FileLineChange>,
    merged_in: Vec<String>,
    unattributed: Option<String>,
) -> RepoDelta {
    let summary = RawDiffSummary::from_patch(&patch);
    RepoDelta {
        stacked: None,
        base_commit: None,
        head_commit: None,
        base_kind: None,
        root: root.to_path_buf(),
        baseline_tree,
        current_tree,
        patch: bound_review_section(&patch, REVIEW_CAPTURE_DIFF_LIMIT, "workspace diff"),
        diffstat: summary.diffstat(),
        changed_lines: summary.changed_line_count(),
        files,
        merged_in,
        unattributed,
        push_review_warning: None,
    }
}

/// The commit HEAD names, or `None` on an unborn branch.
fn resolve_head(git: &dyn GitCommandRunner, repository: &Path) -> Result<Option<String>> {
    resolve_commit(git, repository, "HEAD")
}

fn resolve_commit(
    git: &dyn GitCommandRunner,
    repository: &Path,
    reference: &str,
) -> Result<Option<String>> {
    let output = run(
        git,
        repository,
        &[
            "rev-parse",
            "--verify",
            "--quiet",
            &format!("{reference}^{{commit}}"),
        ],
    )?;
    match output.status {
        0 => Ok(Some(
            String::from_utf8_lossy(&output.stdout).trim().to_owned(),
        )),
        1 => Ok(None),
        status => anyhow::bail!(
            "resolving {reference} of {} failed with status {status}: {}",
            repository.display(),
            String::from_utf8_lossy(&output.stderr).trim()
        ),
    }
}

/// Runs one Git command in `repository` with no input.
pub(super) fn run(
    git: &dyn GitCommandRunner,
    repository: &Path,
    arguments: &[&str],
) -> Result<GitOutput> {
    git.run(
        repository,
        &GitCommand {
            arguments: arguments.iter().map(Into::into).collect(),
            stdin: Vec::new(),
            env: Vec::new(),
        },
    )
}

/// Reads `git diff --numstat -z -M` output: `added\tdeleted\tpath\0` per file,
/// or `added\tdeleted\t\0old path\0new path\0` for a rename or copy, with
/// `-` for both counts on a binary file.
fn parse_numstat(output: &[u8]) -> Vec<FileLineChange> {
    let mut fields = output.split(|byte| *byte == 0);
    let mut files = Vec::new();
    while let Some(record) = fields.next() {
        if record.is_empty() {
            continue;
        }
        let text = String::from_utf8_lossy(record);
        let mut parts = text.splitn(3, '\t');
        let (Some(added), Some(deleted), Some(path)) = (parts.next(), parts.next(), parts.next())
        else {
            continue;
        };
        let binary = added == "-" && deleted == "-";
        let (path, old_path) = if path.is_empty() {
            let old_path = fields
                .next()
                .map(|old| String::from_utf8_lossy(old).into_owned());
            let new_path = fields
                .next()
                .map(|new| String::from_utf8_lossy(new).into_owned())
                .unwrap_or_default();
            (new_path, old_path)
        } else {
            (path.to_owned(), None)
        };
        files.push(FileLineChange {
            path,
            old_path,
            insertions: added.parse().unwrap_or(0),
            deletions: deleted.parse().unwrap_or(0),
            binary,
        });
    }
    files
}

fn session_start_ref(runner: &dyn GitCommandRunner, root: &Path, session: &str) -> Result<String> {
    use sha2::{Digest, Sha256};
    let baseline = session_start_scope(runner, root)?;
    let prefix = format!(
        "refs/mj/session-start/{}",
        mj_core::hex::lower_hex(Sha256::digest(session.as_bytes()))
    );
    let reference = format!(
        "{prefix}/{}",
        mj_core::hex::lower_hex(Sha256::digest(baseline.as_bytes()))
    );
    let legacy_baseline = baseline.replacen("refs/mj/", "refs/hel/", 1);
    let legacy = format!(
        "{prefix}/{}",
        mj_core::hex::lower_hex(Sha256::digest(legacy_baseline.as_bytes()))
    );
    mj_checkpoint::archive::migrate_review_ref(runner, root, &legacy, &reference)?;
    Ok(reference)
}

/// Reads the immutable start commit, if this checkout has recorded one.
/// Legacy checkouts and moves that omit private refs return `None`.
pub fn session_start_head(
    runner: &dyn GitCommandRunner,
    root: &Path,
    session: &str,
) -> Result<Option<String>> {
    resolve_commit(runner, root, &session_start_ref(runner, root, session)?)
}

/// Where push coverage starts in a linked worktree the session did not start
/// in: the fork point of its HEAD with the session's start in `origin`, a
/// workspace checkout of the same repository. Pinning the worktree's own start
/// at its current HEAD would leave commits made before its first review with
/// nothing to review when no default branch bounds them. Without a shared
/// history the session start is returned as is, and the capture reviews
/// every commit HEAD holds.
pub fn linked_worktree_start(
    runner: &dyn GitCommandRunner,
    worktree: &Path,
    origin: &Path,
    session: &str,
) -> Result<Option<String>> {
    let (Some(head), Some(start)) = (
        resolve_head(runner, worktree)?,
        ensure_session_start_head(runner, origin, session)?,
    ) else {
        return ensure_session_start_head(runner, worktree, session);
    };
    Ok(Some(
        merge_base(runner, worktree, &head, &start)?.unwrap_or(start),
    ))
}

/// Where a review's coverage starts. A recorded session start wins. Without
/// one, the merge base with the default branch bounds the session's work when
/// HEAD has moved past it, and then the newest reviewed commit in HEAD's
/// history does. Otherwise nothing tells the session's commits from
/// older history: the current HEAD is recorded as the start so later commits
/// can be reviewed, and this review is refused instead of reporting the
/// session's earlier commits as reviewed.
pub fn review_start_head(
    runner: &dyn GitCommandRunner,
    root: &Path,
    session: &str,
) -> Result<Option<String>> {
    if let Some(start) = session_start_head(runner, root, session)? {
        return Ok(Some(start));
    }
    let Some(head) = resolve_head(runner, root)? else {
        return Ok(None);
    };
    if let Some(branch) = default_branch(runner, root)?
        && let Some(base) = merge_base(runner, root, &head, &branch)?
        && base != head
    {
        return Ok(Some(base));
    }
    // An earlier review of HEAD's history bounds the work that follows it.
    let reviewed = reviewed_refs(runner, root, &[format!("--merged={head}")], None)?;
    if let Some(reviewed) = select_reviewed_ancestor(runner, root, &reviewed)? {
        return Ok(Some(reviewed));
    }
    ensure_session_start_head(runner, root, session)?;
    anyhow::bail!(
        "No starting point was recorded for this session's work in {}, so its commits cannot be told apart from earlier history. Mjolnir now records the current commit as the start; a later review covers the commits made after it.",
        root.display()
    )
}

/// Preserves a recorded start, or starts coverage at the current HEAD when
/// an older session or a restored checkout has no start ref.
pub fn ensure_session_start_head(
    runner: &dyn GitCommandRunner,
    root: &Path,
    session: &str,
) -> Result<Option<String>> {
    if let Some(head) = session_start_head(runner, root, session)? {
        return Ok(Some(head));
    }
    let Some(head) = resolve_head(runner, root)? else {
        return Ok(None);
    };
    let reference = session_start_ref(runner, root, session)?;
    // An empty old value creates the ref only if it does not exist.
    if let Err(error) = checked_git(runner, root, &["update-ref", &reference, &head, ""]) {
        // A concurrent initializer may have published the start first.
        return session_start_head(runner, root, session)?
            .map(Some)
            .ok_or(error);
    }
    Ok(Some(head))
}

/// The workspace repositories a review covers: the session's working directory
/// and its additional roots, each resolved to the Git repository that contains
/// it. A directory that is not in a repository is skipped, and two roots inside
/// one repository collapse to a single entry.
pub fn discover_repositories(git: &dyn GitCommandRunner, roots: &[PathBuf]) -> Vec<PathBuf> {
    let mut discovered: Vec<PathBuf> = Vec::new();
    for root in roots {
        let Some(toplevel) = repository_root(git, root) else {
            continue;
        };
        if !discovered.contains(&toplevel) {
            discovered.push(toplevel);
        }
    }
    discovered
}

pub fn repository_root(git: &dyn GitCommandRunner, directory: &Path) -> Option<PathBuf> {
    if !directory.is_dir() {
        return None;
    }
    let output = run(git, directory, &["rev-parse", "--show-toplevel"]).ok()?;
    if output.status != 0 {
        return None;
    }
    let text = String::from_utf8(output.stdout).ok()?;
    let trimmed = text.trim();
    (!trimmed.is_empty()).then(|| PathBuf::from(trimmed))
}

pub const WORKSPACE_STATE_TIMEOUT: Duration = Duration::from_secs(120);

/// A Git runner that gives every command a deadline.
///
/// Push-hook preparation uses a deadline so a stuck Git command reports a failure.
pub struct BoundedGit {
    timeout: Duration,
    executor: mj_core::targets::CancellableProcessExecutor,
}

impl BoundedGit {
    #[must_use]
    pub fn new(timeout: Duration) -> Self {
        Self {
            timeout,
            executor: mj_core::targets::CancellableProcessExecutor::new(std::sync::Arc::new(
                std::sync::atomic::AtomicBool::new(false),
            )),
        }
    }

    #[must_use]
    pub fn cancellation_guard(&self) -> mj_core::targets::ProcessCancellationGuard {
        self.executor.cancel_on_drop()
    }
}

impl GitCommandRunner for BoundedGit {
    fn run(&self, repository: &Path, command: &GitCommand) -> Result<GitOutput> {
        let mut spec = mj_core::targets::CommandSpec::new(
            "git",
            command
                .arguments
                .iter()
                .map(|argument| argument.to_string_lossy().into_owned()),
        )
        .purpose("prepare push review");
        spec.cwd = Some(repository.to_path_buf());
        for (name, value) in mj_checkpoint::archive::NON_INTERACTIVE_GIT_ENV {
            spec.env.insert(name.to_owned(), value.to_owned());
        }
        for (name, value) in &command.env {
            spec.env.insert(
                name.to_string_lossy().into_owned(),
                value.to_string_lossy().into_owned(),
            );
        }
        // The executor's pipe handler feeds input while it drains output, and
        // gives up on it at the deadline like any other wait.
        if !command.stdin.is_empty() {
            spec = spec.with_sensitive_stdin(command.stdin.clone());
        }
        let executor = self.executor.clone().with_deadline(self.timeout);
        let output =
            mj_core::targets::CommandExecutor::execute(&executor, &spec).map_err(|error| {
                if executor.is_cancelled() && !self.executor.is_cancelled() {
                    anyhow::Error::new(mj_core::targets::CommandTimedOut {
                        program: spec.program.clone(),
                        purpose: spec.purpose.clone(),
                        timeout: self.timeout,
                    })
                } else {
                    error
                }
            })?;
        Ok(GitOutput {
            status: output.status,
            stdout: output.stdout,
            stderr: output.stderr,
        })
    }
}

#[cfg(test)]
pub(super) mod push_tests {
    use super::*;
    use crate::tests::git;
    use mj_checkpoint::archive::{SystemGit, record_reviewed_tree};

    struct VersionGit(&'static str);

    impl GitCommandRunner for VersionGit {
        fn run(&self, root: &Path, command: &GitCommand) -> Result<GitOutput> {
            if command.arguments.len() == 1 && command.arguments[0] == "version" {
                return Ok(GitOutput {
                    status: 0,
                    stdout: format!("git version {}\n", self.0).into_bytes(),
                    stderr: Vec::new(),
                });
            }
            SystemGit.run(root, command)
        }
    }

    pub(crate) fn repository() -> tempfile::TempDir {
        let temp = tempfile::tempdir().unwrap();
        let origin = temp.path().join("origin.git");
        let root = temp.path().join("checkout");
        std::fs::create_dir(&origin).unwrap();
        git(&origin, &["init", "--bare", "-q", "-b", "main"]);
        git(
            temp.path(),
            &[
                "clone",
                "-q",
                origin.to_str().unwrap(),
                root.to_str().unwrap(),
            ],
        );
        git(&root, &["config", "user.name", "Review Test"]);
        git(&root, &["config", "user.email", "review@example.test"]);
        commit(&root, "base");
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["remote", "set-head", "origin", "main"]);
        temp
    }

    pub(crate) fn commit(root: &Path, text: &str) -> String {
        std::fs::write(root.join("tracked.txt"), format!("{text}\n")).unwrap();
        git(root, &["add", "tracked.txt"]);
        git(root, &["commit", "-qm", text]);
        git(root, &["rev-parse", "HEAD"])
    }

    fn capture(root: &Path, start: &str) -> PushCapture {
        capture_pushable_commits(&SystemGit, root, start).unwrap()
    }

    #[test]
    fn stacked_capture_uses_prerequisite_even_when_tracking_it_and_after_it_advances() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let initial = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        let a1 = commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
        let empty = capture(&root, &initial);
        assert_eq!(empty.base.commit(), Some(a1.as_str()));
        assert!(empty.delta.patch.is_empty());
        assert!(empty.stacked.is_some());
        let b1 = commit(&root, "child");
        let child = capture(&root, &initial);
        assert_eq!(child.base.commit(), Some(a1.as_str()));
        assert!(child.stacked.is_some());
        git(&root, &["checkout", "-q", "feat-a"]);
        commit(&root, "advanced prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-q", "feat-b"]);
        let advanced = capture(&root, &initial);
        assert_eq!(advanced.base.commit(), Some(a1.as_str()));
        assert!(advanced.stacked.is_some());
        let default = capture_pushable_commits_with_mode(
            &SystemGit,
            &root,
            &initial,
            ReviewBaseMode::Default,
        )
        .unwrap();
        assert_eq!(default.base.commit(), Some(initial.as_str()));
        assert!(default.stacked.is_none());
        let tree = git(&root, &["rev-parse", &format!("{b1}^{{tree}}")]);
        record_review_base_with_scope(
            &SystemGit,
            &root,
            &tree,
            &b1,
            origin_url_id(&SystemGit, &root).unwrap().as_deref(),
        )
        .unwrap();
        let b2 = commit(&root, "follow up");
        let follow = capture(&root, &initial);
        assert_eq!(follow.base.commit(), Some(b1.as_str()));
        assert!(follow.stacked.is_some());
        assert_eq!(follow.head_commit, b2);
        let full = capture_pushable_commits_with_mode(
            &SystemGit,
            &root,
            &initial,
            ReviewBaseMode::Default,
        )
        .unwrap();
        assert_eq!(full.base.commit(), Some(initial.as_str()));
        assert!(full.stacked.is_none());
    }

    #[test]
    fn worktree_full_base_survives_an_equivalent_review_in_another_worktree() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature-one"]);
        let c1 = commit(&root, "same tree");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_review_base(&SystemGit, &root, &tree, &c1).unwrap();
        let other = temp.path().join("other-worktree");
        git(
            &root,
            &[
                "worktree",
                "add",
                "-q",
                "-b",
                "feature-two",
                other.to_str().unwrap(),
                &main,
            ],
        );
        std::fs::write(other.join("tracked.txt"), "same tree\n").unwrap();
        git(&other, &["add", "tracked.txt"]);
        git(&other, &["commit", "-qm", "different commit"]);
        let c2 = git(&other, &["rev-parse", "HEAD"]);
        assert_ne!(c1, c2);
        assert_eq!(git(&other, &["rev-parse", "HEAD^{tree}"]), tree);
        record_review_base(&SystemGit, &other, &tree, &c2).unwrap();
        commit(&root, "followup");
        let result = capture(&root, &main);
        assert_eq!(result.base, PushBase::ReviewPoint { commit: c1.clone() });
        assert!(result.stacked.is_none());
        git(
            &root,
            &["update-ref", "refs/remotes/origin/prerequisite", &c1],
        );
        let result = capture(&root, &main);
        assert_eq!(result.base.commit(), Some(c1.as_str()));
        assert!(result.stacked.is_none());
    }

    #[test]
    fn incomparable_full_and_stacked_selected_bases_do_not_choose_a_winner() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "full-branch"]);
        let full = commit(&root, "full review");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_review_base(&SystemGit, &root, &tree, &full).unwrap();
        git(&root, &["checkout", "-qb", "stacked-branch", &main]);
        let stacked = commit(&root, "stacked review");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        let id = origin_url_id(&SystemGit, &root).unwrap().unwrap();
        record_review_base_with_scope(&SystemGit, &root, &tree, &stacked, Some(&id)).unwrap();
        let refs = reviewed_refs(&SystemGit, &root, &[], Some(&id)).unwrap();
        assert!(refs.selected.is_none());
        assert!(
            select_reviewed_ancestor(&SystemGit, &root, &refs)
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn stacked_selected_base_does_not_overwrite_full_selected_base() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let full = commit(&root, "full review");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_review_base(&SystemGit, &root, &tree, &full).unwrap();
        let stacked = commit(&root, "stacked review");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        let id = origin_url_id(&SystemGit, &root).unwrap().unwrap();
        record_review_base_with_scope(&SystemGit, &root, &tree, &stacked, Some(&id)).unwrap();
        commit(&root, "followup");
        let result =
            capture_pushable_commits_with_mode(&SystemGit, &root, &main, ReviewBaseMode::Default)
                .unwrap();
        assert_eq!(result.base, PushBase::ReviewPoint { commit: full });
        assert!(result.stacked.is_none());
    }

    #[test]
    fn relative_remote_url_disables_stacked_capture() {
        for (url, expected) in [
            ("git@github.com:org/repo.git", true),
            ("https://example.com/repo", true),
            ("file:///tmp/repo", true),
            ("/tmp/repo", true),
            ("C:/repo", true),
            ("C:\\repo", true),
            ("file://rel", false),
            ("./origin.git", false),
            ("../origin.git", false),
            ("origin.git", false),
            ("sub/origin.git", false),
            ("C:repo.git", false),
            ("", false),
        ] {
            assert_eq!(is_non_relative_remote_url(url), expected, "{url:?}");
        }
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
        commit(&root, "child");
        git(&root, &["remote", "set-url", "origin", "../origin.git"]);
        let result = capture(&root, &main);
        assert_eq!(result.base.commit(), Some(main.as_str()));
        assert!(result.stacked.is_none());
    }

    #[test]
    fn invalid_remote_head_disables_stacked_capture_even_with_main_ref() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
        commit(&root, "child");
        for target in [
            None,
            Some("refs/remotes/origin/missing"),
            Some("refs/heads/main"),
        ] {
            if let Some(target) = target {
                git(&root, &["symbolic-ref", "refs/remotes/origin/HEAD", target]);
            } else {
                git(
                    &root,
                    &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
                );
            }
            let result = capture(&root, &start);
            assert_eq!(result.base.commit(), Some(start.as_str()));
            assert!(result.stacked.is_none());
        }
    }

    #[test]
    #[cfg(unix)]
    #[cfg_attr(
        target_os = "macos",
        ignore = "Git on macOS rejects non-UTF-8 ref names; Linux covers the byte-preserving paths"
    )]
    fn non_utf8_branch_and_remote_refs_do_not_block_capture() {
        use std::os::unix::ffi::OsStringExt;
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        let prerequisite = commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        let branch = std::ffi::OsString::from_vec(b"feature-\xff".to_vec());
        let output = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: vec!["checkout".into(), "-qb".into(), branch],
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_eq!(output.status, 0);
        commit(&root, "child");
        for mode in [ReviewBaseMode::Auto, ReviewBaseMode::Default] {
            let capture =
                capture_pushable_commits_with_mode(&SystemGit, &root, &prerequisite, mode).unwrap();
            assert_eq!(capture.base.commit(), Some(main.as_str()));
            assert!(capture.stacked.is_none());
        }
        git(&root, &["checkout", "-qb", "utf8-feature", &prerequisite]);
        commit(&root, "normal child");
        let remote = std::ffi::OsString::from_vec(b"refs/remotes/origin/invalid-\xff".to_vec());
        let output = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: vec![
                        "update-ref".into(),
                        remote.clone(),
                        prerequisite.clone().into(),
                    ],
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_eq!(output.status, 0);
        let output = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: vec![
                        "symbolic-ref".into(),
                        "refs/remotes/origin/HEAD".into(),
                        remote,
                    ],
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_eq!(output.status, 0);
        let result = capture(&root, &prerequisite);
        assert_eq!(result.base.commit(), Some(main.as_str()));
        assert!(result.stacked.is_none());
        git(
            &root,
            &[
                "symbolic-ref",
                "refs/remotes/origin/HEAD",
                "refs/remotes/origin/main",
            ],
        );
        let result = capture(&root, &main);
        assert_eq!(result.base.commit(), Some(prerequisite.as_str()));
        assert!(result.stacked.is_some());
    }

    #[test]
    fn invalid_remote_head_uses_main_even_when_session_started_on_prerequisite() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        let session_start = commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
        commit(&root, "child");
        for target in ["refs/remotes/origin/missing", "refs/heads/feat-a"] {
            git(&root, &["symbolic-ref", "refs/remotes/origin/HEAD", target]);
            for mode in [ReviewBaseMode::Auto, ReviewBaseMode::Default] {
                let result =
                    capture_pushable_commits_with_mode(&SystemGit, &root, &session_start, mode)
                        .unwrap();
                assert_eq!(result.base.commit(), Some(main.as_str()));
                assert!(result.stacked.is_none());
                assert!(result.delta.patch.contains("+child"));
            }
        }
    }

    #[test]
    fn overridden_revert_with_reviewed_tree_remains_unbaselined() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let reviewed = commit(&root, "reviewed");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        commit(&root, "changed");
        git(&root, &["revert", "--no-edit", "HEAD"]);
        let overridden = git(&root, &["rev-parse", "HEAD"]);
        mj_checkpoint::archive::record_overridden_tree(&SystemGit, &root, &tree, &overridden)
            .unwrap();
        git(
            &root,
            &["push", "-q", "origin", "HEAD:refs/heads/automerge/batch"],
        );
        commit(&root, "followup");
        let result = capture(&root, &start);
        assert_ne!(result.base.commit(), Some(overridden.as_str()));
        assert_eq!(result.base.commit(), Some(reviewed.as_str()));
    }

    #[test]
    fn trunk_without_remote_head_disables_stacked_capture() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "prerequisite"]);
        commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "HEAD:refs/heads/trunk"]);
        git(&root, &["checkout", "-qb", "feature", "origin/trunk"]);
        commit(&root, "child");
        git(
            &root,
            &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
        );
        git(&root, &["update-ref", "-d", "refs/remotes/origin/main"]);
        let result = capture(&root, &start);
        assert_eq!(result.base.commit(), Some(start.as_str()));
        assert!(result.stacked.is_none());
    }

    #[test]
    fn fresh_stack_merged_with_new_default_keeps_prerequisite_boundary() {
        for reviewed_child in [false, true] {
            let temp = repository();
            let root = temp.path().join("checkout");
            let start = git(&root, &["rev-parse", "HEAD"]);
            git(&root, &["checkout", "-qb", "feat-a"]);
            std::fs::write(root.join("a-only"), "prerequisite\n").unwrap();
            git(&root, &["add", "a-only"]);
            git(&root, &["commit", "-qm", "prerequisite"]);
            let a1 = git(&root, &["rev-parse", "HEAD"]);
            git(&root, &["push", "-q", "origin", "feat-a"]);
            git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
            std::fs::write(root.join("b-only"), "child\n").unwrap();
            std::fs::write(root.join("tracked.txt"), "child side\n").unwrap();
            git(&root, &["add", "b-only", "tracked.txt"]);
            git(&root, &["commit", "-qm", "child"]);
            let b1 = git(&root, &["rev-parse", "HEAD"]);
            if reviewed_child {
                let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
                let id = origin_url_id(&SystemGit, &root).unwrap().unwrap();
                record_review_base_with_scope(&SystemGit, &root, &tree, &b1, Some(&id)).unwrap();
            }
            git(&root, &["checkout", "-q", "main"]);
            std::fs::write(root.join("m-only"), "default\n").unwrap();
            std::fs::write(root.join("tracked.txt"), "default side\n").unwrap();
            git(&root, &["add", "m-only", "tracked.txt"]);
            git(&root, &["commit", "-qm", "default advance"]);
            let m1 = git(&root, &["rev-parse", "HEAD"]);
            git(&root, &["push", "-q", "origin", "main"]);
            git(&root, &["checkout", "-q", "feat-b"]);
            assert_ne!(
                run(&SystemGit, &root, &["merge", "origin/main"])
                    .unwrap()
                    .status,
                0
            );
            std::fs::write(root.join("tracked.txt"), "resolved\n").unwrap();
            git(&root, &["add", "tracked.txt"]);
            git(&root, &["commit", "-qm", "resolve"]);
            let result = capture(&root, &start);
            assert_eq!(
                result.base.commit(),
                Some(if reviewed_child {
                    b1.as_str()
                } else {
                    a1.as_str()
                })
            );
            assert_eq!(result.delta.merged_in, vec![m1.clone()]);
            assert!(result.stacked.is_some());
            let files: Vec<_> = result.delta.files.iter().map(|f| f.path.as_str()).collect();
            assert!(!files.contains(&"a-only"));
            assert!(!files.contains(&"m-only"));
            assert_eq!(files.contains(&"b-only"), !reviewed_child);
            assert!(result.delta.patch.contains("+resolved"));
            if !reviewed_child {
                let old = capture_pushable_commits(&VersionGit("2.38.0"), &root, &start).unwrap();
                assert_eq!(old.base.commit(), Some(m1.as_str()));
                assert!(old.stacked.is_none());
                assert!(old.delta.push_review_warning.is_none());
                assert!(old.delta.patch.contains("+child"));
                assert!(old.delta.patch.contains("+resolved"));
            }
        }
    }

    #[test]
    fn stacked_baseline_is_not_reused_after_origin_url_changes() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        let prerequisite = commit(&root, "prerequisite");
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
        let b1 = commit(&root, "child");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        let id = origin_url_id(&SystemGit, &root).unwrap().unwrap();
        record_review_base_with_scope(&SystemGit, &root, &tree, &b1, Some(&id)).unwrap();
        commit(&root, "followup");
        let new_origin = temp.path().join("another.git");
        git(
            temp.path(),
            &[
                "init",
                "--bare",
                "-q",
                "-b",
                "main",
                new_origin.to_str().unwrap(),
            ],
        );
        git(
            &root,
            &[
                "push",
                "-q",
                new_origin.to_str().unwrap(),
                "refs/heads/main:refs/heads/main",
                "refs/heads/feat-a:refs/heads/feat-a",
            ],
        );
        git(
            &root,
            &["remote", "set-url", "origin", new_origin.to_str().unwrap()],
        );
        git(&root, &["fetch", "-q", "--prune", "origin"]);
        git(&root, &["remote", "set-head", "origin", "--auto"]);
        let result = capture(&root, &start);
        assert_eq!(result.base.commit(), Some(prerequisite.as_str()));
        assert!(result.stacked.is_some());
        let error = set_review_base(&SystemGit, &root, &b1)
            .unwrap_err()
            .to_string();
        assert!(
            error.contains("different remote URL") && error.contains("base: \"default\""),
            "{error}"
        );
        let third = temp.path().join("third.git");
        git(
            temp.path(),
            &[
                "init",
                "--bare",
                "-q",
                "-b",
                "main",
                third.to_str().unwrap(),
            ],
        );
        git(
            &root,
            &[
                "push",
                "-q",
                third.to_str().unwrap(),
                "refs/heads/main:refs/heads/main",
            ],
        );
        git(
            &root,
            &["remote", "set-url", "origin", third.to_str().unwrap()],
        );
        git(&root, &["fetch", "-q", "--prune", "origin"]);
        git(&root, &["remote", "set-head", "origin", "--auto"]);
        let result = capture(&root, &start);
        assert_eq!(result.base.commit(), Some(start.as_str()));
        assert!(result.stacked.is_none());
        git(&root, &["remote", "remove", "origin"]);
        let mismatch = set_review_base(&SystemGit, &root, &b1)
            .unwrap_err()
            .to_string();
        assert!(
            mismatch.contains("different remote URL") && mismatch.contains("base: \"default\""),
            "{mismatch}"
        );
        let unreviewed = set_review_base(&SystemGit, &root, "HEAD")
            .unwrap_err()
            .to_string();
        assert!(
            unreviewed.contains("call request_review first"),
            "{unreviewed}"
        );
    }

    #[test]
    fn reverted_remote_tree_does_not_inherit_a_full_review_receipt() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        let reviewed = commit(&root, "reviewed");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        commit(&root, "later change");
        git(&root, &["revert", "--no-edit", "HEAD"]);
        let reverted = git(&root, &["rev-parse", "HEAD"]);
        assert_ne!(reviewed, reverted);
        assert_eq!(git(&root, &["rev-parse", "HEAD^{tree}"]), tree);
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
        commit(&root, "child");
        let result = capture(&root, &start);
        assert_eq!(result.base.commit(), Some(reverted.as_str()));
        assert!(result.stacked.is_some());
    }

    #[test]
    fn stacked_conflict_reviews_only_the_resolution_with_both_receipt_tiers() {
        for review_prerequisite in [false, true] {
            let temp = repository();
            let root = temp.path().join("checkout");
            let start = git(&root, &["rev-parse", "HEAD"]);
            git(&root, &["checkout", "-qb", "feat-a"]);
            let a1 = commit(&root, "prerequisite");
            git(&root, &["push", "-q", "origin", "feat-a"]);
            git(&root, &["checkout", "-qb", "feat-b", "origin/feat-a"]);
            let b1 = commit(&root, "branch change");
            let b_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
            record_reviewed_tree(&SystemGit, &root, &b_tree, &b1).unwrap();
            git(&root, &["checkout", "-q", "feat-a"]);
            let a2 = commit(&root, "prerequisite change");
            let a_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
            git(&root, &["push", "-q", "origin", "feat-a"]);
            if review_prerequisite {
                record_reviewed_tree(&SystemGit, &root, &a_tree, &a2).unwrap();
            }
            git(&root, &["checkout", "-q", "feat-b"]);
            let result = run(&SystemGit, &root, &["merge", "origin/feat-a"]).unwrap();
            assert_ne!(result.status, 0);
            std::fs::write(root.join("tracked.txt"), "resolved\n").unwrap();
            git(&root, &["add", "tracked.txt"]);
            git(&root, &["commit", "-qm", "resolve"]);
            let captured = capture(&root, &start);
            assert!(
                matches!(&captured.base, PushBase::MergedReviewPoint { commit, merge_base, .. } if commit == &b1 && merge_base == &a2),
                "{:?}",
                captured.base
            );
            assert_eq!(captured.stacked.is_some(), !review_prerequisite);
            assert!(captured.delta.patch.contains("+resolved"));
            assert_eq!(captured.delta.files.len(), 1);
            let old = capture_pushable_commits(&VersionGit("2.38.0"), &root, &start).unwrap();
            assert!(
                matches!(&old.base, PushBase::MergeBase { commit, .. } if commit == &a2),
                "{:?}",
                old.base
            );
            assert!(old.delta.push_review_warning.is_none());
            assert!(old.delta.patch.contains("+resolved"));
            assert_ne!(a1, a2);
        }
    }

    #[test]
    fn multiple_boundaries_require_a_reviewed_point_covering_the_others() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feat-a"]);
        commit(&root, "prerequisite");
        let a2 = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "feat-a"]);
        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("default-only"), "default\n").unwrap();
        git(&root, &["add", "default-only"]);
        git(&root, &["commit", "-qm", "advance default"]);
        let m1 = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-qb", "feat-b", &start]);
        git(&root, &["merge", "-q", "--no-edit", "origin/main"]);
        let b1 = commit(&root, "branch change");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &b1).unwrap();
        assert_ne!(
            run(&SystemGit, &root, &["merge", "origin/feat-a"])
                .unwrap()
                .status,
            0
        );
        std::fs::write(root.join("tracked.txt"), "resolved\n").unwrap();
        git(&root, &["add", "tracked.txt"]);
        git(&root, &["commit", "-qm", "resolve"]);
        let result = capture(&root, &start);
        assert!(
            matches!(&result.base, PushBase::MergedReviewPoint { commit, merge_base, .. } if commit == &b1 && merge_base == &a2),
            "{:?}",
            result.base
        );
        assert!(result.stacked.is_some());
        assert!(result.delta.patch.contains("+resolved"));
        assert_eq!(result.delta.files.len(), 1);

        // Two independently published feature tips without a review point covering
        // the other boundary cannot establish a safe stacked base.
        git(&root, &["checkout", "-qb", "feat-c", &start]);
        std::fs::write(root.join("third-only"), "third\n").unwrap();
        git(&root, &["add", "third-only"]);
        git(&root, &["commit", "-qm", "third"]);
        git(&root, &["push", "-q", "origin", "feat-c"]);
        git(&root, &["checkout", "-qb", "unreviewed", &start]);
        git(&root, &["merge", "-q", "--no-edit", "origin/feat-a"]);
        git(&root, &["merge", "-q", "--no-edit", "origin/feat-c"]);
        let result = capture(&root, &start);
        assert_eq!(result.base.commit(), Some(start.as_str()));
        assert!(result.stacked.is_none());
        assert_ne!(m1, start);
    }

    #[test]
    fn published_batch_containing_unbaselined_override_does_not_hide_it() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let initial = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let b1 = commit(&root, "overridden");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        mj_checkpoint::archive::record_overridden_tree(&SystemGit, &root, &tree, &b1).unwrap();
        git(
            &root,
            &["push", "-q", "origin", "HEAD:refs/heads/automerge/batch-1"],
        );
        commit(&root, "later");
        let result = capture(&root, &initial);
        assert_eq!(result.base.commit(), Some(initial.as_str()));
        assert!(result.stacked.is_none());
        assert!(result.delta.patch.contains("+later"));
    }

    #[test]
    fn stacked_override_baseline_stays_stacked_and_cannot_hide_full_baseline() {
        let temp = repository();
        let root = temp.path().join("checkout");
        git(&root, &["checkout", "-qb", "feature"]);
        let full = commit(&root, "full");
        let full_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_review_base(&SystemGit, &root, &full_tree, &full).unwrap();
        let stacked = commit(&root, "stacked");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        for invalid in ["", "../other", "ABC", "bad/ref"] {
            assert!(
                record_review_base_with_scope(&SystemGit, &root, &tree, &stacked, Some(invalid))
                    .is_err()
            );
            assert!(
                mj_checkpoint::archive::record_stacked_overridden_tree(
                    &SystemGit, &root, &tree, &stacked, invalid
                )
                .is_err()
            );
        }
        mj_checkpoint::archive::record_stacked_overridden_tree(
            &SystemGit,
            &root,
            &tree,
            &stacked,
            &origin_url_id(&SystemGit, &root).unwrap().unwrap(),
        )
        .unwrap();
        set_review_base(&SystemGit, &root, &stacked).unwrap();
        assert_eq!(
            git(
                &root,
                &[
                    "rev-parse",
                    &format!(
                        "refs/mj/reviewed-stacked/{}/{tree}",
                        origin_url_id(&SystemGit, &root).unwrap().unwrap()
                    )
                ]
            ),
            stacked
        );
        assert!(
            run(
                &SystemGit,
                &root,
                &[
                    "show-ref",
                    "--verify",
                    "--quiet",
                    &format!("refs/mj/reviewed/{tree}")
                ]
            )
            .unwrap()
            .status
                != 0
        );
        assert!(
            later_review_base(&SystemGit, &root, &full)
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn push_capture_refuses_dirty_tracked_paths_and_ignores_untracked() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let head = git(&root, &["rev-parse", "HEAD"]);
        std::fs::write(root.join("untracked"), "ignored").unwrap();
        assert!(capture(&root, &head).delta.patch.is_empty());
        git(&root, &["mv", "tracked.txt", "renamed with spaces.txt"]);
        assert!(matches!(capture_pushable_commits(&SystemGit, &root, &head),
            Err(PushCaptureRefusal::DirtyTracked { files }) if files == [PathBuf::from("renamed with spaces.txt")]));
    }

    #[test]
    fn push_capture_uses_origin_default_merge_base_and_shared_diff_summary() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let base = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let head = commit(&root, "feature");
        let capture = capture(&root, &head);
        assert_eq!(
            capture.base,
            PushBase::MergeBase {
                default_branch: "refs/remotes/origin/main".into(),
                commit: base.clone()
            }
        );
        assert_eq!(capture.head_commit, head);
        assert_eq!(
            capture.delta.baseline_tree,
            Some(git(&root, &["rev-parse", &format!("{base}^{{tree}}")]))
        );
        assert!(capture.delta.patch.contains("+feature"));
        assert_eq!(capture.delta.changed_lines, 2);
        assert_eq!(capture.delta.files[0].path, "tracked.txt");
    }

    #[test]
    fn push_capture_uses_reviewed_descendant_and_handles_head_as_base() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let reviewed = commit(&root, "reviewed");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        assert_eq!(
            git(&root, &["rev-parse", &format!("refs/mj/reviewed/{tree}")]),
            reviewed
        );
        let empty = capture(&root, &start);
        assert_eq!(
            empty.base,
            PushBase::ReviewPoint {
                commit: reviewed.clone()
            }
        );
        assert!(empty.delta.patch.is_empty());
        assert!(empty.delta.files.is_empty());
        assert_eq!(empty.delta.changed_lines, 0);
        commit(&root, "later");
        assert_eq!(
            capture(&root, &start).base.commit(),
            Some(reviewed.as_str())
        );
    }

    // An overridden tree is pushable but is not a review point, so the next
    // review still covers the whole change.
    #[test]
    fn push_capture_ignores_overridden_commits_as_a_base() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let overridden = commit(&root, "overridden");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        mj_checkpoint::archive::record_overridden_tree(&SystemGit, &root, &tree, &overridden)
            .unwrap();
        commit(&root, "fix");
        let capture = capture(&root, &start);
        assert_eq!(
            capture.base.commit(),
            Some(start.as_str()),
            "the base stays at the merge base, not the overridden commit"
        );
        assert!(
            capture.delta.patch.contains("+overridden") || capture.delta.patch.contains("+fix")
        );
        assert!(git(&root, &["for-each-ref", "refs/mj/reviewed/"]).is_empty());
    }

    #[test]
    fn set_review_base_accepts_reviewed_and_overridden_trees_and_refuses_others() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let reviewed = commit(&root, "reviewed");
        let reviewed_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &reviewed_tree, &reviewed).unwrap();
        commit(&root, "overridden");
        // Review points are ordered by committer date, which has one-second
        // resolution; give the overridden commit a clearly later one.
        let amended = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["commit", "--amend", "--no-edit", "-q"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: vec![("GIT_COMMITTER_DATE".into(), "2030-01-01T00:00:00Z".into())],
                },
            )
            .unwrap();
        assert_eq!(amended.status, 0);
        let overridden = git(&root, &["rev-parse", "HEAD"]);
        let overridden_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        mj_checkpoint::archive::record_overridden_tree(
            &SystemGit,
            &root,
            &overridden_tree,
            &overridden,
        )
        .unwrap();
        let unreviewed = commit(&root, "unreviewed");

        let error = set_review_base(&SystemGit, &root, &unreviewed).unwrap_err();
        assert!(
            error.to_string().contains("call request_review first"),
            "{error}"
        );
        let error = set_review_base(&SystemGit, &root, "no-such-revision").unwrap_err();
        assert!(error.to_string().contains("is not a commit"), "{error}");
        let error = set_review_base(&SystemGit, &root, "--output=x").unwrap_err();
        assert!(error.to_string().contains("is not a commit"), "{error}");
        assert!(
            git(&root, &["for-each-ref", "refs/mj/reviewed/"])
                .lines()
                .count()
                == 1
        );

        // A rejected explicit-ref write must not promote an overridden tree.
        git(&root, &["update-ref", "refs/mj/push-base", &reviewed]);
        let error = set_review_base(&SystemGit, &root, &overridden).unwrap_err();
        assert!(error.to_string().contains("set the review base"), "{error}");
        assert_eq!(
            git(
                &root,
                &[
                    "for-each-ref",
                    "--format=%(objectname)",
                    "refs/mj/reviewed/"
                ]
            ),
            reviewed
        );
        git(&root, &["update-ref", "-d", "refs/mj/push-base"]);

        // Any revision works: HEAD~1 is the overridden commit. It becomes a
        // review point and the next capture starts there.
        assert_eq!(
            set_review_base(&SystemGit, &root, "HEAD~1").unwrap(),
            (overridden.clone(), overridden_tree.clone())
        );
        assert_eq!(
            git(
                &root,
                &["rev-parse", &format!("refs/mj/reviewed/{overridden_tree}")]
            ),
            overridden
        );
        assert_eq!(
            capture(&root, &start).base.commit(),
            Some(overridden.as_str())
        );
        // An abbreviated hash names a reviewed commit as well.
        assert_eq!(
            set_review_base(&SystemGit, &root, &reviewed[..10])
                .unwrap()
                .0,
            reviewed
        );
    }

    #[test]
    fn push_capture_orders_reviewed_ancestors_by_ancestry() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        commit(&root, "reviewed with later clock");
        let amended = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["commit", "--amend", "--no-edit", "-q"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: vec![("GIT_COMMITTER_DATE".into(), "2030-01-01T00:00:00Z".into())],
                },
            )
            .unwrap();
        assert_eq!(amended.status, 0);
        let newer_date = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &newer_date).unwrap();
        let later = commit(&root, "reviewed with earlier clock");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &later).unwrap();
        assert_eq!(capture(&root, &start).base.commit(), Some(later.as_str()));
        let amended = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["commit", "--amend", "--no-edit", "-q"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: vec![("GIT_COMMITTER_DATE".into(), "2030-01-01T00:00:00Z".into())],
                },
            )
            .unwrap();
        assert_eq!(amended.status, 0);
        let later = git(&root, &["rev-parse", "HEAD"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &later).unwrap();
        assert_eq!(capture(&root, &start).base.commit(), Some(later.as_str()));
        git(&root, &["checkout", "-qb", "sibling", &start]);
        let sibling = commit(&root, "not an ancestor");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &sibling).unwrap();
        git(&root, &["checkout", "-q", "feature"]);
        assert_eq!(capture(&root, &start).base.commit(), Some(later.as_str()));
    }

    #[test]
    fn push_capture_ignores_reviewed_history_before_current_merge_base() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let old = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &old).unwrap();
        git(&root, &["checkout", "-qb", "feature"]);
        commit(&root, "feature before rebase");
        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("default-only"), "advance default\n").unwrap();
        git(&root, &["add", "default-only"]);
        git(&root, &["commit", "-qm", "advance default"]);
        let mb = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        git(&root, &["rebase", "main"]);
        assert_eq!(capture(&root, &old).base.commit(), Some(mb.as_str()));
    }

    #[test]
    fn push_capture_uses_reviewed_merge_tree_for_renames() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        std::fs::write(root.join("tracked.txt"), "reviewed edit\n").unwrap();
        git(&root, &["add", "tracked.txt"]);
        git(&root, &["commit", "-qm", "reviewed edit"]);
        let reviewed = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();

        git(&root, &["checkout", "-q", "main"]);
        git(&root, &["mv", "tracked.txt", "renamed.txt"]);
        git(&root, &["commit", "-qm", "rename upstream file"]);
        let mb = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        git(&root, &["merge", "-q", "main"]);

        let captured = capture(&root, &start);
        assert_eq!(captured.base.commit(), Some(reviewed.as_str()));
        assert_eq!(captured.delta.merged_in, vec![mb]);
        assert!(captured.delta.patch.is_empty(), "{}", captured.delta.patch);
        assert!(captured.delta.files.is_empty());
    }

    #[test]
    fn push_capture_old_git_records_merged_work_without_review() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let reviewed = commit(&root, "reviewed");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("upstream-only"), "upstream\n").unwrap();
        git(&root, &["add", "upstream-only"]);
        git(&root, &["commit", "-qm", "upstream change"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        git(&root, &["merge", "-q", "main"]);

        let captured = capture_pushable_commits(&VersionGit("2.34.1"), &root, &start).unwrap();
        assert_eq!(
            captured.delta.baseline_tree.as_deref(),
            Some(captured.delta.current_tree.as_str())
        );
        assert!(captured.delta.patch.is_empty());
        assert!(
            captured
                .delta
                .push_review_warning
                .as_deref()
                .unwrap()
                .contains("Git 2.34.1")
        );
        let new_git = capture_pushable_commits(&VersionGit("2.39.5"), &root, &start).unwrap();
        let expected = git(
            &root,
            &[
                "merge-tree",
                "--write-tree",
                "--allow-unrelated-histories",
                &reviewed,
                &git(&root, &["rev-parse", "main"]),
            ],
        );
        assert_eq!(
            new_git.delta.baseline_tree.as_deref(),
            Some(expected.as_str())
        );
        assert!(new_git.delta.push_review_warning.is_none());
    }

    #[test]
    fn push_capture_merges_unrelated_reviewed_and_default_histories() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let reviewed = commit(&root, "reviewed");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        git(&root, &["checkout", "--orphan", "new-main"]);
        git(&root, &["rm", "-qrf", "."]);
        std::fs::write(root.join("upstream-only"), "upstream\n").unwrap();
        git(&root, &["add", "upstream-only"]);
        git(&root, &["commit", "-qm", "new upstream root"]);
        git(&root, &["branch", "-f", "main"]);
        git(&root, &["push", "-qf", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        git(
            &root,
            &["merge", "-q", "--allow-unrelated-histories", "main"],
        );
        let captured = capture(&root, &start);
        assert!(matches!(captured.base, PushBase::MergedReviewPoint { .. }));
        assert!(captured.delta.patch.is_empty());
        assert!(captured.delta.push_review_warning.is_none());
    }

    #[test]
    fn push_capture_uses_merged_review_baseline_and_keeps_later_edits() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        let reviewed = commit(&root, "reviewed");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        set_review_base(&SystemGit, &root, &reviewed).unwrap();

        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("upstream-only"), "upstream\n").unwrap();
        git(&root, &["add", "upstream-only"]);
        git(&root, &["commit", "-qm", "upstream change"]);
        let mb = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        git(&root, &["merge", "-q", "main"]);

        let merged = capture(&root, &start);
        assert_eq!(merged.base.commit(), Some(reviewed.as_str()));
        assert_eq!(merged.delta.merged_in, vec![mb.clone()]);
        assert!(merged.delta.patch.is_empty());
        assert!(merged.delta.files.is_empty());

        commit(&root, "post-merge edit");
        let later = capture(&root, &start);
        assert_eq!(later.delta.merged_in, vec![mb]);
        assert!(later.delta.patch.contains("+post-merge edit"));
    }

    #[test]
    fn push_capture_marks_conflicts_in_merged_review_baseline() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["checkout", "-qb", "feature"]);
        std::fs::write(root.join("tracked.txt"), "branch resolution\n").unwrap();
        std::fs::write(root.join("branch-only"), "reviewed elsewhere\n").unwrap();
        git(&root, &["add", "tracked.txt", "branch-only"]);
        git(&root, &["commit", "-qm", "reviewed branch change"]);
        let reviewed = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();

        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("tracked.txt"), "upstream resolution\n").unwrap();
        std::fs::write(root.join("upstream-only"), "upstream\n").unwrap();
        git(&root, &["add", "tracked.txt", "upstream-only"]);
        git(&root, &["commit", "-qm", "upstream conflict change"]);
        let mb = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "main"]);
        let upstream_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &upstream_tree, &mb).unwrap();
        git(&root, &["checkout", "-q", "feature"]);
        assert!(
            SystemGit
                .run(
                    &root,
                    &GitCommand {
                        arguments: ["merge", "main"].map(Into::into).to_vec(),
                        stdin: Vec::new(),
                        env: Vec::new(),
                    }
                )
                .unwrap()
                .status
                != 0
        );
        std::fs::write(root.join("tracked.txt"), "hand resolved\n").unwrap();
        git(&root, &["add", "tracked.txt"]);
        git(&root, &["commit", "-qm", "resolve merge"]);

        let captured = capture(&root, &start);
        assert_eq!(captured.base.commit(), Some(reviewed.as_str()));
        assert_eq!(captured.delta.merged_in, vec![mb]);
        assert!(captured.delta.patch.contains("hand resolved"));
        // Only the hand resolution is new: the base holds both sides inside
        // conflict markers, and neither side's other files.
        let files: Vec<_> = captured.delta.files.iter().map(|file| &file.path).collect();
        assert_eq!(files, ["tracked.txt"]);
        assert!(
            captured.delta.patch.contains("-<<<<<<<"),
            "{}",
            captured.delta.patch
        );
    }

    #[test]
    fn push_capture_shows_non_text_conflicts_resolved_to_the_merge_tree_side() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        std::fs::write(root.join("image.bin"), b"\0base").unwrap();
        std::fs::write(root.join("kept.txt"), "base\n").unwrap();
        git(&root, &["add", "image.bin", "kept.txt"]);
        git(&root, &["commit", "-qm", "shared files"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-qb", "feature"]);
        std::fs::write(root.join("image.bin"), b"\0branch").unwrap();
        std::fs::write(root.join("kept.txt"), "branch edit\n").unwrap();
        git(&root, &["add", "image.bin", "kept.txt"]);
        git(&root, &["commit", "-qm", "reviewed branch change"]);
        let reviewed = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();

        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("image.bin"), b"\0upstream").unwrap();
        std::fs::write(root.join("upstream-only"), "upstream\n").unwrap();
        git(&root, &["add", "image.bin", "upstream-only"]);
        git(&root, &["rm", "-q", "kept.txt"]);
        git(&root, &["commit", "-qm", "upstream conflicting change"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        assert_ne!(
            SystemGit
                .run(
                    &root,
                    &GitCommand {
                        arguments: ["merge", "main"].map(Into::into).to_vec(),
                        stdin: Vec::new(),
                        env: Vec::new(),
                    }
                )
                .unwrap()
                .status,
            0
        );
        // Keep the branch's side of both conflicts: the version merge-tree
        // itself writes for a binary and a modify/delete conflict.
        git(&root, &["checkout", "--ours", "--", "image.bin"]);
        git(&root, &["add", "image.bin", "kept.txt"]);
        git(&root, &["commit", "-qm", "resolve merge"]);

        let captured = capture(&root, &start);
        assert_eq!(captured.base.commit(), Some(reviewed.as_str()));
        let files: Vec<_> = captured.delta.files.iter().map(|file| &file.path).collect();
        assert_eq!(files, ["image.bin", "kept.txt"], "{}", captured.delta.patch);
    }

    // Hard-won: 9be41400f: macOS rejects the non-UTF-8 filesystem fixture.
    #[cfg(all(unix, not(target_os = "macos")))]
    #[test]
    fn push_capture_shows_conflicted_paths_that_are_not_utf8() {
        use std::os::unix::ffi::OsStrExt;
        let name = std::ffi::OsStr::from_bytes(b"image-\xff.bin");
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        std::fs::write(root.join(name), b"\0base").unwrap();
        git(&root, &["add", "-A"]);
        git(&root, &["commit", "-qm", "shared file"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-qb", "feature"]);
        std::fs::write(root.join(name), b"\0branch").unwrap();
        git(&root, &["commit", "-qam", "reviewed branch change"]);
        let reviewed = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join(name), b"\0upstream").unwrap();
        git(&root, &["commit", "-qam", "upstream conflicting change"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "feature"]);
        assert_ne!(
            SystemGit
                .run(
                    &root,
                    &GitCommand {
                        arguments: ["merge", "main"].map(Into::into).to_vec(),
                        stdin: Vec::new(),
                        env: Vec::new(),
                    }
                )
                .unwrap()
                .status,
            0
        );
        std::fs::write(root.join(name), b"\0branch").unwrap();
        git(&root, &["add", "-A"]);
        git(&root, &["commit", "-qm", "resolve merge"]);

        let captured = capture(&root, &start);
        assert_eq!(captured.base.commit(), Some(reviewed.as_str()));
        assert_eq!(captured.delta.files.len(), 1, "{}", captured.delta.patch);
    }

    #[test]
    fn push_capture_shows_submodule_changes_that_diff_settings_ignore() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["config", "diff.ignoreSubmodules", "all"]);
        git(&root, &["checkout", "-qb", "feature"]);
        git(
            &root,
            &[
                "update-index",
                "--add",
                "--cacheinfo",
                &format!("160000,{start},vendored"),
            ],
        );
        git(&root, &["commit", "-qm", "point at a submodule commit"]);

        let captured = capture(&root, &start);
        let files: Vec<_> = captured.delta.files.iter().map(|file| &file.path).collect();
        assert_eq!(files, ["vendored"], "{}", captured.delta.patch);
        assert!(captured.delta.patch.contains("Subproject commit"));
    }

    // Hard-won: f92186373: a first manual review with no recorded start
    // pinned the current HEAD and reported the session's commits as reviewed.
    #[test]
    fn a_review_without_a_recorded_start_never_reports_earlier_commits_as_reviewed() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let main = git(&root, &["rev-parse", "HEAD"]);
        commit(&root, "on main");
        git(&root, &["push", "-q", "origin", "main"]);
        let error = review_start_head(&SystemGit, &root, "unpinned").unwrap_err();
        assert!(
            error.to_string().contains("No starting point was recorded"),
            "{error:#}"
        );
        let head = git(&root, &["rev-parse", "HEAD"]);
        assert_eq!(
            session_start_head(&SystemGit, &root, "unpinned").unwrap(),
            Some(head),
            "later reviews start at the commit recorded now"
        );

        let reviewed = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &reviewed).unwrap();
        commit(&root, "after a review");
        git(&root, &["push", "-q", "origin", "main"]);
        assert_eq!(
            review_start_head(&SystemGit, &root, "reviewed").unwrap(),
            Some(reviewed),
            "an earlier reviewed commit bounds the work after it"
        );
        assert_eq!(
            session_start_head(&SystemGit, &root, "reviewed").unwrap(),
            None
        );

        git(&root, &["checkout", "-qb", "feature", &main]);
        commit(&root, "on a branch");
        assert_eq!(
            review_start_head(&SystemGit, &root, "branch").unwrap(),
            Some(main),
            "a branch is bounded by its merge base with the default branch"
        );
        assert_eq!(
            session_start_head(&SystemGit, &root, "branch").unwrap(),
            None
        );
    }

    #[test]
    fn push_capture_on_default_branch_uses_session_start() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        commit(&root, "later");
        git(&root, &["push", "-q", "origin", "main"]);
        assert_eq!(
            capture(&root, &start).base,
            PushBase::SessionStart { commit: start }
        );
    }

    #[test]
    fn push_capture_without_default_branch_uses_session_start() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["remote", "remove", "origin"]);
        git(&root, &["branch", "-m", "topic"]);
        commit(&root, "later");
        assert_eq!(
            capture(&root, &start).base,
            PushBase::SessionStart { commit: start }
        );
    }

    #[test]
    fn push_capture_without_origin_head_prefers_remote_main_from_local_master() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let start = git(&root, &["rev-parse", "HEAD"]);
        git(
            &root,
            &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
        );
        git(&root, &["branch", "master", &start]);
        git(&root, &["checkout", "-q", "master"]);
        let reviewed = commit(&root, "reviewed on master");
        let reviewed_tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &reviewed_tree, &reviewed).unwrap();
        git(&root, &["checkout", "-q", "main"]);
        std::fs::write(root.join("upstream-only"), "upstream\n").unwrap();
        git(&root, &["add", "upstream-only"]);
        git(&root, &["commit", "-qm", "advance upstream"]);
        let mb = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "main"]);
        git(&root, &["checkout", "-q", "master"]);
        git(&root, &["merge", "-q", "origin/main"]);

        let captured = capture(&root, &start);
        assert_eq!(
            captured.base,
            PushBase::MergedReviewPoint {
                commit: reviewed,
                merge_base: mb.clone(),
                default_branch: "refs/remotes/origin/main".into()
            }
        );
        assert_eq!(captured.delta.merged_in, vec![mb]);
        assert!(captured.delta.patch.is_empty());
    }

    #[test]
    fn session_start_pin_survives_restart_and_worktree_moves() {
        let temp = repository();
        let root = temp.path().join("checkout");

        let start = git(&root, &["rev-parse", "HEAD"]);
        assert_eq!(
            session_start_head(&SystemGit, &root, "session").unwrap(),
            None
        );
        ensure_session_start_head(&SystemGit, &root, "session").unwrap();
        commit(&root, "later");
        assert_eq!(
            ensure_session_start_head(&SystemGit, &root, "session").unwrap(),
            Some(start.clone())
        );
        assert_eq!(
            session_start_head(&SystemGit, &root, "session").unwrap(),
            Some(start.clone())
        );
        ensure_session_start_head(&SystemGit, &root, "session").unwrap();
        assert_eq!(
            session_start_head(&SystemGit, &root, "session").unwrap(),
            Some(start)
        );
        let moved = temp.path().join("moved");
        git(
            temp.path(),
            &[
                "clone",
                "-q",
                root.to_str().unwrap(),
                moved.to_str().unwrap(),
            ],
        );
        assert_eq!(
            session_start_head(&SystemGit, &moved, "session").unwrap(),
            None
        );
        let moved_head = git(&moved, &["rev-parse", "HEAD"]);
        assert_eq!(
            ensure_session_start_head(&SystemGit, &moved, "session").unwrap(),
            Some(moved_head.clone())
        );
        ensure_session_start_head(&SystemGit, &moved, "session").unwrap();
        assert_eq!(
            ensure_session_start_head(&SystemGit, &moved, "session").unwrap(),
            Some(moved_head)
        );
        let linked = temp.path().join("linked");
        git(
            &root,
            &["worktree", "add", "-qb", "linked", linked.to_str().unwrap()],
        );
        let linked_head = git(&linked, &["rev-parse", "HEAD"]);
        ensure_session_start_head(&SystemGit, &linked, "session").unwrap();
        assert_eq!(
            session_start_head(&SystemGit, &linked, "session").unwrap(),
            Some(linked_head)
        );
        assert_ne!(
            session_start_head(&SystemGit, &root, "session").unwrap(),
            session_start_head(&SystemGit, &linked, "session").unwrap()
        );
        // An old advancing baseline cannot reveal its original start commit.
        git(
            &root,
            &[
                "update-ref",
                "-d",
                &session_start_ref(&SystemGit, &root, "session").unwrap(),
            ],
        );
        let restored_head = git(&root, &["rev-parse", "HEAD"]);
        ensure_session_start_head(&SystemGit, &root, "session").unwrap();
        assert_eq!(
            ensure_session_start_head(&SystemGit, &root, "session").unwrap(),
            Some(restored_head)
        );
    }
    #[test]
    fn ensuring_session_start_waits_for_an_unborn_head_to_be_committed() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();
        git(root, &["init", "-q", "-b", "main"]);
        git(root, &["config", "user.name", "Review Test"]);
        git(root, &["config", "user.email", "review@example.test"]);
        assert_eq!(
            ensure_session_start_head(&SystemGit, root, "session").unwrap(),
            None
        );
        let head = commit(root, "first commit");
        assert_eq!(
            ensure_session_start_head(&SystemGit, root, "session").unwrap(),
            Some(head.clone())
        );
        commit(root, "later commit");
        assert_eq!(
            ensure_session_start_head(&SystemGit, root, "session").unwrap(),
            Some(head)
        );
    }
}
