//! Host-only tests for importing and natively resuming a vanilla harness
//! session.
//!
//! They are ignored: each needs a signed-in harness, a container runtime and
//! a session image. Run them through `scripts/test-import-e2e.sh` (and the
//! Codex, Kimi and Grok scripts) on the host.
//!
//! The daemon owns the store's writer and `mj import` needs the daemon, so
//! every lifecycle step (import, resume, prompt, suspend, destroy) goes
//! through `mj` and the daemon it starts for the fixture's own instance and
//! storage. The test reads the fixture's store files directly.

mod common;

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::process::Command;
use std::time::{Duration, Instant};

use anyhow::{Context, Result, bail, ensure};
use common::{DaemonStorage, own_test_daemons};
use mj_checkpoint::archive::read_archive_verified;
use mj_core::config::{
    CONFIG_VERSION, Config, ContainerTemplate, HarnessKind, HarnessProfile, ProjectBundle,
    ProjectRepository, TargetTemplate,
};
use mj_core::state::{SessionRecord, SessionState, State};

/// The instance the fixture's daemon runs as.
const IMPORT_INSTANCE: &str = "import-e2e";

/// The workspace the fixture imports into.
const IMPORT_WORKSPACE: &str = "import-e2e";

fn required_path(name: &str) -> PathBuf {
    PathBuf::from(std::env::var_os(name).unwrap_or_else(|| panic!("{name} is required")))
}

/// Run `command` and return its standard output, failing on a non-zero exit.
fn run(command: &mut Command) -> Result<String> {
    let output = mj_core::subprocess::run_with_input(command, &[])?;
    ensure!(
        output.status.success(),
        "{:?} failed: {}",
        command,
        String::from_utf8_lossy(&output.stderr)
    );
    Ok(String::from_utf8_lossy(&output.stdout).into_owned())
}

/// The store, configuration and daemon the host test owns. Saving its config
/// and state can never reach the host's own: the paths are the fixture's, and
/// every `mj` it runs names them.
struct ImportFixture {
    config: PathBuf,
    data: PathBuf,
    database: PathBuf,
    // Dropped last: stops the daemon the fixture's `mj` started, then
    // removes the storage.
    _storage: DaemonStorage,
}

impl ImportFixture {
    /// Save the test's configuration (one profile, one local Podman target
    /// and the bundles) and an empty state into fresh storage, and create the
    /// workspace imports go to.
    fn new(
        image: String,
        profile_id: &str,
        profile: HarnessProfile,
        bundles: BTreeMap<String, ProjectBundle>,
    ) -> Result<Self> {
        let directory = tempfile::Builder::new().prefix("mj-import-").tempdir()?;
        let config = directory.path().join("config");
        let data = directory.path().join("data");
        std::fs::create_dir_all(&config)?;
        std::fs::create_dir_all(&data)?;
        let database = data.join("mj.sqlite3");
        let fixture = Self {
            _storage: DaemonStorage::new(directory, config.clone(), data.clone()),
            config,
            data,
            database,
        };
        let settings = Config {
            version: CONFIG_VERSION,
            profiles: BTreeMap::from([(profile_id.to_owned(), profile)]),
            bundles,
            targets: BTreeMap::from([(
                "podman".into(),
                TargetTemplate::LocalPodman {
                    container: ContainerTemplate {
                        gpus: None,
                        shm_size: None,
                        memory_hard_limit: None,
                        build_cache: None,
                        image,
                        pull_policy: Default::default(),
                        platform: None,
                        cpus: None,
                        memory: None,
                        environment: Default::default(),
                        workspace_storage: Default::default(),
                    },
                },
            )]),
            ..Config::default()
        };
        settings.save_to(&fixture.config.join("config.toml"))?;
        mj_controller::database::save_state_to(&fixture.database, &State::default())?;
        // A fresh store lists no workspace (the default one appears once it
        // holds a session), and `mj import` needs one, as a person's first
        // `mj` makes.
        run(&mut fixture.mj(&["workspaces", "create", IMPORT_WORKSPACE]))?;
        Ok(fixture)
    }

    /// The test's `mj` against the fixture's instance and storage, with the
    /// environment of the host test, which holds the harness's signed-in home.
    fn mj(&self, args: &[&str]) -> Command {
        let mut command = Command::new(env!("CARGO_BIN_EXE_mj"));
        command
            .args(["--instance", IMPORT_INSTANCE])
            .args(args)
            .env("MJ_CONFIG_DIR", &self.config)
            .env("MJ_DATA_DIR", &self.data)
            .env("MJOLNIR_NO_UPDATE_CHECK", "1");
        own_test_daemons(&mut command);
        command
    }

    fn load_state(&self) -> Result<State> {
        mj_controller::database::load_state_from(&self.database)
    }

    fn session(&self, session_id: &str) -> Result<Option<SessionRecord>> {
        Ok(self.load_state()?.sessions.get(session_id).cloned())
    }

    /// The newest sequence of the session's transcript.
    fn latest_seq(&self, session_id: &str) -> Result<u64> {
        let page: serde_json::Value = serde_json::from_str(&run(&mut self.mj(&[
            "transcript",
            "--session",
            session_id,
            "--limit",
            "1",
            "--json",
        ]))?)
        .context("read the transcript page")?;
        Ok(page["latest_seq"].as_u64().unwrap_or_default())
    }

    /// The text of every transcript item of `roles` after `after_seq`, and
    /// the newest sequence of the transcript, paging as `next_after_seq`
    /// directs.
    fn transcript_after(
        &self,
        session_id: &str,
        mut after_seq: u64,
        roles: &[&str],
    ) -> Result<(Vec<String>, u64)> {
        let mut texts = Vec::new();
        loop {
            let after = after_seq.to_string();
            let mut args = vec![
                "transcript",
                "--session",
                session_id,
                "--after-seq",
                &after,
                "--json",
            ];
            for role in roles {
                args.extend(["--role", role]);
            }
            let page: serde_json::Value = serde_json::from_str(&run(&mut self.mj(&args))?)
                .context("read the transcript page")?;
            let items = page["items"].as_array().cloned().unwrap_or_default();
            for item in &items {
                texts.push(item["text"].as_str().unwrap_or_default().to_owned());
            }
            let latest = page["latest_seq"].as_u64().unwrap_or_default();
            let next = page["next_after_seq"].as_u64().unwrap_or_default();
            if items.is_empty() || next <= after_seq || next >= latest {
                return Ok((texts, latest));
            }
            after_seq = next;
        }
    }
}

/// Destroys the imported session as the test ends, however it ends, and
/// waits for it to go before the fixture's daemon stops: a completed suspend
/// removes the session's container, and a test that fails before then would
/// leave it running. Destroy stops a running worker too.
struct DestroyAtEnd<'a> {
    fixture: &'a ImportFixture,
    session_id: String,
}

impl Drop for DestroyAtEnd<'_> {
    fn drop(&mut self) {
        if let Err(error) =
            run(&mut self
                .fixture
                .mj(&["destroy", "--session", &self.session_id, "--json"]))
        {
            eprintln!("destroy the imported session: {error:#}");
            return;
        }
        // `mj destroy` answers once the daemon accepted it.
        let deadline = Instant::now() + Duration::from_secs(5 * 60);
        while Instant::now() < deadline {
            match self.fixture.session(&self.session_id) {
                Ok(None) => return,
                Ok(Some(_)) => std::thread::sleep(Duration::from_secs(1)),
                Err(error) => {
                    eprintln!("read the store while destroying the imported session: {error:#}");
                    return;
                }
            }
        }
        eprintln!("the imported session was not destroyed");
    }
}

/// What a resumed session must do: the prompt it is given, the reply that
/// proves the harness resumed natively, and how long to wait.
struct ResumeExercise {
    expected_native_session_id: String,
    archived_frontier: u64,
    prompt: String,
    expected_reply: String,
    timeout_secs: u32,
    case_sensitive: bool,
}

/// Import a session with `import_command`, resume it on the fixture's Podman
/// target, exercise it, then suspend.
fn import_and_resume(
    fixture: &ImportFixture,
    import_command: &mut Command,
    profile_id: &str,
    exercise: impl FnOnce(String, u64) -> ResumeExercise,
    require_transcript: bool,
) -> Result<()> {
    run(import_command).context("mj import")?;
    let state = fixture.load_state()?;
    let (session_id, imported) = state
        .sessions
        .iter()
        .next()
        .context("the import created no session")?;
    let session_id = session_id.clone();
    ensure!(
        imported.state == SessionState::Stopped,
        "imported state = {:?}, want Stopped",
        imported.state
    );
    let checkpoint = imported
        .checkpoint
        .as_ref()
        .context("the imported session has no checkpoint")?;
    let archive = read_archive_verified(&checkpoint.archive_path)?;
    ensure!(
        imported.native_session_id.as_deref()
            == Some(archive.manifest.session.native_session_id.as_str()),
        "archive native session {:?}, session {:?}",
        archive.manifest.session.native_session_id,
        imported.native_session_id
    );
    let canonical = archive.canonical_session()?;
    ensure!(
        !require_transcript || !canonical.transcript.is_empty(),
        "the archived canonical transcript is empty"
    );

    let _destroy = DestroyAtEnd {
        fixture,
        session_id: session_id.clone(),
    };
    run(&mut fixture.mj(&[
        "resume",
        "--session",
        &session_id,
        "--profile",
        profile_id,
        "--target",
        "podman",
        "--json",
    ]))?;
    // `mj resume` answers once the daemon has accepted the resume.
    wait_for_resumed_session(fixture, &session_id)?;
    let spec = exercise(
        archive.manifest.session.native_session_id.clone(),
        canonical.event_frontier,
    );
    exercise_resumed_session(fixture, &session_id, &spec)?;
    run(&mut fixture.mj(&["suspend", "--session", &session_id, "--json"]))?;
    // `mj suspend` answers once the daemon has accepted the suspend.
    let suspended = wait_for_suspended_session(fixture, &session_id)?;
    let checkpoint = suspended
        .checkpoint
        .as_ref()
        .context("the suspended session has no checkpoint")?;
    read_archive_verified(&checkpoint.archive_path)?;
    Ok(())
}

/// Wait until the resumed session runs; fail with the session's own error
/// when its resume failed instead: back to Stopped once it had left it, or in
/// Error or Lost.
fn wait_for_resumed_session(fixture: &ImportFixture, session_id: &str) -> Result<()> {
    // A first resume can pull the session image and install the harness in
    // the new container, which takes minutes.
    let deadline = Instant::now() + Duration::from_secs(15 * 60);
    let mut started = false;
    loop {
        let session = fixture
            .session(session_id)?
            .context("the resumed session is missing from the store")?;
        match session.state {
            SessionState::Running => return Ok(()),
            SessionState::Error | SessionState::Lost => bail!(
                "the resume ended {:?}: {}",
                session.state,
                session.last_error.as_deref().unwrap_or("no error recorded")
            ),
            SessionState::Stopped if started => bail!(
                "the resume failed: {}",
                session.last_error.as_deref().unwrap_or("no error recorded")
            ),
            SessionState::Stopped => {}
            _ => started = true,
        }
        ensure!(
            Instant::now() < deadline,
            "the session is still {:?} after waiting for its resume",
            session.state
        );
        std::thread::sleep(Duration::from_secs(1));
    }
}

/// Wait until the suspend has stopped the running session. The suspend's
/// recovery copy is a sealed session mirror; the checkpoint archive stays
/// the import's.
fn wait_for_suspended_session(fixture: &ImportFixture, session_id: &str) -> Result<SessionRecord> {
    let deadline = Instant::now() + Duration::from_secs(15 * 60);
    loop {
        let session = fixture
            .session(session_id)?
            .context("the suspended session is missing from the store")?;
        match session.state {
            SessionState::Stopped => return Ok(session),
            SessionState::Error | SessionState::Lost => bail!(
                "the suspend ended {:?}: {}",
                session.state,
                session.last_error.as_deref().unwrap_or("no error recorded")
            ),
            state if Instant::now() > deadline => {
                bail!("the session is still {state:?} after waiting for its suspend")
            }
            _ => std::thread::sleep(Duration::from_secs(1)),
        }
    }
}

fn exercise_resumed_session(
    fixture: &ImportFixture,
    session_id: &str,
    exercise: &ResumeExercise,
) -> Result<()> {
    // The daemon records the native session the resumed harness reported (a
    // started session always reports one); a fresh session would have
    // replaced the imported id.
    let resumed = fixture
        .session(session_id)?
        .context("the resumed session is missing from the store")?;
    ensure!(
        resumed.native_session_id.as_deref() == Some(exercise.expected_native_session_id.as_str()),
        "native session = {:?}, want {:?}",
        resumed.native_session_id,
        exercise.expected_native_session_id
    );
    let before_prompt = fixture.latest_seq(session_id)?;
    let timeout = exercise.timeout_secs.to_string();
    // `mj prompt` waits for the turn to end.
    run(&mut fixture.mj(&[
        "prompt",
        "--session",
        session_id,
        "--timeout",
        &timeout,
        "--json",
        &exercise.prompt,
    ]))?;
    // The reply reaches the transcript as the daemon projects the turn's
    // events, a moment after the turn ends.
    let mut reply = String::new();
    let mut matched = false;
    for _ in 0..10 {
        reply = fixture
            .transcript_after(session_id, before_prompt, &["agent"])?
            .0
            .concat();
        matched = if exercise.case_sensitive {
            reply.contains(&exercise.expected_reply)
        } else {
            reply
                .to_lowercase()
                .contains(&exercise.expected_reply.to_lowercase())
        };
        if matched {
            break;
        }
        std::thread::sleep(Duration::from_secs(1));
    }
    ensure!(
        matched,
        "reply did not contain {:?}: {reply}",
        exercise.expected_reply
    );
    // The resume's own notes, read once the reply is in so every earlier
    // event is projected. A harness that could not load the native session
    // starts a fresh one, which the worker reports as not resumed: the note
    // "harness session started", and a new native id, checked above. Other
    // notes, such as a harness's own warnings, say nothing about the resume.
    let (messages, _) =
        fixture.transcript_after(session_id, exercise.archived_frontier, &["system"])?;
    ensure!(
        !messages
            .iter()
            .any(|message| message == "harness session started"),
        "resume messages: {messages:?}"
    );
    Ok(())
}

fn github_bundle(id: &str, repository: String) -> ProjectBundle {
    ProjectBundle {
        primary_repo: id.into(),
        repositories: vec![ProjectRepository {
            id: id.into(),
            github: Some(repository),
            local: None,
            destination: id.into(),
            git_ref: None,
            mbx_namespace: None,
        }],
    }
}

#[test]
#[ignore = "requires a signed-in Claude, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_claude_session_resumes_natively() -> Result<()> {
    let claude_home = required_path("CLAUDE_CONFIG_DIR");
    let repository = std::env::var("MJ_IMPORT_E2E_REPOSITORY")?;
    let image = std::env::var("MJ_IMPORT_E2E_IMAGE")?;
    // The test owns a fresh directory for its scratch clone, so no variable
    // can point a removal at anything else.
    let root = tempfile::tempdir()?;
    let scratch = root.path().join("scratch");
    run(Command::new("git")
        .args([
            "clone",
            &format!("https://github.com/{repository}.git"),
            "scratch",
        ])
        .current_dir(root.path()))?;
    run(Command::new("claude")
        .args([
            "-p",
            "append a line to notes.md and remember the word zanzibar",
        ])
        .current_dir(&scratch)
        .env("CLAUDE_CONFIG_DIR", &claude_home))?;

    let profile = HarnessProfile::new(HarnessKind::Claude, claude_home.clone());
    let fixture = ImportFixture::new(
        image,
        "claude-e2e",
        profile,
        BTreeMap::from([("scratch".into(), github_bundle("scratch", repository))]),
    )?;
    let mut command = fixture.mj(&["import", "claude", "--latest", "--bundle", "scratch"]);
    command.env("CLAUDE_CONFIG_DIR", &claude_home);
    import_and_resume(
        &fixture,
        &mut command,
        "claude-e2e",
        |native, frontier| ResumeExercise {
            expected_native_session_id: native,
            archived_frontier: frontier,
            prompt: "what word did I ask you to remember?".into(),
            expected_reply: "zanzibar".into(),
            timeout_secs: 60,
            case_sensitive: false,
        },
        true,
    )
}

/// The shared body of the Kimi, Grok and Codex tests: an existing native
/// session of the signed-in harness, imported by id.
fn import_harness(
    kind: HarnessKind,
    name: &str,
    home_env: &str,
    session_env: &str,
    repository_env: &str,
    token: &str,
) -> Result<()> {
    let home = required_path(home_env);
    let native_session_id = std::env::var(session_env)?;
    let repository = std::env::var(repository_env)?;
    let image = std::env::var("MJ_IMPORT_E2E_IMAGE")?;
    let profile_id = format!("{name}-e2e");
    let bundle_id = format!("{name}-source");
    let fixture = ImportFixture::new(
        image,
        &profile_id,
        HarnessProfile::new(kind, home.clone()),
        BTreeMap::from([(bundle_id.clone(), github_bundle(&bundle_id, repository))]),
    )?;
    let mut command = fixture.mj(&[
        "import",
        name,
        "--session",
        &native_session_id,
        "--bundle",
        &bundle_id,
    ]);
    command.env(home_env, &home);
    import_and_resume(
        &fixture,
        &mut command,
        &profile_id,
        |native, frontier| ResumeExercise {
            expected_native_session_id: native,
            archived_frontier: frontier,
            prompt: format!("Reply exactly {token}."),
            expected_reply: token.into(),
            timeout_secs: 120,
            case_sensitive: true,
        },
        false,
    )
}

#[test]
#[ignore = "requires a signed-in Kimi Code, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_kimi_session_resumes_natively() -> Result<()> {
    import_harness(
        HarnessKind::Kimi,
        "kimi",
        "KIMI_CODE_HOME",
        "MJ_IMPORT_E2E_KIMI_SESSION",
        "MJ_IMPORT_E2E_KIMI_REPOSITORY",
        "KIMI_NATIVE_RESUME_OK",
    )
}

#[test]
#[ignore = "requires a signed-in Grok Build, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_grok_session_resumes_natively() -> Result<()> {
    import_harness(
        HarnessKind::Grok,
        "grok",
        "GROK_HOME",
        "MJ_IMPORT_E2E_GROK_SESSION",
        "MJ_IMPORT_E2E_GROK_REPOSITORY",
        "GROK_NATIVE_RESUME_OK",
    )
}

#[test]
#[ignore = "requires a signed-in Codex, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE"]
fn imported_codex_session_resumes_natively() -> Result<()> {
    import_harness(
        HarnessKind::Codex,
        "codex",
        "CODEX_HOME",
        "MJ_IMPORT_E2E_CODEX_SESSION",
        "MJ_IMPORT_E2E_CODEX_REPOSITORY",
        "CODEX_NATIVE_RESUME_OK",
    )
}
