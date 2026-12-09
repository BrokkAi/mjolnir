use super::*;

fn fake_update_executable(path: &Path) -> PathBuf {
    std::fs::create_dir_all(path.parent().unwrap()).expect("executable directory");
    std::fs::write(path, b"test executable").expect("executable file");
    path.to_path_buf()
}

fn update_command_text(command: &Command) -> String {
    std::iter::once(command.get_program().to_string_lossy().into_owned())
        .chain(
            command
                .get_args()
                .map(|argument| argument.to_string_lossy().into_owned()),
        )
        .collect::<Vec<_>>()
        .join(" ")
}

#[test]
fn golden_install_method_detection_uses_cargo_and_package_manager_formats() {
    for suffix in ["", ".exe"] {
        let rendered = render_install_method_detection(suffix);
        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "install-method-detection",
            &rendered,
        );
    }
}

fn render_install_method_detection(suffix: &str) -> String {
    let root = tempfile::tempdir().expect("install roots");
    let version = env!("CARGO_PKG_VERSION");
    let mj = format!("mj{suffix}");
    let voice_worker = format!("mj-voice-worker{suffix}");
    let source =
        format!("brokk-mjolnir {version} (registry+https://github.com/rust-lang/crates.io-index)");
    let voice_source = format!(
        "brokk-mj-voice-worker {version} (registry+https://github.com/rust-lang/crates.io-index)"
    );

    // Cargo's documented v1 install record shape, as written to .crates2.json.
    let cargo_json = root.path().join("cargo-json");
    std::fs::create_dir_all(cargo_json.join("bin")).expect("Cargo JSON bin directory");
    std::fs::write(
        cargo_json.join(".crates2.json"),
        serde_json::json!({
            "v1": 1,
            "installs": {
                (source.clone()): {"version": version, "bins": [&mj], "features": []},
                (voice_source.clone()): {"version": version, "bins": [&voice_worker], "features": []}
            }
        })
        .to_string(),
    )
    .expect("Cargo JSON install record");
    let cargo_json_exe = fake_update_executable(&cargo_json.join("bin").join(&mj));

    // Cargo's compatibility v1 TOML install record, including a stale version
    // that must not be mistaken for the executable at the current version.
    let cargo_toml = root.path().join("cargo-toml");
    std::fs::create_dir_all(cargo_toml.join("bin")).expect("Cargo TOML bin directory");
    std::fs::write(
        cargo_toml.join(".crates.toml"),
        format!(
            "[v1]\n\"{source}\" = [\"{mj}\"]\n\"{voice_source}\" = [\"{voice_worker}\"]\n\"brokk-mjolnir 0.0.1 (registry+https://github.com/rust-lang/crates.io-index)\" = [\"{mj}\"]\n"
        ),
    )
    .expect("Cargo TOML install record");
    let cargo_toml_exe = fake_update_executable(&cargo_toml.join("bin").join(&mj));

    let homebrew_exe =
        fake_update_executable(&root.path().join("homebrew/Cellar/mjolnir/2.4.0/bin/mj"));
    let npm_exe =
        fake_update_executable(&root.path().join("npm/node_modules/@brokkai/mjolnir/bin/mj"));
    let direct_exe = fake_update_executable(&root.path().join("direct/mj"));

    let variables = |entries: &[(&str, &str)]| {
        entries
            .iter()
            .map(|(name, value)| ((*name).to_owned(), OsString::from(value)))
            .collect::<std::collections::HashMap<_, _>>()
    };
    let cases = [
        (
            "npx marker takes precedence",
            direct_exe.clone(),
            variables(&[
                (NPX_MANAGED_ENV, "1"),
                (NPM_MANAGED_ENV, "1"),
                (HOMEBREW_MANAGED_ENV, "1"),
            ]),
        ),
        (
            "npm marker",
            direct_exe.clone(),
            variables(&[(NPM_MANAGED_ENV, "1")]),
        ),
        (
            "Homebrew marker",
            direct_exe.clone(),
            variables(&[(HOMEBREW_MANAGED_ENV, "1")]),
        ),
        ("Homebrew Cellar layout", homebrew_exe, variables(&[])),
        ("npm bundle layout", npm_exe, variables(&[])),
        ("Cargo .crates2.json", cargo_json_exe, variables(&[])),
        ("Cargo .crates.toml", cargo_toml_exe, variables(&[])),
        ("unrecorded executable", direct_exe, variables(&[])),
    ];

    let mut rendered = String::new();
    for (label, executable, environment) in cases {
        let method =
            InstallMethod::detect(|name| environment.get(name).cloned(), Some(&executable));
        rendered.push_str(&format!(
            "=== {label} ===\nmethod: {method:?}\nupgrade: {}\n\n",
            method
                .update_command()
                .unwrap_or_else(|| "(none)".to_owned())
        ));
    }
    rendered.push_str("=== package-manager commands ===\n");
    rendered.push_str(&format!(
        "npm: {}\n",
        update_command_text(&npm_upgrade_command())
    ));
    rendered.push_str(&format!(
        "brew update: {}\n",
        update_command_text(&brew_update_command())
    ));
    rendered.push_str(&format!(
        "brew upgrade: {}",
        update_command_text(&brew_upgrade_command())
    ));
    rendered
}

#[test]
fn cargo_index_uses_latest_non_yanked_version() {
    let index = concat!(
        r#"{"vers":"2.4.0","yanked":false}"#,
        "\n",
        r#"{"vers":"2.5.0","yanked":true}"#,
        "\n",
        r#"{"vers":"2.4.2","yanked":false}"#,
        "\n",
    );
    assert_eq!(
        parse_cargo_index_version(index).expect("version"),
        Version::parse("2.4.2").expect("semver")
    );
}

fn asset(name: &str) -> ReleaseAsset {
    ReleaseAsset {
        name: name.to_string(),
        browser_download_url: format!("https://example.com/{name}"),
    }
}

fn linux_x64() -> Platform {
    Platform {
        os_family: "linux",
        arch: "x86_64",
        rust_target: "x86_64-unknown-linux-gnu".to_string(),
    }
}

fn macos(arch: &'static str) -> Platform {
    Platform {
        os_family: "macos",
        arch,
        rust_target: format!("{arch}-apple-darwin"),
    }
}

fn release(tag: &str, names: &[&str]) -> GitHubRelease {
    GitHubRelease {
        tag_name: tag.to_string(),
        assets: names
            .iter()
            .flat_map(|name| [asset(name), asset(&format!("{name}.sha256"))])
            .collect(),
    }
}

fn selected(
    release: &GitHubRelease,
    implementation: Implementation,
    platform: &Platform,
) -> String {
    release_archive(release, implementation, platform)
        .expect("archive lookup")
        .expect("archive")
        .0
        .name
}

#[test]
fn macos_update_selects_the_running_architecture_even_with_a_universal_asset() {
    // Releases still carrying a universal archive must not win over the
    // running architecture's own archive; the universal asset is only a
    // legacy worker-name fallback, not an update payload.
    let release = release(
        "v2.37.0",
        &[
            "brokk-mjolnir-v2.37.0-universal-apple-darwin.tar.gz",
            "brokk-mjolnir-v2.37.0-x86_64-apple-darwin.tar.gz",
            "brokk-mjolnir-v2.37.0-aarch64-apple-darwin.tar.gz",
        ],
    );

    assert_eq!(
        selected(&release, Implementation::Rust, &macos("aarch64")),
        "brokk-mjolnir-v2.37.0-aarch64-apple-darwin.tar.gz"
    );
    assert_eq!(
        selected(&release, Implementation::Rust, &macos("x86_64")),
        "brokk-mjolnir-v2.37.0-x86_64-apple-darwin.tar.gz"
    );
}

/// The rule every Rust updater from 2.0 to 3.0 uses, and `install.sh`'s
/// pattern: the first `brokk-mjolnir-*` asset ending in `-<triple>.tar.gz`.
fn deployed_rust_updater_takes(name: &str, platform: &Platform) -> bool {
    name.starts_with("brokk-mjolnir-")
        && name.ends_with(&format!("-{}.tar.gz", platform.rust_target))
}

#[test]
fn neither_build_selects_the_other_builds_archive() {
    // A release publishes both builds side by side. Whatever order GitHub
    // lists them in, each build must find only its own archive, and the Go
    // archive must stay invisible to Rust installs already in the field,
    // which match by prefix and target suffix and cannot be changed.
    let linux_arm64 = Platform {
        os_family: "linux",
        arch: "aarch64",
        rust_target: "aarch64-unknown-linux-gnu".to_string(),
    };
    let release = release(
        "v3.1.0",
        &[
            "brokk-mjolnir-go-v3.1.0-linux-amd64.tar.gz",
            "brokk-mjolnir-go-v3.1.0-linux-arm64.tar.gz",
            "brokk-mjolnir-v3.1.0-aarch64-unknown-linux-gnu.tar.gz",
            "brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu.tar.gz",
            "brokk-mjolnir-v3.1.0-aarch64-apple-darwin.tar.gz",
        ],
    );
    for (platform, rust, go) in [
        (
            linux_x64(),
            "brokk-mjolnir-v3.1.0-x86_64-unknown-linux-gnu.tar.gz",
            "brokk-mjolnir-go-v3.1.0-linux-amd64.tar.gz",
        ),
        (
            linux_arm64,
            "brokk-mjolnir-v3.1.0-aarch64-unknown-linux-gnu.tar.gz",
            "brokk-mjolnir-go-v3.1.0-linux-arm64.tar.gz",
        ),
    ] {
        assert_eq!(selected(&release, Implementation::Rust, &platform), rust);
        assert_eq!(selected(&release, Implementation::Go, &platform), go);
        let deployed = release
            .assets
            .iter()
            .find(|asset| deployed_rust_updater_takes(&asset.name, &platform))
            .expect("deployed updater finds an archive");
        assert_eq!(
            deployed.name, rust,
            "a deployed Rust install would take {deployed:?}"
        );
    }
    // The Go build is published for Linux only; elsewhere there is none to
    // take, which is not an error.
    assert_eq!(
        release_archive(&release, Implementation::Go, &macos("aarch64")).expect("lookup"),
        None
    );
}

#[test]
fn a_switch_never_downgrades_and_waits_for_a_release_with_the_other_build() {
    // A Rust install whose Settings ask for Go, and a Go install asking for
    // Rust: the rules are the same in both directions.
    for (running, other) in [
        (Implementation::Rust, Implementation::Go),
        (Implementation::Go, Implementation::Rust),
    ] {
        switch_decisions(running, other);
    }
}

fn switch_decisions(running: Implementation, other: Implementation) {
    let current = Version::parse("3.1.0").expect("version");
    let both = |tag: &str| {
        release(
            tag,
            &[
                &format!("brokk-mjolnir-{tag}-x86_64-unknown-linux-gnu.tar.gz"),
                &format!("brokk-mjolnir-go-{tag}-linux-amd64.tar.gz"),
            ],
        )
    };
    let decide = |release: &GitHubRelease, wanted| {
        update_from_release(release, &current, &linux_x64(), running, wanted).expect("decision")
    };

    // The release this build already is: switching to the other build of it
    // is allowed, while the running build has nothing newer.
    match decide(&both("v3.1.0"), other) {
        Some(AvailableUpdate::Switch(update)) => {
            assert_eq!(update.implementation, other);
            assert_eq!(update.version, current);
            assert_eq!(
                update.asset.name,
                release_archive_name(other, "v3.1.0", &linux_x64()).unwrap()
            );
        }
        decision => panic!("expected a switch, got {decision:?}"),
    }
    assert_eq!(decide(&both("v3.1.0"), running), None);

    // An older release is never installed, whichever build it is.
    assert!(matches!(
        decide(&both("v3.0.0"), other),
        Some(AvailableUpdate::SwitchUnavailable(_))
    ));

    // A newer release without the Go build upgrades the running Rust build
    // meanwhile; once nothing newer is left, the notice explains the wait.
    // Every release carries the Rust build, so its absence is a broken
    // release, reported as an error rather than waited for.
    if other == Implementation::Rust {
        assert!(
            update_from_release(
                &release("v3.2.0", &["brokk-mjolnir-go-v3.2.0-linux-amd64.tar.gz"]),
                &current,
                &linux_x64(),
                running,
                other,
            )
            .is_err()
        );
        return;
    }
    let running_only = |tag: &str| {
        release(
            tag,
            &[&release_archive_name(running, tag, &linux_x64()).unwrap()],
        )
    };
    match decide(&running_only("v3.2.0"), other) {
        Some(AvailableUpdate::Direct(update)) => {
            assert_eq!(update.implementation, running);
            assert_eq!(update.tag, "v3.2.0");
        }
        decision => panic!("expected an upgrade of the running build, got {decision:?}"),
    }
    assert!(matches!(
        decide(&running_only("v3.1.0"), other),
        Some(AvailableUpdate::SwitchUnavailable(_))
    ));
}

#[test]
fn release_newer_than_current_requires_checksum_asset() {
    let release = GitHubRelease {
        tag_name: "v2.5.0".to_string(),
        assets: vec![asset(
            "brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz",
        )],
    };

    let error = update_info_from_release(
        &release,
        &Version::parse("2.4.0").expect("version"),
        &linux_x64(),
        Implementation::Rust,
    )
    .expect_err("missing checksum should fail");

    assert!(error
        .to_string()
        .contains("missing required checksum asset brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz.sha256"));
}

#[test]
fn update_prompt_answer_respects_the_default_and_declines_on_eof() {
    for default_yes in [false, true] {
        assert!(!read_update_answer(&mut Cursor::new(b""), default_yes).expect("read EOF"));
        assert_eq!(
            read_update_answer(&mut Cursor::new(b"\n"), default_yes).expect("read Enter"),
            default_yes
        );
        for answer in ["y\n", "Y\n", "yes\n", "YES\n"] {
            assert!(read_update_answer(&mut Cursor::new(answer), default_yes).expect("read yes"));
        }
        assert!(!read_update_answer(&mut Cursor::new(b"n\n"), default_yes).expect("read no"));
    }
}

#[test]
fn update_prompt_warns_about_the_ssh_daemon_and_defaults_to_no() {
    let version = Version::parse("2.5.0").expect("version");
    let method = InstallMethod::Direct;
    assert_eq!(
        update_prompt(&version, &method, "2.4.0", Some("dev@linuxbox")),
        concat!(
            "mj 2.5.0 is available through GitHub Releases; current version is 2.4.0.\n",
            "Your daemon runs over SSH on dev@linuxbox, which must also be updated to 2.5.0 to connect.\n",
            "Upgrade this client now? [y/N] "
        )
    );
    assert_eq!(
        update_prompt(&version, &method, "2.4.0", None),
        "mj 2.5.0 is available through GitHub Releases; current version is 2.4.0. Upgrade now? [Y/n] "
    );
}

#[test]
fn notice_only_update_names_the_ssh_daemon_and_required_version() {
    let version = Version::parse("2.5.0").expect("version");
    for method in [
        InstallMethod::Npx,
        InstallMethod::Cargo {
            voice_worker: false,
        },
    ] {
        let local = managed_update_notice(&version, &method, "2.4.0", None).expect("local notice");
        let remote = managed_update_notice(&version, &method, "2.4.0", Some("dev@linuxbox"))
            .expect("SSH notice");
        assert_eq!(
            remote,
            format!("{local} (your SSH daemon on dev@linuxbox must also run 2.5.0)")
        );
    }
}

#[test]
fn golden_mj_update_output() {
    let version = Version::parse("2.5.0").expect("version");
    let mut output = String::new();
    for (label, method) in [
        ("Homebrew", InstallMethod::Homebrew),
        (
            "Cargo",
            InstallMethod::Cargo {
                voice_worker: false,
            },
        ),
    ] {
        let notice =
            managed_update_notice(&version, &method, "2.4.0", None).expect("update notice");
        output.push_str(&format!(
            "=== {label} update notice (stdout) ===\n{notice}\n\n"
        ));
    }
    // Settings ask for the Go build of a Rust install.
    let current = Version::parse("2.5.0").expect("version");
    let go_release = release(
        "v2.5.0",
        &[
            "brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz",
            "brokk-mjolnir-go-v2.5.0-linux-amd64.tar.gz",
        ],
    );
    let Some(AvailableUpdate::Switch(switch)) = update_from_release(
        &go_release,
        &current,
        &linux_x64(),
        Implementation::Rust,
        Implementation::Go,
    )
    .expect("switch decision") else {
        panic!("expected a switch");
    };
    output.push_str(&format!(
        "=== Switch announcement (stdout) ===\n{}\n\n",
        switch_announcement(&switch, Implementation::Rust, "2.5.0")
    ));
    let rust_only = release(
        "v2.5.0",
        &["brokk-mjolnir-v2.5.0-x86_64-unknown-linux-gnu.tar.gz"],
    );
    for (label, release, platform) in [
        ("release without the Go build", &rust_only, linux_x64()),
        (
            "platform without the Go build",
            &go_release,
            macos("aarch64"),
        ),
        (
            "release older than this build",
            &release(
                "v2.4.0",
                &[
                    "brokk-mjolnir-v2.4.0-x86_64-unknown-linux-gnu.tar.gz",
                    "brokk-mjolnir-go-v2.4.0-linux-amd64.tar.gz",
                ],
            ),
            linux_x64(),
        ),
    ] {
        let Some(AvailableUpdate::SwitchUnavailable(notice)) = update_from_release(
            release,
            &current,
            &platform,
            Implementation::Rust,
            Implementation::Go,
        )
        .expect("switch decision") else {
            panic!("expected a switch notice for the {label}");
        };
        output.push_str(&format!(
            "=== Switch notice, {label} (dashboard) ===\n{notice}\n\n"
        ));
    }
    output.push_str(&format!(
        "=== Switch notice, npm install (dashboard) ===\n{}\n\n",
        managed_switch_notice(
            Implementation::Rust,
            Implementation::Go,
            &InstallMethod::Npm
        )
    ));
    output.pop();
    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "mj-update-output", &output);
}

#[test]
fn managed_restart_retargets_homebrew_to_its_wrapper() {
    // npm must save its installation path before the old bundle is removed.
    // Homebrew must re-resolve the wrapper or the
    // restart would relaunch the old Cellar version.
    let exe = Path::new("/opt/homebrew/Cellar/mjolnir/2.4.0/libexec/mj");
    assert_eq!(
        managed_restart_target(&InstallMethod::Npm, exe).expect("target"),
        RestartTarget::SameExe(exe.to_path_buf())
    );
    assert_eq!(
        managed_restart_target(&InstallMethod::Homebrew, exe).expect("target"),
        RestartTarget::Wrapper
    );
    assert!(managed_restart_target(&InstallMethod::Npx, exe).is_err());
}

#[cfg(target_os = "linux")]
#[test]
fn npm_upgrade_restarts_after_the_running_package_is_removed() {
    const FIXTURE_ENV: &str = "MJ_UPDATE_RESTART_FIXTURE";
    if std::env::var_os(FIXTURE_ENV).is_some() {
        let target = run_managed_upgrade(
            &Version::parse("9.9.9").expect("version"),
            &InstallMethod::Npm,
        )
        .expect("fake npm upgrade");
        restart_current_process(target).expect("restart updated binary");
        unreachable!("exec does not return on success");
    }

    // Copy in a separate process so concurrent forks of the test process cannot
    // inherit a writable descriptor and leave the executable busy at exec.
    // The copy also keeps package removal from changing the shared test inode.
    let binary = std::env::current_exe().expect("test binary");
    let root = tempfile::tempdir().expect("fixture directory");
    let package_bin = root.path().join("package/bin");
    let manager_bin = root.path().join("manager");
    std::fs::create_dir_all(&package_bin).expect("package bin");
    std::fs::create_dir(&manager_bin).expect("manager bin");
    let executable = package_bin.join("mj");
    let mut copy = Command::new("cp");
    copy.arg(&binary).arg(&executable);
    let output = mj_core::subprocess::run_with_input(&mut copy, b"").expect("copy test binary");
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    let replacement = root.path().join("replacement");
    std::fs::write(&replacement, "#!/bin/sh\necho UPDATED_MJ_RESTARTED\n")
        .expect("replacement script");
    // `npm` and `replacement` are only ever read: the fake npm script is run
    // through the shared dispatcher, and `replacement` is copied by that
    // script before anything execs the copy.
    mj_core::test_hooks::install_fake_command(
        &manager_bin,
        "npm",
        r#"#!/bin/sh
set -eu
mv "$MJ_UPDATE_RESTART_FIXTURE/package" "$MJ_UPDATE_RESTART_FIXTURE/retired"
mkdir -p "$MJ_UPDATE_RESTART_FIXTURE/package/bin"
cp "$MJ_UPDATE_RESTART_FIXTURE/replacement" "$MJ_UPDATE_RESTART_FIXTURE/package/bin/mj"
rm "$MJ_UPDATE_RESTART_FIXTURE/retired/bin/mj"
"#,
    );
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(&replacement, std::fs::Permissions::from_mode(0o755))
        .expect("executable script");
    let mut paths = vec![manager_bin];
    paths.extend(std::env::split_paths(
        &std::env::var_os("PATH").unwrap_or_default(),
    ));
    let mut child = Command::new(executable);
    child.args([
        "--exact",
        "controller::update::tests::npm_upgrade_restarts_after_the_running_package_is_removed",
        "--nocapture",
    ]);
    child.env(FIXTURE_ENV, root.path());
    child.env("PATH", std::env::join_paths(paths).expect("fixture PATH"));
    let output =
        mj_core::subprocess::run_with_input(&mut child, b"").expect("run copied test executable");
    assert!(
        output.status.success(),
        "{}",
        String::from_utf8_lossy(&output.stderr)
    );
    assert!(String::from_utf8_lossy(&output.stdout).contains("UPDATED_MJ_RESTARTED"));
}

fn release_tar(entries: &[(&str, &[u8])]) -> Vec<u8> {
    let gz = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
    let mut archive = tar::Builder::new(gz);
    for (name, bytes) in entries {
        let mut header = tar::Header::new_gnu();
        header.set_size(bytes.len() as u64);
        header.set_mode(0o755);
        header.set_cksum();
        archive
            .append_data(&mut header, name, *bytes)
            .expect("tar entry");
    }
    archive
        .into_inner()
        .expect("tar archive")
        .finish()
        .expect("gzip archive")
}

#[test]
fn release_upgrade_replaces_every_packaged_binary_and_preserves_unrelated_files() {
    #[cfg(unix)]
    use std::os::unix::fs::PermissionsExt;

    let root = tempfile::tempdir().expect("install directory");
    let executable = root.path().join("custom-mj-name");
    std::fs::write(&executable, b"old controller").expect("old controller");
    std::fs::write(root.path().join("README.md"), b"user notes").expect("unrelated file");
    std::fs::write(root.path().join("mj-desktop"), b"legacy desktop").unwrap();
    let new_binary = vec![b'n'; 128 * 1024];
    let entries: Vec<(&str, &[u8])> = [
        "release/mj",
        "release/mj-voice-worker",
        "release/mj-worker",
        "release/mj-worker-x86_64-unknown-linux-musl",
        "release/mj-worker-aarch64-unknown-linux-musl",
    ]
    .into_iter()
    .map(|name| (name, new_binary.as_slice()))
    .collect();
    for (name, _) in &entries[1..] {
        std::fs::write(
            root.path().join(Path::new(name).file_name().unwrap()),
            b"old helper",
        )
        .expect("old helper");
    }
    let mut archive_entries = entries.clone();
    archive_entries.push(("release/README.md", b"release notes"));
    let archive = release_tar(&archive_entries);
    let installed = install_release_archive(&executable, "release.tar.gz", &archive)
        .expect("install complete release");
    assert_eq!(
        std::fs::read(root.path().join("mj-desktop")).unwrap(),
        b"legacy desktop"
    );
    assert_eq!(
        installed,
        executable.canonicalize().expect("resolved controller")
    );
    assert_eq!(std::fs::read(&executable).unwrap(), new_binary);
    for (name, _) in &entries[1..] {
        let helper = root.path().join(Path::new(name).file_name().unwrap());
        assert_eq!(std::fs::read(&helper).unwrap(), new_binary);
        #[cfg(unix)]
        assert_eq!(
            std::fs::metadata(&helper).unwrap().permissions().mode() & 0o777,
            0o755
        );
    }
    assert_eq!(
        std::fs::read(root.path().join("README.md")).unwrap(),
        b"user notes"
    );
    assert_eq!(
        std::fs::read_dir(root.path()).unwrap().count(),
        entries.len() + 3
    );
}

#[test]
fn malformed_release_leaves_installed_binaries_unchanged() {
    let root = tempfile::tempdir().expect("install directory");
    let executable = root.path().join(WINDOWS_BIN_NAME);
    let worker = root.path().join("mj-worker");
    for (archive_name, controller, archive) in [
        (
            "release.tar.gz",
            BIN_NAME,
            release_tar as fn(&[(&str, &[u8])]) -> Vec<u8>,
        ),
        ("release.zip", WINDOWS_BIN_NAME, release_zip),
    ] {
        let duplicate = format!("other/{controller}");
        for entries in [
            &[
                (controller, b"new controller".as_slice()),
                ("mj-worker", b""),
            ][..],
            &[
                (controller, b"new controller".as_slice()),
                (&duplicate, b"duplicate"),
            ],
            &[("mj-worker", b"new worker".as_slice())],
        ] {
            std::fs::write(&executable, b"old controller").unwrap();
            std::fs::write(&worker, b"old worker").unwrap();
            assert!(install_release_archive(&executable, archive_name, &archive(entries)).is_err());
            assert_eq!(std::fs::read(&executable).unwrap(), b"old controller");
            assert_eq!(std::fs::read(&worker).unwrap(), b"old worker");
            assert_eq!(std::fs::read_dir(root.path()).unwrap().count(), 3);
        }
    }
}

#[test]
fn release_upgrade_allows_retired_companions() {
    let root = tempfile::tempdir().expect("install directory");
    let executable = root.path().join("mj");
    std::fs::write(&executable, b"old controller").unwrap();
    let archive = release_tar(&[("mj", b"new controller")]);
    install_release_archive(&executable, "release.tar.gz", &archive).expect("main-only release");
    assert_eq!(std::fs::read(&executable).unwrap(), b"new controller");
}

fn release_zip(entries: &[(&str, &[u8])]) -> Vec<u8> {
    let mut archive = zip::ZipWriter::new(Cursor::new(Vec::new()));
    let options = zip::write::SimpleFileOptions::default();
    for &(name, contents) in entries {
        archive.start_file(name, options).expect("zip entry");
        archive.write_all(contents).expect("zip contents");
    }
    archive.finish().expect("zip archive").into_inner()
}

#[test]
fn zip_release_replaces_application_binaries_and_sweeps_only_replaced_files() {
    let root = tempfile::tempdir().expect("install directory");
    let executable = fake_update_executable(&root.path().join(WINDOWS_BIN_NAME));
    let x64 = fake_update_executable(&root.path().join("mj-worker-x86_64-unknown-linux-musl"));
    let arm64 = root.path().join("mj-worker-aarch64-unknown-linux-musl");
    let stale = fake_update_executable(&root.path().join(".mj-replaced-mj.exe-stale"));
    let directory = root.path().join(".mj-replaced-directory");
    std::fs::create_dir(&directory).unwrap();
    #[cfg(unix)]
    let link = {
        let link = root.path().join(".mj-replaced-link");
        std::os::unix::fs::symlink(&stale, &link).unwrap();
        link
    };
    let entries = [
        ("release/mj.exe", b"new controller".as_slice()),
        (
            "release/mj-worker-x86_64-unknown-linux-musl",
            b"new x64 worker".as_slice(),
        ),
        (
            "release/mj-worker-aarch64-unknown-linux-musl",
            b"new ARM64 worker".as_slice(),
        ),
        ("release/LICENSE", b"release license".as_slice()),
    ];
    let installed = install_release_archive(&executable, "release.zip", &release_zip(&entries))
        .expect("install zip");
    assert_eq!(installed, executable.canonicalize().unwrap());
    for (path, (_, expected)) in [executable, x64, arm64].into_iter().zip(entries) {
        assert_eq!(std::fs::read(path).unwrap(), expected);
    }
    assert!(!root.path().join("LICENSE").exists());
    assert!(!stale.exists());
    assert!(directory.is_dir());
    #[cfg(unix)]
    assert!(link.symlink_metadata().unwrap().file_type().is_symlink());
}

#[test]
fn release_upgrade_waits_for_installation_lock_before_sweeping_or_replacing_files() {
    use std::sync::mpsc::{RecvTimeoutError, channel};

    let root = tempfile::tempdir().expect("install directory");
    let executable = fake_update_executable(&root.path().join(WINDOWS_BIN_NAME));
    let worker = fake_update_executable(&root.path().join("mj-worker-x86_64-unknown-linux-musl"));
    let aside = fake_update_executable(&root.path().join(".mj-replaced-mj-worker-old"));
    let lock_path = root.path().join(".mj-self-update.lock");
    let owner = std::fs::File::create(&lock_path).expect("create update lock");
    owner.lock().expect("hold update lock");
    let archive = release_zip(&[
        ("mj.exe", b"new controller"),
        ("mj-worker-x86_64-unknown-linux-musl", b"new worker"),
    ]);
    let (started_tx, started_rx) = channel();
    let (finished_tx, finished_rx) = channel();
    let (premature, old_executable, old_worker, old_aside) = std::thread::scope(|scope| {
        let target = &executable;
        let archive = &archive;
        let waiting = scope.spawn(move || {
            started_tx.send(()).unwrap();
            finished_tx
                .send(install_release_archive(target, "release.zip", archive))
                .unwrap();
        });
        started_rx.recv().unwrap();
        let premature = finished_rx.recv_timeout(Duration::from_millis(100));
        let before_unlock = (
            premature,
            std::fs::read(&executable),
            std::fs::read(&worker),
            std::fs::read(&aside),
        );
        drop(owner);
        waiting.join().unwrap();
        before_unlock
    });

    assert!(matches!(premature, Err(RecvTimeoutError::Timeout)));
    assert_eq!(old_executable.unwrap(), b"test executable");
    assert_eq!(old_worker.unwrap(), b"test executable");
    assert_eq!(old_aside.unwrap(), b"test executable");
    finished_rx.recv().unwrap().expect("install after unlock");
    assert_eq!(std::fs::read(&executable).unwrap(), b"new controller");
    assert_eq!(std::fs::read(&worker).unwrap(), b"new worker");
    assert!(!aside.exists());
    assert!(lock_path.is_file());
}

#[test]
fn rename_aside_restores_the_old_file_after_failed_promotion() {
    let root = tempfile::tempdir().expect("install directory");
    let executable = root.path().join(WINDOWS_BIN_NAME);
    let staged = root.path().join("missing-stage");
    std::fs::write(&executable, b"old executable").unwrap();

    let error = replace_installed_file_rename_aside(&staged, &executable)
        .expect_err("missing staged binary should fail");
    assert_eq!(error.to_string(), "promote staged binary");
    assert_eq!(std::fs::read(&executable).unwrap(), b"old executable");
    assert_eq!(std::fs::read_dir(root.path()).unwrap().count(), 1);

    std::fs::write(&staged, b"new executable").unwrap();
    replace_installed_file_rename_aside(&staged, &executable).expect("retry promotion");
    assert_eq!(std::fs::read(&executable).unwrap(), b"new executable");
    assert_eq!(std::fs::read_dir(root.path()).unwrap().count(), 1);
}

#[cfg(windows)]
#[tokio::test]
async fn zip_release_replaces_a_running_windows_executable() {
    use std::os::windows::fs::OpenOptionsExt;

    const FIXTURE_ENV: &str = "MJ_UPDATE_WINDOWS_RUNNING_FIXTURE";
    if std::env::var_os(FIXTURE_ENV).is_some() {
        std::future::pending::<()>().await;
        return;
    }

    let root = tempfile::tempdir().expect("install directory");
    let executable = root.path().join(WINDOWS_BIN_NAME);
    let fixture = std::env::current_exe().expect("test executable");
    std::fs::copy(&fixture, &executable).expect("copy test executable");
    let executable = executable.canonicalize().expect("resolve executable");

    let archive = release_zip(&[("release/mj.exe", b"replacement executable")]);
    {
        let staging = tempfile::tempdir_in(root.path()).expect("staging directory");
        stage_release_archive("release.zip", &archive, staging.path()).expect("stage zip");
        let staged = staging.path().join(WINDOWS_BIN_NAME);
        let _lock = std::fs::OpenOptions::new()
            .read(true)
            .share_mode(0)
            .open(&staged)
            .expect("hold staged binary open without delete sharing");
        let error = replace_installed_file(&staged, &executable)
            .expect_err("locked staged binary should prevent promotion");
        assert_eq!(error.to_string(), "promote staged binary");
    }
    assert_eq!(
        std::fs::metadata(&executable).unwrap().len(),
        std::fs::metadata(&fixture).unwrap().len()
    );

    // Start the installed executable only after the rollback check: the
    // loader briefly keeps a starting image open without delete sharing, so
    // renaming it before the process settles can fail the aside move.
    let mut command = tokio::process::Command::new(&executable);
    command.args([
        "--exact",
        "controller::update::tests::zip_release_replaces_a_running_windows_executable",
    ]);
    command.env(FIXTURE_ENV, "1").kill_on_drop(true);
    let mut child = mj_core::subprocess::spawn_async_child(&mut command)
        .expect("start installed executable using its canonical path");

    // Hold a leftover without delete sharing so this also exercises the
    // sweep's failure handling on systems that can unlink a mapped image.
    let stale = fake_update_executable(&root.path().join(".mj-replaced-mj.exe-locked"));
    let lock = std::fs::OpenOptions::new()
        .read(true)
        .share_mode(0)
        .open(&stale)
        .expect("hold leftover open without delete sharing");
    install_release_archive(&executable, "release.zip", &archive).expect("replace running image");
    assert_eq!(
        std::fs::read(&executable).unwrap(),
        b"replacement executable"
    );
    assert!(stale.is_file(), "the sweep leaves files it cannot delete");
    assert!(
        child.try_wait().unwrap().is_none(),
        "the old executable is still running"
    );
    child
        .kill()
        .await
        .expect("stop and reap installed executable");
    drop(lock);
    sweep_replaced_files(root.path());
    assert_eq!(std::fs::read_dir(root.path()).unwrap().count(), 2);
}

/// Serves canned bodies per path prefix from a loopback port and returns
/// sources pointed at it, so channel fetches never leave the machine.
async fn serve_update_sources(
    routes: Vec<(&'static str, &'static str)>,
) -> (UpdateSources, std::net::SocketAddr) {
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
        .await
        .expect("bind loopback listener");
    let addr = listener.local_addr().expect("listener address");
    mj_core::runtime::spawn(async move {
        while let Ok((mut socket, _)) = listener.accept().await {
            let mut buffer = vec![0u8; 4096];
            let read = socket.read(&mut buffer).await.unwrap_or(0);
            let request = String::from_utf8_lossy(&buffer[..read]).to_string();
            let path = request.split_whitespace().nth(1).unwrap_or_default();
            let matched = routes
                .iter()
                .find(|(route, _)| path.starts_with(route))
                .map(|(_, body)| *body);
            let (status, body) = match matched {
                Some(body) => ("200 OK", body),
                None => ("404 Not Found", ""),
            };
            let response = format!(
                "HTTP/1.1 {status}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            let _ = socket.write_all(response.as_bytes()).await;
            let _ = socket.shutdown().await;
        }
    });

    let base = format!("http://{addr}");
    (
        UpdateSources {
            latest_release: format!("{base}/release"),
            npm_latest: format!("{base}/npm"),
            homebrew_formula: format!("{base}/formula"),
            cargo_index: format!("{base}/index"),
        },
        addr,
    )
}

#[tokio::test]
async fn npm_registry_update_is_offered_when_newer() {
    let (sources, _) = serve_update_sources(vec![("/npm", r#"{"version":"9.9.9"}"#)]).await;

    let update = latest_update(
        &sources,
        &InstallMethod::Npm,
        Implementation::RUNNING,
        Implementation::RUNNING,
    )
    .await
    .expect("update check");

    assert_eq!(
        update,
        Some(AvailableUpdate::Managed {
            version: Version::parse("9.9.9").expect("version"),
            method: InstallMethod::Npm,
        })
    );
}

#[tokio::test]
async fn up_to_date_channel_offers_nothing() {
    let (sources, _) = serve_update_sources(vec![("/npm", r#"{"version":"0.0.1"}"#)]).await;

    let update = latest_update(
        &sources,
        &InstallMethod::Npm,
        Implementation::RUNNING,
        Implementation::RUNNING,
    )
    .await
    .expect("update check");

    assert_eq!(update, None);
}

#[tokio::test]
async fn homebrew_formula_update_is_offered_when_newer() {
    let formula = "class Mjolnir < Formula\n  version \"9.9.9\"\nend\n";
    let (sources, _) = serve_update_sources(vec![("/formula", formula)]).await;

    let update = latest_update(
        &sources,
        &InstallMethod::Homebrew,
        Implementation::RUNNING,
        Implementation::RUNNING,
    )
    .await
    .expect("update check");

    assert_eq!(
        update,
        Some(AvailableUpdate::Managed {
            version: Version::parse("9.9.9").expect("version"),
            method: InstallMethod::Homebrew,
        })
    );
}

#[test]
fn github_token_is_offered_only_to_the_github_api_over_https() {
    assert!(is_github_api_url(LATEST_RELEASE_URL));
    for url in [
        "http://api.github.com/repos/BrokkAi/mjolnir/releases/latest",
        "https://api.github.com.example.net/repos/BrokkAi/mjolnir/releases/latest",
        "https://api.github.com@example.net/releases/latest",
        HOMEBREW_FORMULA_URL,
        NPM_LATEST_URL,
        CARGO_INDEX_URL,
    ] {
        assert!(
            !is_github_api_url(url),
            "{url} must not receive a GitHub token"
        );
    }
}

#[tokio::test]
async fn failed_channel_fetch_is_reported_as_an_error() {
    // No route matches /npm, so the stub answers 404.
    let (sources, _) = serve_update_sources(vec![("/formula", "unused")]).await;

    let error = latest_update(
        &sources,
        &InstallMethod::Npm,
        Implementation::RUNNING,
        Implementation::RUNNING,
    )
    .await
    .expect_err("404 should fail the check");

    assert!(format!("{error:#}").contains("404"));
}

#[tokio::test]
async fn direct_installs_read_the_release_endpoint() {
    if std::env::consts::OS != "linux" || std::env::consts::ARCH != "x86_64" {
        return;
    }

    let release = concat!(
        r#"{"tag_name":"v9.9.9","assets":["#,
        r#"{"name":"brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz","#,
        r#""browser_download_url":"https://example.com/mj.tar.gz"},"#,
        r#"{"name":"brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz.sha256","#,
        r#""browser_download_url":"https://example.com/mj.tar.gz.sha256"}]}"#,
    );
    let (sources, _) = serve_update_sources(vec![("/release", release)]).await;

    let update = latest_update(
        &sources,
        &InstallMethod::Direct,
        Implementation::Rust,
        Implementation::Rust,
    )
    .await
    .expect("release response")
    .expect("newer release");

    match update {
        AvailableUpdate::Direct(info) => {
            assert_eq!(info.version, Version::parse("9.9.9").expect("version"));
            assert_eq!(info.tag, "v9.9.9");
            assert_eq!(
                info.asset.name,
                "brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz"
            );
            assert_eq!(
                info.checksum_asset.name,
                "brokk-mjolnir-v9.9.9-x86_64-unknown-linux-gnu.tar.gz.sha256"
            );
        }
        other => panic!("expected a direct update, got {other:?}"),
    }
}
