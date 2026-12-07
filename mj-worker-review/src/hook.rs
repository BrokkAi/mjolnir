//! Repository-local pre-push review gate.

use super::capture::{checked_git, run};
use anyhow::{Context, Result};
use mj_checkpoint::archive::GitCommandRunner;
use mj_core::local_git::{canonical_git_output_path, resolve_git_path};
use std::fs;
use std::os::unix::fs::{MetadataExt, PermissionsExt};
use std::path::{Path, PathBuf};

const MARKER: &str = "# mj-review-gate";
const SCRIPT: &str = r#"#!/bin/sh
# mj-review-gate
hooks_dir=$(dirname "$0")
tmp=$(mktemp "${TMPDIR:-/tmp}/mj-review-gate.XXXXXXXXXX") || exit 1
trap 'rm -f "$tmp" "$tmp.bases" "$tmp.diff"' 0
trap 'exit 1' HUP INT TERM
cat > "$tmp" || exit 1
is_non_relative_remote_url() {
  case "$1" in
    ''|file://*)
      case "$1" in file:///*) return 0 ;; *) return 1 ;; esac ;;
    /*|[abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]:/*|[abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]:\\*) return 0 ;;
    [abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]:*) return 1 ;;
  esac
  case "$1" in
    *://*)
      url_scheme=${1%%://*}
      case "$url_scheme" in ''|[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]*|*[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+.-]*) ;; *) return 0 ;; esac ;;
  esac
  case "$1" in
    *:*)
      url_host=${1%%:*}
      url_path=${1#*:}
      case "$url_host" in ''|*/*|*\\*) return 1 ;; esac
      [ -n "$url_path" ] ;;
    *) return 1 ;;
  esac
}
# Let Git match paths, including names containing whitespace or newlines.
# Disable renames so moving code to a documentation name still exposes its deletion.
documentation_only() {
  # Agent instructions and configuration remain configuration even in Markdown.
  git diff --quiet --no-ext-diff --no-textconv --no-renames --ignore-submodules=none \
    "$1" "$2" -- \
    ':(top,glob)**/AGENTS.md' ':(top,glob)**/AGENTS.override.md' \
    ':(top,glob)**/CLAUDE.md' ':(top,glob)**/CLAUDE.local.md' \
    ':(top,glob)**/GEMINI.md' ':(top,glob)**/SKILL.md' \
    ':(top,glob)**/*.instructions.md' ':(top,glob)**/*.prompt.md' \
    ':(top,glob)**/.agents/*.md' ':(top,glob)**/.agents/skills/**' \
    ':(top,glob)**/.github/**' ':(top,glob)**/.claude/**' \
    ':(top,glob)**/.codex/**' ':(top,glob)**/.gemini/**' \
    ':(top,glob)**/.cursor/**' ':(top,glob)**/.opencode/**' || return 1
  # A character class prevents Git treating an exact name as a directory prefix.
  git diff --quiet --no-ext-diff --no-textconv --no-renames --ignore-submodules=none \
    "$1" "$2" -- ':(top)**' \
    ':(top,exclude,glob)**/*.md' ':(top,exclude,glob)**/*.markdown' \
    ':(top,exclude,glob)**/*.rst' ':(top,exclude,glob)**/*.adoc' \
    ':(top,exclude,glob)**/*.asciidoc' \
    ':(top,exclude,glob)READM[E]' ':(top,exclude,glob)LICENS[E]' \
    ':(top,exclude,glob)COPYIN[G]' ':(top,exclude,glob)AUTHOR[S]' \
    ':(top,exclude,glob)CONTRIBUTOR[S]' ':(top,exclude,glob)CHANGELO[G]' \
    ':(top,exclude,glob)NEW[S]' || return 1
  # File format alone cannot distinguish documentation from embedded runtime prompts.
  # Require a conventional documentation location or filename as well.
  git diff --quiet --no-ext-diff --no-textconv --no-renames --ignore-submodules=none \
    "$1" "$2" -- ':(top)**' \
    ':(top,exclude,glob)**/docs/**' ':(top,exclude,glob)**/doc/**' \
    ':(top,exclude,glob)**/.agents/plans/**' \
    ':(top,exclude,glob)**/READM[E]*' ':(top,exclude,glob)**/LICENS[E]*' \
    ':(top,exclude,glob)**/COPYIN[G]*' ':(top,exclude,glob)**/AUTHOR[S]*' \
    ':(top,exclude,glob)**/CONTRIBUTOR[S]*' ':(top,exclude,glob)**/CHANGELO[G]*' \
    ':(top,exclude,glob)**/NEW[S]*' ':(top,exclude,glob)**/CONTRIBUTIN[G]*' \
    ':(top,exclude,glob)**/CODE_OF_CONDUC[T]*' ':(top,exclude,glob)**/SECURIT[Y]*' || return 1
  # A documentation extension cannot exempt executables, links, or binary data.
  git diff --raw --numstat --no-abbrev --no-ext-diff --no-textconv --no-renames --ignore-submodules=none \
    "$1" "$2" -- > "$tmp.diff" || return 1
  awk '
    /^:/ && ($1 !~ /^:(000000|100644)$/ || $2 !~ /^(000000|100644)$/) { exit 1 }
    $1 == "-" || $2 == "-" { exit 1 }
  ' "$tmp.diff"
}
documentation_only_push() {
  doc_refs="refs/mj/reviewed/ refs/mj/overridden/"
  if [ -n "$push_url_id" ]; then
    doc_refs="$doc_refs refs/mj/reviewed-stacked/$push_url_id/ refs/mj/overridden-stacked/$push_url_id/"
  fi
  case "$2" in
    *[!0]*)
      documentation_only "$2" "$1" && return 0
      # A reviewed comparison point must cover the destination's existing history.
      git for-each-ref --merged="$1" --contains="$2" --format='%(objectname)' \
        ${doc_refs} > "$tmp.bases" || return 1
      ;;
    *)
      # A new branch can build on published history or a reviewed ancestor.
      git for-each-ref --merged="$1" --format='%(objectname)' \
        ${doc_refs} > "$tmp.bases" || return 1
      # Fetch history describes the push destination only when their URLs agree.
      if fetch_url=$(git remote get-url --all -- "$3" 2>/dev/null) && [ "$fetch_url" = "$4" ]; then
        if [ "$5" = true ]; then
          doc_default=$(remote_default_branch "$3") || doc_default=
          if [ -n "$doc_default" ] && git merge-base --is-ancestor "$doc_default" "$1"; then
            printf '%s\n' "$doc_default" >> "$tmp.bases"
          fi
        elif is_non_relative_remote_url "$4"; then
          git for-each-ref --merged="$1" --format='%(objectname)' \
            "refs/remotes/$3/" >> "$tmp.bases" || return 1
        fi
      fi
      ;;
  esac
  # Compare whole trees, never just the tip commit, to include earlier code edits.
  while read -r base; do
    documentation_only "$base" "$1" && return 0
  done < "$tmp.bases"
  # A repository containing only documentation needs no initial code review.
  case "$2" in
    *[!0]*) return 1 ;;
  esac
  [ ! -s "$tmp.bases" ] || return 1
  empty_tree=$(git hash-object -t tree --stdin < /dev/null) || return 1
  documentation_only "$empty_tree" "$1"
}
# The branch the remote's last fetch recorded as its default; never a local branch.
remote_default_branch() {
  if valid_remote_head "$1"; then
    git rev-parse --verify --quiet "$default_target^{commit}" 2>/dev/null && return 0
  fi
  for cm_candidate in "refs/remotes/$1/main" "refs/remotes/$1/master"; do
    git rev-parse --verify --quiet "$cm_candidate^{commit}" 2>/dev/null && return 0
  done
  return 1
}
# Treat conventional and configured default branch names as protected.
valid_remote_head() {
  default_target=$(git symbolic-ref -q "refs/remotes/$1/HEAD" 2>/dev/null) || return 1
  case "$default_target" in "refs/remotes/$1/"*) ;; *) return 1 ;; esac
  git rev-parse --verify --quiet "$default_target^{commit}" >/dev/null 2>&1
}
is_default_remote_ref() {
  case "$2" in refs/heads/*) ;; *) return 0 ;; esac
  case "$2" in refs/heads/main|refs/heads/master) return 0 ;; esac
  valid_remote_head "$1" || return 0
  [ "$default_target" = "refs/remotes/$1/${2#refs/heads/}" ]
}
has_review_receipt() {
  git show-ref --verify --quiet "refs/mj/reviewed/$1" && return 0
  git show-ref --verify --quiet "refs/mj/overridden/$1" && return 0
  [ -n "$2" ] || return 1
  git show-ref --verify --quiet "refs/mj/reviewed-stacked/$2/$1" && return 0
  git show-ref --verify --quiet "refs/mj/overridden-stacked/$2/$1"
}
has_commit_review_receipt() {
  cr_commit=$1
  cr_tree=$2
  cr_default=$3
  cr_refs="refs/mj/reviewed/$cr_tree refs/mj/overridden/$cr_tree"
  if [ -n "$cr_default" ]; then
    cr_refs="$cr_refs refs/mj/reviewed-stacked/$cr_default/$cr_tree refs/mj/overridden-stacked/$cr_default/$cr_tree"
  fi
  for cr_ref in $cr_refs; do
    cr_target=$(git rev-parse --verify --quiet "$cr_ref^{commit}" 2>/dev/null) || continue
    [ "$cr_target" = "$cr_commit" ] && return 0
  done
  return 1
}
is_published_upstream() {
  [ -n "$2" ] && [ "$1" = "$2" ] && return 0
  if [ "$5" = false ]; then is_non_relative_remote_url "$4" || return 1; fi
  pu_fetch_url=$(git remote get-url --all -- "$3" 2>/dev/null) || return 1
  [ "$pu_fetch_url" = "$4" ] || return 1
  if [ "$5" = true ]; then
    pu_default=$(remote_default_branch "$3") || return 1
    git merge-base --is-ancestor "$1" "$pu_default" 2>/dev/null
  else
    # An empty remote ref set must not make every commit appear published.
    git for-each-ref --format='%(objecttype) %(objectname) %(*objecttype) %(*objectname)' \
      "refs/remotes/$3/" > "$tmp.bases" || return 1
    awk '$1 == "commit" {print "^" $2} $3 == "commit" {print "^" $4}' "$tmp.bases" > "$tmp.diff" || return 1
    mv "$tmp.diff" "$tmp.bases" || return 1
    [ -s "$tmp.bases" ] || return 1
    pu_remaining=$(git rev-list --stdin -n 1 "$1" < "$tmp.bases" 2>/dev/null) || return 1
    [ -z "$pu_remaining" ]
  fi
}
published_feature_push() {
  [ "$5" = false ] || return 1
  pf_local=$(git rev-parse --verify --quiet "$1^{commit}" 2>/dev/null) || return 1
  case "$2" in
    *[!0]*)
      pf_remote=$(git rev-parse --verify --quiet "$2^{commit}" 2>/dev/null) || return 1
      git merge-base --is-ancestor "$pf_remote" "$pf_local" 2>/dev/null || return 1 ;;
  esac
  is_published_upstream "$pf_local" "" "$3" "$4" false
}
# Walk first parents, proving each merge is clean and its second parent published.
clean_upstream_merge_push() {
  cm_local_sha=$1
  cm_remote_sha=$3
  cm_remote_name=$4
  cm_remote_url=$5
  cm_is_default=$6
  cm_push_url_id=$7
  cm_remote_commit=
  cm_cur=$(git rev-parse --verify --quiet "$cm_local_sha^{commit}" 2>/dev/null) || return 1
  case "$cm_remote_sha" in
    *[!0]*)
      cm_remote_commit=$(git rev-parse --verify --quiet "$cm_remote_sha^{commit}" 2>/dev/null) || return 1
      git merge-base --is-ancestor "$cm_remote_commit" "$cm_cur" 2>/dev/null || return 1 ;;
  esac
  cm_merged_any=false
  cm_anchor_p2=
  while :; do
    cm_parents=$(git rev-list --parents -n 1 "$cm_cur" 2>/dev/null) || return 1
    # shellcheck disable=SC2086
    set -- $cm_parents
    cm_tree=$(git rev-parse --verify "$cm_cur^{tree}" 2>/dev/null) || return 1
    case "$#" in
      3)
        cm_parent1=$2
        cm_parent2=$3
        is_published_upstream "$cm_parent2" "$cm_remote_commit" "$cm_remote_name" "$cm_remote_url" "$cm_is_default" || return 1
        cm_merged_tree=$(git merge-tree --write-tree --allow-unrelated-histories --no-messages \
          "$cm_parent1" "$cm_parent2" 2>/dev/null) || return 1
        [ "$cm_merged_tree" = "$cm_tree" ] || return 1
        cm_merged_any=true
        cm_anchor_p2=$cm_parent2 ;;
      2)
        [ "$cm_merged_any" = true ] || return 1
        cm_parent1=$2
        cm_parent_tree=$(git rev-parse --verify "$cm_parent1^{tree}" 2>/dev/null) || return 1
        [ "$cm_tree" = "$cm_parent_tree" ] || return 1 ;;
      *) return 1 ;;
    esac
    cm_cur=$cm_parent1
    cm_cur_tree=$(git rev-parse --verify "$cm_cur^{tree}" 2>/dev/null) || return 1
    if has_commit_review_receipt "$cm_cur" "$cm_cur_tree" "$cm_push_url_id" &&
      ! git merge-base --is-ancestor "$cm_cur" "$cm_anchor_p2" 2>/dev/null; then
      return 0
    fi
    if [ "$cm_is_default" = false ] && [ -n "$cm_remote_commit" ] && [ "$cm_cur" = "$cm_remote_commit" ]; then
      return 0
    fi
  done
}
if [ "${MJ_REVIEW_GATE:-}" = "1" ]; then
  while read -r local_ref local_sha remote_ref remote_sha; do
    case "$local_sha" in
      *[!0]*|'') ;;
      *) continue ;;
    esac
    tree=$(git rev-parse --verify "$local_sha^{tree}") || exit 1
    is_default=false
    if is_default_remote_ref "$1" "$remote_ref"; then is_default=true; fi
    push_url_id=
    if [ "$is_default" = false ] && is_non_relative_remote_url "$2" && fetch_url=$(git remote get-url --all -- "$1" 2>/dev/null) && [ "$fetch_url" = "$2" ]; then
      push_url_id=$(printf '%s' "$2" | git hash-object --stdin 2>/dev/null) || exit 1
      case "$push_url_id" in ''|*[!0-9a-f]*) exit 1 ;; esac
    fi
    if ! has_review_receipt "$tree" "$push_url_id"; then
      if published_feature_push "$local_sha" "$remote_sha" "$1" "$2" "$is_default"; then
        echo "mj: $local_ref is already published on $1; review is not required." >&2
        continue
      fi
      if clean_upstream_merge_push "$local_sha" "$tree" "$remote_sha" "$1" "$2" "$is_default" "$push_url_id"; then
        echo "mj: $local_ref cleanly merges reviewed or overridden work with upstream history; review is not required." >&2
        continue
      fi
      if documentation_only_push "$local_sha" "$remote_sha" "$1" "$2" "$is_default"; then
        echo "mj: $local_ref changes only plain documentation; review is not required." >&2
        continue
      fi
      case "$remote_ref" in
        refs/heads/main|refs/heads/master) ;;
        refs/heads/*)
          if ! valid_remote_head "$1"; then
            echo "mj: refs/remotes/$1/HEAD is not set to a valid remote branch, so $remote_ref is protected; run git remote set-head $1 --auto or call request_review with base: \"default\"." >&2
          fi ;;
      esac
      stacked_refs=$(git for-each-ref --count=1 --format='%(refname)' "refs/mj/reviewed-stacked/*/$tree" "refs/mj/overridden-stacked/*/$tree") || exit 1
      if [ -n "$stacked_refs" ]; then
        echo "mj: $local_ref was reviewed only as a stacked branch against a non-default remote branch or different remote URL; call request_review with base: \"default\" before pushing to $remote_ref on $1." >&2
        exit 1
      fi
      if [ "$is_default" = true ] && is_published_upstream "$local_sha" "" "$1" "$2" false; then
        echo "mj: call request_review with base: \"default\" before pushing to $remote_ref on $1." >&2
      fi
      echo "mj: $local_ref (tree $tree) has not been reviewed." >&2
      echo "mj: call the mj-review request_review tool for the worktree \"$(git rev-parse --show-toplevel)\", wait for the verdict message, then push again." >&2
      exit 1
    fi
  done < "$tmp"
fi
if [ -x "$hooks_dir/pre-push.before-mj" ]; then
  "$hooks_dir/pre-push.before-mj" "$@" < "$tmp"
  exit $?
fi
exit 0
"#;

#[derive(Debug, PartialEq, Eq)]
pub enum HookInstall {
    Installed,
    Rewritten,
    RefusedExistingBackup(PathBuf),
    RefusedWorkTreeHooksDirectory(PathBuf),
}

/// Installs the gate where Git runs hooks, preserving an existing user hook.
pub fn install_pre_push_hook(runner: &dyn GitCommandRunner, root: &Path) -> Result<HookInstall> {
    let configured = run(
        runner,
        root,
        &["config", "--path", "--get", "core.hooksPath"],
    )?;
    let directory = match configured.status {
        0 => configured.stdout,
        1 => checked_git(
            runner,
            root,
            &["rev-parse", "--path-format=absolute", "--git-path", "hooks"],
        )?,
        _ => anyhow::bail!(
            "read core.hooksPath: {}",
            String::from_utf8_lossy(&configured.stderr)
        ),
    };
    let work_tree = canonical_git_output_path(Path::new(
        String::from_utf8(checked_git(
            runner,
            root,
            &["rev-parse", "--show-toplevel"],
        )?)?
        .trim_end_matches('\n'),
    ))?;
    let directory = resolve_git_path(&work_tree, &String::from_utf8(directory)?)?;
    let directory = canonical_hooks_directory(&directory)?;
    let common = String::from_utf8(checked_git(
        runner,
        root,
        &["rev-parse", "--path-format=absolute", "--git-common-dir"],
    )?)?;
    let common = canonical_git_output_path(Path::new(common.trim_end_matches('\n')))?;
    let hook = directory.join("pre-push");
    if directory.starts_with(&work_tree) && !directory.starts_with(&common) {
        let ignored = run(
            runner,
            root,
            &[
                "check-ignore",
                "-q",
                "--",
                hook.to_str().context("decode the hook path")?,
            ],
        )?;
        match ignored.status {
            0 => {}
            1 => return Ok(HookInstall::RefusedWorkTreeHooksDirectory(directory)),
            _ => anyhow::bail!(
                "check whether the hook is ignored: {}",
                String::from_utf8_lossy(&ignored.stderr)
            ),
        }
    }
    fs::create_dir_all(&directory).with_context(|| format!("create {}", directory.display()))?;
    let backup = directory.join("pre-push.before-mj");
    let outcome = match fs::read(&hook) {
        Ok(contents)
            if contents
                .split(|byte| *byte == b'\n')
                .any(|line| line == MARKER.as_bytes()) =>
        {
            HookInstall::Rewritten
        }
        Ok(_) => {
            // Hard-linking reserves the backup name without overwriting a
            // concurrently created file. Removing the old name completes the move.
            match fs::hard_link(&hook, &backup) {
                Ok(()) => fs::remove_file(&hook).context("move the previous pre-push hook")?,
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {
                    let original = fs::symlink_metadata(&hook)?;
                    let saved = fs::symlink_metadata(&backup)?;
                    if original.dev() != saved.dev() || original.ino() != saved.ino() {
                        return Ok(HookInstall::RefusedExistingBackup(backup));
                    }
                    fs::remove_file(&hook).context("complete the previous hook backup")?;
                }
                Err(error) => return Err(error).context("preserve the previous pre-push hook"),
            }
            HookInstall::Installed
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => HookInstall::Installed,
        Err(error) => return Err(error).context("read the previous pre-push hook"),
    };
    // Set the executable mode before the atomic rename makes the script visible.
    let mut temporary = tempfile::NamedTempFile::new_in(&directory)?;
    use std::io::Write;
    temporary.write_all(SCRIPT.as_bytes())?;
    temporary
        .as_file()
        .set_permissions(fs::Permissions::from_mode(0o755))?;
    temporary.as_file().sync_all()?;
    temporary
        .persist(&hook)
        .map_err(|error| error.error)
        .context("install the pre-push review gate")?;
    Ok(outcome)
}

// Resolve existing symlink ancestors without creating an untracked directory.
fn canonical_hooks_directory(directory: &Path) -> Result<PathBuf> {
    let mut ancestor = directory;
    let mut missing = Vec::new();
    loop {
        match fs::canonicalize(ancestor) {
            Ok(mut resolved) => {
                resolved.extend(missing.into_iter().rev());
                return Ok(resolved);
            }
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
                missing.push(ancestor.file_name().context("locate the hooks directory")?);
                ancestor = ancestor
                    .parent()
                    .context("locate the hooks directory parent")?;
            }
            Err(error) => return Err(error).context("resolve the hooks directory"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::capture::push_tests::{commit, repository};
    use crate::tests::git;
    use mj_checkpoint::archive::{
        GitCommand, GitOutput, SystemGit, record_overridden_tree, record_reviewed_tree,
    };

    fn push(root: &Path, gate: bool, refs: &[&str]) -> GitOutput {
        let mut arguments = vec!["push".into(), "origin".into()];
        arguments.extend(refs.iter().map(Into::into));
        SystemGit
            .run(
                root,
                &GitCommand {
                    arguments,
                    stdin: Vec::new(),
                    env: vec![("MJ_REVIEW_GATE".into(), if gate { "1" } else { "0" }.into())],
                },
            )
            .unwrap()
    }

    fn remote_id(root: &Path) -> String {
        let url = git(root, &["remote", "get-url", "origin"]);
        let output = SystemGit
            .run(
                root,
                &GitCommand {
                    arguments: ["hash-object", "--stdin"].map(Into::into).to_vec(),
                    stdin: url.as_bytes().to_vec(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_eq!(output.status, 0);
        String::from_utf8(output.stdout).unwrap().trim().to_owned()
    }

    fn reviewed(root: &Path) {
        let tree = git(root, &["rev-parse", "HEAD^{tree}"]);
        let head = git(root, &["rev-parse", "HEAD"]);
        record_reviewed_tree(&SystemGit, root, &tree, &head).unwrap();
    }

    fn commit_file(root: &Path, path: &str, contents: &[u8]) {
        fs::create_dir_all(root.join(path).parent().unwrap()).unwrap();
        fs::write(root.join(path), contents).unwrap();
        git(root, &["add", "--", path]);
        git(root, &["commit", "-qm", "change a file"]);
    }

    #[test]
    fn remote_url_classification_matches_supported_git_destinations() {
        use mj_core::targets::{CommandExecutor, CommandSpec, ProcessExecutor};
        let start = SCRIPT.find("is_non_relative_remote_url() {").unwrap();
        let end = SCRIPT.find("# Let Git match paths").unwrap();
        let script = format!("{}\nis_non_relative_remote_url \"$1\"", &SCRIPT[start..end]);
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
            let output = ProcessExecutor
                .execute(&CommandSpec::new("/bin/sh", ["-c", &script, "test", url]))
                .unwrap();
            assert_eq!(output.status == 0, expected, "{url:?}");
        }
    }

    #[test]
    fn relative_remote_does_not_exempt_stacked_published_or_merge_pushes() {
        let temp = repository();
        let root = temp.path().join("checkout");
        git(&root, &["remote", "set-url", "origin", "../origin.git"]);
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let original_branch = git(&root, &["branch", "--show-current"]);
        let base = git(&root, &["rev-parse", "HEAD"]);
        commit_file(&root, "feature.txt", b"feature\n");
        let feature = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &feature,
            ],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        assert_eq!(push(&root, false, &["HEAD:refs/heads/staging"]).status, 0);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/published"]).status, 0);
        commit_file(&root, "docs/notes.md", b"notes\n");
        assert_ne!(
            push(&root, true, &["HEAD:refs/heads/docs-feature"]).status,
            0
        );
        git(&root, &["reset", "-q", "--hard", &feature]);
        reviewed(&root);
        git(&root, &["checkout", "-qb", "prerequisite", &base]);
        commit_file(&root, "upstream.txt", b"published prerequisite\n");
        assert_eq!(
            push(&root, false, &["HEAD:refs/heads/prerequisite"]).status,
            0
        );
        git(&root, &["checkout", "-q", &original_branch]);
        git(&root, &["merge", "-q", "--no-edit", "origin/prerequisite"]);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/merged"]).status, 0);
    }

    #[test]
    fn published_feature_push_requires_matching_remote_and_preserved_destination() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let base = git(&root, &["rev-parse", "HEAD"]);
        assert_eq!(push(&root, false, &["HEAD:refs/heads/feature"]).status, 0);
        commit_file(&root, "code.txt", b"published work\n");
        let published = git(&root, &["rev-parse", "HEAD"]);
        assert_eq!(push(&root, false, &["HEAD:refs/heads/staging"]).status, 0);
        let result = push(&root, true, &["HEAD:refs/heads/feature"]);
        assert_eq!(
            result.status,
            0,
            "{}",
            String::from_utf8_lossy(&result.stderr)
        );
        assert!(String::from_utf8_lossy(&result.stderr).contains("already published on origin"));
        let rejected = push(&root, true, &["HEAD:refs/heads/main"]);
        assert_ne!(rejected.status, 0);
        assert!(String::from_utf8_lossy(&rejected.stderr).contains("base: \"default\""));
        git(
            &root,
            &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/another"]).status, 0);
        git(
            &root,
            &[
                "symbolic-ref",
                "refs/remotes/origin/HEAD",
                "refs/remotes/origin/main",
            ],
        );
        let other = temp.path().join("other.git");
        git(
            temp.path(),
            &["init", "--bare", "-q", other.to_str().unwrap()],
        );
        git(
            &root,
            &[
                "remote",
                "set-url",
                "--push",
                "origin",
                other.to_str().unwrap(),
            ],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/another"]).status, 0);
        git(&root, &["config", "--unset", "remote.origin.pushurl"]);
        git(
            &root,
            &["remote", "add", "elsewhere", other.to_str().unwrap()],
        );
        git(&root, &["update-ref", "refs/remotes/elsewhere/main", &base]);
        git(
            &root,
            &[
                "symbolic-ref",
                "refs/remotes/elsewhere/HEAD",
                "refs/remotes/elsewhere/main",
            ],
        );
        let output = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["push", "elsewhere", "HEAD:refs/heads/another"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: vec![("MJ_REVIEW_GATE".into(), "1".into())],
                },
            )
            .unwrap();
        assert_ne!(output.status, 0);
        git(&root, &["reset", "-q", "--hard", &base]);
        commit_file(&root, "side.txt", b"different history\n");
        assert_eq!(push(&root, false, &["HEAD:refs/heads/side"]).status, 0);
        let rejected = push(&root, true, &["+HEAD:refs/heads/feature"]);
        assert_ne!(rejected.status, 0);
        assert_ne!(git(&root, &["rev-parse", "HEAD"]), published);
    }

    #[test]
    fn stacked_receipt_cannot_cross_remote_urls_for_exact_docs_or_merges() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let other = temp.path().join("other.git");
        git(
            temp.path(),
            &[
                "clone",
                "--bare",
                "-q",
                temp.path().join("origin.git").to_str().unwrap(),
                other.to_str().unwrap(),
            ],
        );
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "code.txt", b"stacked code\n");
        let base = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &base,
            ],
        );
        git(
            &root,
            &["remote", "add", "elsewhere", other.to_str().unwrap()],
        );
        let initial = git(&root, &["rev-parse", "origin/main"]);
        git(
            &root,
            &["update-ref", "refs/remotes/elsewhere/main", &initial],
        );
        let push_other = |root: &Path| {
            SystemGit
                .run(
                    root,
                    &GitCommand {
                        arguments: ["push", "elsewhere", "HEAD:refs/heads/feature"]
                            .map(Into::into)
                            .to_vec(),
                        stdin: Vec::new(),
                        env: vec![("MJ_REVIEW_GATE".into(), "1".into())],
                    },
                )
                .unwrap()
        };
        assert_ne!(push_other(&root).status, 0);
        git(
            &root,
            &[
                "remote",
                "set-url",
                "--push",
                "origin",
                other.to_str().unwrap(),
            ],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        commit_file(&root, "docs/notes.md", b"notes\n");
        assert_ne!(push_other(&root).status, 0);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        git(&root, &["reset", "-q", "--hard", &base]);
        git(&root, &["config", "--unset", "remote.origin.pushurl"]);
        publish_upstream(temp.path(), "upstream.txt", b"default advance\n");
        merge_upstream(&root);
        let upstream = git(&root, &["rev-parse", "origin/main"]);
        git(
            &root,
            &["update-ref", "refs/remotes/elsewhere/main", &upstream],
        );
        assert_ne!(push_other(&root).status, 0);
        git(
            &root,
            &[
                "remote",
                "set-url",
                "--push",
                "origin",
                other.to_str().unwrap(),
            ],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        git(&root, &["config", "--unset", "remote.origin.pushurl"]);
        git(
            &root,
            &["remote", "set-url", "origin", other.to_str().unwrap()],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        git(&root, &["reset", "-q", "--hard", &base]);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        commit_file(&root, "docs/notes.md", b"notes\n");
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
    }

    #[test]
    fn missing_remote_head_fails_closed_even_with_known_branch_refs() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let base = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["push", "-q", "origin", "HEAD:refs/heads/trunk"]);
        git(&root, &["update-ref", "refs/remotes/origin/trunk", &base]);
        git(
            &root,
            &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
        );
        git(&root, &["update-ref", "-d", "refs/remotes/origin/main"]);
        commit_file(&root, "feature.txt", b"feature\n");
        let head = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &head,
            ],
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        git(
            &root,
            &[
                "symbolic-ref",
                "refs/remotes/origin/HEAD",
                "refs/remotes/origin/trunk",
            ],
        );
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/trunk"]).status, 0);
        git(
            &root,
            &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
        );
        git(&root, &["update-ref", "refs/remotes/origin/master", &base]);
        let rejected = push(&root, true, &["HEAD:refs/heads/another-feature"]);
        assert_ne!(rejected.status, 0);
        assert!(
            String::from_utf8_lossy(&rejected.stderr).contains("git remote set-head origin --auto")
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/master"]).status, 0);
    }

    #[test]
    fn invalid_remote_head_protects_custom_defaults_and_multi_url_fetches() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let base = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["update-ref", "refs/remotes/origin/develop", &base]);
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "feature.txt", b"feature\n");
        let head = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &head,
            ],
        );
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
            for branch in ["develop", "feature"] {
                let rejected = push(&root, true, &[&format!("HEAD:refs/heads/{branch}")]);
                assert_ne!(
                    rejected.status,
                    0,
                    "target={target:?} branch={branch} stderr={}",
                    String::from_utf8_lossy(&rejected.stderr)
                );
                assert!(
                    String::from_utf8_lossy(&rejected.stderr)
                        .contains("git remote set-head origin --auto")
                );
            }
        }
        git(
            &root,
            &[
                "symbolic-ref",
                "refs/remotes/origin/HEAD",
                "refs/remotes/origin/develop",
            ],
        );
        for branch in ["develop", "main", "master"] {
            assert_ne!(
                push(&root, true, &[&format!("HEAD:refs/heads/{branch}")]).status,
                0
            );
        }
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        let url = git(&root, &["remote", "get-url", "origin"]);
        git(&root, &["remote", "set-url", "--add", "origin", &url]);
        assert_ne!(
            push(&root, true, &["HEAD:refs/heads/other-feature"]).status,
            0
        );
    }

    #[test]
    fn unknown_default_does_not_exempt_feature_merge_to_trunk() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let initial = git(&root, &["rev-parse", "HEAD"]);
        let branch = git(&root, &["branch", "--show-current"]);
        git(&root, &["push", "-q", "origin", "HEAD:refs/heads/trunk"]);
        git(&root, &["checkout", "-qb", "prerequisite", &initial]);
        commit_file(&root, "upstream.txt", b"published\n");
        git(&root, &["push", "-q", "origin", "prerequisite"]);
        git(&root, &["checkout", "-q", &branch]);
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "feature.txt", b"reviewed\n");
        reviewed(&root);
        git(&root, &["merge", "-q", "--no-edit", "origin/prerequisite"]);
        git(
            &root,
            &["symbolic-ref", "--delete", "refs/remotes/origin/HEAD"],
        );
        let rejected = push(&root, true, &["HEAD:refs/heads/trunk"]);
        rejected_as_unreviewed(&rejected);
        assert!(
            String::from_utf8_lossy(&rejected.stderr).contains("git remote set-head origin --auto")
        );
    }

    #[test]
    fn clean_merge_chain_skips_only_empty_first_parent_commits() {
        let (temp, root, _) = reviewed_feature();
        git(&root, &["commit", "--allow-empty", "-qm", "empty"]);
        publish_upstream(temp.path(), "upstream.txt", b"first\n");
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        git(&root, &["commit", "--allow-empty", "-qm", "empty again"]);
        publish_upstream(temp.path(), "upstream.txt", b"second\n");
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
    }

    #[test]
    fn stacked_receipts_are_limited_to_feature_destinations() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let base = git(&root, &["rev-parse", "HEAD"]);
        git(&root, &["update-ref", "refs/remotes/origin/trunk", &base]);
        git(
            &root,
            &[
                "symbolic-ref",
                "refs/remotes/origin/HEAD",
                "refs/remotes/origin/trunk",
            ],
        );
        for tier in ["reviewed-stacked", "overridden-stacked"] {
            commit_file(&root, "feature.txt", tier.as_bytes());
            let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
            let head = git(&root, &["rev-parse", "HEAD"]);
            git(
                &root,
                &[
                    "update-ref",
                    &format!("refs/mj/{tier}/{}/{tree}", remote_id(&root)),
                    &head,
                ],
            );
            assert_eq!(
                push(&root, true, &[&format!("HEAD:refs/heads/{tier}")]).status,
                0
            );
            for branch in ["main", "master", "trunk"] {
                let output = push(&root, true, &[&format!("HEAD:refs/heads/{branch}")]);
                assert_ne!(output.status, 0);
                assert!(String::from_utf8_lossy(&output.stderr).contains("base: \"default\""));
            }
        }
    }

    #[test]
    fn stacked_receipt_does_not_block_default_documentation_or_clean_merge() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "docs/notes.md", b"notes\n");
        let head = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &head,
            ],
        );
        let docs = push(&root, true, &["HEAD:refs/heads/main"]);
        assert_eq!(docs.status, 0, "{}", String::from_utf8_lossy(&docs.stderr));
        let (temp, root, _) = reviewed_feature();
        publish_upstream(temp.path(), "upstream.txt", b"published\n");
        merge_upstream(&root);
        let head = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/overridden-stacked/{}/{tree}", remote_id(&root)),
                &head,
            ],
        );
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/main"]));
    }

    #[test]
    fn non_commit_remote_refs_do_not_break_published_merges_and_tags_are_protected() {
        let (temp, root, base) = reviewed_feature();
        publish_upstream(temp.path(), "upstream.txt", b"published\n");
        let blob = git(&root, &["rev-parse", "HEAD:tracked.txt"]);
        git(
            &root,
            &["update-ref", "refs/remotes/origin/stray-blob", &blob],
        );
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        git(&root, &["reset", "-q", "--hard", &base]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &["update-ref", "-d", &format!("refs/mj/reviewed/{tree}")],
        );
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &base,
            ],
        );
        let tag = push(&root, true, &["HEAD:refs/tags/v1"]);
        assert_ne!(tag.status, 0);
        assert!(String::from_utf8_lossy(&tag.stderr).contains("base: \"default\""));
    }

    #[test]
    fn chained_published_feature_and_default_merges_require_a_feature_destination() {
        let (temp, root, _) = reviewed_feature();
        let other = temp.path().join("other");
        let origin = temp.path().join("origin.git");
        git(
            temp.path(),
            &[
                "clone",
                "-q",
                origin.to_str().unwrap(),
                other.to_str().unwrap(),
            ],
        );
        git(&other, &["config", "user.name", "Test"]);
        git(&other, &["config", "user.email", "test@example.test"]);
        git(&other, &["checkout", "-qb", "prerequisite"]);
        commit_file(&other, "prerequisite", b"upstream feature\n");
        git(&other, &["push", "-q", "origin", "prerequisite"]);
        git(&root, &["fetch", "-q", "origin"]);
        let a2 = git(&root, &["rev-parse", "origin/prerequisite"]);
        let tree = git(&root, &["rev-parse", "origin/prerequisite^{tree}"]);
        record_reviewed_tree(&SystemGit, &root, &tree, &a2).unwrap();
        git(&root, &["merge", "-q", "--no-edit", "origin/prerequisite"]);
        git(&other, &["checkout", "-q", "main"]);
        commit_file(&other, "default", b"default advance\n");
        git(&other, &["push", "-q", "origin", "main"]);
        git(&root, &["fetch", "-q", "origin"]);
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/main"]));
        let published = push(&root, true, &["HEAD:refs/heads/second-feature"]);
        assert_eq!(published.status, 0);
        assert!(String::from_utf8_lossy(&published.stderr).contains("already published on origin"));
    }

    #[test]
    fn stacked_receipt_allows_documentation_and_successor_merge_only_on_feature() {
        let (temp, root, base) = reviewed_feature();
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        git(
            &root,
            &["update-ref", "-d", &format!("refs/mj/reviewed/{tree}")],
        );
        git(
            &root,
            &[
                "update-ref",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
                &base,
            ],
        );
        commit_file(&root, "docs/notes.md", b"notes\n");
        assert_eq!(
            push(&root, true, &["HEAD:refs/heads/docs-feature"]).status,
            0
        );
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/main"]));
        git(&root, &["reset", "-q", "--hard", &base]);
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        git(
            &root,
            &[
                "update-ref",
                "-d",
                &format!("refs/mj/reviewed-stacked/{}/{tree}", remote_id(&root)),
            ],
        );
        publish_upstream(temp.path(), "upstream.txt", b"published\n");
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/main"]));
    }

    #[test]
    fn clean_published_feature_merge_is_not_a_default_branch_exemption() {
        let (temp, root, _) = reviewed_feature();
        let other = temp.path().join("other");
        let origin = temp.path().join("origin.git");
        git(
            temp.path(),
            &[
                "clone",
                "-q",
                origin.to_str().unwrap(),
                other.to_str().unwrap(),
            ],
        );
        git(&other, &["config", "user.name", "Test"]);
        git(&other, &["config", "user.email", "test@example.test"]);
        commit_file(
            &other,
            "prerequisite.txt",
            b"published
",
        );
        git(
            &other,
            &["push", "-q", "origin", "HEAD:refs/heads/prerequisite"],
        );
        git(&root, &["fetch", "-q", "origin"]);
        git(&root, &["merge", "-q", "--no-edit", "origin/prerequisite"]);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/main"]));
    }

    #[test]
    fn hook_exempts_documentation_after_published_or_reviewed_work() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        fs::create_dir(root.join("docs")).unwrap();
        for path in [
            "README.md",
            "docs/notes with\na newline.rst",
            "LICENSE",
            ".agents/docs/context.md",
            ".agents/plans/feature.md",
        ] {
            commit_file(&root, path, b"Plain documentation\n");
        }
        assert_eq!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
        commit_file(&root, "docs/guide.adoc", b"More documentation\n");
        git(&root, &["mv", "docs/guide.adoc", "docs/renamed.markdown"]);
        git(&root, &["rm", "docs/notes with\na newline.rst"]);
        git(&root, &["commit", "-qm", "rename and delete documentation"]);
        assert_eq!(push(&root, true, &["HEAD:refs/heads/docs"]).status, 0);
        // The code has been reviewed but has never been published.
        commit(&root, "reviewed code");
        reviewed(&root);
        commit_file(&root, "README.md", b"Updated documentation\n");
        assert_eq!(
            push(&root, true, &["HEAD:refs/heads/reviewed-docs"]).status,
            0
        );
        assert_eq!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
        // Documentation exemptions must not manufacture review approval refs.
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        assert!(!git(&root, &["for-each-ref", "refs/mj/reviewed/"]).contains(&tree));
    }

    #[test]
    fn hook_exempts_documentation_roots_but_not_replacing_code_with_them() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        git(&root, &["checkout", "--orphan", "documentation"]);
        git(&root, &["rm", "-rf", "."]);
        commit_file(
            &root,
            "README.md",
            b"An independent documentation history\n",
        );
        let empty_tree = git(&root, &["hash-object", "-t", "tree", "/dev/null"]);
        let (prefix, suffix) = empty_tree.split_at(2);
        let empty_object = root.join(".git/objects").join(prefix).join(suffix);
        assert!(
            !empty_object.exists(),
            "the fixture has no stored empty tree"
        );
        assert_eq!(push(&root, true, &["HEAD:refs/heads/docs"]).status, 0);
        assert!(
            !empty_object.exists(),
            "the hook need not store the empty tree"
        );
        // Another published branch is no license to delete the destination's code.
        assert_ne!(push(&root, true, &["+HEAD:refs/heads/main"]).status, 0);
    }

    #[test]
    fn hook_documentation_exemption_cannot_revert_published_code_to_a_reviewed_ancestor() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        reviewed(&root);
        let reviewed = git(&root, &["rev-parse", "HEAD"]);
        commit(&root, "newer published code");
        assert_eq!(push(&root, false, &["HEAD:refs/heads/main"]).status, 0);
        git(&root, &["reset", "--hard", &reviewed]);
        commit_file(
            &root,
            "README.md",
            b"Documentation after the older reviewed code\n",
        );
        assert_ne!(push(&root, true, &["+HEAD:refs/heads/main"]).status, 0);
    }

    #[test]
    fn hook_documentation_exemption_includes_ignored_submodule_updates() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let first = git(&root, &["rev-parse", "HEAD"]);
        commit_file(
            &root,
            ".gitmodules",
            b"[submodule \"vendor\"]\n\tpath = vendor\n\turl = /unused\n",
        );
        git(
            &root,
            &[
                "update-index",
                "--add",
                "--cacheinfo",
                "160000",
                &first,
                "vendor",
            ],
        );
        git(&root, &["commit", "-qm", "add a submodule"]);
        let second = git(&root, &["rev-parse", "HEAD"]);
        assert_eq!(push(&root, false, &["HEAD:refs/heads/main"]).status, 0);
        git(
            &root,
            &["update-index", "--cacheinfo", "160000", &second, "vendor"],
        );
        git(&root, &["commit", "-qm", "update the dependency code"]);
        commit_file(
            &root,
            "README.md",
            b"Documentation beside a submodule update\n",
        );
        for setting in ["diff.ignoreSubmodules", "submodule.vendor.ignore"] {
            git(&root, &["config", setting, "all"]);
            assert_ne!(
                push(&root, true, &["HEAD:refs/heads/main"]).status,
                0,
                "{setting}"
            );
            assert_ne!(
                push(&root, true, &["HEAD:refs/heads/new"]).status,
                0,
                "{setting}"
            );
            git(&root, &["config", "--unset", setting]);
        }
    }

    #[test]
    fn hook_documentation_exemption_keeps_code_and_non_plain_files_gated() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let base = git(&root, &["rev-parse", "HEAD"]);
        for path in [
            "main.rs",
            "Cargo.toml",
            "Cargo.lock",
            "build.sh",
            "page.mdx",
            "requirements.txt",
            "code\nwith a newline.rs",
            "AGENTS.md",
            ".agents/PLANS.md",
            "nested/CLAUDE.md",
            "assets/skills/mj/SKILL.md",
            ".github/instructions/code.instructions.md",
            ".claude/rules/conventions.md",
            "assets/instructions/review_rubric.md",
            "src/guardian/policy.md",
            "README/build.sh",
            "LICENSE/main.rs",
            "nested.md/main.rs",
        ] {
            commit_file(&root, path, b"Needs review\n");
            commit_file(&root, "README.md", b"Documentation on top of code\n");
            assert_ne!(
                push(&root, true, &["HEAD:refs/heads/main"]).status,
                0,
                "{path}"
            );
            assert_ne!(
                push(&root, true, &["HEAD:refs/heads/new"]).status,
                0,
                "{path}"
            );
            git(&root, &["reset", "--hard", &base]);
        }
        commit_file(&root, "docs/binary.md", b"binary\0data\n");
        assert_ne!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
        git(&root, &["reset", "--hard", &base]);
        commit_file(&root, "docs/executable.md", b"#!/bin/sh\nexit 0\n");
        git(&root, &["update-index", "--chmod=+x", "docs/executable.md"]);
        git(&root, &["commit", "-qm", "make documentation executable"]);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
        git(&root, &["reset", "--hard", &base]);
        fs::create_dir_all(root.join("docs")).unwrap();
        std::os::unix::fs::symlink("../tracked.txt", root.join("docs/link.md")).unwrap();
        git(&root, &["add", "docs/link.md"]);
        git(&root, &["commit", "-qm", "add a symbolic link"]);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
        git(&root, &["reset", "--hard", &base]);
        git(&root, &["mv", "tracked.txt", "renamed.md"]);
        git(&root, &["commit", "-qm", "rename code as documentation"]);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
    }

    #[test]
    fn hook_documentation_exemption_does_not_use_fetch_history_for_another_push_url() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let destination = temp.path().join("different-origin.git");
        git(
            temp.path(),
            &["init", "--bare", "-q", destination.to_str().unwrap()],
        );
        git(
            &root,
            &[
                "remote",
                "set-url",
                "--push",
                "origin",
                destination.to_str().unwrap(),
            ],
        );
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(
            &root,
            "README.md",
            b"Documentation after code from another repository\n",
        );
        assert_ne!(push(&root, true, &["HEAD:refs/heads/docs"]).status, 0);
    }

    #[test]
    fn hook_documentation_exemption_checks_all_refs_and_preserves_user_hooks() {
        let temp = repository();
        let root = temp.path().join("checkout");
        fs::write(
            root.join(".git/hooks/pre-push"),
            "#!/bin/sh\ncat > hook-input\nexit 23\n",
        )
        .unwrap();
        fs::set_permissions(
            root.join(".git/hooks/pre-push"),
            fs::Permissions::from_mode(0o755),
        )
        .unwrap();
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "README.md", b"Documentation\n");
        // An exempt push still runs the user's hook and obeys its refusal.
        assert_ne!(push(&root, true, &["HEAD:refs/heads/docs"]).status, 0);
        assert!(root.join("hook-input").exists());
        fs::remove_file(root.join("hook-input")).unwrap();
        let docs = git(&root, &["rev-parse", "HEAD"]);
        commit(&root, "unreviewed code");
        assert_ne!(
            push(
                &root,
                true,
                &[&format!("{docs}:refs/heads/docs"), "HEAD:refs/heads/code"]
            )
            .status,
            0
        );
        assert!(!root.join("hook-input").exists());
    }

    #[test]
    fn hook_gates_pushes_by_tree_allows_deletion_and_is_idempotent() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::Installed
        );
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::Rewritten
        );
        assert!(!root.join(".git/hooks/pre-push.before-mj").exists());
        commit(&root, "unreviewed");
        let rejected = push(&root, true, &["HEAD:refs/heads/feature"]);
        assert_ne!(rejected.status, 0);
        let stderr = String::from_utf8_lossy(&rejected.stderr);
        assert!(stderr.contains("mj: HEAD (tree "), "{stderr}");
        assert!(stderr.contains("has not been reviewed."), "{stderr}");
        assert!(stderr.contains(&format!("call the mj-review request_review tool for the worktree \"{}\", wait for the verdict message, then push again.", root.display())), "{stderr}");
        reviewed(&root);
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        commit(&root, "gate off");
        assert_eq!(push(&root, false, &["HEAD:refs/heads/feature"]).status, 0);
        assert_eq!(push(&root, true, &[":refs/heads/feature"]).status, 0);
    }

    // An overridden tree may be pushed, and a hook written before overridden
    // refs existed is replaced when the hook is installed again.
    #[test]
    fn hook_accepts_an_overridden_tree_and_a_reinstall_replaces_the_old_script() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let hook = root.join(".git/hooks/pre-push");
        let old = SCRIPT
            .replace(
                "  git show-ref --verify --quiet \"refs/mj/overridden/$1\" && return 0\n",
                "",
            )
            .replace("refs/mj/reviewed/ refs/mj/overridden/", "refs/mj/reviewed/");
        assert_ne!(old, SCRIPT);
        fs::write(&hook, &old).unwrap();
        let head = commit(&root, "overridden");
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_overridden_tree(&SystemGit, &root, &tree, &head).unwrap();
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::Rewritten
        );
        assert_eq!(fs::read_to_string(&hook).unwrap(), SCRIPT);
        assert!(!root.join(".git/hooks/pre-push.before-mj").exists());
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
    }

    #[test]
    fn preserved_hook_gets_arguments_stdin_and_controls_exit_status() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        let hooks = root.join(".git/hooks");
        fs::write(
            hooks.join("pre-push"),
            "#!/bin/sh\nprintf '%s\\n' \"$@\" > hook-arguments\ncat > hook-input\nexit 23\n",
        )
        .unwrap();
        fs::set_permissions(hooks.join("pre-push"), fs::Permissions::from_mode(0o755)).unwrap();
        install_pre_push_hook(&SystemGit, &root).unwrap();
        install_pre_push_hook(&SystemGit, &root).unwrap();
        assert!(hooks.join("pre-push.before-mj").exists());
        let head = commit(&root, "later");
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        assert!(!root.join("hook-input").exists());
        reviewed(&root);
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        assert!(
            fs::read_to_string(root.join("hook-input"))
                .unwrap()
                .starts_with(&format!("HEAD {head} refs/heads/feature "))
        );
        assert!(
            fs::read_to_string(root.join("hook-arguments"))
                .unwrap()
                .starts_with("origin\n")
        );
        fs::remove_file(root.join("hook-input")).unwrap();
        assert_ne!(push(&root, false, &["HEAD:refs/heads/feature"]).status, 0);
        assert!(root.join("hook-input").exists());
        // Git collapses hook failures to status 1. Call the script directly
        // as well to check that it preserves the chained hook's exact status.
        let input = "ref line\n".repeat(20_000);
        let temporary = root.join("hook-temporary");
        fs::create_dir(&temporary).unwrap();
        let output = mj_core::subprocess::run_with_input(
            std::process::Command::new(hooks.join("pre-push"))
                .current_dir(&root)
                .env("MJ_REVIEW_GATE", "0")
                .env("TMPDIR", &temporary),
            input.as_bytes(),
        );
        assert_eq!(output.unwrap().status.code(), Some(23));
        assert_eq!(fs::read_to_string(root.join("hook-input")).unwrap(), input);
        assert_eq!(fs::read_dir(temporary).unwrap().count(), 0);
    }

    #[test]
    fn configured_hooks_path_and_linked_worktree_use_git_hook_locations() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        let external = temp.path().join("custom hooks");
        git(
            &root,
            &["config", "core.hooksPath", external.to_str().unwrap()],
        );
        install_pre_push_hook(&SystemGit, &root).unwrap();
        assert!(external.join("pre-push").exists());
        commit(&root, "later");
        assert_ne!(push(&root, true, &["HEAD:refs/heads/custom"]).status, 0);
        git(&root, &["config", "--unset", "core.hooksPath"]);
        let linked = temp.path().join("linked");
        git(
            &root,
            &["worktree", "add", "-qb", "linked", linked.to_str().unwrap()],
        );
        assert!(linked.join(".git").is_file());
        install_pre_push_hook(&SystemGit, &linked).unwrap();
        assert!(root.join(".git/hooks/pre-push").exists());
        assert_ne!(push(&linked, true, &["HEAD:refs/heads/linked"]).status, 0);
        reviewed(&linked);
        assert_eq!(push(&linked, true, &["HEAD:refs/heads/linked"]).status, 0);
    }

    // Hard-won: before-push review: installing into tracked Husky hooks dirtied every review capture.
    #[test]
    fn tracked_worktree_hooks_are_refused_without_file_changes() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        let hooks = root.join(".husky");
        fs::create_dir(&hooks).unwrap();
        fs::write(hooks.join("pre-push"), "#!/bin/sh\nexit 0\n").unwrap();
        git(&root, &["add", ".husky/pre-push"]);
        git(&root, &["commit", "-qm", "tracked Husky hook"]);
        git(&root, &["config", "core.hooksPath", ".husky"]);
        let before = fs::read(hooks.join("pre-push")).unwrap();
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::RefusedWorkTreeHooksDirectory(hooks.clone())
        );
        assert_eq!(fs::read(hooks.join("pre-push")).unwrap(), before);
        assert_eq!(fs::read_dir(&hooks).unwrap().count(), 1);
        assert!(git(&root, &["status", "--porcelain", "--untracked-files=all"]).is_empty());
        let head = git(&root, &["rev-parse", "HEAD"]);
        super::super::capture::capture_pushable_commits(&SystemGit, &root, &head).unwrap();
        let alias = temp.path().join("linked-hooks");
        std::os::unix::fs::symlink(&hooks, &alias).unwrap();
        git(
            &root,
            &["config", "core.hooksPath", alias.to_str().unwrap()],
        );
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::RefusedWorkTreeHooksDirectory(hooks)
        );
        // Refuse untracked pollution before even creating the directory.
        git(&root, &["config", "core.hooksPath", ".untracked-hooks"]);
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::RefusedWorkTreeHooksDirectory(root.join(".untracked-hooks"))
        );
        assert!(!root.join(".untracked-hooks").exists());
    }

    #[test]
    fn ignored_worktree_hooks_install_without_dirtying_the_checkout() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        let hooks = root.join(".husky/_");
        fs::create_dir_all(&hooks).unwrap();
        fs::write(hooks.join(".gitignore"), "*\n").unwrap();
        git(&root, &["config", "core.hooksPath", ".husky/_"]);
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::Installed
        );
        assert!(hooks.join("pre-push").exists());
        assert!(git(&root, &["status", "--porcelain", "--untracked-files=all"]).is_empty());
        commit(&root, "unreviewed");
        assert_ne!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        reviewed(&root);
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
    }

    #[test]
    fn interrupted_backup_of_the_same_file_can_finish() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        let hooks = root.join(".git/hooks");
        fs::write(hooks.join("pre-push"), "user hook").unwrap();
        fs::hard_link(hooks.join("pre-push"), hooks.join("pre-push.before-mj")).unwrap();
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::Installed
        );
        assert_eq!(
            fs::read_to_string(hooks.join("pre-push.before-mj")).unwrap(),
            "user hook"
        );
    }

    #[test]
    fn taken_backup_refuses_without_changing_either_hook() {
        let temp = repository();
        let root = temp.path().join("checkout").canonicalize().unwrap();
        let hooks = root.join(".git/hooks");
        fs::write(hooks.join("pre-push"), "user hook").unwrap();
        fs::write(hooks.join("pre-push.before-mj"), "earlier hook").unwrap();
        assert_eq!(
            install_pre_push_hook(&SystemGit, &root).unwrap(),
            HookInstall::RefusedExistingBackup(hooks.join("pre-push.before-mj"))
        );
        assert_eq!(
            fs::read_to_string(hooks.join("pre-push")).unwrap(),
            "user hook"
        );
        assert_eq!(
            fs::read_to_string(hooks.join("pre-push.before-mj")).unwrap(),
            "earlier hook"
        );
    }

    /// Another clone publishes a commit to `origin/main`; the checkout fetches it.
    fn publish_upstream(temp: &Path, path: &str, contents: &[u8]) -> String {
        let root = temp.join("checkout");
        let other = temp.join("other");
        if other.exists() {
            git(&other, &["pull", "-q", "--ff-only", "origin", "main"]);
        } else {
            let origin = temp.join("origin.git");
            git(
                temp,
                &[
                    "clone",
                    "-q",
                    origin.to_str().unwrap(),
                    other.to_str().unwrap(),
                ],
            );
            git(&other, &["config", "user.name", "Upstream Test"]);
            git(&other, &["config", "user.email", "upstream@example.test"]);
        }
        commit_file(&other, path, contents);
        git(&other, &["push", "-q", "origin", "HEAD:main"]);
        git(&root, &["fetch", "-q", "origin"]);
        git(&other, &["rev-parse", "HEAD"])
    }

    fn merge_upstream(root: &Path) -> String {
        git(root, &["merge", "-q", "--no-edit", "origin/main"]);
        git(root, &["rev-parse", "HEAD"])
    }

    /// A reviewed feature commit on the local branch, with the hook installed.
    fn reviewed_feature() -> (tempfile::TempDir, PathBuf, String) {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "feature.txt", b"reviewed feature\n");
        commit_file(&root, "tracked.txt", b"local\n");
        reviewed(&root);
        let head = git(&root, &["rev-parse", "HEAD"]);
        (temp, root, head)
    }

    fn rejected_as_unreviewed(output: &GitOutput) {
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert_ne!(output.status, 0, "{stderr}");
        assert!(stderr.contains("has not been reviewed."), "{stderr}");
    }

    fn accepted_as_a_clean_merge(output: &GitOutput) {
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert_eq!(output.status, 0, "{stderr}");
        assert!(
            stderr.contains("cleanly merges reviewed or overridden work with upstream history"),
            "{stderr}"
        );
    }

    #[test]
    fn hook_exempts_clean_merges_of_reviewed_work_with_upstream_history() {
        let (temp, root, _) = reviewed_feature();
        publish_upstream(temp.path(), "upstream.txt", b"first\n");
        let first = merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        // The merge has no review of its own, yet a second upstream commit
        // still merges onto it by the same reviewed point.
        assert!(!git(&root, &["for-each-ref", "refs/mj/reviewed/"]).contains(&first));
        publish_upstream(temp.path(), "upstream.txt", b"second\n");
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        // The destination's own tip may be the merged upstream parent.
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/main"]));
    }

    #[test]
    fn hook_clean_merge_exemption_checks_every_ref_and_runs_the_preserved_hook() {
        let temp = repository();
        let root = temp.path().join("checkout");
        let hooks = root.join(".git/hooks");
        fs::write(
            hooks.join("pre-push"),
            "#!/bin/sh\nprintf '%s\\n' \"$@\" > hook-arguments\ncat > hook-input\nexit 0\n",
        )
        .unwrap();
        fs::set_permissions(hooks.join("pre-push"), fs::Permissions::from_mode(0o755)).unwrap();
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "feature.txt", b"reviewed feature\n");
        reviewed(&root);
        // The branch already exists on the remote when the merge arrives.
        assert_eq!(push(&root, true, &["HEAD:refs/heads/feature"]).status, 0);
        publish_upstream(temp.path(), "upstream.txt", b"upstream\n");
        let merge = merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        assert!(
            fs::read_to_string(root.join("hook-input"))
                .unwrap()
                .starts_with(&format!("HEAD {merge} refs/heads/feature "))
        );
        assert_eq!(
            fs::read_to_string(root.join("hook-arguments"))
                .unwrap()
                .lines()
                .next(),
            Some("origin")
        );
        // An exempt ref does not exempt an unreviewed sibling in the same push.
        fs::remove_file(root.join("hook-input")).unwrap();
        git(&root, &["checkout", "-q", "-b", "side", "HEAD~"]);
        commit_file(&root, "side.txt", b"unreviewed\n");
        let side = git(&root, &["rev-parse", "HEAD"]);
        let output = push(
            &root,
            true,
            &[
                &format!("{merge}:refs/heads/merged"),
                &format!("{side}:refs/heads/side"),
            ],
        );
        rejected_as_unreviewed(&output);
        assert!(!root.join("hook-input").exists());
    }

    #[test]
    fn hook_clean_merge_exemption_refuses_resolutions_and_extra_edits() {
        let (temp, root, base) = reviewed_feature();
        publish_upstream(temp.path(), "upstream.txt", b"upstream\n");
        for edit in ["an extra file", "a mode change"] {
            git(
                &root,
                &["merge", "-q", "--no-commit", "--no-ff", "origin/main"],
            );
            if edit == "an extra file" {
                fs::write(root.join("extra.txt"), "extra\n").unwrap();
                git(&root, &["add", "extra.txt"]);
            } else {
                git(&root, &["update-index", "--chmod=+x", "feature.txt"]);
            }
            git(&root, &["commit", "-qm", "merge with another change"]);
            rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
            git(&root, &["reset", "-q", "--hard", &base]);
        }
        // A conflict resolved by hand is new work.
        publish_upstream(temp.path(), "tracked.txt", b"upstream\n");
        let conflicted = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["merge", "-q", "--no-edit", "origin/main"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_ne!(conflicted.status, 0);
        fs::write(root.join("tracked.txt"), "resolved\n").unwrap();
        git(&root, &["add", "tracked.txt"]);
        git(&root, &["commit", "-qm", "resolve the conflict"]);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
    }

    #[test]
    fn hook_clean_merge_exemption_allows_overridden_work_without_set_baseline() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "feature.txt", b"overridden feature\n");
        commit_file(&root, "tracked.txt", b"local\n");
        let head = git(&root, &["rev-parse", "HEAD"]);
        let tree = git(&root, &["rev-parse", "HEAD^{tree}"]);
        record_overridden_tree(&SystemGit, &root, &tree, &head).unwrap();
        publish_upstream(temp.path(), "upstream.txt", b"upstream\n");
        merge_upstream(&root);
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));

        // An extra edit on the overridden merge is still new work.
        git(&root, &["reset", "-q", "--hard", &head]);
        git(
            &root,
            &["merge", "-q", "--no-commit", "--no-ff", "origin/main"],
        );
        fs::write(root.join("extra.txt"), "extra\n").unwrap();
        git(&root, &["add", "extra.txt"]);
        git(&root, &["commit", "-qm", "merge with another change"]);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/extra"]));

        // Two incomparable reviewed and overridden points do not choose a base.
        git(&root, &["reset", "-q", "--hard", &head]);
        let branch = git(&root, &["rev-parse", "--abbrev-ref", "HEAD"]);
        let first = git(&root, &["rev-list", "--max-parents=0", "HEAD"]);
        git(&root, &["checkout", "-q", "-b", "right", &first]);
        commit_file(&root, "right.txt", b"reviewed right\n");
        reviewed(&root);
        git(&root, &["checkout", "-q", &branch]);
        git(&root, &["merge", "-q", "--no-edit", "right"]);
        publish_upstream(temp.path(), "later.txt", b"later\n");
        merge_upstream(&root);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/ambiguous"]));

        // A conflict resolved by hand is still new work.
        git(&root, &["reset", "-q", "--hard", &head]);
        publish_upstream(temp.path(), "tracked.txt", b"upstream side\n");
        let conflicted = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["merge", "-q", "--no-edit", "origin/main"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_ne!(conflicted.status, 0);
        fs::write(root.join("tracked.txt"), "resolved\n").unwrap();
        git(&root, &["add", "tracked.txt"]);
        git(&root, &["commit", "-qm", "resolve the conflict"]);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/resolved"]));
    }

    #[test]
    fn hook_clean_merge_exemption_refuses_unproven_parents_and_destinations() {
        let (temp, root, base) = reviewed_feature();
        let branch = git(&root, &["rev-parse", "--abbrev-ref", "HEAD"]);
        publish_upstream(temp.path(), "upstream.txt", b"first\n");
        // Unreviewed work between the reviewed point and the merge.
        commit_file(&root, "unreviewed.txt", b"unreviewed\n");
        merge_upstream(&root);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
        git(&root, &["reset", "-q", "--hard", &base]);
        // A local branch from before the reviewed work is not upstream history.
        let first = git(&root, &["rev-list", "--max-parents=0", "HEAD"]);
        git(&root, &["checkout", "-q", "-b", "side", &first]);
        commit_file(&root, "side.txt", b"unreviewed\n");
        git(&root, &["checkout", "-q", &branch]);
        git(&root, &["merge", "-q", "--no-edit", "side"]);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
        git(&root, &["reset", "-q", "--hard", &base]);
        // Three parents are not an ordinary merge, even with the right tree.
        let tree = git(&root, &["merge-tree", "--write-tree", &base, "origin/main"]);
        let octopus = git(
            &root,
            &[
                "commit-tree",
                &tree,
                "-p",
                &base,
                "-p",
                "origin/main",
                "-p",
                &first,
                "-m",
                "octopus",
            ],
        );
        git(&root, &["reset", "-q", "--hard", &octopus]);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
        git(&root, &["reset", "-q", "--hard", &base]);
        // Fetch history says nothing about a different push destination.
        let elsewhere = temp.path().join("elsewhere.git");
        git(
            temp.path(),
            &["init", "--bare", "-q", elsewhere.to_str().unwrap()],
        );
        git(
            &root,
            &[
                "remote",
                "set-url",
                "--push",
                "origin",
                elsewhere.to_str().unwrap(),
            ],
        );
        merge_upstream(&root);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
        git(&root, &["config", "--unset", "remote.origin.pushurl"]);
        // The merge is fine, but force-pushing it would discard newer upstream work.
        accepted_as_a_clean_merge(&push(&root, true, &["HEAD:refs/heads/feature"]));
        publish_upstream(temp.path(), "upstream.txt", b"second\n");
        rejected_as_unreviewed(&push(&root, true, &["+HEAD:refs/heads/main"]));
    }

    #[test]
    fn hook_clean_merge_exemption_refuses_reverts_of_merged_work_and_ambiguous_baselines() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        let branch = git(&root, &["rev-parse", "--abbrev-ref", "HEAD"]);
        // Reviewed work is published, then upstream builds on it and the local
        // branch reverts that build before merging newer upstream history.
        commit_file(&root, "feature.txt", b"reviewed feature\n");
        reviewed(&root);
        assert_eq!(push(&root, true, &["HEAD:refs/heads/main"]).status, 0);
        publish_upstream(temp.path(), "published.txt", b"published\n");
        git(&root, &["merge", "-q", "--ff-only", "origin/main"]);
        git(&root, &["rm", "-q", "published.txt"]);
        git(&root, &["commit", "-qm", "revert the published commit"]);
        publish_upstream(temp.path(), "upstream.txt", b"newer\n");
        merge_upstream(&root);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
        // Two incomparable reviewed points do not choose a baseline.
        git(&root, &["checkout", "-q", "-b", "left", &branch]);
        commit_file(&root, "left.txt", b"reviewed left\n");
        reviewed(&root);
        git(&root, &["checkout", "-q", "-b", "right", &branch]);
        // Upstream will publish the same change, so this point alone adds nothing.
        commit_file(&root, "upstream.txt", b"newest\n");
        reviewed(&root);
        git(&root, &["checkout", "-q", "left"]);
        git(&root, &["merge", "-q", "--no-edit", "right"]);
        publish_upstream(temp.path(), "upstream.txt", b"newest\n");
        merge_upstream(&root);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/ambiguous"]));
    }

    #[test]
    fn hook_clean_merge_exemption_refuses_unreviewed_work_resolved_to_the_upstream_side() {
        let temp = repository();
        let root = temp.path().join("checkout");
        install_pre_push_hook(&SystemGit, &root).unwrap();
        commit_file(&root, "feature.txt", b"reviewed feature\n");
        reviewed(&root);
        let reviewed_commit = git(&root, &["rev-parse", "HEAD"]);
        // Unreviewed work edits a line that upstream also edits; the merge
        // takes upstream's side, so its tree equals Git's merge of the
        // reviewed point with upstream.
        commit_file(&root, "tracked.txt", b"unreviewed\n");
        let upstream = publish_upstream(temp.path(), "tracked.txt", b"upstream\n");
        let clean = git(
            &root,
            &["merge-tree", "--write-tree", &reviewed_commit, &upstream],
        );
        let conflicted = SystemGit
            .run(
                &root,
                &GitCommand {
                    arguments: ["merge", "-q", "--no-edit", "origin/main"]
                        .map(Into::into)
                        .to_vec(),
                    stdin: Vec::new(),
                    env: Vec::new(),
                },
            )
            .unwrap();
        assert_ne!(conflicted.status, 0);
        git(&root, &["checkout", "--theirs", "tracked.txt"]);
        git(&root, &["add", "tracked.txt"]);
        git(&root, &["commit", "-qm", "take upstream's side"]);
        assert_eq!(git(&root, &["rev-parse", "HEAD^{tree}"]), clean);
        rejected_as_unreviewed(&push(&root, true, &["HEAD:refs/heads/feature"]));
    }
}
