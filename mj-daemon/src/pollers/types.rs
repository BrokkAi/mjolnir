use super::*;

#[derive(Debug, Clone, Default)]
pub struct QuotaRefreshBatch {
    pub generation: u64,
    /// The person asked for a refresh: probe every profile that is not on
    /// hold, fresh or not. Without it, only profiles whose report is stale
    /// (or missing) are probed.
    pub refresh: bool,
    pub profiles: Vec<QuotaRefreshRequest>,
    /// Claude profiles that are not probed (disabled) but still have live
    /// session copies. Those hold no refresh token, so the poller keeps their
    /// grant renewed too (#1490). Never overlaps `profiles`.
    pub grants: Vec<QuotaRefreshRequest>,
    /// Profiles outside the batch asked about directly (`mj quota
    /// --with-disabled`): each is probed once when it arrives, never on the
    /// batch's schedule.
    pub extra: Vec<QuotaRefreshRequest>,
    /// Profiles the person asked to refresh by name, each with its request's
    /// sequence: probed once per sequence, off the profile's schedule, even
    /// with a fresh report. The set persists across batches, so a channel
    /// that coalesces rapid publishes can only drop a superseded map, never a
    /// request; the poller remembers the sequences it answered.
    pub forced_probes: std::collections::BTreeMap<String, u64>,
    /// Access tokens refused by failed turns; a change wakes renewal.
    pub rejected_logins: BTreeMap<String, std::collections::BTreeSet<String>>,
}

#[derive(Debug)]
pub enum QuotaUpdate {
    ClaudeGrant {
        request: QuotaRefreshRequest,
        check: mj_controller::quota::ClaudeGrantCheck,
        /// The refusal the login slot holds against the stored login after
        /// this check, whatever it found; the notice follows it.
        refusal: Option<mj_controller::claude_usage::RefusalKind>,
        login_changed: bool,
        rejected_logins: std::collections::BTreeSet<String>,
    },
    Refreshing {
        profile_ids: Vec<String>,
    },
    Report(QuotaRefreshOutcome),
    Finished {
        generation: u64,
    },
}

pub type WorkerPollTarget = RelaySessionTarget;
pub type WorkerPollUpdate = SessionManagerUpdate;

#[derive(Debug)]
pub(super) struct WorkerDiagnosisEpisode {
    pub(super) id: u64,
    pub(super) error: String,
    pub(super) diagnosed: bool,
}

#[derive(Debug, Default)]
pub struct WorkerDiagnosisTracker {
    pub(super) next_episode: u64,
    pub(super) current: std::collections::BTreeMap<String, WorkerDiagnosisEpisode>,
    pub(super) pending: std::collections::BTreeMap<String, u64>,
}

#[derive(Debug, Default, PartialEq, Eq)]
pub struct WorkerDiagnosisCompletion {
    pub display_error: Option<String>,
    pub restart_episode: Option<u64>,
}

impl WorkerDiagnosisTracker {
    pub fn observe(
        &mut self,
        session_id: &str,
        connected: bool,
        error: Option<String>,
    ) -> Option<u64> {
        if connected || error.is_none() {
            self.current.remove(session_id);
        }
        let error = error?;
        let episode = self
            .current
            .entry(session_id.to_owned())
            .or_insert_with(|| {
                self.next_episode = self.next_episode.wrapping_add(1).max(1);
                WorkerDiagnosisEpisode {
                    id: self.next_episode,
                    error: error.clone(),
                    diagnosed: false,
                }
            });
        episode.error = error;
        if episode.diagnosed || self.pending.contains_key(session_id) {
            return None;
        }
        self.pending.insert(session_id.to_owned(), episode.id);
        Some(episode.id)
    }

    pub fn finish(&mut self, session_id: &str, episode_id: u64) -> WorkerDiagnosisCompletion {
        if self.pending.get(session_id) != Some(&episode_id) {
            return WorkerDiagnosisCompletion::default();
        }
        self.pending.remove(session_id);
        let Some(current) = self.current.get_mut(session_id) else {
            return WorkerDiagnosisCompletion::default();
        };
        if current.id == episode_id {
            current.diagnosed = true;
            return WorkerDiagnosisCompletion {
                display_error: Some(current.error.clone()),
                restart_episode: None,
            };
        }
        if !current.diagnosed {
            self.pending.insert(session_id.to_owned(), current.id);
            return WorkerDiagnosisCompletion {
                display_error: None,
                restart_episode: Some(current.id),
            };
        }
        WorkerDiagnosisCompletion::default()
    }
}

#[derive(Debug, Clone)]
pub(crate) struct CapacityPollUpdate {
    pub(crate) target: DeploymentCapacityTarget,
    pub result: std::result::Result<Option<DeploymentCapacityUsage>, String>,
    pub sampled_at_epoch_seconds: u64,
    /// The newest refresh request taken before the probe that produced
    /// `result` started. The probe measured the host after that request, so
    /// the result answers it; a request taken later is not answered.
    pub refresh_generation: u64,
}

pub fn projected_queued_prompts(
    controller: &Controller,
) -> Result<std::collections::BTreeMap<String, Vec<mj_core::relay::QueuedPrompt>>> {
    let queues = mj_controller::database::load_materialized_queued_prompts()?;
    Ok(controller
        .state
        .sessions
        .keys()
        .filter_map(|session_id| {
            queues
                .get(session_id)
                .map(|queue| (session_id.clone(), queued_prompt_entries(queue)))
        })
        .collect())
}
