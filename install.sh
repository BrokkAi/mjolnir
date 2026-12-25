#!/usr/bin/env bash
set -euo pipefail

SCRIPT_VERSION="1.0.12"

OWNER="${MJOLNIR_GITHUB_OWNER:-BrokkAi}"
INSTALL_DIR="${MJOLNIR_INSTALL_DIR:-${INSTALL_DIR:-$HOME/.local/bin}}"

TMP_DIR=""
STAGE_DIR=""
# The names of the installed files that STAGE_DIR/old has a copy of.
KEPT=""
# The descriptor of the lock on INSTALL_DIR while this run holds it.
LOCK_FD=""
OS_FAMILY=""
ARCH=""
RUST_TARGET=""

log() {
  printf 'mjolnir-installer: %s\n' "$*"
}

warn() {
  printf 'mjolnir-installer: warning: %s\n' "$*" >&2
}

die() {
  printf 'mjolnir-installer: error: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<EOF
Install the latest Mjolnir binaries.

Usage:
  curl -fsSL https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh | bash

Environment:
  INSTALL_DIR              Install directory. Defaults to ~/.local/bin.
  MJOLNIR_INSTALL_DIR      Same as INSTALL_DIR, with higher precedence.
  MJOLNIR_GITHUB_OWNER     GitHub owner to download from. Defaults to BrokkAi.
  MJOLNIR_VERSION          Optional mjolnir tag to install, for example v0.3.4.
  GITHUB_TOKEN             Optional token for GitHub API rate limits.
  PROFILE                  Optional shell profile to update when INSTALL_DIR is not on PATH.
EOF
}

cleanup() {
  if [[ -n "${STAGE_DIR}" ]]; then
    in_install_dir rm -rf "${STAGE_DIR}" || true
  fi
  if [[ -n "${TMP_DIR}" && -d "${TMP_DIR}" ]]; then
    rm -rf "${TMP_DIR}"
  fi
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

curl_args() {
  printf '%s\0' -fsSL --retry 3 --retry-delay 1
  if [[ -n "${GITHUB_TOKEN:-}" ]]; then
    printf '%s\0' -H "Authorization: Bearer ${GITHUB_TOKEN}"
  fi
}

download_file() {
  local url="$1"
  local dest="$2"
  local -a args=()

  while IFS= read -r -d '' arg; do
    args+=("$arg")
  done < <(curl_args)

  curl "${args[@]}" -o "$dest" "$url"
}

detect_platform() {
  local uname_s
  local uname_m
  local uname_o=""

  uname_s="$(uname -s)"
  uname_m="$(uname -m)"
  if uname -o >/dev/null 2>&1; then
    uname_o="$(uname -o)"
  fi

  case "$uname_m" in
    x86_64 | amd64)
      ARCH="x86_64"
      ;;
    arm64 | aarch64)
      ARCH="aarch64"
      ;;
    *)
      die "unsupported CPU architecture: ${uname_m}"
      ;;
  esac

  case "$uname_s" in
    Darwin)
      OS_FAMILY="macos"
      RUST_TARGET="${ARCH}-apple-darwin"
      ;;
    Linux)
      if [[ "$uname_o" == "Android" || "${PREFIX:-}" == *com.termux* ]]; then
        OS_FAMILY="android"
        RUST_TARGET="${ARCH}-linux-android"
      else
        OS_FAMILY="linux"
        RUST_TARGET="${ARCH}-unknown-linux-gnu"
      fi
      ;;
    *)
      die "unsupported OS: ${uname_s}"
      ;;
  esac
}

release_endpoint() {
  local repo="$1"
  local version="$2"

  if [[ -n "$version" ]]; then
    printf 'https://api.github.com/repos/%s/%s/releases/tags/%s\n' "$OWNER" "$repo" "$version"
  else
    printf 'https://api.github.com/repos/%s/%s/releases/latest\n' "$OWNER" "$repo"
  fi
}

fetch_release() {
  local repo="$1"
  local version="$2"
  local dest="$3"
  local endpoint

  endpoint="$(release_endpoint "$repo" "$version")"
  download_file "$endpoint" "$dest"
}

release_tag() {
  local release_file="$1"

  { grep -o '"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"' "$release_file" || true; } |
    sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' |
    head -n 1
}

release_asset_urls() {
  local release_file="$1"

  { grep -o '"browser_download_url"[[:space:]]*:[[:space:]]*"[^"]*"' "$release_file" || true; } |
    sed -n 's/.*"browser_download_url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
}

available_assets() {
  local release_file="$1"

  release_asset_urls "$release_file" |
    sed 's#.*/##' |
    sed '/[.]sha256$/d' |
    tr '\n' ' '
}

# select_asset <release file> <label> <tag> <pattern>...: the first asset that
# matches the first pattern any asset matches, so an earlier pattern is
# preferred whatever order the release lists its assets in.
select_asset() {
  local release_file="$1"
  local label="$2"
  local tag="$3"
  shift 3
  local url
  local name
  local pattern

  for pattern in "$@"; do
    while IFS= read -r url; do
      name="${url##*/}"
      if [[ "$name" =~ $pattern ]]; then
        printf '%s\n' "$url"
        return 0
      fi
    done < <(release_asset_urls "$release_file")
  done

  die "no ${label} asset found for ${OS_FAMILY}/${ARCH} in ${OWNER} release ${tag}. Available assets: $(available_assets "$release_file")"
}

checksum_url_for() {
  local release_file="$1"
  local asset_name="$2"
  local checksum_name="${asset_name}.sha256"
  local url

  while IFS= read -r url; do
    if [[ "${url##*/}" == "$checksum_name" ]]; then
      printf '%s\n' "$url"
      return 0
    fi
  done < <(release_asset_urls "$release_file")
}

fetch_checksum() {
  local release_file="$1"
  local asset_name="$2"
  local checksum_url
  local checksum_file

  checksum_url="$(checksum_url_for "$release_file" "$asset_name" || true)"
  if [[ -z "$checksum_url" ]]; then
    return 1
  fi

  checksum_file="${TMP_DIR}/${asset_name}.sha256"
  download_file "$checksum_url" "$checksum_file"
  awk '{print $1}' "$checksum_file" | head -n 1
}

stored_checksum_path() {
  printf '%s/.cache/mjolnir-installer/checksums/%s.sha256\n' "$HOME" "$1"
}

hash_file() {
  local file="$1"

  # From standard input: with a name that has a backslash in it, sha256sum
  # prints another one in front of the hash.
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum <"$file" | awk '{print $1}'
  else
    shasum -a 256 <"$file" | awk '{print $1}'
  fi
}

# install_record <archive checksum> <directory> <name>...: what the installer
# remembers of an installation: the archive's checksum, then the checksum and
# name of each file it installed, mj last. It fails when one of them is not a
# file it can read.
install_record() {
  local dir="$2"
  local name
  local sum

  printf '%s\n' "$1"
  shift 2
  for name in "$@"; do
    [[ -f "${dir}/${name}" ]] && sum="$(hash_file "${dir}/${name}")" || return 1
    printf '%s  %s\n' "$sum" "$name"
  done
}

# is_installed <archive checksum> <name of mj>: whether that archive was the last
# one installed here and every file is still the one it installed. The record
# names the files, because releases differ in the workers they carry. One with
# anything but the names of our programs, or without mj at its end, is of an
# older installer, damaged or cut short.
is_installed() {
  local record
  local names
  local current

  record="$(stored_checksum_path "$2")"
  [[ -f "$record" ]] && record="$(cat "$record")" || return 1
  names="$(LC_ALL=C awk 'NR > 1 {
    if ($2 !~ /^mj(-voice-worker|-worker(-[A-Za-z0-9._-]+)?)?$/) exit 1
    print $2
  }' <<<"$record")" || return 1
  [[ "${names##*$'\n'}" == "$2" ]] || return 1
  # shellcheck disable=SC2086 # a list of names
  current="$(install_record "$1" "$INSTALL_DIR" $names 2>/dev/null)" || return 1
  [[ "$record" == "$current" ]]
}

verify_checksum() {
  local expected="$1"
  local actual="$2"
  local label="$3"

  if [[ "$expected" != "$actual" ]]; then
    die "checksum mismatch for ${label}: expected ${expected}, got ${actual}"
  fi
}

verify_downloaded_checksum() {
  local expected="$1"
  local asset_name="$2"
  local asset_file="$3"
  local actual

  actual="$(hash_file "$asset_file")"
  verify_checksum "$expected" "$actual" "$asset_name"
}

strip_quarantine() {
  local path="$1"

  if [[ "$OS_FAMILY" == "macos" ]] && command -v xattr >/dev/null 2>&1; then
    xattr -dr com.apple.quarantine "$path" >/dev/null 2>&1 || true
  fi
}

ensure_install_dir() {
  if [[ -d "$INSTALL_DIR" ]]; then
    return 0
  fi

  if mkdir -p "$INSTALL_DIR" 2>/dev/null; then
    return 0
  fi

  command -v sudo >/dev/null 2>&1 || die "cannot create ${INSTALL_DIR}; set INSTALL_DIR to a writable directory"
  sudo mkdir -p "$INSTALL_DIR"
}

install_dir_on_path() {
  case ":${PATH}:" in
    *":${INSTALL_DIR}:"*) return 0 ;;
    *) return 1 ;;
  esac
}

can_prompt_on_tty() {
  [[ -r /dev/tty && -w /dev/tty ]] && { : >/dev/tty; } 2>/dev/null
}

shell_quote() {
  printf "'"
  printf '%s' "$1" | sed "s/'/'\\\\''/g"
  printf "'"
}

path_export_line() {
  printf 'export PATH=%s:"$PATH"\n' "$(shell_quote "$INSTALL_DIR")"
}

default_shell_profile() {
  local shell_name

  if [[ -n "${PROFILE:-}" ]]; then
    printf '%s\n' "$PROFILE"
    return 0
  fi

  shell_name="${SHELL:-}"
  shell_name="${shell_name##*/}"
  if [[ -z "$shell_name" ]]; then
    return 1
  fi

  case "$shell_name" in
    zsh)
      printf '%s/.zshrc\n' "$HOME"
      ;;
    bash)
      if [[ "$OS_FAMILY" == "macos" ]]; then
        printf '%s/.bash_profile\n' "$HOME"
      else
        printf '%s/.bashrc\n' "$HOME"
      fi
      ;;
    ksh)
      printf '%s/.kshrc\n' "$HOME"
      ;;
    sh)
      printf '%s/.profile\n' "$HOME"
      ;;
    *)
      return 1
      ;;
  esac
}

append_install_dir_to_profile() {
  local profile="$1"
  local line="$2"
  local profile_dir

  profile_dir="$(dirname "$profile")"
  if ! mkdir -p "$profile_dir" 2>/dev/null; then
    warn "could not create ${profile_dir}; add this manually: ${line}"
    return 1
  fi

  {
    printf '\n# Added by mjolnir installer\n'
    printf '%s\n' "$line"
  } >>"$profile" || {
    warn "could not update ${profile}; add this manually: ${line}"
    return 1
  }

  log "added ${INSTALL_DIR} to PATH in ${profile}"
  log "restart your shell or run: ${line}"
}

ensure_install_dir_on_path() {
  local profile
  local line
  local answer

  if install_dir_on_path; then
    return 0
  fi

  line="$(path_export_line)"
  profile="$(default_shell_profile || true)"

  if [[ -z "$profile" ]]; then
    warn "${INSTALL_DIR} is not on PATH"
    log "add this to your shell profile: ${line}"
    return 0
  fi

  if [[ -f "$profile" ]] && grep -Fq "$INSTALL_DIR" "$profile"; then
    warn "${INSTALL_DIR} is not on the current PATH, but it already appears in ${profile}"
    log "restart your shell or run: ${line}"
    return 0
  fi

  if ! can_prompt_on_tty; then
    warn "${INSTALL_DIR} is not on PATH"
    log "add this to ${profile}: ${line}"
    return 0
  fi

  printf 'mjolnir-installer: %s is not on PATH. Add it to %s? [Y/n] ' "$INSTALL_DIR" "$profile" >/dev/tty
  read -r answer </dev/tty || answer=""

  case "$answer" in
    "" | y | Y | yes | YES)
      append_install_dir_to_profile "$profile" "$line" || true
      ;;
    *)
      warn "${INSTALL_DIR} is not on PATH"
      log "add this to ${profile}: ${line}"
      ;;
  esac
}

# Run a command that changes INSTALL_DIR, as root when this user cannot.
in_install_dir() {
  if [[ -w "$INSTALL_DIR" ]]; then
    "$@"
  elif [[ -n "$LOCK_FD" ]]; then
    # sudo closes every descriptor above 2 for the command. As its standard
    # input, which none of them reads, the lock lasts until the command ends,
    # even if this shell is killed.
    sudo "$@" <&"$LOCK_FD"
  else
    sudo "$@"
  fi
}

# flock_fd9 -n|-x: lock file descriptor 9. With -n it does not wait, and its
# status is 1 when another process has the lock. Both commands call flock(2), as
# `mj update` does. macOS has no flock command, but it has Perl.
flock_fd9() {
  if command -v flock >/dev/null 2>&1; then
    flock "$1" 9
  else
    # Without the Fcntl and Errno modules, which some systems package apart from
    # Perl: 2 is LOCK_EX, 4 is LOCK_NB, and EWOULDBLOCK is 11 on Linux and 35 on
    # macOS.
    perl -e '
      open(LOCK, "<&=", 9) && flock(LOCK, $ARGV[0] eq "-n" ? 2 | 4 : 2) and exit 0;
      exit 1 if $! == 11 || $! == 35;
      warn "flock: $!\n";
      exit 2;
    ' -- "$1"
  fi
}

# lock_install_dir: wait until no other installer and no `mj update` works in
# INSTALL_DIR, and keep them out until unlock_install_dir. The lock
# belongs to the open file, not to the command that takes it, so the system
# releases it when this shell and the command it was running are gone, however
# they end. It fails when this system cannot lock the file, and ends the
# installer when another process has the lock and waiting for it fails.
lock_install_dir() {
  # Shared with mj's own updater (updateLockName), which also leaves it in place.
  local lock="${INSTALL_DIR}/.mj-self-update.lock"
  local mask=022
  local status

  command -v flock >/dev/null 2>&1 || command -v perl >/dev/null 2>&1 || return 1
  # Opening a named pipe can wait forever, and a link can lead anywhere.
  if [[ -L "$lock" || (-e "$lock" && ! -f "$lock") ]]; then
    warn "${lock} is not a regular file"
    return 1
  fi
  # Every user can read the file, and whoever may write the directory by its
  # group can write the file: NFS locks it only for those, and an older
  # `mj update` needs it everywhere. The caller's umask does not decide that.
  if [[ -n "$(find -H "$INSTALL_DIR" -prune -perm -020 2>/dev/null)" ]]; then
    mask=002
  fi
  # The group is the directory's: Linux gives a new file the user's own unless
  # the directory has the setgid bit. With noclobber, a regular file that
  # opens is one this command created. The change goes through the descriptor,
  # because sudo can run this and whoever may write the directory can put a link
  # at the path.
  # When this needs sudo, it asks for the password here, before anything waits
  # for this installer. It can fail because another user has created the file
  # since the check, and that one serves as well.
  # shellcheck disable=SC2016 # expanded by the inner shell
  in_install_dir bash -c '
    [[ -e "$2" ]] && exit
    umask "$1"
    set -o noclobber
    { exec 9>"$2"; } 2>/dev/null || exit
    [[ "$1" == 002 && -f /dev/fd/9 ]] || exit 0
    read -r _ _ _ group _ < <(ls -dn -- "${2%/*}/")
    read -r _ _ _ own _ < <(ls -dnL -- /dev/fd/9)
    [[ "$own" == "$group" ]] || chgrp -- "$group" /dev/fd/9 ||
      echo "mjolnir-installer: warning: cannot give $2 the group of its directory; other users may be unable to lock it" >&2
  ' bash "$mask" "$lock" ||
    [[ -f "$lock" && ! -L "$lock" ]] || return 1
  # For writing where possible: NFS refuses an exclusive lock otherwise. In a
  # directory with the sticky bit, Linux can refuse Bash that for a file of
  # another user, even one that this user may write.
  if [[ ! -w "$lock" ]] || ! { exec 9<>"$lock"; } 2>/dev/null; then
    exec 9<"$lock" || return 1
  fi

  if flock_fd9 -n; then
    LOCK_FD=9
    return 0
  else
    status=$?
  fi
  if ((status == 1)); then
    log "waiting for another install or update of mj to finish"
    if flock_fd9 -x; then
      LOCK_FD=9
      return 0
    fi
  fi
  exec 9>&-
  # Another process has the lock, or a signal ended the command before it could
  # tell. Never install over a run that may be going on.
  if ((status == 1 || status > 128)); then
    die "could not wait for another install or update of mj in ${INSTALL_DIR}. The existing installation was not changed; run this installer again."
  fi
  return 1
}

unlock_install_dir() {
  exec 9>&-
  LOCK_FD=""
}

# sweep_staging [new]: remove the staging directories in INSTALL_DIR, or only
# the new files in them. Only a run that holds the lock gives them this name, and
# the caller holds it now, so no other run needs them.
sweep_staging() {
  local dir

  for dir in "${INSTALL_DIR}"/.mj-install-locked-??????; do
    if [[ -d "$dir" && ! -L "$dir" ]]; then
      in_install_dir rm -rf "${dir}${1:+/$1}" || true
    fi
  done
}

# stage_binary <source> <name>: copy a new file into the staging directory, and
# keep the installed one there as well.
stage_binary() {
  local src="$1"
  local name="$2"
  local dest="${INSTALL_DIR}/${name}"

  [[ ! -d "$dest" ]] || die "${dest} is a directory"
  in_install_dir install -m 0755 "$src" "${STAGE_DIR}/new/${name}"
  if [[ -e "$dest" || -L "$dest" ]]; then
    # A second link costs no space. A symbolic link, or a file on a filesystem
    # without hard links, is copied.
    if [[ -L "$dest" ]] || ! in_install_dir ln "$dest" "${STAGE_DIR}/old/${name}" 2>/dev/null; then
      in_install_dir cp -pPR "$dest" "${STAGE_DIR}/old/${name}"
    fi
    KEPT="${KEPT} ${name}"
  fi
}

# replace_binaries <name>...: move every staged file into place, or put the old
# ones back when one cannot be moved: an mj can refuse a worker of another
# release (#2455). mj comes last. Until it is in place it is the old one, so if
# the script is killed here, installing again repairs the installation.
replace_binaries() {
  local name
  local restore
  local replaced=""
  local failed=""

  # Ctrl-C between two files would leave only some of them replaced. This takes
  # moments, so the signals are dropped until it is done, by mv as well.
  trap '' HUP INT TERM
  for name in "$@"; do
    if in_install_dir mv -f "${STAGE_DIR}/new/${name}" "${INSTALL_DIR}/${name}"; then
      replaced="${name} ${replaced}"
      continue
    fi
    for restore in $replaced; do
      if [[ " ${KEPT} " == *" ${restore} "* ]]; then
        in_install_dir mv -f "${STAGE_DIR}/old/${restore}" "${INSTALL_DIR}/${restore}"
      else
        in_install_dir rm -f "${INSTALL_DIR}/${restore}"
      fi || failed="${failed} ${restore}"
    done
    if [[ -n "$failed" ]]; then
      local kept="$STAGE_DIR"
      STAGE_DIR=""
      die "cannot replace ${INSTALL_DIR}/${name}, and could not restore${failed}. Files of two releases are installed; run this installer again to repair this. The old files are in ${kept}/old until then."
    fi
    die "cannot replace ${INSTALL_DIR}/${name}. The existing installation was put back."
  done
  trap - HUP INT TERM
}

find_extracted_binary() {
  local dir="$1"
  local name="$2"
  local found

  found="$(find "$dir" -type f -name "$name" -print -quit)"
  if [[ -z "$found" ]]; then
    die "archive did not contain expected binary: ${name}"
  fi
  printf '%s\n' "$found"
}

# bundled_companions <directory>: the names of the programs the release has
# beside mj, which finds them there without PATH probing. The archive decides:
# releases differ in the workers they carry. `mj update` and install.ps1 take
# the same names. It runs in a subshell, so the locale, which orders the names,
# is set for it alone.
bundled_companions() {
  local file

  LC_ALL=C
  for file in "$1"/mj-voice-worker "$1"/mj-worker "$1"/mj-worker-*; do
    if [[ -f "$file" ]]; then
      printf '%s\n' "${file##*/}"
    fi
  done
}

install_from_asset() {
  local label="$1"
  local repo="$2"
  local bin_name="$3"
  local version="$4"
  shift 4
  local release_file="${TMP_DIR}/${repo}-release.json"
  local tag
  local asset_url
  local asset_name
  local asset_file
  local extract_dir
  local src
  local dest="${INSTALL_DIR}/${bin_name}"
  local expected

  fetch_release "$repo" "$version" "$release_file"
  tag="$(release_tag "$release_file")"
  [[ -n "$tag" ]] || die "could not read latest ${label} release metadata"

  asset_url="$(select_asset "$release_file" "$label" "$tag" "$@")"
  asset_name="${asset_url##*/}"

  expected="$(fetch_checksum "$release_file" "$asset_name" || true)"
  [[ -n "$expected" ]] || die "release ${tag} is missing the checksum ${asset_name}.sha256"
  # Skip only when this release was the last one installed here, every file is
  # still the one it installed, and the CLI still starts. Something else may
  # have replaced them, as `mj update` does (#2465).
  if is_installed "$expected" "$bin_name" && "$dest" --version >/dev/null 2>&1; then
    log "${bin_name} ${tag} is already installed; skipping download"
    return 0
  fi

  asset_file="${TMP_DIR}/${asset_name}"

  log "downloading ${label} ${tag} (${asset_name})"
  download_file "$asset_url" "$asset_file"
  verify_downloaded_checksum "$expected" "$asset_name" "$asset_file"

  extract_dir="${TMP_DIR}/${repo}-extract"

  case "$asset_name" in
    *.tar.gz | *.tgz)
      mkdir -p "$extract_dir"
      tar -xzf "$asset_file" -C "$extract_dir"
      ;;
    *.zip)
      require_command unzip
      mkdir -p "$extract_dir"
      unzip -q "$asset_file" -d "$extract_dir"
      ;;
    *)
      mkdir -p "$extract_dir"
      cp "$asset_file" "$extract_dir/$bin_name"
      ;;
  esac
  strip_quarantine "$extract_dir"

  # Resolve the complete bundle before changing an existing installation.
  src="$(find_extracted_binary "$extract_dir" "$bin_name")"
  local bundle="${src%/*}"
  local names
  names="$(bundled_companions "$bundle") ${bin_name}"
  chmod 0755 "$src"
  local startup_output
  if ! startup_output="$("$src" --version 2>&1)"; then
    warn "$startup_output"
    if [[ "$OS_FAMILY" == "linux" ]]; then
      die "${bin_name} cannot start on this host. New Linux CLI builds target glibc 2.28 or newer with a standard GNU loader. Older releases may require newer glibc; see the loader error above. Alpine and NixOS loaders are not supported. Existing installation was not changed."
    fi
    die "${bin_name} cannot start on this host. Existing installation was not changed."
  fi

  # Everything that can run out of space or permission happens here, before an
  # installed file changes. Staging in INSTALL_DIR makes each replacement one
  # rename.
  [[ -w "$INSTALL_DIR" ]] || command -v sudo >/dev/null 2>&1 ||
    die "cannot write ${INSTALL_DIR}; set INSTALL_DIR to a writable directory"
  local stage="${INSTALL_DIR}/.mj-install-XXXXXX"
  if lock_install_dir; then
    stage="${INSTALL_DIR}/.mj-install-locked-XXXXXX"
    # What a killed run left. Its old files can be the only copy of what was
    # installed, so they stay until this installation is complete.
    sweep_staging new
  else
    warn "cannot lock ${INSTALL_DIR}; installing without the lock. Do not run another install or update of mj until this one is done."
  fi
  STAGE_DIR="$(in_install_dir mktemp -d "$stage")"
  in_install_dir mkdir "${STAGE_DIR}/new" "${STAGE_DIR}/old"
  local name
  for name in $names; do
    stage_binary "${bundle}/${name}" "$name"
  done

  # The record says that the whole archive is installed, so it goes before the
  # first file is replaced and comes back after the last. It is of the files
  # unpacked here, not of those in INSTALL_DIR, which another process may have
  # replaced by then.
  local record
  local current
  record="$(stored_checksum_path "$bin_name")"
  # shellcheck disable=SC2086 # a list of names
  current="$(install_record "$expected" "$bundle" $names)"
  rm -f "$record"
  # shellcheck disable=SC2086 # a list of names
  replace_binaries $names
  for name in $names; do
    log "installed ${name} to ${INSTALL_DIR}/${name}"
  done
  mkdir -p "$(dirname "$record")"
  printf '%s\n' "$current" >"$record"
  if [[ -n "$LOCK_FD" ]]; then
    sweep_staging
    STAGE_DIR=""
    unlock_install_dir
  fi
}

install_mjolnir() {
  local -a patterns=()

  # One archive per platform, named by target triple. macOS has one per CPU
  # architecture, so RUST_TARGET's <arch>-apple-darwin form already names the
  # asset the host needs.
  patterns+=("^brokk-mjolnir-v.*-${RUST_TARGET}[.]tar[.]gz$")
  install_from_asset "mjolnir" "mjolnir" "mj" "${MJOLNIR_VERSION:-}" "${patterns[@]}"
}

main() {
  if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
    usage
    exit 0
  fi

  require_command curl
  require_command awk
  require_command grep
  require_command sed
  require_command tar
  require_command install
  require_command find

  detect_platform
  ensure_install_dir

  TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/mjolnir-installer.XXXXXX")"
  trap cleanup EXIT

  log "installing for ${OS_FAMILY}/${ARCH} into ${INSTALL_DIR} (script ${SCRIPT_VERSION})"
  install_mjolnir

  ensure_install_dir_on_path

  log "done"
  # The first-run path the README, the install page and the quickstart share.
  log 'Run `mj` to start.'
}

main "$@"
