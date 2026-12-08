//! Worker-owned utility service. Lifecycle wiring is added by the launch layer.
mod cron;
mod monitor;
mod web_fetch;
use crate::relay::RelayCell;
use anyhow::{Context, Result};
use mj_core::config::HarnessKind;
use mj_core::runtime::JoinHandle;
use mj_core::util_mcp::{
    UTIL_MCP_SERVER, UtilMcpCapabilities, UtilMcpRpcRequest, UtilMcpRpcResponse,
};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    path::{Path, PathBuf},
    sync::{
        Arc, Mutex,
        atomic::{AtomicU64, Ordering},
    },
    time::Duration,
};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    sync::mpsc,
};
use tokio_util::sync::CancellationToken;
pub const UTIL_MCP_SOCKET: &str = "util-mcp.sock";
static IDS: AtomicU64 = AtomicU64::new(1);
fn id() -> String {
    format!(
        "{}-{}",
        chrono::Utc::now().timestamp_millis(),
        IDS.fetch_add(1, Ordering::Relaxed)
    )
}
fn required(v: &Value, key: &str) -> Result<String> {
    let s = v[key].as_str().with_context(|| format!("missing {key}"))?;
    anyhow::ensure!(!s.trim().is_empty(), "{key} must not be empty");
    Ok(s.into())
}
struct Service {
    cwd: PathBuf,
    environment: Mutex<BTreeMap<String, String>>,
    capabilities: Mutex<RuntimeCapabilities>,
    relay: Arc<RelayCell>,
    dispatch: mpsc::Sender<()>,
    cancel: CancellationToken,
    monitors: Mutex<BTreeMap<String, monitor::Monitor>>,
    #[cfg(test)]
    monitor_before_spawn: Mutex<
        Option<(
            tokio::sync::oneshot::Sender<()>,
            std::sync::mpsc::Receiver<()>,
        )>,
    >,
    jobs: Mutex<BTreeMap<String, cron::Job>>,
    wakeup: Mutex<Option<(u64, JoinHandle<()>)>>,
    fetch_cache: web_fetch::FetchCache,
}
struct RuntimeCapabilities {
    harness: HarnessKind,
    github_subscribe: bool,
    subagents: Option<super::subagents::SubagentEndpoint>,
}

impl Service {
    fn deliver_wake(&self, key: &str, text: String) -> bool {
        self.deliver_wake_with_key(&format!("{key}-{}", id()), text)
    }
    fn deliver_wake_with_key(&self, key: &str, text: String) -> bool {
        let key = key.to_owned();
        if let Err(error) = self
            .relay
            .write_blocking(move |relay| relay.deliver_agent_wake(UTIL_MCP_SERVER, &key, text))
        {
            tracing::error!(%error,"utility wake delivery failed");
            return false;
        }
        let _ = self.dispatch.try_send(());
        true
    }
    async fn call(self: &Arc<Self>, req: UtilMcpRpcRequest) -> Result<Value> {
        let endpoint = {
            let capabilities = self.capabilities.lock().unwrap();
            anyhow::ensure!(
                UtilMcpCapabilities::for_launch(
                    capabilities.harness,
                    capabilities.github_subscribe
                )
                .supports_tool(&req.tool),
                "tool is not enabled for this launch"
            );
            capabilities.subagents.clone()
        };
        let a = req.arguments;
        match req.tool.as_str() {
            "gh_subscribe" | "gh_unsubscribe" | "gh_subscriptions" => {
                use mj_core::subagent::SubagentToolAction;
                let action = match req.tool.as_str() {
                    "gh_subscribe" => {
                        let optional =
                            |key: &str| a[key].as_str().filter(|text| !text.trim().is_empty());
                        let (target, query) = (optional("target"), optional("query"));
                        anyhow::ensure!(
                            target.is_some() != query.is_some(),
                            "gh_subscribe needs exactly one of target or query"
                        );
                        SubagentToolAction::SubscribeGithub {
                            target: target.map(str::to_owned),
                            query: query.map(str::to_owned),
                            follow: a["follow"].as_bool().unwrap_or(false),
                        }
                    }
                    "gh_unsubscribe" => SubagentToolAction::UnsubscribeGithub {
                        subscription_id: required(&a, "subscription_id")?,
                    },
                    _ => SubagentToolAction::ListGithubSubscriptions,
                };
                let endpoint = endpoint.context("GitHub subscription endpoint unavailable")?;
                let result = endpoint.execute(action).await?;
                if result.is_error {
                    anyhow::bail!("{}", result.message);
                }
                Ok(serde_json::from_str(&result.message).unwrap_or(Value::String(result.message)))
            }
            "web_fetch" => web_fetch::fetch(&self.fetch_cache, a).await,
            "monitor" => monitor::start(self, a),
            "monitor_stop" => monitor::stop(self, &required(&a, "task_id")?).await,
            "monitor_list" => Ok(monitor::list(self)),
            "cron_create" => cron::create(self, a).await,
            "cron_list" => Ok(
                json!({"jobs":self.jobs.lock().unwrap().values().map(|j|j.view()).collect::<Vec<_>>()}),
            ),
            "cron_delete" => cron::delete(self, &required(&a, "id")?).await,
            "schedule_wakeup" => self.schedule(a, Duration::from_secs(60)),
            _ => anyhow::bail!("unknown tool"),
        }
    }
    fn schedule(self: &Arc<Self>, a: Value, minimum: Duration) -> Result<Value> {
        let stop = a["stop"].as_bool().unwrap_or(false);
        let prepared = if stop {
            None
        } else {
            let delay = a["delay_seconds"]
                .as_i64()
                .context("missing delay_seconds")?;
            Some((delay, required(&a, "prompt")?, required(&a, "reason")?))
        };
        let mut slot = self.wakeup.lock().unwrap();
        let cancelled = slot
            .take()
            .map(|(_, h)| {
                let active = !h.is_finished();
                h.abort();
                usize::from(active)
            })
            .unwrap_or(0);
        let Some((delay, prompt, reason)) = prepared else {
            return Ok(json!({"stopped":true,"cancelled_wakeups":cancelled}));
        };
        let clamped = delay.clamp(60, 3600) as u64;
        let duration = if clamped == 60 {
            minimum
        } else {
            Duration::from_secs(clamped)
        };
        let service = self.clone();
        let generation = IDS.fetch_add(1, Ordering::Relaxed);
        *slot = Some((
            generation,
            mj_core::runtime::spawn(async move {
                tokio::select! {
                    _ = service.cancel.cancelled() => {},
                    _ = tokio::time::sleep(duration) => {
                        loop {
                            {
                                let mut slot = service.wakeup.lock().unwrap();
                                if !slot.as_ref().is_some_and(|(current, _)| *current == generation) { break; }
                                if service.deliver_wake("wakeup", format!("[mj-util wakeup ({reason})]\n{prompt}")) {
                                    slot.take();
                                    break;
                                }
                            }
                            tokio::select! {
                                _ = service.cancel.cancelled() => break,
                                _ = tokio::time::sleep(Duration::from_secs(1)) => {}
                            }
                        }
                    }
                }
            }),
        ));
        Ok(
            json!({"scheduled_for":(chrono::Utc::now()+chrono::Duration::from_std(duration)?).to_rfc3339(),"clamped_delay_seconds":clamped,"was_clamped":delay!=clamped as i64,"noop":a["noop"].as_bool().unwrap_or(false)}),
        )
    }
}
#[derive(Clone)]
pub struct UtilMcpController(Arc<ControllerState>);
struct ControllerState {
    root: PathBuf,
    cwd: PathBuf,
    relay: Arc<RelayCell>,
    dispatch: mpsc::Sender<()>,
    runtime: tokio::runtime::Handle,
    service: Mutex<Option<UtilMcpShutdownGuard>>,
}
pub struct UtilMcpControllerGuard(pub UtilMcpController);
impl Drop for UtilMcpControllerGuard {
    fn drop(&mut self) {
        self.0.0.service.lock().unwrap().take();
    }
}
impl UtilMcpController {
    pub fn new(
        root: PathBuf,
        cwd: PathBuf,
        relay: Arc<RelayCell>,
        dispatch: mpsc::Sender<()>,
        runtime: tokio::runtime::Handle,
    ) -> Self {
        Self(Arc::new(ControllerState {
            root,
            cwd,
            relay,
            dispatch,
            runtime,
            service: Mutex::new(None),
        }))
    }
    pub fn reconcile(
        &self,
        harness: HarnessKind,
        environment: BTreeMap<String, String>,
        github_subscribe: bool,
        subagents: Option<super::subagents::SubagentEndpoint>,
    ) -> Result<bool> {
        let mut slot = self.0.service.lock().unwrap();
        if UtilMcpCapabilities::for_launch(harness, github_subscribe).is_empty() {
            slot.take();
            return Ok(false);
        }
        if let Some(guard) = slot.as_ref() {
            guard.update_runtime(harness, environment, github_subscribe, subagents);
        } else {
            *slot = Some(start_service(
                &self.0.root,
                self.0.cwd.clone(),
                environment,
                harness,
                github_subscribe,
                subagents,
                self.0.relay.clone(),
                self.0.dispatch.clone(),
                &self.0.runtime,
            )?);
        }
        Ok(true)
    }
}

pub struct UtilMcpShutdownGuard {
    service: Arc<Service>,
    listener: JoinHandle<()>,
    socket: Mutex<Option<mj_core::local_sockets::SocketGuard>>,
}
impl UtilMcpShutdownGuard {
    pub fn update_runtime(
        &self,
        harness: HarnessKind,
        environment: BTreeMap<String, String>,
        github_subscribe: bool,
        subagents: Option<super::subagents::SubagentEndpoint>,
    ) {
        *self.service.environment.lock().unwrap() = environment;
        *self.service.capabilities.lock().unwrap() = RuntimeCapabilities {
            harness,
            github_subscribe,
            subagents,
        };
    }
    pub fn shutdown(&self) {
        self.service.cancel.cancel();
        if let Some((_, task)) = self.service.wakeup.lock().unwrap().take() {
            task.abort();
        }
        for job in self.service.jobs.lock().unwrap().values() {
            job.task.abort();
        }
        self.listener.abort();
        self.socket.lock().unwrap().take();
    }
}
impl Drop for UtilMcpShutdownGuard {
    fn drop(&mut self) {
        self.shutdown();
    }
}
#[cfg(test)]
pub fn start_util_mcp_service(
    worker_root: &Path,
    cwd: PathBuf,
    environment: BTreeMap<String, String>,
    harness: HarnessKind,
    relay: Arc<RelayCell>,
    dispatch_wake: mpsc::Sender<()>,
    runtime: &tokio::runtime::Handle,
) -> Result<UtilMcpShutdownGuard> {
    start_service(
        worker_root,
        cwd,
        environment,
        harness,
        false,
        None,
        relay,
        dispatch_wake,
        runtime,
    )
}
#[allow(clippy::too_many_arguments)] // Service startup parameters.
fn start_service(
    worker_root: &Path,
    cwd: PathBuf,
    environment: BTreeMap<String, String>,
    harness: HarnessKind,
    github_subscribe: bool,
    subagents: Option<super::subagents::SubagentEndpoint>,
    relay: Arc<RelayCell>,
    dispatch_wake: mpsc::Sender<()>,
    runtime: &tokio::runtime::Handle,
) -> Result<UtilMcpShutdownGuard> {
    let path = worker_root.join(UTIL_MCP_SOCKET);
    match std::fs::remove_file(&path) {
        Ok(()) => {}
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e.into()),
    }
    let _entered = runtime.enter();
    let (listener, socket) = mj_core::local_sockets::bind_owned_local_listener(&path)?;
    let service = Arc::new(Service {
        cwd,
        environment: Mutex::new(environment),
        capabilities: Mutex::new(RuntimeCapabilities {
            harness,
            github_subscribe,
            subagents,
        }),
        relay,
        dispatch: dispatch_wake,
        cancel: CancellationToken::new(),
        monitors: Mutex::new(BTreeMap::new()),
        #[cfg(test)]
        monitor_before_spawn: Mutex::new(None),
        jobs: Mutex::new(BTreeMap::new()),
        wakeup: Mutex::new(None),
        fetch_cache: web_fetch::FetchCache::default(),
    });
    let s = service.clone();
    let task = mj_core::runtime::spawn_on(runtime, async move {
        let mut clients = tokio::task::JoinSet::new();
        loop {
            tokio::select! {
                _=s.cancel.cancelled()=>break,
                result=clients.join_next(),if !clients.is_empty()=>{if let Some(Err(error))=result {tracing::error!(%error,"utility client task failed");}},
                result=listener.accept_pending()=>match result {
                    Ok(pending)=>{let s=s.clone();clients.spawn(async move {
                        let result=async {
                            let stream = pending.finish().await?;
                            let (read,mut write)=stream.into_split();let mut line=String::new();
                            BufReader::new(read).read_line(&mut line).await?;
                            let req:UtilMcpRpcRequest=serde_json::from_str(&line)?;
                            let result=s.call(req).await;
                            let response=match result {Ok(v)=>UtilMcpRpcResponse{ok:true,result:Some(v),error:None},Err(e)=>UtilMcpRpcResponse{ok:false,result:None,error:Some(format!("{e:#}"))}};
                            let mut bytes=serde_json::to_vec(&response)?;bytes.push(b'\n');write.write_all(&bytes).await?;
                            Ok::<_,anyhow::Error>(())
                        }.await;
                        if let Err(error)=result {tracing::warn!(%error,"utility RPC failed");}
                    });},
                    Err(error)=>{tracing::error!(%error,"utility accept failed");break;}
                }
            }
        }
    });
    Ok(UtilMcpShutdownGuard {
        service,
        listener: task,
        socket: Mutex::new(Some(socket)),
    })
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;
    async fn rpc(path: &Path, tool: &str, arguments: Value) -> Value {
        let stream = tokio::net::UnixStream::connect(path).await.unwrap();
        let (r, mut w) = stream.into_split();
        let mut bytes = serde_json::to_vec(&UtilMcpRpcRequest {
            tool: tool.into(),
            arguments,
        })
        .unwrap();
        bytes.push(b'\n');
        w.write_all(&bytes).await.unwrap();
        let mut line = String::new();
        BufReader::new(r).read_line(&mut line).await.unwrap();
        let v: Value = serde_json::from_str(&line).unwrap();
        assert_eq!(v["ok"], true, "{v}");
        v["result"].clone()
    }
    #[tokio::test]
    async fn gh_subscribe_takes_exactly_one_of_target_and_query() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
        ));
        let (tx, _rx) = mpsc::channel(100);
        let controller = UtilMcpController::new(
            root.path().into(),
            root.path().into(),
            relay,
            tx,
            tokio::runtime::Handle::current(),
        );
        let _guard = UtilMcpControllerGuard(controller.clone());
        let endpoint = super::super::subagents::SubagentEndpoint::open(root.path()).unwrap();
        assert!(
            controller
                .reconcile(HarnessKind::Claude, BTreeMap::new(), true, Some(endpoint))
                .unwrap()
        );
        let service = controller
            .0
            .service
            .lock()
            .unwrap()
            .as_ref()
            .unwrap()
            .service
            .clone();
        for arguments in [
            json!({}),
            json!({"target": " ", "query": ""}),
            json!({"target": "#1", "query": "is:issue"}),
        ] {
            let error = service
                .call(UtilMcpRpcRequest {
                    tool: "gh_subscribe".into(),
                    arguments: arguments.clone(),
                })
                .await
                .unwrap_err();
            assert_eq!(
                error.to_string(),
                "gh_subscribe needs exactly one of target or query",
                "{arguments}"
            );
        }
        let error = service
            .call(UtilMcpRpcRequest {
                tool: "gh_unsubscribe".into(),
                arguments: json!({}),
            })
            .await
            .unwrap_err();
        assert!(error.to_string().contains("missing subscription_id"));
    }
    #[tokio::test]
    async fn util_mcp_controller_reconciles_harness_and_environment() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
        ));
        let (tx, _rx) = mpsc::channel(100);
        let controller = UtilMcpController::new(
            root.path().into(),
            root.path().into(),
            relay,
            tx,
            tokio::runtime::Handle::current(),
        );
        let guard = UtilMcpControllerGuard(controller.clone());
        assert!(
            !controller
                .reconcile(HarnessKind::Claude, BTreeMap::new(), false, None)
                .unwrap()
        );
        assert!(
            controller
                .reconcile(HarnessKind::Codex, std::env::vars().collect(), false, None)
                .unwrap()
        );
        let service = controller
            .0
            .service
            .lock()
            .unwrap()
            .as_ref()
            .unwrap()
            .service
            .clone();
        let error = service
            .call(UtilMcpRpcRequest {
                tool: "gh_subscribe".into(),
                arguments: json!({"target":"#42"}),
            })
            .await
            .unwrap_err();
        assert!(error.to_string().contains("not enabled"));
        let path = root.path().join(UTIL_MCP_SOCKET);
        rpc(&path, "monitor_list", json!({})).await;
        assert!(
            controller
                .reconcile(
                    HarnessKind::Muse,
                    BTreeMap::from([("MARKER".into(), "updated".into())]),
                    false,
                    None
                )
                .unwrap()
        );
        {
            let active = controller.0.service.lock().unwrap();
            let service = &active.as_ref().unwrap().service;
            assert_eq!(
                service.capabilities.lock().unwrap().harness,
                HarnessKind::Muse
            );
            assert_eq!(
                service.environment.lock().unwrap().get("MARKER").unwrap(),
                "updated"
            );
        }
        assert!(
            !controller
                .reconcile(HarnessKind::Claude, BTreeMap::new(), false, None)
                .unwrap()
        );
        assert!(!path.exists());
        assert!(
            controller
                .reconcile(HarnessKind::Codex, std::env::vars().collect(), false, None)
                .unwrap()
        );
        drop(guard);
        assert!(!path.exists());
    }

    #[tokio::test]
    async fn util_mcp_socket_timers_session_cron_and_monitor_pipes() {
        let root = tempfile::tempdir().unwrap();
        let relay = Arc::new(RelayCell::new(
            crate::relay::DurableRelay::open(root.path(), "test-session", "test").unwrap(),
        ));
        let (tx, mut rx) = mpsc::channel(100);
        let start = || {
            start_util_mcp_service(
                root.path(),
                root.path().into(),
                std::env::vars().collect(),
                HarnessKind::Codex,
                relay.clone(),
                tx.clone(),
                &tokio::runtime::Handle::current(),
            )
            .unwrap()
        };
        let guard = start();
        let path = root.path().join(UTIL_MCP_SOCKET);
        let _job = rpc(
            &path,
            "cron_create",
            json!({"cron":"0 0 29 2 *","prompt":"leap"}),
        )
        .await;
        let (ordinal, digest) = relay
            .read(|state| (state.latest_ordinal(), state.latest_digest().to_owned()))
            .await;
        guard
            .service
            .schedule(
                json!({"delay_seconds":60,"prompt":"replaced","reason":"test"}),
                Duration::from_millis(30),
            )
            .unwrap();
        guard
            .service
            .schedule(
                json!({"delay_seconds":60,"prompt":"kept","reason":"test"}),
                Duration::from_millis(5),
            )
            .unwrap();
        tokio::time::timeout(Duration::from_secs(2), rx.recv())
            .await
            .unwrap()
            .unwrap();
        let events = relay
            .read(move |relay| relay.events_after(ordinal, &digest))
            .await
            .unwrap();
        let encoded = serde_json::to_string(&events).unwrap();
        assert!(encoded.contains("kept"));
        assert!(!encoded.contains("replaced"));
        assert!(encoded.contains("\"wake\":true"));
        rpc(&path, "schedule_wakeup", json!({"stop":true})).await;
        assert_eq!(
            rpc(&path, "cron_list", json!({})).await["jobs"]
                .as_array()
                .unwrap()
                .len(),
            1
        );
        let monitor=rpc(&path,"monitor",json!({"description":"pipes","command":"head -c 131072 /dev/zero & head -c 131072 /dev/zero >&2; wait"})).await;
        tokio::time::timeout(Duration::from_secs(10), async {
            while guard
                .service
                .monitors
                .lock()
                .unwrap()
                .contains_key(monitor["task_id"].as_str().unwrap())
            {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
        drop(guard);
        let guard = start();
        assert!(
            rpc(&path, "cron_list", json!({})).await["jobs"]
                .as_array()
                .unwrap()
                .is_empty()
        );
        let m = rpc(
            &path,
            "monitor",
            json!({"description":"timeout","command":"sleep 30","timeout_ms":5}),
        )
        .await;
        let task = m["task_id"].as_str().unwrap();
        tokio::time::timeout(Duration::from_secs(3), async {
            while guard.service.monitors.lock().unwrap().contains_key(task) {
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
    }
}
