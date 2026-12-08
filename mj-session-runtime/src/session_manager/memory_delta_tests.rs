//! Protocol-111 project-memory turn sync against a real worker. A spying
//! relay between the daemon-side client and the worker's control socket
//! records every request, can change the world at a chosen request, and can
//! cut the connection there.

use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};

use mj_core::project_memory::{
    CanonicalMemory, ProjectMemorySnapshot, ProjectMemoryStore, SwapOutcome, commit_canonical,
    read_canonical_state,
};
use mj_core::relay::{ProjectMemoryTransferAction as Action, RelayRequest, RelayRequestEnvelope};
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::UnixStream;

use super::stand_in::{LEASED_RELAY_SESSION, register_leased_relay_session};
use super::*;
use crate::test_isolation::{IsolatedTest, test_name};

/// One request the daemon sent to the worker.
#[derive(Debug, Clone)]
struct Seen {
    name: String,
    /// Digests asked for by a `ReadTurnBlobs`.
    digests: usize,
    /// Wire size of the request frame.
    bytes: usize,
}

type Hook = Box<dyn FnMut(&Seen) -> bool + Send>;

#[derive(Default)]
struct Spy {
    requests: Mutex<Vec<Seen>>,
    /// Runs before a request is forwarded; returning true cuts the connection.
    hook: Mutex<Option<Hook>>,
}

impl Spy {
    fn names(&self) -> Vec<String> {
        self.requests
            .lock()
            .unwrap()
            .iter()
            .map(|seen| seen.name.clone())
            .collect()
    }

    fn count(&self, name: &str) -> usize {
        self.names().iter().filter(|seen| *seen == name).count()
    }

    fn blob_reads(&self) -> Vec<usize> {
        self.requests
            .lock()
            .unwrap()
            .iter()
            .filter(|seen| seen.name == "ReadTurnBlobs")
            .map(|seen| seen.digests)
            .collect()
    }

    fn upload_bytes(&self) -> usize {
        self.requests
            .lock()
            .unwrap()
            .iter()
            .filter(|seen| seen.name == "AppendUpload")
            .map(|seen| seen.bytes)
            .sum()
    }
}

fn observe(request: &RelayRequestEnvelope, bytes: usize) -> Seen {
    let (name, digests) = match &request.request {
        RelayRequest::ProjectMemoryTransfer { action } => {
            let name = format!("{action:?}");
            let name = name.split([' ', '{', '(']).next().unwrap().to_owned();
            let digests = match action {
                Action::ReadTurnBlobs { digests, .. } => digests.len(),
                _ => 0,
            };
            (name, digests)
        }
        other => (other.method_name().to_owned(), 0),
    };
    Seen {
        name,
        digests,
        bytes,
    }
}

/// A client connection to the worker whose traffic goes through `spy`.
fn spied_client(stream: UnixStream, spy: Arc<Spy>) -> RelayClient {
    let (controller, near) = tokio::io::duplex(1 << 20);
    let (near_reader, mut near_writer) = tokio::io::split(near);
    let (mut socket_reader, mut socket_writer) = stream.into_split();
    mj_core::runtime::spawn(async move {
        let mut requests = BufReader::new(near_reader);
        loop {
            let mut line = String::new();
            if requests.read_line(&mut line).await.unwrap_or(0) == 0 {
                break;
            }
            let envelope: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
            let seen = observe(&envelope, line.len());
            spy.requests.lock().unwrap().push(seen.clone());
            let cut = spy
                .hook
                .lock()
                .unwrap()
                .as_mut()
                .is_some_and(|hook| hook(&seen));
            if cut {
                break;
            }
            if socket_writer.write_all(line.as_bytes()).await.is_err() {
                break;
            }
        }
        let _ = socket_writer.shutdown().await;
    });
    mj_core::runtime::spawn(async move {
        let _ = tokio::io::copy(&mut socket_reader, &mut near_writer).await;
        let _ = near_writer.shutdown().await;
    });
    crate::worker_client::test_fixtures::duplex_relay_client(controller, LEASED_RELAY_SESSION)
}

struct World {
    directory: tempfile::TempDir,
    root: PathBuf,
    replica: PathBuf,
    canonical: PathBuf,
    daemon: Option<mj_core::runtime::JoinHandle<anyhow::Result<()>>>,
}

fn text(files: &[(&str, String)]) -> ProjectMemorySnapshot {
    ProjectMemorySnapshot {
        files: files
            .iter()
            .map(|(path, content)| (path.to_string(), content.clone()))
            .collect(),
    }
}

fn commit(canonical: &Path, session: &str, tree: &ProjectMemorySnapshot) {
    let state = read_canonical_state(canonical).unwrap();
    assert_eq!(
        commit_canonical(canonical, &state, session, tree, None).unwrap(),
        SwapOutcome::Swapped
    );
}

impl World {
    /// A real worker whose replica and baseline hold `base`, and a canonical
    /// tree `canonical` the worker has not seen.
    async fn new(base: &ProjectMemorySnapshot, canonical: &ProjectMemorySnapshot) -> Self {
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path().join("worker");
        let replica = directory.path().join("replica");
        let baseline = directory.path().join("baseline");
        let canonical_root = directory.path().join("canonical/memory");
        mj_core::project_memory::render_memory_tree(&replica, base, false).unwrap();
        mj_core::project_memory::render_memory_tree(&baseline, base, false).unwrap();
        commit(&canonical_root, "seed", canonical);
        let mut durable =
            mj_worker::relay::DurableRelay::open(&root, LEASED_RELAY_SESSION, "test").unwrap();
        durable
            .record_observation(mj_core::relay::RelayObservation::Closed)
            .unwrap();
        drop(durable);
        let config: mj_core::worker_launch::WorkerLaunchConfig =
            serde_json::from_value(serde_json::json!({
                "session_id": LEASED_RELAY_SESSION, "harness": "codex",
                "harness_home": directory.path(), "bridge_command": "/usr/bin/false",
                "bridge_args": [], "environment": {}, "cwd": directory.path(),
                "execution_policy": true,
                "project_memory": {
                    "project_key": "project", "root": replica, "baseline_root": baseline,
                }
            }))
            .unwrap();
        let daemon =
            mj_core::runtime::spawn(mj_worker::worker_runtime::run_daemon(root.clone(), config));
        Self {
            directory,
            root,
            replica,
            canonical: canonical_root,
            daemon: Some(daemon),
        }
    }

    async fn connect(&self, spy: Arc<Spy>) -> RelayClient {
        let socket = self.root.join("control.sock");
        let stream = tokio::time::timeout(std::time::Duration::from_secs(10), async {
            loop {
                if let Ok(stream) = UnixStream::connect(&socket).await {
                    break stream;
                }
                assert!(
                    !self.daemon.as_ref().unwrap().is_finished(),
                    "real worker exited before accepting"
                );
                tokio::time::sleep(std::time::Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
        spied_client(stream, spy)
    }

    fn edit_replica(&self, path: &str, content: &str) {
        std::fs::write(self.replica.join(path.trim_start_matches('/')), content).unwrap();
    }

    fn replica_tree(&self) -> ProjectMemorySnapshot {
        ProjectMemoryStore::new(&self.replica).snapshot().unwrap()
    }

    fn canonical_state(&self) -> CanonicalMemory {
        read_canonical_state(&self.canonical).unwrap()
    }

    async fn sync(&self, client: &mut RelayClient) -> anyhow::Result<bool> {
        let target = ProjectMemorySyncTarget {
            canonical_root: self.canonical.clone(),
            relay: CommandSpec::new("unused", ["unused"]),
        };
        standalone::sync_turn_project_memory(
            client,
            &target,
            LEASED_RELAY_SESSION,
            &mj_core::config::Config::default(),
            tokio_util::sync::CancellationToken::new(),
        )
        .await
    }
}

impl Drop for World {
    fn drop(&mut self) {
        if let Some(daemon) = self.daemon.take() {
            daemon.abort();
        }
        let _ = &self.directory;
    }
}

/// `count` files of about `kilobytes` KiB each, distinct and compressible.
fn notes(count: usize, kilobytes: usize) -> BTreeMap<String, String> {
    (0..count)
        .map(|index| {
            (
                format!("/note-{index:02}.md"),
                format!("note {index} line of memory text\n").repeat(kilobytes * 1024 / 32),
            )
        })
        .collect()
}

fn names(spy: &Spy) -> Vec<String> {
    let mut names = spy.names();
    names.dedup();
    names
}

// A pure pull sends no worker content, and the agent hears exactly what changed.
async fn pure_pull(notice: bool) {
    let base = ProjectMemorySnapshot {
        files: notes(60, 4),
    };
    assert!(
        serde_json::to_vec(&base).unwrap().len() > 200 * 1024,
        "the tree must dwarf any delta"
    );
    let mut canonical = base.clone();
    canonical
        .files
        .insert("/note-07.md".into(), "edited on canonical\n".repeat(40));
    canonical.files.remove("/note-08.md");
    canonical
        .files
        .insert("/added.md".into(), "added on canonical\n".repeat(40));
    let world = World::new(&base, &canonical).await;
    let spy = Arc::new(Spy::default());
    let mut client = world.connect(spy.clone()).await;
    assert!(world.sync(&mut client).await.unwrap());

    assert_eq!(world.replica_tree(), canonical);
    assert_eq!(world.canonical_state().tree, canonical);
    assert_eq!(spy.count("ReadTurnBlobs"), 0, "{:?}", names(&spy));
    assert_eq!(spy.count("BeginTurnManifest"), 1);
    assert_eq!(spy.count("BeginTurnSnapshot"), 0);
    // Two new contents cross; the sixty untouched files do not.
    assert!(
        spy.upload_bytes() < 8 * 1024,
        "a delta of two small notes uploaded {} bytes",
        spy.upload_bytes()
    );
    if notice {
        let notices = crate::database::pending_mailbox_events(10).unwrap();
        assert_eq!(notices.len(), 1);
        let event: mj_core::mailbox::MailboxEvent =
            serde_json::from_str(&notices[0].event_json).unwrap();
        assert_eq!(
            event.body,
            mj_core::mailbox::MailboxEventBody::PlainText {
                text: "Project memory changed. Reread MEMORY.md and the affected notes. Added added.md. Updated note-07.md. Removed note-08.md.".into()
            }
        );
    }
    assert!(
        world.sync(&mut client).await.unwrap(),
        "an in-sync worker is a completed sync"
    );
    assert_eq!(spy.count("ReadTurnBlobs"), 0);
}

// The worker edits one file while canonical changed five others: only the
// edit is read from the worker.
async fn dirty_push_with_unrelated_canonical_edits() {
    let base = ProjectMemorySnapshot {
        files: notes(10, 32),
    };
    let mut canonical = base.clone();
    for index in 0..5 {
        canonical.files.insert(
            format!("/note-{index:02}.md"),
            format!("canonical rewrite {index}\n").repeat(1500),
        );
    }
    let world = World::new(&base, &canonical).await;
    world.edit_replica("/note-09.md", "worker rewrite\n");
    let spy = Arc::new(Spy::default());
    let mut client = world.connect(spy.clone()).await;
    assert!(world.sync(&mut client).await.unwrap());

    let mut expected = canonical.clone();
    expected
        .files
        .insert("/note-09.md".into(), "worker rewrite\n".into());
    assert_eq!(world.canonical_state().tree, expected);
    assert_eq!(world.replica_tree(), expected);
    assert_eq!(spy.blob_reads(), vec![1], "{:?}", names(&spy));
}

// Canonical changes the same file while the daemon reads the worker's edit:
// the compare-and-swap retries, asks only for the base it now needs, and
// merges all three versions.
async fn cas_retry_fetches_the_newly_needed_base() {
    let base = text(&[("/shared.md", "one\ntwo\nthree\n".into())]);
    let world = World::new(&base, &base).await;
    world.edit_replica("/shared.md", "ONE\ntwo\nthree\n");
    let spy = Arc::new(Spy::default());
    let canonical = world.canonical.clone();
    let mut raced = false;
    *spy.hook.lock().unwrap() = Some(Box::new(move |seen| {
        if seen.name == "ReadTurnBlobs" && !raced {
            raced = true;
            commit(
                &canonical,
                "other",
                &text(&[("/shared.md", "one\ntwo\nTHREE\n".into())]),
            );
        }
        false
    }));
    let mut client = world.connect(spy.clone()).await;
    assert!(world.sync(&mut client).await.unwrap());

    let merged = text(&[("/shared.md", "ONE\ntwo\nTHREE\n".into())]);
    assert_eq!(world.canonical_state().tree, merged);
    assert_eq!(world.replica_tree(), merged);
    // First the replica's text, then only the base that the race made needed.
    assert_eq!(spy.blob_reads(), vec![1, 1], "{:?}", names(&spy));
}

// An edit lands on the replica while its delivery is in flight: the worker
// reports Dirty and one more round carries that edit.
async fn dirty_delivery_runs_one_more_round() {
    let base = text(&[("/a.md", "a\n".into()), ("/b.md", "b\n".into())]);
    let mut canonical = base.clone();
    canonical
        .files
        .insert("/a.md".into(), "a from canonical\n".into());
    let world = World::new(&base, &canonical).await;
    let spy = Arc::new(Spy::default());
    let replica = world.replica.clone();
    let mut edited = false;
    *spy.hook.lock().unwrap() = Some(Box::new(move |seen| {
        if seen.name == "BeginUpload" && !edited {
            edited = true;
            std::fs::write(replica.join("b.md"), "b edited mid-delivery\n").unwrap();
        }
        false
    }));
    let mut client = world.connect(spy.clone()).await;
    assert!(world.sync(&mut client).await.unwrap());

    assert_eq!(spy.count("BeginTurnManifest"), 2, "{:?}", names(&spy));
    let expected = text(&[
        ("/a.md", "a from canonical\n".into()),
        ("/b.md", "b edited mid-delivery\n".into()),
    ]);
    assert_eq!(world.replica_tree(), expected);
    assert_eq!(world.canonical_state().tree, expected);
}

// The connection dies after canonical recorded the handout but before the
// worker applied it: the next sync finishes the delivery from the record.
async fn interrupted_delivery_is_recovered_by_the_next_sync() {
    let base = text(&[("/a.md", "a\n".into()), ("/b.md", "b\n".into())]);
    let mut canonical = base.clone();
    canonical
        .files
        .insert("/a.md".into(), "a from canonical\n".into());
    let world = World::new(&base, &canonical).await;
    world.edit_replica("/b.md", "b local\n");
    let spy = Arc::new(Spy::default());
    *spy.hook.lock().unwrap() = Some(Box::new(|seen| seen.name == "BeginUpload"));
    let mut client = world.connect(spy.clone()).await;
    world
        .sync(&mut client)
        .await
        .expect_err("the cut connection must fail the sync");
    drop(client);
    let state = world.canonical_state();
    assert!(
        state.absorbed.contains_key(LEASED_RELAY_SESSION),
        "canonical recorded the handout"
    );
    let merged = text(&[
        ("/a.md", "a from canonical\n".into()),
        ("/b.md", "b local\n".into()),
    ]);
    assert_eq!(state.tree, merged);
    assert_eq!(
        world.replica_tree().files["/a.md"],
        "a\n",
        "not yet applied"
    );

    let again = Arc::new(Spy::default());
    let mut client = world.connect(again.clone()).await;
    assert!(world.sync(&mut client).await.unwrap());
    assert_eq!(world.replica_tree(), merged);
    assert_eq!(world.canonical_state().tree, merged);
    assert_eq!(again.count("ReadTurnBlobs"), 0, "{:?}", names(&again));
}

#[cfg(unix)]
#[tokio::test]
async fn delta_turn_sync_against_a_real_worker() {
    const CHILD: &str = "MJ_TEST_DELTA_TURN_SYNC_CHILD";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(
            module_path!(),
            "delta_turn_sync_against_a_real_worker",
        ))
        .env(CHILD, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path().join("config"))
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    pure_pull(true).await;
    dirty_push_with_unrelated_canonical_edits().await;
    cas_retry_fetches_the_newly_needed_base().await;
    dirty_delivery_runs_one_more_round().await;
    interrupted_delivery_is_recovered_by_the_next_sync().await;
}
