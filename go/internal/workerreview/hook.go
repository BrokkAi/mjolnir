// Port of mj-worker-review/src/hook.rs.
//
// Repository-local pre-push review gate.

package workerreview

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// marker is the line that identifies Mjolnir's gate in a pre-push hook.
const marker = "# mj-review-gate"

// script is the pre-push hook Mjolnir installs.
const script = `#!/bin/sh
# mj-review-gate
hooks_dir=$(dirname "$0")
tmp=$(mktemp "${TMPDIR:-/tmp}/mj-review-gate.XXXXXXXXXX") || exit 1
trap 'rm -f "$tmp" "$tmp.bases" "$tmp.diff"' 0
trap 'exit 1' HUP INT TERM
cat > "$tmp" || exit 1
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
  case "$2" in
    *[!0]*)
      documentation_only "$2" "$1" && return 0
      # A reviewed comparison point must cover the destination's existing history.
      git for-each-ref --merged="$1" --contains="$2" --format='%(objectname)' \
        refs/mj/reviewed/ refs/mj/overridden/ > "$tmp.bases" || return 1
      ;;
    *)
      # A new branch can build on published history or a reviewed ancestor.
      git for-each-ref --merged="$1" --format='%(objectname)' \
        refs/mj/reviewed/ refs/mj/overridden/ > "$tmp.bases" || return 1
      # Fetch history describes the push destination only when their URLs agree.
      if fetch_url=$(git remote get-url "$3" 2>/dev/null) && [ "$fetch_url" = "$4" ]; then
        git for-each-ref --merged="$1" --format='%(objectname)' \
          "refs/remotes/$3/" >> "$tmp.bases" || return 1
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
  for cm_candidate in "refs/remotes/$1/HEAD" "refs/remotes/$1/main" "refs/remotes/$1/master"; do
    git rev-parse --verify --quiet "$cm_candidate^{commit}" 2>/dev/null && return 0
  done
  return 1
}
# Accept a two-parent merge whose whole tree is exactly what Git makes by merging
# one reviewed point with upstream history: no resolution or extra edit is present.
# Arguments: pushed object, its tree, destination tip, remote name, remote URL.
# The cm_ names keep the caller's loop variables intact. Anything unproven fails.
clean_upstream_merge_push() {
  cm_local_sha=$1
  cm_tree=$2
  cm_remote_sha=$3
  cm_remote_name=$4
  cm_remote_url=$5
  cm_remote_commit=
  cm_local_commit=$(git rev-parse --verify --quiet "$cm_local_sha^{commit}" 2>/dev/null) || return 1
  cm_parents=$(git rev-list --parents -n 1 "$cm_local_commit" 2>/dev/null) || return 1
  # shellcheck disable=SC2086
  set -- $cm_parents
  [ "$#" -eq 3 ] || return 1
  cm_parent1=$2
  cm_parent2=$3
  # An update must keep the destination's history.
  case "$cm_remote_sha" in
    *[!0]*)
      cm_remote_commit=$(git rev-parse --verify --quiet "$cm_remote_sha^{commit}" 2>/dev/null) || return 1
      git merge-base --is-ancestor "$cm_remote_commit" "$cm_local_commit" 2>/dev/null || return 1
      ;;
  esac
  # The second parent must already be published: the destination's tip, or
  # history in the default branch last fetched from the same URL.
  if [ -n "$cm_remote_commit" ] && [ "$cm_parent2" = "$cm_remote_commit" ]; then
    :
  elif cm_fetch_url=$(git remote get-url -- "$cm_remote_name" 2>/dev/null) && [ "$cm_fetch_url" = "$cm_remote_url" ]; then
    cm_default_ref=$(remote_default_branch "$cm_remote_name") || return 1
    git merge-base --is-ancestor "$cm_parent2" "$cm_default_ref" 2>/dev/null || return 1
  else
    return 1
  fi
  # A reviewed or overridden point must lead into the first parent and not yet
  # be part of upstream history.
  cm_bases=$(git for-each-ref --merged="$cm_parent1" --no-merged="$cm_parent2" \
    --format='%(objectname)' refs/mj/reviewed/ refs/mj/overridden/) || return 1
  [ -n "$cm_bases" ] || return 1
  # shellcheck disable=SC2086
  set -- $cm_bases
  if [ "$#" -gt 1 ]; then
    cm_bases=$(git merge-base --independent "$@") || return 1
    # shellcheck disable=SC2086
    set -- $cm_bases
  fi
  [ "$#" -eq 1 ] || return 1
  cm_reviewed=$1
  # A conflict exits 1: resolutions are new work that needs review.
  cm_merged_tree=$(git merge-tree --write-tree --allow-unrelated-histories --no-messages \
    "$cm_reviewed" "$cm_parent2" 2>/dev/null) || return 1
  [ "$cm_merged_tree" = "$cm_tree" ] || return 1
  # Unreviewed commits between the reviewed point and the first parent must not
  # have needed a conflict resolution that happens to match upstream's side.
  if [ "$cm_parent1" != "$cm_reviewed" ]; then
    cm_actual_tree=$(git merge-tree --write-tree --allow-unrelated-histories --no-messages \
      "$cm_parent1" "$cm_parent2" 2>/dev/null) || return 1
    [ "$cm_actual_tree" = "$cm_tree" ] || return 1
  fi
}
if [ "${MJ_REVIEW_GATE:-}" = "1" ]; then
  while read -r local_ref local_sha remote_ref remote_sha; do
    case "$local_sha" in
      *[!0]*|'') ;;
      *) continue ;;
    esac
    tree=$(git rev-parse --verify "$local_sha^{tree}") || exit 1
    if ! git show-ref --verify --quiet "refs/mj/reviewed/$tree" && ! git show-ref --verify --quiet "refs/mj/overridden/$tree"; then
      if clean_upstream_merge_push "$local_sha" "$tree" "$remote_sha" "$1" "$2"; then
        echo "mj: $local_ref cleanly merges reviewed or overridden work with upstream history; review is not required." >&2
        continue
      fi
      if documentation_only_push "$local_sha" "$remote_sha" "$1" "$2"; then
        echo "mj: $local_ref changes only plain documentation; review is not required." >&2
        continue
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
`

// HookInstall is what installing the gate did. One of
// HookInstallInstalled, HookInstallRewritten,
// HookInstallRefusedExistingBackup, HookInstallRefusedWorkTreeHooksDirectory.
// Variants are comparable values.
//
//sumtype:decl
type HookInstall interface {
	isHookInstall()
}

type HookInstallInstalled struct{}

type HookInstallRewritten struct{}

// HookInstallRefusedExistingBackup: Path is the backup that already holds a
// different hook.
type HookInstallRefusedExistingBackup struct {
	Path string
}

// HookInstallRefusedWorkTreeHooksDirectory: Path is the hooks directory,
// inside the work tree and not ignored.
type HookInstallRefusedWorkTreeHooksDirectory struct {
	Path string
}

func (HookInstallInstalled) isHookInstall()                     {}
func (HookInstallRewritten) isHookInstall()                     {}
func (HookInstallRefusedExistingBackup) isHookInstall()         {}
func (HookInstallRefusedWorkTreeHooksDirectory) isHookInstall() {}

// InstallPrePushHook installs the gate where Git runs hooks, preserving an
// existing user hook.
func InstallPrePushHook(runner checkpoint.GitCommandRunner, root string) (HookInstall, error) {
	configured, err := captureRun(runner, root, []string{"config", "--path", "--get", "core.hooksPath"})
	if err != nil {
		return nil, err
	}
	var directoryOutput []byte
	switch configured.Status {
	case 0:
		directoryOutput = configured.Stdout
	case 1:
		directoryOutput, err = CheckedGit(runner, root, []string{"rev-parse", "--path-format=absolute", "--git-path", "hooks"})
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("read core.hooksPath: %s", captureLossy(configured.Stderr))
	}
	workTree, err := hookGitOutputPath(runner, root, []string{"rev-parse", "--show-toplevel"})
	if err != nil {
		return nil, err
	}
	directoryText, err := captureFromUTF8(directoryOutput)
	if err != nil {
		return nil, err
	}
	directory, err := core.ResolveGitPath(workTree, directoryText)
	if err != nil {
		return nil, err
	}
	if directory, err = canonicalHooksDirectory(directory); err != nil {
		return nil, err
	}
	common, err := hookGitOutputPath(runner, root, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
	if err != nil {
		return nil, err
	}
	hook := filepath.Join(directory, "pre-push")
	if capturePathStartsWith(directory, workTree) && !capturePathStartsWith(directory, common) {
		if !utf8.ValidString(hook) {
			return nil, errors.New("decode the hook path")
		}
		ignored, err := captureRun(runner, root, []string{"check-ignore", "-q", "--", hook})
		if err != nil {
			return nil, err
		}
		switch ignored.Status {
		case 0:
		case 1:
			return HookInstallRefusedWorkTreeHooksDirectory{Path: directory}, nil
		default:
			return nil, fmt.Errorf("check whether the hook is ignored: %s", captureLossy(ignored.Stderr))
		}
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return nil, fmt.Errorf("create %s: %w", directory, err)
	}
	backup := filepath.Join(directory, "pre-push.before-mj")
	var outcome HookInstall
	contents, err := os.ReadFile(hook)
	switch {
	case err == nil && slices.ContainsFunc(bytes.Split(contents, []byte("\n")), func(line []byte) bool {
		return string(line) == marker
	}):
		outcome = HookInstallRewritten{}
	case err == nil:
		// Hard-linking reserves the backup name without overwriting a
		// concurrently created file. Removing the old name completes the move.
		switch linked := os.Link(hook, backup); {
		case linked == nil:
			if err := os.Remove(hook); err != nil {
				return nil, fmt.Errorf("move the previous pre-push hook: %w", err)
			}
		case errors.Is(linked, fs.ErrExist):
			original, err := os.Lstat(hook)
			if err != nil {
				return nil, err
			}
			saved, err := os.Lstat(backup)
			if err != nil {
				return nil, err
			}
			if !os.SameFile(original, saved) {
				return HookInstallRefusedExistingBackup{Path: backup}, nil
			}
			if err := os.Remove(hook); err != nil {
				return nil, fmt.Errorf("complete the previous hook backup: %w", err)
			}
		default:
			return nil, fmt.Errorf("preserve the previous pre-push hook: %w", linked)
		}
		outcome = HookInstallInstalled{}
	case errors.Is(err, fs.ErrNotExist):
		outcome = HookInstallInstalled{}
	default:
		return nil, fmt.Errorf("read the previous pre-push hook: %w", err)
	}
	if err := writeHookScript(directory, hook); err != nil {
		return nil, err
	}
	return outcome, nil
}

// hookGitOutputPath is the one path a Git command prints, in canonical form.
func hookGitOutputPath(runner checkpoint.GitCommandRunner, root string, args []string) (string, error) {
	output, err := CheckedGit(runner, root, args)
	if err != nil {
		return "", err
	}
	text, err := captureFromUTF8(output)
	if err != nil {
		return "", err
	}
	return core.CanonicalGitOutputPath(strings.TrimRight(text, "\n"))
}

// writeHookScript sets the executable mode before the atomic rename makes
// the script visible at hook. The temporary file is removed on every
// failure, as Rust's NamedTempFile is when it is dropped.
func writeHookScript(directory, hook string) error {
	temporary, err := os.CreateTemp(directory, ".tmp")
	if err != nil {
		return err
	}
	persisted := false
	defer func() {
		if !persisted {
			_ = temporary.Close()
			_ = os.Remove(temporary.Name())
		}
	}()
	if _, err := temporary.WriteString(script); err != nil {
		return err
	}
	if err := temporary.Chmod(0o755); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), hook); err != nil {
		return fmt.Errorf("install the pre-push review gate: %w", err)
	}
	persisted = true
	return nil
}

// canonicalHooksDirectory resolves existing symlink ancestors without
// creating an untracked directory.
func canonicalHooksDirectory(directory string) (string, error) {
	ancestor := filepath.Clean(directory)
	var missing []string
	for {
		resolved, err := core.Canonicalize(ancestor)
		if err == nil {
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return resolved, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve the hooks directory: %w", err)
		}
		// Rust's Path::file_name and Path::parent: neither exists for a
		// root, and a final `..` has no file name.
		parent, name := filepath.Dir(ancestor), filepath.Base(ancestor)
		if parent == ancestor || name == ".." {
			return "", errors.New("locate the hooks directory")
		}
		missing = append(missing, name)
		ancestor = parent
	}
}
