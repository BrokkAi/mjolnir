//! `mj app`: open the Mjolnir Desktop client.
//!
//! The desktop client is a separate program (`desktop/` in this repository)
//! with its own installers on each GitHub release. This command starts it when
//! it is installed, telling it to use this `mj`, and otherwise downloads the
//! installer for this release and platform, verifies it against the release's
//! update manifest, and opens it.

use anyhow::{Context, Result, bail, ensure};
use base64::Engine as _;
use sha2::{Digest, Sha512};
use std::path::{Path, PathBuf};

const RELEASE_BASE: &str = "https://github.com/BrokkAi/mjolnir/releases/download";
/// Another place to download release assets from; see
/// `.agents/docs/internal-environment-variables.md`.
const RELEASE_BASE_ENV: &str = "MJ_DESKTOP_RELEASE_BASE";
/// The desktop executable to run, when it is not where the installers put it.
const APP_ENV: &str = "MJ_DESKTOP_APP";
/// What the desktop client reads to learn which `mj` to run.
const MJ_BIN_ENV: &str = "MJ_BIN";

#[derive(Debug, clap::Args)]
pub(crate) struct AppArgs {}

/// What a release publishes for one platform: the installer, and the update
/// manifest that carries its SHA-512.
#[derive(Debug, PartialEq, Eq)]
struct Installer {
    asset: String,
    manifest: &'static str,
}

fn installer_for(os: &str, arch: &str, version: &str) -> Result<Installer> {
    let (asset, manifest) = match (os, arch) {
        ("linux", "x86_64") => (
            format!("Mjolnir-Desktop-{version}-linux-x86_64.AppImage"),
            "latest-linux.yml",
        ),
        ("macos", "aarch64") => (
            format!("Mjolnir-Desktop-{version}-mac-arm64.dmg"),
            "latest-mac.yml",
        ),
        ("macos", "x86_64") => (
            format!("Mjolnir-Desktop-{version}-mac-x64.dmg"),
            "latest-mac.yml",
        ),
        ("windows", "x86_64") => (
            format!("Mjolnir-Desktop-{version}-win-x64.exe"),
            "latest.yml",
        ),
        _ => bail!(
            "Mjolnir Desktop is not published for {os} on {arch}. \
             On another computer, install it and connect to this daemon."
        ),
    };
    Ok(Installer { asset, manifest })
}

/// The SHA-512 an update manifest records for `asset`, as raw bytes. The
/// manifest is YAML written by the packager, with one `- url:` entry per file
/// followed by its `sha512:` in base64.
fn manifest_sha512(manifest: &str, asset: &str) -> Result<Vec<u8>> {
    let mut lines = manifest.lines().map(str::trim);
    while let Some(line) = lines.next() {
        let Some(url) = line.strip_prefix("- url:") else {
            continue;
        };
        if url.trim() != asset {
            continue;
        }
        for field in lines.by_ref() {
            if field.starts_with("- ") {
                break;
            }
            if let Some(value) = field.strip_prefix("sha512:") {
                return base64::engine::general_purpose::STANDARD
                    .decode(value.trim())
                    .with_context(|| format!("decode the checksum of {asset}"));
            }
        }
        break;
    }
    bail!("the release's update manifest has no checksum for {asset}")
}

/// Write `bytes` to `destination` only if they are the file the manifest
/// describes. Nothing is left at `destination` otherwise.
fn place_verified(bytes: &[u8], manifest: &str, asset: &str, destination: &Path) -> Result<()> {
    let expected = manifest_sha512(manifest, asset)?;
    ensure!(
        Sha512::digest(bytes).as_slice() == expected.as_slice(),
        "the downloaded {asset} does not match the checksum in the release; it was not installed"
    );
    let directory = destination
        .parent()
        .context("the installer destination has no directory")?;
    std::fs::create_dir_all(directory)
        .with_context(|| format!("create {}", directory.display()))?;
    let mut staged = tempfile::NamedTempFile::new_in(directory)
        .with_context(|| format!("create a file in {}", directory.display()))?;
    std::io::Write::write_all(&mut staged, bytes).context("write the installer")?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(staged.path(), std::fs::Permissions::from_mode(0o755))
            .context("make the installer executable")?;
    }
    staged
        .persist(destination)
        .with_context(|| format!("install {}", destination.display()))?;
    Ok(())
}

fn desktop_directory() -> PathBuf {
    mj_core::config::DataLayout::current()
        .root()
        .join("desktop")
}

/// Where this command keeps the Linux AppImage it downloads.
fn managed_app_image() -> PathBuf {
    desktop_directory().join("Mjolnir-Desktop.AppImage")
}

fn first_existing(candidates: impl IntoIterator<Item = PathBuf>) -> Option<PathBuf> {
    candidates.into_iter().find(|path| path.is_file())
}

/// The installed desktop executable, looked for where each installer puts it.
fn installed_app() -> Option<PathBuf> {
    if let Some(explicit) = std::env::var_os(APP_ENV) {
        return Some(PathBuf::from(explicit));
    }
    let home = mj_core::path_input::user_home();
    match std::env::consts::OS {
        "macos" => {
            let inside = Path::new("Mjolnir Desktop.app/Contents/MacOS/Mjolnir Desktop");
            first_existing(
                [
                    Some(PathBuf::from("/Applications")),
                    home.map(|home| home.join("Applications")),
                ]
                .into_iter()
                .flatten()
                .map(|applications| applications.join(inside)),
            )
        }
        "windows" => first_existing(std::env::var_os("LOCALAPPDATA").map(|local| {
            PathBuf::from(local)
                .join("Programs")
                .join("Mjolnir Desktop")
                .join("Mjolnir Desktop.exe")
        })),
        _ => first_existing(
            std::env::var_os("PATH")
                .map(|path| {
                    std::env::split_paths(&path)
                        .map(|directory| directory.join("mjolnir-desktop"))
                        .collect::<Vec<_>>()
                })
                .unwrap_or_default()
                .into_iter()
                .chain([managed_app_image()]),
        ),
    }
}

/// Start a program that outlives this command, with its output in a log file.
fn start(program: &Path, arguments: &[&std::ffi::OsStr], this_mj: Option<&Path>) -> Result<()> {
    let mut command = std::process::Command::new(program);
    command.args(arguments);
    // The instance this command was run for travels in the environment the
    // child inherits; MJ_BIN makes the desktop client use this same build.
    if let Some(this_mj) = this_mj {
        command.env(MJ_BIN_ENV, this_mj);
    }
    let log = desktop_directory().join("desktop.log");
    mj_core::subprocess::spawn_detached(&mut command, &log)
        .with_context(|| format!("start {}", program.display()))?;
    Ok(())
}

async fn download(client: &reqwest::Client, url: &str) -> Result<reqwest::Response> {
    let response = client
        .get(url)
        .send()
        .await
        .with_context(|| format!("GET {url}"))?;
    Ok(response)
}

pub(crate) async fn app(_args: AppArgs) -> Result<()> {
    let this_mj = std::env::current_exe().context("find this mj executable")?;
    if let Some(installed) = installed_app() {
        start(&installed, &[], Some(&this_mj))?;
        println!("Opened Mjolnir Desktop ({}).", installed.display());
        return Ok(());
    }

    let version = env!("CARGO_PKG_VERSION");
    let installer = installer_for(std::env::consts::OS, std::env::consts::ARCH, version)?;
    let base = std::env::var(RELEASE_BASE_ENV).unwrap_or_else(|_| RELEASE_BASE.to_owned());
    let release = format!("{}/v{version}", base.trim_end_matches('/'));
    let client = reqwest::Client::builder()
        .user_agent(concat!("mj/", env!("CARGO_PKG_VERSION")))
        .build()
        .context("build http client")?;

    let manifest_url = format!("{release}/{}", installer.manifest);
    let manifest = download(&client, &manifest_url).await?;
    if manifest.status() == reqwest::StatusCode::NOT_FOUND {
        bail!(
            "release v{version} has no Mjolnir Desktop installers. \
             Download one from https://github.com/BrokkAi/mjolnir/releases and run `mj app` again."
        );
    }
    let manifest = manifest
        .error_for_status()
        .with_context(|| format!("GET {manifest_url}"))?
        .text()
        .await
        .with_context(|| format!("read {manifest_url}"))?;

    println!("Downloading {} …", installer.asset);
    let asset_url = format!("{release}/{}", installer.asset);
    let bytes = download(&client, &asset_url)
        .await?
        .error_for_status()
        .with_context(|| format!("GET {asset_url}"))?
        .bytes()
        .await
        .with_context(|| format!("download {asset_url}"))?;

    match std::env::consts::OS {
        // An AppImage is the program itself: keep it and run it.
        "linux" => {
            let destination = managed_app_image();
            place_verified(&bytes, &manifest, &installer.asset, &destination)?;
            start(&destination, &[], Some(&this_mj))?;
            println!(
                "Installed and opened Mjolnir Desktop ({}).",
                destination.display()
            );
        }
        // The disk image and the Windows installer are opened for the person
        // to finish, as they would be after a download in a browser.
        os => {
            let destination = desktop_directory().join(&installer.asset);
            place_verified(&bytes, &manifest, &installer.asset, &destination)?;
            if os == "macos" {
                start(Path::new("/usr/bin/open"), &[destination.as_os_str()], None)?;
            } else {
                start(&destination, &[], None)?;
            }
            println!(
                "Opened the Mjolnir Desktop installer ({}). Finish it, then run `mj app` again.",
                destination.display()
            );
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    // The manifest electron-builder wrote for a real Linux build of the
    // desktop client, with its checksum replaced by one for known bytes.
    fn manifest(sha512: &str) -> String {
        format!(
            "version: 3.0.1\nfiles:\n  - url: Mjolnir-Desktop-3.0.1-linux-x86_64.AppImage\n    sha512: {sha512}\n    size: 126100949\n    blockMapSize: 132456\n  - url: Mjolnir-Desktop-3.0.1-linux-amd64.deb\n    sha512: AAAA\n    size: 101030800\npath: Mjolnir-Desktop-3.0.1-linux-x86_64.AppImage\nsha512: BBBB\nreleaseDate: '2026-12-09T11:16:02.000Z'\n"
        )
    }

    #[test]
    fn a_download_that_does_not_match_the_release_checksum_is_never_installed() {
        let directory = tempfile::tempdir().unwrap();
        let destination = directory
            .path()
            .join("desktop")
            .join("Mjolnir-Desktop.AppImage");
        let asset = "Mjolnir-Desktop-3.0.1-linux-x86_64.AppImage";
        let genuine = b"genuine installer";
        let checksum = base64::engine::general_purpose::STANDARD.encode(Sha512::digest(genuine));

        let error = place_verified(
            b"tampered installer",
            &manifest(&checksum),
            asset,
            &destination,
        )
        .unwrap_err();
        assert!(
            error.to_string().contains("does not match the checksum"),
            "{error:#}"
        );
        assert!(!destination.exists());
        // Nothing half-written is left beside it either.
        assert!(!destination.parent().unwrap().exists());

        // An asset the manifest does not list has no checksum to trust.
        let unlisted = place_verified(
            genuine,
            &manifest(&checksum),
            "other.AppImage",
            &destination,
        )
        .unwrap_err();
        assert!(
            unlisted
                .to_string()
                .contains("no checksum for other.AppImage"),
            "{unlisted:#}"
        );
        assert!(!destination.exists());

        place_verified(genuine, &manifest(&checksum), asset, &destination).unwrap();
        assert_eq!(std::fs::read(&destination).unwrap(), genuine);
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(
                std::fs::metadata(&destination)
                    .unwrap()
                    .permissions()
                    .mode()
                    & 0o111,
                0o111
            );
        }
    }
}
