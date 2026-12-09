use super::*;

use mj_controller::profile_catalog::{ProfileCatalog, counting_probe, test_config};
use mj_core::config::HarnessKind;
use mj_core::state::SessionRecord;

fn record_mailbox_receipt(key: &str, command: &str, ordinal: u64) -> anyhow::Result<()> {
    anyhow::ensure!(mj_controller::database::begin_mailbox_attempt(
        key,
        command,
        "test-attempt"
    )?);
    mj_controller::database::mark_mailbox_event_accepted_for_attempt(
        key,
        command,
        ordinal,
        "test-attempt",
    )
}

#[tokio::test]
async fn live_sync_detail_reads_published_store_time() {
    if !isolated_parked_test("live_sync_detail_reads_published_store_time") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let backend = child_backend(
        "child-1",
        mj_core::state::MaterializedSession::empty("child-1"),
        vec![],
        vec![],
    );
    assert_eq!(
        backend
            .live_checkpoint_published_at("child-1".into())
            .await
            .unwrap(),
        None
    );
    mj_controller::database::publish_generation("child-1", 1, 1, "build-test", "{}", false)
        .unwrap();
    let row = mj_controller::database::load_published_generation("child-1")
        .unwrap()
        .unwrap();
    assert_eq!(
        backend
            .live_checkpoint_published_at("child-1".into())
            .await
            .unwrap(),
        Some(row.published_at)
    );
}

// Hard-won: #1450 review: autonomous outcomes must preserve turn identity and queued work.
#[test]
fn child_progress_uses_the_published_turn_and_report_together() {
    let mut committed = mj_controller::database::CommittedState {
        retired_container_allocations: Default::default(),
        sequence: 0,
        state: Default::default(),
        moves: Default::default(),
        native_agents: Default::default(),
        startup_groups: Default::default(),
        subagent_reports: Default::default(),
        turns: Default::default(),
        wait_revisions: Default::default(),
    };
    let turn = mj_core::state::MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: "task".into(),
        accepted_ordinal: Some(7),
        turn_start_position: Some(8),
        completed_ordinal: 12,
        completed_at_ms: 10,
        outcome: mj_core::state::TurnOutcomeKind::Interrupted {
            reason: None,
            message: "worker stopped".into(),
        },
    };
    committed.turns.insert_shared(
        "child".into(),
        mj_controller::database::CommittedTurn {
            last_command_result: None,
            queued_command_ids: Vec::new(),
            state: (MaterializedExecutionState::Idle, None, Some(turn)),
            pending_form_times: Default::default(),
            failed_message: Some("owned failure details".into()),
        },
    );
    committed.subagent_reports.insert_shared(
        "child".into(),
        mj_core::subagent::SubagentReport {
            awaited_ordinal: Some(15),
            report_dir: Some("/reports/child".into()),
            ..Default::default()
        },
    );
    let progress = child_progress(
        &committed,
        "child",
        &mj_core::subagent::Liveness::Known(None),
    );
    assert_eq!(progress.finished_span, Some((8, 12)));
    assert!(progress.answer.as_ref().unwrap().answers(7));
    assert!(
        progress.awaiting_prompt(None),
        "an older completed turn cannot answer the new prompt"
    );
    assert_eq!(
        progress.failure_message.as_deref(),
        Some("owned failure details")
    );
    assert_eq!(progress.report_dir.as_deref(), Some("/reports/child"));
    let mut harness = committed.turns.get("child").unwrap().clone();
    let outcome = harness.state.2.as_mut().unwrap();
    outcome.command_id = "harness-turn-20".into();
    outcome.accepted_ordinal = None;
    outcome.turn_start_position = Some(20);
    committed
        .turns
        .insert_shared("child".into(), harness.clone());
    assert!(
        child_progress(
            &committed,
            "child",
            &mj_core::subagent::Liveness::Known(None)
        )
        .awaiting_prompt(None)
    );
    harness.state.2.as_mut().unwrap().answered_through = Some(14);
    committed.turns.insert_shared("child".into(), harness);
    assert!(
        child_progress(
            &committed,
            "child",
            &mj_core::subagent::Liveness::Known(None)
        )
        .awaiting_prompt(None)
    );
    assert_eq!(
        child_progress(
            &committed,
            "other",
            &mj_core::subagent::Liveness::Known(None)
        )
        .failure_message,
        None
    );
}

fn quota(profile_id: &str, harness: HarnessKind, remaining: &[u8]) -> ProfileQuota {
    ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness,
        windows: remaining
            .iter()
            .map(|remaining_percent| mj_controller::quota::QuotaWindow {
                label: "window".into(),
                remaining_percent: Some(*remaining_percent),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
            })
            .collect(),
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: 0,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    }
}

/// A pay-per-use profile's report: no windows, the API label instead.
fn usage_priced(profile_id: &str) -> ProfileQuota {
    ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness: HarnessKind::Codex,
        windows: Vec::new(),
        extra: Some(mj_controller::quota::API_LABEL.to_owned()),
        error: None,
        refreshed_at_epoch_seconds: 0,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    }
}

/// A probe that answers each profile with the models given for it and the
/// efforts `low` and `high`, and fails for a profile it has no models for.
fn models_probe(offers: &[(&str, &[&str])]) -> Arc<mj_controller::profile_catalog::Probe> {
    let offers = offers
        .iter()
        .map(|(profile, models)| {
            (
                (*profile).to_owned(),
                models.iter().map(|model| (*model).to_owned()).collect(),
            )
        })
        .collect::<BTreeMap<String, Vec<String>>>();
    let choice = |value: &str| mj_core::acp::SessionConfigChoice {
        value: value.to_owned(),
        name: value.to_owned(),
        description: None,
    };
    Arc::new(move |profile: String| {
        let models = offers.get(&profile).cloned();
        Box::pin(async move {
            let models = models.with_context(|| format!("{profile} cannot be discovered"))?;
            Ok(mj_core::worker_launch::ProfileConfig {
                model: models.first().cloned(),
                models: models.iter().map(|model| choice(model)).collect(),
                efforts: vec![choice("low"), choice("high")],
                observed_at: 1,
            })
        })
    })
}

/// The session, path and overrides of the last `override_review`.
type OverrideCall = (
    String,
    Option<String>,
    Vec<mj_core::subagent::ReviewOverride>,
);

/// The parent's durable record, and the registration a spawn asks for, which
/// it keeps and then refuses so a test can read what the spawn chose.
struct RecordingExports {
    parent: SessionRecord,
    registered: std::sync::Mutex<Option<mj_controller::controller::RegisterSubagentRequest>>,
    override_call: std::sync::Mutex<Option<OverrideCall>>,
    base_call: std::sync::Mutex<Option<(String, String, Option<String>)>>,
    quota_publications: tokio::sync::watch::Sender<mj_controller::quota::QuotaReportMap>,
    quota_refreshes:
        std::sync::Mutex<tokio::sync::mpsc::UnboundedReceiver<crate::daemon::QuotaRefreshIntent>>,
}

impl ExportRuntime for RecordingExports {
    fn subscribe_github(
        self: Arc<Self>,
        session: String,
        subscription: GithubSubscription,
        requested_at_ms: i64,
    ) -> BoxFuture<'static, Result<serde_json::Value>> {
        Box::pin(async move {
            Ok(match subscription {
                GithubSubscription::Item { target } => serde_json::json!({
                    "session": session,
                    "target": target,
                    "requested_at_ms": requested_at_ms,
                }),
                GithubSubscription::Query {
                    query,
                    follow,
                    request_id,
                } => serde_json::json!({
                    "session": session,
                    "query": query,
                    "follow": follow,
                    "request_id": request_id,
                }),
            })
        })
    }
    fn unsubscribe_github(
        self: Arc<Self>,
        session: String,
        subscription_id: String,
    ) -> BoxFuture<'static, Result<serde_json::Value>> {
        Box::pin(async move {
            Ok(serde_json::json!({"session": session, "unsubscribed": subscription_id}))
        })
    }
    fn list_github_subscriptions(
        self: Arc<Self>,
        session: String,
    ) -> BoxFuture<'static, Result<serde_json::Value>> {
        Box::pin(async move { Ok(serde_json::json!({"session": session, "subscriptions": []})) })
    }
    fn set_review_baseline(
        &self,
        session_id: String,
        commit: String,
        path: Option<String>,
    ) -> BoxFuture<'_, Result<serde_json::Value>> {
        *self.base_call.lock().unwrap() = Some((session_id, commit, path));
        Box::pin(async { Ok(serde_json::json!({"accepted": true})) })
    }

    fn override_review(
        &self,
        session_id: String,
        path: Option<String>,
        overrides: Vec<mj_core::subagent::ReviewOverride>,
    ) -> BoxFuture<'_, Result<serde_json::Value>> {
        *self.override_call.lock().unwrap() = Some((session_id, path, overrides));
        Box::pin(async { Ok(serde_json::json!({"accepted": true})) })
    }

    fn subagent_config(&self) -> mj_core::config::SubagentConfig {
        mj_core::config::SubagentConfig {
            straightforward: vec![mj_core::config::SubagentChoice {
                model: "luna".into(),
                effort: Some("low".into()),
            }],
            subtle: vec![mj_core::config::SubagentChoice {
                model: "nova".into(),
                effort: Some("high".into()),
            }],
            ..Default::default()
        }
    }

    fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
        (session_id == self.parent.id).then(|| self.parent.clone())
    }
    fn spawn_subagent(
        self: Arc<Self>,
        request: mj_controller::controller::RegisterSubagentRequest,
    ) -> BoxFuture<'static, Result<mj_core::subagent::SubagentRecord>> {
        Box::pin(async move {
            *self.registered.lock().unwrap() = Some(request);
            bail!("registration recorded")
        })
    }
}

impl RecordingExports {
    fn registered(&self) -> mj_controller::controller::RegisterSubagentRequest {
        self.registered
            .lock()
            .unwrap()
            .clone()
            .expect("the spawn reached registration")
    }

    fn base_call(&self) -> Option<(String, String, Option<String>)> {
        self.base_call.lock().unwrap().clone()
    }

    fn override_call(&self) -> Option<OverrideCall> {
        self.override_call.lock().unwrap().clone()
    }
}

/// The situation from the report that prompted profile selection: the parent
/// runs on `parent`, out of its 5-hour window; `codex-high` offers the
/// same models with plenty left; `deepseek` is pay-per-use, so it ranks as
/// full, but offers a different model.
async fn selection_backend(
    offers: &[(&str, &[&str])],
    parent_view: Option<ManagedSessionView>,
) -> (Arc<ApiBackend>, Arc<RecordingExports>) {
    selection_backend_refusing(offers, parent_view, Default::default()).await
}

/// Like [`test_config`], but gives synthetic Codex profiles an API key so
/// native-login-file eligibility treats them as authenticated without an
/// on-disk `auth.json`.
fn authenticated_test_config(profiles: &[(&str, HarnessKind)]) -> mj_core::config::Config {
    let mut config = test_config(profiles);
    for profile in config.profiles.values_mut() {
        if profile.kind == HarnessKind::Codex {
            profile.environment = mj_core::config::Environment::from_sources(BTreeMap::from([(
                "CODEX_API_KEY".to_owned(),
                mj_core::config::EnvironmentValue::Literal("test-key".to_owned()),
            )]));
        }
    }
    config
}

/// The profiles [`selection_backend`] enables.
fn selection_config() -> mj_core::config::Config {
    authenticated_test_config(&[
        ("parent", HarnessKind::Codex),
        ("codex-high", HarnessKind::Codex),
        ("deepseek", HarnessKind::Codex),
    ])
}

/// Give `parent` quota again, so load balancing may offer it once
/// `codex-high` is unavailable.
fn refill_parent(backend: &ApiBackend) {
    let mut reports = backend.quota_reports.lock().unwrap();
    let report = reports.get_mut("parent").unwrap().report.as_mut().unwrap();
    for window in &mut report.windows {
        window.remaining_percent = Some(50);
    }
}

/// [`selection_backend`], with logins the credential sync found refused.
async fn selection_backend_refusing(
    offers: &[(&str, &[&str])],
    parent_view: Option<ManagedSessionView>,
    rejected_logins: mj_core::credentials::RejectedLogins,
) -> (Arc<ApiBackend>, Arc<RecordingExports>) {
    let catalog = ProfileCatalog::with_probe(models_probe(offers));
    catalog.sync_now(&selection_config()).await;
    // Spawns draw profiles weighted by quota left, so any quota at all would
    // let `parent` win some draws; with none it always ranks behind `codex-high`.
    let quotas: mj_controller::quota::QuotaReportMap = BTreeMap::from([
        (
            "parent".to_owned(),
            quota("parent", HarnessKind::Codex, &[80, 0]),
        ),
        (
            "codex-high".to_owned(),
            quota("codex-high", HarnessKind::Codex, &[60, 55]),
        ),
        ("deepseek".to_owned(), usage_priced("deepseek")),
    ])
    .into_iter()
    .map(|(id, report)| {
        (
            id,
            mj_controller::quota::QuotaReportPublication {
                login_error: None,
                cache_identity: "test-identity".into(),
                last_good: None,
                report: Some(report),
            },
        )
    })
    .collect();
    let (quota_publications, quota_updates) = tokio::sync::watch::channel(quotas.clone());
    let (quota_refresh, quota_refreshes) = tokio::sync::mpsc::unbounded_channel();
    let exports = Arc::new(RecordingExports {
        parent: parent_record("parent-1", "parent"),
        registered: std::sync::Mutex::new(None),
        override_call: std::sync::Mutex::new(None),
        base_call: std::sync::Mutex::new(None),
        quota_publications,
        quota_refreshes: std::sync::Mutex::new(quota_refreshes),
    });
    let backend = Arc::new(
        ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "parent-1".into(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: parent_view,
            })),
            running_states(),
            exports.clone(),
        )
        .with_profile_catalog(catalog)
        .with_quota_reports(Arc::new(std::sync::Mutex::new(quotas)))
        .with_quota_publications(quota_updates)
        .with_quota_refresh(quota_refresh)
        .with_rejected_logins(Arc::new(std::sync::Mutex::new(rejected_logins))),
    );
    (backend, exports)
}

#[tokio::test]
async fn quota_reader_waits_for_matching_publication_and_returns_completed_errors() {
    let (backend, exports) = selection_backend(SAME_MODELS, None).await;
    let completed = {
        let mut reports = backend.quota_reports.lock().unwrap();
        let completed = reports
            .get_mut("codex-high")
            .unwrap()
            .report
            .take()
            .unwrap();
        exports.quota_publications.send_replace(reports.clone());
        completed
    };
    let pending = backend.quota_report("codex-high", "test-identity").unwrap();
    let crate::server_runtime::api::QuotaRead::Pending(wait) = pending else {
        panic!("pending profile unexpectedly had a completed report");
    };
    assert!(exports.quota_refreshes.lock().unwrap().try_recv().is_err());

    // Publishing after lookup must wake the receiver returned by that lookup.
    {
        let mut reports = backend.quota_reports.lock().unwrap();
        let report = reports.get_mut("codex-high").unwrap();
        report.report = Some(completed);
        let report = report.report.as_mut().unwrap();
        report.error = Some("provider temporarily unavailable".into());
        exports.quota_publications.send_replace(reports.clone());
    }
    wait.wait().await.unwrap();
    let crate::server_runtime::api::QuotaRead::Ready(report) =
        backend.quota_report("codex-high", "test-identity").unwrap()
    else {
        panic!("completed provider error remained pending");
    };
    assert_eq!(
        report.error.as_deref(),
        Some("provider temporarily unavailable")
    );
    assert!(matches!(
        backend
            .quota_report("codex-high", "edited-native-source")
            .unwrap(),
        crate::server_runtime::api::QuotaRead::Pending(_)
    ));
    assert_eq!(
        exports.quota_refreshes.lock().unwrap().try_recv().unwrap(),
        crate::daemon::QuotaRefreshIntent::ReconcileSources
    );
}

const SAME_MODELS: &[(&str, &[&str])] = &[
    ("parent", &["luna", "nova"]),
    ("codex-high", &["luna", "nova"]),
    ("deepseek", &["flash"]),
];

fn spawn_with() -> mj_core::subagent::SubagentToolRequest {
    mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "request-1".into(),
        created_at_ms: 0,
        action: mj_core::subagent::SubagentToolAction::Spawn {
            spawn_worktree: Some(Box::new(
                mj_core::worktree_observation::SpawnWorktree::unavailable("fixture capture"),
            )),
            no_github_credentials: false,
            task_type: mj_core::subagent::SubagentTaskType::Straightforward,
            task_name: "audit deps".into(),
            instructions: "check the lockfile".into(),

            working_directory: Default::default(),
            context: None,
            files: Vec::new(),
        },
    }
}

// Hard-won: 435b4ed9: model selection sent a child to a nearly exhausted profile despite an enabled profile with quota.
#[tokio::test]
async fn spawn_runs_the_child_on_the_profile_with_the_most_quota_that_offers_the_model() {
    if !isolated_spawn_test(
        "spawn_runs_the_child_on_the_profile_with_the_most_quota_that_offers_the_model",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let (backend, exports) = selection_backend(SAME_MODELS, None).await;

    let request = spawn_with();
    let expected_capture = match &request.action {
        mj_core::subagent::SubagentToolAction::Spawn { spawn_worktree, .. } => {
            spawn_worktree.as_deref().cloned()
        }
        _ => unreachable!(),
    };
    let result = backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;

    assert!(
        result.message.contains("registration recorded"),
        "{}",
        result.message
    );
    let registered = exports.registered();
    assert_eq!(
        registered.profile_id, "codex-high",
        "the parent's own profile has no quota left and the pay-per-use one lacks the model"
    );
    assert_eq!(registered.spawn_worktree, expected_capture);
    assert_eq!(registered.model.as_deref(), Some("luna"));
    assert_eq!(registered.effort.as_deref(), Some("low"));

    // The same MCP spawn must use published paid balances after every
    // subscription is empty, without mistaking reset grants for paid funds.
    {
        let mut reports = backend.quota_reports.lock().unwrap();
        for report in reports.values_mut() {
            for window in &mut report.report.as_mut().unwrap().windows {
                window.remaining_percent = Some(0);
            }
        }
        reports
            .get_mut("parent")
            .unwrap()
            .report
            .as_mut()
            .unwrap()
            .banked_resets = Some(100);
        reports
            .get_mut("parent")
            .unwrap()
            .report
            .as_mut()
            .unwrap()
            .paid_credits = mj_client::quota::PaidCredits::limited(0.0);
        reports
            .get_mut("codex-high")
            .unwrap()
            .report
            .as_mut()
            .unwrap()
            .paid_credits = mj_client::quota::PaidCredits::limited(12.75);
    }
    // Spending a subscription's paid credits is the profile's own opt-in.
    let mut config = selection_config();
    config
        .profiles
        .get_mut("codex-high")
        .unwrap()
        .load_balancing_may_consume_credits = true;
    backend.profile_catalog.sync_now(&config).await;
    let result = backend
        .execute_subagent_tool("parent-1".into(), spawn_with())
        .await;
    assert!(
        result.message.contains("registration recorded"),
        "{}",
        result.message
    );
    assert_eq!(exports.registered().profile_id, "codex-high");
}

/// Profiles offering the same models are one choice for the parent, shown as
/// the one with the most quota left; a profile offering other models is never
/// hidden behind a same-harness profile with more quota.
// Hard-won: 435b4ed9: one same-harness profile hid models offered by another profile.
#[tokio::test]
async fn legacy_list_profiles_is_refused() {
    let (backend, _) = selection_backend(SAME_MODELS, None).await;
    let result = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "request-1".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::ListProfiles,
            },
        )
        .await;
    assert!(result.is_error && result.message.contains("no longer available"));
}

#[tokio::test]
async fn subscribe_dispatch_forwards_session_and_target() {
    let (backend, _) = selection_backend(SAME_MODELS, None).await;
    let result = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "subscribe".into(),
                created_at_ms: 1_700_000_000_123,
                action: mj_core::subagent::SubagentToolAction::SubscribeGithub {
                    target: Some("acme/repo#42".into()),
                    query: None,
                    follow: false,
                },
            },
        )
        .await;
    assert!(!result.is_error, "{}", result.message);
    let value: serde_json::Value = serde_json::from_str(&result.message).unwrap();
    assert_eq!(
        value,
        serde_json::json!({"session":"parent-1", "target":"acme/repo#42", "requested_at_ms": 1_700_000_000_123i64})
    );
}

#[tokio::test]
async fn github_query_subscription_dispatch_forwards_subscribe_list_and_unsubscribe() {
    use mj_core::subagent::SubagentToolAction;
    let (backend, _) = selection_backend(SAME_MODELS, None).await;
    let call = |action| {
        let backend = backend.clone();
        async move {
            let result = backend
                .execute_subagent_tool(
                    "parent-1".into(),
                    mj_core::subagent::SubagentToolRequest {
                        originating_command_id: None,
                        request_id: "github-query".into(),
                        created_at_ms: 1_700_000_000_123,
                        action,
                    },
                )
                .await;
            (result.is_error, result.message)
        }
    };
    let (is_error, message) = call(SubagentToolAction::SubscribeGithub {
        target: None,
        query: Some("is:issue label:bug".into()),
        follow: true,
    })
    .await;
    assert!(!is_error, "{message}");
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&message).unwrap(),
        serde_json::json!({"session":"parent-1", "query":"is:issue label:bug", "follow": true, "request_id": "github-query"})
    );
    let (is_error, message) = call(SubagentToolAction::ListGithubSubscriptions).await;
    assert!(!is_error, "{message}");
    let (is_error, message) = call(SubagentToolAction::UnsubscribeGithub {
        subscription_id: "ghq-1".into(),
    })
    .await;
    assert!(!is_error, "{message}");
    assert!(message.contains("ghq-1"), "{message}");
    // The tool takes one of target and query, whatever sent the request.
    for (target, query) in [
        (None, None),
        (Some("#1".to_owned()), Some("is:issue".to_owned())),
    ] {
        let (is_error, message) = call(SubagentToolAction::SubscribeGithub {
            target,
            query,
            follow: false,
        })
        .await;
        assert!(
            is_error && message.contains("exactly one of target or query"),
            "{message}"
        );
    }
}

#[tokio::test]
async fn override_review_dispatch_forwards_parent_and_pairs_to_export() {
    let (backend, exports) = selection_backend(SAME_MODELS, None).await;
    let result = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "override-review".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::OverrideReview {
                    overrides: vec![mj_core::subagent::ReviewOverride {
                        finding: "F".into(),
                        reason: "finding is unreasonable".into(),
                    }],
                    path: Some("/workspace/linked".into()),
                },
            },
        )
        .await;
    assert!(!result.is_error, "{}", result.message);
    assert_eq!(
        exports.override_call(),
        Some((
            "parent-1".into(),
            Some("/workspace/linked".into()),
            vec![mj_core::subagent::ReviewOverride {
                finding: "F".into(),
                reason: "finding is unreasonable".into(),
            }]
        ))
    );
}

#[tokio::test]
async fn set_review_baseline_dispatch_forwards_parent_commit_and_path_to_export() {
    let (backend, exports) = selection_backend(SAME_MODELS, None).await;
    let result = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "set-review-baseline".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::SetReviewBaseline {
                    commit: "abc1234".into(),
                    path: Some("/workspace/linked".into()),
                },
            },
        )
        .await;
    assert!(!result.is_error, "{}", result.message);
    assert_eq!(
        exports.base_call(),
        Some((
            "parent-1".into(),
            "abc1234".into(),
            Some("/workspace/linked".into())
        ))
    );
}

/// One login that cannot be discovered drops out on its own; it neither fails
/// the answer nor stops a spawn from using the others.
#[tokio::test]
async fn a_profile_that_cannot_be_discovered_is_left_out_not_fatal() {
    if !isolated_spawn_test("a_profile_that_cannot_be_discovered_is_left_out_not_fatal") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let offers: &[(&str, &[&str])] = &[("parent", &["luna"]), ("deepseek", &["flash"])];
    let (backend, exports) = selection_backend(offers, None).await;

    let candidates = backend.subagent_candidates("parent".into()).await.unwrap();
    assert_eq!(candidates.unavailable[0].0, "codex-high");
    assert_eq!(candidates.offered.len(), 2);

    refill_parent(&backend);
    let result = backend
        .execute_subagent_tool("parent-1".into(), spawn_with())
        .await;
    assert!(
        result.is_error && result.message.contains("registration recorded"),
        "{}",
        result.message
    );
    assert_eq!(exports.registered().profile_id, "parent");
}

/// Reviewer model selection reports why a profile could not be checked
/// instead of folding discovery failures into "no profile offers the model".
#[tokio::test]
async fn reviewer_model_selection_reports_profiles_that_fail_discovery() {
    if !isolated_spawn_test("reviewer_model_selection_reports_profiles_that_fail_discovery") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();

    // Every enabled profile fails discovery.
    let (backend, _) = selection_backend(&[], None).await;
    let error = backend
        .reviewer_candidates_for_model("luna".into(), Vec::new())
        .await
        .unwrap_err()
        .to_string();
    assert!(
        error.contains("no reviewer profile is available")
            && error.contains("codex-high (")
            && error.contains("cannot be discovered"),
        "{error}"
    );
    assert!(!error.contains("no further enabled"), "{error}");
    let error = backend
        .reviewer_autoconfigure_candidates()
        .await
        .unwrap_err()
        .to_string();
    assert!(
        error.contains("no reviewer profile is available")
            && error.contains("deepseek (")
            && error.contains("cannot be discovered"),
        "{error}"
    );

    // Two profiles answer without the model; one fails discovery.
    let offers: &[(&str, &[&str])] = &[("parent", &["flash"]), ("deepseek", &["flash"])];
    let (backend, _) = selection_backend(offers, None).await;
    let candidates = backend
        .reviewer_candidates_for_model("luna".into(), Vec::new())
        .await
        .unwrap();
    assert!(candidates.offered.is_empty());
    assert_eq!(candidates.unavailable.len(), 1);
    assert_eq!(candidates.unavailable[0].0, "codex-high");
    let backend: Arc<dyn crate::server::api::SubagentBackend> = backend;
    let error = crate::server::api::resolve_reviewer_model_profile_selection(
        &backend, "luna", None, "reviewer",
    )
    .await
    .unwrap_err();
    assert!(
        error.message.contains("Could not check: codex-high (")
            && error.message.contains("cannot be discovered"),
        "{}",
        error.message
    );
}

/// Automatic reviewer selection that ends with no reviewers names the profiles
/// that could not be checked, not only the ones that answered.
#[tokio::test]
async fn autoconfigure_without_reviewers_names_profiles_that_failed_discovery() {
    if !isolated_spawn_test("autoconfigure_without_reviewers_names_profiles_that_failed_discovery")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    // `parent` answers but offers no model to configure a reviewer from; the
    // others fail discovery.
    let offers: &[(&str, &[&str])] = &[("parent", &[])];
    let (backend, _) = selection_backend(offers, None).await;
    let backend: Arc<dyn crate::server::api::SubagentBackend> = backend;
    let settings = mj_core::config::ReviewConfig {
        legacy: Some(Default::default()),
        ..Default::default()
    };

    let error =
        crate::review_host::selection::configured_choices(settings, &selection_config(), &backend)
            .await
            .map_err(|error| error.to_string())
            .expect_err("autoconfigure should find no reviewers");

    assert!(error.contains("No reviewers are configured"), "{error}");
    assert!(
        error.contains("Could not check:")
            && error.contains("codex-high (")
            && error.contains("cannot be discovered"),
        "{error}"
    );
}

/// A close is accepted long before the child is gone: it cancels whatever owned
/// the session, checkpoints, seals the relay and tears the process tree down,
/// and the record only says `Closing` once that is under way. A child that had
/// finished its turn therefore reported `completed` the moment its close was
/// admitted, so a parent that closed a child and spawned its replacement stacked
/// both process trees inside one container (#1087). A wait must follow the close
/// instead, the way a session-level wait does.
// Hard-won: 8308bd0c: wait reported close complete before teardown released the child process tree.
#[test]
fn a_child_whose_close_is_running_is_not_finished_until_the_close_is() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: 4,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: Some("the child's report".into()),
        last_user_message: None,
        last_agent_message_follows_last_user: true,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };

    assert_eq!(
        subagent_status(
            Some(&record),
            Some(&summary),
            None,
            None,
            false,
            &ChildProgress::settled(ReportState::Fallback)
        ),
        ("completed".into(), Some("the child's report".into()), true),
        "an idle child nobody is closing is finished"
    );

    let (state, output, finished) = subagent_status(
        Some(&record),
        Some(&summary),
        None,
        None,
        true,
        &ChildProgress::settled(ReportState::Fallback),
    );
    assert_eq!(state, "stopping");
    assert_eq!(output, None);
    assert!(
        !finished,
        "a wait must keep following a child whose close is still running"
    );

    // A child whose start failed is terminal, but it is not gone either while
    // its close runs; its cause was already reported to the parent before it
    // asked for the close.
    let failed = StartStatus::Failed {
        message: "model is unavailable".into(),
    };
    assert!(
        !subagent_status(
            Some(&record),
            Some(&summary),
            Some(&failed),
            None,
            true,
            &ChildProgress::settled(ReportState::Fallback)
        )
        .2,
        "a failed child is still being torn down while its close runs"
    );

    // The close finished: the record settled, and the flag the daemon clears
    // just after it is no longer allowed to hold the wait open.
    record.state = SessionState::Stopped;
    assert_eq!(
        subagent_status(
            Some(&record),
            Some(&summary),
            None,
            None,
            true,
            &ChildProgress::settled(ReportState::Fallback)
        ),
        ("stopped".into(), None, true),
        "a record that already settled to stopped ends the wait"
    );
}

/// When a child's startup failed, the record holds the reason and the
/// follow-up holds only the symptom: that the session would not take a first
/// prompt. The parent model must read the reason, which is what #1065 could
/// not do.
// Hard-won: d8501891: wait and list_agents replaced the recorded startup cause with a misleading symptom.
#[test]
fn a_failed_child_reports_the_startup_cause_rather_than_the_symptom() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Error;
    record.last_error = Some(
        "sub-agent startup failed: the worker process is gone; it reached the startup step \
         \"review-baseline\""
            .into(),
    );
    let status = StartStatus::Failed {
        message: "session child is Error and will not take a first prompt".into(),
    };

    let (state, output, terminal) = subagent_status(
        Some(&record),
        None,
        Some(&status),
        None,
        false,
        &ChildProgress::settled(ReportState::Fallback),
    );

    assert_eq!(state, "error");
    assert!(terminal);
    assert_eq!(output.as_deref(), record.last_error.as_deref());
}

/// Closing a child whose launch failed clears the launch failure from its
/// record. Its failed first prompt then stood in for it: `list_agents` kept
/// showing `error` after `close` returned, and the parent was told about a
/// second failure. A closed child is stopped.
// Hard-won: #1321: a closed child whose first prompt had failed stayed `error` and notified its parent again.
#[test]
fn a_closed_child_whose_first_prompt_failed_is_stopped() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Stopped;
    record.last_error = None;
    let status = StartStatus::Failed {
        message: "session child is StartupCleanup before its hand-off".into(),
    };

    assert_eq!(
        subagent_status(
            Some(&record),
            None,
            Some(&status),
            None,
            false,
            &ChildProgress::settled(ReportState::Fallback),
        ),
        ("stopped".into(), None, true)
    );

    // A failed resume also leaves the record stopped, but keeps its reason;
    // that child still reports the failure.
    record.last_error = Some("resume failed: the target is gone".into());
    let (state, _, terminal) = subagent_status(
        Some(&record),
        None,
        Some(&status),
        None,
        false,
        &ChildProgress::settled(ReportState::Fallback),
    );
    assert_eq!(state, "error");
    assert!(terminal);
}
use mj_client::session::{
    ManagedSessionView, PendingRelaySubmit, PendingRelaySync, SessionControlBackend,
    SessionHandleBackend,
};
use tokio::sync::mpsc;

/// A session actor that records what it was asked to submit and accepts it
/// at a fixed ordinal. Hand-written rather than mocked so the test proves
/// the exact relay command the API sends.
#[derive(Clone)]
struct FakeSession {
    session_id: String,
    accepted_ordinal: u64,
    submitted: mpsc::UnboundedSender<(String, RelayCommand)>,
    /// What `view()` reports. `None` is the default empty view, which is
    /// what a session that has not connected yet looks like.
    view: Option<ManagedSessionView>,
}

impl SessionHandleBackend for FakeSession {
    fn tool_call_detail(
        &self,
        _stable_id: String,
    ) -> mj_client::session::BoxFuture<
        '_,
        anyhow::Result<Option<mj_core::transcript::ToolCallDetailResult>>,
    > {
        Box::pin(async { Ok(None) })
    }

    fn search_prompts(
        &self,
        _bundle_id: String,
        _scope: mj_core::storage::HistoryScope,
        _query: String,
        _after: Option<mj_core::storage::HistoryCursor>,
        _limit: usize,
    ) -> mj_client::session::BoxFuture<'_, Result<mj_core::storage::PromptHistoryPage>> {
        Box::pin(async { Ok(Default::default()) })
    }

    fn session_prompts(
        &self,
    ) -> mj_client::session::BoxFuture<'_, Result<Vec<mj_core::storage::PromptHistoryEntry>>> {
        Box::pin(async { Ok(Vec::new()) })
    }

    fn config_result(&self, _command_id: String) -> BoxFuture<'_, Result<Option<Option<String>>>> {
        Box::pin(async { Ok(Some(None)) })
    }
    fn clone_box(&self) -> Box<dyn SessionHandleBackend> {
        Box::new(self.clone())
    }
    fn session_id(&self) -> &str {
        &self.session_id
    }
    fn view(&self) -> ManagedSessionView {
        self.view.clone().unwrap_or_default()
    }
    fn is_stopped(&self) -> bool {
        false
    }
    fn has_changed(&self) -> Result<bool> {
        Ok(false)
    }
    fn changed(&mut self) -> BoxFuture<'_, Result<ManagedSessionView>> {
        Box::pin(std::future::pending())
    }
    fn enqueue_submit(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> BoxFuture<'_, Result<PendingRelaySubmit>> {
        let _ = self.submitted.send((command_id, command));
        let ordinal = self.accepted_ordinal;
        Box::pin(async move {
            Ok(PendingRelaySubmit::new(Box::pin(
                async move { Ok(ordinal) },
            )))
        })
    }
    fn enqueue_sync(&self) -> BoxFuture<'_, Result<PendingRelaySync>> {
        Box::pin(async move { Ok(PendingRelaySync::new(Box::pin(async { Ok(()) }))) })
    }
    fn respond_elicitation(
        &self,
        _elicitation_id: String,
        _response: mj_core::elicitation::ElicitationResponse,
    ) -> BoxFuture<'_, Result<()>> {
        Box::pin(async { Ok(()) })
    }
    fn stop_background_task(&self, _background_task_id: String) -> BoxFuture<'_, Result<()>> {
        Box::pin(async { Ok(()) })
    }
    fn reviewer(
        &self,
        _role: Option<String>,
        _action: mj_client::session::ReviewerAction,
    ) -> BoxFuture<'_, Result<mj_client::session::ReviewerOutcome>> {
        Box::pin(async { anyhow::bail!("no reviewer in this fake") })
    }
}

/// Every session this daemon is asked about is up and running.
fn running_states() -> SessionStateSource {
    Arc::new(|_| Some(SessionState::Running))
}

/// An export runtime with nothing in it. The follow-up tests never export;
/// the export path's own behavior is proved by the API handler tests.
struct NoExports;

impl ExportRuntime for NoExports {
    fn session_record(&self, _session_id: &str) -> Option<mj_core::state::SessionRecord> {
        None
    }
}

/// A connected view whose harness is ready and offers one model.
fn ready_view(model: &str) -> ManagedSessionView {
    let materialized = mj_core::state::MaterializedSession::empty("session-1");
    let option: agent_client_protocol::v1::schema::SessionConfigOption =
        serde_json::from_value(serde_json::json!({
            "id": "model",
            "name": "Model",
            "category": "model",
            "type": "select",
            "currentValue": model,
            "options": [{"value": model, "name": model}],
        }))
        .expect("the fixture describes a select the schema accepts");
    let operational = mj_core::relay::RelayOperationalState {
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
        idle_since_ms: None,
        store_id: None,
        session_id: "session-1".into(),
        execution: mj_core::relay::RelayExecutionState::Idle,
        latest_ordinal: 0,
        latest_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        acknowledged_through: 0,
        acknowledged_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        recovery_floor_ordinal: 0,
        recovery_floor_digest: mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into(),
        native_session_id: Some("native-1".into()),
        native_continuity_lost: false,
        replaced_unused_native_session_id: None,
        checkpoint_only: false,
        acp_ready: Some(true),
        harness_preparation: None,
        agent_capabilities: None,
        agent_info: None,
        runtime: None,
        steering_supported: None,
        mailbox_delivery: None,
        turn_controls: None,
        config_options: vec![option].into(),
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
    };
    ManagedSessionView {
        attention: Default::default(),
        snapshot: Some(mj_core::state::ManagedSessionSnapshot {
            subagent_requests: Default::default(),
            subagent_completions: Default::default(),
            subagent_peer_accepted_requests: Default::default(),
            subagent_queue_error: None,
            window: mj_core::state::ProjectionWindow::of(&materialized),
            materialized,
            operational: operational.into(),
            latest_credential_sync_signal: None,
            worker_build: None,
        }),
        connected: true,
        connection_generation: 1,
        error: None,
    }
}

struct FakeControl(FakeSession);

impl SessionControlBackend for FakeControl {
    fn session(&self, session_id: String) -> BoxFuture<'_, Result<SessionHandle>> {
        let session = self.0.clone();
        Box::pin(async move {
            anyhow::ensure!(session_id == session.session_id, "unknown session");
            Ok(SessionHandle::new(session))
        })
    }
}

/// A control that serves a different view for each session, for tests that
/// observe both a parent and its child at once.
struct MultiViewControl {
    views: Arc<std::sync::Mutex<BTreeMap<String, ManagedSessionView>>>,
}

impl SessionControlBackend for MultiViewControl {
    fn session(&self, session_id: String) -> BoxFuture<'_, Result<SessionHandle>> {
        let view = self.views.lock().unwrap().get(&session_id).cloned();
        Box::pin(async move {
            let view = view.with_context(|| format!("unknown session {session_id}"))?;
            Ok(SessionHandle::new(FakeSession {
                session_id,
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: Some(view),
            }))
        })
    }
}

/// A running parent session, as the durable record the tool path reads it
/// from. Only the fields the tool path uses carry meaning.
struct ParentExports(SessionRecord);

impl ExportRuntime for ParentExports {
    fn subagent_config(&self) -> mj_core::config::SubagentConfig {
        mj_core::config::SubagentConfig {
            straightforward: vec![mj_core::config::SubagentChoice {
                model: "luna".into(),
                effort: None,
            }],
            subtle: vec![mj_core::config::SubagentChoice {
                model: "nova".into(),
                effort: None,
            }],
            ..Default::default()
        }
    }

    fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
        (session_id == self.0.id).then(|| self.0.clone())
    }
}

fn parent_record(id: &str, profile: &str) -> SessionRecord {
    SessionRecord {
        published_mirror_at_ms: None,
        lifecycle_generation_pinned: false,
        oracle_choice: None,
        oracle: true,
        notifications_ignored: false,
        project: None,
        target_runtime: None,
        machine_id: None,
        launch_base: None,
        launch_branch: None,
        checkout: None,
        publication: None,
        subagents: Some(mj_core::subagent::SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        }),
        create_managed_worktree: None,
        container_workspace: None,
        build_cache: None,
        workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        archived: false,
        id: id.to_owned(),
        title: "parent".into(),
        harness_kind: HarnessKind::Codex,
        last_profile: profile.to_owned(),
        staged_aws_profile: None,
        bundle_id: "hel".into(),
        project_directory: None,
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "podman".into(),
        resource_allocation: None,
        additional_mounts: Vec::new(),
        state: SessionState::Running,
        target: None,
        native_session_id: None,
        acp_session_title: None,
        session_title_override: None,
        created_at: "2026-08-09T12:00:00Z".into(),
        updated_at: "2026-08-09T12:01:00Z".into(),
        viewed_through_event_ordinal: 0,
        draft_input: String::new(),
        last_error: None,
        dismissed_failure: None,
        failure_generation: 0,
        last_checkpoint_error: None,
        checkpoint: None,
    }
}

// The behaviour the whole change exists for: once the background pass has
// discovered the profiles, the tool call itself discovers nothing.

/// A backend whose parent session is the `parent` profile, over the given
/// catalogue, so a spawn can be driven against a warm or a cold one.
fn spawn_backend(catalog: Arc<ProfileCatalog>) -> Arc<ApiBackend> {
    Arc::new(
        ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "parent-1".into(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: None,
            })),
            running_states(),
            Arc::new(ParentExports(parent_record("parent-1", "parent"))),
        )
        .with_profile_catalog(catalog),
    )
}

#[tokio::test]
async fn reviewer_ready_candidates_do_not_trigger_stalled_muse_refresh() {
    let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    let stalled = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let seen = calls.clone();
    let stall_probe = stalled.clone();
    let probe: Arc<mj_controller::profile_catalog::Probe> = Arc::new(move |_| {
        seen.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
        let stall = stall_probe.load(std::sync::atomic::Ordering::SeqCst);
        Box::pin(async move {
            if stall {
                return std::future::pending().await;
            }
            Ok(mj_core::worker_launch::ProfileConfig {
                model: Some("muse-model".into()),
                models: vec![mj_core::acp::SessionConfigChoice {
                    value: "muse-model".into(),
                    name: "Muse".into(),
                    description: None,
                }],
                efforts: Vec::new(),
                observed_at: 1,
            })
        })
    });
    let catalog = ProfileCatalog::with_probe(probe);
    let config = test_config(&[("muse", HarnessKind::Muse)]);
    catalog.sync_now(&config).await;
    let key = config.profiles["muse"].capabilities_key("muse");
    tokio::time::timeout(std::time::Duration::from_secs(1), async {
        loop {
            if catalog.snapshot().profiles.get(&key).is_some_and(|entry| {
                matches!(
                    &entry.choices,
                    mj_core::profile_capabilities::CapabilityState::Ready(_)
                )
            }) {
                break;
            }
            tokio::task::yield_now().await;
        }
    })
    .await
    .expect("Muse choices published");
    assert_eq!(
        catalog.ready_candidates("muse-model").unwrap().len(),
        1,
        "{:?}",
        catalog.snapshot().profiles
    );
    stalled.store(true, std::sync::atomic::Ordering::SeqCst);
    let before = calls.load(std::sync::atomic::Ordering::SeqCst);
    let backend = spawn_backend(catalog);
    let result = tokio::time::timeout(
        std::time::Duration::from_secs(1),
        backend.reviewer_ready_candidates("muse-model".into()),
    )
    .await
    .expect("ready pass must not wait on the Muse refresh")
    .unwrap();
    assert_eq!(result.offered.len(), 1);
    assert_eq!(result.offered[0].profile_id, "muse");
    assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), before);
}

#[tokio::test]
async fn spawn_refuses_a_model_no_enabled_profile_offers() {
    if !isolated_spawn_test("spawn_refuses_a_model_no_enabled_profile_offers") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    let catalog = ProfileCatalog::with_probe(counting_probe(calls.clone()));
    catalog
        .sync_now(&authenticated_test_config(&[(
            "parent",
            HarnessKind::Codex,
        )]))
        .await;
    let warmed = calls.load(std::sync::atomic::Ordering::SeqCst);

    let result = spawn_backend(catalog)
        .execute_subagent_tool("parent-1".into(), spawn_with())
        .await;

    assert!(result.is_error, "the spawn should have been refused");
    assert!(
        result
            .message
            .contains("no enabled profile offers model \"luna\""),
        "{}",
        result.message
    );
    assert!(
        result.message.contains("parent (parent-model)"),
        "the refusal names what is offered: {}",
        result.message
    );
    assert_eq!(
        calls.load(std::sync::atomic::Ordering::SeqCst),
        warmed,
        "a warm catalogue answers without launching a discovery harness"
    );
}

/// A spawn that arrives before the background pass has finished waits for
/// that pass's discovery instead of choosing blind, and starts none of its
/// own: the one harness launch is shared.
#[tokio::test]
async fn spawn_over_a_cold_catalogue_waits_for_the_background_discovery() {
    if !isolated_spawn_test("spawn_over_a_cold_catalogue_waits_for_the_background_discovery") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    let catalog = ProfileCatalog::with_probe(counting_probe(calls.clone()));
    catalog.sync(&authenticated_test_config(&[(
        "parent",
        HarnessKind::Codex,
    )]));

    let result = spawn_backend(catalog)
        .execute_subagent_tool("parent-1".into(), spawn_with())
        .await;

    assert!(
        result.message.contains("no enabled profile offers"),
        "the spawn should have checked the model once discovered: {}",
        result.message
    );
    assert_eq!(
        calls.load(std::sync::atomic::Ordering::SeqCst),
        1,
        "the spawn shares the background pass's discovery"
    );
}

#[derive(Clone)]
struct ConfigSession {
    inner: FakeSession,
}

impl SessionHandleBackend for ConfigSession {
    fn tool_call_detail(
        &self,
        _stable_id: String,
    ) -> mj_client::session::BoxFuture<
        '_,
        anyhow::Result<Option<mj_core::transcript::ToolCallDetailResult>>,
    > {
        Box::pin(async { Ok(None) })
    }

    fn search_prompts(
        &self,
        bundle: String,
        scope: mj_core::storage::HistoryScope,
        query: String,
        after: Option<mj_core::storage::HistoryCursor>,
        limit: usize,
    ) -> BoxFuture<'_, Result<mj_core::storage::PromptHistoryPage>> {
        self.inner
            .search_prompts(bundle, scope, query, after, limit)
    }

    fn session_prompts(&self) -> BoxFuture<'_, Result<Vec<mj_core::storage::PromptHistoryEntry>>> {
        self.inner.session_prompts()
    }

    fn config_result(&self, id: String) -> BoxFuture<'_, Result<Option<Option<String>>>> {
        self.inner.config_result(id)
    }
    fn clone_box(&self) -> Box<dyn SessionHandleBackend> {
        Box::new(self.clone())
    }
    fn session_id(&self) -> &str {
        self.inner.session_id()
    }
    fn view(&self) -> ManagedSessionView {
        self.inner.view()
    }
    fn is_stopped(&self) -> bool {
        false
    }
    fn has_changed(&self) -> Result<bool> {
        Ok(false)
    }
    fn changed(&mut self) -> BoxFuture<'_, Result<ManagedSessionView>> {
        self.inner.changed()
    }
    fn enqueue_submit(
        &self,
        id: String,
        command: RelayCommand,
    ) -> BoxFuture<'_, Result<PendingRelaySubmit>> {
        self.inner.enqueue_submit(id, command)
    }
    fn enqueue_sync(&self) -> BoxFuture<'_, Result<PendingRelaySync>> {
        self.inner.enqueue_sync()
    }
    fn respond_elicitation(
        &self,
        id: String,
        response: mj_core::elicitation::ElicitationResponse,
    ) -> BoxFuture<'_, Result<()>> {
        self.inner.respond_elicitation(id, response)
    }
    fn stop_background_task(&self, id: String) -> BoxFuture<'_, Result<()>> {
        self.inner.stop_background_task(id)
    }
    fn reviewer(
        &self,
        role: Option<String>,
        action: mj_client::session::ReviewerAction,
    ) -> BoxFuture<'_, Result<mj_client::session::ReviewerOutcome>> {
        self.inner.reviewer(role, action)
    }
}

fn config_session(
    view: ManagedSessionView,
) -> (
    SessionHandle,
    mpsc::UnboundedReceiver<(String, RelayCommand)>,
) {
    let (submitted, received) = mpsc::unbounded_channel();
    (
        SessionHandle::new(ConfigSession {
            inner: FakeSession {
                session_id: "session-1".into(),
                accepted_ordinal: 12,
                submitted,
                view: Some(view),
            },
        }),
        received,
    )
}

#[tokio::test]
async fn startup_configuration_retries_under_the_same_command_id() {
    // Deduplication lives in the worker: a submit whose id it has already
    // accepted answers with the original ordinal. The daemon's part is to
    // retry a step with the step's own id, never a fresh one.
    let (handle, mut submitted) = config_session(ready_view("gpt-5-codex"));
    for _ in 0..2 {
        assert_eq!(
            crate::daemon::startup_followup::configure_startup(
                &handle,
                "startup:model",
                "model",
                "gpt-5-codex",
                false,
                false,
            )
            .await
            .unwrap(),
            Some(12)
        );
    }
    for _ in 0..2 {
        assert_eq!(
            submitted.recv().await.unwrap(),
            (
                "startup:model".into(),
                RelayCommand::SetConfig {
                    key: "model".into(),
                    value: "gpt-5-codex".into(),
                }
            )
        );
    }
    assert!(submitted.try_recv().is_err());
}

#[tokio::test]
async fn startup_status_survives_backend_recreation_and_keeps_acceptance_ordinal() {
    if !isolated_parked_test(
        "startup_status_survives_backend_recreation_and_keeps_acceptance_ordinal",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    mj_controller::database::enqueue_startup_deliveries(vec![
        mj_controller::database::StartupDelivery {
            session_id: "child-1".into(),
            command_id: "startup:prompt".into(),
            step_json: serde_json::to_string(&crate::daemon::StartupStep::ApiPrompt {
                text: "first prompt".into(),
            })
            .unwrap(),
            phase: "pending".into(),
            group_id: Some("startup".into()),
            accepted_ordinal: None,
            error: None,
        },
    ])
    .unwrap();
    assert_eq!(
        load_startup_status("child-1".into()).await.unwrap(),
        Some(StartStatus::Pending)
    );
    mj_controller::database::set_startup_delivery_phase("startup:prompt", "delivering", None)
        .unwrap();
    mj_controller::database::set_startup_delivery_accepted("startup:prompt", Some(73)).unwrap();
    mj_controller::database::set_startup_delivery_phase("startup:prompt", "done", None).unwrap();
    let exports = ParkingExports::new(SessionState::Running, None);
    let (backend, _) = parking_backend(exports, &[], Arc::new(|| {}));
    assert_eq!(
        backend.start_status("child-1".into()).await.unwrap(),
        Some(StartStatus::Submitted { turn_id: 73 })
    );
    mj_controller::database::cancel_startup_groups("child-1").unwrap();
    assert_eq!(backend.start_status("child-1".into()).await.unwrap(), None);
}

#[tokio::test]
async fn dismissing_observed_startup_preserves_a_newer_followup() {
    if !isolated_parked_test("dismissing_observed_startup_preserves_a_newer_followup") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    for group in ["old", "new"] {
        mj_controller::database::enqueue_startup_deliveries(vec![
            mj_controller::database::StartupDelivery {
                session_id: "child-1".into(),
                command_id: format!("{group}:prompt"),
                step_json: serde_json::to_string(&crate::daemon::StartupStep::ApiPrompt {
                    text: group.into(),
                })
                .unwrap(),
                phase: "pending".into(),
                group_id: Some(group.into()),
                accepted_ordinal: None,
                error: None,
            },
        ])
        .unwrap();
        if group == "old" {
            mj_controller::database::set_startup_delivery_phase("old:prompt", "delivering", None)
                .unwrap();
            mj_controller::database::set_startup_delivery_accepted("old:prompt", Some(1)).unwrap();
            mj_controller::database::set_startup_delivery_phase("old:prompt", "done", None)
                .unwrap();
        }
    }
    mj_controller::database::dismiss_startup_group("child-1", "old").unwrap();
    assert_eq!(
        load_startup_status("child-1".into()).await.unwrap(),
        Some(StartStatus::Pending)
    );
    assert_eq!(
        mj_controller::database::next_startup_delivery("child-1")
            .unwrap()
            .unwrap()
            .command_id,
        "new:prompt"
    );
}

#[tokio::test]
async fn prompt_reports_a_session_the_manager_does_not_hold() {
    let (submitted_tx, _submitted) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "session-1".into(),
            accepted_ordinal: 1,
            submitted: submitted_tx,
            view: None,
        })),
        running_states(),
        Arc::new(NoExports),
    );
    let error = backend
        .prompt("session-2".into(), "hello".into())
        .await
        .unwrap_err();
    assert!(
        format!("{error:#}").contains("session-2 is not running"),
        "unexpected error: {error:#}"
    );
}

/// A worker whose own `hel` predates a subcommand answers clap's usage
/// failure until the session is next resumed. The live export then runs the
/// current build's control worker staged beside it, once, and leaves `hel`
/// alone.
#[cfg(unix)]
#[tokio::test]
async fn a_worker_command_an_older_hel_cannot_serve_runs_on_the_staged_control_worker() {
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    struct Stager {
        script: &'static str,
        staged: Arc<std::sync::atomic::AtomicUsize>,
    }
    impl mj_controller::targets::ControlWorkerStager for Stager {
        fn stage_control_worker(
            &self,
            _caller: &impl mj_controller::targets::CommandExecutor,
            _locator: &mj_core::targets::TargetLocator,
            _session_id: &str,
            root: &str,
        ) -> Result<()> {
            self.staged
                .fetch_add(1, std::sync::atomic::Ordering::AcqRel);
            mj_core::test_hooks::install_script_only_fake(
                std::path::Path::new(root),
                "hel-control",
                self.script,
            );
            Ok(())
        }
    }
    let run = |control_script: &'static str| {
        let directory = tempfile::tempdir().unwrap();
        let worker_root = directory.path().join(SESSION);
        std::fs::create_dir_all(&worker_root).unwrap();
        let old_hel = "#!/bin/sh\necho 'error: unrecognized subcommand' >&2\nexit 2\n";
        let hel = worker_root.join("hel");
        mj_core::test_hooks::install_script_only_fake(&worker_root, "hel", old_hel);
        let layout = SessionExportLayout {
            backend: mj_core::targets::TargetLocator::LocalBare {
                worker_root: worker_root.to_str().unwrap().to_owned(),
            },
            workspace_root: String::new(),
            primary_repository: "project".into(),
            repositories: Vec::new(),
            report_root: String::new(),
            managed_worktree: None,
        };
        let staged = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let stager = Stager {
            script: control_script,
            staged: staged.clone(),
        };
        async move {
            let result = worker_command_staging(
                layout,
                SESSION.into(),
                vec!["bundle".into()],
                "session bundle",
                None,
                stager,
            )
            .await;
            let untouched =
                std::fs::read_to_string(hel.with_extension("script")).unwrap() == old_hel;
            let staged = staged.load(std::sync::atomic::Ordering::Acquire);
            drop(directory);
            (result, staged, untouched)
        }
    };

    let (result, staged, untouched) = run("#!/bin/sh\nprintf 'bundle via %s' \"$0\"\n").await;
    let bytes = result.unwrap();
    assert!(
        String::from_utf8(bytes)
            .unwrap()
            .ends_with("/hel-control.script"),
        "the staged control worker ran the command"
    );
    assert_eq!((staged, untouched), (1, true));

    // A staged worker that does not know the subcommand either is not asked
    // again: the caller is told to resume, and nothing loops.
    let (result, staged, untouched) = run("#!/bin/sh\nexit 2\n").await;
    match result {
        Err(ExportError::Refused(reason)) => {
            assert!(reason.contains("resume the session to upgrade"), "{reason}")
        }
        other => panic!("expected an upgrade refusal, got {other:?}"),
    }
    assert_eq!((staged, untouched), (1, true));
}

/// An absent `hel` reports a local `NotFound` error, while a remote root
/// reports 127 through its shell. Both mean the same thing, and both must
/// stage the current build's control worker beside the root and rerun.
#[cfg(unix)]
#[tokio::test]
async fn a_missing_hel_is_recovered_by_staging_the_control_worker() {
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    struct Stager {
        staged: Arc<std::sync::atomic::AtomicUsize>,
    }
    impl mj_controller::targets::ControlWorkerStager for Stager {
        fn stage_control_worker(
            &self,
            _caller: &impl mj_controller::targets::CommandExecutor,
            _locator: &mj_core::targets::TargetLocator,
            _session_id: &str,
            root: &str,
        ) -> Result<()> {
            self.staged
                .fetch_add(1, std::sync::atomic::Ordering::AcqRel);
            std::fs::create_dir_all(root)?;
            mj_core::test_hooks::install_script_only_fake(
                std::path::Path::new(root),
                "hel-control",
                "#!/bin/sh\nprintf 'bundle via %s' \"$0\"\n",
            );
            Ok(())
        }
    }
    async fn run_case(
        missing_root: bool,
        hel: &'static str,
    ) -> (Result<Vec<u8>, ExportError>, usize) {
        let directory = tempfile::tempdir().unwrap();
        let worker_root = directory.path().join(SESSION);
        if !missing_root {
            std::fs::create_dir_all(&worker_root).unwrap();
            mj_core::test_hooks::install_script_only_fake(&worker_root, "hel", hel);
        }
        let layout = SessionExportLayout {
            backend: mj_core::targets::TargetLocator::LocalBare {
                worker_root: worker_root.to_str().unwrap().to_owned(),
            },
            workspace_root: String::new(),
            primary_repository: "project".into(),
            repositories: Vec::new(),
            report_root: String::new(),
            managed_worktree: None,
        };
        let staged = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let result = worker_command_staging(
            layout,
            SESSION.into(),
            vec!["bundle".into()],
            "session bundle",
            None,
            Stager {
                staged: staged.clone(),
            },
        )
        .await;
        (result, staged.load(std::sync::atomic::Ordering::Acquire))
    }

    for (missing_root, hel) in [(true, ""), (false, "#!/bin/sh\nexit 127\n")] {
        let (result, staged) = run_case(missing_root, hel).await;
        let bytes = result.unwrap();
        assert!(
            String::from_utf8(bytes)
                .unwrap()
                .ends_with("/hel-control.script"),
            "the staged control worker ran the command"
        );
        assert_eq!(staged, 1);
    }

    // A transport failure on a remote target is not proof that its `hel` is
    // missing: only a local failed lookup stages.
    let missing = || -> Result<CommandOutput> {
        Err(std::io::Error::new(std::io::ErrorKind::NotFound, "no such file").into())
    };
    let remote = mj_core::targets::TargetLocator::SshBare {
        ssh: mj_core::targets::SshTarget {
            destination: "builder".into(),
            ssh_args: Vec::new(),
            os: Default::default(),
        },
        workspace: ".local/share/hel/workspaces/x".into(),
        worker_id: None,
    };
    assert!(!should_stage_control_worker(&remote, &missing()));
    assert!(should_stage_control_worker(
        &mj_core::targets::TargetLocator::LocalBare {
            worker_root: "/workers/x".into(),
        },
        &missing()
    ));
}

/// A root kept for an `Error` session can lose its `hel`. `mj fetch` must
/// stage the control worker there and read through it, with a fresh spool for
/// the retried command.
#[cfg(unix)]
#[tokio::test]
async fn a_fetch_from_a_root_without_hel_stages_the_control_worker() {
    const CHILD: &str = "MJ_FETCH_MISSING_HEL_CHILD";
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    if std::env::var_os(CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        mj_controller::controller::test_support::IsolatedTest::new(
            mj_controller::controller::test_support::test_name(
                module_path!(),
                "a_fetch_from_a_root_without_hel_stages_the_control_worker",
            ),
        )
        .env(CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let directory = tempfile::tempdir().unwrap();
    let checkout = directory.path().join("checkout");
    std::fs::create_dir_all(&checkout).unwrap();
    let worker_root = directory.path().join("worker roots").join(SESSION);
    let mut session = mj_controller::controller::test_support::checkpoint_test_session(SESSION);
    session.state = SessionState::Error;
    session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: worker_root.clone(),
    }));
    session.target_template_id = "local-bare".into();
    session.project_directory = Some(checkout);
    mj_controller::database::save_session(&session).unwrap();

    struct Stager {
        staged: Arc<std::sync::atomic::AtomicUsize>,
    }
    impl mj_controller::targets::ControlWorkerStager for Stager {
        fn stage_control_worker(
            &self,
            _caller: &impl mj_controller::targets::CommandExecutor,
            _locator: &mj_core::targets::TargetLocator,
            _session_id: &str,
            root: &str,
        ) -> Result<()> {
            self.staged
                .fetch_add(1, std::sync::atomic::Ordering::AcqRel);
            std::fs::create_dir_all(root)?;
            mj_core::test_hooks::install_script_only_fake(
                std::path::Path::new(root),
                "hel-control",
                "#!/bin/sh\nprintf '%s\\n' '{\"kind\":\"file\",\"path\":\"/w/out\",\"length\":5}'\nprintf 'hello'\n",
            );
            Ok(())
        }
    }
    let staged = Arc::new(std::sync::atomic::AtomicUsize::new(0));
    let fetched = fetch_transfer::read_with_stager(
        SESSION.into(),
        PathBuf::from("out"),
        FetchMode::Content,
        Stager {
            staged: staged.clone(),
        },
    )
    .await
    .unwrap();
    assert_eq!(fetched.kind, mj_checkpoint::archive::FetchedKind::File);
    assert_eq!(fetched.path, "/w/out");
    assert_eq!(fetched.len(), 5);
    let mut content = String::new();
    std::io::Read::read_to_string(&mut fetched.reader(), &mut content).unwrap();
    assert_eq!(content, "hello");
    assert_eq!(staged.load(std::sync::atomic::Ordering::Acquire), 1);
}

/// A session in `Error` keeps its target and worker root but has no actor. A
/// renewed export token must land in that root rather than fail as unmanaged.
#[cfg(unix)]
#[tokio::test]
async fn a_renewed_export_token_lands_in_a_retained_root_without_a_live_actor() {
    use std::os::unix::fs::PermissionsExt;
    struct NoActor;
    impl mj_client::session::SessionControlBackend for NoActor {
        fn session(&self, session_id: String) -> BoxFuture<'_, Result<SessionHandle>> {
            Box::pin(async move { anyhow::bail!("session {session_id} is not managed") })
        }

        fn find_session(
            &self,
            _session_id: String,
        ) -> BoxFuture<'_, Result<Option<SessionHandle>>> {
            Box::pin(async { Ok(None) })
        }
    }
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    let directory = tempfile::tempdir().unwrap();
    let root = directory.path().join("workers").join(SESSION);
    std::fs::create_dir_all(&root).unwrap();
    let layout = SessionExportLayout {
        backend: mj_core::targets::TargetLocator::LocalBare {
            worker_root: root.to_string_lossy().into_owned(),
        },
        workspace_root: String::new(),
        primary_repository: "project".into(),
        repositories: Vec::new(),
        report_root: String::new(),
        managed_worktree: None,
    };
    install_renewed_session_github_token(
        &SessionControl::new(NoActor),
        SESSION,
        &layout,
        "github_app_token".into(),
    )
    .await
    .unwrap();
    assert_eq!(
        std::fs::read_to_string(root.join("github-token")).unwrap(),
        "github_app_token\n"
    );
    assert_eq!(
        std::fs::metadata(root.join("github-token"))
            .unwrap()
            .permissions()
            .mode()
            & 0o777,
        0o600
    );
}

/// A stopped session whose cleanup is deferred keeps its locator. Its work is
/// in the checkpoint, so a patch export reads that instead of addressing a
/// target that no longer runs it, and a stopped session with nothing saved is
/// told so rather than told to export a bundle.
#[tokio::test]
async fn a_stopped_sessions_patch_export_reads_its_checkpoint_even_with_a_locator() {
    struct StoppedWithLocator(SessionRecord);
    impl ExportRuntime for StoppedWithLocator {
        fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
            (session_id == self.0.id).then(|| self.0.clone())
        }
    }

    let mut record = mj_controller::controller::test_support::checkpoint_test_session("stopped-1");
    record.state = SessionState::Stopped;
    record.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: "/nonexistent/worker-root".into(),
    }));
    let (submitted_tx, _submitted) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "stopped-1".into(),
            accepted_ordinal: 1,
            submitted: submitted_tx,
            view: None,
        })),
        running_states(),
        Arc::new(StoppedWithLocator(record)),
    );
    match backend.export_patch("stopped-1".into()).await {
        Err(ExportError::Refused(reason)) => {
            assert!(reason.contains("no checkpoint"), "{reason}");
            assert!(!reason.contains("bundle"), "{reason}");
        }
        other => panic!("expected a refusal naming the missing checkpoint, got {other:?}"),
    }
    match backend.export_patch("unknown".into()).await {
        Err(ExportError::Refused(reason)) => assert!(reason.contains("unknown session")),
        other => panic!("expected a refusal, got {other:?}"),
    }
}

/// A live export runs a worker command on the target. When its request is
/// dropped (the client left, or the daemon is stopping) that command must stop
/// at once rather than run on to its five-minute timeout.
// Hard-won: review of b5c722d: dropped live export requests left their target Git/SSH subprocess running.
#[cfg(unix)]
#[tokio::test]
async fn a_dropped_live_export_request_stops_its_worker_command() {
    const SESSION: &str = "0123456789abcdef0123456789abcdef";
    let directory = tempfile::tempdir().unwrap();
    // The worker root is named for its session.
    let worker_root = directory.path().join(SESSION);
    std::fs::create_dir_all(&worker_root).unwrap();
    let pid_file = worker_root.join("pid");
    mj_core::test_hooks::install_script_only_fake(
        &worker_root,
        "hel",
        &format!(
            "#!/bin/sh\necho $$ > '{}'\nexec sleep 300\n",
            pid_file.display()
        ),
    );
    let layout = SessionExportLayout {
        backend: mj_core::targets::TargetLocator::LocalBare {
            worker_root: worker_root.to_str().unwrap().to_owned(),
        },
        workspace_root: String::new(),
        primary_repository: "project".into(),
        repositories: Vec::new(),
        report_root: String::new(),
        managed_worktree: None,
    };
    let request = mj_core::runtime::spawn(worker_command(
        layout,
        SESSION.into(),
        vec!["diff".into()],
        "session diff",
    ));
    let started = std::time::Instant::now();
    let pid = loop {
        assert!(
            !request.is_finished(),
            "the command ended before it was dropped: {:?}",
            request.await
        );
        assert!(
            started.elapsed() < Duration::from_secs(30),
            "no command started"
        );
        if let Ok(text) = std::fs::read_to_string(&pid_file)
            && let Ok(pid) = text.trim().parse::<u32>()
        {
            break pid;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    };
    let alive = mj_client::daemon::process_is_alive;
    assert!(alive(pid));
    request.abort();
    let deadline = std::time::Instant::now() + Duration::from_secs(20);
    while alive(pid) {
        assert!(
            std::time::Instant::now() < deadline,
            "the worker command outlived its request"
        );
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
}

/// A bundle of a session with no checkout comes from its stored checkpoint,
/// rebuilt in a scratch checkout, even when the session keeps a locator while
/// its cleanup is deferred (#1674). A live session's bundle is written by Git
/// on its target and never reads a checkpoint.
#[tokio::test]
async fn a_stopped_sessions_bundle_export_reads_its_stored_checkpoint() {
    struct Stopped(SessionRecord);
    impl ExportRuntime for Stopped {
        fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
            (session_id == self.0.id).then(|| self.0.clone())
        }
    }
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("stopped-1");
    record.state = SessionState::Stopped;
    record.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: "/nonexistent/worker-root".into(),
    }));
    record.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
        archive_path: "/nonexistent/checkpoint.hel.zip".into(),
        sha256: "0".repeat(64),
        created_at: "2026-08-14T12:00:00Z".into(),
        event_frontier: 0,
    }));
    let (submitted_tx, _submitted) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "stopped-1".into(),
            accepted_ordinal: 1,
            submitted: submitted_tx,
            view: None,
        })),
        running_states(),
        Arc::new(Stopped(record)),
    );
    match backend.bundle("stopped-1".into()).await {
        Err(ExportError::Refused(reason)) => {
            assert!(reason.contains("checkpoint archive"), "{reason}")
        }
        other => panic!("expected the stored checkpoint to be read, got {other:?}"),
    }
}

/// A relative export path resolves against the directory the agent runs in,
/// not the workspace root above it. For a bare project session those differ by
/// one level, which is why a file the agent had just written was refused as
/// "not in the session workspace" (#1079).
// Hard-won: f870729d: relative export paths were searched one directory above the agent working directory.
#[test]
fn a_file_export_resolves_a_relative_path_against_the_agents_directory() {
    use mj_checkpoint::checkpoint::{CheckpointRepositoryCapture, CheckpointRepositorySpec};

    // The shape `session_export_layout` builds for a bare project session whose
    // agent is launched in `/home/dev/project`.
    let bare = SessionExportLayout {
        backend: targets::TargetLocator::LocalBare {
            worker_root: "/home/dev/.local/share/hel/workers/session".into(),
        },
        workspace_root: "/home/dev".into(),
        report_root: "/home/dev/project/.mj/agents".into(),
        primary_repository: "project".into(),
        repositories: vec![CheckpointRepositorySpec {
            id: "project".into(),
            relative_destination: PathBuf::from("project"),
            capture: CheckpointRepositoryCapture::MetadataOnly,
            origin_override: None,
        }],
        managed_worktree: None,
    };
    assert_eq!(
        agent_working_directory(&bare).unwrap(),
        "/home/dev/project",
        "the workspace root is the project's parent, not where the agent runs"
    );

    // The shape it builds for a bundle session, whose agent is launched in the
    // primary repository under the target's workspace directory.
    let bundle = SessionExportLayout {
        backend: targets::TargetLocator::LocalPodman {
            container_id: "hel-session".into(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        },
        workspace_root: "/workspace".into(),
        report_root: "/workspace/.mj-agents".into(),
        primary_repository: "app".into(),
        repositories: vec![
            CheckpointRepositorySpec {
                id: "app".into(),
                relative_destination: PathBuf::from("app"),
                capture: CheckpointRepositoryCapture::RemoteWorkspace,
                origin_override: None,
            },
            CheckpointRepositorySpec {
                id: "lib".into(),
                relative_destination: PathBuf::from("lib"),
                capture: CheckpointRepositoryCapture::RemoteWorkspace,
                origin_override: None,
            },
        ],
        managed_worktree: None,
    };
    assert_eq!(agent_working_directory(&bundle).unwrap(), "/workspace/app");

    // What the target is actually asked to read. The one-repository layout is
    // bounded by the agent's own directory, so the path it is handed is the one
    // the caller typed.
    assert_eq!(
        export_root_and_path(&bare, Path::new("secret.txt")).unwrap(),
        ("/home/dev/project".to_owned(), "secret.txt".to_owned())
    );
    // The bundle is bounded by the workspace root the repositories share, so
    // the path is rewritten to start at the primary repository.
    assert_eq!(
        export_root_and_path(&bundle, Path::new("src/main.rs")).unwrap(),
        ("/workspace".to_owned(), "app/src/main.rs".to_owned())
    );

    // A secondary repository sits beside the primary one under the workspace
    // root, so `..` reaches it. Before paths resolved in the agent's directory
    // this was `lib/README.md`; it must not have become unreachable (#1079).
    assert_eq!(
        export_root_and_path(&bundle, Path::new("../lib/README.md")).unwrap(),
        ("/workspace".to_owned(), "lib/README.md".to_owned())
    );
    assert_eq!(
        export_root_and_path(&bundle, Path::new("./src/../src/main.rs")).unwrap(),
        ("/workspace".to_owned(), "app/src/main.rs".to_owned())
    );

    // Above the workspace root is refused, and the refusal names both the
    // boundary and the directory the path was resolved in.
    for escape in ["../../etc/passwd", "../.."] {
        let ExportError::Refused(message) =
            export_root_and_path(&bundle, Path::new(escape)).unwrap_err()
        else {
            panic!("{escape} must be refused, not attempted");
        };
        assert!(
            message.contains("/workspace") && message.contains("/workspace/app"),
            "the refusal names the boundary and the directory searched: {message}"
        );
    }

    // A one-repository layout has no sibling to reach, and its workspace root
    // is the parent directory holding the user's other projects, not a boundary
    // Hel owns. `..` stops at the agent's directory there.
    let ExportError::Refused(message) =
        export_root_and_path(&bare, Path::new("../other-project/.env")).unwrap_err()
    else {
        panic!("a single-repository layout must not reach outside its own directory");
    };
    assert!(
        message.contains("/home/dev/project"),
        "the refusal names the boundary: {message}"
    );
    assert!(
        !message.contains("/home/dev/other-project"),
        "the refusal does not suggest the path was looked for: {message}"
    );

    // The boundary itself is a directory a fetch can archive.
    for (layout, path, root) in [
        (&bundle, "..", "/workspace"),
        (&bare, ".", "/home/dev/project"),
    ] {
        assert_eq!(
            export_root_and_path(layout, Path::new(path)).unwrap(),
            (root.to_owned(), String::new())
        );
    }

    // What the worker is asked to fetch. A relative path arrives joined onto
    // its boundary; an absolute one, such as a report under the workspace root
    // or a probe in scratch, arrives as typed (#1327). Both may resolve only
    // inside the boundary, the report root or the target's temporary
    // directory, so a bare session's `/home/dev/other-project` stays out.
    let fetch = |layout, path: &str, mode| {
        fetch_arguments(layout, Path::new(path), mode)
            .unwrap()
            .join(" ")
    };
    assert_eq!(
        fetch(&bundle, "../lib/README.md", FetchMode::Content),
        "fetch --path /workspace/lib/README.md --root /workspace --root /workspace/.mj-agents --temp"
    );
    assert_eq!(
        fetch(&bare, "/tmp/rust-veto-cf", FetchMode::Listing),
        "fetch --path /tmp/rust-veto-cf --root /home/dev/project --root /home/dev/project/.mj/agents --temp --list"
    );
}

// Hard-won: 983f5078: DEBUG stderr lines contaminated the worker refusal returned to the caller.
#[test]
fn a_worker_refusal_is_read_without_the_log_lines_beside_it() {
    // F-13: with `RUST_LOG=debug` the worker's log shared standard error with
    // its refusal, and the 409 began with a DEBUG line.
    let refused = |stdout: &str, stderr: &str| match worker_output(
        CommandOutput {
            status: mj_checkpoint::archive::EXPORT_REFUSED_EXIT_CODE,
            stdout: stdout.as_bytes().to_vec(),
            stderr: stderr.as_bytes().to_vec(),
        },
        "branch export",
    ) {
        Err(ExportError::Refused(message)) => message,
        other => panic!("a refusal, not {other:?}"),
    };
    let log = "2026-09-23T19:52:35Z DEBUG mj_core::targets: target command finished\n";
    assert_eq!(
        refused(
            "no push remote configured\n",
            &format!("{log}no push remote configured\n")
        ),
        "no push remote configured"
    );
    // A worker from before the change says it only on standard error.
    assert_eq!(
        refused("", "no push remote configured\n"),
        "no push remote configured"
    );
    assert_eq!(refused("", ""), "branch export was refused by the target");
}

#[test]
fn session_diff_reports_an_older_workers_usage_error_as_an_upgrade_refusal() {
    let output = CommandOutput {
        status: CLAP_USAGE_EXIT_CODE,
        stdout: Vec::new(),
        stderr: b"error: unexpected argument '--path=-literal' found".to_vec(),
    };
    match worker_output(output, "session diff") {
        Err(ExportError::Refused(reason)) => {
            assert!(reason.contains("session diff"));
            assert!(reason.contains("resume the session to upgrade"));
        }
        other => panic!("expected an upgrade refusal, got {other:?}"),
    }
}

fn finished_turn(command_id: &str) -> mj_core::state::MaterializedTurnOutcome {
    mj_core::state::MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: command_id.into(),
        accepted_ordinal: Some(3),
        turn_start_position: Some(3),
        completed_ordinal: 9,
        completed_at_ms: 1,
        outcome: mj_core::state::TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
    }
}

// Hard-won: #1725: a turn completing between the committed read and the report
// read paired an older finish identity with a newer report.
#[tokio::test]
async fn child_snapshots_reads_turn_and_report_from_one_store_snapshot() {
    if !isolated_parked_test("child_snapshots_reads_turn_and_report_from_one_store_snapshot") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 3;
    conversation.applied_event_digest = format!("{:064x}", 3);
    conversation.last_turn_outcome = Some(finished_turn("old-turn"));
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    assert_eq!(
        mj_controller::database::committed_state()
            .unwrap()
            .unwrap()
            .turns
            .get("child-1")
            .unwrap()
            .state
            .2
            .as_ref()
            .unwrap()
            .command_id,
        "old-turn"
    );
    // A newer turn commits in SQLite without a writer publication, exactly as
    // a concurrent completion landing between the two old reads would.
    let mut new_turn = finished_turn("new-turn");
    new_turn.accepted_ordinal = Some(4);
    new_turn.turn_start_position = Some(4);
    new_turn.completed_ordinal = 5;
    let mut wake = finished_turn("mailbox-wake-12345678");
    wake.accepted_ordinal = Some(6);
    wake.turn_start_position = Some(6);
    wake.completed_ordinal = 7;
    wake.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
    };
    let connection = rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
    connection
        .execute(
            "UPDATE materialized_sessions SET last_turn_outcome_json=?1 WHERE session_id='child-1'",
            [serde_json::json!({"raw_outcome": new_turn}).to_string()],
        )
        .unwrap();
    connection
        .execute(
            "INSERT INTO session_turn_usage VALUES ('child-1',?1,?2,?3,?4)",
            rusqlite::params![
                wake.command_id,
                wake.completed_ordinal,
                wake.turn_start_position,
                serde_json::json!({"raw_outcome": wake}).to_string()
            ],
        )
        .unwrap();
    connection
        .execute(
            "INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms)
             VALUES ('child-1','new-mail',1,'wake','mailbox-wake-12345678',1)",
            [],
        )
        .unwrap();
    drop(connection);
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "parent-1".into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: None,
        })),
        running_states(),
        ParkingExports::new(SessionState::Parked, None),
    );
    let (observed, _) = backend
        .child_snapshots(vec!["child-1".into()])
        .await
        .unwrap();
    let (_, summary, progress) = &observed[0];
    assert_eq!(
        progress.answer.as_ref().unwrap().command_id,
        "new-turn",
        "the finish identity must come from the same snapshot as the report"
    );
    assert_eq!(progress.finished_span, Some((4, 5)));
    let ChildReportSelection::Selected(Some(view)) = &progress.report_view else {
        panic!("the newer turn has a report view");
    };
    assert_eq!(view.command_id, "new-turn");
    assert_eq!(progress.unanswered_event_keys, ["new-mail"]);
    assert_eq!(
        summary.as_ref().unwrap().execution,
        MaterializedExecutionState::Idle
    );
}

/// A failed turn's reason comes from the projected report view, not from a
/// second copy of the body fetched into the progress snapshot.
#[tokio::test]
async fn a_failed_turn_reads_its_reason_from_the_projected_report_view() {
    if !isolated_parked_test("a_failed_turn_reads_its_reason_from_the_projected_report_view") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    let mut turn = finished_turn("task");
    turn.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: "refusal".into(),
    };
    conversation.last_turn_outcome = Some(turn);
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    let body = mj_core::state::TranscriptBody::Agent {
        chunks: vec![serde_json::json!({
            "content": {"type": "text", "text": "the provider refused this request"}
        })],
        streaming: false,
    };
    let connection = rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
    connection
        .execute(
            "INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,item_kind,body_json) VALUES ('child-1','answer',5,5,5,5,'agent',?1)",
            [serde_json::to_string(&body).unwrap()],
        )
        .unwrap();
    drop(connection);
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "parent-1".into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: None,
        })),
        running_states(),
        ParkingExports::new(SessionState::Parked, None),
    );
    let (observed, _) = backend
        .child_snapshots(vec!["child-1".into()])
        .await
        .unwrap();
    let (_, _, progress) = &observed[0];
    assert_eq!(
        progress.failure_message, None,
        "the failure body belongs to the projected report view alone"
    );
    let ChildReportSelection::Selected(Some(view)) = &progress.report_view else {
        panic!("the failed turn has a projected report view");
    };
    assert_eq!(
        view.final_message.as_deref(),
        Some("the provider refused this request")
    );
    assert_eq!(
        progress.state,
        ChildState::Failed {
            state: "failed",
            reason: "the provider refused this request".into(),
            provider_failure: false,
        }
    );
}

/// An idle child that still owes its report is not finished: Mjolnir is about
/// to remind it. A delivered report is the child's output, not its last
/// message, and the answer says which one it is.
#[test]
fn a_childs_report_decides_whether_an_idle_child_is_finished() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: 4,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: Some("Done.".into()),
        last_user_message: None,
        last_agent_message_follows_last_user: true,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };
    let status = |report: &ReportState| {
        subagent_status(
            Some(&record),
            Some(&summary),
            None,
            Some("Done."),
            false,
            &ChildProgress::settled(report.clone()),
        )
    };

    let (state, _, finished) = status(&ReportState::Pending { remind: true });
    assert_eq!((state.as_str(), finished), ("running", false));
    assert_eq!(
        report_source(&state, &ReportState::Pending { remind: true }),
        None
    );

    let delivered = ReportState::Delivered("the full report".into());
    let (state, output, finished) = status(&delivered);
    assert_eq!(
        (state.as_str(), output.as_deref(), finished),
        ("completed", Some("the full report"), true)
    );
    assert_eq!(report_source(&state, &delivered), Some("handback"));

    let (state, output, _) = status(&ReportState::Fallback);
    assert_eq!(output.as_deref(), Some("Done."));
    assert_eq!(
        report_source(&state, &ReportState::Fallback),
        Some("last_message")
    );
}

/// Nothing to remind: the child has no tool, or its next task is already
/// queued. Neither case reaches the store or the child.
#[tokio::test]
async fn a_child_without_the_tool_or_with_queued_work_is_not_reminded() {
    let (submitted_tx, mut submitted) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 1,
            submitted: submitted_tx,
            view: None,
        })),
        running_states(),
        Arc::new(NoExports),
    );
    let turn = finished_turn("task");
    assert_eq!(
        backend
            .remind_subagent_to_hand_back(
                "child-1",
                false,
                &turn,
                &mj_core::subagent::Liveness::Known(None),
                &[],
                None,
            )
            .await
            .unwrap(),
        ReportNudge::NotOwed
    );
    assert_eq!(
        backend
            .remind_subagent_to_hand_back(
                "child-1",
                true,
                &turn,
                &mj_core::subagent::Liveness::Known(None),
                &["api-next".into()],
                None,
            )
            .await
            .unwrap(),
        ReportNudge::NotOwed
    );
    assert!(
        submitted.try_recv().is_err(),
        "no prompt may reach the child"
    );
}

const HANDBACK_TEST_CHILD: &str = "MJ_HANDBACK_TEST_CHILD";

/// A child that ended its turn without a report is reminded once, with a
/// prompt its transcript shows, and the reminder is recorded so the next look
/// at the same turn does not send another.
#[tokio::test]
async fn a_child_that_owes_its_report_is_reminded_once() {
    if std::env::var_os(HANDBACK_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        mj_controller::controller::test_support::IsolatedTest::new(
            mj_controller::controller::test_support::test_name(
                module_path!(),
                "a_child_that_owes_its_report_is_reminded_once",
            ),
        )
        .env(HANDBACK_TEST_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let (submitted_tx, mut submitted) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 1,
            submitted: submitted_tx,
            view: None,
        })),
        running_states(),
        Arc::new(NoExports),
    );
    let turn = finished_turn("task");

    assert_eq!(
        backend
            .remind_subagent_to_hand_back(
                "child-1",
                true,
                &turn,
                &mj_core::subagent::Liveness::Known(None),
                &[],
                None,
            )
            .await
            .unwrap(),
        ReportNudge::Pending
    );
    let (command_id, command) = submitted.recv().await.unwrap();
    assert!(
        mj_core::subagent::is_handback_reminder(&command_id),
        "{command_id}"
    );
    assert_eq!(
        command,
        RelayCommand::HandbackReminder {
            completed_command_id: "task".into(),
            completed_ordinal: turn.completed_ordinal,
            running: Vec::new(),
        }
    );
    let recorded = mj_controller::database::load_subagent_report("child-1").unwrap();
    assert_eq!(
        recorded.reminder.as_ref().map(|reminder| (
            reminder.command_id.as_str(),
            reminder.for_command_id.as_str()
        )),
        Some((command_id.as_str(), "task"))
    );

    assert_eq!(
        backend
            .remind_subagent_to_hand_back(
                "child-1",
                true,
                &turn,
                &mj_core::subagent::Liveness::Known(None),
                &[],
                None,
            )
            .await
            .unwrap(),
        ReportNudge::Pending,
        "the already admitted reminder still owns the pending report"
    );
    assert!(submitted.try_recv().is_err());
}

/// A child hands back one report per turn. The report is recorded against the
/// turn that is running, a repeat in the same turn is refused without being an
/// error, and a session that is not such a child cannot hand anything back.
// Hard-won: cba38b09c: ordinary report limits rejected a complete reviewer report.
#[tokio::test]
async fn a_child_hands_back_one_report_per_turn() {
    if std::env::var_os(HANDBACK_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        mj_controller::controller::test_support::IsolatedTest::new(
            mj_controller::controller::test_support::test_name(
                module_path!(),
                "a_child_hands_back_one_report_per_turn",
            ),
        )
        .env(HANDBACK_TEST_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    mj_controller::database::save_session(&parent_record("parent-1", "parent")).unwrap();
    let mut child = parent_record("child-1", "helper");
    child.title = "child".into();
    mj_controller::database::save_subagent_session(
        &child,
        &mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: "child-1".into(),
            parent_session_id: "parent-1".into(),
            task_name: "audit deps".into(),
            profile_id: "helper".into(),
            model: None,
            effort: None,
            working_directory: Default::default(),
            initial_prompt: "check the lockfile".into(),
            request_key: "request-1".into(),
            created_at: "2026-09-24T00:00:00Z".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: true,
            orchestrator: false,
        },
    )
    .unwrap();
    let mut view = ready_view("model");
    view.snapshot.as_mut().unwrap().materialized.active_turn =
        Some(mj_core::state::MaterializedTurn {
            command_id: "task".into(),
            accepted_ordinal: Some(3),
            turn_start_position: 3,
            started_at_ms: 1,
            steered_into: None,
        });
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: Some(view.clone()),
        })),
        running_states(),
        Arc::new(NoExports),
    ));
    let hand_back = |session: &str, message: &str| {
        let backend = backend.clone();
        let session = session.to_owned();
        let message = message.to_owned();
        async move {
            backend
                .execute_subagent_tool(
                    session,
                    mj_core::subagent::SubagentToolRequest {
                        originating_command_id: None,
                        request_id: "request".into(),
                        created_at_ms: 0,
                        action: mj_core::subagent::SubagentToolAction::Handback { message },
                    },
                )
                .await
        }
    };

    let worker_report = "é".repeat(mj_core::subagent::MAX_HANDBACK_CHARS);
    let first = hand_back("child-1", &worker_report).await;
    assert!(!first.is_error, "{}", first.message);
    assert!(
        first.message.contains("\"delivered\": true"),
        "{}",
        first.message
    );
    let recorded = mj_controller::database::load_subagent_report("child-1").unwrap();
    assert_eq!(
        recorded
            .handback
            .map(|handback| (handback.command_id, handback.message)),
        Some(("task".to_owned(), worker_report))
    );

    let second = hand_back("child-1", "a second report").await;
    assert!(!second.is_error, "{}", second.message);
    assert!(
        second.message.contains("already delivered"),
        "{}",
        second.message
    );

    let empty = hand_back("child-1", "  ").await;
    assert!(
        empty.is_error && empty.message.contains("cannot be empty"),
        "{}",
        empty.message
    );

    // A report past the cap is refused, and the refusal says where the
    // details go, so the child can retry with a short report.
    let long = hand_back(
        "child-1",
        &"é".repeat(mj_core::subagent::MAX_HANDBACK_CHARS + 1),
    )
    .await;
    assert!(long.is_error, "{}", long.message);
    assert!(
        long.message.contains("report directory") && long.message.contains("4000"),
        "{}",
        long.message
    );

    let stranger = hand_back("parent-1", "a report").await;
    assert!(stranger.is_error, "{}", stranger.message);
    assert!(
        stranger.message.contains("only for a Mjolnir sub-agent"),
        "{}",
        stranger.message
    );

    for (id, kind) in [
        ("reviewer-1", mj_core::subagent::SubagentKind::Reviewer),
        ("oracle-1", mj_core::subagent::SubagentKind::Oracle),
    ] {
        let advisor = parent_record(id, "helper");
        let mut relation = mj_controller::database::load_subagent("child-1")
            .unwrap()
            .unwrap();
        relation.kind = kind;
        relation.child_session_id = advisor.id.clone();
        relation.request_key = format!("{id}-request");
        mj_controller::database::save_subagent_session(&advisor, &relation).unwrap();
        let backend = Arc::new(ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: advisor.id.clone(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: Some(view.clone()),
            })),
            running_states(),
            Arc::new(NoExports),
        ));
        let hand_back = |message: String| {
            backend.execute_subagent_tool(
                advisor.id.clone(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: format!("{id}-report"),
                    created_at_ms: 0,
                    action: mj_core::subagent::SubagentToolAction::Handback { message },
                },
            )
        };
        // Refusal must not consume this turn's handback; the boundary-sized
        // Unicode report must then reach the durable record without truncation.
        let too_long = hand_back("é".repeat(65_537)).await;
        assert!(too_long.is_error, "{kind:?}: {}", too_long.message);
        assert!(too_long.message.contains("65536"), "{}", too_long.message);
        assert!(
            mj_controller::database::load_subagent_report(id)
                .unwrap()
                .handback
                .is_none()
        );
        let title = "- [P1] Preserve the complete finding — src/lib.rs:1\n";
        let message = format!("{title}{}", "é".repeat(65_536 - title.chars().count()));
        let accepted = hand_back(message.clone()).await;
        assert!(!accepted.is_error, "{kind:?}: {}", accepted.message);
        let report = mj_controller::database::load_subagent_report(id)
            .unwrap()
            .handback
            .unwrap();
        assert_eq!(report.message, message);
        if kind == mj_core::subagent::SubagentKind::Reviewer {
            assert!(matches!(
                mj_review::verdict::review_output_verdict(&report.message),
                mj_core::review::verdict::ReviewVerdict::Findings { .. }
            ));
        }
    }
}

/// Found in a live run: a parent waited right after spawning, the store had
/// not seen the child's first turn yet, and the idle child read as completed
/// with no output. A child is not done until a finished turn reaches the
/// parent's newest prompt, and a turn that failed says so and why.
// Hard-won: a91cfd04: a live child was reported completed before its first turn reached the store.
#[test]
fn a_child_is_done_only_when_its_newest_prompt_is_answered_and_says_how_it_failed() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: 4,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: None,
        last_user_message: None,
        last_agent_message_follows_last_user: false,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };
    let progress =
        |awaited: Option<u64>, answered: Option<u64>, failed: Option<(&'static str, &str)>| {
            ChildProgress {
                report_view: ChildReportSelection::Unloaded,
                unanswered_event_keys: Vec::new(),
                finished_span: None,
                last_completed_ordinal: answered.map(|ordinal| ordinal + 1),
                report: ReportState::Fallback,
                awaited_ordinal: awaited,
                answer: answered.map(|ordinal| {
                    let mut turn = finished_turn("task");
                    turn.accepted_ordinal = Some(ordinal);
                    turn
                }),
                state: failed.map_or(ChildState::NoFailure, |(state, reason)| {
                    ChildState::Failed {
                        state,
                        reason: reason.to_owned(),
                        provider_failure: false,
                    }
                }),
                failure_message: None,
                wake_error: None,
                report_dir: None,
            }
        };
    let status = |start: Option<&StartStatus>, progress: &ChildProgress| {
        subagent_status(Some(&record), Some(&summary), start, None, false, progress)
    };

    // The first prompt was accepted as turn 20; no turn has finished yet.
    let submitted = StartStatus::Submitted { turn_id: 20 };
    assert_eq!(
        status(Some(&submitted), &progress(None, None, None)),
        ("running".into(), None, false)
    );
    // The same, known from the store after the start follow-up is forgotten.
    assert_eq!(
        status(None, &progress(Some(20), None, None)),
        ("running".into(), None, false)
    );
    // A follow-up prompt the finished turn is older than.
    assert!(!status(None, &progress(Some(45), Some(20), None)).2);
    // Answered, and the turn hit a usage limit.
    assert_eq!(
        status(
            None,
            &progress(
                Some(20),
                Some(20),
                Some(("failed", "You've hit your usage limit."))
            )
        ),
        (
            "failed".into(),
            Some("You've hit your usage limit.".into()),
            true
        )
    );
    assert_eq!(report_source("failed", &ReportState::Fallback), None);
}

/// #1160: a Codex child whose profile could not sign in died on its first
/// request, and `wait` handed its parent the error text as the child's report.
/// The parent concluded the profile was dead. The answer now says the turn
/// failed, which profile's login was refused, and what fixes it.
// Hard-won: 1b077959: refused child credentials were reported as task output without naming the broken profile.
#[test]
fn a_child_whose_login_was_refused_fails_naming_its_profile_and_the_fix() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: 4,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: Some(
            "Your access token could not be refreshed. Please log out and sign in again.".into(),
        ),
        last_user_message: None,
        last_agent_message_follows_last_user: true,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };
    let progress = ChildProgress {
        report_view: ChildReportSelection::Unloaded,
        unanswered_event_keys: Vec::new(),
        finished_span: None,
        last_completed_ordinal: Some(21),
        report: ReportState::Fallback,
        awaited_ordinal: Some(20),
        answer: Some({
            let mut turn = finished_turn("task");
            turn.accepted_ordinal = Some(20);
            turn
        }),
        state: ChildState::Refused {
            profile_id: "codex4".into(),
        },
        failure_message: None,
        wake_error: None,
        report_dir: None,
    };
    let expected = "profile codex4: the provider refused this login (not a task error); it stays unavailable until repaired with `mj login --profile codex4`, then spawn again";

    let (state, output, finished) =
        subagent_status(Some(&record), Some(&summary), None, None, false, &progress);
    assert_eq!(
        (state.as_str(), output.as_deref(), finished),
        ("failed", Some(expected), true)
    );
    let entry = super::wait_agent_entry("child", &state, output, finished, &progress, false);
    assert_eq!(entry["state"], "failed", "{entry}");
    assert_eq!(entry["output"], expected, "{entry}");
    assert_eq!(entry["report_source"], serde_json::Value::Null, "{entry}");
    assert_eq!(
        entry["failure"],
        serde_json::json!({"kind": "login_invalid", "profile_id": "codex4"}),
        "{entry}"
    );

    // A report the child did hand back is still its report.
    let delivered = ChildProgress {
        report: ReportState::Delivered("done".into()),
        ..progress
    };
    assert_eq!(
        subagent_status(Some(&record), Some(&summary), None, None, false, &delivered),
        ("completed".into(), Some("done".into()), true)
    );
}

// Hard-won: #1581: a child with a renewed login was reported as login_invalid when its worker stopped publishing its retry wait.
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn renewed_child_login_without_a_worker_hold_is_reported_as_retryable() {
    if !isolated_parked_test("renewed_child_login_without_a_worker_hold_is_reported_as_retryable") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("renewed", "revoked").await;
    fixture.conclude_failure();
    let backend = fixture.backend();
    let renewed = fixture.renewed_token();
    fixture.rejected.lock().unwrap().start_delivery(
        &mj_core::credentials::PassTarget::unpublished(&fixture.target()),
        &renewed,
    );
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::NotFinished
    ));
    fixture.rejected.lock().unwrap().observe_worker(
        "helper",
        "child-1",
        Some(mj_core::credentials::WorkerPublication::new(
            Some(&renewed),
            None,
            9,
        )),
    );
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    let report = child_login_mailbox_report();
    assert_eq!(report.state, "failed");
    assert!(report.failure.is_none(), "{report:?}");
    assert_eq!(report.promptable, Some(true));
    let output = report.output.unwrap();
    assert!(
        output.contains("helper") && output.contains("login was renewed"),
        "{output}"
    );
}

// Hard-won: #1581: a checkpoint barrier dropped the worker's retry publication and the parent was told the child failed seconds before the retry was submitted.
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn a_login_renewed_during_a_checkpoint_barrier_never_reports_the_child() {
    if !isolated_parked_test("a_login_renewed_during_a_checkpoint_barrier_never_reports_the_child")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("renewed", "revoked").await;
    fixture.conclude_failure();
    let backend = fixture.backend();
    let failed = fixture.failed_token();
    let renewed = fixture.renewed_token();
    let not_told = || async {
        assert!(matches!(
            backend
                .reconcile_child_report("parent-1", "child-1", 9)
                .await
                .unwrap(),
            ChildReport::NotFinished
        ));
        assert!(
            mj_controller::database::pending_mailbox_events(10)
                .unwrap()
                .is_empty()
        );
    };
    // The turn failed on the old token and the renewed login is on its way.
    fixture.rejected.lock().unwrap().start_delivery(
        &mj_core::credentials::PassTarget::unpublished(&fixture.target()),
        &renewed,
    );
    fixture.publish_worker(Some(&failed), Some(&failed));
    not_told().await;
    // The checkpoint barrier begins and the new login is installed during it.
    // The worker keeps publishing its intent; only its submit waits.
    fixture.rejected.lock().unwrap().observe_worker(
        "helper",
        "child-1",
        Some(mj_core::credentials::WorkerPublication::new(
            Some(&renewed),
            None,
            9,
        )),
    );
    fixture.publish_worker(Some(&failed), Some(&renewed));
    not_told().await;
    // Releasing the barrier lets the worker submit its retry, which starts a
    // turn; the worker's own test covers that step.
}

// Hard-won: #1581: a child whose worker owed a retry that could never be delivered was held as running forever.
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn a_retry_owed_but_never_delivered_is_reported_not_held() {
    if !isolated_parked_test("a_retry_owed_but_never_delivered_is_reported_not_held") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("renewed", "revoked").await;
    fixture.conclude_failure();
    let backend = fixture.backend();
    let failed = fixture.failed_token();
    fixture.rejected.lock().unwrap().record_delivery(
        &fixture.target(),
        &fixture.renewed_token(),
        mj_core::credentials::LoginDeliveryState::Concluded {
            reason: "relay connection is leased".into(),
        },
        None,
    );
    fixture.publish_worker(Some(&failed), Some(&failed));
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    let report = child_login_mailbox_report();
    assert_eq!(report.state, "failed");
    assert!(report.failure.is_none(), "{report:?}");
    assert_eq!(report.promptable, Some(true));
    let output = report.output.unwrap();
    assert!(output.contains("relay connection is leased"), "{output}");
}

// Hard-won: c30d42961: a connected worker without a held-login fingerprint was held as Deciding forever
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn a_connected_worker_publishing_no_login_is_reported_once_reconciled() {
    if !isolated_parked_test("a_connected_worker_publishing_no_login_is_reported_once_reconciled") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("renewed", "revoked").await;
    fixture.conclude_failure();
    // A worker older than protocol 69, or one whose credential read failed,
    // publishes views with no login. No delivery can be pending for it.
    fixture.publish_worker(None, None);
    let backend = fixture.backend();
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    let report = child_login_mailbox_report();
    assert_eq!(report.state, "failed");
    assert_eq!(report.promptable, Some(true));
}

// Hard-won: c8d6236b7: a child moved to another profile after its failure was held as Deciding forever
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn a_child_moved_to_another_profile_is_reported_once_reconciled() {
    if !isolated_parked_test("a_child_moved_to_another_profile_is_reported_once_reconciled") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("renewed", "revoked").await;
    fixture.conclude_failure();
    // The failed turn ran on `helper`; the session then moved to another
    // profile, so its worker publishes under that one.
    fixture
        .published
        .store(true, std::sync::atomic::Ordering::SeqCst);
    fixture.rejected.lock().unwrap().observe_worker(
        "other",
        "child-1",
        Some(mj_core::credentials::WorkerPublication::new(
            Some("other-login"),
            None,
            9,
        )),
    );
    let backend = fixture.backend();
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    let report = child_login_mailbox_report();
    assert_eq!(report.state, "failed");
    assert_eq!(report.promptable, Some(true));
}

// Hard-won: #1581: a worker that withdrew its retry (a question or paused goal waits on a person) still looked busy to the parent.
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn a_withdrawn_retry_intent_does_not_hold_the_child() {
    if !isolated_parked_test("a_withdrawn_retry_intent_does_not_hold_the_child") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("renewed", "revoked").await;
    fixture.conclude_failure();
    let backend = fixture.backend();
    let renewed = fixture.renewed_token();
    fixture.rejected.lock().unwrap().record_delivery(
        &fixture.target(),
        &fixture.renewed_token(),
        mj_core::credentials::LoginDeliveryState::Concluded {
            reason: "worker reports holding the current login".into(),
        },
        None,
    );
    // The worker holds the renewed login but no longer owes a retry.
    fixture.publish_worker(None, Some(&renewed));
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    let report = child_login_mailbox_report();
    assert_eq!(report.promptable, Some(true));
    assert!(report.failure.is_none(), "{report:?}");
}

#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn pending_child_login_reconciliation_blocks_reporting_until_current_login_is_refused() {
    if !isolated_parked_test(
        "pending_child_login_reconciliation_blocks_reporting_until_current_login_is_refused",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("same", "same").await;
    let cause = fixture.result.trigger.as_ref().unwrap();
    let (targets, _) = tokio::sync::watch::channel(Vec::new());
    let (triggers, mut queued) = mpsc::unbounded_channel();
    let sync = mj_core::credentials::CredentialSyncHandle {
        targets: Arc::new(targets),
        triggers,
    };
    let mut tracker = crate::pollers::CredentialSyncSignalTracker::default();
    tracker.observe(
        &cause.session_id,
        "helper",
        mj_core::credentials::CredentialSyncSignal {
            ordinal: cause.ordinal,
            reason: cause.reason,
            login_fingerprint: cause.login_fingerprint.clone(),
        },
    );
    crate::pollers::schedule_due_credential_syncs(
        &mut tracker,
        &sync,
        &fixture.rejected,
        std::time::Instant::now(),
    );
    assert_eq!(queued.try_recv().unwrap().cause.as_ref(), Some(cause));
    let backend = fixture.backend();
    let (_, children) = backend.notification_children("parent-1").await.unwrap();
    assert_eq!(children[0].state, "running");
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::NotFinished
    ));
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );

    fixture
        .rejected
        .lock()
        .unwrap()
        .observe(&fixture.result, &fixture.profile);
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    let report = child_login_mailbox_report();
    assert_eq!(report.failure.unwrap()["kind"], "login_invalid");
    assert_eq!(report.promptable, None);
}

#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn child_login_failure_without_a_registry_record_is_promptable_after_restart() {
    if !isolated_parked_test(
        "child_login_failure_without_a_registry_record_is_promptable_after_restart",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("same", "same").await;
    let backend = fixture.backend_with_view(None);
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let report = child_login_mailbox_report();
    assert_eq!(report.state, "failed");
    assert!(report.failure.is_none(), "{report:?}");
    assert_eq!(report.promptable, Some(true));
    assert!(report.output.unwrap().contains("no result for this turn"));
}

// Hard-won: #1581: text from a failed wake was treated as proof the current login was refused.
#[cfg(not(target_os = "macos"))]
#[tokio::test]
async fn failed_wake_requires_typed_evidence_for_the_current_login() {
    use mj_core::credentials::LoginFingerprint;
    use mj_core::subagent::WakeFailure;

    if !isolated_parked_test("failed_wake_requires_typed_evidence_for_the_current_login") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let fixture = ChildLoginReportFixture::new("current", "older").await;
    fixture.exports.set_child_state(SessionState::Parked);
    let backend = fixture.backend();
    let detail = "login_invalid: workspace routing discovery unauthorized (401)";
    let current = LoginFingerprint::read_file(
        HarnessKind::Claude,
        &fixture.profile.authentication_marker(),
    )
    .unwrap()
    .unwrap();
    let stale = LoginFingerprint::AccessToken(
        fixture
            .result
            .trigger
            .as_ref()
            .unwrap()
            .login_fingerprint
            .clone()
            .unwrap(),
    );
    for (staged_login, refused) in [(Some(current), true), (Some(stale), false), (None, false)] {
        let error = staged_login.map_or_else(
            || detail.to_owned(),
            |staged_login| {
                WakeFailure::Authentication {
                    profile_id: "helper".into(),
                    staged_login,
                }
                .encode(detail)
                .unwrap()
            },
        );
        {
            let mut records = fixture.exports.records.lock().unwrap();
            let record = records.get_mut("child-1").unwrap();
            record.last_error = Some(error);
            mj_controller::database::save_session(record).unwrap();
        }
        let (_, children) = backend.notification_children("parent-1").await.unwrap();
        let child = &children[0];
        let mut entry = wait_agent_entry(
            "child-1",
            &child.state,
            child.output.clone(),
            child.finished,
            &child.progress,
            false,
        );
        mark_promptable(
            &mut entry,
            &child.state,
            &child.progress,
            child.record.as_ref(),
        );
        assert_eq!(entry["state"], "failed", "{entry}");
        assert_eq!(
            entry["failure"]["kind"] == "login_invalid",
            refused,
            "{entry}"
        );
        assert_eq!(entry["promptable"] == true, !refused, "{entry}");
        assert!(
            !entry["output"].as_str().unwrap().contains("wake evidence"),
            "{entry}"
        );
    }
}

#[cfg(not(target_os = "macos"))]
struct ChildLoginReportFixture {
    _home: tempfile::TempDir,
    profile: mj_core::config::HarnessProfile,
    result: mj_core::credentials::CredentialSyncResult,
    rejected: Arc<Mutex<mj_core::credentials::RejectedLogins>>,
    catalog: Arc<ProfileCatalog>,
    conversation: mj_core::state::MaterializedSession,
    exports: Arc<ParkingExports>,
    /// Whether the test has published a worker view itself.
    published: std::sync::atomic::AtomicBool,
}

#[cfg(not(target_os = "macos"))]
impl ChildLoginReportFixture {
    async fn new(current: &str, failed: &str) -> Self {
        use mj_core::credentials::*;
        let home = tempfile::tempdir().unwrap();
        let login = |token| {
            serde_json::to_vec(&serde_json::json!({
                "claudeAiOauth": {"accessToken": token, "expiresAt": 1}
            }))
            .unwrap()
        };
        let login_fingerprint = claude_access_token_fingerprint(&login(failed));
        let current_login = login(current);
        std::fs::write(home.path().join(".credentials.json"), &current_login).unwrap();
        let catalog = ProfileCatalog::with_probe(counting_probe(Default::default()));
        let mut config = test_config(&[("helper", HarnessKind::Claude)]);
        let profile = config.profiles.get_mut("helper").unwrap();
        profile.home = home.path().into();
        let profile = profile.clone();
        catalog.sync_now(&config).await;

        store_parent_and_child("child-1");
        let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
        conversation.applied_event_ordinal = 9;
        conversation.applied_event_digest = format!("{:064x}", 9);
        let mut turn = finished_turn("task");
        turn.outcome = mj_core::state::TurnOutcomeKind::Completed {
            stop_reason: "error".into(),
        };
        turn.diagnostic = Some(mj_core::diagnostic::TurnDiagnostic {
            code: Some(agent_client_protocol::ErrorCode::AUTH_REQUIRED.to_string()),
            login_fingerprint: login_fingerprint.clone(),
            ..mj_core::diagnostic::TurnDiagnostic::from_provider(
                &serde_json::json!({"message": "Authentication required"}),
            )
            .unwrap()
        });
        conversation.last_turn_outcome = Some(turn);
        mj_controller::database::save_materialized_session(&conversation).unwrap();
        let result = CredentialSyncResult {
            profile_id: "helper".into(),
            trigger: Some(CredentialSyncCause {
                session_id: "child-1".into(),
                ordinal: 9,
                reason: CredentialSyncReason::AuthenticationFailure,
                login_fingerprint,
            }),
            failure: None,
            outcomes: vec![CredentialSyncOutcome {
                session_id: "child-1".into(),
                unchanged_login: Some(CredentialSnapshot::of(HarnessKind::Claude, &current_login)),
                current_access_token: claude_access_token_fingerprint(&current_login),
                outcome: Ok(vec![]),
                step_failures: vec![],
            }],
            partial: false,
        };
        Self {
            _home: home,
            result,
            profile,
            catalog,
            rejected: Default::default(),
            conversation,
            exports: ParkingExports::new(SessionState::Running, None),
            published: Default::default(),
        }
    }

    /// The sync reached the child and the profile's login had been renewed.
    fn conclude_failure(&self) {
        let mut rejected = self.rejected.lock().unwrap();
        rejected.accept("helper", self.result.trigger.as_ref().unwrap());
        rejected.observe(&self.result, &self.profile);
    }

    fn failed_token(&self) -> String {
        self.result
            .trigger
            .as_ref()
            .unwrap()
            .login_fingerprint
            .clone()
            .unwrap()
    }

    fn renewed_token(&self) -> String {
        let Some(mj_core::credentials::LoginFingerprint::AccessToken(renewed)) =
            mj_core::credentials::LoginFingerprint::read_file(
                self.profile.kind,
                &self.profile.authentication_marker(),
            )
            .unwrap()
        else {
            panic!("expected the fixture to have a renewed login");
        };
        renewed
    }

    fn target(&self) -> mj_core::credentials::CredentialSyncTarget {
        mj_core::credentials::CredentialSyncTarget {
            session_id: "child-1".into(),
            profile_id: "helper".into(),
            harness: self.profile.kind,
            profile_home: self.profile.home.clone(),
            skill_sources: mj_core::skills::SkillSources::for_home(&self.profile.home),
            aws_credentials: None,
            skips_login_file_sync: false,
            sync_github_token: false,
            github: Default::default(),
            skills_scope: mj_core::skills::SkillsScope::Localhost,
            spec: mj_core::targets::CommandSpec::new("unused", Vec::<String>::new()),
        }
    }

    /// What the connected worker's published view says about the retry,
    /// recorded as the daemon records it when it publishes the view.
    fn publish_worker(&self, intent: Option<&str>, held: Option<&str>) {
        self.published
            .store(true, std::sync::atomic::Ordering::SeqCst);
        self.rejected.lock().unwrap().observe_worker(
            "helper",
            "child-1",
            Some(mj_core::credentials::WorkerPublication::new(
                held, intent, 9,
            )),
        );
    }

    fn backend(&self) -> ApiBackend {
        // The connected worker's first publication: it still holds the failed
        // login and owes no retry. Tests change it with `publish_worker`.
        if !self.published.load(std::sync::atomic::Ordering::SeqCst) {
            self.publish_worker(None, Some(&self.failed_token()));
        }
        let mut view = ready_view("m");
        view.snapshot.as_mut().unwrap().materialized = self.conversation.clone();
        self.backend_with_view(Some(view))
    }

    fn backend_with_view(&self, view: Option<ManagedSessionView>) -> ApiBackend {
        ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "child-1".into(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view,
            })),
            running_states(),
            self.exports.clone(),
        )
        .with_profile_catalog(self.catalog.clone())
        .with_rejected_logins(self.rejected.clone())
    }
}

#[cfg(not(target_os = "macos"))]
fn child_login_mailbox_report() -> mj_core::mailbox::SubagentFinishedReport {
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 1);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[0].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body else {
        panic!("wrong event: {event:?}");
    };
    *report
}

/// Once the credential sync has found a profile's login refused, a spawn on it
/// is refused at once instead of starting a child that cannot sign in. An
/// unpinned spawn goes to another profile that offers the model.
// Hard-won: 1b077959: refused credentials allowed ten more doomed children to spawn on the same profile.
#[tokio::test]
async fn spawn_refuses_a_profile_whose_login_is_known_to_be_refused() {
    if !isolated_spawn_test("spawn_refuses_a_profile_whose_login_is_known_to_be_refused") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let home = tempfile::tempdir().unwrap();
    std::fs::write(
        home.path().join("auth.json"),
        r#"{"auth_mode":"chatgpt","last_refresh":"2026-09-25T20:00:00.000Z"}"#,
    )
    .unwrap();
    let profile = mj_core::config::HarnessProfile {
        ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, home.path().to_path_buf())
    };
    let mut rejected = mj_core::credentials::RejectedLogins::default();
    rejected.observe(
        &mj_core::credentials::CredentialSyncResult {
            profile_id: "codex-high".into(),
            trigger: Some(mj_core::credentials::CredentialSyncCause {
                session_id: "child-1".into(),
                ordinal: 1,
                reason: mj_core::credentials::CredentialSyncReason::AuthenticationFailure,
                login_fingerprint: None,
            }),
            failure: None,
            outcomes: vec![mj_core::credentials::CredentialSyncOutcome {
                unchanged_login: Some(
                    mj_core::credentials::read_credential_file(
                        HarnessKind::Codex,
                        &home.path().join("auth.json"),
                    )
                    .unwrap()
                    .0,
                ),
                current_access_token: None,
                session_id: "child-1".into(),
                outcome: Ok(Vec::new()),
                step_failures: Vec::new(),
            }],
            partial: false,
        },
        &profile,
    );
    let (backend, exports) = selection_backend_refusing(SAME_MODELS, None, rejected).await;

    let candidates = backend.subagent_candidates("parent".into()).await.unwrap();
    assert_eq!(candidates.unavailable[0].0, "codex-high");
    assert!(
        candidates.unavailable[0]
            .1
            .contains("mj login --profile codex-high")
    );

    refill_parent(&backend);
    let result = backend
        .execute_subagent_tool("parent-1".into(), spawn_with())
        .await;
    assert!(
        result.is_error && result.message.contains("registration recorded"),
        "{}",
        result.message
    );
    assert_eq!(exports.registered().profile_id, "parent");
}

// Hard-won: #1632: cached model discovery let spawn and parked selection pick a Codex profile whose auth.json had been deleted.
#[tokio::test]
async fn cached_codex_profile_with_deleted_auth_json_is_excluded_until_restored() {
    let missing_home = tempfile::tempdir().unwrap();
    let healthy_home = tempfile::tempdir().unwrap();
    let api_key_home = tempfile::tempdir().unwrap();
    let missing_auth = missing_home.path().join("auth.json");
    let healthy_auth = healthy_home.path().join("auth.json");
    std::fs::write(&missing_auth, r#"{"auth_mode":"chatgpt"}"#).unwrap();
    std::fs::write(&healthy_auth, r#"{"auth_mode":"chatgpt"}"#).unwrap();

    let mut api_key_profile =
        mj_core::config::HarnessProfile::new(HarnessKind::Codex, api_key_home.path().to_path_buf());
    api_key_profile.environment = mj_core::config::Environment::from_sources(BTreeMap::from([(
        "CODEX_API_KEY".to_owned(),
        mj_core::config::EnvironmentValue::Literal("sk-test".to_owned()),
    )]));

    let config = mj_core::config::Config {
        profiles: BTreeMap::from([
            (
                "codex-missing".to_owned(),
                mj_core::config::HarnessProfile::new(
                    HarnessKind::Codex,
                    missing_home.path().to_path_buf(),
                ),
            ),
            (
                "codex-healthy".to_owned(),
                mj_core::config::HarnessProfile::new(
                    HarnessKind::Codex,
                    healthy_home.path().to_path_buf(),
                ),
            ),
            ("codex-api-key".to_owned(), api_key_profile),
        ]),
        ..mj_core::config::Config::default()
    };

    let offers: &[(&str, &[&str])] = &[
        ("codex-missing", &["luna"]),
        ("codex-healthy", &["luna"]),
        ("codex-api-key", &["luna"]),
    ];
    let catalog = ProfileCatalog::with_probe(models_probe(offers));
    catalog.sync_now(&config).await;

    let (quota_publications, quota_updates) = tokio::sync::watch::channel(BTreeMap::new());
    let (quota_refresh, quota_refreshes) = tokio::sync::mpsc::unbounded_channel();
    let exports = Arc::new(RecordingExports {
        parent: parent_record("parent-1", "codex-healthy"),
        registered: std::sync::Mutex::new(None),
        override_call: std::sync::Mutex::new(None),
        base_call: std::sync::Mutex::new(None),
        quota_publications,
        quota_refreshes: std::sync::Mutex::new(quota_refreshes),
    });
    let backend = Arc::new(
        ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "parent-1".into(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: None,
            })),
            running_states(),
            exports,
        )
        .with_profile_catalog(catalog)
        .with_quota_publications(quota_updates)
        .with_quota_refresh(quota_refresh),
    );

    // Delete auth.json while model discovery remains cached.
    std::fs::remove_file(&missing_auth).unwrap();

    for (label, candidates) in [
        (
            "spawn",
            backend
                .subagent_candidates("codex-healthy".into())
                .await
                .unwrap(),
        ),
        (
            "parked/quota",
            backend.session_profile_candidates().await.unwrap(),
        ),
        (
            "reviewer-ready",
            backend
                .reviewer_ready_candidates("luna".into())
                .await
                .unwrap(),
        ),
    ] {
        let offered_ids: Vec<&str> = candidates
            .offered
            .iter()
            .map(|c| c.profile_id.as_str())
            .collect();
        assert_eq!(
            offered_ids,
            vec!["codex-api-key", "codex-healthy"],
            "{label} should exclude codex-missing and keep codex-healthy + codex-api-key"
        );
        assert_eq!(candidates.unavailable.len(), 1, "{label}");
        assert_eq!(candidates.unavailable[0].0, "codex-missing", "{label}");
        assert!(
            candidates.unavailable[0]
                .1
                .contains("mj login --profile codex-missing"),
            "{label}: {}",
            candidates.unavailable[0].1
        );
    }

    // Restoring auth.json makes codex-missing eligible again without re-discovering.
    std::fs::write(&missing_auth, r#"{"auth_mode":"chatgpt"}"#).unwrap();
    let restored = backend
        .subagent_candidates("codex-healthy".into())
        .await
        .unwrap();
    let restored_ids: Vec<&str> = restored
        .offered
        .iter()
        .map(|c| c.profile_id.as_str())
        .collect();
    assert_eq!(
        restored_ids,
        vec!["codex-api-key", "codex-healthy", "codex-missing"]
    );
    assert!(restored.unavailable.is_empty());
}

/// A last message that stands in for a missing handback has no bound, so the
/// wait cuts it and tells the parent how to get the rest; every entry names
/// the child's report directory.
// Hard-won: cc7e6a2a: large handbacks were inlined into wait and caused repeated context-heavy polling.
#[test]
fn a_wait_entry_bounds_its_output_and_names_the_report_directory() {
    let mut progress = ChildProgress::settled(ReportState::Fallback);
    progress.report_dir = Some("/workspace/p/.mj-agents/c1".into());
    let long = "y".repeat(mj_core::subagent::MAX_HANDBACK_CHARS + 10);
    let entry = super::wait_agent_entry("c1", "completed", Some(long), true, &progress, false);
    assert_eq!(entry["truncated"], true, "{entry}");
    assert_eq!(entry["report_dir"], "/workspace/p/.mj-agents/c1");
    assert_eq!(entry["report_source"], "last_message");
    let output = entry["output"].as_str().unwrap();
    assert!(output.contains("10 more characters") && output.contains("send_message"));

    let short = super::wait_agent_entry(
        "c1",
        "completed",
        Some("done".into()),
        true,
        &ChildProgress::settled(ReportState::Delivered("done".into())),
        false,
    );
    assert_eq!(short["output"], "done");
    assert!(short.get("truncated").is_none(), "{short}");
    assert_eq!(short["report_source"], "handback");
}

/// The daemon side of a parent and one child, as the sub-agent tools read
/// it: the child's record, and a restart that either succeeds, making the
/// record running, or fails with the given reason and leaves it parked.
struct ParkingExports {
    checkins: std::sync::Mutex<Vec<String>>,
    records: std::sync::Mutex<BTreeMap<String, SessionRecord>>,
    close_requests: std::sync::Mutex<Vec<(String, String, String)>>,
    unparks: std::sync::atomic::AtomicUsize,
    unpark_failure: Option<String>,
    defer_unpark: std::sync::atomic::AtomicBool,
    /// What the review host would answer for the child.
    awaiting_review: std::sync::atomic::AtomicBool,
    /// The review host cannot answer yet; overrides `awaiting_review`.
    review_unknown: std::sync::atomic::AtomicBool,
    protocol: u32,
}

impl ParkingExports {
    fn new(child_state: SessionState, unpark_failure: Option<&str>) -> Arc<Self> {
        Self::with_modern_worker(child_state, unpark_failure, false)
    }

    fn with_modern_worker(
        child_state: SessionState,
        unpark_failure: Option<&str>,
        modern_worker: bool,
    ) -> Arc<Self> {
        let mut child = parent_record("child-1", "helper");
        child.state = child_state;
        let records = [parent_record("parent-1", "parent"), child]
            .into_iter()
            .map(|record| (record.id.clone(), record))
            .collect();
        Arc::new(Self {
            checkins: Default::default(),
            records: std::sync::Mutex::new(records),
            close_requests: Default::default(),
            unparks: Default::default(),
            unpark_failure: unpark_failure.map(str::to_owned),
            defer_unpark: Default::default(),
            awaiting_review: Default::default(),
            review_unknown: Default::default(),
            protocol: if modern_worker {
                mj_core::relay::RELAY_PROTOCOL_VERSION
            } else {
                mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL
            },
        })
    }

    fn set_child_state(&self, state: SessionState) {
        self.records
            .lock()
            .unwrap()
            .get_mut("child-1")
            .unwrap()
            .state = state;
    }

    fn child_state(&self) -> SessionState {
        self.records.lock().unwrap()["child-1"].state
    }

    fn unparks(&self) -> usize {
        self.unparks.load(std::sync::atomic::Ordering::SeqCst)
    }

    fn close_requests(&self) -> Vec<(String, String, String)> {
        self.close_requests.lock().unwrap().clone()
    }
}

impl ExportRuntime for ParkingExports {
    fn record_supervisor_checkin(&self, session_id: &str) {
        self.checkins.lock().unwrap().push(session_id.to_owned());
    }
    fn child_review(&self, _: String) -> BoxFuture<'_, crate::daemon::ChildReview> {
        Box::pin(async {
            if self
                .review_unknown
                .load(std::sync::atomic::Ordering::SeqCst)
            {
                crate::daemon::ChildReview::Unknown
            } else if self
                .awaiting_review
                .load(std::sync::atomic::Ordering::SeqCst)
            {
                crate::daemon::ChildReview::Open
            } else {
                crate::daemon::ChildReview::Closed
            }
        })
    }
    fn startup_status(&self, session_id: String) -> BoxFuture<'_, Result<Option<StartStatus>>> {
        Box::pin(load_startup_status(session_id))
    }

    fn startup_context(
        &self,
        session_id: String,
    ) -> BoxFuture<'_, Result<(Option<String>, Option<StartStatus>)>> {
        Box::pin(load_startup_context(session_id))
    }

    fn queue_startup_session_message(
        self: Arc<Self>,
        session_id: String,
        message: crate::daemon::startup_followup::QueuedSessionMessage,
    ) -> BoxFuture<'static, Result<()>> {
        Box::pin(async move {
            let (command_id, step) =
                crate::daemon::startup_followup::session_message_startup_step(&message);
            mj_controller::database::enqueue_startup_deliveries(vec![
                mj_controller::database::StartupDelivery {
                    session_id,
                    command_id,
                    step_json: serde_json::to_string(&step)?,
                    phase: "pending".into(),
                    group_id: None,
                    accepted_ordinal: None,
                    error: None,
                },
            ])?;
            Ok(())
        })
    }

    fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
        self.records.lock().unwrap().get(session_id).cloned()
    }
    fn unpark_subagent(self: Arc<Self>, session_id: String) -> BoxFuture<'static, Result<()>> {
        Box::pin(async move {
            self.unparks
                .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            if self
                .defer_unpark
                .swap(false, std::sync::atomic::Ordering::SeqCst)
            {
                return Err(anyhow::Error::new(
                    mj_core::refusal::Refusal::precondition("a daemon upgrade handoff is waiting")
                        .with_code(mj_controller::upgrade::HANDOFF_REFUSAL_CODE),
                ));
            }
            if let Some(failure) = &self.unpark_failure {
                bail!("{failure}");
            }
            if self.records.lock().unwrap()[&session_id].state == SessionState::Parked {
                self.set_child_state(SessionState::Running);
            }
            Ok(())
        })
    }
    fn close_subagent_request(
        self: Arc<Self>,
        session_id: String,
        parent: String,
        request: String,
    ) -> BoxFuture<'static, Result<()>> {
        self.close_requests
            .lock()
            .unwrap()
            .push((session_id, parent, request));
        Box::pin(async { Ok(()) })
    }
}

fn report_backend(view: ManagedSessionView) -> (Arc<ApiBackend>, Arc<ParkingExports>) {
    let exports = ParkingExports::new(SessionState::Parked, None);
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "parent-1".into(),
            accepted_ordinal: 30,
            submitted: mpsc::unbounded_channel().0,
            view: Some(view),
        })),
        running_states(),
        exports.clone(),
    ));
    (backend, exports)
}

fn active_parent_view(text: &str) -> ManagedSessionView {
    let mut view = ready_view("model");
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    snapshot.materialized.active_turn = Some(mj_core::state::MaterializedTurn {
        command_id: "parent-turn".into(),
        accepted_ordinal: Some(2),
        turn_start_position: 3,
        started_at_ms: 1,
        steered_into: None,
    });
    if !text.is_empty() {
        snapshot
            .materialized
            .transcript
            .push(Arc::new(mj_core::transcript::TranscriptItem {
                stable_id: "parent-user".into(),
                position: 3,
                latest_content_event_ordinal: None,
                created_at_ms: 1,
                last_changed_at_ms: 1,
                body: mj_core::transcript::TranscriptBody::User {
                    content: vec![serde_json::json!({"type":"text", "text":text})],
                },
            }));
    }
    view
}

/// A child's session actor whose next submissions fail as scripted before
/// it delivers again: `false` is a definite rejection, what a park that
/// finished around the prompt answers, and `true` a failure that may have
/// delivered it. Each failure first runs `on_failure`.
#[derive(Clone)]
struct ScriptedSession {
    inner: FakeSession,
    failures: Arc<std::sync::Mutex<std::collections::VecDeque<bool>>>,
    on_failure: Arc<dyn Fn() + Send + Sync>,
    /// Syncs refused the way the session actor refuses while a lifecycle
    /// operation such as a park holds it.
    reserved_syncs: Arc<std::sync::atomic::AtomicUsize>,
    /// The session reports itself disconnected until this instant, the way a
    /// restarted worker looks while a large session loads.
    connected_after: Option<tokio::time::Instant>,
}

impl SessionHandleBackend for ScriptedSession {
    fn tool_call_detail(
        &self,
        _stable_id: String,
    ) -> mj_client::session::BoxFuture<
        '_,
        anyhow::Result<Option<mj_core::transcript::ToolCallDetailResult>>,
    > {
        Box::pin(async { Ok(None) })
    }

    fn search_prompts(
        &self,
        bundle_id: String,
        scope: mj_core::storage::HistoryScope,
        query: String,
        after: Option<mj_core::storage::HistoryCursor>,
        limit: usize,
    ) -> BoxFuture<'_, Result<mj_core::storage::PromptHistoryPage>> {
        self.inner
            .search_prompts(bundle_id, scope, query, after, limit)
    }

    fn session_prompts(&self) -> BoxFuture<'_, Result<Vec<mj_core::storage::PromptHistoryEntry>>> {
        self.inner.session_prompts()
    }

    fn config_result(&self, command_id: String) -> BoxFuture<'_, Result<Option<Option<String>>>> {
        self.inner.config_result(command_id)
    }
    fn clone_box(&self) -> Box<dyn SessionHandleBackend> {
        Box::new(self.clone())
    }
    fn session_id(&self) -> &str {
        self.inner.session_id()
    }
    fn view(&self) -> ManagedSessionView {
        let mut view = self.inner.view();
        if self
            .connected_after
            .is_some_and(|at| tokio::time::Instant::now() < at)
        {
            view.connected = false;
        }
        view
    }
    fn is_stopped(&self) -> bool {
        false
    }
    fn has_changed(&self) -> Result<bool> {
        Ok(false)
    }
    fn changed(&mut self) -> BoxFuture<'_, Result<ManagedSessionView>> {
        Box::pin(std::future::pending())
    }
    fn enqueue_submit(
        &self,
        command_id: String,
        command: RelayCommand,
    ) -> BoxFuture<'_, Result<PendingRelaySubmit>> {
        let failure = self.failures.lock().unwrap().pop_front();
        let Some(unconfirmed) = failure else {
            return self.inner.enqueue_submit(command_id, command);
        };
        (self.on_failure)();
        Box::pin(async move {
            Ok(PendingRelaySubmit::new(Box::pin(async move {
                let error = anyhow!("session target is changing");
                Err(if unconfirmed {
                    error.context(mj_client::session::DeliveryUnconfirmed)
                } else {
                    error
                })
            })))
        })
    }
    fn enqueue_sync(&self) -> BoxFuture<'_, Result<PendingRelaySync>> {
        use std::sync::atomic::Ordering;
        if self
            .reserved_syncs
            .try_update(Ordering::SeqCst, Ordering::SeqCst, |n| n.checked_sub(1))
            .is_ok()
        {
            return Box::pin(async {
                Ok(PendingRelaySync::new(Box::pin(async {
                    anyhow::bail!("session is reserved for a lifecycle operation")
                })))
            });
        }
        self.inner.enqueue_sync()
    }
    fn respond_elicitation(
        &self,
        elicitation_id: String,
        response: mj_core::elicitation::ElicitationResponse,
    ) -> BoxFuture<'_, Result<()>> {
        self.inner.respond_elicitation(elicitation_id, response)
    }
    fn stop_background_task(&self, background_task_id: String) -> BoxFuture<'_, Result<()>> {
        self.inner.stop_background_task(background_task_id)
    }
    fn reviewer(
        &self,
        role: Option<String>,
        action: mj_client::session::ReviewerAction,
    ) -> BoxFuture<'_, Result<mj_client::session::ReviewerOutcome>> {
        self.inner.reviewer(role, action)
    }
}

struct ScriptedControl(ScriptedSession);

impl SessionControlBackend for ScriptedControl {
    fn session(&self, session_id: String) -> BoxFuture<'_, Result<SessionHandle>> {
        let session = self.0.clone();
        Box::pin(async move {
            anyhow::ensure!(session_id == session.inner.session_id, "unknown session");
            Ok(SessionHandle::new(session))
        })
    }
}

/// Store a parent and its child `child_id`, so the sub-agent tools accept
/// the child as the parent's.
fn store_parent_and_child(child_id: &str) {
    store_parent_and_child_with_handback(child_id, true);
}

fn store_parent_and_child_with_handback(child_id: &str, handback_tool: bool) {
    mj_controller::database::save_session(&parent_record("parent-1", "parent")).unwrap();
    mj_controller::database::save_subagent_session(
        &parent_record(child_id, "helper"),
        &mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: child_id.into(),
            parent_session_id: "parent-1".into(),
            task_name: "audit deps".into(),
            profile_id: "helper".into(),
            model: None,
            effort: None,
            working_directory: Default::default(),
            initial_prompt: "check the lockfile".into(),
            request_key: format!("request-{child_id}"),
            created_at: "2026-09-24T00:00:00Z".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool,
            orchestrator: false,
        },
    )
    .unwrap();
}

/// A parent's backend over `exports` and a child actor scripted as given.
/// Returns the backend and the receiver of what reached the child's relay.
fn parking_backend(
    exports: Arc<ParkingExports>,
    failures: &[bool],
    on_failure: Arc<dyn Fn() + Send + Sync>,
) -> (
    Arc<ApiBackend>,
    mpsc::UnboundedReceiver<(String, RelayCommand)>,
) {
    let protocol = exports.protocol;
    parking_backend_with_protocol(exports, failures, on_failure, protocol)
}

fn parking_backend_with_protocol(
    exports: Arc<ParkingExports>,
    failures: &[bool],
    on_failure: Arc<dyn Fn() + Send + Sync>,
    protocol: u32,
) -> (
    Arc<ApiBackend>,
    mpsc::UnboundedReceiver<(String, RelayCommand)>,
) {
    message_backend_for_session("child-1", exports, failures, on_failure, protocol)
}

fn message_backend_for_session(
    session_id: &str,
    exports: Arc<ParkingExports>,
    failures: &[bool],
    on_failure: Arc<dyn Fn() + Send + Sync>,
    protocol: u32,
) -> (
    Arc<ApiBackend>,
    mpsc::UnboundedReceiver<(String, RelayCommand)>,
) {
    let (submitted, delivered) = mpsc::unbounded_channel();
    let mut view = ready_view("model");
    view.snapshot
        .as_mut()
        .unwrap()
        .operational
        .relay_protocol_version = Some(protocol);
    view.snapshot.as_mut().unwrap().operational.mailbox_delivery =
        Some(mj_core::mailbox::MailboxDeliveryMode::TurnBoundary);
    let session = ScriptedSession {
        inner: FakeSession {
            session_id: session_id.into(),
            accepted_ordinal: 9,
            submitted,
            view: Some(view),
        },
        failures: Arc::new(std::sync::Mutex::new(failures.iter().copied().collect())),
        on_failure,
        reserved_syncs: Arc::default(),
        connected_after: None,
    };
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(ScriptedControl(session)),
        running_states(),
        exports,
    ));
    (backend, delivered)
}

/// Like `parking_backend`, with the child's actor refusing its first
/// `reserved_syncs` syncs because a park still holds it.
fn reserved_parking_backend(
    exports: Arc<ParkingExports>,
    reserved_syncs: usize,
) -> (
    Arc<ApiBackend>,
    mpsc::UnboundedReceiver<(String, RelayCommand)>,
) {
    let (submitted, delivered) = mpsc::unbounded_channel();
    let mut view = ready_view("model");
    view.snapshot
        .as_mut()
        .unwrap()
        .operational
        .relay_protocol_version = Some(exports.protocol);
    let session = ScriptedSession {
        inner: FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 9,
            submitted,
            view: Some(view),
        },
        failures: Arc::default(),
        on_failure: Arc::new(|| {}),
        reserved_syncs: Arc::new(std::sync::atomic::AtomicUsize::new(reserved_syncs)),
        connected_after: None,
    };
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(ScriptedControl(session)),
        running_states(),
        exports,
    ));
    (backend, delivered)
}

#[tokio::test]
async fn send_message_to_parked_child_unparks_once_and_legacy_request_uses_the_same_route() {
    if !isolated_parked_test(
        "send_message_to_parked_child_unparks_once_and_legacy_request_uses_the_same_route",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::with_modern_worker(SessionState::Parked, None, true);
    let (backend, _) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "first-request".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "keep going".into(),
        },
    };

    for _ in 0..2 {
        let answer = backend
            .execute_subagent_tool("parent-1".into(), request.clone())
            .await;
        assert!(!answer.is_error, "{}", answer.message);
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&answer.message).unwrap()["status"],
            "queued"
        );
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&answer.message).unwrap()["via"],
            "mailbox"
        );
        let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
        assert_eq!(result["child_session_id"], "child-1");
        assert!(result.get("session_id").is_none());
        assert!(result.get("turn_id").is_none());
        assert_eq!(result["mailbox_delivery"], "turn_boundary");
        assert_eq!(
            result["note"],
            "If the recipient is working, delivery is deferred until its current turn ends."
        );
    }
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1, "a request retry inserts one outbox event");
    assert_eq!(pending[0].target_session_id, "child-1");
    assert!(pending[0].unpark);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    assert_eq!(event.source, "parent");
    assert!(event.wake);
    assert_eq!(
        event.body,
        mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "keep going".into()
        }
    );
    assert_eq!(event.key, "subagent-message-first-request");

    let mut remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
    remote
        .targets
        .send_replace(vec![mj_controller::session_manager::RelaySessionTarget {
            session_id: "child-1".into(),
            spec: mj_controller::targets::CommandSpec::new("true", Vec::<String>::new()),
            worker_recovery: None,
            project_memory: None,
        }]);
    let mut view = ready_view("model");
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.session_id = "child-1".into();
    snapshot.operational.session_id = "child-1".into();
    remote
        .publisher
        .publish("child-1".into(), view)
        .await
        .unwrap();
    remote
        .control
        .wait_for_session("child-1", Duration::from_secs(5))
        .await
        .unwrap();

    let state: Arc<dyn ExportRuntime> = exports.clone();
    let sessions = remote.control.clone();
    let row = pending[0].clone();
    let delivery = mj_core::runtime::spawn(async move {
        crate::daemon::mailbox_delivery::deliver_session_events(
            state,
            sessions,
            tokio_util::sync::CancellationToken::new(),
            row.target_session_id.clone(),
            vec![row],
        )
        .await
    });
    let command = tokio::time::timeout(Duration::from_secs(2), remote.requests.recv())
        .await
        .unwrap()
        .unwrap();
    let mj_controller::session_manager::RemoteSessionRequest::Submit {
        command_id,
        command,
        reply,
        ..
    } = command
    else {
        panic!("mailbox delivery must submit to the child relay")
    };
    assert_eq!(
        exports.unparks(),
        1,
        "the parked child starts before delivery"
    );
    assert_eq!(
        command_id,
        mj_controller::mailbox_outbox::mailbox_command_id("subagent-message-first-request")
    );
    assert_eq!(
        command,
        RelayCommand::DeliverMailboxEvent {
            event: mj_core::mailbox::MailboxEvent {
                key: "subagent-message-first-request".into(),
                source: "parent".into(),
                wake: true,
                created_at_ms: request.created_at_ms.max(0) as u64,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "keep going".into(),
                },
            }
        }
    );
    reply.send(Ok(17)).unwrap();
    assert_eq!(delivery.await.unwrap(), None);

    let retried = backend
        .execute_subagent_tool("parent-1".into(), request.clone())
        .await;
    assert!(!retried.is_error, "{}", retried.message);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&retried.message).unwrap()["via"],
        "mailbox"
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
    let messages = mj_controller::database::subagent_mailbox_messages("parent-1").unwrap();
    assert_eq!(messages.len(), 1);
    assert!(messages[0].accepted);
    assert_eq!(
        messages[0].accepted_command_id.as_deref(),
        Some(command_id.as_str())
    );

    // A daemon retry keeps the durable route even if the worker protocol changes.
    let retry_exports = ParkingExports::with_modern_worker(SessionState::Parked, None, false);
    let (retry_backend, mut retry_delivered) = parking_backend(retry_exports, &[], Arc::new(|| {}));
    let retried = retry_backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;
    assert!(!retried.is_error, "{}", retried.message);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&retried.message).unwrap()["via"],
        "mailbox"
    );
    assert!(retry_delivered.try_recv().is_err());
    assert_eq!(
        mj_controller::database::subagent_mailbox_messages("parent-1")
            .unwrap()
            .len(),
        1
    );

    // A request recovered from an older parent queue still takes the same
    // mailbox route, retaining its existing request identity.
    let legacy: mj_core::subagent::SubagentToolRequest =
        serde_json::from_value(serde_json::json!({
            "originating_command_id":null,
            "request_id":"legacy-message-request",
            "created_at_ms":mj_core::clock::epoch_millis(),
            "action":{"action":"send_message","params":{
                "child_session_id":"child-1","message":"legacy follow-up"
            }}
        }))
        .unwrap();
    let legacy_answer = backend
        .execute_subagent_tool("parent-1".into(), legacy)
        .await;
    assert!(!legacy_answer.is_error, "{}", legacy_answer.message);
    let legacy_result: serde_json::Value = serde_json::from_str(&legacy_answer.message).unwrap();
    assert_eq!(legacy_result["via"], "mailbox");
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(
        pending[0].event_key,
        "subagent-message-legacy-message-request"
    );

    let cached_alias = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "cached-input-alias".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendInput {
            child_session_id: "child-1".into(),
            message: "follow-up from a cached tool list".into(),
        },
    };
    let alias_answer = backend
        .execute_subagent_tool("parent-1".into(), cached_alias)
        .await;
    assert!(!alias_answer.is_error, "{}", alias_answer.message);
    let alias_result: serde_json::Value = serde_json::from_str(&alias_answer.message).unwrap();
    assert_eq!(alias_result["via"], "mailbox");
    assert_eq!(alias_result["mailbox_delivery"], "turn_boundary");
    assert_eq!(
        alias_result["note"],
        "If the recipient is working, delivery is deferred until its current turn ends."
    );
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert!(
        pending
            .iter()
            .any(|row| row.event_key == "subagent-message-cached-input-alias")
    );
    remote.shutdown.shutdown().await.unwrap();
}

/// A locally accelerated `send_message` has already reached the child's
/// relay before the daemon catches up. The daemon's own handler must reuse the
/// same durable outbox route, report it accepted, and expose it to
/// `list_agents` without inserting a second delivery.
#[tokio::test]
async fn send_message_catch_up_accepts_an_accelerated_delivery_without_duplicating_it() {
    if !isolated_parked_test(
        "send_message_catch_up_accepts_an_accelerated_delivery_without_duplicating_it",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let request_id = "accelerated-catch-up";
    let event_key = mj_core::mailbox::parent_message_event_key(request_id);
    let command_id = mj_core::mailbox::mailbox_command_id(&event_key);
    let event = mj_core::mailbox::MailboxEvent {
        key: event_key.clone(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 7,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "keep going".into(),
        },
    };
    // The child's relay already accepted this exact command, as the local
    // accelerator's `SubmitPeerMailbox` would have.
    mj_controller::database::enqueue_mailbox_event(
        &event_key,
        "child-1",
        &serde_json::to_string(&event).unwrap(),
        true,
        true,
    )
    .unwrap();
    record_mailbox_receipt(&event_key, &command_id, 17).unwrap();

    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (delivery_backend, _) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms: 7,
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "keep going".into(),
        },
    };
    let answer = delivery_backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(result["status"], "accepted", "{result}");
    assert_eq!(result["via"], "mailbox", "{result}");
    assert_eq!(result["event_key"], event_key, "{result}");
    assert_eq!(result["child_session_id"], "child-1", "{result}");
    assert!(
        result.get("turn_id").is_none(),
        "a mailbox delivery is not a turn: {result}"
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty(),
        "the catch-up must not insert a second outbox row"
    );
    let messages = mj_controller::database::subagent_mailbox_messages("parent-1").unwrap();
    assert_eq!(messages.len(), 1, "one durable delivery for the one send");
    assert!(messages[0].accepted);
    assert_eq!(
        messages[0].accepted_command_id.as_deref(),
        Some(command_id.as_str())
    );

    // `list_agents` projects the same outbox row for the parent.
    let (submitted, _) = mpsc::unbounded_channel();
    let mut parent_view = ready_view("model");
    parent_view
        .snapshot
        .as_mut()
        .unwrap()
        .materialized
        .session_id = "parent-1".into();
    let parent = FakeSession {
        session_id: "parent-1".into(),
        accepted_ordinal: 1,
        submitted,
        view: Some(parent_view),
    };
    let list_backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(parent)),
        running_states(),
        exports,
    ));
    let listing = list_backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "list-after-accelerated-send".into(),
                created_at_ms: mj_core::clock::epoch_millis(),
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        )
        .await;
    assert!(!listing.is_error, "{}", listing.message);
    let listing: serde_json::Value = serde_json::from_str(&listing.message).unwrap();
    let child = listing["agents"]
        .as_array()
        .unwrap()
        .iter()
        .find(|agent| agent["child_session_id"] == "child-1")
        .expect("the child is listed");
    let deliveries = child["message_deliveries"].as_array().unwrap();
    assert_eq!(deliveries.len(), 1, "{listing}");
    assert_eq!(deliveries[0]["event_key"], event_key, "{listing}");
    assert_eq!(
        deliveries[0]["accepted_ordinal"], 17,
        "the projected delivery carries the target's acceptance: {listing}"
    );
}

#[tokio::test]
async fn peer_refusal_keeps_committed_mailbox_route_without_target_actor() {
    if !isolated_parked_test("peer_refusal_keeps_committed_mailbox_route_without_target_actor") {
        return;
    }
    use mj_core::mailbox::delivery_machine::PeerEvidence;
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    mj_controller::database::save_session(&parent_record("peer-1", "peer")).unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, _) = parking_backend(exports, &[], Arc::new(|| {}));

    let delivery = backend
        .deliver_session_message(
            "parent-1".into(),
            "peer-1".into(),
            "message".into(),
            "peer-refused-route".into(),
            1,
            PeerEvidence {
                mailbox: true,
                may_have_delivered: false,
            },
        )
        .await
        .unwrap();
    assert_eq!(delivery.via, "mailbox");
    assert!(
        mj_controller::database::mailbox_event_exists("session-message-peer-refused-route")
            .unwrap()
    );
    assert!(
        mj_controller::database::next_startup_delivery("peer-1")
            .unwrap()
            .is_none()
    );
}

#[tokio::test]
async fn subagent_input_peer_refusal_never_bypasses_stopped_recipients() {
    if !isolated_parked_test("subagent_input_peer_refusal_never_bypasses_stopped_recipients") {
        return;
    }
    use mj_core::mailbox::delivery_machine::PeerEvidence;
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    child.state = SessionState::Stopped;
    mj_controller::database::save_suspended_session(&child).unwrap();
    let mut peer = parent_record("peer-1", "peer");
    peer.state = SessionState::Stopped;
    mj_controller::database::save_session(&peer).unwrap();
    mj_controller::database::save_suspended_session(&peer).unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Stopped, None, true);
    let (backend, _) = parking_backend(exports, &[], Arc::new(|| {}));
    let refused = PeerEvidence {
        mailbox: true,
        may_have_delivered: false,
    };
    assert!(
        backend
            .deliver_to_own_child(
                "child-1".into(),
                "x".into(),
                "refused-child".into(),
                1,
                refused
            )
            .await
            .is_err()
    );
    assert!(
        backend
            .deliver_session_message(
                "parent-1".into(),
                "peer-1".into(),
                "x".into(),
                "refused-peer".into(),
                1,
                refused
            )
            .await
            .is_err()
    );
    let accepted = PeerEvidence {
        mailbox: true,
        may_have_delivered: true,
    };
    let child = backend
        .deliver_to_own_child(
            "child-1".into(),
            "x".into(),
            "accepted-child".into(),
            1,
            accepted,
        )
        .await
        .unwrap();
    assert_eq!(child.via, "mailbox");
    let peer = backend
        .deliver_session_message(
            "parent-1".into(),
            "peer-1".into(),
            "x".into(),
            "accepted-peer".into(),
            1,
            accepted,
        )
        .await
        .unwrap();
    assert_eq!(peer.via, "mailbox");
    let child_row = mj_controller::database::mailbox_delivery_state_and_uncertainty(
        "child-1",
        "subagent-message-accepted-child",
    )
    .unwrap();
    assert!(child_row.1.is_some(), "{child_row:?}");
    let peer_row = mj_controller::database::mailbox_delivery_state_and_uncertainty(
        "peer-1",
        "session-message-accepted-peer",
    )
    .unwrap();
    assert!(peer_row.1.is_none(), "{peer_row:?}");
    mj_controller::database::promote_durable_close_kind("peer-1").unwrap();
    let closed = backend
        .deliver_session_message(
            "parent-1".into(),
            "peer-1".into(),
            "x".into(),
            "closed-peer".into(),
            1,
            accepted,
        )
        .await
        .unwrap();
    assert_eq!(closed.via, "mailbox");
    assert!(
        mj_controller::database::mailbox_delivery_state_and_uncertainty(
            "peer-1",
            "session-message-closed-peer"
        )
        .unwrap()
        .1
        .is_some()
    );
    let mut destroyed = mj_controller::database::load_session_record("peer-1")
        .unwrap()
        .unwrap();
    destroyed.state = SessionState::DestroyedWithDataLoss;
    mj_controller::database::save_lifecycle_session(&destroyed).unwrap();
    let uncertain = backend
        .deliver_session_message(
            "parent-1".into(),
            "peer-1".into(),
            "x".into(),
            "destroyed-peer".into(),
            1,
            accepted,
        )
        .await
        .unwrap();
    assert_eq!(uncertain.via, "mailbox");
    assert!(uncertain.note.unwrap().contains("uncertain"));
    assert!(
        !mj_controller::database::mailbox_event_exists("session-message-destroyed-peer").unwrap()
    );
    assert!(
        backend
            .deliver_session_message(
                "parent-1".into(),
                "peer-1".into(),
                "x".into(),
                "refused-destroyed".into(),
                1,
                refused
            )
            .await
            .is_err()
    );
    let mut destroyed_child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    destroyed_child.state = SessionState::DestroyedWithDataLoss;
    mj_controller::database::save_lifecycle_session(&destroyed_child).unwrap();
    let uncertain = backend
        .deliver_to_own_child(
            "child-1".into(),
            "x".into(),
            "destroyed-child".into(),
            1,
            accepted,
        )
        .await
        .unwrap();
    assert_eq!(uncertain.via, "mailbox");
    assert!(uncertain.note.unwrap().contains("uncertain"));
    assert!(
        !mj_controller::database::mailbox_event_exists("subagent-message-refused-child").unwrap()
    );
    assert!(
        !mj_controller::database::mailbox_event_exists("session-message-refused-peer").unwrap()
    );
}

#[tokio::test]
async fn subagent_message_result_reports_destroyed_peer_in_every_order() {
    if !isolated_parked_test("subagent_message_result_reports_destroyed_peer_in_every_order") {
        return;
    }
    use mj_core::mailbox::delivery_machine::PeerEvidence;
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let (backend, _) = parking_backend(
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
        &[],
        Arc::new(|| {}),
    );
    let accepted = PeerEvidence {
        mailbox: true,
        may_have_delivered: true,
    };
    let refused = PeerEvidence {
        mailbox: true,
        may_have_delivered: false,
    };
    for (target, destroy_before, delete_before) in [
        ("deleted-peer", false, true),
        ("destroyed-peer", true, false),
        ("destroyed-later", false, false),
        ("deleted-later", false, false),
    ] {
        let mut peer = parent_record(target, "peer");
        mj_controller::database::save_session(&peer).unwrap();
        if delete_before {
            mj_controller::database::delete_session(target).unwrap();
        }
        if destroy_before {
            peer.state = SessionState::DestroyedWithDataLoss;
            mj_controller::database::save_lifecycle_session(&peer).unwrap();
        }
        let request = format!("{target}-request");
        let delivery = backend
            .deliver_session_message(
                "parent-1".into(),
                target.into(),
                "hello".into(),
                request.clone(),
                1,
                accepted,
            )
            .await
            .unwrap();
        let wire = serde_json::to_value(&delivery).unwrap();
        assert!(wire.get("uncertain_reason").is_none());
        let decoded: crate::server::api::SessionMessageResponse =
            serde_json::from_value(wire).unwrap();
        assert!(decoded.uncertain_reason.is_none());
        if target == "destroyed-later" {
            peer.state = SessionState::DestroyedWithDataLoss;
            mj_controller::database::save_lifecycle_session(&peer).unwrap();
        } else if target == "deleted-later" {
            mj_controller::database::delete_session(target).unwrap();
        }
        let result = super::subagent_message_result(delivery, &request)
            .await
            .unwrap();
        assert_eq!(result["status"], "uncertain", "{target}: {result}");
        assert!(
            result["note"]
                .as_str()
                .unwrap()
                .contains("do not automatically resend"),
            "{result}"
        );
        assert!(
            backend
                .deliver_session_message(
                    "parent-1".into(),
                    target.into(),
                    "hello".into(),
                    format!("{target}-refused"),
                    1,
                    refused
                )
                .await
                .is_err()
        );
    }
    for target in [
        "abcdef01111111111111111111111111",
        "abcdef01222222222222222222222222",
    ] {
        mj_controller::database::save_session(&parent_record(target, "peer")).unwrap();
    }
    assert!(
        backend
            .deliver_session_message(
                "parent-1".into(),
                "abcdef01".into(),
                "hello".into(),
                "ambiguous".into(),
                1,
                accepted
            )
            .await
            .is_err()
    );
    assert!(
        backend
            .deliver_session_message(
                "parent-1".into(),
                "parent-1".into(),
                "hello".into(),
                "self".into(),
                1,
                accepted
            )
            .await
            .is_err()
    );
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    child.state = SessionState::DestroyedWithDataLoss;
    mj_controller::database::save_lifecycle_session(&child).unwrap();
    let response = backend
        .deliver_to_own_child(
            "child-1".into(),
            "hello".into(),
            "child-destroyed".into(),
            1,
            accepted,
        )
        .await
        .unwrap();
    let result = super::subagent_message_result(response, "child-destroyed")
        .await
        .unwrap();
    assert_eq!(result["status"], "uncertain");
}

#[tokio::test]
async fn deleted_child_peer_catchup_keeps_original_event_key() {
    if !isolated_parked_test("deleted_child_peer_catchup_keeps_original_event_key") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("aabbccddeeff00112233445566778899");
    mj_controller::database::delete_session("aabbccddeeff00112233445566778899").unwrap();
    assert!(
        mj_controller::database::load_subagent("aabbccddeeff00112233445566778899")
            .unwrap()
            .is_none()
    );
    let (backend, _) = parking_backend(
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
        &[],
        Arc::new(|| {}),
    );
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "deleted-child-request".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "aabbccddeeff00112233445566778899".into(),
            message: "hello".into(),
        },
    };
    let key = mj_core::mailbox::parent_message_event_key(&request.request_id);
    let response = backend
        .execute_subagent_tool_durable_with_peer(
            "parent-1".into(),
            request,
            mj_core::mailbox::delivery_machine::PeerEvidence {
                mailbox: true,
                may_have_delivered: true,
            },
            Some(key.clone()),
        )
        .await
        .unwrap();
    assert!(!response.result.is_error, "{}", response.result.message);
    let result: serde_json::Value = serde_json::from_str(&response.result.message).unwrap();
    assert_eq!(result["status"], "uncertain");
    assert_eq!(result["event_key"], key);
    assert_eq!(
        result["child_session_id"],
        "aabbccddeeff00112233445566778899"
    );
}

/// A peer-accepted send must keep the mailbox route even when the target's
/// relay protocol is not published yet. Falling back to a turn here would
/// deliver the same message twice under a different command ID.
#[tokio::test]
async fn send_message_peer_accepted_keeps_the_mailbox_route_without_a_protocol() {
    if !isolated_parked_test(
        "send_message_peer_accepted_keeps_the_mailbox_route_without_a_protocol",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut peer = parent_record("peer-1", "peer");
    peer.no_github_events = true;
    mj_controller::database::save_session(&peer).unwrap();

    // The target has a live actor but no published relay protocol yet, the
    // exact window in which the old code chose a prompt turn.
    let (submitted, mut delivered) = mpsc::unbounded_channel();
    let mut view = ready_view("model");
    view.snapshot
        .as_mut()
        .unwrap()
        .operational
        .relay_protocol_version = None;
    let session = ScriptedSession {
        inner: FakeSession {
            session_id: "peer-1".into(),
            accepted_ordinal: 9,
            submitted,
            view: Some(view),
        },
        failures: Arc::new(std::sync::Mutex::new(std::collections::VecDeque::new())),
        on_failure: Arc::new(|| {}),
        reserved_syncs: Arc::default(),
        connected_after: None,
    };
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(ScriptedControl(session)),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    ));

    let delivery = backend
        .deliver_session_message(
            "parent-1".into(),
            "peer-1".into(),
            "keep going".into(),
            "peer-accepted-route".into(),
            7,
            true,
        )
        .await
        .unwrap();
    assert_eq!(delivery.via, "mailbox", "{delivery:?}");
    assert!(delivery.turn_id.is_none(), "{delivery:?}");
    assert!(
        delivered.try_recv().is_err(),
        "a peer-accepted send must never submit a prompt turn"
    );
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1, "one durable mailbox route");
    assert_eq!(pending[0].target_session_id, "peer-1");
    assert_eq!(pending[0].event_key, "session-message-peer-accepted-route");

    // Control: the same unpublished target without the peer-accepted fact
    // takes the legacy turn route, so the test above is not vacuous.
    let fallback = backend
        .deliver_session_message(
            "parent-1".into(),
            "peer-1".into(),
            "control message".into(),
            "peer-unpublished-control".into(),
            8,
            false,
        )
        .await
        .unwrap();
    assert_eq!(fallback.via, "turn", "{fallback:?}");
    assert!(fallback.turn_id.is_some(), "{fallback:?}");
    let (_command_id, command) = delivered.try_recv().unwrap();
    assert!(
        matches!(command, mj_core::relay::RelayCommand::Prompt { .. }),
        "an unpublished non-peer message still uses a prompt: {command:?}"
    );
}

#[tokio::test]
async fn send_message_to_peer_queues_typed_event_with_the_calling_session_as_sender() {
    if !isolated_parked_test(
        "send_message_to_peer_queues_typed_event_with_the_calling_session_as_sender",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut peer = parent_record("peer-1", "peer");
    peer.no_github_events = true;
    mj_controller::database::save_session(&peer).unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, _) = message_backend_for_session(
        "peer-1",
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
    );
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "peer-message-1".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "peer-1".into(),
            message: "Please check the retry path.".into(),
        },
    };

    let answer = backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(*exports.checkins.lock().unwrap(), Vec::<String>::new());
    let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(result["via"], "mailbox");
    assert_eq!(result["mailbox_delivery"], "turn_boundary");
    assert_eq!(
        result["note"],
        "If the recipient is working, delivery is deferred until its current turn ends."
    );
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].target_session_id, "peer-1");
    assert!(!pending[0].unpark);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    assert_eq!(event.source, "session_message");
    assert!(event.wake, "peer messages wake idle recipients");
    assert_eq!(
        event.body,
        mj_core::mailbox::MailboxEventBody::SessionMessage {
            from: mj_core::mailbox::Sender::Session {
                id: "parent-1".into(),
                title: "parent".into(),
            },
            text: "Please check the retry path.".into(),
        }
    );
    let rendered = mj_core::mailbox::render_mailbox_event(&event);
    assert!(rendered.contains("Message from session \"parent\" (parent-1):"));
    assert!(rendered.contains("session_id parent-1"));
    assert!(rendered.contains("Please check the retry path."));
}

// Hard-won: cdb6971bc: a registered child without an attached relay was misrouted as unmanaged.
#[tokio::test]
async fn send_to_registered_child_before_attachment_queues_mailbox_without_a_turn() {
    if !isolated_parked_test(
        "send_to_registered_child_before_attachment_queues_mailbox_without_a_turn",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let manager = mj_controller::session_manager::spawn_session_manager().unwrap();
    let registration = manager.control.clone();
    let registration = mj_core::runtime::spawn_blocking(move || {
        registration.register_starting_blocking("child-1")
    })
    .await
    .unwrap()
    .unwrap();
    // Publish the child only after the manager owns its launch. No target or
    // actor is ever attached: this makes the startup window deterministic.
    store_parent_and_child("child-1");
    mj_core::runtime::spawn_blocking(move || registration.publish())
        .await
        .unwrap()
        .unwrap();
    assert!(
        manager
            .control
            .find_session("child-1")
            .await
            .unwrap()
            .is_none()
    );
    let backend = ApiBackend::new(
        manager.control.client(),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "before-attachment".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "queued during startup".into(),
        },
    };
    for _ in 0..2 {
        let result = backend
            .deliver_subagent_input("child-1", "queued during startup", &request, false)
            .await
            .unwrap();
        assert!(matches!(
            result,
            super::subagent_input::SubagentInputDelivery::Mailbox
        ));
    }
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert!(pending[0].event_json.contains("queued during startup"));
    assert!(
        mj_controller::database::load_prompt_acceptance(
            "child-1",
            &mj_core::continuation::GeneratedPrompt::subagent_input_id(&request.request_id)
        )
        .unwrap()
        .is_none()
    );
    let response = crate::server::api::SessionMessageResponse {
        session_id: "child-1".into(),
        via: "mailbox".into(),
        note: None,
        mailbox_delivery: None,
        turn_id: None,
        managed_child: true,
        event_key: None,
        uncertain_reason: None,
    };
    let queued = subagent_message_result(response.clone(), &request.request_id)
        .await
        .unwrap();
    assert_eq!(queued["status"], "queued");
    assert_eq!(queued["event_key"], "subagent-message-before-attachment");
    assert!(
        mj_controller::database::begin_mailbox_attempt(
            "subagent-message-before-attachment",
            "delivery-command",
            "test-attempt"
        )
        .unwrap()
    );
    let in_flight = subagent_message_result(response.clone(), &request.request_id)
        .await
        .unwrap();
    assert_eq!(in_flight["status"], "queued");
    mj_controller::database::mark_mailbox_event_failed(
        "subagent-message-before-attachment",
        "recipient unavailable",
    )
    .unwrap();
    let uncertain = subagent_message_result(response.clone(), &request.request_id)
        .await
        .unwrap();
    assert_eq!(uncertain["status"], "uncertain");
    assert!(
        uncertain["note"]
            .as_str()
            .unwrap()
            .contains("recipient unavailable")
    );
    mj_controller::database::mark_mailbox_event_accepted_for_attempt(
        "subagent-message-before-attachment",
        "delivery-command",
        9,
        "test-attempt",
    )
    .unwrap();
    let accepted = subagent_message_result(response.clone(), &request.request_id)
        .await
        .unwrap();
    assert_eq!(accepted["status"], "accepted");
    assert_eq!(accepted["event_key"], queued["event_key"]);
    let conn = rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
    conn.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES ('child-1',?1,1,?2)", rusqlite::params![queued["event_key"].as_str().unwrap(), mj_controller::database::MAILBOX_CLEARED_REASON]).unwrap();
    let error = subagent_message_result(response.clone(), &request.request_id)
        .await
        .unwrap_err();
    assert!(
        error
            .to_string()
            .contains("message was discarded by /clear")
    );
    let mut wire = serde_json::to_value(response).unwrap();
    wire["event_key"] = "unexpected".into();
    assert!(serde_json::from_value::<crate::server::api::SessionMessageResponse>(wire).is_err());
    manager.shutdown.shutdown().await.unwrap();
}

// Hard-won: 9674cd6aa: a launch that failed before attachment left acknowledged parent messages pending.
// Hard-won: 4e37c532c: recoverable Error lost queued work and terminal enqueue returned false success.
// Hard-won: 7b9292ec6: delayed enqueue missed final failed-startup archival.
#[tokio::test]
async fn failed_startup_settles_queued_parent_messages_without_attachment() {
    if !isolated_parked_test("failed_startup_settles_queued_parent_messages_without_attachment") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let manager = mj_controller::session_manager::spawn_session_manager().unwrap();
    let owner = manager.control.clone();
    let registration =
        mj_core::runtime::spawn_blocking(move || owner.register_starting_blocking("child-1"))
            .await
            .unwrap()
            .unwrap();
    store_parent_and_child("child-1");
    mj_core::runtime::spawn_blocking(move || registration.publish())
        .await
        .unwrap()
        .unwrap();
    let backend = ApiBackend::new(
        manager.control.client(),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "before-startup-failure".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "context during provisioning".into(),
        },
    };
    backend
        .deliver_subagent_input("child-1", "context during provisioning", &request, false)
        .await
        .unwrap();
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    let key = "subagent-message-before-startup-failure";
    child.state = SessionState::Error;
    child.last_error = Some("fixture provisioning failed before the worker started".into());
    let expected = "child startup failed: fixture provisioning failed before the worker started";

    struct FailAfterRoute {
        inner: SessionControl,
        failed: SessionRecord,
    }
    impl SessionControlBackend for FailAfterRoute {
        fn session(&self, id: String) -> BoxFuture<'_, Result<SessionHandle>> {
            Box::pin(self.inner.session(id))
        }
        fn parent_message_route(
            &self,
            id: String,
        ) -> BoxFuture<'_, Result<mj_client::session::ParentMessageRoute>> {
            Box::pin(async move {
                let route = self.inner.parent_message_route(id).await?;
                let failed = self.failed.clone();
                mj_core::runtime::spawn_blocking(move || {
                    mj_controller::database::save_startup_cleanup_outcome(&failed, true)
                })
                .await??;
                Ok(route)
            })
        }
    }
    // Pause this sender after the real owner chose the mailbox route, then
    // commit failure before its enqueue. The original call must return it.
    let late_backend = ApiBackend::new(
        SessionControl::new(FailAfterRoute {
            inner: manager.control.client(),
            failed: child.clone(),
        }),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let mut late_request = request.clone();
    late_request.request_id = "after-startup-failure".into();
    let error = late_backend
        .deliver_subagent_input("child-1", "late context", &late_request, false)
        .await
        .err()
        .expect("terminal enqueue must fail the original call");
    assert!(format!("{error:#}").contains(expected), "{error:#}");
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-1", key).unwrap(),
        mj_controller::database::MailboxDeliveryState::Failed(expected.into())
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
    assert_eq!(
        mj_controller::database::mailbox_delivery_state(
            "child-1",
            "subagent-message-after-startup-failure"
        )
        .unwrap(),
        mj_controller::database::MailboxDeliveryState::Failed(expected.into())
    );
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-1", key).unwrap(),
        mj_controller::database::MailboxDeliveryState::Failed(expected.into())
    );
    let progress = backend.subagent_input_progress("parent-1").await.unwrap();
    let mut entry = serde_json::json!({});
    progress.annotate("child-1", &mut entry);
    let reports = entry["message_deliveries"].as_array().unwrap();
    assert_eq!(reports.len(), 2);
    assert!(
        reports
            .iter()
            .all(|report| report["status"] == "failed" && report["error"] == expected),
        "{reports:?}"
    );
    // Control: a different child's recoverable Error keeps its queued work
    // for explicit Resume/Restart, rather than poisoning it as startup failure.
    store_parent_and_child("child-recoverable");
    let retained = mj_core::mailbox::MailboxEvent {
        key: "subagent-message-recoverable-error".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 3,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "keep for recovery".into(),
        },
    };
    mj_controller::database::enqueue_mailbox_event(
        &retained.key,
        "child-recoverable",
        &serde_json::to_string(&retained).unwrap(),
        true,
        true,
    )
    .unwrap();
    let mut recoverable = mj_controller::database::load_session_record("child-recoverable")
        .unwrap()
        .unwrap();
    recoverable.state = SessionState::Error;
    recoverable.last_error = Some("Restart was cancelled; the environment was retained".into());
    mj_controller::database::save_lifecycle_session(&recoverable).unwrap();
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-recoverable", &retained.key)
            .unwrap(),
        mj_controller::database::MailboxDeliveryState::Pending
    );
    recoverable.state = SessionState::Running;
    recoverable.last_error = None;
    mj_controller::database::save_lifecycle_session(&recoverable).unwrap();
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-recoverable", &retained.key)
            .unwrap(),
        mj_controller::database::MailboxDeliveryState::Pending
    );
    manager.shutdown.shutdown().await.unwrap();
}

#[tokio::test]
async fn mailbox_delivery_closed_refusal_rechecks_resume_before_commit() {
    if !isolated_parked_test("mailbox_delivery_closed_refusal_rechecks_resume_before_commit") {
        return;
    }
    use mj_core::mailbox::delivery_machine::{self, DeliveryEffect, DeliveryEvent, DeliveryRow};
    use mj_core::state::move_machine::{CloseKind, RecipientDisposition};
    let _writer = mj_controller::database::install_isolated_test_writer();
    for reopen in [false, true] {
        let id = if reopen {
            "reopened-peer"
        } else {
            "closed-peer"
        };
        let mut session = parent_record(id, "peer");
        session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
            archive_path: "fixture.hel.zip".into(),
            sha256: "a".repeat(64),
            created_at: "2026-08-09T12:00:00Z".into(),
            event_frontier: 1,
        }));
        mj_controller::database::save_session(&session).unwrap();
        let event = mj_core::mailbox::MailboxEvent {
            key: format!("session-message-{id}"),
            source: "session_message".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session {
                    id: "sender".into(),
                    title: "sender".into(),
                },
                text: "hello".into(),
            },
        };
        mj_controller::database::enqueue_mailbox_event(
            &event.key,
            id,
            &serde_json::to_string(&event).unwrap(),
            true,
            false,
        )
        .unwrap();
        session.state = SessionState::Stopped;
        mj_controller::database::save_closed_session_with_close_kind(&session, CloseKind::Close)
            .unwrap();
        let mut machine = delivery_machine::recover(
            id,
            &[DeliveryRow {
                key: event.key.clone(),
            }],
        );
        delivery_machine::step(
            &mut machine,
            DeliveryEvent::Sweep {
                attempt_id: "attempt".into(),
            },
        );
        let ready = delivery_machine::step(
            &mut machine,
            DeliveryEvent::RecipientReady {
                state: SessionState::Stopped,
                disposition: RecipientDisposition::ClosedForGood,
                refuse_closed: true,
                failure: "closed".into(),
            },
        );
        assert!(matches!(ready.as_slice(), [DeliveryEffect::Refuse(_)]));
        if reopen {
            session.state = SessionState::Running;
            mj_controller::database::save_resumed_session(&session, None).unwrap();
        }
        assert_eq!(
            crate::daemon::mailbox_delivery::commit_closed_refusal(&mut machine, id, "closed")
                .await
                .unwrap(),
            !reopen
        );
        let state = mj_controller::database::mailbox_delivery_state(id, &event.key).unwrap();
        if reopen {
            assert_eq!(
                state,
                mj_controller::database::MailboxDeliveryState::Pending
            );
            assert!(matches!(
                delivery_machine::step(
                    &mut machine,
                    DeliveryEvent::Sweep {
                        attempt_id: "retry".into()
                    }
                )
                .as_slice(),
                [DeliveryEffect::PersistRow { .. }]
            ));
        } else {
            assert_eq!(
                state,
                mj_controller::database::MailboxDeliveryState::Failed("closed".into())
            );
            assert!(
                delivery_machine::step(
                    &mut machine,
                    DeliveryEvent::Sweep {
                        attempt_id: "retry".into()
                    }
                )
                .is_empty()
            );
        }
    }
}

#[tokio::test]
async fn mailbox_delivery_keeps_peer_attempts_pending_for_recoverable_error() {
    if !isolated_parked_test("mailbox_delivery_keeps_peer_attempts_pending_for_recoverable_error") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let event = |id: &str| mj_core::mailbox::MailboxEvent {
        key: format!("subagent-message-{id}"),
        source: "parent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "recover".into(),
        },
    };
    let enqueue = |id: &str| {
        let event = event(id);
        mj_controller::database::enqueue_peer_mailbox_event(
            &event.key,
            "child-1",
            &serde_json::to_string(&event).unwrap(),
            true,
            true,
            id,
        )
        .unwrap();
    };
    enqueue("before-error");
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    child.state = SessionState::Error;
    mj_controller::database::save_lifecycle_session(&child).unwrap();
    enqueue("after-error");
    let exports = ParkingExports::with_modern_worker(SessionState::Error, None, true);
    let remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 2);
    for row in events {
        crate::daemon::mailbox_delivery::deliver_session_events(
            exports.clone(),
            remote.control.clone(),
            tokio_util::sync::CancellationToken::new(),
            "child-1".into(),
            vec![row],
        )
        .await;
    }
    for id in ["before-error", "after-error"] {
        let (state, uncertainty) = mj_controller::database::mailbox_delivery_state_and_uncertainty(
            "child-1",
            &event(id).key,
        )
        .unwrap();
        assert_eq!(
            state,
            mj_controller::database::MailboxDeliveryState::Pending
        );
        assert!(uncertainty.is_none());
        let connection =
            rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
        let has_attempt: bool = connection
            .query_row(
                "SELECT EXISTS(SELECT 1 FROM mailbox_delivery_attempts WHERE event_key=?1)",
                [&event(id).key],
                |row| row.get(0),
            )
            .unwrap();
        assert!(has_attempt, "peer attempt must survive the delivery sweep");
    }
}

// Hard-won: b0a5dd7c0: daemon replacement forgot mailbox routing for a recovered child create.
#[tokio::test]
async fn recovered_child_create_queues_new_messages_before_attachment() {
    if !isolated_parked_test("recovered_child_create_queues_new_messages_before_attachment") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    child.state = SessionState::Provisioning;
    mj_controller::database::save_startup_cleanup_outcome(&child, false).unwrap();
    let first = mj_controller::session_manager::spawn_session_manager().unwrap();
    let owner = first.control.clone();
    mj_core::runtime::spawn_blocking(move || {
        owner.register_starting_blocking("child-1")?.publish()
    })
    .await
    .unwrap()
    .unwrap();
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "before-daemon-replacement".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "queued context".into(),
        },
    };
    let backend = ApiBackend::new(
        first.control.client(),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    assert!(matches!(
        backend
            .deliver_subagent_input("child-1", "queued context", &request, false)
            .await
            .unwrap(),
        super::subagent_input::SubagentInputDelivery::Mailbox
    ));
    first.shutdown.shutdown().await.unwrap();
    let intents = mj_controller::database::load_session_create_intents().unwrap();
    assert!(intents.iter().any(|intent| intent.session_id == "child-1"));
    // A new manager has no actor or registration from the prior daemon.
    // Restore from the durable create before exposing it to send_message,
    // exactly as recover_creates does before starting the recovered lifecycle.
    let recovered = mj_controller::session_manager::spawn_session_manager().unwrap();
    for _ in 0..2 {
        recovered
            .control
            .restore_starting("child-1".into())
            .await
            .unwrap();
    }
    assert!(
        recovered
            .control
            .find_session("child-1")
            .await
            .unwrap()
            .is_none()
    );
    let backend = ApiBackend::new(
        recovered.control.client(),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let mut followup = request.clone();
    followup.request_id = "after-daemon-replacement".into();
    assert!(matches!(
        backend
            .deliver_subagent_input("child-1", "new context", &followup, false)
            .await
            .unwrap(),
        super::subagent_input::SubagentInputDelivery::Mailbox
    ));
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 2);
    for request in [&request, &followup] {
        assert!(
            mj_controller::database::load_prompt_acceptance(
                "child-1",
                &mj_core::continuation::GeneratedPrompt::subagent_input_id(&request.request_id)
            )
            .unwrap()
            .is_none()
        );
    }
    recovered.shutdown.shutdown().await.unwrap();
}

// Hard-won: 7b9292ec6: intermediate cleanup lost the queued message and launch registration before retry.
#[tokio::test]
async fn startup_retry_preserves_parent_message_and_launch_registration() {
    if !isolated_parked_test("startup_retry_preserves_parent_message_and_launch_registration") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let manager = mj_controller::session_manager::spawn_session_manager().unwrap();
    let owner = manager.control.clone();
    let held =
        mj_core::runtime::spawn_blocking(move || owner.register_starting_blocking("child-1"))
            .await
            .unwrap()
            .unwrap();
    store_parent_and_child("child-1");
    mj_core::runtime::spawn_blocking(move || held.publish())
        .await
        .unwrap()
        .unwrap();
    let event = mj_core::mailbox::MailboxEvent {
        key: "subagent-message-retry".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "survive retry".into(),
        },
    };
    mj_controller::database::enqueue_mailbox_event(
        &event.key,
        "child-1",
        &serde_json::to_string(&event).unwrap(),
        true,
        true,
    )
    .unwrap();
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    child.state = SessionState::StartupCleanup;
    child.last_error = Some("pre-socket worker failure".into());
    mj_controller::database::save_lifecycle_session(&child).unwrap();
    assert!(matches!(
        manager
            .control
            .client()
            .parent_message_route("child-1".into())
            .await
            .unwrap(),
        mj_client::session::ParentMessageRoute::Starting
    ));
    child.state = SessionState::Provisioning;
    child.last_error = None;
    mj_controller::database::save_startup_cleanup_outcome(&child, false).unwrap();
    assert!(matches!(
        manager
            .control
            .client()
            .parent_message_route("child-1".into())
            .await
            .unwrap(),
        mj_client::session::ParentMessageRoute::Starting
    ));
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-1", &event.key).unwrap(),
        mj_controller::database::MailboxDeliveryState::Pending
    );
    manager.shutdown.shutdown().await.unwrap();
}

// Hard-won: 7b9292ec6: an in-progress destroy masked a valid worker acceptance receipt.
#[tokio::test]
async fn destroying_preserves_worker_mailbox_acceptance() {
    if !isolated_parked_test("destroying_preserves_worker_mailbox_acceptance") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let event = mj_core::mailbox::MailboxEvent {
        key: "subagent-message-accepted".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "accepted before teardown".into(),
        },
    };
    mj_controller::database::enqueue_mailbox_event(
        &event.key,
        "child-1",
        &serde_json::to_string(&event).unwrap(),
        true,
        true,
    )
    .unwrap();
    assert!(
        mj_controller::database::begin_mailbox_attempt(
            &event.key,
            "worker-receipt",
            "test-attempt"
        )
        .unwrap()
    );
    let mut child = mj_controller::database::load_session_record("child-1")
        .unwrap()
        .unwrap();
    child.state = SessionState::Destroying;
    mj_controller::database::save_lifecycle_session(&child).unwrap();
    mj_controller::database::mark_mailbox_event_accepted_for_attempt(
        &event.key,
        "worker-receipt",
        42,
        "test-attempt",
    )
    .unwrap();
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-1", &event.key).unwrap(),
        mj_controller::database::MailboxDeliveryState::Accepted(42)
    );
    child.state = SessionState::Error;
    mj_controller::database::save_startup_cleanup_outcome(&child, true).unwrap();
    assert_eq!(
        mj_controller::database::mailbox_delivery_state("child-1", &event.key).unwrap(),
        mj_controller::database::MailboxDeliveryState::Accepted(42)
    );
}

// Hard-won: 9674cd6aa: failed and removed children that never published a target leaked launch reservations.
#[tokio::test]
async fn launch_reservation_releases_on_precommit_abort_and_terminal_publication() {
    if !isolated_parked_test(
        "launch_reservation_releases_on_precommit_abort_and_terminal_publication",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let manager = mj_controller::session_manager::spawn_session_manager().unwrap();
    let owner = manager.control.clone();
    let registration = mj_core::runtime::spawn_blocking(move || {
        owner.register_starting_blocking("precommit-abort")
    })
    .await
    .unwrap()
    .unwrap();
    assert!(matches!(
        manager
            .control
            .client()
            .parent_message_route("precommit-abort".into())
            .await
            .unwrap(),
        mj_client::session::ParentMessageRoute::Starting
    ));
    // Drop and route share one FIFO channel: this needs no scheduling delay.
    drop(registration);
    assert!(matches!(
        manager
            .control
            .client()
            .parent_message_route("precommit-abort".into())
            .await
            .unwrap(),
        mj_client::session::ParentMessageRoute::Unmanaged
    ));
    for (id, transition) in [
        ("child-after-handover", "after"),
        ("child-before-handover", "before"),
        ("child-removed", "removed"),
    ] {
        let owner = manager.control.clone();
        let mut registration = Some(
            mj_core::runtime::spawn_blocking(move || owner.register_starting_blocking(id))
                .await
                .unwrap()
                .unwrap(),
        );
        store_parent_and_child(id);
        if transition == "after" {
            let held = registration.take().unwrap();
            mj_core::runtime::spawn_blocking(move || held.publish())
                .await
                .unwrap()
                .unwrap();
        }
        if transition == "removed" {
            mj_controller::database::delete_session(id).unwrap();
        } else {
            let mut child = mj_controller::database::load_session_record(id)
                .unwrap()
                .unwrap();
            child.state = SessionState::Error;
            child.last_error = Some("launch never published a target".into());
            mj_controller::database::save_startup_cleanup_outcome(&child, true).unwrap();
        }
        // Test both the ordinary feed transition and a delayed handover after
        // the entire failed/removed lifetime has coalesced in the feed.
        if let Some(held) = registration {
            mj_core::runtime::spawn_blocking(move || held.publish())
                .await
                .unwrap()
                .unwrap();
        }
        assert!(
            matches!(
                manager
                    .control
                    .client()
                    .parent_message_route(id.into())
                    .await
                    .unwrap(),
                mj_client::session::ParentMessageRoute::Unmanaged
            ),
            "{transition}"
        );
    }
    manager.shutdown.shutdown().await.unwrap();
}

/// A message to a session that is still starting is accepted once and held
/// with the startup work. It is not mailed or submitted until that work ends,
/// and a retry keeps the first copy (#1553).
#[tokio::test]
async fn send_message_while_starting_is_queued_once() {
    if !isolated_parked_test("send_message_while_starting_is_queued_once") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    mj_controller::database::save_session(&parent_record("parent-1", "parent")).unwrap();
    let mut pending_peer = parent_record("peer-1", "peer");
    pending_peer.no_github_events = true;
    mj_controller::database::save_session(&pending_peer).unwrap();
    let mut provisioning_peer = parent_record("peer-2", "peer");
    provisioning_peer.state = SessionState::Provisioning;
    provisioning_peer.no_github_events = true;
    mj_controller::database::save_session(&provisioning_peer).unwrap();
    mj_controller::database::enqueue_startup_deliveries(vec![
        mj_controller::database::StartupDelivery {
            session_id: "peer-1".into(),
            command_id: "api-startup-peer-1-prompt".into(),
            step_json: serde_json::to_string(&crate::daemon::StartupStep::ApiPrompt {
                text: "boot".into(),
            })
            .unwrap(),
            phase: "pending".into(),
            group_id: Some("api-startup-peer-1".into()),
            accepted_ordinal: None,
            error: None,
        },
    ])
    .unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, mut delivered) = message_backend_for_session(
        "peer-1",
        exports,
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
    );

    let send = |request_id: &'static str, target: &'static str, text: &'static str, at: i64| {
        let backend = backend.clone();
        async move {
            backend
                .execute_subagent_tool(
                    "parent-1".into(),
                    mj_core::subagent::SubagentToolRequest {
                        originating_command_id: None,
                        request_id: request_id.into(),
                        created_at_ms: at,
                        action: mj_core::subagent::SubagentToolAction::SendMessage {
                            child_session_id: target.into(),
                            message: text.into(),
                        },
                    },
                )
                .await
        }
    };

    let first = send(
        "while-starting-1",
        "peer-1",
        "context for the first turn",
        10,
    )
    .await;
    assert!(!first.is_error, "{}", first.message);
    let result: serde_json::Value = serde_json::from_str(&first.message).unwrap();
    assert_eq!(result["via"], "queued");
    assert_eq!(result["status"], "queued");
    assert_eq!(
        result["note"],
        super::subagent_input::QUEUED_UNTIL_STARTUP_NOTE
    );
    assert!(result["turn_id"].is_null(), "{result}");
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty(),
        "a starting session must not be mailed before its startup prompt"
    );
    assert!(delivered_prompts(&mut delivered).is_empty());

    let retry = send(
        "while-starting-1",
        "peer-1",
        "context for the first turn",
        99,
    )
    .await;
    assert!(!retry.is_error, "{}", retry.message);
    let retry: serde_json::Value = serde_json::from_str(&retry.message).unwrap();
    assert_eq!(retry["via"], "queued");
    let held = startup_session_messages("peer-1");
    assert_eq!(held.len(), 1, "{held:?}");
    assert_eq!(held[0].1, "context for the first turn");
    assert_eq!(held[0].2, 10, "the first request's timestamp wins");
    assert_eq!(held[0].3.as_deref(), Some("api-startup-peer-1"));

    let conflict = send("while-starting-1", "peer-1", "a different message", 100).await;
    assert!(conflict.is_error, "{}", conflict.message);
    let conflict: serde_json::Value = serde_json::from_str(&conflict.message).unwrap();
    assert!(
        conflict["error"]
            .as_str()
            .unwrap()
            .contains("different payload"),
        "{conflict}"
    );
    assert_eq!(startup_session_messages("peer-1").len(), 1);

    let failed_at = mj_controller::database::load_startup_delivery(&held[0].0)
        .unwrap()
        .unwrap();
    mj_controller::database::fail_retained_startup_step(
        &failed_at.command_id,
        "the message was not delivered: the session is Error",
    )
    .unwrap();
    let refused = send(
        "while-starting-1",
        "peer-1",
        "context for the first turn",
        101,
    )
    .await;
    assert!(refused.is_error, "{}", refused.message);
    let refused: serde_json::Value = serde_json::from_str(&refused.message).unwrap();
    assert!(
        refused["error"]
            .as_str()
            .unwrap()
            .contains("was not delivered"),
        "{refused}"
    );

    let provisioning = send(
        "while-provisioning-1",
        "peer-2",
        "before the actor exists",
        11,
    )
    .await;
    assert!(!provisioning.is_error, "{}", provisioning.message);
    let provisioning: serde_json::Value = serde_json::from_str(&provisioning.message).unwrap();
    assert_eq!(provisioning["via"], "queued");
    assert_eq!(provisioning["session_id"], "peer-2");
    let provisioning_held = startup_session_messages("peer-2");
    assert_eq!(provisioning_held.len(), 1);
    assert_eq!(provisioning_held[0].1, "before the actor exists");
    assert!(provisioning_held[0].3.is_none());
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
}

fn startup_session_messages(session_id: &str) -> Vec<(String, String, u64, Option<String>)> {
    mj_controller::database::load_startup_deliveries()
        .unwrap()
        .into_iter()
        .filter(|step| step.session_id == session_id)
        .filter_map(|step| {
            let crate::daemon::StartupStep::SessionMessage {
                text,
                created_at_ms,
                waited_on_group,
                ..
            } = serde_json::from_str(&step.step_json).unwrap()
            else {
                return None;
            };
            Some((step.command_id, text, created_at_ms, waited_on_group))
        })
        .collect()
}

/// The sender of a peer message is named as the session list names it: a name
/// a person typed first, then the harness's, then the title it was created
/// with, which is cut to one bounded line.
#[tokio::test]
async fn send_message_names_the_sender_as_the_session_list_does() {
    if !isolated_parked_test("send_message_names_the_sender_as_the_session_list_does") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut peer = parent_record("peer-1", "peer");
    peer.no_github_events = true;
    mj_controller::database::save_session(&peer).unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, _) = message_backend_for_session(
        "peer-1",
        exports,
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
    );
    let sender_name = |request_id: &'static str| {
        let backend = backend.clone();
        async move {
            let request = mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: request_id.into(),
                created_at_ms: mj_core::clock::epoch_millis(),
                action: mj_core::subagent::SubagentToolAction::SendMessage {
                    child_session_id: "peer-1".into(),
                    message: "hello".into(),
                },
            };
            let answer = backend
                .execute_subagent_tool("parent-1".into(), request)
                .await;
            assert!(!answer.is_error, "{}", answer.message);
            let key = format!("session-message-{request_id}");
            let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
            let row = pending
                .iter()
                .find(|row| {
                    serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&row.event_json)
                        .is_ok_and(|event| event.key == key)
                })
                .expect("the message was queued");
            let event: mj_core::mailbox::MailboxEvent =
                serde_json::from_str(&row.event_json).unwrap();
            let mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session { id, title },
                ..
            } = event.body
            else {
                panic!("a session message names its sender");
            };
            assert_eq!(id, "parent-1");
            title
        }
    };

    let mut parent = parent_record("parent-1", "parent");
    parent.title = format!(
        "Fix the parser\n\n{}",
        "The prompt goes on for paragraphs. ".repeat(20)
    );
    mj_controller::database::save_session(&parent).unwrap();
    let created_with = sender_name("sender-created-with").await;
    assert!(!created_with.contains('\n'), "{created_with:?}");
    assert!(created_with.starts_with("Fix the parser The prompt goes on"));
    assert!(created_with.ends_with('…'));
    assert!(created_with.chars().count() <= mj_core::state::MESSAGE_NAME_CHARS);

    parent.acp_session_title = Some("Harness name".into());
    mj_controller::database::save_session(&parent).unwrap();
    assert_eq!(sender_name("sender-harness").await, "Harness name");

    parent.session_title_override = Some("Typed name".into());
    mj_controller::database::save_session(&parent).unwrap();
    assert_eq!(sender_name("sender-typed").await, "Typed name");
}

#[tokio::test]
async fn resolve_session_target_send_message_fetch_respects_visibility() {
    if !isolated_parked_test("resolve_session_target_send_message_fetch_respects_visibility") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();

    const CALLER: &str = "0bf0983d000000000000000000000001";
    const UNIQUE_PEER: &str = "bc87d308410000000000000000000001";
    const EXACT_PEER: &str = "deadbeef000000000000000000000001";
    const AMBIGUOUS_PEER: &str = "deadbeef000000000000000000000002";
    const OWN_CHILD: &str = "f00dba5e000000000000000000000001";
    const FOREIGN_CHILD: &str = "c0ffee000000000000000000000001";
    const OTHER_PARENT: &str = "11111111000000000000000000000001";
    const STOPPED_PEER: &str = "51a7ed000000000000000000000001";
    const DESTROYED_PEER: &str = "badc0ffe000000000000000000000001";

    let mut caller = parent_record(CALLER, "parent");
    caller.title = "caller".into();
    mj_controller::database::save_session(&caller).unwrap();
    for (id, title) in [
        (UNIQUE_PEER, "unique peer"),
        (EXACT_PEER, "exact peer"),
        (AMBIGUOUS_PEER, "ambiguous peer"),
        (OTHER_PARENT, "other parent"),
        (STOPPED_PEER, "stopped peer"),
        (DESTROYED_PEER, "destroyed peer"),
    ] {
        let mut record = parent_record(id, "peer");
        record.title = title.into();
        mj_controller::database::save_session(&record).unwrap();
    }
    let mut stopped = parent_record(STOPPED_PEER, "peer");
    stopped.state = SessionState::Stopped;
    mj_controller::database::save_session(&stopped).unwrap();
    let mut destroyed = parent_record(DESTROYED_PEER, "peer");
    destroyed.state = SessionState::DestroyedWithDataLoss;
    mj_controller::database::save_session(&destroyed).unwrap();

    let save_child = |id: &str, parent_id: &str, title: &str, kind| {
        let mut record = parent_record(id, "helper");
        record.title = title.into();
        mj_controller::database::save_subagent_session(
            &record,
            &mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind,
                reviewer_launch: None,
                child_session_id: id.into(),
                parent_session_id: parent_id.into(),
                task_name: "message routing".into(),
                profile_id: "helper".into(),
                model: None,
                effort: None,
                working_directory: Default::default(),
                initial_prompt: "check routing".into(),
                request_key: format!("request-{id}"),
                created_at: "2026-09-24T00:00:00Z".into(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: true,
                orchestrator: false,
            },
        )
        .unwrap();
        record
    };
    let own_child_record = save_child(
        OWN_CHILD,
        CALLER,
        "own helper",
        mj_core::subagent::SubagentKind::Worker,
    );
    save_child(
        FOREIGN_CHILD,
        OTHER_PARENT,
        "foreign helper",
        mj_core::subagent::SubagentKind::Worker,
    );
    for (id, owner, kind) in [
        (
            "deadbeef100000000000000000000003",
            CALLER,
            mj_core::subagent::SubagentKind::Reviewer,
        ),
        (
            "deadbeef200000000000000000000004",
            OTHER_PARENT,
            mj_core::subagent::SubagentKind::Reviewer,
        ),
        (
            "deadbeef300000000000000000000005",
            CALLER,
            mj_core::subagent::SubagentKind::Oracle,
        ),
        (
            "deadbeef400000000000000000000006",
            OTHER_PARENT,
            mj_core::subagent::SubagentKind::Oracle,
        ),
    ] {
        save_child(id, owner, "hidden", kind);
    }

    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    exports
        .records
        .lock()
        .unwrap()
        .insert(OWN_CHILD.into(), own_child_record);
    let backend_for = |target: &str, exports: Arc<ParkingExports>| {
        message_backend_for_session(
            target,
            exports,
            &[],
            Arc::new(|| {}),
            mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
        )
        .0
    };
    let send = |request_id: &str, target: &str| mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: target.into(),
            message: "check the routing result".into(),
        },
    };

    let backend = backend_for(
        UNIQUE_PEER,
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let fetch = |request_id: &str, target: &str| mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::Fetch {
            session_id: target.into(),
            path: Default::default(),
            ls: true,
        },
    };
    let result = backend
        .execute_subagent_tool_durable(CALLER.into(), fetch("fetch-prefix", "BC87D30841"))
        .await
        .unwrap()
        .result;
    assert!(
        result.message.contains("path must name"),
        "{}",
        result.message
    );
    let (prepared, _) = mj_controller::database::load_delegation(CALLER, "fetch-prefix")
        .unwrap()
        .unwrap();
    let mj_core::subagent::SubagentToolAction::Fetch { session_id, .. } = prepared.request.action
    else {
        panic!("expected fetch")
    };
    assert_eq!(session_id, UNIQUE_PEER);
    let state = Controller::load().unwrap().state;
    for id in [
        "deadbeef100000000000000000000003",
        "deadbeef200000000000000000000004",
        "deadbeef300000000000000000000005",
        "deadbeef400000000000000000000006",
    ] {
        let prefix = &id[..31];
        assert_eq!(
            subagent_input::resolve_session_target(
                &state,
                subagent_input::TargetResolutionScope::Human,
                id
            )
            .unwrap(),
            id
        );
        for scope in [
            subagent_input::TargetResolutionScope::AgentPeer,
            subagent_input::TargetResolutionScope::AgentChild { owner: CALLER },
        ] {
            let error = subagent_input::resolve_session_target(&state, scope, id)
                .unwrap_err()
                .to_string();
            assert_eq!(
                error,
                format!("target session {id} does not exist or was destroyed")
            );
        }
        let closed = backend
            .execute_subagent_tool(
                CALLER.into(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: format!("hidden-close-{id}"),
                    created_at_ms: mj_core::clock::epoch_millis(),
                    action: mj_core::subagent::SubagentToolAction::CloseAgent {
                        child_session_id: id.into(),
                    },
                },
            )
            .await;
        assert!(
            closed.is_error
                && closed.message.contains(&format!(
                    "target session {id} does not exist or was destroyed"
                )),
            "{}",
            closed.message
        );
        assert_eq!(
            subagent_input::resolve_session_target(
                &state,
                subagent_input::TargetResolutionScope::Human,
                prefix
            )
            .unwrap(),
            id
        );
        for target in [id, prefix] {
            let sent = backend
                .execute_subagent_tool(CALLER.into(), send("hidden-send", target))
                .await;
            assert!(
                sent.is_error && sent.message.contains("does not exist or was destroyed"),
                "{}",
                sent.message
            );
            let fetched = backend
                .execute_subagent_tool(CALLER.into(), fetch("hidden-fetch", target))
                .await;
            assert!(
                fetched.is_error && fetched.message.contains("does not exist or was destroyed"),
                "{}",
                fetched.message
            );
        }
    }
    let ambiguity = subagent_input::resolve_session_target(
        &state,
        subagent_input::TargetResolutionScope::AgentPeer,
        "deadbeef",
    )
    .unwrap_err()
    .to_string();
    assert!(ambiguity.contains(EXACT_PEER) && ambiguity.contains(AMBIGUOUS_PEER));
    assert!(!ambiguity.contains("hidden"), "{ambiguity}");

    let unique_backend = backend_for(
        UNIQUE_PEER,
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let unique_request = send("unique-prefix", "BC87D30841");
    let unique = unique_backend
        .execute_subagent_tool_durable(CALLER.into(), unique_request)
        .await
        .unwrap()
        .result;
    assert!(!unique.is_error, "{}", unique.message);
    let unique: serde_json::Value = serde_json::from_str(&unique.message).unwrap();
    assert_eq!(unique["session_id"], UNIQUE_PEER);
    assert_eq!(unique["child_session_id"], UNIQUE_PEER);
    let (prepared, _) = mj_controller::database::load_delegation(CALLER, "unique-prefix")
        .unwrap()
        .unwrap();
    let mj_core::subagent::SubagentToolAction::SendMessage {
        child_session_id, ..
    } = prepared.request.action
    else {
        panic!("the durable request remains a message")
    };
    assert_eq!(child_session_id, UNIQUE_PEER);
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].target_session_id, UNIQUE_PEER);

    let exact = backend_for(
        EXACT_PEER,
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    )
    .execute_subagent_tool(CALLER.into(), send("exact-wins", EXACT_PEER))
    .await;
    assert!(!exact.is_error, "{}", exact.message);
    let exact: serde_json::Value = serde_json::from_str(&exact.message).unwrap();
    assert_eq!(exact["session_id"], EXACT_PEER);
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .iter()
            .any(|row| row.target_session_id == EXACT_PEER)
    );

    let own = backend_for(OWN_CHILD, exports)
        .execute_subagent_tool(CALLER.into(), send("own-child-prefix", "F00DBA5E"))
        .await;
    assert!(!own.is_error, "{}", own.message);
    let own: serde_json::Value = serde_json::from_str(&own.message).unwrap();
    assert_eq!(own["child_session_id"], OWN_CHILD);
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .iter()
            .any(|row| row.target_session_id == OWN_CHILD)
    );

    let refusals = backend_for(
        UNIQUE_PEER,
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let ambiguous = refusals
        .execute_subagent_tool(CALLER.into(), send("ambiguous", "deadbeef"))
        .await;
    assert!(ambiguous.is_error);
    assert!(
        ambiguous.message.contains("ambiguous"),
        "{}",
        ambiguous.message
    );
    assert!(
        ambiguous.message.contains(EXACT_PEER),
        "{}",
        ambiguous.message
    );
    assert!(
        ambiguous.message.contains(AMBIGUOUS_PEER),
        "{}",
        ambiguous.message
    );
    assert!(
        ambiguous.message.contains("exact peer"),
        "{}",
        ambiguous.message
    );
    assert!(
        ambiguous.message.contains("ambiguous peer"),
        "{}",
        ambiguous.message
    );

    let too_short = refusals
        .execute_subagent_tool(CALLER.into(), send("too-short", "bc87d30"))
        .await;
    assert!(too_short.is_error);
    assert!(
        too_short.message.contains("at least 8"),
        "{}",
        too_short.message
    );

    let foreign_child = backend_for(
        FOREIGN_CHILD,
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    )
    .execute_subagent_tool(CALLER.into(), send("foreign-child", "c0ffee00"))
    .await;
    assert!(!foreign_child.is_error, "{}", foreign_child.message);
    let response: serde_json::Value = serde_json::from_str(&foreign_child.message).unwrap();
    assert_eq!(response["session_id"], FOREIGN_CHILD);
    let close = refusals
        .execute_subagent_tool(
            CALLER.into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "foreign-child-close".into(),
                created_at_ms: mj_core::clock::epoch_millis(),
                action: mj_core::subagent::SubagentToolAction::CloseAgent {
                    child_session_id: "c0ffee00".into(),
                },
            },
        )
        .await;
    assert!(
        close.is_error,
        "message permission must not grant child lifecycle control"
    );

    let stopped = refusals
        .execute_subagent_tool(CALLER.into(), send("stopped-prefix", "51A7ED00"))
        .await;
    assert!(stopped.is_error);
    assert!(
        stopped.message.contains("stopped (suspended)"),
        "{}",
        stopped.message
    );

    let destroyed = refusals
        .execute_subagent_tool(CALLER.into(), send("destroyed-prefix", "badc0ffe"))
        .await;
    assert!(destroyed.is_error);
    assert!(
        destroyed
            .message
            .contains("destroyed and cannot receive messages"),
        "{}",
        destroyed.message
    );

    let self_prefix = refusals
        .execute_subagent_tool(CALLER.into(), send("self-prefix", "0bf0983d"))
        .await;
    assert!(self_prefix.is_error);
    assert!(
        self_prefix.message.contains("itself"),
        "{}",
        self_prefix.message
    );

    // User prompts and common session messages both resolve managed children.
    assert_eq!(
        refusals
            .resolve_message_target("C0FFEE00".into())
            .await
            .unwrap(),
        FOREIGN_CHILD
    );
    let ambiguous = refusals
        .resolve_message_target("deadbeef".into())
        .await
        .unwrap_err();
    assert!(
        format!("{ambiguous:#}").contains("ambiguous"),
        "{ambiguous:#}"
    );
}

#[tokio::test]
async fn session_message_managed_move_queues_until_source_closes() {
    const NAME: &str = "session_message_managed_move_queues_until_source_closes";
    if !isolated_parked_test(NAME) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    const SENDER: &str = "0305d10cd40fb1342e5ad6171d6ae993";
    const MOVING: &str = "0bf0983d553751026807d97d54857ede";
    const CLOSING: &str = "11112222333344445555666677778888";
    mj_controller::database::save_session(&parent_record(SENDER, "sender")).unwrap();
    store_parent_and_child(MOVING);
    store_parent_and_child(CLOSING);
    let mut moving = mj_controller::database::load_session_record(MOVING)
        .unwrap()
        .unwrap();
    moving.state = SessionState::Closing;
    mj_controller::database::save_session(&moving).unwrap();
    let mut closing = mj_controller::database::load_session_record(CLOSING)
        .unwrap()
        .unwrap();
    closing.state = SessionState::Closing;
    mj_controller::database::save_session(&closing).unwrap();
    let mut move_op =
        mj_controller::controller::move_session::test_fixtures::source_recovery_operation(&moving);
    move_op.phase = mj_core::state::MovePhase::Capturing;
    mj_controller::database::save_move_operation(&move_op).unwrap();
    let runtime = crate::daemon::tests::test_runtime_state_loading_the_store();
    assert!(!crate::daemon::tests::test_allows_live_submission(
        &runtime, MOVING
    ));
    let (submitted, _) = mpsc::unbounded_channel();
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: MOVING.into(),
            accepted_ordinal: 1,
            submitted,
            view: None,
        })),
        running_states(),
        runtime.clone(),
    ));
    let send = |request_id: &str, target: &str| mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: target.into(),
            message: "peer message".into(),
        },
    };
    let delivered = backend
        .execute_subagent_tool(SENDER.into(), send("move-peer", MOVING))
        .await;
    assert!(!delivered.is_error, "{}", delivered.message);
    let body: serde_json::Value = serde_json::from_str(&delivered.message).unwrap();
    assert_eq!(body["note"], super::subagent_input::QUEUED_UNTIL_MOVE_NOTE);
    assert_eq!(body["via"], "mailbox");
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert!(
        pending
            .iter()
            .any(|row| row.event_key == "session-message-move-peer"
                && row.target_session_id == MOVING)
    );
    let gate = crate::daemon::tests::test_session_gate(&runtime);
    let hold = gate.acquire_close_kind(MOVING, mj_core::state::move_machine::CloseKind::Close);
    let refused = backend
        .execute_subagent_tool(SENDER.into(), send("permanent", MOVING))
        .await;
    assert!(
        refused.is_error && refused.message.contains("child session is closing"),
        "{}",
        refused.message
    );
    drop(hold);
    let refused = backend
        .execute_subagent_tool(SENDER.into(), send("closing", CLOSING))
        .await;
    assert!(refused.is_error, "{}", refused.message);
    assert!(refused.message.contains("Closing"), "{}", refused.message);
    assert!(!mj_controller::database::mailbox_event_exists("session-message-permanent").unwrap());
    assert!(!mj_controller::database::mailbox_event_exists("session-message-closing").unwrap());
}

// Hard-won: #1341: send_message refused a moving session as Closing and dropped the message.
#[tokio::test]
async fn send_message_queues_in_mailbox_while_target_is_moving_instead_of_refusing_closing() {
    if !isolated_parked_test(
        "send_message_queues_in_mailbox_while_target_is_moving_instead_of_refusing_closing",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    const CALLER: &str = "0305d10cd40fb1342e5ad6171d6ae993";
    const MOVING_PEER: &str = "0bf0983d553751026807d97d54857ede";
    const CLOSING_PEER: &str = "11112222333344445555666677778888";

    let caller = parent_record(CALLER, "caller");
    mj_controller::database::save_session(&caller).unwrap();
    let mut closing = parent_record(CLOSING_PEER, "closing");
    closing.state = SessionState::Closing;
    mj_controller::database::save_session(&closing).unwrap();
    let mut moving = parent_record(MOVING_PEER, "moving");
    moving.state = SessionState::Closing;
    mj_controller::database::save_session(&moving).unwrap();

    // Backend has no connected worker actor for MOVING_PEER or CLOSING_PEER,
    // matching a cross-target Move whose source worker has disconnected/stopped.
    let exports = ParkingExports::new(SessionState::Closing, None);
    let (backend, _) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let send = |request_id: &str, target: &str| mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: target.into(),
            message: "schema coordination notice".into(),
        },
    };

    // Ordinary Closing without an active Move is still refused.
    let ordinary_close = backend
        .execute_subagent_tool(CALLER.into(), send("ordinary-close", CLOSING_PEER))
        .await;
    assert!(ordinary_close.is_error);
    assert!(
        ordinary_close
            .message
            .contains("Closing and cannot receive messages"),
        "{}",
        ordinary_close.message
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );

    // Active Move in Capturing (Closing) queues durably in mailbox_outbox.
    let mut move_op =
        mj_controller::controller::move_session::test_fixtures::source_recovery_operation(&moving);
    move_op.phase = mj_core::state::MovePhase::Capturing;
    mj_controller::database::save_move_operation(&move_op).unwrap();

    let during_closing = backend
        .execute_subagent_tool(CALLER.into(), send("moving-closing", MOVING_PEER))
        .await;
    assert!(!during_closing.is_error, "{}", during_closing.message);
    let body: serde_json::Value = serde_json::from_str(&during_closing.message).unwrap();
    assert_eq!(body["via"], "mailbox");
    assert_eq!(body["session_id"], MOVING_PEER);
    assert_eq!(body["note"], super::subagent_input::QUEUED_UNTIL_MOVE_NOTE);

    // Idempotent retry while the Move is still active keeps the same row and note.
    let retry_closing = backend
        .execute_subagent_tool(CALLER.into(), send("moving-closing", MOVING_PEER))
        .await;
    assert!(!retry_closing.is_error, "{}", retry_closing.message);
    let retry_body: serde_json::Value = serde_json::from_str(&retry_closing.message).unwrap();
    assert_eq!(retry_body["via"], "mailbox");
    assert_eq!(
        retry_body["note"],
        super::subagent_input::QUEUED_UNTIL_MOVE_NOTE
    );

    // Active Move in Transferring (Stopped) also queues durably instead of
    // reporting stopped (suspended).
    moving.state = SessionState::Stopped;
    mj_controller::database::save_session(&moving).unwrap();
    move_op.phase = mj_core::state::MovePhase::Transferring;
    mj_controller::database::save_move_operation(&move_op).unwrap();

    let during_transfer = backend
        .execute_subagent_tool(CALLER.into(), send("moving-stopped", MOVING_PEER))
        .await;
    assert!(!during_transfer.is_error, "{}", during_transfer.message);
    let transfer_body: serde_json::Value = serde_json::from_str(&during_transfer.message).unwrap();
    assert_eq!(transfer_body["via"], "mailbox");
    assert_eq!(
        transfer_body["note"],
        super::subagent_input::QUEUED_UNTIL_MOVE_NOTE
    );

    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    let keys: Vec<&str> = pending.iter().map(|row| row.event_key.as_str()).collect();
    assert_eq!(
        keys,
        vec![
            "session-message-moving-closing",
            "session-message-moving-stopped",
        ]
    );

    // Retrying a request that already took the startup queue route keeps its
    // startup receipt instead of creating a duplicate mailbox row while moving.
    let startup_cmd =
        mj_core::continuation::GeneratedPrompt::SessionMessageTurn.command_id("startup-first");
    mj_controller::database::enqueue_startup_deliveries(vec![
        mj_controller::database::StartupDelivery {
            session_id: MOVING_PEER.into(),
            command_id: startup_cmd,
            step_json: serde_json::to_string(&crate::daemon::StartupStep::SessionMessage {
                sender_id: CALLER.into(),
                sender_title: caller.message_name(),
                text: "schema coordination notice".into(),
                created_at_ms: 1,
                waited_on_group: None,
            })
            .unwrap(),
            phase: "pending".into(),
            group_id: None,
            accepted_ordinal: None,
            error: None,
        },
    ])
    .unwrap();
    let startup_retry = backend
        .execute_subagent_tool(CALLER.into(), send("startup-first", MOVING_PEER))
        .await;
    assert!(!startup_retry.is_error, "{}", startup_retry.message);
    let startup_body: serde_json::Value = serde_json::from_str(&startup_retry.message).unwrap();
    assert_eq!(startup_body["via"], "queued");
    assert_eq!(
        startup_body["note"],
        super::subagent_input::QUEUED_UNTIL_STARTUP_NOTE
    );
    assert_eq!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .len(),
        2,
        "startup retry must not insert a duplicate mailbox_outbox row"
    );

    // While a Move is active and the source worker is still connected on an
    // older relay protocol, mailbox delivery defers the event as Pending
    // instead of permanently failing it before the destination worker attaches.
    moving.state = SessionState::Running;
    mj_controller::database::save_session(&moving).unwrap();
    let legacy_exports = ParkingExports::with_modern_worker(SessionState::Running, None, false);
    legacy_exports
        .records
        .lock()
        .unwrap()
        .insert(MOVING_PEER.into(), moving.clone());
    let legacy_remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
    legacy_remote
        .targets
        .send_replace(vec![mj_controller::session_manager::RelaySessionTarget {
            session_id: MOVING_PEER.into(),
            spec: mj_controller::targets::CommandSpec::new("true", Vec::<String>::new()),
            worker_recovery: None,
            project_memory: None,
        }]);
    let mut legacy_view = ready_view("model");
    let legacy_snapshot = legacy_view.snapshot.as_mut().unwrap();
    legacy_snapshot.materialized.session_id = MOVING_PEER.into();
    legacy_snapshot.operational.session_id = MOVING_PEER.into();
    legacy_snapshot.operational.relay_protocol_version =
        Some(mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL - 1);
    legacy_remote
        .publisher
        .publish(MOVING_PEER.into(), legacy_view)
        .await
        .unwrap();
    legacy_remote
        .control
        .wait_for_session(MOVING_PEER, Duration::from_secs(5))
        .await
        .unwrap();
    let queued_event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    let held = crate::daemon::mailbox_delivery::deliver_mailbox_event(
        legacy_exports,
        &legacy_remote.control,
        MOVING_PEER,
        queued_event,
        false,
    )
    .await
    .unwrap();
    assert!(
        matches!(
            held,
            mj_controller::mailbox_outbox::MailboxEventDelivery::Pending(_)
        ),
        "expected Pending while Move is active on a legacy source worker, got {held:?}"
    );
    legacy_remote.shutdown.shutdown().await.unwrap();

    // Once the Move is no longer active (Failed) and the session stays Stopped,
    // new sends are refused as stopped.
    moving.state = SessionState::Stopped;
    mj_controller::database::save_session(&moving).unwrap();
    move_op.phase = mj_core::state::MovePhase::Failed;
    mj_controller::database::save_move_operation(&move_op).unwrap();
    let after_failure = backend
        .execute_subagent_tool(CALLER.into(), send("after-failure", MOVING_PEER))
        .await;
    assert!(after_failure.is_error);
    assert!(
        after_failure.message.contains("stopped (suspended)"),
        "{}",
        after_failure.message
    );
}

// Hard-won: #1349: close compared a unique child prefix with full session IDs and refused an owned child.
#[tokio::test]
async fn close_resolves_an_owned_child_prefix_and_persists_the_full_id() {
    if !isolated_parked_test("close_resolves_an_owned_child_prefix_and_persists_the_full_id") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    const CHILD: &str = "84296e42d46364080fb92a03e559d111";
    store_parent_and_child(CHILD);
    let exports = ParkingExports::new(SessionState::Running, None);
    let (backend, _) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "close-prefix".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::CloseAgent {
            child_session_id: "84296E42".into(),
        },
    };

    let result = backend
        .execute_subagent_tool_durable("parent-1".into(), request)
        .await
        .unwrap()
        .result;
    assert!(!result.is_error, "{}", result.message);
    let response: serde_json::Value = serde_json::from_str(&result.message).unwrap();
    assert_eq!(response["child_session_id"], CHILD);
    assert_eq!(response["closed"], true);
    assert_eq!(
        exports.close_requests(),
        vec![(CHILD.into(), "parent-1".into(), "close-prefix".into())]
    );

    let (prepared, _) = mj_controller::database::load_delegation("parent-1", "close-prefix")
        .unwrap()
        .unwrap();
    assert!(matches!(
        prepared.request.action,
        mj_core::subagent::SubagentToolAction::CloseAgent { child_session_id }
            if child_session_id == CHILD
    ));
}

// Hard-won: 2f18a1e20: managed-child messages could be sent but recipients could not reply.
#[tokio::test]
async fn send_message_accepts_child_senders_but_preserves_recipient_refusals() {
    if !isolated_parked_test("send_message_accepts_child_senders_but_preserves_recipient_refusals")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut stopped = parent_record("stopped-peer", "peer");
    stopped.state = SessionState::Stopped;
    mj_controller::database::save_session(&stopped).unwrap();
    mj_controller::database::save_session(&parent_record("peer-1", "peer")).unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, mut delivered) = message_backend_for_session(
        "peer-1",
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
    );
    let send = |target: &str| mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: format!("refused-{target}"),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: target.into(),
            message: "hello".into(),
        },
    };

    for (sender, target, expected) in [
        ("parent-1", "stopped-peer", "stopped (suspended)"),
        ("parent-1", "parent-1", "itself"),
        ("child-1", "child-1", "itself"),
        (
            "parent-1",
            "missing-peer",
            "does not exist or was destroyed",
        ),
    ] {
        let answer = backend
            .execute_subagent_tool(sender.into(), send(target))
            .await;
        assert!(answer.is_error, "{sender} -> {target}: {}", answer.message);
        assert!(answer.message.contains(expected), "{}", answer.message);
    }
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
    let child_sender = backend
        .deliver_message(
            "child-1".into(),
            "peer-1".into(),
            "hello".into(),
            "child-sender".into(),
            mj_core::clock::epoch_millis(),
        )
        .await
        .unwrap();
    assert_eq!(child_sender.via, "mailbox");
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    assert!(matches!(event.body,
        mj_core::mailbox::MailboxEventBody::SessionMessage {
            from: mj_core::mailbox::Sender::Session { id, .. }, ..
        } if id == "child-1"
    ));
    let mut parked_child = parent_record("child-1", "helper");
    parked_child.state = SessionState::Parked;
    mj_controller::database::save_session(&parked_child).unwrap();
    exports.set_child_state(SessionState::Parked);
    let (reply_backend, _) = message_backend_for_session(
        "child-1",
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
    );
    let reply = reply_backend
        .deliver_message(
            "peer-1".into(),
            "child-1".into(),
            "Here is the answer.".into(),
            "peer-reply".into(),
            mj_core::clock::epoch_millis(),
        )
        .await
        .unwrap();
    assert_eq!(reply.via, "mailbox");
    assert_eq!(exports.unparks(), 1);
    let mut nested = mj_controller::database::load_subagent("child-1")
        .unwrap()
        .unwrap();
    nested.kind = mj_core::subagent::SubagentKind::Reviewer;
    nested.child_session_id = "nested-reviewer".into();
    nested.parent_session_id = "child-1".into();
    nested.request_key = "nested-message-reviewer".into();
    mj_controller::database::save_subagent_session(
        &parent_record("nested-reviewer", "reviewer"),
        &nested,
    )
    .unwrap();
    reply_backend
        .deliver_message(
            "nested-reviewer".into(),
            "child-1".into(),
            "A question for my parent.".into(),
            "reviewer-parent-message".into(),
            mj_core::clock::epoch_millis(),
        )
        .await
        .unwrap();
    for (key, sender) in [
        ("session-message-peer-reply", "peer-1"),
        ("session-message-reviewer-parent-message", "nested-reviewer"),
    ] {
        let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
        let row = pending.iter().find(|row| row.event_key == key).unwrap();
        assert_eq!(row.target_session_id, "child-1");
        assert!(row.unpark);
        let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&row.event_json).unwrap();
        assert!(
            matches!(event.body, mj_core::mailbox::MailboxEventBody::SessionMessage { from: mj_core::mailbox::Sender::Session { id, .. }, .. } if id == sender)
        );
    }
    assert!(delivered.try_recv().is_err());
}

#[tokio::test]
async fn send_message_to_protocol_34_peer_queues_a_labeled_turn() {
    if !isolated_parked_test("send_message_to_protocol_34_peer_queues_a_labeled_turn") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    mj_controller::database::save_session(&parent_record("peer-1", "peer")).unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, mut delivered) = message_backend_for_session(
        "peer-1",
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_STRUCTURED_MAILBOX_PROTOCOL,
    );
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "old-peer-worker".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "peer-1".into(),
            message: "check this compatibility path".into(),
        },
    };

    let answer = backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(*exports.checkins.lock().unwrap(), Vec::<String>::new());
    let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(result["via"], "turn");
    let (command_id, command) = delivered.try_recv().unwrap();
    assert_eq!(command_id, "session-message-turn-old-peer-worker");
    let RelayCommand::Prompt { prompt } = command else {
        panic!("an older worker receives a turn prompt")
    };
    let ContentBlock::Text(text) = &prompt[0] else {
        panic!("the fallback carries rendered text")
    };
    assert!(
        text.text
            .contains("Message from session \"parent\" (parent-1):")
    );
    assert!(text.text.contains("session_id parent-1"));
    assert!(text.text.contains("does not carry the user's authority"));
    assert!(text.text.contains("check this compatibility path"));
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
}

// Hard-won: 193f015e: a stopped child was reported queued although it could never receive the message.
#[tokio::test]
async fn send_message_refuses_a_stopped_child_without_queueing() {
    if !isolated_parked_test("send_message_refuses_a_stopped_child_without_queueing") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(SessionState::Stopped, None);
    let (backend, _) = parking_backend(exports, &[], Arc::new(|| {}));
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "message-to-stopped-child".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "this cannot be delivered".into(),
        },
    };

    let answer = backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;
    assert!(answer.is_error, "{}", answer.message);
    let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(result["status"], "failed");
    assert!(result["error"].as_str().unwrap().contains("Stopped"));
    assert!(
        result["error"]
            .as_str()
            .unwrap()
            .contains("queued message was not delivered")
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
}

#[tokio::test]
async fn parent_checkin_requires_new_mailbox_or_legacy_prompt_acceptance() {
    if !isolated_parked_test("parent_checkin_requires_new_mailbox_or_legacy_prompt_acceptance") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (modern, _) = parking_backend_with_protocol(
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_PROTOCOL_VERSION,
    );
    for (request_id, peer_accepted) in [
        ("mailbox", false),
        ("mailbox", false),
        ("peer-catchup", true),
        ("peer-catchup", true),
    ] {
        modern
            .deliver_to_own_child(
                "child-1".into(),
                "continue".into(),
                request_id.into(),
                7,
                peer_accepted,
            )
            .await
            .unwrap();
    }
    assert_eq!(
        *exports.checkins.lock().unwrap(),
        vec!["child-1", "child-1"]
    );
    exports.checkins.lock().unwrap().clear();
    exports.set_child_state(SessionState::Stopped);
    assert!(
        modern
            .deliver_to_own_child(
                "child-1".into(),
                "continue".into(),
                "stopped".into(),
                7,
                false
            )
            .await
            .is_err()
    );
    assert!(exports.checkins.lock().unwrap().is_empty());
    exports.set_child_state(SessionState::Running);
    let (legacy_failure, _) = parking_backend_with_protocol(
        exports.clone(),
        &[true],
        Arc::new(|| {}),
        mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL,
    );
    assert!(
        legacy_failure
            .deliver_to_own_child(
                "child-1".into(),
                "continue".into(),
                "failed-turn".into(),
                7,
                false
            )
            .await
            .is_err()
    );
    assert!(exports.checkins.lock().unwrap().is_empty());
    let mut projection = mj_core::state::MaterializedSession::empty("child-1");
    projection.applied_event_ordinal = 9;
    projection.applied_event_digest = format!("{:064x}", 9);
    projection
        .queued_prompts
        .push(mj_core::state::MaterializedQueuedPrompt {
            command_id: mj_core::continuation::GeneratedPrompt::subagent_input_id("replayed-turn"),
            kind: mj_core::state::QueuedCommandKind::Prompt,
            content: Vec::new(),
            queued_at_ms: 1,
            accepted_ordinal: Some(9),
        });
    mj_controller::database::save_materialized_session(&projection).unwrap();
    let (legacy, mut delivered) = parking_backend_with_protocol(
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL,
    );
    let replay = legacy
        .deliver_to_own_child(
            "child-1".into(),
            "continue".into(),
            "replayed-turn".into(),
            7,
            false,
        )
        .await
        .unwrap();
    assert_eq!(replay.turn_id, Some(9));
    assert!(delivered.try_recv().is_err());
    assert!(exports.checkins.lock().unwrap().is_empty());
    let accepted = legacy
        .deliver_to_own_child(
            "child-1".into(),
            "continue".into(),
            "new-turn".into(),
            7,
            false,
        )
        .await
        .unwrap();
    assert_eq!(accepted.turn_id, Some(9));
    assert!(delivered.try_recv().is_ok());
    assert_eq!(*exports.checkins.lock().unwrap(), vec!["child-1"]);
}

#[tokio::test]
async fn send_message_uses_a_turn_for_a_protocol_33_child() {
    if !isolated_parked_test("send_message_uses_a_turn_for_a_protocol_33_child") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, mut delivered) = parking_backend_with_protocol(
        exports.clone(),
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL,
    );
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "message-to-old-worker".into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: "continue the task".into(),
        },
    };

    let answer = backend
        .execute_subagent_tool("parent-1".into(), request)
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(
        *exports.checkins.lock().unwrap(),
        vec!["child-1".to_owned()]
    );
    let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(result["status"], "submitted");
    assert_eq!(result["via"], "turn");
    assert_eq!(result["child_session_id"], "child-1");
    assert!(result.get("session_id").is_none());
    assert_eq!(
        delivered.try_recv().unwrap(),
        (
            "subagent-input-message-to-old-worker".into(),
            RelayCommand::Prompt {
                prompt: vec![ContentBlock::Text(TextContent::new("continue the task"))],
            }
        )
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty(),
        "an older worker receives a queued turn instead of a mailbox row"
    );
}

#[tokio::test]
async fn outbox_fails_queued_parent_message_for_protocol_33_and_reports_it() {
    if !isolated_parked_test("outbox_fails_queued_parent_message_for_protocol_33_and_reports_it") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let event = mj_core::mailbox::MailboxEvent {
        key: "subagent-message-queued-before-worker-version".into(),
        source: "parent".into(),
        wake: true,
        created_at_ms: 123,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "trusted parent message".into(),
        },
    };
    mj_controller::database::enqueue_mailbox_event(
        &event.key,
        "child-1",
        &serde_json::to_string(&event).unwrap(),
        true,
        true,
    )
    .unwrap();

    let mut remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
    remote
        .targets
        .send_replace(vec![mj_controller::session_manager::RelaySessionTarget {
            session_id: "child-1".into(),
            spec: mj_controller::targets::CommandSpec::new("true", Vec::<String>::new()),
            worker_recovery: None,
            project_memory: None,
        }]);
    let mut child_view = ready_view("model");
    let snapshot = child_view.snapshot.as_mut().unwrap();
    snapshot.materialized.session_id = "child-1".into();
    snapshot.operational.session_id = "child-1".into();
    snapshot.operational.relay_protocol_version =
        Some(mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL);
    remote
        .publisher
        .publish("child-1".into(), child_view)
        .await
        .unwrap();
    remote
        .control
        .wait_for_session("child-1", Duration::from_secs(5))
        .await
        .unwrap();

    let exports = ParkingExports::new(SessionState::Running, None);
    let exports_trait: Arc<dyn ExportRuntime> = exports.clone();
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    let _ = crate::daemon::mailbox_delivery::deliver_session_events(
        exports_trait,
        remote.control.clone(),
        tokio_util::sync::CancellationToken::new(),
        "child-1".into(),
        pending,
    )
    .await;
    let reason = "This queued parent message reached an older mj worker that cannot receive structured mailbox events; it was not delivered.";
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
    assert!(
        tokio::time::timeout(Duration::from_millis(10), remote.requests.recv())
            .await
            .is_err(),
        "no legacy submit is allowed"
    );
    let messages = mj_controller::database::subagent_mailbox_messages("parent-1").unwrap();
    assert_eq!(messages.len(), 1);
    assert!(!messages[0].accepted);
    assert_eq!(messages[0].failure.as_deref(), Some(reason));

    let (submitted, _) = mpsc::unbounded_channel();
    let mut parent_view = ready_view("model");
    parent_view
        .snapshot
        .as_mut()
        .unwrap()
        .materialized
        .session_id = "parent-1".into();
    let parent = FakeSession {
        session_id: "parent-1".into(),
        accepted_ordinal: 1,
        submitted,
        view: Some(parent_view),
    };
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(parent)),
        running_states(),
        exports,
    ));
    for (request_id, action) in [(
        "list-after-message-failure",
        mj_core::subagent::SubagentToolAction::ListAgents,
    )] {
        let answer = backend
            .execute_subagent_tool(
                "parent-1".into(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: request_id.into(),
                    created_at_ms: mj_core::clock::epoch_millis(),
                    action,
                },
            )
            .await;
        assert!(!answer.is_error, "{}", answer.message);
        let response: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
        let child = &response["agents"][0];
        // The message failed; the child, which started and has no stored turn, is running.
        assert_eq!(child["state"], "running", "{response}");
        assert_eq!(
            child["message_deliveries"][0],
            serde_json::json!({
                "request_id":"queued-before-worker-version",
                "event_key":"subagent-message-queued-before-worker-version",
                "created_at_ms":123,
                "status":"failed",
                "via":"mailbox",
                "error":reason
            }),
            "{response}"
        );
        assert_eq!(child["input_deliveries"], child["message_deliveries"]);
    }
    remote.shutdown.shutdown().await.unwrap();
}

// Hard-won: 193f015e: pending parent messages for stopped children accumulated forever in the outbox.
#[tokio::test]
async fn outbox_prunes_pending_messages_for_stopped_children_only() {
    if !isolated_parked_test("outbox_prunes_pending_messages_for_stopped_children_only") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut stopped_parent = parent_record("parent-1", "parent");
    stopped_parent.state = SessionState::Stopped;
    mj_controller::database::save_session(&stopped_parent).unwrap();

    let enqueue = |key: &str, target: &str, source: &str, unpark: bool| {
        let event = mj_core::mailbox::MailboxEvent {
            key: key.into(),
            source: source.into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::PlainText {
                text: format!("event {key}"),
            },
        };
        mj_controller::database::enqueue_mailbox_event(
            key,
            target,
            &serde_json::to_string(&event).unwrap(),
            true,
            unpark,
        )
        .unwrap();
    };
    enqueue("subagent-message-delivered", "child-1", "parent", true);
    record_mailbox_receipt("subagent-message-delivered", "mailbox-delivered", 1).unwrap();
    let mut stopped_child = parent_record("child-1", "helper");
    stopped_child.state = SessionState::Stopped;
    mj_controller::database::save_session(&stopped_child).unwrap();
    enqueue("subagent-message-pending", "child-1", "parent", true);
    enqueue("api:parent-1:keep-for-resume", "parent-1", "api", false);

    assert_eq!(
        mj_controller::database::prune_pending_messages_for_stopped_children().unwrap(),
        1
    );
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].event_key, "api:parent-1:keep-for-resume");
    let history = mj_controller::database::subagent_mailbox_messages("parent-1").unwrap();
    assert_eq!(history.len(), 1);
    assert_eq!(history[0].event_key, "subagent-message-delivered");
    assert!(history[0].accepted);
}

async fn send_input(
    backend: &Arc<ApiBackend>,
    message: &str,
) -> mj_core::subagent::SubagentToolResult {
    backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "request".into(),
                created_at_ms: mj_core::clock::epoch_millis(),
                action: mj_core::subagent::SubagentToolAction::SendInput {
                    child_session_id: "child-1".into(),
                    message: message.into(),
                },
            },
        )
        .await
}

fn hold_child_start(_backend: &ApiBackend) -> String {
    let command_id = new_command_id("held-startup").unwrap();
    mj_controller::database::enqueue_startup_deliveries(vec![
        mj_controller::database::StartupDelivery {
            session_id: "child-1".into(),
            command_id: command_id.clone(),
            step_json: serde_json::to_string(&crate::daemon::StartupStep::ApiPrompt {
                text: "initial".into(),
            })
            .unwrap(),
            phase: "pending".into(),
            group_id: Some(command_id.clone()),
            accepted_ordinal: None,
            error: None,
        },
    ])
    .unwrap();
    command_id
}

#[tokio::test]
async fn queued_input_waits_for_initial_prompt_with_a_legacy_worker() {
    if !isolated_parked_test("queued_input_waits_for_initial_prompt_with_a_legacy_worker") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(SessionState::Running, None);
    let (backend, mut delivered) = parking_backend(exports, &[], Arc::new(|| {}));
    let startup_id = hold_child_start(&backend);
    let mut pending = mj_core::runtime::spawn({
        let backend = backend.clone();
        async move { send_input(&backend, "follow-up").await }
    });
    assert!(
        tokio::time::timeout(Duration::from_millis(50), &mut pending)
            .await
            .is_err()
    );
    assert!(delivered.try_recv().is_err());
    assert!(
        !mj_controller::upgrade::active_labels()
            .iter()
            .any(|label| label.starts_with("subagent input delivery"))
    );
    assert!(!pending.is_finished());
    let handle = backend.sessions.session("child-1").await.unwrap();
    let turn = submit_prompt_with_id(&handle, "initial".into(), None)
        .await
        .unwrap();
    mj_controller::database::set_startup_delivery_phase(&startup_id, "delivering", None).unwrap();
    mj_controller::database::set_startup_delivery_accepted(&startup_id, Some(turn)).unwrap();
    mj_controller::database::set_startup_delivery_phase(&startup_id, "done", None).unwrap();
    let answer = tokio::time::timeout(Duration::from_secs(1), pending)
        .await
        .unwrap()
        .unwrap();
    assert!(!answer.is_error, "{}", answer.message);
    let result: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(result["via"], "turn");
    assert_eq!(delivered_prompts(&mut delivered), ["initial", "follow-up"]);
}

#[tokio::test]
async fn queued_input_reports_startup_failure_and_never_delivers_after_close() {
    if !isolated_parked_test("queued_input_reports_startup_failure_and_never_delivers_after_close")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    for closed in [false, true] {
        let exports = ParkingExports::new(SessionState::Running, None);
        let (backend, mut delivered) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
        let startup_id = hold_child_start(&backend);
        let mut pending = mj_core::runtime::spawn({
            let backend = backend.clone();
            async move { send_input(&backend, "must not run").await }
        });
        assert!(
            tokio::time::timeout(Duration::from_millis(25), &mut pending)
                .await
                .is_err()
        );
        if closed {
            exports.set_child_state(SessionState::Stopped);
        } else {
            mj_controller::database::fail_startup_group(
                "child-1",
                &startup_id,
                "provider login refused",
            )
            .unwrap();
        }
        let answer = tokio::time::timeout(Duration::from_secs(1), pending)
            .await
            .unwrap()
            .unwrap();
        assert!(answer.is_error, "{}", answer.message);
        let value: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
        assert_eq!(value["child_session_id"], "child-1");
        assert_eq!(value["status"], "failed");
        assert!(value["error"].as_str().unwrap().contains(if closed {
            "Stopped"
        } else {
            "provider login refused"
        }));
        assert!(delivered.try_recv().is_err());
    }
}

/// I1-2: once a child's refused startup has also recorded it as failed, the
/// parent still reads the startup's cause from `wait` and `list_agents`, and
/// `send_input` is refused with it.
// Hard-won: ba6c3427: a refused first prompt left an idle live child while hiding the startup cause.
#[tokio::test]
async fn a_child_recorded_failed_after_a_refused_startup_reports_its_cause() {
    if !isolated_parked_test("a_child_recorded_failed_after_a_refused_startup_reports_its_cause") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let cause = "this agent does not offer high as a effort";
    let exports = ParkingExports::new(SessionState::Error, None);
    exports
        .records
        .lock()
        .unwrap()
        .get_mut("child-1")
        .unwrap()
        .last_error = Some(cause.into());
    let (backend, mut delivered) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let startup_id = hold_child_start(&backend);
    mj_controller::database::fail_startup_group("child-1", &startup_id, cause).unwrap();

    let answer = send_input(&backend, "must not run").await;
    assert!(answer.is_error, "{}", answer.message);
    let value: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(
        value["error"],
        format!("child startup failed: {cause}"),
        "{value}"
    );
    assert!(delivered.try_recv().is_err());
    assert_eq!(exports.unparks(), 0);

    let call = |action| {
        let backend = backend.clone();
        async move {
            let answer = backend
                .execute_subagent_tool(
                    "parent-1".into(),
                    mj_core::subagent::SubagentToolRequest {
                        originating_command_id: None,
                        request_id: "request".into(),
                        created_at_ms: mj_core::clock::epoch_millis(),
                        action,
                    },
                )
                .await;
            assert!(!answer.is_error, "{}", answer.message);
            serde_json::from_str::<serde_json::Value>(&answer.message).unwrap()
        }
    };
    let listed = call(mj_core::subagent::SubagentToolAction::ListAgents).await;
    assert_eq!(listed["agents"][0]["state"], "error", "{listed}");
}

#[tokio::test]
async fn replayed_child_input_reuses_durable_acceptance_without_a_second_prompt() {
    if !isolated_parked_test(
        "replayed_child_input_reuses_durable_acceptance_without_a_second_prompt",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    // Recreate the backend each time, as daemon replacement does. There is no
    // live command ledger in this fake: the receipt must come from the store.
    for active in [true, false] {
        let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
        conversation.applied_event_ordinal = 9;
        conversation.applied_event_digest = format!("{:064x}", 9);
        if active {
            conversation.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
            conversation.active_turn = Some(mj_core::state::MaterializedTurn {
                command_id: "subagent-input-request".into(),
                accepted_ordinal: Some(3),
                turn_start_position: 4,
                started_at_ms: 1,
                steered_into: None,
            });
        } else {
            conversation.last_turn_outcome = Some(finished_turn("subagent-input-request"));
        }
        mj_controller::database::save_materialized_session(&conversation).unwrap();
        let exports = ParkingExports::new(SessionState::Running, None);
        let (backend, mut delivered) = parking_backend(exports, &[], Arc::new(|| {}));
        let answer = send_input(&backend, "already delivered").await;
        assert!(!answer.is_error, "{}", answer.message);
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&answer.message).unwrap()["turn_id"],
            3
        );
        assert!(delivered.try_recv().is_err());
    }
    // A later turn replaces last_turn_outcome. The historical receipt must
    // still reconcile the input even without any retained worker ledger.
    for (ordinal, command) in [(10, "subagent-input-request"), (11, "newer-turn")] {
        mj_controller::database::apply_projection_event(
            "child-1",
            mj_controller::database::read_projection_generation("child-1").unwrap(),
            ordinal,
            &format!("{:064x}", ordinal - 1),
            &format!("{ordinal:064x}"),
            &mj_core::storage::MaterializedSessionMutation {
                last_turn_outcome: Some(finished_turn(command)),
                ..Default::default()
            },
        )
        .unwrap();
    }
    let (backend, mut delivered) = parking_backend(
        ParkingExports::new(SessionState::Parked, None),
        &[],
        Arc::new(|| {}),
    );
    let answer = send_input(&backend, "already completed and collected").await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&answer.message).unwrap()["turn_id"],
        3
    );
    assert!(delivered.try_recv().is_err());
}

// Hard-won: #1381: a failed message delivery rewrote the healthy child's state to failed.
#[test]
fn pending_child_inputs_hide_old_reports_and_a_failed_delivery_leaves_the_child_state_alone() {
    use super::subagent_input::InputProgress;
    let mut snapshot = ready_view("model").snapshot.unwrap();
    snapshot
        .subagent_requests
        .push(mj_core::subagent::SubagentToolRequest {
            originating_command_id: None,
            request_id: "input".into(),
            created_at_ms: 1,
            action: mj_core::subagent::SubagentToolAction::SendInput {
                child_session_id: "child".into(),
                message: "new work".into(),
            },
        });
    let old_report = || ("completed".into(), Some("old report".into()), true);
    let mut record = parent_record("child", "helper");
    record.state = SessionState::Running;
    let pending = InputProgress::from_snapshot(&snapshot);
    assert_eq!(
        pending.status("child", Some(&record), old_report()),
        ("running".into(), None, false)
    );
    let mut entry = serde_json::json!({});
    pending.annotate("child", &mut entry);
    assert_eq!(entry["pending_messages"], serde_json::json!(["input"]));
    assert_eq!(entry["pending_inputs"], entry["pending_messages"]);
    // A child that cannot be given work is not about to run because a message
    // is queued for it.
    for state in [
        SessionState::Error,
        SessionState::Lost,
        SessionState::Stopped,
    ] {
        record.state = state;
        assert_eq!(
            pending.status("child", Some(&record), old_report()),
            old_report()
        );
    }
    assert_eq!(pending.status("child", None, old_report()), old_report());
    record.state = SessionState::Running;
    snapshot.subagent_requests.clear();
    snapshot.subagent_completions.push(mj_core::subagent::SubagentCompletion::from(&mj_core::subagent::SubagentToolResult {
        request_id: "input".into(), completed_at_ms: 2, is_error: true,
        message: serde_json::json!({"child_session_id":"child","status":"failed","created_at_ms":1,"error":"login refused"}).to_string(),
    }));
    let failed = InputProgress::from_snapshot(&snapshot);
    // The delivery failed; the child is exactly what it was.
    assert_eq!(
        failed.status("child", Some(&record), old_report()),
        old_report()
    );
    let failures = |progress: &InputProgress| {
        progress
            .failed_deliveries("child")
            .map(|failed| (failed.request_id.to_owned(), failed.error.to_owned()))
            .collect::<Vec<_>>()
    };
    let login_refused = vec![("input".to_owned(), "login refused".to_owned())];
    assert_eq!(failures(&failed), login_refused);
    failed.annotate("child", &mut entry);
    assert_eq!(entry["message_deliveries"][0]["error"], "login refused");
    assert_eq!(entry["message_deliveries"][0]["via"], "turn");
    assert_eq!(entry["input_deliveries"], entry["message_deliveries"]);
    snapshot.subagent_completions.push(mj_core::subagent::SubagentCompletion::from(&mj_core::subagent::SubagentToolResult {
        request_id: "later".into(), completed_at_ms: 4, is_error: false,
        message: serde_json::json!({"child_session_id":"child","status":"submitted","created_at_ms":3,"turn_id":12}).to_string(),
    }));
    let recovered = InputProgress::from_snapshot(&snapshot);
    assert_eq!(
        recovered.status("child", Some(&record), old_report()),
        old_report()
    );
    // A later delivery does not undo the failed one: its work is still lost
    // (#1459).
    assert_eq!(failures(&recovered), login_refused);
    snapshot.subagent_completions.push(mj_core::subagent::SubagentCompletion::from(&mj_core::subagent::SubagentToolResult {
        request_id: "historic".into(), completed_at_ms: 5, is_error: false,
        message: serde_json::json!({"child_session_id":"child","status":"delivered","via":"mailbox","created_at_ms":4}).to_string(),
    }));
    let historic = InputProgress::from_snapshot(&snapshot);
    let mut entry = serde_json::json!({});
    historic.annotate("child", &mut entry);
    let delivery = entry["message_deliveries"]
        .as_array()
        .unwrap()
        .iter()
        .find(|v| v["request_id"] == "historic")
        .unwrap();
    assert_eq!(delivery["status"], "unknown");
    assert_eq!(delivery["event_key"], "subagent-message-historic");
}

#[tokio::test]
async fn listing_correlates_spawn_requests_and_survives_an_unavailable_queue() {
    if !isolated_parked_test("listing_correlates_spawn_requests_and_survives_an_unavailable_queue")
    {
        return;
    }
    use mj_core::subagent::{SubagentToolAction, SubagentToolRequest};
    let _writer = mj_controller::database::install_isolated_test_writer();
    // Both children have the same task name. Only the request key can tell them apart.
    store_parent_and_child("other-child");
    let spawn = SubagentToolRequest {
        originating_command_id: None,
        request_id: "request-new-child".into(),
        created_at_ms: 1,
        action: SubagentToolAction::SpawnOrchestrator {
            task_name: "audit deps".into(),
            instructions: "work".into(),
            target: None,
            repos: None,
            no_github_credentials: false,
        },
    };
    let list = SubagentToolRequest {
        request_id: "fresh-list".into(),
        action: SubagentToolAction::ListAgents,
        ..spawn.clone()
    };
    let backend = |queue_error: Option<String>| {
        let mut view = ready_view("model");
        let snapshot = view.snapshot.as_mut().unwrap();
        snapshot.subagent_requests.push(spawn.clone());
        snapshot.subagent_queue_error = queue_error;
        Arc::new(ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "parent-1".into(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: Some(view),
            })),
            running_states(),
            ParkingExports::new(SessionState::Parked, None),
        ))
    };
    let observe = |backend: Arc<ApiBackend>| {
        let list = list.clone();
        async move {
            let answer = backend
                .execute_subagent_tool_durable("parent-1".into(), list)
                .await
                .unwrap();
            assert!(!answer.persisted);
            assert!(!answer.result.is_error, "{}", answer.result.message);
            serde_json::from_str::<serde_json::Value>(&answer.result.message).unwrap()
        }
    };
    let before = observe(backend(None)).await;
    assert_eq!(
        before["agents"][0]["spawn_request_id"],
        "request-other-child"
    );
    assert_eq!(before["pending_spawns"][0]["request_id"], spawn.request_id);
    assert_eq!(
        before["pending_spawns"][0]["status"],
        "pending_registration"
    );

    mj_controller::database::prepare_delegation(
        "parent-1".into(),
        mj_controller::database::PreparedDelegation {
            request: spawn.clone(),
            turn_target: None,
            spawn: None,
        },
    )
    .unwrap();
    mj_controller::database::record_delegation_result(
        "parent-1".into(),
        mj_core::subagent::SubagentToolResult {
            request_id: spawn.request_id.clone(),
            completed_at_ms: 2,
            is_error: true,
            message: "no worker slot".into(),
        },
    )
    .unwrap();
    let failed = observe(backend(None)).await;
    assert_eq!(failed["pending_spawns"][0]["status"], "failed");
    assert_eq!(failed["pending_spawns"][0]["error"], "no worker slot");
    mj_controller::database::acknowledge_delegation("parent-1".into(), spawn.request_id.clone())
        .unwrap();

    store_parent_and_child("new-child");
    let registered = observe(backend(None)).await;
    assert!(registered.get("pending_spawns").is_none());
    assert!(
        registered["agents"]
            .as_array()
            .unwrap()
            .iter()
            .any(|child| child["spawn_request_id"] == spawn.request_id)
    );

    let degraded = observe(backend(Some("parent queue timed out".into()))).await;
    assert_eq!(degraded["queue_status"], "unavailable");
    assert_eq!(degraded["agents"], registered["agents"]);
    assert!(
        mj_controller::database::load_delegation("parent-1", &list.request_id)
            .unwrap()
            .is_none()
    );

    // A completed row from a previous daemon still supplies its original reply.
    mj_controller::database::prepare_delegation(
        "parent-1".into(),
        mj_controller::database::PreparedDelegation {
            request: list.clone(),
            turn_target: None,
            spawn: None,
        },
    )
    .unwrap();
    let previous = mj_core::subagent::SubagentToolResult {
        request_id: list.request_id.clone(),
        completed_at_ms: 3,
        is_error: false,
        message: "{\"agents\":[]}".into(),
    };
    mj_controller::database::record_delegation_result("parent-1".into(), previous.clone()).unwrap();
    let replayed = backend(None)
        .execute_subagent_tool_durable("parent-1".into(), list)
        .await
        .unwrap();
    assert!(replayed.persisted);
    assert_eq!(replayed.result, previous);
}

#[tokio::test]
async fn queued_input_is_visible_through_wait_and_list_agents() {
    if !isolated_parked_test("queued_input_is_visible_through_wait_and_list_agents") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mailbox_event = |request_id: &str, created_at_ms| mj_core::mailbox::MailboxEvent {
        key: format!("subagent-message-{request_id}"),
        source: "parent".into(),
        wake: true,
        created_at_ms,
        body: mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: format!("message {request_id}"),
        },
    };
    for (request_id, accepted) in [("pending-message", false), ("delivered-message", true)] {
        let event = mailbox_event(request_id, if accepted { 2 } else { 1 });
        let key = event.key.clone();
        mj_controller::database::enqueue_mailbox_event(
            &key,
            "child-1",
            &serde_json::to_string(&event).unwrap(),
            true,
            true,
        )
        .unwrap();
        if accepted {
            record_mailbox_receipt(&key, "mailbox-delivered", 12).unwrap();
        }
    }
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    conversation.last_turn_outcome = Some(finished_turn("old-turn"));
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    mj_controller::database::record_subagent_handback(
        "child-1",
        &mj_core::subagent::SubagentHandback {
            command_id: "old-turn".into(),
            message: "old result".into(),
            recorded_at_ms: 1,
        },
    )
    .unwrap();
    let mut wake = finished_turn("mailbox-wake-12345678");
    wake.completed_ordinal = 13;
    wake.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
    };
    let conn = rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
    conn.execute(
        "INSERT INTO session_turn_usage VALUES ('child-1',?1,?2,?3,?4)",
        rusqlite::params![
            wake.command_id,
            wake.completed_ordinal,
            wake.turn_start_position,
            serde_json::json!({"raw_outcome":wake}).to_string()
        ],
    )
    .unwrap();
    for key in [
        "subagent-message-A",
        "subagent-message-B",
        "subagent-message-C",
    ] {
        conn.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms) VALUES ('child-1',?1,1,'wake','mailbox-wake-12345678',1)",[key]).unwrap();
    }
    for index in 0..4 {
        conn.execute(
            "INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,explicitly_acknowledged,updated_at_ms) VALUES ('child-1',?1,1,'tool_hook',1,1)",
            [format!("subagent-message-projected-ack-{index}")],
        ).unwrap();
    }
    let projected =
        mj_controller::database::load_projected_mailbox_deliveries(&conn, "child-1").unwrap();
    assert!(projected.iter().any(|delivery| delivery.event_key
        == "subagent-message-projected-ack-3"
        && delivery.status == mj_core::storage::ProjectedMailboxStatus::Acknowledged));
    drop(conn);
    for failed in [false, true] {
        let mut parent = ready_view("model");
        let snapshot = parent.snapshot.as_mut().unwrap();
        for status in ["delivered", "sent", "accepted", "unknown", "failed"] {
            snapshot.subagent_completions.push(mj_core::subagent::SubagentCompletion::from(&mj_core::subagent::SubagentToolResult {
                request_id: format!("fixture-{status}"), completed_at_ms: 3, is_error: status == "failed",
                message: serde_json::json!({"child_session_id":"child-1", "created_at_ms":3, "status":status, "via":"turn"}).to_string(),
            }));
        }
        if failed {
            snapshot.subagent_completions.push(mj_core::subagent::SubagentCompletion::from(&mj_core::subagent::SubagentToolResult {
                request_id: "follow-up".into(), completed_at_ms: 2, is_error: true,
                message: serde_json::json!({"child_session_id":"child-1","created_at_ms":1,"status":"failed","error":"restart refused"}).to_string(),
            }));
        } else {
            snapshot
                .subagent_requests
                .push(mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: "follow-up".into(),
                    created_at_ms: 1,
                    action: mj_core::subagent::SubagentToolAction::SendInput {
                        child_session_id: "child-1".into(),
                        message: "new work".into(),
                    },
                });
        }
        for request_id in ["pending-message", "delivered-message"] {
            snapshot
                .subagent_requests
                .push(mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: request_id.into(),
                    created_at_ms: 1,
                    action: mj_core::subagent::SubagentToolAction::SendMessage {
                        child_session_id: "child-1".into(),
                        message: format!("message {request_id}"),
                    },
                });
        }
        let backend = Arc::new(ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "parent-1".into(),
                accepted_ordinal: 1,
                submitted: mpsc::unbounded_channel().0,
                view: Some(parent),
            })),
            running_states(),
            ParkingExports::new(SessionState::Parked, None),
        ));
        {
            let action = mj_core::subagent::SubagentToolAction::ListAgents;
            let answer = backend
                .execute_subagent_tool(
                    "parent-1".into(),
                    mj_core::subagent::SubagentToolRequest {
                        originating_command_id: None,
                        request_id: "observe".into(),
                        created_at_ms: 0,
                        action,
                    },
                )
                .await;
            assert!(!answer.is_error, "{}", answer.message);
            let value: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
            let child = &value["agents"][0];
            // A pending waking input supersedes an older failed input and
            // keeps the parked child active for the queued delivery.
            assert_eq!(child["state"], "running");
            if failed {
                let failure = child["message_deliveries"]
                    .as_array()
                    .unwrap()
                    .iter()
                    .find(|v| v["request_id"] == "follow-up")
                    .unwrap();
                assert_eq!(failure["error"], "restart refused");
                assert_eq!(failure["via"], "turn");
                assert_eq!(
                    child["pending_messages"],
                    serde_json::json!(["pending-message"])
                );
            } else {
                assert_eq!(
                    child["pending_messages"],
                    serde_json::json!(["follow-up", "pending-message"])
                );
            }
            let deliveries = child["message_deliveries"].as_array().unwrap();
            assert_eq!(child["omitted_delivered_count"], 2);
            for index in 0..4 {
                assert_eq!(
                    deliveries
                        .iter()
                        .any(|v| v["request_id"] == format!("projected-ack-{index}")),
                    index >= 2
                );
            }
            assert!(
                deliveries
                    .iter()
                    .any(|v| v["request_id"] == "fixture-delivered")
            );
            for status in ["sent", "accepted", "unknown", "failed"] {
                assert!(
                    deliveries
                        .iter()
                        .any(|v| v["request_id"] == format!("fixture-{status}")
                            && v["status"] == status),
                    "{value}"
                );
            }
            let historic = deliveries
                .iter()
                .find(|v| v["request_id"] == "delivered-message")
                .unwrap();
            assert_eq!(
                historic,
                &serde_json::json!({
                    "request_id":"delivered-message", "event_key":"subagent-message-delivered-message",
                    "created_at_ms":2, "status":"unknown", "via":"mailbox", "accepted_ordinal":12
                })
            );
            assert_eq!(
                deliveries
                    .iter()
                    .find(|v| v["request_id"] == "pending-message")
                    .unwrap()["status"],
                "queued"
            );
            let unanswered = deliveries
                .iter()
                .filter(|v| v["status"] == "unanswered")
                .map(|v| v["event_key"].as_str().unwrap())
                .collect::<Vec<_>>();
            assert_eq!(
                unanswered,
                [
                    "subagent-message-A",
                    "subagent-message-B",
                    "subagent-message-C"
                ]
            );

            assert_eq!(child["pending_inputs"], child["pending_messages"]);
            assert_eq!(child["input_deliveries"], child["message_deliveries"]);
        }
    }
}

#[tokio::test]
async fn legacy_child_interrupt_is_rejected_without_cancelling_a_turn() {
    if !isolated_parked_test("legacy_child_interrupt_is_rejected_without_cancelling_a_turn") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut view = ready_view("model");
    view.snapshot.as_mut().unwrap().materialized.active_turn =
        Some(mj_core::state::MaterializedTurn {
            command_id: "original-turn".into(),
            accepted_ordinal: Some(1),
            turn_start_position: 2,
            started_at_ms: 1,
            steered_into: None,
        });
    let (submitted, mut delivered) = mpsc::unbounded_channel();
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 3,
            submitted,
            view: Some(view),
        })),
        running_states(),
        ParkingExports::new(SessionState::Running, None),
    ));
    let answer = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "legacy-interrupt".into(),
                created_at_ms: 1,
                action: mj_core::subagent::SubagentToolAction::LegacyInterruptAgent {
                    child_session_id: "child-1".into(),
                },
            },
        )
        .await;
    assert!(answer.is_error);
    assert!(answer.message.contains("use send_message"));
    assert!(delivered.try_recv().is_err());
}

#[tokio::test]
async fn recovered_legacy_interrupt_is_rejected_and_cached_without_cancelling_a_turn() {
    if !isolated_parked_test(
        "recovered_legacy_interrupt_is_rejected_and_cached_without_cancelling_a_turn",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: "restart-legacy-interrupt".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::LegacyInterruptAgent {
            child_session_id: "child-1".into(),
        },
    };
    mj_controller::database::prepare_delegation(
        "parent-1".into(),
        mj_controller::database::PreparedDelegation {
            request: request.clone(),
            turn_target: Some("original-turn".into()),
            spawn: None,
        },
    )
    .unwrap();
    mj_controller::database::delegation_delivering("parent-1".into(), request.request_id.clone())
        .unwrap();
    let mut view = ready_view("model");
    view.snapshot.as_mut().unwrap().materialized.active_turn =
        Some(mj_core::state::MaterializedTurn {
            command_id: "newer-turn".into(),
            accepted_ordinal: Some(10),
            turn_start_position: 11,
            started_at_ms: 10,
            steered_into: None,
        });
    let (submitted, mut delivered) = mpsc::unbounded_channel();
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 12,
            submitted,
            view: Some(view),
        })),
        running_states(),
        ParkingExports::new(SessionState::Running, None),
    ));
    let result = backend
        .execute_subagent_tool_durable("parent-1".into(), request.clone())
        .await
        .unwrap();
    assert!(result.result.is_error);
    assert!(result.result.message.contains("use send_message"));
    assert!(delivered.try_recv().is_err());
    let cached = backend
        .execute_subagent_tool_durable("parent-1".into(), request)
        .await
        .unwrap();
    assert_eq!(cached.result.message, result.result.message);
    assert!(delivered.try_recv().is_err());
}

#[tokio::test]
async fn delayed_handback_uses_worker_origin_instead_of_current_turn() {
    if !isolated_parked_test("delayed_handback_uses_worker_origin_instead_of_current_turn") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut view = ready_view("model");
    view.snapshot.as_mut().unwrap().materialized.active_turn =
        Some(mj_core::state::MaterializedTurn {
            command_id: "newer-turn".into(),
            accepted_ordinal: Some(10),
            turn_start_position: 11,
            started_at_ms: 10,
            steered_into: None,
        });
    let (submitted, _) = mpsc::unbounded_channel();
    let exports = ParkingExports::new(SessionState::Running, None);
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 12,
            submitted,
            view: Some(view),
        })),
        running_states(),
        exports.clone(),
    ));
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: Some("original-turn".into()),
        request_id: "delayed-report".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::Handback {
            message: "original report".into(),
        },
    };
    // While the review host restores reviews, a queued handback stays
    // unanswered and is retried; it is not refused for good.
    exports
        .review_unknown
        .store(true, std::sync::atomic::Ordering::SeqCst);
    assert!(
        backend
            .execute_subagent_tool_durable("child-1".into(), request.clone())
            .await
            .is_err()
    );
    assert!(
        mj_controller::database::load_delegation("child-1", "delayed-report")
            .unwrap()
            .is_some_and(|(_, result)| result.is_none()),
        "the deferred handback stays unanswered"
    );
    exports
        .review_unknown
        .store(false, std::sync::atomic::Ordering::SeqCst);
    let result = backend
        .execute_subagent_tool_durable("child-1".into(), request)
        .await
        .unwrap();
    assert!(!result.result.is_error, "{}", result.result.message);
    let report = mj_controller::database::load_subagent_report("child-1").unwrap();
    assert_eq!(report.handback.unwrap().command_id, "original-turn");
}

#[tokio::test]
async fn harness_handback_uses_worker_turn_identity() {
    if !isolated_parked_test("harness_handback_uses_worker_turn_identity") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut view = ready_view("model");
    view.snapshot.as_mut().unwrap().materialized.active_turn =
        Some(mj_core::state::MaterializedTurn {
            command_id: "newer-turn".into(),
            accepted_ordinal: Some(10),
            turn_start_position: 11,
            started_at_ms: 10,
            steered_into: None,
        });
    let (submitted, _) = mpsc::unbounded_channel();
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 12,
            submitted,
            view: Some(view),
        })),
        running_states(),
        ParkingExports::new(SessionState::Running, None),
    ));
    let request = mj_core::subagent::SubagentToolRequest {
        originating_command_id: Some("harness-turn-7".into()),
        request_id: "delayed-report".into(),
        created_at_ms: 1,
        action: mj_core::subagent::SubagentToolAction::Handback {
            message: "original report".into(),
        },
    };
    let result = backend
        .execute_subagent_tool_durable("child-1".into(), request)
        .await
        .unwrap();
    assert!(!result.result.is_error, "{}", result.result.message);
    let report = mj_controller::database::load_subagent_report("child-1").unwrap();
    assert_eq!(report.handback.unwrap().command_id, "harness-turn-7");
    let mut session = mj_core::state::MaterializedSession::empty("child-1");
    session.applied_event_ordinal = 9;
    session.applied_event_digest = format!("{:064x}", 9);
    let mut outcome = finished_turn("harness-turn-7");
    outcome.accepted_ordinal = None;
    outcome.turn_start_position = Some(7);
    outcome.completed_ordinal = 9;
    session.last_turn_outcome = Some(outcome);
    mj_controller::database::save_materialized_session(&session).unwrap();
    let progress =
        load_child_progress("child-1", &mj_core::subagent::Liveness::Known(None)).unwrap();
    assert!(matches!(progress.report, ReportState::Delivered(_)));
    assert_eq!(progress.finished_span, Some((7, 9)));
}

/// The prompts that reached the child's relay, by text.
fn delivered_prompts(
    delivered: &mut mpsc::UnboundedReceiver<(String, RelayCommand)>,
) -> Vec<String> {
    std::iter::from_fn(|| delivered.try_recv().ok())
        .filter_map(|(_, command)| match command {
            RelayCommand::Prompt { prompt } => Some(
                prompt
                    .iter()
                    .filter_map(|block| match block {
                        ContentBlock::Text(text) => Some(text.text.clone()),
                        _ => None,
                    })
                    .collect::<String>(),
            ),
            _ => None,
        })
        .collect()
}

const PARKED_TEST_CHILD: &str = "MJ_PARKED_SUBAGENT_TEST_CHILD";

fn isolated_parked_test(test: &str) -> bool {
    isolated_subagent_test(test, PARKED_TEST_CHILD, "queued-subagent-input")
}

fn isolated_spawn_test(test: &str) -> bool {
    isolated_subagent_test(
        test,
        "MJ_SPAWN_SUBAGENT_TEST_CHILD",
        "spawn-subagent-selection",
    )
}

/// Run the named test alone, with a store of its own. Returns whether this
/// process is that run.
fn isolated_subagent_test(test: &str, marker: &str, instance: &str) -> bool {
    if std::env::var_os(marker).is_some() {
        return true;
    }
    let directory = tempfile::tempdir().unwrap();
    mj_controller::controller::test_support::IsolatedTest::new(
        mj_controller::controller::test_support::test_name(module_path!(), test),
    )
    .env(marker, "1")
    .env("MJ_INSTANCE", instance)
    .isolated_store(directory.path())
    .run();
    false
}

/// A sub-agent that asked for review and then handed back and parked still
/// receives the verdict: the review host enqueues it to start the child's
/// worker again, and it is enqueued that way for no top-level session.
#[tokio::test]
async fn a_review_verdict_for_a_parked_sub_agent_starts_it_and_reaches_its_relay() {
    if !isolated_parked_test(
        "a_review_verdict_for_a_parked_sub_agent_starts_it_and_reaches_its_relay",
    ) {
        return;
    }
    use crate::review_host::ReviewEnvironment;
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    store_parent_and_child_with_handback("child-no-handback", false);
    let verdict = |key: &str| mj_core::mailbox::MailboxEvent {
        key: key.into(),
        source: "review".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::ReviewVerdict {
            review_id: "review-1".into(),
            repository: "/workspace/app".into(),
            base_commit: "aaaaaaa".into(),
            head_commit: "bbbbbbb".into(),
            tree: "ccccccc".into(),
            verdict: mj_core::review::verdict::ReviewVerdict::Findings {
                synthesis: "a finding".into(),
                evidence: mj_core::review::verdict::ReviewPassEvidence {
                    chain_round: Some(3),
                    checkin: Some(mj_core::review::verdict::ReviewCheckinTarget::User),
                    ..Default::default()
                },
            },
        },
    };
    let environment = crate::review_host::ControllerEnvironment::default();
    environment
        .enqueue_verdict("parent-1", &verdict("push-review:parent"))
        .unwrap();
    environment
        .enqueue_verdict("child-1", &verdict("push-review:child"))
        .unwrap();
    environment
        .enqueue_verdict("child-no-handback", &verdict("push-review:no-handback"))
        .unwrap();
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    for (target, expected) in [
        (
            "parent-1",
            mj_core::review::verdict::ReviewCheckinTarget::User,
        ),
        (
            "child-1",
            mj_core::review::verdict::ReviewCheckinTarget::Parent,
        ),
        (
            "child-no-handback",
            mj_core::review::verdict::ReviewCheckinTarget::User,
        ),
    ] {
        let row = pending
            .iter()
            .find(|row| row.target_session_id == target)
            .unwrap();
        let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&row.event_json).unwrap();
        let mj_core::mailbox::MailboxEventBody::ReviewVerdict {
            verdict: mj_core::review::verdict::ReviewVerdict::Findings { evidence, .. },
            ..
        } = event.body
        else {
            panic!("expected findings")
        };
        assert_eq!(evidence.checkin, Some(expected));
    }
    let unpark_of = |target: &str| {
        pending
            .iter()
            .find(|row| row.target_session_id == target)
            .unwrap()
            .unpark
    };
    assert!(!unpark_of("parent-1"));
    assert!(unpark_of("child-1"));

    let exports = ParkingExports::with_modern_worker(SessionState::Parked, None, true);
    let mut remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
    remote
        .targets
        .send_replace(vec![mj_controller::session_manager::RelaySessionTarget {
            session_id: "child-1".into(),
            spec: mj_controller::targets::CommandSpec::new("true", Vec::<String>::new()),
            worker_recovery: None,
            project_memory: None,
        }]);
    let mut view = ready_view("model");
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.session_id = "child-1".into();
    snapshot.operational.session_id = "child-1".into();
    remote
        .publisher
        .publish("child-1".into(), view)
        .await
        .unwrap();
    remote
        .control
        .wait_for_session("child-1", Duration::from_secs(5))
        .await
        .unwrap();
    let row = pending
        .iter()
        .find(|row| row.target_session_id == "child-1")
        .unwrap()
        .clone();
    let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&row.event_json).unwrap();
    let state: Arc<dyn ExportRuntime> = exports.clone();
    let sessions = remote.control.clone();
    let delivery = mj_core::runtime::spawn(async move {
        crate::daemon::mailbox_delivery::deliver_mailbox_event(
            state,
            &sessions,
            &row.target_session_id,
            event,
            row.unpark,
        )
        .await
    });
    let command = tokio::time::timeout(Duration::from_secs(2), remote.requests.recv())
        .await
        .unwrap()
        .unwrap();
    let mj_controller::session_manager::RemoteSessionRequest::Submit { command, reply, .. } =
        command
    else {
        panic!("the verdict must be submitted to the child relay")
    };
    assert_eq!(exports.unparks(), 1, "the parked child starts first");
    let RelayCommand::DeliverMailboxEvent { event } = command else {
        panic!("the verdict arrives as a mailbox event")
    };
    assert_eq!(event.key, "push-review:child");
    let mj_core::mailbox::MailboxEventBody::PlainText { text } = event.body else {
        panic!("expected rendered verdict")
    };
    assert!(text.contains("call `handback`"));
    reply.send(Ok(3)).unwrap();
    assert_eq!(
        delivery.await.unwrap().unwrap(),
        mj_controller::mailbox_outbox::MailboxEventDelivery::Accepted(3)
    );
}

/// #1161: a child that handed back is parked, and the parent's next
/// `send_input` has to start it again before the prompt can run. A prompt
/// that a finishing park turned away is known not to have been delivered, so
/// it is sent again once; one that may have landed is never sent twice.
#[tokio::test]
async fn send_input_starts_a_parked_child_again_and_resends_only_a_prompt_a_park_turned_away() {
    if !isolated_parked_test(
        "send_input_starts_a_parked_child_again_and_resends_only_a_prompt_a_park_turned_away",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");

    // A parked child is started again, then given the prompt.
    let exports = ParkingExports::new(SessionState::Parked, None);
    let (backend, mut delivered) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let answer = send_input(&backend, "check the tests too").await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(
        serde_json::from_str::<serde_json::Value>(&answer.message).unwrap()["turn_id"],
        9
    );
    assert_eq!(exports.unparks(), 1);
    assert_eq!(exports.child_state(), SessionState::Running);
    assert_eq!(delivered_prompts(&mut delivered), ["check the tests too"]);

    // A park finishes as the prompt arrives and turns it away: the child is
    // started again and the prompt delivered exactly once.
    let exports = ParkingExports::new(SessionState::Running, None);
    let parking = exports.clone();
    let (backend, mut delivered) = parking_backend(
        exports.clone(),
        &[false],
        Arc::new(move || parking.set_child_state(SessionState::Parked)),
    );
    let answer = send_input(&backend, "and the docs").await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(exports.unparks(), 1, "the child was started again once");
    assert_eq!(exports.child_state(), SessionState::Running);
    assert_eq!(delivered_prompts(&mut delivered), ["and the docs"]);

    // A prompt that may have been delivered is reported, not sent again.
    let exports = ParkingExports::new(SessionState::Running, None);
    let parking = exports.clone();
    let (backend, mut delivered) = parking_backend(
        exports.clone(),
        &[true],
        Arc::new(move || parking.set_child_state(SessionState::Parked)),
    );
    let answer = send_input(&backend, "once only").await;
    assert!(answer.is_error, "{}", answer.message);
    assert_eq!(exports.unparks(), 0);
    assert!(delivered_prompts(&mut delivered).is_empty());
}

/// #1186: right after a handback the daemon parks the child, and the park
/// holds the child's actor. A `send_input` arriving then used to fail with
/// "session is reserved for a lifecycle operation", because a delivery
/// receipt lookup was refused while the park held the actor and was not
/// retried. The input must instead wait out the park and arrive exactly once.
// Hard-won: 7029361e: send_input failed during a park because its receipt lookup was not retried.
#[tokio::test]
async fn send_input_waits_out_a_park_that_holds_the_child() {
    if !isolated_parked_test("send_input_waits_out_a_park_that_holds_the_child") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(SessionState::Running, None);
    let (backend, mut delivered) = reserved_parking_backend(exports.clone(), 3);
    let answer = send_input(&backend, "one more thing").await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(delivered_prompts(&mut delivered), ["one more thing"]);
}

#[tokio::test]
async fn queued_input_keeps_its_command_when_wake_admission_loses_to_handoff() {
    if !isolated_parked_test("queued_input_keeps_its_command_when_wake_admission_loses_to_handoff")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(SessionState::Parked, None);
    exports
        .defer_unpark
        .store(true, std::sync::atomic::Ordering::SeqCst);
    let (backend, mut delivered) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let answer = send_input(&backend, "continue after handoff").await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(exports.unparks(), 2);
    let (command_id, command) = delivered.try_recv().unwrap();
    assert_eq!(command_id, "subagent-input-request");
    let RelayCommand::Prompt { prompt } = command else {
        panic!("expected queued input")
    };
    assert_eq!(prompt, [ContentBlock::from("continue after handoff")]);
    assert!(delivered.try_recv().is_err(), "input must arrive once");
}

/// Like `parking_backend`, with the child's session disconnected for
/// `unready_for` of tokio time, as a restarted worker's is while it loads.
fn slow_starting_backend(
    exports: Arc<ParkingExports>,
    unready_for: Duration,
) -> (
    Arc<ApiBackend>,
    mpsc::UnboundedReceiver<(String, RelayCommand)>,
) {
    let (submitted, delivered) = mpsc::unbounded_channel();
    let mut view = ready_view("model");
    view.snapshot
        .as_mut()
        .unwrap()
        .operational
        .relay_protocol_version = Some(exports.protocol);
    let session = ScriptedSession {
        inner: FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 9,
            submitted,
            view: Some(view),
        },
        failures: Arc::default(),
        on_failure: Arc::new(|| {}),
        reserved_syncs: Arc::default(),
        connected_after: Some(tokio::time::Instant::now() + unready_for),
    };
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(ScriptedControl(session)),
        running_states(),
        exports,
    ));
    (backend, delivered)
}

fn send_message_request(
    request_id: &str,
    created_at_ms: i64,
    message: &str,
) -> mj_core::subagent::SubagentToolRequest {
    mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms,
        action: mj_core::subagent::SubagentToolAction::SendMessage {
            child_session_id: "child-1".into(),
            message: message.into(),
        },
    }
}

// Hard-won: #1395: a wake slower than the 60 s attach window was reported as a failed delivery.
#[tokio::test(start_paused = true)]
async fn a_wake_that_is_ready_after_the_attach_window_delivers_the_message_once() {
    if !isolated_parked_test(
        "a_wake_that_is_ready_after_the_attach_window_delivers_the_message_once",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(SessionState::Parked, None);
    let (backend, mut delivered) = slow_starting_backend(exports.clone(), Duration::from_secs(61));
    let answer = backend
        .execute_subagent_tool(
            "parent-1".into(),
            send_message_request("slow-wake", mj_core::clock::epoch_millis(), "carry on"),
        )
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(exports.unparks(), 1, "the accepted wake is not repeated");
    assert_eq!(exports.child_state(), SessionState::Running);
    assert_eq!(delivered_prompts(&mut delivered), ["carry on"]);
}

// Hard-won: #1445: the 30-minute window ran from the request's creation, so a request that sat in the queue while the daemon was away expired on pickup.
#[tokio::test(start_paused = true)]
async fn a_request_that_waited_in_the_queue_gets_its_full_window_from_pickup() {
    if !isolated_parked_test("a_request_that_waited_in_the_queue_gets_its_full_window_from_pickup")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let two_hours_ms = 2 * 60 * 60 * 1000;
    let exports = ParkingExports::new(SessionState::Running, None);
    // Ready at once.
    let (backend, mut delivered) = parking_backend(exports.clone(), &[], Arc::new(|| {}));
    let created = mj_core::clock::epoch_millis() - two_hours_ms;
    let answer = backend
        .execute_subagent_tool(
            "parent-1".into(),
            send_message_request("old-ready", created, "first"),
        )
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(delivered_prompts(&mut delivered), ["first"]);
    // Ready only after ten minutes of waiting, well inside a window that
    // starts at pickup and long after one that starts at creation.
    let (backend, mut delivered) = slow_starting_backend(exports, Duration::from_secs(10 * 60));
    let answer = backend
        .execute_subagent_tool(
            "parent-1".into(),
            send_message_request("old-slow", created, "second"),
        )
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(delivered_prompts(&mut delivered), ["second"]);
}

// Hard-won: #1381: an expired delivery to a busy child rewrote the child's state to failed.
#[tokio::test(start_paused = true)]
async fn an_expired_delivery_leaves_a_busy_child_running_and_is_reported_beside_its_real_state() {
    if !isolated_parked_test(
        "an_expired_delivery_leaves_a_busy_child_running_and_is_reported_beside_its_real_state",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    conversation.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    let exports = ParkingExports::new(SessionState::Running, None);
    // The child stays busy for three hours: far past the window.
    let (busy, mut delivered) =
        slow_starting_backend(exports.clone(), Duration::from_secs(3 * 60 * 60));
    let started = tokio::time::Instant::now();
    let expired = busy
        .execute_subagent_tool(
            "parent-1".into(),
            send_message_request("follow-up", mj_core::clock::epoch_millis(), "also run X"),
        )
        .await;
    assert!(expired.is_error, "{}", expired.message);
    assert!(
        expired.message.contains("within 30 minutes"),
        "{}",
        expired.message
    );
    assert!(started.elapsed() >= Duration::from_secs(30 * 60));
    assert!(delivered_prompts(&mut delivered).is_empty());

    // The parent's view of its children carries that failed delivery.
    let mut parent = ready_view("model");
    parent
        .snapshot
        .as_mut()
        .unwrap()
        .subagent_completions
        .push(mj_core::subagent::SubagentCompletion::from(&expired));
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "parent-1".into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: Some(parent),
        })),
        running_states(),
        exports.clone(),
    ));
    let listing = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "observe".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        )
        .await;
    assert!(!listing.is_error, "{}", listing.message);
    let listing: serde_json::Value = serde_json::from_str(&listing.message).unwrap();
    let child = &listing["agents"][0];
    assert_eq!(child["state"], "running", "{child}");
    assert_eq!(child["message_deliveries"][0]["status"], "failed");

    // The report says so once, with the child's own state.
    for _ in 0..2 {
        backend.reconcile_parent_reports("parent-1").await.unwrap();
    }
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 1, "one report per failed delivery");
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[0].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body else {
        panic!("wrong event: {event:?}");
    };
    assert_eq!((report.state.as_str(), report.finished), ("running", false));
    let rendered = mj_core::mailbox::render_mailbox_event(&event);
    assert!(rendered.contains("State: running"), "{rendered}");
    assert!(
        rendered.contains(
            "Message follow-up failed: child was not ready for queued message within 30 minutes"
        ),
        "{rendered}"
    );

    // The child's record ending is news, and reaches the parent although the
    // failed delivery is still the newest one.
    exports.set_child_state(SessionState::Error);
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 2, "the child's error was not reported");
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[1].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body else {
        panic!("wrong event: {event:?}");
    };
    assert_eq!(report.state, "error");

    // A cleanly stopped child is never news, so reconciling skips its record
    // and still says why when asked about it.
    exports.set_child_state(SessionState::Stopped);
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    assert_eq!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .len(),
        2
    );
    assert!(matches!(
        backend
            .reconcile_child_report("parent-1", "child-1", 1)
            .await
            .unwrap(),
        ChildReport::NotNews("the child is stopping or stopped")
    ));
    exports.set_child_state(SessionState::Running);

    // The child can still be given a message, and gets it.
    assert!(exports.child_state().can_receive_child_work());
    let (ready, mut delivered) = parking_backend(exports, &[], Arc::new(|| {}));
    let answer = ready
        .execute_subagent_tool(
            "parent-1".into(),
            send_message_request("retry", mj_core::clock::epoch_millis(), "also run X"),
        )
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    assert_eq!(delivered_prompts(&mut delivered), ["also run X"]);
}

/// A parent snapshot whose queue completed these message deliveries to
/// `child-1`: request id, creation and completion stamps, and the delivery.
fn parent_with_deliveries(
    deliveries: &[(&str, i64, i64, serde_json::Value)],
) -> ManagedSessionView {
    let mut parent = ready_view("model");
    let completions = &mut parent.snapshot.as_mut().unwrap().subagent_completions;
    for (request_id, created_at_ms, completed_at_ms, delivery) in deliveries {
        let mut message = delivery.clone();
        message["child_session_id"] = "child-1".into();
        message["created_at_ms"] = (*created_at_ms).into();
        completions.push(mj_core::subagent::SubagentCompletion::from(
            &mj_core::subagent::SubagentToolResult {
                request_id: (*request_id).into(),
                completed_at_ms: *completed_at_ms,
                is_error: message["status"] == "failed",
                message: message.to_string(),
            },
        ));
    }
    parent
}

// Hard-won: #1459: a failed message was never reported once a newer message to the same child had been delivered.
#[tokio::test]
async fn an_older_message_that_fails_after_a_newer_one_was_delivered_is_reported_once() {
    if !isolated_parked_test(
        "an_older_message_that_fails_after_a_newer_one_was_delivered_is_reported_once",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    // The child is busy with the newer message.
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    conversation.execution = MaterializedExecutionState::Running { started_at_ms: 1 };
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    let not_ready = "child was not ready for queued message within 30 minutes";
    // Both were queued. The newer one was delivered first; the older one
    // failed at its deadline afterwards.
    let parent = parent_with_deliveries(&[
        (
            "newer",
            2,
            3,
            serde_json::json!({"status":"submitted","turn_id":12}),
        ),
        (
            "older",
            1,
            4,
            serde_json::json!({"status":"failed","error":not_ready}),
        ),
    ]);
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "parent-1".into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: Some(parent),
        })),
        running_states(),
        ParkingExports::new(SessionState::Running, None),
    ));
    for _ in 0..2 {
        backend.reconcile_parent_reports("parent-1").await.unwrap();
    }
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 1, "one notice for the failed message, once");
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[0].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body else {
        panic!("wrong event: {event:?}");
    };
    assert_eq!((report.state.as_str(), report.finished), ("running", false));
    let rendered = mj_core::mailbox::render_mailbox_event(&event);
    assert!(
        rendered.contains(&format!("Message older failed: {not_ready}")),
        "{rendered}"
    );
}

// Hard-won: #1459: a reconcile that could not read the parent's queue told again a finish and failures reported before the upgrade.
#[tokio::test]
async fn told_finishes_and_failures_are_not_told_again_whatever_the_parent_queue_shows() {
    if !isolated_parked_test(
        "told_finishes_and_failures_are_not_told_again_whatever_the_parent_queue_shows",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let failed_turn = |ordinal: u64| {
        let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
        conversation.applied_event_ordinal = ordinal;
        conversation.applied_event_digest = format!("{ordinal:064x}");
        let mut turn = finished_turn("task");
        turn.completed_ordinal = ordinal;
        turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
            message: "ACP prompt returned no session updates".into(),
            reason: None,
        };
        conversation.last_turn_outcome = Some(turn);
        mj_controller::database::save_materialized_session(&conversation).unwrap();
    };
    failed_turn(9);
    let earlier = serde_json::json!({"status":"failed","error":"restart refused"});
    let newest = serde_json::json!({"status":"failed","error":"login refused"});
    let with_failures = || {
        parent_with_deliveries(&[
            ("earlier", 1, 2, earlier.clone()),
            ("newest", 3, 4, newest.clone()),
        ])
    };
    let exports = ParkingExports::new(SessionState::Parked, None);
    let backend = |view: Option<ManagedSessionView>| {
        Arc::new(ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "parent-1".into(),
                accepted_ordinal: 30,
                submitted: mpsc::unbounded_channel().0,
                view,
            })),
            running_states(),
            exports.clone(),
        ))
    };
    // What the earlier daemon stored when it told the parent of the failed
    // child and its newest failed delivery in one report, listing both
    // failures.
    let marker: mj_core::subagent::SubagentFinishIdentity =
        serde_json::from_value(serde_json::json!({
            "kind":"terminal", "state":"failed",
            "detail":"Message newest: login refused", "last_completed_ordinal":9
        }))
        .unwrap();
    let listed = |request_id: &str, delivery: &serde_json::Value| {
        let mut delivery = delivery.clone();
        delivery["request_id"] = request_id.into();
        delivery
    };
    let report: mj_core::mailbox::SubagentFinishedReport =
        serde_json::from_value(serde_json::json!({
            "child_session_id":"child-1", "task_name":"audit deps", "state":"failed",
            "finished":true, "output":null, "report_dir":null,
            "message_deliveries":[listed("earlier", &earlier), listed("newest", &newest)]
        }))
        .unwrap();
    mj_controller::database::enqueue_subagent_reports(
        "parent-1".into(),
        vec![(marker, report)],
        Vec::new(),
    )
    .unwrap();
    let told = || {
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .len()
    };

    // The parent's queue cannot be read yet, as after a restart. The finish is
    // still decided, from the marker's own report, and was told; no failure
    // is decided from a queue that was not read.
    let unknown = backend(None);
    unknown.reconcile_parent_reports("parent-1").await.unwrap();
    assert!(matches!(
        unknown
            .reconcile_child_report("parent-1", "child-1", 9)
            .await
            .unwrap(),
        ChildReport::Told
    ));
    assert_eq!(
        told(),
        1,
        "nothing is told again from a queue that was not read"
    );
    // Read, the queue shows the failures the report listed beside the finish
    // it told.
    backend(Some(with_failures()))
        .reconcile_parent_reports("parent-1")
        .await
        .unwrap();
    assert_eq!(told(), 1, "the finish and both failures were told");
    // A later finish is reported while the queue shows no failures, so its
    // report lists none. When the failures show again, the earlier report
    // still says they were told.
    failed_turn(10);
    backend(Some(ready_view("model")))
        .reconcile_parent_reports("parent-1")
        .await
        .unwrap();
    assert_eq!(told(), 2, "the later finish is news");
    backend(Some(with_failures()))
        .reconcile_parent_reports("parent-1")
        .await
        .unwrap();
    assert_eq!(told(), 2, "the failures were told by the earlier report");
}

// Hard-won: #1378: a failed turn of a child that can still be prompted was indistinguishable from an unrecoverable child.
#[tokio::test]
async fn a_failed_turn_says_the_child_is_still_usable_but_an_errored_child_does_not() {
    if !isolated_parked_test(
        "a_failed_turn_says_the_child_is_still_usable_but_an_errored_child_does_not",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    let mut turn = finished_turn("task");
    turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
        message: "ACP prompt returned no session updates".into(),
        reason: None,
    };
    conversation.last_turn_outcome = Some(turn);
    mj_controller::database::save_materialized_session(&conversation).unwrap();

    let (backend, exports) = report_backend(active_parent_view("working"));
    let list = || async {
        let listing = backend
            .execute_subagent_tool(
                "parent-1".into(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: "observe".into(),
                    created_at_ms: 0,
                    action: mj_core::subagent::SubagentToolAction::ListAgents,
                },
            )
            .await;
        assert!(!listing.is_error, "{}", listing.message);
        serde_json::from_str::<serde_json::Value>(&listing.message).unwrap()["agents"][0].clone()
    };
    // Parked after the failed turn: send_message wakes it.
    let child = list().await;
    assert_eq!(child["state"], "failed", "{child}");
    assert_eq!(child["promptable"], true, "{child}");

    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 1);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[0].event_json).unwrap();
    assert!(
        mj_core::mailbox::render_mailbox_event(&event)
            .contains("Still usable: send_message resumes this child."),
    );

    // A child whose record is in error cannot be prompted, so it is not told so.
    exports.set_child_state(SessionState::Error);
    let child = list().await;
    assert_eq!(child["state"], "error", "{child}");
    assert!(child.get("promptable").is_none(), "{child}");
}

/// A turn the harness started on its own ends a child like a prompted turn
/// does: its reminder names the processes the worker found at that turn's end.
#[tokio::test]
async fn a_reminder_after_an_autonomous_turn_names_the_running_processes() {
    if std::env::var_os(HANDBACK_TEST_CHILD).is_none() {
        let directory = tempfile::tempdir().unwrap();
        mj_controller::controller::test_support::IsolatedTest::new(
            mj_controller::controller::test_support::test_name(
                module_path!(),
                "a_reminder_after_an_autonomous_turn_names_the_running_processes",
            ),
        )
        .env(HANDBACK_TEST_CHILD, "1")
        .isolated_store(directory.path())
        .run();
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let (submitted_tx, mut submitted) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child-1".into(),
            accepted_ordinal: 1,
            submitted: submitted_tx,
            view: Some(ready_view("model")),
        })),
        running_states(),
        Arc::new(NoExports),
    );
    let mut turn = finished_turn(&mj_core::continuation::harness_turn_id(3));
    turn.work_facts = Some(observed_work());
    backend
        .remind_subagent_to_hand_back(
            "child-1",
            true,
            &turn,
            &mj_core::subagent::Liveness::Known(None),
            &[],
            None,
        )
        .await
        .unwrap();
    let (_, command) = submitted.recv().await.unwrap();
    let RelayCommand::HandbackReminder { running, .. } = command else {
        panic!("expected a handback reminder: {command:?}");
    };
    assert_eq!(running.len(), 1, "{running:?}");
    assert!(running[0].contains("sleep 600"), "{running:?}");
}

fn observed_work() -> mj_core::work_facts::WorkFacts {
    use mj_core::work_facts::*;
    WorkFacts {
        observed_at_ms: u64::try_from(mj_core::clock::epoch_millis()).unwrap() - 5_000,
        processes: Observed::Known(ProcessFacts {
            unattributed: 0,
            running: 1,
            shown: vec![RunningProcess {
                pid: 41301,
                elapsed_secs: 250,
                command: "sleep 600".into(),
                detached: true,
            }],
            omitted: 0,
            identities: vec![ProcessIdentity {
                pid: 41301,
                start: "boot:1".into(),
            }],
        }),
        worktree: Observed::Known(WorktreeFacts {
            directory: "/work/task".into(),
            head: Some(HeadCommit::new("1a2b3c4d5e6f")),
            branch: Some("task".into()),
            changed: 1,
            modified: 0,
            untracked: 1,
            shown: vec![ChangedPath {
                status: "?".into(),
                path: "notes.txt".into(),
            }],
            omitted: 0,
        }),
    }
}

async fn finish_report_and_listing(
    facts: Option<mj_core::work_facts::WorkFacts>,
) -> (
    Option<mj_core::mailbox::SubagentFinishedReport>,
    serde_json::Value,
    Arc<ApiBackend>,
) {
    finish_report_and_listing_of(facts, false).await
}

/// A finished child whose last outcome carries `facts` (or none, as from an
/// older worker), reconciled, and what `list_agents` then says of it. The
/// outcome is a completed prompt when `completed`, and a rejected one (a turn
/// that never completed) otherwise.
async fn finish_report_and_listing_of(
    facts: Option<mj_core::work_facts::WorkFacts>,
    completed: bool,
) -> (
    Option<mj_core::mailbox::SubagentFinishedReport>,
    serde_json::Value,
    Arc<ApiBackend>,
) {
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    let mut turn = finished_turn("task");
    if !completed {
        turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
            message: "ACP prompt returned no session updates".into(),
            reason: None,
        };
    }
    turn.work_facts = facts;
    conversation.last_turn_outcome = Some(turn);
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    if completed {
        // A completed prompt is a finish once the child has handed back.
        assert!(
            mj_controller::database::record_subagent_handback(
                "child-1",
                &mj_core::subagent::SubagentHandback {
                    command_id: "task".into(),
                    message: "done".into(),
                    recorded_at_ms: 1,
                },
            )
            .unwrap()
        );
    }
    let (backend, _exports) = report_backend(active_parent_view("working"));
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    let report = events.first().map(|event| {
        let event: mj_core::mailbox::MailboxEvent =
            serde_json::from_str(&event.event_json).unwrap();
        let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body else {
            panic!("wrong event");
        };
        *report
    });
    let listing = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "observe".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        )
        .await;
    assert!(!listing.is_error, "{}", listing.message);
    let listing: serde_json::Value = serde_json::from_str(&listing.message).unwrap();
    (report, listing["agents"][0].clone(), backend)
}

/// The finish report carries what the child's worker saw, the same lines
/// appear under `list_agents`, and both come from the one recorded value.
#[tokio::test]
async fn a_finish_report_carries_what_the_worker_observed_and_list_agents_repeats_it() {
    if !isolated_parked_test(
        "a_finish_report_carries_what_the_worker_observed_and_list_agents_repeats_it",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let observed = observed_work();
    let (report, child, _backend) = finish_report_and_listing(Some(observed.clone())).await;
    assert_eq!(report.unwrap().facts.as_ref(), Some(&observed));
    let lines = observed.render_lines();
    let listed: Vec<String> =
        serde_json::from_value(child["facts"]["finish"]["lines"].clone()).unwrap();
    assert_eq!(listed, lines);
    assert!(
        child["facts"]["finish"]["observed_secs_ago"]
            .as_u64()
            .unwrap()
            >= 5,
        "{child}"
    );
}

/// An outcome without facts says so, and why: a completed prompt without them
/// is from a worker that predates the capture, and an ending that was not a
/// completed prompt took no observation. The report is not held for them.
#[tokio::test]
async fn an_outcome_without_facts_is_reported_as_unavailable_with_the_reason() {
    if !isolated_parked_test("an_outcome_without_facts_is_reported_as_unavailable_with_the_reason")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let (report, child, _backend) = finish_report_and_listing_of(None, true).await;
    let text = report.unwrap().facts.unwrap().render_lines().join("\n");
    assert!(
        text.contains("unavailable (the child's worker predates this version)"),
        "{text}"
    );
    // list_agents has nothing recorded to show.
    assert!(child.get("facts").is_none(), "{child}");
}

#[tokio::test]
async fn an_ending_that_was_not_a_completed_prompt_took_no_observation() {
    if !isolated_parked_test("an_ending_that_was_not_a_completed_prompt_took_no_observation") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let (report, _child, _backend) = finish_report_and_listing_of(None, false).await;
    let text = report.unwrap().facts.unwrap().render_lines().join("\n");
    assert!(
        text.contains("the turn ended without completing, so its worker took no observation"),
        "{text}"
    );
}

/// A finished child whose last message delivery failed is reported like any
/// other finish, with the facts recorded for its completed turn instead of
/// saying its worker was not asked. The failed delivery is a notice of its
/// own and leaves the finish its own identity (#1459).
#[tokio::test]
async fn a_finished_child_whose_last_delivery_failed_is_reported_with_its_recorded_facts() {
    if !isolated_parked_test(
        "a_finished_child_whose_last_delivery_failed_is_reported_with_its_recorded_facts",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    let mut turn = finished_turn("task");
    turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
        message: "ACP prompt returned no session updates".into(),
        reason: None,
    };
    turn.work_facts = Some(observed_work());
    conversation.last_turn_outcome = Some(turn);
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    // The parent's newest message to the child failed to deliver.
    let mut parent = active_parent_view("working");
    let snapshot = parent.snapshot.as_mut().unwrap();
    snapshot
        .subagent_completions
        .push(mj_core::subagent::SubagentCompletion::from(
            &mj_core::subagent::SubagentToolResult {
                request_id: "m1".into(),
                completed_at_ms: 2,
                is_error: true,
                message: serde_json::json!({
                    "child_session_id": "child-1", "created_at_ms": 1,
                    "status": "failed", "error": "the child's session was gone",
                })
                .to_string(),
            },
        ));
    let (backend, _exports) = report_backend(parent);

    backend.reconcile_parent_reports("parent-1").await.unwrap();

    let relation = mj_controller::database::load_subagent("child-1")
        .unwrap()
        .unwrap();
    assert!(
        matches!(
            relation.reported_finish,
            Some(mj_core::subagent::SubagentFinishIdentity::Turn {
                completed_ordinal: 9,
                ..
            })
        ),
        "the failed delivery changed the finish's identity: {:?}",
        relation.reported_finish
    );
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(
        events.len(),
        2,
        "the finish and the failed delivery: {events:?}"
    );
    let (finishes, notices): (Vec<_>, Vec<_>) = events
        .iter()
        .map(|row| {
            let event: mj_core::mailbox::MailboxEvent =
                serde_json::from_str(&row.event_json).unwrap();
            let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body
            else {
                panic!("wrong event: {event:?}");
            };
            (
                report.finished,
                mj_core::mailbox::render_mailbox_event(&event),
            )
        })
        .partition(|(finished, _)| *finished);
    let [(_, finish)] = finishes.as_slice() else {
        panic!("one finish report: {finishes:?}");
    };
    assert!(finish.contains("pid 41301"), "{finish}");
    assert!(!finish.contains("without a completed turn"), "{finish}");
    let [(_, notice)] = notices.as_slice() else {
        panic!("one failed-delivery notice: {notices:?}");
    };
    assert!(
        notice.contains("Message m1 failed: the child's session was gone"),
        "{notice}"
    );
}

/// A restart that fails leaves the child parked, so the parent can try
/// again, and the parent reads what failed.
#[tokio::test]
async fn a_failed_restart_leaves_the_child_parked_and_tells_the_parent_why() {
    if !isolated_parked_test("a_failed_restart_leaves_the_child_parked_and_tells_the_parent_why") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(
        SessionState::Parked,
        Some(
            "the parent's container ran out of process slots (pids.current 8192 of pids.max 8192)",
        ),
    );
    let (backend, mut delivered) = parking_backend(exports.clone(), &[], Arc::new(|| {}));

    let answer = send_input(&backend, "check the tests too").await;

    assert!(answer.is_error, "{}", answer.message);
    assert!(
        answer.message.contains("still parked") && answer.message.contains("retry"),
        "{}",
        answer.message
    );
    assert!(
        answer
            .message
            .contains("ran out of process slots (pids.current 8192 of pids.max 8192)"),
        "the cause reaches the parent: {}",
        answer.message
    );
    assert_eq!(exports.child_state(), SessionState::Parked);
    assert!(delivered_prompts(&mut delivered).is_empty());
}

fn record_finished_child(
    child_id: &str,
    command_id: &str,
    report: &str,
    start_position: u64,
    completed_ordinal: u64,
    accepted_ordinal: u64,
) {
    let mut conversation = mj_core::state::MaterializedSession::empty(child_id);
    conversation.applied_event_ordinal = completed_ordinal;
    conversation.applied_event_digest = format!("{completed_ordinal:064x}");
    let mut turn = finished_turn(command_id);
    turn.turn_start_position = Some(start_position);
    turn.completed_ordinal = completed_ordinal;
    turn.accepted_ordinal = Some(accepted_ordinal);
    conversation.last_turn_outcome = Some(turn);
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    assert!(
        mj_controller::database::record_subagent_handback(
            child_id,
            &mj_core::subagent::SubagentHandback {
                command_id: command_id.into(),
                message: report.into(),
                recorded_at_ms: 1,
            },
        )
        .unwrap()
    );
}

#[test]
fn startup_cleanup_is_unfinished_even_after_startup_delivery_failed() {
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::StartupCleanup;
    record.last_error = Some("launch cancelled; cleanup failed: host unreachable".into());
    let status = StartStatus::Failed {
        message: "startup refused".into(),
    };
    let (state, output, finished) = subagent_status(
        Some(&record),
        None,
        Some(&status),
        None,
        false,
        &ChildProgress::settled(ReportState::Fallback),
    );
    assert_eq!(state, "stopping");
    assert_eq!(output, record.last_error);
    assert!(!finished);
}

#[tokio::test]
async fn legacy_worker_wait_requests_answer_immediately_without_marking_reports() {
    if !isolated_parked_test(
        "legacy_worker_wait_requests_answer_immediately_without_marking_reports",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    record_finished_child("child-1", "task-1", "ready report", 3, 9, 7);
    let (backend, _) = report_backend(active_parent_view("working"));
    for (id, wire) in [("old-wait", "wait_agents"), ("old-await", "await_children")] {
        let request: mj_core::subagent::SubagentToolRequest = serde_json::from_value(
            serde_json::json!({"request_id":id, "created_at_ms":1, "action":{"action":wire}}),
        )
        .unwrap();
        let answer = tokio::time::timeout(
            Duration::from_secs(1),
            backend.execute_subagent_tool_durable("parent-1".into(), request.clone()),
        )
        .await
        .unwrap()
        .unwrap();
        assert!(!answer.result.is_error);
        let payload: serde_json::Value = serde_json::from_str(&answer.result.message).unwrap();
        assert_eq!(payload["status"], "reports_arrive_as_messages");
        assert!(
            payload["next_action"]
                .as_str()
                .unwrap()
                .contains("end your turn")
        );
        assert!(
            mj_controller::database::load_delegation("parent-1", id)
                .unwrap()
                .unwrap()
                .1
                .unwrap()
                .reported_finishes
                .is_empty()
        );
        assert!(
            mj_controller::database::load_subagent("child-1")
                .unwrap()
                .unwrap()
                .reported_finish
                .is_none()
        );
        // Recovery must replace a stored wait answer as well as answer a new call.
        let mut request = request;
        request.request_id = format!("recover-{id}");
        mj_controller::database::prepare_delegation(
            "parent-1".into(),
            mj_controller::database::PreparedDelegation {
                request: request.clone(),
                turn_target: None,
                spawn: None,
            },
        )
        .unwrap();
        mj_controller::database::record_delegation_result(
            "parent-1".into(),
            mj_core::subagent::SubagentToolResult {
                request_id: request.request_id.clone(),
                completed_at_ms: 1,
                is_error: false,
                message: "old wait answer".into(),
            },
        )
        .unwrap();
        let recovered_id = request.request_id.clone();
        let recovered = backend
            .execute_subagent_tool_durable("parent-1".into(), request)
            .await
            .unwrap();
        let recovered: serde_json::Value = serde_json::from_str(&recovered.result.message).unwrap();
        assert_eq!(recovered, payload);
        let retained = mj_controller::database::load_delegation("parent-1", &recovered_id)
            .unwrap()
            .unwrap()
            .1
            .unwrap();
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&retained.result.message).unwrap(),
            payload,
            "compatibility answers must remain durable through relay delivery"
        );
    }
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 1);
    assert!(events[0].event_json.contains("ready report"));
}

// Hard-won: a91e1c736: daemon startup reconciled every parent's reports and
// exited when a parent's queue was still connecting, restarting in a loop.
#[tokio::test]
async fn report_reconcile_fails_while_the_parent_queue_connects_and_a_retry_recovers() {
    if !isolated_parked_test(
        "report_reconcile_fails_while_the_parent_queue_connects_and_a_retry_recovers",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    record_finished_child(
        "child-1",
        "task-1",
        "report after the queue connects",
        3,
        9,
        7,
    );
    // Every worker's delegation queue starts in this state, so the error is
    // transient. A caller has to retry it rather than give up.
    let mut connecting = active_parent_view("working");
    connecting.snapshot.as_mut().unwrap().subagent_queue_error =
        Some("delegation queue is connecting".into());
    let (backend, _) = report_backend(connecting);
    let error = backend
        .reconcile_parent_reports("parent-1")
        .await
        .unwrap_err();
    assert!(error.is::<DelegationQueueConnecting>(), "{error:#}");
    let mut failed = active_parent_view("working");
    failed.snapshot.as_mut().unwrap().subagent_queue_error =
        Some("delegation queue synchronization failed: hello timed out".into());
    let (backend, _) = report_backend(failed);
    let failure = backend
        .reconcile_parent_reports("parent-1")
        .await
        .unwrap_err();
    assert!(!failure.is::<DelegationQueueConnecting>());
    assert!(format!("{failure:#}").contains("hello timed out"));
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );

    let (backend, _) = report_backend(active_parent_view("working"));
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert!(
        pending[0]
            .event_json
            .contains("report after the queue connects")
    );
}

// A child that handed back while its review is still open is pending, so a
// later reconciliation (a sibling finishing) must not report it early.
#[tokio::test]
async fn report_reconcile_holds_a_finished_child_until_its_review_closes() {
    if !isolated_parked_test("report_reconcile_holds_a_finished_child_until_its_review_closes") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    record_finished_child("child-1", "task-1", "report after the verdict", 3, 9, 7);
    let (backend, exports) = report_backend(active_parent_view("working"));
    exports
        .awaiting_review
        .store(true, std::sync::atomic::Ordering::SeqCst);
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
    exports
        .awaiting_review
        .store(false, std::sync::atomic::Ordering::SeqCst);
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert!(pending[0].event_json.contains("report after the verdict"));
}

/// A person may rename a child after the parent spawned it. The parent's
/// listing and the child's report show the name the session list shows, beside
/// the task name and the id the parent acts on.
#[tokio::test]
async fn child_listings_and_reports_carry_the_childs_live_name() {
    if !isolated_parked_test("child_listings_and_reports_carry_the_childs_live_name") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    record_finished_child("child-1", "task-1", "all done", 3, 9, 7);
    let (backend, exports) = report_backend(active_parent_view("working"));
    exports
        .records
        .lock()
        .unwrap()
        .get_mut("child-1")
        .unwrap()
        .session_title_override = Some("Renamed child".into());

    let answer = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "observe".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        )
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    let listing: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(listing["agents"][0]["name"], "Renamed child");
    assert_eq!(listing["agents"][0]["task_name"], "audit deps");
    assert_eq!(listing["agents"][0]["child_session_id"], "child-1");

    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body else {
        panic!("wrong event: {event:?}")
    };
    assert_eq!(report.child_name.as_deref(), Some("Renamed child"));
    assert_eq!(report.task_name, "audit deps");
    let rendered = mj_core::mailbox::render_mailbox_event(&event);
    assert!(
        rendered.contains("child task Renamed child finished (child-1)."),
        "{rendered}"
    );
    assert!(!rendered.contains("audit deps"), "{rendered}");
}

#[tokio::test]
async fn report_reconcile_recovers_unreported_finishes_and_ignores_parent_opt_out() {
    if !isolated_parked_test(
        "report_reconcile_recovers_unreported_finishes_and_ignores_parent_opt_out",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    record_finished_child(
        "child-1",
        "task-1",
        "report recovered after restart",
        3,
        9,
        7,
    );
    let (backend, exports) = report_backend(active_parent_view("working"));
    exports
        .records
        .lock()
        .unwrap()
        .get_mut("parent-1")
        .unwrap()
        .no_github_events = true;
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].target_session_id, "parent-1");
    assert!(!pending[0].unpark);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    assert!(event.wake);
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body else {
        panic!("wrong event: {event:?}")
    };
    assert_eq!(
        report.output.as_deref(),
        Some("report recovered after restart")
    );
    assert_eq!(report.task_name, "audit deps");
    assert_eq!(report.parked, Some(true));
    assert!(
        mj_controller::database::load_subagent("child-1")
            .unwrap()
            .unwrap()
            .reported_finish
            .is_some()
    );
    // A protocol-33 worker gets the same report as supported plain text.
    let mut remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
    remote
        .targets
        .send_replace(vec![mj_controller::session_manager::RelaySessionTarget {
            session_id: "parent-1".into(),
            spec: mj_controller::targets::CommandSpec::new("true", Vec::<String>::new()),
            worker_recovery: None,
            project_memory: None,
        }]);
    for protocol in [32, 33, 40, mj_core::relay::RELAY_SUBAGENT_FINISHED_PROTOCOL] {
        let mut view = ready_view("model");
        let snapshot = view.snapshot.as_mut().unwrap();
        snapshot.materialized.session_id = "parent-1".into();
        snapshot.operational.session_id = "parent-1".into();
        snapshot.operational.relay_protocol_version = Some(protocol);
        remote
            .publisher
            .publish("parent-1".into(), view)
            .await
            .unwrap();
        remote
            .control
            .wait_for_session("parent-1", Duration::from_secs(5))
            .await
            .unwrap();
        if protocol < mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL {
            assert!(matches!(
                crate::daemon::mailbox_delivery::deliver_mailbox_event(
                    exports.clone(),
                    &remote.control,
                    "parent-1",
                    event.clone(),
                    false
                )
                .await
                .unwrap(),
                mj_controller::mailbox_outbox::MailboxEventDelivery::Pending(_)
            ));
            assert!(
                tokio::time::timeout(Duration::from_millis(20), remote.requests.recv())
                    .await
                    .is_err()
            );
            continue;
        }
        let control = remote.control.clone();
        let exports = exports.clone();
        let event = event.clone();
        let delivery = mj_core::runtime::spawn(async move {
            crate::daemon::mailbox_delivery::deliver_mailbox_event(
                exports, &control, "parent-1", event, false,
            )
            .await
        });
        let request = tokio::time::timeout(Duration::from_secs(5), remote.requests.recv())
            .await
            .unwrap()
            .unwrap();
        let mj_controller::session_manager::RemoteSessionRequest::Submit { command, reply, .. } =
            request
        else {
            panic!("expected mailbox submit")
        };
        let RelayCommand::DeliverMailboxEvent { event } = command else {
            panic!("expected mailbox event")
        };
        // A recovered finish carries the facts its worker observed, which
        // only a worker at the work-facts protocol can read.
        if protocol < mj_core::relay::RELAY_FINISH_FACTS_PROTOCOL {
            let mj_core::mailbox::MailboxEventBody::PlainText { text } = event.body else {
                panic!("older worker needs plain text")
            };
            assert!(
                text.contains("report recovered after restart")
                    && text.contains("Mjolnir wrote this message")
            );
        } else {
            assert!(matches!(
                event.body,
                mj_core::mailbox::MailboxEventBody::SubagentFinished { .. }
            ));
        }
        reply.send(Ok(40)).unwrap();
        assert_eq!(
            delivery.await.unwrap().unwrap(),
            mj_controller::mailbox_outbox::MailboxEventDelivery::Accepted(40)
        );
    }
}

#[tokio::test]
async fn reviewer_children_are_private_to_the_review_host() {
    if !isolated_parked_test("reviewer_children_are_private_to_the_review_host") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut state = mj_controller::database::load_state().unwrap();
    state.subagents.get_mut("child-1").unwrap().kind = mj_core::subagent::SubagentKind::Reviewer;
    mj_controller::database::save_state(&state).unwrap();
    record_finished_child("child-1", "review", "private JSON result", 3, 9, 7);
    let (backend, _) = report_backend(active_parent_view("working"));
    let result = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "list-workers".into(),
                created_at_ms: 1,
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        )
        .await;
    assert!(!result.is_error, "{}", result.message);
    let body: serde_json::Value = serde_json::from_str(&result.message).unwrap();
    assert_eq!(body["agents"], serde_json::json!([]));
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty(),
        "reviewers never notify their parent through SubagentFinished"
    );
}

#[tokio::test]
async fn send_message_cannot_queue_input_for_a_review_child_during_startup() {
    if !isolated_parked_test("send_message_cannot_queue_input_for_a_review_child_during_startup") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("review-child");
    let mut state = mj_controller::database::load_state().unwrap();
    state.subagents.get_mut("review-child").unwrap().kind =
        mj_core::subagent::SubagentKind::Reviewer;
    state.sessions.get_mut("review-child").unwrap().state = SessionState::Provisioning;
    mj_controller::database::save_state(&state).unwrap();
    mj_controller::database::save_session(&parent_record("peer-1", "peer")).unwrap();
    let manager = mj_controller::session_manager::spawn_session_manager().unwrap();
    manager
        .control
        .restore_starting("review-child".into())
        .await
        .unwrap();
    let backend = Arc::new(ApiBackend::new(
        manager.control.client(),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    ));
    for sender in ["parent-1", "peer-1"] {
        let result = backend
            .execute_subagent_tool(
                sender.into(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: format!("{sender}-send"),
                    created_at_ms: 1,
                    action: mj_core::subagent::SubagentToolAction::SendMessage {
                        child_session_id: "review-child".into(),
                        message: "unexpected input".into(),
                    },
                },
            )
            .await;
        assert!(result.is_error, "{}", result.message);
        assert!(
            result
                .message
                .contains("target session review-child does not exist or was destroyed"),
            "{}",
            result.message
        );
    }
    assert!(
        mj_controller::database::next_startup_delivery("review-child")
            .unwrap()
            .is_none()
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );
    manager.shutdown.shutdown().await.unwrap();
}

// Hard-won: #1442: delegation announced a provider failure while its worker had a retry armed.
#[tokio::test]
async fn child_provider_retry_keeps_listings_notifications_and_parking_pending() {
    use mj_core::assessment::{Action, Status, TurnAssessment};
    use mj_core::relay::CapacityRetry;

    if !isolated_parked_test(
        "child_provider_retry_keeps_listings_notifications_and_parking_pending",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = ParkingExports::new(SessionState::Running, None);
    let backend_for = |view: ManagedSessionView| {
        Arc::new(ApiBackend::new(
            SessionControl::new(FakeControl(FakeSession {
                session_id: "child-1".into(),
                accepted_ordinal: 3,
                submitted: mpsc::unbounded_channel().0,
                view: Some(view),
            })),
            running_states(),
            exports.clone(),
        ))
    };
    async fn pending(backend: &Arc<ApiBackend>, phase: &str) {
        let listed = backend
            .execute_subagent_tool(
                "parent-1".into(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: format!("list-{phase}"),
                    created_at_ms: 1,
                    action: mj_core::subagent::SubagentToolAction::ListAgents,
                },
            )
            .await;
        assert!(!listed.is_error, "{}", listed.message);
        let listed: serde_json::Value = serde_json::from_str(&listed.message).unwrap();
        assert_eq!(listed["agents"][0]["state"], "running", "{phase}: {listed}");
        backend.reconcile_parent_reports("parent-1").await.unwrap();
        assert!(
            mj_controller::database::pending_mailbox_events(10)
                .unwrap()
                .is_empty(),
            "{phase}: the parent must not be told its retrying child finished"
        );
    }
    fn unresolved(view: &ManagedSessionView, phase: &str) {
        assert!(
            mj_controller::session_manager::DelegationObservation::from_view(view)
                .unwrap()
                .outcome
                .is_none(),
            "{phase}: completion must not remind or park a retrying child"
        );
    }

    let mut view = ready_view("model");
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.session_id = "child-1".into();
    snapshot.operational.session_id = "child-1".into();
    let mut turn = finished_turn("task");
    turn.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: "error".into(),
    };
    turn.diagnostic = Some(mj_core::diagnostic::TurnDiagnostic {
        message: "Selected model is at capacity. Please try a different model.".into(),
        code: Some("service".into()),
        http_status: None,
        reset_at: None,
        retry_after_seconds: None,
        login_fingerprint: None,
    });
    snapshot.materialized.applied_event_ordinal = turn.completed_ordinal;
    snapshot.materialized.applied_event_digest = format!("{:064x}", turn.completed_ordinal);
    snapshot.materialized.last_turn_outcome = Some(turn.clone());
    snapshot.operational.assessment = Some(std::sync::Arc::new(TurnAssessment::pending(
        turn.command_id.clone(),
        turn.completed_ordinal,
        turn.completed_at_ms,
        mj_core::activity::verdict::CompletionEvidence::bounded("error", turn.diagnostic.as_ref()),
    )));
    mj_controller::database::save_materialized_session(&snapshot.materialized).unwrap();
    unresolved(&view, "assessment");
    pending(&backend_for(view.clone()), "assessment").await;

    // A store commit can reach readers before the actor publishes that turn.
    let mut older = view.clone();
    older
        .snapshot
        .as_mut()
        .unwrap()
        .materialized
        .last_turn_outcome
        .as_mut()
        .unwrap()
        .completed_ordinal -= 1;
    older.snapshot.as_mut().unwrap().operational.assessment = None;
    pending(&backend_for(older), "projection-before-worker-view").await;
    let mut disconnected = view.clone();
    disconnected.connected = false;
    unresolved(&disconnected, "disconnected");
    pending(&backend_for(disconnected), "disconnected").await;

    let snapshot = view.snapshot.as_mut().unwrap();
    let assessment = std::sync::Arc::make_mut(snapshot.operational.assessment.as_mut().unwrap());
    assessment.status = Status::Scheduled;
    assessment.action = Some(Action::RetryProvider);
    let mut retry = CapacityRetry::new(1, turn.completed_ordinal, 1);
    snapshot.operational.capacity_retry = Some(retry.clone());
    unresolved(&view, "armed");
    pending(&backend_for(view.clone()), "armed").await;

    // The submitted retry is now queued; the timer alone no longer holds it.
    retry.submitted = true;
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.operational.capacity_retry = Some(retry.clone());
    snapshot.operational.assessment = None;
    snapshot
        .materialized
        .queued_prompts
        .push(mj_core::state::MaterializedQueuedPrompt {
            command_id: retry.command_id.clone(),
            kind: Default::default(),
            content: Vec::new(),
            queued_at_ms: 2,
            accepted_ordinal: Some(10),
        });
    mj_controller::database::save_materialized_session(&snapshot.materialized).unwrap();
    unresolved(&view, "queued");
    pending(&backend_for(view.clone()), "queued").await;

    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.queued_prompts.clear();
    snapshot.materialized.execution = MaterializedExecutionState::Running { started_at_ms: 2 };
    snapshot.materialized.active_turn = Some(mj_core::state::MaterializedTurn {
        command_id: retry.command_id.clone(),
        accepted_ordinal: Some(10),
        turn_start_position: 11,
        started_at_ms: 2,
        steered_into: None,
    });
    mj_controller::database::save_materialized_session(&snapshot.materialized).unwrap();
    unresolved(&view, "running");
    pending(&backend_for(view.clone()), "running").await;

    // A second refusal still belongs to the worker until it has a verdict.
    turn.command_id = retry.command_id.clone();
    turn.accepted_ordinal = Some(10);
    turn.turn_start_position = Some(11);
    turn.completed_ordinal = 20;
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.execution = MaterializedExecutionState::Idle;
    snapshot.materialized.active_turn = None;
    snapshot.materialized.applied_event_ordinal = 20;
    snapshot.materialized.applied_event_digest = format!("{:064x}", 20);
    snapshot.materialized.last_turn_outcome = Some(turn.clone());
    snapshot.operational.capacity_retry = None;
    snapshot.operational.assessment = Some(std::sync::Arc::new(TurnAssessment::pending(
        turn.command_id.clone(),
        turn.completed_ordinal,
        turn.completed_at_ms,
        mj_core::activity::verdict::CompletionEvidence::bounded("error", turn.diagnostic.as_ref()),
    )));
    mj_controller::database::save_materialized_session(&snapshot.materialized).unwrap();
    unresolved(&view, "second-assessment");
    pending(&backend_for(view.clone()), "second-assessment").await;

    // Classification can decline another retry. That failure must reach the
    // parent, with no earlier notification having consumed its identity.
    std::sync::Arc::make_mut(
        view.snapshot
            .as_mut()
            .unwrap()
            .operational
            .assessment
            .as_mut()
            .unwrap(),
    )
    .status = Status::Assessed;
    assert!(
        mj_controller::session_manager::DelegationObservation::from_view(&view)
            .unwrap()
            .outcome
            .is_some()
    );
    // The child's completion task stores the facts of the final finish.
    let backend = backend_for(view);
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(
        events.len(),
        1,
        "only the final resolved failure is reported"
    );
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[0].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body else {
        panic!("expected child report")
    };
    assert_eq!(report.state, "failed");
    assert!(
        report
            .output
            .unwrap()
            .contains("Selected model is at capacity")
    );
}

#[tokio::test]
async fn provider_failed_child_report_names_its_turn_profile_and_backoff() {
    if !isolated_parked_test("provider_failed_child_report_names_its_turn_profile_and_backoff") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let diagnostic = mj_core::diagnostic::TurnDiagnostic {
        message: "exceeded retry limit, last status: 429 Too Many Requests".into(),
        code: Some("limit".into()),
        http_status: None,
        reset_at: None,
        retry_after_seconds: None,
        login_fingerprint: None,
    };
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    let mut turn = finished_turn("task");
    turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
        message: diagnostic.message.clone(),
        reason: None,
    };
    turn.diagnostic = Some(diagnostic.clone());
    conversation.last_turn_outcome = Some(turn);
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    // The session and relation now name helper; the failed turn ran on this
    // test's unique profile, avoiding shared health state across parallel tests.
    let test_profile = "provider_failed_child_report_names_its_turn_profile_and_backoff";
    rusqlite::Connection::open(mj_controller::database::database_path()).unwrap()
        .execute(
            "INSERT INTO session_turn_selections(session_id,command_id,profile,model) VALUES ('child-1','task',?1,'sol')",
            [test_profile],
        )
        .unwrap();
    let (backend, _) = report_backend(active_parent_view("working"));
    let now = std::time::SystemTime::now();
    mj_controller::profile_health::shared()
        .lock()
        .unwrap()
        .record(
            test_profile,
            "sol",
            mj_controller::profile_health::ProfileFault::RateLimited,
            &diagnostic,
            now,
        );
    let description = mj_controller::profile_health::shared()
        .lock()
        .unwrap()
        .unhealthy(test_profile, "sol", now)
        .unwrap()
        .describe();
    let expected = format!("profile {test_profile} is {description}.");
    backend.reconcile_parent_reports("parent-1").await.unwrap();
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(events.len(), 1);
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&events[0].event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = &event.body else {
        panic!("wrong event: {event:?}");
    };
    assert_eq!(report.output.as_deref(), Some(expected.as_str()));
    assert_eq!(report.failure.as_ref().unwrap()["summary"], expected);
    assert!(
        mj_core::mailbox::render_mailbox_event(&event).contains(&format!("Failure: {expected}"))
    );
}

// Hard-won: 193e758af: refresh exempted the old default instead of the new one.
#[tokio::test]
async fn forced_refresh_uses_the_new_default_for_the_allowlist() {
    for selected in [None, Some("allowed".to_owned())] {
        let mut calls = Vec::new();
        let (mut choices, default) = refreshed_profile_choices(selected.clone(), |model| {
            calls.push(model.clone());
            std::future::ready(Ok(mj_core::worker_launch::ProfileConfig {
                model: model.or(Some("new-default".into())),
                models: ["old-default", "new-default", "allowed"]
                    .map(|value| mj_core::acp::SessionConfigChoice {
                        value: value.into(),
                        name: value.into(),
                        description: None,
                    })
                    .to_vec(),
                efforts: Vec::new(),
                observed_at: 0,
            }))
        })
        .await
        .unwrap();
        assert_eq!(calls.first(), Some(&None));
        assert_eq!(choices.model, selected.or(Some("new-default".into())));
        choices.model = default;
        let choices = choices.restricted_to(&mj_core::config::ModelOffer {
            models: vec!["allowed".into()],
            ..Default::default()
        });
        assert_eq!(
            choices
                .models
                .iter()
                .map(|choice| choice.value.as_str())
                .collect::<Vec<_>>(),
            ["new-default", "allowed"]
        );
    }
}

/// The daemon side of a primary and its oracles: it registers each requested
/// child in the store the way the daemon does, so the one-live-oracle rule runs
/// for real, and keeps every request it was given.
struct OracleExports {
    records: std::sync::Mutex<BTreeMap<String, SessionRecord>>,
    requests: std::sync::Mutex<Vec<mj_controller::controller::RegisterSubagentRequest>>,
    unparks: std::sync::atomic::AtomicUsize,
    /// A concurrent first question registers its oracle just before the next
    /// registration this fake serves.
    winner_first: std::sync::atomic::AtomicBool,
}

impl OracleExports {
    fn new() -> Arc<Self> {
        let mut primary = parent_record("parent-1", "parent");
        primary.oracle_choice = Some(Box::new(mj_core::config::SubagentChoice {
            model: "luna".into(),
            effort: Some("low".into()),
        }));
        Arc::new(Self {
            records: std::sync::Mutex::new(BTreeMap::from([("parent-1".to_owned(), primary)])),
            requests: Default::default(),
            unparks: Default::default(),
            winner_first: Default::default(),
        })
    }

    fn requests(&self) -> Vec<mj_controller::controller::RegisterSubagentRequest> {
        self.requests.lock().unwrap().clone()
    }

    /// Change a session's state in this view and in the store, which the
    /// registration rule reads.
    fn set_state(&self, id: &str, state: SessionState) {
        let mut records = self.records.lock().unwrap();
        let record = records.get_mut(id).unwrap();
        record.state = state;
        mj_controller::database::save_session(record).unwrap();
    }
}

impl ExportRuntime for OracleExports {
    fn session_record(&self, session_id: &str) -> Option<SessionRecord> {
        self.records.lock().unwrap().get(session_id).cloned()
    }
    fn startup_status(&self, session_id: String) -> BoxFuture<'_, Result<Option<StartStatus>>> {
        Box::pin(load_startup_status(session_id))
    }
    fn spawn_subagent(
        self: Arc<Self>,
        request: mj_controller::controller::RegisterSubagentRequest,
    ) -> BoxFuture<'static, Result<mj_core::subagent::SubagentRecord>> {
        Box::pin(async move {
            let key = request.kind.request_key(&request.request_key);
            if let Some(existing) =
                mj_controller::database::lookup_subagent_request(&request.parent_session_id, &key)?
            {
                return Ok(existing);
            }
            if self
                .winner_first
                .swap(false, std::sync::atomic::Ordering::SeqCst)
            {
                let mut winner = request.clone();
                winner.request_key = "winner".into();
                Arc::clone(&self).spawn_subagent(winner).await?;
            }
            let id = format!("oracle-{}", self.requests.lock().unwrap().len() + 1);
            let relation = mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: request.kind,
                reviewer_launch: None,
                child_session_id: id.clone(),
                parent_session_id: request.parent_session_id.clone(),
                task_name: request.task_name.clone(),
                profile_id: request.profile_id.clone(),
                model: request.model.clone(),
                effort: request.effort.clone(),
                working_directory: request.working_directory.clone(),
                initial_prompt: request.initial_prompt.clone(),
                request_key: request.request_key.clone(),
                created_at: "2026-09-24T00:00:00Z".into(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: true,
                orchestrator: false,
            };
            let mut session = parent_record(&id, &request.profile_id);
            session.oracle = false;
            session.oracle_choice = None;
            mj_controller::database::save_subagent_session(&session, &relation)?;
            self.records.lock().unwrap().insert(id, session);
            self.requests.lock().unwrap().push(request);
            Ok(relation)
        })
    }
    fn unpark_subagent(self: Arc<Self>, session_id: String) -> BoxFuture<'static, Result<()>> {
        Box::pin(async move {
            self.unparks
                .fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            self.set_state(&session_id, SessionState::Running);
            Ok(())
        })
    }
}

fn ask_oracle_request(request_id: &str, message: &str) -> mj_core::subagent::SubagentToolRequest {
    mj_core::subagent::SubagentToolRequest {
        originating_command_id: None,
        request_id: request_id.into(),
        created_at_ms: mj_core::clock::epoch_millis(),
        action: mj_core::subagent::SubagentToolAction::AskOracle {
            message: message.into(),
        },
    }
}

/// A primary's backend over `exports`, with every profile discoverable, and
/// the relay of the child `oracle-1` scripted as a current worker.
async fn oracle_backend(exports: Arc<OracleExports>) -> Arc<ApiBackend> {
    let catalog = ProfileCatalog::with_probe(models_probe(SAME_MODELS));
    catalog.sync_now(&selection_config()).await;
    let quotas = BTreeMap::from([
        (
            "parent".to_owned(),
            quota("parent", HarnessKind::Codex, &[80, 0]),
        ),
        (
            "codex-high".to_owned(),
            quota("codex-high", HarnessKind::Codex, &[60, 55]),
        ),
        ("deepseek".to_owned(), usage_priced("deepseek")),
    ])
    .into_iter()
    .map(|(id, report)| {
        (
            id,
            mj_controller::quota::QuotaReportPublication {
                login_error: None,
                cache_identity: "test-identity".into(),
                last_good: None,
                report: Some(report),
            },
        )
    })
    .collect();
    let (submitted, _delivered) = mpsc::unbounded_channel();
    let mut view = ready_view("model");
    view.snapshot
        .as_mut()
        .unwrap()
        .operational
        .relay_protocol_version = Some(mj_core::relay::RELAY_PROTOCOL_VERSION);
    let session = ScriptedSession {
        inner: FakeSession {
            session_id: "oracle-1".into(),
            accepted_ordinal: 9,
            submitted,
            view: Some(view),
        },
        failures: Default::default(),
        on_failure: Arc::new(|| {}),
        reserved_syncs: Arc::default(),
        connected_after: None,
    };
    Arc::new(
        ApiBackend::new(
            SessionControl::new(ScriptedControl(session)),
            running_states(),
            exports,
        )
        .with_profile_catalog(catalog)
        .with_quota_reports(Arc::new(std::sync::Mutex::new(quotas))),
    )
}

fn oracle_children(parent: &str) -> Vec<mj_core::subagent::SubagentRecord> {
    mj_controller::database::list_subagents(parent)
        .unwrap()
        .into_iter()
        .filter(|child| child.kind == mj_core::subagent::SubagentKind::Oracle)
        .collect()
}

#[tokio::test]
async fn the_first_question_starts_one_oracle_like_a_spawn_and_a_later_one_asks_the_same_oracle() {
    if !isolated_parked_test(
        "the_first_question_starts_one_oracle_like_a_spawn_and_a_later_one_asks_the_same_oracle",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    mj_controller::database::save_session(&parent_record("parent-1", "parent")).unwrap();
    let exports = OracleExports::new();
    let backend = oracle_backend(exports.clone()).await;

    let first = ask_oracle_request("ask-1", "Choose A or B?");
    for _ in 0..2 {
        let answer = backend
            .execute_subagent_tool_durable("parent-1".into(), first.clone())
            .await
            .unwrap()
            .result;
        assert!(!answer.is_error, "{}", answer.message);
        let reply: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
        assert_eq!(reply["status"], "accepted");
        assert!(reply.get("context_lost").is_none(), "{reply}");
        assert!(!answer.message.contains("oracle-1"), "no session id leaks");
    }
    let requests = exports.requests();
    assert_eq!(
        requests.len(),
        1,
        "a replayed first question starts nothing new"
    );
    let request = &requests[0];
    assert_eq!(request.kind, mj_core::subagent::SubagentKind::Oracle);
    assert_eq!(request.task_name, "oracle");
    assert_eq!(request.model.as_deref(), Some("luna"));
    assert_eq!(request.effort.as_deref(), Some("low"));
    assert_eq!(request.profile_id, "codex-high");
    assert_eq!(request.initial_prompt, "Question:\nChoose A or B?");
    assert_eq!(request.request_key, "ask-1");
    assert_eq!(oracle_children("parent-1").len(), 1);

    // A request replayed after its start was chosen starts that oracle again,
    // unchanged, rather than asking the oracle it already registered.
    let prepared = mj_controller::database::PreparedDelegation {
        request: first.clone(),
        turn_target: None,
        spawn: Some(mj_controller::database::PreparedSpawn {
            profile_id: "codex-high".into(),
            model: "luna".into(),
            effort: Some("low".into()),
            fast_mode: false,
            prompt: "Question:\nChoose A or B?".into(),
        }),
    };
    let replay = backend
        .execute_subagent_tool_prepared(
            "parent-1".into(),
            first.clone(),
            Some(&prepared),
            None,
            false,
            None,
        )
        .await;
    assert!(!replay.is_error, "{}", replay.message);
    assert_eq!(exports.requests().len(), 1);
    assert_eq!(oracle_children("parent-1").len(), 1);
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty()
    );

    // The oracle handed back and parked; the next question wakes that child.
    exports.set_state("oracle-1", SessionState::Parked);
    let second = ask_oracle_request("ask-2", "And C?");
    for _ in 0..2 {
        let answer = backend
            .execute_subagent_tool_durable("parent-1".into(), second.clone())
            .await
            .unwrap()
            .result;
        assert!(!answer.is_error, "{}", answer.message);
    }
    assert_eq!(exports.requests().len(), 1, "no second oracle is started");
    assert_eq!(oracle_children("parent-1").len(), 1);
    assert_eq!(exports.unparks.load(std::sync::atomic::Ordering::SeqCst), 0);
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1, "a replayed question queues one message");
    assert_eq!(pending[0].target_session_id, "oracle-1");
    assert!(pending[0].unpark, "the message resumes a parked oracle");
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    assert_eq!(event.key, "subagent-message-ask-2");
    assert_eq!(
        event.body,
        mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "Question:\nAnd C?".into()
        }
    );

    // A busy oracle is not refused: a third question queues behind it.
    exports.set_state("oracle-1", SessionState::Running);
    let third = backend
        .execute_subagent_tool("parent-1".into(), ask_oracle_request("ask-3", "Why not D?"))
        .await;
    assert!(!third.is_error, "{}", third.message);
    assert_eq!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .len(),
        2
    );
}

#[tokio::test]
async fn a_dead_oracle_is_replaced_and_the_reply_says_its_context_was_lost() {
    if !isolated_parked_test("a_dead_oracle_is_replaced_and_the_reply_says_its_context_was_lost") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    mj_controller::database::save_session(&parent_record("parent-1", "parent")).unwrap();
    let exports = OracleExports::new();
    let backend = oracle_backend(exports.clone()).await;
    let first = backend
        .execute_subagent_tool("parent-1".into(), ask_oracle_request("ask-1", "One?"))
        .await;
    assert!(!first.is_error, "{}", first.message);

    for dead in [
        SessionState::Error,
        SessionState::Lost,
        SessionState::Stopped,
    ] {
        let before = oracle_children("parent-1").len();
        let live = oracle_children("parent-1")
            .last()
            .unwrap()
            .child_session_id
            .clone();
        exports.set_state(&live, dead);
        let request_id = format!("ask-after-{dead:?}");
        let answer = backend
            .execute_subagent_tool("parent-1".into(), ask_oracle_request(&request_id, "Again?"))
            .await;
        assert!(!answer.is_error, "{}", answer.message);
        let reply: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
        assert_eq!(reply["context_lost"], true, "{reply}");
        assert!(
            reply["notice"].as_str().unwrap().contains("fresh oracle"),
            "{reply}"
        );
        assert_eq!(oracle_children("parent-1").len(), before + 1);
    }
}

#[tokio::test]
async fn ask_oracle_refuses_a_child_and_a_session_without_an_oracle() {
    if !isolated_parked_test("ask_oracle_refuses_a_child_and_a_session_without_an_oracle") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = OracleExports::new();
    let child = parent_record("child-1", "helper");
    exports
        .records
        .lock()
        .unwrap()
        .insert("child-1".into(), child);
    let backend = oracle_backend(exports.clone()).await;
    let from_child = backend
        .execute_subagent_tool("child-1".into(), ask_oracle_request("c", "Help?"))
        .await;
    assert!(from_child.is_error);
    assert!(
        from_child.message.contains("workspace owners"),
        "{}",
        from_child.message
    );

    for (oracle, choice) in [(false, true), (true, false)] {
        let mut primary = parent_record("parent-1", "parent");
        primary.oracle = oracle;
        primary.oracle_choice = choice
            .then(|| mj_core::config::SubagentChoice {
                model: "luna".into(),
                effort: None,
            })
            .map(Box::new);
        exports
            .records
            .lock()
            .unwrap()
            .insert("parent-1".into(), primary);
        let answer = backend
            .execute_subagent_tool("parent-1".into(), ask_oracle_request("p", "Help?"))
            .await;
        assert!(answer.is_error);
        assert!(
            answer
                .message
                .contains("The oracle is not configured for this session."),
            "{}",
            answer.message
        );
    }
    assert!(exports.requests().is_empty());
}

#[tokio::test]
async fn ask_oracle_starts_an_advisor_for_an_owning_orchestrator() {
    if !isolated_parked_test("ask_oracle_starts_an_advisor_for_an_owning_orchestrator") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let root = parent_record("root-agents", "parent");
    mj_controller::database::save_session(&root).unwrap();
    let exports = OracleExports::new();
    let owner = exports.session_record("parent-1").unwrap();
    let mut relation = crate::daemon::tests::runtime_test_subagent(&owner.id, &root.id);
    relation.orchestrator = true;
    mj_controller::database::register_subagent_with_startup(
        &owner,
        &relation,
        vec![],
        None,
        None,
        true,
    )
    .unwrap();
    let backend = oracle_backend(exports.clone()).await;
    let answer = backend
        .execute_subagent_tool(
            owner.id.clone(),
            ask_oracle_request("owner-question", "What are the tradeoffs?"),
        )
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    let requests = exports.requests();
    assert_eq!(requests.len(), 1);
    assert_eq!(requests[0].parent_session_id, owner.id);
    assert_eq!(requests[0].kind, mj_core::subagent::SubagentKind::Oracle);
}

#[test]
fn concurrent_first_oracle_registrations_admit_only_one_oracle() {
    if !isolated_parked_test("concurrent_first_oracle_registrations_admit_only_one_oracle") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let base = mj_controller::database::load_subagent("child-1")
        .unwrap()
        .unwrap();
    let barrier = std::sync::Barrier::new(2);
    let outcomes = std::thread::scope(|scope| {
        let threads = (1..=2)
            .map(|number| {
                let barrier = &barrier;
                let mut relation = base.clone();
                relation.kind = mj_core::subagent::SubagentKind::Oracle;
                relation.child_session_id = format!("oracle-{number}");
                relation.request_key = format!("first-{number}");
                scope.spawn(move || {
                    let session = parent_record(&relation.child_session_id, "helper");
                    barrier.wait();
                    mj_controller::database::save_subagent_session(&session, &relation)
                })
            })
            .collect::<Vec<_>>();
        threads
            .into_iter()
            .map(|thread| thread.join().unwrap())
            .collect::<Vec<_>>()
    });
    assert_eq!(outcomes.iter().filter(|result| result.is_ok()).count(), 1);
    assert!(outcomes.iter().any(|result| {
        result.as_ref().err().is_some_and(|error| {
            error
                .downcast_ref::<mj_controller::database::OracleAlreadyLive>()
                .is_some()
        })
    }));
}

#[tokio::test]
async fn the_oracle_is_hidden_from_the_primarys_ordinary_child_tools() {
    if !isolated_parked_test("the_oracle_is_hidden_from_the_primarys_ordinary_child_tools") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let exports = OracleExports::new();
    let backend = oracle_backend(exports.clone()).await;
    let asked = backend
        .execute_subagent_tool("parent-1".into(), ask_oracle_request("ask-1", "Which?"))
        .await;
    assert!(!asked.is_error, "{}", asked.message);
    exports.set_state("oracle-1", SessionState::Parked);

    let listed = backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                originating_command_id: None,
                request_id: "list".into(),
                created_at_ms: 0,
                action: mj_core::subagent::SubagentToolAction::ListAgents,
            },
        )
        .await;
    assert!(!listed.message.contains("oracle"), "{}", listed.message);

    for (name, action) in [
        (
            "send_message",
            mj_core::subagent::SubagentToolAction::SendMessage {
                child_session_id: "oracle-1".into(),
                message: "hello".into(),
            },
        ),
        (
            "close",
            mj_core::subagent::SubagentToolAction::CloseAgent {
                child_session_id: "oracle-1".into(),
            },
        ),
        (
            "fetch",
            mj_core::subagent::SubagentToolAction::Fetch {
                session_id: "oracle-1".into(),
                path: "notes.md".into(),
                ls: false,
            },
        ),
    ] {
        let answer = backend
            .execute_subagent_tool(
                "parent-1".into(),
                mj_core::subagent::SubagentToolRequest {
                    originating_command_id: None,
                    request_id: format!("hidden-{name}"),
                    created_at_ms: 0,
                    action,
                },
            )
            .await;
        assert!(answer.is_error, "{name}: {}", answer.message);
        assert!(
            answer.message.contains("does not exist") || answer.message.contains("does not belong"),
            "{name}: {}",
            answer.message
        );
    }
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty(),
        "nothing was queued for the oracle"
    );
}

#[test]
fn an_oracle_report_names_ask_oracle_for_the_rest_and_never_send_message() {
    let progress = ChildProgress::settled(ReportState::Delivered("answer".into()));
    let long = "x".repeat(mj_core::subagent::MAX_ADVISOR_HANDBACK_CHARS + 10);
    let truncated = super::wait_agent_entry("c1", "completed", Some(long), true, &progress, true);
    assert_eq!(truncated["oracle"], true);
    assert_eq!(truncated["truncated"], true);
    let output = truncated["output"].as_str().unwrap();
    assert!(output.contains("10 more characters") && output.contains("ask_oracle"));
    assert!(!output.contains("send_message"), "{output}");
    let complete = "é".repeat(65_536);
    let delivered = super::wait_agent_entry(
        "c1",
        "completed",
        Some(complete.clone()),
        true,
        &progress,
        true,
    );
    assert_eq!(delivered["output"], complete);
    assert!(delivered.get("truncated").is_none(), "{delivered}");
    let mut answered = super::wait_agent_entry(
        "c1",
        "completed",
        Some("done".into()),
        true,
        &progress,
        true,
    );
    answered["task_name"] = "oracle".into();
    let report: mj_core::mailbox::SubagentFinishedReport =
        serde_json::from_value(answered).unwrap();
    assert!(report.oracle);
    let failed = super::wait_agent_entry("c1", "failed", None, true, &progress, true);
    assert_eq!(failed["oracle"], true);
}

#[tokio::test]
async fn a_first_question_that_loses_the_registration_asks_the_winning_oracle() {
    if !isolated_parked_test("a_first_question_that_loses_the_registration_asks_the_winning_oracle")
    {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    mj_controller::database::save_session(&parent_record("parent-1", "parent")).unwrap();
    let exports = OracleExports::new();
    exports
        .winner_first
        .store(true, std::sync::atomic::Ordering::SeqCst);
    let backend = oracle_backend(exports.clone()).await;
    let answer = backend
        .execute_subagent_tool("parent-1".into(), ask_oracle_request("late", "Me too?"))
        .await;
    assert!(!answer.is_error, "{}", answer.message);
    let reply: serde_json::Value = serde_json::from_str(&answer.message).unwrap();
    assert_eq!(reply["status"], "accepted");
    assert!(reply.get("context_lost").is_none(), "{reply}");
    assert_eq!(oracle_children("parent-1").len(), 1, "one oracle");
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].target_session_id, "oracle-1");
    let event: mj_core::mailbox::MailboxEvent =
        serde_json::from_str(&pending[0].event_json).unwrap();
    assert_eq!(
        event.body,
        mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: "Question:\nMe too?".into()
        }
    );
}

struct ListingExports(RuntimeProjection);

impl ExportRuntime for ListingExports {
    fn session_record(&self, id: &str) -> Option<SessionRecord> {
        self.0.records.get(id).cloned()
    }

    fn runtime_projection(&self) -> Result<Option<RuntimeProjection>> {
        Ok(Some(self.0.clone()))
    }
}

async fn run_listing(
    projection: RuntimeProjection,
    action: mj_core::subagent::SubagentToolAction,
) -> mj_core::subagent::SubagentToolResult {
    let backend = Arc::new(ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "parent-1".into(),
            accepted_ordinal: 30,
            submitted: mpsc::unbounded_channel().0,
            view: Some(active_parent_view("")),
        })),
        running_states(),
        Arc::new(ListingExports(projection)),
    ));
    backend
        .execute_subagent_tool(
            "parent-1".into(),
            mj_core::subagent::SubagentToolRequest {
                request_id: "list".into(),
                created_at_ms: 0,
                originating_command_id: None,
                action,
            },
        )
        .await
}

#[tokio::test]
async fn list_targets_joins_enabled_targets_to_the_daemon_host_and_admission_budgets() {
    use mj_client::runtime_feed::{RuntimeContainerCapacity, RuntimeHostCapacity};
    use mj_core::state::{HostContainerCapacity, HostContainerSize};
    use mj_core::subagent::SubagentToolAction;
    use mj_core::targets::{CapacityWindowSummary, HostCapacityRow, HostMemoryUsage};

    let size = |cpus, gib: u64| HostContainerSize {
        cpus,
        memory_bytes: gib << 30,
    };
    let mut projection = RuntimeProjection::default();
    let mut config = mj_core::config::Config::default();
    config.targets.insert(
        "nitro".into(),
        serde_json::from_value(serde_json::json!({
            "kind":"ssh-nitro","host":"ec2-host","user":"ec2-user","cpus":"16","memory":"32g"
        }))
        .unwrap(),
    );
    config.machines.insert(
        mj_core::config::MachineId::new("builder").unwrap(),
        serde_json::from_value(serde_json::json!({
            "kind":"ssh","host":"ec2-host","user":"ec2-user"
        }))
        .unwrap(),
    );
    config
        .targets
        .insert("bare".into(), mj_core::config::TargetTemplate::LocalBare);
    config.targets.insert(
        "disabled".into(),
        mj_core::config::TargetTemplate::LocalBare,
    );
    config.disabled_targets.insert("disabled".into());
    projection.metadata.config = config.into();
    let mut parent = parent_record("parent-1", "parent");
    parent.target_template_id = "nitro".into();
    projection.records.insert(parent.id.clone(), parent.clone());
    let denied = run_listing(projection.clone(), SubagentToolAction::ListTargets).await;
    assert!(denied.is_error && denied.message.contains("requires orchestrators enabled"));

    if let Some(mj_core::subagent::SubagentPolicy::Mjolnir { orchestrators, .. }) =
        &mut parent.subagents
    {
        *orchestrators = true;
    } else {
        panic!("fixture requires Mjolnir delegation");
    }
    projection.records.insert(parent.id.clone(), parent);
    let mut parked = parent_record("parked", "helper");
    parked.target_template_id = "nitro".into();
    parked.state = SessionState::Parked;
    projection.records.insert(parked.id.clone(), parked);
    projection.metadata.host_capacities = vec![RuntimeHostCapacity {
        reading: HostCapacityRow {
            storage_warning: None,
            id: "host".into(),
            host: "builder".into(),
            target_ids: vec!["nitro".into()],
            kind: mj_core::targets::DeploymentCapacityKind::Host,
            fleet_instances: None,
            has_reading: true,
            cpu_percent: Some(38),
            ec2_instance_type: Some("c8id.16xlarge".into()),
            physical_memory: Some(HostMemoryUsage {
                used_bytes: 40 << 30,
                total_bytes: 128 << 30,
            }),
            memory_used_bytes: 32 << 30,
            memory_total_bytes: 96 << 30,
            logical_cores: 64,
            filesystems: vec![],
            sampled_at_epoch_seconds: Some(mj_core::clock::epoch_seconds() - 14),
            probe_error: Some("probe timed out".into()),
            on_demand: false,
        },
        refreshing: false,
        disk_total_bytes: None,
        last_1h: Some(CapacityWindowSummary {
            window_seconds: 301,
            sample_count: 11,
            cpu_percent_avg: Some(31.5),
            cpu_percent_max: Some(74),
            memory_used_bytes_avg: 39 << 30,
            memory_used_bytes_max: 51 << 30,
        }),
    }]
    .into();
    projection.metadata.container_capacities = BTreeMap::from([(
        "host".into(),
        RuntimeContainerCapacity {
            target_ids: vec!["nitro".into()],
            capacity: HostContainerCapacity {
                total: size(64, 96),
                reserved: size(0, 0),
                committed: size(16, 32),
                remaining: size(48, 64),
                complete: true,
            },
        },
    )])
    .into();
    let response = run_listing(projection, SubagentToolAction::ListTargets).await;
    assert!(!response.is_error, "{}", response.message);
    let value: serde_json::Value = serde_json::from_str(&response.message).unwrap();
    let targets = value["targets"].as_array().unwrap();
    let target = targets
        .iter()
        .find(|target| target["target_id"] == "nitro")
        .unwrap();
    let bare = targets
        .iter()
        .find(|target| target["target_id"] == "bare")
        .unwrap();
    assert!(
        !targets
            .iter()
            .any(|target| target["target_id"] == "disabled")
    );
    assert_eq!(bare["is_current_target"], false);
    assert!(bare["default_container_size"].is_null());
    let age = target["usage"]["recent"]["sampled_age_seconds"]
        .as_u64()
        .unwrap();
    assert!(age >= 14);
    assert_eq!(
        *target,
        serde_json::json!({
            "target_id":"nitro", "kind":"ssh-nitro","permissions":"yolo","is_current_target":true,
            "host":{"machine_id":"builder","ec2_instance_type":"c8id.16xlarge","total_cpus":64,"total_memory_gib":128.0},
            "default_container_size":{"cpus":16,"memory_gib":32.0},
            "active_sessions":2,
            "capacity":{"committed_cpus":16,"remaining_cpus":48,"committed_memory_gib":32.0,"remaining_memory_gib":64.0},
            "usage":{
                "recent":{"sampled_age_seconds":age,"cpu_percent":38,"memory_used_gib":40.0,"memory_total_gib":128.0},
                "last_1h":{"window_seconds":301,"sample_count":11,"cpu_percent_avg":31.5,"cpu_percent_max":74,
                    "memory_used_gib_avg":39.0,"memory_used_gib_max":51.0},
                "probe_error":"probe timed out",
            },
        })
    );
}

#[tokio::test]
async fn list_agents_uses_current_session_details_and_counts_only_live_direct_children() {
    if !isolated_parked_test(
        "list_agents_uses_current_session_details_and_counts_only_live_direct_children",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let original = mj_controller::database::load_subagent("child-1")
        .unwrap()
        .unwrap();
    let mut child = parent_record("child-1", "new-profile");
    child.target_template_id = "ec2-builder".into();
    mj_controller::database::save_session(&child).unwrap();
    for (id, parent, state, category, orchestrator) in [
        (
            "child-2",
            "parent-1",
            SessionState::Running,
            "subtle",
            false,
        ),
        (
            "child-3",
            "parent-1",
            SessionState::Running,
            "supervisor",
            true,
        ),
        ("oracle", "parent-1", SessionState::Stopped, "oracle", false),
        (
            "reviewer",
            "parent-1",
            SessionState::Stopped,
            "reviewer",
            false,
        ),
        (
            "grandchild-1",
            "child-3",
            SessionState::Running,
            "straightforward",
            false,
        ),
        (
            "grandchild-2",
            "child-3",
            SessionState::Parked,
            "straightforward",
            false,
        ),
    ] {
        let mut record = parent_record(id, "profile");
        record.state = state;
        mj_controller::database::register_subagent_with_startup(
            &record,
            &mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: match category {
                    "oracle" => mj_core::subagent::SubagentKind::Oracle,
                    "reviewer" => mj_core::subagent::SubagentKind::Reviewer,
                    _ => mj_core::subagent::SubagentKind::Worker,
                },
                child_session_id: id.into(),
                parent_session_id: parent.into(),
                request_key: id.into(),
                profile_id: "profile".into(),
                model: Some("spawn-model".into()),
                effort: Some("low".into()),
                orchestrator,
                ..original.clone()
            },
            Vec::new(),
            None,
            Some(category),
            false,
        )
        .unwrap();
    }
    let connection = rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
    connection.execute_batch(
        "UPDATE subagent_sessions SET record_json = json_set(record_json, '$.model', 'spawn-model', '$.effort', 'low')
         WHERE child_session_id = 'child-1';
         INSERT INTO session_turn_selections(session_id,command_id,profile,model,effort)
         VALUES ('child-1','earlier','helper','first-model','medium'),
                ('child-1','latest','new-profile','turn-model','high');"
    ).unwrap();
    let state = mj_controller::database::load_state().unwrap();
    let mut config = mj_core::config::Config::default();
    config.bundles.insert("hel".into(), serde_json::from_value(serde_json::json!({
       "primary_repo":"hel","repositories":[{"id":"hel","github":"BrokkAi/mjolnir","destination":"hel"}],
    })).unwrap());
    let mut projection = RuntimeProjection {
        records: state.sessions,
        subagents: state.subagents,
        ..Default::default()
    };
    projection.metadata.config = config.into();
    projection.sessions.insert(
        "child-1".into(),
        mj_client::daemon::RuntimeSessionView::from_managed(
            "child-1".into(),
            ready_view("current-model"),
        ),
    );
    let response = run_listing(
        projection,
        mj_core::subagent::SubagentToolAction::ListAgents,
    )
    .await;
    assert!(!response.is_error, "{}", response.message);
    let value: serde_json::Value = serde_json::from_str(&response.message).unwrap();
    let agents = value["agents"].as_array().unwrap();
    assert_eq!(agents.len(), 3);
    let current = &agents[0];
    assert!(current.get("message_deliveries").is_none());
    assert!(current.get("input_deliveries").is_none());
    assert_eq!(current["child_session_id"], "child-1");
    assert_eq!(current["task_name"], "audit deps");
    assert_eq!(current["role"], "straightforward");
    assert_eq!(current["target"], "ec2-builder");
    assert_eq!(
        current["repos"],
        serde_json::json!(["https://github.com/BrokkAi/mjolnir"])
    );
    assert_eq!(current["profile_id"], "new-profile");
    assert_eq!(current["model"], "current-model");
    assert_eq!(current["effort"], "high");
    assert_eq!(current["active_children"], 0);
    assert_eq!(agents[1]["role"], "subtle");
    assert_eq!(agents[1]["model"], "spawn-model");
    assert_eq!(agents[1]["effort"], "low");
    assert_eq!(agents[2]["role"], "orchestrator");
    assert_eq!(agents[2]["active_children"], 1);
}

// The managed clone fixture runs Unix mkdir and mv commands.
#[cfg(unix)]
#[tokio::test]
async fn session_checkout_probes_read_the_registered_target_during_drain() {
    if !isolated_subagent_test(
        "session_checkout_probes_read_the_registered_target_during_drain",
        "MJ_CHECKOUT_PROBES_CHILD",
        "checkout-probes",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let repository = mj_controller::controller::test_support::committed_repository();
    let id = "session-probes";
    let mut session =
        mj_controller::controller::test_support::managed_clone_session(repository.path(), id);
    session.state = SessionState::Running;
    session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
        worker_root: repository.path().join(id),
    }));
    let worktree = session.managed_worktree.as_ref().unwrap();
    let checkout = worktree.worktree_root.clone();
    let branch = worktree.branch.clone();
    std::fs::write(checkout.join("untracked.txt"), "new file").unwrap();

    let mut config = test_config(&[(&session.last_profile, session.harness_kind)]);
    config.targets.insert(
        session.target_template_id.clone(),
        mj_core::config::TargetTemplate::LocalBare,
    );
    config.save().unwrap();
    mj_controller::database::save_session(&session).unwrap();
    let runtime = crate::daemon::tests::test_runtime_state_loading_the_store();
    let (submitted, _) = mpsc::unbounded_channel();
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: id.into(),
            accepted_ordinal: 1,
            submitted,
            view: None,
        })),
        running_states(),
        runtime,
    );

    mj_controller::upgrade::gate().begin_draining();
    let context = backend
        .session_working_context(id.into())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(context.cwd, checkout);
    assert_eq!(context.branch, branch);
    let status = backend
        .session_git_status(id.into())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(status.checkout, checkout);
    assert_eq!(status.branch, branch);
    assert!(
        status
            .changed
            .iter()
            .any(|change| change.path == "untracked.txt")
    );
    assert!(
        backend
            .session_git_status("missing".into())
            .await
            .unwrap()
            .is_none()
    );
}

fn projected_wake_fixture(
    answered: bool,
) -> (
    mj_controller::database::ChildReportView,
    Vec<mj_controller::database::ProjectedMailboxDelivery>,
) {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("store.sqlite3");
    let record = mj_controller::controller::test_support::checkpoint_test_session("child");
    mj_controller::database::save_session_to(&path, &record).unwrap();
    let conn = rusqlite::Connection::open(&path).unwrap();
    let mut prior = finished_turn("subagent-input-original");
    prior.accepted_ordinal = Some(1);
    prior.turn_start_position = Some(1);
    prior.completed_ordinal = 3;
    let mut wake = finished_turn("mailbox-wake-12345678");
    wake.accepted_ordinal = Some(4);
    wake.turn_start_position = Some(5);
    wake.completed_ordinal = 6;
    wake.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
    };
    for turn in [&prior, &wake] {
        conn.execute(
            "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            rusqlite::params![
                "child",
                turn.command_id,
                turn.completed_ordinal,
                turn.turn_start_position,
                serde_json::json!({"raw_outcome":turn}).to_string()
            ],
        )
        .unwrap();
    }
    let body = mj_core::state::TranscriptBody::Agent {
        chunks: vec![serde_json::json!({"content":{"type":"text","text":"earlier report"}})],
        streaming: false,
    };
    conn.execute("INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,item_kind,body_json) VALUES ('child','answer',2,2,2,2,'agent',?1)",[serde_json::to_string(&body).unwrap()]).unwrap();
    for (key, from_parent, sender) in [("parent-1", true, None), ("peer-1", false, Some("peer"))] {
        conn.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,sender_session_id,delivery_path,carrier_command_id,updated_at_ms) VALUES ('child',?1,?2,?3,'wake','mailbox-wake-12345678',1)",rusqlite::params![key,from_parent,sender]).unwrap();
    }
    if answered {
        conn.execute("INSERT INTO subagent_turn_handbacks VALUES ('child','mailbox-wake-12345678','wake report',1)",[]).unwrap();
    }
    let report = mj_controller::database::load_child_report_view(&conn, "child")
        .unwrap()
        .unwrap();
    let deliveries =
        mj_controller::database::load_projected_mailbox_deliveries(&conn, "child").unwrap();
    (report, deliveries)
}

// Hard-won: #1705: an unanswered wake hid the child's report from its parent.
#[test]
fn unanswered_wake_notice_retains_the_report_and_names_the_messages() {
    let (view, deliveries) = projected_wake_fixture(false);
    assert_eq!(view.final_message.as_deref(), Some("earlier report"));
    let mut progress = ChildProgress::settled(ReportState::Fallback);
    apply_projected_child_report(&mut progress, &Some(view), &deliveries);
    assert_eq!(progress.unanswered_event_keys, ["parent-1"]);
    let mut entry = wait_agent_entry(
        "child",
        "completed",
        Some("earlier report".into()),
        true,
        &progress,
        false,
    );
    entry["task_name"] = "audit".into();
    let mut input = subagent_input::InputProgress::default();
    input.add_mailbox_messages(Vec::new(), BTreeMap::from([("child".into(), deliveries)]));
    input.annotate("child", &mut entry);
    let rows = entry["message_deliveries"].as_array().unwrap();
    assert!(
        rows.iter()
            .any(|row| row["event_key"] == "parent-1" && row["status"] == "unanswered")
    );
    assert!(
        rows.iter()
            .any(|row| row["event_key"] == "peer-1" && row["status"] == "unanswered")
    );
    let report: mj_core::mailbox::SubagentFinishedReport = serde_json::from_value(entry).unwrap();
    let event = mj_core::mailbox::MailboxEvent {
        key: "child-finish".into(),
        source: "subagent".into(),
        wake: true,
        created_at_ms: 1,
        body: mj_core::mailbox::MailboxEventBody::SubagentFinished {
            report: Box::new(report),
        },
    };
    let rendered = mj_core::mailbox::render_mailbox_event(&event);
    assert!(rendered.contains("earlier report"), "{rendered}");
    assert!(rendered.contains("parent-1"), "{rendered}");
    assert!(
        rendered.contains("Message peer-1: unanswered via wake"),
        "{rendered}"
    );
    let advice: Vec<_> = rendered
        .lines()
        .filter(|line| line.contains("Resend your message"))
        .collect();
    assert_eq!(advice.len(), 1, "{rendered}");
    assert!(advice[0].contains("parent-1"), "{rendered}");
}

// Hard-won: #1705: a tool handback during an empty wake was called unanswered.
#[test]
fn unanswered_wake_handback_counts_as_an_answer() {
    let (view, deliveries) = projected_wake_fixture(true);
    assert_eq!(view.final_message.as_deref(), Some("wake report"));
    assert!(
        deliveries
            .iter()
            .all(|d| d.status == mj_core::storage::ProjectedMailboxStatus::Acknowledged)
    );
}

#[test]
fn substantive_turn_failure_sets_child_state_even_with_handback() {
    let (mut view, _) = projected_wake_fixture(true);
    view.turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
        message: "provider failed".into(),
        reason: None,
    };
    let mut progress = ChildProgress::settled(ReportState::Delivered("wake report".into()));
    progress.report_view = ChildReportSelection::Selected(Some(Box::new(view)));
    progress.state = ChildState::Failed {
        state: "failed",
        reason: "provider failed".into(),
        provider_failure: true,
    };
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: 6,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: None,
        last_user_message: None,
        last_agent_message_follows_last_user: false,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };
    let (state, _, finished) =
        subagent_status(Some(&record), Some(&summary), None, None, false, &progress);
    assert_eq!(state, "failed");
    assert!(finished);
}

// Hard-won: 5216fb54: quota after a delivered handback hid the child's report.
#[tokio::test]
async fn handback_remains_authoritative_when_closing_turn_hits_quota() {
    let (mut report, _) = projected_wake_fixture(true);
    report.turn.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: "QuotaLimit".into(),
    };
    let turn = report.turn.clone();
    let mut progress = ChildProgress::settled(ReportState::Delivered("wake report".into()));
    progress.answer = Some(turn.clone());
    progress.last_completed_ordinal = Some(turn.completed_ordinal);
    progress.report_view = ChildReportSelection::Selected(Some(Box::new(report)));
    let mut view = ready_view("model");
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized.last_turn_outcome = Some(turn.clone());
    snapshot.operational.continuation.quota_recovery = Some(mj_core::continuation::QuotaRecovery {
        user_command_id: turn.command_id.clone(),
        completed_command_id: turn.command_id.clone(),
        profile_id: "profile".into(),
        reset_at_ms: None,
        retry_at_ms: None,
        notice: "quota exhausted".into(),
        submitted: false,
    });
    let backend = ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: "child".into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: None,
        })),
        running_states(),
        Arc::new(NoExports),
    );
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: turn.completed_ordinal,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: None,
        last_user_message: None,
        last_agent_message_follows_last_user: false,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };
    let mut children = vec![("child".into(), Some(summary.clone()), progress)];
    backend
        .resolve_child_states(
            &mut children,
            vec![ChildObservation {
                record: Some(record.clone()),
                life: None,
                active: false,
                view: Some(view),
            }],
        )
        .await
        .unwrap();
    let progress = &children[0].2;
    assert_eq!(progress.state, ChildState::NoFailure);
    let (state, output, finished) =
        subagent_status(Some(&record), Some(&summary), None, None, false, progress);
    assert_eq!(state, "completed");
    assert_eq!(output.as_deref(), Some("wake report"));
    assert!(finished);

    let mut failed = progress.clone();
    if let ChildReportSelection::Selected(Some(view)) = &mut failed.report_view {
        view.turn.outcome = mj_core::state::TurnOutcomeKind::Rejected {
            message: "provider failed".into(),
            reason: None,
        };
    }
    assert!(matches!(
        backend
            .child_state("child", &failed, None, true)
            .await
            .unwrap(),
        ChildState::Failed { .. }
    ));
}

#[test]
fn no_substantive_report_does_not_reuse_the_wakes_output() {
    let mut progress = ChildProgress::settled(ReportState::Fallback);
    progress.report_view = ChildReportSelection::Selected(None);
    let mut wake = finished_turn("mailbox-wake-12345678");
    wake.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
    };
    progress.answer = Some(wake);
    let mut record = mj_controller::controller::test_support::checkpoint_test_session("child");
    record.state = SessionState::Running;
    let summary = mj_core::state::MaterializedSessionSummary {
        session_id: "child".into(),
        applied_event_ordinal: 9,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: Some("unrelated".into()),
        last_user_message: None,
        last_agent_message_follows_last_user: false,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    };
    let (state, output, finished) = subagent_status(
        Some(&record),
        Some(&summary),
        None,
        Some("unrelated"),
        false,
        &progress,
    );
    assert_eq!(
        (state.as_str(), output, finished),
        ("completed", None, true)
    );
}

#[test]
fn cross_store_checkpoint_mailbox_key_without_sidecar_is_unknown() {
    use super::subagent_input::InputProgress;
    use mj_core::state::{MaterializedQueuedPrompt, QueuedCommandKind};
    let dir = tempfile::tempdir().unwrap();
    let source = dir.path().join("source.sqlite3");
    let destination = dir.path().join("destination.sqlite3");
    let record = mj_controller::controller::test_support::checkpoint_test_session("child");
    mj_controller::database::save_session_to(&source, &record).unwrap();
    mj_controller::database::save_session_to(&destination, &record).unwrap();
    let mut projection = mj_core::state::MaterializedSession::empty("child");
    projection.applied_event_ordinal = 1;
    projection.applied_event_digest = format!("{:064x}", 1);
    projection.queued_prompts.push(MaterializedQueuedPrompt {
        command_id: "mailbox-wake-12345678".into(),
        kind: QueuedCommandKind::Prompt,
        content: Vec::new(),
        queued_at_ms: 1,
        accepted_ordinal: Some(1),
    });
    mj_controller::database::save_materialized_session_to(&source, &projection).unwrap();
    let archive =
        mj_transcript::projection::canonical_session_from_materialized(&projection).unwrap();
    let bytes = serde_json::to_vec(&archive).unwrap();
    let archive = serde_json::from_slice(&bytes).unwrap();
    let restored =
        mj_transcript::projection::materialized_session_from_canonical("child", &archive).unwrap();
    assert_eq!(
        restored.queued_prompts[0].command_id,
        "mailbox-wake-12345678"
    );
    mj_controller::database::save_materialized_session_to(&destination, &restored).unwrap();
    assert!(
        mj_controller::database::projected_mailbox_deliveries_from(&destination, "child")
            .unwrap()
            .is_empty()
    );
    let mut snapshot = ready_view("model").snapshot.unwrap();
    snapshot.subagent_completions.push(mj_core::subagent::SubagentCompletion::from(&mj_core::subagent::SubagentToolResult { request_id:"known".into(),completed_at_ms:2,is_error:false,message:serde_json::json!({"child_session_id":"child","created_at_ms":1,"status":"delivered","via":"mailbox","event_key":"subagent-message-known"}).to_string() }));
    let progress = InputProgress::from_snapshot(&snapshot);
    let mut entry = serde_json::json!({});
    progress.annotate("child", &mut entry);
    assert_eq!(
        entry["message_deliveries"][0]["event_key"],
        "subagent-message-known"
    );
    assert_eq!(entry["message_deliveries"][0]["status"], "unknown");
}

/// A peer-accepted child-to-parent message is already delivered. During daemon
/// recovery the parent's actor can be absent while its startup is still
/// pending; queueing behind that startup would delay the message until the
/// startup work finishes and could drop it with the recovering actor (#1553's
/// queue owns only messages no peer has accepted).
#[tokio::test]
async fn peer_accepted_session_message_bypasses_the_startup_queue() {
    if !isolated_parked_test("peer_accepted_session_message_bypasses_the_startup_queue") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut parent = parent_record("parent-1", "parent");
    parent.state = SessionState::Provisioning;
    parent.no_github_events = true;
    mj_controller::database::save_session(&parent).unwrap();
    mj_controller::database::enqueue_startup_deliveries(vec![
        mj_controller::database::StartupDelivery {
            session_id: "parent-1".into(),
            command_id: "api-startup-parent-1-prompt".into(),
            step_json: serde_json::to_string(&crate::daemon::StartupStep::ApiPrompt {
                text: "boot".into(),
            })
            .unwrap(),
            phase: "pending".into(),
            group_id: Some("api-startup-parent-1".into()),
            accepted_ordinal: None,
            error: None,
        },
    ])
    .unwrap();
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    let (backend, _delivered) = message_backend_for_session(
        "parent-1",
        exports,
        &[],
        Arc::new(|| {}),
        mj_core::relay::RELAY_SESSION_MESSAGE_PROTOCOL,
    );

    let delivery = backend
        .deliver_session_message(
            "child-1".into(),
            "parent-1".into(),
            "the report".into(),
            "peer-accepted-startup".into(),
            7,
            true,
        )
        .await
        .unwrap();
    assert_eq!(delivery.via, "mailbox", "{delivery:?}");
    assert!(
        startup_session_messages("parent-1").is_empty(),
        "a peer-accepted message must bypass startup queueing"
    );
    let pending = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert!(
        pending
            .iter()
            .any(|row| row.event_key == "session-message-peer-accepted-startup"),
        "the message stays durable in the parent's mailbox"
    );

    // Control: without the peer's acceptance the same target queues behind
    // its startup work, so the bypass above is not vacuous.
    let control = backend
        .deliver_session_message(
            "child-1".into(),
            "parent-1".into(),
            "not delivered yet".into(),
            "startup-control".into(),
            8,
            false,
        )
        .await
        .unwrap();
    assert_eq!(control.via, "queued", "{control:?}");
    assert_eq!(startup_session_messages("parent-1").len(), 1);
}

/// Builds a completed, delivered child so reconciliation sees `"completed"`.
fn locally_reportable_child(child_id: &str, task: &str) -> mj_core::state::MaterializedSession {
    store_parent_and_child(child_id);
    let mut conversation = mj_core::state::MaterializedSession::empty(child_id);
    conversation.execution = mj_core::state::MaterializedExecutionState::Idle;
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    conversation.last_turn_outcome = Some(finished_turn(task));
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    mj_controller::database::record_subagent_handback(
        child_id,
        &mj_core::subagent::SubagentHandback {
            command_id: task.into(),
            message: "done".into(),
            recorded_at_ms: 2,
        },
    )
    .unwrap();
    conversation
}

fn child_report_name(report: &ChildReport) -> &'static str {
    match report {
        ChildReport::Told => "told",
        ChildReport::NotNews(_) => "not news",
        ChildReport::NotFinished => "not finished",
        ChildReport::Awaiting => "awaiting",
    }
}

fn child_backend(
    child_id: &str,
    conversation: mj_core::state::MaterializedSession,
    recorded_handbacks: Vec<mj_core::subagent::SubagentHandback>,
    locally_reported_finishes: Vec<mj_core::subagent::LocalFinishReceipt>,
) -> ApiBackend {
    child_backend_with_protocol(
        child_id,
        conversation,
        recorded_handbacks,
        locally_reported_finishes,
        Some(mj_core::relay::RELAY_PROTOCOL_VERSION),
    )
}

fn child_backend_with_protocol(
    child_id: &str,
    conversation: mj_core::state::MaterializedSession,
    recorded_handbacks: Vec<mj_core::subagent::SubagentHandback>,
    locally_reported_finishes: Vec<mj_core::subagent::LocalFinishReceipt>,
    protocol: Option<u32>,
) -> ApiBackend {
    let mut view = ready_view("m");
    let snapshot = view.snapshot.as_mut().unwrap();
    snapshot.materialized = conversation;
    snapshot.operational.relay_protocol_version = protocol;
    snapshot.operational.recorded_handbacks = recorded_handbacks;
    snapshot.operational.locally_reported_finishes = locally_reported_finishes;
    let exports = ParkingExports::with_modern_worker(SessionState::Running, None, true);
    if child_id != "child-1" {
        let mut child = parent_record(child_id, "helper");
        child.state = SessionState::Running;
        exports
            .records
            .lock()
            .unwrap()
            .insert(child_id.to_owned(), child);
    }
    ApiBackend::new(
        SessionControl::new(FakeControl(FakeSession {
            session_id: child_id.into(),
            accepted_ordinal: 1,
            submitted: mpsc::unbounded_channel().0,
            view: Some(view),
        })),
        running_states(),
        exports,
    )
}

/// A finish the worker delivered locally is recorded as an already-accepted
/// outbox row with its parent-side acceptance ordinal, so the parent-turn
/// parking gate holds the child's live processes until the parent finishes
/// the turn that received the report.
#[tokio::test]
async fn reconcile_records_local_finish_mail_and_holds_parking_until_parent_turn_ends() {
    if !isolated_parked_test(
        "reconcile_records_local_finish_mail_and_holds_parking_until_parent_turn_ends",
    ) {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let conversation = locally_reportable_child("child-1", "task-1");
    let identity = mj_core::subagent::SubagentFinishIdentity::Turn {
        start_position: 3,
        completed_ordinal: 9,
        state: "completed".into(),
    };
    let key = mj_core::subagent::subagent_report_key("parent-1", "child-1", &identity);
    let mut child_view = ready_view("m");
    {
        let snapshot = child_view.snapshot.as_mut().unwrap();
        snapshot.materialized = conversation;
        snapshot.operational.locally_reported_finishes =
            vec![mj_core::subagent::LocalFinishReceipt {
                completed_ordinal: 9,
                command_id: "task-1".into(),
                event_key: key.clone(),
                identity: identity.clone(),
                parent_accepted_ordinal: Some(9),
            }];
    }
    let mut parent_view = ready_view("m");
    {
        let snapshot = parent_view.snapshot.as_mut().unwrap();
        snapshot.operational.latest_ordinal = 5;
        snapshot.operational.undelivered_mailbox_event_keys = vec![key.clone()];
        snapshot.materialized.execution = MaterializedExecutionState::Running { started_at_ms: 0 };
    }
    let views = Arc::new(std::sync::Mutex::new(BTreeMap::from([
        ("child-1".to_owned(), child_view),
        ("parent-1".to_owned(), parent_view),
    ])));
    let backend = ApiBackend::new(
        SessionControl::new(MultiViewControl {
            views: views.clone(),
        }),
        running_states(),
        ParkingExports::with_modern_worker(SessionState::Running, None, true),
    );
    let report = backend
        .reconcile_child_report("parent-1", "child-1", 9)
        .await
        .unwrap();
    assert!(
        matches!(report, ChildReport::Told),
        "{}",
        child_report_name(&report)
    );
    assert!(
        mj_controller::database::pending_mailbox_events(10)
            .unwrap()
            .is_empty(),
        "a locally delivered finish adds nothing pending"
    );
    assert_eq!(
        mj_controller::database::load_report_mail("parent-1", "child-1").unwrap(),
        Some(mj_controller::database::ReportMail {
            key: key.clone(),
            accepted_ordinal: Some(9),
        })
    );
    let (accepted_at, accepted_ordinal, event_json): (Option<String>, Option<i64>, String) =
        rusqlite::Connection::open(mj_controller::database::database_path())
            .unwrap()
            .query_row(
                "SELECT accepted_at, accepted_ordinal, event_json FROM mailbox_outbox WHERE event_key=?1",
                [&key],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .unwrap();
    assert!(
        accepted_at.is_some(),
        "the local finish is already accepted"
    );
    assert_eq!(accepted_ordinal, Some(9));
    let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&event_json).unwrap();
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body else {
        panic!("the accepted row is a SubagentFinished report");
    };
    assert!(
        report.message_deliveries.is_empty(),
        "the local finish claims no delivery details"
    );
    assert_eq!(report.output.as_deref(), Some("done"));

    let liveness = mj_core::work_facts::WorkLiveness {
        completed_ordinal: 9,
        alive: 2,
        checked_at_ms: 1,
    };
    assert!(
        backend
            .park_waits_for_parent_turn("parent-1", "child-1", 9, Some(&liveness))
            .await
            .unwrap(),
        "the parent has not finished the turn that received the report"
    );

    {
        let mut views = views.lock().unwrap();
        let snapshot = views
            .get_mut("parent-1")
            .unwrap()
            .snapshot
            .as_mut()
            .unwrap();
        snapshot.operational.latest_ordinal = 9;
        snapshot.operational.undelivered_mailbox_event_keys.clear();
        snapshot.materialized.execution = MaterializedExecutionState::Idle;
    }
    assert!(
        !backend
            .park_waits_for_parent_turn("parent-1", "child-1", 9, Some(&liveness))
            .await
            .unwrap(),
        "the parent finished the turn and read the report"
    );
}

/// Handbacks a child's worker recorded directly are stored before the daemon
/// judges its turn, so a daemon that was not running during the handback does
/// not send a bogus reminder.
#[tokio::test]
async fn reconcile_syncs_worker_recorded_handbacks_before_judging() {
    if !isolated_parked_test("reconcile_syncs_worker_recorded_handbacks_before_judging") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    store_parent_and_child("child-1");
    let mut conversation = mj_core::state::MaterializedSession::empty("child-1");
    conversation.applied_event_ordinal = 9;
    conversation.applied_event_digest = format!("{:064x}", 9);
    conversation.last_turn_outcome = Some(finished_turn("task-1"));
    mj_controller::database::save_materialized_session(&conversation).unwrap();
    assert!(
        mj_controller::database::load_subagent_report("child-1")
            .unwrap()
            .handback
            .is_none(),
        "the daemon has not seen the worker's handback yet"
    );

    let backend = child_backend(
        "child-1",
        conversation,
        vec![mj_core::subagent::SubagentHandback {
            command_id: "task-1".into(),
            message: "the worker's report".into(),
            recorded_at_ms: 2,
        }],
        Vec::new(),
    );
    let report = backend
        .reconcile_child_report("parent-1", "child-1", 9)
        .await
        .unwrap();
    assert!(
        matches!(report, ChildReport::Told),
        "{}",
        child_report_name(&report)
    );
    assert_eq!(
        mj_controller::database::load_subagent_report("child-1")
            .unwrap()
            .handback
            .unwrap()
            .message,
        "the worker's report",
        "the worker's recorded handback is stored before the turn is judged"
    );
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    let report = events
        .iter()
        .find_map(|row| {
            serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&row.event_json)
                .ok()
                .and_then(|event| match event.body {
                    mj_core::mailbox::MailboxEventBody::SubagentFinished { report } => {
                        Some(*report)
                    }
                    _ => None,
                })
        })
        .expect("the finished child reaches its parent");
    assert_eq!(report.output.as_deref(), Some("the worker's report"));
}

/// A completed child with one parent wake it never answered, so the daemon
/// sees a finished turn plus an unanswered message.
fn locally_reportable_child_with_unanswered(child_id: &str) -> mj_core::state::MaterializedSession {
    let conversation = locally_reportable_child(child_id, "task-1");
    let mut wake = finished_turn("mailbox-wake-12345678");
    wake.accepted_ordinal = Some(4);
    wake.turn_start_position = Some(5);
    wake.completed_ordinal = 6;
    wake.outcome = mj_core::state::TurnOutcomeKind::Completed {
        stop_reason: mj_core::acp::PROMPT_UNANSWERED_STOP_REASON.into(),
    };
    let connection = rusqlite::Connection::open(mj_controller::database::database_path()).unwrap();
    connection
        .execute(
            "INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)",
            rusqlite::params![
                child_id,
                wake.command_id,
                wake.completed_ordinal,
                wake.turn_start_position,
                serde_json::json!({"raw_outcome": wake}).to_string()
            ],
        )
        .unwrap();
    connection
        .execute(
            "INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,updated_at_ms)
             VALUES (?1,'parent-mail-1',1,'wake','mailbox-wake-12345678',1)",
            [child_id],
        )
        .unwrap();
    conversation
}

/// The parent can accept the plain peer report before the daemon observes the
/// child's `LocalFinishReceipt`. An unanswered-message correction must not
/// reuse the plain report key in that window, and a worker that cannot be a
/// peer still uses the standard key.
#[tokio::test]
async fn reconcile_uses_a_correction_key_for_a_race_window_peer_finish() {
    if !isolated_parked_test("reconcile_uses_a_correction_key_for_a_race_window_peer_finish") {
        return;
    }
    let _writer = mj_controller::database::install_isolated_test_writer();
    let conversation = locally_reportable_child_with_unanswered("child-1");
    let identity = mj_core::subagent::SubagentFinishIdentity::Turn {
        start_position: 3,
        completed_ordinal: 9,
        state: "completed".into(),
    };
    let backend = child_backend_with_protocol(
        "child-1",
        conversation,
        Vec::new(),
        Vec::new(),
        Some(mj_core::relay::RELAY_COLOCATED_P2P_PROTOCOL),
    );
    let report = backend
        .reconcile_child_report("parent-1", "child-1", 9)
        .await
        .unwrap();
    assert!(
        matches!(report, ChildReport::Told),
        "{}",
        child_report_name(&report)
    );
    let correction =
        mj_core::subagent::subagent_unanswered_correction_key("parent-1", "child-1", &identity);
    let standard = mj_core::subagent::subagent_report_key("parent-1", "child-1", &identity);
    assert_ne!(correction, standard);
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    let event = events
        .iter()
        .find_map(|row| {
            serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&row.event_json)
                .ok()
                .filter(|event| event.key == correction)
        })
        .expect("the correction is queued under its own key");
    assert!(event.key.starts_with("subagent-finished-unanswered-"));
    let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body else {
        panic!("the correction is a SubagentFinished report");
    };
    assert_eq!(report.child_session_id, "child-1");
    assert_eq!(report.unanswered_event_keys, ["parent-mail-1"]);
    assert_eq!(
        mj_controller::database::load_report_mail("parent-1", "child-1").unwrap(),
        Some(mj_controller::database::ReportMail {
            key: correction.clone(),
            accepted_ordinal: None,
        })
    );

    // A pre-P2P worker cannot have delivered the finish locally before this
    // observation, so its unanswered report keeps the standard key.
    let conversation = locally_reportable_child_with_unanswered("child-2");
    let backend = child_backend_with_protocol(
        "child-2",
        conversation,
        Vec::new(),
        Vec::new(),
        Some(mj_core::relay::RELAY_COLOCATED_P2P_PROTOCOL - 1),
    );
    let report = backend
        .reconcile_child_report("parent-1", "child-2", 9)
        .await
        .unwrap();
    assert!(
        matches!(report, ChildReport::Told),
        "{}",
        child_report_name(&report)
    );
    let standard = mj_core::subagent::subagent_report_key("parent-1", "child-2", &identity);
    let events = mj_controller::database::pending_mailbox_events(10).unwrap();
    assert!(
        events.iter().any(|row| row.event_key == standard),
        "an older worker uses the standard report key: {:?}",
        events
            .iter()
            .map(|row| row.event_key.clone())
            .collect::<Vec<_>>()
    );
}
