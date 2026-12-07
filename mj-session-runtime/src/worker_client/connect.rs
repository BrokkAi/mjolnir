use super::*;

impl RelayClient {
    pub async fn connect(spec: &CommandSpec, expected_session_id: &str) -> Result<Self> {
        Self::connect_with_timeouts(
            spec,
            expected_session_id,
            RELAY_RPC_TIMEOUT,
            RELAY_HANDSHAKE_TIMEOUT,
        )
        .await
    }

    #[cfg(all(test, unix))]
    pub async fn connect_with_timeout(
        spec: &CommandSpec,
        expected_session_id: &str,
        request_timeout: Duration,
    ) -> Result<Self> {
        Self::connect_with_timeouts(spec, expected_session_id, request_timeout, request_timeout)
            .await
    }

    /// Start a relay proxy and complete its handshake, retrying while the
    /// remote `sshd` is turning fresh connections away before authentication,
    /// and while the worker has not bound its control socket yet.
    ///
    /// The whole daemon reconnects at once after a restart, which is exactly
    /// when a host at its `MaxStartups` ceiling drops the surplus. Those
    /// rejections say nothing about the worker, so escalating one to worker
    /// recovery would destroy a healthy session. A worker that was started
    /// moments ago has usually not bound its socket yet; that is routine too,
    /// as long as the socket appears within [`WORKER_SOCKET_RETRY_DELAYS`].
    pub async fn connect_with_timeouts(
        spec: &CommandSpec,
        expected_session_id: &str,
        request_timeout: Duration,
        handshake_timeout: Duration,
    ) -> Result<Self> {
        let purpose = format!("{} for session {expected_session_id}", spec.purpose);
        let mut refusals = mj_core::targets::SshRefusalRetry::for_command(spec);
        let mut socket_waits = 0;
        loop {
            let outcome = Self::connect_attempt(
                spec,
                expected_session_id,
                request_timeout,
                handshake_timeout,
                refusals.walk(),
            )
            .await;
            let (error, retry) = match outcome {
                Ok(client) => return Ok(client),
                Err(ConnectFailure { error, retry: None }) => return Err(error),
                Err(ConnectFailure {
                    error,
                    retry: Some(retry),
                }) => (error, retry),
            };
            let delay = match retry {
                // The shared routine every refused ssh command uses decides
                // the wait and the logging: a MaxSessions refusal is routine
                // while sessions start and goes to debug, one before
                // authentication stays a warning (R7-1). A refusal that lasts
                // its time bound fails the connect with the error naming its
                // causes; the caller that no longer wants the worker ends the
                // retries sooner by dropping this future.
                ConnectRetry::Refused {
                    refusal,
                    stderr,
                    walks_on,
                } => {
                    let destination = spec.ssh_destination.as_deref().unwrap_or_default();
                    match refusals.next(refusal, walks_on, destination, &purpose, &stderr) {
                        Ok(delay) => delay,
                        Err(persisted) => return Err(error.context(persisted)),
                    }
                }
                ConnectRetry::SocketMissing => {
                    let Some(&delay) = WORKER_SOCKET_RETRY_DELAYS.get(socket_waits) else {
                        tracing::debug!(
                            session_id = %expected_session_id,
                            purpose = %purpose,
                            operation = "hello",
                            attempts = socket_waits + 1,
                            error = format!("{error:#}"),
                            "the worker's control socket is still missing; giving up on this connection"
                        );
                        return Err(error);
                    };
                    socket_waits += 1;
                    // The session ran, so its shard accepted it: only a
                    // refusal advances the walk. The retry starts on the same
                    // shard instead of visiting, and maybe opening, another.
                    refusals.walk().retry_last_shard();
                    tracing::debug!(
                        session_id = %expected_session_id,
                        purpose = %purpose,
                        attempt = socket_waits,
                        delay_ms = delay.as_millis() as u64,
                        "the worker has not bound its control socket yet; retrying"
                    );
                    delay
                }
            };
            tokio::time::sleep(delay).await;
        }
    }

    /// One proxy launch and handshake.
    ///
    /// When the proxy runs over a shared SSH connection, a session is leased
    /// first (opening a master if needed) and kept for the life of the
    /// proxy.
    pub async fn connect_attempt(
        spec: &CommandSpec,
        expected_session_id: &str,
        request_timeout: Duration,
        handshake_timeout: Duration,
        walk: &mut mj_core::targets::SshWalk,
    ) -> std::result::Result<Self, ConnectFailure> {
        if spec.ssh_destination.is_none() {
            return Self::spawn_and_handshake(
                spec,
                expected_session_id,
                request_timeout,
                handshake_timeout,
                None,
            )
            .await;
        }
        let requested_bulk = spec.ssh_bulk_variant();
        let requested = spec.clone();
        let executor =
            crate::targets::CancellableProcessExecutor::with_timeout(SSH_MASTER_OPEN_TIMEOUT);
        let _cancel_preparation = executor.cancel_on_drop();
        let mut walked = std::mem::take(walk);
        let prepared = mj_core::runtime::spawn_blocking(move || {
            let prepared = requested
                .open_ssh_session(&executor, &mut walked)
                .map(mj_core::targets::SessionCommand::into_parts);
            (prepared, walked)
        })
        .await;
        let prepared = prepared.map(|(prepared, walked)| {
            *walk = walked;
            prepared
        });
        let (spec, lease) = match prepared {
            Ok(Ok(prepared)) => prepared,
            Ok(Err(error)) => {
                return Err(ConnectFailure::plain(
                    error.context("open the SSH session for the relay proxy"),
                ));
            }
            Err(error) => {
                return Err(ConnectFailure::plain(anyhow!(
                    "SSH session preparation for the relay proxy failed: {error}"
                )));
            }
        };
        let mut client = Self::spawn_and_handshake(
            &spec,
            expected_session_id,
            request_timeout,
            handshake_timeout,
            lease,
        )
        .await?;
        client.bulk_spec = requested_bulk;
        Ok(client)
    }

    pub async fn spawn_and_handshake(
        spec: &CommandSpec,
        expected_session_id: &str,
        request_timeout: Duration,
        handshake_timeout: Duration,
        ssh_session: Option<SshSessionLease>,
    ) -> std::result::Result<Self, ConnectFailure> {
        let proxy::ProxyStdio {
            child,
            stdin: input,
            stdout: output,
            stderr: errors,
        } = proxy::spawn_session_proxy(spec, ssh_session.as_ref())
            .await
            .map_err(|error| {
                tracing::debug!(
                    session_id = %expected_session_id,
                    operation = "connect",
                    purpose = %spec.purpose,
                    error = %format!("{error:#}"),
                    "could not start relay proxy"
                );
                // A local launch whose program is absent can never reach a
                // worker: a local bare session's proxy is the worker binary
                // in its root, so no worker can answer. That is the same
                // transport death as a proxy that exits during hello.
                if crate::streamed_child::is_missing_program(&error) {
                    error.context(RelayTransportDead::new(format!(
                        "relay proxy program {} is missing",
                        spec.program
                    )))
                } else {
                    error
                }
            })?;
        let stderr_tail: ProxyStderrTail = Default::default();
        let draining = Some({
            let purpose = spec.purpose.clone();
            let session_id = expected_session_id.to_owned();
            let tail = stderr_tail.clone();
            mj_core::runtime::spawn(drain_proxy_stderr(errors, purpose, session_id, tail))
        });
        let mut nonce_bytes = [0_u8; 8];
        getrandom::fill(&mut nonce_bytes).map_err(|error| {
            let error = anyhow!("generate relay request nonce: {error}");
            tracing::warn!(
                session_id = %expected_session_id,
                operation = "connect",
                error = %error,
                "could not initialize relay request nonce"
            );
            error
        })?;
        let mut client = Self {
            bulk_spec: None,
            child: Some(child),
            input: Some(input),
            output: BufReader::new(output),
            request_timeout,
            adoption_wait_progress: None,
            abandoned: None,
            next_request: 1,
            connection_nonce: u64::from_le_bytes(nonce_bytes),
            protocol_version: RELAY_PROTOCOL_VERSION,
            // Keep the expected identity from process creation onward so a
            // handshake failure and the dropped proxy that follows it remain
            // attributable even when Hello never returns a session ID.
            session_id: expected_session_id.to_owned(),
            relay_version: String::new(),
            worker_build: None,
            latest_ordinal: 0,
            latest_digest: RELAY_EVENT_GENESIS_DIGEST.to_owned(),
            subagent_acknowledged: None,
            subagent_queue: BTreeMap::new(),
            subagent_peer_accepted: BTreeSet::new(),
            subagent_publication: None,
            known_state: None,
            handshake_complete: false,
            ssh_session,
        };
        match client
            .complete_handshake(expected_session_id, handshake_timeout)
            .await
        {
            Ok(()) => {
                client.handshake_complete = true;
                // The drain task keeps logging for the life of the connection.
                Ok(client)
            }
            Err(error) => {
                // Read the proxy's exit status before killing it: a connection
                // the server dropped has already exited 255, and that status
                // is what separates a refused connection from a broken worker.
                let status = match client.child.as_mut() {
                    Some(child) => {
                        match tokio::time::timeout(RELAY_PROXY_DETACH_GRACE, child.wait()).await {
                            Ok(Ok(status)) => status.code(),
                            // Still running, or unwaitable. Stop the proxy so
                            // it closes stderr; otherwise a proxy that is
                            // merely slow would hold the drain task open past
                            // its grace period and the tail would be lost. The
                            // child stays in place so dropping `client` reaps
                            // it as usual.
                            _ => {
                                let _ = child.start_kill();
                                None
                            }
                        }
                    }
                    None => None,
                };
                let tail = Self::proxy_stderr_tail(draining, &stderr_tail).await;
                let stderr = tail.join("\n");
                // Only an SSH launch can be turned away by the transport, and a
                // session whose command printed the start marker has started:
                // its exit 255 is a failure of the worker, not a refusal.
                let refusal = spec
                    .ssh_destination
                    .as_ref()
                    .and(status)
                    .and_then(|status| match &client.ssh_session {
                        Some(lease) => lease.gate().refusal(status, &stderr),
                        None => ssh_refusal(status, &stderr),
                    });
                // The lease tells the ledger what the refusal means: a dead
                // master is rechecked, and a full one sends the next attempt
                // down the walk to another master.
                let walks_on = match (refusal, &client.ssh_session) {
                    (Some(refusal), Some(lease)) => lease.note_refusal(refusal),
                    _ => false,
                };
                let error = Self::attach_proxy_stderr(error, tail);
                let retry = match refusal {
                    Some(refusal) => Some(ConnectRetry::Refused {
                        refusal,
                        stderr,
                        walks_on,
                    }),
                    None if status.is_some() && worker_socket_missing(&stderr) => {
                        Some(ConnectRetry::SocketMissing)
                    }
                    None => None,
                };
                match retry {
                    // A launch that will be retried is logged by the retry.
                    // Its proxy has exited and was reaped above, so dropping
                    // `client` must not report that exit as a second warning.
                    Some(_) => drop(client.child.take()),
                    // Anything else is a failure of this proxy or its worker.
                    None => log_relay_client_failure(&client, "hello", "relay-hello", &error),
                }
                Err(ConnectFailure { error, retry })
            }
        }
    }

    /// Collect the proxy's trailing stderr.
    ///
    /// The caller has already waited for the proxy or killed it, so the drain
    /// normally reaches EOF at once. The grace period covers the case it
    /// cannot: a grandchild that inherited stderr keeps the pipe open for as
    /// long as it lives. Either way the lines already read are returned, since
    /// the drain publishes them as it goes.
    pub async fn proxy_stderr_tail(
        draining: Option<mj_core::runtime::JoinHandle<()>>,
        tail: &ProxyStderrTail,
    ) -> Vec<String> {
        if let Some(handle) = draining
            && tokio::time::timeout(RELAY_PROXY_DETACH_GRACE, handle)
                .await
                .is_err()
        {
            tracing::debug!("relay proxy stderr is still open; reporting the lines read so far");
        }
        tail.lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .cloned()
            .collect()
    }

    /// Attach the proxy's own stderr tail to a failed connect. The proxy
    /// explains failures the controller cannot see any other way, such as a
    /// worker socket path longer than `sun_path`.
    pub fn attach_proxy_stderr(error: anyhow::Error, lines: Vec<String>) -> anyhow::Error {
        if lines.is_empty() {
            return error;
        }
        tracing::debug!(stderr = %lines.join("\n"), "failed relay proxy stderr");
        let headline = lines.iter().find_map(|line| line.strip_prefix("Error: "));
        let cause = lines.iter().rev().find_map(|line| {
            let (number, cause) = line.trim().split_once(": ")?;
            (!number.is_empty() && number.bytes().all(|byte| byte.is_ascii_digit()))
                .then_some(cause)
        });
        let summary = match (headline, cause) {
            (Some(headline), Some(cause)) => format!("{headline}: {cause}"),
            (Some(headline), None) => headline.to_owned(),
            (None, Some(cause)) => cause.to_owned(),
            (None, None) => lines.first().expect("nonempty stderr").trim().to_owned(),
        };
        error.context(format!("relay proxy: {summary}"))
    }

    /// Exchange `Hello` and record what the relay negotiated.
    pub async fn complete_handshake(
        &mut self,
        expected_session_id: &str,
        handshake_timeout: Duration,
    ) -> Result<()> {
        let response = self
            .call_hello(
                RelayRequest::Hello {
                    controller_version: env!("CARGO_PKG_VERSION").to_owned(),
                    supported: RelayVersionRange::CURRENT,
                },
                handshake_timeout,
            )
            .await?;
        let RelayResponsePayload::Hello {
            negotiated,
            relay_version,
            session_id,
            worker_build,
        } = response
        else {
            bail!("relay returned an unexpected hello response");
        };
        if session_id != expected_session_id {
            bail!("relay belongs to session {session_id}, not {expected_session_id}");
        }
        if !RelayVersionRange::CURRENT.contains(negotiated) {
            bail!(
                "relay negotiated unsupported protocol {negotiated}; this controller supports {}-{}",
                RELAY_MIN_PROTOCOL_VERSION,
                RELAY_PROTOCOL_VERSION
            );
        }
        self.protocol_version = negotiated;
        self.session_id = session_id;
        self.relay_version = relay_version;
        self.worker_build = worker_build;
        Ok(())
    }
}

/// Whether a relay proxy that exited during hello found no control socket to
/// connect to. The worker's proxy reports a failed connect as "connect worker
/// socket <path>" (`mj-worker`'s `proxy`), and a socket file that does not
/// exist yet as ENOENT, or remains after a stopped worker as ECONNREFUSED.
fn worker_socket_missing(stderr: &str) -> bool {
    stderr.contains("connect worker socket")
        && (stderr.contains("No such file or directory") || stderr.contains("Connection refused"))
}
