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
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// marker is the line that identifies Mjolnir's gate in a pre-push hook.
const marker = "# mj-review-gate"

// script is the pre-push hook Mjolnir installs.
const script = `#!/bin/sh
# mj-review-gate
# The worker uses the same Git setting for its review-ref operations.
git() { command git -c ` + checkpoint.HostGitLongPathsConfig + ` "$@"; }
hooks_dir=$(dirname "$0")
tmp=$(mktemp "${TMPDIR:-/tmp}/mj-review-gate.XXXXXXXXXX") || exit 1
trap 'rm -f "$tmp" "$tmp.bases" "$tmp.diff" "$tmp.heads" "$tmp.held" "$tmp.remotes" "$tmp.specs"' 0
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
# The master parser remains authoritative. Only Git for Windows may widen
# equality for unambiguous local drive/UNC paths, never for URLs or devices.
windows_remote_paths=false
case "$(uname -s 2>/dev/null)" in MINGW*|MSYS*) windows_remote_paths=true ;; esac
windows_local_destination() {
  [ "$windows_remote_paths" = true ] || return 1
  cr=$(printf '\r')
  case "$1" in ''|*'
'*|*"$cr"*) return 1 ;; esac
  case "$1" in
    [abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]://*) return 1 ;;
    [abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]:/*|[abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ]:\\*) kind=drive ;;
    //*) kind=unc ;;
    \\\\*|\\/*|/\\*) kind=unc ;;
    *) return 1 ;;
  esac
  normalized=$(printf '%s' "$1" | sed 's@\\@/@g; s@//*@/@g') || return 1
  case "/$normalized/" in */./*|*/../*) return 1 ;; esac
  checked=$normalized
  if [ "$kind" = drive ]; then checked=${normalized#??}; fi
  case "$checked" in *:*|*'?'*|*'*'*) return 1 ;; esac
  if [ "$kind" = unc ]; then
    unc_rest=${normalized#/}
    unc_server=${unc_rest%%/*}
    case "$unc_rest" in */*) unc_share=${unc_rest#*/}; unc_share=${unc_share%%/*} ;; *) return 1 ;; esac
    case "$unc_server" in ''|'?'|'.') return 1 ;; esac
    [ -n "$unc_share" ] || return 1
    printf 'unc:/%s' "$normalized"
  else
    printf 'drive:%s' "$normalized"
  fi
}
same_remote_destination() {
  [ "$1" = "$2" ] && return 0
  first=$(windows_local_destination "$1") || return 1
  second=$(windows_local_destination "$2") || return 1
  [ "$first" = "$second" ]
}
non_relative_remote_destination() {
  is_non_relative_remote_url "$1" && return 0
  windows_local_destination "$1" >/dev/null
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
      if fetch_url=$(git remote get-url --all -- "$3" 2>/dev/null) && same_remote_destination "$fetch_url" "$4"; then
        if [ "$5" = true ]; then
          doc_default=$(remote_default_branch "$3") || doc_default=
          if [ -n "$doc_default" ] && git merge-base --is-ancestor "$doc_default" "$1"; then
            printf '%s\n' "$doc_default" >> "$tmp.bases"
          fi
        elif non_relative_remote_destination "$4"; then
          git for-each-ref --merged="$1" --format='%(refname)%09%(symref)%09%(objectname)' \
            refs/remotes/ > "$tmp.diff" || return 1
          remote_branches < "$tmp.diff" >> "$tmp.bases" || return 1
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
# Every remote's fetch refspecs, one "<number><tab><refspec>" line each:
# number 0 is remote $1's, and each other remote has its own. Config keys
# hold no newline, and the C locale lets ".*" match any remote name.
fetch_refspecs() {
  fr_number=0
  fetch_refspecs_of "$1" || return 1
  (export LC_ALL=C; git config --name-only --get-regexp '^remote\..*\.fetch$') > "$tmp.remotes"
  case $? in 0|1) ;; *) return 1 ;; esac
  # A remote's keys repeat once per value, in any order across config files.
  LC_ALL=C awk '!seen[$0]++' "$tmp.remotes" > "$tmp.bases" || return 1
  mv "$tmp.bases" "$tmp.remotes" || return 1
  while IFS= read -r fr_key; do
    fr_name=${fr_key#remote.}
    fr_name=${fr_name%.fetch}
    [ "$fr_name" = "$1" ] && continue
    fr_number=$((fr_number + 1))
    fetch_refspecs_of "$fr_name" || return 1
  done < "$tmp.remotes"
}
fetch_refspecs_of() {
  fr_specs=$(git config --get-all "remote.$1.fetch")
  case $? in 0) ;; 1) return 0 ;; *) return 1 ;; esac
  printf '%s\n' "$fr_specs" | awk -v number="$fr_number" '{ print number "\t" $0 }'
}
# Git fetches a remote-tracking ref through the refspecs, never by its path:
# refs/remotes/<remote>/ can hold another remote's refs, as it does for a
# remote named origin/fork, and a remote can fetch elsewhere.
# Each input line is a ref name, alone or followed by a tab, its symref and
# a tab and data. For each ref that holds a branch of the pushed remote, by
# the fetch refspecs in "$tmp.specs" as core.TrackedBranch reads them, this
# prints the branch for a name alone and the data otherwise. A ref holds one
# when it is under refs/remotes/, is no symref, the pushed remote's refspecs
# write it from exactly one source, refs/heads/<branch>, after negative
# refspecs, and no other remote's refspecs can write it. A name alone is
# checked against the refspecs only; its caller refuses a symref itself.
# Given a branch name, this prints only the refs that hold that branch.
remote_branches() {
  rb_branch=${1-} LC_ALL=C awk '
    function matches(pattern, name,   star, head, tail) {
      star = index(pattern, "*")
      if (!star) { captured = ""; return (pattern "") == (name "") }
      head = substr(pattern, 1, star - 1)
      tail = substr(pattern, star + 1)
      if (length(name) < length(head) + length(tail)) return 0
      if (substr(name, 1, length(head)) != head) return 0
      if (substr(name, length(name) - length(tail) + 1) != tail) return 0
      captured = substr(name, length(head) + 1, length(name) - length(head) - length(tail))
      return 1
    }
    # Git expands a destination without a wildcard outside refs/; of those,
    # only remotes/<name> becomes a remote-tracking ref.
    function destination(pattern) {
      if (substr(pattern, 1, 8) == "remotes/" && !index(pattern, "*")) return "refs/" pattern
      return pattern
    }
    # The number of sources that remote can write name from; the last in only.
    function writers(remote, name,   i, j, source, star, negated, count) {
      split("", found)
      count = 0
      for (i = 1; i <= mappings[remote]; i++) {
        if (!matches(destinations[remote, i], name)) continue
        source = sources[remote, i]
        star = index(source, "*")
        if (star) source = substr(source, 1, star - 1) captured substr(source, star + 1)
        negated = 0
        for (j = 1; j <= negations[remote]; j++) {
          if (matches(negatives[remote, j], source)) { negated = 1; break }
        }
        if (!negated && !(source in found)) { found[source] = 1; count++; only = source }
      }
      return count
    }
    FILENAME == ARGV[1] {
      tab = index($0, "\t")
      remote = substr($0, 1, tab - 1) + 0
      spec = substr($0, tab + 1)
      if (remote > remotes) remotes = remote
      if (substr(spec, 1, 1) == "^") { negatives[remote, ++negations[remote]] = substr(spec, 2); next }
      while (substr(spec, 1, 1) == "+") spec = substr(spec, 2)
      colon = index(spec, ":")
      if (!colon) next
      sources[remote, ++mappings[remote]] = substr(spec, 1, colon - 1)
      destinations[remote, mappings[remote]] = destination(substr(spec, colon + 1))
      next
    }
    {
      name = $0
      data = ""
      tab = index($0, "\t")
      if (tab) {
        name = substr($0, 1, tab - 1)
        data = substr($0, tab + 1)
        tab = index(data, "\t")
        if (tab != 1) next
        data = substr(data, 2)
      }
      if (substr(name, 1, 13) != "refs/remotes/") next
      for (other = 1; other <= remotes; other++) if (writers(other, name)) next
      if (writers(0, name) != 1 || substr(only, 1, 11) != "refs/heads/" || length(only) == 11) next
      if (ENVIRON["rb_branch"] != "" && substr(only, 12) != ENVIRON["rb_branch"]) next
      if (tab) print data
      else print substr(only, 12)
    }
  ' "$tmp.specs" -
}
# The commit of the remote's default branch: the one its last fetch recorded,
# else the ref that holds its main, then its master, as review capture picks
# them (originBranches.defaultBranch); never a local branch. Of several refs
# that hold the branch, refs/remotes/<remote>/<branch> wins, else the first
# by name. Each must be a direct ref to a commit.
remote_default_branch() {
  if valid_remote_head "$1"; then
    git rev-parse --verify --quiet "$default_target^{commit}" 2>/dev/null && return 0
  fi
  git for-each-ref --format='%(refname)%09%(symref)%09%(objecttype) %(objectname) %(refname)' \
    refs/remotes/ > "$tmp.heads" || return 1
  for rd_branch in main master; do
    remote_branches "$rd_branch" < "$tmp.heads" > "$tmp.held" || return 1
    rd_commit=
    while read -r rd_type rd_object rd_ref; do
      [ "$rd_type" = commit ] || continue
      [ -n "$rd_commit" ] || rd_commit=$rd_object
      if [ "$rd_ref" = "refs/remotes/$1/$rd_branch" ]; then rd_commit=$rd_object; break; fi
    done < "$tmp.held"
    if [ -n "$rd_commit" ]; then
      printf '%s\n' "$rd_commit"
      return 0
    fi
  done
  return 1
}
# Treat conventional and configured default branch names as protected.
# The cached HEAD must name the branch that its own path names
# (core.CachedRemoteHead). git symbolic-ref follows a chain of symrefs to
# its end, so the target is never a symref.
valid_remote_head() {
  default_target=$(git symbolic-ref -q "refs/remotes/$1/HEAD" 2>/dev/null) || return 1
  default_branch=$(printf '%s\n' "$default_target" | remote_branches) || return 1
  [ -n "$default_branch" ] && [ "$default_target" = "refs/remotes/$1/$default_branch" ] || return 1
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
  if [ "$5" = false ]; then non_relative_remote_destination "$4" || return 1; fi
  pu_fetch_url=$(git remote get-url --all -- "$3" 2>/dev/null) || return 1
  same_remote_destination "$pu_fetch_url" "$4" || return 1
  if [ "$5" = true ]; then
    pu_default=$(remote_default_branch "$3") || return 1
    git merge-base --is-ancestor "$1" "$pu_default" 2>/dev/null
  else
    # An empty remote ref set must not make every commit appear published.
    git for-each-ref --format='%(refname)%09%(symref)%09%(objecttype) %(objectname) %(*objecttype) %(*objectname)' \
      refs/remotes/ > "$tmp.diff" || return 1
    remote_branches < "$tmp.diff" > "$tmp.bases" || return 1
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
  fetch_refspecs "$1" > "$tmp.specs" || exit 1
  while read -r local_ref local_sha remote_ref remote_sha; do
    case "$local_sha" in
      *[!0]*|'') ;;
      *) continue ;;
    esac
    tree=$(git rev-parse --verify "$local_sha^{tree}") || exit 1
    is_default=false
    if is_default_remote_ref "$1" "$remote_ref"; then is_default=true; fi
    push_url_id=
    if [ "$is_default" = false ] && non_relative_remote_destination "$2" && fetch_url=$(git remote get-url --all -- "$1" 2>/dev/null) && same_remote_destination "$fetch_url" "$2"; then
      push_url_id=$(printf '%s' "$fetch_url" | git hash-object --stdin 2>/dev/null) || exit 1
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
	return core.CanonicalGitOutputPath(core.GitOutputLine(text))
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
