use super::*;

pub fn reconcile_action(
    actor: Option<&RelaySessionTarget>,
    desired: Option<&RelaySessionTarget>,
) -> ReconcileAction {
    match (actor, desired) {
        (None, None) => ReconcileAction::Idle,
        (None, Some(_)) => ReconcileAction::Spawn,
        (Some(actor), Some(desired)) if actor.same_actor_identity(desired) => ReconcileAction::Keep,
        (Some(_), Some(_) | None) => ReconcileAction::Retire,
    }
}

pub fn target_map(targets: &[RelaySessionTarget]) -> BTreeMap<String, RelaySessionTarget> {
    targets
        .iter()
        .cloned()
        .map(|target| (target.session_id.clone(), target))
        .collect()
}

pub fn remove_actor_task(
    actors: &mut BTreeMap<String, ActorRegistration>,
    task_id: tokio::task::Id,
) -> Option<String> {
    let session_id = actors.iter().find_map(|(session_id, actor)| {
        (actor.abort.id() == task_id).then(|| session_id.clone())
    })?;
    actors.remove(&session_id);
    Some(session_id)
}

pub fn reconcile_actors(
    targets: &BTreeMap<String, RelaySessionTarget>,
    actors: &mut BTreeMap<String, ActorRegistration>,
    tasks: &mut tokio::task::JoinSet<String>,
    updates: &CoalescedUpdateSender,
) {
    // A completed or cancelled task closes its command receiver before the
    // JoinSet completion necessarily wins the manager's select. Do not let
    // that dead registration suppress the replacement this reconciliation is
    // responsible for starting. Task-ID-aware completion cleanup below keeps
    // the old completion from removing the replacement later.
    actors.retain(|session_id, actor| {
        let live = !actor.commands.is_closed();
        if !live {
            tracing::warn!(session_id, "replacing stopped session relay actor");
        }
        live
    });

    for (session_id, actor) in actors.iter_mut() {
        let retiring = matches!(
            reconcile_action(Some(&actor.target), targets.get(session_id)),
            ReconcileAction::Retire
        );
        if !retiring
            && let Some(desired) = targets.get(session_id)
            && actor.target != *desired
        {
            actor
                .worker_recovery
                .send_replace(desired.worker_recovery.clone());
            actor.target = desired.clone();
        }
        actor.retirement.send_replace(retiring);
    }

    for (session_id, target) in targets {
        if !matches!(
            reconcile_action(
                actors.get(session_id).map(|actor| &actor.target),
                Some(target)
            ),
            ReconcileAction::Spawn
        ) {
            continue;
        }
        let (actor_tx, actor_rx) = mpsc::channel(32);
        let (release_tx, release_rx) = mpsc::unbounded_channel();
        let (retirement_tx, retirement_rx) = watch::channel(false);
        let (worker_recovery_tx, worker_recovery_rx) =
            watch::channel(target.worker_recovery.clone());
        let (view_tx, view_rx) = watch::channel(ManagedSessionView::default());
        let mut actor_updates = updates.for_actor(session_id);
        actor_updates.observer = updates
            .delegation
            .as_ref()
            .map(|feed| feed.register(session_id));
        let task_target = target.clone();
        let task_id = session_id.clone();
        let actor = run_session_actor(
            task_target,
            actor_rx,
            release_rx,
            retirement_rx,
            view_tx,
            actor_updates,
            worker_recovery_rx,
        );
        let abort = tasks.spawn(async move {
            actor.await;
            task_id
        });
        actors.insert(
            session_id.clone(),
            ActorRegistration {
                target: target.clone(),
                worker_recovery: worker_recovery_tx,
                commands: actor_tx,
                releases: release_tx,
                retirement: retirement_tx,
                view: view_rx,
                abort,
            },
        );
    }
}

pub fn run_remote_session_actor(
    session_id: String,
    commands: mpsc::Receiver<ActorCommand>,
    requests: mpsc::Sender<RemoteSessionRequest>,
) -> impl std::future::Future<Output = ()> + Send {
    let commands = ActorCommandQueue::new(commands, session_id.clone());
    run_remote_session_actor_inner(session_id, commands, requests)
}

async fn run_remote_session_actor_inner(
    session_id: String,
    mut commands: ActorCommandQueue,
    requests: mpsc::Sender<RemoteSessionRequest>,
) {
    while let Some(command) = commands.recv().await {
        let request = match command {
            ActorCommand::Submit {
                queued_at: _,
                command_id,
                command,
                reply,
            } => {
                let (remote_reply, result) = oneshot::channel();
                mj_core::runtime::spawn(async move {
                    let answer = result
                        .await
                        .unwrap_or_else(|_| Err("remote submit receiver stopped".into()));
                    let _ = reply.send(answer.map_err(SubmitFailure::from));
                });
                RemoteSessionRequest::Submit {
                    session_id: session_id.clone(),
                    command_id,
                    command,
                    reply: remote_reply,
                }
            }
            ActorCommand::FinalLiveSync { reply, .. } => {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "final live sync requires the controller daemon"
                )));
                continue;
            }
            ActorCommand::Sync { reply } => RemoteSessionRequest::Sync {
                session_id: session_id.clone(),
                reply,
            },
            ActorCommand::RespondElicitation {
                elicitation_id,
                response,
                reply,
            } => RemoteSessionRequest::RespondElicitation {
                session_id: session_id.clone(),
                elicitation_id,
                response,
                reply,
            },
            ActorCommand::StopBackgroundTask {
                background_task_id,
                reply,
            } => RemoteSessionRequest::StopBackgroundTask {
                session_id: session_id.clone(),
                background_task_id,
                reply,
            },
            ActorCommand::Reviewer {
                queued_at: _,
                role,
                action,
                reply,
            } => RemoteSessionRequest::Reviewer {
                session_id: session_id.clone(),
                role,
                action,
                reply,
            },
            ActorCommand::InstallPromptContext { reply, .. } => {
                // Only the daemon that owns the relay can install context, and
                // only a session it started is ever restored into.
                let _ = reply.send(Err(
                    "prompt context can be installed only inside the controller daemon".into(),
                ));
                continue;
            }
            ActorCommand::SealSuspendLease { reply, .. } => {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "relay connection leases are available only inside the controller daemon"
                )));
                continue;
            }
            ActorCommand::Lease { reply, .. } => {
                let _ = reply.send(Err(anyhow::anyhow!(
                    "relay connection leases are available only inside the controller daemon"
                )));
                continue;
            }
            ActorCommand::RelayJob { job } => {
                job.refuse(anyhow::anyhow!(
                    "relay connection jobs run only inside the controller daemon"
                ));
                continue;
            }
        };
        if let Err(error) = requests.send(request).await {
            match error.0 {
                RemoteSessionRequest::Submit { reply, .. } => {
                    let _ = reply.send(Err("controller daemon request bridge stopped".into()));
                }
                RemoteSessionRequest::Sync { reply, .. } => {
                    let _ = reply.send(Err(anyhow::anyhow!(
                        "controller daemon request bridge stopped"
                    )));
                }
                RemoteSessionRequest::RespondElicitation { reply, .. }
                | RemoteSessionRequest::StopBackgroundTask { reply, .. } => {
                    let _ = reply.send(Err("controller daemon request bridge stopped".into()));
                }
                RemoteSessionRequest::Reviewer { reply, .. } => {
                    let _ = reply.send(Err(anyhow::anyhow!(
                        "controller daemon request bridge stopped"
                    )));
                }
            }
            break;
        }
    }
}

pub fn spawn_remote_actor(
    session_id: String,
    view: ManagedSessionView,
    requests: &mpsc::Sender<RemoteSessionRequest>,
    actors: &mut BTreeMap<String, RemoteActorRegistration>,
    updates: &CoalescedUpdateSender,
) {
    let (actor_tx, actor_rx) = mpsc::channel(32);
    let (release_tx, _release_rx) = mpsc::unbounded_channel();
    let (view_tx, view_rx) = watch::channel(view.clone());
    let abort = mj_core::runtime::spawn(run_remote_session_actor(
        session_id.clone(),
        actor_rx,
        requests.clone(),
    ))
    .abort_handle();
    actors.insert(
        session_id.clone(),
        RemoteActorRegistration {
            commands: actor_tx,
            releases: release_tx,
            view: view_rx,
            view_tx,
            abort,
        },
    );
    updates.send(SessionManagerUpdate {
        session_id,
        view,
        raw_observation: None,
    });
}

/// Build the read/control facade used by a control surface whose relay actors
/// live in another process. Target updates still decide which session handles
/// exist, while [`RemoteSessionPublisher`] supplies their latest views.
pub fn spawn_remote_session_manager() -> Result<RemoteSessionManagerChannels> {
    let (targets_tx, mut targets_rx) = watch::channel(Vec::<RelaySessionTarget>::new());
    let (commands_tx, mut commands_rx) = mpsc::channel(32);
    let (launches_tx, mut launches_rx) = mpsc::unbounded_channel();
    let mut committed = if crate::database::database_writer_installed() {
        Some(crate::database::subscribe_committed_state()?)
    } else {
        None
    };
    let (updates_tx, updates_rx) = coalesced_update_channel();
    let session_gate = updates_tx.session_gate.clone();
    let credential_wakes = updates_tx.credential_wakes.clone();
    let (published_tx, mut published_rx) = mpsc::unbounded_channel();
    let (requests_tx, requests_rx) = mpsc::channel(64);
    let (shutdown_tx, mut shutdown_rx) = oneshot::channel();
    let task = mj_core::runtime::spawn(async move {
        let mut starting = StartingSessions::default();
        let mut actors = BTreeMap::<String, RemoteActorRegistration>::new();
        let mut latest = BTreeMap::<String, ManagedSessionView>::new();
        let mut desired = BTreeMap::<String, RelaySessionTarget>::new();
        let mut waiters =
            BTreeMap::<String, Vec<oneshot::Sender<Result<ManagedSessionHandle>>>>::new();
        loop {
            tokio::select! {
                _ = &mut shutdown_rx => break,
                changed = targets_rx.changed() => {
                    if changed.is_err() {
                        break;
                    }
                    let prev_desired = std::mem::replace(
                        &mut desired,
                        target_map(&targets_rx.borrow_and_update()),
                    );
                    for session_id in prev_desired.keys() {
                        if !desired.contains_key(session_id)
                            && let Some(pending) = waiters.remove(session_id)
                        {
                            for reply in pending {
                                let _ = reply.send(Err(anyhow::anyhow!(
                                    "session {session_id} was removed before its actor became ready"
                                )));
                            }
                        }
                    }
                    actors.retain(|session_id, actor| {
                        if desired.contains_key(session_id) {
                            true
                        } else {
                            actor.abort.abort();
                            false
                        }
                    });
                    // Drop the reseed view for every session that is no longer a
                    // live target. `latest` is only ever inserted into otherwise,
                    // so without this it keeps a full MaterializedSession per
                    // session ever seen — a slow memory leak the actor
                    // reconciliation above does not cover.
                    latest.retain(|session_id, _| desired.contains_key(session_id));
                    for session_id in desired.keys() {
                        if !actors.contains_key(session_id)
                            && let Some(view) = latest.get(session_id).cloned()
                        {
                            spawn_remote_actor(
                                session_id.clone(),
                                view,
                                &requests_tx,
                                &mut actors,
                                &updates_tx,
                            );
                        }
                        if let Some(actor) = actors.get(session_id)
                            && let Some(pending) = waiters.remove(session_id)
                        {
                            let handle = ManagedSessionHandle {
                                session_id: session_id.clone(),
                                commands: actor.commands.clone(),
                                releases: actor.releases.clone(),
                                view: actor.view.clone(),
                            };
                            for reply in pending {
                                let _ = reply.send(Ok(handle.clone()));
                            }
                        }
                    }
                }
                event = launches_rx.recv() => {
                    let Some(event) = event else { break; };
                    let view = match &event {
                        StartingEvent::Route { session_id, .. } => actors.get(session_id).map(|actor| actor.view.borrow().clone()),
                        _ => None,
                    };
                    let snapshot = committed.as_ref().map(|feed| feed.borrow().clone());
                    match snapshot.as_ref() {
                        Some(Ok(snapshot)) => starting.event(event, view, Some(snapshot)),
                        None => starting.event(event, view, None),
                        Some(Err(error)) => {
                            tracing::error!(%error, "launch registration lost its durable state feed");
                            break;
                        }
                    }
                }
                changed = async {
                    match &mut committed {
                        Some(feed) => feed.changed().await,
                        None => std::future::pending().await,
                    }
                } => {
                    if changed.is_err() { break; }
                    match &*committed.as_mut().expect("feed changed").borrow_and_update() {
                        Ok(snapshot) => {
                            starting.reconcile_committed(&snapshot.state);
                            starting.reconcile_attached(|id| actors.get(id).and_then(|actor| crate::mailbox_outbox::published_worker_relay_protocol(&actor.view.borrow())));
                        },
                        Err(error) => {
                            tracing::error!(%error, "launch registration lost its durable state feed");
                            break;
                        }
                    }
                }
                command = commands_rx.recv() => {
                    let Some(command) = command else { break; };
                    match command {
                        ManagerCommand::Session { session_id, reply } => {
                            let handle = actors.get(&session_id).map(|actor| ManagedSessionHandle {
                                session_id: session_id.clone(),
                                commands: actor.commands.clone(),
                                releases: actor.releases.clone(),
                                view: actor.view.clone(),
                            });
                            let _ = reply.send(handle);
                        }
                        ManagerCommand::WaitForSession { session_id, reply } => {
                            if targets_rx.has_changed().unwrap_or(false) {
                                let prev_desired = std::mem::replace(
                                    &mut desired,
                                    target_map(&targets_rx.borrow_and_update()),
                                );
                                for removed_id in prev_desired.keys() {
                                    if !desired.contains_key(removed_id)
                                        && let Some(pending) = waiters.remove(removed_id)
                                    {
                                        for waiter in pending {
                                            let _ = waiter.send(Err(anyhow::anyhow!(
                                                "session {removed_id} was removed before its actor became ready"
                                            )));
                                        }
                                    }
                                }
                                actors.retain(|actor_id, actor| {
                                    if desired.contains_key(actor_id) {
                                        true
                                    } else {
                                        actor.abort.abort();
                                        false
                                    }
                                });
                                latest.retain(|actor_id, _| desired.contains_key(actor_id));
                                for desired_id in desired.keys() {
                                    if !actors.contains_key(desired_id)
                                        && let Some(view) = latest.get(desired_id).cloned()
                                    {
                                        spawn_remote_actor(
                                            desired_id.clone(),
                                            view,
                                            &requests_tx,
                                            &mut actors,
                                            &updates_tx,
                                        );
                                    }
                                    if let Some(actor) = actors.get(desired_id)
                                        && let Some(pending) = waiters.remove(desired_id)
                                    {
                                        let handle = ManagedSessionHandle {
                                            session_id: desired_id.clone(),
                                            commands: actor.commands.clone(),
                                            releases: actor.releases.clone(),
                                            view: actor.view.clone(),
                                        };
                                        for waiter in pending {
                                            let _ = waiter.send(Ok(handle.clone()));
                                        }
                                    }
                                }
                            }
                            if desired.contains_key(&session_id)
                                && let Some(actor) = actors.get(&session_id)
                            {
                                let handle = ManagedSessionHandle {
                                    session_id,
                                    commands: actor.commands.clone(),
                                    releases: actor.releases.clone(),
                                    view: actor.view.clone(),
                                };
                                let _ = reply.send(Ok(handle));
                            } else {
                                waiters.entry(session_id).or_default().push(reply);
                            }
                        }
                    }
                }
                published = published_rx.recv() => {
                    let Some(RemoteManagerUpdate::Publish { session_id, view }) = published else {
                        break;
                    };
                    latest.insert(session_id.clone(), view.clone());
                    if !desired.contains_key(&session_id) {
                        continue;
                    }
                    if let Some(actor) = actors.get(&session_id) {
                        publish_view(&session_id, view, &actor.view_tx, &updates_tx);
                        continue;
                    }
                    spawn_remote_actor(
                        session_id.clone(),
                        view,
                        &requests_tx,
                        &mut actors,
                        &updates_tx,
                    );
                    if let Some(actor) = actors.get(&session_id)
                        && let Some(pending) = waiters.remove(&session_id)
                    {
                        let handle = ManagedSessionHandle {
                            session_id,
                            commands: actor.commands.clone(),
                            releases: actor.releases.clone(),
                            view: actor.view.clone(),
                        };
                        for reply in pending {
                            let _ = reply.send(Ok(handle.clone()));
                        }
                    }
                }
            }
        }
        for actor in actors.into_values() {
            actor.abort.abort();
        }
    });
    Ok(RemoteSessionManagerChannels {
        targets: targets_tx,
        control: SessionManagerControl {
            session_gate,
            credential_wakes,
            harness_failure: Default::default(),
            guardian_stage1: Default::default(),
            guardian_stats: Default::default(),
            sync_repositories: Default::default(),
            model_policies: watch::channel(BTreeMap::new()).0,
            commands: commands_tx,
            launches: launches_tx,
            session_cpu: watch::channel(SessionCpuTable::new()).1,
        },
        updates: updates_rx,
        shutdown: SessionManagerShutdown {
            signal: Some(shutdown_tx),
            task: Some(task),
        },
        publisher: RemoteSessionPublisher {
            updates: published_tx,
        },
        requests: RemoteSessionRequests {
            requests: requests_rx,
        },
    })
}
