//! What earlier releases left in the profile homes on this machine.
//!
//! Before this release, a local bare session of most harnesses ran straight out
//! of the person's profile home, such as `~/.codex`. Every session now runs from
//! a staged home at `<worker root>/profile`, and the controller derives every
//! path it uses (the launch configuration, a checkpoint's harness home, the
//! project-memory replica) from that one rule.
//!
//! **Sessions still running from a profile home.** A session an earlier
//! release started is still running from the profile home, with its login, its
//! native transcript and its project-memory replica there. So that the rule
//! still holds for such a session, daemon start puts a
//! symbolic link at the staged path that points at the home the installed
//! worker was started with. A restart with a refreshed launch configuration
//! and a checkpoint then find the files the harness is using. Nothing is copied
//! into or out of the profile home.
//!
//! Three writers must never go through the link: installing worker files,
//! which would copy a stage over the person's own configuration, a restore,
//! which would write a native session there, and the skills sync, which would
//! replace their skills tree. Installing replaces the link with a new
//! directory, the cleanup before a fresh restore unlinks it, and the credential
//! sync leaves a session alone while its staged home is a link. The link goes
//! when the worker root does, at close or when the harness is replaced in
//! place; a resume then stages the session like any other.
//!
//! **Replicas of ended sessions.** Such a session kept Mjolnir's replica of its
//! project memory at `<profile home>/projects/hel-<key>-<session>/`, and
//! closing the session left it there. Daemon start leaves these alone: a
//! profile home can be shared by several Mjolnir instances, and one instance
//! cannot tell another's stopped session from an ended one.

use std::path::{Path, PathBuf};

use mj_core::state::{State, TargetLocator};
use mj_core::worker_launch::installed_harness_home;

use crate::targets::CommandExecutor;

/// A session whose staged home was linked to the profile home its worker runs
/// from.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LinkedProfileHome {
    pub session_id: String,
    /// The staged path, now a symbolic link.
    pub staged_home: PathBuf,
    /// The profile home the installed worker was started with.
    pub profile_home: PathBuf,
}

/// Link the staged home of every local bare session whose installed worker an
/// earlier release started from a profile home. Returns what was linked; a
/// session that already has a staged home, or has no installed worker, is left
/// alone.
pub fn link_profile_homes_of_earlier_sessions(state: &State) -> Vec<LinkedProfileHome> {
    let mut linked = Vec::new();
    for session in state.sessions.values() {
        let Some(TargetLocator::LocalBare { worker_root }) = session.target.as_deref() else {
            continue;
        };
        // A harness with a nested home always ran from a per-session root
        // under the data directory.
        if session.harness_kind.nested_home() {
            continue;
        }
        match link_profile_home(worker_root) {
            Ok(Some(profile_home)) => {
                tracing::info!(
                    session_id = %session.id,
                    profile_home = %profile_home.display(),
                    "this session's worker was started by an earlier release from the profile \
                     home; its staged home now links there until the session is next staged"
                );
                linked.push(LinkedProfileHome {
                    session_id: session.id.clone(),
                    staged_home: worker_root.join("profile"),
                    profile_home,
                });
            }
            Ok(None) => {}
            Err(error) => tracing::warn!(
                session_id = %session.id,
                "could not link the staged home of a session an earlier release started: {error:#}"
            ),
        }
    }
    linked
}

/// Link `<worker_root>/profile` to the home the installed worker was started
/// with, when that home is not inside the worker root.
fn link_profile_home(worker_root: &Path) -> anyhow::Result<Option<PathBuf>> {
    let staged_home = worker_root.join("profile");
    match std::fs::symlink_metadata(&staged_home) {
        Ok(_) => return Ok(None),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
        Err(error) => return Err(error.into()),
    }
    let Some(installed_home) = installed_harness_home(&worker_root.join("launch.json"))? else {
        return Ok(None);
    };
    if installed_home.starts_with(worker_root) || !installed_home.is_dir() {
        return Ok(None);
    }
    link_directory(&installed_home, &staged_home)?;
    Ok(Some(installed_home))
}

#[cfg(unix)]
fn link_directory(target: &Path, link: &Path) -> std::io::Result<()> {
    std::os::unix::fs::symlink(target, link)
}

#[cfg(not(unix))]
fn link_directory(_target: &Path, _link: &Path) -> std::io::Result<()> {
    Err(std::io::Error::new(
        std::io::ErrorKind::Unsupported,
        "linking a staged home needs a Unix file system",
    ))
}

/// Whether a session's staged home is a directory of its own, which the
/// credential sync may write into.
///
/// Every target but this machine stages a home for each session, and so does
/// this release on this machine. A local session is left out while its staged
/// home is a link to a profile home, or missing because an earlier release
/// started its worker from a profile home that could not be linked.
pub fn session_has_a_staged_home_of_its_own(session: &mj_core::state::SessionRecord) -> bool {
    if matches!(
        session.target.as_deref(),
        Some(TargetLocator::SshHostBare { .. })
    ) {
        return session.harness_kind.nested_home();
    }
    let Some(TargetLocator::LocalBare { worker_root }) = session.target.as_deref() else {
        return true;
    };
    if session.harness_kind.nested_home() {
        return true;
    }
    std::fs::symlink_metadata(worker_root.join("profile")).is_ok_and(|metadata| metadata.is_dir())
}

/// Whether a staged home and its login file are owned by the session.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum StagedProfileOwnership {
    Owned,
    OwnedSharedLogin,
    SharedHome,
}

impl StagedProfileOwnership {
    pub fn owns_home(self) -> bool {
        matches!(self, Self::Owned | Self::OwnedSharedLogin)
    }
}

/// Check ownership on the machine holding the profile, failing closed when it
/// cannot be reached. Call from supervised background work.
pub fn session_has_a_staged_home_on_target(
    session: &mj_core::state::SessionRecord,
    config: &mj_core::config::Config,
    executor: &impl CommandExecutor,
) -> bool {
    probe_staged_home_on_target(session, config, executor)
        .is_some_and(StagedProfileOwnership::owns_home)
}

/// Return an ownership verdict only when the target can prove one.
pub fn probe_staged_home_on_target(
    session: &mj_core::state::SessionRecord,
    config: &mj_core::config::Config,
    executor: &impl CommandExecutor,
) -> Option<StagedProfileOwnership> {
    use StagedProfileOwnership::{Owned, OwnedSharedLogin, SharedHome};
    let (locator, data_root) = match session.target.as_deref() {
        Some(locator @ TargetLocator::SshHostBare { data_root, .. })
            if !session.harness_kind.nested_home() =>
        {
            (locator, data_root)
        }
        _ => {
            return Some(if !session_has_a_staged_home_of_its_own(session) {
                SharedHome
            } else if session_shares_profile_login(
                session,
                session.harness_kind,
                &config
                    .profiles
                    .get(&session.last_profile)
                    .map(profile_login_file)
                    .unwrap_or_default(),
            ) {
                OwnedSharedLogin
            } else {
                Owned
            });
        }
    };
    let backend = match crate::targets::backend_locator(locator, session, config) {
        Ok(backend) => backend,
        Err(error) => {
            tracing::warn!(session_id = %session.id, %error, "could not check remote profile ownership");
            return None;
        }
    };
    let home = mj_core::config::DataLayout::at(data_root)
        .worker_root(&session.id)
        .join("profile");
    let marker = if session.harness_kind.shares_local_login() {
        mj_core::target_path::text(&mj_core::config::harness_authentication_marker(
            session.harness_kind,
            &home,
        ))
    } else {
        String::new()
    };
    let command = match crate::targets::command_on_locator(
        mj_core::targets::SshTrafficClass::Control,
        &backend,
        &session.id,
        vec![
            "sh".into(),
            "-c".into(),
            "if [ -L \"$1\" ] || [ ! -d \"$1\" ]; then printf 'shared_home\\n'; elif [ -n \"$2\" ] && [ -L \"$2\" ]; then printf 'shared_login\\n'; else printf 'owned\\n'; fi".into(),
            "mj-profile-ownership".into(),
            mj_core::target_path::text(&home),
            marker,
        ],
        "check remote profile ownership",
    ) {
        Ok(command) => command,
        Err(error) => {
            tracing::warn!(session_id = %session.id, %error, "could not check remote profile ownership");
            return None;
        }
    };
    match executor.execute(&command) {
        Ok(output)
            if output.status == 0
                && std::str::from_utf8(&output.stdout).map(str::trim) == Ok("owned") =>
        {
            Some(Owned)
        }
        Ok(output)
            if output.status == 0
                && std::str::from_utf8(&output.stdout).map(str::trim) == Ok("shared_login") =>
        {
            Some(OwnedSharedLogin)
        }
        Ok(output)
            if output.status == 0
                && std::str::from_utf8(&output.stdout).map(str::trim) == Ok("shared_home") =>
        {
            Some(SharedHome)
        }
        Ok(output) => {
            tracing::warn!(session_id = %session.id, status = output.status, "could not check remote profile ownership");
            None
        }
        Err(error) => {
            tracing::warn!(session_id = %session.id, %error, "could not check remote profile ownership");
            None
        }
    }
}

/// The profile's own login file as a link must name it: absolute, as
/// `shared_profile_login` makes it.
pub fn profile_login_file(profile: &mj_core::config::HarnessProfile) -> PathBuf {
    std::path::absolute(profile.authentication_marker())
        .unwrap_or_else(|_| profile.authentication_marker())
}

/// How a local session's staged login stands on disk, or
/// [`LinkObservation::Absent`] for a session that is not a local bare one.
pub fn observe_local_staged_login(
    session: &mj_core::state::SessionRecord,
    harness: mj_core::config::HarnessKind,
) -> mj_core::credentials::custody_machine::LinkObservation {
    use mj_core::credentials::custody_machine::LinkObservation;
    let Some(TargetLocator::LocalBare { worker_root }) = session.target.as_deref() else {
        return LinkObservation::Absent;
    };
    let marker =
        mj_core::config::harness_authentication_marker(harness, &worker_root.join("profile"));
    match std::fs::symlink_metadata(&marker) {
        Ok(metadata) if metadata.file_type().is_symlink() => LinkObservation::Link {
            points_at: std::fs::read_link(&marker).ok(),
        },
        Ok(_) => LinkObservation::Regular,
        Err(_) => LinkObservation::Absent,
    }
}

/// Whether a local session's login file is a link, which install makes for a
/// harness that can share one (see
/// [`mj_core::config::HarnessKind::shares_local_login`]). The credential sync
/// has nothing to reconcile for such a session: both sides are one file. The
/// answer is the one [`mj_core::credentials::custody_machine::login_custody`]
/// gives; `owning_profile_file` is the file a link must point at to be the
/// profile's (a link elsewhere is also left to the sync, which never writes
/// through one).
///
/// The file itself is checked rather than the harness, so a session an earlier
/// release staged with a copy keeps its sync until it is staged again.
pub fn session_shares_profile_login(
    session: &mj_core::state::SessionRecord,
    harness: mj_core::config::HarnessKind,
    owning_profile_file: &Path,
) -> bool {
    use mj_core::credentials::custody_machine::{LoginScheme, TargetKind, login_custody};
    // The link is a fact on disk whatever the profile's scheme says, so the
    // scheme given here only decides what a session without a link holds.
    login_custody(
        harness,
        mj_core::targets::HOST_RUNS_WORKERS,
        TargetKind::LocalBare,
        LoginScheme::NativeFile,
        &observe_local_staged_login(session, harness),
        owning_profile_file,
    )
    .is_linked()
}

/// The argument lists of every process running on this machine, or `None`
/// when they cannot be listed. The same `ps` options work on Linux and macOS,
/// and `-ww` keeps long arguments whole. A host without `ps` is read through
/// `/proc` instead.
#[cfg(unix)]
pub fn running_process_arguments(executor: &impl CommandExecutor) -> Option<Vec<String>> {
    let command = crate::targets::CommandSpec::new("ps", ["-A", "-ww", "-o", "args="])
        .purpose("list running processes before removing files they may be using");
    match executor.execute(&command) {
        Ok(output) if output.status == 0 => Some(
            String::from_utf8_lossy(&output.stdout)
                .lines()
                .map(str::to_owned)
                .collect(),
        ),
        Ok(output) => {
            tracing::warn!(
                status = output.status,
                "could not list running processes: {}",
                String::from_utf8_lossy(&output.stderr).trim()
            );
            None
        }
        // Minimal Linux images need not install procps. sysinfo reads the same
        // command lines from /proc, so the sweep still runs there. A `ps` that
        // runs but fails stays a failed listing: the sweep must not remove
        // files it cannot prove are idle.
        Err(error) => match running_process_arguments_without_ps() {
            Some(arguments) => Some(arguments),
            None => {
                tracing::warn!("could not list running processes: {error:#}");
                None
            }
        },
    }
}

#[cfg(not(unix))]
pub fn running_process_arguments(_executor: &impl CommandExecutor) -> Option<Vec<String>> {
    running_process_arguments_without_ps()
}

/// [`running_process_arguments`] where there is no usable `ps`: each
/// process's command line as the platform reports it, its arguments joined
/// with spaces the way `ps` prints them. A process whose command line cannot
/// be read lists as empty. An empty listing cannot be right, since it would
/// not even hold this process, so it counts as one that failed.
fn running_process_arguments_without_ps() -> Option<Vec<String>> {
    let mut system = sysinfo::System::new();
    system.refresh_processes_specifics(
        sysinfo::ProcessesToUpdate::All,
        true,
        sysinfo::ProcessRefreshKind::new().with_cmd(sysinfo::UpdateKind::Always),
    );
    let arguments = system
        .processes()
        .values()
        .map(|process| {
            process
                .cmd()
                .iter()
                .map(|argument| argument.to_string_lossy())
                .collect::<Vec<_>>()
                .join(" ")
        })
        .collect::<Vec<_>>();
    if arguments.iter().all(String::is_empty) {
        tracing::warn!("could not list running processes: no command line was readable");
        return None;
    }
    Some(arguments)
}

#[cfg(all(test, windows))]
mod windows_tests {
    // sysinfo fills command lines only when the refresh asks for them, and
    // reads them from each process's memory. The sweep's guard depends on
    // this process's own command line showing up whole.
    #[test]
    fn running_process_arguments_include_this_process() {
        let own = std::env::args().collect::<Vec<_>>().join(" ");
        let running = super::running_process_arguments(&crate::targets::ProcessExecutor)
            .expect("list running processes");
        assert!(
            running.contains(&own),
            "{own:?} not in {} processes",
            running.len()
        );
    }
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    use mj_core::config::HarnessKind;

    struct NoPs;

    impl CommandExecutor for NoPs {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn execute(
            &self,
            _command: &crate::targets::CommandSpec,
        ) -> anyhow::Result<crate::targets::CommandOutput> {
            anyhow::bail!("ps is not installed")
        }
    }

    /// A local bare host need not install procps. The startup sweep must still
    /// see this process instead of leaving checkpoint files in place forever.
    // Hard-won: #1516: a host without ps disabled the checkpoint-leftover sweep.
    #[test]
    fn running_process_arguments_fall_back_when_ps_is_unavailable() {
        let own = std::env::args().collect::<Vec<_>>().join(" ");
        let running = running_process_arguments(&NoPs).expect("list running processes without ps");
        assert!(
            running.contains(&own),
            "{own:?} not in {} processes",
            running.len()
        );
    }

    fn session(
        id: &str,
        harness: HarnessKind,
        worker_root: &Path,
    ) -> mj_core::state::SessionRecord {
        let mut session = crate::database::test_fixtures::checkpoint_test_session(id);
        session.harness_kind = harness;
        session.target = Some(Box::new(TargetLocator::LocalBare {
            worker_root: worker_root.to_path_buf(),
        }));
        session
    }

    fn install_launch(worker_root: &Path, launch: serde_json::Value) {
        std::fs::create_dir_all(worker_root).unwrap();
        std::fs::write(
            worker_root.join("launch.json"),
            serde_json::to_vec(&launch).unwrap(),
        )
        .unwrap();
    }

    /// A Codex session an earlier release started from `~/.codex` keeps
    /// running from it: its staged home links there, so a relaunch and a
    /// checkpoint find its login and its native transcript.
    #[test]
    fn an_earlier_session_s_staged_home_links_to_the_home_its_worker_uses() {
        let directory = tempfile::tempdir().unwrap();
        let profile_home = directory.path().join(".codex");
        std::fs::create_dir_all(profile_home.join("sessions")).unwrap();
        std::fs::write(profile_home.join("auth.json"), "{}").unwrap();
        let earlier = directory.path().join("workers/earlier");
        install_launch(
            &earlier,
            serde_json::json!({
                "harness": "codex",
                "harness_home": profile_home,
                "environment": {},
            }),
        );
        // An older configuration stated the home only through the variable.
        let older = directory.path().join("workers/older");
        install_launch(
            &older,
            serde_json::json!({
                "harness": "codex",
                "environment": { "CODEX_HOME": profile_home },
            }),
        );
        // A session this release staged already has a home of its own.
        let staged = directory.path().join("workers/staged");
        std::fs::create_dir_all(staged.join("profile")).unwrap();
        install_launch(
            &staged,
            serde_json::json!({
                "harness": "codex",
                "harness_home": staged.join("profile"),
                "environment": {},
            }),
        );
        // A session still provisioning has no installed worker yet.
        let provisioning = directory.path().join("workers/provisioning");
        std::fs::create_dir_all(&provisioning).unwrap();
        let mut state = State::default();
        for (id, root) in [
            ("earlier", &earlier),
            ("older", &older),
            ("staged", &staged),
            ("provisioning", &provisioning),
        ] {
            state
                .sessions
                .insert(id.to_owned(), session(id, HarnessKind::Codex, root));
        }

        let linked = link_profile_homes_of_earlier_sessions(&state);

        assert_eq!(
            linked
                .iter()
                .map(|link| link.session_id.as_str())
                .collect::<Vec<_>>(),
            ["earlier", "older"]
        );
        for id in ["earlier", "older"] {
            let TargetLocator::LocalBare { worker_root } =
                &**state.sessions[id].target.as_ref().unwrap()
            else {
                unreachable!()
            };
            let link = worker_root.join("profile");
            assert_eq!(std::fs::read_link(&link).unwrap(), profile_home);
            assert!(link.join("auth.json").is_file());
            // The credential sync must not push through the link.
            assert!(!session_has_a_staged_home_of_its_own(&state.sessions[id]));
        }
        assert!(staged.join("profile").is_dir());
        assert!(session_has_a_staged_home_of_its_own(
            &state.sessions["staged"]
        ));
        assert!(!provisioning.join("profile").exists());

        // A second daemon start finds the links in place and changes nothing.
        assert!(link_profile_homes_of_earlier_sessions(&state).is_empty());
    }

    // An owned remote home may still contain a shared login symlink.
    #[test]
    fn host_bare_profile_probe_runs_on_ssh_and_fails_closed() {
        struct Probe(i32, &'static str);
        impl CommandExecutor for Probe {
            fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
                mj_core::targets::DeadlinePause::none()
            }
            fn cancellation_requested_without_deadline(&self) -> bool {
                false
            }
            fn execute_without_deadline(
                &self,
                command: &crate::targets::CommandSpec,
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                self.execute(command)
            }
            fn execute_with_stdin_without_deadline(
                &self,
                command: &crate::targets::CommandSpec,
                _input: &mut (dyn std::io::Read + Send),
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                self.execute(command)
            }
            fn execute(
                &self,
                command: &crate::targets::CommandSpec,
            ) -> anyhow::Result<crate::targets::CommandOutput> {
                assert_eq!(command.program, "ssh");
                assert!(command.args.last().unwrap().contains("[ -L"));
                assert!(command.args.last().unwrap().contains("auth.json"));
                assert!(
                    command
                        .args
                        .last()
                        .unwrap()
                        .contains("/source data/workers/")
                );
                if self.0 < 0 {
                    anyhow::bail!("SSH unavailable");
                }
                Ok(crate::targets::CommandOutput {
                    status: self.0,
                    stdout: self.1.as_bytes().to_vec(),
                    stderr: vec![],
                })
            }
        }
        let id = "0123456789abcdef0123456789abcdef";
        let mut record = session(id, HarnessKind::Codex, Path::new("/unused"));
        record.target = Some(Box::new(TargetLocator::SshHostBare {
            host: "source".into(),
            data_root: "/source data".into(),
        }));
        let mut runtime = mj_core::state::TargetRuntimeSettings::from(
            &mj_core::config::TargetTemplate::LocalBare,
        );
        runtime.kind = "ssh-host-bare".into();
        runtime.connection = mj_core::state::TargetConnection::Ssh {
            ssh: mj_core::config::SshConnection {
                host: "source".into(),
                user: None,
                identity_file: None,
                extra_args: vec![],
                os: Default::default(),
            },
        };
        record.target_runtime = Some(runtime.into());
        for (status, stdout, expected) in [
            (0, "owned\n", Some(StagedProfileOwnership::Owned)),
            (
                0,
                "shared_login\n",
                Some(StagedProfileOwnership::OwnedSharedLogin),
            ),
            (0, "shared_home\n", Some(StagedProfileOwnership::SharedHome)),
            (0, "unexpected\n", None),
            (1, "shared_home\n", None),
            (255, "owned\n", None),
            (-1, "", None),
        ] {
            assert_eq!(
                probe_staged_home_on_target(
                    &record,
                    &mj_core::config::Config::default(),
                    &Probe(status, stdout)
                ),
                expected
            );
            assert_eq!(
                session_has_a_staged_home_on_target(
                    &record,
                    &mj_core::config::Config::default(),
                    &Probe(status, stdout)
                ),
                expected.is_some_and(StagedProfileOwnership::owns_home)
            );
        }
        record.harness_kind = HarnessKind::OpenCode;
        assert!(session_has_a_staged_home_on_target(
            &record,
            &mj_core::config::Config::default(),
            &Probe(-1, "")
        ));
    }
}
