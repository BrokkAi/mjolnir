use super::*;

impl RelayClient {
    /// Capture committed work against the worker's push-review base.
    pub async fn capture_review_delta(
        &mut self,
        role: Option<&str>,
        repositories: Option<Vec<std::path::PathBuf>>,
        default_base: bool,
    ) -> Result<Vec<mj_core::relay::RepoDelta>> {
        if self.protocol_version < mj_core::relay::RELAY_PUSH_REVIEW_PROTOCOL {
            anyhow::bail!("the session's worker predates push review; restart the session");
        }
        if repositories.is_some()
            && self.protocol_version < mj_core::relay::RELAY_WORKTREE_REVIEW_PROTOCOL
        {
            anyhow::bail!("the session's worker predates worktree review; restart the session");
        }
        let request = self.reviewer_request(
            role,
            ReviewerRequest::CaptureDelta {
                baselines: std::collections::BTreeMap::new(),
                scope: mj_core::relay::CaptureScope::PushableCommits,
                repositories,
                default_base,
            },
        )?;
        match self
            .call_with_timeout(request, REVIEW_CAPTURE_TIMEOUT)
            .await?
        {
            RelayResponsePayload::ReviewDelta { repositories } => Ok(repositories),
            _ => bail!("relay returned an unexpected review capture response"),
        }
    }

    pub async fn record_reviewed(
        &mut self,
        role: Option<&str>,
        trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
        stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    ) -> Result<()> {
        let request =
            self.reviewer_request(role, ReviewerRequest::RecordReviewed { trees, stacked })?;
        match self
            .call_with_timeout(request, REVIEW_CAPTURE_TIMEOUT)
            .await?
        {
            RelayResponsePayload::ReviewBaselineAdvanced => Ok(()),
            _ => bail!("relay returned an unexpected reviewed-tree response"),
        }
    }

    /// Record trees as overridden: a push of them is allowed, but they do not
    /// become the base of the next push review.
    pub async fn record_overridden(
        &mut self,
        role: Option<&str>,
        trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
        stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    ) -> Result<()> {
        let request =
            self.reviewer_request(role, ReviewerRequest::RecordOverridden { trees, stacked })?;
        anyhow::ensure!(
            request.supported_at(self.protocol_version),
            "the session's worker predates overridden-tree records; restart the session"
        );
        match self
            .call_with_timeout(request, REVIEW_CAPTURE_TIMEOUT)
            .await?
        {
            RelayResponsePayload::ReviewBaselineAdvanced => Ok(()),
            _ => bail!("relay returned an unexpected overridden-tree response"),
        }
    }

    /// Make a reviewed or overridden commit the base of the next push review.
    pub async fn set_review_base(
        &mut self,
        role: Option<&str>,
        path: Option<std::path::PathBuf>,
        commit: String,
    ) -> Result<(std::path::PathBuf, String, String, bool)> {
        let request =
            self.reviewer_request(role, ReviewerRequest::SetReviewBase { path, commit })?;
        anyhow::ensure!(
            request.supported_at(self.protocol_version),
            "the session's worker predates set_baseline; restart the session"
        );
        match self
            .call_with_timeout(request, REVIEW_CAPTURE_TIMEOUT)
            .await?
        {
            RelayResponsePayload::ReviewBaseSet {
                root,
                commit,
                tree,
                changed,
            } => Ok((root, commit, tree, changed)),
            _ => bail!("relay returned an unexpected review base response"),
        }
    }

    /// Name the repository roots `paths` select, with no capture and no ref
    /// written.
    pub async fn resolve_repositories(
        &mut self,
        role: Option<&str>,
        paths: Vec<std::path::PathBuf>,
    ) -> Result<Vec<std::path::PathBuf>> {
        let request =
            self.reviewer_request(role, ReviewerRequest::ResolveRepositories { paths })?;
        anyhow::ensure!(
            request.supported_at(self.protocol_version),
            "the session's worker cannot resolve repositories; restart the session"
        );
        match self
            .call_with_timeout(request, REVIEW_CAPTURE_TIMEOUT)
            .await?
        {
            RelayResponsePayload::ReviewRepositories { roots } => Ok(roots),
            _ => bail!("relay returned an unexpected repository resolution response"),
        }
    }

    /// Wraps a reviewer action, refusing it on a worker too old to know what a
    /// reviewer is rather than sending a method it would reject as unknown.
    pub fn reviewer_request(
        &self,
        role: Option<&str>,
        request: ReviewerRequest,
    ) -> Result<RelayRequest> {
        let request = RelayRequest::Reviewer {
            role: role.map(str::to_owned),
            request,
        };
        Ok(request)
    }

    /// Answer an ACP form over the live relay connection. User-entered content
    /// is intentionally excluded from the relay's durable command path.
    pub async fn respond_elicitation(
        &mut self,
        elicitation_id: String,
        response: ElicitationResponse,
    ) -> Result<()> {
        let request = RelayRequest::RespondElicitation {
            elicitation_id: elicitation_id.clone(),
            response,
        };
        match self.call(request).await? {
            RelayResponsePayload::ElicitationResolved {
                elicitation_id: resolved,
            } if resolved == elicitation_id => Ok(()),
            RelayResponsePayload::ElicitationResolved {
                elicitation_id: resolved,
            } => bail!("relay resolved elicitation {resolved:?}, expected {elicitation_id:?}"),
            _ => bail!("relay returned an unexpected elicitation response"),
        }
    }

    /// Ask the live worker to stop one process-local background task.
    pub async fn stop_background_task(&mut self, background_task_id: String) -> Result<()> {
        let request = RelayRequest::StopBackgroundTask {
            background_task_id: background_task_id.clone(),
        };
        match self.call(request).await? {
            RelayResponsePayload::BackgroundTaskStopRequested {
                background_task_id: stopped,
            } if stopped == background_task_id => Ok(()),
            RelayResponsePayload::BackgroundTaskStopRequested {
                background_task_id: stopped,
            } => {
                bail!("relay stopped background task {stopped:?}, expected {background_task_id:?}")
            }
            _ => bail!("relay returned an unexpected background task stop response"),
        }
    }

    /// Wait until the worker's latest event or state digest differs from
    /// these, or this connection's sub-agent queue has unpolled changes, or
    /// [`mj_core::relay::RELAY_CHANGE_WAIT_BOUND`] passes. Protocol 58. The
    /// timeout adds the ordinary request time to the worker's hold.
    pub async fn wait_for_change(
        &mut self,
        after_ordinal: u64,
        state_digest: Option<String>,
    ) -> Result<ObservedChange> {
        match self
            .call_with_timeout(
                RelayRequest::WaitForChange {
                    after_ordinal,
                    state_digest,
                },
                mj_core::relay::RELAY_CHANGE_WAIT_BOUND + self.request_timeout,
            )
            .await?
        {
            RelayResponsePayload::ChangeObserved {
                latest_ordinal,
                state_digest,
                subagent_queue_changed,
                guardian_queue_changed,
                git_refs_changed,
            } => Ok(ObservedChange {
                latest_ordinal,
                state_digest,
                subagent_queue_changed,
                guardian_queue_changed,
                git_refs_changed,
            }),
            _ => bail!("relay returned an unexpected change-wait response"),
        }
    }

    /// Durably claim queued sub-agent requests before executing them.
    ///
    /// A claim the worker no longer holds means the request was withdrawn
    /// between the queue page and this call; the caller must not execute it.
    pub async fn claim_subagent_requests(
        &mut self,
        request_ids: Vec<String>,
    ) -> Result<(
        Vec<String>,
        Vec<String>,
        Option<Vec<String>>,
        std::collections::BTreeMap<String, String>,
    )> {
        let payload = self
            .call(RelayRequest::ClaimSubagentRequests { request_ids })
            .await?;
        let RelayResponsePayload::SubagentRequestsClaimed {
            claimed,
            peer_accepted_request_ids,
            peer_may_have_delivered_request_ids,
            peer_event_keys,
        } = payload
        else {
            bail!("relay returned an unexpected sub-agent claim response");
        };
        Ok((
            claimed,
            peer_accepted_request_ids,
            peer_may_have_delivered_request_ids,
            peer_event_keys,
        ))
    }

    pub async fn subagent_requests(&mut self) -> Result<SubagentQueueSnapshot> {
        if self.protocol_version >= mj_core::relay::RELAY_SUBAGENT_FEED_PROTOCOL {
            use mj_core::subagent::SubagentQueueChange;
            loop {
                let payload = self
                    .call(RelayRequest::PollSubagentQueue {
                        acknowledged: self.subagent_acknowledged,
                    })
                    .await?;
                let RelayResponsePayload::SubagentQueue { page } = payload else {
                    bail!("relay returned an unexpected sub-agent queue page");
                };
                anyhow::ensure!(
                    self.subagent_acknowledged
                        .is_none_or(|previous| page.sequence > previous),
                    "sub-agent queue page did not advance"
                );
                let peer_accepted = page
                    .peer_accepted_request_ids
                    .into_iter()
                    .collect::<BTreeSet<_>>();
                if peer_accepted != self.subagent_peer_accepted {
                    self.subagent_peer_accepted = peer_accepted;
                    self.subagent_publication = None;
                }
                if !page.changes.is_empty() {
                    self.subagent_publication = None;
                }
                for change in page.changes {
                    let id = change.request_id().to_owned();
                    match change {
                        SubagentQueueChange::Retired { .. } => {
                            self.subagent_queue.remove(&id);
                        }
                        _ => {
                            self.subagent_queue.insert(id, change);
                        }
                    }
                }
                self.subagent_acknowledged = Some(page.sequence);
                if !page.has_more {
                    break;
                }
                tokio::task::yield_now().await;
            }
            return Ok(self
                .subagent_publication
                .get_or_insert_with(|| {
                    let mut requests = Vec::new();
                    let mut completions = Vec::new();
                    for entry in self.subagent_queue.values() {
                        match entry {
                            SubagentQueueChange::Request(request) => requests.push(request.clone()),
                            SubagentQueueChange::Completed(receipt) => {
                                completions.push(receipt.clone())
                            }
                            SubagentQueueChange::Retired { .. } => {
                                unreachable!("retirement removes the entry")
                            }
                        }
                    }
                    (
                        requests.into(),
                        completions.into(),
                        self.subagent_peer_accepted.clone().into(),
                    )
                })
                .clone());
        }
        let request = RelayRequest::SubagentRequests;
        if !request.supported_at(self.protocol_version) {
            return Ok((Default::default(), Default::default(), Default::default()));
        }
        match self.call(request).await {
            Ok(RelayResponsePayload::SubagentRequests { requests, results }) => {
                let completions = results
                    .iter()
                    .map(mj_core::subagent::SubagentCompletion::from)
                    .collect::<Vec<_>>();
                let changed = self.subagent_publication.as_ref().is_none_or(
                    |(before_requests, before_completions, before_peer_accepted)| {
                        **before_requests != requests
                            || **before_completions != completions
                            || !before_peer_accepted.is_empty()
                    },
                );
                if changed {
                    self.subagent_publication =
                        Some((requests.into(), completions.into(), BTreeSet::new().into()));
                }
                Ok(self
                    .subagent_publication
                    .as_ref()
                    .expect("legacy queue was published")
                    .clone())
            }
            Ok(_) => bail!("relay returned an unexpected sub-agent request response"),
            // The worker refuses this only while its harness preparation is
            // pending or has failed. The harness and its MCP server are not
            // running then, so no request can exist. Failing here would make
            // the session unsyncable, and so impossible to suspend or close;
            // the preparation failure stays visible in the worker's state.
            Err(error)
                if error
                    .downcast_ref::<RelayRejected>()
                    .is_some_and(|rejected| rejected.0.code == RelayErrorCode::InvalidState) =>
            {
                Ok((Default::default(), Default::default(), Default::default()))
            }
            Err(error) => Err(error),
        }
    }

    pub async fn set_operator_away(
        &mut self,
        presence: mj_core::state::OperatorPresence,
    ) -> Result<()> {
        if self.protocol_version < mj_core::relay::RELAY_OPERATOR_AWAY_PROTOCOL {
            return Ok(());
        }
        match self
            .call(RelayRequest::SetOperatorAway {
                away: presence.away,
                revision: presence.revision,
            })
            .await?
        {
            RelayResponsePayload::Status(_) => Ok(()),
            _ => bail!("relay returned an unexpected operator away response"),
        }
    }

    pub async fn set_subagent_admission(&mut self, open: bool) -> Result<()> {
        let request = RelayRequest::SetSubagentAdmission { open };
        if !request.supported_at(self.protocol_version) {
            bail!(
                "source worker does not support safe in-place sub-agent draining; update or restart the session worker, then retry Move"
            );
        }
        match self.call(request).await? {
            RelayResponsePayload::SubagentAdmissionChanged { open: returned }
                if returned == open =>
            {
                Ok(())
            }
            RelayResponsePayload::SubagentAdmissionChanged { open: returned } => {
                bail!("worker set sub-agent admission to {returned}, expected {open}")
            }
            _ => bail!("relay returned an unexpected sub-agent admission response"),
        }
    }

    pub async fn hold_in_place_move_dispatch(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
    ) -> Result<Vec<String>> {
        let request = RelayRequest::HoldInPlaceMoveDispatch {
            operation_id: operation_id.to_owned(),
            expected_store_id: expected_store_id.to_owned(),
        };
        match self.call(request).await? {
            RelayResponsePayload::InPlaceMoveDispatchHeld {
                captured_pending_command_ids,
            } => Ok(captured_pending_command_ids),
            _ => bail!("relay returned an unexpected response to HoldInPlaceMoveDispatch"),
        }
    }

    pub async fn discard_held_move_commands(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        command_ids: Vec<String>,
    ) -> Result<()> {
        let request = RelayRequest::DiscardHeldMoveCommands {
            operation_id: operation_id.to_owned(),
            expected_store_id: expected_store_id.to_owned(),
            command_ids,
        };
        match self.call(request).await? {
            RelayResponsePayload::HeldMoveCommandsDiscarded => Ok(()),
            _ => bail!("relay returned an unexpected response to DiscardHeldMoveCommands"),
        }
    }

    pub async fn submit_front(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        command_id: String,
        command: mj_core::relay::RelayCommand,
    ) -> Result<()> {
        let request = RelayRequest::SubmitFront {
            operation_id: operation_id.to_owned(),
            expected_store_id: expected_store_id.to_owned(),
            command_id,
            command,
        };
        match self.call(request).await? {
            RelayResponsePayload::Accepted { .. } => Ok(()),
            _ => bail!("relay returned an unexpected response to SubmitFront"),
        }
    }

    pub async fn release_in_place_move_dispatch(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
    ) -> Result<()> {
        self.release_in_place_move_dispatch_checked(operation_id, expected_store_id, None)
            .await
    }

    pub async fn release_in_place_move_dispatch_checked(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        expected_harness_restarted: Option<bool>,
    ) -> Result<()> {
        let request = RelayRequest::ReleaseInPlaceMoveDispatch {
            expected_harness_restarted,
            operation_id: operation_id.to_owned(),
            expected_store_id: expected_store_id.to_owned(),
        };
        match self.call(request).await? {
            RelayResponsePayload::InPlaceMoveDispatchReleased => Ok(()),
            _ => bail!("relay returned an unexpected response to ReleaseInPlaceMoveDispatch"),
        }
    }

    pub async fn restart_harness_in_place(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        launch_config: Box<mj_core::worker_launch::WorkerLaunchConfig>,
        candidate_id: Option<String>,
    ) -> Result<()> {
        let request = RelayRequest::RestartHarnessInPlace {
            candidate_id,
            operation_id: operation_id.to_owned(),
            expected_store_id: expected_store_id.to_owned(),
            launch_config,
        };
        match self.call(request).await? {
            RelayResponsePayload::HarnessRestartedInPlace => Ok(()),
            _ => bail!("relay returned an unexpected response to RestartHarnessInPlace"),
        }
    }

    pub async fn complete_subagent_request(
        &mut self,
        result: mj_core::subagent::SubagentToolResult,
    ) -> Result<bool> {
        let request = RelayRequest::CompleteSubagentRequest { result };
        subagent_completion_delivery(self.call(request).await?)
    }

    pub async fn detach(mut self) -> Result<()> {
        // An abandoned exchange (a dropped memory transfer, an unexpected
        // response) has already closed stdin; the proxy still needs reaping.
        if let Some(mut input) = self.input.take() {
            input.shutdown().await.context("close relay proxy stdin")?;
        }
        let mut child = self.child.take().expect("connected relay owns proxy child");
        match tokio::time::timeout(RELAY_PROXY_DETACH_GRACE, child.wait()).await {
            Ok(status) => {
                status.context("wait for relay proxy")?;
            }
            Err(_) => {
                if let Err(error) = child.start_kill().context("stop relay proxy") {
                    tracing::warn!(
                        session_id = %self.session_id,
                        operation = "detach",
                        %error,
                        "could not stop relay proxy after detach timeout"
                    );
                    return Err(error);
                }
                if let Err(error) = child.wait().await {
                    tracing::warn!(
                        session_id = %self.session_id,
                        operation = "detach",
                        %error,
                        "could not reap relay proxy after stopping it"
                    );
                }
            }
        }
        Ok(())
    }
}

fn subagent_completion_delivery(payload: RelayResponsePayload) -> Result<bool> {
    match payload {
        // Old workers return the original unit response. Treat it as
        // delivered: they cannot tell us that their local wait timed out.
        RelayResponsePayload::SubagentRequestCompleted => Ok(true),
        RelayResponsePayload::SubagentRequestCompletedWithDelivery {
            delivered_to_waiter,
        } => Ok(delivered_to_waiter),
        _ => bail!("relay returned an unexpected sub-agent completion response"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn old_worker_completion_without_delivery_status_counts_as_delivered() {
        assert!(
            subagent_completion_delivery(RelayResponsePayload::SubagentRequestCompleted).unwrap()
        );
        assert!(
            !subagent_completion_delivery(
                RelayResponsePayload::SubagentRequestCompletedWithDelivery {
                    delivered_to_waiter: false,
                }
            )
            .unwrap()
        );
    }
}

/// What a worker reported from [`RelayClient::wait_for_change`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObservedChange {
    pub latest_ordinal: u64,
    pub state_digest: String,
    pub subagent_queue_changed: bool,
    pub guardian_queue_changed: bool,
    pub git_refs_changed: bool,
}
