//! Install-aware startup update checks for `mj`.
//!
//! Mjolnir reaches users through several channels — the curl release
//! installer, the npm package, the Homebrew tap, and crates.io — and each
//! channel publishes its "latest" somewhere else. This module decides how
//! the running binary was installed, asks that channel whether a newer
//! release exists, and (in [`check_prompt_and_apply`]) asks the
//! user before changing anything. npm and Homebrew upgrades delegate to the
//! package manager; release installs self-replace; cargo and npx installs only
//! print the command, because a live `cargo install` rebuild or a nested
//! `npx` run is not something to start from inside mj.

use mj_core::hex::lower_hex;
use std::ffi::OsString;
use std::io::{self, BufRead, Cursor, IsTerminal, Read, Write};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};
use chrono::Utc;
use flate2::read::GzDecoder;
use semver::Version;
use serde::Deserialize;
use sha2::{Digest, Sha256};

use mj_core::config::{DaemonConfig, DaemonRuntime, Implementation, config_path};
use mj_core::github_rate_limit::github_rate_limit_retry_at;

const LATEST_RELEASE_URL: &str = "https://api.github.com/repos/BrokkAi/mjolnir/releases/latest";
const NPM_LATEST_URL: &str = "https://registry.npmjs.org/@brokkai%2Fmjolnir/latest";
const HOMEBREW_FORMULA_URL: &str =
    "https://raw.githubusercontent.com/BrokkAi/homebrew-tap/main/Formula/mjolnir.rb";
const BIN_NAME: &str = "mj";
const WINDOWS_BIN_NAME: &str = "mj.exe";
const VOICE_WORKER_NAME: &str = "mj-voice-worker";
const UPDATE_LOCK_NAME: &str = ".mj-self-update.lock";
// Shared with install.ps1, which also sweeps these files.
const REPLACED_PREFIX: &str = ".mj-replaced-";
const NPM_MANAGED_ENV: &str = "MJOLNIR_MANAGED_BY_NPM";
const NPX_MANAGED_ENV: &str = "MJOLNIR_MANAGED_BY_NPX";
const HOMEBREW_MANAGED_ENV: &str = "MJOLNIR_MANAGED_BY_HOMEBREW";
const NO_UPDATE_CHECK_ENV: &str = "MJOLNIR_NO_UPDATE_CHECK";
/// The build this binary is. The Go port's copy of this module says `Go`.
const RUNNING_IMPLEMENTATION: Implementation = Implementation::Rust;
const INSTALL_SCRIPT_URL: &str =
    "https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh";

/// The endpoints a channel consults, grouped so loopback tests can point
/// every fetch at a local server instead of the real registries.
#[derive(Debug, Clone)]
struct UpdateSources {
    latest_release: String,
    npm_latest: String,
    homebrew_formula: String,
    cargo_index: String,
}

impl Default for UpdateSources {
    fn default() -> Self {
        Self {
            latest_release: LATEST_RELEASE_URL.to_string(),
            npm_latest: NPM_LATEST_URL.to_string(),
            homebrew_formula: HOMEBREW_FORMULA_URL.to_string(),
            cargo_index: CARGO_INDEX_URL.to_string(),
        }
    }
}

/// How the running `mj` binary was installed. Decides both where the latest
/// version is published and who is allowed to replace the binary: package
/// managers own their trees, so upgrades there run the manager's own
/// command, while a release install can be replaced in place.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum InstallMethod {
    Npm,
    Npx,
    Homebrew,
    Cargo { voice_worker: bool },
    Direct,
}

impl InstallMethod {
    /// Detects the install method from the launcher-declared environment
    /// markers, falling back to executable-path forensics. The markers are
    /// set by `npm/launcher/mj.js` and the Homebrew formula's wrapper script.
    fn current() -> Self {
        Self::detect(
            |name| std::env::var_os(name),
            std::env::current_exe().ok().as_deref(),
        )
    }

    fn detect<F>(env: F, exe: Option<&Path>) -> Self
    where
        F: Fn(&str) -> Option<OsString>,
    {
        if env(NPX_MANAGED_ENV).is_some() {
            return Self::Npx;
        }
        if env(NPM_MANAGED_ENV).is_some() {
            return Self::Npm;
        }
        if env(HOMEBREW_MANAGED_ENV).is_some() {
            return Self::Homebrew;
        }
        exe.map_or(Self::Direct, |exe| {
            install_method_from_exe(exe, env!("CARGO_PKG_VERSION"))
        })
    }

    /// The command a person would run to upgrade through this channel. Used
    /// verbatim for the notice-only channels and as the basis for the
    /// delegated upgrade of npm and Homebrew.
    fn update_command(&self) -> Option<String> {
        match self {
            Self::Npm => Some("npm install -g @brokkai/mjolnir@latest".to_string()),
            Self::Npx => Some("npx -y @brokkai/mjolnir@latest".to_string()),
            Self::Homebrew => Some("brew upgrade --formula brokkai/tap/mjolnir".to_string()),
            Self::Cargo { voice_worker: true } => {
                Some("cargo install --locked brokk-mjolnir brokk-mj-voice-worker".to_string())
            }
            Self::Cargo {
                voice_worker: false,
            } => Some("cargo install --locked brokk-mjolnir".to_string()),
            Self::Direct => None,
        }
    }

    fn channel_name(&self) -> &'static str {
        match self {
            Self::Npm | Self::Npx => "npm",
            Self::Homebrew => "Homebrew",
            Self::Cargo { .. } => "crates.io",
            Self::Direct => "GitHub Releases",
        }
    }
}

fn install_method_from_exe(exe_path: &Path, current_version: &str) -> InstallMethod {
    if is_homebrew_executable(exe_path) {
        return InstallMethod::Homebrew;
    }
    if is_npm_bundle_executable(exe_path) {
        return InstallMethod::Npm;
    }

    let Some(install_root) = cargo_install_root(exe_path, current_version) else {
        return InstallMethod::Direct;
    };
    InstallMethod::Cargo {
        voice_worker: cargo_install_recorded(
            &install_root,
            "brokk-mj-voice-worker",
            None,
            VOICE_WORKER_NAME,
        ),
    }
}

fn is_homebrew_executable(exe_path: &Path) -> bool {
    let components = path_text_components(exe_path);
    components
        .windows(2)
        .any(|pair| pair == ["Cellar", "mjolnir"])
}

/// Recognizes an npm bundle binary even when the launcher's marker is
/// missing: without this, an env-less npm install would be misread as a
/// direct install and the self-replace path would write inside
/// `node_modules`, corrupting npm's package database.
fn is_npm_bundle_executable(exe_path: &Path) -> bool {
    let components = path_text_components(exe_path);
    components
        .windows(2)
        .any(|pair| pair == ["node_modules", "@brokkai"])
}

fn path_text_components(exe_path: &Path) -> Vec<&str> {
    exe_path
        .components()
        .filter_map(|component| component.as_os_str().to_str())
        .collect()
}

fn cargo_install_root(exe_path: &Path, current_version: &str) -> Option<PathBuf> {
    let canonical_exe = exe_path.canonicalize().ok()?;
    let bin_dir = canonical_exe.parent()?;
    if bin_dir.file_name()? != "bin" {
        return None;
    }
    let install_root = bin_dir.parent()?;
    cargo_install_recorded(
        install_root,
        "brokk-mjolnir",
        Some(current_version),
        BIN_NAME,
    )
    .then(|| install_root.to_path_buf())
}

fn cargo_install_recorded(
    install_root: &Path,
    package: &str,
    version: Option<&str>,
    binary: &str,
) -> bool {
    cargo_json_install_recorded(install_root, package, version, binary)
        || cargo_toml_install_recorded(install_root, package, version, binary)
}

fn cargo_json_install_recorded(
    install_root: &Path,
    package: &str,
    version: Option<&str>,
    binary: &str,
) -> bool {
    let Ok(raw) = std::fs::read_to_string(install_root.join(".crates2.json")) else {
        return false;
    };
    let Ok(manifest) = serde_json::from_str::<serde_json::Value>(&raw) else {
        return false;
    };
    manifest
        .get("installs")
        .and_then(serde_json::Value::as_object)
        .is_some_and(|installs| {
            installs.iter().any(|(source, record)| {
                cargo_source_matches(source, package, version)
                    && record
                        .get("bins")
                        .and_then(serde_json::Value::as_array)
                        .is_some_and(|bins| {
                            cargo_bins_contain(bins.iter().filter_map(|name| name.as_str()), binary)
                        })
            })
        })
}

fn cargo_toml_install_recorded(
    install_root: &Path,
    package: &str,
    version: Option<&str>,
    binary: &str,
) -> bool {
    let Ok(raw) = std::fs::read_to_string(install_root.join(".crates.toml")) else {
        return false;
    };
    let Ok(manifest) = raw.parse::<toml::Value>() else {
        return false;
    };
    manifest
        .get("v1")
        .and_then(toml::Value::as_table)
        .is_some_and(|installs| {
            installs.iter().any(|(source, bins)| {
                cargo_source_matches(source, package, version)
                    && bins.as_array().is_some_and(|bins| {
                        cargo_bins_contain(bins.iter().filter_map(|name| name.as_str()), binary)
                    })
            })
        })
}

fn cargo_bins_contain<'a>(mut names: impl Iterator<Item = &'a str>, binary: &str) -> bool {
    names.any(|name| name == binary || name.strip_suffix(".exe") == Some(binary))
}

fn cargo_source_matches(source: &str, package: &str, version: Option<&str>) -> bool {
    let Some(rest) = source
        .strip_prefix(package)
        .and_then(|rest| rest.strip_prefix(' '))
    else {
        return false;
    };
    let Some(recorded_version) = rest.split_whitespace().next() else {
        return false;
    };
    version.is_none_or(|expected| recorded_version == expected)
}

/// An upgrade that the running process can perform itself: the release
/// archive and its checksum sidecar, ready to download.
#[derive(Debug, Clone, PartialEq, Eq)]
struct UpdateInfo {
    version: Version,
    tag: String,
    /// The build the archive holds: the running one for an upgrade, the
    /// other one for a switch.
    implementation: Implementation,
    asset: ReleaseAsset,
    checksum_asset: ReleaseAsset,
}

/// What a channel reports. `Managed` upgrades delegate to the package
/// manager; `Direct` upgrades replace the running binary from the release
/// archive. `Switch` installs the other build because Settings ask for it,
/// and `SwitchUnavailable` says why that cannot happen yet.
#[derive(Debug, Clone, PartialEq, Eq)]
enum AvailableUpdate {
    Managed {
        version: Version,
        method: InstallMethod,
    },
    Direct(UpdateInfo),
    Switch(UpdateInfo),
    SwitchUnavailable(String),
}

#[derive(Debug, Clone, Deserialize, PartialEq, Eq)]
struct GitHubRelease {
    tag_name: String,
    #[serde(default)]
    assets: Vec<ReleaseAsset>,
}

#[derive(Debug, Clone, Deserialize, PartialEq, Eq)]
struct ReleaseAsset {
    name: String,
    browser_download_url: String,
}

#[derive(Debug, Deserialize)]
struct NpmLatest {
    version: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct Platform {
    os_family: &'static str,
    arch: &'static str,
    rust_target: String,
}

/// Fetches what the running install's channel offers: the newest release of
/// the `wanted` build when that is not the `running` one and the channel can
/// install it, otherwise an upgrade of the running build, or `None` when the
/// channel is not ahead of the running version.
async fn latest_update(
    sources: &UpdateSources,
    method: &InstallMethod,
    running: Implementation,
    wanted: Implementation,
) -> Result<Option<AvailableUpdate>> {
    let current = parse_version(env!("CARGO_PKG_VERSION"))
        .with_context(|| format!("parse current version {}", env!("CARGO_PKG_VERSION")))?;
    if *method == InstallMethod::Direct {
        let release = fetch_latest_release(sources)
            .await
            .context("fetch latest mj release")?;
        return update_from_release(&release, &current, &current_platform()?, running, wanted);
    }

    let latest = fetch_latest_managed_version(sources, method).await?;
    if latest > current {
        return Ok(Some(AvailableUpdate::Managed {
            version: latest,
            method: method.clone(),
        }));
    }
    Ok((wanted != running).then(|| {
        AvailableUpdate::SwitchUnavailable(managed_switch_notice(running, wanted, method))
    }))
}

/// Why a package-manager install cannot switch builds, and how to get the
/// other one. npm and Homebrew own their files, so mj never replaces them.
fn managed_switch_notice(
    running: Implementation,
    wanted: Implementation,
    method: &InstallMethod,
) -> String {
    format!(
        "Settings ask for the {} build, but this mj came from {}, which installs only the {} build. \
         Install the {} build with: curl -fsSL {INSTALL_SCRIPT_URL} | MJOLNIR_IMPLEMENTATION={} bash",
        wanted.label(),
        method.channel_name(),
        running.label(),
        wanted.label(),
        implementation_key(wanted),
    )
}

/// The line printed before a switch downloads anything.
fn switch_announcement(
    update: &UpdateInfo,
    running: Implementation,
    current_version: &str,
) -> String {
    format!(
        "mj: Settings ask for the {} build; replacing mj {current_version} ({}) with mj {} ({}).",
        update.implementation.label(),
        running.label(),
        update.version,
        update.implementation.label(),
    )
}

/// What a direct install does with the newest release: switch to the
/// `wanted` build when Settings ask for the other one and the release
/// carries it, otherwise upgrade the running build. A switch never goes to
/// an older release: that would downgrade the daemon and store.
fn update_from_release(
    release: &GitHubRelease,
    current: &Version,
    platform: &Platform,
    running: Implementation,
    wanted: Implementation,
) -> Result<Option<AvailableUpdate>> {
    let mut unavailable = None;
    if wanted != running {
        let latest = parse_version(&release.tag_name)
            .with_context(|| format!("parse release tag {}", release.tag_name))?;
        let staying = format!("mj {current} stays on the {} build", running.label());
        if release_archive_name(wanted, &release.tag_name, platform).is_none() {
            unavailable = Some(format!(
                "Settings ask for the {} build, which is not published for {}/{}; {staying}.",
                wanted.label(),
                platform.os_family,
                platform.arch
            ));
        } else if latest < *current {
            unavailable = Some(format!(
                "Settings ask for the {} build, but the newest release ({}) is older than this mj; {staying}.",
                wanted.label(),
                release.tag_name
            ));
        } else {
            match release_archive(release, wanted, platform)? {
                Some((asset, checksum_asset)) => {
                    return Ok(Some(AvailableUpdate::Switch(UpdateInfo {
                        version: latest,
                        tag: release.tag_name.clone(),
                        implementation: wanted,
                        asset,
                        checksum_asset,
                    })));
                }
                None => {
                    unavailable = Some(format!(
                        "Settings ask for the {} build, but release {} has none for {}/{}; {staying} until a release does.",
                        wanted.label(),
                        release.tag_name,
                        platform.os_family,
                        platform.arch
                    ));
                }
            }
        }
    }
    // Upgrading the running build meanwhile keeps it current; the restarted
    // build asks again and reports why the switch is still waiting.
    match update_info_from_release(release, current, platform, running)? {
        Some(update) => Ok(Some(AvailableUpdate::Direct(update))),
        None => Ok(unavailable.map(AvailableUpdate::SwitchUnavailable)),
    }
}

/// The value of `advanced.implementation` that asks for `implementation`,
/// which is also what `install.sh` reads from `MJOLNIR_IMPLEMENTATION`.
fn implementation_key(implementation: Implementation) -> &'static str {
    match implementation {
        Implementation::Rust => "rust",
        Implementation::Go => "go",
    }
}

async fn fetch_latest_release(sources: &UpdateSources) -> Result<GitHubRelease> {
    let url = &sources.latest_release;
    let client = http_client(Duration::from_secs(5))?;
    let mut response = client
        .get(url)
        .send()
        .await
        .with_context(|| format!("GET {url}"))?;
    if is_github_api_url(url)
        && github_rate_limit_retry_at(response.status(), response.headers(), Utc::now()).is_some()
    {
        response = retry_with_github_credential(&client, url, response.status()).await?;
    }
    let body = success_text(url, response).await?;
    serde_json::from_str(&body).context("parse release body")
}

/// Whether `url` is GitHub's API over HTTPS, the only place the user's GitHub
/// credential may be sent.
fn is_github_api_url(url: &str) -> bool {
    reqwest::Url::parse(url)
        .is_ok_and(|url| url.scheme() == "https" && url.host_str() == Some("api.github.com"))
}

/// Anonymous GitHub API calls share a limit of 60 an hour per IP address,
/// which a shared NAT exhausts quickly. Only a lookup that limit refused
/// borrows the credential the daemon uses (`GH_TOKEN`, `GITHUB_TOKEN`, or the
/// GitHub CLI login): an ordinary launch never runs `gh`, and a stale token
/// cannot break a check that works without one. The token goes in a header
/// marked sensitive, never in a URL, an error, or a log line.
async fn retry_with_github_credential(
    client: &reqwest::Client,
    url: &str,
    anonymous_status: reqwest::StatusCode,
) -> Result<reqwest::Response> {
    let Some(credential) = crate::github_credential::controller_github_credential().await else {
        bail!(
            "GitHub's anonymous rate limit is used up; run `gh auth login` or set GH_TOKEN \
             so mj checks with your account (HTTP {anonymous_status})"
        );
    };
    let source = credential.source;
    let mut authorization =
        reqwest::header::HeaderValue::from_str(&format!("Bearer {}", credential.token))
            .with_context(|| format!("the GitHub token from {source} is not a valid header"))?;
    authorization.set_sensitive(true);
    let response = client
        .get(url)
        .header(reqwest::header::AUTHORIZATION, authorization)
        .send()
        .await
        .with_context(|| format!("GET {url} with the GitHub token from {source}"))?;
    let status = response.status();
    if status == reqwest::StatusCode::UNAUTHORIZED {
        bail!("GitHub rejected the token from {source}; refresh or unset it (HTTP {status})");
    }
    if github_rate_limit_retry_at(status, response.headers(), Utc::now()).is_some() {
        bail!("GitHub's rate limit is used up for the token from {source} too (HTTP {status})");
    }
    Ok(response)
}

async fn fetch_latest_managed_version(
    sources: &UpdateSources,
    method: &InstallMethod,
) -> Result<Version> {
    match method {
        InstallMethod::Npm | InstallMethod::Npx => {
            let body = fetch_text(&sources.npm_latest)
                .await
                .context("fetch latest npm package")?;
            let latest: NpmLatest = serde_json::from_str(&body).context("parse npm metadata")?;
            parse_version(&latest.version).context("parse latest npm version")
        }
        InstallMethod::Homebrew => {
            let body = fetch_text(&sources.homebrew_formula)
                .await
                .context("fetch Homebrew formula")?;
            parse_homebrew_formula_version(&body)
        }
        InstallMethod::Cargo { .. } => {
            // crates.io installs are notice-only, but the notice still needs
            // to know whether anything newer exists. The sparse index lists
            // every published version, yanked ones included-and-skipped.
            let body = fetch_text(&sources.cargo_index)
                .await
                .context("fetch crates.io index entry")?;
            parse_cargo_index_version(&body)
        }
        InstallMethod::Direct => anyhow::bail!("direct installs use GitHub release metadata"),
    }
}

const CARGO_INDEX_URL: &str = "https://index.crates.io/br/ok/brokk-mjolnir";

fn http_client(timeout: Duration) -> Result<reqwest::Client> {
    reqwest::Client::builder()
        .timeout(timeout)
        .user_agent(concat!("mj/", env!("CARGO_PKG_VERSION")))
        .build()
        .context("build http client")
}

async fn fetch_text(url: &str) -> Result<String> {
    let response = http_client(Duration::from_secs(5))?
        .get(url)
        .send()
        .await
        .with_context(|| format!("GET {url}"))?;
    success_text(url, response).await
}

async fn success_text(url: &str, response: reqwest::Response) -> Result<String> {
    let status = response.status();
    ensure!(status.is_success(), "GET {url}: HTTP {status}");
    response.text().await.with_context(|| format!("read {url}"))
}

fn parse_homebrew_formula_version(formula: &str) -> Result<Version> {
    let raw = formula
        .lines()
        .map(str::trim)
        .find_map(|line| line.strip_prefix("version \"")?.strip_suffix('"'))
        .ok_or_else(|| anyhow::anyhow!("Homebrew formula has no version"))?;
    parse_version(raw).context("parse Homebrew formula version")
}

fn parse_cargo_index_version(index: &str) -> Result<Version> {
    let mut latest: Option<Version> = None;
    for line in index.lines().filter(|line| !line.trim().is_empty()) {
        let entry: CargoIndexEntry =
            serde_json::from_str(line).context("parse crates.io index entry")?;
        if entry.yanked {
            continue;
        }
        let version = parse_version(&entry.vers).context("parse crates.io package version")?;
        if latest.as_ref().is_none_or(|current| version > *current) {
            latest = Some(version);
        }
    }
    latest.ok_or_else(|| anyhow::anyhow!("crates.io index has no published versions"))
}

#[derive(Debug, Deserialize)]
struct CargoIndexEntry {
    vers: String,
    #[serde(default)]
    yanked: bool,
}

fn update_info_from_release(
    release: &GitHubRelease,
    current: &Version,
    platform: &Platform,
    running: Implementation,
) -> Result<Option<UpdateInfo>> {
    let latest = parse_version(&release.tag_name)
        .with_context(|| format!("parse release tag {}", release.tag_name))?;
    if latest <= *current {
        return Ok(None);
    }
    let Some((asset, checksum_asset)) = release_archive(release, running, platform)? else {
        // The Go build is published for fewer platforms, and a release can
        // leave it out when it failed its checks. Nothing newer of this
        // build exists, which is not an error.
        tracing::info!(
            release = release.tag_name,
            os = platform.os_family,
            arch = platform.arch,
            "the newest release has no {} build for this platform",
            running.label()
        );
        return Ok(None);
    };
    Ok(Some(UpdateInfo {
        version: latest,
        tag: release.tag_name.clone(),
        implementation: running,
        asset,
        checksum_asset,
    }))
}

/// The archive of `implementation` for `platform` in `release` and its
/// checksum sidecar, or `None` when the release does not carry that build.
/// The Rust build is published for every platform, so its absence is an
/// error; the Go build's is not.
fn release_archive(
    release: &GitHubRelease,
    implementation: Implementation,
    platform: &Platform,
) -> Result<Option<(ReleaseAsset, ReleaseAsset)>> {
    let find = |name: &str| {
        release
            .assets
            .iter()
            .find(|asset| asset.name == name)
            .cloned()
    };
    let Some(name) = release_archive_name(implementation, &release.tag_name, platform) else {
        return Ok(None);
    };
    let Some(asset) = find(&name) else {
        if implementation == Implementation::Rust {
            bail!(
                "no mj archive found for target {}; available assets: {}",
                platform.rust_target,
                release
                    .assets
                    .iter()
                    .filter(|asset| !asset.name.ends_with(".sha256"))
                    .map(|asset| asset.name.as_str())
                    .collect::<Vec<_>>()
                    .join(", ")
            );
        }
        return Ok(None);
    };
    let checksum_name = format!("{name}.sha256");
    let checksum_asset = find(&checksum_name).ok_or_else(|| {
        anyhow::anyhow!(
            "release {} is missing required checksum asset {checksum_name}",
            release.tag_name
        )
    })?;
    Ok(Some((asset, checksum_asset)))
}

/// The name of `implementation`'s archive for `platform` in the release
/// tagged `tag`, or `None` when that build is not published for the
/// platform. Rust names end in the Rust target triple. Go names carry none,
/// because every Rust updater since 2.0 and `install.sh` take the first
/// `brokk-mjolnir-*` asset ending in `-<triple>.tar.gz`: a Go archive named
/// that way would turn existing Rust installs into Go ones.
fn release_archive_name(
    implementation: Implementation,
    tag: &str,
    platform: &Platform,
) -> Option<String> {
    match implementation {
        Implementation::Rust => Some(format!(
            "brokk-mjolnir-{tag}-{}{}",
            platform.rust_target,
            platform_archive_ext(platform)
        )),
        Implementation::Go => {
            if !implementation.published_for(platform.os_family, platform.arch) {
                return None;
            }
            let arch = if platform.arch == "aarch64" {
                "arm64"
            } else {
                "amd64"
            };
            Some(format!("brokk-mjolnir-go-{tag}-linux-{arch}.tar.gz"))
        }
    }
}

fn platform_archive_ext(platform: &Platform) -> &'static str {
    if platform.os_family == "windows" {
        ".zip"
    } else {
        ".tar.gz"
    }
}

fn current_platform() -> Result<Platform> {
    let arch = match std::env::consts::ARCH {
        "x86_64" => "x86_64",
        "aarch64" | "arm64" => "aarch64",
        other => anyhow::bail!("unsupported CPU architecture: {other}"),
    };
    let (os_family, rust_os) = match std::env::consts::OS {
        "android" => ("android", "linux-android"),
        "macos" => ("macos", "apple-darwin"),
        "linux" => ("linux", "unknown-linux-gnu"),
        "windows" => ("windows", "pc-windows-msvc"),
        other => anyhow::bail!("unsupported OS: {other}"),
    };

    Ok(Platform {
        os_family,
        arch,
        rust_target: format!("{arch}-{rust_os}"),
    })
}

fn parse_version(raw: &str) -> Result<Version> {
    Version::parse(raw.trim_start_matches('v')).with_context(|| format!("parse version {raw}"))
}

/// What the startup check decided. A successful upgrade never produces a
/// value: the process re-execs into the new binary.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StartupUpdateOutcome {
    /// The check did not run (debug build, non-interactive, or disabled).
    Skipped,
    UpToDate,
    /// The channel only allows announcing the upgrade command; the user must
    /// run it themselves. Carries the announcement.
    Notified(String),
    Declined,
    /// The check, the prompt, or the upgrade failed and this version keeps
    /// running. Carries the short notice; the full error is in the log.
    Failed(String),
}

/// What the dashboard's notice bar says about this launch's update. Nothing
/// is printed before the dashboard starts: a line left on the terminal while
/// startup continues reads as though mj stopped.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StartupUpdateNotice {
    Available(String),
    Failed(String),
}

impl StartupUpdateOutcome {
    /// The bar has one line, so the notice leads with the innermost cause,
    /// which says what went wrong and what to do; the request chain around it
    /// goes to the log.
    fn failed(what: &str, error: &anyhow::Error) -> Self {
        tracing::warn!(error = format!("{error:#}"), "{what} failed");
        Self::Failed(format!(
            "{what} failed: {}. Still running mj {}.",
            error.root_cause(),
            env!("CARGO_PKG_VERSION")
        ))
    }

    pub fn dashboard_notice(self) -> Option<StartupUpdateNotice> {
        match self {
            Self::Notified(notice) => Some(StartupUpdateNotice::Available(notice)),
            Self::Failed(notice) => Some(StartupUpdateNotice::Failed(notice)),
            Self::Skipped | Self::UpToDate | Self::Declined => None,
        }
    }
}

/// Checks the running install's channel for a newer release, asks before
/// changing anything, and on consent performs the upgrade:
///
/// - npm installs run `npm install -g @brokkai/mjolnir@latest` and Homebrew
///   installs run `brew update` followed by
///   `brew upgrade --formula brokkai/tap/mjolnir`; mj never writes into
///   `node_modules` or the Cellar itself, because those trees belong to the
///   package managers.
/// - release installs download the archive, verify its SHA-256 sidecar,
///   update the controller and every bundled application helper, and restart.
/// - npx and cargo installs are notice-only.
///
/// When Settings ask for the other build (`advanced.implementation`), a
/// release install switches to that build of the newest release without
/// asking, because the setting is the person's answer; the restarted build's
/// ordinary startup then replaces the daemon, being the newer file of the
/// same release. Package-manager installs say how to install it instead.
///
/// Runs on every interactive startup before the daemon or dashboard starts.
/// The version fetch is time-boxed, and interactive package-manager runs share
/// the terminal like any foreground command, so this must never be called
/// from a UI render path.
pub async fn check_prompt_and_apply() -> StartupUpdateOutcome {
    // Developers running debug builds upgrade those builds themselves.
    if cfg!(debug_assertions)
        || !io::stdin().is_terminal()
        || !io::stdout().is_terminal()
        || std::env::var_os(NO_UPDATE_CHECK_ENV).is_some()
    {
        return StartupUpdateOutcome::Skipped;
    }

    let method = InstallMethod::current();
    let wanted = configured_implementation();

    let update = match latest_update(
        &UpdateSources::default(),
        &method,
        RUNNING_IMPLEMENTATION,
        wanted,
    )
    .await
    {
        Ok(Some(update)) => update,
        Ok(None) => return StartupUpdateOutcome::UpToDate,
        // A broken check must never keep someone out of mj.
        Err(error) => return StartupUpdateOutcome::failed("Update check", &error),
    };

    let ssh_host = configured_ssh_daemon_host();
    let ssh_host = ssh_host.as_deref();
    match update {
        AvailableUpdate::Direct(update) => {
            match prompt_for_update(&update.version, &InstallMethod::Direct, ssh_host) {
                Ok(true) => {}
                Ok(false) => return StartupUpdateOutcome::Declined,
                Err(error) => return StartupUpdateOutcome::failed("Upgrade prompt", &error),
            }
            // The success path restarts and never returns; reaching the end
            // means the upgrade failed and the current process lives on.
            match download_apply_and_restart(&update).await {
                Ok(()) => StartupUpdateOutcome::Skipped,
                Err(error) => StartupUpdateOutcome::failed("Upgrade", &error),
            }
        }
        AvailableUpdate::Switch(update) => {
            // The setting answers for the build, not for a newer release: a
            // daemon over SSH must be upgraded too before this client can
            // connect to it, so that case asks first as any upgrade does.
            let newer = parse_version(env!("CARGO_PKG_VERSION"))
                .map_or(true, |current| update.version > current);
            if ssh_host.is_some() && newer {
                match prompt_for_update(&update.version, &InstallMethod::Direct, ssh_host) {
                    Ok(true) => {}
                    Ok(false) => return StartupUpdateOutcome::Declined,
                    Err(error) => return StartupUpdateOutcome::failed("Upgrade prompt", &error),
                }
            }
            println!(
                "{}",
                switch_announcement(&update, RUNNING_IMPLEMENTATION, env!("CARGO_PKG_VERSION"))
            );
            match download_apply_and_restart(&update).await {
                Ok(()) => StartupUpdateOutcome::Skipped,
                Err(error) => StartupUpdateOutcome::failed(
                    &format!("Switching to the {} build", update.implementation.label()),
                    &error,
                ),
            }
        }
        AvailableUpdate::SwitchUnavailable(notice) => StartupUpdateOutcome::Notified(notice),
        AvailableUpdate::Managed { version, method } => match method {
            InstallMethod::Npm | InstallMethod::Homebrew => {
                match prompt_for_update(&version, &method, ssh_host) {
                    Ok(true) => {}
                    Ok(false) => return StartupUpdateOutcome::Declined,
                    Err(error) => return StartupUpdateOutcome::failed("Upgrade prompt", &error),
                }
                let upgraded =
                    run_managed_upgrade(&version, &method).and_then(restart_current_process);
                match upgraded {
                    Ok(()) => StartupUpdateOutcome::Skipped,
                    Err(error) => StartupUpdateOutcome::failed("Upgrade", &error),
                }
            }
            InstallMethod::Npx | InstallMethod::Cargo { .. } => StartupUpdateOutcome::Notified(
                managed_update_notice(&version, &method, env!("CARGO_PKG_VERSION"), ssh_host)
                    .expect("notice-only channels have an update command"),
            ),
            InstallMethod::Direct => {
                unreachable!("direct installs never report managed updates")
            }
        },
    }
}

/// The build Settings ask for, or the running one when they ask for none.
/// A configuration this cannot read asks for none: the ordinary startup that
/// follows reports the mistake, and the check must not keep anyone out of mj.
fn configured_implementation() -> Implementation {
    match Implementation::load_preference(&config_path()) {
        Ok(preference) => preference.unwrap_or(RUNNING_IMPLEMENTATION),
        Err(error) => {
            tracing::warn!(
                error = format!("{error:#}"),
                "could not read which build Settings ask for; keeping this one"
            );
            RUNNING_IMPLEMENTATION
        }
    }
}

fn configured_ssh_daemon_host() -> Option<String> {
    let config = DaemonConfig::load_placement(&config_path()).ok()?;
    if config.runtime == DaemonRuntime::Ssh {
        Some(
            config
                .host
                .as_deref()
                .map(str::trim)
                .filter(|host| !host.is_empty())
                .map(str::to_owned)
                .unwrap_or_else(|| "the remote SSH host".to_owned()),
        )
    } else {
        None
    }
}

fn prompt_for_update(
    version: &Version,
    method: &InstallMethod,
    ssh_host: Option<&str>,
) -> Result<bool> {
    print!(
        "{}",
        update_prompt(version, method, env!("CARGO_PKG_VERSION"), ssh_host)
    );
    io::stdout().flush().context("flush update prompt")?;

    read_update_answer(&mut io::stdin().lock(), ssh_host.is_none())
}

fn update_prompt(
    version: &Version,
    method: &InstallMethod,
    current_version: &str,
    ssh_host: Option<&str>,
) -> String {
    let channel = method.channel_name();
    let announcement = format!(
        "mj {version} is available through {channel}; current version is {current_version}."
    );
    match ssh_host {
        Some(host) => format!(
            "{announcement}\nYour daemon runs over SSH on {host}, which must also be updated to {version} to connect.\nUpgrade this client now? [y/N] "
        ),
        None => format!("{announcement} Upgrade now? [Y/n] "),
    }
}

fn read_update_answer(input: &mut impl BufRead, default_yes: bool) -> Result<bool> {
    let mut answer = String::new();
    let bytes_read = input
        .read_line(&mut answer)
        .context("read update prompt answer")?;
    Ok(bytes_read != 0 && prompt_answer_is_yes(&answer, default_yes))
}

fn prompt_answer_is_yes(answer: &str, default_yes: bool) -> bool {
    let answer = answer.trim();
    (default_yes && answer.is_empty()) || matches!(answer, "y" | "Y" | "yes" | "YES")
}

fn managed_update_notice(
    version: &Version,
    method: &InstallMethod,
    current_version: &str,
    ssh_host: Option<&str>,
) -> Option<String> {
    let ssh_note = ssh_host.map_or_else(String::new, |host| {
        format!(" (your SSH daemon on {host} must also run {version})")
    });
    Some(format!(
        "mj {version} is available through {}; current version is {current_version}. Run: {}{ssh_note}",
        method.channel_name(),
        method.update_command()?
    ))
}

fn npm_upgrade_command() -> Command {
    let mut command = Command::new("npm");
    command.args(["install", "-g", "@brokkai/mjolnir@latest"]);
    command
}

fn brew_update_command() -> Command {
    let mut command = Command::new("brew");
    command.arg("update");
    command
}

fn brew_upgrade_command() -> Command {
    let mut command = Command::new("brew");
    // A bare `mjolnir` resolves to an unrelated Homebrew cask, so name the
    // tap formula explicitly.
    command.args(["upgrade", "--formula", "brokkai/tap/mjolnir"]);
    command
}

/// Runs the channel's own upgrade command in the foreground with its live
/// output on the terminal. `run_inherited` keeps stdin closed so neither
/// package manager can stop to ask a question nobody is there to answer.
fn run_managed_upgrade(version: &Version, method: &InstallMethod) -> Result<RestartTarget> {
    // npm moves and unlinks the old package. Resolve this before the upgrade,
    // while current_exe still identifies the installation's stable path.
    let current_exe = std::env::current_exe().context("resolve current executable")?;
    let restart = managed_restart_target(method, &current_exe)?;
    match method {
        InstallMethod::Npm => {
            println!("mj: running npm install -g @brokkai/mjolnir@latest");
            let status = mj_core::subprocess::run_inherited(&mut npm_upgrade_command())
                .context("run npm install -g @brokkai/mjolnir@latest")?;
            ensure!(
                status.success(),
                "npm install exited with {status}; npm usually explains why above"
            );
        }
        InstallMethod::Homebrew => {
            // The version check read the tap formula on GitHub, but the
            // local brew only knows about it after its index refreshes;
            // without `brew update` the upgrade would report "already
            // up-to-date" on a fresh release.
            println!("mj: running brew update");
            let status = mj_core::subprocess::run_inherited(&mut brew_update_command())
                .context("run brew update")?;
            ensure!(status.success(), "brew update exited with {status}");
            println!("mj: running brew upgrade --formula brokkai/tap/mjolnir");
            let status = mj_core::subprocess::run_inherited(&mut brew_upgrade_command())
                .context("run brew upgrade --formula brokkai/tap/mjolnir")?;
            ensure!(status.success(), "brew upgrade exited with {status}");
        }
        other => bail!("{other:?} installs do not support delegated upgrades"),
    }
    println!("mj: upgraded to {version}; restarting");
    Ok(restart)
}

/// How the process restarts after a successful upgrade.
#[derive(Debug, Clone, PartialEq, Eq)]
enum RestartTarget {
    /// The upgrade replaced the binary file at this exact path, so re-execing
    /// it loads the new version (direct replacements and npm bundles, whose
    /// paths survive `npm install -g`).
    SameExe(PathBuf),
    /// Homebrew moves the new release into a fresh Cellar directory and
    /// repoints its wrappers, so re-execing this process's own Cellar path
    /// would relaunch the old version. Resolving `mj` on `PATH` runs the
    /// formula's wrapper, which execs the new libexec binary.
    Wrapper,
}

fn managed_restart_target(method: &InstallMethod, current_exe: &Path) -> Result<RestartTarget> {
    match method {
        InstallMethod::Npm => Ok(RestartTarget::SameExe(current_exe.to_path_buf())),
        InstallMethod::Homebrew => Ok(RestartTarget::Wrapper),
        other => bail!("{other:?} installs do not support delegated upgrades"),
    }
}

fn restart_current_process(target: RestartTarget) -> Result<()> {
    let mut command = match target {
        RestartTarget::SameExe(exe) => Command::new(exe),
        RestartTarget::Wrapper => Command::new(BIN_NAME),
    };
    command.args(std::env::args_os().skip(1));
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        Err(command.exec()).context("exec replacement mj")
    }
    #[cfg(not(unix))]
    {
        let status =
            mj_core::subprocess::run_interactive(&mut command).context("run replacement mj")?;
        std::process::exit(status.code().unwrap_or(1))
    }
}

async fn download_apply_and_restart(update: &UpdateInfo) -> Result<()> {
    println!("mj: downloading {} ({})", update.tag, update.asset.name);
    let archive = download_bytes(&update.asset.browser_download_url)
        .await
        .with_context(|| format!("download {}", update.asset.name))?;
    verify_checksum(update, &archive).await?;

    let current_exe = std::env::current_exe().context("resolve current executable")?;
    let replacement = install_release_archive(&current_exe, &update.asset.name, &archive)
        .context("install release bundle")?;

    println!("mj: upgraded to {}; restarting", update.tag);
    restart_current_process(RestartTarget::SameExe(replacement))
}

async fn download_bytes(url: &str) -> Result<Vec<u8>> {
    let resp = http_client(Duration::from_secs(120))?
        .get(url)
        .send()
        .await
        .with_context(|| format!("GET {url}"))?;
    let status = resp.status();
    if !status.is_success() {
        anyhow::bail!("GET {url}: HTTP {status}");
    }
    resp.bytes()
        .await
        .map(|bytes| bytes.to_vec())
        .context("read response body")
}

async fn verify_checksum(update: &UpdateInfo, archive: &[u8]) -> Result<()> {
    let body = download_bytes(&update.checksum_asset.browser_download_url)
        .await
        .with_context(|| format!("download {}", update.checksum_asset.name))?;
    let body = String::from_utf8(body).context("checksum file is not utf-8")?;
    let expected = body
        .split_whitespace()
        .next()
        .ok_or_else(|| anyhow::anyhow!("empty checksum file {}", update.checksum_asset.name))?;
    let actual = sha256_hex(archive);
    if expected != actual {
        bail!(
            "checksum mismatch for {}: expected {expected}, got {actual}",
            update.asset.name
        );
    }
    Ok(())
}

fn sha256_hex(bytes: &[u8]) -> String {
    let mut hasher = Sha256::new();
    hasher.update(bytes);
    lower_hex(hasher.finalize())
}

/// Extract the complete application bundle before changing any installed file.
/// Companions can be retired in future releases, but mj itself is mandatory.
fn install_release_archive(
    current_exe: &Path,
    archive_name: &str,
    archive_bytes: &[u8],
) -> Result<PathBuf> {
    let target_exe = current_exe
        .canonicalize()
        .with_context(|| format!("resolve executable target {}", current_exe.display()))?;
    let parent = target_exe
        .parent()
        .ok_or_else(|| anyhow::anyhow!("executable has no parent: {}", target_exe.display()))?;
    // Keep the lock file in place so every updater locks the same file.
    let lock_path = parent.join(UPDATE_LOCK_NAME);
    let lock_file = std::fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .read(true)
        .write(true)
        .open(&lock_path)
        .with_context(|| format!("open update lock {}", lock_path.display()))?;
    let _lock = mj_core::file_lock::FileLock::acquire_cancellable(lock_file, &|| false)
        .with_context(|| format!("acquire update lock {}", lock_path.display()))?;
    sweep_replaced_files(parent);
    // Keep staging on the destination filesystem for the final renames.
    let staging = tempfile::Builder::new()
        .prefix(".mj-self-update-")
        .tempdir_in(parent)
        .context("create update staging directory")?;
    let mut binaries = stage_release_archive(archive_name, archive_bytes, staging.path())?;
    let executable_name = if archive_name.ends_with(".zip") {
        WINDOWS_BIN_NAME
    } else {
        BIN_NAME
    };
    ensure!(
        staging.path().join(executable_name).is_file(),
        "archive did not contain expected binary: {executable_name}"
    );
    // Replace the controller last, once every packaged companion is installed.
    binaries.sort_by_key(|path| path.file_name() == Some(executable_name.as_ref()));
    strip_quarantine(staging.path());
    for binary in binaries {
        let name = binary
            .file_name()
            .context("staged binary has no file name")?;
        let target = if name == executable_name {
            target_exe.clone()
        } else {
            parent.join(name)
        };
        replace_installed_file(&binary, &target)
            .with_context(|| format!("install {}", target.display()))?;
    }
    Ok(target_exe)
}

fn sweep_replaced_files(directory: &Path) {
    let Ok(entries) = std::fs::read_dir(directory) else {
        return;
    };
    for entry in entries.flatten() {
        if entry
            .file_name()
            .as_encoded_bytes()
            .starts_with(REPLACED_PREFIX.as_bytes())
            && entry.file_type().is_ok_and(|kind| kind.is_file())
        {
            // Windows keeps the old image mapped until its last process exits.
            let _ = std::fs::remove_file(entry.path());
        }
    }
}

#[cfg(not(windows))]
fn replace_installed_file(staged: &Path, target: &Path) -> Result<()> {
    Ok(std::fs::rename(staged, target)?)
}

#[cfg(windows)]
fn replace_installed_file(staged: &Path, target: &Path) -> Result<()> {
    replace_installed_file_rename_aside(staged, target)
}

#[cfg(any(windows, test))]
fn replace_installed_file_rename_aside(staged: &Path, target: &Path) -> Result<()> {
    match target.symlink_metadata() {
        Ok(metadata) => ensure!(!metadata.is_dir(), "{} is a directory", target.display()),
        Err(error) if error.kind() == io::ErrorKind::NotFound => {
            return std::fs::rename(staged, target).context("promote staged binary");
        }
        Err(error) => return Err(error).context("inspect installed binary"),
    }

    let parent = target.parent().context("installed binary has no parent")?;
    let mut prefix = OsString::from(REPLACED_PREFIX);
    prefix.push(
        target
            .file_name()
            .context("installed binary has no file name")?,
    );
    prefix.push("-");
    let reservation = tempfile::Builder::new()
        .prefix(&prefix)
        .rand_bytes(32)
        .tempfile_in(parent)
        .context("reserve name for replaced binary")?
        .into_temp_path();
    let aside = reservation.to_path_buf();
    reservation.close().context("remove placeholder file")?;
    match std::fs::rename(target, &aside) {
        Ok(()) => {}
        Err(error) if error.kind() == io::ErrorKind::NotFound => {
            return std::fs::rename(staged, target).context("promote staged binary");
        }
        Err(error) => return Err(error).context("move installed binary aside"),
    }

    if let Err(error) = std::fs::rename(staged, target) {
        if let Err(restore) = std::fs::rename(&aside, target) {
            return Err(error).with_context(|| {
                format!(
                    "promote staged binary and restore {}: {restore}",
                    aside.display()
                )
            });
        }
        return Err(error).context("promote staged binary");
    }
    let _ = std::fs::remove_file(aside);
    Ok(())
}

fn stage_release_archive(
    archive_name: &str,
    archive_bytes: &[u8],
    directory: &Path,
) -> Result<Vec<PathBuf>> {
    let mut binaries = Vec::new();
    if archive_name.ends_with(".zip") {
        let mut archive =
            zip::ZipArchive::new(Cursor::new(archive_bytes)).context("open zip archive")?;
        for index in 0..archive.len() {
            let mut entry = archive.by_index(index).context("read zip entry")?;
            let path = entry.enclosed_name().ok_or_else(|| {
                anyhow::anyhow!("zip entry escapes destination: {}", entry.name())
            })?;
            let is_file = entry.is_file() && !entry.is_symlink();
            if let Some(binary) = stage_archive_binary(directory, &path, is_file, &mut entry)? {
                binaries.push(binary);
            }
        }
    } else {
        let mut archive = tar::Archive::new(GzDecoder::new(archive_bytes));
        for entry in archive.entries().context("read tar entries")? {
            let mut entry = entry.context("read tar entry")?;
            let path = entry.path().context("read tar entry path")?.into_owned();
            let is_file = entry.header().entry_type().is_file();
            if let Some(binary) = stage_archive_binary(directory, &path, is_file, &mut entry)? {
                binaries.push(binary);
            }
        }
    }
    Ok(binaries)
}

fn stage_archive_binary(
    directory: &Path,
    path: &Path,
    is_file: bool,
    mut contents: impl Read,
) -> Result<Option<PathBuf>> {
    let Some(name) = path.file_name().and_then(|name| name.to_str()) else {
        return Ok(None);
    };
    let stem = name.strip_suffix(".exe").unwrap_or(name);
    if !matches!(stem, BIN_NAME | VOICE_WORKER_NAME | "mj-worker")
        && !stem.starts_with("mj-worker-")
    {
        return Ok(None);
    }
    ensure!(
        is_file,
        "archive binary is not a regular file: {}",
        path.display()
    );
    let target = directory.join(name);
    let mut output = std::fs::File::create_new(&target)
        .with_context(|| format!("stage {name}; each binary must appear only once"))?;
    let size = io::copy(&mut contents, &mut output).with_context(|| format!("extract {name}"))?;
    ensure!(size != 0, "archive contained an empty {name} binary");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        output
            .set_permissions(std::fs::Permissions::from_mode(0o755))
            .with_context(|| format!("chmod {name}"))?;
    }
    Ok(Some(target))
}

#[cfg(unix)]
fn strip_quarantine(path: &Path) {
    #[cfg(target_os = "macos")]
    {
        // Downloads inherit a quarantine attribute on macOS; Gatekeeper
        // would refuse to exec the replacement without this.
        let _ = Command::new("xattr")
            .arg("-dr")
            .arg("com.apple.quarantine")
            .arg(path)
            .status();
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = path;
    }
}

#[cfg(not(unix))]
fn strip_quarantine(_path: &Path) {}

#[cfg(test)]
mod tests;
