pub(crate) use super::stand_in::*;
use super::*;
use crate::targets::{CommandPlan, TargetRecoveryPlan};
#[cfg(unix)]
use crate::test_isolation::{IsolatedTest, test_name};
use mj_core::hex::lower_hex;

// Only the Unix lifecycle tests deliver mail through a real worker receipt.
#[cfg(unix)]
fn record_mailbox_receipt(key: &str, command: &str, ordinal: u64) -> anyhow::Result<()> {
    anyhow::ensure!(crate::database::begin_mailbox_attempt(
        key,
        command,
        "test-attempt"
    )?);
    crate::database::mark_mailbox_event_accepted_for_attempt(key, command, ordinal, "test-attempt")
}

#[tokio::test]
async fn actor_submission_fence_marker_survives_submit_reply() {
    for uncertain in [false, true] {
        let error = anyhow::anyhow!("fenced").context(actor::SubmissionFenced);
        let error = if uncertain {
            error
        } else {
            error.context(actor::NotSent)
        };
        let (send, response) = oneshot::channel();
        send.send(Err(actor::submit_failure(&error))).unwrap();
        let received = PendingRelaySubmit { response }.wait().await.unwrap_err();
        assert!(is_submission_fenced(&received));
        assert_eq!(
            received
                .downcast_ref::<mj_client::session::DeliveryUnconfirmed>()
                .is_some(),
            uncertain
        );
    }
}

/// I1-12: a relay's final rejection reaches the user as the relay's reason
/// alone, not "relay 2.20.0 could not perform submit: relay rejected request
/// (InvalidState): …", and is not reported as unconfirmed.
// Hard-won: 8bf21ad0: A definite relay refusal must not return as an unconfirmed delivery or leak its error chain.
#[test]
fn a_final_rejection_tells_the_submitter_only_the_relays_reason() {
    let rejected = anyhow::Error::new(crate::worker_client::RelayRejected(
        mj_core::relay::relay_protocol_error(
            mj_core::relay::RelayErrorCode::InvalidState,
            "/clear requires an idle session",
            false,
            None,
        ),
    ))
    .context("relay 2.20.0 could not perform submit");
    let failure = actor::submit_failure(&rejected);
    assert!(!failure.unconfirmed);
    assert_eq!(
        failure.code,
        Some(mj_core::relay::RelayErrorCode::InvalidState)
    );
    assert_eq!(failure.message, "/clear requires an idle session");

    let lost = anyhow::anyhow!("connection reset").context("relay 2.20.0 could not perform submit");
    let failure = actor::submit_failure(&lost);
    assert!(failure.unconfirmed);
    assert!(failure.message.contains("connection reset"));
}

fn recovery_source_target() -> mj_core::state::TargetLocator {
    mj_core::state::TargetLocator::LocalBare {
        worker_root: PathBuf::from("/test-worker").join(LEASED_RELAY_SESSION),
    }
}

// Hard-won: 9317fe87c: recovery exhausted its 30-second deadline during staging.
#[tokio::test]
#[cfg_attr(windows, ignore = "worker recovery commands require Unix")]
async fn recovery_allows_preparation_longer_than_the_previous_thirty_second_deadline() {
    let directory = tempfile::tempdir().unwrap();
    let plan = WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("sh", ["-c", "sleep 31; printf dead"])
            .purpose("probe slowly staged recovery")
            .into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart after slow preparation".into(),
            commands: vec![CommandSpec::new(
                "touch",
                [directory
                    .path()
                    .join("restarted")
                    .to_string_lossy()
                    .into_owned()],
            )],
        }
        .into(),
    };
    assert_eq!(
        recover_worker(plan, false).await.unwrap(),
        WorkerRecoveryOutcome::RestartedDead
    );
    assert!(directory.path().join("restarted").exists());
}

#[tokio::test]
async fn session_adoption_deadline_also_bounds_an_unanswered_manager_request() {
    let (commands, mut requests) = mpsc::channel(1);
    let control = SessionManagerControl {
        session_gate: Arc::default(),
        credential_wakes: Arc::default(),
        harness_failure: Default::default(),
        guardian_stage1: Default::default(),
        guardian_stats: Default::default(),
        sync_repositories: Default::default(),
        model_policies: watch::channel(BTreeMap::new()).0,
        commands,
        launches: mpsc::unbounded_channel().0,
        session_cpu: watch::channel(SessionCpuTable::new()).1,
    };
    let request = mj_core::runtime::spawn(async move {
        control
            .wait_for_session("muse", Duration::from_millis(20))
            .await
    });
    let ManagerCommand::Session { mut reply, .. } = requests.recv().await.unwrap() else {
        panic!("expected Session lookup command");
    };
    // Retain the reply without answering, like an unresponsive manager.
    let error = tokio::time::timeout(Duration::from_secs(1), request)
        .await
        .expect("the adoption deadline must bound an individual request")
        .unwrap()
        .unwrap_err();
    assert!(error.to_string().contains("did not become available"));
    reply.closed().await;
}
#[cfg(unix)]
use agent_client_protocol::v1::schema::{ContentBlock, TextContent};
use sha2::Digest;

#[cfg(unix)]
fn run_session_actor(
    target: RelaySessionTarget,
    commands: mpsc::Receiver<ActorCommand>,
    releases: mpsc::UnboundedReceiver<ReturnedConnection>,
    retirement: watch::Receiver<bool>,
    view: watch::Sender<ManagedSessionView>,
    updates: CoalescedUpdateSender,
) -> impl std::future::Future<Output = ()> {
    let recovery = watch::channel(target.worker_recovery.clone()).1;
    actor::run_session_actor(
        target, commands, releases, retirement, view, updates, recovery,
    )
}

struct TestRelayJob {
    reply: oneshot::Sender<anyhow::Result<()>>,
    wake: bool,
}

impl RelayConnectionJob for TestRelayJob {
    fn wake_when_usable(&self) -> bool {
        self.wake
    }

    fn run<'a>(
        self: Box<Self>,
        _client: &'a mut RelayClient,
    ) -> futures::future::BoxFuture<'a, ()> {
        Box::pin(async move {
            let _ = self.reply.send(Ok(()));
        })
    }

    fn refuse(self: Box<Self>, error: anyhow::Error) {
        let _ = self.reply.send(Err(error));
    }
}

fn test_relay_job(
    wake: bool,
) -> (
    Box<dyn RelayConnectionJob>,
    oneshot::Receiver<anyhow::Result<()>>,
) {
    let (reply, response) = oneshot::channel();
    (Box::new(TestRelayJob { reply, wake }), response)
}

fn test_recovery_plan() -> WorkerRecoveryPlan {
    WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("printf", ["dead\n"]).into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "test restart".into(),
            commands: vec![],
        }
        .into(),
    }
}

// Hard-won: fc669db12: a command could win selection just before a new plan cleared TargetMissing.
#[tokio::test]
async fn pending_plan_is_applied_before_command_rejects_missing_target() {
    use std::future::Future;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::task::{Context, Poll};

    struct PublishOnQueueRelease {
        recovery: watch::Sender<Option<WorkerRecoveryPlan>>,
        plan: WorkerRecoveryPlan,
        fired: AtomicBool,
    }
    impl futures::task::ArcWake for PublishOnQueueRelease {
        fn wake_by_ref(this: &Arc<Self>) {
            this.fired.store(true, Ordering::SeqCst);
            this.recovery.send_replace(Some(this.plan.clone()));
        }
    }

    let mut target = target("sh");
    let plan = test_recovery_plan();
    target.worker_recovery = Some(plan.clone());
    let mut corrected = plan;
    corrected.liveness_probe = CommandSpec::new("printf", ["starting"]).into();
    let (recovery, recovery_rx) = watch::channel(target.worker_recovery.clone());
    let (commands, receiver) = mpsc::channel(1);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, _view_rx) = watch::channel(ManagedSessionView {
        error: Some(ViewError::TargetMissing("old workspace missing".into())),
        ..ManagedSessionView::default()
    });
    let (updates, _updates_rx) = coalesced_update_channel();
    let mut actor = Box::pin(actor::run_session_actor(
        target,
        receiver,
        releases_rx,
        retirement_rx,
        view_tx,
        updates,
        recovery_rx,
    ));
    assert!(futures::poll!(actor.as_mut()).is_pending());

    let (job, mut result) = test_relay_job(true);
    commands.try_send(ActorCommand::RelayJob { job }).unwrap();
    // A full queue parks this reservation. Dequeuing the job wakes its waiter
    // synchronously, publishing the plan after select picked the command.
    let wake = Arc::new(PublishOnQueueRelease {
        recovery,
        plan: corrected,
        fired: AtomicBool::new(false),
    });
    let waker = futures::task::waker(wake.clone());
    let mut context = Context::from_waker(&waker);
    let mut reservation = Box::pin(commands.reserve());
    assert!(matches!(
        reservation.as_mut().poll(&mut context),
        Poll::Pending
    ));
    assert!(futures::poll!(actor.as_mut()).is_pending());
    assert!(
        wake.fired.load(Ordering::SeqCst),
        "the plan was not published during dequeue"
    );
    let error = result
        .try_recv()
        .expect("actor answered the job")
        .unwrap_err();
    assert!(
        RelayJobDeferred::marks(&error),
        "stale missing-target error: {error:#}"
    );
    assert_eq!(error.to_string(), RELAY_JOB_RECONNECTING);
}

// Hard-won: post-create credential sync: recovery metadata changes must not retire a connected actor.
#[test]
fn recovery_plan_changes_keep_only_the_same_actor_identity() {
    let mut original = target("relay");
    original.worker_recovery = Some(test_recovery_plan());
    let mut changed = original.clone();
    changed.worker_recovery.as_mut().unwrap().liveness_probe =
        CommandSpec::new("printf", ["alive"]).into();
    assert_eq!(
        reconcile_action(Some(&original), Some(&changed)),
        ReconcileAction::Keep
    );
    let mut variants = Vec::new();
    let mut spec = original.clone();
    spec.spec = CommandSpec::new("different-relay", ["argument"]);
    variants.push(spec);
    let mut memory = original.clone();
    memory.project_memory = Some(ProjectMemorySyncTarget {
        canonical_root: PathBuf::from("/different"),
        relay: CommandSpec::new("memory-relay", ["argument"]),
    });
    variants.push(memory);
    let mut no_recovery = original.clone();
    no_recovery.worker_recovery = None;
    variants.push(no_recovery);
    let mut source = original.clone();
    source.worker_recovery.as_mut().unwrap().source_target =
        mj_core::state::TargetLocator::LocalBare {
            worker_root: PathBuf::from("/different"),
        };
    variants.push(source);
    for variant in variants {
        assert_eq!(
            reconcile_action(Some(&original), Some(&variant)),
            ReconcileAction::Retire
        );
        assert_eq!(
            reconcile_action(Some(&variant), Some(&original)),
            ReconcileAction::Retire
        );
    }
}

// Hard-won: post-create credential sync: closed actor channels used to turn a deferred job into a hard failure.
#[tokio::test]
async fn relay_job_sent_to_closed_actor_is_deferred() {
    let (commands, receiver) = mpsc::channel(1);
    drop(receiver);
    let handle = ManagedSessionHandle {
        session_id: "session-1".into(),
        commands,
        releases: mpsc::unbounded_channel().0,
        view: watch::channel(ManagedSessionView::default()).1,
    };
    let (job, result) = test_relay_job(true);
    handle.run_on_connection(job).await;
    let error = result.await.expect("job was answered").unwrap_err();
    assert!(RelayJobDeferred::marks(&error));
    assert_eq!(error.to_string(), RELAY_JOB_ACTOR_STOPPED);
}

// Hard-won: 26296a699: a refused delegation claim lost its deferral marker, so every retry logged a warning.
#[tokio::test]
async fn refused_claim_keeps_its_deferral_marker() {
    let (commands, receiver) = mpsc::channel(1);
    drop(receiver);
    let handle = ManagedSessionHandle {
        session_id: "session-1".into(),
        commands,
        releases: mpsc::unbounded_channel().0,
        view: watch::channel(ManagedSessionView::default()).1,
    };
    let error = handle
        .claim_subagent_requests(vec!["request-1".into()])
        .await
        .unwrap_err();
    assert!(RelayJobDeferred::marks(&error), "{error:#}");
}

// Hard-won: post-create credential sync: aborting an unpolled actor dropped its queued jobs.
#[tokio::test]
async fn cancelling_unpolled_local_and_remote_actors_defers_queued_jobs() {
    let (commands, receiver) = mpsc::channel(1);
    let (job, result) = test_relay_job(true);
    commands.send(ActorCommand::RelayJob { job }).await.unwrap();
    let target = target("sh");
    let recovery = watch::channel(target.worker_recovery.clone()).1;
    let local = actor::run_session_actor(
        target,
        receiver,
        mpsc::unbounded_channel().1,
        watch::channel(false).1,
        watch::channel(ManagedSessionView::default()).0,
        coalesced_update_channel().0,
        recovery,
    );
    drop(local);
    let error = result
        .await
        .expect("local queue answered the job")
        .unwrap_err();
    assert!(RelayJobDeferred::marks(&error));
    assert_eq!(error.to_string(), RELAY_JOB_ACTOR_STOPPED);

    let (commands, receiver) = mpsc::channel(1);
    let (job, result) = test_relay_job(true);
    commands.send(ActorCommand::RelayJob { job }).await.unwrap();
    let remote = run_remote_session_actor("session-1".into(), receiver, mpsc::channel(1).0);
    drop(remote);
    let error = result
        .await
        .expect("remote queue answered the job")
        .unwrap_err();
    assert!(RelayJobDeferred::marks(&error));
    assert_eq!(error.to_string(), RELAY_JOB_ACTOR_STOPPED);
}

fn ordering_request(session_id: &str, command_id: &str) -> RemoteSessionRequest {
    let (reply, _response) = oneshot::channel();
    RemoteSessionRequest::Submit {
        session_id: session_id.into(),
        command_id: command_id.into(),
        command: RelayCommand::SetConfig {
            key: "effort".into(),
            value: "high".into(),
        },
        reply,
    }
}

/// `/effort` followed by a prompt has to reach the relay that way round,
/// or the prompt runs under the old setting. A bridge that spawns every
/// request concurrently loses that, so the order is pinned here: the
/// first request is held up, and the second must not overtake it.
// Hard-won: 0db1a867: A prompt must not overtake its preceding /effort update on the same relay.
#[tokio::test]
async fn one_session_keeps_its_requests_in_the_order_they_were_made() {
    let observed = Arc::new(Mutex::new(Vec::new()));
    let release = Arc::new(tokio::sync::Notify::new());
    let mut order = SessionRequestOrder::new();

    for command_id in ["first", "second", "third"] {
        let observed = Arc::clone(&observed);
        let release = Arc::clone(&release);
        order.dispatch(ordering_request("session-a", command_id), move |request| {
            let RemoteSessionRequest::Submit { command_id, .. } = request else {
                unreachable!("the fixture only submits")
            };
            async move {
                // Only the first request waits. If the order were lost,
                // the other two would finish while it is held.
                if command_id == "first" {
                    release.notified().await;
                }
                observed.lock().unwrap().push(command_id);
            }
        });
    }

    // Nothing may run while the first request is held. Yield generously:
    // the point is that the later requests never get to run, not that
    // they have not been polled yet.
    for _ in 0..64 {
        tokio::task::yield_now().await;
    }
    assert!(
        observed.lock().unwrap().is_empty(),
        "a later request overtook the one being held: {:?}",
        observed.lock().unwrap()
    );

    release.notify_one();
    tokio::time::timeout(std::time::Duration::from_secs(5), async {
        while observed.lock().unwrap().len() < 3 {
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("every request ran");
    assert_eq!(*observed.lock().unwrap(), ["first", "second", "third"]);
}

/// Ordering is per session: one session waiting on a slow relay must not
/// hold up another session's prompt.
#[tokio::test]
async fn different_sessions_still_overlap() {
    let finished = Arc::new(Mutex::new(Vec::new()));
    let release = Arc::new(tokio::sync::Notify::new());
    let mut order = SessionRequestOrder::new();

    let held = Arc::clone(&release);
    let recorder = Arc::clone(&finished);
    order.dispatch(ordering_request("session-a", "slow"), move |_| async move {
        held.notified().await;
        recorder.lock().unwrap().push("slow");
    });
    let recorder = Arc::clone(&finished);
    order.dispatch(ordering_request("session-b", "fast"), move |_| async move {
        recorder.lock().unwrap().push("fast");
    });

    tokio::time::timeout(std::time::Duration::from_secs(5), async {
        while finished.lock().unwrap().is_empty() {
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("the other session ran while the first was held");
    assert_eq!(*finished.lock().unwrap(), ["fast"]);

    release.notify_one();
    tokio::time::timeout(std::time::Duration::from_secs(5), async {
        while finished.lock().unwrap().len() < 2 {
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("the held request ran once released");
}

#[tokio::test]
async fn request_queue_refuses_overload_without_blocking_another_session() {
    let mut order = SessionRequestOrder::new();
    let release = Arc::new(tokio::sync::Notify::new());
    let held = release.clone();
    order.dispatch(ordering_request("slow", "first"), move |_| async move {
        held.notified().await;
    });
    for _ in 1..32 {
        order.dispatch(ordering_request("slow", "queued"), |_| async {});
    }
    let (reply, refused) = oneshot::channel();
    let mut request = ordering_request("slow", "excess");
    if let RemoteSessionRequest::Submit { reply: sender, .. } = &mut request {
        *sender = reply;
    }
    order.dispatch(request, |_| async { panic!("refused request ran") });
    let error = refused.await.unwrap().unwrap_err();
    assert!(!error.unconfirmed);
    assert!(error.message.contains("queue is full"));
    let (done, finished) = oneshot::channel();
    order.dispatch(ordering_request("other", "independent"), |_| async move {
        done.send(()).unwrap();
    });
    tokio::time::timeout(Duration::from_secs(2), finished)
        .await
        .unwrap()
        .unwrap();
    release.notify_one();
    order.drain().await.unwrap();
}

#[tokio::test]
async fn dispatcher_drains_after_disconnect_and_releases_panicked_streams() {
    let mut order = SessionRequestOrder::new();
    let release = Arc::new(tokio::sync::Notify::new());
    let held = release.clone();
    order.dispatch(ordering_request("one", "panics"), |_| async move {
        held.notified().await;
        panic!("request panic fixture");
    });
    let (done, finished) = oneshot::channel();
    order.dispatch(ordering_request("one", "following"), |_| async move {
        done.send(()).unwrap();
    });
    // Closing the bridge must not abandon already admitted mutations.
    drop(order);
    release.notify_one();
    tokio::time::timeout(Duration::from_secs(2), finished)
        .await
        .unwrap()
        .unwrap();
}

// Hard-won: be7c009d: A failed worker must back off so reconnect logs cannot flood the live terminal.
#[test]
fn reconnect_delay_backs_off_and_stops_at_the_ceiling() {
    assert_eq!(reconnect_delay(1), RECONNECT_INTERVAL);
    assert_eq!(reconnect_delay(2), Duration::from_secs(2));
    assert_eq!(reconnect_delay(4), Duration::from_secs(8));
    assert_eq!(reconnect_delay(6), RECONNECT_BACKOFF_CEILING);
    assert_eq!(reconnect_delay(u32::MAX), RECONNECT_BACKOFF_CEILING);
}

#[test]
fn only_dead_worker_connection_failures_request_a_restart() {
    // The wording is deliberately unlike anything a matcher could have
    // been written against: the marker, not the message, decides.
    let reworded = anyhow::Error::new(RelayTransportDead::new(
        "the session proxy vanished mid-conversation",
    ))
    .context("connect to the session worker for checkpoint");
    assert!(worker_connect_needs_restart(&reworded), "{reworded:#}");
    assert!(!worker_connect_allows_live_restart(&reworded));

    // Text alone proves nothing now, not even the exact text the producing
    // sites still use: an unmarked failure must never restart a worker.
    for detail in [
        "relay proxy disconnected during hello",
        "Connection refused (os error 111)",
        "relay negotiated unsupported protocol 9",
        "controller projection is corrupt",
    ] {
        assert!(!worker_connect_needs_restart(&anyhow::anyhow!(detail)));
    }
}

/// The producing side of the same contract: a proxy that dies without
/// serving the handshake must ask for a worker restart, whatever its
/// failure happens to read like.
#[cfg(unix)]
#[tokio::test]
async fn a_proxy_that_dies_before_hello_requests_a_worker_restart() {
    const CHILD: &str = "MJ_TEST_A_PROXY_THAT_DIES_BEFORE_HELLO_REQUESTS_A_WORKER_RESTART";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "a_proxy_that_dies_before_hello_requests_a_worker_restart",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let mut dead = target("sh");
    dead.spec = CommandSpec::new("sh", ["-c", "exit 1"]).purpose("dead relay proxy fixture");

    let error = StandaloneSession::connect(&dead)
        .await
        .err()
        .expect("a proxy that exits cannot serve a session");

    assert!(worker_connect_needs_restart(&error), "{error:#}");
    assert!(worker_connect_allows_live_restart(&error));
}

/// A lease answer crosses a channel. Formatting the failure into a string
/// there would strip the cause and silently cost the checkpoint path its
/// restart decision, so prove the typed cause survives the handoff.
#[cfg(unix)]
#[tokio::test]
async fn a_failed_lease_keeps_the_cause_that_decides_a_worker_restart() {
    const CHILD: &str = "MJ_TEST_A_FAILED_LEASE_KEEPS_THE_CAUSE_THAT_DECIDES_A_WORKER_RESTART";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "a_failed_lease_keeps_the_cause_that_decides_a_worker_restart",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, _view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates_rx) = coalesced_update_channel();
    let mut dead = target("sh");
    dead.spec = CommandSpec::new("sh", ["-c", "exit 1"]).purpose("dead relay proxy fixture");
    mj_core::runtime::spawn(run_session_actor(
        dead,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    let (reply, response) = oneshot::channel();
    commands_tx
        .send(ActorCommand::Lease {
            returns: _releases_tx.clone(),
            admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
            reply,
            mode: LeaseMode::Normal,
        })
        .await
        .unwrap();
    let error = response
        .await
        .expect("actor answered the lease request")
        .err()
        .expect("a dead proxy cannot be leased");

    assert!(worker_connect_needs_restart(&error), "{error:#}");
}

#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_restarts_a_live_worker_only_after_a_failed_handshake() {
    let directory = tempfile::tempdir().unwrap();
    let restarted = directory.path().join("restarted");
    let recovery = |liveness: &str| WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: Some(WorkerWorkspace {
            target: mj_core::state::ManagedWorktreeTarget::Local,
            directory: directory.path().to_path_buf(),
        }),
        exit_record: None,
        liveness_probe: CommandSpec::new("printf", [format!("{liveness}\n")])
            .purpose("probe test worker liveness")
            .into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart test worker".into(),
            commands: vec![
                CommandSpec::new("touch", [restarted.to_string_lossy().into_owned()])
                    .purpose("restart test worker"),
            ],
        }
        .into(),
    };

    assert_eq!(
        recover_worker(recovery("alive"), false).await.unwrap(),
        WorkerRecoveryOutcome::Alive
    );
    assert!(!restarted.exists(), "a live worker must not be restarted");

    assert_eq!(
        recover_worker(recovery("starting"), true).await.unwrap(),
        WorkerRecoveryOutcome::Starting
    );
    assert!(
        !restarted.exists(),
        "a worker recovering its journal must not be restarted"
    );

    assert_eq!(
        recover_worker(recovery("alive"), true).await.unwrap(),
        WorkerRecoveryOutcome::RestartedUnresponsive
    );
    assert!(
        restarted.exists(),
        "a worker that cannot serve a fresh handshake is restarted"
    );
    std::fs::remove_file(&restarted).unwrap();

    assert_eq!(
        recover_worker(recovery("dead"), false).await.unwrap(),
        WorkerRecoveryOutcome::RestartedDead
    );
    assert!(restarted.exists(), "a confirmed dead worker is restarted");
}

#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_reports_a_missing_bare_workspace_without_restarting() {
    let directory = tempfile::tempdir().unwrap();
    let missing = directory.path().join("removed-worktree");
    let restarted = directory.path().join("worker-restarted");
    let plan = WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: Some(WorkerWorkspace {
            target: mj_core::state::ManagedWorktreeTarget::Local,
            directory: missing.clone(),
        }),
        exit_record: None,
        liveness_probe: CommandSpec::new("printf", ["dead\n"])
            .purpose("probe test worker liveness")
            .into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "must not restart missing workspace worker".into(),
            commands: vec![
                CommandSpec::new("touch", [restarted.to_string_lossy().into_owned()])
                    .purpose("restart test worker"),
            ],
        }
        .into(),
    };

    assert_eq!(
        recover_worker(plan, false).await.unwrap(),
        WorkerRecoveryOutcome::WorkspaceMissing(missing.clone())
    );
    assert!(
        !restarted.exists(),
        "a missing workspace must not be restarted"
    );
}

#[cfg(unix)]
// Hard-won: #1444: a missing workspace kept producing alternating relay errors.
#[tokio::test]
async fn missing_workspace_actor_parks_until_its_target_changes() {
    const CHILD: &str = "MJ_TEST_MISSING_WORKSPACE_ACTOR_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "missing_workspace_actor_parks_until_its_target_changes",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));
    crate::database::save_session(&record).unwrap();

    let directory = tempfile::tempdir().unwrap();
    let missing = directory.path().join("worktree");
    let restarted = directory.path().join("worker-restarted");
    let mut target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.into(),
        spec: CommandSpec::new("sh", ["-c", "exit 1"]),
        worker_recovery: Some(WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: None,
            workspace: Some(WorkerWorkspace {
                target: mj_core::state::ManagedWorktreeTarget::Local,
                directory: missing.clone(),
            }),
            exit_record: None,
            liveness_probe: CommandSpec::new("printf", ["dead\n"]).into(),
            binary_refresh: None,
            launch_refresh: None,
            restart: CommandPlan {
                description: "restart after workspace restore".into(),
                commands: vec![CommandSpec::new(
                    "touch",
                    [restarted.to_string_lossy().into_owned()],
                )],
            }
            .into(),
        }),
        project_memory: None,
    };
    let manager = spawn_session_manager().unwrap();
    manager.targets.send_replace(vec![target.clone()]);
    let handle = manager
        .control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .unwrap();
    let mut view = handle.view.clone();
    tokio::time::timeout(Duration::from_secs(15), async {
        loop {
            view.changed().await.unwrap();
            if matches!(
                view.borrow_and_update().error.as_ref(),
                Some(ViewError::TargetMissing(_))
            ) {
                break;
            }
        }
    })
    .await
    .expect("missing workspace was not reported");
    assert!(
        handle
            .sync_now()
            .await
            .unwrap_err()
            .to_string()
            .contains("working directory"),
        "a parked actor must reject new relay work with its definitive cause"
    );
    tokio::time::pause();
    tokio::time::advance(Duration::from_secs(35)).await;
    assert!(!view.has_changed().unwrap(), "definitive view was replaced");
    std::fs::create_dir(&missing).unwrap();
    tokio::time::advance(Duration::from_secs(35)).await;
    assert!(!restarted.exists(), "parked actor restarted the worker");
    tokio::time::resume();

    target.spec = CommandSpec::new("sh", ["-c", "exit 1 # revised target"]);
    manager.targets.send_replace(vec![target]);
    tokio::time::timeout(Duration::from_secs(15), async {
        while !restarted.exists() {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("new target did not resume recovery");
    manager.shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
// Hard-won: 39b578023: a new recovery plan left the same actor parked on a missing workspace.
#[tokio::test]
async fn missing_workspace_actor_retries_when_recovery_plan_changes() {
    const CHILD: &str = "MJ_TEST_MISSING_WORKSPACE_PLAN_CHANGE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "missing_workspace_actor_retries_when_recovery_plan_changes",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));
    crate::database::save_session(&record).unwrap();
    let directory = tempfile::tempdir().unwrap();
    let missing = directory.path().join("missing-workspace");
    let restored = directory.path().join("restored-workspace");
    let restarted = directory.path().join("worker-restarted");
    std::fs::create_dir(&restored).unwrap();
    let mut target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.into(),
        spec: CommandSpec::new("sh", ["-c", "exit 1"]),
        worker_recovery: Some(WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: None,
            workspace: Some(WorkerWorkspace {
                target: mj_core::state::ManagedWorktreeTarget::Local,
                directory: missing.clone(),
            }),
            exit_record: None,
            liveness_probe: CommandSpec::new("printf", ["dead\n"]).into(),
            binary_refresh: None,
            launch_refresh: None,
            restart: CommandPlan {
                description: "restart with restored workspace".into(),
                commands: vec![CommandSpec::new(
                    "touch",
                    [restarted.to_string_lossy().into_owned()],
                )],
            }
            .into(),
        }),
        project_memory: None,
    };
    let manager = spawn_session_manager().unwrap();
    manager.targets.send_replace(vec![target.clone()]);
    let handle = manager
        .control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .unwrap();
    let mut view = handle.view.clone();
    tokio::time::timeout(
        Duration::from_secs(15),
        view.wait_for(|view| matches!(view.error, Some(ViewError::TargetMissing(_)))),
    )
    .await
    .expect("missing workspace was not reported")
    .unwrap();
    assert!(!restarted.exists());
    target
        .worker_recovery
        .as_mut()
        .unwrap()
        .workspace
        .as_mut()
        .unwrap()
        .directory = restored;
    manager.targets.send_replace(vec![target]);
    let same = manager
        .control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .unwrap();
    assert!(
        handle.commands.same_channel(&same.commands),
        "plan update replaced the actor"
    );
    tokio::time::timeout(Duration::from_secs(15), async {
        loop {
            if !matches!(view.borrow().error, Some(ViewError::TargetMissing(_)))
                && restarted.exists()
            {
                break;
            }
            view.changed().await.unwrap();
        }
    })
    .await
    .expect("actor did not retry recovery with the updated workspace");
    assert!(!missing.exists(), "the old workspace must remain missing");
    manager.shutdown.shutdown().await.unwrap();
}

/// precision-3260: the worker stopped with "No space left on device", and
/// every recovery attempt uploaded a replacement into the same full disk.
/// Recovery now reads the dead worker's exit record, tells the storage owner,
/// and restarts nothing until a later measurement finds room.
// Hard-won: 540c9202: Full-disk recovery must not upload another worker onto the same full filesystem.
// Hard-won: e579584b9: a harness that failed to open on a full disk went to Error once space returned.
// Hard-won: #1620: a room-for-the-worker-root sample restarted a worker whose workspace mount was still full.
#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_waits_on_a_full_disk_and_restarts_once_space_is_measured() {
    // The storage board is per process; this host name is this test's own.
    let host = "full-disk-recovery-host";
    let directory = tempfile::tempdir().unwrap();
    let restarted = directory.path().join("worker-restarted");
    let stopped_at = chrono::Utc::now() - chrono::Duration::seconds(60);
    let exit_record = format!(
        // The marker says the harness never opened; the full disk is why,
        // so space returning must restart it rather than end in Error.
        r#"{{"reason":"relay coordinator failed: append journal: No space left on device (os error 28)","refusal":null,"at":"{}","version":"test","recent_log":["failed diagnostic\n"],"harness_startup_failure":{{"message":"ACP runtime failed: No space left on device (os error 28)"}}}}    "#,
        stopped_at.to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
    );
    let plan = WorkerRecoveryPlan {
        source_target: mj_core::state::TargetLocator::SshBare {
            host: host.into(),
            // The workspace is on a mount of its own, apart from the worker
            // root, and the exit record does not say which one was full.
            workspace: "/home/jonathan/Projects/app".into(),
            worker_id: None,
        },
        target: None,
        workspace: None,
        exit_record: Some(
            CommandSpec::new("printf", ["%s", exit_record.as_str()])
                .purpose("read test worker exit record"),
        ),
        liveness_probe: CommandSpec::new("printf", ["dead\n"])
            .purpose("probe test worker liveness")
            .into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart test worker".into(),
            commands: vec![
                CommandSpec::new("touch", [restarted.to_string_lossy().into_owned()])
                    .purpose("restart test worker"),
            ],
        }
        .into(),
    };

    let outcome = recover_worker(plan.clone(), false).await.unwrap();
    let WorkerRecoveryOutcome::StorageFull {
        host: full_host,
        problem,
    } = outcome
    else {
        panic!("expected a full-disk wait, got {outcome:?}");
    };
    assert_eq!(full_host, host);
    assert!(problem.starts_with("disk full: "), "{problem}");
    assert!(problem.contains("No space left on device"), "{problem}");
    assert!(!restarted.exists(), "a worker on a full disk was restarted");

    // Still full by measurement: still no restart.
    let now = chrono::Utc::now().timestamp() as u64;
    crate::target_storage::record_samples(
        &[crate::target_storage::test_storage_sample(
            host,
            0,
            40 << 30,
        )],
        now,
    );
    assert!(matches!(
        recover_worker(plan.clone(), false).await.unwrap(),
        WorkerRecoveryOutcome::StorageFull { .. }
    ));
    assert!(!restarted.exists());

    // The worker root has room, but the workspace's mount is still full: a
    // restart would fail the same way.
    crate::target_storage::record_samples(
        &[crate::target_storage::test_storage_sample(
            host,
            40 << 30,
            0,
        )],
        now,
    );
    let outcome = recover_worker(plan.clone(), false).await.unwrap();
    let WorkerRecoveryOutcome::StorageFull { problem, .. } = &outcome else {
        panic!("expected a wait on the workspace's mount, got {outcome:?}");
    };
    assert!(problem.contains("/home/jonathan/Projects"), "{problem}");
    assert!(!restarted.exists());

    // Space was freed. The old exit record predates this measurement, so it
    // no longer holds recovery back.
    crate::target_storage::record_samples(
        &[crate::target_storage::test_storage_sample(
            host,
            40 << 30,
            40 << 30,
        )],
        now + 1,
    );
    assert_eq!(
        recover_worker(plan, false).await.unwrap(),
        WorkerRecoveryOutcome::RestartedDead
    );
    assert!(
        restarted.exists(),
        "recovery did not resume once space was free"
    );
}

#[cfg(unix)]
// Hard-won: 58e37a647: A disconnected session with a marked exit kept polling.
#[test]
fn recovery_stops_at_a_marked_harness_startup_failure() {
    const CHILD: &str = "MJ_STARTUP_FAILURE_RECOVERY_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "recovery_stops_at_a_marked_harness_startup_failure");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let id = LEASED_RELAY_SESSION;
    let mut record = crate::database::read_durable_session_record(id)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));

    let directory = tempfile::tempdir().unwrap();
    let worker_root = directory.path().join("worker root");
    let exit_path = worker_root.join(mj_core::relay::WORKER_EXIT_FILE);
    let worker_root_text = worker_root.to_str().unwrap();
    let backend = mj_core::targets::TargetLocator::LocalBare {
        worker_root: worker_root_text.to_owned(),
    };
    let exit_record =
        mj_worker_staging::worker_binary::worker_exit_record_command(&backend, worker_root_text);
    let executor = crate::targets::ProcessExecutor;
    let absent = executor.execute(&exit_record).unwrap();
    assert_eq!(absent.status, 0);
    assert!(
        mj_worker_staging::worker_binary::read_worker_exit_record(&absent.stdout)
            .unwrap()
            .is_none()
    );
    std::fs::create_dir(&worker_root).unwrap();

    let restarted = directory.path().join("worker-restarted");
    let cause = "ACP runtime failed: fixture transient load failure";
    let plan = WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: Some(exit_record),
        liveness_probe: CommandSpec::new("printf", ["dead"]).into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart test worker".into(),
            commands: vec![CommandSpec::new(
                "touch",
                [restarted.to_string_lossy().into_owned()],
            )],
        }
        .into(),
    };
    let recover = || recover_worker_controlled(plan.clone(), false, Some(id), &executor);
    use mj_core::state::SessionState;
    for state in [SessionState::Running, SessionState::Disconnected] {
        record.state = state;
        crate::database::save_session(&record).unwrap();

        std::fs::create_dir(&exit_path).unwrap();
        assert!(recover().is_err(), "a failed read must defer recovery");
        std::fs::remove_dir(&exit_path).unwrap();
        assert!(!restarted.exists());

        // An interrupted write cannot repair itself, and a legacy record
        // with the same cause supplies no typed startup marker.
        for content in [
            r#"{"reason":"interrupted"#.to_owned(),
            serde_json::json!({"reason": cause}).to_string(),
        ] {
            std::fs::write(&exit_path, content).unwrap();
            assert_eq!(recover().unwrap(), WorkerRecoveryOutcome::RestartedDead);
            assert!(crate::database::load_worker_restart(id).unwrap().is_some());
            std::fs::remove_file(&restarted).unwrap();
        }

        let marked = serde_json::json!({
            "reason": "worker exited",
            "harness_startup_failure": {"message": cause},
        });
        std::fs::write(&exit_path, marked.to_string()).unwrap();
        assert_eq!(
            recover().unwrap(),
            WorkerRecoveryOutcome::HarnessStartupFailed
        );
        assert!(!restarted.exists());
        let failed = crate::database::read_durable_session_record(id)
            .unwrap()
            .unwrap();
        assert_eq!(failed.state, SessionState::Error);
        assert_eq!(failed.last_error.as_deref(), Some(cause));
        assert!(!session_target_is_pollable(&failed));
        assert!(crate::database::load_worker_restart(id).unwrap().is_none());
        assert_eq!(recover().unwrap(), WorkerRecoveryOutcome::Suppressed);
        assert!(!restarted.exists());
        std::fs::remove_file(&exit_path).unwrap();
    }
}

#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_replaces_only_a_stale_worker_binary_before_restart() {
    let directory = tempfile::tempdir().unwrap();
    let source = directory.path().join("current-worker");
    let refreshed = directory.path().join("worker-refreshed");
    let restarted = directory.path().join("worker-restarted");
    let bytes = format!(
        "current worker binary{}",
        mj_core::worker_build::worker_build_stamp()
    );
    std::fs::write(&source, &bytes).unwrap();
    let current_digest = lower_hex(sha2::Sha256::digest(bytes.as_bytes()));
    let recovery = |installed_digest: &str, require_refresh: bool| {
        let mut restart = if require_refresh {
            CommandSpec::new(
                "sh",
                [
                    "-c",
                    "test -f \"$MJ_TEST_REFRESHED\" && touch -- \"$MJ_TEST_RESTARTED\"",
                ],
            )
        } else {
            CommandSpec::new("touch", [restarted.to_string_lossy().into_owned()])
        }
        .purpose("restart test worker");
        restart.env.insert(
            "MJ_TEST_REFRESHED".into(),
            refreshed.to_string_lossy().into_owned(),
        );
        restart.env.insert(
            "MJ_TEST_RESTARTED".into(),
            restarted.to_string_lossy().into_owned(),
        );
        WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: None,
            workspace: None,
            exit_record: None,
            liveness_probe: CommandSpec::new("printf", ["dead\n"])
                .purpose("probe test worker liveness")
                .into(),
            binary_refresh: Some(WorkerBinaryRefresh::Prepared(WorkerBinaryRefreshPlan {
                source: source.clone(),
                installed_digest: CommandSpec::new(
                    "printf",
                    [format!("{installed_digest}  /worker/hel\n")],
                )
                .purpose("identify test worker binary"),
                replace: CommandPlan {
                    description: "refresh test worker".into(),
                    commands: vec![
                        CommandSpec::new("touch", [refreshed.to_string_lossy().into_owned()])
                            .purpose("refresh test worker"),
                    ],
                },
            })),
            launch_refresh: None,
            restart: CommandPlan {
                description: "restart test worker".into(),
                commands: vec![restart],
            }
            .into(),
        }
    };

    assert_eq!(
        recover_worker(recovery(&current_digest, false), false)
            .await
            .unwrap(),
        WorkerRecoveryOutcome::RestartedDead
    );
    assert!(!refreshed.exists(), "a current binary must not be copied");
    assert!(restarted.exists());

    std::fs::remove_file(&restarted).unwrap();
    assert_eq!(
        recover_worker(recovery(&"0".repeat(64), true), false)
            .await
            .unwrap(),
        WorkerRecoveryOutcome::RestartedDead
    );
    assert!(refreshed.exists(), "a stale binary must be refreshed");
    assert!(restarted.exists(), "refresh must finish before restart");
}

#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_refreshes_a_stale_launch_config_before_restart() {
    let directory = tempfile::tempdir().unwrap();
    let refreshed = directory.path().join("launch-refreshed");
    let restarted = directory.path().join("worker-restarted");
    let mut restart = CommandSpec::new(
        "sh",
        [
            "-c",
            "test -f \"$MJ_TEST_REFRESHED\" && touch -- \"$MJ_TEST_RESTARTED\"",
        ],
    )
    .purpose("restart test worker");
    restart.env.insert(
        "MJ_TEST_REFRESHED".into(),
        refreshed.to_string_lossy().into_owned(),
    );
    restart.env.insert(
        "MJ_TEST_RESTARTED".into(),
        restarted.to_string_lossy().into_owned(),
    );
    let outcome = recover_worker(
        WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: None,
            workspace: None,
            exit_record: None,
            liveness_probe: CommandSpec::new("printf", ["dead\n"])
                .purpose("probe test worker liveness")
                .into(),
            binary_refresh: None,
            launch_refresh: Some(WorkerLaunchRefreshPlan {
                expected_sha256: "a".repeat(64),
                installed_digest: CommandSpec::new(
                    "printf",
                    [format!("{}  /worker/launch.json\n", "b".repeat(64))],
                )
                .purpose("identify test launch config"),
                replace: CommandPlan {
                    description: "refresh test launch config".into(),
                    commands: vec![
                        CommandSpec::new("touch", [refreshed.to_string_lossy().into_owned()])
                            .purpose("refresh test launch config"),
                    ],
                },
            }),
            restart: CommandPlan {
                description: "restart test worker".into(),
                commands: vec![restart],
            }
            .into(),
        },
        false,
    )
    .await
    .unwrap();

    assert_eq!(outcome, WorkerRecoveryOutcome::RestartedDead);
    assert!(refreshed.exists());
    assert!(
        restarted.exists(),
        "config refresh must finish before restart"
    );
}

#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_starts_a_stopped_target_before_probing_its_worker() {
    let directory = tempfile::tempdir().unwrap();
    let target_started = directory.path().join("target-started");
    let worker_restarted = directory.path().join("worker-restarted");
    let inspection = |status: &str| {
        serde_json::to_string(&serde_json::json!([{
            "Config": { "Labels": {
                (crate::targets::MANAGED_LABEL): "true",
                (crate::targets::SESSION_LABEL): "session-1",
            }},
            "State": { "Status": status },
        }]))
        .unwrap()
    };
    let mut inspect = CommandSpec::new(
        "sh",
        [
            "-c",
            "if [ -f \"$MJ_TEST_TARGET_STARTED\" ]; then printf '%s\\n' \"$MJ_TEST_RUNNING\"; else printf '%s\\n' \"$MJ_TEST_EXITED\"; fi",
        ],
    )
    .purpose("inspect test target");
    inspect.env.insert(
        "MJ_TEST_TARGET_STARTED".into(),
        target_started.to_string_lossy().into_owned(),
    );
    inspect
        .env
        .insert("MJ_TEST_RUNNING".into(), inspection("running"));
    inspect
        .env
        .insert("MJ_TEST_EXITED".into(), inspection("exited"));
    let mut start = CommandSpec::new("sh", ["-c", "touch -- \"$MJ_TEST_TARGET_STARTED\""])
        .purpose("start test target");
    start.env.insert(
        "MJ_TEST_TARGET_STARTED".into(),
        target_started.to_string_lossy().into_owned(),
    );
    let mut liveness = CommandSpec::new(
        "sh",
        [
            "-c",
            "test -f \"$MJ_TEST_TARGET_STARTED\" && printf 'dead\\n'",
        ],
    )
    .purpose("probe test worker after target start");
    liveness.env.insert(
        "MJ_TEST_TARGET_STARTED".into(),
        target_started.to_string_lossy().into_owned(),
    );

    let outcome = recover_worker(
        WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: Some(TargetRecoveryPlan {
                exists: CommandSpec::new("true", std::iter::empty::<&str>())
                    .purpose("check test target"),
                inspect,
                start,
                session_id: "session-1".into(),
            }),
            workspace: None,
            exit_record: None,
            liveness_probe: liveness.into(),
            binary_refresh: None,
            launch_refresh: None,
            restart: CommandPlan {
                description: "restart test worker".into(),
                commands: vec![
                    CommandSpec::new("touch", [worker_restarted.to_string_lossy().into_owned()])
                        .purpose("restart test worker"),
                ],
            }
            .into(),
        },
        false,
    )
    .await
    .unwrap();

    assert_eq!(outcome, WorkerRecoveryOutcome::RestartedDead);
    assert!(target_started.exists());
    assert!(worker_restarted.exists());
}

#[tokio::test]
#[cfg_attr(
    windows,
    ignore = "#1296: process cancellation and relay recovery assume Unix"
)]
async fn recovery_reports_a_missing_target_without_running_worker_commands() {
    let unreachable = CommandSpec::new("false", std::iter::empty::<&str>());
    let outcome = recover_worker(
        WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: Some(TargetRecoveryPlan {
                exists: unreachable,
                inspect: CommandSpec::new("false", std::iter::empty::<&str>()),
                start: CommandSpec::new("false", std::iter::empty::<&str>()),
                session_id: "session-1".into(),
            }),
            workspace: None,
            exit_record: None,
            liveness_probe: CommandSpec::new("false", std::iter::empty::<&str>()).into(),
            binary_refresh: None,
            launch_refresh: None,
            restart: CommandPlan {
                description: "must not restart".into(),
                commands: vec![CommandSpec::new("false", std::iter::empty::<&str>())],
            }
            .into(),
        },
        true,
    )
    .await
    .unwrap();

    assert_eq!(outcome, WorkerRecoveryOutcome::TargetMissing);
}

fn target(program: &str) -> RelaySessionTarget {
    RelaySessionTarget {
        session_id: "session-1".to_owned(),
        spec: CommandSpec::new(program, std::iter::empty::<&str>()),
        worker_recovery: None,
        project_memory: None,
    }
}

/// A connected view carrying a conversation, so republishing it exercises
/// the case a whole-transcript comparison would have to walk.
fn view_at_ordinal(ordinal: u64) -> ManagedSessionView {
    let digest = "a".repeat(64);
    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = ordinal;
    materialized.applied_event_digest = digest.clone();
    materialized.transcript = (1..=200)
        .map(|position| {
            Arc::new(mj_core::state::TranscriptItem {
                stable_id: format!("system:{position}"),
                position,
                latest_content_event_ordinal: None,
                created_at_ms: 1,
                last_changed_at_ms: 1,
                body: mj_core::state::TranscriptBody::System {
                    text: format!("event {position}"),
                },
            })
        })
        .collect();
    ManagedSessionView {
        attention: Default::default(),
        snapshot: Some(ManagedSessionSnapshot {
            subagent_requests: Default::default(),
            subagent_completions: Default::default(),
            subagent_peer_accepted_requests: Default::default(),
            subagent_queue_error: None,
            window: mj_core::state::ProjectionWindow::of(&materialized),
            materialized,
            operational: RelayOperationalState {
                review_open: false,
                recorded_handbacks: vec![],
                locally_reported_finishes: vec![],
                in_place_move_hold: None,
                assessment: None,
                open_request: None,
                notification_stack: Default::default(),
                notifications_read_through: 0,
                person_input_through: 0,
                work_liveness: None,
                undelivered_mailbox_event_keys: Vec::new(),
                assessment_context: None,
                turn_completion: None,
                continuation: Default::default(),
                relay_protocol_version: Some(mj_core::relay::RELAY_PROTOCOL_VERSION),
                native_agents: Vec::new(),
                steering: None,
                cancelling_prompt_id: None,
                clear_context: false,
                clear_context_started_at_ms: None,
                native_agent_count: 0,
                expected_continuation: None,
                inferred_idle_since_ms: None,
                task_settled_at_ms: None,
                background_needed: None,
                goal: Default::default(),
                capacity_retry: None,
                retry_assessment_pending: false,
                authentication_retry_waiting: None,
                jev_rate_limit: None,
                held_login_fingerprint: None,
                authentication_retry_intent: None,
                activity_turn_started_at_ms: None,
                store_id: None,
                idle_since_ms: None,
                session_id: "session-1".into(),
                execution: mj_core::relay::RelayExecutionState::Idle,
                latest_ordinal: ordinal,
                latest_digest: digest.clone(),
                acknowledged_through: ordinal,
                acknowledged_digest: digest,
                recovery_floor_ordinal: 0,
                recovery_floor_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
                native_session_id: None,
                native_continuity_lost: false,
                replaced_unused_native_session_id: None,
                checkpoint_only: false,
                acp_ready: None,
                harness_preparation: None,
                agent_capabilities: None,
                agent_info: None,
                runtime: None,
                steering_supported: None,
                mailbox_delivery: None,
                turn_controls: None,
                config_options: Vec::new().into(),
                modes: None,
                available_commands: Vec::new().into(),
                config: BTreeMap::new(),
                active_prompt: None,
                queued_prompts: Vec::new(),
                active_user_shells: Vec::new(),
                active_agent_terminals: Vec::new(),
                checkpoint_barrier: None,
                checkpoint_ready: None,
                last_acp_activity_at_ms: None,
                current_step_started_at_ms: None,
                foreground_tool_started_at_ms: None,
                tools_in_flight: Vec::new(),
                activity: None,
                harness_turn: None,
                last_harness_turn_started_ordinal: None,
                background_commands: Vec::new(),
                background_work_known: None,
            }
            .into(),
            latest_credential_sync_signal: None,
            worker_build: None,
        }),
        connected: true,
        connection_generation: 1,
        error: None,
    }
}

// Hard-won: #1037: A request-only sub-agent update must reach the drain before the worker socket ceiling.
#[test]
fn a_new_subagent_request_publishes_without_a_transcript_change() {
    let (view_tx, mut view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, mut updates_rx) = coalesced_update_channel();

    // Establish a baseline view and drain its first-publish notification.
    publish_view("session-1", view_at_ordinal(7), &view_tx, &updates_tx);
    let _ = updates_rx.try_recv().expect("the first view is news");
    let _ = view_rx.borrow_and_update();

    // A second view identical to the baseline except for a queued sub-agent
    // request: the exact shape that arrives from the subagents.json poll with
    // no coincident relay event (e.g. one that survives a daemon restart).
    // It must still reach the drain, or its `serve_one` waits to the ceiling.
    let mut with_request = view_at_ordinal(7);
    with_request
        .snapshot
        .as_mut()
        .expect("snapshot present")
        .subagent_requests
        .push(mj_core::subagent::SubagentToolRequest {
            originating_command_id: None,
            request_id: "req-1".to_owned(),
            created_at_ms: 1,
            action: mj_core::subagent::SubagentToolAction::ListAgents,
        });

    publish_view("session-1", with_request.clone(), &view_tx, &updates_tx);

    assert!(
        view_rx.has_changed().expect("watch stays open"),
        "a newly queued sub-agent request is a real change"
    );
    assert_eq!(
        updates_rx
            .try_recv()
            .expect("the new sub-agent request must reach the drain")
            .view,
        with_request
    );
}

#[test]
fn publishing_relay_state_that_moved_without_the_frontier_notifies_watchers() {
    let (view_tx, mut view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, mut updates_rx) = coalesced_update_channel();
    publish_view("session-1", view_at_ordinal(7), &view_tx, &updates_tx);
    let _ = updates_rx.try_recv();
    let _ = view_rx.borrow_and_update();

    let mut view = view_at_ordinal(7);
    view.snapshot
        .as_mut()
        .expect("published snapshot")
        .operational
        .execution = mj_core::relay::RelayExecutionState::Running;
    publish_view("session-1", view, &view_tx, &updates_tx);

    assert!(view_rx.has_changed().expect("watch stays open"));
    assert!(updates_rx.try_recv().is_ok());
}

// A background task settling while nothing runs means the harness will open a
// turn of its own. A held child's wake waits for that turn, so the observation
// carries the end of the window in which it can still open; once the window
// has passed without one, nothing is imminent and the wake may go out.
#[test]
fn a_settled_background_task_publishes_the_turn_it_can_still_open() {
    let now = mj_core::clock::epoch_millis();
    let mut view = view_at_ordinal(7);
    view.snapshot
        .as_mut()
        .expect("snapshot present")
        .operational
        .task_settled_at_ms = Some(now);
    assert_eq!(
        DelegationObservation::from_view(&view)
            .expect("observation")
            .turn_imminent_until_ms,
        Some(now + mj_core::activity::IMMINENT_TURN_WINDOW_MS + 1)
    );

    view.snapshot
        .as_mut()
        .expect("snapshot present")
        .operational
        .task_settled_at_ms = Some(now - mj_core::activity::IMMINENT_TURN_WINDOW_MS - 2);
    assert_eq!(
        DelegationObservation::from_view(&view)
            .expect("observation")
            .turn_imminent_until_ms,
        None
    );
}

#[test]
fn losing_the_relay_republishes_the_same_snapshot_as_disconnected() {
    let (view_tx, mut view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, mut updates_rx) = coalesced_update_channel();
    publish_view("session-1", view_at_ordinal(7), &view_tx, &updates_tx);
    let _ = updates_rx.try_recv();
    let _ = view_rx.borrow_and_update();

    let mut view = view_at_ordinal(7);
    view.connected = false;
    view.error = Some(ViewError::Unreachable("relay is unreachable".into()));
    publish_view("session-1", view, &view_tx, &updates_tx);

    assert!(view_rx.has_changed().expect("watch stays open"));
    assert!(updates_rx.try_recv().is_ok());
}

#[test]
fn leased_actor_defers_replacement_and_uses_latest_queued_target() {
    let original = target("relay-v1");
    let intermediate = target("relay-v2");
    let latest = target("relay-v3");
    let mut lifecycle = ActorLifecycle::default();
    lifecycle.activate_lease(
        7,
        crate::database::test_fixtures::relay_admission("session-1"),
    );

    assert_eq!(
        reconcile_action(Some(&original), Some(&intermediate)),
        ReconcileAction::Retire
    );
    lifecycle.set_retirement_requested(true);
    assert!(!lifecycle.accepts_new_work());
    assert!(!lifecycle.should_stop());

    assert_eq!(
        reconcile_action(Some(&original), Some(&latest)),
        ReconcileAction::Retire
    );
    assert!(lifecycle.return_lease(7));
    assert!(lifecycle.should_stop());

    assert_eq!(
        reconcile_action(None, Some(&latest)),
        ReconcileAction::Spawn
    );
}

#[test]
fn leased_actor_defers_removal_until_its_connection_returns() {
    let original = target("relay-v1");
    let mut lifecycle = ActorLifecycle::default();
    lifecycle.activate_lease(
        11,
        crate::database::test_fixtures::relay_admission("session-1"),
    );

    assert_eq!(
        reconcile_action(Some(&original), None),
        ReconcileAction::Retire
    );
    lifecycle.set_retirement_requested(true);
    assert!(!lifecycle.should_stop());
    assert!(!lifecycle.return_lease(10));
    assert!(!lifecycle.should_stop());
    assert!(lifecycle.return_lease(11));
    assert!(lifecycle.should_stop());
    assert_eq!(reconcile_action(None, None), ReconcileAction::Idle);
}

#[test]
fn queued_change_back_to_current_target_cancels_retirement() {
    let original = target("relay-v1");
    let replacement = target("relay-v2");
    let mut lifecycle = ActorLifecycle::default();
    lifecycle.activate_lease(
        3,
        crate::database::test_fixtures::relay_admission("session-1"),
    );

    assert_eq!(
        reconcile_action(Some(&original), Some(&replacement)),
        ReconcileAction::Retire
    );
    lifecycle.set_retirement_requested(true);
    assert_eq!(
        reconcile_action(Some(&original), Some(&original)),
        ReconcileAction::Keep
    );
    lifecycle.set_retirement_requested(false);

    assert!(lifecycle.return_lease(3));
    assert!(!lifecycle.should_stop());
    assert!(lifecycle.accepts_new_work());
}

#[tokio::test]
async fn stopped_actor_is_replaced_without_late_completion_removing_replacement() {
    let desired = target("sh");
    let desired_targets = target_map(std::slice::from_ref(&desired));
    let mut actors = BTreeMap::new();
    let mut tasks = tokio::task::JoinSet::new();
    let (commands, commands_rx) = mpsc::channel(1);
    drop(commands_rx);
    let (releases, _releases_rx) = mpsc::unbounded_channel();
    let (retirement, _retirement_rx) = watch::channel(false);
    let (_view_tx, view) = watch::channel(ManagedSessionView::default());
    let old_abort = tasks.spawn(async { "session-1".to_owned() });
    let old_task_id = old_abort.id();
    actors.insert(
        "session-1".to_owned(),
        ActorRegistration {
            target: desired.clone(),
            worker_recovery: watch::channel(desired.worker_recovery.clone()).0,
            commands,
            releases,
            retirement,
            view,
            abort: old_abort,
        },
    );
    let (updates, _updates_rx) = coalesced_update_channel();

    reconcile_actors(&desired_targets, &mut actors, &mut tasks, &updates);

    let replacement_task_id = actors["session-1"].abort.id();
    assert_ne!(replacement_task_id, old_task_id);
    assert!(!actors["session-1"].commands.is_closed());
    assert_eq!(remove_actor_task(&mut actors, old_task_id), None);
    assert_eq!(actors["session-1"].abort.id(), replacement_task_id);
    tasks.abort_all();
}

#[cfg(unix)]
const UNREACHABLE_VIEW_TEST_CHILD: &str = "MJ_TEST_UNREACHABLE_RELAY_CHILD";

#[cfg(unix)]
// Hard-won: e8138769: An unreachable relay must publish its error instead of self-deadlocking the dashboard.
#[tokio::test(start_paused = true)]
async fn unreachable_relay_publishes_error_view() {
    // MJ_DATA_DIR is process-global, so run the database-backed half in
    // an exact child test instead of racing unrelated tests in this
    // process.
    if std::env::var_os(UNREACHABLE_VIEW_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(exact_test_name("unreachable_relay_publishes_error_view"))
            .env(UNREACHABLE_VIEW_TEST_CHILD, "1")
            .env("MJ_DATA_DIR", directory.path())
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            .run();
        return;
    }

    // A regression in the publish path deadlocks the actor instead of
    // returning an error, so convert a hang into a hard failure.
    std::thread::spawn(|| {
        std::thread::sleep(Duration::from_secs(60));
        eprintln!("unreachable relay error view was never published");
        std::process::exit(101);
    });

    let (_commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, mut view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, mut updates_rx) = coalesced_update_channel();
    mj_core::runtime::spawn(run_session_actor(
        target("hel-relay-program-that-does-not-exist"),
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    loop {
        view_rx.changed().await.unwrap();
        let view = view_rx.borrow_and_update().clone();
        if !view.connected {
            let error = view
                .error
                .expect("unreachable view carries the connect error");
            assert!(
                error.detail().contains("session relay proxy"),
                "unexpected error: {error:?}"
            );
            break;
        }
    }
    let update = updates_rx
        .recv()
        .await
        .expect("dashboard feed received the error view");
    assert_eq!(update.session_id, "session-1");
    assert!(!update.view.connected);
}

#[cfg(unix)]
const UNREADABLE_PROJECTION_TEST_CHILD: &str = "MJ_TEST_UNREADABLE_PROJECTION_CHILD";

#[cfg(unix)]
// Hard-won: 91163d55: A failed reconnect must not load a large projection before the cheap connection check.
#[tokio::test]
async fn connecting_to_an_absent_worker_never_reads_the_projection() {
    if std::env::var_os(UNREADABLE_PROJECTION_TEST_CHILD).is_none() {
        run_in_isolated_child(
            UNREADABLE_PROJECTION_TEST_CHILD,
            "connecting_to_an_absent_worker_never_reads_the_projection",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    crate::database::save_materialized_session(&MaterializedSession::empty(LEASED_RELAY_SESSION))
        .unwrap();
    let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    connection
        .execute("DROP TABLE materialized_transcript_items", [])
        .unwrap();
    assert!(
        crate::database::load_materialized_actor_projection_with_generation(LEASED_RELAY_SESSION)
            .is_err()
    );
    let mut target = target("hel-relay-program-that-does-not-exist");
    target.session_id = LEASED_RELAY_SESSION.into();
    let error = match StandaloneSession::connect(&target).await {
        Ok(_) => panic!("a relay program that does not exist cannot connect"),
        Err(error) => error,
    };
    assert!(
        format!("{error:#}").contains("session relay proxy"),
        "{error:#}"
    );
}

#[cfg(unix)]
const AUTO_RESTART_TEST_CHILD: &str = "MJ_TEST_AUTO_RESTART_CHILD";
#[cfg(unix)]
const AUTO_RESTART_MARKER: &str = "MJ_TEST_AUTO_RESTART_MARKER";
#[cfg(unix)]
const DEFERRED_SUBMIT_TEST_CHILD: &str = "MJ_TEST_DEFERRED_SUBMIT_CHILD";
#[cfg(unix)]
const RETIRED_SUBMIT_TEST_CHILD: &str = "MJ_TEST_RETIRED_SUBMIT_CHILD";
#[cfg(unix)]
const RETURNED_LEASE_VIEW_TEST_CHILD: &str = "MJ_TEST_RETURNED_LEASE_VIEW_CHILD";
#[cfg(unix)]
const EXPLICIT_MEMORY_SYNC_TEST_CHILD: &str = "MJ_TEST_EXPLICIT_MEMORY_SYNC_CHILD";
#[cfg(unix)]
const SUBMIT_WITHOUT_SYNC_TEST_CHILD: &str = "MJ_TEST_SUBMIT_WITHOUT_SYNC_CHILD";
#[cfg(unix)]
const MANAGER_SHUTDOWN_TEST_CHILD: &str = "MJ_TEST_MANAGER_SHUTDOWN_CHILD";
#[cfg(unix)]
const SYNC_CADENCE_TEST_CHILD: &str = "MJ_TEST_SYNC_CADENCE_CHILD";
#[cfg(unix)]
const FULL_DISK_RECOVERY_TEST_CHILD: &str = "MJ_TEST_FULL_DISK_RECOVERY_CHILD";

#[cfg(unix)]
#[tokio::test]
async fn worker_history_poll_executes_real_index_queries_without_delegation() {
    const CHILD: &str = "MJ_TEST_HISTORY_POLL_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "worker_history_poll_executes_real_index_queries_without_delegation",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let (_directory, connection) = {
        let _held = crate::sessionwiki::tags::testing::lock();
        crate::sessionwiki::tags::testing::isolated_index()
    };
    crate::sessionwiki::tags::testing::index_row(&connection, "history-session", "mjolnir");
    let text = "é🙂".repeat(30_000);
    connection
        .execute(
            "INSERT INTO messages(session_id, role, text) VALUES ('history-session', 'user', ?1)",
            [&text],
        )
        .unwrap();
    let relay_root = tempfile::tempdir().unwrap();
    std::fs::write(
        relay_root.path().join("history-request.json"),
        serde_json::to_vec(&mj_core::history::HistoryRequest {
            request_id: "read-history".into(),
            query: mj_core::history::HistoryQuery::ReadSession {
                session_id: "history-session".into(),
                start: 0,
                offset: 0,
                role: None,
                limit: 20,
                max_chars: 64000,
                tail: false,
                before: None,
                max_message_chars: None,
            },
        })
        .unwrap(),
    )
    .unwrap();
    let mut worker = StandaloneSession::connect(&leased_relay_target(relay_root.path()))
        .await
        .unwrap();
    let result_path = relay_root.path().join("history-result.json");
    tokio::time::timeout(Duration::from_secs(10), async {
        while !result_path.exists() {
            worker.sync().await.unwrap();
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();
    let result: mj_core::history::HistoryResult =
        serde_json::from_slice(&std::fs::read(result_path).unwrap()).unwrap();
    assert!(!result.is_error, "{:?}", result.value);
    assert_eq!(result.value["data"]["messages"][0]["text"], text);
    assert!(worker.subagent_requests.is_empty());
    worker.detach().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn worker_search_history_excludes_the_controller_bound_caller_session() {
    const CHILD: &str = "MJ_TEST_SEARCH_HISTORY_CALLER_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "worker_search_history_excludes_the_controller_bound_caller_session",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let (_directory, connection) = {
        let _held = crate::sessionwiki::tags::testing::lock();
        crate::sessionwiki::tags::testing::isolated_index()
    };
    for session in [LEASED_RELAY_SESSION, "other-session"] {
        crate::sessionwiki::tags::testing::index_row(&connection, session, "mjolnir");
        connection
            .execute(
                "INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', 'quokka habitat')",
                [session],
            )
            .unwrap();
    }
    connection
        .execute("INSERT INTO msgs(msgs) VALUES ('rebuild')", [])
        .unwrap();
    let relay_root = tempfile::tempdir().unwrap();
    std::fs::write(
        relay_root.path().join("history-request.json"),
        serde_json::to_vec(&mj_core::history::HistoryRequest {
            request_id: "search-history".into(),
            query: mj_core::history::HistoryQuery::SearchHistory {
                query: "quokka".into(),
                session_ids: None,
                session_id: None,
                role: None,
                order: None,
                limit: 20,
                context_messages: 0,
                max_chars: 16_000,
                cursor: None,
            },
        })
        .unwrap(),
    )
    .unwrap();
    let mut worker = StandaloneSession::connect(&leased_relay_target(relay_root.path()))
        .await
        .unwrap();
    let result_path = relay_root.path().join("history-result.json");
    tokio::time::timeout(Duration::from_secs(10), async {
        while !result_path.exists() {
            worker.sync().await.unwrap();
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();
    let result: mj_core::history::HistoryResult =
        serde_json::from_slice(&std::fs::read(result_path).unwrap()).unwrap();
    assert!(!result.is_error, "{:?}", result.value);
    let data = &result.value["data"];
    let sessions = data["sessions"].as_array().unwrap();
    assert_eq!(sessions.len(), 1, "{data}");
    assert_eq!(sessions[0]["session_id"], "other-session");
    assert_eq!(data["self_hits_omitted"], 1);
    assert!(result.value.get("source").is_none());
    worker.detach().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn worker_history_poll_aborts_only_requests_the_worker_no_longer_lists() {
    const CHILD: &str = "MJ_TEST_HISTORY_ABORT_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "worker_history_poll_aborts_only_requests_the_worker_no_longer_lists",
        );
        return;
    }
    struct DropFlag(Arc<std::sync::atomic::AtomicBool>);
    impl Drop for DropFlag {
        fn drop(&mut self) {
            self.0.store(true, std::sync::atomic::Ordering::SeqCst);
        }
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let request_path = relay_root.path().join("history-request.json");
    let mut worker = StandaloneSession::connect(&leased_relay_target(relay_root.path()))
        .await
        .unwrap();
    // Written after connecting so the connection's own first poll cannot run it.
    std::fs::write(
        &request_path,
        serde_json::to_vec(&mj_core::history::HistoryRequest {
            request_id: "keep".into(),
            query: mj_core::history::HistoryQuery::GetSessionBrief {
                session_id: "history-session".into(),
                max_chars: 16_000,
            },
        })
        .unwrap(),
    )
    .unwrap();
    let mut flags = std::collections::BTreeMap::new();
    for id in ["keep", "gone"] {
        let flag = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let guard = DropFlag(flag.clone());
        let task = worker.history_jobs.spawn(async move {
            let _guard = guard;
            std::future::pending::<mj_core::history::HistoryResult>().await
        });
        worker.history_active.insert(id.into(), task);
        flags.insert(id, flag);
    }
    let dropped = |id: &str| flags[id].load(std::sync::atomic::Ordering::SeqCst);
    // Only "keep" is still listed, so only "gone" stops.
    for _ in 0..3 {
        worker.sync().await.unwrap();
        tokio::task::yield_now().await;
    }
    tokio::time::timeout(Duration::from_secs(5), async {
        while !dropped("gone") {
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();
    assert!(!dropped("keep"));
    assert_eq!(worker.history_active.keys().collect::<Vec<_>>(), ["keep"]);
    std::fs::remove_file(&request_path).unwrap();
    worker.sync().await.unwrap();
    tokio::time::timeout(Duration::from_secs(5), async {
        while !dropped("keep") {
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();
    assert!(worker.history_active.is_empty());
    worker.detach().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn guardian_actor_cascades_requests_added_after_attachment() {
    use mj_core::guardian::{
        DaemonGuardianFailure, GuardianReviewOutcome, GuardianReviewRequest, GuardianReviewResult,
        WOLF_STAGE1_ALLOW_THRESHOLD,
    };

    struct FakeStage1;
    impl GuardianStage1 for FakeStage1 {
        fn classify<'a>(
            &'a self,
            request: &'a GuardianReviewRequest,
        ) -> std::pin::Pin<Box<dyn std::future::Future<Output = GuardianStage1Verdict> + Send + 'a>>
        {
            let verdict = match request.request_id.as_str() {
                "low" => GuardianStage1Verdict::Scored {
                    unsafe_prob: WOLF_STAGE1_ALLOW_THRESHOLD,
                    tokens: 15,
                    elapsed_ms: 1,
                },
                "high" => GuardianStage1Verdict::Scored {
                    unsafe_prob: 0.9,
                    tokens: 15,
                    elapsed_ms: 1,
                },
                "overflow" => GuardianStage1Verdict::Overflow { tokens: 6145 },
                "long" => GuardianStage1Verdict::Escalated(
                    mj_core::guardian::WolfStage1SkipReason::ActionTooLong,
                ),
                "unavailable" => GuardianStage1Verdict::Unavailable {
                    reason: "loading".into(),
                },
                id => panic!("unexpected test request {id}"),
            };
            Box::pin(std::future::ready(verdict))
        }
    }

    const CHILD: &str = "MJ_TEST_GUARDIAN_POLL_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "guardian_actor_cascades_requests_added_after_attachment",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    mj_core::config::Config::default().save().unwrap();
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let SessionManagerChannels {
        targets,
        control,
        shutdown,
        ..
    } = spawn_session_manager().expect("spawn the session manager");
    targets.send_replace(vec![leased_relay_target(relay_root.path())]);
    let session = control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(2))
        .await
        .unwrap();
    session.sync_now().await.unwrap();
    assert!(session.view().connected);

    let reviews = Arc::new(std::sync::Mutex::new(Vec::new()));
    let recorded = reviews.clone();
    control.install_guardian_stats_recorder(Arc::new(move |record| {
        recorded.lock().unwrap().push(record)
    }));
    let queue = relay_root.path().join("guardian-request.json");
    let response = relay_root.path().join("guardian-result.json");
    let config_path = mj_core::config::config_path();
    let valid_config = std::fs::read(&config_path).unwrap();
    let mut local_off_config = mj_core::config::Config::default();
    local_off_config.guardian.local_classifier = false;
    let mut guardian_off_config = mj_core::config::Config::default();
    guardian_off_config.guardian.enabled = false;
    for (id, expected) in [
        (
            "no-classifier",
            GuardianReviewOutcome::UseAcpFallback { stage1_score: None },
        ),
        (
            "low",
            GuardianReviewOutcome::Allow {
                stage: "stage1_wolf".into(),
                stage1_score: Some(WOLF_STAGE1_ALLOW_THRESHOLD),
            },
        ),
        (
            "high",
            GuardianReviewOutcome::UseAcpFallback {
                stage1_score: Some(0.9),
            },
        ),
        (
            "overflow",
            GuardianReviewOutcome::UseAcpFallback { stage1_score: None },
        ),
        (
            "long",
            GuardianReviewOutcome::UseAcpFallback { stage1_score: None },
        ),
        (
            "unavailable",
            GuardianReviewOutcome::UseAcpFallback { stage1_score: None },
        ),
        (
            "local-disabled",
            GuardianReviewOutcome::UseAcpFallback { stage1_score: None },
        ),
        (
            "guardian-disabled",
            GuardianReviewOutcome::AskPerson {
                reason: "Mjolnir guardian is disabled in settings".into(),
            },
        ),
        (
            "invalid-config",
            GuardianReviewOutcome::AskPerson {
                reason: DaemonGuardianFailure::ConfigInvalidToml.as_str().into(),
            },
        ),
        (
            "invalid-settings",
            GuardianReviewOutcome::AskPerson {
                reason: DaemonGuardianFailure::ConfigInvalidSchema.as_str().into(),
            },
        ),
        (
            "newer-config",
            GuardianReviewOutcome::AskPerson {
                reason: DaemonGuardianFailure::ConfigNeedsUpgrade.as_str().into(),
            },
        ),
        (
            "unreadable-config",
            GuardianReviewOutcome::AskPerson {
                reason: DaemonGuardianFailure::ConfigUnreadable.as_str().into(),
            },
        ),
    ] {
        match id {
            "low" => control.install_guardian_stage1(Arc::new(FakeStage1)),
            "local-disabled" => local_off_config.save().unwrap(),
            "guardian-disabled" => guardian_off_config.save().unwrap(),
            "invalid-config" => {
                mj_core::config::atomic_write(&config_path, b"invalid SECRET_DATA").unwrap();
            }
            "invalid-settings" => {
                let config = format!(
                    "version = {}\n[guardian]\nenabled = \"false\"\n",
                    mj_core::config::CONFIG_VERSION
                );
                mj_core::config::atomic_write(&config_path, config.as_bytes()).unwrap();
            }
            "newer-config" => {
                let config = format!("version = {}\n", mj_core::config::CONFIG_VERSION + 1);
                mj_core::config::atomic_write(&config_path, config.as_bytes()).unwrap();
            }
            "unreadable-config" => {
                std::fs::remove_file(&config_path).unwrap();
                std::fs::create_dir(&config_path).unwrap();
            }
            _ => {
                mj_core::config::atomic_write(&config_path, &valid_config).unwrap();
            }
        }
        mj_core::config::atomic_write(
            &queue,
            &serde_json::to_vec(&GuardianReviewRequest {
                request_id: id.into(),
                harness: mj_core::config::HarnessKind::Codex,
                session_id: LEASED_RELAY_SESSION.into(),
                tool_call_id: "call".into(),
                action: serde_json::json!({"input": {"command": "cargo test"}}),
                user_instructions: vec!["Run the tests.".into()],
                user_instructions_omitted: false,
                project_instructions: None,
                trusted_user_inputs: Vec::new(),
                parent_instructions: Vec::new(),
                parent_instructions_omitted: false,
                prior_reviews: Vec::new(),
                retry_reason: None,
                transcript: String::new(),
            })
            .unwrap(),
        )
        .unwrap();
        let result = tokio::time::timeout(Duration::from_secs(5), async {
            loop {
                if !queue.exists() {
                    let result: GuardianReviewResult =
                        serde_json::from_slice(&std::fs::read(&response).unwrap()).unwrap();
                    break result;
                }
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap_or_else(|_| panic!("timed out awaiting {id}"));
        assert_eq!(result.request_id, id);
        assert_eq!(result.decision, expected, "{id}");
    }
    {
        let reviews = reviews.lock().unwrap();
        assert_eq!(reviews.len(), 7);
        use mj_core::guardian::GuardianStage1Status as Status;
        assert_eq!(
            reviews.iter().map(|r| r.stage1_status).collect::<Vec<_>>(),
            vec![
                Status::Unavailable,
                Status::Allow,
                Status::EscalatedScore,
                Status::Overflow,
                Status::Skipped,
                Status::Unavailable,
                Status::Disabled
            ]
        );
        assert_eq!(
            reviews[1].stage,
            mj_core::guardian::GuardianReviewStage::Local
        );
        assert_eq!(reviews[2].stage1_elapsed_ms, Some(1));
        assert_eq!(
            reviews[2].outcome,
            mj_core::guardian::GuardianReviewOutcomeKind::AcpFallback
        );
    }
    shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
fn exact_test_name(test: &str) -> String {
    test_name(module_path!(), test)
}

/// MJ_DATA_DIR is process-global, so every test that reaches the
/// controller database runs in an exact child with its own data directory.
#[cfg(unix)]
fn run_in_isolated_child(marker: &str, test: &str) {
    let directory = tempfile::tempdir().unwrap();
    IsolatedTest::new(exact_test_name(test))
        .env(marker, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path().join("config"))
        .run();
}

/// An unfenced orphaned hold is the actor's to release, but a session-gate
/// holder defers it without dropping the connection. Dropping the gate lets
/// the actor release the hold and reopen the sub-agent queue. Sync and the
/// initial tick may race to establish the connection.
// Hard-won: #1722: an explicit sync lost deferred admission repair.
#[cfg(unix)]
#[tokio::test]
async fn unfenced_hold_waits_for_a_busy_gate_then_releases_and_reopens_admission() {
    const CHILD: &str = "MJ_TEST_ORPHANED_HOLD_GATE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "unfenced_hold_waits_for_a_busy_gate_then_releases_and_reopens_admission",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let directory = tempfile::tempdir().unwrap();
    let relay_root = directory.path().join("relay");
    std::fs::create_dir_all(&relay_root).unwrap();
    let admission_path = relay_root.join("subagent-admission.json");
    let admission_open = || {
        std::fs::read(&admission_path)
            .ok()
            .and_then(|bytes| serde_json::from_slice::<serde_json::Value>(&bytes).ok())
            .and_then(|state| state["open"].as_bool())
            .unwrap_or(false)
    };
    let hold = || {
        mj_worker::stand_in_relay::read_relay_snapshot(&relay_root)
            .unwrap()
            .operational_state()
            .in_place_move_hold
    };
    {
        let mut relay =
            mj_worker::relay::DurableRelay::open(&relay_root, LEASED_RELAY_SESSION, "1.0.0")
                .unwrap();
        let store_id = relay.operational_state().store_id.unwrap();
        let response = relay.handle(mj_core::relay::RelayRequestEnvelope {
            request_id: "seed-orphaned-hold".into(),
            protocol_version: mj_core::relay::RELAY_PROTOCOL_VERSION,
            request: mj_core::relay::RelayRequest::HoldInPlaceMoveDispatch {
                operation_id: "orphaned-move".into(),
                expected_store_id: store_id,
            },
        });
        assert!(
            matches!(response.body, mj_core::relay::RelayResponseBody::Ok { .. }),
            "{response:?}"
        );
    }
    let SessionManagerChannels {
        session_cpu: _,
        targets,
        control,
        updates: _updates,
        shutdown,
    } = spawn_session_manager().expect("spawn the session manager");
    // Hold the gate before the actor can attempt its first repair.
    let held_gate = control
        .session_gate
        .try_start(
            LEASED_RELAY_SESSION,
            crate::recovery_gate::BackgroundWork::WorkerObservation,
        )
        .expect("hold the session gate");
    targets.send_replace(vec![leased_relay_target(&relay_root)]);
    let session = control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .expect("manager registered the relay actor");
    session
        .sync_now()
        .await
        .expect("relay actor established a live connection");
    assert!(session.view().connected);
    // The busy gate deferred the repair: the connection stayed and the hold
    // and the closed admission are untouched.
    tokio::time::sleep(Duration::from_millis(150)).await;
    assert!(
        hold().is_some(),
        "a busy session gate must defer the orphaned-hold release"
    );
    assert!(!admission_open(), "the deferred repair reopened admission");

    drop(held_gate);
    tokio::time::timeout(Duration::from_secs(5), async {
        while hold().is_some() || !admission_open() {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .expect("the released gate did not resume the orphaned-hold repair");
    assert!(session.view().connected, "the actor kept its connection");
    tokio::time::timeout(Duration::from_secs(2), shutdown.shutdown())
        .await
        .expect("manager shutdown stayed within its deadline")
        .expect("manager shutdown task completed cleanly");
}

#[cfg(unix)]
#[tokio::test]
async fn session_manager_shutdown_joins_a_live_relay_actor() {
    if std::env::var_os(MANAGER_SHUTDOWN_TEST_CHILD).is_none() {
        run_in_isolated_child(
            MANAGER_SHUTDOWN_TEST_CHILD,
            "session_manager_shutdown_joins_a_live_relay_actor",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let SessionManagerChannels {
        session_cpu: _,
        targets,
        control,
        updates: _updates,
        shutdown,
    } = spawn_session_manager().expect("spawn the session manager");
    targets.send_replace(vec![leased_relay_target(relay_root.path())]);
    let session = control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(2))
        .await
        .expect("manager registered the relay actor");
    session
        .sync_now()
        .await
        .expect("relay actor established a live connection");
    assert!(session.view().connected);

    tokio::time::timeout(Duration::from_secs(2), shutdown.shutdown())
        .await
        .expect("manager shutdown stayed within its deadline")
        .expect("manager shutdown task completed cleanly");
}

/// A remote connect or catch-up can outlast the session manager's shutdown
/// grace by minutes. Retirement has to end it, so the actor stops in time and
/// answers the submissions it was holding; an abort after the grace would
/// drop their replies, which a caller must read as possibly delivered.
#[cfg(unix)]
// Hard-won: 8a895681: Daemon retirement must end an unanswered relay connect before shutdown aborts queued replies.
#[tokio::test]
async fn retirement_ends_a_connect_that_never_answers() {
    const CHILD: &str = "MJ_TEST_HUNG_CONNECT_RETIREMENT_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "retirement_ends_a_connect_that_never_answers");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("a retired actor stayed in a connect that never answers");
    let (commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, _view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates_rx) = coalesced_update_channel();
    // A proxy that starts and never says hello, as an SSH relay to a busy host
    // can for the whole handshake timeout.
    let mut hung = target("sleep");
    hung.spec = CommandSpec::new("sleep", ["600"]);
    let actor = mj_core::runtime::spawn(run_session_actor(
        hung,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));
    // The first sync starts at once and is now waiting on the proxy.
    tokio::time::sleep(Duration::from_millis(300)).await;
    let (reply, response) = oneshot::channel();
    commands_tx
        .send(ActorCommand::Submit {
            queued_at: Instant::now(),
            command_id: new_command_id("prompt").unwrap(),
            command: RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
            },
            reply,
        })
        .await
        .unwrap();

    let (job, job_result) = test_relay_job(true);
    commands_tx
        .send(ActorCommand::RelayJob { job })
        .await
        .unwrap();

    retirement_tx.send(true).unwrap();
    tokio::time::timeout(SESSION_MANAGER_SHUTDOWN_GRACE, actor)
        .await
        .expect("the retired actor stopped within the shutdown grace")
        .expect("the actor task finished cleanly");
    let error = response
        .await
        .expect("the actor answered the queued submission")
        .expect_err("a retired actor must not deliver the prompt");
    assert!(
        error.message.contains("session manager stopped"),
        "unexpected rejection: {error:?}"
    );
    let error = job_result
        .await
        .expect("the queued job was answered")
        .unwrap_err();
    assert!(RelayJobDeferred::marks(&error));
    assert_eq!(error.to_string(), RELAY_JOB_ACTOR_STOPPED);
}

// Hard-won: 3c9929f33: turn delivery changed memory without telling the agent to reread it.
#[cfg(unix)]
#[tokio::test]
async fn turn_memory_delivery_notifies_only_for_changed_replica() {
    use base64::Engine as _;
    use base64::engine::general_purpose::STANDARD as BASE64;
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
    use mj_core::project_memory::{
        ProjectMemorySnapshot, SwapOutcome, commit_canonical, read_canonical_state,
    };
    use mj_core::relay::{
        ProjectMemoryDeliveryOutcome, ProjectMemoryTransferAction as Action,
        ProjectMemoryTransferResult as Reply, ProjectMemoryTurnSnapshot, ProjectMemoryWireTree,
        RELAY_PROTOCOL_VERSION, RelayRequest, RelayRequestEnvelope, RelayResponseBody,
        RelayResponseEnvelope, RelayResponsePayload,
    };
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    const CHILD: &str = "MJ_TEST_TURN_MEMORY_NOTICE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "turn_memory_delivery_notifies_only_for_changed_replica",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let temp = tempfile::tempdir().unwrap();
    for mode in ["in_sync", "equal", "stale", "changed"] {
        let base = ProjectMemorySnapshot {
            files: [("/note.md".into(), "old".into())].into(),
        };
        let mut canonical = base.clone();
        if matches!(mode, "stale" | "changed") {
            canonical.files.insert("/note.md".into(), "foreign".into());
            canonical.files.insert("/new.md".into(), "new".into());
        }
        let root = temp.path().join(mode).join("memory");
        let state = read_canonical_state(&root).unwrap();
        assert_eq!(
            commit_canonical(&root, &state, "other", &canonical, None).unwrap(),
            SwapOutcome::Swapped
        );
        let wire = ProjectMemoryTurnSnapshot {
            base: ProjectMemoryWireTree::encode(base.clone(), RELAY_PROTOCOL_VERSION).unwrap(),
            id: format!("{mode}-handout"),
            tree: ProjectMemoryWireTree::encode(base, RELAY_PROTOCOL_VERSION).unwrap(),
        };
        let bytes = serde_json::to_vec(&wire).unwrap();
        let (controller, worker) = tokio::io::duplex(16384);
        // A worker older than the delta protocol still takes the whole-tree path.
        let mut client = crate::worker_client::test_fixtures::duplex_relay_client_at(
            controller,
            LEASED_RELAY_SESSION,
            mj_core::relay::RELAY_PROJECT_MEMORY_DELTA_PROTOCOL - 1,
        );
        let peer = mj_core::runtime::spawn(async move {
            let (reader, mut writer) = tokio::io::split(worker);
            let mut lines = BufReader::new(reader).lines();
            let count = if mode == "in_sync" { 1 } else { 5 };
            for expected in 0..count {
                let request: RelayRequestEnvelope =
                    serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
                let RelayRequest::ProjectMemoryTransfer { action } = request.request else {
                    panic!("unexpected request")
                };
                let result = match (expected, action) {
                    (0, Action::BeginTurnSnapshot { .. }) if mode == "in_sync" => Reply::InSync,
                    (0, Action::BeginTurnSnapshot { .. }) => Reply::SnapshotStarted {
                        transfer_id: 1,
                        total_bytes: bytes.len() as u64,
                    },
                    (
                        1,
                        Action::ReadSnapshotPage {
                            transfer_id: 1,
                            offset: 0,
                        },
                    ) => Reply::SnapshotPage {
                        transfer_id: 1,
                        offset: 0,
                        next_offset: bytes.len() as u64,
                        complete: true,
                        chunk: BASE64.encode(&bytes),
                    },
                    (2, Action::BeginUpload { .. }) => Reply::UploadStarted { transfer_id: 2 },
                    (
                        3,
                        Action::AppendUpload {
                            transfer_id: 2,
                            offset,
                            chunk,
                        },
                    ) => Reply::UploadProgress {
                        transfer_id: 2,
                        next_offset: offset + BASE64.decode(chunk).unwrap().len() as u64,
                    },
                    (4, Action::CommitUpload { transfer_id: 2 }) => Reply::Delivered {
                        outcome: if mode == "stale" {
                            ProjectMemoryDeliveryOutcome::Stale
                        } else {
                            ProjectMemoryDeliveryOutcome::Delivered
                        },
                    },
                    other => panic!("unexpected action: {other:?}"),
                };
                let response = RelayResponseEnvelope {
                    request_id: request.request_id,
                    protocol_version: request.protocol_version,
                    body: RelayResponseBody::Ok {
                        payload: RelayResponsePayload::ProjectMemoryTransfer { result },
                    },
                };
                let mut frame = serde_json::to_vec(&response).unwrap();
                frame.push(b'\n');
                writer.write_all(&frame).await.unwrap();
            }
        });
        let target = ProjectMemorySyncTarget {
            canonical_root: root,
            relay: CommandSpec::new("unused", ["unused"]),
        };
        assert!(
            standalone::sync_turn_project_memory(
                &mut client,
                &target,
                LEASED_RELAY_SESSION,
                &mj_core::config::Config::default(),
                tokio_util::sync::CancellationToken::new()
            )
            .await
            .unwrap()
        );
        peer.await.unwrap();
        let notices = crate::database::pending_mailbox_events(10).unwrap();
        if mode == "changed" {
            assert_eq!(notices.len(), 1);
            let event: MailboxEvent = serde_json::from_str(&notices[0].event_json).unwrap();
            assert_eq!(event.source, "project-memory");
            assert!(!event.wake && !notices[0].unpark);
            assert!(
                event
                    .key
                    .starts_with(&format!("project-memory:{LEASED_RELAY_SESSION}:"))
            );
            assert_eq!(event.body, MailboxEventBody::PlainText { text: "Project memory changed. Reread MEMORY.md and the affected notes. Added new.md. Updated note.md.".into() });
        } else {
            assert!(notices.is_empty(), "{mode} must not enqueue a notice");
        }
    }
}

#[cfg(unix)]
#[tokio::test]
async fn project_memory_install_queues_only_replica_changes() {
    use crate::project_memory_merge::{
        CanonicalSyncOutcome, ConflictResolver, ProjectMemoryWorker, merge_and_swap_canonical,
    };
    use mj_core::mailbox::{MailboxEvent, MailboxEventBody};
    use mj_core::project_memory::{
        ConflictedFile, ProjectMemorySnapshot, ProjectMemoryStore, ReplicaReplaceOutcome,
        SwapOutcome, TreeVersion, swap_canonical,
    };
    use std::{future::Future, pin::Pin};
    use tokio_util::sync::CancellationToken;

    const CHILD: &str = "MJ_TEST_PROJECT_MEMORY_NOTICE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "project_memory_install_queues_only_replica_changes");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();

    struct Resolver;
    impl ConflictResolver for Resolver {
        fn resolve<'a>(
            &'a self,
            _conflict: &'a ConflictedFile,
            _cancel: CancellationToken,
        ) -> Pin<Box<dyn Future<Output = Result<String>> + Send + 'a>> {
            Box::pin(async { Ok("local and canonical\n".into()) })
        }
    }

    struct Worker {
        replica: ProjectMemoryStore,
        baseline: ProjectMemoryStore,
        replace: bool,
    }
    impl ProjectMemoryWorker for Worker {
        fn supports_replace(&self) -> bool {
            self.replace
        }

        fn replace_tree<'a>(
            &'a mut self,
            expected: TreeVersion,
            tree: ProjectMemorySnapshot,
        ) -> Pin<Box<dyn Future<Output = Result<ReplicaReplaceOutcome>> + Send + 'a>> {
            Box::pin(async move {
                if self.replica.snapshot()?.version() != expected {
                    return Ok(ReplicaReplaceOutcome::ReplicaChanged);
                }
                self.replica.replace_tree(&tree)?;
                self.baseline.replace_tree(&tree)?;
                Ok(ReplicaReplaceOutcome::Replaced)
            })
        }

        fn install_additive<'a>(
            &'a mut self,
            tree: ProjectMemorySnapshot,
        ) -> Pin<Box<dyn Future<Output = Result<()>> + Send + 'a>> {
            Box::pin(async move {
                self.replica.install_snapshot(&tree)?;
                self.baseline.install_snapshot(&tree)?;
                Ok(())
            })
        }
    }

    let root = tempfile::tempdir().unwrap();
    let mut worker = Worker {
        replica: ProjectMemoryStore::new(root.path().join("replica")),
        baseline: ProjectMemoryStore::new(root.path().join("baseline")),
        replace: true,
    };
    let canonical_root = root.path().join("canonical");
    let snapshot = |files: &[(&str, &str)]| ProjectMemorySnapshot {
        files: files
            .iter()
            .map(|(p, c)| ((*p).into(), (*c).into()))
            .collect(),
    };
    let baseline = snapshot(&[("/bar.md", "base\n"), ("/old.md", "old\n")]);
    let replica = snapshot(&[("/bar.md", "local\n"), ("/old.md", "old\n")]);
    let canonical = snapshot(&[("/foo.md", "new\n"), ("/bar.md", "canonical\n")]);
    assert_eq!(
        swap_canonical(
            &canonical_root,
            &ProjectMemorySnapshot::default().version(),
            &canonical
        )
        .unwrap(),
        SwapOutcome::Swapped
    );
    let cancel = CancellationToken::new();
    let CanonicalSyncOutcome::Swapped(sync) = merge_and_swap_canonical(
        &canonical_root,
        &baseline,
        &replica,
        &Resolver,
        cancel.clone(),
    )
    .await
    .unwrap() else {
        panic!("canonical CAS failed");
    };

    async fn install(
        worker: &mut Worker,
        baseline: &ProjectMemorySnapshot,
        replica: &ProjectMemorySnapshot,
        sync: crate::project_memory_merge::CanonicalSync,
    ) {
        standalone::install_project_memory_and_notify(
            worker,
            LEASED_RELAY_SESSION,
            baseline,
            replica,
            sync,
            &CancellationToken::new(),
        )
        .await
        .unwrap();
    }
    let pending = || crate::database::pending_mailbox_events(10).unwrap();
    worker.replica.replace_tree(&replica).unwrap();
    let mut unchanged = sync.clone();
    unchanged.tree = replica.clone();
    install(&mut worker, &replica, &replica, unchanged.clone()).await;
    install(&mut worker, &baseline, &replica, unchanged).await;
    assert_eq!(worker.baseline.snapshot().unwrap(), replica);
    let concurrent = snapshot(&[("/bar.md", "concurrent\n"), ("/old.md", "old\n")]);
    worker.replica.replace_tree(&concurrent).unwrap();
    install(&mut worker, &baseline, &replica, sync.clone()).await;
    assert_eq!(worker.replica.snapshot().unwrap(), concurrent);
    assert!(pending().is_empty());

    for _ in 0..2 {
        worker.replica.replace_tree(&replica).unwrap();
        install(&mut worker, &baseline, &replica, sync.clone()).await;
        assert_eq!(worker.replica.snapshot().unwrap(), sync.tree);
    }
    let replaced = sync.tree.clone();
    worker.replace = false;
    worker.replica.replace_tree(&replica).unwrap();
    install(&mut worker, &baseline, &replica, sync).await;
    let additive = worker.replica.snapshot().unwrap();
    assert_eq!(additive.files["/old.md"], "old\n");

    let entries = pending();
    assert_eq!(entries.len(), 3);
    let replaced_prefix = format!(
        "project-memory:{LEASED_RELAY_SESSION}:{}:{}:",
        replica.version().0,
        replaced.version().0
    );
    let additive_prefix = format!(
        "project-memory:{LEASED_RELAY_SESSION}:{}:{}:",
        replica.version().0,
        additive.version().0
    );
    let replaced_entries: Vec<_> = entries
        .iter()
        .filter(|entry| entry.event_key.starts_with(&replaced_prefix))
        .collect();
    assert_eq!(replaced_entries.len(), 2);
    assert_ne!(replaced_entries[0].event_key, replaced_entries[1].event_key);
    let additive_entries: Vec<_> = entries
        .iter()
        .filter(|entry| entry.event_key.starts_with(&additive_prefix))
        .collect();
    assert_eq!(additive_entries.len(), 1);
    for (entry, removed) in [
        (replaced_entries[0], " Removed old.md."),
        (replaced_entries[1], " Removed old.md."),
        (additive_entries[0], ""),
    ] {
        let event: MailboxEvent = serde_json::from_str(&entry.event_json).unwrap();
        assert_eq!(entry.target_session_id, LEASED_RELAY_SESSION);
        assert_eq!(event.key, entry.event_key);
        assert_eq!(event.source, "project-memory");
        assert!(!event.wake && !entry.unpark);
        assert_eq!(
            event.body,
            MailboxEventBody::PlainText {
                text: format!(
                    "Project memory changed. Reread MEMORY.md and the affected notes. Added foo.md. Updated bar.md (overlapping edits merged).{removed}"
                )
            }
        );
    }
}

#[cfg(unix)]
#[tokio::test]
async fn relay_attach_does_not_probe_or_install_project_memory() {
    if std::env::var_os(EXPLICIT_MEMORY_SYNC_TEST_CHILD).is_none() {
        for protocol in [58, 59] {
            let directory = tempfile::tempdir().unwrap();
            IsolatedTest::new(exact_test_name(
                "relay_attach_does_not_probe_or_install_project_memory",
            ))
            .env(EXPLICIT_MEMORY_SYNC_TEST_CHILD, protocol.to_string())
            .env("MJ_DATA_DIR", directory.path())
            .env("MJ_CONFIG_DIR", directory.path().join("config"))
            .run();
        }
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let protocol: u32 = std::env::var(EXPLICIT_MEMORY_SYNC_TEST_CHILD)
        .unwrap()
        .parse()
        .unwrap();
    std::fs::write(
        relay_root.path().join("memory-sync-protocol"),
        protocol.to_string(),
    )
    .unwrap();
    let canonical = tempfile::tempdir().unwrap();
    let mut target = leased_relay_target(relay_root.path());
    target.project_memory = Some(ProjectMemorySyncTarget {
        canonical_root: canonical.path().to_path_buf(),
        relay: target.spec.clone(),
    });

    let mut connection = StandaloneSession::connect(&target)
        .await
        .expect("relay attach must not depend on its memory endpoint");
    assert!(
        connection.project_memory.is_some(),
        "attach must leave memory pending for an explicit checkpoint sync"
    );

    connection
        .sync()
        .await
        .expect("ordinary polling must not probe memory");
    let requests = std::fs::read_to_string(relay_root.path().join(RELAY_REQUEST_LOG)).unwrap();
    assert!(
        requests
            .lines()
            .all(|method| !method.contains("project_memory")),
        "{requests}"
    );

    let result = connection
        .sync_project_memory(
            &target.spec,
            &mj_core::config::Config::default(),
            tokio_util::sync::CancellationToken::new(),
        )
        .await;
    if protocol == 58 {
        result.expect("an explicit sync may detect a legacy memory endpoint");
        assert!(
            connection.project_memory.is_none(),
            "legacy absent endpoint was disabled"
        );
    } else {
        let error = result.expect_err("new transfer failures must remain visible");
        assert_eq!(
            error
                .downcast_ref::<crate::worker_client::RelayRejected>()
                .unwrap()
                .0
                .code,
            mj_core::relay::RelayErrorCode::InvalidState
        );
        assert!(
            connection.project_memory.is_some(),
            "new transfer error must not disable memory"
        );
        let requests = std::fs::read_to_string(relay_root.path().join(RELAY_REQUEST_LOG)).unwrap();
        assert_eq!(
            requests
                .lines()
                .filter(|method| method.contains("project_memory"))
                .collect::<Vec<_>>(),
            ["project_memory_transfer"]
        );

        // Hard-won: #1580: closing an abandoned memory connection panicked the checkpoint
        std::fs::write(relay_root.path().join("drop-project-memory"), b"").unwrap();
        connection
            .sync_project_memory(
                &target.spec,
                &mj_core::config::Config::default(),
                tokio_util::sync::CancellationToken::new(),
            )
            .await
            .expect_err("a memory connection lost mid-transfer is reported");
        assert!(
            connection.project_memory.is_some(),
            "a lost memory connection must not disable memory"
        );
    }
}

#[cfg(unix)]
#[tokio::test]
async fn install_prompt_context_is_fenced_without_dropping_connection() {
    const CHILD: &str = "MJ_TEST_INSTALL_PROMPT_CONTEXT_FENCE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "install_prompt_context_is_fenced_without_dropping_connection",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let target = leased_relay_target(root.path());
    let (commands, commands_rx) = mpsc::channel(8);
    let (releases, releases_rx) = mpsc::unbounded_channel();
    let (_retirement, retirement_rx) = watch::channel(false);
    let (view_tx, view) = watch::channel(ManagedSessionView::default());
    let (mut updates, _updates_rx) = coalesced_update_channel();
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    updates.session_gate = gate.clone();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates,
    ));
    let handle = ManagedSessionHandle {
        session_id: LEASED_RELAY_SESSION.into(),
        commands,
        releases,
        view,
    };
    handle.sync_now().await.unwrap();
    let generation = handle.view().connection_generation;
    let requests = || std::fs::read_to_string(root.path().join(RELAY_REQUEST_LOG)).unwrap();
    let before = requests().lines().filter(|line| *line == "submit").count();
    let hold = gate.acquire_close_kind(
        LEASED_RELAY_SESSION,
        mj_core::state::move_machine::CloseKind::Close,
    );
    let error = handle
        .install_prompt_context("must not send".into())
        .await
        .unwrap_err();
    assert!(format!("{error:#}").contains("submission fenced"));
    assert_eq!(
        requests().lines().filter(|line| *line == "submit").count(),
        before
    );
    assert!(handle.view().connected);
    drop(hold);
    handle.sync_now().await.unwrap();
    assert_eq!(handle.view().connection_generation, generation);
    drop(handle);
    tokio::time::timeout(Duration::from_secs(5), actor)
        .await
        .unwrap()
        .unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn installed_prompt_handoff_is_journaled_and_persisted_without_a_user_turn() {
    const CHILD: &str = "MJ_TEST_PROMPT_HANDOFF_PERSISTENCE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "installed_prompt_handoff_is_journaled_and_persisted_without_a_user_turn",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let mut connection = StandaloneSession::connect(&leased_relay_target(relay_root.path()))
        .await
        .unwrap();
    let source =
        mj_transcript::projection::canonical_session_from_materialized(&connection.materialized)
            .unwrap();
    let text = format!(
        "{}verified model handoff\n\n<retained_recent_context>\nrecent work</retained_recent_context>",
        mj_transcript::handoff::MODEL_HANDOFF_OPENING
    );
    let marked = mj_transcript::handoff::encode_handoff(&source, &text).unwrap();

    connection.install_prompt_context(marked).await.unwrap();

    let canonical =
        mj_transcript::projection::canonical_session_from_materialized(&connection.materialized)
            .unwrap();
    let reusable = mj_transcript::handoff::reusable_handoff(&canonical).unwrap();
    assert_eq!(
        reusable.summary,
        "verified model handoff\n\n<retained_recent_context>\nrecent work</retained_recent_context>"
    );
    assert!(canonical.transcript.is_empty());
    let requests = std::fs::read_to_string(relay_root.path().join(RELAY_REQUEST_LOG)).unwrap();
    assert!(
        requests.lines().any(|request| request == "submit"),
        "{requests}"
    );
    assert!(
        !requests
            .lines()
            .any(|request| request == "install_prompt_context"),
        "{requests}"
    );
    connection.detach().await.unwrap();
}

/// Catching the local projection up to an accepted command is the
/// expensive half of a submit, and a caller waiting to hear that the relay
/// took the command should not wait for it. The two are separate calls, so
/// the cheap one can answer first.
#[cfg(unix)]
// Hard-won: 0db1a867: Relay acceptance must not wait on catch-up and invite retrying an accepted command.
// Hard-won: 1d746fab4: every empty catch-up deeply copied unchanged operational JSON.
// Hard-won: daemon heap profile: publishing snapshots undid the relay's shared-state cache.
#[tokio::test]
async fn submitting_does_not_catch_the_projection_up_until_asked() {
    if std::env::var_os(SUBMIT_WITHOUT_SYNC_TEST_CHILD).is_none() {
        run_in_isolated_child(
            SUBMIT_WITHOUT_SYNC_TEST_CHILD,
            "submitting_does_not_catch_the_projection_up_until_asked",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let mut connection = StandaloneSession::connect(&leased_relay_target(relay_root.path()))
        .await
        .expect("connect to the live test relay");
    let before = connection.materialized.applied_event_ordinal;

    let ordinal = connection
        .submit_accepted(
            new_command_id("prompt").unwrap(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
            },
        )
        .await
        .expect("the relay accepted the command");
    assert!(ordinal > before, "the relay reported where it accepted it");
    assert_eq!(
        connection.materialized.applied_event_ordinal, before,
        "the caller was answered without paying for the catch-up"
    );

    connection.sync().await.expect("catch the projection up");
    assert!(
        connection.materialized.applied_event_ordinal > before,
        "the catch-up is what advances the projection"
    );
    let held = connection.operational.clone();
    let published = connection.snapshot();
    assert!(held.ptr_eq(&published.operational));
    assert!(
        connection
            .subagent_requests
            .ptr_eq(&published.subagent_requests)
    );
    assert!(
        connection
            .subagent_completions
            .ptr_eq(&published.subagent_completions)
    );
    let encoded = serde_json::to_value(&*held).unwrap();
    assert_eq!(
        serde_json::to_value(&published.operational).unwrap(),
        encoded
    );
    let attachment: mj_client::session::RelayAttachment = serde_json::from_value(serde_json::json!({"state": encoded, "events": [], "through_ordinal": 0, "through_digest": ""})).unwrap();
    assert_eq!(*attachment.state, *held);
    let mut changed = published.clone();
    changed.operational.native_session_id = Some("changed-copy".into());
    assert_eq!(
        serde_json::to_value(&published.operational).unwrap(),
        encoded
    );
    assert!(!changed.operational.ptr_eq(&held));
    for _ in 0..3 {
        connection.sync_in_place().await.unwrap();
        assert!(
            held.ptr_eq(&connection.operational),
            "an empty catch-up must retain its operational publication"
        );
    }
    // Model the actor committing and ACKing while a standalone connection
    // still holds an older projection. Both views share the durable store.
    let stale = connection.materialized.clone();
    connection
        .submit(
            new_command_id("actor-notice").unwrap(),
            RelayCommand::RecordNotice {
                text: "another connection advanced the durable projection".into(),
            },
        )
        .await
        .unwrap();
    let durable = connection.materialized.clone();
    connection.materialized = stale;
    connection.window = mj_core::state::ProjectionWindow::of(&connection.materialized);
    // Hard-won: 363ef03: a concurrent ACK sent standalone repair below the retained cursor.
    connection.sync_in_place().await.unwrap();
    assert_eq!(
        connection.materialized.applied_event_ordinal,
        durable.applied_event_ordinal
    );
    assert_eq!(
        connection.materialized.applied_event_digest,
        durable.applied_event_digest
    );
    connection.detach().await.unwrap();
}

#[cfg(unix)]
fn relay_ack_race_peer(
    relay: Arc<Mutex<mj_worker::relay::DurableRelay>>,
    delay_ack: Option<(oneshot::Sender<()>, oneshot::Receiver<()>)>,
) -> (RelayClient, mj_core::runtime::JoinHandle<Vec<RelayCursor>>) {
    relay_recording_peer(relay, delay_ack, None)
}

#[cfg(unix)]
fn relay_recording_peer(
    relay: Arc<Mutex<mj_worker::relay::DurableRelay>>,
    delay_ack: Option<(oneshot::Sender<()>, oneshot::Receiver<()>)>,
    calls: Option<Arc<Mutex<Vec<String>>>>,
) -> (RelayClient, mj_core::runtime::JoinHandle<Vec<RelayCursor>>) {
    use crate::worker_client::test_fixtures::duplex_relay_client;
    use mj_core::relay::{
        RelayRequest, RelayRequestEnvelope, RelayResponseBody, RelayResponseEnvelope,
        RelayResponsePayload,
    };
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};

    let (controller, worker) = tokio::io::duplex(4096);
    let peer = mj_core::runtime::spawn(async move {
        let (reader, mut writer) = tokio::io::split(worker);
        let mut lines = BufReader::new(reader).lines();
        let mut attachments = Vec::new();
        let mut delay_ack = delay_ack;
        while let Some(line) = lines.next_line().await.unwrap() {
            let request: RelayRequestEnvelope = serde_json::from_str(&line).unwrap();
            if let Some(calls) = &calls {
                calls
                    .lock()
                    .unwrap()
                    .push(request.request.method_name().to_owned());
                if matches!(request.request, RelayRequest::HistoryRequests) {
                    assert!(
                        lines
                            .get_ref()
                            .buffer()
                            .windows(8)
                            .any(|window| window == b"\"attach\""),
                        "history and attach must arrive before either response"
                    );
                }
            }
            let mut response = {
                let mut relay = relay.lock().unwrap();
                if let RelayRequest::Attach {
                    after_ordinal,
                    after_digest,
                    ..
                } = &request.request
                {
                    attachments.push(RelayCursor {
                        ordinal: *after_ordinal,
                        digest: after_digest.clone(),
                    });
                }
                if matches!(request.request, RelayRequest::SetOperatorAway { .. }) {
                    RelayResponseEnvelope {
                        request_id: request.request_id,
                        protocol_version: request.protocol_version,
                        body: RelayResponseBody::Ok {
                            payload: RelayResponsePayload::Status(relay.operational_state()),
                        },
                    }
                } else {
                    relay.handle(request)
                }
            };
            if let RelayResponseBody::Ok {
                payload:
                    RelayResponsePayload::Acknowledged {
                        through_ordinal,
                        through_digest,
                    },
            } = &mut response.body
                && let Some((waiting, release)) = delay_ack.take()
            {
                waiting.send(()).unwrap();
                release.await.unwrap();
                // Model a worker returning its newer global watermark for the
                // already validated cursor. Current workers can prune it first.
                let relay = relay.lock().unwrap();
                assert!(relay.acknowledged_through() > *through_ordinal);
                *through_ordinal = relay.acknowledged_through();
                *through_digest = relay.acknowledged_digest().to_owned();
            }
            let mut frame = serde_json::to_vec(&response).unwrap();
            frame.push(b'\n');
            writer.write_all(&frame).await.unwrap();
        }
        attachments
    });
    (duplex_relay_client(controller, LEASED_RELAY_SESSION), peer)
}

#[cfg(unix)]
#[tokio::test]
async fn connection_rejects_generation_advanced_during_status() {
    use crate::worker_client::test_fixtures::duplex_relay_client;
    use mj_core::relay::{RelayRequestEnvelope, RelayResponseEnvelope};
    use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
    const CHILD: &str = "MJ_TEST_CONNECT_GENERATION_RACE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "connection_rejects_generation_advanced_during_status",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    crate::database::save_materialized_session(&MaterializedSession::empty(LEASED_RELAY_SESSION))
        .unwrap();
    let root = tempfile::tempdir().unwrap();
    let mut relay =
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "test").unwrap();
    let target = leased_relay_target(root.path());
    let (controller, worker) = tokio::io::duplex(4096);
    let client = duplex_relay_client(controller, LEASED_RELAY_SESSION);
    let (waiting, ready) = oneshot::channel();
    let (release, proceed) = oneshot::channel();
    let peer = mj_core::runtime::spawn(async move {
        let (reader, mut writer) = tokio::io::split(worker);
        let mut lines = BufReader::new(reader).lines();
        let request: RelayRequestEnvelope =
            serde_json::from_str(&lines.next_line().await.unwrap().unwrap()).unwrap();
        let response: RelayResponseEnvelope = relay.handle(request);
        waiting.send(()).unwrap();
        proceed.await.unwrap();
        let mut frame = serde_json::to_vec(&response).unwrap();
        frame.push(b'\n');
        writer.write_all(&frame).await.unwrap();
        assert!(
            lines.next_line().await.unwrap().is_none(),
            "superseded connection requested an event page"
        );
    });
    let connection = mj_core::runtime::spawn(async move {
        StandaloneSession::connect_inner(&target, Some(client), None).await
    });
    ready.await.unwrap();
    let projection = crate::database::load_materialized_session(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    crate::database::save_materialized_session(&projection).unwrap();
    release.send(()).unwrap();
    let error = match connection.await.unwrap() {
        Ok(_) => panic!("connection was accepted"),
        Err(error) => error,
    };
    assert!(error.is::<crate::database::ProjectionSupersededError>());
    peer.await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn wire_budget_queue_refusal_keeps_the_worker_connection() {
    use mj_core::relay::{RELAY_STATE_BYTE_BUDGET, RelayErrorCode, RelayObservation};

    const CHILD: &str = "MJ_TEST_WIRE_BUDGET_QUEUE_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "wire_budget_queue_refusal_keeps_the_worker_connection",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(Mutex::new(
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "test").unwrap(),
    ));
    let target = leased_relay_target(root.path());
    let (client, peer) = relay_ack_race_peer(relay.clone(), None);
    let mut connection = Some(
        StandaloneSession::connect_inner(&target, Some(client), None)
            .await
            .unwrap(),
    );
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let mut repair_waiting = None;
    let before_fence = relay.lock().unwrap().latest_ordinal();
    let hold = gate.acquire_close_kind(
        LEASED_RELAY_SESSION,
        mj_core::state::move_machine::CloseKind::Close,
    );
    let error = actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        "fenced-prompt",
        &RelayCommand::Prompt {
            prompt: vec!["must not send".into()],
        },
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    assert!(error.downcast_ref::<actor::NotSent>().is_some());
    let failure = actor::submit_failure(&error);
    assert!(!failure.unconfirmed && !failure.refused);
    let (mut updates, _receiver) = coalesced_update_channel();
    updates.session_gate = gate.clone();
    let (view, _) = watch::channel(ManagedSessionView::default());
    let (reply, result) = oneshot::channel();
    actor::deliver_submit(
        &target,
        &mut connection,
        DeferredSubmit {
            queued_at: Instant::now(),
            command_id: "fenced-delivery".into(),
            command: RelayCommand::Prompt {
                prompt: vec!["must not send".into()],
            },
            reply,
        },
        &view,
        &updates,
        &mut repair_waiting,
    )
    .await;
    assert!(result.await.unwrap().is_err());
    assert!(
        connection.is_some(),
        "local fencing must preserve the relay connection"
    );
    assert_eq!(relay.lock().unwrap().latest_ordinal(), before_fence);
    drop(hold);
    let queued_id = "q".repeat(128);
    let refused_id = "r".repeat(128);
    let command = RelayCommand::Prompt {
        prompt: vec!["do the work".into()],
    };
    actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        "active-prompt",
        &command,
        &mut repair_waiting,
    )
    .await
    .unwrap();
    actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        &queued_id,
        &command,
        &mut repair_waiting,
    )
    .await
    .unwrap();
    let before = {
        let mut relay = relay.lock().unwrap();
        // Use two events so neither observation reaches the separate event
        // budget and gets truncated before it can fill the operational state.
        relay
            .record_observation(RelayObservation::ConfigurationUpdated {
                key: "wire-budget-padding".into(),
                value: "z".repeat(32 * 1024),
            })
            .unwrap();
        let mut snapshot = mj_worker::stand_in_relay::read_relay_snapshot(root.path()).unwrap();
        let key = "wire-budget-fixture".to_owned();
        snapshot.config.insert(key.clone(), String::new());
        let used = serde_json::to_vec(&snapshot.operational_state())
            .unwrap()
            .len();
        relay
            .record_observation(RelayObservation::ConfigurationUpdated {
                key,
                value: "z".repeat(RELAY_STATE_BYTE_BUDGET - used - 80),
            })
            .unwrap();
        relay.latest_ordinal()
    };

    let error = actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        &refused_id,
        &command,
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    let failure = actor::submit_failure(&error);
    assert_eq!(failure.code, Some(RelayErrorCode::InvalidState));
    assert!(failure.refused);
    assert!(!failure.unconfirmed);
    assert_eq!(
        failure.message,
        "The session queue is full. Wait for queued prompts to run or remove queued input, then try again."
    );
    assert!(connection.is_some());
    {
        let relay = relay.lock().unwrap();
        assert_eq!(relay.latest_ordinal(), before);
        let queue = relay.operational_state().queued_prompts;
        assert_eq!(queue.len(), 1);
        assert_eq!(queue[0].command_id, queued_id);
    }

    actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        "remove-old-prompt",
        &RelayCommand::RemoveQueuedPrompt {
            queued_command_id: queued_id,
        },
        &mut repair_waiting,
    )
    .await
    .unwrap();
    actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        &refused_id,
        &command,
        &mut repair_waiting,
    )
    .await
    .unwrap();
    assert_eq!(
        relay.lock().unwrap().operational_state().queued_prompts[0].command_id,
        refused_id
    );
    drop(connection);
    assert_eq!(peer.await.unwrap().len(), 1);
}

#[cfg(unix)]
#[tokio::test]
async fn restored_projection_fences_old_standalone_connection() {
    const CHILD: &str = "MJ_TEST_SUPERSEDED_PROJECTION_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "restored_projection_fences_old_standalone_connection",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(Mutex::new(
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "1.0.0").unwrap(),
    ));
    let initial = MaterializedSession::empty(LEASED_RELAY_SESSION);
    crate::database::save_materialized_session(&initial).unwrap();
    let target = leased_relay_target(root.path());
    let (client, peer) = relay_ack_race_peer(relay.clone(), None);
    let mut connection = StandaloneSession::connect_inner(&target, Some(client), None)
        .await
        .unwrap();
    let before = crate::database::load_materialized_session(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    crate::database::save_materialized_session(&before).unwrap();
    // An idle relay returns an empty catch-up page at the same frontier; the
    // superseded connection must still be rejected before publishing or ACKing.
    let empty_error = connection.sync_in_place().await.unwrap_err();
    assert!(
        empty_error.is::<crate::database::ProjectionSupersededError>(),
        "{empty_error:#}"
    );
    relay
        .lock()
        .unwrap()
        .record_observation(mj_core::relay::RelayObservation::Warning {
            message: "stale page".into(),
        })
        .unwrap();
    let error = connection.sync_in_place().await.unwrap_err();
    assert!(
        error.is::<crate::database::ProjectionSupersededError>(),
        "{error:#}"
    );
    assert_eq!(
        crate::database::load_materialized_session(LEASED_RELAY_SESSION)
            .unwrap()
            .unwrap(),
        before
    );
    drop(connection);
    peer.await.unwrap();
}

#[cfg(unix)]
async fn relay_ack_race(commit_winner: bool) {
    use mj_core::relay::RelayObservation;
    use mj_core::state::TranscriptBody;

    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(Mutex::new(
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "1.0.0").unwrap(),
    ));
    let target = leased_relay_target(root.path());
    let (waiting, ack_received) = oneshot::channel();
    let (release, delayed_ack) = oneshot::channel();
    let (client, observer_peer) = relay_ack_race_peer(relay.clone(), Some((waiting, delayed_ack)));
    let mut observer = StandaloneSession::connect_inner(&target, Some(client), None)
        .await
        .unwrap();
    let record = |message: &str| {
        relay
            .lock()
            .unwrap()
            .record_observation(RelayObservation::Warning {
                message: message.into(),
            })
            .unwrap()
    };
    let first_ordinal = record("observer's frontier");
    let race = async {
        ack_received.await.unwrap();
        let winner_ordinal = record("winner's later event");
        let (mut client, peer) = relay_ack_race_peer(relay.clone(), None);
        let (cursor, expected) = if commit_winner {
            let winner = StandaloneSession::connect_inner(&target, Some(client), None)
                .await
                .unwrap();
            let cursor = RelayCursor {
                ordinal: winner.operational.acknowledged_through,
                digest: winner.operational.acknowledged_digest.clone(),
            };
            (cursor, Some(winner.materialized.clone()))
        } else {
            let state = client.status().await.unwrap();
            let cursor = client
                .acknowledge(state.latest_ordinal, &state.latest_digest)
                .await
                .unwrap();
            drop(client);
            (cursor, None)
        };
        assert_eq!(cursor.ordinal, winner_ordinal);
        release.send(()).unwrap();
        peer.await.unwrap();
        (cursor, expected)
    };
    let (sync, (cursor, expected)) = tokio::time::timeout(Duration::from_secs(10), async {
        tokio::join!(observer.sync_in_place(), race)
    })
    .await
    .expect("both attachments complete the ACK race");

    let durable = crate::database::load_materialized_session(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    assert_eq!(observer.materialized, durable);
    if let Some(expected) = expected {
        assert!(sync.unwrap());
        assert_eq!(observer.materialized, expected);
        assert_eq!(observer.operational.latest_ordinal, cursor.ordinal);
        assert_eq!(observer.operational.acknowledged_through, cursor.ordinal);
        assert_eq!(observer.operational.acknowledged_digest, cursor.digest);
        let transcript: Vec<_> = durable
            .transcript
            .iter()
            .map(|item| match &item.body {
                TranscriptBody::System { text } => text.as_str(),
                other => panic!("unexpected transcript item: {other:?}"),
            })
            .collect();
        assert_eq!(
            transcript,
            [
                "warning: observer's frontier",
                "warning: winner's later event"
            ]
        );
    } else {
        let error = sync.expect_err("an ACK ahead of the durable projection must fail");
        assert!(projection_integrity_failure(&error), "{error:#}");
        assert!(error.to_string().contains("does not support advancement"));
        assert_eq!(observer.materialized.applied_event_ordinal, first_ordinal);
        assert_eq!(observer.operational.latest_ordinal, 0);
    }

    drop(observer);
    let attachments = observer_peer.await.unwrap();
    assert_eq!(attachments.len(), if commit_winner { 3 } else { 2 });
    if commit_winner {
        assert_eq!(attachments.last(), Some(&cursor));
    }
}

#[cfg(unix)]
// Hard-won: #1407: another attachment's newer durable ACK failed a parked child's wake.
#[tokio::test]
async fn ahead_relay_ack_reloads_the_winning_durable_projection() {
    const CHILD: &str = "MJ_TEST_DURABLE_RELAY_ACK_RACE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "ahead_relay_ack_reloads_the_winning_durable_projection",
        );
        return;
    }
    relay_ack_race(true).await;
}

#[cfg(unix)]
// Hard-won: #1407: a newer ACK needs a durable projection behind it.
#[tokio::test]
async fn ahead_relay_ack_fails_without_the_winning_durable_projection() {
    const CHILD: &str = "MJ_TEST_UNSUPPORTED_RELAY_ACK_RACE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "ahead_relay_ack_fails_without_the_winning_durable_projection",
        );
        return;
    }
    relay_ack_race(false).await;
}

#[cfg(unix)]
#[test]
fn stale_recovery_checks_durable_state_under_target_ownership() {
    const CHILD: &str = "MJ_STALE_RECOVERY_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "stale_recovery_checks_durable_state_under_target_ownership",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_state().unwrap().sessions[LEASED_RELAY_SESSION].clone();
    record.target = Some(Box::new(recovery_source_target()));
    let plan = WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("probe", std::iter::empty::<&str>()).into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart".into(),
            commands: vec![CommandSpec::new("restart", std::iter::empty::<&str>())],
        }
        .into(),
    };
    #[derive(Default)]
    struct RecordingExecutor(Mutex<Vec<String>>);
    impl CommandExecutor for RecordingExecutor {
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

        fn execute(&self, command: &CommandSpec) -> Result<crate::targets::CommandOutput> {
            self.0.lock().unwrap().push(command.program.clone());
            Ok(crate::targets::CommandOutput {
                status: 0,
                stdout: b"dead\n".to_vec(),
                stderr: Vec::new(),
            })
        }
    }
    let executor = RecordingExecutor::default();
    use mj_core::state::SessionState;
    for state in [
        SessionState::Destroying,
        SessionState::Stopped,
        // A parked sub-agent's worker was stopped on purpose; recovery must
        // not start it again.
        SessionState::Parked,
        SessionState::Lost,
        SessionState::Error,
        SessionState::Provisioning,
        SessionState::DestroyedWithDataLoss,
    ] {
        record.state = state;
        record.last_error = Some("cleanup is safely retryable".into());
        crate::database::save_session(&record).unwrap();
        assert_eq!(
            recover_worker_controlled(plan.clone(), true, Some(&record.id), &executor).unwrap(),
            WorkerRecoveryOutcome::Suppressed
        );
    }
    record.state = SessionState::Running;
    for target in [
        None,
        Some(mj_core::state::TargetLocator::LocalBare {
            worker_root: PathBuf::from("/replacement-worker").join(LEASED_RELAY_SESSION),
        }),
    ] {
        record.target = target.map(Box::new);
        crate::database::save_session(&record).unwrap();
        assert_eq!(
            recover_worker_controlled(plan.clone(), true, Some(&record.id), &executor).unwrap(),
            WorkerRecoveryOutcome::Suppressed
        );
    }
    assert_eq!(
        recover_worker_controlled(plan.clone(), true, Some("removed-session"), &executor).unwrap(),
        WorkerRecoveryOutcome::Suppressed
    );
    assert!(executor.0.lock().unwrap().is_empty());

    record.target = Some(Box::new(recovery_source_target()));
    for state in [
        SessionState::Running,
        SessionState::Disconnected,
        SessionState::Checkpointing,
        SessionState::Closing,
    ] {
        record.state = state;
        crate::database::save_session(&record).unwrap();
        assert_eq!(
            recover_worker_controlled(plan.clone(), true, Some(&record.id), &executor).unwrap(),
            WorkerRecoveryOutcome::RestartedDead
        );
    }
    executor.0.lock().unwrap().clear();

    // A plan queued while Closing must read Destroying only after cleanup
    // releases ownership, rather than use the actor's old observation.
    let guard = crate::database::test_fixtures::worker_test_permit(&record.id, "test destruction")
        .unwrap()
        .unwrap();
    assert_eq!(
        recover_worker_controlled(plan.clone(), true, Some(&record.id), &executor).unwrap(),
        WorkerRecoveryOutcome::Suppressed
    );
    let mut destroying = record.clone();
    destroying.state = SessionState::Destroying;
    crate::database::save_session(&destroying).unwrap();
    drop(guard);
    assert_eq!(
        recover_worker_controlled(plan.clone(), true, Some(&record.id), &executor).unwrap(),
        WorkerRecoveryOutcome::Suppressed
    );
    assert!(executor.0.lock().unwrap().is_empty());

    // A storage failure also refuses recovery before touching the target.
    let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    connection.execute("DROP TABLE sessions", []).unwrap();
    let error = recover_worker_controlled(plan, true, Some(&record.id), &executor).unwrap_err();
    assert!(format!("{error:#}").contains("read durable session before worker recovery"));
    assert!(executor.0.lock().unwrap().is_empty());
}

#[cfg(unix)]
#[tokio::test]
async fn unresponsive_live_relay_worker_is_restarted_and_reconnected() {
    if std::env::var_os(AUTO_RESTART_TEST_CHILD).is_none() {
        run_in_isolated_child(
            AUTO_RESTART_TEST_CHILD,
            "unresponsive_live_relay_worker_is_restarted_and_reconnected",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("unresponsive live relay worker was never restarted");
    register_leased_relay_session();
    let mut record = crate::database::load_state().unwrap().sessions[LEASED_RELAY_SESSION].clone();
    record.target = Some(Box::new(recovery_source_target()));
    crate::database::save_session(&record).unwrap();
    let relay_root = tempfile::tempdir().unwrap();
    let restarted = relay_root.path().join("worker-restarted");
    let script = format!(
        "if [ ! -f \"${AUTO_RESTART_MARKER}\" ]; then IFS= read -r _; exit 0; fi; \
         \"$0\" --exact {} --nocapture | grep --line-buffered '^{{'",
        CHILD_TEST.to_owned()
    );
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    )
    .purpose("test restartable relay");
    spec.env.insert(
        LEASED_RELAY_ROOT.to_owned(),
        relay_root.path().to_string_lossy().into_owned(),
    );
    spec.env.insert(
        AUTO_RESTART_MARKER.to_owned(),
        restarted.to_string_lossy().into_owned(),
    );
    let worker_recovery = WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("printf", ["alive\n"])
            .purpose("probe test relay worker")
            .into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart test relay worker".into(),
            commands: vec![
                CommandSpec::new("touch", [restarted.to_string_lossy().into_owned()])
                    .purpose("restart test relay worker"),
            ],
        }
        .into(),
    };
    let target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.to_owned(),
        spec,
        worker_recovery: Some(worker_recovery),
        project_memory: None,
    };
    let (_commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, mut view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates_rx) = coalesced_update_channel();
    let gate = updates_tx.session_gate.clone();
    let foreground = gate
        .enter_foreground(
            LEASED_RELAY_SESSION,
            "test reconnect lifecycle",
            crate::recovery_gate::LifecycleOrigin::Person,
            &std::sync::atomic::AtomicBool::new(false),
            &crate::targets::ProcessExecutor,
        )
        .await
        .unwrap();
    mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    tokio::time::timeout(Duration::from_secs(20), async {
        loop {
            view_rx.changed().await.unwrap();
            let view = view_rx.borrow_and_update().clone();
            if matches!(view.error, Some(ViewError::Unreachable(ref detail)) if detail.contains("waiting for test reconnect lifecycle before worker recovery")) { break; }
        }
    }).await.expect("actor recovery defers to its lifecycle owner without blocking the mailbox");
    assert!(
        !restarted.exists(),
        "no worker restart while foreground owns the session"
    );
    drop(foreground);
    tokio::time::timeout(Duration::from_secs(20), async {
        loop {
            view_rx.changed().await.unwrap();
            let view = view_rx.borrow_and_update().clone();
            if view.connected {
                assert!(restarted.exists(), "the restart plan did not run");
                assert!(view.error.is_none());
                return;
            }
        }
    })
    .await
    .unwrap_or_else(|_| panic!("relay stayed disconnected: {:?}", view_rx.borrow().error));
}

/// The relay actor on a full disk: it shows "disk full" instead of a bare
/// "unreachable", does not restart (or upload into) the target while the
/// storage owner says full, and resumes as soon as a measurement finds room,
/// without waiting out a backoff.
#[cfg(unix)]
// Hard-won: 540c9202: The actor must wait for measured space before resuming worker recovery.
#[tokio::test]
async fn relay_actor_waits_for_disk_space_then_recovers_its_worker() {
    if std::env::var_os(FULL_DISK_RECOVERY_TEST_CHILD).is_none() {
        run_in_isolated_child(
            FULL_DISK_RECOVERY_TEST_CHILD,
            "relay_actor_waits_for_disk_space_then_recovers_its_worker",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("full-disk relay actor never recovered");
    let host = "precision-3260";
    let source_target = mj_core::state::TargetLocator::SshBare {
        host: host.into(),
        workspace: format!("work/{LEASED_RELAY_SESSION}").into(),
        worker_id: None,
    };
    register_leased_relay_session();
    let mut record = crate::database::load_state().unwrap().sessions[LEASED_RELAY_SESSION].clone();
    record.target = Some(Box::new(source_target.clone()));
    crate::database::save_session(&record).unwrap();
    let relay_root = tempfile::tempdir().unwrap();
    let restarted = relay_root.path().join("worker-restarted");
    let script = format!(
        "if [ ! -f \"${AUTO_RESTART_MARKER}\" ]; then IFS= read -r _; exit 0; fi; \
         \"$0\" --exact {} --nocapture | grep --line-buffered '^{{'",
        CHILD_TEST.to_owned()
    );
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    )
    .purpose("test restartable relay");
    spec.env.insert(
        LEASED_RELAY_ROOT.to_owned(),
        relay_root.path().to_string_lossy().into_owned(),
    );
    spec.env.insert(
        AUTO_RESTART_MARKER.to_owned(),
        restarted.to_string_lossy().into_owned(),
    );
    let stopped_at = chrono::Utc::now() - chrono::Duration::seconds(60);
    let exit_record = format!(
        r#"{{"reason":"relay coordinator failed: No space left on device (os error 28)","at":"{}"}}"#,
        stopped_at.to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
    );
    let worker_recovery = WorkerRecoveryPlan {
        source_target,
        target: None,
        workspace: None,
        exit_record: Some(
            CommandSpec::new("printf", ["%s", exit_record.as_str()])
                .purpose("read test worker exit record"),
        ),
        liveness_probe: CommandSpec::new("printf", ["dead\n"])
            .purpose("probe test relay worker")
            .into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart test relay worker".into(),
            commands: vec![
                CommandSpec::new("touch", [restarted.to_string_lossy().into_owned()])
                    .purpose("restart test relay worker"),
            ],
        }
        .into(),
    };
    let target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.to_owned(),
        spec,
        worker_recovery: Some(worker_recovery),
        project_memory: None,
    };
    let (_commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, mut view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates_rx) = coalesced_update_channel();
    mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    let detail = tokio::time::timeout(Duration::from_secs(20), async {
        loop {
            view_rx.changed().await.unwrap();
            let view = view_rx.borrow_and_update().clone();
            if let Some(ViewError::Unreachable(detail)) = view.error
                && detail.starts_with("disk full: ")
            {
                return detail;
            }
        }
    })
    .await
    .expect("the session never said its disk was full");
    assert!(detail.contains(host), "{detail}");
    assert!(detail.contains("No space left on device"), "{detail}");
    assert!(
        detail.contains("will not be restarted until space is freed"),
        "{detail}"
    );

    // Reconnects go on, but nothing is restarted on the full disk.
    tokio::time::sleep(Duration::from_secs(3)).await;
    assert!(
        !restarted.exists(),
        "the worker was restarted on a full disk"
    );
    assert!(!view_rx.borrow().connected);

    // Space is freed: the storage owner's next measurement wakes the actor.
    let now = chrono::Utc::now().timestamp() as u64;
    crate::target_storage::record_samples(
        &[crate::target_storage::test_storage_sample(
            host,
            40 << 30,
            40 << 30,
        )],
        now,
    );
    tokio::time::timeout(Duration::from_secs(20), async {
        loop {
            view_rx.changed().await.unwrap();
            let view = view_rx.borrow_and_update().clone();
            if view.connected {
                assert!(restarted.exists(), "the restart plan did not run");
                return;
            }
        }
    })
    .await
    .unwrap_or_else(|_| panic!("relay stayed disconnected: {:?}", view_rx.borrow().error));
}

/// A deferred submission that is never answered would hang the suite
/// instead of failing it, so turn a stall into a hard error.
#[cfg(unix)]
fn fail_if_the_actor_stalls(reason: &'static str) {
    std::thread::spawn(move || {
        std::thread::sleep(Duration::from_secs(60));
        eprintln!("{reason}");
        std::process::exit(101);
    });
}

#[cfg(unix)]
#[tokio::test]
async fn mailbox_fenced_receipt_waits_for_reconnect_clear() {
    const CHILD: &str = "MJ_TEST_RECONNECT_ACCEPTED_MAILBOX_CLEAR";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "mailbox_fenced_receipt_waits_for_reconnect_clear");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let mut target = leased_relay_target(root.path());
    target
        .spec
        .env
        .insert(RELAY_SESSION_CONFIGURED.into(), "1".into());
    target
        .spec
        .env
        .insert(CLEAR_MAILBOX_CONTROL.into(), "1".into());
    let event = mj_core::mailbox::MailboxEvent {
        key: "accepted-before-disconnected-clear".into(),
        source: "test".into(),
        wake: false,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "old message".into(),
        },
    };
    crate::database::enqueue_mailbox_event(
        &event.key,
        LEASED_RELAY_SESSION,
        &serde_json::to_string(&event).unwrap(),
        false,
        false,
    )
    .unwrap();
    let gate = crate::database::test_fixtures::worker_test_gate();
    let mut repair_waiting = None;
    let mut connection = Some(StandaloneSession::connect(&target).await.unwrap());
    let command_id = crate::mailbox_outbox::mailbox_command_id(&event.key);
    assert!(
        crate::database::begin_mailbox_attempt(&event.key, &command_id, "test-attempt").unwrap()
    );
    let ordinal = submit_actor_command(
        &gate,
        &target,
        &mut connection,
        &command_id,
        &RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
        &mut repair_waiting,
    )
    .await
    .unwrap();
    connection.as_mut().unwrap().sync().await.unwrap();
    crate::database::mark_mailbox_event_accepted_for_attempt(
        &event.key,
        &command_id,
        ordinal,
        "test-attempt",
    )
    .unwrap();
    assert!(
        matches!(crate::database::actor_submission_check(LEASED_RELAY_SESSION, Some(&event.key)).unwrap().mailbox,
        Some(crate::database::MailboxSubmissionState::Accepted(value)) if value == ordinal)
    );
    connection.take().unwrap().detach().await.unwrap();
    // The worker completes /clear while the controller is disconnected,
    // without importing the relay journal into SQLite.
    {
        let lock = std::fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(root.path().join("journal-owner.lock"))
            .unwrap();
        lock.lock().unwrap();
        mj_worker::stand_in_relay::seed_context_clear(root.path(), "original", "replacement");
    }
    assert!(
        matches!(crate::database::actor_submission_check(LEASED_RELAY_SESSION, Some(&event.key)).unwrap().mailbox,
        Some(crate::database::MailboxSubmissionState::Accepted(value)) if value == ordinal)
    );
    use crate::mailbox_outbox::MailboxEventDelivery;
    let hold = gate.acquire_close_kind(
        LEASED_RELAY_SESSION,
        mj_core::state::move_machine::CloseKind::Close,
    );
    let (commands, mut commands_rx) = mpsc::channel(8);
    let (view_tx, view) = watch::channel(ManagedSessionView::default());
    let (mut updates, _updates_rx) = coalesced_update_channel();
    updates.session_gate = gate;
    let handle = ManagedSessionHandle {
        session_id: LEASED_RELAY_SESSION.into(),
        commands,
        releases: mpsc::unbounded_channel().0,
        view,
    };
    // Drive the real submission path without an eager actor reconnect: the
    // first delivery must see the stale receipt while the close hold is active.
    let actor = mj_core::runtime::spawn(async move {
        while let Some(ActorCommand::Submit {
            queued_at,
            command_id,
            command,
            reply,
        }) = commands_rx.recv().await
        {
            actor::deliver_submit(
                &target,
                &mut connection,
                DeferredSubmit {
                    queued_at,
                    command_id,
                    command,
                    reply,
                },
                &view_tx,
                &updates,
                &mut repair_waiting,
            )
            .await;
        }
        if let Some(connection) = connection {
            connection.detach().await.unwrap();
        }
    });
    assert!(matches!(
        handle.deliver_mailbox_event(event.clone()).await.unwrap(),
        MailboxEventDelivery::Pending(_)
    ));
    assert!(matches!(
        crate::database::mailbox_delivery_state(LEASED_RELAY_SESSION, &event.key).unwrap(),
        crate::database::MailboxDeliveryState::Accepted(value) if value == ordinal
    ));
    drop(hold);
    assert_eq!(
        handle.deliver_mailbox_event(event.clone()).await.unwrap(),
        MailboxEventDelivery::Discarded
    );
    drop(handle);
    actor.await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn mailbox_submission_check_failure_waits_for_reconnect_clear() {
    const CHILD: &str = "MJ_TEST_SUBMISSION_CHECK_ACCEPTED_MAILBOX_CLEAR";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "mailbox_submission_check_failure_waits_for_reconnect_clear",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let mut target = leased_relay_target(root.path());
    target
        .spec
        .env
        .insert(RELAY_SESSION_CONFIGURED.into(), "1".into());
    target
        .spec
        .env
        .insert(CLEAR_MAILBOX_CONTROL.into(), "1".into());
    let event = mj_core::mailbox::MailboxEvent {
        key: "accepted-before-disconnected-clear".into(),
        source: "test".into(),
        wake: false,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "old message".into(),
        },
    };
    crate::database::enqueue_mailbox_event(
        &event.key,
        LEASED_RELAY_SESSION,
        &serde_json::to_string(&event).unwrap(),
        false,
        false,
    )
    .unwrap();
    let gate = crate::database::test_fixtures::worker_test_gate();
    let mut repair_waiting = None;
    let mut connection = Some(StandaloneSession::connect(&target).await.unwrap());
    let command_id = crate::mailbox_outbox::mailbox_command_id(&event.key);
    assert!(
        crate::database::begin_mailbox_attempt(&event.key, &command_id, "test-attempt").unwrap()
    );
    let ordinal = submit_actor_command(
        &gate,
        &target,
        &mut connection,
        &command_id,
        &RelayCommand::DeliverMailboxEvent {
            event: event.clone(),
        },
        &mut repair_waiting,
    )
    .await
    .unwrap();
    connection.as_mut().unwrap().sync().await.unwrap();
    crate::database::mark_mailbox_event_accepted_for_attempt(
        &event.key,
        &command_id,
        ordinal,
        "test-attempt",
    )
    .unwrap();
    assert!(
        matches!(crate::database::actor_submission_check(LEASED_RELAY_SESSION, Some(&event.key)).unwrap().mailbox,
        Some(crate::database::MailboxSubmissionState::Accepted(value)) if value == ordinal)
    );
    connection.take().unwrap().detach().await.unwrap();
    // The worker completes /clear while the controller is disconnected,
    // without importing the relay journal into SQLite.
    {
        let lock = std::fs::OpenOptions::new()
            .create(true)
            .truncate(false)
            .write(true)
            .open(root.path().join("journal-owner.lock"))
            .unwrap();
        lock.lock().unwrap();
        mj_worker::stand_in_relay::seed_context_clear(root.path(), "original", "replacement");
    }
    assert!(
        matches!(crate::database::actor_submission_check(LEASED_RELAY_SESSION, Some(&event.key)).unwrap().mailbox,
        Some(crate::database::MailboxSubmissionState::Accepted(value)) if value == ordinal)
    );
    use crate::mailbox_outbox::MailboxEventDelivery;
    let db = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    db.execute(
        "UPDATE sessions SET close_kind='invalid' WHERE session_id=?1",
        [LEASED_RELAY_SESSION],
    )
    .unwrap();
    let (commands, mut commands_rx) = mpsc::channel(8);
    let (view_tx, view) = watch::channel(ManagedSessionView::default());
    let (mut updates, _updates_rx) = coalesced_update_channel();
    updates.session_gate = gate;
    let handle = ManagedSessionHandle {
        session_id: LEASED_RELAY_SESSION.into(),
        commands,
        releases: mpsc::unbounded_channel().0,
        view,
    };
    // Drive the real submission path without an eager actor reconnect: the
    // first delivery must see the stale receipt when the pre-connect check fails.
    let actor = mj_core::runtime::spawn(async move {
        while let Some(ActorCommand::Submit {
            queued_at,
            command_id,
            command,
            reply,
        }) = commands_rx.recv().await
        {
            actor::deliver_submit(
                &target,
                &mut connection,
                DeferredSubmit {
                    queued_at,
                    command_id,
                    command,
                    reply,
                },
                &view_tx,
                &updates,
                &mut repair_waiting,
            )
            .await;
        }
        if let Some(connection) = connection {
            connection.detach().await.unwrap();
        }
    });
    let MailboxEventDelivery::Pending(reason) =
        handle.deliver_mailbox_event(event.clone()).await.unwrap()
    else {
        panic!("a failed pre-connect check must defer the stale receipt");
    };
    assert!(reason.contains("actor submission check failed"), "{reason}");
    assert!(!reason.contains("submission fenced"), "{reason}");
    assert!(matches!(
        crate::database::mailbox_delivery_state(LEASED_RELAY_SESSION, &event.key).unwrap(),
        crate::database::MailboxDeliveryState::Accepted(value) if value == ordinal
    ));
    db.execute(
        "UPDATE sessions SET close_kind=NULL WHERE session_id=?1",
        [LEASED_RELAY_SESSION],
    )
    .unwrap();
    drop(db);
    assert_eq!(
        handle.deliver_mailbox_event(event.clone()).await.unwrap(),
        MailboxEventDelivery::Discarded
    );
    drop(handle);
    actor.await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn mailbox_fenced_terminal_outcomes_remain_visible() {
    use crate::mailbox_outbox::MailboxEventDelivery;
    const CHILD: &str = "MJ_TEST_FENCED_MAILBOX_TERMINAL";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "mailbox_fenced_terminal_outcomes_remain_visible");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let target = leased_relay_target(root.path());
    let gate = crate::database::test_fixtures::worker_test_gate();
    let hold = gate.acquire_close_kind(
        LEASED_RELAY_SESSION,
        mj_core::state::move_machine::CloseKind::Close,
    );
    let (commands, mut commands_rx) = mpsc::channel(8);
    let (view_tx, view) = watch::channel(ManagedSessionView::default());
    let (mut updates, _updates_rx) = coalesced_update_channel();
    updates.session_gate = gate;
    let handle = ManagedSessionHandle {
        session_id: LEASED_RELAY_SESSION.into(),
        commands,
        releases: mpsc::unbounded_channel().0,
        view,
    };
    let actor = mj_core::runtime::spawn(async move {
        let mut connection = None;
        let mut repair_waiting = None;
        while let Some(ActorCommand::Submit {
            queued_at,
            command_id,
            command,
            reply,
        }) = commands_rx.recv().await
        {
            actor::deliver_submit(
                &target,
                &mut connection,
                DeferredSubmit {
                    queued_at,
                    command_id,
                    command,
                    reply,
                },
                &view_tx,
                &updates,
                &mut repair_waiting,
            )
            .await;
        }
        assert!(connection.is_none());
    });
    for (key, reason, expected) in [
        (
            "discarded-event",
            crate::database::MAILBOX_CLEARED_REASON,
            MailboxEventDelivery::Discarded,
        ),
        (
            "failed-event",
            "unsupported by worker",
            MailboxEventDelivery::Failed("unsupported by worker".into()),
        ),
    ] {
        let event = mj_core::mailbox::MailboxEvent {
            key: key.into(),
            source: "test".into(),
            wake: false,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::PlainText { text: key.into() },
        };
        crate::database::enqueue_mailbox_event(
            key,
            LEASED_RELAY_SESSION,
            &serde_json::to_string(&event).unwrap(),
            false,
            false,
        )
        .unwrap();
        crate::database::mark_mailbox_event_failed(key, reason).unwrap();
        let outcome =
            tokio::time::timeout(Duration::from_secs(5), handle.deliver_mailbox_event(event))
                .await
                .unwrap()
                .unwrap();
        assert_eq!(outcome, expected);
    }
    drop(hold);
    drop(handle);
    actor.await.unwrap();
}

#[cfg(unix)]
// Hard-won: 2b74434f9: stale delivery batches and reconnects could restore pre-clear mailbox messages.
#[tokio::test]
async fn mailbox_delivery_serializes_clear_completion_and_rechecks_stale_batches() {
    const CHILD: &str = "MJ_TEST_CLEAR_MAILBOX_ACTOR";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "mailbox_delivery_serializes_clear_completion_and_rechecks_stale_batches",
        );
        return;
    }
    use crate::mailbox_outbox::MailboxEventDelivery;
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let mut target = leased_relay_target(root.path());
    target
        .spec
        .env
        .insert(RELAY_SESSION_CONFIGURED.into(), "1".into());
    target
        .spec
        .env
        .insert(CLEAR_MAILBOX_CONTROL.into(), "1".into());
    let (commands, commands_rx) = mpsc::channel(8);
    let (releases, releases_rx) = mpsc::unbounded_channel();
    let (_retirement, retirement_rx) = watch::channel(false);
    let (view_tx, view) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target.clone(),
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates,
    ));
    let handle = ManagedSessionHandle {
        session_id: LEASED_RELAY_SESSION.into(),
        commands,
        releases,
        view,
    };
    handle.sync_now().await.unwrap();
    let enqueue = |key: &str| {
        let event = mj_core::mailbox::MailboxEvent {
            key: key.into(),
            source: "test".into(),
            wake: false,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::PlainText { text: key.into() },
        };
        crate::database::enqueue_mailbox_event(
            key,
            LEASED_RELAY_SESSION,
            &serde_json::to_string(&event).unwrap(),
            false,
            false,
        )
        .unwrap();
        event
    };
    let before = enqueue("actor-before-clear");
    handle
        .submit("clear-request".into(), RelayCommand::ClearContext)
        .await
        .unwrap();
    let during = enqueue("actor-during-clear");
    assert!(matches!(
        handle.deliver_mailbox_event(during.clone()).await.unwrap(),
        MailboxEventDelivery::Pending(_)
    ));
    std::fs::write(root.path().join("complete-clear"), b"complete").unwrap();
    handle.sync_now().await.unwrap();
    for event in [before.clone(), during] {
        assert_eq!(
            handle.deliver_mailbox_event(event).await.unwrap(),
            MailboxEventDelivery::Discarded
        );
    }
    let after = enqueue("actor-after-clear");
    let MailboxEventDelivery::Accepted(ordinal) =
        handle.deliver_mailbox_event(after.clone()).await.unwrap()
    else {
        panic!("fresh event was not delivered")
    };
    record_mailbox_receipt(
        &after.key,
        &crate::mailbox_outbox::mailbox_command_id(&after.key),
        ordinal,
    )
    .unwrap();
    let uncertain = enqueue("actor-uncertain");
    let connection = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    connection.execute("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id,uncertain_reason) VALUES (?1,'attempt','command','lost acknowledgement')", [&uncertain.key]).unwrap();
    drop(connection);
    drop(handle);
    tokio::time::timeout(Duration::from_secs(5), actor)
        .await
        .unwrap()
        .unwrap();
    // A fresh controller connection replays the same worker journal and must
    // still skip the old batch and return the original accepted receipt.
    let mut connection = None;
    let mut repair_waiting = None;
    assert!(
        submit_actor_command(
            &crate::database::test_fixtures::worker_test_gate(),
            &target,
            &mut connection,
            &crate::mailbox_outbox::mailbox_command_id(&before.key),
            &RelayCommand::DeliverMailboxEvent { event: before },
            &mut repair_waiting,
        )
        .await
        .is_err()
    );
    assert_eq!(
        submit_actor_command(
            &crate::database::test_fixtures::worker_test_gate(),
            &target,
            &mut connection,
            &crate::mailbox_outbox::mailbox_command_id(&after.key),
            &RelayCommand::DeliverMailboxEvent { event: after },
            &mut repair_waiting,
        )
        .await
        .unwrap(),
        ordinal
    );
    let gate = crate::database::test_fixtures::worker_test_gate();
    assert!(
        connection.is_some(),
        "mailbox state is checked only after relay synchronization"
    );
    sync_actor_connection(&gate, &target, &mut connection)
        .await
        .unwrap();
    let hold = gate.acquire_close_kind(
        LEASED_RELAY_SESSION,
        mj_core::state::move_machine::CloseKind::Close,
    );
    let before = connection.as_ref().unwrap().operational().latest_ordinal;
    let fenced = submit_actor_command(
        &gate,
        &target,
        &mut connection,
        "held-mailbox",
        &RelayCommand::DeliverMailboxEvent {
            event: uncertain.clone(),
        },
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    assert!(
        fenced
            .downcast_ref::<actor::MailboxAdmissionDeferred>()
            .is_some()
    );
    assert!(actor::is_submission_fenced(&fenced));
    assert_eq!(
        connection.as_ref().unwrap().operational().latest_ordinal,
        before
    );
    drop(hold);
    let error = submit_actor_command(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
        "uncertain-command",
        &RelayCommand::DeliverMailboxEvent { event: uncertain },
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    assert!(
        error
            .downcast_ref::<actor::MailboxAdmissionDeferred>()
            .is_some()
    );
    assert_eq!(
        connection.as_ref().unwrap().operational().latest_ordinal,
        before
    );
    let failure = actor::submit_failure(&error);
    assert!(!failure.unconfirmed);
    assert!(!failure.refused);
    assert!(!failure.submission_fenced);
    assert!(
        failure
            .message
            .contains("session lifecycle or mailbox state prevents submission")
    );
    let snapshot_error = submit_actor_command(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
        "missing-outbox-command",
        &RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "missing-outbox-row".into(),
                source: "test".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "must not send".into(),
                },
            },
        },
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    let snapshot_failure = actor::submit_failure(&snapshot_error);
    assert!(!snapshot_failure.unconfirmed && !snapshot_failure.refused);
    connection.unwrap().detach().await.unwrap();
    let mut relay =
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "test").unwrap();
    let (text, count) = match relay.drain_mailbox("PostToolBatch", None).unwrap() {
        mj_core::relay::RelayResponsePayload::MailboxDrained { text, count, .. } => (text, count),
        other => panic!("unexpected drain: {other:?}"),
    };
    assert_eq!(count, 1);
    assert!(text.unwrap().contains("actor-after-clear"));
}

// Hard-won: 82e4c8a44: an oversized delegation reply also prevented idle worker replacement.
#[cfg(unix)]
#[tokio::test]
async fn broken_delegation_transport_preserves_worker_control_and_idle_reservation() {
    const CHILD: &str = "MJ_TEST_DELEGATION_CONTROL_ISOLATION";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "broken_delegation_transport_preserves_worker_control_and_idle_reservation",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    std::fs::write(
        root.path().join("disconnect-subagent-queue"),
        b"disconnect every queue poll",
    )
    .unwrap();
    let mut target = leased_relay_target(root.path());
    target
        .spec
        .env
        .insert(RELAY_SESSION_CONFIGURED.into(), "1".into());
    let mut connection = StandaloneSession::connect(&target).await.unwrap();
    connection.start_observing(&target).await;
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            let snapshot = connection.sync().await.unwrap();
            if snapshot
                .subagent_queue_error
                .as_deref()
                .is_some_and(|e| e.contains("synchronization failed"))
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .expect("queue failure was not reported");
    assert!(
        connection
            .reserve_idle("idle-despite-delegation-failure".into())
            .await
            .unwrap(),
        "delegation failures must not block the worker's atomic idle reservation"
    );
    connection
        .sync()
        .await
        .expect("control sync must remain usable");
    connection.detach().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn actor_submission_check_failure_keeps_connection() {
    const CHILD: &str = "MJ_TEST_ACTOR_SUBMISSION_CHECK_FAILURE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "actor_submission_check_failure_keeps_connection");
        return;
    }
    for not_sent in [false, true] {
        let error = anyhow::anyhow!("lookup failed").context(actor::SubmissionCheckFailed);
        let error = if not_sent {
            error.context(actor::NotSent)
        } else {
            error
        };
        assert!(!actor::submission_drops_connection(&error));
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(Mutex::new(
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "test").unwrap(),
    ));
    let target = leased_relay_target(root.path());
    let (client, peer) = relay_ack_race_peer(relay.clone(), None);
    let mut connection = Some(
        StandaloneSession::connect_inner(&target, Some(client), None)
            .await
            .unwrap(),
    );
    let before = relay.lock().unwrap().latest_ordinal();
    let event = mj_core::mailbox::MailboxEvent {
        key: "missing-event".into(),
        source: "test".into(),
        wake: false,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::PlainText {
            text: "not sent".into(),
        },
    };
    let (updates, _receiver) = coalesced_update_channel();
    let (view, _) = watch::channel(ManagedSessionView::default());
    let (reply, result) = oneshot::channel();
    let mut repair_waiting = None;
    actor::deliver_submit(
        &target,
        &mut connection,
        DeferredSubmit {
            queued_at: Instant::now(),
            command_id: "missing-event".into(),
            command: RelayCommand::DeliverMailboxEvent { event },
            reply,
        },
        &view,
        &updates,
        &mut repair_waiting,
    )
    .await;
    let failure = result.await.unwrap().unwrap_err();
    assert!(!failure.unconfirmed && !failure.submission_fenced);
    assert!(
        failure
            .message
            .contains("the command was not sent to the worker")
    );
    assert!(failure.message.contains("actor submission check failed"));
    assert!(connection.is_some());
    assert_eq!(relay.lock().unwrap().latest_ordinal(), before);
    drop(connection);
    peer.abort();
    let _ = peer.await;
}

#[cfg(unix)]
#[tokio::test]
async fn actor_retry_fenced_after_reconnect_keeps_connection() {
    const CHILD: &str = "MJ_TEST_RETRY_RECONNECT_FENCE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "actor_retry_fenced_after_reconnect_keeps_connection");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(Mutex::new(
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "test").unwrap(),
    ));
    let mut target = leased_relay_target(root.path());
    target.spec.args[1] = format!(
        "touch \"$MJ_TEST_RECONNECT_READY\"; while [ ! -e \"$MJ_TEST_RECONNECT_RELEASE\" ]; do sleep 0.01; done; {}",
        target.spec.args[1]
    );
    let ready = root.path().join("ready");
    let release = root.path().join("release");
    target.spec.env.insert(
        "MJ_TEST_RECONNECT_READY".into(),
        ready.to_string_lossy().into_owned(),
    );
    target.spec.env.insert(
        "MJ_TEST_RECONNECT_RELEASE".into(),
        release.to_string_lossy().into_owned(),
    );
    let (client, peer) = relay_ack_race_peer(relay, None);
    let mut connection = Some(
        StandaloneSession::connect_inner(&target, Some(client), None)
            .await
            .unwrap(),
    );
    peer.abort();
    let _ = peer.await;
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let mut repair_waiting = None;
    let command = RelayCommand::Prompt {
        prompt: vec!["retry".into()],
    };
    let race = async {
        tokio::time::timeout(Duration::from_secs(10), async {
            while !ready.exists() {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
        let hold = gate.acquire_close_kind(
            LEASED_RELAY_SESSION,
            mj_core::state::move_machine::CloseKind::Close,
        );
        std::fs::write(&release, "go").unwrap();
        hold
    };
    let (result, hold) = tokio::join!(
        actor::submit_actor_command(
            &gate,
            &target,
            &mut connection,
            "retry",
            &command,
            &mut repair_waiting
        ),
        race
    );
    let error = result.unwrap_err();
    assert!(error.downcast_ref::<actor::SubmissionFenced>().is_some());
    assert!(error.downcast_ref::<actor::NotSent>().is_none());
    assert!(!actor::submission_drops_connection(&error));
    assert!(connection.is_some());
    drop(hold);
    connection.take().unwrap().detach().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn actor_preconnect_fence_does_not_start_worker() {
    const CHILD: &str = "MJ_TEST_PRECONNECT_FENCE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "actor_preconnect_fence_does_not_start_worker");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let mut target = leased_relay_target(root.path());
    target.spec = CommandSpec::new("sh", ["-c", "touch \"$MJ_TEST_DIAL_MARKER\""]);
    target.spec.env.insert(
        "MJ_TEST_DIAL_MARKER".into(),
        root.path().join("dialed").to_string_lossy().into_owned(),
    );
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.state = mj_core::state::SessionState::Closing;
    crate::database::save_session(&record).unwrap();
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let mut connection = None;
    let mut repair_waiting = None;
    let command = RelayCommand::Prompt {
        prompt: vec!["not sent".into()],
    };
    let error = actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        "closing",
        &command,
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    assert!(error.downcast_ref::<actor::NotSent>().is_some());
    assert!(!root.path().join("dialed").exists());
    assert!(connection.is_none());
    record.state = mj_core::state::SessionState::Running;
    crate::database::save_session(&record).unwrap();
    let hold = gate.acquire_close_kind(
        LEASED_RELAY_SESSION,
        mj_core::state::move_machine::CloseKind::Close,
    );
    let error = actor::submit_actor_command(
        &gate,
        &target,
        &mut connection,
        "held",
        &command,
        &mut repair_waiting,
    )
    .await
    .unwrap_err();
    assert!(error.downcast_ref::<actor::NotSent>().is_some());
    assert!(!root.path().join("dialed").exists());
    assert!(connection.is_none());
    drop(hold);
}

#[cfg(unix)]
#[tokio::test]
async fn reconnect_skips_notification_pruning_when_durably_closing() {
    const CHILD: &str = "MJ_TEST_CLOSING_RECONNECT_NOTIFICATION";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "reconnect_skips_notification_pruning_when_durably_closing",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let target = leased_relay_target(root.path());
    let mut first = StandaloneSession::connect(&target).await.unwrap();
    let ordinal = first
        .submit_accepted(
            "notification-fence-setup".into(),
            RelayCommand::Prompt {
                prompt: vec!["hello".into()],
            },
        )
        .await
        .unwrap();
    first.detach().await.unwrap();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.state = mj_core::state::SessionState::Closing;
    record.viewed_through_event_ordinal = ordinal;
    crate::database::save_session(&record).unwrap();
    assert!(
        !crate::database::load_state()
            .unwrap()
            .close_kinds
            .contains_key(LEASED_RELAY_SESSION)
    );
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let mut connection = None;
    sync_actor_connection(&gate, &target, &mut connection)
        .await
        .unwrap();
    let connected = connection.as_ref().unwrap();
    assert!(connected.operational().supports_notification_stack());
    assert!(connected.operational().latest_ordinal >= ordinal);
    assert_eq!(connected.operational().notifications_read_through, 0);
    connection.take().unwrap().detach().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn reconnect_skips_notification_pruning_when_fence_lookup_fails() {
    const CHILD: &str = "MJ_TEST_RECONNECT_PRUNE_LOOKUP_FAILURE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "reconnect_skips_notification_pruning_when_fence_lookup_fails",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let target = leased_relay_target(root.path());
    let mut first = StandaloneSession::connect(&target).await.unwrap();
    let ordinal = first
        .submit_accepted(
            "prune-lookup-setup".into(),
            RelayCommand::Prompt {
                prompt: vec!["hello".into()],
            },
        )
        .await
        .unwrap();
    first.detach().await.unwrap();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.viewed_through_event_ordinal = ordinal;
    crate::database::save_session(&record).unwrap();
    // Corrupt only the uncached lookup input, leaving the committed view and
    // every other part of relay attachment readable.
    let db = rusqlite::Connection::open(crate::database::database_path()).unwrap();
    db.execute(
        "UPDATE sessions SET close_kind='invalid' WHERE session_id=?1",
        [LEASED_RELAY_SESSION],
    )
    .unwrap();
    assert!(crate::database::actor_submission_check(LEASED_RELAY_SESSION, None).is_err());
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let mut connection = None;
    sync_actor_connection(&gate, &target, &mut connection)
        .await
        .expect("lookup failure must not prevent attachment");
    let connected = connection
        .as_ref()
        .expect("the healthy connection is retained");
    assert!(
        notifications_read(connected.operational(), ordinal).is_some(),
        "a read-notification prune was eligible"
    );
    assert_eq!(
        connected.operational().notifications_read_through,
        0,
        "lookup failure must fail closed for pruning"
    );
    assert!(crate::database::actor_submission_check(LEASED_RELAY_SESSION, None).is_err());
    db.execute(
        "UPDATE sessions SET close_kind=NULL WHERE session_id=?1",
        [LEASED_RELAY_SESSION],
    )
    .unwrap();
    connection.take().unwrap().detach().await.unwrap();
}

#[cfg(unix)]
// Hard-won: AFK review #1/#2: equal availability hid missed transitions on reconnect.
#[tokio::test]
async fn reconnect_retries_subagent_admission_after_lost_open_reply() {
    if std::env::var_os("MJ_TEST_SUBAGENT_ADMISSION_RECONNECT_CHILD").is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(exact_test_name(
            "reconnect_retries_subagent_admission_after_lost_open_reply",
        ))
        .env("MJ_TEST_SUBAGENT_ADMISSION_RECONNECT_CHILD", "1")
        .env(DROP_ADMISSION_OPEN_REPLY, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path().join("config"))
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut session = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    session.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    crate::database::save_session(&session).unwrap();

    let relay_root = tempfile::tempdir().unwrap();
    let target = leased_relay_target(relay_root.path());
    crate::database::set_operator_away(true, std::time::Duration::ZERO).unwrap();
    let mut connection = None;
    let first = sync_actor_connection(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
    )
    .await;
    assert!(first.is_err(), "the first worker lost the open reply");
    assert!(
        connection.is_none(),
        "the failed connection must be abandoned"
    );
    assert!(
        relay_root
            .path()
            .join("drop-admission-open-reply-once")
            .exists()
    );

    // The worker misses off/on. Reconnect must deliver revision3 although
    // the last availability value it received was already true.
    crate::database::set_operator_away(false, std::time::Duration::ZERO).unwrap();
    crate::database::set_operator_away(true, std::time::Duration::ZERO).unwrap();
    sync_actor_connection(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
    )
    .await
    .expect("the next relay connection repairs the gate");
    // A still-connected actor must also send a new revision with the same bool.
    crate::database::set_operator_away(false, std::time::Duration::ZERO).unwrap();
    crate::database::set_operator_away(true, std::time::Duration::ZERO).unwrap();
    sync_actor_connection(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
    )
    .await
    .unwrap();
    assert_eq!(
        std::fs::read_to_string(relay_root.path().join("operator-presence.log")).unwrap(),
        "1 true\n3 true\n5 true\n"
    );
    assert!(connection.is_some());
    let state: serde_json::Value = serde_json::from_slice(
        &std::fs::read(relay_root.path().join("subagent-admission.json")).unwrap(),
    )
    .unwrap();
    assert_eq!(state["open"], true, "{state}");
    assert_eq!(state["calls"], 2, "{state}");
}

#[cfg(unix)]
#[tokio::test]
async fn reconnect_retries_message_only_admission_after_lost_open_reply() {
    if std::env::var_os("MJ_TEST_MESSAGE_ONLY_ADMISSION_RECONNECT_CHILD").is_none() {
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(exact_test_name(
            "reconnect_retries_message_only_admission_after_lost_open_reply",
        ))
        .env("MJ_TEST_MESSAGE_ONLY_ADMISSION_RECONNECT_CHILD", "1")
        .env(DROP_ADMISSION_OPEN_REPLY, "1")
        .env("MJ_DATA_DIR", directory.path())
        .env("MJ_CONFIG_DIR", directory.path().join("config"))
        .run();
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (_config, ()) = mj_core::config::Config::update(|config| {
        config.github.watch.enabled = true;
        config.jev.enabled = true;
        Ok(())
    })
    .unwrap();
    register_leased_relay_session();
    let mut session = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    session.subagents = Some(mj_core::subagent::SubagentPolicy::Native);
    crate::database::save_session(&session).unwrap();

    let relay_root = tempfile::tempdir().unwrap();
    let target = leased_relay_target(relay_root.path());
    let mut connection = None;
    let first = sync_actor_connection(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
    )
    .await;
    assert!(first.is_err(), "the first worker lost the open reply");
    assert!(
        connection.is_none(),
        "the failed connection must be abandoned"
    );
    assert!(
        relay_root
            .path()
            .join("drop-admission-open-reply-once")
            .exists()
    );

    sync_actor_connection(
        &crate::database::test_fixtures::worker_test_gate(),
        &target,
        &mut connection,
    )
    .await
    .expect("the next relay connection repairs the message-only gate");
    assert!(connection.is_some());
    let state: serde_json::Value = serde_json::from_slice(
        &std::fs::read(relay_root.path().join("subagent-admission.json")).unwrap(),
    )
    .unwrap();
    assert_eq!(state["open"], true, "{state}");
    assert_eq!(state["calls"], 2, "{state}");
}

#[cfg(unix)]
struct LeasedActor {
    commands: mpsc::Sender<ActorCommand>,
    releases: mpsc::UnboundedSender<ReturnedConnection>,
    retirement: watch::Sender<bool>,
    _views: watch::Receiver<ManagedSessionView>,
    _updates: SessionManagerUpdates,
    _relay_root: tempfile::TempDir,
    credential_wakes: Arc<crate::worker_client::CredentialWakes>,
}

/// Start an actor against a live relay and take its connection under lease.
#[cfg(unix)]
async fn lease_a_live_actor() -> (LeasedActor, u64, StandaloneSession) {
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let (commands_tx, commands_rx) = mpsc::channel(4);
    let (releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, updates_rx) = coalesced_update_channel();
    let credential_wakes = updates_tx.credential_wakes.clone();
    mj_core::runtime::spawn(run_session_actor(
        leased_relay_target(relay_root.path()),
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    let (reply, response) = oneshot::channel();
    commands_tx
        .send(ActorCommand::Lease {
            returns: releases_tx.clone(),
            admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
            reply,
            mode: LeaseMode::Normal,
        })
        .await
        .unwrap();
    let mut granted = response
        .await
        .expect("actor answered the lease request")
        .expect("actor leased its relay connection");
    let lease_id = granted.lease_id.take().unwrap();
    let connection = granted.connection.take().unwrap();
    (
        LeasedActor {
            commands: commands_tx,
            releases: releases_tx,
            retirement: retirement_tx,
            _views: view_rx,
            _updates: updates_rx,
            _relay_root: relay_root,
            credential_wakes,
        },
        lease_id,
        connection,
    )
}

#[cfg(unix)]
// Hard-won: post-create credential sync: a cancelled retirement lost a refused credential wake.
#[tokio::test]
async fn retiring_leased_actor_defers_job_and_wakes_after_retirement_is_cancelled() {
    const CHILD: &str = "MJ_TEST_RETIRED_LEASE_CREDENTIALS";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "retiring_leased_actor_defers_job_and_wakes_after_retirement_is_cancelled",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("retiring leased actor failed to wake credentials");
    let (actor, lease_id, connection) = lease_a_live_actor().await;
    actor.credential_wakes.take();
    let mut wakes = actor.credential_wakes.subscribe();
    wakes.borrow_and_update();
    actor.retirement.send_replace(true);
    let (job, result) = test_relay_job(true);
    actor
        .commands
        .send(ActorCommand::RelayJob { job })
        .await
        .unwrap();
    let error = result
        .await
        .expect("retiring actor answered the job")
        .unwrap_err();
    assert!(RelayJobDeferred::marks(&error));
    assert_eq!(error.to_string(), RELAY_JOB_TARGET_CHANGING);
    assert!(actor.credential_wakes.take().is_empty());
    actor.retirement.send_replace(false);
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();
    tokio::time::timeout(Duration::from_secs(5), wakes.changed())
        .await
        .unwrap()
        .unwrap();
    assert!(actor.credential_wakes.take().contains(LEASED_RELAY_SESSION));
    actor.retirement.send_replace(true);
}

#[cfg(unix)]
// Hard-won: post-create credential sync: a refreshed launch plan retired the relay actor.
#[tokio::test]
async fn manager_updates_recovery_plan_without_replacing_connected_actor() {
    const CHILD: &str = "MJ_TEST_REFRESH_RECOVERY_ACTOR";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "manager_updates_recovery_plan_without_replacing_connected_actor",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("updated recovery plan was not used");
    register_leased_relay_session();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let disabled = root.path().join("disabled");
    let probed = root.path().join("updated-plan-probed");
    let mut target = leased_relay_target(root.path());
    let script = format!(
        "if [ -f \"$DISABLED\" ]; then IFS= read -r _; exit 0; fi; \"$0\" --exact {CHILD_TEST} --nocapture | grep --line-buffered '^{{'"
    );
    target.spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    );
    target.spec.env.insert(
        LEASED_RELAY_ROOT.into(),
        root.path().to_string_lossy().into_owned(),
    );
    target
        .spec
        .env
        .insert("DISABLED".into(), disabled.to_string_lossy().into_owned());
    target.worker_recovery = Some(test_recovery_plan());
    let manager = spawn_session_manager().unwrap();
    manager.targets.send_replace(vec![target.clone()]);
    let handle = manager
        .control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .unwrap();
    let mut view = handle.view.clone();
    tokio::time::timeout(Duration::from_secs(10), view.wait_for(|v| v.connected))
        .await
        .unwrap()
        .unwrap();
    let recovery = target.worker_recovery.as_mut().unwrap();
    let mut probe = CommandSpec::new("sh", ["-c", "touch \"$PROBED\"; printf starting"]);
    probe
        .env
        .insert("PROBED".into(), probed.to_string_lossy().into_owned());
    recovery.liveness_probe = probe.into();
    recovery.launch_refresh = Some(WorkerLaunchRefreshPlan {
        expected_sha256: "new-digest".into(),
        installed_digest: CommandSpec::new("printf", ["old-digest"]),
        replace: CommandPlan {
            description: "updated launch".into(),
            commands: vec![],
        },
    });
    manager.targets.send_replace(vec![target]);
    let same = manager
        .control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .unwrap();
    assert!(handle.commands.same_channel(&same.commands));
    let (job, result) = test_relay_job(false);
    handle.run_on_connection(job).await;
    result
        .await
        .expect("job was answered")
        .expect("actor retained its connection");
    std::fs::write(&disabled, "").unwrap();
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let admission = gate
        .try_start(
            LEASED_RELAY_SESSION,
            crate::recovery_gate::BackgroundWork::DelegationDelivery,
        )
        .unwrap();
    let lease = handle.lease_connection(&admission).await.unwrap();
    drop(lease);
    drop(admission);
    tokio::time::timeout(Duration::from_secs(20), async {
        while !probed.exists() {
            tokio::time::sleep(Duration::from_millis(25)).await;
        }
    })
    .await
    .expect("the updated recovery probe did not run");
    assert!(handle.commands.same_channel(&same.commands));
    manager.shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn released_connection_can_be_leased_again_immediately() {
    if std::env::var_os(DEFERRED_SUBMIT_TEST_CHILD).is_none() {
        run_in_isolated_child(
            DEFERRED_SUBMIT_TEST_CHILD,
            "released_connection_can_be_leased_again_immediately",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("actor did not process the returned connection");
    let (actor, mut lease_id, mut connection) = lease_a_live_actor().await;
    let (reply, response) = oneshot::channel();
    actor
        .commands
        .try_send(ActorCommand::Lease {
            returns: actor.releases.clone(),
            admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
            reply,
            mode: LeaseMode::Normal,
        })
        .unwrap();
    assert!(
        response.await.unwrap().is_err(),
        "an active lease stays exclusive"
    );
    for _ in 0..32 {
        let (reply, response) = oneshot::channel();
        // No await between these sends: both channels are ready when the
        // current-thread runtime next polls the actor.
        actor
            .releases
            .send(ReturnedConnection {
                lease_id,
                connection: Some(Box::new(connection)),
            })
            .unwrap();
        actor
            .commands
            .try_send(ActorCommand::Lease {
                returns: actor.releases.clone(),
                admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
                reply,
                mode: LeaseMode::Normal,
            })
            .unwrap();
        let mut granted = response
            .await
            .unwrap()
            .expect("a returned lease must not reject the next lifecycle operation");
        lease_id = granted.lease_id.take().unwrap();
        connection = granted.connection.take().unwrap();
    }
    actor.retirement.send_replace(true);
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();
}

#[cfg(unix)]
// Hard-won: ec2-m8id16-b move stall: abandoned lease requests must not add relay syncs.
#[tokio::test]
async fn cancelled_lease_request_is_skipped_before_sync() {
    if std::env::var_os(DEFERRED_SUBMIT_TEST_CHILD).is_none() {
        run_in_isolated_child(
            DEFERRED_SUBMIT_TEST_CHILD,
            "cancelled_lease_request_is_skipped_before_sync",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("cancelled lease blocked the actor");
    let (actor, lease_id, connection) = lease_a_live_actor().await;
    let log = actor._relay_root.path().join(RELAY_REQUEST_LOG);
    let syncs = || {
        std::fs::read_to_string(&log)
            .unwrap()
            .lines()
            .filter(|line| *line == "attach")
            .count()
    };
    let before = syncs();
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();
    let (reply, response) = oneshot::channel();
    drop(response);
    actor
        .commands
        .try_send(ActorCommand::Lease {
            returns: actor.releases.clone(),
            admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
            reply,
            mode: LeaseMode::Normal,
        })
        .unwrap();
    let (reply, response) = oneshot::channel();
    actor
        .commands
        .try_send(ActorCommand::Sync { reply })
        .unwrap();
    response.await.unwrap().unwrap();
    assert_eq!(
        syncs(),
        before + 1,
        "only the explicit Sync may contact the worker"
    );
    // Also cancel after the actor has sent a successful grant but before the
    // receiver consumes it. The queued reply must return its own lease.
    let (reply, granted) = oneshot::channel();
    actor
        .commands
        .send(ActorCommand::Lease {
            returns: actor.releases.clone(),
            admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
            mode: LeaseMode::Normal,
            reply,
        })
        .await
        .unwrap();
    let (reply, synced) = oneshot::channel();
    actor
        .commands
        .send(ActorCommand::Sync { reply })
        .await
        .unwrap();
    assert!(
        synced.await.unwrap().is_err(),
        "the grant must be active before its receiver is dropped"
    );
    drop(granted);
    let (reply, synced) = oneshot::channel();
    actor
        .commands
        .send(ActorCommand::Sync { reply })
        .await
        .unwrap();
    tokio::time::timeout(Duration::from_secs(5), synced)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    actor.retirement.send_replace(true);
}

#[cfg(unix)]
#[tokio::test]
async fn full_leased_queue_refuses_excess_and_still_processes_release() {
    if std::env::var_os(DEFERRED_SUBMIT_TEST_CHILD).is_none() {
        run_in_isolated_child(
            DEFERRED_SUBMIT_TEST_CHILD,
            "full_leased_queue_refuses_excess_and_still_processes_release",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (actor, lease_id, connection) = lease_a_live_actor().await;
    let mut pending = Vec::new();
    for _ in 0..33 {
        let (reply, response) = oneshot::channel();
        actor
            .commands
            .send(ActorCommand::Submit {
                queued_at: Instant::now(),
                command_id: new_command_id("bounded-queue").unwrap(),
                command: RelayCommand::Cancel,
                reply,
            })
            .await
            .unwrap();
        pending.push(response);
    }
    let refused = tokio::time::timeout(Duration::from_secs(5), pending.pop().unwrap())
        .await
        .unwrap()
        .unwrap()
        .unwrap_err();
    assert!(!refused.unconfirmed);
    assert!(refused.message.contains("queue is full"));
    // Retirement and lease return still pass the saturated command queue.
    actor.retirement.send_replace(true);
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();
    for response in pending {
        let refused = tokio::time::timeout(Duration::from_secs(5), response)
            .await
            .unwrap()
            .unwrap()
            .unwrap_err();
        assert!(!refused.unconfirmed);
    }
}

#[cfg(unix)]
async fn submit_a_deferred_prompt(
    actor: &LeasedActor,
) -> oneshot::Receiver<std::result::Result<u64, SubmitFailure>> {
    let (reply, mut response) = oneshot::channel();
    actor
        .commands
        .send(ActorCommand::Submit {
            queued_at: Instant::now(),
            command_id: new_command_id("prompt").unwrap(),
            command: RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
            },
            reply,
        })
        .await
        .unwrap();
    assert!(
        tokio::time::timeout(Duration::from_millis(300), &mut response)
            .await
            .is_err(),
        "a leased actor must hold the prompt instead of answering it"
    );
    response
}

#[cfg(unix)]
#[tokio::test]
async fn prompt_submitted_during_lease_is_delivered_after_release() {
    if std::env::var_os(DEFERRED_SUBMIT_TEST_CHILD).is_none() {
        run_in_isolated_child(
            DEFERRED_SUBMIT_TEST_CHILD,
            "prompt_submitted_during_lease_is_delivered_after_release",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("prompt deferred during a lease was never delivered");

    let (actor, lease_id, connection) = lease_a_live_actor().await;
    let response = submit_a_deferred_prompt(&actor).await;

    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();

    let ordinal = response
        .await
        .expect("actor answered the deferred prompt")
        .expect("deferred prompt reached the relay");
    assert!(
        ordinal > 0,
        "relay accepted the prompt at ordinal {ordinal}"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn returned_lease_publishes_what_it_learned_while_it_held_the_connection() {
    if std::env::var_os(RETURNED_LEASE_VIEW_TEST_CHILD).is_none() {
        run_in_isolated_child(
            RETURNED_LEASE_VIEW_TEST_CHILD,
            "returned_lease_publishes_what_it_learned_while_it_held_the_connection",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("a returned lease never republished its session");

    let (actor, lease_id, mut connection) = lease_a_live_actor().await;
    let mut views = actor._views.clone();
    // The lease applies these events itself, so the actor's own next sync
    // has nothing left to catch up on.
    let ordinal = connection
        .submit(
            new_command_id("prompt").unwrap(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
            },
        )
        .await
        .unwrap();
    assert!(views.borrow_and_update().snapshot.is_none());

    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();

    views.changed().await.unwrap();
    let snapshot = views
        .borrow_and_update()
        .snapshot
        .clone()
        .expect("the returned connection republished its session");
    assert!(
        snapshot.materialized.applied_event_ordinal >= ordinal,
        "published frontier {} is behind the leased submission at {ordinal}",
        snapshot.materialized.applied_event_ordinal
    );
}

#[cfg(unix)]
fn relay_requests_logged(relay_root: &std::path::Path) -> usize {
    std::fs::read_to_string(relay_root.join(RELAY_REQUEST_LOG))
        .map(|log| log.lines().count())
        .unwrap_or(0)
}

/// T-5: a quiet session must not cost its worker a sync round trip every
/// 150 ms. Fifty idle sessions on remote hosts paid that over SSH all day.
/// Once work is in flight, the actor follows it at the fast cadence again.
#[cfg(unix)]
// Hard-won: 159fbf19: Quiet sessions must not issue four relay round trips every 150 milliseconds.
#[tokio::test]
async fn a_quiet_session_stops_polling_its_worker_until_work_is_in_flight() {
    if std::env::var_os(SYNC_CADENCE_TEST_CHILD).is_none() {
        run_in_isolated_child(
            SYNC_CADENCE_TEST_CHILD,
            "a_quiet_session_stops_polling_its_worker_until_work_is_in_flight",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("the sync cadence test stalled");
    register_leased_relay_session();
    let relay_root = tempfile::tempdir().unwrap();
    let (commands, commands_rx) = mpsc::channel(4);
    let (_releases, releases_rx) = mpsc::unbounded_channel();
    let (_retirement, retirement_rx) = watch::channel(false);
    let (view_tx, mut views) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates) = coalesced_update_channel();
    let mut target = leased_relay_target(relay_root.path());
    target
        .spec
        .env
        .insert(RELAY_SESSION_CONFIGURED.to_owned(), "1".to_owned());
    mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));
    views
        .wait_for(|view| view.connected && view.snapshot.is_some())
        .await
        .unwrap();
    let quiet = views
        .borrow()
        .snapshot
        .as_ref()
        .unwrap()
        .operational
        .quiet();
    assert!(
        !quiet.work_in_flight(),
        "the fixture relay must start quiet: {}",
        quiet.reason()
    );

    // The delegation connection reads the queue and acknowledges that read
    // as it connects; count what the quiet session costs after that.
    tokio::time::sleep(Duration::from_secs(1)).await;
    let before = relay_requests_logged(relay_root.path());
    tokio::time::sleep(Duration::from_secs(3)).await;
    let idle = relay_requests_logged(relay_root.path()) - before;
    assert!(
        idle <= 6,
        "a quiet session made {idle} relay requests in 3 s; it should make at most one sync"
    );

    let (reply, response) = oneshot::channel();
    commands
        .send(ActorCommand::Submit {
            queued_at: Instant::now(),
            command_id: new_command_id("prompt").unwrap(),
            command: RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("hello"))],
            },
            reply,
        })
        .await
        .unwrap();
    response
        .await
        .unwrap()
        .expect("the relay accepted the prompt");
    // The submit answers before it catches the projection up.
    tokio::time::timeout(
        Duration::from_secs(5),
        views.wait_for(|view| {
            view.snapshot
                .as_ref()
                .is_some_and(|snapshot| snapshot.operational.has_work_in_flight())
        }),
    )
    .await
    .expect("an accepted prompt with no harness to run it is work in flight")
    .unwrap();
    let before = relay_requests_logged(relay_root.path());
    // Measure over three intervals' worth of a loaded runner: one late tick
    // must not look like the cadence stayed slow.
    tokio::time::sleep(Duration::from_secs(3)).await;
    let working = relay_requests_logged(relay_root.path()) - before;
    assert!(
        working >= 30,
        "a session with work in flight made only {working} relay requests in 3 s"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn retirement_rejects_prompts_deferred_during_lease() {
    if std::env::var_os(RETIRED_SUBMIT_TEST_CHILD).is_none() {
        run_in_isolated_child(
            RETIRED_SUBMIT_TEST_CHILD,
            "retirement_rejects_prompts_deferred_during_lease",
        );
        return;
    }
    // Alone in this child process, so it installs the one writer.
    let _writer = crate::database::install_isolated_test_writer();
    fail_if_the_actor_stalls("prompt deferred during a lease was never answered");

    let (actor, lease_id, connection) = lease_a_live_actor().await;
    let response = submit_a_deferred_prompt(&actor).await;

    actor.retirement.send(true).unwrap();
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();

    let error = response
        .await
        .expect("actor answered the deferred prompt")
        .expect_err("a retiring actor must not deliver the prompt");
    assert!(
        error.message.contains("session target is changing"),
        "unexpected rejection: {error:?}"
    );
}

// Hard-won: 111f6dcd: A projection-integrity failure must not be mistaken for an unreachable relay.
#[test]
fn projection_integrity_failure_is_detected_only_for_integrity_errors() {
    let integrity = anyhow::Error::from(ProjectionIntegrityError(
        "transcript item \"tool:call-1\" changed immutable identity fields".into(),
    ))
    .context("apply projection event");
    assert!(projection_integrity_failure(&integrity));

    let concurrent = anyhow::Error::from(ProjectionAdvancedError {
        required: RelayCursor {
            ordinal: 7,
            digest: "a".repeat(64),
        },
    });
    assert!(!projection_integrity_failure(&concurrent));

    let unreachable = anyhow::anyhow!("connection refused").context("connect relay proxy");
    assert!(!projection_integrity_failure(&unreachable));
}

#[test]
fn dashboard_updates_keep_only_the_latest_view_per_session() {
    let (sender, mut receiver) = coalesced_update_channel();
    for revision in 0..1_000 {
        sender.send(SessionManagerUpdate {
            raw_observation: (revision == 0).then(|| {
                mj_core::relay::RelaySnapshot::new("session-1".into())
                    .operational_state()
                    .into()
            }),
            session_id: "session-1".into(),
            view: ManagedSessionView {
                attention: Default::default(),
                error: Some(ViewError::Unreachable(format!("revision-{revision}"))),
                ..ManagedSessionView::default()
            },
        });
    }
    sender.send(SessionManagerUpdate {
        raw_observation: None,
        session_id: "session-2".into(),
        view: ManagedSessionView {
            attention: Default::default(),
            error: Some(ViewError::Unreachable("other".into())),
            ..ManagedSessionView::default()
        },
    });

    assert_eq!(
        sender
            .mailbox
            .lock()
            .expect("session update coalescer poisoned")
            .pending
            .len(),
        2
    );
    let updates = [receiver.try_recv().unwrap(), receiver.try_recv().unwrap()]
        .into_iter()
        .map(|update| {
            assert_eq!(
                update.raw_observation.is_some(),
                update.session_id == "session-1",
                "coalescing must retain a pending raw observation"
            );
            (update.session_id, update.view.error.unwrap())
        })
        .collect::<BTreeMap<_, _>>();
    assert_eq!(updates["session-1"].detail(), "revision-999");
    assert_eq!(updates["session-2"].detail(), "other");
    assert!(receiver.try_recv().is_err());
}

// Hard-won: 130c551f: A hot low-ID session must not overtake sessions already waiting in the dashboard queue.
#[tokio::test]
async fn dashboard_updates_deliver_sessions_in_first_pending_order_with_the_latest_view() {
    let (sender, mut receiver) = coalesced_update_channel();
    for (session_id, ordinal) in [
        ("z-first", 1),
        ("a-second", 2),
        ("z-first", 3),
        ("m-third", 4),
    ] {
        sender.send(SessionManagerUpdate {
            raw_observation: None,
            session_id: session_id.into(),
            view: view_at_ordinal(ordinal),
        });
    }
    // All publications share one wake notification, and pending views must
    // still drain after the last sender closes.
    drop(sender);
    for (session_id, ordinal) in [("z-first", 3), ("a-second", 2), ("m-third", 4)] {
        let update = receiver.recv().await.unwrap();
        assert_eq!(update.session_id, session_id);
        assert_eq!(update.view, view_at_ordinal(ordinal));
    }
    assert!(receiver.recv().await.is_none());
}

// Hard-won: 130c551f: A hot producer must not starve other sessions by republishing before their turn.
#[test]
fn dashboard_updates_deliver_waiting_sessions_before_a_republishing_hot_session() {
    let (sender, mut receiver) = coalesced_update_channel();
    for session_id in ["a-hot", "z-waiting", "m-waiting"] {
        sender.send(SessionManagerUpdate {
            raw_observation: None,
            session_id: session_id.into(),
            view: view_at_ordinal(1),
        });
    }
    assert_eq!(receiver.try_recv().unwrap().session_id, "a-hot");
    for expected in ["z-waiting", "m-waiting"] {
        for ordinal in 2..200 {
            sender.send(SessionManagerUpdate {
                raw_observation: None,
                session_id: "a-hot".into(),
                view: view_at_ordinal(ordinal),
            });
        }
        assert_eq!(receiver.try_recv().unwrap().session_id, expected);
    }
    drop(sender);
    let hot = receiver.try_recv().unwrap();
    assert_eq!(hot.session_id, "a-hot");
    assert_eq!(hot.view, view_at_ordinal(199));
    assert!(matches!(
        receiver.try_recv(),
        Err(mpsc::error::TryRecvError::Empty)
    ));
    assert!(matches!(
        receiver.try_recv(),
        Err(mpsc::error::TryRecvError::Disconnected)
    ));
}

// Hard-won: 130c551f: Replacing a queued actor must not let its new snapshot jump ahead of waiting sessions.
#[test]
fn dashboard_updates_put_a_replacement_actor_after_sessions_already_waiting() {
    let (sender, mut receiver) = coalesced_update_channel();
    let old = sender.for_actor("a-replaced");
    old.send(SessionManagerUpdate {
        raw_observation: None,
        session_id: "a-replaced".into(),
        view: view_at_ordinal(1),
    });
    for session_id in ["z-waiting", "m-waiting"] {
        sender.send(SessionManagerUpdate {
            raw_observation: None,
            session_id: session_id.into(),
            view: view_at_ordinal(2),
        });
    }
    let current = sender.for_actor("a-replaced");
    current.send(SessionManagerUpdate {
        raw_observation: None,
        session_id: "a-replaced".into(),
        view: view_at_ordinal(3),
    });
    old.send(SessionManagerUpdate {
        raw_observation: None,
        session_id: "a-replaced".into(),
        view: view_at_ordinal(4),
    });
    drop(old);
    drop(current);
    drop(sender);
    for (session_id, ordinal) in [("z-waiting", 2), ("m-waiting", 2), ("a-replaced", 3)] {
        let update = receiver.try_recv().unwrap();
        assert_eq!(update.session_id, session_id);
        assert_eq!(update.view, view_at_ordinal(ordinal));
    }
    assert!(receiver.try_recv().is_err());
}

/// A relay actor for a session that has ended must stop, not keep reconnecting
/// to a socket that will never exist again. Without this the daemon logs a
/// failure for a dead worker every backoff period for as long as it runs,
/// which is what #1078 reported alongside #1065.
#[cfg(unix)]
// Hard-won: #1078: An ended session must stop retrying its dead worker and logging every backoff.
#[tokio::test]
async fn a_terminal_session_retires_its_relay_actor() {
    const TERMINAL_ACTOR_CHILD: &str = "MJ_TEST_TERMINAL_ACTOR_CHILD";
    if std::env::var_os(TERMINAL_ACTOR_CHILD).is_none() {
        run_in_isolated_child(
            TERMINAL_ACTOR_CHILD,
            "a_terminal_session_retires_its_relay_actor",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_state().unwrap().sessions[LEASED_RELAY_SESSION].clone();
    record.state = mj_core::state::SessionState::Error;
    record.last_error = Some("sub-agent startup failed: the worker process is gone".into());
    crate::database::save_session(&record).unwrap();

    let target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.to_owned(),
        // A worker that is never coming back: every connection attempt fails.
        spec: CommandSpec::new("sh", ["-c", "exit 1"]).purpose("unreachable test relay worker"),
        worker_recovery: None,
        project_memory: None,
    };
    let (_commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    tokio::time::timeout(Duration::from_secs(30), actor)
        .await
        .expect("the actor of a terminal session must stop reconnecting")
        .expect("the actor must not panic");

    let view = view_rx.borrow().clone();
    let reported = format!("{:?}", view.error);
    assert!(
        reported.contains("ended as Error") && reported.contains("the worker process is gone"),
        "the last view must say why the session ended: {reported}"
    );
}

/// The controller discards the record of a session whose managed target is
/// gone. Its relay actor must read the missing record as the end of the
/// session, not as an unanswered question, or it reconnects forever to a
/// socket that no longer exists.
#[cfg(unix)]
#[tokio::test]
async fn a_discarded_session_retires_its_relay_actor() {
    const DISCARDED_ACTOR_CHILD: &str = "MJ_TEST_DISCARDED_ACTOR_CHILD";
    if std::env::var_os(DISCARDED_ACTOR_CHILD).is_none() {
        run_in_isolated_child(
            DISCARDED_ACTOR_CHILD,
            "a_discarded_session_retires_its_relay_actor",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    crate::database::delete_session(LEASED_RELAY_SESSION).unwrap();
    assert!(
        !crate::database::load_state()
            .unwrap()
            .sessions
            .contains_key(LEASED_RELAY_SESSION),
        "the test needs a session the store no longer holds"
    );

    let target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.to_owned(),
        // A worker that is never coming back: every connection attempt fails.
        spec: CommandSpec::new("sh", ["-c", "exit 1"]).purpose("unreachable test relay worker"),
        worker_recovery: None,
        project_memory: None,
    };
    let (_commands_tx, commands_rx) = mpsc::channel(4);
    let (_releases_tx, releases_rx) = mpsc::unbounded_channel();
    let (_retirement_tx, retirement_rx) = watch::channel(false);
    let (view_tx, _view_rx) = watch::channel(ManagedSessionView::default());
    let (updates_tx, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates_tx,
    ));

    tokio::time::timeout(Duration::from_secs(30), actor)
        .await
        .expect("the actor of a discarded session must stop reconnecting")
        .expect("the actor must not panic");
}

#[tokio::test]
async fn delegation_bypasses_an_unconsumed_dashboard_and_observes_request_only_changes() {
    let (feed, mut observations) = delegation_channel();
    let (mut updates, _unconsumed_dashboard) = coalesced_update_channel();
    updates.observer = Some(feed.register("parent"));
    let mut view = view_at_ordinal(1);
    let (watch, _) = watch::channel(ManagedSessionView::default());
    publish_view("parent", view.clone(), &watch, &updates);
    assert!(
        observations
            .recv()
            .await
            .unwrap()
            .1
            .unwrap()
            .requests
            .is_empty()
    );
    view.snapshot.as_mut().unwrap().subagent_requests.push(
        mj_core::subagent::SubagentToolRequest {
            originating_command_id: None,
            request_id: "spawn".into(),
            created_at_ms: 1,
            action: mj_core::subagent::SubagentToolAction::ListAgents,
        },
    );
    publish_view("parent", view, &watch, &updates);
    let (_, observation) = tokio::time::timeout(Duration::from_secs(1), observations.recv())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(observation.unwrap().requests[0].request_id, "spawn");
}

#[tokio::test]
async fn delegation_coalesces_fairly_and_ignores_replaced_actor_publications() {
    let (feed, mut observations) = delegation_channel();
    let early = feed.register("a");
    let old = feed.register("z");
    early.publish(&view_at_ordinal(1));
    old.publish(&view_at_ordinal(1));
    assert_eq!(observations.recv().await.unwrap().0, "a");
    for n in 2..200 {
        let mut view = view_at_ordinal(n);
        view.snapshot.as_mut().unwrap().subagent_requests.push(
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: n.to_string(),
                created_at_ms: 1,
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        );
        early.publish(&view);
    }
    assert_eq!(observations.recv().await.unwrap().0, "z");
    assert_eq!(
        observations.recv().await.unwrap().1.unwrap().requests[0].request_id,
        "199"
    );
    let replacement = feed.register("z");
    let mut view = view_at_ordinal(2);
    view.snapshot.as_mut().unwrap().subagent_requests.push(
        mj_core::subagent::SubagentToolRequest {
            originating_command_id: None,
            request_id: "new-actor".into(),
            created_at_ms: 1,
            action: mj_core::subagent::SubagentToolAction::ListAgents,
        },
    );
    replacement.publish(&view);
    old.publish(&view_at_ordinal(3));
    drop(old);
    assert_eq!(
        observations.recv().await.unwrap().1.unwrap().requests[0].request_id,
        "new-actor"
    );
    drop(replacement);
    assert!(observations.recv().await.unwrap().1.is_none());
}

#[test]
fn replaced_actors_cannot_publish_or_leave_a_queued_observation() {
    let (sender, mut receiver) = coalesced_update_channel();
    let old = sender.for_actor("session-1");
    let update = |detail: &str| SessionManagerUpdate {
        raw_observation: None,
        session_id: "session-1".into(),
        view: ManagedSessionView {
            attention: Default::default(),
            error: Some(ViewError::Unreachable(detail.into())),
            ..Default::default()
        },
    };
    old.send(update("queued old view"));
    let current = sender.for_actor("session-1");
    assert!(receiver.try_recv().is_err());
    old.send(update("late old view"));
    assert!(receiver.try_recv().is_err());
    drop(old);
    current.send(update("current view"));
    assert_eq!(
        receiver.try_recv().unwrap().view.error.unwrap().detail(),
        "current view"
    );
    // A final observation survives normal actor completion until consumed.
    current.send(update("completed view"));
    drop(current);
    assert_eq!(
        receiver.try_recv().unwrap().view.error.unwrap().detail(),
        "completed view"
    );
}

#[tokio::test]
async fn replacing_a_delegation_actor_revokes_its_queued_observation() {
    let (feed, mut receiver) = delegation_channel();
    let old = feed.register("parent");
    old.publish(&view_at_ordinal(1));
    let current = feed.register("parent");
    let (id, observation) = receiver.recv().await.unwrap();
    assert_eq!(id, "parent");
    assert!(observation.is_none());
    old.publish(&view_at_ordinal(2));
    current.publish(&view_at_ordinal(3));
    assert!(receiver.recv().await.unwrap().1.is_some());
}

#[cfg(unix)]
#[test]
fn durable_worker_restart_never_kills_a_live_replacement_and_fences_old_completion() {
    const CHILD: &str = "MJ_DURABLE_RESTART_TEST_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "durable_worker_restart_never_kills_a_live_replacement_and_fences_old_completion",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_state().unwrap().sessions[LEASED_RELAY_SESSION].clone();
    record.target = Some(Box::new(recovery_source_target()));
    record.state = mj_core::state::SessionState::Running;
    record.native_session_id = Some("prior-native".into());
    crate::database::save_session(&record).unwrap();
    let plan = WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("probe", std::iter::empty::<&str>()).into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "restart".into(),
            commands: vec![CommandSpec::new("restart", std::iter::empty::<&str>())],
        }
        .into(),
    };
    struct ProbeExecutor {
        live: bool,
        commands: Mutex<Vec<String>>,
    }
    impl CommandExecutor for ProbeExecutor {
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

        fn execute(&self, command: &CommandSpec) -> Result<crate::targets::CommandOutput> {
            self.commands.lock().unwrap().push(command.program.clone());
            Ok(crate::targets::CommandOutput {
                status: 0,
                stdout: if self.live {
                    b"alive\n".to_vec()
                } else {
                    b"dead\n".to_vec()
                },
                stderr: Vec::new(),
            })
        }
    }
    let intent = crate::database::WorkerRestartIntent {
        operation_id: "replacement".into(),
        target: recovery_source_target(),
        desired_build: "new-build".into(),
    };
    crate::database::test_fixtures::worker_test_run_blocking(
        &record.id,
        "test intent",
        &crate::targets::ProcessExecutor,
        || crate::database::begin_worker_restart(&record.id, &intent),
    )
    .unwrap();
    for phase in [
        None,
        Some(crate::database::WorkerRestartPhase::Swapping),
        Some(crate::database::WorkerRestartPhase::AwaitingReadiness),
    ] {
        if let Some(phase) = phase {
            crate::database::test_fixtures::worker_test_run_blocking(
                &record.id,
                "test intent",
                &crate::targets::ProcessExecutor,
                || crate::database::advance_worker_restart(&record.id, &intent.operation_id, phase),
            )
            .unwrap();
        }
        let executor = ProbeExecutor {
            live: true,
            commands: Mutex::new(Vec::new()),
        };
        assert_eq!(
            recover_worker_controlled(plan.clone(), true, Some(&record.id), &executor).unwrap(),
            WorkerRecoveryOutcome::Starting
        );
        assert_eq!(*executor.commands.lock().unwrap(), vec!["probe"]);
    }
    // An old attempt cannot erase a newer replacement's ownership.
    crate::database::test_fixtures::worker_test_run_blocking(
        &record.id,
        "test intent",
        &crate::targets::ProcessExecutor,
        || crate::database::finish_worker_restart(&record.id, "previous-attempt"),
    )
    .unwrap();
    assert_eq!(
        crate::database::load_worker_restart(&record.id).unwrap(),
        Some(intent.clone())
    );
    let executor = ProbeExecutor {
        live: false,
        commands: Mutex::new(Vec::new()),
    };
    assert_eq!(
        recover_worker_controlled(plan, true, Some(&record.id), &executor).unwrap(),
        WorkerRecoveryOutcome::RestartedDead
    );
    assert_eq!(*executor.commands.lock().unwrap(), vec!["probe", "restart"]);
    let mut stale = intent.clone();
    stale.target = mj_core::state::TargetLocator::LocalBare {
        worker_root: PathBuf::from("/another-worker"),
    };
    assert!(
        crate::database::test_fixtures::worker_test_run_blocking(
            &record.id,
            "test intent",
            &crate::targets::ProcessExecutor,
            || { crate::database::begin_worker_restart(&record.id, &stale) }
        )
        .is_err()
    );
    crate::database::test_fixtures::worker_test_run_blocking(
        &record.id,
        "test intent",
        &crate::targets::ProcessExecutor,
        || crate::database::finish_worker_restart(&record.id, &intent.operation_id),
    )
    .unwrap();
    let replacement = crate::database::load_worker_restart(&record.id)
        .unwrap()
        .unwrap();
    assert_ne!(replacement.operation_id, intent.operation_id);
    assert_eq!(
        crate::database::worker_restart_phase(&record.id).unwrap(),
        Some(crate::database::WorkerRestartPhase::AwaitingReadiness)
    );
    // Conditional claim cannot overwrite this boot, even on the same target.
    assert!(
        crate::database::test_fixtures::worker_test_run_blocking(
            &record.id,
            "test intent",
            &crate::targets::ProcessExecutor,
            || { crate::database::begin_worker_restart(&record.id, &intent) }
        )
        .is_err()
    );
    assert_eq!(
        crate::database::load_worker_restart(&record.id).unwrap(),
        Some(replacement)
    );
    // A first hello without native readiness cannot complete the handoff.
    let mut snapshot = view_at_ordinal(0).snapshot.unwrap();
    let observer = crate::database::test_fixtures::worker_test_observation(&record.id)
        .unwrap()
        .unwrap();
    crate::worker_lifecycle::observe_worker_restart_outcome(
        &observer,
        &record.target.clone().unwrap(),
        &snapshot,
    )
    .unwrap();
    assert!(
        crate::database::load_worker_restart(&record.id)
            .unwrap()
            .is_some()
    );
    drop(observer);
    snapshot.operational.checkpoint_only = true;
    let checkpoint_owner =
        crate::database::test_fixtures::worker_test_permit(&record.id, "checkpoint")
            .unwrap()
            .unwrap();
    // Even a nested observation cannot acquire an active owner's swap.
    checkpoint_owner.scope_blocking(|| {
        assert!(
            crate::database::test_fixtures::worker_test_observation(&record.id)
                .unwrap()
                .is_none()
        )
    });
    assert!(
        crate::database::load_worker_restart(&record.id)
            .unwrap()
            .is_some()
    );
    drop(checkpoint_owner);
    let observer = crate::database::test_fixtures::worker_test_observation(&record.id)
        .unwrap()
        .unwrap();
    snapshot.operational.native_session_id = Some("replacement-native".into());
    snapshot.operational.replaced_unused_native_session_id = Some("unrelated-native".into());
    crate::worker_lifecycle::observe_worker_restart_outcome(
        &observer,
        &record.target.clone().unwrap(),
        &snapshot,
    )
    .unwrap();
    assert!(
        crate::database::load_worker_restart(&record.id)
            .unwrap()
            .is_none()
    );
    assert_eq!(
        crate::database::load_session_record(&record.id)
            .unwrap()
            .unwrap()
            .native_session_id
            .as_deref(),
        Some("replacement-native")
    );
}

// Hard-won: #1767: reconnect rejected the journal's newer conversation after a context clear.
#[cfg(unix)]
#[tokio::test]
async fn reconnect_finishes_restart_with_journal_identity_after_context_change() {
    const CHILD: &str = "MJ_RESTART_IDENTITY_RECONNECT_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "reconnect_finishes_restart_with_journal_identity_after_context_change",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));
    record.native_session_id = Some("old-native".into());
    crate::database::save_session(&record).unwrap();
    let directory = tempfile::tempdir().unwrap();
    std::fs::write(directory.path().join("report-acp-ready"), b"").unwrap();
    mj_worker::stand_in_relay::seed_context_clear(directory.path(), "old-native", "new-native");
    let intent = crate::database::WorkerRestartIntent {
        operation_id: "replacement".into(),
        target: recovery_source_target(),
        desired_build: String::new(),
    };
    crate::database::test_fixtures::worker_test_run_blocking(
        &record.id,
        "test intent",
        &crate::targets::ProcessExecutor,
        || {
            crate::database::begin_worker_restart(&record.id, &intent)?;
            crate::database::advance_worker_restart(
                &record.id,
                &intent.operation_id,
                crate::database::WorkerRestartPhase::Swapping,
            )?;
            crate::database::advance_worker_restart(
                &record.id,
                &intent.operation_id,
                crate::database::WorkerRestartPhase::AwaitingReadiness,
            )
        },
    )
    .unwrap();
    let mut target = leased_relay_target(directory.path());
    target.worker_recovery = Some(WorkerRecoveryPlan {
        source_target: recovery_source_target(),
        target: None,
        workspace: None,
        exit_record: None,
        liveness_probe: CommandSpec::new("printf", ["alive\n"]).into(),
        binary_refresh: None,
        launch_refresh: None,
        restart: CommandPlan {
            description: "unexpected restart".into(),
            commands: vec![CommandSpec::new("false", std::iter::empty::<&str>())],
        }
        .into(),
    });
    let SessionManagerChannels {
        targets,
        control,
        shutdown,
        ..
    } = spawn_session_manager().unwrap();
    targets.send_replace(vec![target]);
    let session = control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(5))
        .await
        .unwrap();
    tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            if session.view().connected
                && crate::database::load_worker_restart(&record.id)
                    .unwrap()
                    .is_none()
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .unwrap_or_else(|error| {
        panic!(
            "{error}: view={:?}; intent={:?}",
            session.view(),
            crate::database::load_worker_restart(&record.id)
        )
    });
    assert_eq!(
        crate::database::load_session_record(&record.id)
            .unwrap()
            .unwrap()
            .native_session_id
            .as_deref(),
        Some("new-native")
    );
    shutdown.shutdown().await.unwrap();
}

/// #1186: a park can hand back its lease after stopping the worker, before
/// the actor learns the target is gone. A deferred submit that then cannot
/// even connect was never sent, so it must reach `send_message` as a definite
/// refusal it can retry, not as a delivery that may have happened.
// Hard-won: #1186: A command that never connected to the parked worker must be retryable as definitely unsent.
#[test]
fn a_submit_that_never_reached_the_worker_is_a_definite_failure() {
    let never_sent = anyhow::anyhow!("connect worker socket: No such file or directory")
        .context(super::actor::NotSent);
    assert!(!super::actor::submit_failure(&never_sent).unconfirmed);
    let lost_reply = anyhow::anyhow!("relay connection closed while awaiting a reply");
    assert!(super::actor::submit_failure(&lost_reply).unconfirmed);
}

#[cfg(unix)]
#[tokio::test]
async fn actor_publishes_worker_cpu_and_removes_it_on_retirement() {
    const CHILD: &str = "MJ_TEST_CPU_ACTOR_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "actor_publishes_worker_cpu_and_removes_it_on_retirement",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let usage = mj_core::cpu_usage::SessionCpuUsage {
        scope: Default::default(),
        recent_permille: 230,
        hourly_permille: 100,
        hourly_covered_secs: 20,
        online_cpus: 4,
    };
    std::fs::write(
        root.path().join("cpu-usage.json"),
        serde_json::to_vec(&usage).unwrap(),
    )
    .unwrap();
    let manager = spawn_session_manager().unwrap();
    manager
        .targets
        .send_replace(vec![leased_relay_target(root.path())]);
    tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            if manager
                .session_cpu
                .borrow()
                .contains_key(LEASED_RELAY_SESSION)
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap();
    assert_eq!(
        manager.session_cpu.borrow().get(LEASED_RELAY_SESSION),
        Some(&mj_client::runtime_feed::SessionCpuView::Measured { usage })
    );
    manager.targets.send_replace(Vec::new());
    tokio::time::timeout(Duration::from_secs(5), async {
        loop {
            if manager.session_cpu.borrow().is_empty() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap();
    manager.shutdown.shutdown().await.unwrap();
}

#[test]
fn retired_cpu_producers_cannot_erase_or_overwrite_their_replacement() {
    let (updates, _receiver) = coalesced_update_channel();
    let old = updates.for_actor("session");
    old.publish_cpu(
        "session",
        Some(mj_client::runtime_feed::SessionCpuView::Unavailable {
            reason: "old".into(),
        }),
    );
    let current = updates.for_actor("session");
    let expected = mj_client::runtime_feed::SessionCpuView::Unavailable {
        reason: "current".into(),
    };
    current.publish_cpu("session", Some(expected.clone()));
    old.publish_cpu("session", None);
    drop(old);
    assert_eq!(updates.cpu.borrow().get("session"), Some(&expected));
    drop(current);
    assert!(updates.cpu.borrow().is_empty());
}

#[cfg(unix)]
// Hard-won: 94d7 container removal: relay hello retried ~10/s with no backoff after its container vanished
#[tokio::test]
async fn suppressed_recovery_preserves_hello_backoff() {
    const CHILD: &str = "MJ_TEST_SUPPRESSED_HELLO_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "suppressed_recovery_preserves_hello_backoff");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    // The durable target differs from this actor's stale recovery plan.
    let root = tempfile::tempdir().unwrap();
    let attempts = root.path().join("attempts");
    let probed = root.path().join("probed");
    let mut probe = CommandSpec::new("sh", ["-c", "touch \"$PROBED\"; printf starting"])
        .purpose("record recovery probe");
    probe
        .env
        .insert("PROBED".into(), probed.to_string_lossy().into_owned());
    let mut spec = CommandSpec::new("sh", ["-c", "echo attempt >> \"$ATTEMPTS\"; exit 1"])
        .purpose("failed relay hello");
    spec.env
        .insert("ATTEMPTS".into(), attempts.to_string_lossy().into_owned());
    let target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.into(),
        spec,
        worker_recovery: Some(WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: None,
            workspace: None,
            exit_record: None,
            liveness_probe: probe.into(),
            binary_refresh: None,
            launch_refresh: None,
            restart: CommandPlan {
                description: "unused restart".into(),
                commands: vec![],
            }
            .into(),
        }),
        project_memory: None,
    };
    let (_commands, commands_rx) = mpsc::channel(4);
    let (_releases, releases_rx) = mpsc::unbounded_channel();
    let (retirement, retirement_rx) = watch::channel(false);
    let (view, mut views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view,
        updates,
    ));
    tokio::time::timeout(Duration::from_secs(10), async {
        loop {
            views.changed().await.unwrap();
            if views.borrow_and_update().error.is_some() {
                break;
            }
        }
    })
    .await
    .unwrap();
    // Recovery suppression must retain the actor and its two-second delay.
    tokio::time::sleep(Duration::from_millis(500)).await;
    assert!(
        !actor.is_finished(),
        "suppression must not respawn a fresh reconnect owner"
    );
    assert_eq!(
        std::fs::read_to_string(&attempts).unwrap().lines().count(),
        2
    );
    // Once eligible, recovery must not wait out a cooldown for a probe
    // that suppression never performed.
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));
    crate::database::save_session(&record).unwrap();
    tokio::time::timeout(Duration::from_secs(10), async {
        while !probed.exists() {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .expect("suppression must not consume the recovery cooldown");
    assert_eq!(
        std::fs::read_to_string(&attempts).unwrap().lines().count(),
        3
    );
    retirement.send(true).unwrap();
    actor.await.unwrap();
}

#[cfg(unix)]
// Hard-won: 07d2 handoff: a recent unrelated record write armed the readiness timer and a fresh daemon failed a live session
#[tokio::test]
async fn a_fresh_actor_cannot_fail_a_worker_before_its_first_sync() {
    const CHILD: &str = "MJ_TEST_UNSYNCED_READINESS_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "a_fresh_actor_cannot_fail_a_worker_before_its_first_sync",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.updated_at = chrono::Utc::now().to_rfc3339();
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let (commands, commands_rx) = mpsc::channel(4);
    let (_releases, releases_rx) = mpsc::unbounded_channel();
    let (retirement, retirement_rx) = watch::channel(false);
    let (view_tx, _views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let mut target = leased_relay_target(root.path());
    // A live worker whose first exchange is still in flight across handoff.
    // No protocol bytes arrive until the actor is retired.
    let started = root.path().join("started");
    target.spec = CommandSpec::new("sh", ["-c", "touch \"$STARTED\"; exec sleep 1000"]);
    target
        .spec
        .env
        .insert("STARTED".into(), started.to_string_lossy().into_owned());
    let actor = mj_core::runtime::spawn(run_session_actor(
        target,
        commands_rx,
        releases_rx,
        retirement_rx,
        view_tx,
        updates,
    ));
    tokio::time::timeout(Duration::from_secs(10), async {
        while !started.exists() {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .expect("the live worker must be waiting on its first sync");
    tokio::time::pause();
    tokio::time::advance(mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT * 2).await;
    tokio::time::resume();
    assert_eq!(
        crate::database::load_session_record(LEASED_RELAY_SESSION)
            .unwrap()
            .unwrap()
            .state,
        mj_core::state::SessionState::Running
    );
    retirement.send(true).unwrap();
    drop(commands);
    actor.await.unwrap();
}

/// The owner must drain delivery before giving a person's Move the relay.
#[cfg(unix)]
#[tokio::test]
async fn foreground_move_preempts_delegation_delivery_and_obtains_its_relay_lease() {
    if std::env::var_os(DEFERRED_SUBMIT_TEST_CHILD).is_none() {
        run_in_isolated_child(
            DEFERRED_SUBMIT_TEST_CHILD,
            "foreground_move_preempts_delegation_delivery_and_obtains_its_relay_lease",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let channels = spawn_session_manager().unwrap();
    channels
        .targets
        .send(vec![leased_relay_target(root.path())])
        .unwrap();
    let handle = channels
        .control
        .wait_for_session(LEASED_RELAY_SESSION, Duration::from_secs(10))
        .await
        .unwrap();
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let delivery = gate
        .try_start(
            LEASED_RELAY_SESSION,
            crate::recovery_gate::BackgroundWork::DelegationDelivery,
        )
        .unwrap();
    let lease = handle.lease_connection(&delivery).await.unwrap();
    let cancelled = std::sync::atomic::AtomicBool::new(false);
    let mut moving = Box::pin(gate.enter_foreground(
        LEASED_RELAY_SESSION,
        "Move",
        crate::recovery_gate::LifecycleOrigin::Person,
        &cancelled,
        &crate::targets::ProcessExecutor,
    ));
    assert!(futures::poll!(&mut moving).is_pending());
    assert!(delivery.load(std::sync::atomic::Ordering::Acquire));
    drop(delivery);
    assert!(
        futures::poll!(&mut moving).is_pending(),
        "admission must survive until the actor applies the return"
    );
    lease.release();
    let moving = tokio::time::timeout(Duration::from_secs(5), moving)
        .await
        .unwrap()
        .unwrap();
    let moved = handle
        .lease_connection(&moving)
        .await
        .expect("Move must never meet a duplicate actor lease");
    moved.release();
    drop(moving);
    channels.shutdown.shutdown().await.unwrap();
}

#[cfg(unix)]
// Hard-won: 583e6ea48: delegation replication redialed workers deliberately stopped under a lifecycle lease.
#[tokio::test]
async fn lifecycle_lease_stops_delegation_dials_until_control_returns() {
    const CHILD: &str = "MJ_TEST_LEASE_STOPS_DELEGATION";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "lifecycle_lease_stops_delegation_dials_until_control_returns",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let (actor, lease_id, mut connection) = lease_a_live_actor().await;
    let root = actor._relay_root.path();
    let requests = || std::fs::read_to_string(root.join(RELAY_REQUEST_LOG)).unwrap();
    let before = requests();
    // Model the stopped worker while its lifecycle owner still holds control.
    std::fs::write(root.join("worker-unreachable"), b"stopped for park or swap").unwrap();
    connection.sync().await.unwrap_err();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.state = mj_core::state::SessionState::Parked;
    crate::database::save_session(&record).unwrap();
    let after_stop = requests();
    assert!(after_stop.len() > before.len());
    tokio::time::sleep(RECONNECT_INTERVAL * 3).await;
    assert_eq!(
        requests(),
        after_stop,
        "the leased session must have no background dialer"
    );

    // The same lease can replace a worker. Returning it resumes replication,
    // whereas a park retires the actor while still holding its lease.
    std::fs::remove_file(root.join("worker-unreachable")).unwrap();
    record.state = mj_core::state::SessionState::Running;
    crate::database::save_session(&record).unwrap();
    connection = StandaloneSession::connect(&leased_relay_target(root))
        .await
        .unwrap();
    assert!(
        !connection.waits_for_changes(),
        "lifecycle connections do not start observers"
    );
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: Some(Box::new(connection)),
        })
        .unwrap();
    tokio::time::timeout(Duration::from_secs(10), async {
        while !requests()[after_stop.len()..].contains("poll_subagent_queue") {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .expect("returning control must resume queue observation");

    let (reply, response) = oneshot::channel();
    actor
        .commands
        .send(ActorCommand::Lease {
            returns: actor.releases.clone(),
            admission: crate::database::test_fixtures::relay_admission(LEASED_RELAY_SESSION),
            mode: LeaseMode::Normal,
            reply,
        })
        .await
        .unwrap();
    let mut lease = response.await.unwrap().unwrap();
    // Hard-won: 583e6ea48: close returned its sealed connection before target teardown, restarting background polls.
    let mut closed = (*lease.connection_mut().operational).clone();
    closed.execution = mj_core::relay::RelayExecutionState::Closed;
    lease.connection_mut().operational = closed.into();
    lease.release();
    tokio::time::timeout(Duration::from_secs(5), async {
        while actor
            ._views
            .borrow()
            .snapshot
            .as_ref()
            .is_none_or(|snapshot| {
                snapshot.operational.execution != mj_core::relay::RelayExecutionState::Closed
            })
        {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap();
    let after_close = requests();
    tokio::time::sleep(RECONNECT_INTERVAL * 3).await;
    assert_eq!(
        requests(),
        after_close,
        "a sealed relay must not be followed into target teardown"
    );
    actor.retirement.send_replace(true);
}

#[cfg(unix)]
// Hard-won: 583e6ea48: every transport retry and proxy exit repeated the same worker-loss warning.
#[tokio::test]
async fn worker_loss_warns_once_until_reachable_and_warns_on_the_next_loss() {
    const CHILD: &str = "MJ_TEST_WORKER_LOSS_TRANSITIONS";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "worker_loss_warns_once_until_reachable_and_warns_on_the_next_loss",
        );
        return;
    }
    let log = crate::test_log::CapturedLog::default();
    tracing::subscriber::set_global_default(log.clone()).unwrap();
    let _writer = crate::database::install_isolated_test_writer();
    let (actor, lease_id, connection) = lease_a_live_actor().await;
    let root = actor._relay_root.path();
    let marker = root.join("worker-unreachable");
    std::fs::write(&marker, b"unexpected worker loss").unwrap();
    drop(connection);
    actor
        .releases
        .send(ReturnedConnection {
            lease_id,
            connection: None,
        })
        .unwrap();
    let warnings = || {
        log.at_or_above(tracing::Level::INFO)
            .into_iter()
            .filter(|event| event.contains("session worker is "))
            .collect::<Vec<_>>()
    };
    tokio::time::timeout(Duration::from_secs(10), async {
        while warnings().is_empty() {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap();
    tokio::time::sleep(RECONNECT_INTERVAL * 4).await;
    assert_eq!(warnings().len(), 1, "{:?}", warnings());
    assert!(warnings()[0].contains("unreachable"));
    std::fs::remove_file(&marker).unwrap();
    tokio::time::timeout(Duration::from_secs(15), async {
        while warnings().len() < 2 {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap();
    assert!(warnings()[1].contains("reachable again"));
    std::fs::write(marker, b"second worker loss").unwrap();
    tokio::time::timeout(Duration::from_secs(10), async {
        while warnings().len() < 3 {
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    })
    .await
    .unwrap();
    assert_eq!(warnings().len(), 3, "{:?}", warnings());
    assert!(warnings()[2].contains("unreachable"));
    assert!(
        log.at(tracing::Level::WARN)
            .iter()
            .all(|event| !event.contains("relay request failed")
                && !event.contains("dropped relay proxy")
                && !event.contains("delegation is unavailable")),
        "{:?}",
        log.events()
    );
    actor.retirement.send_replace(true);
}

// Hard-won: #1629: waiting for a replacement actor must use the manager's readiness signal instead of a guessed 5-second timeout, and must fail promptly on removal or shutdown.
#[tokio::test]
async fn wait_for_session_ready_wakes_on_registration_and_fails_on_removal_or_shutdown() {
    let channels = spawn_session_manager().unwrap();
    let control = channels.control.clone();

    // 1. Wait before the target is published; it resolves as soon as the actor is registered.
    let mut waiting = Box::pin(control.wait_for_session_ready("session-1"));
    assert!(futures::poll!(&mut waiting).is_pending());

    let mut first_target = target("true");
    first_target.session_id = "session-1".into();
    channels.targets.send(vec![first_target.clone()]).unwrap();

    let handle = tokio::time::timeout(Duration::from_secs(5), waiting)
        .await
        .expect("wait_for_session_ready must wake on actor registration")
        .expect("registered actor handle");
    assert_eq!(handle.session_id(), "session-1");

    // 2. Calling again while the actor matches the current target resolves immediately.
    let immediate = tokio::time::timeout(
        Duration::from_secs(5),
        control.wait_for_session_ready("session-1"),
    )
    .await
    .expect("active actor must resolve immediately")
    .expect("active actor handle");
    assert_eq!(immediate.session_id(), "session-1");

    // 3. Removing a session from desired targets or shutting down fails parked waiters promptly.
    let mut shutdown_wait = Box::pin(control.wait_for_session_ready("session-2"));
    assert!(futures::poll!(&mut shutdown_wait).is_pending());
    channels.shutdown.shutdown().await.unwrap();
    let err = tokio::time::timeout(Duration::from_secs(5), shutdown_wait)
        .await
        .expect("shutdown must fail parked waiters promptly")
        .expect_err("shutdown must return an error");
    assert!(
        err.to_string().contains("session manager stopped"),
        "unexpected shutdown error: {err:#}"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn turn_end_spills_bulk_details_and_late_updates_recover_full_inputs() {
    use mj_core::relay::RelayObservation;
    use mj_core::transcript::TranscriptBody;

    const CHILD: &str = "MJ_TEST_TURN_END_TOOL_DETAIL_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "turn_end_spills_bulk_details_and_late_updates_recover_full_inputs",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let relay = Arc::new(Mutex::new(
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "1.0.0").unwrap(),
    ));
    let (client, peer) = relay_ack_race_peer(relay.clone(), None);
    let mut connection =
        StandaloneSession::connect_inner(&leased_relay_target(root.path()), Some(client), None)
            .await
            .unwrap();
    let start = |relay: &mut mj_worker::relay::DurableRelay| {
        relay
            .record_observation(RelayObservation::HarnessTurnStarted {
                started_at_ms: mj_core::clock::epoch_millis(),
            })
            .unwrap();
    };
    let settle = || {
        relay
            .lock()
            .unwrap()
            .record_observation(RelayObservation::HarnessTurnSettled {
                autonomous: None,
                origin: None,
                prompt_in_flight: false,
            })
            .unwrap()
    };
    let load = || {
        crate::database::load_materialized_session(LEASED_RELAY_SESSION)
            .unwrap()
            .unwrap()
    };
    let body_bytes = |projection: &MaterializedSession| {
        projection
            .transcript
            .iter()
            .map(|item| serde_json::to_vec(&item.body).unwrap().len())
            .sum::<usize>()
    };
    let tool_item = |projection: &MaterializedSession, id: &str| {
        projection
            .transcript
            .iter()
            .find(|item| item.stable_id == id)
            .unwrap()
            .clone()
    };
    let detail = |item: &mj_core::transcript::TranscriptItem| {
        crate::database::read_stored_tool_detail(LEASED_RELAY_SESSION, item).unwrap()
    };
    let output = "large tool output\n".repeat(8 * 1024);
    let patch = (0..8192)
        .map(|i| format!("+changed line {i:05}\n"))
        .collect::<String>();
    let input = "x".repeat(64 * 1024);
    {
        let mut relay = relay.lock().unwrap();
        start(&mut relay);
        for (id, status) in [("finished", "completed"), ("background", "in_progress")] {
            relay
                .record_session_update(
                    serde_json::from_value(serde_json::json!({
                        "sessionUpdate": "tool_call", "toolCallId": id, "title": "Edit",
                        "kind": "edit", "status": status, "rawInput": {"source": input},
                        "content": [
                            {"type": "content", "content": {"type": "text", "text": output}},
                            {"type": "diff", "path": "notes.txt", "newText": patch},
                            {"type": "terminal", "terminalId": format!("{id}-terminal")}
                        ]
                    }))
                    .unwrap(),
                )
                .unwrap();
        }
        relay
            .record_observation(RelayObservation::TerminalOutput {
                terminal_id: "parked".into(),
                output: "one\n".repeat(64 * 1024),
                exit_code: Some(1),
                signal: None,
                truncated: false,
            })
            .unwrap();
    }
    connection.sync_in_place().await.unwrap();
    let before = load();
    let full_finished = tool_item(&before, "tool:finished");
    assert!(body_bytes(&before) > 700 * 1024);
    settle();
    connection.sync_in_place().await.unwrap();

    let first_idle = load();
    let finished = tool_item(&first_idle, "tool:finished");
    assert!(finished.body.detail_trimmed());
    assert!(
        tool_item(&connection.materialized, "tool:finished")
            .body
            .detail_trimmed()
    );
    assert_eq!(detail(&finished), Some(full_finished.body.clone()));
    for id in ["tool:background", "terminal:parked"] {
        let item = tool_item(&first_idle, id);
        assert_eq!(item, tool_item(&before, id));
        assert_eq!(detail(&item), None);
    }

    {
        let mut relay = relay.lock().unwrap();
        start(&mut relay);
        for update in [
            serde_json::json!({"sessionUpdate": "tool_call_update", "toolCallId": "finished", "title": "Late title"}),
            serde_json::json!({"sessionUpdate": "tool_call_update", "toolCallId": "background", "status": "failed"}),
        ] {
            relay
                .record_session_update(serde_json::from_value(update).unwrap())
                .unwrap();
        }
    }
    connection.sync_in_place().await.unwrap();
    let updated = tool_item(&load(), "tool:finished");
    assert!(!updated.body.detail_trimmed());
    assert_eq!(
        detail(&updated),
        None,
        "the upsert must invalidate the old pointer"
    );
    let TranscriptBody::Tool { call, .. } = &updated.body else {
        panic!("expected tool")
    };
    assert_eq!(call.value()["title"], "Late title");
    assert_eq!(call.value()["rawInput"]["source"], input);
    assert_eq!(call.value()["content"][0]["content"]["text"], output);

    settle();
    connection.sync_in_place().await.unwrap();
    let after = load();
    assert!(body_bytes(&after) * 5 < body_bytes(&before));
    let finished = tool_item(&after, "tool:finished");
    assert!(finished.body.detail_trimmed());
    assert_eq!(detail(&finished), Some(updated.body.clone()));
    let parked = tool_item(&after, "terminal:parked");
    assert!(parked.body.detail_trimmed());
    assert_eq!(
        detail(&parked),
        Some(tool_item(&before, "terminal:parked").body.clone())
    );

    let full_canonical = mj_transcript::projection::canonical_session_from_materialized_owned({
        let mut idle = before;
        idle.execution = mj_core::state::MaterializedExecutionState::Idle;
        idle
    })
    .unwrap();
    let compact_canonical =
        mj_transcript::projection::canonical_session_from_materialized_owned(after).unwrap();
    assert!(
        serde_json::to_vec(&compact_canonical).unwrap().len() * 5
            < serde_json::to_vec(&full_canonical).unwrap().len()
    );
    let restored = mj_transcript::projection::materialized_session_from_canonical(
        LEASED_RELAY_SESSION,
        &compact_canonical,
    )
    .unwrap();
    assert_eq!(tool_item(&restored, "terminal:parked"), parked);

    relay
        .lock()
        .unwrap()
        .record_observation(RelayObservation::TerminalOutput {
            terminal_id: "finished-terminal".into(),
            output: "late error\n".repeat(8 * 1024),
            truncated: false,
            exit_code: Some(23),
            signal: None,
        })
        .unwrap();
    connection.sync_in_place().await.unwrap();
    let newly_trimmed = tool_item(&load(), "tool:finished");
    let TranscriptBody::Tool {
        call,
        terminal_outputs,
        ..
    } = detail(&newly_trimmed).unwrap()
    else {
        panic!("expected full tool");
    };
    assert_eq!(call.value()["rawInput"]["source"], input);
    assert_eq!(terminal_outputs[0].exit_code, Some(23));
    assert!(terminal_outputs[0].output.text().len() > 64 * 1024);

    drop(connection);
    peer.await.unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn tick_reads_pipeline_without_lifecycle_guardian_consumption_and_retry_ack_gc() {
    const CHILD: &str = "MJ_TEST_PIPELINED_TICK_CHILD";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "tick_reads_pipeline_without_lifecycle_guardian_consumption_and_retry_ack_gc",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let root = tempfile::tempdir().unwrap();
    let mut durable =
        mj_worker::relay::DurableRelay::open(root.path(), LEASED_RELAY_SESSION, "test").unwrap();
    durable
        .record_observation(mj_core::relay::RelayObservation::HarnessTurnStarted {
            started_at_ms: 1,
        })
        .unwrap();
    let relay = Arc::new(Mutex::new(durable));
    let calls = Arc::new(Mutex::new(Vec::new()));
    let (client, peer) = relay_recording_peer(relay.clone(), None, Some(calls.clone()));
    let mut connection =
        StandaloneSession::connect_inner(&leased_relay_target(root.path()), Some(client), None)
            .await
            .unwrap();
    assert!(
        calls
            .lock()
            .unwrap()
            .iter()
            .any(|call| call == "acknowledge")
    );
    calls.lock().unwrap().clear();
    connection.sync_in_place().await.unwrap();
    assert_eq!(*calls.lock().unwrap(), vec!["history_requests", "attach"]);
    calls.lock().unwrap().clear();
    connection
        .sync_reads(Some((None, None)), false)
        .await
        .unwrap();
    assert_eq!(
        *calls.lock().unwrap(),
        vec!["history_requests", "attach", "guardian_requests"]
    );
    calls.lock().unwrap().clear();
    let (_, cpu) = connection
        .sync_reads(Some((None, None)), true)
        .await
        .unwrap();
    assert!(cpu.is_some());
    assert_eq!(
        *calls.lock().unwrap(),
        vec![
            "history_requests",
            "attach",
            "guardian_requests",
            "cpu_usage"
        ]
    );
    calls.lock().unwrap().clear();
    connection.last_ack_sent = None;
    connection.sync_in_place().await.unwrap();
    assert_eq!(
        *calls.lock().unwrap(),
        vec!["history_requests", "attach", "acknowledge"]
    );
    calls.lock().unwrap().clear();
    connection.last_ack_sent = Some(Instant::now() - Duration::from_secs(61));
    connection.sync_in_place().await.unwrap();
    assert_eq!(
        *calls.lock().unwrap(),
        vec!["history_requests", "attach", "acknowledge"]
    );
    calls.lock().unwrap().clear();
    relay
        .lock()
        .unwrap()
        .record_observation(mj_core::relay::RelayObservation::HarnessTurnStarted {
            started_at_ms: 2,
        })
        .unwrap();
    connection.sync_in_place().await.unwrap();
    assert!(
        calls
            .lock()
            .unwrap()
            .iter()
            .any(|call| call == "acknowledge")
    );
    drop(connection);
    peer.await.unwrap();
}

#[tokio::test]
#[cfg(unix)]
async fn idle_suspend_preserves_active_reviewer() {
    use mj_core::test_hooks::latch_relay::*;
    const CHILD: &str = "MJ_TEST_IDLE_SUSPEND_REVIEWER";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "idle_suspend_preserves_active_reviewer");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let record = crate::database::test_fixtures::checkpoint_test_session(LATCH_RELAY_SESSION);
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let script = format!(
        "if [ -e \"$MJ_TEST_LATCH_RELAY_ROOT/block\" ]; then touch \"$MJ_TEST_LATCH_RELAY_ROOT/reviewer-started\"; while [ ! -e \"$MJ_TEST_LATCH_RELAY_ROOT/release\" ]; do sleep 0.01; done; fi; \"$0\" --exact {CHILD_TEST} --nocapture | grep --line-buffered '^{{'"
    );
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    );
    spec.env.insert(
        LATCH_RELAY_ROOT.into(),
        root.path().to_string_lossy().into_owned(),
    );
    let target = RelaySessionTarget {
        session_id: LATCH_RELAY_SESSION.into(),
        spec,
        worker_recovery: None,
        project_memory: None,
    };
    let (commands, receiver) = mpsc::channel(4);
    let (returns, releases) = mpsc::unbounded_channel();
    let (retirement, retired) = watch::channel(false);
    let (view, views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target, receiver, releases, retired, view, updates,
    ));
    let handle = ManagedSessionHandle {
        session_id: LATCH_RELAY_SESSION.into(),
        commands,
        releases: returns,
        view: views,
    };
    handle.sync_now().await.unwrap();
    std::fs::write(root.path().join("block"), b"block").unwrap();
    let reviewer_handle = handle.clone();
    let reviewer = mj_core::runtime::spawn(async move {
        reviewer_handle
            .reviewer(ReviewerAction::CaptureDelta {
                repositories: None,
                default_base: false,
            })
            .await
    });
    tokio::time::timeout(Duration::from_secs(10), async {
        while !root.path().join("reviewer-started").exists() {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    })
    .await
    .unwrap();
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let cancelled = std::sync::atomic::AtomicBool::new(false);
    let admission = gate
        .enter_foreground(
            LATCH_RELAY_SESSION,
            "suspend",
            crate::recovery_gate::LifecycleOrigin::Person,
            &cancelled,
            &crate::targets::ProcessExecutor,
        )
        .await
        .unwrap();
    let error = handle
        .lease_connection_for_idle_suspend(&admission, "barrier".into())
        .await
        .err()
        .unwrap();
    assert!(format!("{error:#}").contains("review in progress"));
    assert!(
        !reviewer.is_finished(),
        "suspend must not cancel the reviewer"
    );
    std::fs::write(root.path().join("release"), b"release").unwrap();
    let result = tokio::time::timeout(Duration::from_secs(10), reviewer)
        .await
        .unwrap()
        .unwrap();
    if let Err(error) = result {
        assert!(!format!("{error:#}").contains("cancelled for session lifecycle"));
    }
    handle.sync_now().await.unwrap();
    drop(admission);
    retirement.send(true).unwrap();
    actor.await.unwrap();
}

#[tokio::test]
#[cfg(unix)]
async fn idle_suspend_old_worker_refuses_and_keeps_connection_usable() {
    use mj_core::test_hooks::latch_relay::*;
    const CHILD: &str = "MJ_TEST_IDLE_SUSPEND_OLD_WORKER";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "idle_suspend_old_worker_refuses_and_keeps_connection_usable",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let record = crate::database::test_fixtures::checkpoint_test_session(LATCH_RELAY_SESSION);
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let script = format!("\"$0\" --exact {CHILD_TEST} --nocapture | grep --line-buffered '^{{'");
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    );
    spec.env.insert(
        LATCH_RELAY_ROOT.into(),
        root.path().to_string_lossy().into_owned(),
    );
    spec.env.insert(
        LATCH_RELAY_MAX_PROTOCOL.into(),
        (mj_core::relay::RELAY_ATOMIC_SUSPEND_PROTOCOL - 1).to_string(),
    );
    let target = RelaySessionTarget {
        session_id: LATCH_RELAY_SESSION.into(),
        spec,
        worker_recovery: None,
        project_memory: None,
    };
    let (commands, receiver) = mpsc::channel(4);
    let (returns, releases) = mpsc::unbounded_channel();
    let (retirement, retired) = watch::channel(false);
    let (view, views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target, receiver, releases, retired, view, updates,
    ));
    let handle = ManagedSessionHandle {
        session_id: LATCH_RELAY_SESSION.into(),
        commands,
        releases: returns,
        view: views,
    };
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let cancelled = std::sync::atomic::AtomicBool::new(false);
    let admission = gate
        .enter_foreground(
            LATCH_RELAY_SESSION,
            "suspend",
            crate::recovery_gate::LifecycleOrigin::Person,
            &cancelled,
            &crate::targets::ProcessExecutor,
        )
        .await
        .unwrap();
    let error = handle
        .lease_connection_for_idle_suspend(&admission, "barrier".into())
        .await
        .err()
        .unwrap();
    assert!(format!("{error:#}").contains("worker predates atomic suspend"));
    let lease = handle.lease_connection(&admission).await.unwrap();
    lease.release();
    drop(admission);
    retirement.send(true).unwrap();
    actor.await.unwrap();
}

#[tokio::test]
#[cfg(unix)]
async fn idle_suspend_refuses_buffered_turn_before_barrier_ready() {
    use mj_core::test_hooks::latch_relay::*;
    const CHILD: &str = "MJ_TEST_IDLE_SUSPEND_BUFFERED_TURN";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "idle_suspend_refuses_buffered_turn_before_barrier_ready",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let record = crate::database::test_fixtures::checkpoint_test_session(LATCH_RELAY_SESSION);
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let script = format!("\"$0\" --exact {CHILD_TEST} --nocapture | grep --line-buffered '^{{'");
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    );
    spec.env.insert(
        LATCH_RELAY_ROOT.into(),
        root.path().to_string_lossy().into_owned(),
    );
    spec.env.insert(
        LATCH_RELAY_MAX_PROTOCOL.into(),
        mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
    );
    std::fs::write(root.path().join("idle-suspend-buffered-turn"), b"race").unwrap();
    let target = RelaySessionTarget {
        session_id: LATCH_RELAY_SESSION.into(),
        spec,
        worker_recovery: None,
        project_memory: None,
    };
    let (commands, receiver) = mpsc::channel(4);
    let (returns, releases) = mpsc::unbounded_channel();
    let (retirement, retired) = watch::channel(false);
    let (view, views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target, receiver, releases, retired, view, updates,
    ));
    let handle = ManagedSessionHandle {
        session_id: LATCH_RELAY_SESSION.into(),
        commands,
        releases: returns,
        view: views,
    };
    let gate = Arc::new(crate::recovery_gate::RecoveryGate::default());
    let cancelled = std::sync::atomic::AtomicBool::new(false);
    let admission = gate
        .enter_foreground(
            LATCH_RELAY_SESSION,
            "suspend",
            crate::recovery_gate::LifecycleOrigin::Person,
            &cancelled,
            &crate::targets::ProcessExecutor,
        )
        .await
        .unwrap();
    let error = handle
        .lease_connection_for_idle_suspend(&admission, "barrier-command".into())
        .await
        .err()
        .unwrap();
    let message = format!("{error:#}");
    assert!(message.contains("the harness is in a turn"), "{message}");
    assert!(message.contains("--interrupt"), "{message}");
    let mut lease = handle.lease_connection(&admission).await.unwrap();
    assert_eq!(
        lease.connection_mut().snapshot().operational.execution,
        mj_core::relay::RelayExecutionState::Running
    );
    assert!(
        lease
            .connection_mut()
            .snapshot()
            .operational
            .checkpoint_barrier
            .is_none()
    );
    let reason = lease
        .connection_mut()
        .reserve_suspend_idle("next-barrier".into())
        .await
        .unwrap()
        .unwrap_err();
    assert!(matches!(
        reason,
        mj_core::relay::SuspendBusyReason::RunningOrStartingTurn { .. }
    ));
    lease.release();
    drop(admission);
    retirement.send(true).unwrap();
    actor.await.unwrap();
}

#[tokio::test]
#[cfg(unix)]
async fn final_live_sync_old_worker_fails_waiter() {
    use mj_core::test_hooks::latch_relay::*;

    const CHILD: &str = "MJ_TEST_FINAL_SYNC_OLD_WORKER";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "final_live_sync_old_worker_fails_waiter");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let record = crate::database::test_fixtures::checkpoint_test_session(LATCH_RELAY_SESSION);
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let script = format!("\"$0\" --exact {CHILD_TEST} --nocapture | grep --line-buffered '^{{'");
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    );
    spec.env.insert(
        LATCH_RELAY_ROOT.into(),
        root.path().to_string_lossy().into_owned(),
    );
    spec.env.insert(
        LATCH_RELAY_MAX_PROTOCOL.into(),
        (mj_core::relay::RELAY_LIVE_SYNC_PROTOCOL - 1).to_string(),
    );
    let target = RelaySessionTarget {
        session_id: LATCH_RELAY_SESSION.into(),
        spec,
        worker_recovery: None,
        project_memory: None,
    };
    let (commands, receiver) = mpsc::channel(4);
    let (_releases, releases) = mpsc::unbounded_channel();
    let (retirement, retired) = watch::channel(false);
    let (view, mut views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target, receiver, releases, retired, view, updates,
    ));
    tokio::time::timeout(Duration::from_secs(10), async {
        while !views.borrow().connected {
            views.changed().await.unwrap();
        }
    })
    .await
    .expect("old worker connection");
    let (reply, response) = oneshot::channel();
    commands
        .send(ActorCommand::FinalLiveSync {
            trigger: "test",
            history_only: false,
            repositories: None,
            reply,
        })
        .await
        .unwrap();
    let error = tokio::time::timeout(Duration::from_secs(10), response)
        .await
        .expect("final waiter must finish")
        .unwrap()
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("protocol too old"),
        "{error:#}"
    );
    retirement.send(true).unwrap();
    actor.await.unwrap();
}

#[tokio::test]
#[cfg(unix)]
async fn final_live_sync_managed_worker_105_fails_waiter() {
    use mj_core::test_hooks::latch_relay::*;

    const CHILD: &str = "MJ_TEST_FINAL_SYNC_MANAGED_105";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(CHILD, "final_live_sync_managed_worker_105_fails_waiter");
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    let record = crate::database::test_fixtures::checkpoint_test_session(LATCH_RELAY_SESSION);
    crate::database::save_session(&record).unwrap();
    let root = tempfile::tempdir().unwrap();
    let script = format!("\"$0\" --exact {CHILD_TEST} --nocapture | grep --line-buffered '^{{'");
    let mut spec = CommandSpec::new(
        "sh",
        [
            "-c".to_owned(),
            script,
            std::env::current_exe()
                .unwrap()
                .to_string_lossy()
                .into_owned(),
        ],
    );
    spec.env.insert(
        LATCH_RELAY_ROOT.into(),
        root.path().to_string_lossy().into_owned(),
    );
    spec.env.insert(
        LATCH_RELAY_MAX_PROTOCOL.into(),
        (mj_core::relay::RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL - 1).to_string(),
    );
    let target = RelaySessionTarget {
        session_id: LATCH_RELAY_SESSION.into(),
        spec,
        worker_recovery: None,
        project_memory: None,
    };
    let (commands, receiver) = mpsc::channel(4);
    let (_releases, releases) = mpsc::unbounded_channel();
    let (retirement, retired) = watch::channel(false);
    let (view, mut views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    updates
        .sync_repositories
        .set(Arc::new(|_, _| {
            Ok(vec![mj_core::relay::SyncRepository {
                id: "repo".into(),
                checkout: "/repo".into(),
                primary: true,
                managed: true,
                origin_override: None,
                accepted_origin: Default::default(),
                cutoff: None,
            }]
            .into())
        }))
        .unwrap_or_else(|_| panic!("install provider"));
    let actor = mj_core::runtime::spawn(run_session_actor(
        target, receiver, releases, retired, view, updates,
    ));
    tokio::time::timeout(Duration::from_secs(10), async {
        while !views.borrow().connected {
            views.changed().await.unwrap();
        }
    })
    .await
    .expect("old worker connection");
    let (reply, response) = oneshot::channel();
    commands
        .send(ActorCommand::FinalLiveSync {
            trigger: "test",
            history_only: false,
            repositories: None,
            reply,
        })
        .await
        .unwrap();
    let error = tokio::time::timeout(Duration::from_secs(10), response)
        .await
        .expect("final waiter must finish")
        .unwrap()
        .unwrap_err();
    assert!(
        format!("{error:#}")
            .contains("worker does not support managed linked-worktree capture for final sync"),
        "{error:#}"
    );
    retirement.send(true).unwrap();
    actor.await.unwrap();
}

#[tokio::test]
#[cfg(unix)]
async fn final_live_sync_waiter_fails_when_actor_drops() {
    let (commands, receiver) = mpsc::channel(1);
    let (_releases, releases) = mpsc::unbounded_channel();
    let (_retirement, retired) = watch::channel(false);
    let (view, _view_rx) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let mut actor = Box::pin(run_session_actor(
        target("sh"),
        receiver,
        releases,
        retired,
        view,
        updates,
    ));
    let (reply, mut response) = oneshot::channel();
    commands
        .send(ActorCommand::FinalLiveSync {
            trigger: "test",
            history_only: false,
            repositories: None,
            reply,
        })
        .await
        .unwrap();
    assert!(futures::poll!(actor.as_mut()).is_pending());
    assert!(matches!(
        response.try_recv(),
        Err(oneshot::error::TryRecvError::Empty)
    ));
    drop(actor);
    assert!(response.await.is_err());
}

#[tokio::test]
#[cfg(unix)]
async fn final_live_sync_pending_waiter_fails_when_workspace_missing() {
    const CHILD: &str = "MJ_TEST_FINAL_SYNC_MISSING_WORKSPACE";
    if std::env::var_os(CHILD).is_none() {
        run_in_isolated_child(
            CHILD,
            "final_live_sync_pending_waiter_fails_when_workspace_missing",
        );
        return;
    }
    let _writer = crate::database::install_isolated_test_writer();
    register_leased_relay_session();
    let mut record = crate::database::load_session_record(LEASED_RELAY_SESSION)
        .unwrap()
        .unwrap();
    record.target = Some(Box::new(recovery_source_target()));
    crate::database::save_session(&record).unwrap();
    let directory = tempfile::tempdir().unwrap();
    let target = RelaySessionTarget {
        session_id: LEASED_RELAY_SESSION.into(),
        spec: CommandSpec::new("sh", ["-c", "exit 1"]),
        worker_recovery: Some(WorkerRecoveryPlan {
            source_target: recovery_source_target(),
            target: None,
            workspace: Some(WorkerWorkspace {
                target: mj_core::state::ManagedWorktreeTarget::Local,
                directory: directory.path().join("missing"),
            }),
            exit_record: None,
            liveness_probe: CommandSpec::new("printf", ["dead\n"]).into(),
            binary_refresh: None,
            launch_refresh: None,
            restart: CommandPlan {
                description: "unused".into(),
                commands: vec![],
            }
            .into(),
        }),
        project_memory: None,
    };
    let (commands, receiver) = mpsc::channel(4);
    let (_releases, releases) = mpsc::unbounded_channel();
    let (retirement, retired) = watch::channel(false);
    let (view, _views) = watch::channel(ManagedSessionView::default());
    let (updates, _updates_rx) = coalesced_update_channel();
    let (reply, response) = oneshot::channel();
    commands
        .send(ActorCommand::FinalLiveSync {
            trigger: "test",
            history_only: false,
            repositories: None,
            reply,
        })
        .await
        .unwrap();
    let actor = mj_core::runtime::spawn(run_session_actor(
        target, receiver, releases, retired, view, updates,
    ));
    let error = tokio::time::timeout(Duration::from_secs(15), response)
        .await
        .expect("pending final waiter must finish")
        .unwrap()
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("the session's target is missing"),
        "{error:#}"
    );
    retirement.send(true).unwrap();
    actor.await.unwrap();
}
