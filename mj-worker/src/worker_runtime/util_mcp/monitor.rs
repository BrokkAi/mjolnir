use super::*;
use std::process::Stdio;
use tokio::io::AsyncReadExt;
pub(super) struct Monitor {
    pub cancel: CancellationToken,
    pub view: Value,
    pub events: Arc<AtomicU64>,
    pub done: tokio::sync::watch::Receiver<bool>,
}
fn take_utf8_chunk(batch: &mut Vec<u8>, flush_all: bool) -> Option<String> {
    if batch.is_empty() {
        return None;
    }
    if flush_all {
        let out = String::from_utf8_lossy(batch).into_owned();
        batch.clear();
        return Some(out);
    }
    // Walk invalid spans as well as valid prefixes, retaining only an incomplete tail.
    let mut end = 0;
    while end < batch.len() {
        match std::str::from_utf8(&batch[end..]) {
            Ok(_) => {
                end = batch.len();
                break;
            }
            Err(error) => {
                end += error.valid_up_to();
                match error.error_len() {
                    Some(len) => end += len,
                    None => break,
                }
            }
        }
    }
    if end == 0 {
        return None;
    }
    let out = String::from_utf8_lossy(&batch[..end]).into_owned();
    batch.drain(..end);
    Some(out)
}

pub(super) fn list(s: &Service) -> Value {
    json!({"monitors":s.monitors.lock().unwrap().values().map(|m|{let mut v=m.view.clone();v["events_emitted"]=json!(m.events.load(Ordering::Relaxed));v}).collect::<Vec<_>>()})
}
pub(super) fn start(s: &Arc<Service>, a: Value) -> Result<Value> {
    let _guard = s
        .relay
        .mutation_gate
        .try_enter()
        .context("relay session is quiescing")?;
    let description = required(&a, "description")?;
    let command = required(&a, "command")?;
    let timeout = if a["persistent"].as_bool().unwrap_or(false) {
        0
    } else {
        a["timeout_ms"].as_u64().unwrap_or(300_000)
    };
    let task_id = id();
    let mut registry = s.monitors.lock().unwrap();
    anyhow::ensure!(!s.cancel.is_cancelled(), "service is shutting down");
    let monitor_id = task_id.clone();
    let monitor_description = description.clone();
    anyhow::ensure!(
        s.relay
            .write_blocking(move |relay| relay.register_monitor(monitor_id, monitor_description))?,
        "checkpoint barrier is active"
    );
    #[cfg(test)]
    if let Some((started, release)) = s.monitor_before_spawn.lock().unwrap().take() {
        let _ = started.send(());
        release.recv().context("monitor test gate closed")?;
    }
    let mut cmd = tokio::process::Command::new("sh");
    cmd.arg("-c")
        .arg(&command)
        .current_dir(&s.cwd)
        .env_clear()
        .envs(&*s.environment.lock().unwrap())
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    #[cfg(unix)]
    cmd.process_group(0);
    let mut child = match mj_core::subprocess::spawn_async_child(&mut cmd) {
        Ok(child) => child,
        Err(error) => {
            let monitor_id = task_id.clone();
            s.relay.write_blocking(move |relay| {
                relay.unregister_monitor(&monitor_id);
                Ok::<(), anyhow::Error>(())
            })?;
            return Err(error.into());
        }
    };
    s.relay.write_blocking(|relay| {
        if let Err(error) = relay.spoil_checkpoint_cut() {
            tracing::warn!(%error, "could not invalidate checkpoint cut after starting monitor");
        }
    });
    let group = mj_core::subprocess::ProcessGroupGuard::new(child.id());
    let cancel = s.cancel.child_token();
    let events = Arc::new(AtomicU64::new(0));
    let (done_tx, done) = tokio::sync::watch::channel(false);
    let view = json!({"task_id":task_id,"description":description,"command":command,"started_at_ms":chrono::Utc::now().timestamp_millis(),"timeout_ms":timeout,"persistent":timeout==0});
    registry.insert(
        task_id.clone(),
        Monitor {
            cancel: cancel.clone(),
            view: view.clone(),
            events: events.clone(),
            done,
        },
    );
    drop(registry);
    let s = s.clone();
    mj_core::runtime::spawn(async move {
        let mut stdout = child.stdout.take().unwrap();
        let mut stderr = child.stderr.take().unwrap();
        let out_s = s.clone();
        let out_id = task_id.clone();
        let pipe_drain = CancellationToken::new();
        let out_drain = pipe_drain.clone();
        let out_cancel = cancel.clone();
        let mut output = mj_core::runtime::spawn(async move {
            let mut buf = [0; 4096];
            let mut batch = Vec::new();
            let mut tick = tokio::time::interval(Duration::from_millis(200));
            loop {
                let mut flush = false;
                let end = tokio::select! {biased; _=out_cancel.cancelled()=>break,_=out_drain.cancelled()=>true,r=stdout.read(&mut buf)=>match r {Ok(0)=>true,Ok(n)=>{batch.extend_from_slice(&buf[..n]);false},Err(error)=>{tracing::warn!(%error,"monitor stdout failed");true}},_=tick.tick()=>{flush=true;false}};
                if out_cancel.is_cancelled() {
                    break;
                }
                if (end || batch.len() >= 16384 || flush)
                    && let Some(chunk) = take_utf8_chunk(&mut batch, end)
                {
                    let text = format!("[mj-util monitor {out_id}: {description}]\n{chunk}");
                    loop {
                        if out_cancel.is_cancelled() {
                            return;
                        }
                        let monitor_id = out_id.clone();
                        let wake_key = format!("{out_id}-{}", id());
                        let wake_text = text.clone();
                        let cancel_check = out_cancel.clone();
                        match out_s.relay.write_blocking(move |relay| {
                            if cancel_check.is_cancelled() {
                                return Ok(crate::relay::MonitorFinishOutcome::Cancelled);
                            }
                            relay.deliver_monitor_output_wake(&monitor_id, &wake_key, wake_text)
                        }) {
                            Ok(crate::relay::MonitorFinishOutcome::Delivered) => {
                                let _ = out_s.dispatch.try_send(());
                                break;
                            }
                            Ok(crate::relay::MonitorFinishOutcome::Cancelled) => return,
                            Ok(crate::relay::MonitorFinishOutcome::Retry) => {}
                            Err(error) => tracing::error!(%error, "utility wake delivery failed"),
                        }
                        tokio::select! {
                            _ = out_cancel.cancelled() => return,
                            _ = tokio::time::sleep(Duration::from_secs(1)) => {}
                        }
                    }
                    events.fetch_add(1, Ordering::Relaxed);
                }
                if end {
                    break;
                }
            }
        });
        let err_drain = pipe_drain.clone();
        let err_cancel = cancel.clone();
        let mut errors = mj_core::runtime::spawn(async move {
            let mut tail = Vec::new();
            let mut buf = [0; 4096];
            loop {
                match tokio::select! { biased; _ = err_cancel.cancelled() => break, _ = err_drain.cancelled() => break, result = stderr.read(&mut buf) => result }
                {
                    Ok(0) => break,
                    Ok(n) => {
                        tail.extend_from_slice(&buf[..n]);
                        if tail.len() > 4096 {
                            tail.drain(..tail.len() - 4096);
                        }
                    }
                    Err(error) => {
                        tracing::warn!(%error,"monitor stderr failed");
                        break;
                    }
                }
            }
            tail
        });
        let deadline = async {
            if timeout == 0 {
                std::future::pending::<()>().await
            } else {
                tokio::time::sleep(Duration::from_millis(timeout)).await
            }
        };
        // Shared group ownership also cleans up descendants when the shell exits.
        let (status, stopped, timed_out) = tokio::select! {
            _ = cancel.cancelled() => {
                group.kill();
                (child.wait().await, true, false)
            },
            _ = deadline => {
                group.kill();
                (child.wait().await, false, true)
            },
            result = child.wait() => {
                (result, false, false)
            }
        };
        drop(group);
        // Escaped descendants can retain pipes after the owned group exits.
        // Bound only this final drain; cancellation always remains responsive.
        let drained = tokio::select! {
            biased;
            _ = cancel.cancelled() => None,
            result = async {
                let joined = async { tokio::join!(&mut output, &mut errors) };
                tokio::pin!(joined);
                tokio::select! {
                    result = &mut joined => result,
                    _ = tokio::time::sleep(Duration::from_secs(1)) => {
                        // Stop pipe reads, but let unsent output keep applying mailbox backpressure.
                        pipe_drain.cancel();
                        joined.await
                    }
                }
            } => Some(result),
        };
        let tail = if let Some((out, err)) = drained {
            if let Err(error) = out {
                tracing::error!(%error, "monitor output task failed");
            }
            match err {
                Ok(tail) => tail,
                Err(error) => {
                    tracing::error!(%error,"monitor stderr task failed");
                    Vec::new()
                }
            }
        } else {
            output.abort();
            errors.abort();
            Vec::new()
        };
        if !stopped && !cancel.is_cancelled() {
            let message = format!(
                "[mj-util monitor {task_id}] {}{}",
                if timed_out {
                    "timed out".into()
                } else {
                    format!("exited: {status:?}")
                },
                if status.as_ref().is_ok_and(|v| v.success()) {
                    String::new()
                } else {
                    format!("\n{}", String::from_utf8_lossy(&tail))
                }
            );
            loop {
                if s.cancel.is_cancelled() || cancel.is_cancelled() {
                    break;
                }
                let monitor_id = task_id.clone();
                let wake = message.clone();
                let service_cancel = s.cancel.clone();
                let monitor_cancel = cancel.clone();
                match s.relay.write_blocking(move |relay| {
                    if service_cancel.is_cancelled() || monitor_cancel.is_cancelled() {
                        relay.unregister_monitor(&monitor_id);
                        return Ok(crate::relay::MonitorFinishOutcome::Cancelled);
                    }
                    relay.finish_monitor_with_wake(&monitor_id, wake)
                }) {
                    Ok(crate::relay::MonitorFinishOutcome::Delivered) => {
                        let _ = s.dispatch.try_send(());
                        break;
                    }
                    Ok(crate::relay::MonitorFinishOutcome::Cancelled) => break,
                    Ok(crate::relay::MonitorFinishOutcome::Retry) => {}
                    Err(error) => tracing::error!(%error, "monitor completion failed"),
                }
                tokio::select! {
                    _ = s.cancel.cancelled() => break,
                    _ = cancel.cancelled() => break,
                    _ = tokio::time::sleep(Duration::from_secs(1)) => {}
                }
            }
        }
        let monitor_id = task_id.clone();
        if let Err(error) = s.relay.write_blocking(move |relay| {
            relay.unregister_monitor(&monitor_id);
            Ok::<(), anyhow::Error>(())
        }) {
            tracing::error!(%error, "monitor unregister failed");
        }
        s.monitors.lock().unwrap().remove(&task_id);
        let _ = done_tx.send(true);
    });
    Ok(view)
}
pub(super) async fn stop(s: &Service, id: &str) -> Result<Value> {
    let (cancel, mut done) = {
        let map = s.monitors.lock().unwrap();
        let m = map.get(id).context("unknown monitor")?;
        (m.cancel.clone(), m.done.clone())
    };
    let monitor_id = id.to_owned();
    let cancelled = s.relay.write_blocking(move |relay| {
        Ok::<bool, anyhow::Error>(relay.cancel_monitor(&monitor_id))
    })?;
    cancel.cancel();
    if !*done.borrow() {
        let _ = done.changed().await;
    }
    anyhow::ensure!(cancelled, "monitor already finished");
    Ok(json!({"task_id":id,"stopped":true}))
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    #[test]
    fn util_mcp_monitor_utf8_chunks_preserve_incomplete_tail() {
        let mut batch = b"prefix ".to_vec();
        batch.extend_from_slice(&"😀".as_bytes()[..2]);
        let first = take_utf8_chunk(&mut batch, false).unwrap();
        assert_eq!(first, "prefix ");
        assert!(take_utf8_chunk(&mut batch, false).is_none());
        batch.extend_from_slice(&"😀".as_bytes()[2..]);
        assert_eq!(
            first + &take_utf8_chunk(&mut batch, false).unwrap(),
            "prefix 😀"
        );
        batch.extend_from_slice(&[0xff, 0xf0, 0x9f]);
        assert_eq!(take_utf8_chunk(&mut batch, false).unwrap(), "�");
        batch.extend_from_slice(&[0x98, 0x80]);
        assert_eq!(take_utf8_chunk(&mut batch, true).unwrap(), "😀");
    }

    #[tokio::test]
    async fn quiescence_monitor_spawn_crossing_cut_waits_and_spoils_it() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
        ));
        let (tx, _rx) = mpsc::channel(1);
        let service_guard = start_util_mcp_service(
            root.path(),
            root.path().into(),
            std::env::vars().collect(),
            HarnessKind::Codex,
            relay.clone(),
            tx,
            &tokio::runtime::Handle::current(),
        )
        .unwrap();
        let (reached, waiting) = tokio::sync::oneshot::channel();
        let (release, released) = std::sync::mpsc::channel();
        *service_guard.service.monitor_before_spawn.lock().unwrap() = Some((reached, released));
        let service = service_guard.service.clone();
        let started = mj_core::runtime::spawn_blocking(move || {
            start(
                &service,
                json!({"description":"cut race", "command":"sleep 30", "persistent":true}),
            )
        });
        tokio::time::timeout(Duration::from_secs(5), waiting)
            .await
            .unwrap()
            .unwrap();
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let (_events, receiver) = crate::runtime_event_channel::channel(1);
        let gate = receiver.gate.as_ref().unwrap().clone();
        let mutation = relay.mutation_gate.clone();
        let checkout = root.path().to_owned();
        let request = crate::relay::RelayRequest::RequestQuiesce {
            operation: "operation".into(),
            checkout,
            child_sessions: vec![],
            barrier_command_id: "barrier-1".into(),
            expected: cut,
        };
        let event_gate = gate.clone();
        let request_gate = mutation.clone();
        let attempt = request.clone();
        assert!(matches!(
            relay
                .write(
                    move |state| crate::worker_runtime::unix::try_accept_quiesce(
                        state,
                        &event_gate,
                        &request_gate,
                        attempt
                    )
                )
                .await,
            crate::worker_runtime::unix::QuiesceAttempt::DrainMore
        ));
        release.send(()).unwrap();
        let result = tokio::time::timeout(Duration::from_secs(5), started)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        let decision = relay
            .write(move |state| {
                crate::worker_runtime::unix::try_accept_quiesce(state, &gate, &mutation, request)
            })
            .await;
        assert!(
            matches!(decision, crate::worker_runtime::unix::QuiesceAttempt::Answer(answer, None) if matches!(*answer, crate::relay::RelayResponseBody::Error { error: crate::relay::RelayProtocolError { code: crate::relay::RelayErrorCode::InvalidState, .. } }))
        );
        tokio::time::timeout(
            Duration::from_secs(5),
            stop(&service_guard.service, result["task_id"].as_str().unwrap()),
        )
        .await
        .unwrap()
        .unwrap();
    }

    #[tokio::test]
    async fn quiescence_monitor_refuses_existing_barrier_and_closed_gate() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
        ));
        let (tx, _rx) = mpsc::channel(1);
        let service_guard = start_util_mcp_service(
            root.path(),
            root.path().into(),
            std::env::vars().collect(),
            HarnessKind::Codex,
            relay.clone(),
            tx,
            &tokio::runtime::Handle::current(),
        )
        .unwrap();
        let cut = relay
            .write(|state| crate::relay::test_support::ready_checkpoint(state, "barrier-1"))
            .await;
        let args =
            json!({"description":"refused", "command":"touch should-not-exist", "persistent":true});
        assert!(
            start(&service_guard.service, args.clone())
                .unwrap_err()
                .to_string()
                .contains("checkpoint barrier is active")
        );
        let current = cut.clone();
        assert!(
            relay
                .read(move |state| state.close_cut_refusal("barrier-1", &current).is_none())
                .await
        );
        relay.mutation_gate.state.lock().unwrap().quiesced = true;
        relay
            .write(|state| state.set_quiesced_operation(Some("operation".into())))
            .await;
        assert!(
            start(&service_guard.service, args)
                .unwrap_err()
                .to_string()
                .contains("relay session is quiescing")
        );
        assert!(!root.path().join("should-not-exist").exists());
        assert!(service_guard.service.monitors.lock().unwrap().is_empty());
        assert!(
            relay
                .write(|state| state.register_monitor("late".into(), "late".into()))
                .await
                .is_err()
        );
    }

    #[tokio::test]
    async fn util_mcp_monitor_stop_drains_escaped_descendant_pipes() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
        ));
        let (tx, _rx) = mpsc::channel(100);
        let guard = start_util_mcp_service(
            root.path(),
            root.path().into(),
            std::env::vars().collect(),
            HarnessKind::Codex,
            relay,
            tx,
            &tokio::runtime::Handle::current(),
        )
        .unwrap();
        let result = start(&guard.service, json!({"description":"escaped pipes", "command":r#"python3 -c 'import os,time; os.setsid(); open("escaped.pid","w").write(str(os.getpid())); time.sleep(30)' & wait"#, "persistent":true})).unwrap();
        let pid = tokio::time::timeout(Duration::from_secs(3), async {
            loop {
                if let Ok(text) = tokio::fs::read_to_string(root.path().join("escaped.pid")).await
                    && let Ok(pid) = text.parse::<i32>()
                {
                    break pid;
                }
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
        })
        .await
        .unwrap();
        let stopped = tokio::time::timeout(
            Duration::from_secs(2),
            stop(&guard.service, result["task_id"].as_str().unwrap()),
        )
        .await;
        // The escaped session is intentionally outside the monitor's process group.
        unsafe {
            libc::kill(pid, libc::SIGKILL);
        }
        stopped.unwrap().unwrap();
    }

    #[tokio::test]
    async fn util_mcp_monitor_stop_and_drop_kill_descendants() {
        for mode in 0..3 {
            let root = tempfile::tempdir().unwrap();
            let relay = Arc::new(RelayCell::new(
                crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
            ));
            let (tx, _rx) = mpsc::channel(100);
            let guard = start_util_mcp_service(
                root.path(),
                root.path().into(),
                std::env::vars().collect(),
                HarnessKind::Codex,
                relay,
                tx,
                &tokio::runtime::Handle::current(),
            )
            .unwrap();
            let command = if mode == 2 {
                "sleep 30 & echo $! > descendant.pid"
            } else {
                "sleep 30 & echo $! > descendant.pid; wait"
            };
            let result = start(
                &guard.service,
                json!({"description":"descendant", "command":command, "persistent":true}),
            )
            .unwrap();
            let file = root.path().join("descendant.pid");
            let pid = tokio::time::timeout(Duration::from_secs(3), async {
                loop {
                    if let Ok(s) = tokio::fs::read_to_string(&file).await
                        && let Ok(pid) = s.trim().parse::<i32>()
                    {
                        break pid;
                    }
                    tokio::time::sleep(Duration::from_millis(5)).await;
                }
            })
            .await
            .unwrap();
            if mode == 0 {
                stop(&guard.service, result["task_id"].as_str().unwrap())
                    .await
                    .unwrap();
            }
            if mode == 2 {
                tokio::time::timeout(Duration::from_secs(3), async {
                    while guard
                        .service
                        .monitors
                        .lock()
                        .unwrap()
                        .contains_key(result["task_id"].as_str().unwrap())
                    {
                        tokio::time::sleep(Duration::from_millis(5)).await;
                    }
                })
                .await
                .unwrap();
            }
            drop(guard);
            tokio::time::timeout(Duration::from_secs(3), async {
                loop {
                    let dead = unsafe { libc::kill(pid, 0) } < 0;
                    // Linux may retain an orphan zombie until PID 1 reaps it: it is no longer running.
                    let zombie = tokio::fs::read_to_string(format!("/proc/{pid}/stat"))
                        .await
                        .is_ok_and(|s| s.split_whitespace().nth(2) == Some("Z"));
                    if dead || zombie {
                        break;
                    }
                    tokio::time::sleep(Duration::from_millis(10)).await;
                }
            })
            .await
            .unwrap();
        }
    }
}
