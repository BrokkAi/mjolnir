use super::*;

pub(crate) struct GithubCliPaths {
    bin: PathBuf,
    wrapper: PathBuf,
    git_config: PathBuf,
}

impl GithubCliPaths {
    fn new(root: &std::path::Path) -> Self {
        let bin = root.join("bin");
        Self {
            wrapper: bin.join("gh"),
            bin,
            git_config: root.join("gitconfig"),
        }
    }
}

pub(crate) fn prepend_github_cli_path(
    bin: &std::path::Path,
    environment: &mut BTreeMap<String, String>,
) -> Result<()> {
    let inherited_path = environment.get("PATH").cloned().unwrap_or_default();
    let mut entries = vec![bin.to_path_buf()];
    if !inherited_path.is_empty() {
        entries.extend(
            std::env::split_paths(std::ffi::OsStr::new(&inherited_path))
                .filter(|entry| entry != bin),
        );
    }
    let path = std::env::join_paths(entries).context("prepend session GitHub CLI to PATH")?;
    environment.insert(
        "PATH".into(),
        path.into_string()
            .map_err(|_| anyhow::anyhow!("session GitHub CLI PATH is not UTF-8"))?,
    );
    Ok(())
}

const GIT_SETUP_PREFIX: &str = "harness-git-";
const CURRENT_GIT_SETUP: &str = "current-git-setup";

pub(super) fn new_git_setup(root: &std::path::Path) -> Result<tempfile::TempDir> {
    tempfile::Builder::new()
        .prefix(GIT_SETUP_PREFIX)
        .tempdir_in(root)
        .context("create harness Git setup")
}

pub(super) fn publish_git_setup(root: &std::path::Path, setup: tempfile::TempDir) -> Result<()> {
    // An accepted bridge and any existing shells have this path in their
    // environment. Keep their files for the lifetime of the worker root.
    let path = setup.keep();
    let name = path
        .file_name()
        .and_then(|name| name.to_str())
        .context("resolve accepted harness Git setup name")?;
    publish_git_setup_name(root, name)
}

pub(in crate::worker_runtime) fn publish_git_setup_name(
    root: &std::path::Path,
    name: &str,
) -> Result<()> {
    mj_core::worker_launch::validate_candidate_id(name)?;
    mj_core::config::atomic_write(&root.join(CURRENT_GIT_SETUP), name.as_bytes())
        .context("publish accepted harness Git setup")
}

fn current_git_setup(root: &std::path::Path) -> Result<PathBuf> {
    let name = match std::fs::read_to_string(root.join(CURRENT_GIT_SETUP)) {
        Ok(name) => name,
        // Workers from before generation directories laid out Git setup at
        // the worker root. Branch export also works with those workers.
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(root.to_owned()),
        Err(error) => return Err(error).context("read accepted harness Git setup"),
    };
    let path = std::path::Path::new(&name);
    anyhow::ensure!(
        name.starts_with(GIT_SETUP_PREFIX) && path.file_name() == Some(path.as_os_str()),
        "invalid harness Git setup name"
    );
    let setup = root.join(path);
    anyhow::ensure!(
        std::fs::symlink_metadata(&setup)?.is_dir(),
        "accepted harness Git setup is not a directory"
    );
    Ok(setup)
}

/// What a person can do about a broken or missing session Git setup. Every
/// producer of that failure appends this, and the branch-export test matches
/// on it, so the guidance and the tests cannot drift apart.
pub const SESSION_SETUP_GUIDANCE: &str = "resume the session to restore its setup";

/// Attach an export to existing session authentication without rewriting it.
/// The wrapper reads the latest token only when Git invokes its helper.
pub fn attach_session_git_environment(
    root: &std::path::Path,
    environment: &mut BTreeMap<String, String>,
    no_github_credentials: bool,
) -> Result<()> {
    let root = std::path::absolute(root).context("resolve session worker root")?;
    let validate = || -> Result<_> {
        let setup = current_git_setup(&root)?;
        let paths = GithubCliPaths::new(&setup);
        let metadata = std::fs::symlink_metadata(&paths.bin)?;
        anyhow::ensure!(
            metadata.is_dir(),
            "GitHub wrapper directory is not a directory"
        );
        for path in [&paths.wrapper, &paths.git_config] {
            let metadata = std::fs::symlink_metadata(path)
                .with_context(|| format!("inspect {}", path.display()))?;
            anyhow::ensure!(
                metadata.is_file(),
                "{} is not a regular file",
                path.display()
            );
            std::fs::File::open(path).with_context(|| format!("read {}", path.display()))?;
        }
        Ok((setup, paths))
    };
    let (setup, paths) = validate().with_context(|| {
        format!(
            "load session Git authentication from {}; {SESSION_SETUP_GUIDANCE}",
            root.display()
        )
    })?;
    prepend_github_cli_path(&paths.bin, environment)?;
    environment.insert(
        "GIT_CONFIG_GLOBAL".into(),
        paths.git_config.to_string_lossy().into_owned(),
    );
    // Startup already migrated these entries into the generated configuration.
    // Reapplying them would outrank its absolute credential helper.
    environment.retain(|name, _| {
        name != "GIT_CONFIG_COUNT"
            && !is_indexed_git_config_name(name, "KEY")
            && !is_indexed_git_config_name(name, "VALUE")
            && name != "GH_TOKEN"
            && name != "GITHUB_TOKEN"
    });
    if no_github_credentials {
        credential_free_environment(&setup, environment);
    }
    Ok(())
}

/// The start of every wrapper in the session's `bin` directory: drop session
/// launcher directories so an inherited parent's wrapper cannot restore its
/// authentication when this wrapper runs the target's own command.
const WRAPPER_PREAMBLE: &str = r#"#!/bin/sh
set -eu
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
clean_path=
old_ifs=$IFS
IFS=:
for entry in $PATH; do
    if [ "$entry" != "$script_dir" ] && [ ! -f "$entry/../github-shell-env" ]; then
        if [ -z "$clean_path" ]; then clean_path=$entry; else clean_path=$clean_path:$entry; fi
    fi
done
IFS=$old_ifs
PATH=$clean_path
export PATH
"#;

/// Install the session's `slopcop` wrapper beside the GitHub wrapper, after
/// [`configure_github_cli`] has put their directory first on `PATH`.
///
/// When `login` exists, the wrapper exports the controller's slopcop login
/// from it on every invocation, so a login that credential sync replaces
/// reaches the running session; otherwise the session's own environment and
/// slopcop configuration apply, as on the localhost target.
pub fn configure_slopcop_cli(root: &std::path::Path, login: &std::path::Path) -> Result<()> {
    let wrapper = GithubCliPaths::new(root).bin.join("slopcop");
    if std::fs::symlink_metadata(&wrapper).is_ok_and(|metadata| metadata.file_type().is_symlink()) {
        bail!("slopcop wrapper {} is a symbolic link", wrapper.display());
    }
    let login = mj_core::targets::posix_quote(&login.to_string_lossy());
    let body = format!(
        r#"login_file={login}
if [ -f "$login_file" ]; then
    SLOPCOP_TOKEN=
    SLOPCOP_SERVICE=
    {{ IFS= read -r SLOPCOP_TOKEN || :; IFS= read -r SLOPCOP_SERVICE || :; }} < "$login_file"
    export SLOPCOP_TOKEN
    if [ -n "$SLOPCOP_SERVICE" ]; then export SLOPCOP_SERVICE; else unset SLOPCOP_SERVICE; fi
fi
if ! command -v slopcop >/dev/null 2>&1; then
    echo "slopcop is not installed where this session runs" >&2
    exit 127
fi
exec slopcop "$@"
"#
    );
    crate::worker_runtime::shell_environment::write_executable(
        &wrapper,
        &format!("{WRAPPER_PREAMBLE}{body}"),
    )
}

/// Install the session-owned GitHub wrapper and Git configuration at startup.
pub fn configure_github_cli(
    root: &std::path::Path,
    environment: &mut BTreeMap<String, String>,
    saved_home: Option<&std::path::Path>,
    extra_global_include: Option<&std::path::Path>,
    no_github_credentials: bool,
) -> Result<()> {
    let token = root.join("github-token");
    configure_git_setup(
        root,
        &token,
        environment,
        saved_home,
        extra_global_include,
        no_github_credentials,
    )?;
    if no_github_credentials {
        mj_core::credentials::remove_github_token(&token)?;
    }
    Ok(())
}

/// Write a launch's Git setup without mutating the separate session token.
pub(super) fn configure_git_setup(
    root: &std::path::Path,
    token_path: &std::path::Path,
    environment: &mut BTreeMap<String, String>,
    saved_home: Option<&std::path::Path>,
    extra_global_include: Option<&std::path::Path>,
    no_github_credentials: bool,
) -> Result<()> {
    #[cfg(unix)]
    use std::os::unix::fs::PermissionsExt;

    let paths = GithubCliPaths::new(root);
    let bin = &paths.bin;
    if std::fs::symlink_metadata(bin).is_ok_and(|metadata| metadata.file_type().is_symlink()) {
        bail!(
            "GitHub CLI wrapper directory {} is a symbolic link",
            bin.display()
        );
    }
    std::fs::create_dir_all(bin)
        .with_context(|| format!("create GitHub CLI wrapper directory {}", bin.display()))?;
    #[cfg(unix)]
    std::fs::set_permissions(bin, std::fs::Permissions::from_mode(0o700))?;

    let wrapper = &paths.wrapper;
    if std::fs::symlink_metadata(wrapper).is_ok_and(|metadata| metadata.file_type().is_symlink()) {
        bail!(
            "GitHub CLI wrapper {} is a symbolic link",
            wrapper.display()
        );
    }
    const WRAPPER: &str = r#"if [ -f "$token_file" ]; then
    IFS= read -r GH_TOKEN < "$token_file"
    export GH_TOKEN
    unset GITHUB_TOKEN
else
    unset GH_TOKEN GITHUB_TOKEN
fi
exec gh "$@"
"#;
    let body = if no_github_credentials {
        mj_core::credentials::remove_github_authentication_environment(environment);
        let config = root.join("gh-without-credentials");
        mj_core::config::create_owner_only_directory(&config)?;
        let hosts = config.join("hosts.yml");
        match std::fs::remove_file(&hosts) {
            Ok(()) => {}
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => return Err(error).context("remove session-owned GitHub login"),
        }
        r#"unset GH_TOKEN GITHUB_TOKEN GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN
GH_CONFIG_DIR=$script_dir/../gh-without-credentials
GH_PROMPT_DISABLED=1
export GH_CONFIG_DIR GH_PROMPT_DISABLED
exec gh "$@"
"#
        .to_owned()
    } else {
        let token_path =
            std::path::absolute(token_path).context("resolve session GitHub token path")?;
        let token = mj_core::targets::posix_quote(&token_path.to_string_lossy());
        format!("token_file={token}\n{WRAPPER}")
    };
    crate::worker_runtime::shell_environment::write_executable(
        wrapper,
        &format!("{WRAPPER_PREAMBLE}{body}"),
    )?;

    prepend_github_cli_path(bin, environment)?;
    environment.insert(
        crate::worker_runtime::GITHUB_CLI_BIN_ENV.into(),
        bin.to_string_lossy().into_owned(),
    );
    crate::worker_runtime::shell_environment::configure(
        &root.join("github-shell-env"),
        environment,
    )?;
    if no_github_credentials {
        configure_git_without_credentials(
            root,
            environment,
            &paths,
            saved_home,
            extra_global_include,
        )?;
    } else {
        configure_git_config_file(root, environment, &paths, saved_home, extra_global_include)?;
    }
    Ok(())
}

/// Retain identity without including any source authentication settings.
fn git_author_identity(
    root: &std::path::Path,
    environment: &BTreeMap<String, String>,
    saved_home: Option<&std::path::Path>,
    extra_global_include: Option<&std::path::Path>,
) -> Result<Vec<(String, String)>> {
    let mut command = std::process::Command::new("git");
    command.current_dir(root).envs(environment);
    if let Some(home) = saved_home {
        command.env("HOME", home);
    }
    if let Some(include) = extra_global_include {
        command
            .arg("-c")
            .arg(format!("include.path={}", include.display()));
    }
    command.args(["config", "--null", "--get-regexp", r"^user\.(name|email)$"]);
    let output = mj_core::subprocess::run_with_input(&mut command, &[])
        .context("read Git author identity for a credential-free session")?;
    if output.status.code() == Some(1) {
        return Ok(Vec::new());
    }
    anyhow::ensure!(
        output.status.success(),
        "could not read Git author identity ({})",
        output.status
    );
    let text = String::from_utf8(output.stdout).context("decode Git author identity")?;
    Ok(text
        .split('\0')
        .filter_map(|entry| entry.split_once('\n'))
        .map(|(key, value)| (key.to_owned(), value.to_owned()))
        .collect())
}

fn configure_git_without_credentials(
    root: &std::path::Path,
    environment: &mut BTreeMap<String, String>,
    paths: &GithubCliPaths,
    saved_home: Option<&std::path::Path>,
    extra_global_include: Option<&std::path::Path>,
) -> Result<()> {
    let mut entries = git_author_identity(root, environment, saved_home, extra_global_include)?;
    take_environment_git_config(environment);
    environment.remove("MJ_ORIGINAL_GIT_CONFIG_GLOBAL");
    let ssh_wrapper = paths.bin.join("git-ssh");
    // OpenSSH owns alias and Include interpretation. Ask it for the effective
    // destination before applying the policy, including for a reused socket.
    const SSH_WRAPPER: &str = r#"configuration=$(ssh -G "$@")
hostname=$(printf '%s\n' "$configuration" | awk '$1 == "hostname" { print $2; exit }' | tr '[:upper:]' '[:lower:]')
hostname=${hostname%.}
case "$hostname" in
    github.com|gist.github.com|ssh.github.com)
        exec ssh -o PubkeyAuthentication=no -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o BatchMode=yes -o ControlMaster=no -o ControlPath=none -o IdentityAgent=none "$@" ;;
    *) exec ssh "$@" ;;
esac
"#;
    crate::worker_runtime::shell_environment::write_executable(
        &ssh_wrapper,
        &format!("{WRAPPER_PREAMBLE}{SSH_WRAPPER}"),
    )?;
    let ssh_command = mj_core::targets::posix_quote(&ssh_wrapper.to_string_lossy());
    for host in ["github.com", "gist.github.com"] {
        entries.push((format!("credential.https://{host}.helper"), String::new()));
        entries.push((format!("http.https://{host}.extraheader"), String::new()));
    }
    entries.push(("core.sshCommand".into(), ssh_command.clone()));
    mj_core::config::atomic_write_existing(
        &paths.git_config,
        render_git_config(&entries)?.as_bytes(),
    )?;
    credential_free_environment(root, environment);
    // Match every URL scope in the selected repository. Git's URL matcher can
    // prefer a path-specific local setting over a host-wide command override.
    const GIT_WRAPPER: &str = r#"unset GIT_CONFIG_COUNT GIT_SSH GIT_SSH_COMMAND
GIT_CONFIG_GLOBAL=$script_dir/../gitconfig
GIT_CONFIG_NOSYSTEM=1
GIT_TERMINAL_PROMPT=0
GIT_ASKPASS=/bin/false
export GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_TERMINAL_PROMPT GIT_ASKPASS
real_git=$(command -v git)
repository_authentication_keys() (
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -C) [ "$#" -ge 2 ] || break; if [ -n "$2" ]; then cd -- "$2" || exit; fi; shift 2 ;;
            --git-dir|--work-tree) [ "$#" -ge 2 ] || break
                if [ "$1" = --git-dir ]; then GIT_DIR=$2; export GIT_DIR; else GIT_WORK_TREE=$2; export GIT_WORK_TREE; fi
                shift 2 ;;
            --git-dir=*) GIT_DIR=${1#*=}; export GIT_DIR; shift ;;
            --work-tree=*) GIT_WORK_TREE=${1#*=}; export GIT_WORK_TREE; shift ;;
            --bare) GIT_DIR=.; export GIT_DIR; shift ;;
            -c|--config-env|--namespace|--super-prefix) [ "$#" -ge 2 ] || break; shift 2 ;;
            -*) shift ;;
            *) break ;;
        esac
    done
    "$real_git" config --name-only --get-regexp '^(http|credential)\..*\.(extraheader|helper)$'
)
if keys=$(repository_authentication_keys "$@"); then :; else
    status=$?
    [ "$status" -eq 1 ] || exit "$status"
fi
while IFS= read -r key; do
    url=${key#*.}; url=${url%.*}
    host=${url#*://}; host=${host%%/*}; host=${host##*@}; host=${host%%:*}
    host=$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')
    case "$host" in github.com|gist.github.com) set -- -c "$key=" "$@" ;; esac
done <<EOF
$keys
EOF
# Hooks and aliases must route their own Git calls through this policy too.
PATH=$script_dir:$PATH
export PATH
"#;
    let wrapper = format!(
        "{WRAPPER_PREAMBLE}{GIT_WRAPPER}exec \"$real_git\" -c credential.https://github.com.helper= -c credential.https://gist.github.com.helper= -c http.https://github.com.extraheader= -c http.https://gist.github.com.extraheader= -c core.sshCommand={} \"$@\"\n",
        mj_core::targets::posix_quote(&ssh_command)
    );
    crate::worker_runtime::shell_environment::write_executable(&paths.bin.join("git"), &wrapper)
}

fn credential_free_environment(root: &std::path::Path, environment: &mut BTreeMap<String, String>) {
    mj_core::credentials::remove_github_authentication_environment(environment);
    for name in ["GIT_CONFIG_PARAMETERS", "GIT_SSH", "GIT_SSH_COMMAND"] {
        environment.remove(name);
    }
    for (name, value) in [
        ("GH_CONFIG_DIR", root.join("gh-without-credentials")),
        ("GIT_CONFIG_GLOBAL", root.join("gitconfig")),
    ] {
        environment.insert(name.into(), value.to_string_lossy().into_owned());
    }
    for (name, value) in [
        ("MJ_GITHUB_CREDENTIALS", "disabled"),
        ("GIT_CONFIG_NOSYSTEM", "1"),
        ("GIT_TERMINAL_PROMPT", "0"),
        ("GIT_ASKPASS", "/bin/false"),
    ] {
        environment.insert(name.into(), value.into());
    }
}

/// Keep the GitHub token that the controller put in a container's
/// environment as the session's token, so the first turn has it.
///
/// The worker re-executes itself with a cleared environment before it sets up
/// the session, so this must run before that re-exec, while the launcher's
/// environment is still the container's. The container's value is fixed when
/// the container is created. The controller's credential sync owns every later
/// change, so a token that is already there is left alone.
pub fn seed_container_github_token(
    root: &std::path::Path,
    launcher_environment: impl IntoIterator<Item = (String, String)>,
) -> Result<()> {
    let path = root.join("github-token");
    if std::fs::symlink_metadata(&path).is_ok() {
        return Ok(());
    }
    let launcher_environment: BTreeMap<String, String> = launcher_environment.into_iter().collect();
    let Some(token) = ["GH_TOKEN", "GITHUB_TOKEN"].into_iter().find_map(|name| {
        launcher_environment
            .get(name)
            .filter(|value| !value.is_empty())
    }) else {
        return Ok(());
    };
    mj_core::credentials::write_github_token(&path, token.as_bytes())
        .context("keep the container's GitHub token for the session")?;
    Ok(())
}

/// Give the harness process tree its Git settings through a worker-owned
/// global configuration file named by `GIT_CONFIG_GLOBAL`.
///
/// The environment form those settings used to take cannot survive a harness
/// that drops credential-shaped variable names. A harness that spawns every
/// tool with a parent environment scrubbed of names matching
/// `KEY|PASSWORD|SECRET|TOKEN` removes `GIT_CONFIG_KEY_*` while keeping
/// `GIT_CONFIG_COUNT`, so each git command in the session fails with
/// "missing config key GIT_CONFIG_KEY_0". One path variable carries no
/// credential-shaped name, and a file cannot be partly delivered.
pub(crate) fn configure_git_config_file(
    root: &std::path::Path,
    environment: &mut BTreeMap<String, String>,
    paths: &GithubCliPaths,
    saved_home: Option<&std::path::Path>,
    extra_global_include: Option<&std::path::Path>,
) -> Result<()> {
    #[cfg(unix)]
    use std::os::unix::fs::PermissionsExt;

    const ORIGINAL_GIT_CONFIG_GLOBAL: &str = "MJ_ORIGINAL_GIT_CONFIG_GLOBAL";

    let path = &paths.git_config;
    if std::fs::symlink_metadata(path).is_ok_and(|metadata| metadata.file_type().is_symlink()) {
        bail!("Git configuration {} is a symbolic link", path.display());
    }
    let path_text = path.to_string_lossy().into_owned();

    // This file replaces the global configuration Git would otherwise read, so
    // it includes what it replaces. Remember a caller's own choice separately:
    // after the first call `GIT_CONFIG_GLOBAL` names this file, and the
    // original would otherwise be lost on the next call.
    let original_global = environment
        .get("GIT_CONFIG_GLOBAL")
        .filter(|configured| configured.as_str() != path_text)
        .cloned()
        .or_else(|| environment.get(ORIGINAL_GIT_CONFIG_GLOBAL).cloned());
    let mut entries = match &original_global {
        Some(original) => {
            environment.insert(ORIGINAL_GIT_CONFIG_GLOBAL.into(), original.clone());
            vec![("include.path".to_owned(), original.clone())]
        }
        None => {
            environment.remove(ORIGINAL_GIT_CONFIG_GLOBAL);
            // Git expands `~` in include paths when each command runs. Pin the
            // config paths now, using the worker's saved HOME, so a harness
            // login shell that changes HOME cannot redirect these includes.
            let home = saved_home
                .map(std::path::Path::to_path_buf)
                .or_else(|| environment.get("HOME").map(std::path::PathBuf::from))
                .or_else(|| std::env::var_os("HOME").map(std::path::PathBuf::from))
                .context("resolve HOME for session Git configuration")?;
            let home = std::path::absolute(home).context("make session HOME absolute")?;
            let xdg_home = match environment.get("XDG_CONFIG_HOME") {
                Some(config_home) if !config_home.is_empty() => {
                    std::path::absolute(config_home).context("make XDG_CONFIG_HOME absolute")?
                }
                _ => home.join(".config"),
            };
            vec![
                (
                    "include.path".to_owned(),
                    xdg_home.join("git/config").to_string_lossy().into_owned(),
                ),
                (
                    "include.path".to_owned(),
                    home.join(".gitconfig").to_string_lossy().into_owned(),
                ),
            ]
        }
    };
    if let Some(include) = extra_global_include {
        let include = std::path::absolute(include)
            .context("make extra session Git config include absolute")?;
        let include = include.to_string_lossy().into_owned();
        if !entries
            .iter()
            .any(|(key, value)| key == "include.path" && value == &include)
        {
            entries.push(("include.path".to_owned(), include));
        }
    }
    // Inherited entries get their own included file. Folding them into this
    // one would lose them the next time it is written, because by then they
    // are gone from the environment. A missing include is ignored, so the
    // include is unconditional.
    let inherited_path = root.join("gitconfig-inherited");
    if std::fs::symlink_metadata(&inherited_path)
        .is_ok_and(|metadata| metadata.file_type().is_symlink())
    {
        bail!(
            "Git configuration {} is a symbolic link",
            inherited_path.display()
        );
    }
    let inherited = take_environment_git_config(environment);
    if !inherited.is_empty() {
        mj_core::config::atomic_write_existing(
            &inherited_path,
            render_git_config(&inherited)?.as_bytes(),
        )?;
        #[cfg(unix)]
        std::fs::set_permissions(&inherited_path, std::fs::Permissions::from_mode(0o600))?;
    }
    entries.push((
        "include.path".to_owned(),
        inherited_path.to_string_lossy().into_owned(),
    ));

    // The empty value clears image and user helpers before the absolute Hel
    // helper is added. Settings later in the file win, so these outrank every
    // included file.
    let helper = format!(
        "!{} auth git-credential",
        mj_core::targets::posix_quote(&paths.wrapper.to_string_lossy())
    );
    for host in ["github.com", "gist.github.com"] {
        let key = format!("credential.https://{host}.helper");
        entries.push((key.clone(), String::new()));
        entries.push((key, helper.clone()));
    }

    mj_core::config::atomic_write_existing(path, render_git_config(&entries)?.as_bytes())?;
    #[cfg(unix)]
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600))?;
    environment.insert("GIT_CONFIG_GLOBAL".into(), path_text);
    Ok(())
}

/// Move inherited `GIT_CONFIG_COUNT` entries out of the environment and into
/// configuration entries. They must not stay behind: a harness that drops only
/// some of those variables would leave Git a count it cannot satisfy, which
/// fails every git command rather than only losing a setting.
pub(crate) fn take_environment_git_config(
    environment: &mut BTreeMap<String, String>,
) -> Vec<(String, String)> {
    let count = match environment.remove("GIT_CONFIG_COUNT") {
        Some(count) => match count.parse::<usize>() {
            Ok(count) => count,
            Err(error) => {
                tracing::warn!(
                    count,
                    %error,
                    "ignoring inherited Git configuration with an unparsable count"
                );
                0
            }
        },
        None => 0,
    };
    let mut entries = Vec::with_capacity(count);
    for index in 0..count {
        let key_name = format!("GIT_CONFIG_KEY_{index}");
        let value_name = format!("GIT_CONFIG_VALUE_{index}");
        match (
            environment.remove(&key_name),
            environment.remove(&value_name),
        ) {
            (Some(key), Some(value)) => entries.push((key, value)),
            // An incomplete pair cannot be recovered, and the session is more
            // useful without it than refusing to start.
            _ => tracing::warn!(
                %key_name,
                %value_name,
                "ignoring an incomplete inherited Git configuration entry"
            ),
        }
    }
    environment.retain(|name, _| {
        !is_indexed_git_config_name(name, "KEY") && !is_indexed_git_config_name(name, "VALUE")
    });
    entries
}

pub(crate) fn is_indexed_git_config_name(name: &str, kind: &str) -> bool {
    name.strip_prefix("GIT_CONFIG_")
        .and_then(|rest| rest.strip_prefix(kind))
        .and_then(|rest| rest.strip_prefix('_'))
        .is_some_and(|index| !index.is_empty() && index.chars().all(|digit| digit.is_ascii_digit()))
}

/// Render entries as a Git configuration file. Keys arrive in the
/// `section.subsection.key` form `GIT_CONFIG_KEY_*` and `git -c` accept.
pub(crate) fn render_git_config(entries: &[(String, String)]) -> Result<String> {
    let mut text = String::from("# Written by Mjolnir for this session; edits are overwritten.\n");
    let mut open_section: Option<String> = None;
    for (key, value) in entries {
        let (section, name) = split_git_config_key(key)?;
        if open_section.as_deref() != Some(section.as_str()) {
            text.push_str(&section);
            text.push('\n');
            open_section = Some(section);
        }
        text.push('\t');
        text.push_str(&name);
        text.push_str(" = ");
        text.push_str(&quote_git_config_value(value)?);
        text.push('\n');
    }
    Ok(text)
}

/// Split a configuration key into its rendered section header and its name.
pub(crate) fn split_git_config_key(key: &str) -> Result<(String, String)> {
    let (section, rest) = key
        .split_once('.')
        .with_context(|| format!("Git configuration key {key:?} names no section"))?;
    let (subsection, name) = match rest.rsplit_once('.') {
        Some((subsection, name)) => (Some(subsection), name),
        None => (None, rest),
    };
    for (part, label) in [(section, "section"), (name, "name")] {
        if part.is_empty()
            || !part
                .chars()
                .all(|character| character.is_ascii_alphanumeric() || character == '-')
        {
            bail!("Git configuration key {key:?} has an unusable {label}");
        }
    }
    let header = match subsection {
        // A subsection name keeps its own quoting rules: only a backslash and
        // a double quote are escapes, so no other character may be encoded.
        Some(subsection) => {
            if let Some(control) = subsection.chars().find(|character| character.is_control()) {
                bail!(
                    "Git configuration key {key:?} has a control character {control:?} in its subsection"
                );
            }
            format!("[{section} \"{}\"]", escape_git_config_text(subsection))
        }
        None => format!("[{section}]"),
    };
    Ok((header, name.to_owned()))
}

pub(crate) fn quote_git_config_value(value: &str) -> Result<String> {
    let mut quoted = String::with_capacity(value.len() + 2);
    quoted.push('"');
    for character in value.chars() {
        match character {
            '\\' => quoted.push_str("\\\\"),
            '"' => quoted.push_str("\\\""),
            '\n' => quoted.push_str("\\n"),
            '\t' => quoted.push_str("\\t"),
            '\u{8}' => quoted.push_str("\\b"),
            // Git has no escape for any other control character.
            control if control.is_control() => {
                bail!("Git configuration value {value:?} has a control character {control:?}")
            }
            plain => quoted.push(plain),
        }
    }
    quoted.push('"');
    Ok(quoted)
}

pub(crate) fn escape_git_config_text(text: &str) -> String {
    text.replace('\\', "\\\\").replace('"', "\\\"")
}
