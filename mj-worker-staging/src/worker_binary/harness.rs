use super::install::copy_profile_entry_within;
use super::*;
use mj_core::targets::SshTrafficClass;

/// The repository paths a worker opens. `session_id` and `container_workspace`
/// identify the session whose workspace is used, which for a sub-agent child is
/// its parent.
pub fn workspace_paths(
    locator: &targets::TargetLocator,
    bundle: &ProjectBundle,
    session_id: &str,
    container_workspace: Option<&Path>,
) -> Result<(String, Vec<String>)> {
    let root = match locator {
        targets::TargetLocator::LocalBare { .. } | targets::TargetLocator::SshHostBare { .. } => {
            bail!("local bare projects use their selected directory")
        }
        targets::TargetLocator::LocalPodman { .. }
        | targets::TargetLocator::LocalDocker { .. }
        | targets::TargetLocator::AppleContainer { .. }
        | targets::TargetLocator::SshPodman { .. }
        | targets::TargetLocator::SshDocker { .. }
        | targets::TargetLocator::SshAppleContainer { .. }
        | targets::TargetLocator::SshNitro { .. } => {
            targets::container_workspace_root(container_workspace)
        }
        targets::TargetLocator::AwsEc2 { workspace, .. }
        | targets::TargetLocator::SshBare { workspace, .. } => workspace.clone(),
    };
    if matches!(locator, targets::TargetLocator::AwsEc2 { .. }) {
        let expected = format!(".local/share/hel/workspaces/{session_id}");
        if root != expected {
            bail!("AWS workspace does not match session")
        }
    }
    let primary = bundle.primary().context("bundle primary is missing")?;
    let primary_path = format!("{root}/{}", primary.destination.to_string_lossy());
    let additional = bundle
        .repositories
        .iter()
        .filter(|repository| repository.id != bundle.primary_repo)
        .map(|repository| format!("{root}/{}", repository.destination.to_string_lossy()))
        .collect();
    Ok((primary_path, additional))
}

/// Stage shown after the worker is reachable and while its ACP bridge becomes
/// ready. Every remaining harness launches through a default launcher that can
/// fetch it, so the stage names the harness being installed.
pub fn bridge_readiness_stage(profile: &HarnessProfile) -> ProvisionStage {
    ProvisionStage::Installing(profile.kind)
}

/// The target-provided launcher used before the worker decides whether to
/// replace it with an exact managed installation.
pub fn bridge_launch(
    harness: mj_core::config::HarnessKind,
    policy: mj_core::config::ExecutionPolicy,
) -> (String, Vec<String>) {
    mj_core::harness_runtime::fallback_launch(harness, policy)
}

pub fn preflight_harness(
    template: &mj_core::config::TargetTemplate,
    profile: &HarnessProfile,
    executor: &impl CommandExecutor,
) -> Result<()> {
    use mj_core::config::TargetTemplate;
    if let TargetTemplate::SshBare { ssh, .. } = template {
        let ssh = SshTarget::from(ssh);
        if ssh.os.is_windows() {
            // A Windows session takes its harness from the host as it is
            // (`HarnessRuntimePolicy::Ambient`), so only Git is checked, after
            // the harness is known to have a Windows launch at all.
            mj_core::harness_runtime::windows_ambient_launch(
                profile.kind,
                mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            )?;
            return execute_checked(
                executor,
                crate::targets::ssh_windows_direct_command(
                    SshTrafficClass::Control,
                    &ssh,
                    &["git".to_owned(), "--version".to_owned()],
                )
                .purpose("preflight remote Git"),
            )
            .map(drop)
            .context("Git is missing or unusable on the Windows target; install Git for Windows");
        }
        execute_checked(executor, crate::targets::ssh_login_script(&ssh,
            "git --version >/dev/null || { echo 'Git is missing or unusable; install Git and, on macOS, the Xcode Command Line Tools on the target' >&2; exit 1; }",
        ).purpose("preflight remote Git"))?;
    }
    if !mj_core::harness_runtime::harness_uses_node_runtime(profile.kind) {
        return Ok(());
    }
    // Only a managed installation downloads Node.js. A daemon container's
    // local sessions run the image's harnesses and never reach this check.
    let managed = match template {
        TargetTemplate::LocalBare => {
            mj_core::placement::local_harness_runtime()
                == mj_core::worker_launch::HarnessRuntimePolicy::Managed
        }
        TargetTemplate::SshBare { .. } => true,
        _ => false,
    };
    if !managed {
        return Ok(());
    }
    // Mjolnir installs its own pinned Node.js when the target has no
    // compatible runtime. The worker performs that download, so the
    // controller only needs to establish that one of the two paths exists
    // before provisioning creates target state.
    let script = node_or_downloader_preflight_script(profile.kind);
    let mut args = if profile.environment.contains_key("PATH") {
        vec![
            "-c".to_owned(),
            format!("export PATH=\"$1\"; {script}"),
            "mj-node-preflight".into(),
            profile.environment["PATH"].clone(),
        ]
    } else {
        vec!["-lc".to_owned(), script.clone()]
    };
    let (command, destination) = match template {
        TargetTemplate::LocalBare => (CommandSpec::new("sh", args), "local host".to_owned()),
        TargetTemplate::SshBare { ssh, .. } => {
            let ssh = SshTarget::from(ssh);
            if profile.environment.contains_key("PATH") {
                args.insert(0, "sh".into());
                (
                    crate::targets::ssh_command(SshTrafficClass::Control, &ssh, args),
                    ssh.destination,
                )
            } else {
                (
                    crate::targets::ssh_login_script(&ssh, &script),
                    ssh.destination,
                )
            }
        }
        _ => unreachable!(),
    };
    let command = command.purpose("preflight managed harness Node.js");
    let output = executor.execute(&command)?;
    if output.status == 0 {
        return Ok(());
    }
    let detail = command_error_detail(&output.stderr);
    let failure = if detail.is_empty() {
        anyhow::anyhow!("{} failed with status {}", command.purpose, output.status)
    } else {
        anyhow::anyhow!(detail)
    };
    Err(failure.context(format!(
        "{} launch preflight failed on {destination}; provide Node.js {}+ with npm and npx on the target PATH, or use a target where Mjolnir's managed runtime can run",
        profile.kind.display_name(),
        mj_core::harness_runtime::harness_node_minimum_version(profile.kind)
    )))
}

fn node_or_downloader_preflight_script(harness: HarnessKind) -> String {
    let minimum = mj_core::harness_runtime::harness_node_minimum_version(harness);
    let installed_node_check = mj_core::harness_runtime::node_version_check_script(minimum);
    let managed_node_check =
        mj_core::harness_runtime::node_version_check_for_script("\"$managed/bin/node\"", minimum);
    format!(
        "if command -v node >/dev/null 2>&1 && {installed_node_check} && command -v npm >/dev/null 2>&1 && npm --version >/dev/null 2>&1 && command -v npx >/dev/null 2>&1 && npx --version >/dev/null 2>&1; then exit 0; fi; managed_target=''; loader=''; system=$(uname -s 2>/dev/null) || system=''; machine=$(uname -m 2>/dev/null) || machine=''; case \"$system:$machine\" in Linux:x86_64) managed_target=linux-x64; loader=/lib64/ld-linux-x86-64.so.2 ;; Linux:aarch64|Linux:arm64) managed_target=linux-arm64; loader=/lib/ld-linux-aarch64.so.1 ;; Darwin:x86_64) managed_target=darwin-x64 ;; Darwin:arm64) managed_target=darwin-arm64 ;; *) echo \"Mjolnir's managed Node.js has no artifact for $system $machine; install Node.js {minimum} or newer with npm and npx on the target PATH\" >&2; exit 127 ;; esac; managed=\"${{XDG_CACHE_HOME:-$HOME/.cache}}/mjolnir/node/node-v{}-$managed_target\"; if [ -x \"$managed/bin/node\" ] && {managed_node_check} && [ -x \"$managed/bin/npm\" ] && \"$managed/bin/npm\" --version >/dev/null 2>&1 && [ -x \"$managed/bin/npx\" ] && \"$managed/bin/npx\" --version >/dev/null 2>&1; then exit 0; fi; if [ -n \"$loader\" ] && [ ! -f \"$loader\" ]; then echo \"Mjolnir's pinned Node.js for this target is a glibc build, but the required program interpreter $loader is missing; install Node.js {minimum} or newer with npm and npx in the target environment\" >&2; exit 127; fi; exit 0",
        mj_core::harness_runtime::NODE_VERSION,
        installed_node_check = installed_node_check,
        managed_node_check = managed_node_check,
        minimum = minimum,
    )
}

pub const MJ_CONTAINER_ENVIRONMENT: &str = "## Mjolnir disposable environment\n\nThis session runs in a disposable Mjolnir container. When the session closes, Mjolnir checkpoints everything in project workspace directories under `/workspace`, including committed work, staged and unstaged changes, and untracked files. Mjolnir then removes the container.\n\nOutside the project workspace directories and any external attachments described below, files (including installed packages, `$HOME`, and `/tmp`) are ephemeral and will be lost. Keep durable results in a project workspace directory, a read-write external attachment, or push them to a remote. External attachments follow their listed access modes and are not included in project workspace checkpoints.\n\nNew workspaces start on their own session branch from the default network fetch remote’s default branch. Local unpublished commits and uncommitted files are not copied. Use normal git push to publish the current branch to the configured network push destination. Closing saves a checkpoint; it does not publish commits or update the original local checkout. Resumed sessions restore their saved work.\n";

fn profile_configuration_entries(harness: HarnessKind) -> Vec<(&'static str, bool)> {
    // Only the files peculiar to a harness are listed per harness. The
    // instruction file and the synced skill directories are the same facts the
    // rest of Hel reads off `HarnessKind`, so they are appended from there
    // rather than repeated in every arm.
    let harness_files: &[(&str, bool)] = match harness {
        mj_core::config::HarnessKind::Muse | mj_core::config::HarnessKind::MuseNative => &[
            ("auth.json", false),
            ("settings.json", false),
            ("trust.json", false),
            ("rules", true),
        ],
        mj_core::config::HarnessKind::Codex => &[
            ("auth.json", false),
            ("config.toml", false),
            ("instructions.md", false),
            ("rules", true),
        ],
        mj_core::config::HarnessKind::Claude => &[
            (".claude.json", false),
            (".credentials.json", false),
            ("settings.json", false),
            ("plugins", true),
        ],
        mj_core::config::HarnessKind::Kimi => &[
            ("credentials", false),
            ("config.toml", false),
            ("device_id", false),
            ("SYSTEM.md", false),
            ("mcp.json", false),
            ("agents", true),
            ("plugins", true),
        ],
        mj_core::config::HarnessKind::Grok => &[
            ("auth.json", false),
            ("config.toml", false),
            ("agent_id", false),
            ("plugins", true),
        ],
        // OpenCode's logins live in its database, not its configuration
        // directory; they are exported below.
        mj_core::config::HarnessKind::OpenCode => {
            &[("opencode.json", false), ("opencode.jsonc", false)]
        }
        mj_core::config::HarnessKind::Antigravity => &[
            ("antigravity-cli/antigravity-oauth-token", false),
            ("antigravity-cli/settings.json", false),
            ("config/projects/default-cli-project.json", false),
        ],
        // Stage only the SDK composition patch, never sessions or credentials.
        // Mjolnir owns the separate home-level patch for subagent policy.
        mj_core::config::HarnessKind::Dsh => {
            &[(mj_core::harness_runtime::DSH_SDK_PROFILE_PATCH_PATH, false)]
        }
        mj_core::config::HarnessKind::Mcode => &[],
    };
    harness_files
        .iter()
        .copied()
        .chain(std::iter::once((harness.agent_instructions_file(), false)))
        .chain(harness.synced_skill_dirs().iter().map(|path| (*path, true)))
        .collect()
}

pub fn profile_configuration_paths(harness: HarnessKind) -> Vec<&'static str> {
    profile_configuration_entries(harness)
        .into_iter()
        .map(|(path, _)| path)
        .collect()
}

const MUSE_MODEL_CATALOG: &str = ".data/muse/model-catalog";

/// The profile kinds that may outlive a session in the receiver's store.
/// Harness configuration, instructions, credentials and new kinds are private
/// unless explicitly declared here or as a staged project-memory root.
pub fn shared_profile_paths(harness: HarnessKind) -> Vec<&'static Path> {
    let asset = match harness {
        HarnessKind::Codex => Some(STAGED_CATALOG_FILE),
        HarnessKind::Muse | HarnessKind::MuseNative => Some(MUSE_MODEL_CATALOG),
        _ => None,
    };
    profile_configuration_entries(harness)
        .into_iter()
        .filter_map(|(path, shared)| shared.then_some(path))
        .chain(asset)
        .map(Path::new)
        .collect()
}

/// The profile's own files only. Outside this module, stage through
/// [`stage_profile_with_catalog`].
pub fn stage_profile(
    profile: &mj_core::config::HarnessProfile,
    skill_sources: &mj_core::skills::SkillSources,
    destination: &Path,
) -> Result<()> {
    let harness = profile.kind;
    let source = profile.home.as_path();
    std::fs::create_dir_all(destination)?;
    let allowlist = profile_configuration_paths(harness);
    // Allowlist entries (and, within each, a copied directory's children) are
    // independent of one another, so copying them concurrently shortens the
    // stage step for profiles with large skills/plugins trees.
    // What the harness maintains itself inside an allowlisted entry, such as
    // the skills Claude Code syncs from the user's claude.ai account, stays
    // behind: the harness provisions its own copy in the session home.
    let harness_owned = harness
        .harness_owned_skill_paths()
        .iter()
        .map(|owned| source.join(owned))
        .collect::<Vec<_>>();
    allowlist.par_iter().try_for_each(|name| -> Result<()> {
        if harness.synced_skill_dirs().contains(name) {
            return Ok(());
        }
        let from = source.join(name);
        if from.exists() {
            copy_profile_entry_except(&from, &destination.join(name), &harness_owned)?;
        }
        Ok(())
    })?;
    if harness == HarnessKind::Mcode {
        std::fs::write(
            destination.join("config.yaml"),
            "minimax_api:\n  apiKey: '${MINIMAX_API_KEY}'\nminimaxModelSource: minimax_api_key\ndefaultModel: minimax_api/MiniMax-M4\n",
        )?;
        let preferences = destination.join("preferences");
        std::fs::create_dir_all(&preferences)?;
        std::fs::write(
            preferences.join("mcode-region.json"),
            r#"{"version":1,"regions":{"prod":"en"},"updatedAtMs":0}"#,
        )?;
    }
    stage_layered_skills(harness, skill_sources, destination)?;
    strip_staged_refresh_token(harness, destination)?;
    // `codex app-server` refuses `--profile`, so a Codex profile overlay
    // reaches the session already layered into the staged `config.toml`.
    if profile.codex_profile.is_some()
        && let Some(config) = profile.codex_config()?
    {
        std::fs::write(destination.join("config.toml"), config).with_context(|| {
            format!(
                "stage Codex configuration {}",
                profile.describe_codex_config()
            )
        })?;
    }
    if harness == mj_core::config::HarnessKind::OpenCode
        && let Some(logins) = crate::opencode_logins::profile_logins(profile)?
    {
        mj_core::config::atomic_write(&destination.join(harness.credential_file_name()), &logins)
            .context("stage OpenCode logins")?;
    }
    // `muse serve` never fetches its model list: it reads the list the
    // person's own `muse` last saved in its data directory, and without one
    // offers only its built-in model. A staged home starts with empty data, so
    // it gets that saved list.
    if harness.is_muse() {
        let catalog = harness
            .nested_data_dir(source)
            .expect("Muse has an XDG home")
            .join("model-catalog");
        if catalog.exists() {
            copy_profile_entry(&catalog, &destination.join(MUSE_MODEL_CATALOG))?;
        }
    }
    Ok(())
}

/// Copy both user skill layers while retaining file permissions and large assets.
fn stage_layered_skills(
    harness: mj_core::config::HarnessKind,
    sources: &mj_core::skills::SkillSources,
    destination: &Path,
) -> Result<()> {
    for dir in harness.synced_skill_dirs() {
        let harness_dir = sources.harness_home.as_ref().map(|home| home.join(dir));
        let overridden = match &harness_dir {
            Some(root) => mj_core::skills::harness_overridden_skill_names(harness, dir, root)?,
            None => Default::default(),
        };
        let prefix = format!("{dir}/");
        let owned: Vec<_> = harness
            .harness_owned_skill_paths()
            .iter()
            .filter_map(|path| path.strip_prefix(&prefix))
            .collect();
        let mut layers = Vec::new();
        if *dir == "skills"
            && let Some(shared) = sources.shared_dir.as_ref()
        {
            layers.push((shared.as_path(), true));
        }
        if let Some(root) = harness_dir.as_deref() {
            layers.push((root, false));
        }
        for (root, shared) in layers {
            if !std::fs::metadata(root).is_ok_and(|metadata| metadata.is_dir()) {
                continue;
            }
            let excluded: Vec<_> = owned.iter().map(|name| root.join(name)).collect();
            let mut entered = std::collections::HashSet::new();
            entered.insert(
                std::fs::canonicalize(root)
                    .with_context(|| format!("resolve skills directory {}", root.display()))?,
            );
            for child in std::fs::read_dir(root)
                .with_context(|| format!("list skills directory {}", root.display()))?
            {
                let child = child?;
                let name = child.file_name();
                if name.to_str().is_some_and(|text| owned.contains(&text))
                    || (shared && overridden.contains(&name))
                {
                    continue;
                }
                copy_profile_entry_within(
                    &child.path(),
                    &destination.join(dir).join(name),
                    &entered,
                    &excluded,
                )?;
            }
        }
    }
    Ok(())
}

/// Every staged copy of a login is made here (sessions, reviewers, sub-agents
/// and capability probes), so this is where a harness copy loses the refresh
/// token that only the daemon may spend (#1490).
pub fn strip_staged_refresh_token(
    harness: mj_core::config::HarnessKind,
    destination: &Path,
) -> Result<()> {
    if !harness.copies_omit_refresh_token() {
        return Ok(());
    }
    let path = destination.join(harness.credential_file_name());
    let bytes = match mj_core::regular_file::read_regular_file(&path)
        .with_context(|| format!("read staged login {}", path.display()))?
    {
        mj_core::regular_file::RegularFile::Bytes(bytes) => bytes,
        mj_core::regular_file::RegularFile::Absent => return Ok(()),
        mj_core::regular_file::RegularFile::NotRegular => {
            bail!("staged login {} is not a regular file", path.display())
        }
    };
    let copy = mj_core::credentials::credential_copy_for_harness(harness, &bytes);
    if copy.as_ref() != bytes.as_slice() {
        mj_core::credentials::write_credential_file(harness, &path, &copy).with_context(|| {
            format!(
                "remove the refresh token from staged login {}",
                path.display()
            )
        })?;
    }
    Ok(())
}

/// Stage `profile` into `destination` for one harness run, together with the
/// model catalog of its Codex provider. Every staged copy outside this module
/// goes through here, so a session, a reviewer and a capability probe all
/// offer the same models: a reviewer staged without the catalog offered
/// OpenAI's built-in model names on a DeepSeek profile (#1320).
pub fn stage_profile_with_catalog(
    profile_id: &str,
    profile: &mj_core::config::HarnessProfile,
    skill_sources: &mj_core::skills::SkillSources,
    destination: &Path,
    fetch: CatalogFetch<'_>,
    cache: &dyn CatalogCache,
) -> Result<()> {
    stage_profile(profile, skill_sources, destination)?;
    stage_codex_catalog(profile_id, profile, destination, fetch, cache)
}
